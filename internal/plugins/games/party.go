package games

import (
	"context"
	"errors"
	"fmt"
	"log"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/disgoorg/disgo/discord"
	"github.com/disgoorg/snowflake/v2"

	"github.com/6586x57890143/peregrine/internal/discordguard"
	"github.com/6586x57890143/peregrine/internal/leaderboard"
	"github.com/6586x57890143/skua/game/party"
)

// The party games: fuse, dive, flash and closest, Discord half. The engine hands out one frame at
// a time and waits to hear it was shown, so everything here is: show a frame, say when.
//
// Fuse, flash and closest are typed, so they are plain messages like the puzzles. Dive is a
// button and a number that moves, so it is a card.

const (
	partyPrefix = "party"
	partyPull   = partyPrefix + ":pull"

	// partyTick is how soon after it is due a frame goes out.
	partyTick = 250 * time.Millisecond
	// maxParties bounds the rounds running at once, and with them the rooms.
	maxParties = 200
)

// partyGames is what each one's /game entry says.
var partyGames = []struct{ name, about string }{
	{party.Fuse, "Keep the word chain going before the fuse runs out"},
	{party.Dive, "Pull up as late as you dare"},
	{party.Flash, "Remember the code and type it back first"},
	{party.Closest, "Guess the number; nearest wins"},
}

// partyRoom is where a round is being shown.
type partyRoom struct{ guildID, messageID string }

func (s *Service) partyOn(name string) bool { return slices.Contains(s.opts.Party, name) }

// partyLive is the party game in a channel, or "".
func (s *Service) partyLive(channelID string) string {
	ch, err := strconv.ParseUint(channelID, 10, 64)
	if err != nil {
		return ""
	}
	return s.parties.Live(ch)
}

// openParty starts a round and shows its first frame. False with a nil error is a round that
// could not be posted.
func (s *Service) openParty(guildID, channelID, name string) (bool, error) {
	ch, err := strconv.ParseUint(channelID, 10, 64)
	if err != nil {
		return false, err
	}
	if err := s.claim(channelID, name, func() error {
		// Both under mu, so the sweep can't show a round that has no room yet.
		s.mu.Lock()
		defer s.mu.Unlock()
		if err := s.parties.Open(ch, name); err != nil {
			return err
		}
		s.rooms[ch] = partyRoom{guildID: guildID}
		return nil
	}); err != nil {
		return false, err
	}
	s.noteStart(channelID, name)
	s.partyStep(ch, time.Now())
	return s.parties.Live(ch) != "", nil
}

// handleParty is /game fuse, dive, flash or closest: anybody, where games may run.
func (s *Service) handleParty(i *discordguard.Interaction) {
	if !s.partyOn(i.Sub) {
		s.guard.Respond(i, i.Sub+" is off right now", true)
		return
	}
	if i.GuildID == "" {
		s.guard.Respond(i, i.Sub+" runs in a server", true)
		return
	}
	if !s.allowed(i.GuildID, i.ChannelID) {
		s.guard.Respond(i, "games are restricted to another channel", true)
		return
	}
	posted, err := s.openParty(i.GuildID, i.ChannelID, i.Sub)
	switch {
	case errors.Is(err, errPlaying), errors.Is(err, party.ErrBusy):
		s.guard.Respond(i, "a game is already running here", true)
	case errors.Is(err, party.ErrFull):
		s.guard.Respond(i, "too many rounds are running; try again in a minute", true)
	case err != nil:
		log.Printf("[PARTY] /%s %s: %v", commandName, i.Sub, err)
		s.guard.Respond(i, "something went wrong on peregrine's side; try again in a moment", true)
	case !posted:
		s.guard.Respond(i, "couldn't post the round here", true)
	default:
		s.guard.Respond(i, "it's up", true)
	}
}

// partySweep shows every frame that is due. Frames go to the dispatcher, so one channel's slow
// send does not hold another's clock; the engine keeps a channel's own frames in order.
func (s *Service) partySweep() {
	for _, ch := range s.parties.Channels() {
		f, ok := s.parties.Step(ch, time.Now())
		if !ok {
			continue
		}
		if s.dispatcher == nil || !s.dispatcher.Submit(func(context.Context) { s.partyShow(ch, f) }) {
			s.partyShow(ch, f)
		}
	}
}

