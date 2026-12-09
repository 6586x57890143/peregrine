package games

import (
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/disgoorg/disgo/discord"
	"github.com/disgoorg/snowflake/v2"

	"github.com/6586x57890143/peregrine/internal/discordguard"
	"github.com/6586x57890143/peregrine/internal/safety"
	"github.com/6586x57890143/skua/game/party"
)

// partyRig is one party game in qdChan, played against a clock the test owns: frames carry real
// snowflakes, and the test steps the engine at whatever time it likes.
type partyRig struct {
	t  *testing.T
	s  *Service
	g  *fakeGuard
	ch uint64
}

func openPartyRig(t *testing.T, name string) *partyRig {
	t.Helper()
	opts := enabled()
	opts.Party = []string{party.Fuse, party.Dive, party.Flash, party.Closest}
	s, g, _, _ := fixture(t, opts)
	g.realIDs = true
	ch, _ := strconv.ParseUint(qdChan, 10, 64)
	r := &partyRig{t: t, s: s, g: g, ch: ch}
	i := interaction(alice, 0)
	i.GuildID, i.ChannelID, i.Sub = testGuild, qdChan, name
	s.route(i)
	if got := lastResponse(g); !got.ephemeral || s.partyLive(qdChan) != name {
		t.Fatalf("/game %s answered %+v, live %q", name, got, s.partyLive(qdChan))
	}
	return r
}

func (r *partyRig) say(user, text string, at time.Time) {
	r.s.Play(qdChan, snowflake.New(at).String(), text, user, "name"+user)
}

func (r *partyRig) press(user string, at time.Time) response {
	u := discord.User{ID: snowflake.MustParse(user), Username: "user" + user}
	r.s.mu.Lock()
	msg := r.s.rooms[r.ch].messageID
	r.s.mu.Unlock()
	r.s.route(&discordguard.Interaction{Type: discord.InteractionTypeComponent, GuildID: testGuild, ChannelID: qdChan,
		User: u, Member: &discord.Member{User: u}, CustomID: partyPull, MessageID: msg, At: at})
	return lastResponse(r.g)
}

// finish runs the clock out.
func (r *partyRig) finish() {
	r.t.Helper()
	for n := 1; r.s.partyLive(qdChan) != ""; n++ {
		if n > 50 {
			r.t.Fatal("the round never ended")
		}
		r.s.partyStep(r.ch, time.Now().Add(time.Duration(n)*time.Minute))
	}
	if len(r.s.rooms) != 0 {
		r.t.Errorf("rooms left: %v", r.s.rooms)
	}
}

func (r *partyRig) points(user string) int { return r.s.board(testGuild).Scores()[user] }

// A round nobody plays leaves nothing behind, whichever game it is.
func TestAPartyNobodyJoinsIsDeleted(t *testing.T) {
	for _, p := range partyGames {
		r := openPartyRig(t, p.name)
		up := len(r.g.posts()) + len(r.g.cards)
		if up != 1 {
			t.Fatalf("%s put %d messages up", p.name, up)
		}
		r.finish()
		if len(r.g.posts()) > 1 || len(r.g.deleted()) != 1 {
			t.Errorf("%s left %v up, deleted %v", p.name, r.g.posts(), r.g.deleted())
		}
		if len(r.s.manager.Drain()) != 0 {
			t.Errorf("%s left a result waiting", p.name)
		}
	}
}

func TestClosestIsPlayedAndScored(t *testing.T) {
	r := openPartyRig(t, party.Closest)
	now := time.Now().Add(time.Second)
	r.say(alice, "1", now)
	r.say(bob, "999,999,999", now)
	if !r.s.IsAnswer(qdChan, "55") || r.s.IsAnswer(qdChan, "maybe 55") {
		t.Error("guesses are not learned, and talk is")
	}
	r.finish()
	if r.points(alice) < 3 || r.points(bob) != 1 {
		t.Errorf("points %d and %d, want the nearer to win", r.points(alice), r.points(bob))
	}
	posts := r.g.posts()
	if last := posts[len(posts)-1]; !strings.Contains(last, medals[0]) || !strings.Contains(last, "999,999,999") {
		t.Errorf("result reads %q", last)
	}
	if !r.s.IsAnswer(qdChan, "55") {
		t.Error("a guess a second too late would be learned")
	}
	if d := r.s.manager.Drain(); len(d) != 1 || len(r.g.deleted()) != 1 {
		t.Errorf("waiting %v, deleted %v; want the result waiting and the prompt gone", d, r.g.deleted())
	}
}

