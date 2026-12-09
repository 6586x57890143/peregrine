// Package games is the Discord half of the word games: announcing puzzles, deleting them,
// recording wins, and the two bang commands.
//
// skua/game/scramble owns the game itself and performs no I/O at all: it returns what should
// be said or deleted and this package sends it through the guard. That split is what stops
// a word-game announcement skipping mention suppression or the emit gate, and it is what
// makes the whole game testable without a gateway connection.
//
// # One sweep, not a goroutine per game
//
// Every started game used to spawn up to three goroutines: one to expire it after 60
// seconds and one per announcement to delete it 30 seconds later. None took a context, so
// after shutdown they woke against a closed session and logged failures for a bot that had
// stopped, and the count was bounded only by how often people played. Manager.Expired and
// Manager.DueDeletions are swept by one core.RunLoop here, which makes the sweep
// panic-isolated and context-bound for free.
package games

import (
	"context"
	"errors"
	"fmt"
	"log"
	"log/slog"
	"slices"
	"strconv"
	"sync"
	"time"

	"github.com/6586x57890143/peregrine/internal/discordguard"
	"github.com/disgoorg/disgo/bot"
	"github.com/disgoorg/disgo/discord"
	"github.com/disgoorg/snowflake/v2"

	"github.com/6586x57890143/peregrine/internal/channels"
	"github.com/6586x57890143/peregrine/internal/core"
	"github.com/6586x57890143/peregrine/internal/names"
	"github.com/6586x57890143/peregrine/internal/storage"
	"github.com/6586x57890143/skua/game/party"
	"github.com/6586x57890143/skua/game/quickdraw"
	"github.com/6586x57890143/skua/game/scramble"
	"github.com/6586x57890143/skua/game/wheel"
)

// Guard is the send chokepoint.
//
// It names disgo's Message because that is what discordguard returns, and Go requires
// exact type identity on an interface method's results: a local shape would have bought a
// smaller import in exchange for an adapter whose only job was copying an ID.
type Guard interface {
	Send(channelID, content string) (*discord.Message, bool)
	SendEmbed(channelID string, embed discord.Embed,
		components ...discord.LayoutComponent) (*discord.Message, bool)
	Edit(channelID, messageID, content string) bool
	Delete(channelID, messageID string) bool

	// The interaction half, M26. Respond is a gated send like every other method here;
	// RegisterCommands is a write routed through the guard so it is logged and has one home.
	Respond(i *discordguard.Interaction, content string, ephemeral bool) bool
	RegisterCommands(appID snowflake.ID, commands []discord.ApplicationCommandCreate) bool

	// The component half, M32. RespondEmbed answers /leaderboard with buttons attached and
	// UpdateEmbed replaces that message when one is pressed; both are gated sends, because
	// the board they carry is built from Discord nicknames.
	RespondEmbed(i *discordguard.Interaction, embed discord.Embed,
		ephemeral bool, components ...discord.LayoutComponent) bool
	UpdateEmbed(i *discordguard.Interaction, embed discord.Embed,
		components ...discord.LayoutComponent) bool

	// The wheel's half, M35. EditEmbed repaints a card nobody pressed, which is how a turn
	// timing out reaches it; RespondModal opens the form a letter or a solve is typed into.
	EditEmbed(channelID, messageID string, embed discord.Embed,
		components ...discord.LayoutComponent) bool
	RespondModal(i *discordguard.Interaction, customID, title string, inputs ...discordguard.Input) bool
	Acknowledge(i *discordguard.Interaction) bool

	// Components V2 cards, for quickdraw. EditCardAt reports the time Discord stamped on the
	// edit, which every shot is judged against.
	SendCard(channelID string, card ...discord.LayoutComponent) (*discord.Message, bool)
	EditCard(channelID, messageID string, card ...discord.LayoutComponent) bool
	EditCardAt(channelID, messageID string, card ...discord.LayoutComponent) (time.Time, bool)
	UpdateCard(i *discordguard.Interaction, card ...discord.LayoutComponent) bool
	RespondCard(i *discordguard.Interaction, ephemeral bool, card ...discord.LayoutComponent) bool
}

// Counter is the activity the service reads: where it is busy, for interval mode, and how
// busy one channel has been, for moving a wheel card to where people are looking.
// *activity.Tracker satisfies it.
type Counter interface {
	channels.Counter
	Count(channelID string, window time.Duration) int
}

// Mode selects how puzzles start.
type Mode string

const (
	// ModeActivity starts a puzzle when a channel is busy, which reads as participation.
	ModeActivity Mode = "activity"

	// ModeInterval starts one on a timer, which reads as noise, and is why activity is the
	// default.
	ModeInterval Mode = "interval"
)

