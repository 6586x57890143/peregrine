// Command replay regenerates the replies in a tuning archive against a corpus snapshot.
//
//	go run ./tools/replay -db ./snapshot.db -tuning ./tuning [-n 200] [-seed 1] [-weights w.json] [-cpuprofile cpu.out]
//
// It exists because the golden harness runs against a 150-line synthetic fixture, and
// SPEC.md section 10 keeps saying the same thing: revisit against real ingested text. This
// is that: the prompts people actually sent, the corpus the bot actually had, and a seeded
// source so two runs differ only by the change between them. It prints each prompt with
// the reply the bot sent then and the one it would send now, then summarizes the new ones:
// latency, how much of their phrasing the corpus attests, how often they reuse a word of
// the prompt, how varied they are, and what the walk did (seed tier, end, jumps). The old
// replies are not scored, because the bot learns its own output and the snapshot therefore
// attests nearly all of them.
//
// The dials are production's, read from the archive's newest snapshot, so the replay cannot
// drift from what is deployed. -weights takes a JSON object of markov.Weights fields
// ({"Connective": 0.5}) laid over the defaults: how a weight change is tried before it is
// written into DefaultWeights.
//
// The corpus opens read-only, so a snapshot pulled off the host is the intended input and
// the file is not modified. Conversation memory is replayed per channel in archive order,
// so the steering terms see roughly what production saw.
package main

import (
	"bufio"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"math/rand/v2"
	"os"
	"path/filepath"
	"runtime/pprof"
	"slices"
	"strings"
	"time"

	"github.com/6586x57890143/peregrine/internal/generate"
	"github.com/6586x57890143/peregrine/internal/markov"
	"github.com/6586x57890143/peregrine/internal/storage"
	"github.com/6586x57890143/peregrine/internal/text"
	"github.com/6586x57890143/peregrine/internal/tuning"
)

