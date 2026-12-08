package markov

import (
	"strings"

	"github.com/6586x57890143/peregrine/internal/text"
)

// Walk extends s.Sentence from s.Prefix until the length model is done, the chain runs out,
// or the model chooses the end sentinel, then trims a dangling tail. It reports whether the
// sentinel was chosen, and the error that stopped a step, if any.
//
// ONE loop for production and the golden harness. Each used to carry its own copy, and the
// copies drifted (findings 51 and 52; the harness also skipped the key lowercasing
// production does), so the instrument reported on a walk the bot did not run.
func (g *Generator) Walk(s *Step, seedIn SeedInput) (bool, error) {
	chose := false
	var err error
	for !s.Length.Done(len(s.Sentence)) && len(s.Prefix) > 0 {
		s.Position = s.Length.Progress(len(s.Sentence))

		var next string
		if next, err = g.Next(s); err != nil {
			break
		}
		if next == EndToken {
			// Unconditional. The floor lives in the length model as a logit penalty, so
			// there is no discard-and-retry here: if the model chose to end despite that
			// penalty, the alternatives were worse.
			chose = true
			break
		}
		if next == "" {
			// A dead end: no continuation, or the author-diversity gate refused every one.
			// Jump decides for itself whether jumping is worth it; its bounds live in the
			// engine.
			if next = g.Jump(seedIn, s); next == "" {
				break
			}
		}

		s.Sentence = append(s.Sentence, next)
		lower := text.LowerExceptURLs(next)
		s.Used[lower]++
		s.Ngrams[lower] = struct{}{}
		if len(s.Sentence) >= 2 {
			s.Ngrams[text.LowerExceptURLs(strings.Join(s.Sentence[len(s.Sentence)-2:], " "))] = struct{}{}
		}
		if len(s.Sentence) >= 3 {
			s.Ngrams[text.LowerExceptURLs(strings.Join(s.Sentence[len(s.Sentence)-3:], " "))] = struct{}{}
		}
		s.Prefix = append(s.Prefix, next)
		if len(s.Prefix) > g.params.MaxNGram-1 {
			s.Prefix = s.Prefix[1:]
		}
	}

	if s.Trace != nil {
		// Copied from the Step, which is the authority the jump bounds are enforced against.
		s.Trace.Jumps = s.Jumps
		s.Trace.ChoseEnd = chose
	}
	// Whether the sentence CHOSE to end decides how its trailing function words are trimmed:
	// somebody really ended a message on that word, which is evidence; a walk that merely
	// stopped is not.
	s.Sentence = TrimDangling(s.Sentence, chose)
	return chose, err
}

// Attempt is one walk's sentence and whether it chose the sentinel.
type Attempt struct {
	Words []string
	Ended bool
}

// Finished is an attempt worth stopping the re-seeds on: at least minWords long, and ended
// by choosing the sentinel. A sentence that ran dry stops mid-thought ("i will watch and
// i'm gonna"), which reads as the bot breaking, and a re-seed is cheap.
func (a Attempt) Finished(minWords int) bool { return a.Ended && len(a.Words) >= minWords }

// Beats reports whether a should replace b as the best attempt so far: a finished sentence
// beats an unfinished one, then the longer wins. Longest alone kept the first attempt past
// the floor even when it ran dry; replayed, preferring finished ones took clean replies from
// 53% to 56% and sentinel endings from 94% to 99%.
func (a Attempt) Beats(b Attempt, minWords int) bool {
	if fa, fb := a.Finished(minWords), b.Finished(minWords); fa != fb {
		return fa
	}
	return len(a.Words) > len(b.Words)
}
