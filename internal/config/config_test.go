package config

import (
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/6586x57890143/peregrine/internal/activity"
)

// clearEnv unsets every variable this package reads, so a test never inherits
// the developer's own .env through the process environment. t.Setenv restores
// values automatically, and it also fails the test if the package is running in
// parallel, which is the behavior we want for something that mutates global
// state.
func clearEnv(t *testing.T) {
	t.Helper()
	keys := []string{
		"DISCORD_BOT_TOKEN", "PEREGRINE_BOOTSTRAP_ADMIN_USER_ID", "LOG_LEVEL",
		"PEREGRINE_DB_PATH", "PEREGRINE_MAX_GUILD_CORPORA", "PEREGRINE_MAX_HISTORY",
		"PEREGRINE_MAX_NGRAM", "PEREGRINE_LEARN_CHANNELS",
		"PEREGRINE_BLOCKLIST_PATH", "PEREGRINE_PAUSE_ALL_WRITES",
		"PEREGRINE_PROMPT_RELEVANCE_BOOST", "PEREGRINE_SELF_MENTION_PATTERN",
		"PEREGRINE_INGEST_TICK", "PEREGRINE_INGEST_LOOKBACK", "PEREGRINE_INGEST_BATCH_DELAY",
		"PEREGRINE_STATUS_TICK", "PEREGRINE_ENABLE_CLUSTERING", "PEREGRINE_CLUSTERING_TICK",
		"PEREGRINE_LEADERBOARD_CHECK_TICK",
		"PEREGRINE_AGGRO_TICK", "PEREGRINE_AGGRO_CHANCE", "PEREGRINE_AGGRO_DURATION", "PEREGRINE_AGGRO_EMOJI",
		"PEREGRINE_AGGRO_ACTIVITY_WINDOW", "PEREGRINE_ACTIVE_CHANNEL_WINDOW",
		"PEREGRINE_ENABLE_IMAGE_REPOST", "PEREGRINE_IMAGE_REPOST_CHANCE",
		"PEREGRINE_IMAGE_REPOST_CHANCE_DIRECT", "PEREGRINE_IMAGE_CACHE_SIZE",
		"PEREGRINE_IMAGE_MAX_PER_AUTHOR",
		"PEREGRINE_ENABLE_AUTONOMOUS_POST", "PEREGRINE_AUTONOMOUS_POST_CHANNELS",
		"PEREGRINE_AUTONOMOUS_POST_TICK", "PEREGRINE_AUTONOMOUS_SKIP_CHANCE",
		"PEREGRINE_GAMES", "PEREGRINE_ENABLE_WORD_GAMES", "PEREGRINE_WORDGAME_FREQUENCY_MODE",
		"PEREGRINE_WORDGAME_INTERVAL", "PEREGRINE_WORDGAME_DICTIONARY",
		"PEREGRINE_WORDGAME_TIMEOUT", "PEREGRINE_WORDGAME_HINT_AFTER",
		"PEREGRINE_WORDGAME_HINT_LEVELS", "PEREGRINE_WORDGAME_POINTS_BASE",
		"PEREGRINE_WORDGAME_GAUNTLET_MAX", "PEREGRINE_WORDGAME_GAUNTLET_GAP",
		"PEREGRINE_ENABLE_WHEEL", "PEREGRINE_ENABLE_QUICKDRAW", "PEREGRINE_WHEEL_PUZZLES", "PEREGRINE_WHEEL_LOBBY",
		"PEREGRINE_WHEEL_MIN_PLAYERS", "PEREGRINE_WHEEL_MAX_PLAYERS", "PEREGRINE_WHEEL_ROUNDS",
		"PEREGRINE_WHEEL_TURN_TIMEOUT", "PEREGRINE_WHEEL_IDLE_STRIKES", "PEREGRINE_WHEEL_MAX_DURATION",
		"PEREGRINE_WHEEL_REPOST_AFTER", "PEREGRINE_WHEEL_ASSET_URL",
		"PEREGRINE_ENABLE_TRANSCRIPTION", "PEREGRINE_TRANSCRIPTION_QUEUE",
		"PEREGRINE_BACKUP_DIR", "PEREGRINE_BACKUP_TICK", "PEREGRINE_BACKUP_KEEP",
		"PEREGRINE_ASSOC_BACKFILL", "PEREGRINE_ASSOC_BACKFILL_BEFORE",
		"PEREGRINE_REPAIR_JOBS", "PEREGRINE_REPAIR_BEFORE",
	}
	for k := range deferredVars {
		keys = append(keys, k)
	}
	for _, k := range keys {
		t.Setenv(k, "")
	}
}

