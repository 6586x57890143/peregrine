// Package discordguard is the single chokepoint every outbound Discord call passes
// through.
//
// It exists for one reason above all others: NOTHING PEREGRINE POSTS MAY PING.
//
// That matters more here than in most bots, and the reason is structural rather than
// cautious. Peregrine's output is Markov text assembled from arbitrary user messages, so
// every send is untrusted-input-shaped BY CONSTRUCTION. A user mention that got learned
// is now a token in the corpus like any other, and the generator will emit it again
// whenever the chain walks through it, which means it pings that person forever. Nobody
// chose that and nobody can predict when it fires.
//
// The library will not stop it. A request built with a nil AllowedMentions drops the
// field from the JSON entirely (it carries `omitempty`), and Discord reads a missing
// field as "parse every mention in the content". Supplying a non-nil AllowedMentions
// whose Parse is an explicit empty slice sends "parse":[] , which is Discord's
// documented "allow nothing" (SPEC.md section 8, finding 8). The client also sets this
// as its default for every request (core.NewClient), and an edit that sets no mentions
// would otherwise re-ping everyone in the text; the guard still sets it on every call,
// so the rule does not depend on how the client was built.
//
// The fix is one pointer and one slice, and the second half is easy to leave out: see
// allowedMentions for why the slice is set explicitly rather than left zero, which is
// something the test in this package established by trying it.
//
// # Why a chokepoint and not thirteen call sites
//
// This is the same argument as safety.CheckLearn living inside learnMessage. There were
// thirteen places that send something, and a rule applied at twelve of them is not a
// rule: the thirteenth is where the incident comes from, and the fourteenth has not been
// written yet. Suppression here means a future send is covered without its author having
// to know this package exists.
//
// The same goes for CheckEmit. Until M10 it sat at the single exit from generation,
// which covered the reply path and nothing else: the autonomous poster, the word-game
// announcements and the transcription results all reached Discord without passing it.
// Generation is not the only thing that produces text.
//
// # What this deliberately does NOT port from merlin
//
// Merlin's discordguard carries a per-guild pause, a dry-run mode, a write governor and
// an audit journal, because its dangerous operations are irreversible from Discord's
// side: a deleted archive channel, a member stripped of every role. Peregrine deletes
// nothing and edits no permissions. Its dangerous operation is SPEAKING, and the
// controls that fit that are one process-wide pause and one content gate, both of which
// already exist in internal/safety. Porting the rest would be structure with no failure
// mode behind it.
package discordguard

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/disgoorg/disgo/discord"
	"github.com/disgoorg/disgo/gateway"
	"github.com/disgoorg/disgo/rest"
	"github.com/disgoorg/snowflake/v2"
)

// Session is the narrow slice of disgo's REST client the guard calls.
//
// rest.Rest satisfies it structurally, which is the convention the rest of this repo uses:
// the consumer declares what it needs and the concrete type happens to fit. It is also what
// lets the tests here assert on the exact request that would have gone to Discord, which is
// the only way to check a field that only matters once it has been marshalled.
type Session interface {
	CreateMessage(channelID snowflake.ID, messageCreate discord.MessageCreate, opts ...rest.RequestOpt) (*discord.Message, error)
	UpdateMessage(channelID snowflake.ID, messageID snowflake.ID, messageUpdate discord.MessageUpdate, opts ...rest.RequestOpt) (*discord.Message, error)
	DeleteMessage(channelID snowflake.ID, messageID snowflake.ID, opts ...rest.RequestOpt) error
	AddReaction(channelID snowflake.ID, messageID snowflake.ID, emoji string, opts ...rest.RequestOpt) error
	RemoveOwnReaction(channelID snowflake.ID, messageID snowflake.ID, emoji string, opts ...rest.RequestOpt) error

	// The interaction half, added in M26 with the first slash command this bot has ever
	// registered. Responding is a SEND and is gated like one; registering is a write and is
	// here for the reason Delete is, so that every Discord call has one place that logs it.
	CreateInteractionResponse(interactionID snowflake.ID, interactionToken string, interactionResponse discord.InteractionResponse, opts ...rest.RequestOpt) error
	SetGlobalCommands(applicationID snowflake.ID, commandCreates []discord.ApplicationCommandCreate, opts ...rest.RequestOpt) ([]discord.ApplicationCommand, error)
}

