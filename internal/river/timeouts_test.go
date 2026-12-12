package riverjobs

import (
	"math"
	"testing"
	"time"

	"github.com/riverqueue/river"
	"github.com/riverqueue/river/rivertype"
	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/internal/eventnotice"
	"github.com/open-rails/openrails/internal/pspimport"
	"github.com/open-rails/openrails/internal/reconcile"
)

func assertRetryDelay(t *testing.T, want time.Duration, call func() time.Time) {
	t.Helper()
	before := time.Now()
	got := call()
	after := time.Now()
	require.False(t, got.Before(before.Add(want)), "retry %v is earlier than %v + %v", got, before, want)
	require.False(t, got.After(after.Add(want)), "retry %v is later than %v + %v", got, after, want)
}

func TestWorkerDefaultsNextRetry(t *testing.T) {
	var defaults WorkerDefaults[reconcile.PSPHistoryArgs]

	cases := []struct {
		name    string
		attempt int
		want    time.Duration
	}{
		{name: "negative attempt clamps to 1s", attempt: -5, want: time.Second},
		{name: "zero attempt clamps to 1s", attempt: 0, want: time.Second},
		{name: "attempt 1", attempt: 1, want: time.Second},
		{name: "attempt 2", attempt: 2, want: 16 * time.Second},
		{name: "attempt 3", attempt: 3, want: 81 * time.Second},
		{name: "attempt 4", attempt: 4, want: 256 * time.Second},
		{name: "attempt 5", attempt: 5, want: 625 * time.Second},
		{name: "attempt 10", attempt: 10, want: 10000 * time.Second},
		{name: "attempt 17 stays below 24h", attempt: 17, want: 83521 * time.Second},
		{name: "attempt 18 caps at 24h", attempt: 18, want: 24 * time.Hour},
		{name: "attempt 24 caps at 24h", attempt: 24, want: 24 * time.Hour},
		{name: "attempt 25 caps at 24h", attempt: 25, want: 24 * time.Hour},
		{name: "attempt 100 caps at 24h", attempt: 100, want: 24 * time.Hour},
		{name: "max int does not overflow", attempt: math.MaxInt, want: 24 * time.Hour},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			job := &river.Job[reconcile.PSPHistoryArgs]{
				JobRow: &rivertype.JobRow{Attempt: tc.attempt},
			}
			assertRetryDelay(t, tc.want, func() time.Time {
				return defaults.NextRetry(job)
			})
		})
	}

	t.Run("nil job and nil JobRow fall back to 1s", func(t *testing.T) {
		assertRetryDelay(t, time.Second, func() time.Time {
			return defaults.NextRetry(nil)
		})
		assertRetryDelay(t, time.Second, func() time.Time {
			return defaults.NextRetry(&river.Job[reconcile.PSPHistoryArgs]{})
		})
	})
}

func TestWorkerNextRetryInheritanceAndOverrides(t *testing.T) {
	t.Run("PSPHistoryWorker inherits 24h cap", func(t *testing.T) {
		var w river.Worker[reconcile.PSPHistoryArgs] = &PSPHistoryWorker{}
		assertRetryDelay(t, 16*time.Second, func() time.Time {
			return w.NextRetry(&river.Job[reconcile.PSPHistoryArgs]{
				JobRow: &rivertype.JobRow{Attempt: 2},
			})
		})
		assertRetryDelay(t, 24*time.Hour, func() time.Time {
			return w.NextRetry(&river.Job[reconcile.PSPHistoryArgs]{
				JobRow: &rivertype.JobRow{Attempt: 25},
			})
		})
	})

	t.Run("CCBillHistoryWorker inherits 24h cap", func(t *testing.T) {
		var w river.Worker[reconcile.CCBillHistoryArgs] = &CCBillHistoryWorker{}
		assertRetryDelay(t, 81*time.Second, func() time.Time {
			return w.NextRetry(&river.Job[reconcile.CCBillHistoryArgs]{
				JobRow: &rivertype.JobRow{Attempt: 3},
			})
		})
		assertRetryDelay(t, 24*time.Hour, func() time.Time {
			return w.NextRetry(&river.Job[reconcile.CCBillHistoryArgs]{
				JobRow: &rivertype.JobRow{Attempt: 25},
			})
		})
	})

	t.Run("EventNoticeWorker keeps its 1h cap override", func(t *testing.T) {
		var w river.Worker[eventnotice.Args] = &EventNoticeWorker{}
		assertRetryDelay(t, 16*time.Second, func() time.Time {
			return w.NextRetry(&river.Job[eventnotice.Args]{
				JobRow: &rivertype.JobRow{Attempt: 2},
			})
		})
		for _, attempt := range []int{8, 18, 25} {
			assertRetryDelay(t, time.Hour, func() time.Time {
				return w.NextRetry(&river.Job[eventnotice.Args]{
					JobRow: &rivertype.JobRow{Attempt: attempt},
				})
			})
		}
	})

	t.Run("PSPImportWorker keeps its pspimport.RetryDelay override", func(t *testing.T) {
		var w river.Worker[pspimport.JobArgs] = &PSPImportWorker{}
		for _, attempt := range []int{1, 2, 7, 8, 18, 25} {
			want := pspimport.RetryDelay(attempt)
			assertRetryDelay(t, want, func() time.Time {
				return w.NextRetry(&river.Job[pspimport.JobArgs]{
					JobRow: &rivertype.JobRow{Attempt: attempt},
				})
			})
		}
	})
}