// TestLoadDefaults pins the defaults that M2 promised not to change. Every one of
// these is the value the corresponding constant held before it became
// configuration, so a diff here means this milestone changed behavior it said it
// would not.
func TestLoadDefaults(t *testing.T) {
	clearEnv(t)

	cfg, err := Load()
	if err != nil {
		t.Fatalf("Load with an empty environment must succeed, got: %v", err)
	}

	checks := []struct {
		name string
		got  any
		want any
	}{
		{"DBPath", cfg.DBPath, "corpora"},
		{"MaxHistory", cfg.MaxHistory, 10000},
		{"MaxNGram", cfg.MaxNGram, 5},
		// 0.6, not the old 15.0. The units changed in M7a: this is a logit added to a
		// log-probability now, not an addend on a raw n-gram count. See the field
		// comment for why the variable kept its name while narrowing its range.
		{"PromptRelevanceBoost", cfg.PromptRelevanceBoost, 0.6},
		{"Temperature", cfg.Temperature, 1.0},
		{"TopK", cfg.TopK, 40},
		{"TopP", cfg.TopP, 0.95},
		{"KNDiscount", cfg.KNDiscount, 0.75},
		{"KNRawMix", cfg.KNRawMix, 0.25},
		// 2, so the safe direction is what an operator gets by doing nothing. On a
		// scratch corpus this makes the bot nearly silent, which is the control
		// working rather than a defect.
		{"MinDistinctAuthors", cfg.MinDistinctAuthors, 2},
		// Live as of M7b. The old length bound was 30 + rand(15) words, a paragraph.
		{"MinWords", cfg.MinWords, 4},
		{"MaxWords", cfg.MaxWords, 18},
		{"CooccurrenceWindow", cfg.CooccurrenceWindow, 5},
		{"RoastChance", cfg.RoastChance, 0.10},
		{"IngestTick", cfg.IngestTick, 10 * time.Minute},
		{"IngestLookback", cfg.IngestLookback, 24 * time.Hour},
		{"IngestBatchDelay", cfg.IngestBatchDelay, 500 * time.Millisecond},
		{"StatusTick", cfg.StatusTick, 5 * time.Minute},
		{"LeaderboardTick", cfg.LeaderboardTick, time.Hour},
		{"AggroTick", cfg.AggroTick, time.Hour},
		{"AggroChance", cfg.AggroChance, 0.20},
		{"AggroDuration", cfg.AggroDuration, 20 * time.Minute},
		{"ImageRepostChance", cfg.ImageRepostChance, 0.015},
		{"ImageRepostDirect", cfg.ImageRepostDirect, 0.01},
		{"ImageCacheSize", cfg.ImageCacheSize, 100},
		{"AutonomousPostTick", cfg.AutonomousPostTick, 10 * time.Minute},
		{"AutonomousSkipChance", cfg.AutonomousSkipChance, 0.90},
		// Activity mode as of M11: a puzzle when a channel is busy reads as the bot
		// joining in, whereas one on a timer reads as it interrupting.
		{"WordGameMode", cfg.WordGameMode, WordGameModeActivity},
		// 30 minutes, not the 2 that stood here. Two was plainly a leftover from testing.
		{"WordGameInterval", cfg.WordGameInterval, 30 * time.Minute},
		{"WordGameTimeout", cfg.WordGameTimeout, time.Minute},
		{"WordGameAnnounceTTL", cfg.WordGameAnnounceTTL, 30 * time.Second},
		{"WordGameActivityWindow", cfg.WordGameActivityWindow, 5 * time.Minute},
		{"WordGameActivityThreshold", cfg.WordGameActivityThreshold, 5},
		{"WordGameTriggerChance", cfg.WordGameTriggerChance, 0.025},
		{"WordGameMinLength", cfg.WordGameMinLength, 5},
		{"WordGameMaxLength", cfg.WordGameMaxLength, 12},
		{"WordGameSweepTick", cfg.WordGameSweepTick, 5 * time.Second},
		// Both safety defaults are permissive-looking and are checked here so that
		// changing either is a visible decision. An unset blocklist path is allowed
		// (cmd/bot warns loudly), and writes are not paused by default because the
		// pause is an incident lever, not a posture.
		{"BlocklistPath", cfg.BlocklistPath, ""},
		{"PauseAllWrites", cfg.PauseAllWrites, false},
		{"EnableImageRepost", cfg.EnableImageRepost, true},
		{"EnableAutonomousPost", cfg.EnableAutonomousPost, false},
		// Deliberately differs from the old in-code constant, which was true.
		// See the field comment: none of the transcription toolchain exists in a
		// distroless image, so on by default meant the only visible behavior in
		// production was a failure reply per voice note.
		{"EnableTranscription", cfg.EnableTranscription, false},
	}
	for _, c := range checks {
		if c.got != c.want {
			t.Errorf("%s = %v, want %v", c.name, c.got, c.want)
		}
	}

	if cfg.AggroEmoji != "\U0001F426" {
		t.Errorf("AggroEmoji = %q, want the bird emoji", cfg.AggroEmoji)
	}
	if cfg.SelfMention == nil || !cfg.SelfMention.MatchString("that BIRD again") {
		t.Error("default self-mention pattern must match its own name case-insensitively")
	}
	if len(cfg.AutonomousPostChannels) != 0 {
		t.Errorf("AutonomousPostChannels = %v, want empty", cfg.AutonomousPostChannels)
	}
}

