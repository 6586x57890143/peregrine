package games

import (
	"slices"
	"strings"
	"testing"

	"github.com/disgoorg/disgo/discord"

	"github.com/6586x57890143/peregrine/internal/discordguard"
)

// fakeLearning is LearnChannels over a map.
type fakeLearning struct {
	ids   map[string][]string
	saved map[string]bool
	sets  int
}

func (f *fakeLearning) List(g string) ([]string, bool) { return f.ids[g], f.saved[g] }
func (f *fakeLearning) Set(g string, ids []string) error {
	f.ids[g], f.saved[g] = ids, true
	f.sets++
	return nil
}

func learnRig(t *testing.T) (*Service, *fakeGuard, *fakeLearning) {
	t.Helper()
	l := &fakeLearning{ids: map[string][]string{testGuild: {"61"}}, saved: map[string]bool{}}
	opts := enabled()
	opts.Learning = l
	s, guard, _, _ := fixture(t, opts)
	return s, guard, l
}

func learnPress(who string, perms discord.Permissions, values ...string) *discordguard.Interaction {
	u := user(who)
	return &discordguard.Interaction{
		Type: discord.InteractionTypeComponent, GuildID: testGuild, ChannelID: "c1",
		User: u, Member: &discord.Member{User: u}, Permissions: perms,
		CustomID: learnSelect, MessageID: "70", Values: values,
	}
}

// TestThePanelShowsTheListAndWhereItCameFrom: the seeded list, said to be the env's until
// saved, with a select preloaded with it.
func TestThePanelShowsTheListAndWhereItCameFrom(t *testing.T) {
	s, guard, _ := learnRig(t)
	open := configInteraction("c1")
	open.Command = learnCommandName
	s.route(open)

	got := guard.responded()
	if len(got) != 1 || !got[0].ephemeral {
		t.Fatalf("responses %+v, want one ephemeral panel", got)
	}
	if !strings.Contains(got[0].content, "<#61>") || !strings.Contains(got[0].content, "PEREGRINE_LEARN_CHANNELS") {
		t.Errorf("panel %q should list <#61> and say it is the env list until saved", got[0].content)
	}
	pick := s.learnPanel(testGuild, "")[0].(discord.ContainerComponent).Components[2].(discord.ActionRowComponent).Components[0].(discord.ChannelSelectMenuComponent)
	if pick.CustomID != learnSelect || len(pick.DefaultValues) != 1 || pick.DefaultValues[0].ID.String() != "61" {
		t.Errorf("select %+v, want %s preloaded with 61", pick, learnSelect)
	}
}

// TestAnAdminsSelectionIsSavedWhole: the select's values replace the list, so unticking a
// channel removes it, and the card repaints with what changed.
func TestAnAdminsSelectionIsSavedWhole(t *testing.T) {
	s, guard, l := learnRig(t)
	s.route(learnPress(flake(500), discord.PermissionAdministrator, "62", "63"))

	if !slices.Equal(l.ids[testGuild], []string{"62", "63"}) {
		t.Fatalf("saved %v, want [62 63]", l.ids[testGuild])
	}
	guard.mu.Lock()
	defer guard.mu.Unlock()
	if len(guard.cards) != 1 || guard.cards[0].op != "update" || !strings.Contains(guard.cards[0].text, "learns from 2 channels") {
		t.Errorf("cards %+v, want the panel updated with the change", guard.cards)
	}
}

// TestSomebodyElsesSelectionChangesNothing: the panel is ephemeral, but the check is the
// handler's, never the client's.
func TestSomebodyElsesSelectionChangesNothing(t *testing.T) {
	s, guard, l := learnRig(t)
	s.route(learnPress(flake(500), 0, "62")) // not the bootstrap admin, and no Administrator
	if l.sets != 0 {
		t.Fatal("a member without Administrator changed what peregrine learns from")
	}
	if got := guard.responded(); len(got) != 1 || !got[0].ephemeral {
		t.Errorf("responses %+v, want one ephemeral refusal", got)
	}
}
