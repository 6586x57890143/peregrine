// Package markov is the generation engine: the probability model, the heuristics
// layered on top of it, and the sampler.
//
// It imports neither bbolt nor disgo, and it must not start doing so. The whole
// point of the seam is that a thousand lines of scoring heuristics become testable
// against Go maps with no database, no session and no config, which was impossible
// while they lived inside a bbolt read transaction in package main.
//
// # What changed and why it matters
//
// The engine this replaces was less random than it looked, and that was its worst
// property rather than a cosmetic one. Candidate scores started as raw n-gram counts
// and were then MULTIPLIED by an unbounded topic-gravity term and about a dozen
// further ad-hoc factors, with no normalization anywhere, and the result was raised
// to a power. Scores therefore spanned orders of magnitude and one candidate almost
// always dominated: the sampler was argmax with noise. For a bot whose purpose is
// chaos that is the worst available failure mode, and it hid well, because the output
// still varied slightly (SPEC.md section 5.1).
//
// So the score here is a real log-probability plus additive logits, and the reason
// that ordering matters is that addition in log space is multiplication of
// probabilities by a BOUNDED factor: a weight of 0.7 multiplies a candidate's odds by
// about two, and it does so no matter how large or small the base probability was.
// The old multiplicative form had no such property, which is why a single topic term
// could and did swamp the model.
//
// # Why the tuning weights are constants and the sampler's knobs are not
//
// Params comes from the environment because SPEC.md section 5.3 says those specific
// dials are the operator's: temperature, top-k, top-p, the two Kneser-Ney parameters
// and the author-diversity threshold. Weights does not, and that is deliberate. There
// are thirteen of them, they are only meaningful relative to each other, and the rule
// this repo runs on is that a knob an operator cannot reason about is worse than no
// knob. They are tuned by reading golden samples, which is the only instrument that
// can judge them, and they live in one struct so that reading them is possible at
// all. The previous arrangement had the same numbers scattered across ninety lines of
// a single function as bare multipliers.
package markov

import (
	"github.com/6586x57890143/peregrine/internal/corpus"
)

// Corpus is the read side of the engine's dependency, and every method on it is
// satisfied structurally by *storage.Reader.
//
// Declared here rather than in storage because the consumer owns the interface: that
// is what keeps storage from importing markov and markov from importing storage, and
// it is why the fake in the tests is thirty lines of maps.
//
// Two contracts hold on the values that come back, and neither is enforceable by the
// type system, so they are stated:
//
//   - Tokens are returned in the form the writer stored them, which is the form
//     text.LowerExceptURLs produces: lower case except inside a URL. Nothing here
//     re-normalizes a token, because doing it per candidate per step is real cost on
//     the innermost loop of generation, and because lowering a stored URL would
//     corrupt it. A writer that stores a raw-cased token silently breaks prefix
//     lookups by producing keys no reader will build.
//   - No method may start a transaction. *storage.Reader structurally cannot, which
//     is what makes the nested-read deadlock in SPEC.md finding 1 unwritable rather
//     than merely fixed. Do not widen this interface with anything that could.
type Corpus interface {
	// Successors enumerates the continuations of a prefix. Called only for the
	// orders candidates are drawn from, which stop early, never for the low-order
	// contexts that only contribute interpolation weight.
	Successors(prefix string) ([]corpus.Successor, error)

	// Successor is one continuation by name, for the counts the recursion needs at
	// orders it did not enumerate.
	Successor(prefix, next string) (corpus.Successor, bool, error)

	// PrefixTotal is c(prefix, .), the normalizer of the discounted term.
	PrefixTotal(prefix string) uint64

	// HasSuccessors is the cheap yes-or-no. Seed selection asks it dozens of times
	// per reply, once per candidate n-gram and once per two-hop candidate, and only
	// needs the answer rather than the list. It is NOT a byte-prefix match: keys are
	// <prefix> NUL <next>, so a query for "the" must not be satisfied by "the cat"
	// keys.
	HasSuccessors(prefix string) bool

	// FirstPrefix is the absolute fallback when no seed tier matches, because a real
	// prefix with continuations beats a sentinel with none.
	FirstPrefix() (string, bool)

	// KNStats carries N1+(prefix .) and N1+(. token).
	KNStats(prefix, token string) (corpus.KNStats, error)

	// TotalDistinctPredecessors is the denominator of the continuation unigram.
	TotalDistinctPredecessors() uint64

	// TotalTopicCount is the denominator of the raw unigram, for KNRawMix.
	TotalTopicCount() uint64

	// TopicCount is a word's raw unigram frequency.
	TopicCount(word string) uint64

	// TopicWordsFor and NameTopicsFor answer the co-occurrence questions the topic
	// heuristics ask.
	TopicWordsFor(word string) (map[string]corpus.TopicAssoc, error)
	NameTopicsFor(name string) (map[string]corpus.TopicAssoc, error)

	// EachTopicWord and EachNameTopic are the same ranges streamed, for a caller that keeps a
	// few entries of tens of thousands: building the map was most of what the two-hop tier
	// cost (map growth and the garbage it leaves).
	EachTopicWord(word string, fn func(other string, d corpus.TopicAssoc)) error
	EachNameTopic(name string, fn func(topic string, d corpus.TopicAssoc)) error

	// TopicWord is one entry of TopicWordsFor, by point lookup. The scorer asks it once
	// per candidate per topic, where decoding the whole map per step cost three quarters
	// of generation CPU on a real corpus.
	TopicWord(word, assoc string) (corpus.TopicAssoc, error)

	// IsName is presence only. The decoding version would put a JSON unmarshal in
	// the innermost loop, which is why storage has both.
	IsName(key string) bool
}