// Presencer sets the presence line. *bot.Client satisfies it. It is a GATEWAY send rather
// than a REST call, and it is here for the same reason everything else is: it is text the bot
// puts in front of the whole server, so the one place that knows how to gate text should be
// the one place that sets it.
type Presencer interface {
	SetPresence(ctx context.Context, opts ...gateway.PresenceOpt) error
}

// EmitGate is the outbound half of internal/safety. *safety.Gate satisfies it.
//
// Declared as an interface rather than taking the concrete type so this package does not
// import safety, which keeps the dependency pointing one way and lets a test drive the
// guard with a gate that refuses everything.
type EmitGate interface {
	// CheckEmit reports whether text may be sent. The guard only needs the boolean;
	// the gate itself owns the logging, the counters and the operator alert, because
	// the reason a send was refused belongs to whoever decided to refuse it.
	CheckEmit(text string) bool
}

// Guard owns every outbound call.
//
// Safe for concurrent use: the only mutable state is the refused set under mu, and the
// gate's pause flag is an atomic. One instance serves every goroutine.
type Guard struct {
	session  Session
	presence Presencer
	gate     EmitGate
	log      *slog.Logger

	// ignoreChannels are channel IDs the bot must never post in, from
	// PEREGRINE_IGNORE_CHANNELS.
	//
	// Enforced here rather than in the reply logic because it has to hold for the
	// autonomous poster and the word games too. An operator setting this is saying
	// "not in there", not "not in reply to a message in there", and a check in the
	// reply path only would have been the weaker of the two readings.
	ignoreChannels map[string]struct{}

	// refused, under mu, is the channels where Discord answered 403 (the bot
	// can't send, embed or react there) and until when they are left alone.
	// Without it every "bird" in such a channel is another 403, which anyone
	// can repeat toward Discord's invalid request limit: 10,000 in 10 minutes
	// bans the IP, and every bot on foundry with it.
	mu      sync.Mutex
	refused map[string]time.Time
}

// refuseFor is how long a channel that answered 403 is left alone.
const refuseFor = time.Hour

// note marks channelID refused when err is Discord's 403.
func (g *Guard) note(channelID string, err error) {
	var re *rest.Error
	if !errors.As(err, &re) || re.Response == nil || re.Response.StatusCode != http.StatusForbidden {
		return
	}
	now := time.Now()
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.refused == nil {
		g.refused = map[string]time.Time{}
	}
	for ch, until := range g.refused {
		if now.After(until) {
			delete(g.refused, ch)
		}
	}
	g.refused[channelID] = now.Add(refuseFor)
}

// New builds a Guard. A nil logger discards; a nil presencer makes Presence a no-op that
// reports false.
func New(s Session, p Presencer, gate EmitGate, log *slog.Logger, ignoreChannels []string) *Guard {
	ignore := make(map[string]struct{}, len(ignoreChannels))
	for _, id := range ignoreChannels {
		if id != "" {
			ignore[id] = struct{}{}
		}
	}
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}
	return &Guard{session: s, presence: p, gate: gate, log: log, ignoreChannels: ignore}
}

// NoPings is the suppression, in one place.
//
// Every part of it matters:
//
//   - Parse set to an EXPLICIT empty slice, which marshals as "parse":[] , the form
//     Discord's documentation gives for "allow nothing". A nil slice marshals as
//     "parse":null, which works only if Discord treats a null parse the same as an empty
//     one, a reasonable reading of the API that its documentation does not state. Setting
//     the slice costs nothing and removes the dependency on that reading. The test asserts
//     the wire form, so if a future disgo changes the tags it fails here rather than in a
//     channel.
//
//   - Roles and Users likewise empty rather than nil, for the same reason.
//
//   - RepliedUser false, which is the field a reply needs and a plain send does not.
//     Discord's default pings the author of the replied-to message, and in a bot that
//     answers whenever it hears its own name, that is a notification per conversation,
//     forever.
func NoPings() discord.AllowedMentions {
	return discord.AllowedMentions{
		Parse:       []discord.AllowedMentionType{},
		Roles:       []snowflake.ID{},
		Users:       []snowflake.ID{},
		RepliedUser: false,
	}
}

func allowedMentions() *discord.AllowedMentions {
	m := NoPings()
	return &m
}

