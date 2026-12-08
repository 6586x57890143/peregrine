// Package ingest walks Discord history and decides what the bot has not yet read.
//
// It owns exactly one question, "what is new", and deliberately not the answer to "what
// should be done with it": that belongs to the Learner the caller supplies. The split
// matters because the two have different failure modes. Reading the wrong messages
// wastes API budget and corrupts counts; learning them wrongly is a safety question with
// a gate in front of it.
//
// # What was wrong, and why a cursor rather than a bigger dedup window
//
// The old loop re-scanned the trailing PEREGRINE_INGEST_LOOKBACK window every
// PEREGRINE_INGEST_TICK, so with the shipped defaults it re-read 24 hours of history
// every 10 minutes: about 144 passes over every message. It relied on the history bucket
// to recognise what it had already learned, and that bucket is capped at
// PEREGRINE_MAX_HISTORY entries.
//
// On a busy guild the cap is reached inside the lookback window, so the oldest entries
// have already been evicted by the time the next pass arrives, and those messages are
// learned AGAIN. Their n-grams are counted twice, or ten times, depending on how far the
// eviction has run. That is finding 13, and its effect is not merely wasted work: raw
// frequency is what generation samples on, so the model was quietly biased toward
// whatever happened to fall in the re-read band.
//
// Raising the history cap would not fix it, it would only move the corpus size at which
// it starts. The cursor changes the question from "what have I forgotten" to "what is
// new", and the answer to that does not depend on how much the bot remembers.
//
// # afterID, and the bootstrap problem it creates
//
// Discord's ChannelMessages takes an afterID and returns messages newer than it, which is
// exactly a resumable cursor. The catch is the first pass for a channel, where there is
// no cursor and "everything after nothing" is the channel's entire history.
//
// So a missing cursor is seeded from the lookback window instead, by synthesising a
// snowflake from a timestamp. Discord IDs put a millisecond timestamp in their high bits,
// so an ID can be constructed for any instant, and asking for messages after it is the
// same request the old code approximated by paging backwards and comparing timestamps.
// That makes the lookback a BOOTSTRAP bound rather than a re-read window, which is the
// whole behavioural change: it applies once per channel instead of on every pass.
package ingest

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"slices"
	"sync"
	"time"

	"github.com/disgoorg/disgo/discord"
	"github.com/disgoorg/disgo/rest"
	"github.com/disgoorg/snowflake/v2"
	"golang.org/x/sync/errgroup"

	chans "github.com/6586x57890143/peregrine/internal/channels"
)

// Session is the slice of disgo's REST client this package reads. rest.Rest satisfies it.
//
// Read-only by construction: there is no send method here, so an ingest pass cannot post
// even by accident. That is not a hypothetical concern, because this package walks
// channels the bot may have no business speaking in.
type Session interface {
	// GetCurrentUserGuilds with an empty bearer token asks as the bot.
	GetCurrentUserGuilds(bearerToken string, before, after snowflake.ID, limit, shard int, withCounts bool, opts ...rest.RequestOpt) ([]discord.OAuth2Guild, error)
	GetGuildChannels(guildID snowflake.ID, opts ...rest.RequestOpt) ([]discord.GuildChannel, error)
	GetMessages(channelID, around, before, after snowflake.ID, limit int, opts ...rest.RequestOpt) ([]discord.Message, error)
}

// Cursors is the high-water mark store. A corpus satisfies it through a small adapter in the
// caller, because storage's own methods take a Reader or a Writer.
//
// Both methods take the GUILD as well as the channel, as of M31: a cursor lives in the corpus
// of the guild it belongs to, and the walk already knows which that is. Passing only the
// channel would leave the adapter guessing, and the guess would be wrong in the direction that
// re-reads history, which is finding 13.
type Cursors interface {
	// Cursor returns the newest message ID ingested from a channel, or "".
	Cursor(guildID, channelID string) (string, error)

	// SetCursor advances the mark. Implementations must refuse to move it backwards.
	SetCursor(guildID, channelID, messageID string) error
}

// Learner consumes one historical message.
//
// An error is counted and logged, never fatal: one message that will not learn is not a
// reason to abandon a channel, and the commonest cause is content the safety gate
// refused, which is a success from the gate's point of view.
type Learner interface {
	Learn(m discord.Message, guildID string) error
}

