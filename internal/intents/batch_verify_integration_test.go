//go:build integration

package intents

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"slices"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jonboulle/clockwork"
	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/internal/db/gen"
)

type batchVerifyStubHandler struct {
	intentType string
	verified   []uuid.UUID
}

func (h *batchVerifyStubHandler) Type() string { return h.intentType }
func (h *batchVerifyStubHandler) CheckRelevance(context.Context, gen.BillingAction) (Relevance, error) {
	return Relevance{Applicable: true}, nil
}
func (h *batchVerifyStubHandler) Execute(context.Context, gen.BillingAction) Outcome {
	return Ambiguous("execute not expected")
}
func (h *batchVerifyStubHandler) Verify(_ context.Context, in gen.BillingAction) Outcome {
	h.verified = append(h.verified, in.ID)
	return Succeeded(map[string]any{"verified_by": "batch_stub"})
}
func (h *batchVerifyStubHandler) Backoff(int32) time.Duration { return time.Minute }

func (f *claimFencePG) seedUnknownAction(t *testing.T, rail string, pspID uuid.UUID, intentType string, nextAttemptAt time.Time, blockedBy *uuid.UUID, leaseExpiresAt *time.Time) uuid.UUID {
	t.Helper()
	id := uuid.New()
	_, err := f.pool.Exec(t.Context(), fmt.Sprintf(`
		INSERT INTO %s (id, merchant_id, rail, intent_type, psp_id, payload, idempotency_key, status, next_attempt_at, blocked_by, lease_expires_at, origin)
		VALUES ($1, $2, $3, $4, $5, '{}'::jsonb, $6, 'unknown_needs_verify', $7, $8, $9, 'system')
	`, pgx.Identifier{f.schema, "actions"}.Sanitize()),
		id, f.mid, rail, intentType, pspID, intentType+":"+id.String(), nextAttemptAt, blockedBy, leaseExpiresAt,
	)
	require.NoError(t, err)
	return id
}

