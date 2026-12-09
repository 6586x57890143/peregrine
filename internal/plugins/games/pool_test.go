package games

import (
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/disgoorg/disgo/discord"

	"github.com/6586x57890143/skua/game/party"
	"github.com/6586x57890143/skua/game/scramble"
)

// poolRig is a service with the scramble, math and quickdraw on in a channel that always
// earns a game.
func poolRig(t *testing.T) (*Service, *fakeGuard) {
	t.Helper()
	opts := enabled()
	opts.Math, opts.Quickdraw, opts.QuickdrawAuto = true, true, true
	opts.ActivityThreshold, opts.TriggerChance = 5, 1
	s, g, _, _ := fixture(t, opts)
	s.counter = busy(5)
	return s, g
}

// liveGame names the one game in a channel, failing on two.
func liveGame(t *testing.T, s *Service, channelID string) string {
	t.Helper()
	name := ""
	if kind, live := s.manager.LiveKind(channelID); live {
		name = puzzleName(kind)
	}
	if s.quickdrawLive(channelID) {
		if name != "" {
			t.Fatalf("quickdraw is running over %s", name)
		}
		name = quickdrawCommandName
	}
	return name
}

func endGame(s *Service, channelID string) {
	s.manager.Abandon(channelID)
	if s.quickdrawLive(channelID) {
		ch, _ := strconv.ParseUint(channelID, 10, 64)
		s.qdFinish(ch, s.draws.Abort(ch), true)
	}
}

// Every game gets its turn, never twice in a row.
func TestThePoolRotates(t *testing.T) {
	s, _ := poolRig(t)
	seen := map[string]int{}
	last := ""
	for range 200 {
		s.AutoStart(testGuild, qdChan)
		got := liveGame(t, s, qdChan)
		if got == "" {
			t.Fatal("a busy channel got nothing")
		}
		if got == last {
			t.Fatalf("%s came up twice in a row", got)
		}
		seen[got]++
		last = got
		endGame(s, qdChan)
	}
	if len(seen) != 3 {
		t.Errorf("200 starts used %v, want all three games", seen)
	}
}

// With one game on there is nothing else to pick, and it still runs.
func TestAPoolOfOneRepeats(t *testing.T) {
	s, _ := poolRig(t)
	s.opts.Enabled, s.opts.Quickdraw = false, false
	for range 3 {
		s.AutoStart(testGuild, qdChan)
		if got := liveGame(t, s, qdChan); got != gameMath {
			t.Fatalf("live %q, want math", got)
		}
		endGame(s, qdChan)
	}
}

func TestWhatKeepsAGameFromStarting(t *testing.T) {
	for name, change := range map[string]func(*Service){
		"a quiet channel":    func(s *Service) { s.counter = busy(4) },
		"no luck":            func(s *Service) { s.opts.TriggerChance = 0 },
		"the cooldown":       func(s *Service) { s.opts.ActivityWindow = time.Hour; s.noteStart(qdChan, gameMath) },
		"interval mode":      func(s *Service) { s.update(testGuild, func(set *settings) { set.Mode = ModeInterval }) },
		"every game off":     func(s *Service) { s.opts.Enabled, s.opts.Math, s.opts.Quickdraw = false, false, false },
		"a game in progress": func(s *Service) { _, _ = s.manager.QueueKind(qdChan, gameMath, 2) },
	} {
		s, g := poolRig(t)
		change(s)
		s.AutoStart(testGuild, qdChan)
		if len(g.posts()) != 0 || len(g.cards) != 0 {
			t.Errorf("%s did not stop a game: %v %v", name, g.posts(), g.cards)
		}
	}
}

// However many starts race, through whatever door, a channel ends up with one game.
func TestRacingStartsGiveOneGame(t *testing.T) {
	s, _ := poolRig(t)
	for range 50 {
		var wg sync.WaitGroup
		for _, start := range []func(){
			func() { s.startPuzzle(qdChan, "") },
			func() { s.startPuzzle(qdChan, gameMath) },
			func() { s.houseRound(testGuild, qdChan) },
			func() {
				i := wheelCommand(alice, commandName)
				i.ChannelID, i.Sub = qdChan, quickdrawCommandName
				s.route(i)
			},
		} {
			wg.Go(start)
		}
		wg.Wait()
		if liveGame(t, s, qdChan) == "" {
			t.Fatal("nobody won the channel")
		}
		endGame(s, qdChan)
	}
}

