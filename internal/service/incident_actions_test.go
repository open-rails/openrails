package service

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/catalog"
	"github.com/open-rails/openrails/internal/api"
	"github.com/open-rails/openrails/internal/app"
	"github.com/open-rails/openrails/internal/billingauth"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/destructive"
	"github.com/open-rails/openrails/internal/incidents"
	"github.com/open-rails/openrails/internal/intents"
	"github.com/open-rails/openrails/internal/shared/apperr"
)

func TestActOnIncidentValidationGuards(t *testing.T) {
	s := &Service{Log: slog.New(slog.DiscardHandler)}
	mid := uuid.New()
	openRow := gen.BillingIncident{
		ID:         uuid.New(),
		MerchantID: &mid,
		Type:       incidents.DriftDuplicateBilling,
		State:      incidents.StateOpen,
	}

	t.Run("empty reason refused", func(t *testing.T) {
		_, err := s.ActOnIncident(t.Context(), openRow, mid, incidents.ActionRefundCharge, billing.IncidentActionParams{Reason: "   "})
		var apiErr *api.APIError
		require.ErrorAs(t, err, &apiErr)
		require.Equal(t, billing.CodeInvalidParam, apiErr.Code)
		require.NotNil(t, apiErr.Param)
		require.Equal(t, "reason", *apiErr.Param)
	})

	t.Run("reason over 1024 bytes refused", func(t *testing.T) {
		_, err := s.ActOnIncident(t.Context(), openRow, mid, incidents.ActionRefundCharge, billing.IncidentActionParams{Reason: strings.Repeat("x", 1025)})
		var apiErr *api.APIError
		require.ErrorAs(t, err, &apiErr)
		require.Equal(t, billing.CodeInvalidParam, apiErr.Code)
		require.NotNil(t, apiErr.Param)
		require.Equal(t, "reason", *apiErr.Param)
	})

	t.Run("unoffered action refused", func(t *testing.T) {
		_, err := s.ActOnIncident(t.Context(), openRow, mid, incidents.ActionReleaseHeld, billing.IncidentActionParams{Reason: "valid"})
		var apiErr *api.APIError
		require.ErrorAs(t, err, &apiErr)
		require.Equal(t, billing.CodeIncidentNotActionable, apiErr.Code)
	})

	t.Run("deployment incident without merchant refused", func(t *testing.T) {
		_, err := s.ActOnIncident(t.Context(), openRow, uuid.Nil, incidents.ActionRefundCharge, billing.IncidentActionParams{Reason: "valid"})
		var apiErr *api.APIError
		require.ErrorAs(t, err, &apiErr)
		require.Equal(t, billing.CodeIncidentNotActionable, apiErr.Code)
	})

	t.Run("non-open incident refused with conflict", func(t *testing.T) {
		closedRow := openRow
		closedRow.State = incidents.StateResolved
		_, err := s.ActOnIncident(t.Context(), closedRow, mid, incidents.ActionRefundCharge, billing.IncidentActionParams{Reason: "valid"})
		var apiErr *api.APIError
		require.ErrorAs(t, err, &apiErr)
		require.Equal(t, billing.CodeResourceConflict, apiErr.Code)
	})
}

