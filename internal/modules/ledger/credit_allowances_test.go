package ledger

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestResolveEndedCredit(t *testing.T) {
	w1 := time.Date(2026, 1, 5, 0, 0, 0, 0, time.UTC)
	w2 := w1.AddDate(0, 0, 7)
	w3 := w2.AddDate(0, 0, 7)
	w4 := w3.AddDate(0, 0, 7)

	t.Run("empty", func(t *testing.T) {
		owed, lapsing, lapseDue := resolveEndedCredit(nil, nil, w2)
		require.Zero(t, owed)
		require.Zero(t, lapsing)
		require.False(t, lapseDue)
	})

	t.Run("single ended window inside vs past fold delay", func(t *testing.T) {
		entries := []endedCreditEntry{{startsAt: w1, endsAt: w2, left: 70}}
		owed, lapsing, lapseDue := resolveEndedCredit(entries, nil, w2.Add(time.Minute))
		require.Zero(t, owed)
		require.EqualValues(t, 70, lapsing)
		require.False(t, lapseDue, "inside fold delay")

		owed, lapsing, lapseDue = resolveEndedCredit(entries, nil, w2.Add(AllowanceFoldDelay))
		require.Zero(t, owed)
		require.EqualValues(t, 70, lapsing)
		require.True(t, lapseDue, "at fold delay deadline")
	})

	t.Run("ended grant two windows old with no pending usage lapses in full", func(t *testing.T) {
		entries := []endedCreditEntry{{startsAt: w1, endsAt: w2, left: 70}}
		owed, lapsing, lapseDue := resolveEndedCredit(entries, nil, w3.Add(time.Hour))
		require.Zero(t, owed)
		require.EqualValues(t, 70, lapsing)
		require.True(t, lapseDue)
	})

	t.Run("disjoint windows two windows apart never let week 1 pay week 2 usage", func(t *testing.T) {
		entries := []endedCreditEntry{
			{startsAt: w1, endsAt: w2, left: 100},
			{startsAt: w2, endsAt: w3, left: 100},
		}
		pending := map[time.Time]int64{w2: 0, w3: 30}
		owed, lapsing, lapseDue := resolveEndedCredit(entries, pending, w3.Add(time.Hour))
		require.Zero(t, owed)
		require.EqualValues(t, 170, lapsing, "all 100 of week 1 and 70 of week 2 lapse")
		require.True(t, lapseDue)
	})

	t.Run("disjoint week 2 grant never covers week 1 excess usage", func(t *testing.T) {
		entries := []endedCreditEntry{
			{startsAt: w1, endsAt: w2, left: 100},
			{startsAt: w2, endsAt: w3, left: 100},
		}
		pending := map[time.Time]int64{w2: 120, w3: 120}
		owed, lapsing, lapseDue := resolveEndedCredit(entries, pending, w3.Add(time.Hour))
		require.Zero(t, owed)
		require.EqualValues(t, 100, lapsing, "week 1 paid 100 of its 120; week 2 lapses all 100")
		require.True(t, lapseDue)
	})

	t.Run("unissued gate-only window two windows old pays its own usage", func(t *testing.T) {
		entries := []endedCreditEntry{{startsAt: w1, endsAt: w2, owed: 100}}
		pending := map[time.Time]int64{w2: 30}
		owed, lapsing, lapseDue := resolveEndedCredit(entries, pending, w4)
		require.EqualValues(t, 30, owed)
		require.Zero(t, lapsing)
		require.False(t, lapseDue)
	})

	t.Run("partially issued and mid-window upgraded ended window", func(t *testing.T) {
		entries := []endedCreditEntry{{startsAt: w1, endsAt: w2, owed: 50, left: 50}}
		pending := map[time.Time]int64{w2: 80}
		owed, lapsing, lapseDue := resolveEndedCredit(entries, pending, w3)
		require.EqualValues(t, 50, owed)
		require.EqualValues(t, 20, lapsing)
		require.True(t, lapseDue)
	})

	t.Run("overlapping daily and weekly windows at the same cutoff", func(t *testing.T) {
		d6 := w1.AddDate(0, 0, 5)
		d7 := w1.AddDate(0, 0, 6)
		entries := []endedCreditEntry{
			{startsAt: d6, endsAt: d7, left: 10},
			{startsAt: d7, endsAt: w2, left: 10},
			{startsAt: w1, endsAt: w2, left: 10},
		}
		// Day 6 had 20 usage (10 paid by day 6's grant, 10 unpaid); day 7 had 5 usage.
		pending := map[time.Time]int64{d7: 20, w2: 25}
		owed, lapsing, lapseDue := resolveEndedCredit(entries, pending, w2.Add(time.Hour))
		require.Zero(t, owed)
		require.EqualValues(t, 5, lapsing, "day 7 covers its 5 and lapses 5; weekly covers day 6's unpaid 10")
		require.True(t, lapseDue)
	})

	t.Run("lapseDue checks each cutoff independently", func(t *testing.T) {
		// Week 1 is past fold delay but fully covered by usage (0 lapsing);
		// Week 2 has 100 lapsing but is still inside its own fold delay.
		entries := []endedCreditEntry{
			{startsAt: w1, endsAt: w2, left: 30},
			{startsAt: w2, endsAt: w3, left: 100},
		}
		pending := map[time.Time]int64{w1: 0, w2: 30, w3: 30}
		owed, lapsing, lapseDue := resolveEndedCredit(entries, pending, w3.Add(time.Minute))
		require.Zero(t, owed)
		require.EqualValues(t, 100, lapsing)
		require.False(t, lapseDue, "only week 2 has lapsing credit and it is still within its fold delay")
	})

	t.Run("overlapping windows after earlier unpaid excess never double-count usage", func(t *testing.T) {
		// w0=[w1,w2) has 10 left against 100 usage (90 unpaid excess).
		// In [w2,w3), d7=[d7,w3) has 10 left against 20 usage, and wk=[w2,w3) has 50 left
		// with 0 usage in [w2,d7). d7 takes 10 of [d7,w3), leaving only 10 for wk (40 lapsing).
		d7 := w2.AddDate(0, 0, 6)
		entries := []endedCreditEntry{
			{startsAt: w1, endsAt: w2, left: 10},
			{startsAt: d7, endsAt: w3, left: 10},
			{startsAt: w2, endsAt: w3, left: 50},
		}
		pending := map[time.Time]int64{w1: 0, w2: 100, d7: 100, w3: 120}
		owed, lapsing, lapseDue := resolveEndedCredit(entries, pending, w3.Add(time.Hour))
		require.Zero(t, owed)
		require.EqualValues(t, 40, lapsing, "wk covers only the remaining 10 of [d7,w3), so 40 lapses")
		require.True(t, lapseDue)

		// When d7's usage is exactly 10 and wk has 10 left, d7 takes all 10 so
		// wk lapses its full 10 and lapseDue must be true.
		entriesExact := []endedCreditEntry{
			{startsAt: w1, endsAt: w2, left: 10},
			{startsAt: d7, endsAt: w3, left: 10},
			{startsAt: w2, endsAt: w3, left: 10},
		}
		pendingExact := map[time.Time]int64{w1: 0, w2: 100, d7: 100, w3: 110}
		owed, lapsing, lapseDue = resolveEndedCredit(entriesExact, pendingExact, w3.Add(time.Hour))
		require.Zero(t, owed)
		require.EqualValues(t, 10, lapsing, "d7 consumes all 10 of [d7,w3), so wk lapses its full 10")
		require.True(t, lapseDue)
	})

	t.Run("usage before an ended entry startsAt is never covered", func(t *testing.T) {
		// Unposted usage of 30 in week 1, with no week 1 entry (e.g. no Pro in week 1
		// or week 1 grant already exhausted), and an unused week 2 grant of 100.
		entries := []endedCreditEntry{{startsAt: w2, endsAt: w3, left: 100}}
		pending := map[time.Time]int64{w2: 30, w3: 30}
		owed, lapsing, lapseDue := resolveEndedCredit(entries, pending, w3.Add(time.Hour))
		require.Zero(t, owed)
		require.EqualValues(t, 100, lapsing, "week 2 grant cannot cover week 1 usage before its startsAt")
		require.True(t, lapseDue)

		// Mid-window usage_reversal grant starting at mid with 20 left: 50 usage
		// occurred before mid and 5 after mid; only the 5 after mid is covered.
		mid := w1.AddDate(0, 0, 3)
		reversal := []endedCreditEntry{{startsAt: mid, endsAt: w2, left: 20}}
		pendingRev := map[time.Time]int64{mid: 50, w2: 55}
		owed, lapsing, lapseDue = resolveEndedCredit(reversal, pendingRev, w2.Add(time.Hour))
		require.Zero(t, owed)
		require.EqualValues(t, 15, lapsing, "usage_reversal covers only the 5 after its effective_at")
		require.True(t, lapseDue)
	})
}
