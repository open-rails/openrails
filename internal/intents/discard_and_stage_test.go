package intents

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/rivertype"
	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/incidents"
	"github.com/open-rails/openrails/internal/merchant"
)

func TestDiscardableSemantics(t *testing.T) {
	sent := int32(1)
	pending := gen.BillingAction{
		ID:         uuid.New(),
		IntentType: TypeProviderCancel,
		Rail:       "nmi",
		Status:     StatusPending,
	}
	require.True(t, Discardable(pending))
	require.True(t, OperationTerminal(StatusDiscarded))

	retryable := pending
	retryable.Status = StatusFailedRetryable
	require.True(t, Discardable(retryable))

	// Any admitted/submitted attempt refuses discard.
	withSent := pending
	withSent.SentAttempt = &sent
	require.False(t, Discardable(withSent))

	retryableWithSent := retryable
	retryableWithSent.SentAttempt = &sent
	require.False(t, Discardable(retryableWithSent))

	// In-flight, unknown, or already terminal actions are never discardable.
	for _, st := range []string{StatusInFlight, StatusUnknownNeedsVerify, StatusSucceeded, StatusFailedTerminal, StatusSuperseded, StatusDiscarded, StatusExpired} {
		row := pending
		row.Status = st
		require.False(t, Discardable(row), "status %s must not be discardable", st)
	}

	// Actions past a write-ahead submission fence are never discardable.
	for _, key := range []string{"submitted_at", "sale_submitted", "initial_submitted", "refund_sent_at"} {
		row := pending
		row.ResultEvidence, _ = json.Marshal(map[string]any{key: "2026-12-05T00:00:00Z"})
		require.False(t, Discardable(row), "fence %s must refuse discard", key)
	}

	// Interactive checkout direct charge types are refused; unsubmitted staged
	// charges (subscription_collection, invoice_collection, manual_rebill) ARE
	// discardable while held (no active payment_collections lock).
	for _, typ := range []string{"card_sale", "initial_membership"} {
		row := pending
		row.IntentType = typ
		require.False(t, Discardable(row), "interactive charge type %s must not be discardable", typ)
	}
	invID := uuid.New()
	for _, typ := range []string{"subscription_collection", TypeInvoiceCollection, "manual_rebill"} {
		row := pending
		row.IntentType = typ
		row.InvoiceID = &invID
		require.True(t, Discardable(row), "unsubmitted staged charge %s must be discardable", typ)
	}

	// Signed solana_pull (result_evidence.transaction_id) is neither cancelable nor discardable.
	signedPull := gen.BillingAction{
		ID:         uuid.New(),
		IntentType: "solana_pull",
		Rail:       "solana",
		Status:     StatusPending,
	}
	require.True(t, Cancelable(signedPull))
	require.True(t, Discardable(signedPull))
	signedPull.ResultEvidence, _ = json.Marshal(map[string]any{"transaction_id": "5sigSignedSolanaPull"})
	require.False(t, Cancelable(signedPull), "signed solana_pull must not be cancelable")
	require.False(t, Discardable(signedPull), "signed solana_pull must not be discardable")
}

type fakeActionRowStore struct {
	mu          sync.Mutex
	merchantID  uuid.UUID
	actions     map[uuid.UUID]gen.BillingAction
	byKey       map[string]uuid.UUID
	openHolds   []gen.BillingIncident
	riverJobs   []river.InsertManyParams
	closedColls []uuid.UUID
	releasedRef bool
}

type fakeActionTx struct {
	pgx.Tx
	st *fakeActionRowStore
}

func (t *fakeActionTx) Begin(context.Context) (pgx.Tx, error) { return t, nil }
func (t *fakeActionTx) Commit(context.Context) error          { return nil }
func (t *fakeActionTx) Rollback(context.Context) error        { return nil }

type fakeRiverProducer struct {
	st *fakeActionRowStore
}

func (p *fakeRiverProducer) InsertTx(_ context.Context, _ pgx.Tx, args river.JobArgs, opts *river.InsertOpts) (*rivertype.JobInsertResult, error) {
	p.st.mu.Lock()
	defer p.st.mu.Unlock()
	p.st.riverJobs = append(p.st.riverJobs, river.InsertManyParams{Args: args, InsertOpts: opts})
	return &rivertype.JobInsertResult{}, nil
}

