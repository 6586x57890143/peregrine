package channels_test

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/disgoorg/disgo/discord"
	"github.com/disgoorg/snowflake/v2"

	"github.com/6586x57890143/peregrine/internal/activity"
	"github.com/6586x57890143/peregrine/internal/channels"
)

// fakeResolver is a state cache with holes in it, because a miss is the case everything here
// has to fail closed on.
type fakeResolver map[string]channels.Info

func (f fakeResolver) Channel(id string) (channels.Info, bool) {
	info, ok := f[id]
	return info, ok
}

func text(id, name string) channels.Info {
	return channels.Info{ID: id, Name: name, Text: true}
}

func tracker(t *testing.T, traffic map[string]int) *activity.Tracker {
	t.Helper()
	tr := activity.New(activity.Options{})
	for id, n := range traffic {
		for range n {
			tr.Note("g1", id, "someone")
		}
	}
	return tr
}

// TestBusiestPicksTheChannelWithTheMostTraffic, from the tracker rather than from Discord. The
// version this replaces paged every text channel in every guild fifty messages at a time.
func TestBusiestPicksTheChannelWithTheMostTraffic(t *testing.T) {
	tr := tracker(t, map[string]int{"quiet": 2, "loud": 9})
	res := fakeResolver{"quiet": text("quiet", "quiet"), "loud": text("loud", "memes")}

	if got := channels.Busiest(tr, res, time.Hour, nil, ""); got != "loud" {
		t.Errorf("Busiest = %q, want loud", got)
	}
}

// TestBusiestFiltersWhileChoosing. The old code scored every channel, picked the winner, and
// then rejected it if it was not on the allowlist, so a bot whose busiest channel was not
// listed posted nothing and logged a rejection every single cycle.
func TestBusiestFiltersWhileChoosing(t *testing.T) {
	tr := tracker(t, map[string]int{"allowed": 3, "busiest": 30})
	res := fakeResolver{"allowed": text("allowed", "allowed"), "busiest": text("busiest", "busiest")}

	if got := channels.Busiest(tr, res, time.Hour, []string{"allowed"}, ""); got != "allowed" {
		t.Errorf("Busiest with an allowlist = %q, want the busiest ALLOWED channel", got)
	}
}

// TestBusiestSkipsWhatItCannotIdentify. This decides where the bot speaks unprompted, so a
// channel missing from the state cache has to mean "not here": the alternative is posting into
// a channel whose type and NSFW flag are unknown.
func TestBusiestSkipsWhatItCannotIdentify(t *testing.T) {
	tr := tracker(t, map[string]int{"unknown": 50, "voice": 50, "nsfw": 50, "known": 2})
	res := fakeResolver{
		// "unknown" is deliberately absent.
		"voice": {ID: "voice", Name: "voice", Text: false},
		"nsfw":  {ID: "nsfw", Name: "nsfw-memes", Text: true},
		"known": text("known", "memes"),
	}

	if got := channels.Busiest(tr, res, time.Hour, nil, ""); got != "known" {
		t.Errorf("Busiest = %q, want the only identifiable, text, safe-for-work channel", got)
	}
}

// TestBusiestIsQuietOnAColdStart. The tracker is empty for the first window after a restart.
// Returning "" is correct: falling back to the state cache's LastMessageID would offer recency
// without volume, so a channel whose last message was 59 minutes ago could decide where the bot
// starts talking unprompted.
func TestBusiestIsQuietOnAColdStart(t *testing.T) {
	tr := activity.New(activity.Options{})
	res := fakeResolver{"c1": text("c1", "general")}

	if got := channels.Busiest(tr, res, time.Hour, nil, ""); got != "" {
		t.Errorf("Busiest on a cold start = %q, want empty", got)
	}
}

// TestTheGeneralBonusIsApplied. It is a judgement about where a bot is welcome to speak
// unprompted rather than a measurement, and it lives in one place so both callers share it.
func TestTheGeneralBonusIsApplied(t *testing.T) {
	// "memes" has more traffic, but not 1.5x more.
	tr := tracker(t, map[string]int{"general": 10, "memes": 13})
	res := fakeResolver{"general": text("general", "general"), "memes": text("memes", "memes")}

	if got := channels.Busiest(tr, res, time.Hour, nil, ""); got != "general" {
		t.Errorf("Busiest = %q, want general: the bonus is 1.5x and 10*1.5 beats 13", got)
	}
}

