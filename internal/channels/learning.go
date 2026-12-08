package channels

import (
	"encoding/json"
	"log/slog"
	"slices"
	"sync"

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

// Learning is each guild's learn list: the channels an admin picked with /peregrine-config,
// stored in that guild's corpus, or PEREGRINE_LEARN_CHANNELS until the guild has saved one.
//
// Per guild and owned by a command, as /wordgame-config's settings are, because an env list
// is one operator editing a host file for every server the bot is in.
type Learning struct {
	corpora storage.Corpora
	seed    Learned

	mu sync.Mutex
	// guilds is bounded by the guilds the bot has a corpus for (PEREGRINE_MAX_GUILD_CORPORA).
	guilds map[string]learnList
}

type learnList struct {
	set   Learned
	ids   []string
	saved bool // from the guild's blob rather than the env seed
}

// NewLearning reads each guild's list from corpora on first use, falling back to seed.
func NewLearning(corpora storage.Corpora, seed Learned) *Learning {
	return &Learning{corpora: corpora, seed: seed, guilds: map[string]learnList{}}
}

// Has implements LearnSet. A message with no guild is a DM and is never learned.
func (l *Learning) Has(guildID, id, parent string) bool {
	if guildID == "" {
		return false
	}
	return l.list(guildID).set.Has(guildID, id, parent)
}

// List is the guild's learn list and whether it was saved by /peregrine-config (false means
// the env seed is in force).
func (l *Learning) List(guildID string) ([]string, bool) {
	ll := l.list(guildID)
	return slices.Clone(ll.ids), ll.saved
}

// Set saves the guild's learn list. An empty list is a real answer: learn nothing here.
func (l *Learning) Set(guildID string, ids []string) error {
	store, err := l.corpora.For(guildID)
	if err != nil {
		return err
	}
	ids = slices.Clone(ids)
	encoded, err := json.Marshal(ids)
	if err != nil {
		return err
	}
	if err := store.Update(func(w *storage.Writer) error {
		return w.PutBlob(storage.BlobConfig, learnKey, encoded)
	}); err != nil {
		return err
	}
	l.mu.Lock()
	l.guilds[guildID] = learnList{set: NewLearned(ids), ids: ids, saved: true}
	l.mu.Unlock()
	return nil
}

func (l *Learning) list(guildID string) learnList {
	l.mu.Lock()
	defer l.mu.Unlock()
	if ll, ok := l.guilds[guildID]; ok {
		return ll
	}
	seed := learnList{set: l.seed, ids: l.seed.IDs()}
	// One read per guild per process. Under the lock: it is the first message from a guild,
	// and a second reader racing it would only read the same blob. Nothing is cached unless
	// the read worked, so a transient error is retried and a guild with no corpus (an ID
	// nobody can store) cannot grow the map.
	store, err := l.corpora.For(guildID)
	if err != nil {
		return seed
	}
	var raw []byte
	if err := store.View(func(r *storage.Reader) error {
		var err error
		raw, err = r.GetBlob(storage.BlobConfig, learnKey)
		return err
	}); err != nil {
		slog.Warn("could not read the learn list; using PEREGRINE_LEARN_CHANNELS", "guild", guildID, "err", err)
		return seed
	}
	ll := seed
	if raw != nil {
		var ids []string
		if err := json.Unmarshal(raw, &ids); err != nil {
			slog.Warn("the learn list does not decode; using PEREGRINE_LEARN_CHANNELS", "guild", guildID, "err", err)
		} else {
			ll = learnList{set: NewLearned(ids), ids: ids, saved: true}
		}
	}
	l.guilds[guildID] = ll
	return ll
}