// Options are the tunables. Zero values get sane defaults so a caller cannot
// accidentally configure a pass that does nothing.
type Options struct {
	// Lookback bounds the FIRST pass over a channel. It is not a re-read window.
	Lookback time.Duration

	// GuildConcurrency and ChannelConcurrency bound the fan-out.
	//
	// Both were unbounded, which is finding 14: one goroutine per channel per guild,
	// each paging Discord. On a bot in several large guilds that is hundreds of
	// concurrent REST calls, which Discord answers with rate limits, and the retries
	// then make it worse. bbolt's single writer also serializes every learn, so past a
	// handful of workers the extra concurrency buys contention rather than throughput.
	GuildConcurrency   int
	ChannelConcurrency int

	// BatchDelay paces the paging loop within one channel.
	BatchDelay time.Duration

	// PageSize is how many messages to request per call, capped at Discord's 100.
	PageSize int

	// OnlyGuild restricts the pass to one guild, or every guild when empty.
	//
	// It exists for the repair service, which is per corpus as of M31: a repair's boundary and
	// its done marker live in the guild's own corpus, so a pass that walked every guild at
	// once would have to pick one guild's boundary and apply it to all of them. One pass per
	// guild keeps each one measured against its own.
	OnlyGuild string

	// Until stops a channel's walk at the first message created at or after this instant.
	//
	// The zero value means no bound, which is every caller except the association re-walk.
	// That pass exists to repair messages learned BEFORE a fix deployed (finding 46), and
	// bounding it is what makes it purely additive: walking only what predates the fix
	// double-counts nothing, needs no bucket dropped, and leaves an interrupted pass as
	// monotone progress rather than a corpus worse than it started.
	Until time.Time

	// Learn is the channels read: each guild's learn list. Nothing else is asked for, so nil
	// or an empty list reads nothing.
	Learn chans.LearnSet
}

func (o Options) withDefaults() Options {
	if o.Lookback <= 0 {
		o.Lookback = 24 * time.Hour
	}
	if o.GuildConcurrency <= 0 {
		o.GuildConcurrency = 4
	}
	if o.ChannelConcurrency <= 0 {
		o.ChannelConcurrency = 4
	}
	if o.PageSize <= 0 || o.PageSize > 100 {
		o.PageSize = 100
	}
	return o
}

// Ingester walks history. Safe for concurrent use if its dependencies are.
type Ingester struct {
	session Session
	cursors Cursors
	learner Learner
	log     *slog.Logger
	opts    Options

	// shut, under mu, is the channels Discord refused to read (403, 404)
	// and until when a pass skips them. A pass runs every ten minutes, and
	// without this every channel the bot can't see costs a refused request
	// each time, toward the invalid request limit foundry's IP shares.
	mu   sync.Mutex
	shut map[string]time.Time
}

// shutFor is how long a channel that refused a read is skipped.
const shutFor = 24 * time.Hour

func New(s Session, c Cursors, l Learner, log *slog.Logger, opts Options) *Ingester {
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}
	return &Ingester{session: s, cursors: c, learner: l, log: log, opts: opts.withDefaults()}
}

// Stats is what one pass did, for the log line and for tests.
type Stats struct {
	Guilds   int
	Channels int
	Learned  int
	Skipped  int
	Errors   int
}

// Run performs one ingest pass over every guild the bot is in.
//
// It returns an error only when the pass could not start. A guild or channel that fails
// is logged and skipped, because one unreadable channel must not stop the others: the
// commonest cause is a 403 on a channel the bot cannot see, which is not a fault.
func (in *Ingester) Run(ctx context.Context) (Stats, error) {
	start := time.Now()

	guilds, err := in.session.GetCurrentUserGuilds("", 0, 0, 200, 0, false)
	if err != nil {
		return Stats{}, fmt.Errorf("fetch guilds: %w", err)
	}

	var total stats
	g, gctx := errgroup.WithContext(ctx)
	g.SetLimit(in.opts.GuildConcurrency)

	if in.opts.OnlyGuild != "" {
		guilds = slices.DeleteFunc(guilds, func(g discord.OAuth2Guild) bool {
			return g.ID.String() != in.opts.OnlyGuild
		})
	}

	for _, guild := range guilds {
		gid, gname := guild.ID.String(), guild.Name
		g.Go(func() error {
			// The error is swallowed on purpose: errgroup would cancel every other
			// guild on the first failure, and a guild the bot cannot read is not a
			// reason to abandon the ones it can.
			s := in.guild(gctx, gid, gname)
			total.add(s)
			return nil
		})
	}
	if err := g.Wait(); err != nil {
		return total.snapshot(), err
	}

	out := total.snapshot()
	out.Guilds = len(guilds)
	in.log.Info("ingest pass complete",
		"guilds", out.Guilds, "channels", out.Channels,
		"learned", out.Learned, "skipped", out.Skipped, "errors", out.Errors,
		"took", time.Since(start))
	return out, nil
}