// Source is the randomness the engine draws on.
//
// It is a parameter rather than a package-level generator, and that is not a style
// preference. There used to be one shared *rand.Rand seeded in main and called from
// every per-message goroutine, which is a live data race on the bot's hottest path
// (SPEC.md finding 3). The fix in M3 was to have no shared generator at all, using
// math/rand/v2's goroutine-safe top-level functions, and this interface preserves
// that: DefaultSource holds no state, so production still has nothing to race on,
// while a test can pass rand.New(rand.NewPCG(...)) and get reproducible output.
//
// Reproducibility is not a nicety here either. Generation quality cannot be settled
// by assertions, so the golden-sample harness has to produce the same text twice
// before a change to a weight can be attributed to the weight.
type Source interface {
	Float64() float64
	IntN(n int) int
}

// Params are the operator-visible dials from SPEC.md section 5.3.
type Params struct {
	// MaxNGram is the highest order. The context is at most MaxNGram-1 words.
	MaxNGram int

	// Temperature divides every logit. Above 1 flattens the distribution and below
	// 1 sharpens it.
	//
	// This replaces Creativity, whose arithmetic contradicted its name: it was
	// applied as an exponent of 1/(Creativity+0.01), so its 0.75 default gave an
	// exponent of 1.316, which SHARPENED, and raising it toward 1 could only ever
	// approach an exponent of 1.0 and never pass it. The dial could not reach the
	// half of its own range that would add chaos, which is why M2 deliberately left
	// it a constant instead of promoting it with the others (SPEC.md section 5.3).
	Temperature float64

	// TopK truncates the candidate tail before sampling. 0 disables.
	//
	// Truncation is what makes a high temperature surprising rather than word
	// salad: cut the tail, then sample the surviving head hot. Without it,
	// raising temperature mostly promotes the thousands of one-count continuations
	// that a sparse corpus is made of.
	TopK int

	// TopP is the nucleus threshold, applied after TopK. 1 disables.
	TopP float64

	// KNDiscount is the absolute discount D subtracted from each observed count.
	KNDiscount float64

	// KNRawMix is mu: how far the base case is pulled back from Kneser-Ney's
	// continuation distribution toward raw frequency. 0 is textbook KN, 1 is raw
	// counts.
	//
	// This is the single most counter-intuitive number in the codebase and the
	// comment on baseProb explains it. It is not a hedge against getting KN wrong.
	KNRawMix float64

	// MinDistinctAuthors is how many different people must have produced a
	// continuation before the bot will generate it, once that continuation carries
	// enough weight for the question to matter. See SoloRepeatLimit for the second
	// half of the rule, which is what "enough weight" means.
	//
	// n-gram weight is raw frequency, so repeating a phrase is a direct write to the
	// model and one determined user can teach the bot to say anything. This turns
	// that attack from persistence into collusion (SPEC.md section 4, A6).
	MinDistinctAuthors int

	// SoloRepeatLimit is the largest count at which an edge only ONE person produced
	// is still admitted. 0 disables the allowance, restoring the pre-M24 gate.
	//
	// # Why the gate needed a second number
	//
	// Requiring k authors regardless of count conflates two different things: an edge
	// one person said once, which is a sparse corpus, and an edge one person said
	// hundreds of times, which is the shape A6 actually describes. M23's measurement of
	// a real corpus found 92.82% of edges with a single author and, among those, exactly
	// ONE seen ten times or more and NONE seen twenty times or more. So the k=2 gate was
	// refusing 93.8% of the edges and 76.3% of the probability mass to defend against a
	// shape with one instance in it, leaving 0.93 admissible continuations per prefix at
	// order 1 and essentially none above it (SPEC.md section 8, finding 54).
	//
	// # Why the allowance keys on count specifically
	//
	// Because count is what makes poisoning work. Weight in this model IS raw frequency,
	// so a phrase repeated twice carries two counts against a corpus mass in the
	// hundreds of thousands and cannot steer anything; a phrase repeated hundreds of
	// times is the attack. Keying the allowance on the same quantity the attack uses is
	// what keeps this a narrowing of the gate rather than a hole in it: the cost of
	// writing an arbitrary phrase into the generatable graph goes from "two accounts"
	// to "one account and SoloRepeatLimit+1 messages", and past that point corroboration
	// is required exactly as before.
	//
	// The honest statement of what this costs is in SPEC.md section 4: input filtering
	// lowers the rate and only the emit gate bounds the result. This is an input-side
	// control being sized against measured data, not the thing standing between the bot
	// and something the operator has to answer for.
	SoloRepeatLimit int

	// SoloMaxOrder is the longest context at which the SoloRepeatLimit allowance
	// applies. 0 means no order restriction.
	SoloMaxOrder int

	// MinWords and MaxWords bound sentence length. The target is sampled between them
	// once per sentence, skewed short: a forty-word Markov ramble reads as a
	// malfunction in a chat channel and a six-word non-sequitur reads as a joke.
	MinWords int
	MaxWords int

	// CooccurrenceWindow bounds how far apart two words can be and still count as
	// co-occurring on the LEARN path. 0 means unbounded, which is the all-pairs loop
	// this replaces: quadratic in message length, inside the single write transaction
	// that serializes all ingestion.
	CooccurrenceWindow int

	// PromptRelevance is the logit added to a candidate that appears in the prompt.
	//
	// Its units changed in M7a and its old values are now out of range on purpose.
	// It used to be added to an unnormalized score whose scale was raw n-gram
	// counts, so its default was 15.0; here it is a logit, where 15.0 would
	// multiply a candidate's odds by three million and make prompt echo the only
	// thing the bot ever does. Keeping the variable's NAME while narrowing its
	// validated range means a stale 15.0 in an operator's .env is a startup error
	// that names the new range, rather than a silent behavior change. Renaming it
	// would have made the stale value simply stop being read, which is the failure
	// this repo keeps designing against.
	PromptRelevance float64
}