func (p *fakeRiverProducer) InsertManyTx(_ context.Context, _ pgx.Tx, params []river.InsertManyParams) ([]*rivertype.JobInsertResult, error) {
	p.st.mu.Lock()
	defer p.st.mu.Unlock()
	p.st.riverJobs = append(p.st.riverJobs, params...)
	return make([]*rivertype.JobInsertResult, len(params)), nil
}

func (*fakeRiverProducer) JobListTx(context.Context, pgx.Tx, *river.JobListParams) (*river.JobListResult, error) {
	return &river.JobListResult{}, nil
}

func (*fakeRiverProducer) JobRetryTx(context.Context, pgx.Tx, int64) (*rivertype.JobRow, error) {
	return &rivertype.JobRow{}, nil
}

func (*fakeRiverProducer) JobDeleteTx(context.Context, pgx.Tx, int64) (*rivertype.JobRow, error) {
	return &rivertype.JobRow{}, nil
}

func actionScanValues(a gen.BillingAction) []any {
	return []any{
		a.ID, a.MerchantID, a.Rail, a.IntentType, a.SubscriptionID, a.PaymentID, a.PriceID,
		a.PaymentMethodID, a.CustomerID, a.InvoiceID, a.Amount, a.Currency,
		a.Payload, a.IdempotencyKey, a.Status, a.Attempts, a.NextAttemptAt, a.LeaseExpiresAt,
		a.Origin, a.OriginReason, a.Actor, a.LastFailureReason, a.ExpiresAt, a.ResultEvidence,
		a.CreatedAt, a.ExecutedAt, a.UpdatedAt, a.PspID, a.CardVaultID, a.Subject, a.Credential,
		a.DestructiveActionID, a.SentAttempt, a.ApprovedAt, a.ApprovedBy, a.ApprovalReason,
		a.CanceledAt, a.CanceledBy, a.CancelReason, a.AdmittedAt, a.BlockedBy,
		a.ClaimToken, a.Irreversible, a.Category,
	}
}

func incidentScanValues(f gen.BillingIncident) []any {
	return []any{
		f.ID, f.MerchantID, f.Type, f.Rail, f.PspID, f.Subject, f.Severity, f.State,
		f.NeedsPerson, f.Episode, f.Action, f.Evidence, f.ItemsDropped, f.OpenedAt,
		f.LastSeenAt, f.ResolvedAt, f.ResolvedBy, f.Reason, f.ExpiresAt,
		f.AcknowledgedAt, f.AcknowledgedBy, f.SnoozedUntil, f.SnoozedBy,
		f.LastSeenRun, f.ImportID, f.CreatedAt, f.UpdatedAt,
	}
}

type sliceRows struct {
	pgx.Rows
	rows [][]any
	idx  int
}

func (r *sliceRows) Close()                        {}
func (r *sliceRows) Err() error                    { return nil }
func (r *sliceRows) CommandTag() pgconn.CommandTag { return pgconn.CommandTag{} }
func (r *sliceRows) Next() bool {
	if r.idx >= len(r.rows) {
		return false
	}
	r.idx++
	return true
}
func (r *sliceRows) Scan(dest ...any) error {
	row := r.rows[r.idx-1]
	for i := range dest {
		if err := assignValue(dest[i], row[i]); err != nil {
			return err
		}
	}
	return nil
}

type singleRow struct {
	vals []any
	err  error
}

func (r *singleRow) Scan(dest ...any) error {
	if r.err != nil {
		return r.err
	}
	for i := range dest {
		if err := assignValue(dest[i], r.vals[i]); err != nil {
			return err
		}
	}
	return nil
}

func assignValue(dst, src any) error {
	switch d := dst.(type) {
	case *uuid.UUID:
		*d = src.(uuid.UUID)
	case **uuid.UUID:
		if src == nil {
			*d = nil
		} else {
			*d = src.(*uuid.UUID)
		}
	case *string:
		*d = src.(string)
	case **string:
		if src == nil {
			*d = nil
		} else {
			*d = src.(*string)
		}
	case *int32:
		*d = src.(int32)
	case **int32:
		if src == nil {
			*d = nil
		} else {
			*d = src.(*int32)
		}
	case *int64:
		*d = src.(int64)
	case **int64:
		if src == nil {
			*d = nil
		} else {
			*d = src.(*int64)
		}
	case *bool:
		*d = src.(bool)
	case *time.Time:
		*d = src.(time.Time)
	case **time.Time:
		if src == nil {
			*d = nil
		} else {
			*d = src.(*time.Time)
		}
	case *[]byte:
		if src == nil {
			*d = nil
		} else {
			*d = src.([]byte)
		}
	default:
		return errors.New("unsupported scan dest")
	}
	return nil
}

