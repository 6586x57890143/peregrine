package leaderboard

import (
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestLeaderboardResetsOnANewWeekAndCatchesUp(t *testing.T) {
	// A Wednesday.
	start := time.Date(2024, 6, 5, 12, 0, 0, 0, time.UTC)
	l := NewLeaderboard(start)
	l.AddWin("u1", "alice", time.Second, 1)

	if l.MaybeReset(start.Add(time.Hour)) {
		t.Error("reset within the same week")
	}
	if len(l.Entries()) != 1 {
		t.Error("scores were cleared without a reset")
	}

	// The following THURSDAY: well past Monday, so the old code would have missed the
	// window entirely and left the board stale for another week.
	next := start.AddDate(0, 0, 8)
	if !l.MaybeReset(next) {
		t.Fatal("a new week did not reset the board. The old NTP check only fired during " +
			"one hour on Monday, so downtime or a failed query skipped a whole week")
	}
	if len(l.Entries()) != 0 {
		t.Error("the board was not cleared")
	}
	if got := l.WeekStart(); got != StartOfWeekUTC(next) {
		t.Errorf("week start = %v, want %v", got, StartOfWeekUTC(next))
	}

	// Idempotent: a second tick in the same week must not reset again, or a win recorded
	// between ticks would vanish.
	l.AddWin("u2", "bob", time.Second, 1)
	if l.MaybeReset(next.Add(time.Hour)) {
		t.Error("reset twice in one week, discarding a win")
	}
	if len(l.Entries()) != 1 {
		t.Error("the win recorded after the reset was lost")
	}
}

func TestStartOfWeekUTCIsMondayMidnight(t *testing.T) {
	cases := map[string]time.Time{
		// A Monday stays where it is, at midnight.
		"2024-06-03T00:00:00Z": time.Date(2024, 6, 3, 0, 0, 0, 0, time.UTC),
		"2024-06-03T23:59:59Z": time.Date(2024, 6, 3, 0, 0, 0, 0, time.UTC),
		// A Sunday belongs to the week that began six days earlier, which is the case a
		// naive weekday subtraction gets wrong because Sunday is 0.
		"2024-06-09T12:00:00Z": time.Date(2024, 6, 3, 0, 0, 0, 0, time.UTC),
		"2024-06-05T12:00:00Z": time.Date(2024, 6, 3, 0, 0, 0, 0, time.UTC),
	}
	for in, want := range cases {
		at, err := time.Parse(time.RFC3339, in)
		if err != nil {
			t.Fatal(err)
		}
		if got := StartOfWeekUTC(at); !got.Equal(want) {
			t.Errorf("StartOfWeekUTC(%s) = %v, want %v", in, got, want)
		}
	}
}

func TestLeaderboardMarshalsUnderTheLock(t *testing.T) {
	l := NewLeaderboard(time.Now())

	var wg sync.WaitGroup
	for i := range 50 {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			l.AddWin("u"+string(rune('a'+i%26)), "player", time.Second, 1)
		}(i)
	}
	for range 50 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, err := json.Marshal(l); err != nil {
				t.Errorf("Marshal: %v", err)
			}
		}()
	}
	for range 20 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_ = l.Scores()
			_ = l.Entries()
		}()
	}
	wg.Wait()
}

