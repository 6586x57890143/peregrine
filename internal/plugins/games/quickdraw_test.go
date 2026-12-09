package games

import (
	"encoding/json"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/disgoorg/disgo/discord"
	"github.com/disgoorg/snowflake/v2"

	"github.com/6586x57890143/peregrine/internal/activity"
	"github.com/6586x57890143/peregrine/internal/discordguard"
	"github.com/6586x57890143/peregrine/internal/storage"
	"github.com/6586x57890143/skua/game/quickdraw"
	"github.com/6586x57890143/skua/game/scramble"
)

// ---------------------------------------------------------------- the fake's cards

type cardOp struct {
	op, messageID string
	text          string
}

func (g *fakeGuard) SendCard(_ string, card ...discord.LayoutComponent) (*discord.Message, bool) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.refuse || g.refused(cardText(card)) {
		return nil, false
	}
	g.cards = append(g.cards, cardOp{"send", "", cardText(card)})
	if g.realIDs {
		return &discord.Message{ID: snowflake.New(time.Now()) + snowflake.ID(len(g.cards))}, true
	}
	return &discord.Message{ID: id(890000 + len(g.cards))}, true
}

func (g *fakeGuard) EditCard(_, messageID string, card ...discord.LayoutComponent) bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.refuse || g.refused(cardText(card)) {
		return false
	}
	g.cards = append(g.cards, cardOp{"edit", messageID, cardText(card)})
	return true
}

func (g *fakeGuard) EditCardAt(_, messageID string, card ...discord.LayoutComponent) (time.Time, bool) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.refuse || g.refuseDraw {
		return time.Time{}, false
	}
	g.cards = append(g.cards, cardOp{"draw", messageID, cardText(card)})
	return g.stamp, true
}

func (g *fakeGuard) UpdateCard(_ *discordguard.Interaction, card ...discord.LayoutComponent) bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.refuse {
		return false
	}
	g.cards = append(g.cards, cardOp{"update", "", cardText(card)})
	return true
}

// RespondCard is recorded as a response, its text flattened, so assertions read it like any
// other answer.
func (g *fakeGuard) RespondCard(_ *discordguard.Interaction, ephemeral bool, card ...discord.LayoutComponent) bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.refuse {
		return false
	}
	g.responses = append(g.responses, response{content: cardText(card), ephemeral: ephemeral})
	return true
}

func (g *fakeGuard) lastCard() cardOp {
	g.mu.Lock()
	defer g.mu.Unlock()
	if len(g.cards) == 0 {
		return cardOp{}
	}
	return g.cards[len(g.cards)-1]
}

// cardText is every text display in a card, and every button's label and id, in order.
func cardText(card []discord.LayoutComponent) string {
	var b strings.Builder
	var walk func(c discord.Component)
	walk = func(c discord.Component) {
		switch v := c.(type) {
		case discord.ContainerComponent:
			for _, sub := range v.Components {
				walk(sub)
			}
		case discord.TextDisplayComponent:
			b.WriteString(v.Content + "\n")
		case discord.ActionRowComponent:
			for _, sub := range v.Components {
				walk(sub)
			}
		case discord.ButtonComponent:
			b.WriteString("[" + v.Label + " " + v.CustomID + "]\n")
		}
	}
	for _, c := range card {
		walk(c)
	}
	return b.String()
}

// ---------------------------------------------------------------- the rig

var qdChan = flake(900)

type qdRig struct {
	t      *testing.T
	s      *Service
	g      *fakeGuard
	ch     uint64
	opened time.Time
}

func quickdrawFixture(t *testing.T, gold map[string]int) *qdRig {
	t.Helper()
	opts := enabled()
	opts.Quickdraw = true
	s, g, _, _ := fixture(t, opts)
	if gold != nil {
		store, err := s.corpora.For(testGuild)
		if err != nil {
			t.Fatal(err)
		}
		raw, _ := json.Marshal(gold)
		if err := store.Update(func(w *storage.Writer) error {
			return w.PutBlob(storage.BlobLeaderboard, walletKey, raw)
		}); err != nil {
			t.Fatal(err)
		}
	}
	ch, _ := strconv.ParseUint(qdChan, 10, 64)
	return &qdRig{t: t, s: s, g: g, ch: ch}
}