func (s *Service) partyStep(ch uint64, now time.Time) {
	if f, ok := s.parties.Step(ch, now); ok {
		s.partyShow(ch, f)
	}
}

// sayable shows a frame, and if that was refused shows it again with nobody named. The emit gate
// reads a whole message, so one player's nickname could otherwise end the round for everybody.
func sayable(f party.Frame, show func(party.Frame) bool) bool {
	if show(f) {
		return true
	}
	if f.Last == "" && len(f.Places) == 0 {
		return false
	}
	if f.Last != "" {
		f.Last = "someone"
	}
	f.Places = slices.Clone(f.Places)
	for i := range f.Places {
		f.Places[i].Name = "someone"
	}
	return show(f)
}

// partyShow puts a frame in the channel and tells the engine when it landed.
func (s *Service) partyShow(ch uint64, f party.Frame) {
	s.mu.Lock()
	room := s.rooms[ch]
	s.mu.Unlock()
	channelID := strconv.FormatUint(ch, 10)

	if f.Over {
		s.partyFinish(ch, room, f)
		return
	}
	if !f.Fresh {
		if f.Game == party.Dive {
			// One missed number is not worth the round: the fall is timed, not drawn.
			sayable(f, func(f party.Frame) bool { return s.guard.EditCard(channelID, room.messageID, diveCard(f)...) })
		} else if !s.guard.Edit(channelID, room.messageID, partyMessage(f)) {
			s.partyDrop(ch, room) // a code that would not hide is no test of memory
			return
		}
		s.parties.Shown(ch, time.Time{}, time.Now())
		return
	}

	var msg *discord.Message
	if !sayable(f, func(f party.Frame) (ok bool) {
		if f.Game == party.Dive {
			msg, ok = s.guard.SendCard(channelID, diveCard(f)...)
		} else {
			msg, ok = s.guard.Send(channelID, partyMessage(f))
		}
		return ok && msg != nil
	}) {
		s.partyDrop(ch, room)
		return
	}
	s.mu.Lock()
	s.rooms[ch] = partyRoom{guildID: room.guildID, messageID: msg.ID.String()}
	s.mu.Unlock()
	// Discord's own stamp, because that is the clock the plays are judged on.
	s.parties.Shown(ch, msg.ID.Time(), time.Now())
	if room.messageID != "" {
		s.guard.Delete(channelID, room.messageID)
	}
}

// partyDrop ends a round that can't be shown, and takes down what there is of it.
func (s *Service) partyDrop(ch uint64, room partyRoom) {
	s.mu.Lock()
	delete(s.rooms, ch)
	s.mu.Unlock()
	s.parties.Close(ch)
	if room.messageID != "" {
		s.guard.Delete(strconv.FormatUint(ch, 10), room.messageID)
	}
}

// partyFinish scores a round and shows how it went, unless nobody played.
func (s *Service) partyFinish(ch uint64, room partyRoom, f party.Frame) {
	channelID := strconv.FormatUint(ch, 10)
	s.noteEnd(channelID, f.Game)
	s.partyScore(room.guildID, f.Places)

	if !f.Void {
		// Dive's card is where everybody is looking. The others' prompt has scrolled off under
		// the answers, so the result is a new message.
		if f.Game == party.Dive {
			if sayable(f, func(f party.Frame) bool { return s.guard.EditCard(channelID, room.messageID, diveResult(f)...) }) {
				s.manager.DeleteLater(channelID, room.messageID)
				room.messageID = ""
			}
		} else {
			sayable(f, func(f party.Frame) bool {
				msg, ok := s.guard.Send(channelID, partyResult(f))
				if ok {
					s.manager.DeleteLater(channelID, msg.ID.String())
				}
				return ok
			})
		}
	}
	s.partyDrop(ch, room)
}

// partyScore puts a round's points on the weekly board.
func (s *Service) partyScore(guildID string, places []party.Place) {
	if !slices.ContainsFunc(places, func(p party.Place) bool { return p.Points > 0 }) {
		return
	}
	board := s.board(guildID)
	if board == nil {
		log.Printf("[PARTY] No leaderboard for guild %s; a round went unscored.", guildID)
		return
	}
	for i, p := range places {
		id := strconv.FormatUint(p.User, 10)
		if i == 0 && p.Points > 0 {
			board.AddWin(id, p.Name, 0, p.Points)
		} else {
			board.AddPoints(id, p.Name, p.Points)
		}
	}
	if err := s.saveBoard(guildID); err != nil {
		log.Printf("[PARTY] failed to persist a round: %v", err)
	}
}