// Options are the dials.
type Options struct {
	Enabled bool
	Mode    Mode

	// Learning is the per-guild learn list /peregrine-config edits; nil leaves the command
	// unregistered.
	Learning LearnChannels

	// Interval paces ModeInterval. It is a core.Loop's period now, which is what makes the
	// setting mean what its name says: it used to pace the AUTONOMOUS POSTER, so
	// PEREGRINE_WORDGAME_INTERVAL controlled how often the bot said something that was not
	// a word game (SPEC.md section 8, finding 30).
	Interval time.Duration

	// LeaderboardTick is how often the week boundary is checked. Any interval short of a
	// week works, because the check compares boundaries and is idempotent: it catches up
	// rather than having to be observed at the moment the week turns, which is what the NTP
	// version got wrong (finding 17).
	LeaderboardTick time.Duration

	// SweepTick is how often expired games and due deletions are collected. The resolution
	// of a game's timeout is therefore this, so a puzzle can outlive its deadline by up to
	// one tick, which is invisible.
	SweepTick time.Duration

	// ActiveChannelWindow is how recent traffic must be for interval mode to consider a
	// channel worth posting in.
	ActiveChannelWindow time.Duration

	// AllowChannels restricts where puzzles may run: the activity trigger, interval mode
	// and both operator commands. Empty means anywhere, because an operator who has not
	// said where games belong has not said no.
	//
	// It defaults to the autonomous-post allowlist in cmd/bot, since an operator who has
	// said "only speak unprompted in these channels" has said it about this too, and that
	// list is all interval mode had before PEREGRINE_WORDGAME_CHANNELS existed.
	AllowChannels []string

	// AdminUserIDs may each run !wordgame. Empty refuses everyone who is not a guild administrator.
	AdminUserIDs []string

	// Wheel turns on /wheel and /wallet, M35. Separate from Enabled because the wheel is a
	// separate game: an operator who switched the scramble off has said nothing about it.
	Wheel bool

	// WheelRepostAfter is how many messages of conversation move the card to the bottom of
	// the channel. Zero takes the default.
	WheelRepostAfter int

	// WheelAssetURL is where the wheel's banner images are served from, ending in a slash.
	// Empty means the card has no image.
	WheelAssetURL string

	// PointsBase is what a puzzle solved with no hints showing is worth, and every delivered
	// rung of the hint ladder takes one off that.
	//
	// Config refuses a base at or below the rung count, naming both, because a ladder that can
	// reach zero means its bottom rungs are free and the wait-or-guess decision the ladder
	// exists to create does not exist. Same shape as the HINT_AFTER/TIMEOUT check next to it.
	PointsBase int

	// Math turns on /game math.
	Math bool
	// Party is which of fuse, dive, flash and closest are on.
	Party []string
	// Refused reports whether the blocklist would drop a message. A puzzle whose answer it drops
	// can't be won: the normalizer reads digits as letters, so "480" can match a word rule. Nil
	// refuses nothing.
	Refused func(text string) bool

	// Quickdraw turns on /game quickdraw.
	Quickdraw bool
	// QuickdrawStake is the ante when /game quickdraw names none (lowered to 0 for a host
	// who cannot cover it, so the command never refuses for a default nobody chose).
	QuickdrawStake int64
	// QuickdrawAuto lets the pool open free house rounds, with QuickdrawPurse for the winner, at
	// most one per server per QuickdrawCooldown.
	QuickdrawAuto     bool
	QuickdrawPurse    int64
	QuickdrawCooldown time.Duration

	// When a channel has earned a game nobody asked for: ActivityThreshold messages in
	// ActivityWindow, then TriggerChance a message, and none within ActivityWindow of the
	// channel's last game.
	ActivityWindow    time.Duration
	ActivityThreshold int
	TriggerChance     float64
}

// Service is the feature.
type Service struct {
	// corpora is the SET, because a weekly board and a set of word-game settings belong to
	// one server: two guilds sharing a leaderboard means people competing with strangers they
	// cannot see, and M30's settings command would have let an admin in one server rebind
	// another server's channels.
	corpora  *storage.Set
	guard    Guard
	manager  *scramble.Manager
	wheels   *wheel.Manager
	counter  Counter
	resolver channels.Resolver
	opts     Options

	// members resolves a display name, and this package owns that question as of M32 because
	// it is the only package that asks it: !leaderboard used to be handed a resolver by chat,
	// which meant the reactor carried a member cache for one closure it passed downwards. The
	// GLOBAL board is what makes it awkward to keep there, since it ranks people who are not
	// in the caller's guild at all. Nil falls back to the state cache and a User lookup, which
	// is what the tests use.
	members names.Session

	loops       sync.WaitGroup
	cancelLoops context.CancelFunc
	logger      *slog.Logger

	// The per-guild boards, settings and interval clocks, in state.go. Behind a mutex because
	// the sweep reads them on a ticker and an interaction writes them.
	mu     sync.Mutex
	guilds map[string]*guildState

	// The slash command's two dependencies, both filled in by Init from core.Deps. Nil in
	// tests that do not exercise it, which every path here tolerates: a service that needed a
	// gateway to be testable would be the shape the engine exists to avoid.
	client     *bot.Client
	dispatcher *core.Dispatcher

	// startMu makes "is this channel free" and "start a game in it" one step (claim). started,
	// under mu, is each channel's last game, for the cooldown and for not repeating it.
	startMu sync.Mutex
	started map[string]lastStart

	// parties runs fuse, dive, flash and closest; rooms, under mu, is where each round is being
	// shown, and holds exactly the channels parties does.
	parties *party.Host
	rooms   map[uint64]partyRoom

	// The wheel's per-channel bookkeeping, under mu, both bounded by the live matches because
	// every exit from a match goes through finishWheel or the abandon path, which delete both.
	// wheelPostedAt is when the current card went up, for the repost decision; wheelPaintFails
	// counts consecutive failed repaints.
	wheelPostedAt   map[string]time.Time
	wheelPaintFails map[string]int

	// Quickdraw: the engine, each live round's card and its players' names. Both maps hold
	// only channels with a live round, which the engine caps (Rules.Channels).
	draws    *quickdraw.Engine
	qdCards  map[uint64]string
	qdNames  map[uint64]map[uint64]string
	qdSteady map[uint64]time.Time // when Discord stamped each round's steady edit
	qdAuto   map[uint64]time.Time // by guild: the last house round or round end, for the cooldown
}

