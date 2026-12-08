package channels_test

import (
	"slices"
	"testing"

	"github.com/6586x57890143/peregrine/internal/channels"
	"github.com/6586x57890143/peregrine/internal/dbtest"
	"github.com/6586x57890143/peregrine/internal/storage"
)

const (
	guildA = "100000000000000001"
	guildB = "100000000000000002"
)

// TestALearnListIsPerGuildAndSurvivesARestart. Until a guild saves one, the env seed applies;
// a saved list overrides it for that guild only, is read back by a fresh Learning (a
// restart), and an empty saved list means nothing, not the seed.
func TestALearnListIsPerGuildAndSurvivesARestart(t *testing.T) {
	set := dbtest.Set(t)
	seed := channels.NewLearned([]string{"9"})
	l := channels.NewLearning(set, seed, nil)

	if !l.Has(guildA, "9", "") || l.Has(guildA, "7", "") {
		t.Fatal("before any save, the env seed should decide")
	}
	if err := l.Set(guildA, []string{"7", "8"}); err != nil {
		t.Fatal(err)
	}
	if !l.Has(guildA, "7", "") || !l.Has(guildA, "8", "thread parent ignored") || l.Has(guildA, "9", "") {
		t.Error("the saved list did not replace the seed in its guild")
	}
	if !l.Has(guildA, "55", "8") {
		t.Error("a thread in a listed channel is not learned")
	}
	if !l.Has(guildB, "9", "") {
		t.Error("saving one guild's list changed another's")
	}

	again := channels.NewLearning(set, seed, nil)
	if ids, saved := again.List(guildA); !saved || !slices.Equal(ids, []string{"7", "8"}) {
		t.Errorf("after a restart List = %v, saved %v; want the saved list", ids, saved)
	}
	if err := again.Set(guildB, nil); err != nil {
		t.Fatal(err)
	}
	if again.Has(guildB, "9", "") {
		t.Error("an empty saved list fell back to the seed")
	}
	if again.Has("", "9", "") {
		t.Error("a DM was learned")
	}
}

// TestAGuildWithNoCorpusGetsTheSeedWithoutAFile: asking is not learning. A corpus file takes a
// PEREGRINE_MAX_GUILD_CORPORA slot and puts the guild in every fan-out.
func TestAGuildWithNoCorpusGetsTheSeedWithoutAFile(t *testing.T) {
	set := dbtest.Set(t)
	l := channels.NewLearning(set, channels.NewLearned([]string{"9"}), nil)
	if !l.Has(guildA, "9", "") {
		t.Fatal("the seed did not apply")
	}
	if got := set.Guilds(); len(got) != 0 {
		t.Errorf("checking a channel created corpora %v", got)
	}
}

// TestASavedListThatDoesNotDecodeLearnsNothing: it may be the list that took a staff channel
// off the seed, so falling back to the seed would fail open.
func TestASavedListThatDoesNotDecodeLearnsNothing(t *testing.T) {
	set := dbtest.Set(t)
	store := dbtest.Guild(t, set, guildA)
	if err := store.Update(func(w *storage.Writer) error {
		return w.PutBlob(storage.BlobConfig, "learnChannels", []byte("{not json"))
	}); err != nil {
		t.Fatal(err)
	}
	l := channels.NewLearning(set, channels.NewLearned([]string{"9"}), nil)
	if l.Has(guildA, "9", "") {
		t.Error("an unreadable saved list fell back to the seed")
	}
}

// TestTheSeedIsListedOnlyWhereItsChannelsAre: PEREGRINE_LEARN_CHANNELS spans every guild, and
// one guild's panel must not show or save another's channels.
func TestTheSeedIsListedOnlyWhereItsChannelsAre(t *testing.T) {
	cache := fakeCache{
		111: chanOf(t, `{"id":"111","type":0,"guild_id":"`+guildA+`","name":"a"}`),
		222: chanOf(t, `{"id":"222","type":0,"guild_id":"`+guildB+`","name":"b"}`),
	}
	l := channels.NewLearning(dbtest.Set(t), channels.NewLearned([]string{"111", "222"}), cache)
	if ids, saved := l.List(guildB); saved || !slices.Equal(ids, []string{"222"}) {
		t.Errorf("List(B) = %v, %v; want [222] from the seed", ids, saved)
	}
}
