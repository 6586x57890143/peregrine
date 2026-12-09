package games

import (
	"errors"
	"log"
	"math/rand/v2"
	"slices"
	"strconv"
	"time"

	"github.com/6586x57890143/skua/game"
	"github.com/6586x57890143/skua/game/mental"
	"github.com/6586x57890143/skua/game/party"
	"github.com/6586x57890143/skua/game/scramble"
)

// The pool: every game, and the one place that decides when a channel gets one it did not ask
// for.
//
// Each game used to roll for itself, so two could open over each other in one channel, and
// every game added made the bot post more. Now a busy channel gets one roll, the roll picks a
// game, and a channel holds one game at a time however it was started.

// gameMath is math's name in PEREGRINE_GAMES, /game, the pool and the engine (as its puzzle
// kind; the scramble's kind is empty).
const gameMath = "math"

// errPlaying is a start refused because another game has the channel.
var errPlaying = errors.New("another game is running in this channel")

// maxStarted bounds the per-channel cooldowns.
const maxStarted = 500

// lastStart is the last game a channel had and when it began, and the last one to end there and
// when, which may be an earlier one.
type lastStart struct {
	at    time.Time
	game  string
	ended time.Time
	over  string
}

// poolGame is one game.
type poolGame struct {
	name string
	// sub is its /game subcommand.
	sub string
	on  func() bool
	// live is whether it has the channel.
	live func(channelID string) bool
	// auto starts the game unasked, through claim, and reports whether it did. Nil for a game
	// that needs somebody to open it.
	auto func(guildID, channelID string) bool
	// ready is whether it may start unasked in this guild now; nil is always.
	ready func(guildID string) bool
}

// pool is every game this build has. A game joins by being a row here, a subcommand in
// definitions and a case in route; TestThePoolMatchesTheCommands holds them together.
func (s *Service) pool() []poolGame {
	puzzle := func(kind string) func(string, string) bool {
		return func(_, channelID string) bool { return s.startPuzzle(channelID, kind) }
	}
	games := []poolGame{
		{name: gameScramble, sub: subWordgame, on: s.scrambleOn, live: s.manager.Playing, auto: puzzle("")},
		{name: gameMath, sub: gameMath, on: s.mathOn, live: s.manager.Playing, auto: puzzle(gameMath)},
		{name: quickdrawCommandName, sub: quickdrawCommandName, on: s.quickdrawOn, live: s.quickdrawLive,
			auto: s.houseRound, ready: s.houseReady},
		{name: gameWheel, sub: wheelCommandName, on: s.wheelOn, live: s.wheelLive},
	}
	for _, p := range partyGames {
		games = append(games, poolGame{
			name: p.name, sub: p.name,
			on:   func() bool { return s.partyOn(p.name) },
			live: func(channelID string) bool { return s.partyLive(channelID) == p.name },
			auto: func(guildID, channelID string) bool {
				up, err := s.openParty(guildID, channelID, p.name)
				return up && err == nil
			},
		})
	}
	return games
}

func (s *Service) scrambleOn() bool { return s.opts.Enabled && s.manager.Available() }
func (s *Service) mathOn() bool     { return s.opts.Math }

func (s *Service) anyOn() bool {
	return slices.ContainsFunc(s.pool(), func(g poolGame) bool { return g.on() })
}

func (s *Service) quickdrawLive(channelID string) bool {
	ch, err := strconv.ParseUint(channelID, 10, 64)
	if err != nil || s.draws == nil {
		return false
	}
	if _, r := s.draws.Channel(ch); r != nil {
		return true
	}
	// A card still up is a round the engine has ended and qdFinish has not cleared yet:
	// opening now would hand it the new round's card.
	s.mu.Lock()
	defer s.mu.Unlock()
	_, carded := s.qdCards[ch]
	return carded
}

func (s *Service) wheelLive(channelID string) bool {
	if s.wheels == nil {
		return false
	}
	_, live := s.wheels.Snapshot(channelID)
	return live
}

// claim runs begin, which puts name's game live in its engine, unless another game has the
// channel. The check and the start are one step under startMu, so two games cannot both find a
// channel free; begin therefore does no I/O. A game's own rounds are its engine's to refuse,
// with its own error.
//
// startMu is taken before mu and before any engine's lock, never inside one.
func (s *Service) claim(channelID, name string, begin func() error) error {
	s.startMu.Lock()
	defer s.startMu.Unlock()
	puzzle := func(n string) bool { return n == gameScramble || n == gameMath }
	for _, g := range s.pool() {
		// The scramble and math share an engine, so either one is the other's own.
		own := g.name == name || puzzle(g.name) && puzzle(name)
		if !own && g.live(channelID) {
			return errPlaying
		}
	}
	return begin()
}

// noteStart restarts a channel's cooldown: no game starts unasked for a window after any start.
// Called once a game is really on, or was started unasked: an ante nobody could pay is not a
// game, and an unasked post that was refused must not be retried on the next message.
func (s *Service) noteStart(channelID, name string) {
	now := time.Now()
	s.mu.Lock()
	defer s.mu.Unlock()
	l := s.started[channelID]
	l.at, l.game = now, name
	s.started[channelID] = l
	if len(s.started) <= maxStarted {
		return
	}
	// Losing an entry costs at most one early or repeated game, so the oldest goes.
	oldest := ""
	for ch, l := range s.started {
		if ch != channelID && (oldest == "" || l.at.Before(s.started[oldest].at)) {
			oldest = ch
		}
	}
	delete(s.started, oldest)
}