// New builds the service.
func New(corpora *storage.Set, guard Guard, manager *scramble.Manager, wheels *wheel.Manager,
	counter Counter, resolver channels.Resolver, members names.Session,
	opts Options) *Service {
	return &Service{
		corpora: corpora, guard: guard, manager: manager, wheels: wheels,
		counter: counter, resolver: resolver, members: members, opts: opts,
		guilds:          map[string]*guildState{},
		started:         map[string]lastStart{},
		parties:         party.NewHost(maxParties, nil),
		rooms:           map[uint64]partyRoom{},
		wheelPostedAt:   map[string]time.Time{},
		wheelPaintFails: map[string]int{},
		draws:           quickdraw.New(quickdraw.Rules{}, nil),
		qdCards:         map[uint64]string{},
		qdNames:         map[uint64]map[uint64]string{},
		qdSteady:        map[uint64]time.Time{},
		qdAuto:          map[uint64]time.Time{},
	}
}

func (s *Service) Name() string { return "games" }

// Init loads the leaderboard.
//
// A load failure starts a fresh board rather than failing startup, but it is the one place
// this package tolerates data loss reluctantly: a week of wins is not re-derivable from
// anything, unlike the corpus.
func (s *Service) Init(deps core.Deps) error {
	s.logger = deps.Logger
	s.client = deps.Client
	s.dispatcher = deps.Dispatcher

	// Registered HERE rather than in Start, for the reason chat.Init states about its own
	// handlers: disgo begins dispatching inside OpenGateway, which happens between
	// Init and Start, so a handler registered in Start drops everything that arrived in that
	// window. For an interaction that means a command that silently never answers.
	if s.client != nil {
		s.client.AddEventListeners(bot.NewListenerFunc(s.onInteraction))
	}

	// Warmed for the guilds that already have a corpus, and lazily loaded for any that turn
	// up later. Init runs before the gateway is open, so this list is what is on disk rather
	// than what the bot is currently in, which is the right list anyway: a guild with no
	// corpus has no board to load.
	for _, guildID := range s.corpora.Guilds() {
		if _, err := s.state(guildID); err != nil {
			log.Printf("[WARN] Failed to load word-game state for guild %s: %v", guildID, err)
		}
	}
	log.Println("[INFO] Leaderboards loaded.")
	return nil
}

// Start launches the sweep, the weekly reset check and, in interval mode, the poster.
func (s *Service) Start(ctx context.Context) error {
	loopCtx, cancel := context.WithCancel(ctx)
	s.cancelLoops = cancel

	loops := []core.Loop{{
		Name:  "leaderboard-reset",
		Every: s.opts.LeaderboardTick,
		// Immediate, which the NTP version could not usefully be: it only returned true
		// inside one hour on Monday, so a startup check almost always answered no.
		// Comparing week boundaries makes a check at startup the useful one, because that is
		// when a bot returning from downtime notices the week turned while it was off.
		Immediate: true,
		Fn:        func(context.Context) { s.maybeReset() },
	}}

	// Any game, not only the puzzles: this is also what clears finished games' cards away.
	if s.anyOn() {
		loops = append(loops, core.Loop{
			Name:  "games-sweep",
			Every: s.opts.SweepTick,
			Fn: func(context.Context) {
				s.sweep()
				s.maybeInterval()
			},
		})
	}

	if s.quickdrawOn() {
		loops = append(loops, core.Loop{
			Name:  "quickdraw-sweep",
			Every: quickdrawTick,
			Fn:    func(context.Context) { s.quickdrawSweep() },
		})
	}

	if len(s.opts.Party) > 0 {
		loops = append(loops, core.Loop{
			Name:  "party-sweep",
			Every: partyTick,
			Fn:    func(context.Context) { s.partySweep() },
		})
	}

	if s.wheelOn() {
		loops = append(loops, core.Loop{
			Name:  "wheel-sweep",
			Every: wheelSweepTick,
			Fn:    func(context.Context) { s.wheelSweep() },
		})
	}

	for _, l := range loops {
		core.RunLoop(loopCtx, &s.loops, s.logger, l)
	}

	// After READY, because it is a REST call and this is the first moment the bot's own
	// application ID is knowable. Registration is idempotent and the set is a bulk overwrite,
	// so doing it on every startup is how a renamed or removed command stops being visible.
	//
	// UNCONDITIONAL as of M32, because /leaderboard is not part of the word-game feature: its
	// chat half reads the stats bucket, which is populated whether or not puzzles run, and
	// !leaderboard has never been gated on the flag. definitions filters out the two commands
	// that ARE the feature, so turning games off removes them from every client rather than
	// leaving a command whose only answer is a refusal.
	s.registerCommands()
	return nil
}

