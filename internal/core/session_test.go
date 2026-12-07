package core

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"iter"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/disgoorg/disgo/bot"
	"github.com/disgoorg/disgo/discord"
	"github.com/disgoorg/disgo/events"
	"github.com/disgoorg/disgo/gateway"
	"github.com/disgoorg/snowflake/v2"
	"github.com/gorilla/websocket"
)

// A rejected identify names the checkbox to tick, a stalled handshake says it timed out, and
// both keep the cause for errors.Is.
func TestAFailedOpenSaysWhatToDo(t *testing.T) {
	if explainOpen(nil, time.Second) != nil {
		t.Fatal("a clean open became an error")
	}
	refused := fmt.Errorf("failed to open gateway connection: %w", &websocket.CloseError{Code: 4014, Text: "Disallowed intent(s)."})
	err := explainOpen(refused, time.Second)
	if !strings.Contains(err.Error(), "Message Content Intent") || !errors.Is(err, refused) {
		t.Errorf("4014: %v", err)
	}
	err = explainOpen(context.DeadlineExceeded, 45*time.Second)
	if !strings.Contains(err.Error(), "no READY from Discord within 45s") || !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("timeout: %v", err)
	}
	other := errors.New("dial tcp: no route")
	if err := explainOpen(other, time.Second); !errors.Is(err, other) || strings.Contains(err.Error(), "Message Content") {
		t.Errorf("other: %v", err)
	}
}

// TestNewClientRequestsTheIntentsThatMatter pins them. Guilds is the one that was once
// missing: without it the guild cache is always empty, so custom emote resolution never
// succeeded and the NSFW check fell back to a REST call on every message (SPEC.md section 8,
// finding 7). Reactions are the tuning export's engagement signal.
func TestNewClientRequestsTheIntentsThatMatter(t *testing.T) {
	// disgo reads the application ID out of the token's first segment.
	c, err := NewClient(base64.RawStdEncoding.EncodeToString([]byte("123456789")) + ".x.y")
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	got := c.Gateway.Intents()
	for name, want := range map[string]gateway.Intents{
		"Guilds":                gateway.IntentGuilds,
		"GuildMessages":         gateway.IntentGuildMessages,
		"GuildMessageReactions": gateway.IntentGuildMessageReactions,
		"MessageContent":        gateway.IntentMessageContent,
	} {
		if !got.Has(want) {
			t.Errorf("intent %s is not requested", name)
		}
	}
	if got.Has(gateway.IntentGuildMembers) || got.Has(gateway.IntentGuildPresences) {
		t.Error("a privileged intent the bot does not use is requested; each one is a 4014 waiting to happen")
	}
}

type fakeEmojis map[snowflake.ID][]discord.Emoji

func (f fakeEmojis) Emojis(guildID snowflake.ID) iter.Seq[discord.Emoji] {
	return slices.Values(f[guildID])
}

// A :shortcode: resolves against the guild being answered. Across every guild, a member
// who owns another server the bot is in could have :name: come out as their emote here.
func TestEmojiResolvesInItsOwnGuildOnly(t *testing.T) {
	e := CacheEmoji(fakeEmojis{
		10: {{ID: 1, Name: "ours"}},
		20: {{ID: 2, Name: "pic"}, {ID: 3, Name: "wiggle", Animated: true}},
	})
	home := e.InGuild("10")
	if _, ok := home.ResolveEmoji("pic"); ok {
		t.Error("an emote from another guild resolved")
	}
	if got, ok := home.ResolveEmoji("ours"); !ok || got != "<:ours:1>" {
		t.Errorf("own emote = %q, %v", got, ok)
	}
	if got, ok := e.InGuild("20").ResolveEmoji("wiggle"); !ok || got != "<a:wiggle:3>" {
		t.Errorf("animated emote = %q, %v, want the a: form or it renders as text", got, ok)
	}
	if _, ok := e.InGuild("10").ResolveEmoji("nope"); ok {
		t.Error("an unknown shortcode resolved")
	}
}

func TestTheEmojiResolverSurvivesNothing(t *testing.T) {
	if _, ok := CacheEmoji(nil).InGuild("10").ResolveEmoji("x"); ok {
		t.Error("a nil cache resolved something")
	}
	if _, ok := CacheEmoji(fakeEmojis{}).ResolveEmoji("x"); ok {
		t.Error("an unscoped resolver resolved something")
	}
	if _, ok := CacheEmoji(fakeEmojis{}).InGuild("").ResolveEmoji("x"); ok {
		t.Error("a DM resolved something")
	}
}

// A purge reaches listeners as one MessageDeleteBulk, never as a delete per message: the split
// form is up to a hundred dispatcher jobs and write transactions per purge.
func TestAPurgeIsOneEvent(t *testing.T) {
	c, err := NewClient(base64.RawStdEncoding.EncodeToString([]byte("123456789")) + ".x.y")
	if err != nil {
		t.Fatal(err)
	}
	var bulks, singles int
	var got []snowflake.ID
	c.AddEventListeners(
		bot.NewListenerFunc(func(e *MessageDeleteBulk) { bulks++; got = e.IDs }),
		bot.NewListenerFunc(func(*events.GuildMessageDelete) { singles++ }),
	)
	guild := snowflake.ID(10)
	c.EventManager.HandleGatewayEvent(c.Gateway, gateway.EventTypeMessageDeleteBulk, 1,
		gateway.EventMessageDeleteBulk{IDs: []snowflake.ID{1, 2, 3}, ChannelID: 20, GuildID: &guild})
	if bulks != 1 || singles != 0 || len(got) != 3 {
		t.Fatalf("bulk events %d, single deletes %d, ids %v", bulks, singles, got)
	}
}