// Weights are the logit coefficients. See the package comment for why these are not
// environment variables.
//
// Every one is a bounded addition in log space, and the ranges are stated because an
// unbounded term is exactly what went wrong before: topic gravity was 1 + sum(...)
// with nothing capping the sum, multiplied into the score.
type Weights struct {
	// TopicGravity biases toward words associated with the prompt's core topics,
	// weighted by how well their usual position matches where we are in the
	// sentence. Squashed with tanh, so the term is bounded by this weight however
	// many topics pile on.
	TopicGravity float64

	// NameTopic rewards a candidate that IS a word people say about the person under
	// discussion. One hop from the name, where NameAssoc below is two.
	//
	// Above TopicGravity because a name is more specific than any one word in the message,
	// and below PromptName because naming the person is a more direct answer than describing
	// them. The three together are the ladder: name the person, then say what people say
	// about them, then say something adjacent to that.
	NameTopic float64

	// NameAssoc is the TRANSITIVE version: a candidate that co-occurs with something that
	// co-occurs with the name.
	//
	// It came down from 0.45 when NameTopic was added, and the arithmetic is the reason. A
	// candidate that is both one hop and two hops from the name now collects both terms, and
	// at 0.75 + 0.45 that is 1.20 on one axis, above PromptName at 0.90: a merely associated
	// word would outrank the person's actual name. At 0.30 the ceiling is 1.05, which is
	// defensible, because a word tied to the person both directly and transitively really is
	// about as good as naming them.
	NameAssoc float64

	// CurrentTopic nudges toward staying inside the topic the sentence started in.
	CurrentTopic float64

	// Significance rewards globally frequent words, gently. This is the term that
	// short tokens were invisible to until M6b, because topic counts skipped
	// anything under three characters, so "ok", "no" and "wtf" scored zero in a
	// server whose register is short interjections (SPEC.md finding G10).
	Significance float64

	// IsName gives a small edge to learned display names, ANY of them.
	IsName float64

	// PromptName rewards naming the person the prompt named, which IsName cannot
	// distinguish: it treats every learned name alike, so a reply to a message about one
	// person was as likely to name a different one.
	PromptName float64

	// Persona is the roast and aggro vocabulary bias. The lexicon it reads is a
	// package variable rather than a map rebuilt per candidate per step, which is
	// what the previous code did, fourteen entries and fourteen lowercase
	// conversions deep inside the innermost loop.
	Persona float64

	// RecentContext nudges toward words from the recent conversation.
	RecentContext float64

	// Repetition, ImmediateRepeat, Bigram and Trigram are penalties, so they are
	// negative. They are deliberately gentle: memetic repetition is the desired
	// register here, and a copypasta cadence or a doubled emote is the joke rather
	// than a defect. These suppress stuttering artifacts without flattening
	// repetition that looks intentional (SPEC.md section 5.3).
	Repetition      float64
	RepetitionCap   float64
	ImmediateRepeat float64
	BigramRepeat    float64
	TrigramRepeat   float64

	// EndEarly, EndLate and EndLateCap are the length model's three regimes: a
	// penalty below the floor easing to zero at the target, then a bonus growing past
	// the target so a sentence that has outstayed its welcome ends on its own rather
	// than only at the hard cap. See length.go.
	//
	// EndLateCap exists because an end token that becomes certain regardless of
	// context makes every long sentence stop in the same grammatical place, which
	// reads as a template.
	EndEarly   float64
	EndLate    float64
	EndLateCap float64

	// Connective is the mid-sentence nudge toward and/but/then/because, and away
	// from them at the very end.
	Connective float64

	// Continuity is added once per word of context a candidate was found at beyond the
	// first, so a continuation of the last three words outranks one of the last word alone.
	//
	// Interpolated Kneser-Ney already prefers higher-order evidence IN PRINCIPLE, but on a
	// corpus where nearly every high-order count is one, a context keeps only 1-D of its
	// mass and hands the rest down: at D=0.75 three quarters of every step's probability
	// belonged to candidates that only continue the last word. Once one of those is drawn,
	// the next two-word context is usually one nobody ever wrote, so the walk stays a bigram
	// walk for the rest of the sentence. That is the drift in the live output: replayed
	// against the production corpus, only 23% of replies were free of an unattested
	// trigram, and lowering D did not move it, because the problem was where the walk went
	// rather than how mass was split once there.
	//
	// 1.0 took that share to 32% at a cost of about four points of 4-gram attestation,
	// against thirty with the author gate off, and left the share of replies reusing a word
	// of their prompt where it was. It cannot buy back recitation the gate refuses: a
	// candidate only reaches the scorer with an order the gate already admitted it at, so
	// this ranks shared phrasing, never somebody's sentence. 1.5 reached 35% and is where
	// the golden fixture's criterion 7 starts failing, because continuing the chain starts
	// outbidding NameTopic for the person the prompt named; past that, replies also shrink
	// toward the four-word floor (SPEC.md section 8, finding 61).
	Continuity float64

	// StyleChance and StyleChanceName are the probability that the persona post-pass
	// adds filler, the second when the reply is about a recognized person.
	//
	// StyleChanceName came down from 0.65 in M16, and the reason is worth recording because
	// it looks like a taste change and is not. Legacy's judgement was that a reply about
	// somebody specific is the one most worth sharpening, and that was right WHEN NOTHING
	// ELSE MADE THE REPLY ABOUT THE PERSON: filler was carrying it. M15's seed budgets and
	// this milestone's NameTopic logit do that job now, so the filler no longer has to.
	//
	// The arithmetic also made 0.65 unreachable as a probability. Roast multiplies by 1.3 and
	// the length factor by up to 1.3, so a long roast reply about a named person reached
	// 1.098 and filler was CERTAIN rather than likely. Capping last is necessary but not
	// sufficient; a cap that binds is a number chosen wrong. At 0.45 the same reply lands at
	// 0.76 and the cap never binds.
	//
	// StyleChance deliberately did NOT move in the same change, so that a before-and-after
	// golden read attributes the difference to one number rather than two.
	StyleChance     float64
	StyleChanceName float64
}