// TestLoadReportsEveryError is the regression pin for the reason Load
// accumulates: a container that reports one bad variable per restart makes an
// operator debug a multi-variable mistake one deploy at a time.
func TestLoadReportsEveryError(t *testing.T) {
	clearEnv(t)
	t.Setenv("PEREGRINE_MAX_NGRAM", "not-a-number")
	t.Setenv("PEREGRINE_AGGRO_CHANCE", "7")           // out of range
	t.Setenv("PEREGRINE_INGEST_TICK", "10 parsecs")   // not a duration
	t.Setenv("PEREGRINE_GAMES", "scramble,wheeel")    // typo, must not read as off
	t.Setenv("LOG_LEVEL", "dbeug")                    // typo, must not read as info
	t.Setenv("PEREGRINE_SELF_MENTION_PATTERN", "a(b") // does not compile

	_, err := Load()
	if err == nil {
		t.Fatal("Load must fail when variables are invalid")
	}
	msg := err.Error()
	for _, want := range []string{
		"PEREGRINE_MAX_NGRAM",
		"PEREGRINE_AGGRO_CHANCE",
		"PEREGRINE_INGEST_TICK",
		"PEREGRINE_GAMES",
		"LOG_LEVEL",
		"PEREGRINE_SELF_MENTION_PATTERN",
	} {
		if !strings.Contains(msg, want) {
			t.Errorf("error must name %s; got:\n%s", want, msg)
		}
	}
}

// TestBadBoolIsAnErrorNotFalse is called out separately because it is the exact
// shape of the bug that kept autonomous posting dark: a value the code did not
// understand became "feature off", which is indistinguishable from "feature
// broken".
func TestBadBoolIsAnErrorNotFalse(t *testing.T) {
	for _, v := range []string{"ture", "enabled", "y", "2", "-1"} {
		t.Run(v, func(t *testing.T) {
			clearEnv(t)
			t.Setenv("PEREGRINE_ENABLE_IMAGE_REPOST", v)
			if _, err := Load(); err == nil {
				t.Errorf("PEREGRINE_ENABLE_IMAGE_REPOST=%q must be an error, not a silent default", v)
			}
		})
	}
}

// TestStalePromptRelevanceBoostIsRefused is the whole reason that variable kept its
// name instead of being renamed when its units changed in M7a.
//
// It used to be an addend on a raw n-gram count, defaulting to 15.0; it is now a logit
// added to a log-probability, where 15.0 multiplies a candidate's odds by three million
// and makes prompt echo the only thing the bot does. An operator upgrading with the old
// value still in their .env must get a startup error naming the new range. Renaming the
// variable would instead have let the stale value silently stop being read, which is
// indistinguishable from the bot ignoring its configuration.
func TestStalePromptRelevanceBoostIsRefused(t *testing.T) {
	clearEnv(t)
	t.Setenv("PEREGRINE_PROMPT_RELEVANCE_BOOST", "15.0")

	_, err := Load()
	if err == nil {
		t.Fatal("the pre-M7a default of 15.0 must be refused: it is out of range in the new " +
			"logit units, and accepting it would make the bot echo the prompt forever")
	}
	if !strings.Contains(err.Error(), "PEREGRINE_PROMPT_RELEVANCE_BOOST") {
		t.Errorf("error must name the variable, got: %v", err)
	}
}

// TestGenerationDialsAreValidated covers the ranges on the six dials M7a promoted. A
// value that does not parse or falls outside its range is a startup error rather than a
// fallback to the default, because a temperature silently reverting to 1.0 is
// indistinguishable from the dial not working.
func TestGenerationDialsAreValidated(t *testing.T) {
	cases := []struct{ key, value string }{
		{"PEREGRINE_TEMPERATURE", "-1"},
		{"PEREGRINE_TEMPERATURE", "hot"},
		{"PEREGRINE_TEMPERATURE", "11"},
		{"PEREGRINE_TOP_K", "-1"},
		{"PEREGRINE_TOP_P", "1.5"},
		{"PEREGRINE_TOP_P", "-0.1"},
		// D at or above 1 erases every count-1 continuation, and in a corpus this
		// sparse that is nearly all of them.
		{"PEREGRINE_KN_DISCOUNT", "1.0"},
		{"PEREGRINE_KN_DISCOUNT", "-0.5"},
		{"PEREGRINE_KN_RAW_MIX", "1.5"},
		{"PEREGRINE_MIN_DISTINCT_AUTHORS", "-1"},
		{"PEREGRINE_MIN_DISTINCT_AUTHORS", "two"},
	}
	for _, c := range cases {
		t.Run(c.key+"="+c.value, func(t *testing.T) {
			clearEnv(t)
			t.Setenv(c.key, c.value)
			if _, err := Load(); err == nil {
				t.Errorf("%s=%q must be a startup error, not a silent fallback", c.key, c.value)
			}
		})
	}
}