func TestLeaderboardRoundTripsAndReadsTheOldFormat(t *testing.T) {
	now := time.Date(2024, 6, 5, 12, 0, 0, 0, time.UTC)

	original := NewLeaderboard(now)
	original.AddWin("u1", "alice", time.Second, 1)
	original.AddWin("u1", "alice", time.Second, 1)
	original.AddWin("u2", "bob", time.Second, 1)

	encoded, err := json.Marshal(original)
	if err != nil {
		t.Fatalf("Marshal: %v", err)
	}
	if strings.Contains(string(encoded), "Mutex") {
		t.Error("the mutex was serialized")
	}

	var restored Leaderboard
	if err := json.Unmarshal(encoded, &restored); err != nil {
		t.Fatalf("Unmarshal: %v", err)
	}
	if got := restored.Entries(); len(got) != 2 || got[0].Wins != 2 || got[0].Username != "alice" {
		t.Errorf("round trip lost data: %+v", got)
	}
	if got := restored.WeekStart(); got != StartOfWeekUTC(now) {
		t.Errorf("week start = %v, want %v", got, StartOfWeekUTC(now))
	}

	// The pre-M11 shape, with week_start_date and last_reset.
	old := `{"week_start_date":"2024-06-03T00:00:00Z","last_reset":"2024-06-03T00:00:00Z",` +
		`"scores":{"u9":{"user_id":"u9","username":"carol","wins":7}}}`
	var legacyBoard Leaderboard
	if err := json.Unmarshal([]byte(old), &legacyBoard); err != nil {
		t.Fatalf("Unmarshal old format: %v", err)
	}
	got := legacyBoard.Entries()
	if len(got) != 1 || got[0].Wins != 7 {
		t.Errorf("the pre-M11 format lost its scores: %+v. Unlike the corpus, a week of "+
			"wins cannot be rebuilt from anything", got)
	}
	if legacyBoard.WeekStart() != time.Date(2024, 6, 3, 0, 0, 0, 0, time.UTC) {
		t.Errorf("the old week start was not carried over: %v", legacyBoard.WeekStart())
	}

	// M21b's fields default to zero rather than failing the load, which is what omitempty buys.
	// A board persisted before this milestone has no streaks and no records, and saying so is
	// correct; refusing to load it would throw away a week nothing else can rebuild.
	if e := got[0]; e.Streak != 0 || e.Best != 0 || e.FastestMS != 0 {
		t.Errorf("an M11-era entry arrived with invented records: %+v", e)
	}
	if _, ok := legacyBoard.Fastest(); ok {
		t.Error("a board with no recorded solve times claimed a fastest solve")
	}
	if _, ok := legacyBoard.Streak(); ok {
		t.Error("a board with no last winner claimed a streak")
	}
}

// ---------------------------------------------------------------- streaks and records, M21b

func TestAStreakBelongsToTheCurrentWinnerOnly(t *testing.T) {
	l := NewLeaderboard(time.Now())

	l.AddWin("u1", "alice", 2*time.Second, 1)
	if _, ok := l.Streak(); ok {
		t.Error("one win was reported as a streak. That line would appear after every game")
	}

	l.AddWin("u1", "alice", 3*time.Second, 1)
	e, ok := l.Streak()
	if !ok || e.UserID != "u1" || e.Streak != 2 {
		t.Errorf("streak = %+v, %v, want alice on 2", e, ok)
	}

	// Somebody else winning ends it rather than shortening it.
	l.AddWin("u2", "bob", 4*time.Second, 1)
	if _, ok := l.Streak(); ok {
		t.Error("alice's streak survived bob winning")
	}

	// And the best is kept even though the current run is over.
	for _, entry := range l.Entries() {
		if entry.UserID == "u1" && entry.Best != 2 {
			t.Errorf("alice's best streak = %d, want 2", entry.Best)
		}
	}
}

func TestFastestKeepsThePersonalBestAndTheWeeklyRecord(t *testing.T) {
	l := NewLeaderboard(time.Now())

	l.AddWin("u1", "alice", 5*time.Second, 1)
	l.AddWin("u2", "bob", 2*time.Second, 1)
	l.AddWin("u1", "alice", 3*time.Second, 1) // alice improves, but not past bob

	e, ok := l.Fastest()
	if !ok || e.UserID != "u2" || e.FastestMS != 2000 {
		t.Errorf("fastest = %+v, %v, want bob at 2000ms", e, ok)
	}
	for _, entry := range l.Entries() {
		if entry.UserID == "u1" && entry.FastestMS != 3000 {
			t.Errorf("alice's personal best = %dms, want 3000: a slower later solve overwrote it",
				entry.FastestMS)
		}
	}

	// A win with no measured time records no record, rather than claiming an instant solve.
	l2 := NewLeaderboard(time.Now())
	l2.AddWin("u1", "alice", 0, 1)
	if _, ok := l2.Fastest(); ok {
		t.Error("a win with no solve time was recorded as the fastest of the week")
	}
}