func TestFuseMovesOnAWord(t *testing.T) {
	opts := enabled()
	opts.Party = []string{party.Fuse}
	s, g, _, _ := fixture(t, opts)
	g.realIDs = true
	// The fragments in order from the first, so the test can know a word.
	n := -1
	s.parties = party.NewHost(1, func(int) int { n++; return n })
	ch, _ := strconv.ParseUint(qdChan, 10, 64)
	r := &partyRig{t: t, s: s, g: g, ch: ch}
	if up, err := s.openParty(testGuild, qdChan, party.Fuse); !up || err != nil {
		t.Fatal(up, err)
	}
	if !strings.Contains(g.posts()[0], "## ACC") {
		t.Fatalf("first fragment: %q", g.posts()[0])
	}
	now := time.Now().Add(time.Second)
	r.say(alice, "no accent", now)
	if len(g.posts()) != 1 {
		t.Fatal("chat moved the fuse")
	}
	r.say(alice, "Accent", now)
	if posts := g.posts(); len(posts) != 2 || !strings.Contains(posts[1], "name") || len(g.deleted()) != 1 {
		t.Errorf("after a word: %v, deleted %v", posts, g.deleted())
	}
	r.finish()
	if r.points(alice) != 0 {
		t.Error("playing alone scored")
	}
}

func TestDiveIsOneCard(t *testing.T) {
	r := openPartyRig(t, party.Dive)
	start := time.Now()
	first, second := r.press(alice, start.Add(2*time.Second)), r.press(alice, start.Add(3*time.Second))
	if !first.ephemeral || !second.ephemeral || first == second {
		t.Errorf("presses answered %+v and %+v", first, second)
	}
	r.press(bob, start.Add(4*time.Second))
	r.s.partyStep(r.ch, start.Add(5*time.Second))
	if c := r.g.lastCard(); c.op != "edit" || !strings.Contains(c.text, "km/h") || !strings.Contains(c.text, "user") {
		t.Errorf("mid-dive card %+v", c)
	}
	r.finish()
	if c := r.g.lastCard(); c.op != "edit" || !strings.Contains(c.text, "user") || strings.Contains(c.text, partyPull) {
		t.Errorf("result card %+v", c)
	}
	if r.points(bob) != 4 || r.points(alice) != 2 {
		t.Errorf("points %d and %d", r.points(bob), r.points(alice))
	}
	if len(r.g.deleted()) != 0 || len(r.s.manager.Drain()) != 1 {
		t.Error("the result card should be up and waiting to go")
	}
	before := len(r.g.responded())
	r.press(alice, time.Now())
	if len(r.g.responded()) != before+1 {
		t.Error("a press after the end went unanswered")
	}
}

func TestFlashHidesItsCode(t *testing.T) {
	r := openPartyRig(t, party.Flash)
	first := r.g.posts()[0]
	code := ""
	for _, c := range first {
		if c >= 0x1F1E6 && c <= 0x1F1FF {
			code += string(c - 0x1F1E6 + 'A')
		}
	}
	if len(code) != 5 || strings.Contains(first, code) {
		t.Fatalf("code %q in %q", code, first)
	}
	later := time.Now().Add(4 * time.Second)
	r.s.partyStep(r.ch, later)
	for _, text := range r.g.edits() {
		if strings.ContainsFunc(text, func(c rune) bool { return c >= 0x1F1E6 && c <= 0x1F1FF }) {
			t.Errorf("still showing: %q", text)
		}
	}
	if len(r.g.edits()) != 1 {
		t.Fatalf("edits %v, want the code hidden", r.g.edits())
	}
	r.say(alice, strings.ToLower(code), time.Now().Add(time.Second))
	r.s.partyStep(r.ch, time.Now().Add(3*time.Second))
	if posts := r.g.posts(); len(posts) != 2 || !strings.Contains(posts[1], "name") {
		t.Errorf("after the right code: %v", posts)
	}
	if !r.s.IsAnswer(qdChan, "bcdfh") || r.s.IsAnswer(qdChan, "hello") {
		t.Error("codes are not learned, and words are")
	}

	// A code that will not hide ends the round rather than testing nobody's memory.
	r = openPartyRig(t, party.Flash)
	r.g.refuse = true
	r.s.partyStep(r.ch, later)
	if r.s.partyLive(qdChan) != "" || len(r.s.rooms) != 0 {
		t.Error("the round outlived its card")
	}
}