func (t *fakeActionTx) Exec(_ context.Context, sql string, args ...any) (pgconn.CommandTag, error) {
	t.st.mu.Lock()
	defer t.st.mu.Unlock()
	switch {
	case strings.Contains(sql, "-- name: CloseActionCollection"):
		actionID := args[4].(uuid.UUID)
		t.st.closedColls = append(t.st.closedColls, actionID)
		return pgconn.NewCommandTag("UPDATE 0"), nil
	case strings.Contains(sql, "-- name: ReleaseCanceledRefundReservations"):
		t.st.releasedRef = true
		return pgconn.NewCommandTag("UPDATE 0"), nil
	default:
		return pgconn.NewCommandTag("UPDATE 0"), nil
	}
}

func (t *fakeActionTx) Query(_ context.Context, sql string, args ...any) (pgx.Rows, error) {
	t.st.mu.Lock()
	defer t.st.mu.Unlock()
	switch {
	case strings.Contains(sql, "-- name: ListOpenHolds"):
		var out [][]any
		for _, h := range t.st.openHolds {
			if h.State == incidents.StateOpen {
				out = append(out, incidentScanValues(h))
			}
		}
		return &sliceRows{rows: out}, nil
	case strings.Contains(sql, "-- name: ListActionsForCancel"):
		ids, _ := args[1].([]uuid.UUID)
		var out [][]any
		for _, id := range ids {
			if row, ok := t.st.actions[id]; ok {
				if row.Status == StatusPending || row.Status == StatusInFlight || row.Status == StatusFailedRetryable || row.Status == StatusUnknownNeedsVerify {
					out = append(out, actionScanValues(row))
				}
			}
		}
		return &sliceRows{rows: out}, nil
	case strings.Contains(sql, "-- name: DiscardActions"):
		reason := args[0].(string)
		canceledBy := args[1].(string)
		cancelReason := args[2].(string)
		ids := args[4].([]uuid.UUID)
		now := time.Now().UTC()
		var out [][]any
		for _, id := range ids {
			row, ok := t.st.actions[id]
			if !ok {
				continue
			}
			// Mirror DiscardActions SQL predicate: sent_attempt IS NULL AND status IN ('pending', 'failed_retryable')
			if row.SentAttempt != nil || (row.Status != StatusPending && row.Status != StatusFailedRetryable) {
				continue
			}
			row.Status = StatusDiscarded
			row.LastFailureReason = &reason
			row.CanceledAt = &now
			row.CanceledBy = &canceledBy
			row.CancelReason = &cancelReason
			row.BlockedBy = nil
			row.LeaseExpiresAt = nil
			row.UpdatedAt = now
			t.st.actions[id] = row
			out = append(out, actionScanValues(row))
		}
		return &sliceRows{rows: out}, nil
	default:
		return &sliceRows{}, nil
	}
}

func (t *fakeActionTx) QueryRow(_ context.Context, sql string, args ...any) pgx.Row {
	t.st.mu.Lock()
	defer t.st.mu.Unlock()
	switch {
	case strings.Contains(sql, "set_config("):
		return &singleRow{vals: []any{""}}
	case strings.Contains(sql, "-- name: LockOpenHold"):
		id := args[0].(uuid.UUID)
		for _, h := range t.st.openHolds {
			if h.ID == id && h.State == incidents.StateOpen {
				return &singleRow{vals: []any{h.ID}}
			}
		}
		return &singleRow{err: pgx.ErrNoRows}
	case strings.Contains(sql, "-- name: EnqueueAction"):
		key := args[13].(string)
		if existingID, ok := t.st.byKey[key]; ok {
			row := t.st.actions[existingID]
			// Mirror EnqueueAction ON CONFLICT: NEVER revive 'discarded', only revive superseded/expired or refresh pending+attempts=0.
			if row.Status == StatusSuperseded || row.Status == StatusExpired {
				row.Status = StatusPending
				row.Attempts = 0
				row.SentAttempt = nil
				row.LastFailureReason = args[18].(*string)
				row.BlockedBy = args[25].(*uuid.UUID)
				row.UpdatedAt = time.Now().UTC()
				t.st.actions[existingID] = row
			}
			return &singleRow{vals: actionScanValues(row)}
		}
		id := uuid.New()
		if passed, ok := args[0].(*uuid.UUID); ok && passed != nil {
			id = *passed
		}
		now := time.Now().UTC()
		row := gen.BillingAction{
			ID:                id,
			MerchantID:        args[1].(uuid.UUID),
			Rail:              args[2].(string),
			IntentType:        args[3].(string),
			SubscriptionID:    args[4].(*uuid.UUID),
			Payload:           args[12].([]byte),
			IdempotencyKey:    key,
			Status:            StatusPending,
			NextAttemptAt:     args[14].(time.Time),
			Origin:            args[15].(string),
			OriginReason:      args[16].(*string),
			Actor:             args[17].(*string),
			LastFailureReason: args[18].(*string),
			ExpiresAt:         args[21].(*time.Time),
			PspID:             args[22].(*uuid.UUID),
			CardVaultID:       args[23].(*uuid.UUID),
			BlockedBy:         args[25].(*uuid.UUID),
			CreatedAt:         now,
			UpdatedAt:         now,
			Category:          "provider_write",
		}
		t.st.actions[id] = row
		t.st.byKey[key] = id
		return &singleRow{vals: actionScanValues(row)}
	default:
		return &singleRow{err: pgx.ErrNoRows}
	}
}