// A slash start over another game is refused, in both directions.
func TestOneGameAtATime(t *testing.T) {
	s, g := poolRig(t)
	run := func(sub string) response {
		i := interaction(flake(500), discord.PermissionAdministrator)
		i.GuildID, i.ChannelID, i.Sub = testGuild, qdChan, sub
		s.route(i)
		return lastResponse(g)
	}
	run(gameMath)
	for _, sub := range []string{quickdrawCommandName, subWordgame} {
		if got := run(sub); !strings.Contains(got.content, "already running") || !got.ephemeral {
			t.Errorf("%s over math answered %+v", sub, got)
		}
	}
	endGame(s, qdChan)
	run(quickdrawCommandName)
	if got := run(gameMath); !strings.Contains(got.content, "already running") {
		t.Errorf("math over quickdraw answered %+v", got)
	}
}

// The pool, /game's subcommands and the router agree on what exists.
func TestThePoolMatchesTheCommands(t *testing.T) {
	s, g := poolRig(t)
	var subs []string
	for _, def := range slashes(t, definitions(offered{scramble: true, math: true, quickdraw: true, wheel: true,
		party: []string{party.Fuse, party.Dive, party.Flash, party.Closest}})) {
		if def.Name == commandName {
			for _, o := range def.Options {
				subs = append(subs, o.OptionName())
			}
		}
	}
	for _, p := range s.pool() {
		if !slices.Contains(subs, p.sub) {
			t.Errorf("%s has no /game subcommand", p.name)
		}
		subs = slices.DeleteFunc(subs, func(sub string) bool { return sub == p.sub })
		before := len(g.responded())
		i := interaction(flake(500), discord.PermissionAdministrator)
		i.Sub = p.sub
		s.route(i)
		if len(g.responded()) == before {
			t.Errorf("/game %s is not routed", p.sub)
		}
	}
	if len(subs) != 0 {
		t.Errorf("/game offers %v, which are not in the pool", subs)
	}
}

// A math puzzle reads like the scramble, takes the answer the way people type it, and scores.
func TestMathIsPlayedLikeTheScramble(t *testing.T) {
	s, g := poolRig(t)
	live, err := s.manager.StartPuzzle("c1", scramble.Puzzle{Kind: gameMath, Prompt: "37 \u00d7 19", Answer: "703"})
	if err != nil {
		t.Fatal(err)
	}
	if !s.announce(live) {
		t.Fatal("not announced")
	}
	if post := g.posts()[0]; !strings.Contains(post, "## 37 \u00d7 19") || strings.Contains(post, "letter") ||
		strings.Contains(post, "703") {
		t.Errorf("puzzle reads %q", post)
	}
	if !s.IsAnswer("c1", "700") || s.IsAnswer("c1", "is it 700") || s.IsAnswer("c2", "700") {
		t.Error("IsAnswer wants bare numbers in the puzzle's channel, and only those")
	}
	if !s.Guess(testGuild, "c1", flake(9), "703", flake(2), "steve") {
		t.Fatal("the answer did not win")
	}
	if got := s.board(testGuild).Scores()[flake(2)]; got != 4 {
		t.Errorf("scored %d, want the full 4", got)
	}

	// The service's own puzzles, with the answer typed the long way.
	g2, err := s.claimPuzzle("c1", gameMath, "")
	if err != nil {
		t.Fatal(err)
	}
	if !s.Guess(testGuild, "c1", flake(10), "= "+g2.Word, flake(2), "steve") {
		t.Errorf("%q was not answered by %q", g2.Scrambled, g2.Word)
	}
	if !s.IsAnswer("c1", "12") {
		t.Error("a runner-up's answer just after the win would be learned")
	}
}

