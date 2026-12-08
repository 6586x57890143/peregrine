package markov

import (
	"slices"
	"strings"
	"testing"
)

// TestStyleLeavesShortSentencesAlone. A three-word reply plus an opener is mostly
// filler, and filler is the seasoning rather than the dish.
func TestStyleLeavesShortSentencesAlone(t *testing.T) {
	w := DefaultWeights()
	w.StyleChance = 1.0
	w.StyleChanceName = 1.0

	for _, s := range []string{"", "bird", "bird moment", "the bird is"} {
		if got := Style(seeded(1, 2), w, s, PersonaRoast, true, AnyFiller); got != s {
			t.Errorf("Style(%q) = %q, want it untouched: under four words there is not "+
				"enough sentence to season", s, got)
		}
	}
}

// TestStyleInsertsFillerWhenTheChanceIsCertain. With chance forced to 1 every branch
// must produce something, which is what makes the four-way switch worth testing at all:
// three of its four arms were unreachable in practice in the old implementation because
// the chance was low and the arms were never separately exercised.
func TestStyleInsertsFillerWhenTheChanceIsCertain(t *testing.T) {
	w := DefaultWeights()
	w.StyleChance = 1.0
	w.StyleChanceName = 1.0

	const base = "the bird is loose in the server again"
	seenChanged := 0
	for i := range 60 {
		got := Style(seeded(uint64(i), uint64(i+1)), w, base, PersonaNeutral, false, AnyFiller)
		if got != base {
			seenChanged++
			// Whatever arm fired, the original words must all survive in order: filler
			// adds, it does not rewrite. A pass that dropped a word would be laundering
			// the sentence, which is a thing this repo refuses to do anywhere.
			if !containsInOrder(got, strings.Fields(base)) {
				t.Errorf("Style produced %q, which does not contain the original words in "+
					"order", got)
			}
		}
	}
	if seenChanged == 0 {
		t.Error("with the chance forced to 1, no sentence was ever styled")
	}
}

// TestStyleRespectsTheChance covers the dial itself: at zero the post-pass is off, which
// is what an operator turning the persona down should get.
func TestStyleRespectsTheChance(t *testing.T) {
	w := DefaultWeights()
	w.StyleChance = 0
	w.StyleChanceName = 0

	const base = "the bird is loose in the server again"
	for i := range 100 {
		if got := Style(seeded(uint64(i), 7), w, base, PersonaNeutral, false, AnyFiller); got != base {
			t.Fatalf("with StyleChance 0, Style still changed the sentence to %q", got)
		}
	}
}

// TestStyleIsMoreLikelyForANameAndForRoast. Both are legacy's judgement, preserved: a
// reply about a specific person is the one most worth sharpening, and the roast persona
// is the one that wants filler.
func TestStyleIsMoreLikelyForANameAndForRoast(t *testing.T) {
	w := DefaultWeights()
	const base = "the bird is loose in the server again"

	rate := func(persona Persona, aboutName bool) float64 {
		changed := 0
		const runs = 3000
		for i := range runs {
			if Style(seeded(uint64(i), 99), w, base, persona, aboutName, AnyFiller) != base {
				changed++
			}
		}
		return float64(changed) / runs
	}

	plain := rate(PersonaNeutral, false)
	named := rate(PersonaNeutral, true)
	roast := rate(PersonaRoast, false)

	if named <= plain {
		t.Errorf("named %.3f is not above plain %.3f", named, plain)
	}
	if roast <= plain {
		t.Errorf("roast %.3f is not above plain %.3f", roast, plain)
	}
}

// TestLexiconBiasOnlyAppliesToRoast, and the lexicon is shared with the post-pass rather
// than being a second copy. Two mechanisms with overlapping intent is what finding G6
// was about.
func TestLexiconBiasOnlyAppliesToRoast(t *testing.T) {
	g := New(newFake(), testParams(), seeded(1, 2))

	if got := g.lexiconBias(PersonaNeutral, "cringe"); got != 0 {
		t.Errorf("neutral persona applied a bias of %.3f", got)
	}
	got := g.lexiconBias(PersonaRoast, "cringe")
	if got <= 0 {
		t.Errorf("roast persona applied no bias to a lexicon word, got %.3f", got)
	}
	if got > DefaultWeights().Persona {
		t.Errorf("bias %.3f exceeds the persona weight %.3f", got, DefaultWeights().Persona)
	}
	if got := g.lexiconBias(PersonaRoast, "aardvark"); got != 0 {
		t.Errorf("a non-lexicon word got a bias of %.3f", got)
	}
}

