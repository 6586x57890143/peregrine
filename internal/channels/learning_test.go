package channels_test

import (
	"slices"
	"testing"

	"github.com/6586x57890143/peregrine/internal/channels"
	"github.com/6586x57890143/peregrine/internal/dbtest"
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
	l := channels.NewLearning(set, seed)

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

	again := channels.NewLearning(set, seed)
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
