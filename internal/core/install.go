package core

import (
	"fmt"
	"maps"
	"slices"
	"strconv"

	"github.com/disgoorg/disgo/discord"
	"github.com/disgoorg/disgo/rest"
)

// Permissions is what adding peregrine to a server asks for, and the one place that says so.
// SyncApplication writes it into the app's Default Install Settings at boot, which is what
// Discord's bare install link (and peregrine.skua.lol, which redirects to it) asks a server
// for. A hand-built invite URL with a permissions number in it went stale the first time a
// feature needed a new bit; this cannot, because the deployed binary is the source.
const Permissions = discord.PermissionViewChannel |
	discord.PermissionReadMessageHistory |
	discord.PermissionSendMessages |
	discord.PermissionSendMessagesInThreads |
	discord.PermissionEmbedLinks | // leaderboard and wheel embeds, image previews
	discord.PermissionAddReactions |
	discord.PermissionManageMessages // tidying its own word-game posts

// permissionsString is Permissions as Discord writes it in install settings: a decimal string.
var permissionsString = strconv.FormatInt(int64(Permissions), 10)

// installScopes: slash commands are registered globally, so the install asks for both.
var installScopes = []string{"applications.commands", "bot"}

// Application flags (Discord's application object). Only the _LIMITED intent flags are
// writable through the API; they are how an unverified app (under 100 servers) holds a
// privileged intent. The unlimited bit is what verification grants and cannot be self-set.
const (
	flagPresenceLimited       = 1 << 13
	flagGuildMembersLimited   = 1 << 15
	flagMessageContent        = 1 << 18
	flagMessageContentLimited = 1 << 19
	writableFlags             = flagPresenceLimited | flagGuildMembersLimited | flagMessageContentLimited
)

// guildInstall is integration type 0. The decision below is made on these small local types,
// keyed and numbered the way Discord writes them, so it is tested without disgo's; fromDiscord
// and toUpdate are the only translation.
const guildInstall = "0"

type installParams struct {
	Scopes      []string `json:"scopes"`
	Permissions string   `json:"permissions"`
}

type integrationConfig struct {
	OAuth2InstallParams *installParams `json:"oauth2_install_params,omitempty"`
}

type application struct {
	Flags                  int                          `json:"flags"`
	IntegrationTypesConfig map[string]integrationConfig `json:"integration_types_config"`
}

// applicationPatch is what SyncApplication would send to make app match this binary, or nil
// when it already does. Pure, so the decision is tested without Discord.
func applicationPatch(app application) map[string]any {
	patch := map[string]any{}
	if app.Flags&(flagMessageContent|flagMessageContentLimited) == 0 {
		// Send only the writable bits, keeping any limited intent somebody ticked by hand.
		patch["flags"] = app.Flags&writableFlags | flagMessageContentLimited
	}
	want := installParams{Scopes: installScopes, Permissions: permissionsString}
	have, ok := app.IntegrationTypesConfig[guildInstall]
	if !ok || len(app.IntegrationTypesConfig) != 1 || have.OAuth2InstallParams == nil ||
		have.OAuth2InstallParams.Permissions != want.Permissions ||
		!slices.Equal(slices.Sorted(slices.Values(have.OAuth2InstallParams.Scopes)), installScopes) {
		// Guild install only: every command is guild-only and DMs are not learned.
		patch["integration_types_config"] = map[string]integrationConfig{guildInstall: {OAuth2InstallParams: &want}}
	}
	if len(patch) == 0 {
		return nil
	}
	return patch
}

// fromDiscord is app in the local form applicationPatch decides on.
func fromDiscord(app discord.Application) application {
	out := application{Flags: int(app.Flags), IntegrationTypesConfig: map[string]integrationConfig{}}
	for k, v := range app.IntegrationTypesConfig {
		c := integrationConfig{}
		if v.OAuth2InstallParams != nil {
			p := &installParams{Permissions: strconv.FormatInt(int64(v.OAuth2InstallParams.Permissions), 10)}
			for _, s := range v.OAuth2InstallParams.Scopes {
				p.Scopes = append(p.Scopes, string(s))
			}
			c.OAuth2InstallParams = p
		}
		out.IntegrationTypesConfig[strconv.Itoa(int(k))] = c
	}
	return out
}

// toUpdate is patch as disgo's update. Only the two keys applicationPatch writes exist.
func toUpdate(patch map[string]any) discord.ApplicationUpdate {
	var u discord.ApplicationUpdate
	if f, ok := patch["flags"].(int); ok {
		flags := discord.ApplicationFlags(f)
		u.Flags = &flags
	}
	if _, ok := patch["integration_types_config"]; ok {
		u.IntegrationTypesConfig = &discord.ApplicationIntegrationTypesConfig{
			discord.ApplicationIntegrationTypeGuildInstall: {OAuth2InstallParams: &discord.InstallParams{
				Scopes:      []discord.OAuth2Scope{discord.OAuth2ScopeApplicationsCommands, discord.OAuth2ScopeBot},
				Permissions: Permissions,
			}},
		}
	}
	return u
}

// Applications is the slice of disgo's REST client SyncApplication uses. rest.Rest satisfies it.
type Applications interface {
	GetCurrentApplication(opts ...rest.RequestOpt) (*discord.Application, error)
	UpdateCurrentApplication(applicationUpdate discord.ApplicationUpdate, opts ...rest.RequestOpt) (*discord.Application, error)
}

// SyncApplication makes the Discord application match what this binary needs: the Message
// Content intent switched on, and Default Install Settings asking for Permissions. It runs
// before OpenGateway so a fresh app identifies with the intent already granted instead of
// failing with 4014. It writes only when Discord's copy differs, so a restart costs one GET,
// and returns the fields it changed.
//
// Not routed through discordguard: this is configuration of the app itself, not of any guild,
// and happens before there is a guard. A verified app cannot self-grant the intent; that PATCH
// fails, the caller logs it, and OpenGateway still names the checkbox.
func SyncApplication(r Applications) ([]string, error) {
	app, err := r.GetCurrentApplication()
	if err != nil {
		return nil, fmt.Errorf("read application: %w", err)
	}
	patch := applicationPatch(fromDiscord(*app))
	if patch == nil {
		return nil, nil
	}
	if _, err := r.UpdateCurrentApplication(toUpdate(patch)); err != nil {
		return nil, fmt.Errorf("update application: %w", err)
	}
	return slices.Sorted(maps.Keys(patch)), nil
}
