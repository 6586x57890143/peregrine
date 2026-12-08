package games

import (
	"log"
	"strings"

	"github.com/disgoorg/disgo/discord"
	"github.com/disgoorg/snowflake/v2"

	"github.com/6586x57890143/peregrine/internal/discordguard"
)

// /peregrine-config: which channels this server's peregrine learns from.
//
// Here rather than in a plugin of its own because authorization is one function,
// Service.Authorized, and a second command host would need a second check.
const (
	learnCommandName = "peregrine-config"
	learnPrefix      = "pc"
	learnSelect      = learnPrefix + ":learn"

	// learnMax is Discord's cap on a select menu's choices.
	learnMax = 25
)

// LearnChannels is the per-guild learn list: channels.Learning in production.
type LearnChannels interface {
	List(guildID string) (ids []string, saved bool)
	Set(guildID string, ids []string) error
}

func learnCommand() discord.SlashCommandCreate {
	return discord.SlashCommandCreate{
		Name:        learnCommandName,
		Description: "Choose the channels peregrine learns from",
		Contexts:    []discord.InteractionContextType{discord.InteractionContextTypeGuild},
	}
}

// handleLearnConfig opens the panel. Administrators only, like /wordgame-config: what is
// learned is what the bot can say back in every channel.
func (s *Service) handleLearnConfig(i *discordguard.Interaction) {
	if !s.Authorized(interactionRequester(i)) {
		s.guard.Respond(i, "you need Administrator here to choose what peregrine learns from", true)
		return
	}
	s.guard.RespondCard(i, true, s.learnPanel(i.GuildID, "")...)
}

// handleLearnSelect saves what the select now holds: the whole list, so removing a channel is
// unticking it.
func (s *Service) handleLearnSelect(i *discordguard.Interaction) {
	if i.CustomID != learnSelect || s.opts.Learning == nil {
		// A stale panel from another build. Answered, as every exit is.
		s.guard.Respond(i, "✗ that panel is out of date: run /"+learnCommandName+" again", true)
		return
	}
	if !s.Authorized(interactionRequester(i)) {
		s.guard.Respond(i, "you need Administrator here to choose what peregrine learns from", true)
		return
	}
	if err := s.opts.Learning.Set(i.GuildID, i.Values); err != nil {
		log.Printf("[CONFIG] saving the learn list for %s failed: %v", i.GuildID, err)
		s.guard.Respond(i, "✗ that did not save, so nothing changed. try again", true)
		return
	}
	note := "✓ learns from nothing here now"
	if n := len(i.Values); n > 0 {
		note = "✓ learns from " + plural(n, "channel")
	}
	s.guard.UpdateCard(i, s.learnPanel(i.GuildID, note)...)
}

// learnPanel is DESIGN.md's panel: the head, what just changed, the list with a bold key, and
// the select to change it. Mentions rather than names: they render as links and never notify.
func (s *Service) learnPanel(guildID, changed string) []discord.LayoutComponent {
	ids, saved := s.opts.Learning.List(guildID)
	parts := []discord.ContainerSubComponent{
		discord.NewTextDisplay("**peregrine** · learning\n-# what she learns from is what she can say again, anywhere"),
	}
	if changed != "" {
		parts = append(parts, discord.NewTextDisplay(changed))
	}
	list := "nothing yet: pick channels below"
	if len(ids) > 0 {
		mentions := make([]string, len(ids))
		for n, id := range ids {
			mentions[n] = "<#" + id + ">"
		}
		list = strings.Join(mentions, " ")
	}
	lines := "**learns from** " + list
	if !saved && len(ids) > 0 {
		lines += "\n-# from PEREGRINE_LEARN_CHANNELS until saved here"
	}
	lines += "\n-# leave staff and nsfw channels off"
	parts = append(parts, discord.NewTextDisplay(lines))

	pick := discord.NewChannelSelectMenu(learnSelect, "channels to learn from").
		WithMinValues(0).
		WithMaxValues(learnMax).
		WithChannelTypes(discord.ChannelTypeGuildText, discord.ChannelTypeGuildNews,
			discord.ChannelTypeGuildForum, discord.ChannelTypeGuildVoice)
	for _, id := range ids[:min(len(ids), learnMax)] {
		if sf, err := snowflake.Parse(id); err == nil {
			pick.DefaultValues = append(pick.DefaultValues, discord.NewSelectMenuDefaultChannel(sf))
		}
	}
	parts = append(parts, discord.NewActionRow(pick))
	return []discord.LayoutComponent{discord.NewContainer(parts...).WithAccentColor(accentInfo)}
}