func TestClaimDueUnknownForPSPAndOperationQueries(t *testing.T) {
	f := newClaimFencePG(t)
	now := time.Now().UTC().Truncate(time.Second)

	due1 := f.seedUnknownAction(t, "nmi", f.pspNMI, "card_sale", now.Add(-2*time.Minute), nil, nil)
	due2 := f.seedUnknownAction(t, "nmi", f.pspNMI, TypeRefund, now.Add(-time.Minute), nil, nil)
	due3 := f.seedUnknownAction(t, "nmi", f.pspNMI, "card_sale", now.Add(-30*time.Second), nil, nil)
	futureTrigger := f.seedUnknownAction(t, "nmi", f.pspNMI, "card_sale", now.Add(10*time.Minute), nil, nil)
	futureSibling := f.seedUnknownAction(t, "nmi", f.pspNMI, "card_sale", now.Add(10*time.Minute), nil, nil)
	methodDel := f.seedUnknownAction(t, "nmi", f.pspNMI, TypeMethodDelete, now.Add(-3*time.Minute), nil, nil)
	otherPSP := f.seedUnknownAction(t, "stripe", f.pspStr, "card_sale", now.Add(-2*time.Minute), nil, nil)
	activeLease := now.Add(5 * time.Minute)
	leased := f.seedUnknownAction(t, "nmi", f.pspNMI, "card_sale", now.Add(-2*time.Minute), nil, &activeLease)

	// ClaimDueUnknownForPSP must not claim a backed-off trigger whose
	// next_attempt_at is past due_before; it claims due siblings instead and
	// excludes method_delete, future siblings, active leases, and other PSPs.
	claimed, err := f.store.ClaimDueUnknownForPSP(f.ctx, f.pspNMI, futureTrigger, now.Add(unknownBatchCoalesceWindow), DefaultLease, 1)
	require.NoError(t, err)
	claimedIDs := make([]uuid.UUID, 0, len(claimed))
	for _, row := range claimed {
		claimedIDs = append(claimedIDs, row.ID)
	}
	require.Equal(t, []uuid.UUID{due1}, claimedIDs, "backed-off trigger must not be claimed; oldest due sibling is claimed instead")
	require.False(t, slices.Contains(claimedIDs, futureTrigger), "backed-off triggerID must respect next_attempt_at")
	require.False(t, slices.Contains(claimedIDs, methodDel), "method_delete must not be claimed by PSP batch verify")
	require.False(t, slices.Contains(claimedIDs, futureSibling))
	require.False(t, slices.Contains(claimedIDs, otherPSP))
	require.False(t, slices.Contains(claimedIDs, leased))

	// A due triggerID is still prioritized ahead of older due siblings when
	// row_limit truncates the batch.
	claimed2, err := f.store.ClaimDueUnknownForPSP(f.ctx, f.pspNMI, due3, now.Add(unknownBatchCoalesceWindow), DefaultLease, 1)
	require.NoError(t, err)
	require.Len(t, claimed2, 1)
	require.Equal(t, due3, claimed2[0].ID, "due triggerID must be prioritized ahead of older due siblings")

	// Next batch pass claims remaining due sibling (due2) and still excludes
	// future actions and method_delete.
	claimed3, err := f.store.ClaimDueUnknownForPSP(f.ctx, f.pspNMI, due2, now.Add(unknownBatchCoalesceWindow), DefaultLease, DefaultUnknownBatchLimit)
	require.NoError(t, err)
	require.Len(t, claimed3, 1)
	require.Equal(t, due2, claimed3[0].ID)

	// ListOverdueProviderOperations and ListLiveProviderOperations must return
	// live operations including method_delete (never 0 rows from <> ALL(NULL)).
	overdue, err := f.db.GenDirectory().ListOverdueProviderOperations(f.ctx, gen.ListOverdueProviderOperationsParams{
		Before:   now,
		RowLimit: 50,
	})
	require.NoError(t, err)
	overdueIDs := make([]uuid.UUID, 0, len(overdue))
	for _, row := range overdue {
		overdueIDs = append(overdueIDs, row.ID)
	}
	require.True(t, slices.Contains(overdueIDs, methodDel), "overdue method_delete must be listed by ListOverdueProviderOperations")
	require.True(t, slices.Contains(overdueIDs, otherPSP), "overdue card_sale must be listed by ListOverdueProviderOperations")

	live, err := f.db.Gen(f.ctx).ListLiveProviderOperations(f.ctx, gen.ListLiveProviderOperationsParams{
		MerchantID: f.mid,
		RowLimit:   50,
	})
	require.NoError(t, err)
	liveIDs := make([]uuid.UUID, 0, len(live))
	for _, row := range live {
		liveIDs = append(liveIDs, row.ID)
	}
	require.True(t, slices.Contains(liveIDs, methodDel), "live method_delete must be listed by ListLiveProviderOperations")
	require.True(t, slices.Contains(liveIDs, due1))
	require.True(t, slices.Contains(liveIDs, otherPSP))
}