// TestZeroMinDistinctAuthorsIsAllowed. Zero disables the author-diversity gate, which
// is the right value on a scratch corpus and a deliberate choice on a live one, so it
// must be expressible. The default is 2 precisely so that the safe direction is what
// doing nothing gets you.
func TestZeroMinDistinctAuthorsIsAllowed(t *testing.T) {
	clearEnv(t)
	t.Setenv("PEREGRINE_MIN_DISTINCT_AUTHORS", "0")

	cfg, err := Load()
	if err != nil {
		t.Fatalf("0 must be accepted: %v", err)
	}
	if cfg.MinDistinctAuthors != 0 {
		t.Errorf("MinDistinctAuthors = %d, want 0", cfg.MinDistinctAuthors)
	}
}

func TestBoolAcceptedForms(t *testing.T) {
	cases := map[string]bool{
		"1": true, "true": true, "TRUE": true, "yes": true, "on": true, " True ": true,
		"0": false, "false": false, "FALSE": false, "no": false, "off": false,
	}
	for in, want := range cases {
		t.Run(in, func(t *testing.T) {
			clearEnv(t)
			t.Setenv("PEREGRINE_ENABLE_IMAGE_REPOST", in)
			cfg, err := Load()
			if err != nil {
				t.Fatalf("unexpected error for %q: %v", in, err)
			}
			if cfg.EnableImageRepost != want {
				t.Errorf("EnableImageRepost for %q = %v, want %v", in, cfg.EnableImageRepost, want)
			}
		})
	}
}

// TestAutonomousPostWithoutChannelsFails pins the cross-field check. The previous
// arrangement had the feature constant false AND the channel list empty, so
// flipping either one alone produced no posts and no explanation of why.
func TestAutonomousPostWithoutChannelsFails(t *testing.T) {
	clearEnv(t)
	t.Setenv("PEREGRINE_ENABLE_AUTONOMOUS_POST", "true")

	_, err := Load()
	if err == nil {
		t.Fatal("enabling autonomous posting with no channels must be a startup error")
	}
	// Both variables must be named. Naming only one leaves the operator to guess
	// which half of the pair to change, which is how this stayed broken.
	msg := err.Error()
	if !strings.Contains(msg, "PEREGRINE_ENABLE_AUTONOMOUS_POST") || !strings.Contains(msg, "PEREGRINE_AUTONOMOUS_POST_CHANNELS") {
		t.Errorf("error must name both variables; got:\n%s", msg)
	}
}

func TestAutonomousPostWithChannelsSucceeds(t *testing.T) {
	clearEnv(t)
	t.Setenv("PEREGRINE_ENABLE_AUTONOMOUS_POST", "yes")
	t.Setenv("PEREGRINE_AUTONOMOUS_POST_CHANNELS", " 123 , 456 ,, ")

	cfg, err := Load()
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	// Empty entries are dropped rather than kept: a channel ID of "" matches
	// nothing and would read in a log line as a configured channel.
	want := []string{"123", "456"}
	if len(cfg.AutonomousPostChannels) != len(want) {
		t.Fatalf("channels = %v, want %v", cfg.AutonomousPostChannels, want)
	}
	for i := range want {
		if cfg.AutonomousPostChannels[i] != want[i] {
			t.Errorf("channels[%d] = %q, want %q", i, cfg.AutonomousPostChannels[i], want[i])
		}
	}
}

// TestMaxNGramFloorIsTwo pins the floor. Order 1 makes the n-gram prefix empty,
// and an empty prefix is a single bbolt key holding a map of the entire
// vocabulary, rewritten once per word per message, that nothing ever reads.
// TestTheActivityCeilingFitsTheTracker pins a relationship between two packages that
// would otherwise be held together by a comment.
//
// internal/activity keeps a fixed ring of timestamps per channel, so a count saturates.
// A word-game threshold above that saturation point could never be met: the variable
// would be accepted, the trigger would never fire, and nothing in the log would explain
// it. That is the "knob wired to nothing" failure this package exists to prevent, and it
// would arrive by someone raising one constant without looking at the other.
func TestTheActivityCeilingFitsTheTracker(t *testing.T) {
	if maxActivityThreshold > activity.PerChannelHistory {
		t.Errorf("maxActivityThreshold is %d but the tracker can only count to %d; "+
			"a threshold in between would be silently unreachable",
			maxActivityThreshold, activity.PerChannelHistory)
	}
}