// DefaultWeights are the starting point, to be moved by reading golden samples.
//
// The scale to keep in mind while tuning: log-probability differences between a
// strong and a weak continuation in a sparse corpus run to several nats, so a weight
// near 1.0 is a firm opinion and anything past 2.0 will override the model outright.
// Nothing here is above 1.0 except the repetition penalties, which are meant to
// override, and Continuity, which is 1.0 per word of context and corrects the model's
// own handling of a sparse corpus rather than overriding it.
func DefaultWeights() Weights {
	return Weights{
		TopicGravity:    0.70,
		NameTopic:       0.75,
		NameAssoc:       0.30,
		CurrentTopic:    0.35,
		Significance:    0.20,
		IsName:          0.25,
		PromptName:      0.90,
		Persona:         0.80,
		RecentContext:   0.45,
		Repetition:      -0.55,
		RepetitionCap:   -2.20,
		ImmediateRepeat: -2.50,
		BigramRepeat:    -1.60,
		TrigramRepeat:   -3.00,
		EndEarly:        -2.30,
		EndLate:         0.35,
		EndLateCap:      1.80,
		Connective:      0.15,
		Continuity:      1.00,
		StyleChance:     0.35,
		StyleChanceName: 0.45,
	}
}

// Generator holds the corpus, the dials and the randomness for one bot.
//
// It is safe for concurrent use as long as Source is, which DefaultSource is. It
// keeps no per-sentence state: everything mutable lives in the Step the caller owns,
// which is what lets one Generator serve every message goroutine.
type Generator struct {
	corpus  Corpus
	params  Params
	weights Weights
	src     Source
}

// New builds a Generator. A nil Source means DefaultSource.
func New(c Corpus, p Params, src Source) *Generator {
	if src == nil {
		src = DefaultSource{}
	}
	return &Generator{corpus: c, params: p, weights: DefaultWeights(), src: src}
}

// SetWeights overrides the logit coefficients. For the golden harness and for
// tuning; production uses the defaults.
func (g *Generator) SetWeights(w Weights) { g.weights = w }

// Params returns the dials, for callers that need the length bounds.
func (g *Generator) Params() Params { return g.params }