func TestEndOfAndFailedWork(t *testing.T) {
	act := string(incidents.ActionRefundCharge)
	now := time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC)
	op1, op2 := uuid.New(), uuid.New()

	require.True(t, failedWork(intents.StatusFailedTerminal))
	require.True(t, failedWork(intents.StatusSuperseded))
	require.True(t, failedWork(intents.StatusExpired))
	require.False(t, failedWork(intents.StatusSucceeded))
	require.False(t, failedWork(intents.StatusPending))

	// Unacted, cleared, or no intents -> empty ApprovalEnd.
	require.Equal(t, ApprovalEnd{}, endOf(gen.BillingIncidentItem{Key: "k"}, nil))
	require.Equal(t, ApprovalEnd{}, endOf(gen.BillingIncidentItem{Key: "k", Action: &act, ClearedAt: &now, IntentIds: []uuid.UUID{op1}}, map[uuid.UUID]string{op1: intents.StatusFailedTerminal}))
	require.Equal(t, ApprovalEnd{}, endOf(gen.BillingIncidentItem{Key: "k", Action: &act}, nil))

	// Still pending -> not ended yet.
	require.Equal(t, ApprovalEnd{}, endOf(
		gen.BillingIncidentItem{Key: "k", Action: &act, IntentIds: []uuid.UUID{op1, op2}},
		map[uuid.UUID]string{op1: intents.StatusFailedTerminal, op2: intents.StatusPending},
	))

	// Partial failure (one succeeded, one failed) -> Failed non-empty, Retry false.
	partial := endOf(
		gen.BillingIncidentItem{Key: "k", Action: &act, IntentIds: []uuid.UUID{op1, op2}},
		map[uuid.UUID]string{op1: intents.StatusSucceeded, op2: intents.StatusFailedTerminal},
	)
	require.Equal(t, []uuid.UUID{op2}, partial.Failed)
	require.False(t, partial.Retry)

	// All failed -> Retry true.
	allFailed := endOf(
		gen.BillingIncidentItem{Key: "k", Action: &act, IntentIds: []uuid.UUID{op1, op2}},
		map[uuid.UUID]string{op1: intents.StatusFailedTerminal, op2: intents.StatusExpired},
	)
	require.Equal(t, []uuid.UUID{op1, op2}, allFailed.Failed)
	require.True(t, allFailed.Retry)

	// Missing (retained) intent counts as done, not failed.
	retained := endOf(
		gen.BillingIncidentItem{Key: "k", Action: &act, IntentIds: []uuid.UUID{op1}},
		map[uuid.UUID]string{},
	)
	require.Empty(t, retained.Failed)
	require.False(t, retained.Retry)
}

func TestRecordedInProgressApprovalNotReplayed(t *testing.T) {
	act := string(incidents.ActionCancelAndRefund)
	now := time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC)

	// An open item whose local step recorded action/acted_by without queuing
	// intents yet is still in progress and must not replay as completed.
	_, replayed, err := recorded(t.Context(), nil, uuid.New(), gen.BillingIncidentItem{Key: "k", Action: &act}, incidents.ActionCancelAndRefund)
	require.NoError(t, err)
	require.False(t, replayed)

	// Once cleared, the same approval replays as completed.
	done, replayed, err := recorded(t.Context(), nil, uuid.New(), gen.BillingIncidentItem{Key: "k", Action: &act, ClearedAt: &now}, incidents.ActionCancelAndRefund)
	require.NoError(t, err)
	require.True(t, replayed)
	require.Equal(t, billing.IncidentActionCompleted, done.Outcome)

	// A different action while the earlier approval is still in progress is
	// refused with resource_conflict.
	_, replayed, err = recorded(t.Context(), nil, uuid.New(), gen.BillingIncidentItem{Key: "k", Action: &act}, incidents.ActionCancelProviderSchedule)
	var apiErr *api.APIError
	require.ErrorAs(t, err, &apiErr)
	require.Equal(t, billing.CodeResourceConflict, apiErr.Code)
	require.False(t, replayed)
}