// TestAPerAuthorCapAtTheCacheSizeIsRefused. A cap that equals or exceeds the cache is
// not a cap: one author can still own every entry, so the operator believes A7's
// protection is on while it does nothing. Both variables are named because the mistake
// is in their relationship rather than in either value.
func TestAPerAuthorCapAtTheCacheSizeIsRefused(t *testing.T) {
	for _, tc := range []struct{ name, cache, perAuthor string }{
		{"equal", "10", "10"},
		{"above", "10", "50"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			clearEnv(t)
			t.Setenv("PEREGRINE_IMAGE_CACHE_SIZE", tc.cache)
			t.Setenv("PEREGRINE_IMAGE_MAX_PER_AUTHOR", tc.perAuthor)

			_, err := Load()
			if err == nil {
				t.Fatal("a per-author cap at or above the cache size must be a startup error")
			}
			msg := err.Error()
			if !strings.Contains(msg, "PEREGRINE_IMAGE_MAX_PER_AUTHOR") || !strings.Contains(msg, "PEREGRINE_IMAGE_CACHE_SIZE") {
				t.Errorf("error must name both variables; got:\n%s", msg)
			}
		})
	}
}

// TestThePerAuthorCapIsNotCheckedWhenRepostingIsOff, because a cap on a feature that is
// not running is not a misconfiguration, and refusing to start over it would be the
// bot's opinion rather than the operator's problem.
func TestThePerAuthorCapIsNotCheckedWhenRepostingIsOff(t *testing.T) {
	clearEnv(t)
	t.Setenv("PEREGRINE_ENABLE_IMAGE_REPOST", "false")
	t.Setenv("PEREGRINE_IMAGE_CACHE_SIZE", "10")
	t.Setenv("PEREGRINE_IMAGE_MAX_PER_AUTHOR", "10")

	if _, err := Load(); err != nil {
		t.Errorf("unexpected error with image reposting off: %v", err)
	}
}

// TestAHintDueAfterTheDeadlineIsRefused. A hint at or past the timeout never fires, so the
// operator sets it, nothing happens, and the feature gets blamed for ignoring configuration.
// Same relationship mistake as the image cap above, and both variables are named for the same
// reason: neither value is wrong on its own.
func TestAHintDueAfterTheDeadlineIsRefused(t *testing.T) {
	for _, tc := range []struct{ name, timeout, hint string }{
		{"equal", "60s", "60s"},
		{"after", "60s", "90s"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			clearEnv(t)
			t.Setenv("PEREGRINE_WORDGAME_TIMEOUT", tc.timeout)
			t.Setenv("PEREGRINE_WORDGAME_HINT_AFTER", tc.hint)

			_, err := Load()
			if err == nil {
				t.Fatal("a hint due at or after the timeout must be a startup error")
			}
			msg := err.Error()
			if !strings.Contains(msg, "PEREGRINE_WORDGAME_HINT_AFTER") ||
				!strings.Contains(msg, "PEREGRINE_WORDGAME_TIMEOUT") {
				t.Errorf("error must name both variables; got:\n%s", msg)
			}
		})
	}

	// Zero is a real choice rather than an out-of-range value: it means no hints.
	clearEnv(t)
	t.Setenv("PEREGRINE_WORDGAME_TIMEOUT", "60s")
	t.Setenv("PEREGRINE_WORDGAME_HINT_AFTER", "0s")
	cfg, err := Load()
	if err != nil {
		t.Fatalf("turning hints off was refused: %v", err)
	}
	if cfg.WordGameHintAfter != 0 {
		t.Errorf("WordGameHintAfter = %v, want 0", cfg.WordGameHintAfter)
	}
}

func TestMaxNGramFloorIsTwo(t *testing.T) {
	for _, v := range []string{"1", "0", "-3"} {
		t.Run(v, func(t *testing.T) {
			clearEnv(t)
			t.Setenv("PEREGRINE_MAX_NGRAM", v)
			if _, err := Load(); err == nil {
				t.Errorf("PEREGRINE_MAX_NGRAM=%s must be rejected", v)
			}
		})
	}
}

// TestLoadDoesNotRequireToken is the pin for maintenance modes. -clean-db runs
// against the corpus and never touches Discord, so requiring a token would mean
// an operator cleaning a poisoned corpus needs a live credential to do it.
func TestLoadDoesNotRequireToken(t *testing.T) {
	clearEnv(t)

	cfg, err := Load()
	if err != nil {
		t.Fatalf("Load must succeed without a token: %v", err)
	}
	if err := cfg.RequireToken(); err == nil {
		t.Error("RequireToken must fail when DISCORD_BOT_TOKEN is unset")
	}

	t.Setenv("DISCORD_BOT_TOKEN", "not-a-real-token")
	cfg, err = Load()
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if err := cfg.RequireToken(); err != nil {
		t.Errorf("RequireToken must pass when the token is set: %v", err)
	}
}

// TestAdminUserIDFailsClosed guards the direction of the only authorization check
// in the codebase. Until M2 it was a user ID hardcoded in the source; an empty
// value must refuse everyone rather than admit everyone.
func TestAdminUserIDFailsClosed(t *testing.T) {
	clearEnv(t)

	cfg, err := Load()
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(cfg.AdminUserIDs) != 0 {
		t.Fatalf("AdminUserIDs = %q, want empty by default", cfg.AdminUserIDs)
	}

	// Several, comma separated, are each the break glass.
	t.Setenv("PEREGRINE_BOOTSTRAP_ADMIN_USER_ID", " 175928847299117063, 175928847299117064 ,")
	cfg, err = Load()
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !slices.Equal(cfg.AdminUserIDs, []string{"175928847299117063", "175928847299117064"}) {
		t.Errorf("AdminUserIDs = %q", cfg.AdminUserIDs)
	}
}