func newFakeActionStore(t *testing.T, mid uuid.UUID) (*Store, *fakeActionRowStore) {
	t.Helper()
	st := &fakeActionRowStore{
		merchantID: mid,
		actions:    map[uuid.UUID]gen.BillingAction{},
		byKey:      map[string]uuid.UUID{},
	}
	tx := &fakeActionTx{st: st}
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	base := db.NewWithPgxTx(logger, tx)
	base.SetRiverJobInserter(&fakeRiverProducer{st: st})
	d := base.NewWithPgxTx(tx)
	return NewStore(d), st
}

func TestStoreDiscardAndNoReviveOnReenqueue(t *testing.T) {
	mid := uuid.New()
	psp := uuid.New()
	ctx := merchant.WithID(context.Background(), billing.MerchantID(mid))
	store, st := newFakeActionStore(t, mid)

	// 1. Enqueue an unsubmitted action (held at stage time).
	holdID := uuid.New()
	st.openHolds = []gen.BillingIncident{{
		ID: holdID, MerchantID: &mid, Type: incidents.HoldControls, Subject: incidents.ControlReadonly, State: incidents.StateOpen,
	}}
	row, err := store.Enqueue(ctx, EnqueueParams{
		MerchantID:     mid,
		Provider:       "nmi",
		IntentType:     TypeProviderCancel,
		PspID:          psp,
		IdempotencyKey: "discard-test-1",
		NextAttemptAt:  time.Now().UTC(),
		Origin:         OriginSystem,
		OriginReason:   "staged cancel",
	})
	require.NoError(t, err)
	require.Equal(t, StatusPending, row.Status)
	require.NotNil(t, row.BlockedBy)
	require.Equal(t, holdID, *row.BlockedBy)
	require.NotNil(t, row.LastFailureReason, "stage-time blocked action must record hold reason")
	require.Contains(t, *row.LastFailureReason, "held by incident")
	require.Empty(t, st.riverJobs, "stage-time blocked action must not churn River")

	// 2. Discard succeeds: sets status='discarded', clears blocked_by, records who/why.
	res, err := store.Discard(ctx, DiscardRequest{
		Filter: CancelFilter{IDs: []uuid.UUID{row.ID}},
		By:     "alice",
		Reason: "no longer wanted",
	})
	require.NoError(t, err)
	require.Len(t, res.Discarded, 1)
	require.Empty(t, res.Skipped)
	got := res.Discarded[0].Action
	require.Equal(t, StatusDiscarded, got.Status)
	require.Nil(t, got.BlockedBy)
	require.NotNil(t, got.CanceledAt)
	require.Equal(t, "staff:alice", *got.CanceledBy)
	require.Equal(t, "no longer wanted", *got.CancelReason)
	require.Equal(t, []uuid.UUID{row.ID}, st.closedColls)

	// 3. Re-enqueuing the same idempotency_key must NEVER revive 'discarded' and must queue no River job.
	st.openHolds = nil
	again, err := store.Enqueue(ctx, EnqueueParams{
		MerchantID:     mid,
		Provider:       "nmi",
		IntentType:     TypeProviderCancel,
		PspID:          psp,
		IdempotencyKey: "discard-test-1",
		NextAttemptAt:  time.Now().UTC(),
		Origin:         OriginSystem,
		OriginReason:   "retry stage",
	})
	require.NoError(t, err)
	require.Equal(t, row.ID, again.ID)
	require.Equal(t, StatusDiscarded, again.Status, "discarded action must never be revived on conflict")
	require.Empty(t, st.riverJobs, "re-enqueuing a discarded action must not enqueue a River job")

	// 4. Discard refuses an action with sent_attempt != nil.
	sentRow, err := store.Enqueue(ctx, EnqueueParams{
		MerchantID:     mid,
		Provider:       "nmi",
		IntentType:     TypeProviderCancel,
		PspID:          psp,
		IdempotencyKey: "discard-test-sent",
		NextAttemptAt:  time.Now().UTC(),
		Origin:         OriginSystem,
	})
	require.NoError(t, err)
	require.Len(t, st.riverJobs, 1, "unblocked action queues an immediate River wakeup")
	sentAttempt := int32(1)
	saved := st.actions[sentRow.ID]
	saved.SentAttempt = &sentAttempt
	st.actions[sentRow.ID] = saved

	refused, err := store.Discard(ctx, DiscardRequest{
		Filter: CancelFilter{IDs: []uuid.UUID{sentRow.ID}},
		By:     "alice",
		Reason: "too late",
	})
	require.NoError(t, err)
	require.Empty(t, refused.Discarded)
	require.Len(t, refused.Skipped, 1)
	require.Equal(t, StatusPending, st.actions[sentRow.ID].Status)
}