// What each refusal leaves behind: nothing queued, nothing on the cooldown.
func TestARefusedStartIsNotAGame(t *testing.T) {
	s, g := poolRig(t)
	i := interaction(flake(500), discord.PermissionAdministrator, countOpt(5))
	i.Sub, i.GuildID, i.ChannelID = gameMath, testGuild, qdChan
	if _, err := s.claimPuzzle(qdChan, "", ""); err != nil {
		t.Fatal(err)
	}
	s.route(i)
	if n, _ := s.manager.Gauntlet(qdChan); n != 0 || !strings.Contains(lastResponse(g).content, "already running") {
		t.Errorf("a math run over a scramble queued %d and answered %+v", n, lastResponse(g))
	}

	s, _ = poolRig(t)
	broke := interaction(flake(501), 0)
	broke.GuildID, broke.ChannelID = testGuild, qdChan
	if s.openQuickdraw(broke, 1000, true) {
		t.Fatal("an empty wallet covered 1000")
	}
	if len(s.started) != 0 {
		t.Errorf("a refused ante counts as a game: %v", s.started)
	}
}

// An answer the blocklist would drop is never asked for.
func TestNoPuzzleHasAnUnsayableAnswer(t *testing.T) {
	s, _ := poolRig(t)
	s.opts.Refused = func(answer string) bool { return len(answer)%2 == 1 }
	for range 50 {
		g, err := s.claimPuzzle("c1", gameMath, "")
		if err != nil {
			t.Fatal(err)
		}
		if len(g.Word)%2 == 1 {
			t.Fatalf("asked for %s", g.Word)
		}
		s.manager.Abandon("c1")
	}
}

// A math run advances as math.
func TestAMathRunStaysMath(t *testing.T) {
	s, g := poolRig(t)
	i := interaction(flake(500), discord.PermissionAdministrator, countOpt(2))
	i.Sub, i.GuildID, i.ChannelID = gameMath, testGuild, "c1"
	s.route(i)
	for round := 1; round <= 2; round++ {
		kind, live := s.manager.LiveKind("c1")
		if !live || kind != gameMath {
			t.Fatalf("round %d is %q, %v", round, kind, live)
		}
		if posts := g.posts(); !strings.Contains(posts[len(posts)-1], "round "+strconv.Itoa(round)+"/2") {
			t.Errorf("round %d reads %q", round, posts[len(posts)-1])
		}
		for n := range 20000 {
			if s.Guess(testGuild, "c1", flake(9), strconv.Itoa(n), flake(2), "steve") {
				break
			}
		}
		s.sweep()
	}
}

// Stopping takes live puzzles and waiting results down with it.
func TestShutdownClearsTheChannel(t *testing.T) {
	s, g := poolRig(t)
	s.startPuzzle("c1", gameMath)
	s.manager.DeleteLater("c2", "77")
	if err := s.Shutdown(t.Context()); err != nil {
		t.Fatal(err)
	}
	if d := g.deleted(); len(d) != 2 || !slices.Contains(d, "77") {
		t.Errorf("deleted %v, want the puzzle and the result", d)
	}
}

func TestTheCooldownsAreBounded(t *testing.T) {
	s, _ := poolRig(t)
	for n := range maxStarted + 50 {
		s.noteStart(flake(n), gameMath)
	}
	if len(s.started) != maxStarted {
		t.Errorf("%d channels remembered, want %d", len(s.started), maxStarted)
	}
	if _, ok := s.started[flake(maxStarted+49)]; !ok {
		t.Error("the newest start was the one forgotten")
	}
}

// The wheel's setting and its line in the panel exist only while the wheel does.
func TestTheWheelIsOutOfTheSettingsWhileOff(t *testing.T) {
	has := func(on bool) bool {
		return slices.ContainsFunc(configCommand(on).Options, func(o discord.ApplicationCommandOption) bool {
			return o.OptionName() == optGame
		})
	}
	if has(false) || !has(true) {
		t.Error("the game option does not follow the wheel")
	}
	if strings.Contains(cardText(settings{}.panel(nil, false)), "wheel") ||
		!strings.Contains(cardText(settings{}.panel(nil, true)), "wheel") {
		t.Error("the panel's wheel line does not follow the wheel")
	}
}