// TestLexiconCoversTheInflectedForms is the follow-up to what the M7a golden samples
// exposed: matching is whole-token, so "cope" being in the lexicon did nothing for
// "coping", which is what people actually write. Stemming is the wrong answer for a meme
// register, where the inflected form is often the joke, so the forms are enumerated.
func TestLexiconCoversTheInflectedForms(t *testing.T) {
	pairs := [][2]string{
		{"cope", "coping"},
		{"seethe", "seething"},
		{"mald", "malding"},
		{"ratio", "ratioed"},
		{"clown", "clowning"},
	}
	for _, p := range pairs {
		if _, ok := roastLexicon[p[0]]; !ok {
			t.Errorf("base form %q missing from the lexicon", p[0])
		}
		if _, ok := roastLexicon[p[1]]; !ok {
			t.Errorf("inflected form %q missing from the lexicon; whole-token matching "+
				"means the base form does not cover it", p[1])
		}
	}
}

func TestPersonaString(t *testing.T) {
	if PersonaRoast.String() != "roast" || PersonaNeutral.String() != "neutral" {
		t.Error("persona names are used in log lines and must be readable")
	}
}

// containsInOrder reports whether every want appears in s, in order.
func containsInOrder(s string, want []string) bool {
	rest := s
	for _, w := range want {
		i := strings.Index(rest, w)
		if i < 0 {
			return false
		}
		rest = rest[i+len(w):]
	}
	return true
}

// TestStyleChanceIsCappedAfterTheLengthFactor.
//
// math.Min sat on the roast multiplier, before the length factor multiplied the result
// again, so a long reply about a named person in roast mode reached 1.048 and filler was
// certain. A cap that is not the last operation is not a cap.
func TestStyleChanceIsCappedAfterTheLengthFactor(t *testing.T) {
	w := DefaultWeights()
	long := strings.Repeat("word ", 20)

	// A source that always returns a value just under 1.0 must still sometimes decline,
	// which it cannot do if the effective chance ever reaches 1.0.
	src := fixedSource{f: 0.999}
	if got := Style(src, w, long, PersonaRoast, true, AnyFiller); got != long {
		t.Errorf("a 20-word roast reply about a named person always takes filler, so the "+
			"chance reached 1.0: got %q", got)
	}
}

// fixedSource returns a constant, for asserting about a probability rather than a draw.
type fixedSource struct{ f float64 }

func (s fixedSource) Float64() float64 { return s.f }
func (s fixedSource) IntN(n int) int   { return 0 }

// TestFillerIsKeptToJoinsTheCorpusHasMade. An opener or closer is offered only when every
// trigram across its seam with the sentence is attested; the rest would read as two
// fragments stapled together.
func TestFillerIsKeptToJoinsTheCorpusHasMade(t *testing.T) {
	c := newFake()
	c.learn(3, "a", "ngl the bird is loose")
	c.learn(3, "b", "idk but the bird flew")
	c.learn(3, "c", "it is loose lol")

	f := AttestedFiller(c, strings.Fields("the bird is loose"))
	if !slices.Equal(f.Openers, []string{"ngl", "idk but"}) {
		t.Errorf("openers = %v, want the two the corpus puts before %q", f.Openers, "the bird")
	}
	if !slices.Equal(f.Closers, []string{"lol"}) {
		t.Errorf("closers = %v, want only lol, which follows %q", f.Closers, "is loose")
	}
	if f := AttestedFiller(c, strings.Fields("nobody said this")); len(f.Openers)+len(f.Closers) != 0 {
		t.Errorf("filler %v offered for a sentence whose edges the corpus has never joined", f)
	}
}

// TestStyleFallsBackToTheEdgeThatHasFiller, and leaves the sentence plain when neither has
// any, rather than reaching for an unattested one.
func TestStyleFallsBackToTheEdgeThatHasFiller(t *testing.T) {
	w := DefaultWeights()
	w.StyleChance, w.StyleChanceName = 1, 1
	const base = "the bird is loose in the server again"
	// Always styles, and always draws the FRONT edge, which has nothing here.
	src := fixedSource{f: 0}
	if got := Style(src, w, base, PersonaNeutral, false, Filler{Closers: []string{"lol"}}); got != base+" lol" {
		t.Errorf("with only a closer allowed, got %q", got)
	}
	if got := Style(src, w, base, PersonaNeutral, false, Filler{}); got != base {
		t.Errorf("with no filler allowed, got %q", got)
	}
}