func TestItemOffersAndItemParams(t *testing.T) {
	mid := uuid.New()
	payID := billing.PaymentID(uuid.New()).String()
	recBody, err := json.Marshal(map[string]any{
		"actions": map[string]any{
			string(incidents.ActionRefundCharge): map[string]any{"refund_payment_id": payID},
		},
		"recommended_action": string(incidents.ActionRefundCharge),
	})
	require.NoError(t, err)

	row := gen.BillingIncident{
		ID:         uuid.New(),
		MerchantID: &mid,
		Type:       incidents.DriftDuplicateBilling,
		State:      incidents.StateOpen,
		Subject:    "dup-1",
		Evidence:   recBody,
	}

	// Item with matching actions map offers refund_charge.
	item := gen.BillingIncidentItem{Key: "item-1", Body: recBody}
	require.Equal(t, []string{string(incidents.ActionRefundCharge)}, ItemOffers(row, item, false))

	// Subject item with empty body falls back to incident evidence.
	subjItem := gen.BillingIncidentItem{Key: incidents.SubjectKey(row)}
	params, ok := itemParams(row, subjItem, incidents.ActionRefundCharge)
	require.True(t, ok)
	require.Equal(t, payID, params["refund_payment_id"])
	require.Equal(t, []string{string(incidents.ActionRefundCharge)}, ItemOffers(row, subjItem, false))

	// Non-subject item with empty body does NOT inherit incident evidence.
	otherItem := gen.BillingIncidentItem{Key: "other-item"}
	_, ok = itemParams(row, otherItem, incidents.ActionRefundCharge)
	require.False(t, ok)
	require.Empty(t, ItemOffers(row, otherItem, false))
	renewal := row
	renewal.Type = incidents.RenewalStalled
	require.Equal(t, []string{string(incidents.ActionChargeFromNow), string(incidents.ActionEndSubscription)}, ItemOffers(renewal, otherItem, false))

	// Already acted item offers nothing unless retry=true (and then only retryable actions).
	acted := string(incidents.ActionRefundCharge)
	actedItem := gen.BillingIncidentItem{Key: "item-1", Body: recBody, Action: &acted}
	require.Empty(t, ItemOffers(row, actedItem, false))
	require.Equal(t, []string{string(incidents.ActionRefundCharge)}, ItemOffers(row, actedItem, true))

	// Deployment or closed incident offers nothing.
	depRow := row
	depRow.MerchantID = nil
	require.Empty(t, ItemOffers(depRow, item, false))

	closedRow := row
	closedRow.State = incidents.StateDismissed
	require.Empty(t, ItemOffers(closedRow, item, false))

	// Duplicate-subscription drift.duplicate_billing items offer both
	// cancel_and_refund and cancel_provider_schedule (both fresh and on retry);
	// charge-refund items do not offer cancel_provider_schedule.
	dupSubID := billing.SubscriptionID(uuid.New()).String()
	keptSubID := billing.SubscriptionID(uuid.New()).String()
	dupRecBody, err := json.Marshal(map[string]any{
		"local": map[string]any{
			"actions": map[string]any{
				string(incidents.ActionCancelAndRefund): map[string]any{
					"subscription_id":      dupSubID,
					"kept_subscription_id": keptSubID,
				},
				string(incidents.ActionCancelProviderSchedule): map[string]any{
					"subscription_id":      dupSubID,
					"kept_subscription_id": keptSubID,
				},
			},
			"recommended_action": string(incidents.ActionCancelAndRefund),
		},
	})
	require.NoError(t, err)
	dupItem := gen.BillingIncidentItem{Key: "duplicate:a:b", Body: dupRecBody}
	wantDupActions := []string{string(incidents.ActionCancelAndRefund), string(incidents.ActionCancelProviderSchedule)}
	require.Equal(t, wantDupActions, ItemOffers(row, dupItem, false))

	dupParams, ok := itemParams(row, dupItem, incidents.ActionCancelProviderSchedule)
	require.True(t, ok)
	require.Equal(t, dupSubID, dupParams["subscription_id"])
	require.Equal(t, keptSubID, dupParams["kept_subscription_id"])

	_, ok = itemParams(row, item, incidents.ActionCancelProviderSchedule)
	require.False(t, ok, "charge refund item must not match cancel_provider_schedule")

	actedDup := string(incidents.ActionCancelAndRefund)
	actedDupItem := gen.BillingIncidentItem{Key: "duplicate:a:b", Body: dupRecBody, Action: &actedDup}
	require.Empty(t, ItemOffers(row, actedDupItem, false))
	require.Equal(t, wantDupActions, ItemOffers(row, actedDupItem, true))

	// drift.still_billing_canceled symmetrically offers adopt_or_revive,
	// cancel_provider_schedule, and cancel_and_refund; retry exposes only
	// retryable provider-intent actions (excluding immediate adopt_or_revive).
	soloSubID := billing.SubscriptionID(uuid.New()).String()
	pspID := billing.PSPID(uuid.New()).String()
	soloBody, err := json.Marshal(map[string]any{
		"local": map[string]any{
			"actions": map[string]any{
				string(incidents.ActionAdoptOrRevive): map[string]any{
					"subscription_id":      soloSubID,
					"psp_id":               pspID,
					"rail_subscription_id": "nmi_99",
				},
				string(incidents.ActionCancelProviderSchedule): map[string]any{
					"subscription_id":      soloSubID,
					"psp_id":               pspID,
					"rail_subscription_id": "nmi_99",
				},
				string(incidents.ActionCancelAndRefund): map[string]any{
					"subscription_id":      soloSubID,
					"psp_id":               pspID,
					"rail_subscription_id": "nmi_99",
					"payment_ids":          []string{payID},
				},
			},
			"recommended_action": string(incidents.ActionCancelAndRefund),
		},
	})
	require.NoError(t, err)
	soloRow := gen.BillingIncident{
		ID:         uuid.New(),
		MerchantID: &mid,
		Type:       incidents.DriftStillBillingCanceled,
		State:      incidents.StateOpen,
		Subject:    "still_billing_canceled:" + uuid.NewString(),
	}
	soloItem := gen.BillingIncidentItem{Key: "subscription:" + uuid.NewString(), Body: soloBody}
	require.Equal(t, []string{
		string(incidents.ActionAdoptOrRevive),
		string(incidents.ActionCancelProviderSchedule),
		string(incidents.ActionCancelAndRefund),
	}, ItemOffers(soloRow, soloItem, false))

	actedSolo := string(incidents.ActionCancelProviderSchedule)
	actedSoloItem := gen.BillingIncidentItem{Key: soloItem.Key, Body: soloBody, Action: &actedSolo}
	require.Equal(t, []string{
		string(incidents.ActionCancelProviderSchedule),
		string(incidents.ActionCancelAndRefund),
	}, ItemOffers(soloRow, actedSoloItem, true))
}