func TestStageTimeBlockedByControlMatchingAndLocalRail(t *testing.T) {
	mid := uuid.New()
	psp := uuid.New()
	ctx := merchant.WithID(context.Background(), billing.MerchantID(mid))
	store, st := newFakeActionStore(t, mid)

	limitedID := uuid.New()
	disarmedID := uuid.New()
	st.openHolds = []gen.BillingIncident{
		{ID: limitedID, MerchantID: &mid, Type: incidents.HoldControls, Subject: incidents.ControlLimited, State: incidents.StateOpen},
		{ID: disarmedID, MerchantID: &mid, Type: incidents.HoldControls, Subject: incidents.ControlDisarmed, State: incidents.StateOpen},
	}

	// Local convergence action (rail=local) requires no PSP and is NOT blocked by
	// writes=limited or destructive_armed=false -> unblocked + immediate River job.
	localRow, err := store.Enqueue(ctx, EnqueueParams{
		MerchantID:     mid,
		Provider:       RailLocal,
		IntentType:     TypeSubscriptionEnd,
		IdempotencyKey: "local-end-1",
		NextAttemptAt:  time.Now().UTC(),
		Origin:         OriginSystem,
	})
	require.NoError(t, err)
	require.Nil(t, localRow.PspID, "rail=local requires no PSP")
	require.Nil(t, localRow.BlockedBy, "local subscription_end must not wait on limited or disarmed")
	require.Len(t, st.riverJobs, 1)

	// External system-origin PSP write matches limited hold -> blocked at stage time, zero new River jobs.
	sysRow, err := store.Enqueue(ctx, EnqueueParams{
		MerchantID:     mid,
		Provider:       "nmi",
		IntentType:     TypeProviderCancel,
		PspID:          psp,
		IdempotencyKey: "nmi-cancel-1",
		NextAttemptAt:  time.Now().UTC(),
		Origin:         OriginSystem,
	})
	require.NoError(t, err)
	require.NotNil(t, sysRow.BlockedBy)
	require.Equal(t, limitedID, *sysRow.BlockedBy)
	require.Len(t, st.riverJobs, 1)

	// User-origin non-destructive action does NOT match limited or disarmed -> unblocked + River job queued.
	userRow, err := store.Enqueue(ctx, EnqueueParams{
		MerchantID:     mid,
		Provider:       "stripe",
		IntentType:     TypeStripeResumeSubscription,
		PspID:          psp,
		IdempotencyKey: "user-resume-1",
		NextAttemptAt:  time.Now().UTC(),
		Origin:         OriginUser,
	})
	require.NoError(t, err)
	require.Nil(t, userRow.BlockedBy)
	require.Len(t, st.riverJobs, 2)

	// Bounded expiry external action held at stage time schedules ONLY an expiry wake at ExpiresAt (not immediate).
	exp := time.Now().UTC().Add(6 * time.Hour)
	expRow, err := store.Enqueue(ctx, EnqueueParams{
		MerchantID:     mid,
		Provider:       "nmi",
		IntentType:     TypeProviderCancel,
		PspID:          psp,
		IdempotencyKey: "nmi-cancel-exp-1",
		NextAttemptAt:  time.Now().UTC(),
		ExpiresAt:      &exp,
		Origin:         OriginSystem,
	})
	require.NoError(t, err)
	require.NotNil(t, expRow.BlockedBy)
	require.Len(t, st.riverJobs, 3)
	require.True(t, st.riverJobs[2].InsertOpts.ScheduledAt.Equal(exp))

	// Local convergence actions remain unblocked even when ControlReadonly is open.
	readonlyID := uuid.New()
	st.openHolds = append(st.openHolds, gen.BillingIncident{
		ID: readonlyID, MerchantID: &mid, Type: incidents.HoldControls, Subject: incidents.ControlReadonly, State: incidents.StateOpen,
	})
	for _, intentType := range []string{TypeSubscriptionEnd, TypePeriodEndCancel, TypeReconcileApply} {
		row, err := store.Enqueue(ctx, EnqueueParams{
			MerchantID:     mid,
			Provider:       RailLocal,
			IntentType:     intentType,
			IdempotencyKey: "local-readonly-" + intentType,
			NextAttemptAt:  time.Now().UTC(),
			Origin:         OriginSystem,
		})
		require.NoError(t, err)
		require.Nil(t, row.BlockedBy, "rail=local %s must not be blocked by readonly/limited/disarmed", intentType)
	}
}