// id parses a snowflake the rest of the bot carries as a string. An ID that is not one asks
// Discord nothing and is logged, since every one here came from Discord in the first place.
func (g *Guard) id(kind, s string) (snowflake.ID, bool) {
	v, err := snowflake.Parse(s)
	if err != nil {
		g.log.Error("discord call with an id that is not a snowflake", "kind", kind, "id", s)
		return 0, false
	}
	return v, true
}

// Send posts content to a channel with every mention suppressed and the emit gate
// applied. It reports whether the message was sent.
//
// A refusal is not an error and the bot stays SILENT: no fallback string, no apology
// message. Silence is always safe, whereas a fallback is a new output that has to be
// reasoned about, and in a bot that already replies selectively an unexplained silence
// is indistinguishable from it choosing not to answer.
func (g *Guard) Send(channelID, content string) (*discord.Message, bool) {
	return g.SendReply(channelID, content, "")
}

// SendReply is Send as a reply to message replyTo in the same channel; "" is a plain send.
// The replied-to author is not pinged: RepliedUser is false. A reply to a message deleted in
// the meantime fails (Discord's fail_if_not_exists defaults to true and disgo cannot send
// false) and is logged; the bot stays silent, as it did on discordgo.
func (g *Guard) SendReply(channelID, content, replyTo string) (*discord.Message, bool) {
	if !g.permit(channelID, content, "send") {
		return nil, false
	}
	var ref *discord.MessageReference
	if replyTo != "" {
		mid, ok := g.id("message", replyTo)
		if !ok {
			return nil, false
		}
		ref = &discord.MessageReference{MessageID: &mid}
	}
	return g.create(channelID, "discord send failed", discord.MessageCreate{
		Content:          content,
		MessageReference: ref,
		AllowedMentions:  allowedMentions(),
	})
}

// SendEmbed posts one embed with optional rows of components. The emit gate sees every
// text field of the embed, because each is text the bot is putting in front of the
// server. Button labels are repo text and are not gated.
func (g *Guard) SendEmbed(channelID string, embed discord.Embed, rows ...discord.LayoutComponent) (*discord.Message, bool) {
	if !g.permit(channelID, embedText(embed), "send-embed") {
		return nil, false
	}
	return g.create(channelID, "discord embed send failed", discord.MessageCreate{
		Embeds:          []discord.Embed{embed},
		Components:      rows,
		AllowedMentions: allowedMentions(),
	})
}

// SendCard posts a Components V2 message: a container and anything after it. Every text
// display inside is gated. A message sent this way can never become a plain or embed
// message again (Discord keeps the flag), so only a card is edited into a card.
func (g *Guard) SendCard(channelID string, card ...discord.LayoutComponent) (*discord.Message, bool) {
	if !g.permit(channelID, componentText(card), "send-card") {
		return nil, false
	}
	return g.create(channelID, "discord card send failed", discord.MessageCreate{
		Flags:           discord.MessageFlagIsComponentsV2,
		Components:      card,
		AllowedMentions: allowedMentions(),
	})
}

func (g *Guard) create(channelID, failed string, m discord.MessageCreate) (*discord.Message, bool) {
	ch, ok := g.id("channel", channelID)
	if !ok {
		return nil, false
	}
	msg, err := g.session.CreateMessage(ch, m)
	if err != nil {
		g.log.Error(failed, "channel", channelID, "err", err)
		g.note(channelID, err)
		return nil, false
	}
	return msg, true
}

// embedText flattens every user-visible text field of an embed into one string for the
// emit gate. A field left out here is a field the gate never sees.
func embedText(e discord.Embed) string {
	var b strings.Builder
	write := func(s string) {
		if s == "" {
			return
		}
		b.WriteString(s)
		b.WriteByte('\n')
	}

	write(e.Title)
	write(e.Description)
	if e.Author != nil {
		write(e.Author.Name)
	}
	if e.Footer != nil {
		write(e.Footer.Text)
	}
	for _, f := range e.Fields {
		write(f.Name)
		write(f.Value)
	}
	return b.String()
}

// componentText flattens every text display in a V2 message for the emit gate: a
// container's, a section's, and any at the top level. Labels on buttons and selects are
// repo text and are not gated, which is the rule for embeds too.
func componentText(cs []discord.LayoutComponent) string {
	var b strings.Builder
	var walk func(c discord.Component)
	walk = func(c discord.Component) {
		switch v := c.(type) {
		case discord.TextDisplayComponent:
			if v.Content != "" {
				b.WriteString(v.Content)
				b.WriteByte('\n')
			}
		case discord.ContainerComponent:
			for _, sub := range v.Components {
				walk(sub)
			}
		case discord.SectionComponent:
			for _, sub := range v.Components {
				walk(sub)
			}
		}
	}
	for _, c := range cs {
		walk(c)
	}
	return b.String()
}