func TestParamParsingAndRefundHelpers(t *testing.T) {
	t.Run("paramAmount", func(t *testing.T) {
		v, err := paramAmount(json.Number("1500000"))
		require.NoError(t, err)
		require.Equal(t, int64(1500000), v)

		v, err = paramAmount("  2500  ")
		require.NoError(t, err)
		require.Equal(t, int64(2500), v)

		_, err = paramAmount(float64(12.34))
		var pErr *incidentParamError
		require.ErrorAs(t, err, &pErr)

		_, err = paramAmount(json.Number("0"))
		require.ErrorAs(t, err, &pErr)

		_, err = paramAmount("-5")
		require.ErrorAs(t, err, &pErr)

		_, err = paramAmount("not-a-number")
		require.ErrorAs(t, err, &pErr)
	})

	t.Run("itemSubscription", func(t *testing.T) {
		subUUID := uuid.New()
		subID := billing.SubscriptionID(subUUID)

		got, err := itemSubscription(gen.BillingIncidentItem{Key: "ignored"}, map[string]any{"subscription_id": subID.String()})
		require.NoError(t, err)
		require.Equal(t, subUUID, got)

		got, err = itemSubscription(gen.BillingIncidentItem{Key: "subscription:" + subUUID.String()}, map[string]any{})
		require.NoError(t, err)
		require.Equal(t, subUUID, got)

		got, err = itemSubscription(gen.BillingIncidentItem{Key: subUUID.String()}, map[string]any{})
		require.NoError(t, err)
		require.Equal(t, subUUID, got)

		_, err = itemSubscription(gen.BillingIncidentItem{Key: "not-a-uuid"}, map[string]any{})
		var pErr *incidentParamError
		require.ErrorAs(t, err, &pErr)
	})

	t.Run("incidentRefundKey and approvalAttempt", func(t *testing.T) {
		incID, payID, op1, op2 := uuid.New(), uuid.New(), uuid.New(), uuid.New()
		require.Equal(t, "incident:"+incID.String()+":refund:"+payID.String(), incidentRefundKey(incID, payID, ""))
		require.Equal(t, "incident:"+incID.String()+":refund:"+payID.String()+":after:"+op2.String(), incidentRefundKey(incID, payID, op2.String()))

		act := string(incidents.ActionRefundCharge)
		require.Equal(t, "", approvalAttempt(gen.BillingIncidentItem{}))
		require.Equal(t, op2.String(), approvalAttempt(gen.BillingIncidentItem{Action: &act, IntentIds: []uuid.UUID{op1, op2}}))
	})

	t.Run("incidentRefundRequest", func(t *testing.T) {
		req, err := incidentRefundRequest(map[string]any{}, "duplicate", "USD")
		require.NoError(t, err)
		require.True(t, req.Full)
		require.Equal(t, catalog.Decimal(""), req.Amount)
		require.Equal(t, "duplicate", req.Reason)

		req, err = incidentRefundRequest(map[string]any{
			"amount":        json.Number("500000"),
			"keep_access":   true,
			"refund_reason": string(billing.RefundDuplicate),
		}, "partial", "USD")
		require.NoError(t, err)
		require.False(t, req.Full)
		require.Equal(t, catalog.Decimal("0.5"), req.Amount)
		require.True(t, req.KeepAccess)
		require.Equal(t, billing.RefundDuplicate, req.RefundReason)
	})
}

