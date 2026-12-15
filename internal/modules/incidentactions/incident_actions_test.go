package incidentactions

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
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jonboulle/clockwork"
	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/catalog"
	"github.com/open-rails/openrails/internal/api"
	"github.com/open-rails/openrails/internal/billingauth"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/destructive"
	"github.com/open-rails/openrails/internal/incidents"
	"github.com/open-rails/openrails/internal/intents"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/modules/payments"
	"github.com/open-rails/openrails/internal/reconcile"
	billingservice "github.com/open-rails/openrails/internal/service"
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
	s := New(slog.New(slog.DiscardHandler), Deps{RefusalOf: billingservice.RefusalOf})
	t.Run("param error becomes invalid_param", func(t *testing.T) {
		out := s.incidentActionRefusal(paramErrorf("bad input"))
		require.Equal(t, billing.CodeInvalidParam, out.Code)
		require.Contains(t, out.Message, "bad input")
	})

	for name, retryAfter := range map[string]time.Duration{"breaker trip": destructive.TripHold, "erasure hold": destructive.HeldRetryAfter} {
		t.Run(name+" preserves 429 and RetryAfter", func(t *testing.T) {
			out := s.incidentActionRefusal(&destructive.HeldError{RetryAfter: retryAfter})
			require.Equal(t, http.StatusTooManyRequests, out.HTTPStatus)
			require.Equal(t, billing.CodeRateLimitExceeded, out.Code)
			require.Equal(t, retryAfter, out.RetryAfter)
			require.Equal(t, int64(retryAfter/time.Second), out.Metadata["retry_after_seconds"])
		})
	}

	t.Run("destructive ErrConflict preserves idempotency_key_reused", func(t *testing.T) {
		out := s.incidentActionRefusal(destructive.ErrConflict)
		require.Equal(t, billing.CodeIdempotencyKeyReused, out.Code)
	})

	t.Run("apperr preserves status and code", func(t *testing.T) {
		out := s.incidentActionRefusal(apperr.New(http.StatusConflict, billing.CodeResourceConflict, "already handled"))
		require.Equal(t, http.StatusConflict, out.HTTPStatus)
		require.Equal(t, billing.CodeResourceConflict, out.Code)
	})

	t.Run("unknown error becomes incident_action_failed", func(t *testing.T) {
		out := s.incidentActionRefusal(errors.New("boom"))
		require.Equal(t, billing.CodeIncidentActionFailed, out.Code)
		require.Contains(t, out.Message, "boom")
	})

	t.Run("RefusalOf returns nil for plain error", func(t *testing.T) {
		require.Nil(t, billingservice.RefusalOf(errors.New("plain")))
	})
}

