package discordguard

import (
	"testing"

	"github.com/disgoorg/disgo/discord"
)

// interactionOf decodes a gateway INTERACTION_CREATE payload the way disgo does.
func interactionOf(t *testing.T, raw string) discord.Interaction {
	t.Helper()
	i, err := discord.UnmarshalInteraction([]byte(raw))
	if err != nil {
		t.Fatalf("decode: %v", err)
	}
	return i
}

const member = `"guild_id":"10","channel":{"id":"20","type":0},"channel_id":"20",
	"member":{"user":{"id":"30","username":"steve"},"roles":["40","41"],"permissions":"8"}`

func TestASlashSubcommandIsReadToItsLeafOptions(t *testing.T) {
	i := FromDiscord(interactionOf(t, `{"id":"1","application_id":"2","type":2,"token":"tok",`+member+`,
		"data":{"id":"3","name":"game","type":1,"options":[{"name":"wordgame","type":1,"options":[
			{"name":"word","type":3,"value":"banana"},{"name":"count","type":4,"value":5}]}]}}`))
	if i.Command != "game" || i.Sub != "wordgame" {
		t.Fatalf("command %q sub %q", i.Command, i.Sub)
	}
	if i.Options["word"].String != "banana" || i.Options["count"].Int != 5 {
		t.Errorf("options %+v", i.Options)
	}
	if i.GuildID != "10" || i.ChannelID != "20" || i.User.ID.String() != "30" || i.Token != "tok" {
		t.Errorf("ids %+v", i)
	}
	if !i.Permissions.Has(discord.PermissionAdministrator) || len(i.Roles) != 2 || i.Roles[0] != "40" {
		t.Errorf("permissions %v roles %v", i.Permissions, i.Roles)
	}
	if i.Member == nil || i.Member.User.Username != "steve" {
		t.Errorf("member %+v", i.Member)
	}
	if i.At.IsZero() {
		t.Error("no time from the interaction's snowflake")
	}
}

// Role and user snowflakes share a space, so which one a mentionable names comes from Discord's
// resolved data, and a target missing from it is dropped rather than guessed.
func TestAMentionableIsResolvedNeverGuessed(t *testing.T) {
	i := FromDiscord(interactionOf(t, `{"id":"1","application_id":"2","type":2,"token":"t",`+member+`,
		"data":{"id":"3","name":"wordgame-config","type":1,"options":[
			{"name":"allow","type":9,"value":"40"},{"name":"deny","type":9,"value":"31"},
			{"name":"other","type":9,"value":"99"}],
			"resolved":{"roles":{"40":{"id":"40","name":"mods","permissions":"0"}},
				"users":{"31":{"id":"31","username":"carol"}}}}}`))
	if o := i.Options["allow"]; o.Mention != "40" || !o.Role {
		t.Errorf("allow %+v, want role 40", o)
	}
	if o := i.Options["deny"]; o.Mention != "31" || o.Role {
		t.Errorf("deny %+v, want user 31", o)
	}
	if o := i.Options["other"]; o.Mention != "" {
		t.Errorf("an unresolved target was guessed: %+v", o)
	}
}

func TestAPressCarriesItsCustomIDAndMessage(t *testing.T) {
	i := FromDiscord(interactionOf(t, `{"id":"1","application_id":"2","type":3,"token":"t",`+member+`,
		"message":{"id":"50","channel_id":"20","content":"","author":{"id":"2","username":"bot"}},
		"data":{"custom_id":"lb:local:2","component_type":2}}`))
	if i.CustomID != "lb:local:2" || i.MessageID != "50" || i.Command != "" {
		t.Errorf("got %+v", i)
	}
}

func TestAChannelSelectCarriesItsChannels(t *testing.T) {
	i := FromDiscord(interactionOf(t, `{"id":"1","application_id":"2","type":3,"token":"t",`+member+`,
		"message":{"id":"50","channel_id":"20","content":"","author":{"id":"2","username":"bot"}},
		"data":{"custom_id":"pc:learn","component_type":8,"values":["61","62"],"resolved":{"channels":{}}}}`))
	if i.CustomID != "pc:learn" || len(i.Values) != 2 || i.Values[0] != "61" || i.Values[1] != "62" {
		t.Errorf("got %+v", i)
	}
}

func TestAModalsInputsAreReadThroughTheirLabels(t *testing.T) {
	i := FromDiscord(interactionOf(t, `{"id":"1","application_id":"2","type":5,"token":"t",`+member+`,
		"message":{"id":"50","channel_id":"20","content":"","author":{"id":"2","username":"bot"}},
		"data":{"custom_id":"wof:solve:4","components":[
			{"type":18,"id":1,"component":{"type":4,"id":2,"custom_id":"t","value":"hello world"}}]}}`))
	if i.CustomID != "wof:solve:4" || i.Fields["t"] != "hello world" || i.MessageID != "50" {
		t.Errorf("got %+v", i)
	}
}

func TestNothingIsNothing(t *testing.T) {
	if FromDiscord(nil) != nil {
		t.Error("a nil interaction produced one")
	}
}

// A payload with no channel object reads as no channel, not a nil dereference on the gateway
// goroutine.
func TestAnInteractionWithNoChannelDoesNotPanic(t *testing.T) {
	i := FromDiscord(interactionOf(t, `{"id":"1","application_id":"2","type":3,"token":"t",
		"guild_id":"10","member":{"user":{"id":"30","username":"steve"},"roles":[],"permissions":"0"},
		"data":{"custom_id":"x","component_type":2}}`))
	if i.ChannelID != "" || i.CustomID != "x" {
		t.Errorf("got %+v", i)
	}
}