func TestIncidentActionRefusalAndRefusalOf(t *testing.T) {
	t.Run("param error becomes invalid_param", func(t *testing.T) {
		out := incidentActionRefusal(paramErrorf("bad input"))
		require.Equal(t, billing.CodeInvalidParam, out.Code)
		require.Contains(t, out.Message, "bad input")
	})

	for name, retryAfter := range map[string]time.Duration{"breaker trip": destructive.TripHold, "erasure hold": destructive.HeldRetryAfter} {
		t.Run(name+" preserves 429 and RetryAfter", func(t *testing.T) {
			out := incidentActionRefusal(&destructive.HeldError{RetryAfter: retryAfter})
			require.Equal(t, http.StatusTooManyRequests, out.HTTPStatus)
			require.Equal(t, billing.CodeRateLimitExceeded, out.Code)
			require.Equal(t, retryAfter, out.RetryAfter)
			require.Equal(t, int64(retryAfter/time.Second), out.Metadata["retry_after_seconds"])
		})
	}

	t.Run("destructive ErrConflict preserves idempotency_key_reused", func(t *testing.T) {
		out := incidentActionRefusal(destructive.ErrConflict)
		require.Equal(t, billing.CodeIdempotencyKeyReused, out.Code)
	})

	t.Run("apperr preserves status and code", func(t *testing.T) {
		out := incidentActionRefusal(apperr.New(http.StatusConflict, billing.CodeResourceConflict, "already handled"))
		require.Equal(t, http.StatusConflict, out.HTTPStatus)
		require.Equal(t, billing.CodeResourceConflict, out.Code)
	})

	t.Run("unknown error becomes incident_action_failed", func(t *testing.T) {
		out := incidentActionRefusal(errors.New("boom"))
		require.Equal(t, billing.CodeIncidentActionFailed, out.Code)
		require.Contains(t, out.Message, "boom")
	})

	t.Run("RefusalOf returns nil for plain error", func(t *testing.T) {
		require.Nil(t, RefusalOf(errors.New("plain")))
	})
}