// Shutdown stops the loops, waits for them, and saves the board.
//
// The save lands here rather than in cmd/bot, which is what puts it strictly before the
// store closes: the registry shuts services down in reverse start order and cmd/bot closes
// the corpus after that returns.
func (s *Service) Shutdown(ctx context.Context) error {
	if s.cancelLoops != nil {
		s.cancelLoops()
	}
	done := make(chan struct{})
	go func() {
		s.loops.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-ctx.Done():
		log.Println("[WARN] Word-game loops still running at the shutdown deadline.")
	}

	// A round does not outlive the process: every live one is called off and its antes go
	// back now, while REST is still open, rather than as a refund on the next load.
	s.mu.Lock()
	live := make([]uint64, 0, len(s.qdCards))
	for ch := range s.qdCards {
		live = append(live, ch)
	}
	s.mu.Unlock()
	for _, ch := range live {
		if ctx.Err() != nil {
			// The boards below are not re-derivable; the antes still held come back on load.
			break
		}
		s.qdFinish(ch, s.draws.Abort(ch), true)
	}

	// Every loaded board, and a failure on one does not skip the rest: each is a week of wins
	// that is not re-derivable from anything.
	s.mu.Lock()
	loaded := make([]string, 0, len(s.guilds))
	for guildID := range s.guilds {
		loaded = append(loaded, guildID)
	}
	s.mu.Unlock()

	// Messages last: a dead puzzle left in a channel is untidy, a lost board is a lost week.
	defer s.drain(ctx)

	var firstErr error
	for _, guildID := range loaded {
		if err := s.saveBoard(guildID); err != nil && firstErr == nil {
			firstErr = fmt.Errorf("save leaderboard for guild %s: %w", guildID, err)
		}
	}
	return firstErr
}

// drainFor bounds how long a shutdown spends deleting messages. The services stopped after this
// one share its budget, and a long announcement TTL can leave a lot waiting.
const drainFor = 2 * time.Second

// drain takes live games and waiting results down, as many as fit. Live ones last in and first
// out: a dead game is worse to leave than an old result. In a goroutine because a delete
// takes no context and can sit out a rate limit.
func (s *Service) drain(ctx context.Context) {
	ctx, cancel := context.WithTimeout(ctx, drainFor)
	defer cancel()
	gone := s.manager.Drain()
	for ch, msg := range s.partyMessages() {
		gone = append(gone, scramble.PendingDelete{ChannelID: ch, MessageID: msg})
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		for _, p := range slices.Backward(gone) {
			if ctx.Err() != nil {
				return
			}
			s.guard.Delete(p.ChannelID, p.MessageID)
		}
	}()
	select {
	case <-done:
	case <-ctx.Done():
	}
}

// Guess handles a message that might solve the live puzzle, and reports whether it did.
//
// It does NOT consume the message, and that is a decision rather than an oversight: a guess
// is a real word a real person typed in conversation, and the deletion below is cleanup of a
// puzzle exchange rather than a judgement about the content. Consuming it would stop the bot
// learning from a legitimate message because of a housekeeping decision (SPEC.md section 10).
func (s *Service) Guess(guildID, channelID, messageID, content, authorID, displayName string) bool {
	if !s.scrambleOn() && !s.mathOn() {
		return false
	}

	won, solved := s.manager.Guess(channelID, content)
	if !solved {
		return false
	}
	s.noteEnd(channelID, puzzleName(won.Kind))

	// Through the guard, which matters for a reason that is not obvious: the winner's
	// nickname is interpolated into this string, and a nickname is user-controlled text that
	// can contain a role mention. Even a message the bot composes itself is
	// untrusted-input-shaped.
	solveTime := time.Since(won.StartedAt)
	points := s.points(won)
	if announcement, ok := s.guard.Send(channelID, solvedMessage(displayName, won.Word, solveTime, points)); ok {
		s.manager.DeleteLater(channelID, announcement.ID.String())
	}

	// The solve time reaches the board now, which is what makes a weekly record possible. It
	// was computed for the announcement and then thrown away.
	//
	// A gauntlet win is an ORDINARY win and is worth exactly what the same puzzle would have
	// been worth on its own. A second scoring economy for runs would mean two ways to reach one
	// leaderboard and a reason to argue about which was the real one.
	board := s.board(guildID)
	if board == nil {
		// No corpus for this guild means no board to score into. The puzzle was still solved
		// and still announced, which is the right order of priorities: the game is the point
		// and the tally is the record of it.
		log.Printf("[WORDGAME] A win in guild %s could not be scored: no corpus.", guildID)
		return true
	}
	board.AddWin(authorID, displayName, solveTime, points)
	if won.Rounds > 0 {
		// Asked of the GAME rather than of the Manager, because StartWord deletes the queue when
		// the last round starts: a gauntlet is already "not running" by the time its final
		// puzzle is solved, so anything gating on that would drop the win closing every run.
		s.manager.RecordRunWin(channelID, authorID, displayName, points)
	}
	if err := s.saveBoard(guildID); err != nil {
		log.Printf("[WORDGAME] failed to persist a win: %v", err)
	}

	// Tidy up: the puzzle announcement and the winning guess.
	s.guard.Delete(channelID, won.MessageID)
	s.guard.Delete(channelID, messageID)

	// The last round of a run says so. A gauntlet that simply stops is indistinguishable from
	// one that broke, which is the shape finding 32 names: the bot's silence is a feature, the
	// player's inability to tell what it meant is not.
	if won.Rounds > 0 && won.Round == won.Rounds {
		s.finishRun(channelID, won.Rounds)
	}
	return true
}

