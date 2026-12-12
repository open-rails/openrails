package nmi

import (
	"context"
	"encoding/xml"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	nmiint "github.com/open-rails/openrails/internal/integrations/nmi"
	"github.com/open-rails/openrails/internal/retry"
)

func TestAdaptHistoryWindow(t *testing.T) {
	t.Run("hot_window_caps_at_7d_and_shrinks_on_dense_then_recovers", func(t *testing.T) {
		// Sparse in hot window stays capped at 7d.
		w := adaptHistoryWindow(7*24*time.Hour, 7*24*time.Hour, nmiWindowStats{pages: 1, txns: 20}, false, false)
		require.Equal(t, 7*24*time.Hour, w)

		// Dense (3 pages / 2500 txns) halves 7d -> 84h.
		w = adaptHistoryWindow(w, 7*24*time.Hour, nmiWindowStats{pages: 3, txns: 2500}, false, false)
		require.Equal(t, 84*time.Hour, w)

		// Still dense halves 84h -> 42h.
		w = adaptHistoryWindow(w, 84*time.Hour, nmiWindowStats{pages: 2, txns: 2000}, false, false)
		require.Equal(t, 42*time.Hour, w)

		// Moderate volume keeps window steady.
		w = adaptHistoryWindow(w, 42*time.Hour, nmiWindowStats{pages: 1, txns: 700}, false, false)
		require.Equal(t, 42*time.Hour, w)

		// Sparse recovers 42h -> 84h -> 7d, never exceeding 7d in hot window.
		w = adaptHistoryWindow(w, 42*time.Hour, nmiWindowStats{pages: 1, txns: 50}, false, false)
		require.Equal(t, 84*time.Hour, w)
		w = adaptHistoryWindow(w, 84*time.Hour, nmiWindowStats{pages: 1, txns: 50}, false, false)
		require.Equal(t, 7*24*time.Hour, w)
		w = adaptHistoryWindow(w, 7*24*time.Hour, nmiWindowStats{pages: 1, txns: 0}, false, false)
		require.Equal(t, 7*24*time.Hour, w)
	})

	t.Run("cold_window_grows_up_to_30d_and_shrinks_to_floor", func(t *testing.T) {
		w := nmiHistoryWindow
		w = adaptHistoryWindow(w, w, nmiWindowStats{pages: 1, txns: 10}, true, false)
		require.Equal(t, 14*24*time.Hour, w)
		w = adaptHistoryWindow(w, w, nmiWindowStats{pages: 1, txns: 0}, true, false)
		require.Equal(t, 28*24*time.Hour, w)
		w = adaptHistoryWindow(w, w, nmiWindowStats{pages: 1, txns: 0}, true, false)
		require.Equal(t, 30*24*time.Hour, w)

		// Clamped/split windows must not grow immediately even if sparse.
		wSplit := adaptHistoryWindow(7*24*time.Hour, 7*24*time.Hour, nmiWindowStats{pages: 1, txns: 0}, true, true)
		require.Equal(t, 7*24*time.Hour, wSplit)
		wClamped := adaptHistoryWindow(14*24*time.Hour, 4*24*time.Hour, nmiWindowStats{pages: 1, txns: 0}, true, false)
		require.Equal(t, 14*24*time.Hour, wClamped)

		// Dense 30d window shrinks 30d -> 15d, and never drops below nmiHistoryMinWindow (6h).
		w = adaptHistoryWindow(w, 30*24*time.Hour, nmiWindowStats{pages: 4, txns: 3500}, true, false)
		require.Equal(t, 15*24*time.Hour, w)
		w = adaptHistoryWindow(8*time.Hour, 8*time.Hour, nmiWindowStats{pages: 3, txns: 2400}, true, false)
		require.Equal(t, nmiHistoryMinWindow, w)
	})
}