func TestTheWeeklyResetClearsTheStreakToo(t *testing.T) {
	now := time.Date(2024, 6, 5, 12, 0, 0, 0, time.UTC)
	l := NewLeaderboard(now)
	l.AddWin("u1", "alice", time.Second, 1)
	l.AddWin("u1", "alice", time.Second, 1)
	if _, ok := l.Streak(); !ok {
		t.Fatal("no streak to reset")
	}

	if !l.MaybeReset(now.AddDate(0, 0, 7)) {
		t.Fatal("the week did not turn over")
	}
	if _, ok := l.Streak(); ok {
		t.Error("a streak survived the weekly reset")
	}
	if _, ok := l.Fastest(); ok {
		t.Error("a record survived the weekly reset")
	}
}

func TestLeaderboardEntriesAreStablyOrdered(t *testing.T) {
	l := NewLeaderboard(time.Now())
	l.AddWin("u1", "zoe", time.Second, 1)
	l.AddWin("u2", "adam", time.Second, 1)
	l.AddWin("u3", "carol", time.Second, 1)
	l.AddWin("u3", "carol", time.Second, 1)

	for range 20 {
		got := l.Entries()
		if got[0].Username != "carol" {
			t.Fatalf("top entry = %q, want carol with 2 wins", got[0].Username)
		}
		// Equal wins break on username, so the order does not shuffle between calls.
		if got[1].Username != "adam" || got[2].Username != "zoe" {
			t.Fatalf("tied entries are not stably ordered: %+v", got)
		}
	}
}

func TestRankNeedsNoNamesAndUsesCompetitionRanking(t *testing.T) {
	scores := map[string]int{
		"a": 10,
		"b": 7,
		"c": 7, // tied with b
		"d": 3,
		"e": 0, // no score at all, so not a player
	}

	board := Rank(scores, "", 10, 1)

	if board.Players != 4 {
		t.Errorf("Players = %d, want 4: a zero score is not a placing", board.Players)
	}
	if len(board.Top) != 4 {
		t.Fatalf("Top has %d rows, want 4: %+v", len(board.Top), board.Top)
	}

	wantRanks := map[string]int{"a": 1, "b": 2, "c": 2, "d": 4}
	for _, row := range board.Top {
		if row.Rank != wantRanks[row.UserID] {
			t.Errorf("%s ranked %d, want %d: equal scores share a rank and the next one skips",
				row.UserID, row.Rank, wantRanks[row.UserID])
		}
		if row.Name != "" {
			t.Errorf("%s came out of Rank with a name already set; ranking must not resolve one",
				row.UserID)
		}
	}
}

func TestABoardCarriesTheViewersOwnRowWhenTheyAreOutsideTheTop(t *testing.T) {
	scores := map[string]int{}
	for i := range 30 {
		// Descending scores, so user 00 is first and user 29 is last.
		scores[fmt.Sprintf("u%02d", i)] = 100 - i
	}

	board := Rank(scores, "u17", 10, 1)

	if len(board.Top) != 10 {
		t.Fatalf("Top has %d rows, want 10", len(board.Top))
	}
	if board.You == nil {
		t.Fatal("the viewer sits at 18th and got no row of their own")
	}
	if board.You.Rank != 18 {
		t.Errorf("viewer rank = %d, want 18", board.You.Rank)
	}
	if board.You.UserID != "u17" {
		t.Errorf("viewer row is %s, want u17", board.You.UserID)
	}
	if board.Unranked {
		t.Error("a viewer with a score was reported as unranked")
	}
}