func TestVerifyUnknownBatchForPSPClaimsAndResolvesBatch(t *testing.T) {
	f := newClaimFencePG(t)
	now := time.Now().UTC().Truncate(time.Second)

	triggerID := f.seedUnknownAction(t, "nmi", f.pspNMI, TypeProviderCancel, now.Add(-time.Minute), nil, nil)
	siblingID := f.seedUnknownAction(t, "nmi", f.pspNMI, TypeProviderCancel, now.Add(-30*time.Second), nil, nil)
	methodDelID := f.seedUnknownAction(t, "nmi", f.pspNMI, TypeMethodDelete, now.Add(-2*time.Minute), nil, nil)

	reg := NewRegistry()
	stub := &batchVerifyStubHandler{intentType: TypeProviderCancel}
	reg.Register(stub)

	runner := &Runner{
		Store:    f.store,
		Registry: reg,
		Log:      slog.New(slog.NewTextHandler(io.Discard, nil)),
		Clock:    clockwork.NewFakeClockAt(now),
	}

	got, err := runner.VerifyUnknownBatchForPSP(f.ctx, f.pspNMI, triggerID)
	require.NoError(t, err)
	require.Equal(t, triggerID, got.ID)
	require.Equal(t, StatusSucceeded, got.Status)

	sibling, err := f.store.Get(f.ctx, siblingID)
	require.NoError(t, err)
	require.Equal(t, StatusSucceeded, sibling.Status)

	require.Len(t, stub.verified, 2)
	require.True(t, slices.Contains(stub.verified, triggerID))
	require.True(t, slices.Contains(stub.verified, siblingID))

	methodDel, err := f.store.Get(f.ctx, methodDelID)
	require.NoError(t, err)
	require.Equal(t, StatusUnknownNeedsVerify, methodDel.Status, "method_delete must remain untouched by sibling PSP batch verify")
}

func TestListOverdueProviderOperationsUsesDatabaseClockForLeases(t *testing.T) {
	f := newClaimFencePG(t)
	now := time.Now().UTC().Truncate(time.Second)
	tbl := pgx.Identifier{f.schema, "actions"}.Sanitize()

	// Live DB lease (now() + 2m) on an action whose business next_attempt_at is
	// already overdue: a replica whose clock is +2h ahead must still see the
	// DB lease as live and omit the action.
	liveLeased := f.seedUnknownAction(t, "nmi", f.pspNMI, "card_sale", now.Add(-2*time.Hour), nil, nil)
	_, err := f.pool.Exec(t.Context(),
		"UPDATE "+tbl+" SET status = 'in_flight', lease_expires_at = now() + interval '2 minutes' WHERE merchant_id = $1 AND id = $2",
		f.mid, liveLeased)
	require.NoError(t, err)

	// Recently lapsed DB lease (now() - 5m): inside the 1h grace window on the DB clock.
	recentLapsed := f.seedUnknownAction(t, "nmi", f.pspNMI, "card_sale", now.Add(-2*time.Hour), nil, nil)
	_, err = f.pool.Exec(t.Context(),
		"UPDATE "+tbl+" SET status = 'in_flight', lease_expires_at = now() - interval '5 minutes' WHERE merchant_id = $1 AND id = $2",
		f.mid, recentLapsed)
	require.NoError(t, err)

	// Long-lapsed DB lease (now() - 2h): past the 1h grace window on the DB clock.
	staleLapsed := f.seedUnknownAction(t, "nmi", f.pspNMI, "card_sale", now.Add(-2*time.Hour), nil, nil)
	_, err = f.pool.Exec(t.Context(),
		"UPDATE "+tbl+" SET status = 'in_flight', lease_expires_at = now() - interval '2 hours' WHERE merchant_id = $1 AND id = $2",
		f.mid, staleLapsed)
	require.NoError(t, err)

	overdue, err := f.db.GenDirectory().ListOverdueProviderOperations(f.ctx, gen.ListOverdueProviderOperationsParams{
		Before:            now.Add(2 * time.Hour),
		LeaseGraceSeconds: time.Hour.Seconds(),
		RowLimit:          50,
	})
	require.NoError(t, err)
	overdueIDs := make([]uuid.UUID, 0, len(overdue))
	for _, row := range overdue {
		overdueIDs = append(overdueIDs, row.ID)
	}
	require.NotContains(t, overdueIDs, liveLeased, "live DB lease must not be listed as overdue when replica clock is ahead")
	require.NotContains(t, overdueIDs, recentLapsed, "lease lapsed within DB grace window must not be listed yet")
	require.Contains(t, overdueIDs, staleLapsed, "lease lapsed past DB grace window must be listed")
}