// finishRun announces the end of a gauntlet and recaps what everybody took from it.
//
// One place, called from BOTH endings. It used to be inline in the win path only, so a run whose
// last round timed out simply stopped with nothing said: finding 32's shape again, and the exact
// thing this message exists to prevent. A run ending badly is the ending most likely to leave
// people wondering whether the bot broke.
func (s *Service) finishRun(channelID string, rounds int) {
	if msg, ok := s.guard.Send(channelID, gauntletDoneMessage(rounds, s.manager.TakeRunTally(channelID))); ok {
		s.manager.DeleteLater(channelID, msg.ID.String())
	}
}

// Command handles !wordgame and !leaderboard, and reports whether it recognized one.
//
// The caller decides what recognition means for the message; here it only means the command
// ran, or was refused for a reason the operator can see.
func (s *Service) Command(cmd, arg, guildID, channelID string, who Requester) bool {
	switch cmd {
	case "!leaderboard":
		// The author's ID reaches the board, which is what makes the eleventh slot possible:
		// showing somebody their own rank requires knowing which of the rows is theirs, and
		// the only thing that identifies them is their ID.
		//
		// Page one of the LOCAL board, with the same buttons /leaderboard gets: a bang command
		// cannot carry options, and the buttons make that not matter.
		s.postLeaderboard(guildID, channelID, who.UserID)
		return true
	case "!wordgame":
		// Only a command when word games are available at all. With the feature off it is
		// not a command, so the caller treats it as chat, which is what it is. Consuming it
		// would mean the bot silently ignored a message for a feature that is not running.
		if !s.scrambleOn() {
			return false
		}
		s.startOnRequest(guildID, channelID, who, arg)
		return true
	}
	return false
}

// Requester is who is asking, and what Discord says they may do where they are asking it.
//
// A struct rather than two arguments because it crosses three packages (chat resolves it, games
// judges it, and M26's interaction handler will fill it from a different source), and a bare
// pair of a string and an int64 is exactly the shape a caller eventually passes in the wrong
// order.
//
// Permissions is Discord's COMPUTED permission set for this user in this channel, already
// folded over roles and overwrites. Zero means "we could not tell", which is why it fails
// closed below rather than being treated as a plain user.
type Requester struct {
	UserID      string
	Permissions int64

	// Roles is the guild role IDs this member holds, which is what MayStart's grant list is
	// checked against. Raw IDs rather than a resolved permission bit, because a grant here is
	// this bot's own decision and Discord has no bit for "may start a word game".
	Roles []string
}

// Authorized reports whether a user may run an operator command.
//
// It fails CLOSED: an unset PEREGRINE_BOOTSTRAP_ADMIN_USER_ID and no Administrator bit refuses
// everyone, never allows everyone. Getting that direction wrong on an empty string is how a
// missing variable turns an operator-only command into a public one, and it is the only
// authorization check in the codebase (SPEC.md section 8, finding 19).
//
// # Two ways in, still one check
//
// The bootstrap admin ID was the only answer until M25, and it is a single person: a bot whose
// word games can only be started by whoever holds one Discord ID is a bot whose word games stop
// when that person is asleep. Anyone Discord already trusts with Administrator in the guild is
// somebody the server has made that decision about, and deferring to it is strictly better than
// this bot maintaining a second, worse opinion about who runs the server.
//
// It stays ONE function. The failure mode a second copy has is the empty case, which fails OPEN,
// and no behavioural test can cover the command nobody has written yet: that is the whole
// argument the AST test pinning this exists to enforce.
func (s *Service) Authorized(r Requester) bool {
	if r.UserID != "" && slices.Contains(s.opts.AdminUserIDs, r.UserID) {
		return true
	}
	return discord.Permissions(r.Permissions).Has(discord.PermissionAdministrator)
}

// MayStart reports whether a user may start a game in this guild.
//
// Authorized, or a role or member the guild's own administrators have granted it to with
// /wordgame-config.
//
// # Why this is a SECOND function rather than a wider Authorized
//
// Authorized still gates /wordgame-config itself, and that is the whole point of the split.
// Widening the one check would have made the first grant a route to guild administration:
// anybody allowed to start a puzzle could then grant that to anybody else, revoke the
// administrators, or rebind the channels. Being allowed to USE a feature is not being allowed
// to CONFIGURE it. Anything added later that an ordinary member may run belongs on this side;
// anything that changes what the bot does belongs on Authorized's.
//
// It fails closed the same way, and by the same route. A DM, a guild whose corpus cannot be
// reached, and a guild that has granted nothing all read as an empty list, which leaves
// Authorized's answer standing rather than replacing it with a permissive one.
//
// The guild is a PARAMETER rather than a field on Requester, which already carries who is
// asking. A second copy of the guild that can disagree with the caller's is how one server's
// settings get read for another, which is the leak the per-guild corpus exists to make
// unwritable.
func (s *Service) MayStart(guildID string, r Requester) bool {
	if s.Authorized(r) {
		return true
	}
	if guildID == "" {
		return false
	}
	set := s.snapshot(guildID)
	if r.UserID != "" && slices.Contains(set.StarterUsers, r.UserID) {
		return true
	}
	return slices.ContainsFunc(r.Roles, func(id string) bool {
		return slices.Contains(set.StarterRoles, id)
	})
}