// noteEnd records that a channel's game is over.
func (s *Service) noteEnd(channelID, name string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if l, ok := s.started[channelID]; ok { // only known channels, so the map stays bounded
		l.ended, l.over = time.Now(), name
		s.started[channelID] = l
	}
}

// AutoStart gives a busy channel a game: one roll per message, whatever the number of games.
// Chat calls it after the learn gate, so a refused message (spam) is not a roll.
func (s *Service) AutoStart(guildID, channelID string) {
	if s.counter == nil {
		return
	}
	s.mu.Lock()
	last, seen := s.started[channelID]
	s.mu.Unlock()
	if seen && time.Since(last.at) < s.opts.ActivityWindow {
		return
	}
	// The counter is another package's lock, asked outside ours.
	if s.counter.Count(channelID, s.opts.ActivityWindow) < s.opts.ActivityThreshold ||
		rand.Float64() >= s.opts.TriggerChance {
		return
	}
	if s.snapshot(guildID).Mode != ModeActivity || !s.allowed(guildID, channelID) {
		return
	}
	s.startAny(guildID, channelID)
}

// startAny starts a random game that may run here, avoiding the channel's last one when there
// is another. One try: a channel that refuses one game's post refuses them all.
func (s *Service) startAny(guildID, channelID string) {
	s.mu.Lock()
	last := s.started[channelID].game
	s.mu.Unlock()
	var ready []poolGame
	for _, g := range s.pool() {
		if g.auto != nil && g.on() && (g.ready == nil || g.ready(guildID)) {
			ready = append(ready, g)
		}
	}
	if len(ready) > 1 {
		ready = slices.DeleteFunc(ready, func(g poolGame) bool { return g.name == last })
	}
	if len(ready) == 0 {
		return
	}
	if g := ready[rand.IntN(len(ready))]; g.auto(guildID, channelID) {
		log.Printf("[GAMES] Started %s in channel %s.", g.name, channelID)
	}
}

// ---------------------------------------------------------------- puzzles

// puzzleName is the pool's name for a puzzle kind.
func puzzleName(kind string) string {
	if kind == "" {
		return gameScramble
	}
	return kind
}

// newPuzzle puts a puzzle of one kind live in the engine. word plants a scramble and is ignored
// by math.
func (s *Service) newPuzzle(channelID, kind, word string) (*scramble.Game, error) {
	if kind != gameMath {
		return s.manager.StartWord(channelID, word)
	}
	p := mental.New(nil)
	for tries := 0; s.opts.Refused != nil && tries < 20 && s.opts.Refused(strconv.Itoa(p.Answer)); tries++ {
		p = mental.New(nil)
	}
	return s.manager.StartPuzzle(channelID, scramble.Puzzle{
		Kind: gameMath, Prompt: p.Prompt, Answer: strconv.Itoa(p.Answer), Hints: p.Hints,
		Accept: func(text string) bool {
			n, ok := game.Number(text)
			return ok && n == int64(p.Answer)
		},
	})
}

// claimPuzzle is newPuzzle for a puzzle that is not the next round of a run.
func (s *Service) claimPuzzle(channelID, kind, word string) (*scramble.Game, error) {
	var g *scramble.Game
	err := s.claim(channelID, puzzleName(kind), func() error {
		var err error
		g, err = s.newPuzzle(channelID, kind, word)
		return err
	})
	if err == nil {
		s.noteStart(channelID, puzzleName(kind))
	}
	return g, err
}

// claimRun queues a run of n puzzles. Behind a live puzzle of its own kind it waits its turn;
// behind another kind it is refused, like a single puzzle would be.
func (s *Service) claimRun(channelID, kind string, n int) (int, error) {
	var queued int
	err := s.claim(channelID, puzzleName(kind), func() error {
		if now, live := s.manager.LiveKind(channelID); live && now != kind {
			return errPlaying
		}
		var err error
		queued, err = s.manager.QueueKind(channelID, kind, n)
		return err
	})
	if err == nil {
		s.noteStart(channelID, puzzleName(kind))
	}
	return queued, err
}

// startPuzzle starts one unasked puzzle and announces it. A channel between rounds of a run has
// not earned an extra one.
func (s *Service) startPuzzle(channelID, kind string) bool {
	if s.manager.Playing(channelID) {
		return false
	}
	g, err := s.claimPuzzle(channelID, kind, "")
	if err != nil {
		return false
	}
	if !s.announce(g) {
		s.manager.Abandon(channelID)
		return false
	}
	return true
}

// answerGrace is how long after a game ends a message shaped like an answer is still taken for
// one: the runners-up in a race hit enter just after the winner.
const answerGrace = 15 * time.Second

// IsAnswer reports whether a message is only an answer: a bare number typed at math or closest,
// or a code at flash. Chat does not learn those. A scramble's guess and a fuse's word are words
// somebody said, and "703" is not.
func (s *Service) IsAnswer(channelID, content string) bool {
	is := func(name string) bool {
		if name == gameMath {
			_, ok := game.Number(content)
			return ok
		}
		return party.Attempt(name, content)
	}
	if kind, live := s.manager.LiveKind(channelID); live && is(puzzleName(kind)) || is(s.partyLive(channelID)) {
		return true
	}
	s.mu.Lock()
	last := s.started[channelID]
	s.mu.Unlock()
	return time.Since(last.ended) < answerGrace && is(last.over)
}