func TestDeferredSet(t *testing.T) {
	clearEnv(t)
	if got := DeferredSet(); len(got) != 0 {
		t.Fatalf("DeferredSet with nothing set = %v, want empty", got)
	}

	// The variables under test are taken FROM the map rather than named here, and that
	// is a deliberate change of approach: hardcoded names needed editing three
	// milestones running, once for each entry that graduated to a live field (TOP_K and
	// KN_RAW_MIX in M7a, MAX_WORDS in M7b, IGNORE_CHANNELS in M10a). Each edit was
	// noise, and an edit made under "this test is failing for a boring reason" is
	// exactly when a real assertion gets weakened by accident.
	//
	// It is not tautological. What is being asserted is the behaviour of DeferredSet:
	// that it reports the variables that are SET rather than all of them, that each
	// entry carries its milestone, and that the result is sorted so the startup warning
	// is stable rather than reordering per run on Go's randomized map iteration. None of
	// that follows from the map's contents.
	if len(deferredVars) < 2 {
		t.Skip("fewer than two deferred variables remain, so ordering cannot be checked. " +
			"When the map empties, delete this test along with the mechanism")
	}

	names := make([]string, 0, len(deferredVars))
	for name := range deferredVars {
		names = append(names, name)
	}
	sort.Strings(names)
	first, second := names[0], names[1]

	t.Setenv(first, "x")
	t.Setenv(second, "x")

	got := DeferredSet()
	if len(got) != 2 {
		t.Fatalf("DeferredSet = %v, want exactly the 2 variables that are set out of %d "+
			"deferred ones", got, len(deferredVars))
	}
	wantFirst := first + " (" + deferredVars[first] + ")"
	wantSecond := second + " (" + deferredVars[second] + ")"
	if got[0] != wantFirst || got[1] != wantSecond {
		t.Errorf("DeferredSet = %v, want [%q %q]: sorted, each carrying its milestone",
			got, wantFirst, wantSecond)
	}
}

// TestClusteringVarsAreNeitherLiveNorDeferred pins the M7b decision that clustering is
// deleted rather than rebuilt (SPEC.md section 8, finding 29).
//
// These two variables travelled the whole way: live fields, then deferred entries
// pointing at M8, and now nothing. The deferred warning promises a milestone, so leaving
// them there after M8 was dropped would promise one that is never coming, which is worse
// than saying nothing. Setting either must now be silently inert, exactly like any other
// unrecognized variable.
func TestClusteringVarsAreNeitherLiveNorDeferred(t *testing.T) {
	clearEnv(t)
	t.Setenv("PEREGRINE_ENABLE_CLUSTERING", "true")
	t.Setenv("PEREGRINE_CLUSTERING_TICK", "24h")

	if got := DeferredSet(); len(got) != 0 {
		t.Errorf("DeferredSet = %v, want empty: clustering has no milestone left to defer to", got)
	}
	if _, err := Load(); err != nil {
		t.Errorf("setting a retired variable must not be a startup error: %v", err)
	}
}

// TestDeferredVarsAreNotAlsoLive catches the mistake this table invites: a
// milestone starts reading a variable, adds the field, and forgets to delete the
// deferred entry, so the bot warns that a variable it now honors is ignored.
func TestDeferredVarsAreNotAlsoLive(t *testing.T) {
	// This value parses as none of the supported types: not an integer, not a
	// float, not a duration, not a bool, and not a member of any enum. So if Load
	// reads the variable at all it must report an error, and if it does not read
	// it, Load succeeds. Either outcome is a fact about whether the key is
	// genuinely deferred. (A NUL byte would be a stronger probe but Go refuses to
	// put one in the environment.)
	const notValidAsAnything = "!!! not a valid value for anything !!!"

	// Prove the probe discriminates before trusting it. Without this the test
	// would pass just as happily if Load stopped validating anything at all.
	for _, liveKey := range []string{
		"PEREGRINE_MAX_NGRAM", "PEREGRINE_AGGRO_CHANCE", "PEREGRINE_INGEST_TICK",
		"PEREGRINE_ENABLE_IMAGE_REPOST", "PEREGRINE_WORDGAME_FREQUENCY_MODE",
	} {
		clearEnv(t)
		t.Setenv(liveKey, notValidAsAnything)
		if _, err := Load(); err == nil {
			t.Fatalf("probe value is not discriminating: Load accepted %s=%q, so this test cannot detect a deferred key that is actually live", liveKey, notValidAsAnything)
		}
	}

	for key := range deferredVars {
		clearEnv(t)
		t.Setenv(key, notValidAsAnything)
		if _, err := Load(); err != nil {
			t.Errorf("%s is listed as deferred but Load validates it (%v): remove it from deferredVars", key, err)
		}
	}
}