func (r *qdRig) press(userID, customID string, at time.Time) {
	u := user(userID)
	r.s.route(&discordguard.Interaction{
		ID:        snowflake.New(at),
		At:        at,
		Type:      discord.InteractionTypeComponent,
		GuildID:   testGuild,
		ChannelID: qdChan,
		User:      u,
		Member:    &discord.Member{User: u},
		CustomID:  customID,
		MessageID: r.s.qdCards[r.ch],
	})
}

func (r *qdRig) open(host string, stake int) {
	r.t.Helper()
	r.opened = time.Now()
	i := wheelCommand(host, commandName)
	i.ChannelID, i.Sub = qdChan, quickdrawCommandName
	i.Options = options([]opt{intOpt(optStake, stake)})
	r.s.route(i)
}

// draw runs the clock to the draw, which the fake stamps at the returned time.
func (r *qdRig) draw() time.Time {
	r.t.Helper()
	stamp := time.Now().Add(-time.Second).Truncate(time.Millisecond)
	r.g.stamp = stamp.Add(-3 * time.Second) // the steady edit
	r.s.qdApply(r.ch, r.s.draws.Tick(r.ch, r.opened.Add(time.Minute)))
	r.g.stamp = stamp // the draw edit
	if _, round := r.s.draws.Channel(r.ch); round == nil || round.Phase != quickdraw.Steady {
		r.t.Fatalf("not steady after the lobby: %+v", round)
	}
	r.s.qdApply(r.ch, r.s.draws.Tick(r.ch, r.opened.Add(2*time.Minute)))
	return stamp
}

func (r *qdRig) settle() {
	r.s.qdApply(r.ch, r.s.draws.Tick(r.ch, time.Now().Add(time.Minute)))
}

func (r *qdRig) wallet() map[string]int {
	r.t.Helper()
	store, _ := r.s.corpora.For(testGuild)
	var w map[string]int
	if err := store.View(func(rd *storage.Reader) error {
		var err error
		w, err = readWallet(rd)
		return err
	}); err != nil {
		r.t.Fatal(err)
	}
	return w
}

func (r *qdRig) held() map[uint64]map[uint64]int64 {
	store, _ := r.s.corpora.For(testGuild)
	var b qdBlob
	_ = store.View(func(rd *storage.Reader) error {
		var err error
		b, err = readQD(rd)
		return err
	})
	return b.Escrow
}

func lastResponse(g *fakeGuard) response {
	rs := g.responded()
	if len(rs) == 0 {
		return response{}
	}
	return rs[len(rs)-1]
}

// ---------------------------------------------------------------- the game

// A fair round: one player fires before the draw and is out, the other fires after it and
// takes the pot. Antes leave the wallet at join, the winner's gold lands with the result,
// nothing stays held, and the week's board counts only what the round earned.
func TestQuickdrawPaysTheFirstShotAfterTheDraw(t *testing.T) {
	r := quickdrawFixture(t, map[string]int{alice: 500, bob: 500})
	r.open(alice, 100)
	if c := r.g.lastCard(); c.op != "send" || !strings.Contains(c.text, "lobby") || !strings.Contains(c.text, qdJoin) {
		t.Fatalf("lobby card: %+v", c)
	}
	r.press(bob, qdJoin, time.Now())
	if w := r.wallet(); w[alice] != 400 || w[bob] != 400 {
		t.Fatalf("antes not held at join: %v", w)
	}

	stamp := r.draw()
	if c := r.g.lastCard(); c.op != "draw" || !strings.Contains(c.text, "# draw") {
		t.Fatalf("the draw went out as %+v", c)
	}
	r.press(bob, qdFire, stamp.Add(-10*time.Millisecond))
	if got := lastResponse(r.g); !got.ephemeral || !strings.Contains(got.content, "too early") {
		t.Errorf("a false start was answered %+v", got)
	}
	r.press(alice, qdFire, stamp.Add(180*time.Millisecond))
	r.settle()

	if w := r.wallet(); w[alice] != 600 || w[bob] != 400 {
		t.Errorf("wallets after the round: %v", w)
	}
	if h := r.held(); len(h) != 0 {
		t.Errorf("antes still held after the round: %v", h)
	}
	c := r.g.lastCard()
	if c.op != "edit" || !strings.Contains(c.text, "wins") || !strings.Contains(c.text, "180 ms") ||
		!strings.Contains(c.text, "too early") || strings.Contains(c.text, qdFire) {
		t.Errorf("result card: %+v", c)
	}
	if got := r.s.board(testGuild).Golds()[alice]; got != 100 {
		t.Errorf("weekly gold %d, want the 100 the round earned", got)
	}
}