// TestBusiestIgnoresTrafficOutsideTheWindow.
//
// Time is moved rather than slept through, and rather than shrinking the window to a
// nanosecond: Windows' clock resolution is coarse enough that timestamps recorded microseconds
// ago can compare equal, so a tiny window is not reliably in the past.
func TestBusiestIgnoresTrafficOutsideTheWindow(t *testing.T) {
	now := time.Date(2026, 8, 9, 12, 0, 0, 0, time.UTC)
	tr := activity.New(activity.Options{Now: func() time.Time { return now }})
	for range 50 {
		tr.Note("g1", "stale", "someone")
	}
	res := fakeResolver{"stale": text("stale", "memes")}

	if got := channels.Busiest(tr, res, time.Hour, nil, ""); got != "stale" {
		t.Fatalf("Busiest = %q before the window moved, want stale", got)
	}
	now = now.Add(2 * time.Hour)
	if got := channels.Busiest(tr, res, time.Hour, nil, ""); got != "" {
		t.Errorf("Busiest = %q after the traffic aged out of the window, want empty", got)
	}
}

// TestAnEmptyAllowlistMeansNoRestriction, which is what an unset variable has to mean here: the
// restriction is applied by the feature that owns the allowlist, and an empty list reaching this
// function means the caller had nothing to restrict by.
func TestAnEmptyAllowlistMeansNoRestriction(t *testing.T) {
	tr := tracker(t, map[string]int{"c1": 5})
	res := fakeResolver{"c1": text("c1", "memes")}

	for _, allow := range [][]string{nil, {}, {""}} {
		if got := channels.Busiest(tr, res, time.Hour, allow, ""); got != "c1" {
			t.Errorf("Busiest with allow=%v = %q, want c1", allow, got)
		}
	}
}

// TestNotSafeForWorkChecksTheFlagAndTheName. A channel called "nsfw-memes" whose flag nobody
// set is still not somewhere to take media from or post it into.
func TestNotSafeForWorkChecksTheFlagAndTheName(t *testing.T) {
	cases := map[channels.Info]bool{
		{Name: "memes"}:                 false,
		{Name: "general"}:               false,
		{Name: "memes", NSFW: true}:     true,
		{Name: "nsfw"}:                  true,
		{Name: "NSFW-Memes"}:            true,
		{Name: "very-nsfw-stuff"}:       true,
		{Name: "not-safe", NSFW: false}: false,
	}
	for info, want := range cases {
		if got := info.NotSafeForWork(); got != want {
			t.Errorf("Info{Name:%q, NSFW:%v}.NotSafeForWork() = %v, want %v",
				info.Name, info.NSFW, got, want)
		}
	}
}

// chanOf is a channel as Discord sends it: disgo's channel fields are unexported, so a test
// builds one the way the gateway does.
func chanOf(t *testing.T, js string) discord.GuildChannel {
	t.Helper()
	var c discord.UnmarshalChannel
	if err := json.Unmarshal([]byte(js), &c); err != nil {
		t.Fatalf("channel %s: %v", js, err)
	}
	return c.Channel.(discord.GuildChannel)
}

// fakeCache is disgo's channel cache with holes in it.
type fakeCache map[snowflake.ID]discord.GuildChannel

func (f fakeCache) Channel(id snowflake.ID) (discord.GuildChannel, bool) {
	c, ok := f[id]
	return c, ok
}

// TestTheCacheResolverFailsClosed. No cache, a channel the cache has never seen, and an ID that
// is not a snowflake all have to report "no", because both questions this package answers
// decide whether the bot publishes something.
func TestTheCacheResolverFailsClosed(t *testing.T) {
	for name, c := range map[string]struct {
		cache channels.Cache
		id    string
	}{
		"nil cache":   {nil, "1"},
		"empty cache": {fakeCache{}, "1"},
		"not an id":   {fakeCache{}, "c1"},
	} {
		t.Run(name, func(t *testing.T) {
			if _, ok := channels.FromCache(c.cache).Channel(c.id); ok {
				t.Error("resolved a channel that the cache cannot know about")
			}
		})
	}
}