func TestShouldSplitHistoryWindow(t *testing.T) {
	ctx := t.Context()

	require.True(t, shouldSplitHistoryWindow(ctx, fmt.Errorf("parse: %w", &xml.SyntaxError{Msg: "unexpected EOF", Line: 42})))
	require.True(t, shouldSplitHistoryWindow(ctx, fmt.Errorf("read: %w", nmiint.ErrResponseTooLarge)))
	require.True(t, shouldSplitHistoryWindow(ctx, fmt.Errorf("query: %w", context.DeadlineExceeded)))
	fetchTimeout := &nmiProviderFetchError{err: fmt.Errorf("nmi filtered report: %w", context.DeadlineExceeded)}
	require.True(t, isProviderFetchError(fetchTimeout))
	require.True(t, shouldSplitHistoryWindow(ctx, fetchTimeout))
	require.False(t, isProviderFetchError(errors.New("local db error")))

	// Never bisect on credentials refused, pacing backoff, transient 5xx, or caller cancel.
	require.False(t, shouldSplitHistoryWindow(ctx, fmt.Errorf("auth: %w", nmiint.ErrCredentialsRejected)))
	require.False(t, shouldSplitHistoryWindow(ctx, fmt.Errorf("env: %w", nmiint.ErrEnvironmentMismatch)))
	require.False(t, shouldSplitHistoryWindow(ctx, &nmiint.Backoff{Until: time.Now().Add(time.Minute), Cause: "429"}))
	require.False(t, shouldSplitHistoryWindow(ctx, fmt.Errorf("503: %w", retry.ErrUnavailable)))
	require.False(t, shouldSplitHistoryWindow(ctx, errors.New("other error")))

	canceledCtx, cancel := context.WithCancel(ctx)
	cancel()
	require.False(t, shouldSplitHistoryWindow(canceledCtx, context.DeadlineExceeded))
	require.False(t, shouldSplitHistoryWindow(canceledCtx, &xml.SyntaxError{Msg: "bad"}))
}

func TestMatchVaultCardAndContradictionGuards(t *testing.T) {
	strPtr := func(s string) *string { return &s }
	i16Ptr := func(v int16) *int16 { return &v }
	intPtr := func(v int) *int { return &v }

	cards := []vaultCard{
		{BillingID: "b1", Priority: intPtr(1), Card: models.Card{Brand: "visa", Last4: "1111", ExpMonth: 10, ExpYear: 2029}, Complete: true},
		{BillingID: "b2", Priority: intPtr(2), Card: models.Card{Brand: "mastercard", Last4: "2222", ExpMonth: 12, ExpYear: 2030}, Complete: true},
	}

	// Empty rail_method_ref + non-empty last4 on multi-card vault picks unique matching card b2.
	matched := matchVaultCardForHydration(gen.BillingPaymentMethod{CardLast4: strPtr("2222")}, cards)
	require.NotNil(t, matched)
	require.Equal(t, "b2", matched.BillingID)

	// Empty rail_method_ref + contradicting last4 on multi-card vault returns nil (never stitches b1).
	require.Nil(t, matchVaultCardForHydration(gen.BillingPaymentMethod{CardLast4: strPtr("9999")}, cards))

	// Contradiction check catches differing last4 or differing exp month/year.
	require.True(t, cardMetadataContradicts(gen.BillingPaymentMethod{CardLast4: strPtr("1111")}, models.Card{Last4: "9999", ExpMonth: 12, ExpYear: 2030}))
	require.True(t, cardMetadataContradicts(gen.BillingPaymentMethod{CardLast4: strPtr("1111"), CardExpMonth: i16Ptr(5)}, models.Card{Last4: "1111", ExpMonth: 12, ExpYear: 2030}))
	require.True(t, cardMetadataContradicts(gen.BillingPaymentMethod{CardLast4: strPtr("1111"), CardExpYear: i16Ptr(2028)}, models.Card{Last4: "1111", ExpMonth: 12, ExpYear: 2030}))
	require.False(t, cardMetadataContradicts(gen.BillingPaymentMethod{CardLast4: strPtr("1111")}, models.Card{Last4: "1111", ExpMonth: 12, ExpYear: 2030}))
}