// A message is a shot at the time in its snowflake, wherever the bot's queue put it.
func TestAMessageIsAShot(t *testing.T) {
	r := quickdrawFixture(t, nil)
	r.open(alice, 0)
	r.press(bob, qdJoin, time.Now())
	stamp := r.draw()
	r.s.Play(qdChan, snowflake.New(stamp.Add(250*time.Millisecond)).String(), "bang", bob, "bob")
	r.settle()
	if c := r.g.lastCard(); !strings.Contains(c.text, "wins") || !strings.Contains(c.text, "250 ms") {
		t.Errorf("a message shot did not win: %+v", c)
	}
}

func TestAShortWalletCannotJoin(t *testing.T) {
	r := quickdrawFixture(t, map[string]int{alice: 500, bob: 50})
	r.open(alice, 100)
	r.press(bob, qdJoin, time.Now())
	if got := lastResponse(r.g); !got.ephemeral || !strings.Contains(got.content, "100 gold") {
		t.Errorf("refusal %+v", got)
	}
	if _, round := r.s.draws.Channel(r.ch); round == nil || len(round.Players) != 1 {
		t.Errorf("an unpaid seat was kept: %+v", round)
	}
	if w := r.wallet(); w[bob] != 50 {
		t.Errorf("bob's wallet moved: %v", w)
	}
}

func TestALobbyNobodyJoinsGivesTheAnteBack(t *testing.T) {
	r := quickdrawFixture(t, map[string]int{alice: 500})
	r.open(alice, 100)
	r.s.qdApply(r.ch, r.s.draws.Tick(r.ch, r.opened.Add(time.Minute)))
	if w := r.wallet(); w[alice] != 500 {
		t.Errorf("ante not returned: %v", w)
	}
	if c := r.g.lastCard(); c.op != "send" || len(r.g.deleted()) != 1 {
		t.Errorf("a lobby nobody joined left %+v up (deleted %v)", c, r.g.deleted())
	}
}

// No stamp on the draw edit means no fair judge, so the round is off and every ante comes back.
func TestAFailedDrawEditCallsItOff(t *testing.T) {
	r := quickdrawFixture(t, map[string]int{alice: 500, bob: 500})
	r.open(alice, 100)
	r.press(bob, qdJoin, time.Now())
	r.g.refuseDraw = true
	r.s.qdApply(r.ch, r.s.draws.Tick(r.ch, r.opened.Add(time.Minute)))
	r.s.qdApply(r.ch, r.s.draws.Tick(r.ch, r.opened.Add(2*time.Minute)))
	if w := r.wallet(); w[alice] != 500 || w[bob] != 500 {
		t.Errorf("antes after a failed draw: %v", w)
	}
	if _, round := r.s.draws.Channel(r.ch); round != nil {
		t.Errorf("the round outlived its failed draw")
	}
}

// Antes held when a process died come back on the next load, once.
func TestHeldAntesComeBackAfterACrash(t *testing.T) {
	r := quickdrawFixture(t, map[string]int{alice: 500})
	if err := r.s.escrow(testGuild, r.ch, 1001, 200); err != nil {
		t.Fatal(err)
	}
	if w := r.wallet(); w[alice] != 300 {
		t.Fatalf("not held: %v", w)
	}
	store, _ := r.s.corpora.For(testGuild)
	r.s.loadQuickdraw(store, testGuild)
	r.s.loadQuickdraw(store, testGuild)
	if w := r.wallet(); w[alice] != 500 {
		t.Errorf("after reload: %v, want the 200 back exactly once", w)
	}
}