func TestLevel(t *testing.T) {
	for in, wantString := range map[string]string{
		"debug": "DEBUG", "info": "INFO", "warn": "WARN", "error": "ERROR",
	} {
		clearEnv(t)
		t.Setenv("LOG_LEVEL", in)
		cfg, err := Load()
		if err != nil {
			t.Fatalf("LOG_LEVEL=%q: %v", in, err)
		}
		if got := cfg.Level().String(); got != wantString {
			t.Errorf("LOG_LEVEL=%q gave level %s, want %s", in, got, wantString)
		}
	}
}

// TestRenamedRepairVariablesAreRefusedNotIgnored.
//
// PEREGRINE_ASSOC_BACKFILL became PEREGRINE_REPAIR_JOBS in M18. A rename that silently stops
// reading the old value is the exact failure this package is written against: an operator who
// had the backfill switched on would get a bot that cheerfully repairs nothing and says so
// nowhere. The rule is prefer rescale-and-refuse over rename, and refusing is how a rename
// honours it.
func TestRenamedRepairVariablesAreRefusedNotIgnored(t *testing.T) {
	for old, replacement := range map[string]string{
		"PEREGRINE_ASSOC_BACKFILL":        "PEREGRINE_REPAIR_JOBS",
		"PEREGRINE_ASSOC_BACKFILL_BEFORE": "PEREGRINE_REPAIR_BEFORE",
	} {
		t.Run(old, func(t *testing.T) {
			clearEnv(t)
			t.Setenv(old, "something")

			_, err := Load()
			if err == nil {
				t.Fatalf("%s loaded cleanly, so an operator who set it gets silence", old)
			}
			if !strings.Contains(err.Error(), replacement) {
				t.Errorf("the error does not name the replacement %s: %v", replacement, err)
			}
		})
	}
}

// TestRepairJobsDefaultsToNone, because a repair re-reads the whole of history and that is an
// operator's decision rather than a deploy's.
func TestRepairJobsDefaultsToNone(t *testing.T) {
	clearEnv(t)

	cfg, err := Load()
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if len(cfg.RepairJobs) != 0 {
		t.Errorf("RepairJobs defaults to %v, want empty", cfg.RepairJobs)
	}
}

// TestRepairBeforeMustParse, per the rule that a bad value is a startup error and never a
// silent fallback. Falling back here would give a zero time, which reads as "repair nothing"
// and would make an enabled job do nothing at all while reporting success.
func TestRepairBeforeMustParse(t *testing.T) {
	clearEnv(t)
	t.Setenv("PEREGRINE_REPAIR_JOBS", "associations")
	t.Setenv("PEREGRINE_REPAIR_BEFORE", "last tuesday")

	if _, err := Load(); err == nil {
		t.Fatal("an unparseable timestamp loaded cleanly")
	} else if !strings.Contains(err.Error(), "RFC3339") {
		t.Errorf("the error does not say what format is wanted: %v", err)
	}
}

// TestRepairJobsAndBoundaryLoad, the control.
//
// Note that an ENABLED job with no boundary is deliberately NOT a config error any more: the
// boundary now comes from the corpus, which config cannot see, so whether one exists is a
// question only the service can answer. It declines and logs rather than failing startup.
func TestRepairJobsAndBoundaryLoad(t *testing.T) {
	clearEnv(t)
	t.Setenv("PEREGRINE_REPAIR_JOBS", "associations,all")
	t.Setenv("PEREGRINE_REPAIR_BEFORE", "2026-08-09T21:00:00Z")

	cfg, err := Load()
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if len(cfg.RepairJobs) != 2 {
		t.Errorf("RepairJobs = %v, want two entries", cfg.RepairJobs)
	}
	if cfg.RepairBefore.IsZero() {
		t.Error("RepairBefore is zero after being set to a valid timestamp")
	}
}

// TestAPointsBaseTheLadderCanReachIsRefused.
//
// The third cross-field check, and the same relationship mistake as the two above: neither value
// is wrong on its own. A score floors at one, so once the base is spent every further rung is
// free, and the wait-or-guess trade the ladder exists to create quietly stops existing. That is
// worse than a knob wired to nothing, because the feature still LOOKS like it is working.
func TestAPointsBaseTheLadderCanReachIsRefused(t *testing.T) {
	for _, tc := range []struct{ name, base, levels string }{
		{"equal", "3", "3"},
		{"below", "2", "4"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			clearEnv(t)
			t.Setenv("PEREGRINE_WORDGAME_POINTS_BASE", tc.base)
			t.Setenv("PEREGRINE_WORDGAME_HINT_LEVELS", tc.levels)

			_, err := Load()
			if err == nil {
				t.Fatal("a points base the hint ladder can reach must be a startup error")
			}
			msg := err.Error()
			if !strings.Contains(msg, "PEREGRINE_WORDGAME_POINTS_BASE") ||
				!strings.Contains(msg, "PEREGRINE_WORDGAME_HINT_LEVELS") {
				t.Errorf("error must name both variables; got:\n%s", msg)
			}
		})
	}

	// With hints off there is no ladder to out-run, so the relationship does not apply and
	// refusing it would be a startup error about a feature that is not running.
	clearEnv(t)
	t.Setenv("PEREGRINE_WORDGAME_HINT_AFTER", "0s")
	t.Setenv("PEREGRINE_WORDGAME_POINTS_BASE", "1")
	t.Setenv("PEREGRINE_WORDGAME_HINT_LEVELS", "6")
	if _, err := Load(); err != nil {
		t.Errorf("the check fired with hints turned off: %v", err)
	}
}