func TestActorIdentityAndProviderStop(t *testing.T) {
	mid := billing.MerchantID(uuid.New())
	require.Equal(t, "unknown", actorIdentity(t.Context()))
	staffCtx := billingauth.BindStaff(t.Context(), billingauth.Staff{
		Identity: billingauth.Identity{
			Subject: "alice",
			Issuer:  "https://issuer.example",
			Invoker: billingauth.Invoker{Issuer: "https://issuer.example", ID: "alice"},
		},
		Merchant: mid,
	})
	require.Equal(t, "alice", actorIdentity(staffCtx))

	sub := &models.Subscription{ID: uuid.New(), MerchantID: mid.UUID()}
	row := gen.BillingIncident{ID: uuid.New()}
	item := gen.BillingIncidentItem{Key: "sub-key"}

	_, err := providerStop(t.Context(), row, item, incidents.ActionCancelProviderSchedule, mid, sub, "")
	require.Error(t, err)

	cmd, err := providerStop(staffCtx, row, item, incidents.ActionCancelProviderSchedule, mid, sub, "")
	require.NoError(t, err)
	require.Equal(t, destructive.CancelSubscription, cmd.Kind)
	require.Equal(t, billing.SubscriptionID(sub.ID).String(), cmd.Target)
	require.NotContains(t, cmd.Key, ":after:")

	retryCmd, err := providerStop(staffCtx, row, item, incidents.ActionCancelProviderSchedule, mid, sub, "prev-op")
	require.NoError(t, err)
	require.Equal(t, cmd.Key+":after:prev-op", retryCmd.Key)
}

type pspSyncStubRow struct {
	scanFn func(dest ...any) error
}

func (r pspSyncStubRow) Scan(dest ...any) error { return r.scanFn(dest...) }

type pspSyncStubTx struct {
	pgx.Tx
	row   *gen.BillingPspSyncState
	err   error
	calls atomic.Int32
}

func (t *pspSyncStubTx) Begin(context.Context) (pgx.Tx, error) { return t, nil }
func (t *pspSyncStubTx) Commit(context.Context) error          { return nil }
func (t *pspSyncStubTx) Rollback(context.Context) error        { return nil }

func (t *pspSyncStubTx) QueryRow(_ context.Context, sql string, _ ...any) pgx.Row {
	if strings.Contains(sql, "-- name: LockPSPFreshness") {
		t.calls.Add(1)
		return pspSyncStubRow{scanFn: func(dest ...any) error {
			if t.err != nil {
				return t.err
			}
			if t.row == nil {
				return pgx.ErrNoRows
			}
			r := *t.row
			*dest[0].(*uuid.UUID) = r.MerchantID
			*dest[1].(**uuid.UUID) = r.PspID
			*dest[2].(**uuid.UUID) = r.CardVaultID
			*dest[3].(**time.Time) = r.ReadAt
			*dest[4].(**time.Time) = r.FailingSince
			*dest[5].(**time.Time) = r.FailedAt
			*dest[6].(**string) = r.Failure
			*dest[7].(**time.Time) = r.StaleSince
			*dest[8].(**time.Time) = r.NotifiedAt
			*dest[9].(**time.Time) = r.CaughtUpAt
			*dest[10].(*[]byte) = r.CatchUp
			*dest[11].(**time.Time) = r.LastWebhookAt
			*dest[12].(**time.Time) = r.LastPullAt
			*dest[13].(*time.Time) = r.CreatedAt
			*dest[14].(*time.Time) = r.UpdatedAt
			*dest[15].(**string) = r.VaultHydrationState
			*dest[16].(**string) = r.ResidualSweepState
			return nil
		}}
	}
	return pspSyncStubRow{scanFn: func(_ ...any) error { return pgx.ErrNoRows }}
}