// guild walks the text channels of one guild.
//
// There is no activity pre-scan any more, and its absence is half of finding 14. The old
// code paged every channel to COUNT recent messages, discarded the messages, and then
// paged the active ones again to fetch the same messages. With a cursor the count is
// unnecessary: a channel with nothing after its mark returns one empty page and costs one
// call, which is cheaper than the count ever was and needs no second pass.
func (in *Ingester) guild(ctx context.Context, guildID, guildName string) Stats {
	gsf, err := snowflake.Parse(guildID)
	if err != nil {
		in.log.Warn("guild id is not a snowflake", "guild", guildID)
		return Stats{}
	}
	channels, err := in.session.GetGuildChannels(gsf)
	if err != nil {
		if !forbidden(err) {
			in.log.Warn("fetch channels failed", "guild", guildName, "err", err)
		}
		return Stats{}
	}

	var total stats
	g, gctx := errgroup.WithContext(ctx)
	g.SetLimit(in.opts.ChannelConcurrency)

	for _, ch := range channels {
		text, ok := ch.(discord.GuildTextChannel)
		if !ok {
			continue
		}
		if in.opts.Learn == nil || !in.opts.Learn.Has(guildID, text.ID().String(), "") {
			continue
		}
		g.Go(func() error {
			s := in.channel(gctx, text, guildID)
			total.add(s)
			return nil
		})
	}
	_ = g.Wait() // channel workers never return an error, for the reason above

	out := total.snapshot()
	out.Channels = countedChannels(channels)
	return out
}

// channel reads everything after a channel's cursor and learns it.
func (in *Ingester) channel(ctx context.Context, ch discord.GuildTextChannel, guildID string) Stats {
	var st Stats
	chID := ch.ID().String()
	in.mu.Lock()
	until, shut := in.shut[chID]
	in.mu.Unlock()
	if shut && time.Now().Before(until) {
		return st
	}

	after, err := in.cursors.Cursor(guildID, chID)
	if err != nil {
		in.log.Warn("read cursor failed", "channel", ch.Name(), "err", err)
		return st
	}
	bootstrapped := after == ""
	if bootstrapped {
		// First pass over this channel: start from the lookback bound rather than from
		// the beginning of time.
		after = SnowflakeAt(time.Now().Add(-in.opts.Lookback))
	}

	// The newest ID seen in this pass, which becomes the new mark. Tracked separately
	// from `after` because the mark must only advance once the batch has been handled:
	// advancing it first would lose the batch on a shutdown mid-pass.
	newest := ""

	for {
		if ctx.Err() != nil {
			in.log.Debug("channel ingest stopped by shutdown", "channel", ch.Name())
			break
		}

		// afterID paging returns messages NEWER than after, and Discord orders them
		// newest-first within the page regardless. Both facts matter: the loop advances
		// `after` to the newest of the batch, and the batch is reversed before learning
		// so a channel is learned in the order it was said.
		afterID, perr := snowflake.Parse(after)
		if perr != nil {
			in.log.Warn("cursor is not a snowflake", "channel", ch.Name(), "cursor", after)
			st.Errors++
			break
		}
		// disgo leaves a zero after out of the request, which Discord reads as "the newest
		// page": a lookback clamped to the epoch would then read the end of the channel, not
		// its start. One is the smallest ID that is still sent.
		batch, err := in.session.GetMessages(ch.ID(), 0, 0, max(afterID, 1), in.opts.PageSize)
		if err != nil {
			if forbidden(err) {
				in.mu.Lock()
				if in.shut == nil {
					in.shut = map[string]time.Time{}
				}
				in.shut[chID] = time.Now().Add(shutFor)
				in.mu.Unlock()
			} else {
				in.log.Warn("fetch messages failed", "channel", ch.Name(), "err", err)
				st.Errors++
			}
			break
		}
		if len(batch) == 0 {
			break
		}

		newestInBatch := newestID(batch)
		if newestInBatch == "" {
			break
		}

		reachedBound := false
		for _, m := range reversed(batch) {
			if m.Author.ID == 0 || m.Author.Bot || m.WebhookID != nil || m.CreatedAt.IsZero() {
				st.Skipped++
				continue
			}
			// The Until bound, checked per message rather than per page because a page
			// straddles it. Everything from here on is newer than the bound and belongs to
			// whoever set it, so stop without advancing the mark past this point.
			if !in.opts.Until.IsZero() && !m.CreatedAt.Before(in.opts.Until) {
				reachedBound = true
				break
			}
			if err := in.learner.Learn(m, guildID); err != nil {
				st.Errors++
				continue
			}
			st.Learned++
			newest = m.ID.String()
		}

		if reachedBound {
			break
		}

		newest = newestInBatch
		after = newestInBatch

		if len(batch) < in.opts.PageSize {
			break
		}
		if in.opts.BatchDelay > 0 {
			select {
			case <-ctx.Done():
			case <-time.After(in.opts.BatchDelay):
			}
		}
	}

	// The mark advances even when nothing was learned, as long as messages were SEEN.
	// A page of bot messages is progress: leaving the mark behind would mean re-reading
	// them on every pass forever, which is the shape of the bug this replaces.
	if newest != "" {
		if err := in.cursors.SetCursor(guildID, chID, newest); err != nil {
			in.log.Warn("advance cursor failed", "channel", ch.Name(), "err", err)
		}
	}

	if st.Learned > 0 || st.Errors > 0 {
		in.log.Info("channel ingested", "channel", ch.Name(),
			"learned", st.Learned, "skipped", st.Skipped, "errors", st.Errors,
			"bootstrap", bootstrapped)
	}
	return st
}

