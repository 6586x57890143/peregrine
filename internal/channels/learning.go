package channels

import (
	"encoding/json"
	"log/slog"
	"slices"
	"sync"

	"github.com/disgoorg/snowflake/v2"

	"github.com/6586x57890143/peregrine/internal/storage"
)

// LearnSet answers whether messages in a channel are learned.
type LearnSet interface {
	// Has reports whether channel id, in parent (a thread's channel, or ""), in guild, is
	// learned.
	Has(guildID, id, parent string) bool
}

// learnKey is the per-guild blob /peregrine-config writes: a JSON list of channel IDs.
const learnKey = "learnChannels"

// LearnCorpora is what Learning reads and writes: storage.Set in production. Guilds, so a
// guild with no corpus yet is answered from the seed without creating one.
type LearnCorpora interface {
	storage.Corpora
	Guilds() []string
}

// Learning is each guild's learn list: the channels an admin picked with /peregrine-config,
// stored in that guild's corpus, or PEREGRINE_LEARN_CHANNELS until the guild has saved one.
//
// Per guild and owned by a command, as /wordgame-config's settings are, because an env list
// is one operator editing a host file for every server the bot is in.
type Learning struct {
	corpora LearnCorpora
	seed    Learned
	cache   Cache // places seed channels in their guild for List; nil lists the whole seed

	// saving serialises Set, so the cache ends on the list the disk ends on.
	saving sync.Mutex
	mu     sync.Mutex
	// guilds is bounded by the guilds the bot is in: IDs come from Discord's own events.
	guilds map[string]learnList
}

type learnList struct {
	set   Learned
	saved bool // from the guild's blob rather than the env seed
}

// NewLearning reads each guild's list from corpora on first use, falling back to seed.
func NewLearning(corpora LearnCorpora, seed Learned, cache Cache) *Learning {
	return &Learning{corpora: corpora, seed: seed, cache: cache, guilds: map[string]learnList{}}
}

// Has implements LearnSet. A message with no guild is a DM and is never learned.
func (l *Learning) Has(guildID, id, parent string) bool {
	if guildID == "" {
		return false
	}
	return l.list(guildID).set.Has(guildID, id, parent)
}

// List is the guild's learn list, sorted, and whether it was saved by /peregrine-config
// (false means the env seed is in force). The seed is one list for every guild, so it is
// narrowed to this guild's channels: another server's IDs are not this panel's to show or to
// save.
func (l *Learning) List(guildID string) ([]string, bool) {
	ll := l.list(guildID)
	ids := ll.set.IDs()
	if ll.saved || l.cache == nil {
		return ids, ll.saved
	}
	mine := ids[:0]
	for _, id := range ids {
		sid, err := snowflake.Parse(id)
		if err != nil {
			continue
		}
		if ch, ok := l.cache.Channel(sid); ok && ch != nil && ch.GuildID().String() == guildID {
			mine = append(mine, id)
		}
	}
	return mine, false
}

// Set saves the guild's learn list. An empty list is a real answer: learn nothing here.
func (l *Learning) Set(guildID string, ids []string) error {
	store, err := l.corpora.For(guildID)
	if err != nil {
		return err
	}
	encoded, err := json.Marshal(ids)
	if err != nil {
		return err
	}
	l.saving.Lock()
	defer l.saving.Unlock()
	if err := store.Update(func(w *storage.Writer) error {
		return w.PutBlob(storage.BlobConfig, learnKey, encoded)
	}); err != nil {
		return err
	}
	l.mu.Lock()
	l.guilds[guildID] = learnList{set: NewLearned(ids), saved: true}
	l.mu.Unlock()
	return nil
}

func (l *Learning) list(guildID string) learnList {
	l.mu.Lock()
	ll, ok := l.guilds[guildID]
	l.mu.Unlock()
	if ok {
		return ll
	}
	// Read outside the lock: a slow open in one guild must not stall every other guild's
	// check. Two first messages racing both read; the first to store wins, and Set's entry
	// always beats a read that started before it.
	ll, cache := l.load(guildID)
	if !cache {
		return ll
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if got, ok := l.guilds[guildID]; ok {
		return got
	}
	l.guilds[guildID] = ll
	return ll
}

// load reads the guild's saved list. A guild with no corpus has no saved list: it gets the
// seed without a file being created for it (a file takes a PEREGRINE_MAX_GUILD_CORPORA slot
// and puts the guild in every fan-out). A list that cannot be read fails closed, to nothing:
// it may be the one that took a staff channel off the seed. Uncached, so it is retried.
func (l *Learning) load(guildID string) (learnList, bool) {
	if !slices.Contains(l.corpora.Guilds(), guildID) {
		return learnList{set: l.seed}, true
	}
	store, err := l.corpora.For(guildID)
	if err != nil {
		slog.Warn("could not open the corpus to read the learn list; learning nothing there", "guild", guildID, "err", err)
		return learnList{set: Learned{}}, false
	}
	var raw []byte
	if err := store.View(func(r *storage.Reader) error {
		var err error
		raw, err = r.GetBlob(storage.BlobConfig, learnKey)
		return err
	}); err != nil {
		slog.Warn("could not read the learn list; learning nothing there", "guild", guildID, "err", err)
		return learnList{set: Learned{}}, false
	}
	if raw == nil {
		return learnList{set: l.seed}, true
	}
	var ids []string
	if err := json.Unmarshal(raw, &ids); err != nil {
		slog.Error("the learn list does not decode; learning nothing there until an admin saves one with /peregrine-config", "guild", guildID, "err", err)
		return learnList{set: Learned{}, saved: true}, true
	}
	return learnList{set: NewLearned(ids), saved: true}, true
}