// Presence sets the bot's activity line, gated like any other text. An empty line clears
// it and needs no gate.
func (g *Guard) Presence(text string) bool {
	if g.presence == nil {
		return false
	}
	if text != "" && !g.gate.CheckEmit(text) {
		return false
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	// Watching, because everything peregrine can honestly say about itself is an observation:
	// how much it has read and how many people it knows.
	if err := g.presence.SetPresence(ctx, gateway.WithWatchingActivity(text), gateway.WithOnlineStatus(discord.OnlineStatusOnline)); err != nil {
		// Info, matching Delete and the reactions: a failed presence update is cosmetic and
		// the next tick retries.
		g.log.Info("discord presence update failed", "err", err)
		return false
	}
	return true
}

// Edit replaces a message's content, gated like a send.
func (g *Guard) Edit(channelID, messageID, content string) bool {
	if !g.permit(channelID, content, "edit") {
		return false
	}
	return g.update(channelID, messageID, "discord edit failed", discord.MessageUpdate{
		Content:         &content,
		AllowedMentions: allowedMentions(),
	})
}

// EditEmbed replaces a message's embed and its components.
//
// The components are ALWAYS sent, even when there are none: an update that leaves the
// field out keeps the old buttons, and a finished game whose buttons still press is a card
// that answers "this game is over" to everyone who tries it.
func (g *Guard) EditEmbed(channelID, messageID string, embed discord.Embed, rows ...discord.LayoutComponent) bool {
	if !g.permit(channelID, embedText(embed), "edit-embed") {
		return false
	}
	embeds := []discord.Embed{embed}
	if rows == nil {
		rows = []discord.LayoutComponent{}
	}
	return g.update(channelID, messageID, "discord embed edit failed", discord.MessageUpdate{
		Embeds:          &embeds,
		Components:      &rows,
		AllowedMentions: allowedMentions(),
	})
}

// EditCard replaces a card's components wholesale, gated on every text display.
func (g *Guard) EditCard(channelID, messageID string, card ...discord.LayoutComponent) bool {
	if !g.permit(channelID, componentText(card), "edit-card") {
		return false
	}
	flags := discord.MessageFlagIsComponentsV2
	return g.update(channelID, messageID, "discord card edit failed", discord.MessageUpdate{
		Flags:           &flags,
		Components:      &card,
		AllowedMentions: allowedMentions(),
	})
}

func (g *Guard) update(channelID, messageID, failed string, m discord.MessageUpdate) bool {
	ch, ok1 := g.id("channel", channelID)
	msg, ok2 := g.id("message", messageID)
	if !ok1 || !ok2 {
		return false
	}
	if _, err := g.session.UpdateMessage(ch, msg, m); err != nil {
		g.log.Error(failed, "channel", channelID, "message", messageID, "err", err)
		g.note(channelID, err)
		return false
	}
	return true
}

// EditCardAt is EditCard for a caller that needs the time Discord stamped on the edit:
// Quickdraw judges every shot against it. It reports the stamp and whether the edit landed.
func (g *Guard) EditCardAt(channelID, messageID string, card ...discord.LayoutComponent) (time.Time, bool) {
	if !g.permit(channelID, componentText(card), "edit-card") {
		return time.Time{}, false
	}
	ch, ok1 := g.id("channel", channelID)
	mid, ok2 := g.id("message", messageID)
	if !ok1 || !ok2 {
		return time.Time{}, false
	}
	flags := discord.MessageFlagIsComponentsV2
	msg, err := g.session.UpdateMessage(ch, mid, discord.MessageUpdate{
		Flags: &flags, Components: &card, AllowedMentions: allowedMentions(),
	})
	if err != nil {
		g.log.Error("discord card edit failed", "channel", channelID, "message", messageID, "err", err)
		g.note(channelID, err)
		return time.Time{}, false
	}
	if msg == nil || msg.EditedTimestamp == nil {
		return time.Time{}, false
	}
	return *msg.EditedTimestamp, true
}

// Delete removes a message. Not content-gated (it says nothing) and not pause-gated (the
// pause stops the bot speaking, and tidying up after itself is not speaking). A failure is
// often benign, the message having gone already, and is logged at Info.
func (g *Guard) Delete(channelID, messageID string) bool {
	if g.ignored(channelID, "delete") {
		return false
	}
	ch, ok1 := g.id("channel", channelID)
	msg, ok2 := g.id("message", messageID)
	if !ok1 || !ok2 {
		return false
	}
	if err := g.session.DeleteMessage(ch, msg); err != nil {
		g.log.Info("discord delete failed, often benign", "channel", channelID, "message", messageID, "err", err)
		return false
	}
	return true
}

// React adds the bot's reaction. A reaction is the bot saying something, so it is
// pause-gated (CheckEmit("") answers only the pause) and honours the ignore list.
func (g *Guard) React(channelID, messageID, emoji string) bool {
	if g.ignored(channelID, "react") {
		return false
	}
	if !g.gate.CheckEmit("") {
		g.log.Info("reaction suppressed", "channel", channelID)
		return false
	}
	ch, ok1 := g.id("channel", channelID)
	msg, ok2 := g.id("message", messageID)
	if !ok1 || !ok2 {
		return false
	}
	if err := g.session.AddReaction(ch, msg, emoji); err != nil {
		g.log.Info("discord reaction failed", "channel", channelID, "message", messageID, "err", err)
		g.note(channelID, err)
		return false
	}
	return true
}

// Unreact removes the bot's own reaction. Not pause-gated: taking a reaction back is how
// an emergency stop stops poking somebody.
func (g *Guard) Unreact(channelID, messageID, emoji string) bool {
	if g.ignored(channelID, "unreact") {
		return false
	}
	ch, ok1 := g.id("channel", channelID)
	msg, ok2 := g.id("message", messageID)
	if !ok1 || !ok2 {
		return false
	}
	if err := g.session.RemoveOwnReaction(ch, msg, emoji); err != nil {
		g.log.Info("discord reaction removal failed", "channel", channelID, "message", messageID, "err", err)
		return false
	}
	return true
}

// Respond answers an interaction with a message. Gated like a send: ephemeral exempts
// nothing, because "only the caller sees it" is still the bot saying it.
func (g *Guard) Respond(i *Interaction, content string, ephemeral bool) bool {
	if i == nil || !g.permit(i.ChannelID, content, "respond") {
		return false
	}
	return g.respond(i, "discord interaction response failed", discord.InteractionResponse{
		Type: discord.InteractionResponseTypeCreateMessage,
		Data: discord.MessageCreate{Content: content, Flags: ephemeralFlag(ephemeral), AllowedMentions: allowedMentions()},
	})
}

// RespondEmbed answers an interaction with an embed and optional component rows.
func (g *Guard) RespondEmbed(i *Interaction, embed discord.Embed, ephemeral bool, rows ...discord.LayoutComponent) bool {
	if i == nil || !g.permit(i.ChannelID, embedText(embed), "respond-embed") {
		return false
	}
	return g.respond(i, "discord interaction embed response failed", discord.InteractionResponse{
		Type: discord.InteractionResponseTypeCreateMessage,
		Data: discord.MessageCreate{
			Embeds: []discord.Embed{embed}, Components: rows,
			Flags: ephemeralFlag(ephemeral), AllowedMentions: allowedMentions(),
		},
	})
}

// RespondCard answers an interaction with a V2 card.
func (g *Guard) RespondCard(i *Interaction, ephemeral bool, card ...discord.LayoutComponent) bool {
	if i == nil || !g.permit(i.ChannelID, componentText(card), "respond-card") {
		return false
	}
	return g.respond(i, "discord interaction card response failed", discord.InteractionResponse{
		Type: discord.InteractionResponseTypeCreateMessage,
		Data: discord.MessageCreate{
			Components: card, Flags: discord.MessageFlagIsComponentsV2 | ephemeralFlag(ephemeral),
			AllowedMentions: allowedMentions(),
		},
	})
}

// UpdateEmbed answers a component press by replacing the message it was on.
func (g *Guard) UpdateEmbed(i *Interaction, embed discord.Embed, rows ...discord.LayoutComponent) bool {
	if i == nil || !g.permit(i.ChannelID, embedText(embed), "update-embed") {
		return false
	}
	embeds := []discord.Embed{embed}
	if rows == nil {
		rows = []discord.LayoutComponent{}
	}
	return g.respond(i, "discord component response failed", discord.InteractionResponse{
		Type: discord.InteractionResponseTypeUpdateMessage,
		Data: discord.MessageUpdate{Embeds: &embeds, Components: &rows, AllowedMentions: allowedMentions()},
	})
}

// UpdateCard answers a component press on a card by replacing the card.
func (g *Guard) UpdateCard(i *Interaction, card ...discord.LayoutComponent) bool {
	if i == nil || !g.permit(i.ChannelID, componentText(card), "update-card") {
		return false
	}
	flags := discord.MessageFlagIsComponentsV2
	return g.respond(i, "discord card update failed", discord.InteractionResponse{
		Type: discord.InteractionResponseTypeUpdateMessage,
		Data: discord.MessageUpdate{Flags: &flags, Components: &card, AllowedMentions: allowedMentions()},
	})
}

// Input is one field of a modal: Discord puts a text input's label on a label component
// around it.
type Input struct {
	Label string
	Text  discord.TextInputComponent
}

// RespondModal opens a form with one text input per entry. The title is gated: it is text
// the bot shows. Labels are repo text, like button labels.
func (g *Guard) RespondModal(i *Interaction, customID, title string, inputs ...Input) bool {
	if i == nil || len(inputs) == 0 || !g.permit(i.ChannelID, title, "respond-modal") {
		return false
	}
	rows := make([]discord.LayoutComponent, len(inputs))
	for k, in := range inputs {
		rows[k] = discord.NewLabel(in.Label, in.Text)
	}
	return g.respond(i, "discord modal response failed", discord.InteractionResponse{
		Type: discord.InteractionResponseTypeModal,
		Data: discord.ModalCreate{CustomID: customID, Title: title, Components: rows},
	})
}

// Acknowledge answers a component press with no visible change (a deferred update), for
// a press whose effect arrives by another route.
func (g *Guard) Acknowledge(i *Interaction) bool {
	if i == nil || g.ignored(i.ChannelID, "acknowledge") {
		return false
	}
	return g.respond(i, "discord acknowledge failed", discord.InteractionResponse{
		Type: discord.InteractionResponseTypeDeferredUpdateMessage,
	})
}

func (g *Guard) respond(i *Interaction, failed string, r discord.InteractionResponse) bool {
	if err := g.session.CreateInteractionResponse(i.ID, i.Token, r); err != nil {
		g.log.Error(failed, "channel", i.ChannelID, "err", err)
		return false
	}
	return true
}

func ephemeralFlag(on bool) discord.MessageFlags {
	if on {
		return discord.MessageFlagEphemeral
	}
	return 0
}

// RegisterCommands bulk-overwrites the global command list. A write rather than a send, so
// not content-gated, and here so every Discord call has one place that logs it.
func (g *Guard) RegisterCommands(appID snowflake.ID, commands []discord.ApplicationCommandCreate) bool {
	if appID == 0 {
		g.log.Error("refusing to register application commands with no application ID")
		return false
	}
	registered, err := g.session.SetGlobalCommands(appID, commands)
	if err != nil {
		g.log.Error("discord command registration failed", "err", err)
		return false
	}
	g.log.Info("application commands registered", "count", len(registered))
	return true
}

// permit is the one gate every send passes: the ignore list, then an empty-content check,
// then CheckEmit (which also answers the pause).
func (g *Guard) permit(channelID, content, op string) bool {
	if g.ignored(channelID, op) {
		return false
	}
	if content == "" {
		return false
	}
	return g.gate.CheckEmit(content)
}

func (g *Guard) ignored(channelID, op string) bool {
	if _, ok := g.ignoreChannels[channelID]; ok {
		g.log.Debug("channel is on the ignore list", "channel", channelID, "op", op)
		return true
	}
	g.mu.Lock()
	until, ok := g.refused[channelID]
	g.mu.Unlock()
	if ok && time.Now().Before(until) {
		g.log.Debug("channel refused the bot lately", "channel", channelID, "op", op)
		return true
	}
	return false
}

// Ignored reports whether channelID is on the operator's ignore list, for a caller that
// wants to skip work it could never send.
func (g *Guard) Ignored(channelID string) bool {
	_, ok := g.ignoreChannels[channelID]
	return ok
}