// start begins the next puzzle of a channel's run, or a word when it has none, and announces
// it. It does not claim the channel: the run already has it.
//
// Announcing and recording the message ID are two steps because the ID does not exist until
// the send has happened, and the send can be refused: the guard turns down a paused bot or
// an ignored channel. A game whose announcement was refused is abandoned rather than left as
// an invisible puzzle blocking the channel until it times out.
func (s *Service) start(channelID string) {
	kind := s.manager.GauntletKind(channelID)
	g, err := s.newPuzzle(channelID, kind, "")
	if err != nil {
		// ErrGameInProgress is ordinary and ErrNoDictionary is checked by the caller, so
		// neither is worth more than this.
		return
	}
	if !s.announce(g) {
		// Abandoned HERE rather than inside announce, because only the start path wants that:
		// an unannounced puzzle is invisible and would block the channel until it timed out
		// against something nobody ever saw, whereas a refused hint leaves a playable game.
		s.manager.Abandon(channelID)
		return
	}
	s.noteStart(channelID, puzzleName(kind))
	log.Printf("[WORDGAME] Started a game in channel %s.", channelID)
}

// announce posts a puzzle and records the message it landed as, replacing whatever announcement
// the game had before.
//
// # Post the new one, THEN delete the old one
//
// The order is the whole safety of the repost. Deleting first opens a window in which a live
// puzzle has no visible announcement at all, and if the send is then refused or rate-limited it
// never closes: the game runs to its timeout with nobody able to see what they were supposed to
// be solving. Posting first costs at most a moment of two, which is untidy and playable.
// Same shape as backup writing a temp name before renaming it.
//
// The superseded ID comes back from Announced rather than being remembered here, because a win
// or an expiry can land between the send and the record, and the Manager holds the only
// authoritative answer to which announcement a game is currently wearing.
//
// # It does NOT abandon the game on a refusal, and the caller must decide
//
// This function serves two moments that want opposite things from a refused send. A puzzle whose
// FIRST announcement was refused is invisible and has to be abandoned, or it blocks the channel
// until it times out against something nobody ever saw. A puzzle whose HINT was refused still has
// its original announcement up and is perfectly playable, so abandoning it would delete a live
// game because a decoration failed to render. Folding the abandon in here got that second case
// wrong, and a test asking what a refused hint costs the winner is what found it.
func (s *Service) announce(g *scramble.Game) bool {
	msg, ok := s.guard.Send(g.ChannelID, puzzleMessage(g, s.points(g)))
	if !ok {
		return false
	}
	if old := s.manager.Announced(g.ChannelID, msg.ID.String()); old != "" {
		s.guard.Delete(g.ChannelID, old)
	}
	return true
}

// points is what solving this puzzle right now is worth: the base, less one for every rung of
// the ladder that has actually been delivered, and never less than one.
//
// A DELIVERED rung, not a due one. The distinction is the player's money and is why DueHints
// stopped advancing the level itself: a hint the guard refused to post never reached the
// channel, and charging for help nobody could see is the kind of unfairness that is invisible
// from the log and obvious to whoever lost the point.
func (s *Service) points(g *scramble.Game) int {
	return max(s.opts.PointsBase-g.HintLevel, 1)
}

// startGauntlet queues a run and starts its first puzzle.
//
// The first one starts here and every later one from the sweep, which is what makes the run
// advance on the previous puzzle CONCLUDING rather than on a clock.
func (s *Service) startGauntlet(channelID string, n int) {
	queued, err := s.claimRun(channelID, "", n)
	switch {
	case errors.Is(err, errPlaying):
		s.guard.Send(channelID, "a game is already running here")
		return
	case errors.Is(err, scramble.ErrGauntletInProgress):
		remaining, total := s.manager.Gauntlet(channelID)
		s.guard.Send(channelID, fmt.Sprintf(
			"a gauntlet is already running here: %d of %d to go", remaining, total))
		return
	case err != nil:
		log.Printf("[WORDGAME] Failed to queue a gauntlet in %s: %v", channelID, err)
		return
	}

	if queued < n {
		// Said, rather than silently clamped. An operator who asked for fifty and got ten
		// should learn that from the bot rather than by counting.
		s.guard.Send(channelID, fmt.Sprintf(
			"gauntlet of %d starting (%d is the most I queue at once)", queued, queued))
	}
	log.Printf("[WORDGAME] Gauntlet of %d queued in channel %s.", queued, channelID)
	s.start(channelID)
}