// TestTheShippedDefaultsAgree, because the two cross-field rules above are only useful if the
// values an operator gets by doing nothing pass them. A default set that fails its own
// validation is a bot that will not start out of the box.
func TestTheShippedDefaultsAgree(t *testing.T) {
	clearEnv(t)
	cfg, err := Load()
	if err != nil {
		t.Fatalf("the shipped defaults do not load: %v", err)
	}
	if cfg.WordGamePointsBase <= cfg.WordGameHintLevels {
		t.Errorf("default base %d is not above default rungs %d",
			cfg.WordGamePointsBase, cfg.WordGameHintLevels)
	}
	if cfg.WordGameHintAfter >= cfg.WordGameTimeout {
		t.Errorf("default hint %v is not below default timeout %v",
			cfg.WordGameHintAfter, cfg.WordGameTimeout)
	}
}

// TestADbPathThatNamesAFileIsRefused, M31.
//
// PEREGRINE_DB_PATH changed meaning from one corpus file to a directory of per-guild corpora and
// deliberately kept its name: this repo's rule is rescale-and-refuse over rename, because a
// rename lets a stale /data/markov.db silently stop being read. The refusal is what makes that
// rule work, and it names the new shape rather than only saying no.
func TestADbPathThatNamesAFileIsRefused(t *testing.T) {
	clearEnv(t)

	file := filepath.Join(t.TempDir(), "markov.db")
	if err := os.WriteFile(file, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PEREGRINE_DB_PATH", file)

	_, err := Load()
	if err == nil {
		t.Fatal("a PEREGRINE_DB_PATH naming a file was accepted, so an operator upgrading would " +
			"get a directory called markov.db and a bot that learned nothing they recognized")
	}
	if !strings.Contains(err.Error(), "DIRECTORY") {
		t.Errorf("the refusal does not name the shape it wants: %v", err)
	}
}

// TestADbPathThatDoesNotExistYetIsFine, because the corpus set creates it. Only an existing
// non-directory is the stale-value case.
func TestADbPathThatDoesNotExistYetIsFine(t *testing.T) {
	clearEnv(t)
	t.Setenv("PEREGRINE_DB_PATH", filepath.Join(t.TempDir(), "corpora"))

	if _, err := Load(); err != nil {
		t.Errorf("a fresh corpus directory was refused: %v", err)
	}
}

// The games a server has when nobody says: everything but the wheel, which naming brings back.
// A switch from before PEREGRINE_GAMES is reported and changes nothing.
func TestGames(t *testing.T) {
	for in, want := range map[string][]string{
		"":                 defaultGames,
		"none":             nil,
		"wheel":            {GameWheel},
		" math , scramble": {GameMath, GameScramble},
	} {
		clearEnv(t)
		t.Setenv("PEREGRINE_GAMES", in)
		t.Setenv("PEREGRINE_ENABLE_WHEEL", "true")
		cfg, err := Load()
		if err != nil {
			t.Fatalf("%q: %v", in, err)
		}
		if !slices.Equal(cfg.Games, want) {
			t.Errorf("%q gives %v, want %v", in, cfg.Games, want)
		}
		if got := RetiredSet(); !slices.Equal(got, []string{"PEREGRINE_ENABLE_WHEEL"}) {
			t.Errorf("RetiredSet = %v", got)
		}
	}
	if slices.Contains(defaultGames, GameWheel) {
		t.Error("the wheel is on by default")
	}
}

// A game somebody had switched off stays off across the upgrade, until PEREGRINE_GAMES says.
func TestARetiredSwitchStillTurnsAGameOff(t *testing.T) {
	clearEnv(t)
	t.Setenv("PEREGRINE_ENABLE_WORD_GAMES", "false")
	cfg, err := Load()
	if err != nil || !slices.Equal(cfg.Games, []string{GameQuickdraw}) {
		t.Errorf("games %v, %v; want quickdraw alone", cfg.Games, err)
	}
	t.Setenv("PEREGRINE_GAMES", "math")
	if cfg, err = Load(); err != nil || !slices.Equal(cfg.Games, []string{GameMath}) {
		t.Errorf("games %v, %v; want what PEREGRINE_GAMES names", cfg.Games, err)
	}
}