func TestStageTimeDisarmedDoesNotParkCustomerCancelOrChargebackStop(t *testing.T) {
	mid := uuid.New()
	psp := uuid.New()
	subID := uuid.New()
	customerActor := uuid.New().String()
	ctx := merchant.WithID(context.Background(), billing.MerchantID(mid))
	store, st := newFakeActionStore(t, mid)

	disarmedID := uuid.New()
	st.openHolds = []gen.BillingIncident{
		{ID: disarmedID, MerchantID: &mid, Type: incidents.HoldControls, Subject: incidents.ControlDisarmed, State: incidents.StateOpen},
	}

	// 1. Customer self-service cancel (OriginUser + valid actor UUID + subscription + PSP)
	// must NOT be parked on ControlDisarmed.
	custCancel, err := store.Enqueue(ctx, EnqueueParams{
		MerchantID:     mid,
		Provider:       "nmi",
		IntentType:     TypeProviderCancel,
		SubscriptionID: &subID,
		PspID:          psp,
		Actor:          customerActor,
		IdempotencyKey: "cust-cancel-1",
		NextAttemptAt:  time.Now().UTC(),
		Origin:         OriginUser,
		OriginReason:   "customer requested cancellation",
	})
	require.NoError(t, err)
	require.Nil(t, custCancel.BlockedBy, "customer self-service cancel must not be parked on disarmed")
	require.Len(t, st.riverJobs, 1)

	// 2. NMI chargeback stop (OriginProvider + NMIDeletePayload.Chargeback)
	// must NOT be parked on ControlDisarmed.
	cbStop, err := store.Enqueue(ctx, EnqueueParams{
		MerchantID:     mid,
		Provider:       "nmi",
		IntentType:     TypeProviderCancel,
		SubscriptionID: &subID,
		PspID:          psp,
		Payload:        NMIDeletePayload{RailSubscriptionID: "sub_nmi_1", Chargeback: "cb_12345"},
		IdempotencyKey: "cb-stop-1",
		NextAttemptAt:  time.Now().UTC(),
		Origin:         OriginProvider,
		OriginReason:   "nmi chargeback",
	})
	require.NoError(t, err)
	require.Nil(t, cbStop.BlockedBy, "NMI chargeback stop must not be parked on disarmed")
	require.Len(t, st.riverJobs, 2)

	// 3. System-initiated provider_cancel IS parked on ControlDisarmed with a hold reason.
	sysCancel, err := store.Enqueue(ctx, EnqueueParams{
		MerchantID:     mid,
		Provider:       "nmi",
		IntentType:     TypeProviderCancel,
		SubscriptionID: &subID,
		PspID:          psp,
		IdempotencyKey: "sys-cancel-1",
		NextAttemptAt:  time.Now().UTC(),
		Origin:         OriginSystem,
		OriginReason:   "dunning expiry",
	})
	require.NoError(t, err)
	require.NotNil(t, sysCancel.BlockedBy, "system provider_cancel must be parked on disarmed")
	require.Equal(t, disarmedID, *sysCancel.BlockedBy)
	require.NotNil(t, sysCancel.LastFailureReason)
	require.Len(t, st.riverJobs, 2, "parked system cancel must not enqueue a River job")
}