func main() {
	db := flag.String("db", "", "corpus snapshot (opened read-only)")
	dir := flag.String("tuning", "", "directory of tuning JSONL files")
	n := flag.Int("n", 200, "replay at most the last n reply samples")
	seed := flag.Uint64("seed", 1, "PCG seed, so two runs are comparable")
	cpu := flag.String("cpuprofile", "", "write a CPU profile here")
	weights := flag.String("weights", "", "JSON file of markov.Weights fields laid over the defaults")
	quiet := flag.Bool("q", false, "print only the summary")
	misses := flag.Bool("misses", false, "print every unattested trigram in the new replies")
	flag.Parse()
	if err := run(*db, *dir, *n, *seed, *cpu, *weights, *quiet, *misses); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func run(db, dir string, n int, seed uint64, cpu, weights string, quiet, misses bool) error {
	samples, params, err := load(dir)
	if err != nil {
		return err
	}
	if len(samples) > n {
		samples = samples[len(samples)-n:]
	}
	opts, err := dials(params)
	if err != nil {
		return err
	}
	if weights != "" {
		w := markov.DefaultWeights()
		f, err := os.Open(weights)
		if err != nil {
			return err
		}
		dec := json.NewDecoder(f)
		dec.DisallowUnknownFields() // a misspelt weight would silently replay the defaults
		err = dec.Decode(&w)
		_ = f.Close()
		if err != nil {
			return fmt.Errorf("%s: %w", weights, err)
		}
		opts.Weights = &w
	}

	store, err := storage.OpenReadOnly(db)
	if err != nil {
		return err
	}
	defer func() { _ = store.Close() }()

	gen := generate.NewWithSource(storage.Single(store), opts, rand.New(rand.NewPCG(seed, seed)))
	mem := generate.NewMemories(200)

	if cpu != "" {
		f, err := os.Create(cpu)
		if err != nil {
			return err
		}
		defer func() { _ = f.Close() }()
		if err := pprof.StartCPUProfile(f); err != nil {
			return err
		}
		defer pprof.StopCPUProfile()
	}

	took := make([]time.Duration, 0, len(samples))
	var now coherence
	if misses {
		now.misses = os.Stdout
	}
	var div diversity
	var walks walks
	outcomes := map[generate.Outcome]int{}
	words, produced, onTopic := 0, 0, 0
	for _, s := range samples {
		m := mem.For(s.Channel)
		var trace markov.Trace
		start := time.Now()
		reply, outcome, err := gen.Sentence(generate.Request{
			GuildID: "replay", Prompt: s.Prompt, Roast: s.Roast, Memory: m, Trace: &trace,
		})
		took = append(took, time.Since(start))
		if err != nil {
			return err
		}
		outcomes[outcome]++
		m.Add(s.Prompt, nil)
		if reply != "" {
			m.Add(reply, nil)
		}
		if err := store.View(func(r *storage.Reader) error {
			now.add(r, reply)
			return nil
		}); err != nil {
			return err
		}
		if reply != "" {
			produced++
			words += len(strings.Fields(reply))
			if sharesContent(s.Prompt, reply) {
				onTopic++
			}
			div.add(s.Prompt, reply)
			walks.add(trace)
		}
		if !quiet {
			fmt.Printf("%6dms  %q\n    then: %q\n    now:  %q (%s)\n",
				took[len(took)-1].Milliseconds(), s.Prompt, s.Reply, reply, outcome)
		}
	}

	fmt.Println()
	fmt.Println("now:  ", now)
	if produced > 0 {
		fmt.Printf("now produced %d of %d, mean %.1f words, %.1f%% reuse a content word of the prompt\n",
			produced, len(samples), float64(words)/float64(produced), 100*float64(onTopic)/float64(produced))
	}
	fmt.Println("outcomes:", outcomes)
	fmt.Println(div)
	fmt.Println(walks)

	if len(took) == 0 {
		return nil
	}
	slices.Sort(took)
	pct := func(p float64) time.Duration { return took[int(p*float64(len(took)-1))] }
	fmt.Printf("%d replies: p50 %v  p90 %v  max %v\n", len(took),
		pct(0.5).Round(time.Millisecond), pct(0.9).Round(time.Millisecond), took[len(took)-1].Round(time.Millisecond))
	return nil
}

// load reads every reply Sample with a prompt, oldest first, and the newest snapshot's dials.
// Undecodable lines are skipped for the reason -tuning-report skips them: the last line of a
// file copied off a running host is routinely half-written.
func load(dir string) ([]tuning.Sample, map[string]float64, error) {
	files, err := filepath.Glob(filepath.Join(dir, "*.jsonl"))
	if err != nil {
		return nil, nil, err
	}
	slices.Sort(files)
	var out []tuning.Sample
	var params map[string]float64
	for _, name := range files {
		f, err := os.Open(name)
		if err != nil {
			return nil, nil, err
		}
		sc := bufio.NewScanner(f)
		sc.Buffer(make([]byte, 1<<20), 1<<20)
		for sc.Scan() {
			var head struct {
				Kind tuning.Kind `json:"kind"`
			}
			if json.Unmarshal(sc.Bytes(), &head) != nil {
				continue
			}
			switch head.Kind {
			case tuning.KindSnapshot:
				var snap tuning.Snapshot
				if json.Unmarshal(sc.Bytes(), &snap) == nil && len(snap.Params) > 0 {
					params = snap.Params
				}
			case tuning.KindSample:
				var s tuning.Sample
				if json.Unmarshal(sc.Bytes(), &s) == nil && s.Trigger == "reply" && s.Prompt != "" {
					out = append(out, s)
				}
			}
		}
		err = sc.Err()
		_ = f.Close()
		if err != nil {
			return nil, nil, err
		}
	}
	return out, params, nil
}

// dials maps a snapshot's params onto generate.Options, the inverse of the tuning plugin's
// map. Every dial must be present: a missing one would replay with a zero and look like an
// engine change.
func dials(p map[string]float64) (generate.Options, error) {
	if p == nil {
		return generate.Options{}, fmt.Errorf("no snapshot with params in the archive")
	}
	var missing []string
	get := func(k string) float64 {
		v, ok := p[k]
		if !ok {
			missing = append(missing, k)
		}
		return v
	}
	o := generate.Options{
		MaxNGram:           int(get("max_ngram")),
		MinWords:           int(get("min_words")),
		MaxWords:           int(get("max_words")),
		Temperature:        get("temperature"),
		TopK:               int(get("top_k")),
		TopP:               get("top_p"),
		KNDiscount:         get("kn_discount"),
		KNRawMix:           get("kn_raw_mix"),
		MinDistinctAuthors: int(get("min_distinct_authors")),
		SoloRepeatLimit:    int(get("solo_repeat_limit")),
		SoloMaxOrder:       int(get("solo_max_order")),
		PromptRelevance:    get("prompt_relevance"),
		RoastChance:        get("roast_chance"),
	}
	if len(missing) > 0 {
		return o, fmt.Errorf("the newest snapshot lacks %v", missing)
	}
	return o, nil
}

// coherence is the share of a reply's word pairs and triples the corpus has seen, and of
// its four-word windows: the first two rise as joins get less arbitrary, and the third is
// the recitation check, because a sentence copied whole from one message attests
// everything. Both directions have to be read together.
type coherence struct {
	bi, tri, quad, biN, triN, quadN int

	// clean counts replies with no unattested trigram at all, out of replies long enough
	// to have one. A reader judges a reply whole, so one bad join costs the reply.
	clean, cleanN int

	// misses, when set, receives every unattested trigram with its reply, which is how
	// the share above gets explained rather than just reported.
	misses io.Writer
}

func (c *coherence) add(r *storage.Reader, reply string) {
	words := lowered(reply)
	seen := func(prefix []string, next string) bool {
		_, ok, err := r.Successor(strings.Join(prefix, " "), next)
		return err == nil && ok
	}
	missed := 0
	for i := 1; i < len(words); i++ {
		c.biN++
		if seen(words[i-1:i], words[i]) {
			c.bi++
		}
		if i >= 2 {
			c.triN++
			if seen(words[i-2:i], words[i]) {
				c.tri++
			} else {
				missed++
				if c.misses != nil {
					_, _ = fmt.Fprintf(c.misses, "miss %q | %s\n", strings.Join(words[i-2:i+1], " "), strings.Join(words, " "))
				}
			}
		}
		if i >= 3 {
			c.quadN++
			if seen(words[i-3:i], words[i]) {
				c.quad++
			}
		}
	}
	if len(words) >= 3 {
		c.cleanN++
		if missed == 0 {
			c.clean++
		}
	}
}

func (c coherence) String() string {
	return fmt.Sprintf("attested bigrams %.1f%%  trigrams %.1f%%  4-grams %.1f%% (recitation)  clean replies %.1f%%",
		pct(c.bi, c.biN), pct(c.tri, c.triN), pct(c.quad, c.quadN), pct(c.clean, c.cleanN))
}

// diversity is how varied the replies are and how much they parrot: distinct-2 (unique word
// pairs over all pairs, across replies), replies identical to an earlier one, and replies
// that repeat three or more consecutive words of their own prompt. A change that raises the
// coherence numbers by saying the same safe thing every time, or by echoing the prompt back,
// shows up here.
type diversity struct {
	pairs     map[string]struct{}
	pairN     int
	seen      map[string]struct{}
	dup, echo int
	n         int
}

func (d *diversity) add(prompt, reply string) {
	if d.pairs == nil {
		d.pairs, d.seen = map[string]struct{}{}, map[string]struct{}{}
	}
	d.n++
	words := lowered(reply)
	for i := 1; i < len(words); i++ {
		d.pairs[words[i-1]+" "+words[i]] = struct{}{}
		d.pairN++
	}
	key := strings.Join(words, " ")
	if _, ok := d.seen[key]; ok {
		d.dup++
	}
	d.seen[key] = struct{}{}

	p := lowered(prompt)
	spans := map[string]struct{}{}
	for i := 2; i < len(p); i++ {
		spans[strings.Join(p[i-2:i+1], " ")] = struct{}{}
	}
	for i := 2; i < len(words); i++ {
		if _, ok := spans[strings.Join(words[i-2:i+1], " ")]; ok {
			d.echo++
			break
		}
	}
}

func (d diversity) String() string {
	return fmt.Sprintf("distinct-2 %.1f%%  duplicate replies %.1f%%  prompt echo (3+ words) %.1f%%",
		pct(len(d.pairs), d.pairN), pct(d.dup, d.n), pct(d.echo, d.n))
}

// walks summarizes the traces of the replies that were sent: where they started, whether
// they ended on the sentinel or ran out of chain, how often they jumped, and how often the
// author-diversity gate starved a step.
type walks struct {
	tiers                        map[string]int
	n, choseEnd, jumped, starved int
	attempts                     int
}

func (w *walks) add(t markov.Trace) {
	if w.tiers == nil {
		w.tiers = map[string]int{}
	}
	w.n++
	w.tiers[t.SeedTier]++
	w.attempts += t.Attempts
	if t.ChoseEnd {
		w.choseEnd++
	}
	if t.Jumps > 0 {
		w.jumped++
	}
	if t.Starved > 0 {
		w.starved++
	}
}

func (w walks) String() string {
	names := make([]string, 0, len(w.tiers))
	for k := range w.tiers {
		names = append(names, k)
	}
	label := func(k string) string {
		if k == "" {
			return "(none)"
		}
		return k
	}
	slices.SortFunc(names, func(a, b string) int { return w.tiers[b] - w.tiers[a] })
	var sb strings.Builder
	for _, k := range names {
		fmt.Fprintf(&sb, " %s %.0f%%", label(k), pct(w.tiers[k], w.n))
	}
	mean := 0.0
	if w.n > 0 {
		mean = float64(w.attempts) / float64(w.n)
	}
	return fmt.Sprintf("ended on the sentinel %.1f%%  jumped %.1f%%  starved %.1f%%  attempts %.2f\nseed tiers:%s",
		pct(w.choseEnd, w.n), pct(w.jumped, w.n), pct(w.starved, w.n), mean, sb.String())
}

// lowered is s tokenized and lowercased the way the corpus keys are.
func lowered(s string) []string {
	words := text.Tokenize(s)
	for i := range words {
		words[i] = text.LowerExceptURLs(words[i])
	}
	return words
}

func pct(a, b int) float64 {
	if b == 0 {
		return 0
	}
	return 100 * float64(a) / float64(b)
}

// sharesContent reports whether a reply reuses any non-stop word of its prompt: a crude
// relevance floor, read beside the coherence numbers so a change that makes replies more
// fluent by making them about nothing in particular shows up as one.
func sharesContent(prompt, reply string) bool {
	in := map[string]bool{}
	for _, w := range text.Tokenize(prompt) {
		if w = text.LowerExceptURLs(w); !text.IsStopWord(w) {
			in[w] = true
		}
	}
	for _, w := range text.Tokenize(reply) {
		if in[text.LowerExceptURLs(w)] {
			return true
		}
	}
	return false
}