func TestAViewerInsideTheTopGetsNoSecondRow(t *testing.T) {
	scores := map[string]int{"a": 10, "b": 9, "c": 8}

	board := Rank(scores, "b", 10, 1)

	if board.You != nil {
		t.Errorf("a viewer already shown at rank %d got a duplicate row", board.You.Rank)
	}
	if board.Unranked {
		t.Error("a viewer on the board was reported as unranked")
	}
}

func TestAViewerWithNoScoreIsReportedAsUnranked(t *testing.T) {
	board := Rank(map[string]int{"a": 3}, "nobody", 10, 1)

	if !board.Unranked {
		t.Error("a viewer with no score was not reported as unranked")
	}
	if board.You != nil {
		t.Error("a viewer with no score got a row")
	}

	// And with no viewer at all, neither is claimed.
	anonymous := Rank(map[string]int{"a": 3}, "", 10, 1)
	if anonymous.Unranked || anonymous.You != nil {
		t.Error("a board with no viewer claimed something about one")
	}
}

func TestNamesNeededIsBoundedByWhatIsRendered(t *testing.T) {
	scores := map[string]int{}
	for i := range 200 {
		scores[fmt.Sprintf("u%03d", i)] = 200 - i
	}

	board := Rank(scores, "u150", 10, 1)
	needed := board.NamesNeeded()

	if len(needed) != 11 {
		t.Errorf("NamesNeeded returned %d ids for a 200-player board, want 11 (ten rows plus "+
			"the viewer). Resolving more than this is the cost M21a exists to remove", len(needed))
	}

	// And filling them in touches nothing else.
	calls := 0
	named := board.WithNames(func(id string) string {
		calls++
		return "name-" + id
	})
	if calls != 11 {
		t.Errorf("WithNames resolved %d names, want 11", calls)
	}
	if named.Top[0].Name == "" || named.You == nil || named.You.Name == "" {
		t.Error("WithNames left a rendered row without a name")
	}
	// The original is untouched, so a caller cannot be surprised by an aliased slice.
	if board.Top[0].Name != "" {
		t.Error("WithNames mutated the board it was called on")
	}
}

func TestTiedRowsOrderStably(t *testing.T) {
	scores := map[string]int{"z": 5, "a": 5, "m": 5, "q": 5}

	first := Rank(scores, "", 10, 1)
	for range 20 {
		again := Rank(scores, "", 10, 1)
		for i := range first.Top {
			if first.Top[i].UserID != again.Top[i].UserID {
				t.Fatalf("tied rows shuffled between calls: %v then %v",
					ids(first.Top), ids(again.Top))
			}
		}
	}
}

func TestNextResetAgreesWithTheResetThatHappens(t *testing.T) {
	now := time.Date(2024, 6, 5, 12, 0, 0, 0, time.UTC) // a Wednesday
	l := NewLeaderboard(now)

	next := l.NextReset(now)
	if next != StartOfWeekUTC(now).AddDate(0, 0, 7) {
		t.Fatalf("NextReset = %v, which is not one week past the boundary MaybeReset compares", next)
	}

	// One second before the promised reset, nothing happens. One second after, it does.
	if l.MaybeReset(next.Add(-time.Second)) {
		t.Error("the board reset before the moment it promised")
	}
	if !l.MaybeReset(next.Add(time.Second)) {
		t.Error("the board did not reset at the moment it promised")
	}
}

// M32: paging.

func TestPageTwoShowsTheSecondTenAtTheirRealRanks(t *testing.T) {
	scores := map[string]int{}
	for i := range 25 {
		scores[fmt.Sprintf("u%02d", i)] = 100 - i
	}

	board := Rank(scores, "", 10, 2)
	if board.Pages != 3 {
		t.Errorf("Pages = %d, want 3 for 25 players ten to a page", board.Pages)
	}
	if board.Page != 2 {
		t.Errorf("Page = %d, want 2", board.Page)
	}
	if len(board.Top) != 10 {
		t.Fatalf("page two has %d rows, want 10", len(board.Top))
	}
	if board.Top[0].Rank != 11 || board.Top[9].Rank != 20 {
		t.Errorf("page two covers ranks %d to %d, want 11 to 20",
			board.Top[0].Rank, board.Top[9].Rank)
	}
}