// startOnRequest is !wordgame: the operator asking for a puzzle here, now, optionally on a
// word they chose.
//
// # The refusal is logged, and it was not
//
// This used to `return` on an unauthorized caller with no log line and no reply, which is
// indistinguishable from the bot being broken. The operator case is the one that mattered:
// with PEREGRINE_BOOTSTRAP_ADMIN_USER_ID unset, Authorized fails closed and refuses EVERYONE
// including the person who deployed the bot, and the only evidence was a command that did
// nothing. That is finding 32's shape in a command rather than in the reply path: the bot
// staying quiet is the design, the operator being unable to tell why is the bug.
//
// It stays silent IN THE CHANNEL, which is a different decision from staying silent in the
// log. Answering a non-admin advertises that the command exists and that they are not allowed
// to use it, which is an invitation. The message is still consumed either way.
func (s *Service) startOnRequest(guildID, channelID string, who Requester, arg string) {
	if !s.MayStart(guildID, who) {
		if len(s.opts.AdminUserIDs) == 0 {
			log.Printf("[WORDGAME] !wordgame in %s was refused because "+
				"PEREGRINE_BOOTSTRAP_ADMIN_USER_ID is unset, the caller is not a guild "+
				"administrator, and no role or member has been granted it with "+
				"/wordgame-config, so the check fails closed and refuses everyone. Set it to "+
				"your own Discord user ID, or give yourself Administrator.", channelID)
			return
		}
		log.Printf("[WORDGAME] !wordgame in %s from %s was refused: not the configured admin, "+
			"not a guild administrator, and not granted.", channelID, who.UserID)
		return
	}

	if !s.allowed(guildID, channelID) {
		// Answered, unlike the authorization refusal above: this caller IS an admin, so
		// there is nothing to hide from them and a command that silently does nothing is
		// the failure mode that refusal comment is about.
		s.guard.Send(channelID, "word games are restricted to another channel")
		return
	}

	// A number is a gauntlet, a word is a planted puzzle. commandFor has already established
	// that the argument is one or the other, so this only has to tell them apart.
	if n, ok := gauntletArg(arg); ok {
		s.startGauntlet(channelID, n)
		return
	}

	g, err := s.claimPuzzle(channelID, "", arg)
	switch {
	case inProgress(err):
		// Reported to the channel, because the operator asked for something and deserves to
		// know why it did not happen.
		s.guard.Send(channelID, "a game is already running here")
		return
	case errors.Is(err, scramble.ErrUnusableWord):
		// Also reported, and it names the rules rather than saying no. The operator typed a
		// word and the interesting information is which rule it broke.
		minLen, maxLen := s.manager.WordBounds()
		s.guard.Send(channelID, fmt.Sprintf(
			"cannot scramble that. a puzzle word is %d to %d letters, letters only, and "+
				"needs at least two different ones", minLen, maxLen))
		return
	case err != nil:
		log.Printf("[WORDGAME] Failed to start a game on request: %v", err)
		return
	}

	if !s.announce(g) {
		s.manager.Abandon(channelID)
		// Said out loud, because the guard refusing this is the other way an operator command
		// silently does nothing: an ignored channel or a paused bot, neither of which is
		// visible from the empty channel.
		log.Printf("[WORDGAME] A requested game in %s was abandoned: the guard refused the "+
			"announcement, so the channel is on PEREGRINE_IGNORE_CHANNELS or writes are paused.",
			channelID)
		return
	}
	if g.Planted {
		log.Printf("[WORDGAME] Started a game on request in channel %s on a chosen word.", channelID)
		return
	}
	log.Printf("[WORDGAME] Started a game on request in channel %s.", channelID)
}

// inProgress reports whether a puzzle was refused because the channel is taken: by a puzzle, by
// a run of another kind, or by another game.
func inProgress(err error) bool {
	return errors.Is(err, scramble.ErrGameInProgress) || errors.Is(err, scramble.ErrGauntletInProgress) ||
		errors.Is(err, errPlaying)
}

// maybeInterval posts a puzzle when interval mode is on and its period has elapsed.
//
// It rides the SWEEP rather than owning a core.Loop of its own, which is the whole reason
// /wordgame-config can change the mode and the interval at all: a Loop's period is fixed when it
// starts, so a configurable interval and a dedicated ticker are incompatible without tearing the
// loop down and rebuilding it on every edit. The cost is that the interval is accurate only to
// one sweep tick, five seconds by default, against a minimum interval of five minutes.
//
// The elapsed check is under the lock with the timestamp write, so two sweeps cannot both decide
// the same period is over.
func (s *Service) maybeInterval() {
	for _, guildID := range s.corpora.Guilds() {
		st, err := s.state(guildID)
		if err != nil {
			continue
		}

		s.mu.Lock()
		// A guild whose clock has never been set starts it now rather than owing a puzzle
		// immediately: the first interval is measured from when the bot came up, not from the
		// zero time.
		if st.lastInterval.IsZero() {
			st.lastInterval = time.Now()
		}
		due := st.set.Mode == ModeInterval && time.Since(st.lastInterval) >= st.set.Interval
		if due {
			st.lastInterval = time.Now()
		}
		s.mu.Unlock()

		if due {
			s.startInterval(guildID)
		}
	}
}