// Shutting down calls a live round off and pays every ante back while REST is still open.
func TestShutdownGivesLiveAntesBack(t *testing.T) {
	r := quickdrawFixture(t, map[string]int{alice: 500, bob: 500})
	r.open(alice, 100)
	r.press(bob, qdJoin, time.Now())
	if err := r.s.Shutdown(t.Context()); err != nil {
		t.Fatal(err)
	}
	if w := r.wallet(); w[alice] != 500 || w[bob] != 500 {
		t.Errorf("antes after shutdown: %v", w)
	}
}

// A press on an old card changes nothing and is told so privately.
func TestAPressOnAnOldCardIsRefused(t *testing.T) {
	r := quickdrawFixture(t, nil)
	r.open(alice, 0)
	u := user(bob)
	r.s.route(&discordguard.Interaction{
		Type: discord.InteractionTypeComponent, GuildID: testGuild, ChannelID: qdChan,
		User: u, Member: &discord.Member{User: u}, CustomID: qdJoin, MessageID: flake(1),
	})
	if got := lastResponse(r.g); !got.ephemeral || !strings.Contains(got.content, "over") {
		t.Errorf("got %+v", got)
	}
	if _, round := r.s.draws.Channel(r.ch); len(round.Players) != 1 {
		t.Errorf("a press on an old card joined: %+v", round.Players)
	}
}

func TestQuickdrawIsOfferedOnlyWhenOn(t *testing.T) {
	find := func(defs []discord.ApplicationCommandCreate) *discord.ApplicationCommandOptionSubCommand {
		for _, d := range slashes(t, defs) {
			if d.Name != commandName {
				continue
			}
			for _, o := range d.Options {
				if sub, ok := o.(discord.ApplicationCommandOptionSubCommand); ok && sub.Name == quickdrawCommandName {
					return &sub
				}
			}
		}
		return nil
	}
	sub := find(definitions(offered{quickdraw: true}))
	if sub == nil || len(sub.Options) != 1 || sub.Options[0].OptionName() != optStake {
		t.Fatalf("quickdraw subcommand %+v", sub)
	}
	if find(definitions(offered{scramble: true, math: true, wheel: true})) != nil {
		t.Error("quickdraw offered while off")
	}
	wallet := false
	for _, d := range slashes(t, definitions(offered{quickdraw: true})) {
		wallet = wallet || d.Name == walletCommandName
	}
	if !wallet {
		t.Error("stakes come from the wallet, so /wallet must exist with quickdraw on")
	}
}

// The ante is held before the seat is taken; a join that does not land (here a full lobby)
// gives it straight back, so the wallet and the holds come out as they went in.
func TestAJoinThatDoesNotLandGivesTheAnteBack(t *testing.T) {
	r := quickdrawFixture(t, map[string]int{alice: 500, bob: 500, "1003": 500})
	r.s.draws = quickdraw.New(quickdraw.Rules{Max: 2}, nil)
	r.open(alice, 100)
	r.press(bob, qdJoin, time.Now())
	r.press("1003", qdJoin, time.Now())
	if got := lastResponse(r.g); !strings.Contains(got.content, "full") {
		t.Errorf("got %+v", got)
	}
	if w := r.wallet(); w["1003"] != 500 {
		t.Errorf("a refused join kept the ante: %v", w)
	}
	if h := r.held(); h[r.ch][1003] != 0 || h[r.ch][1001] != 100 || h[r.ch][1002] != 100 {
		t.Errorf("holds %v", h)
	}
}

// A message typed while the card still said lobby is not a shot, however late the queue hands
// it over: only what comes after Discord stamped the steady edit counts.
func TestAMessageFromTheLobbyIsNotAFalseStart(t *testing.T) {
	r := quickdrawFixture(t, map[string]int{alice: 500, bob: 500})
	r.open(alice, 100)
	r.press(bob, qdJoin, time.Now())
	stamp := r.draw()
	steady := stamp.Add(-3 * time.Second)
	r.s.Play(qdChan, snowflake.New(steady.Add(-50*time.Millisecond)).String(), "bang", bob, "bob")
	if _, round := r.s.draws.Channel(r.ch); round == nil || round.Players[1].Out {
		t.Fatalf("a lobby message put bob out: %+v", round)
	}
	r.s.Play(qdChan, snowflake.New(stamp.Add(90*time.Millisecond)).String(), "bang", bob, "bob")
	r.settle()
	if w := r.wallet(); w[bob] != 600 {
		t.Errorf("bob should have won the pot: %v", w)
	}
}