// discordEpoch is the offset snowflake timestamps are measured from, 2015-01-01 UTC in
// milliseconds.
const discordEpoch = 1420070400000

// SnowflakeAt builds the smallest snowflake for an instant, so it can be used as an
// afterID meaning "everything since then".
//
// Only the timestamp bits are set and the worker, process and sequence bits are left
// zero, which is what makes it the smallest ID for that millisecond and therefore
// inclusive of every real message in it. Discord documents this construction for exactly
// this purpose.
//
// An instant before the Discord epoch clamps to 0 rather than wrapping into a huge
// unsigned value. That is reachable with a large enough lookback, and the failure it
// avoids is not subtle: a wrapped ID is a FUTURE snowflake, so the pass would ask for
// messages after the year 4000 and quietly ingest nothing at all, forever.
func SnowflakeAt(t time.Time) string {
	ms := t.UTC().UnixMilli() - discordEpoch
	if ms < 0 {
		ms = 0
	}
	return fmt.Sprintf("%d", uint64(ms)<<22)
}

// forbidden reports whether an error is Discord refusing access.
//
// Logged at debug rather than warn, because a channel the bot cannot see is the normal
// state of most channels in most guilds, and warning about each one on every pass buries
// the failures that matter.
func forbidden(err error) bool {
	var restErr *rest.Error
	if errors.As(err, &restErr) && restErr.Response != nil {
		return restErr.Response.StatusCode == http.StatusForbidden ||
			restErr.Response.StatusCode == http.StatusNotFound
	}
	return false
}

// newestID returns the largest snowflake in a batch, or "" for none.
//
// Compared as numbers rather than trusting the order Discord returned, because the cursor
// must never move backwards and a wrong answer here would rewind it.
func newestID(batch []discord.Message) string {
	var best snowflake.ID
	for _, m := range batch {
		best = max(best, m.ID)
	}
	if best == 0 {
		return ""
	}
	return best.String()
}

// reversed returns the batch oldest-first.
//
// Discord returns a page newest-first, and learning order is not cosmetic: n-grams are
// learned per message so the order between messages does not change what is stored, but
// the cursor and the log both read as nonsense if a channel is processed backwards, and a
// future per-channel context window would be silently wrong.
func reversed(batch []discord.Message) []discord.Message {
	out := make([]discord.Message, len(batch))
	for i, m := range batch {
		out[len(batch)-1-i] = m
	}
	return out
}

func countedChannels(channels []discord.GuildChannel) int {
	n := 0
	for _, ch := range channels {
		if _, ok := ch.(discord.GuildTextChannel); ok {
			n++
		}
	}
	return n
}