// TestTheCacheResolverReadsTheCache, so the fail-closed test above is not passing because the
// resolver never works. A thread takes its NSFW flag and its privacy from its channel.
func TestTheCacheResolverReadsTheCache(t *testing.T) {
	cache := fakeCache{
		10: chanOf(t, `{"id":"10","guild_id":"5","name":"memes","type":0,"nsfw":true}`),
		11: chanOf(t, `{"id":"11","guild_id":"5","name":"chat","type":11,"parent_id":"10"}`),
	}
	info, ok := channels.FromCache(cache).Channel("10")
	if !ok {
		t.Fatal("a channel in the cache did not resolve")
	}
	if info.Name != "memes" || !info.Text || !info.NSFW || info.GuildID != "5" || info.ID != "10" {
		t.Errorf("info = %+v, want the cached channel's name, guild, type and NSFW flag", info)
	}
	thread, ok := channels.FromCache(cache).Channel("11")
	if !ok || !thread.NSFW || thread.Text {
		t.Errorf("thread = %+v, %v: want its channel's NSFW flag and not a text channel", thread, ok)
	}
}

// TestAnAllowlistIsReadPerGuild, M31b.
//
// The lists that say where the bot may speak unprompted are flat sets of channel IDs, written
// when the bot was in one server. Read as a flat set they refuse every channel in every other
// server, which is how binding word games to one channel in one guild turned them off in all the
// rest. A list is a statement about the guilds it names.
func TestAnAllowlistIsReadPerGuild(t *testing.T) {
	res := fakeResolver{
		"a1": {ID: "a1", Name: "general", Text: true, GuildID: "111"},
		"a2": {ID: "a2", Name: "spam", Text: true, GuildID: "111"},
		"b1": {ID: "b1", Name: "general", Text: true, GuildID: "222"},
	}
	allow := []string{"a1"} // one channel, in guild 111 only

	if !channels.Allows(res, allow, "111", "a1") {
		t.Error("the listed channel was refused in its own guild")
	}
	if channels.Allows(res, allow, "111", "a2") {
		t.Error("an unlisted channel in a guild the list NAMES was allowed, so the list restricts nothing")
	}
	if !channels.Allows(res, allow, "222", "b1") {
		t.Error("a channel in a guild the list says nothing about was refused, which is the bug: " +
			"one guild's list silenced every other guild")
	}
	if !channels.Allows(res, nil, "111", "a2") {
		t.Error("an empty list restricted something; empty has always meant anywhere")
	}
}

// TestBusiestReadsItsAllowlistPerGuildToo, since interval-mode word games and the autonomous
// poster both choose through it and would otherwise never speak in a guild the list omits.
func TestBusiestReadsItsAllowlistPerGuildToo(t *testing.T) {
	tr := activity.New(activity.Options{})
	for i := 0; i < 5; i++ {
		tr.Note("222", "b1", "someone")
	}
	res := fakeResolver{
		"a1": {ID: "a1", Name: "general", Text: true, GuildID: "111"},
		"b1": {ID: "b1", Name: "general", Text: true, GuildID: "222"},
	}

	if got := channels.Busiest(tr, res, time.Hour, []string{"a1"}, ""); got != "b1" {
		t.Errorf("Busiest = %q, want b1: the allowlist names a channel in another guild, so it "+
			"says nothing about this one", got)
	}
}

// TestHidden. A channel is private when its @everyone overwrite denies View Channel, a
// private thread always is, and a public thread is as private as its channel.
func TestHidden(t *testing.T) {
	open := chanOf(t, `{"id":"20","guild_id":"5","type":0,"permission_overwrites":[{"id":"6","type":0,"allow":"0","deny":"1024"}]}`)
	staff := chanOf(t, `{"id":"21","guild_id":"5","type":0,"permission_overwrites":[{"id":"5","type":0,"allow":"0","deny":"1024"}]}`)
	thread := chanOf(t, `{"id":"22","guild_id":"5","type":11,"parent_id":"21"}`)
	private := chanOf(t, `{"id":"23","guild_id":"5","type":12,"parent_id":"20"}`)
	for name, c := range map[string]struct {
		ch, parent discord.GuildChannel
		want       bool
	}{
		"open":                   {open, nil, false},
		"staff":                  {staff, nil, true},
		"thread in staff":        {thread, staff, true},
		"thread in open":         {thread, open, false},
		"private thread":         {private, open, true},
		"unknown":                {nil, nil, true},
		"thread, parent unknown": {thread, nil, true},
	} {
		if got := channels.Hidden(c.ch, c.parent); got != c.want {
			t.Errorf("%s: Hidden = %v, want %v", name, got, c.want)
		}
	}
}