// busy is a Counter that reports every channel as having had n messages.
type busy int

func (b busy) Count(string, time.Duration) int        { return int(b) }
func (busy) Busiest(time.Duration) []activity.Channel { return nil }

func houseRig(t *testing.T, traffic int) *qdRig {
	r := quickdrawFixture(t, nil)
	r.s.counter = busy(traffic)
	r.s.opts.Enabled = false // quickdraw alone in the pool
	r.s.opts.QuickdrawAuto, r.s.opts.QuickdrawPurse = true, 50
	r.s.opts.QuickdrawCooldown, r.s.opts.ActivityWindow = 20*time.Minute, 5*time.Minute
	r.s.opts.ActivityThreshold, r.s.opts.TriggerChance = 5, 1
	return r
}

// A busy channel gets a free round nobody had to start, its winner takes the purse, and the
// cooldown keeps the next message from minting another.
func TestABusyChannelGetsAHouseRoundThatPaysItsPurse(t *testing.T) {
	r := houseRig(t, 5)
	r.opened = time.Now()
	r.s.AutoStart(testGuild, qdChan)
	c := r.g.lastCard()
	if c.op != "send" || !strings.Contains(c.text, "free to join") || !strings.Contains(c.text, "50 gold to the winner") ||
		strings.Contains(c.text, "```") {
		t.Fatalf("house lobby: %+v", c)
	}
	r.press(alice, qdJoin, time.Now())
	r.press(bob, qdJoin, time.Now())
	stamp := r.draw()
	r.press(alice, qdFire, stamp.Add(150*time.Millisecond))
	r.settle()
	if w := r.wallet(); w[alice] != 50 || w[bob] != 0 {
		t.Errorf("wallets after a house round: %v, want alice paid the purse", w)
	}
	if c := r.g.lastCard(); !strings.Contains(c.text, "purse") {
		t.Errorf("result card does not show the purse: %+v", c)
	}
	if got := r.s.board(testGuild).Golds()[alice]; got != 50 {
		t.Errorf("weekly gold %d, want the 50 purse", got)
	}

	sent := len(r.g.cards)
	r.s.AutoStart(testGuild, qdChan)
	if len(r.g.cards) != sent {
		t.Error("a second house round opened inside the cooldown")
	}
}

func TestAQuietChannelGetsNoHouseRound(t *testing.T) {
	r := houseRig(t, 4)
	r.s.AutoStart(testGuild, qdChan)
	if len(r.g.cards) != 0 {
		t.Errorf("a channel under the threshold got a round: %+v", r.g.cards)
	}
}

// No stake named is the server's default ante; a host who cannot cover it plays for the
// record rather than being refused.
func TestNoStakeNamedIsTheDefaultAnte(t *testing.T) {
	r := quickdrawFixture(t, map[string]int{alice: 500, bob: 3})
	r.s.opts.QuickdrawStake = 10
	i := wheelCommand(alice, commandName)
	i.ChannelID, i.Sub = qdChan, quickdrawCommandName
	r.s.route(i)
	if w := r.wallet(); w[alice] != 490 {
		t.Fatalf("alice's wallet %d, want the default 10 held", w[alice])
	}
	r.s.qdFinish(r.ch, r.s.draws.Abort(r.ch), false)
	if w := r.wallet(); w[alice] != 500 {
		t.Fatalf("the aborted ante did not come back: %d", w[alice])
	}

	i = wheelCommand(bob, commandName)
	i.ChannelID, i.Sub = qdChan, quickdrawCommandName
	r.s.route(i)
	if _, round := r.s.draws.Channel(r.ch); round == nil || round.Stake != 0 {
		t.Fatalf("a host short of the default got %+v, want a round for the record", round)
	}
}