func TestRequireDuplicateRefundHistoryReady(t *testing.T) {
	mid := billing.MerchantID(uuid.New())
	pspID := uuid.New()
	dupID := uuid.New()
	now := time.Date(2026, time.December, 9, 12, 0, 0, 0, time.UTC)

	newSvc := func(stub *pspSyncStubTx) *Service {
		return &Service{
			rt:  &app.Runtime{DB: db.NewWithPgxTx(slog.New(slog.DiscardHandler), stub)},
			Log: slog.New(slog.DiscardHandler),
		}
	}
	basePlan := func() duplicatePlan {
		return duplicatePlan{
			dupID: billing.SubscriptionID(dupID),
			dup:   &models.Subscription{ID: dupID, MerchantID: mid.UUID(), PspID: pspID},
		}
	}

	t.Run("refuses when psp_sync_state has nil caught_up_at and zero refunds", func(t *testing.T) {
		stub := &pspSyncStubTx{row: &gen.BillingPspSyncState{MerchantID: mid.UUID(), PspID: &pspID}}
		plan := basePlan()
		err := newSvc(stub).requireDuplicateRefundHistoryReady(t.Context(), mid, &plan)
		var moved *factsMoved
		require.ErrorAs(t, err, &moved)
		require.Contains(t, err.Error(), "has not finished syncing yet")
		require.Contains(t, err.Error(), "Cancel & delete schedule (no refund)")
		require.Equal(t, int32(1), stub.calls.Load())
	})

	t.Run("refuses when psp_sync_state has stale_since set and zero refunds", func(t *testing.T) {
		caughtUp := now.Add(-2 * time.Hour)
		stale := now.Add(-15 * time.Minute)
		stub := &pspSyncStubTx{row: &gen.BillingPspSyncState{
			MerchantID: mid.UUID(),
			PspID:      &pspID,
			CaughtUpAt: &caughtUp,
			StaleSince: &stale,
		}}
		plan := basePlan()
		err := newSvc(stub).requireDuplicateRefundHistoryReady(t.Context(), mid, &plan)
		var moved *factsMoved
		require.ErrorAs(t, err, &moved)
		require.Equal(t, int32(1), stub.calls.Load())
	})

	t.Run("allows when psp_sync_state is caught up and not stale", func(t *testing.T) {
		caughtUp := now.Add(-5 * time.Minute)
		stub := &pspSyncStubTx{row: &gen.BillingPspSyncState{
			MerchantID: mid.UUID(),
			PspID:      &pspID,
			CaughtUpAt: &caughtUp,
		}}
		plan := basePlan()
		err := newSvc(stub).requireDuplicateRefundHistoryReady(t.Context(), mid, &plan)
		require.NoError(t, err)
		require.Equal(t, int32(1), stub.calls.Load())
	})

	t.Run("allows when no psp_sync_state row exists", func(t *testing.T) {
		stub := &pspSyncStubTx{row: nil}
		plan := basePlan()
		err := newSvc(stub).requireDuplicateRefundHistoryReady(t.Context(), mid, &plan)
		require.NoError(t, err)
		require.Equal(t, int32(1), stub.calls.Load())
	})

	t.Run("allows when refunds already exist without querying psp_sync_state", func(t *testing.T) {
		stub := &pspSyncStubTx{row: &gen.BillingPspSyncState{MerchantID: mid.UUID(), PspID: &pspID}}
		plan := basePlan()
		plan.refunds = []uuid.UUID{uuid.New()}
		err := newSvc(stub).requireDuplicateRefundHistoryReady(t.Context(), mid, &plan)
		require.NoError(t, err)
		require.Equal(t, int32(0), stub.calls.Load())
	})

	t.Run("allows when CCBill charges exist without querying psp_sync_state", func(t *testing.T) {
		stub := &pspSyncStubTx{row: &gen.BillingPspSyncState{MerchantID: mid.UUID(), PspID: &pspID}}
		plan := basePlan()
		plan.atCCBill = map[uuid.UUID]string{uuid.New(): "refund at CCBill"}
		err := newSvc(stub).requireDuplicateRefundHistoryReady(t.Context(), mid, &plan)
		require.NoError(t, err)
		require.Equal(t, int32(0), stub.calls.Load())
	})

	t.Run("propagates non-not-found DB error", func(t *testing.T) {
		boom := errors.New("db unavailable")
		stub := &pspSyncStubTx{err: boom}
		plan := basePlan()
		err := newSvc(stub).requireDuplicateRefundHistoryReady(t.Context(), mid, &plan)
		require.ErrorIs(t, err, boom)
	})
}