// A round that can't be posted is refused and leaves the channel free.
func TestAPartyThatCannotBePosted(t *testing.T) {
	opts := enabled()
	opts.Party = []string{party.Fuse}
	s, g, _, _ := fixture(t, opts)
	g.refuse = true
	if up, err := s.openParty(testGuild, qdChan, party.Fuse); up || err != nil {
		t.Errorf("posted %v, %v", up, err)
	}
	if s.partyLive(qdChan) != "" || len(s.rooms) != 0 {
		t.Error("an unposted round holds the channel")
	}
}

// Shutdown takes a live round's message with it.
func TestShutdownTakesAPartyDown(t *testing.T) {
	r := openPartyRig(t, party.Fuse)
	if err := r.s.Shutdown(t.Context()); err != nil {
		t.Fatal(err)
	}
	if len(r.g.deleted()) != 1 {
		t.Errorf("deleted %v", r.g.deleted())
	}
}

// Everything the games post gets past the gate that every post goes through. A crowd is the one
// to worry about: it is mostly emoji, which is what spam looks like.
func TestWhatPartiesPostIsSayable(t *testing.T) {
	gate := safety.NewGate(nil, nil, false)
	refused := 0
	for range 300 {
		for _, p := range partyGames {
			host := party.NewHost(1, nil)
			if err := host.Open(1, p.name); err != nil {
				t.Fatal(err)
			}
			f, _ := host.Step(1, time.Now())
			if f.Game == party.Dive {
				continue
			}
			text := partyMessage(f)
			if len([]rune(text)) > 2000 {
				t.Fatalf("%s is too long to send", p.name)
			}
			if v := gate.CheckEmit(text); !v.Allowed {
				refused++
				t.Logf("%s: %s\n%s", p.name, v.Reason, text)
			}
		}
	}
	if refused > 0 {
		t.Errorf("the gate refused %d prompts", refused)
	}
}

func TestFigure(t *testing.T) {
	for n, want := range map[int64]string{1969: "1969", 42195: "42,195", -5: "-5", -12345: "-12,345"} {
		if got := figure(n); got != want {
			t.Errorf("%d reads %s", n, got)
		}
	}
}

// Every party game is in the pool and starts itself.
func TestPartiesAreInThePool(t *testing.T) {
	s, g := poolRig(t)
	g.realIDs = true
	s.opts.Enabled, s.opts.Math, s.opts.Quickdraw = false, false, false
	s.opts.Party = []string{party.Fuse, party.Dive, party.Flash, party.Closest}
	ch, _ := strconv.ParseUint(qdChan, 10, 64)
	var seen []string
	for range 100 {
		s.AutoStart(testGuild, qdChan)
		live := s.partyLive(qdChan)
		if live == "" {
			t.Fatal("a busy channel got nothing")
		}
		if !slices.Contains(seen, live) {
			seen = append(seen, live)
		}
		if _, err := s.claimPuzzle(qdChan, gameMath, ""); err == nil {
			t.Fatal("math started over a party game")
		}
		s.partyDrop(ch, s.rooms[ch])
	}
	if len(seen) != 4 {
		t.Errorf("100 starts used %v", seen)
	}
}

// A nickname the gate refuses costs its owner their name, not everybody the round.
func TestABadNicknameDoesNotEndTheRound(t *testing.T) {
	r := openPartyRig(t, party.Closest)
	r.g.refuseText = "name" + alice
	now := time.Now().Add(time.Second)
	r.say(alice, "1", now)
	r.say(bob, "999,999,999", now)
	r.finish()
	if posts := r.g.posts(); len(posts) != 2 || !strings.Contains(posts[1], "999,999,999") {
		t.Errorf("posts %v, want the result without names", posts)
	}

	r = openPartyRig(t, party.Dive)
	r.g.refuseText = "user" + alice
	r.press(alice, time.Now().Add(2*time.Second))
	r.finish()
	if len(r.g.deleted()) != 0 || r.g.lastCard().op != "edit" {
		t.Errorf("the result card went: %+v, deleted %v", r.g.lastCard(), r.g.deleted())
	}
}

// Winning is a streak; somebody else's second place does not end it.
func TestARunnerUpDoesNotEndAStreak(t *testing.T) {
	r := openPartyRig(t, party.Fuse)
	a, _ := strconv.ParseUint(alice, 10, 64)
	b, _ := strconv.ParseUint(bob, 10, 64)
	for range 3 {
		r.s.partyScore(testGuild, []party.Place{{User: a, Name: "a", Points: 4}, {User: b, Name: "b", Points: 2}})
	}
	e, ok := r.s.board(testGuild).Streak()
	if !ok || e.UserID != alice || e.Streak != 3 || r.points(bob) != 6 {
		t.Errorf("streak %+v (%v), bob has %d", e, ok, r.points(bob))
	}
}