// A round the engine has ended but qdFinish has not cleared still owns its card: a house round
// opened then would have its card taken and never be ticked again.
func TestNoHouseRoundWhileTheLastCardIsUp(t *testing.T) {
	r := houseRig(t, 5)
	r.s.mu.Lock()
	r.s.qdCards[r.ch] = "77"
	r.s.mu.Unlock()
	r.s.AutoStart(testGuild, qdChan)
	if len(r.g.cards) != 0 {
		t.Errorf("a house round opened over a card still being paid: %+v", r.g.cards)
	}
}

// Any round ending restarts the house cooldown, so a house lobby never lands under the result
// card of the round before it; and the cooldown is the guild's, so a second busy channel does
// not mint a second purse.
func TestAnyRoundEndingRestartsTheGuildsCooldown(t *testing.T) {
	r := houseRig(t, 5)
	r.open(alice, 0)
	r.press(bob, qdJoin, time.Now())
	stamp := r.draw()
	r.press(alice, qdFire, stamp.Add(100*time.Millisecond))
	r.settle()
	sent := len(r.g.cards)
	r.s.AutoStart(testGuild, qdChan)
	r.s.AutoStart(testGuild, flake(901))
	if len(r.g.cards) != sent {
		t.Error("a house round opened straight after a round ended")
	}
}

// A result goes after the announcement TTL, like a solved puzzle, and shows who came second.
func TestAResultIsClearedAway(t *testing.T) {
	r := quickdrawFixture(t, nil)
	r.s.manager = scramble.NewManager(nil, nil, nil, scramble.Options{AnnounceTTL: time.Nanosecond})
	r.open(alice, 0)
	r.press(bob, qdJoin, time.Now())
	stamp := r.draw()
	r.press(alice, qdFire, stamp.Add(180*time.Millisecond))
	r.press(bob, qdFire, stamp.Add(240*time.Millisecond))
	r.settle()
	if c := r.g.lastCard(); !strings.Contains(c.text, "2nd") || !strings.Contains(c.text, "240 ms") ||
		!strings.Contains(c.text, qdAgain+":0") {
		t.Errorf("result card: %+v", c)
	}
	if len(r.g.deleted()) != 0 {
		t.Error("the result went before anyone could read it")
	}
	time.Sleep(time.Millisecond)
	r.s.sweep()
	if len(r.g.deleted()) != 1 {
		t.Errorf("deleted %v, want the result card", r.g.deleted())
	}
}

// Again opens a new round at the old stake for whoever pressed it and takes the old card down.
func TestAgainOpensAnotherRound(t *testing.T) {
	r := quickdrawFixture(t, map[string]int{bob: 100})
	r.s.opts.QuickdrawStake = 10
	u := user(bob)
	press := func(customID string) {
		r.s.route(&discordguard.Interaction{Type: discord.InteractionTypeComponent, GuildID: testGuild,
			ChannelID: qdChan, User: u, Member: &discord.Member{User: u}, CustomID: customID, MessageID: "55"})
	}
	press(qdAgain + ":30")
	if _, round := r.s.draws.Channel(r.ch); round == nil || round.Stake != 30 {
		t.Fatalf("round %+v, want one at 30", round)
	}
	if d := r.g.deleted(); len(d) != 1 || d[0] != "55" {
		t.Errorf("deleted %v, want the old result", d)
	}
	press(qdAgain + ":30")
	if got := lastResponse(r.g); !got.ephemeral || !strings.Contains(got.content, "already running") {
		t.Errorf("a second press answered %+v", got)
	}
	r.s.qdFinish(r.ch, r.s.draws.Abort(r.ch), true)
	press(qdAgain + ":999999") // a forged stake is the engine's to refuse
	if _, round := r.s.draws.Channel(r.ch); round != nil {
		t.Errorf("a stake past the limit opened %+v", round)
	}
	press(qdAgain)
	if _, round := r.s.draws.Channel(r.ch); round == nil || round.Stake != 10 {
		t.Errorf("round %+v, want the default ante", round)
	}
}
