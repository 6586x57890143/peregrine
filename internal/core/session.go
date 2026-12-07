package core

import (
	"context"
	"errors"
	"fmt"
	"iter"
	"log/slog"
	"net/http"
	"time"

	"github.com/disgoorg/disgo"
	"github.com/disgoorg/disgo/bot"
	"github.com/disgoorg/disgo/bot/handlers"
	"github.com/disgoorg/disgo/cache"
	"github.com/disgoorg/disgo/discord"
	"github.com/disgoorg/disgo/events"
	"github.com/disgoorg/disgo/gateway"
	"github.com/disgoorg/disgo/rest"
	"github.com/disgoorg/snowflake/v2"
	"github.com/gorilla/websocket"

	"github.com/6586x57890143/peregrine/internal/discordguard"
)

// NewClient builds the single shared disgo client.
//
// IntentGuilds is not a performance tweak. Without it the guild cache is always empty, and two
// things depend on it:
//
//   - Custom emote output. The :shortcode: resolver walks the guild's cached emotes to turn a
//     learned shortcode into a real <a:name:id> reference. In a meme-heavy server the server's
//     own emotes are most of the register, which makes this an engagement bug before it is
//     anything else.
//   - The NSFW and privacy checks. With no cached channels every check would be a REST call
//     on every single message, the largest rate-limit consumer the bot ever had.
//
// One intent fixes both (SPEC.md section 8, finding 7). The caches kept are exactly what the
// bot reads: guilds (owner), channels (NSFW, privacy, names), roles (a member's permissions in
// a channel) and emotes. Members are not cached by disgo without the privileged members
// intent; internal/names keeps its own bounded cache, seeded from messages.
//
// IntentGuildMessageReactions is the tuning export's half. It is NOT privileged, so it cannot
// cause the 4014 close code OpenGateway diagnoses, and it buys the only engagement
// signal the bot can observe without asking Discord for anything: whether somebody reacted to
// what it said. It is requested unconditionally, because an intent is negotiated once at
// identify and making it conditional would make turning the export on need a reconnect.
//
// MESSAGE CONTENT is privileged and is what the bot exists for: without it Discord refuses the
// connection outright and peregrine can read nothing. That is why callers open through
// core.OpenGateway, which names it.
//
// Every REST call goes through discordguard.Brake: every refused request counts toward
// Discord's invalid request limit for the IP foundry's four bots share. And every request
// carries allowed mentions that parse nothing, so a send that forgot to set them still pings
// nobody (the guard sets them too; this is the floor under it).
func NewClient(token string) (*bot.Client, error) {
	brake := discordguard.Brake(http.DefaultTransport, func(n int) {
		slog.Error("discord: braked, too many refused requests; holding off so the ip isn't banned", "count", n)
	})
	c, err := disgo.New(token,
		bot.WithLogger(slog.Default()),
		bot.WithRestClientConfigOpts(rest.WithHTTPClient(&http.Client{Timeout: 20 * time.Second, Transport: brake})),
		bot.WithRestConfigOpts(rest.WithDefaultAllowedMentions(discordguard.NoPings())),
		bot.WithGatewayConfigOpts(gateway.WithIntents(
			gateway.IntentGuilds,
			gateway.IntentGuildMessages,
			gateway.IntentGuildMessageReactions,
			gateway.IntentMessageContent,
		)),
		bot.WithCacheConfigOpts(cache.WithCaches(cache.FlagGuilds|cache.FlagChannels|cache.FlagRoles|cache.FlagEmojis)),
		bot.WithEventManagerConfigOpts(bot.WithGatewayHandlers(gatewayHandlers())),
	)
	if err != nil {
		return nil, fmt.Errorf("create client: %w", err)
	}
	return c, nil
}

// MessageDeleteBulk is one moderator purge, kept whole.
//
// disgo's own handler splits MESSAGE_DELETE_BULK into a delete event per message, which turns
// a 100-message purge into 100 units of work and 100 write transactions: a few purges in a
// row overflow the dispatcher, and every dropped revocation leaves a deleted image in the
// repost pool for good. This event replaces that handler, so a purge is one unit again.
type MessageDeleteBulk struct {
	*events.GenericEvent
	gateway.EventMessageDeleteBulk
}