func TestActorIdentityAndProviderStop(t *testing.T) {
	mid := billing.MerchantID(uuid.New())
	require.Equal(t, "unknown", billingauth.ActorIdentity(t.Context()))
	staffCtx := billingauth.BindStaff(t.Context(), billingauth.Staff{
		Identity: billingauth.Identity{
			Subject: "alice",
			Issuer:  "https://issuer.example",
			Invoker: billingauth.Invoker{Issuer: "https://issuer.example", ID: "alice"},
		},
		Merchant: mid,
	})
	require.Equal(t, "alice", billingauth.ActorIdentity(staffCtx))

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
			*dest[17].(**time.Time) = r.EventsWatermarkAt
			*dest[18].(**time.Time) = r.AppliedEventsWatermarkAt
			*dest[19].(**time.Time) = r.CompletedEventsWatermarkAt
			*dest[20].(**time.Time) = r.HistoryWatermarkAt
			*dest[21].(**time.Time) = r.HistoryRowsWatermarkAt
			*dest[22].(**time.Time) = r.TransactionsWatermarkAt
			*dest[23].(**int32) = r.TransactionsRowsRead
			*dest[24].(**time.Time) = r.RosterWatermarkAt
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
			rt:  Deps{DB: db.NewWithPgxTx(slog.New(slog.DiscardHandler), stub)},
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

type refundSelectStubRows struct {
	pgx.Rows
	idx     int
	rows    [][]any
	err     error
	closed  bool
	scanErr error
}

func (r *refundSelectStubRows) Close()                                       { r.closed = true }
func (r *refundSelectStubRows) Err() error                                   { return r.err }
func (r *refundSelectStubRows) CommandTag() pgconn.CommandTag                { return pgconn.CommandTag{} }
func (r *refundSelectStubRows) FieldDescriptions() []pgconn.FieldDescription { return nil }
func (r *refundSelectStubRows) RawValues() [][]byte                          { return nil }
func (r *refundSelectStubRows) Conn() *pgx.Conn                              { return nil }
func (r *refundSelectStubRows) Values() ([]any, error)                       { return nil, nil }
func (r *refundSelectStubRows) Next() bool {
	if r.closed || r.idx >= len(r.rows) {
		return false
	}
	r.idx++
	return true
}

func (r *refundSelectStubRows) Scan(dest ...any) error {
	if r.scanErr != nil {
		return r.scanErr
	}
	cur := r.rows[r.idx-1]
	for i := range dest {
		switch d := dest[i].(type) {
		case *uuid.UUID:
			*d = cur[i].(uuid.UUID)
		case *int64:
			*d = cur[i].(int64)
		case *bool:
			*d = cur[i].(bool)
		case *string:
			*d = cur[i].(string)
		case **string:
			*d = cur[i].(*string)
		case *time.Time:
			*d = cur[i].(time.Time)
		default:
			return errors.New("unexpected scan destination type")
		}
	}
	return nil
}

type refundSelectStubTx struct {
	pgx.Tx
	payments     map[uuid.UUID]gen.BillingPayment
	refundTotals map[uuid.UUID]int64
	driftCharges []gen.ListDriftRefundableChargesRow
	lastSince    time.Time
}

func (t *refundSelectStubTx) Begin(context.Context) (pgx.Tx, error) { return t, nil }
func (t *refundSelectStubTx) Commit(context.Context) error          { return nil }
func (t *refundSelectStubTx) Rollback(context.Context) error        { return nil }

func (t *refundSelectStubTx) QueryRow(_ context.Context, sql string, args ...any) pgx.Row {
	if strings.Contains(sql, "-- name: PaymentUnbookedDisputeAmount") {
		return pspSyncStubRow{scanFn: func(dest ...any) error { *dest[0].(*int64) = 0; return nil }}
	}
	if strings.Contains(sql, "-- name: GetPaymentByID") {
		id := args[0].(uuid.UUID)
		return pspSyncStubRow{scanFn: func(dest ...any) error {
			p, ok := t.payments[id]
			if !ok {
				return pgx.ErrNoRows
			}
			*dest[0].(*uuid.UUID) = p.ID
			*dest[1].(*string) = p.Channel
			*dest[2].(**string) = p.Rail
			*dest[3].(*string) = p.TransactionID
			*dest[4].(*int64) = p.Amount
			*dest[5].(*string) = p.Currency
			*dest[6].(**string) = p.Status
			*dest[7].(**uuid.UUID) = p.SubscriptionID
			*dest[8].(**uuid.UUID) = p.RefundedPaymentID
			*dest[9].(*[]byte) = p.Metadata
			*dest[10].(*time.Time) = p.OccurredAt
			*dest[11].(*time.Time) = p.CreatedAt
			*dest[12].(**string) = p.CardBrand
			*dest[13].(**string) = p.CardLast4
			*dest[14].(*uuid.UUID) = p.MerchantID
			*dest[15].(*uuid.UUID) = p.CustomerID
			*dest[16].(**uuid.UUID) = p.PspID
			*dest[17].(**string) = p.ReversalKind
			*dest[18].(**string) = p.TokenType
			*dest[19].(**time.Time) = p.DeletedAt
			*dest[20].(**uuid.UUID) = p.InvoiceID
			*dest[21].(**uuid.UUID) = p.CheckoutSessionID
			*dest[22].(**string) = p.RefundReason
			*dest[23].(**uuid.UUID) = p.PaymentMethodID
			*dest[24].(**int64) = p.ReceivableChange
			*dest[25].(**time.Time) = p.ReceivableChangeAt
			*dest[26].(**int64) = p.RecoveryHeld
			*dest[27].(**int64) = p.TaxReversedAmount
			*dest[28].(**string) = p.ExternalTaxReversalID
			return nil
		}}
	}
	return pspSyncStubRow{scanFn: func(_ ...any) error { return pgx.ErrNoRows }}
}

func (t *refundSelectStubTx) Query(_ context.Context, sql string, args ...any) (pgx.Rows, error) {
	if strings.Contains(sql, "-- name: ChargeReversalTotals") {
		payID := args[1].([]uuid.UUID)[0]
		p := t.payments[payID]
		ret := t.refundTotals[payID]
		return &refundSelectStubRows{rows: [][]any{{payID, ret, max(p.Amount-ret, 0), ret <= p.Amount}}}, nil
	}
	if strings.Contains(sql, "-- name: ListDriftRefundableCharges") {
		t.lastSince = args[2].(time.Time)
		var rows [][]any
		for _, c := range t.driftCharges {
			rows = append(rows, []any{c.ID, c.Amount, c.Currency, c.OccurredAt, c.Rail, c.TransactionID, c.Returned})
		}
		return &refundSelectStubRows{rows: rows}, nil
	}
	return &refundSelectStubRows{}, nil
}

type ccbillUnreadyRefunds struct{}

func (ccbillUnreadyRefunds) ExecuteRefund(context.Context, uuid.UUID, billing.RefundPaymentParams, string) (*gen.BillingPayment, bool, error) {
	return nil, false, errors.New("unexpected ExecuteRefund")
}

func (ccbillUnreadyRefunds) RefundCommand(context.Context, uuid.UUID, billing.RefundPaymentParams, string) (destructive.Command, error) {
	return destructive.Command{}, errors.New("unexpected RefundCommand")
}

func (ccbillUnreadyRefunds) RefundReplayed(context.Context, uuid.UUID, string) (bool, error) {
	return false, errors.New("unexpected RefundReplayed")
}

func (ccbillUnreadyRefunds) CCBillRefundable(context.Context, uuid.UUID) error {
	return api.Coded(billing.CodeRefundRailUnavailable, "ccbill refunds are unavailable: the payment's PSP has no armed DataLink login")
}

func TestIncidentRefundSelectionGuards(t *testing.T) {
	now := time.Date(2026, time.December, 9, 12, 0, 0, 0, time.UTC)
	mid := billing.MerchantID(uuid.New())
	ctx := merchant.WithID(t.Context(), mid)
	subID := uuid.New()
	pspID := uuid.New()
	ccbillRail := string(models.RailCCBill)

	makePayment := func(id uuid.UUID, occurredAt time.Time, amount int64) gen.BillingPayment {
		return gen.BillingPayment{
			ID:             id,
			MerchantID:     mid.UUID(),
			CustomerID:     uuid.New(),
			Channel:        string(models.ChannelRail),
			Rail:           &ccbillRail,
			PspID:          &pspID,
			SubscriptionID: &subID,
			TransactionID:  "txn-" + id.String()[:8],
			Amount:         amount,
			Currency:       "USD",
			OccurredAt:     occurredAt,
			CreatedAt:      occurredAt,
		}
	}

	newSvc := func(stub *refundSelectStubTx) *Service {
		database := db.NewWithPgxTx(slog.New(slog.DiscardHandler), stub)
		return &Service{
			rt: Deps{
				DB:             database,
				PaymentService: payments.NewPaymentService(database),
				Clock:          clockwork.NewFakeClockAt(now),
				Refunds:        ccbillUnreadyRefunds{},
			},
			Log: slog.New(slog.DiscardHandler),
		}
	}

	t.Run("selectDuplicateRefunds skips refund_payment_id older than 31d", func(t *testing.T) {
		staleID := uuid.New()
		stub := &refundSelectStubTx{
			payments: map[uuid.UUID]gen.BillingPayment{
				staleID: makePayment(staleID, now.Add(-35*24*time.Hour), 19_000_000),
			},
		}
		keptStart := now.Add(-90 * 24 * time.Hour)
		kept := &models.Subscription{ID: uuid.New(), StartedAt: &keptStart, CreatedAt: keptStart}
		plan := duplicatePlan{
			dupID: billing.SubscriptionID(subID),
			dup:   &models.Subscription{ID: subID, MerchantID: mid.UUID(), PspID: pspID, Status: models.StatusActive},
		}
		err := newSvc(stub).selectDuplicateRefunds(ctx, mid, kept, map[string]any{
			"refund_scope":      "latest",
			"refund_payment_id": billing.PaymentID(staleID).String(),
		}, &plan)
		require.NoError(t, err)
		require.Empty(t, plan.refunds)
		require.Empty(t, plan.atCCBill)
	})

	t.Run("selectDuplicateRefunds skips charge before kept started_at on live duplicate", func(t *testing.T) {
		earlyID := uuid.New()
		stub := &refundSelectStubTx{
			payments: map[uuid.UUID]gen.BillingPayment{
				earlyID: makePayment(earlyID, now.Add(-15*24*time.Hour), 19_000_000),
			},
		}
		keptStart := now.Add(-10 * 24 * time.Hour)
		kept := &models.Subscription{ID: uuid.New(), StartedAt: &keptStart, CreatedAt: keptStart}
		plan := duplicatePlan{
			dupID: billing.SubscriptionID(subID),
			dup:   &models.Subscription{ID: subID, MerchantID: mid.UUID(), PspID: pspID, Status: models.StatusActive},
		}
		err := newSvc(stub).selectDuplicateRefunds(ctx, mid, kept, map[string]any{
			"refund_payment_id": billing.PaymentID(earlyID).String(),
		}, &plan)
		require.NoError(t, err)
		require.Empty(t, plan.refunds)
		require.Empty(t, plan.atCCBill)
	})

	t.Run("selectDuplicateRefunds legacy empty params enforces 31d cutoff and selects at most 1 charge", func(t *testing.T) {
		newestID, midID, staleID := uuid.New(), uuid.New(), uuid.New()
		stub := &refundSelectStubTx{
			payments: map[uuid.UUID]gen.BillingPayment{
				newestID: makePayment(newestID, now.Add(-5*24*time.Hour), 10_000_000),
				midID:    makePayment(midID, now.Add(-15*24*time.Hour), 10_000_000),
				staleID:  makePayment(staleID, now.Add(-45*24*time.Hour), 10_000_000),
			},
			driftCharges: []gen.ListDriftRefundableChargesRow{
				{ID: newestID, Amount: 10_000_000, Currency: "USD", OccurredAt: now.Add(-5 * 24 * time.Hour), Rail: &ccbillRail, TransactionID: "t-new"},
				{ID: midID, Amount: 10_000_000, Currency: "USD", OccurredAt: now.Add(-15 * 24 * time.Hour), Rail: &ccbillRail, TransactionID: "t-mid"},
				{ID: staleID, Amount: 10_000_000, Currency: "USD", OccurredAt: now.Add(-45 * 24 * time.Hour), Rail: &ccbillRail, TransactionID: "t-stale"},
			},
		}
		keptStart := now.Add(-90 * 24 * time.Hour)
		kept := &models.Subscription{ID: uuid.New(), StartedAt: &keptStart, CreatedAt: keptStart}
		plan := duplicatePlan{
			dupID: billing.SubscriptionID(subID),
			dup:   &models.Subscription{ID: subID, MerchantID: mid.UUID(), PspID: pspID, Status: models.StatusActive},
		}
		err := newSvc(stub).selectDuplicateRefunds(ctx, mid, kept, map[string]any{}, &plan)
		require.NoError(t, err)
		require.True(t, stub.lastSince.Equal(now.Add(-reconcile.IncidentRefundWindow)), "cutoff must be 31d")
		require.Len(t, plan.atCCBill, 1, "at most 1 charge selected")
		require.Contains(t, plan.atCCBill, newestID)
		require.NotContains(t, plan.atCCBill, midID)
		require.NotContains(t, plan.atCCBill, staleID)
	})

	t.Run("selectSoloRefunds multi-payment payment_ids selects ONLY the single newest refundable charge within 31d", func(t *testing.T) {
		staleID, olderID, newestID := uuid.New(), uuid.New(), uuid.New()
		stub := &refundSelectStubTx{
			payments: map[uuid.UUID]gen.BillingPayment{
				staleID:  makePayment(staleID, now.Add(-42*24*time.Hour), 19_000_000),
				olderID:  makePayment(olderID, now.Add(-20*24*time.Hour), 19_000_000),
				newestID: makePayment(newestID, now.Add(-6*24*time.Hour), 19_000_000),
			},
		}
		sub := &models.Subscription{ID: subID, MerchantID: mid.UUID(), PspID: pspID, Status: models.StatusEnded}
		plan := duplicatePlan{dupID: billing.SubscriptionID(subID), dup: sub}
		// Pass oldest-first to prove ordering does not matter.
		err := newSvc(stub).selectSoloRefunds(ctx, mid, sub, map[string]any{
			"payment_ids": []string{
				billing.PaymentID(staleID).String(),
				billing.PaymentID(olderID).String(),
				billing.PaymentID(newestID).String(),
			},
		}, &plan)
		require.NoError(t, err)
		require.Len(t, plan.atCCBill, 1, "only 1 charge selected from multi-payment payment_ids")
		require.Contains(t, plan.atCCBill, newestID)
		require.NotContains(t, plan.atCCBill, olderID)
		require.NotContains(t, plan.atCCBill, staleID)
	})

	t.Run("selectSoloRefunds selects zero charges when all payment_ids are older than 31d", func(t *testing.T) {
		stale1, stale2 := uuid.New(), uuid.New()
		stub := &refundSelectStubTx{
			payments: map[uuid.UUID]gen.BillingPayment{
				stale1: makePayment(stale1, now.Add(-65*24*time.Hour), 19_000_000),
				stale2: makePayment(stale2, now.Add(-35*24*time.Hour), 19_000_000),
			},
		}
		sub := &models.Subscription{ID: subID, MerchantID: mid.UUID(), PspID: pspID, Status: models.StatusEnded}
		plan := duplicatePlan{dupID: billing.SubscriptionID(subID), dup: sub}
		err := newSvc(stub).selectSoloRefunds(ctx, mid, sub, map[string]any{
			"payment_ids": []string{
				billing.PaymentID(stale1).String(),
				billing.PaymentID(stale2).String(),
			},
		}, &plan)
		require.NoError(t, err)
		require.Empty(t, plan.refunds)
		require.Empty(t, plan.atCCBill)
	})

	t.Run("selectSoloRefunds skips already-refunded newest charge and picks next within 31d", func(t *testing.T) {
		olderID, newestRefundedID := uuid.New(), uuid.New()
		stub := &refundSelectStubTx{
			payments: map[uuid.UUID]gen.BillingPayment{
				olderID:          makePayment(olderID, now.Add(-20*24*time.Hour), 19_000_000),
				newestRefundedID: makePayment(newestRefundedID, now.Add(-5*24*time.Hour), 19_000_000),
			},
			refundTotals: map[uuid.UUID]int64{
				newestRefundedID: 19_000_000,
			},
		}
		sub := &models.Subscription{ID: subID, MerchantID: mid.UUID(), PspID: pspID, Status: models.StatusEnded}
		plan := duplicatePlan{dupID: billing.SubscriptionID(subID), dup: sub}
		err := newSvc(stub).selectSoloRefunds(ctx, mid, sub, map[string]any{
			"payment_ids": []string{
				billing.PaymentID(newestRefundedID).String(),
				billing.PaymentID(olderID).String(),
			},
		}, &plan)
		require.NoError(t, err)
		require.Len(t, plan.atCCBill, 1)
		require.Contains(t, plan.atCCBill, olderID)
	})

	t.Run("selectSoloRefunds query fallback enforces 31d cutoff and selects at most 1 charge", func(t *testing.T) {
		newestID, olderID := uuid.New(), uuid.New()
		stub := &refundSelectStubTx{
			payments: map[uuid.UUID]gen.BillingPayment{
				newestID: makePayment(newestID, now.Add(-4*24*time.Hour), 19_000_000),
				olderID:  makePayment(olderID, now.Add(-18*24*time.Hour), 19_000_000),
			},
			driftCharges: []gen.ListDriftRefundableChargesRow{
				{ID: newestID, Amount: 19_000_000, Currency: "USD", OccurredAt: now.Add(-4 * 24 * time.Hour), Rail: &ccbillRail, TransactionID: "t-1"},
				{ID: olderID, Amount: 19_000_000, Currency: "USD", OccurredAt: now.Add(-18 * 24 * time.Hour), Rail: &ccbillRail, TransactionID: "t-2"},
			},
		}
		sub := &models.Subscription{ID: subID, MerchantID: mid.UUID(), PspID: pspID, Status: models.StatusEnded}
		plan := duplicatePlan{dupID: billing.SubscriptionID(subID), dup: sub}
		err := newSvc(stub).selectSoloRefunds(ctx, mid, sub, map[string]any{}, &plan)
		require.NoError(t, err)
		require.True(t, stub.lastSince.Equal(now.Add(-reconcile.IncidentRefundWindow)), "cutoff must be 31d")
		require.Len(t, plan.atCCBill, 1)
		require.Contains(t, plan.atCCBill, newestID)
		require.NotContains(t, plan.atCCBill, olderID)
	})
}
