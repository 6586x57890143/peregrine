package discordguard_test

import (
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestNothingBypassesTheGuard is the structural pin for finding 8 and A3.
//
// A behavioural test cannot cover this. Mention suppression only matters once a request has
// been marshalled and sent to Discord, so a test that exercises a handler proves nothing about
// a call site it happens not to reach, and the whole problem was that fourteen sites existed
// and a rule at thirteen of them is not a rule. This package's other tests cover the wire
// form; this one's job is to prove that every send in the repository actually comes here.
//
// The scan covers the whole module and the allow list is empty: outside internal/discordguard,
// no function may name a client method that speaks.
//
// The disgo port rewrote every name below. A list of discordgo names would still have passed
// against a disgo codebase, matching nothing, which is why TestTheBypassScanFindsAPlantedCall
// exists: a scan that cannot fail on a planted call proves nothing.
func TestNothingBypassesTheGuard(t *testing.T) {
	hits, scanned := bypasses(t, filepath.Join("..", ".."), filepath.Join("..", "..", "cmd"))
	for _, h := range hits {
		t.Errorf("%s. Every outbound Discord call goes through internal/discordguard, which "+
			"suppresses mentions, applies CheckEmit and honours PAUSE_ALL_WRITES. Peregrine's "+
			"output is Markov text assembled from what users typed, so a learned mention is a "+
			"corpus token the generator will emit again (SPEC.md section 8, finding 8)", h)
	}
	if scanned < 20 {
		t.Fatalf("scanned only %d files; the walk is wrong and this test proves nothing", scanned)
	}
}

func TestTheBypassScanFindsAPlantedCall(t *testing.T) {
	dir := t.TempDir()
	src := "package p\n\nfunc f(c any) {\n\tc.Rest.CreateMessage(1, nil)\n\te.DeferUpdateMessage()\n" +
		"\te.Respond(4, nil)\n\ts.guard.Respond(i, \"ok\", true)\n}\n"
	if err := os.WriteFile(filepath.Join(dir, "p.go"), []byte(src), 0o600); err != nil {
		t.Fatal(err)
	}
	if hits, _ := bypasses(t, dir); len(hits) != 3 {
		t.Fatalf("found %d planted calls, want the 3 that bypass the guard: %v", len(hits), hits)
	}
}

// forbidden is every method on disgo's REST client, gateway client and interaction events
// that sends, edits, deletes or reacts. Reads (GetMessages, GetMember) are deliberately
// absent: they cannot ping, and gating them would stop the bot learning.
//
// A forbidden-call list is only as good as its enumeration. When the guard grows a method,
// this grows with it, BEFORE the handler is written. Interaction responses are sends:
// ephemeral narrows who is harmed, not whether the bot said it.
var forbidden = map[string]bool{
	// rest.Channels
	"CreateMessage":      true,
	"UpdateMessage":      true,
	"DeleteMessage":      true,
	"BulkDeleteMessages": true,
	"CrosspostMessage":   true,
	"AddReaction":        true,
	"RemoveOwnReaction":  true,
	"RemoveUserReaction": true,
	"RemoveAllReactions": true,
	"PinMessage":         true,
	"SendTyping":         true,

	// rest.Interactions
	"CreateInteractionResponse": true,
	"UpdateInteractionResponse": true,
	"DeleteInteractionResponse": true,
	"CreateFollowupMessage":     true,
	"UpdateFollowupMessage":     true,
	"DeleteFollowupMessage":     true,

	// Interaction event helpers, which call the REST client themselves.
	"DeferCreateMessage": true,
	"DeferUpdateMessage": true,
	"Modal":              true,
	// Respond is also the guard's own method; a call through a field named guard is the guard.
	"Respond": true,

	// rest.Applications: registering is a write, kept here so it is logged in one place.
	"SetGlobalCommands":      true,
	"SetGuildCommands":       true,
	"CreateGlobalCommand":    true,
	"CreateGuildCommand":     true,
	"CreateApplicationEmoji": true,

	// Gateway: the presence line is text the whole server sees.
	"SetPresence": true,

	// rest.Webhooks and members, which nothing here should touch at all.
	"CreateWebhookMessage": true,
	"UpdateMember":         true,
}

// bypasses reports every call to a forbidden method outside internal/discordguard, and how
// many files it read.
func bypasses(t *testing.T, roots ...string) (hits []string, scanned int) {
	t.Helper()
	seen := map[string]bool{}
	fset := token.NewFileSet()
	for _, root := range roots {
		err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if d.IsDir() {
				switch d.Name() {
				case ".git", "voicenotes", "node_modules", "discordguard":
					return fs.SkipDir
				}
				return nil
			}
			if !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
				return nil
			}
			if abs, aerr := filepath.Abs(path); aerr == nil {
				if seen[abs] {
					return nil
				}
				seen[abs] = true
			}
			scanned++
			file, perr := parser.ParseFile(fset, path, nil, parser.SkipObjectResolution)
			if perr != nil {
				return perr
			}
			ast.Inspect(file, func(n ast.Node) bool {
				call, ok := n.(*ast.CallExpr)
				if !ok {
					return true
				}
				if sel, ok := call.Fun.(*ast.SelectorExpr); ok && forbidden[sel.Sel.Name] && !viaGuard(sel) {
					hits = append(hits, sel.Sel.Name+" at "+fset.Position(sel.Pos()).String())
				}
				return true
			})
			return nil
		})
		if err != nil {
			t.Fatalf("walk %s: %v", root, err)
		}
	}
	return hits, scanned
}

// viaGuard reports a call of the form x.guard.Respond, the one name the guard shares with
// disgo's events.
func viaGuard(sel *ast.SelectorExpr) bool {
	if sel.Sel.Name != "Respond" {
		return false
	}
	recv, ok := sel.X.(*ast.SelectorExpr)
	return ok && recv.Sel.Name == "guard"
}