// gatewayHandlers is disgo's set with the bulk delete kept whole. The split handler also
// pruned the message cache and a thread's message count; there is no message cache here, and
// the count is cosmetic.
func gatewayHandlers() map[gateway.EventType]bot.GatewayEventHandler {
	h := handlers.GetGatewayHandlers()
	h[gateway.EventTypeMessageDeleteBulk] = bot.NewGatewayEventHandler(gateway.EventTypeMessageDeleteBulk,
		func(c *bot.Client, seq, shard int, e gateway.EventMessageDeleteBulk) {
			c.EventManager.DispatchEvent(&MessageDeleteBulk{GenericEvent: events.NewGenericEvent(c, seq, shard), EventMessageDeleteBulk: e})
		})
	return h
}

// readyTimeout bounds how long OpenGateway waits for Discord's READY. Generous relative to a
// healthy connect, which takes a second or two: impatient is a crash loop on a slow network,
// patient is only a slower failure on a broken one.
const readyTimeout = 45 * time.Second

// OpenGateway connects and returns once Discord has sent READY, or explains why it did not.
//
// disgo's Open already blocks until READY, retrying failed connects with backoff, so on its
// own a handshake that never completes hangs startup forever, and a rejected identify comes
// back as a bare websocket close. For peregrine both are close to invisible: a process that
// holds no gateway learns nothing and replies to nobody, which looks like a quiet channel. So
// the wait is bounded and the one rejection an operator can fix is named.
func OpenGateway(ctx context.Context, c *bot.Client) error {
	ctx, cancel := context.WithTimeout(ctx, readyTimeout)
	defer cancel()
	return explainOpen(c.OpenGateway(ctx), readyTimeout)
}

// explainOpen turns OpenGateway's failures into errors that say what to do.
func explainOpen(err error, timeout time.Duration) error {
	var closed *websocket.CloseError
	switch {
	case err == nil:
		return nil
	case errors.As(err, &closed) && closed.Code == 4014:
		// Disallowed intents: the application was not granted a privileged intent it asked for.
		return fmt.Errorf("discord refused the connection (4014, disallowed intents): tick "+
			"\"Message Content Intent\" under Bot in the Discord Developer Portal. Peregrine cannot "+
			"run without it: reading messages is the entire point: %w", err)
	case errors.Is(err, context.DeadlineExceeded):
		return fmt.Errorf("no READY from Discord within %s: %w", timeout, err)
	default:
		return fmt.Errorf("open discord gateway: %w", err)
	}
}

// CacheEmoji resolves a :shortcode: against the guild emotes disgo has cached.
//
// It lives here because core owns the client, and it is the seam that keeps disgo out of
// internal/text: that package declares the minimal EmojiResolver interface it needs and this
// satisfies it structurally, so the sentence cleaner is testable with a two-line fake instead
// of a gateway connection. In a meme server the server's own emotes are most of the register
// (SPEC.md section 8, finding 7).
func CacheEmoji(c EmojiCache) Emoji { return Emoji{c: c} }

// EmojiCache is the slice of disgo's cache CacheEmoji reads. cache.Caches satisfies it.
type EmojiCache interface {
	Emojis(guildID snowflake.ID) iter.Seq[discord.Emoji]
}

// EmojiResolver is the shape internal/text's sentence cleaner needs. Declared here rather
// than imported so core keeps its own dependency list, and satisfied structurally at the
// call site: an interface value with a compatible method set assigns across packages.
type EmojiResolver interface {
	ResolveEmoji(name string) (string, bool)
}

// Emoji resolves shortcodes, scoped to one guild by InGuild.
type Emoji struct {
	c EmojiCache
	// guild is the one guild whose emotes resolve; zero resolves nothing.
	guild snowflake.ID
}

// InGuild is the resolver for guildID's own emotes alone. Across every guild, a member who
// owns another server the bot is in could have :name: come out as their emote.
func (e Emoji) InGuild(guildID string) interface{ ResolveEmoji(string) (string, bool) } {
	g, _ := snowflake.Parse(guildID)
	return Emoji{c: e.c, guild: g}
}

// ResolveEmoji returns the <:name:id> form of the guild's emote, or false.
//
// An unknown shortcode returns false rather than an empty string, and the caller leaves the
// text alone: a word between colons that no guild has an emote for is ordinary text, and
// mangling it would be worse than ignoring it, because the corpus is full of things people
// typed. With no guild set nothing resolves: an emote from somewhere else is not this
// server's register.
func (e Emoji) ResolveEmoji(name string) (string, bool) {
	if e.c == nil || e.guild == 0 {
		return "", false
	}
	for emoji := range e.c.Emojis(e.guild) {
		if emoji.Name == name {
			return emoji.Mention(), true
		}
	}
	return "", false
}
