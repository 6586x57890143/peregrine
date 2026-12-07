package core

import (
	"encoding/json"
	"testing"

	"github.com/disgoorg/disgo/discord"
)

func TestApplicationPatch(t *testing.T) {
	synced := map[string]integrationConfig{guildInstall: {OAuth2InstallParams: &installParams{
		Scopes:      []string{"bot", "applications.commands"},
		Permissions: permissionsString,
	}}}

	if p := applicationPatch(application{Flags: flagMessageContentLimited, IntegrationTypesConfig: synced}); p != nil {
		t.Errorf("an app that already matches got a patch: %v", p)
	}
	// Verified apps hold the unlimited bit, which must not be "fixed" with a limited one.
	if p := applicationPatch(application{Flags: flagMessageContent, IntegrationTypesConfig: synced}); p != nil {
		t.Errorf("a verified app got a patch: %v", p)
	}

	// A fresh app: no intent, no install settings. Unwritable flags are not sent back.
	const unwritable = 1 << 23
	p := applicationPatch(application{Flags: unwritable | flagGuildMembersLimited})
	if got, want := p["flags"], flagGuildMembersLimited|flagMessageContentLimited; got != want {
		t.Errorf("flags = %v, want %v", got, want)
	}
	if _, ok := p["integration_types_config"]; !ok {
		t.Error("missing install settings were not written")
	}

	// A stale permissions number is rewritten; the flag is left alone.
	stale := map[string]integrationConfig{guildInstall: {OAuth2InstallParams: &installParams{
		Scopes: []string{"bot"}, Permissions: "2048",
	}}}
	p = applicationPatch(application{Flags: flagMessageContentLimited, IntegrationTypesConfig: stale})
	if _, ok := p["flags"]; ok {
		t.Error("flags rewritten when the intent was already on")
	}
	if _, ok := p["integration_types_config"]; !ok {
		t.Error("stale install settings were not rewritten")
	}
}

func TestPermissionsNumber(t *testing.T) {
	// docs/invite.md carries this number in its fallback link; update both together.
	if Permissions != 274878000192 {
		t.Errorf("Permissions = %d; update docs/invite.md to match", Permissions)
	}
}

// TestTheTranslationRoundTrips: an app Discord already has in sync, read through disgo, asks for
// nothing, and a fresh one's patch reaches disgo's update with both fields set. The decision is
// tested above on the local form; this pins the two translations around it.
func TestTheTranslationRoundTrips(t *testing.T) {
	var app discord.Application
	js := `{"id":"1","flags":` + "524288" + `,"integration_types_config":{"0":{"oauth2_install_params":` +
		`{"scopes":["applications.commands","bot"],"permissions":"` + permissionsString + `"}}}}`
	if err := json.Unmarshal([]byte(js), &app); err != nil {
		t.Fatal(err)
	}
	if p := applicationPatch(fromDiscord(app)); p != nil {
		t.Errorf("an app in sync, read through disgo, got a patch: %v", p)
	}
	u := toUpdate(applicationPatch(application{}))
	if u.Flags == nil || *u.Flags != discord.ApplicationFlags(flagMessageContentLimited) {
		t.Errorf("flags = %v, want the limited message content intent", u.Flags)
	}
	if u.IntegrationTypesConfig == nil {
		t.Fatal("install settings missing from the update")
	}
	got, _ := json.Marshal(u.IntegrationTypesConfig)
	if want := `{"0":{"oauth2_install_params":{"scopes":["applications.commands","bot"],"permissions":"` + permissionsString + `"}}}`; string(got) != want {
		t.Errorf("install settings = %s, want %s", got, want)
	}
}