// partySay is a message as a play.
func (s *Service) partySay(channelID, messageID, content, authorID, name string) {
	ch, err1 := strconv.ParseUint(channelID, 10, 64)
	user, err2 := strconv.ParseUint(authorID, 10, 64)
	id, err3 := snowflake.Parse(messageID)
	// An empty message (an attachment) must not read as a press.
	if err1 != nil || err2 != nil || err3 != nil || content == "" {
		return
	}
	if s.parties.Play(ch, party.Play{User: user, Name: name, Text: content, At: id.Time()}) == party.Taken {
		s.partyStep(ch, time.Now()) // the next fragment now, not on the next tick
	}
}

// handlePartyButton is a press on pull up. The answer says nothing about the ground: whoever
// is still falling could be told.
func (s *Service) handlePartyButton(i *discordguard.Interaction) {
	ch, err1 := strconv.ParseUint(i.ChannelID, 10, 64)
	userID, name := interactionPlayer(i)
	user, err2 := strconv.ParseUint(userID, 10, 64)
	if i.CustomID != partyPull || err1 != nil || err2 != nil {
		s.guard.Acknowledge(i)
		return
	}
	s.mu.Lock()
	room := s.rooms[ch]
	s.mu.Unlock()
	if room.messageID != i.MessageID || s.parties.Live(ch) != party.Dive {
		s.guard.Respond(i, "that dive is over", true)
		return
	}
	switch s.parties.Play(ch, party.Play{User: user, Name: name, At: i.At}) {
	case party.Taken:
		s.guard.Respond(i, "you pulled up; now wait for the ground", true)
	case party.Already:
		s.guard.Respond(i, "you already pulled up", true)
	case party.Late:
		s.guard.Respond(i, "that dive is over", true)
	default:
		s.guard.Respond(i, "that one didn't count; press again", true)
	}
}

// partyMessages is every round's message, for a shutdown to take down.
func (s *Service) partyMessages() map[string]string {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := map[string]string{}
	for ch, room := range s.rooms {
		if room.messageID != "" {
			out[strconv.FormatUint(ch, 10)] = room.messageID
		}
	}
	return out
}

// ---------------------------------------------------------------- rendering

// partyMessage is a typed game in progress: the puzzles' layout, with the thing to look at as
// the header.
func partyMessage(f party.Frame) string {
	title := "✨ **" + f.Game + "** ✨"
	limit := strconv.FormatFloat(f.For.Seconds(), 'g', 3, 64) + "s"
	switch f.Game {
	case party.Fuse:
		rule := "a word with that in it, not the same person twice"
		if f.Last != "" {
			rule = leaderboard.TruncateRunes(f.Last, 32) + " has it"
		}
		return strings.Join([]string{title, "## " + strings.ToUpper(f.Prompt),
			subtext(rule, fmt.Sprintf("word %d", f.Stage), limit)}, "\n")
	case party.Flash:
		if f.Prompt == "" {
			return strings.Join([]string{title, "## type it back",
				subtext(fmt.Sprintf("code %d", f.Stage), "first one right", limit)}, "\n")
		}
		last := ""
		if f.Last != "" {
			last = leaderboard.TruncateRunes(f.Last, 32) + " got the last one"
		}
		return strings.Join([]string{title, "## " + letterEmoji(f.Prompt),
			subtext(last, fmt.Sprintf("code %d", f.Stage), "hides in "+limit)}, "\n")
	default:
		lines := []string{title, "## " + f.Prompt}
		if f.Crowd != "" {
			lines = append(lines, f.Crowd)
		}
		return strings.Join(append(lines, subtext("nearest number wins, first guess counts", limit)), "\n")
	}
}

// letterEmoji is a code as letter emoji, which do not paste back as letters. Spaced, or two in a
// row can make a flag.
func letterEmoji(code string) string {
	out := make([]string, 0, len(code))
	for _, r := range code {
		out = append(out, string(r-'A'+0x1F1E6))
	}
	return strings.Join(out, " ")
}