func TestAnOutOfRangePageIsClamped(t *testing.T) {
	scores := map[string]int{"a": 3, "b": 2, "c": 1}

	for _, page := range []int{-1, 0, 1, 7} {
		board := Rank(scores, "", 10, page)
		if board.Page != 1 || board.Pages != 1 {
			t.Errorf("page %d resolved to %d/%d, want 1/1", page, board.Page, board.Pages)
		}
		if len(board.Top) != 3 {
			t.Errorf("page %d showed %d rows, want all 3", page, len(board.Top))
		}
	}

	// An empty board is page 1 of 1, not page 1 of 0: a next button on a board with nothing on
	// it would be a control that leads nowhere.
	if empty := Rank(map[string]int{}, "", 10, 1); empty.Pages != 1 || empty.Page != 1 {
		t.Errorf("an empty board is page %d/%d, want 1/1", empty.Page, empty.Pages)
	}
}

func TestTheEleventhSlotFollowsThePage(t *testing.T) {
	scores := map[string]int{}
	for i := range 25 {
		scores[fmt.Sprintf("u%02d", i)] = 100 - i
	}
	viewer := "u14" // fifteenth, which is on page two

	first := Rank(scores, viewer, 10, 1)
	if first.You == nil {
		t.Fatal("the viewer is off page one and their own row is missing from it")
	}
	if first.You.Rank != 15 {
		t.Errorf("the viewer's row says rank %d, want 15", first.You.Rank)
	}

	second := Rank(scores, viewer, 10, 2)
	if second.You != nil {
		t.Error("the viewer is on page two and was ALSO printed under the divider, so they " +
			"appear twice on one card")
	}
	found := false
	for _, row := range second.Top {
		found = found || row.UserID == viewer
	}
	if !found {
		t.Error("the viewer is not in page two's rows either, so they vanished entirely")
	}
}

func TestGoldDoesNotTouchPointsOrStreak(t *testing.T) {
	l := NewLeaderboard(time.Date(2026, 9, 23, 12, 0, 0, 0, time.UTC))
	l.AddWin("u1", "alice", time.Second, 3)
	l.AddGold("u1", "alice", 5000)
	l.AddGold("u2", "bob", 700)
	l.AddWin("u1", "alice", time.Second, 3)

	e, ok := l.Streak()
	if !ok || e.UserID != "u1" || e.Streak != 2 || e.Points != 6 || e.Wins != 2 || e.Gold != 5000 {
		t.Fatalf("streak %+v ok %v", e, ok)
	}
	if scores := l.Scores(); scores["u2"] != 0 {
		t.Errorf("a gold-only player has %d scramble points", scores["u2"])
	}
	if golds := l.Golds(); golds["u1"] != 5000 || golds["u2"] != 700 || len(golds) != 2 {
		t.Errorf("golds %v", golds)
	}
	if b := Rank(l.Scores(), "", 10, 1); b.Players != 1 {
		t.Errorf("a gold-only player is ranked on the scramble board: %+v", b)
	}
	if l.BackfillPoints(10) != 0 {
		t.Error("backfill converted a gold-only entry into scramble points")
	}
	l.AddGold("u3", "carol", 0)
	l.AddGold("u3", "carol", -5)
	if _, ok := l.Golds()["u3"]; ok {
		t.Error("an entry was created for a player who earned nothing")
	}
}

