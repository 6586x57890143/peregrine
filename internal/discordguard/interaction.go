package discordguard

import (
	"encoding/json"
	"time"

	"github.com/disgoorg/disgo/discord"
	"github.com/disgoorg/snowflake/v2"
)

// Interaction is everything peregrine reads from a Discord interaction, lifted out of disgo's
// types once, at the edge.
//
// disgo's interaction data keeps its fields unexported and reads options through accessors, so
// a feature reading it directly could only be tested by hand-writing gateway JSON for every
// case, and the games plugin alone has three thousand lines of tests that build interactions.
// This is plain data: a test fills in the fields it means.
//
// Reading the payload happens in FromDiscord and nowhere else, which is also where the comma-ok
// rule lives: an interaction's type and its data are two independent fields off the wire, and a
// payload where they disagree is read as having no data rather than panicking the goroutine.
type Interaction struct {
	ID    snowflake.ID
	Token string
	Type  discord.InteractionType
	// At is the time in the interaction's own snowflake: when Discord received the press,
	// never when it reached the bot.
	At time.Time

	GuildID   string
	ChannelID string

	User discord.User
	// Member is the caller as a guild member, nil outside a guild.
	Member *discord.Member
	// Permissions are the member's computed permissions in this channel, from Discord.
	Permissions discord.Permissions
	// Roles are the member's role IDs.
	Roles []string

	// Command and Sub name an application command and its chosen subcommand. Options are the
	// leaf options, the subcommand's when there is one.
	Command string
	Sub     string
	Options map[string]Option

	// CustomID is a component's or a modal's custom_id.
	CustomID string
	// Values are a channel select's chosen channel IDs; empty when nothing is chosen.
	Values []string
	// MessageID is the message a component was pressed on, or the one whose button opened a
	// modal; "" otherwise.
	MessageID string
	// Fields are a modal's text inputs by custom_id.
	Fields map[string]string
}

// Option is one command option's value. A mentionable's target is resolved from Discord's own
// resolved data and never guessed, because role and user snowflakes come from the same space:
// an unresolvable target leaves Mention empty.
type Option struct {
	String  string
	Int     int
	Bool    bool
	Mention string
	Role    bool
}

// FromDiscord reads i. A type this bot does not handle comes back with no data, never a panic.
func FromDiscord(i discord.Interaction) *Interaction {
	if i == nil {
		return nil
	}
	out := &Interaction{
		ID:    i.ID(),
		Token: i.Token(),
		Type:  i.Type(),
		At:    i.ID().Time(),
		User:  i.User(),
	}
	// The channel is an embedded interface, nil when the payload carries none.
	if ch := i.Channel(); ch.MessageChannel != nil {
		out.ChannelID = ch.ID().String()
	}
	if g := i.GuildID(); g != nil {
		out.GuildID = g.String()
	}
	if m := i.Member(); m != nil {
		member := m.Member
		out.Member = &member
		out.Permissions = m.Permissions
		for _, r := range m.RoleIDs {
			out.Roles = append(out.Roles, r.String())
		}
	}
	switch v := i.(type) {
	case discord.ApplicationCommandInteraction:
		if d, ok := v.Data.(discord.SlashCommandInteractionData); ok {
			out.Command = d.CommandName()
			if d.SubCommandName != nil {
				out.Sub = *d.SubCommandName
			}
			out.Options = options(d)
		}
	case discord.ComponentInteraction:
		if v.Data != nil {
			out.CustomID = v.Data.CustomID()
		}
		if d, ok := v.Data.(discord.ChannelSelectMenuInteractionData); ok {
			for _, id := range d.Values {
				out.Values = append(out.Values, id.String())
			}
		}
		if v.Message.ID != 0 {
			out.MessageID = v.Message.ID.String()
		}
	case discord.ModalSubmitInteraction:
		out.CustomID = v.Data.CustomID
		if v.Message != nil {
			out.MessageID = v.Message.ID.String()
		}
		out.Fields = map[string]string{}
		for c := range v.Data.AllComponents() {
			if in, ok := c.(discord.TextInputComponent); ok {
				out.Fields[in.CustomID] = in.Value
			}
		}
	}
	return out
}

func options(d discord.SlashCommandInteractionData) map[string]Option {
	out := make(map[string]Option, len(d.Options))
	for name, o := range d.Options {
		var v Option
		switch o.Type {
		case discord.ApplicationCommandOptionTypeString:
			_ = json.Unmarshal(o.Value, &v.String)
		case discord.ApplicationCommandOptionTypeInt:
			_ = json.Unmarshal(o.Value, &v.Int)
		case discord.ApplicationCommandOptionTypeBool:
			_ = json.Unmarshal(o.Value, &v.Bool)
		case discord.ApplicationCommandOptionTypeMentionable, discord.ApplicationCommandOptionTypeUser,
			discord.ApplicationCommandOptionTypeRole:
			var id snowflake.ID
			if json.Unmarshal(o.Value, &id) == nil {
				if _, ok := d.Resolved.Roles[id]; ok {
					v.Mention, v.Role = id.String(), true
				} else if _, ok := d.Resolved.Users[id]; ok {
					v.Mention = id.String()
				}
			}
		}
		out[name] = v
	}
	return out
}