// partyResult is how a typed game ended.
func partyResult(f party.Frame) string {
	switch f.Game {
	case party.Fuse:
		return fmt.Sprintf("**%s** had the last word\n%s", leaderboard.TruncateRunes(f.Places[0].Name, 32),
			subtext(plural(f.Stage, "word"), earned(f.Places[0])))
	case party.Flash:
		head := "all five codes"
		if f.Answer != "" {
			head = fmt.Sprintf("nobody got **%s**", f.Answer)
		}
		if len(f.Places) == 0 {
			return head
		}
		return head + "\n" + standings(f.Places, func(p party.Place) string { return plural(int(p.Score), "code") })
	default:
		answer, _ := strconv.ParseInt(f.Answer, 10, 64)
		return fmt.Sprintf("%s: **%s**\n%s", f.Prompt, figure(answer),
			standings(f.Places, func(p party.Place) string { return figure(p.Score) }))
	}
}

// standings is the top three on a line.
func standings(places []party.Place, score func(party.Place) string) string {
	var out []string
	for i, p := range places[:min(len(places), len(medals))] {
		part := fmt.Sprintf("%s **%s** %s", place(i), leaderboard.TruncateRunes(p.Name, 16), score(p))
		if e := earned(p); e != "" {
			part += " (" + e + ")"
		}
		out = append(out, part)
	}
	return strings.Join(out, sep)
}

func earned(p party.Place) string {
	if p.Points == 0 {
		return ""
	}
	return fmt.Sprintf("+%d", p.Points)
}

// figure groups a number's thousands from five digits up, so that a year stays a year.
func figure(n int64) string {
	if n > -10000 && n < 10000 {
		return strconv.FormatInt(n, 10)
	}
	return commas(int(n))
}

// diveCard is the fall.
func diveCard(f party.Frame) []discord.LayoutComponent {
	parts := []discord.ContainerSubComponent{
		discord.NewTextDisplay("**dive**\n-# the ground is down there somewhere; last to pull up wins"),
		discord.NewTextDisplay(fmt.Sprintf("## %d km/h", f.Speed)),
	}
	if len(f.Places) > 0 {
		names := make([]string, 0, 5)
		for _, p := range f.Places[:min(len(f.Places), 5)] {
			names = append(names, leaderboard.TruncateRunes(p.Name, 16))
		}
		if more := len(f.Places) - len(names); more > 0 {
			names = append(names, fmt.Sprintf("%d more", more))
		}
		parts = append(parts, discord.NewTextDisplay(readout([][2]string{{"pulled up", strings.Join(names, ", ")}})))
	}
	parts = append(parts, discord.NewActionRow(discord.NewDangerButton("pull up", partyPull)))
	return []discord.LayoutComponent{discord.NewContainer(parts...).WithAccentColor(accentWarn)}
}

// diveResult is the landing.
func diveResult(f party.Frame) []discord.LayoutComponent {
	left := func(p party.Place) string { return fmt.Sprintf("%.2f s", float64(p.Score)/1000) }
	head, accent := "**dive** · nobody pulled up in time", accentIdle
	var facts [][2]string
	var hit []string
	for i, p := range f.Places {
		name := leaderboard.TruncateRunes(p.Name, 16)
		switch {
		case p.Out:
			if len(hit) < 5 {
				hit = append(hit, name)
			}
		case i == 0:
			accent = accentOK
			head = fmt.Sprintf("**dive** · %s wins\n%s", name, subtext(left(p)+" from the ground", earned(p)))
		case i < 3:
			facts = append(facts, [2]string{[]string{"2nd", "3rd"}[i-1], strings.TrimSpace(name + ", " + left(p) + " " + earned(p))})
		}
	}
	if len(hit) > 0 {
		facts = append(facts, [2]string{"too late", strings.Join(hit, ", ")})
	}
	parts := []discord.ContainerSubComponent{discord.NewTextDisplay(head)}
	if len(facts) > 0 {
		parts = append(parts, discord.NewTextDisplay(readout(facts)))
	}
	return []discord.LayoutComponent{discord.NewContainer(parts...).WithAccentColor(accent)}
}