func TestGoldResetsWithTheWeek(t *testing.T) {
	now := time.Date(2026, 9, 23, 12, 0, 0, 0, time.UTC)
	l := NewLeaderboard(now)
	l.AddGold("u1", "alice", 5000)
	if !l.MaybeReset(now.AddDate(0, 0, 7)) {
		t.Fatal("no reset")
	}
	if len(l.Golds()) != 0 {
		t.Fatalf("gold survived the weekly reset: %v", l.Golds())
	}
}

func TestAPreGoldBoardStillLoads(t *testing.T) {
	old := `{"week_start":"2026-09-21T00:00:00Z","scores":{"u9":{"user_id":"u9","username":"carol","wins":2,"points":8}}}`
	var l Leaderboard
	if err := json.Unmarshal([]byte(old), &l); err != nil {
		t.Fatal(err)
	}
	if len(l.Golds()) != 0 || l.Scores()["u9"] != 8 {
		t.Fatalf("golds %v scores %v", l.Golds(), l.Scores())
	}
	l.AddGold("u9", "carol", 1200)
	raw, err := json.Marshal(&l)
	if err != nil {
		t.Fatal(err)
	}
	var back Leaderboard
	if err := json.Unmarshal(raw, &back); err != nil {
		t.Fatal(err)
	}
	if back.Golds()["u9"] != 1200 || back.Scores()["u9"] != 8 {
		t.Fatalf("round trip: golds %v scores %v", back.Golds(), back.Scores())
	}
}

func TestPointsAreBackfilledOnceForABoardWrittenBeforeTheyExisted(t *testing.T) {
	// An M21-era blob: wins, no points.
	blob := `{"week_start":"` + StartOfWeekUTC(time.Now()).Format(time.RFC3339) +
		`","scores":{"a":{"user_id":"a","username":"ann","wins":3},` +
		`"b":{"user_id":"b","username":"bob","wins":1}}}`

	var l Leaderboard
	if err := json.Unmarshal([]byte(blob), &l); err != nil {
		t.Fatalf("Unmarshal: %v", err)
	}
	if got := l.Scores(); got["a"] != 0 {
		t.Fatalf("the fixture already carries points (%v), so this proves nothing", got)
	}

	if n := l.BackfillPoints(4); n != 2 {
		t.Errorf("converted %d entries, want 2", n)
	}
	if got := l.Scores(); got["a"] != 12 || got["b"] != 4 {
		t.Errorf("scores = %v, want a=12 b=4 at four points a win", got)
	}

	// Idempotent. A second call after a win has landed must not inflate anybody.
	l.AddWin("b", "bob", time.Second, 3)
	if n := l.BackfillPoints(4); n != 0 {
		t.Errorf("a second backfill converted %d entries", n)
	}
	if got := l.Scores(); got["b"] != 7 {
		t.Errorf("b = %d, want 7: the backfilled 4 plus a 3-point win", got["b"])
	}
}

func TestTheBoardRanksByPointsRatherThanWins(t *testing.T) {
	l := NewLeaderboard(time.Now())

	for range 3 {
		l.AddWin("many", "many", time.Second, 1)
	}
	l.AddWin("few", "few", time.Second, 4)
	l.AddWin("few", "few", time.Second, 4)

	b := Rank(l.Scores(), "", 10, 1)
	if len(b.Top) < 2 {
		t.Fatalf("board = %v", b.Top)
	}
	if b.Top[0].UserID != "few" {
		t.Errorf("top row is %q with %d; two four-point wins must outrank three one-point ones",
			b.Top[0].UserID, b.Top[0].Score)
	}
}

func TestAWinIsAlwaysWorthSomething(t *testing.T) {
	l := NewLeaderboard(time.Now())
	l.AddWin("a", "ann", time.Second, 0)
	l.AddWin("b", "bob", time.Second, -5)

	got := l.Scores()
	if got["a"] != 1 || got["b"] != 1 {
		t.Errorf("scores = %v, want both floored to 1", got)
	}
}

func ids(rows []Row) []string {
	out := make([]string, 0, len(rows))
	for _, r := range rows {
		out = append(out, r.UserID)
	}
	return out
}