// startInterval starts a game from the pool on a timer, in interval mode.
//
// It picks the busiest channel the bot can see, for the same reason the activity trigger
// exists at all: a puzzle in a dead channel is the bot talking to itself.
func (s *Service) startInterval(guildID string) {
	// Restricted to this guild, because the settings that decided to post are this guild's:
	// picking the busiest channel bot-wide would post one server's scheduled puzzle into
	// another server, on a schedule that server never set.
	channelID := channels.Busiest(s.counter, s.resolver, s.opts.ActiveChannelWindow,
		s.snapshot(guildID).Channels, guildID)
	if channelID == "" {
		log.Printf("[WORDGAME] No active channel found for an interval game in guild %s.", guildID)
		return
	}
	s.startAny(guildID, channelID)
}

// sweep ends expired puzzles, reveals hints and clears announcements whose time is up.
//
// One loop for every deadline this feature has. A hint is not a fourth timer: it is another
// thing the tick already running notices, which is what keeps M11a's "one sweep, not a
// goroutine per game" true as the feature grows.
func (s *Service) sweep() {
	// Hints first, so a puzzle that is both due a hint and about to expire does not get one
	// after the answer has been announced.
	//
	// # A REPOST, where M21b deliberately chose an edit
	//
	// That decision was made for a stated reason: an edit puts the hint "where people are
	// already looking". It holds exactly as long as the announcement is still on screen, and in
	// the channels this bot lives in it is not. An edit to a message that scrolled away twenty
	// messages ago is invisible, so the feature meant to rescue a stalling puzzle did nothing
	// at the only moment it was needed. Reposting surfaces it. The cost is a deleted message
	// per rung, which is why the old announcement is removed rather than left as a duplicate.
	//
	// Reversing a documented decision, so: if this is ever changed back, the thing to answer is
	// how a hint reaches somebody who has scrolled past the puzzle.
	for _, g := range s.manager.DueHints() {
		// The game arrives already carrying the rung on offer, so the message renders with the
		// hint on it. Committing that rung is a separate call, made only once it has landed.
		level := g.HintLevel
		if !s.announce(g) {
			// Not acknowledged, so the rung stays undelivered and the player is not charged
			// for it. It will come due again on the next tick.
			log.Printf("[WORDGAME] Could not repost a hint in channel %s.", g.ChannelID)
			continue
		}
		s.manager.HintDelivered(g.ChannelID, level)
	}

	for _, g := range s.manager.Expired() {
		s.noteEnd(g.ChannelID, puzzleName(g.Kind))
		if announcement, ok := s.guard.Send(g.ChannelID, timeoutMessage(g)); ok {
			s.manager.DeleteLater(g.ChannelID, announcement.ID.String())
		}
		s.guard.Delete(g.ChannelID, g.MessageID)
		log.Printf("[WORDGAME] Game timed out in channel %s.", g.ChannelID)

		// A run whose LAST round nobody got still ends, and used to end in silence: the closing
		// message was sent from the win path only, so the ending most likely to leave people
		// wondering whether the bot broke was the one that said nothing.
		if g.Rounds > 0 && g.Round == g.Rounds {
			s.finishRun(g.ChannelID, g.Rounds)
		}
	}

	// Gauntlet successors after the expiries, so a puzzle that just timed out can owe its
	// replacement on the same tick rather than waiting a full one, and before the deletions so
	// the two are not both reaching for the announcement of the game that just ended.
	for _, channelID := range s.manager.DueStarts() {
		s.start(channelID)
	}

	for _, p := range s.manager.DueDeletions() {
		s.guard.Delete(p.ChannelID, p.MessageID)
	}
}

// maybeReset clears the weekly tally when the week has turned over.
//
// THE NTP QUERY IS GONE (finding 17). The old version asked pool.ntp.org what day it was,
// hourly, and reset only when the answer was Monday between 00:00 and 00:59 UTC. It went to
// the network for something time.Now() answers; a failed query inside that one-hour window
// skipped the reset for a WHOLE WEEK; and the reset had to be observed within that hour, so
// a restart moved the phase and downtime across Monday morning meant it never happened.
//
// Comparing week boundaries CATCHES UP: a bot that was off all Monday resets on its first
// tick back, because the week it holds is still the old one.
func (s *Service) maybeReset() {
	// Every guild, because each holds its own board and the week turns for all of them at
	// once. A guild whose corpus cannot be reached is skipped rather than failing the tick:
	// the other boards still need resetting.
	for _, guildID := range s.corpora.Guilds() {
		board := s.board(guildID)
		if board == nil || !board.MaybeReset(time.Now()) {
			continue
		}
		log.Printf("[LEADERBOARD] New week starting %s, leaderboard reset for guild %s.",
			board.WeekStart().Format(time.DateOnly), guildID)
		if err := s.saveBoard(guildID); err != nil {
			log.Printf("[ERR] Failed to persist the leaderboard reset for guild %s: %v",
				guildID, err)
		}
	}
}

// gauntletArg reads "!wordgame 5" and reports the count.
//
// Digits only and nothing else, so it cannot collide with a planted word: commandFor already
// guarantees the argument is one token, and a token is either all letters or all digits by the
// time it arrives here. A leading zero or an absurd number is simply not a count, and the
// Manager clamps what it accepts, so the parse is allowed to be this small.
func gauntletArg(arg string) (int, bool) {
	if arg == "" {
		return 0, false
	}
	n, err := strconv.Atoi(arg)
	if err != nil || n < 1 {
		return 0, false
	}
	return n, true
}
