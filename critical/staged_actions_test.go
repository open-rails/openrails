//go:build integration

package critical_test

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/riverqueue/river"
	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails"
	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/billing/ops"
	"github.com/open-rails/openrails/catalog"
	internalengine "github.com/open-rails/openrails/internal/engine"
	"github.com/open-rails/openrails/internal/incidents"
	"github.com/open-rails/openrails/internal/intents"
	"github.com/open-rails/openrails/internal/jobargs"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/modules/subscriptions"
	"github.com/open-rails/openrails/internal/nmimock"
	"github.com/open-rails/openrails/internal/notice"
)

// buyNMIEngine purchases an engine-billed NMI weekly membership using a fresh
// card token so renewals are driven by billing.actions (subscription_collection).
func buyNMIEngine(t *testing.T, a *authorityWorld, p *nmiJournal, token, key, last4 string) *billing.Subscription {
	t.Helper()
	product, err := invoke[*billing.Product](t.Context(), a.alpha, "CreateProduct", billing.CreateProductParams{Key: key, DisplayName: key, Entitlements: []string{key + ":member"}})
	require.NoError(t, err)
	price, err := invoke[*billing.Price](t.Context(), a.alpha, "CreatePrice", billing.CreatePriceParams{ProductID: product.ID, Key: key + "-weekly", Currency: "USD", Kind: "fixed", FixedPriceTerms: &billing.FixedPriceTerms{UnitAmount: decUSD(10_000_000), BillingIntervalHours: ptr(7 * 24), AccessDurationHours: ptr(7 * 24)}})
	require.NoError(t, err)
	card := p.core.Tokenize(nmimock.Card{Brand: "visa", Last4: last4})
	input := billing.CreateMyCheckoutSessionParams{Lines: []billing.LineParams{{PriceID: price.ID}}, ExpectedTotal: ptr(decUSD(10_000_000)), Reusable: ptr(true), Payment: &billing.PaymentParams{Token: card, BillingDetails: billedTo("US", "10001")}}
	status, raw := a.request(t, http.MethodPost, "/v1/me/checkout-sessions", token, input, map[string]string{"Idempotency-Key": key})
	require.Equal(t, http.StatusCreated, status, string(raw))
	invoice := paidCheckoutInvoice(t, a, raw)
	require.Equal(t, billing.InvoicePaid, invoice.Status, string(raw))
	require.NotNil(t, invoice.Lines[0].SubscriptionID)
	sub, err := a.alpha.Subscriptions().Get(t.Context(), *invoice.Lines[0].SubscriptionID)
	require.NoError(t, err)
	require.Equal(t, "engine", string(sub.CollectionPolicy))
	return sub
}

// intentRow is one action as billing.actions holds it.
type intentRow struct {
	ID           uuid.UUID
	Type, Status string
	Subscription *uuid.UUID
	Amount       *string
	BlockedBy    *uuid.UUID
	ApprovedAt   *time.Time
}

func merchantIntents(t *testing.T, a *authorityWorld) map[uuid.UUID]intentRow {
	t.Helper()
	rows, err := a.pool.Query(t.Context(),
		"SELECT id, intent_type, status, subscription_id, amount::text, blocked_by, approved_at FROM "+pgx.Identifier{a.schema, "actions"}.Sanitize()+
			" WHERE merchant_id = $1", a.alpha.MerchantID().UUID())
	require.NoError(t, err)
	defer rows.Close()
	out := map[uuid.UUID]intentRow{}
	for rows.Next() {
		var r intentRow
		require.NoError(t, rows.Scan(&r.ID, &r.Type, &r.Status, &r.Subscription, &r.Amount, &r.BlockedBy, &r.ApprovedAt))
		out[r.ID] = r
	}
	require.NoError(t, rows.Err())
	return out
}

type pendingWorld struct {
	a          *authorityWorld
	p          *nmiJournal
	fleet      *river.Client[pgx.Tx]
	alice, bob *billing.Subscription
	schedule   *billing.Subscription
}

func newPendingWorld(t *testing.T) *pendingWorld {
	t.Helper()
	a, p := newNMIWorld(t)
	w := &pendingWorld{a: a, p: p}
	w.schedule = nmiMembershipOn(t, a, p, catalog.Field[int]{})
	w.alice = buyNMIEngine(t, a, p, a.aliceToken, "pending-alice", "1111")
	w.bob = buyNMIEngine(t, a, p, a.bobToken, "pending-bob", "2222")
	setPosture(t, a, "limited")
	w.fleet = startFleet(t, a.world)
	vault := p.core.Schedule(*w.schedule.RailSubscriptionID).Vault
	p.core.EditVault(vault, func(v *nmimock.Vault) { v.Card.Decline = "202" })
	a.clock.advanceTo(w.schedule.CurrentPeriodEndsAt.Add(25 * time.Hour))
	require.NotEmpty(t, p.core.RunDue())
	require.NoError(t, p.persist(t.Context()))
	runRegistered(t, w.fleet, "openrails.billing_pass", 1)
	declined := subscriptionState(t, a, w.schedule.ID, "past_due")
	require.NotNil(t, declined.Dunning.NextRetryAt)
	if declined.Dunning.NextRetryAt.After(a.clock.Now()) {
		a.clock.advanceTo(declined.Dunning.NextRetryAt.Add(time.Minute))
	}
	runRegistered(t, w.fleet, "openrails.billing_pass", 1)
	settleOperations(t, w.fleet)
	return w
}

// held returns the merchant's waiting charge actions by subscription from GET /v1/pending-actions.
func (w *pendingWorld) held(t *testing.T, token string) map[billing.SubscriptionID]billing.PendingActionItem {
	t.Helper()
	status, raw := w.a.request(t, http.MethodGet, "/v1/pending-actions", token, nil)
	require.Equal(t, http.StatusOK, status, string(raw))
	var out billing.PendingActions
	require.NoError(t, json.Unmarshal(raw, &out))
	bySub := map[billing.SubscriptionID]billing.PendingActionItem{}
	for _, item := range out.Items {
		if item.Source == billing.PendingActionSourceAction && item.SubscriptionID != nil && item.Category == billing.PendingActionCharge {
			bySub[*item.SubscriptionID] = item
		}
	}
	return bySub
}

// pendingDecision reads approval and last_failure_reason recorded on an action.
func pendingDecision(t *testing.T, a *authorityWorld, intent billing.ProviderOperationID) (approvedBy, approvalReason, reason string) {
	t.Helper()
	var by, why, last *string
	require.NoError(t, a.pool.QueryRow(t.Context(),
		"SELECT approved_by, approval_reason, last_failure_reason FROM "+pgx.Identifier{a.schema, "actions"}.Sanitize()+
			" WHERE merchant_id = $1 AND id = $2", a.alpha.MerchantID().UUID(), intent.UUID()).Scan(&by, &why, &last))
	deref := func(s *string) string {
		if s == nil {
			return ""
		}
		return *s
	}
	return deref(by), deref(why), deref(last)
}

func getPendingActionsHTTP(t *testing.T, a *authorityWorld, token string) billing.PendingActions {
	t.Helper()
	status, raw := a.request(t, http.MethodGet, "/v1/pending-actions", token, nil)
	require.Equal(t, http.StatusOK, status, string(raw))
	var out billing.PendingActions
	require.NoError(t, json.Unmarshal(raw, &out))
	return out
}

func setMerchantControls(t *testing.T, a *authorityWorld, writes *ops.ProviderWrites, destructiveArmed *bool, reason string) {
	t.Helper()
	p := ops.UpdateMerchantControlsParams{Reason: reason}
	if writes != nil {
		p.Writes = catalog.Value(*writes)
	}
	if destructiveArmed != nil {
		p.DestructiveArmed = catalog.Value(*destructiveArmed)
	}
	_, err := a.alpha.Merchant().UpdateControls(t.Context(), p)
	require.NoError(t, err)
}

func stageAndDiscardRenewal(t *testing.T, a *authorityWorld, fleet *river.Client[pgx.Tx], sub *billing.Subscription, at time.Time) {
	t.Helper()
	limited := ops.ProviderWritesLimited
	setMerchantControls(t, a, &limited, nil, "hold the renewal charge")
	a.clock.advanceTo(at)
	runRegistered(t, fleet, "openrails.billing_pass", 1)
	settleOperations(t, fleet)

	pending := getPendingActionsHTTP(t, a, a.aliceToken)
	var chargeID string
	for _, item := range pending.Items {
		if item.Kind == "subscription_collection" && item.SubscriptionID != nil && *item.SubscriptionID == sub.ID {
			chargeID = item.ID
			break
		}
	}
	require.NotEmpty(t, chargeID)
	result, err := a.alpha.Merchant().DiscardPendingActions(t.Context(), billing.DiscardPendingActionsParams{
		Items:  []billing.PendingActionRef{{ID: chargeID, Source: billing.PendingActionSourceAction}},
		Reason: "operator discarded the renewal charge",
	})
	require.NoError(t, err)
	require.Len(t, result.Discarded, 1)
	full := ops.ProviderWritesFull
	setMerchantControls(t, a, &full, nil, "lift the hold")
}

func TestStagedActions(t *testing.T) {
	t.Run("CLI_lists_approves_and_discards_pending_actions", func(t *testing.T) {
		a, p := newNMIWorld(t)
		fleet := startFleet(t, a.world)
		subA := buyNMIEngine(t, a, p, a.aliceToken, "cli-approve", "1111")
		subB := buyNMIEngine(t, a, p, a.bobToken, "cli-discard", "2222")
		limited := ops.ProviderWritesLimited
		disarmed := false
		setMerchantControls(t, a, &limited, &disarmed, "stage actions for the CLI")
		a.clock.advanceTo(subB.CurrentPeriodEndsAt.Add(time.Hour))
		runRegistered(t, fleet, "openrails.billing_pass", 1)
		settleOperations(t, fleet)
		require.NoError(t, fleet.Stop(t.Context()))

		args := []string{"merchant", "pending-actions", "--merchant", merchantRef(a.alpha.MerchantID()), "--format", "json"}
		raw := hostCLI(t, a.world, args...)
		var pending billing.PendingActions
		require.NoError(t, json.Unmarshal([]byte(raw), &pending), raw)
		ids := map[billing.SubscriptionID]billing.ProviderOperationID{}
		for _, item := range pending.Items {
			if item.Kind != "subscription_collection" {
				continue
			}
			require.NotNil(t, item.SubscriptionID)
			require.NotContains(t, ids, *item.SubscriptionID)
			id, err := billing.ParseProviderOperationID(item.ID)
			require.NoError(t, err)
			ids[*item.SubscriptionID] = id
		}
		require.Len(t, ids, 2)
		idA, idB := ids[subA.ID], ids[subB.ID]
		require.False(t, idA.IsZero())
		require.False(t, idB.IsZero())

		raw = hostCLI(t, a.world, append(args, "--approve", idA.String(), "--by", "critical operator", "--reason", "approve Alice's renewal")...)
		var approved billing.ApprovePendingActionsResult
		require.NoError(t, json.Unmarshal([]byte(raw), &approved), raw)
		require.Equal(t, []billing.ProviderOperationID{idA}, approved.Approved)
		require.Empty(t, approved.Skipped)
		row := merchantIntents(t, a)[idA.UUID()]
		require.Equal(t, "pending", row.Status)
		require.NotNil(t, row.ApprovedAt)
		require.Nil(t, row.BlockedBy)
		var queued bool
		require.NoError(t, a.pool.QueryRow(t.Context(), `SELECT EXISTS (
			SELECT 1 FROM `+pgx.Identifier{a.schema + "_river", "river_job"}.Sanitize()+`
			WHERE kind = $1 AND args->>'intent_id' = $2 AND state IN ('available', 'scheduled')
		)`, jobargs.KindProviderOperation, idA.UUID().String()).Scan(&queued))
		require.True(t, queued, "CLI approval queues the operation for the fleet")
		by, _, _ := pendingDecision(t, a, idA)
		require.Equal(t, "staff:critical operator", by)

		raw = hostCLI(t, a.world, append(args, "--discard", idB.String(), "--by", "critical operator", "--reason", "discard Bob's renewal")...)
		var discarded struct {
			Discarded []string `json:"discarded"`
		}
		require.NoError(t, json.Unmarshal([]byte(raw), &discarded), raw)
		require.Len(t, discarded.Discarded, 1)
		require.Equal(t, "discarded", merchantIntents(t, a)[idB.UUID()].Status)
	})

	t.Run("ReadOnly_stages_all_categories_with_zero_writes_and_zero_revocations", func(t *testing.T) {
		a, p := newNMIWorld(t)
		fleet := startFleet(t, a.world)

		// 1. Engine-billed renewal subscription (subscription_collection)
		renewalSub := buyNMIEngine(t, a, p, a.aliceToken, "stage-renewal", "1111")
		// 2. Period-end cancel subscription (finalized directly in Postgres without entering billing.actions)
		cancelSub := buyNMIEngine(t, a, p, a.bobToken, "stage-period-end", "2222")
		status, raw := a.request(t, http.MethodPost, "/v1/me/subscriptions/"+cancelSub.ID.String()+"/cancel", a.bobToken, map[string]any{})
		require.Equal(t, http.StatusOK, status, string(raw))

		// 3. Usage/merchant open invoice with scheduled collection (invoice_collection)
		prod, err := invoke[*billing.Product](t.Context(), a.alpha, "CreateProduct", billing.CreateProductParams{Key: "stage-inv", DisplayName: "Stage Inv", Ownership: catalog.OwnershipConsumable, Entitlements: []string{"stage-inv:ok"}})
		require.NoError(t, err)
		price, err := invoke[*billing.Price](t.Context(), a.alpha, "CreatePrice", billing.CreatePriceParams{ProductID: prod.ID, Key: "stage-inv", Currency: "USD", Kind: "fixed", FixedPriceTerms: &billing.FixedPriceTerms{UnitAmount: decUSD(5_000_000)}})
		require.NoError(t, err)
		inv, err := a.alpha.Invoices().Create(t.Context(), billing.CreateInvoiceParams{
			CustomerID: renewalSub.CustomerID,
			Lines:      []billing.LineParams{{PriceID: price.ID}},
		}, openrails.WithIdempotencyKey("stage-inv-1"))
		require.NoError(t, err)
		// Mark invoice due for automatic collection.
		dueAt := a.clock.Now().Add(-time.Minute)
		_, err = a.pool.Exec(t.Context(),
			"UPDATE "+pgx.Identifier{a.schema, "invoices"}.Sanitize()+
				" SET origin = 'merchant', collection_owner = 'engine', collection_method = 'charge_automatically', dunning_declines = 0, dunning_transient_declines = 0, next_collection_attempt_at = $1 WHERE merchant_id = $2 AND id = $3",
			dueAt, a.alpha.MerchantID().UUID(), inv.ID.UUID())
		require.NoError(t, err)

		// Snapshot baseline provider sales and flip merchant into ReadOnly + DestructiveDisarmed.
		baselineSales := len(p.core.Sales())
		ro := ops.ProviderWritesReadOnly
		disarmed := false
		setMerchantControls(t, a, &ro, &disarmed, "stage under readonly")

		// 4. Held customer notice River job (scheduled far enough ahead to stay held while ReadOnly)
		_, err = fleet.Insert(t.Context(), notice.Args{
			MerchantID: a.alpha.MerchantID().UUID(),
			EventID:    "evt_staged_" + uuid.NewString(),
			ReadOnly:   true,
		}, &river.InsertOpts{ScheduledAt: a.clock.Now().Add(365 * 24 * time.Hour)})
		require.NoError(t, err)

		// Enqueue a system-origin external NMI provider_cancel (must stay held under ReadOnly + disarmed).
		mctx := merchant.WithID(t.Context(), a.alpha.MerchantID())
		pspID := onlyPSP(t, a.alpha).UUID()
		custID := renewalSub.CustomerID.UUID()
		subID := renewalSub.ID.UUID()
		_, err = intents.NewStore(internalengine.Graph(a.engine).Runtime.DB).Enqueue(mctx, intents.EnqueueParams{
			MerchantID:     a.alpha.MerchantID().UUID(),
			Provider:       "nmi",
			IntentType:     intents.TypeProviderCancel,
			SubscriptionID: &subID,
			CustomerID:     &custID,
			PspID:          pspID,
			Payload:        intents.NMIDeletePayload{RailSubscriptionID: "sched-readonly-hold"},
			IdempotencyKey: "stage-readonly-nmi-cancel",
			NextAttemptAt:  a.clock.Now(),
			Origin:         intents.OriginSystem,
			OriginReason:   "staged external provider cancel under readonly",
		})
		require.NoError(t, err)

		// Advance past period end for both subscriptions and run billing pass and usage collection workers!
		a.clock.advanceTo(renewalSub.CurrentPeriodEndsAt.Add(time.Hour))
		runRegistered(t, fleet, "openrails.billing_pass", 1)
		runRegistered(t, fleet, "openrails.usage_invoices", 1)
		settleOperations(t, fleet)

		// ASSERT: ZERO external provider writes under ReadOnly, while local
		// period-end cancellations finalize directly in Postgres!
		require.Equal(t, baselineSales, len(p.core.Sales()), "ReadOnly must emit zero NMI sales")
		require.Zero(t, p.core.ScheduleDeletes("sched-readonly-hold"), "ReadOnly must emit zero NMI schedule deletes")
		endedCancel, err := a.alpha.Subscriptions().Get(t.Context(), cancelSub.ID)
		require.NoError(t, err)
		require.Equal(t, billing.SubscriptionEnded, endedCancel.Status, "period-end cancel executes directly under ReadOnly")
		stillActiveRenewal, err := a.alpha.Subscriptions().Get(t.Context(), renewalSub.ID)
		require.NoError(t, err)
		require.Equal(t, billing.SubscriptionActive, stillActiveRenewal.Status, "renewal subscription must stay active under ReadOnly")

		// ASSERT: Staged charge deferred BOTH renewal invoice opening AND action collection binding!
		var renewalInvCount int
		require.NoError(t, a.pool.QueryRow(t.Context(),
			"SELECT count(*) FROM "+pgx.Identifier{a.schema, "invoices"}.Sanitize()+
				" WHERE merchant_id = $1 AND subscription_id = $2 AND origin = 'subscription' AND subscription_bill_kind = 'renewal'",
			a.alpha.MerchantID().UUID(), renewalSub.ID.UUID()).Scan(&renewalInvCount))
		require.Equal(t, 0, renewalInvCount, "staging under ReadOnly must NOT open numbered renewal invoices")
		var boundCount int
		require.NoError(t, a.pool.QueryRow(t.Context(),
			"SELECT count(*) FROM "+pgx.Identifier{a.schema, "actions"}.Sanitize()+
				" WHERE merchant_id = $1 AND collection_bound_at IS NOT NULL AND status IN ('pending', 'in_flight', 'unknown_needs_verify', 'failed_retryable')", a.alpha.MerchantID().UUID()).Scan(&boundCount))
		require.Equal(t, 0, boundCount, "staging under ReadOnly must NOT bind collection_bound_at on staged actions")
		var invPayStatus string
		require.NoError(t, a.pool.QueryRow(t.Context(),
			"SELECT payment_status FROM "+pgx.Identifier{a.schema, "invoices"}.Sanitize()+
				" WHERE merchant_id = $1 AND id = $2", a.alpha.MerchantID().UUID(), inv.ID.UUID()).Scan(&invPayStatus))
		require.NotEqual(t, "processing", invPayStatus, "staged invoice_collection must NOT wedge invoice into processing")

		// ASSERT: GET /v1/pending-actions holds external PSP writes + messages, NOT local convergence!
		pending := getPendingActionsHTTP(t, a, a.aliceToken)
		require.Equal(t, "readonly", pending.Controls.Writes)
		require.False(t, pending.Controls.DestructiveArmed)
		require.True(t, pending.Controls.BookArmed)

		kinds := map[string]billing.PendingActionItem{}
		sources := map[billing.PendingActionSource]int{}
		for _, it := range pending.Items {
			kinds[it.Kind] = it
			sources[it.Source]++
			require.Contains(t, it.Blockers, billing.BlockerReadonly, "every held item must report writes_readonly blocker: %+v", it)
		}
		require.Contains(t, kinds, "subscription_collection")
		require.Contains(t, kinds, intents.TypeInvoiceCollection)
		require.Contains(t, kinds, intents.TypeProviderCancel)
		require.NotContains(t, kinds, "period_end_cancel", "period-end cancel must never enter billing.actions")
		var cancelActions int
		require.NoError(t, a.pool.QueryRow(t.Context(),
			"SELECT count(*) FROM "+pgx.Identifier{a.schema, "actions"}.Sanitize()+
				" WHERE merchant_id = $1 AND subscription_id = $2",
			a.alpha.MerchantID().UUID(), cancelSub.ID.UUID()).Scan(&cancelActions))
		require.Zero(t, cancelActions, "local period-end cancel must not create any billing.actions row")
		require.GreaterOrEqual(t, sources[billing.PendingActionSourceAction], 3, "staged provider writes must appear under ReadOnly")

		// Check direct indexed columns populated on staged charge.
		chg := kinds["subscription_collection"]
		require.Equal(t, billing.PendingActionCharge, chg.Category)
		require.NotNil(t, chg.CustomerID)
		require.NotNil(t, chg.SubscriptionID)
		require.NotNil(t, chg.Amount)
		require.NotNil(t, chg.Currency)
		require.True(t, chg.CanApprove)
		require.True(t, chg.CanDiscard, "unsubmitted staged charge must be discardable while held")
	})

	t.Run("PreApprove_under_ReadOnly_stays_parked_then_executes_only_approved_under_Limited", func(t *testing.T) {
		a, p := newNMIWorld(t)
		fleet := startFleet(t, a.world)

		subA := buyNMIEngine(t, a, p, a.aliceToken, "approve-a", "1111")
		subB := buyNMIEngine(t, a, p, a.bobToken, "approve-b", "2222")

		baselineSales := len(p.core.Sales())
		ro := ops.ProviderWritesReadOnly
		disarmed := false
		setMerchantControls(t, a, &ro, &disarmed, "readonly pre-approve test")

		a.clock.advanceTo(subA.CurrentPeriodEndsAt.Add(time.Hour))
		runRegistered(t, fleet, "openrails.billing_pass", 1)
		settleOperations(t, fleet)
		require.Equal(t, baselineSales, len(p.core.Sales()))

		pending := getPendingActionsHTTP(t, a, a.aliceToken)
		var idA, idB billing.ProviderOperationID
		for _, it := range pending.Items {
			if it.Kind != "subscription_collection" || it.SubscriptionID == nil {
				continue
			}
			opID, err := billing.ParseProviderOperationID(it.ID)
			require.NoError(t, err)
			if *it.SubscriptionID == subA.ID {
				idA = opID
			} else if *it.SubscriptionID == subB.ID {
				idB = opID
			}
		}
		require.False(t, idA.IsZero())
		require.False(t, idB.IsZero())

		// Pre-approve ONLY subA while still ReadOnly via SDK (or HTTP).
		res, err := a.alpha.Merchant().ApprovePendingActions(t.Context(), billing.ApprovePendingActionsParams{
			IDs:    []billing.ProviderOperationID{idA},
			Reason: "pre-approve alice only",
		})
		require.NoError(t, err)
		require.Equal(t, []billing.ProviderOperationID{idA}, res.Approved)
		require.Empty(t, res.Skipped)

		// INVIOLABLE GUARD: settle operations under ReadOnly -> STILL 0 provider writes!
		settleOperations(t, fleet)
		require.Equal(t, baselineSales, len(p.core.Sales()), "pre-approval under ReadOnly MUST NOT execute")
		rows := merchantIntents(t, a)
		require.Equal(t, "pending", rows[idA.UUID()].Status)
		require.NotNil(t, rows[idA.UUID()].ApprovedAt)

		// Now flip Writes -> Limited (still DestructiveArmed=false):
		// ONLY approved subA executes immediately; unapproved subB stays parked!
		lim := ops.ProviderWritesLimited
		setMerchantControls(t, a, &lim, nil, "lift readonly to limited")
		settleOperations(t, fleet)

		require.Equal(t, baselineSales+1, len(p.core.Sales()), "exactly one approved renewal must execute under Limited")
		rows = merchantIntents(t, a)
		require.Equal(t, "succeeded", rows[idA.UUID()].Status, "approved subA must succeed")
		require.Equal(t, "pending", rows[idB.UUID()].Status, "unapproved subB must remain parked under Limited")

		// Also verify destructive_confirmed clears disarmed for ONE destructive
		// external PSP write (NMI provider_cancel) under Limited without arming the merchant!
		subCancel, _ := importNMISchedule(t, a, p, catalog.Field[int]{}, nil)
		mctx := merchant.WithID(t.Context(), a.alpha.MerchantID())
		pspID := subCancel.PSPID.UUID()
		subCancelID := subCancel.ID.UUID()
		custCancelID := subCancel.CustomerID.UUID()
		nowAt := a.clock.Now()
		_, err = a.pool.Exec(t.Context(),
			"UPDATE "+pgx.Identifier{a.schema, "subscriptions"}.Sanitize()+
				" SET status = 'ended', canceled_at = $1, ended_at = $1, end_reason = 'dunning_exhausted', deletion_scheduled_at = $1 WHERE merchant_id = $2 AND id = $3",
			nowAt, a.alpha.MerchantID().UUID(), subCancelID)
		require.NoError(t, err)
		cancelRow, err := intents.NewStore(internalengine.Graph(a.engine).Runtime.DB).Enqueue(mctx, intents.EnqueueParams{
			MerchantID:     a.alpha.MerchantID().UUID(),
			Provider:       "nmi",
			IntentType:     intents.TypeProviderCancel,
			SubscriptionID: &subCancelID,
			CustomerID:     &custCancelID,
			PspID:          pspID,
			Payload:        intents.NMIDeletePayload{UserID: custCancelID.String(), RailSubscriptionID: *subCancel.RailSubscriptionID},
			IdempotencyKey: intents.NMIDeleteIdempotencyKey(subCancelID, pspID, *subCancel.RailSubscriptionID),
			NextAttemptAt:  nowAt,
			Origin:         intents.OriginSystem,
			OriginReason:   "test single-action destructive confirm",
		})
		require.NoError(t, err)
		settleOperations(t, fleet)
		require.Equal(t, "pending", merchantIntents(t, a)[cancelRow.ID].Status, "external NMI provider_cancel must park while disarmed")
		require.True(t, p.core.ScheduleLive(*subCancel.RailSubscriptionID), "disarmed NMI schedule must stay live")

		cancelOpID := billing.ProviderOperationID(cancelRow.ID)
		// Approve WITH DestructiveConfirmed=true -> records single-action destructive admission and deletes ONLY this schedule!
		destRes, err := a.alpha.Merchant().ApprovePendingActions(t.Context(), billing.ApprovePendingActionsParams{
			IDs:                  []billing.ProviderOperationID{cancelOpID},
			Reason:               "confirm single destructive provider cancel",
			DestructiveConfirmed: true,
		})
		require.NoError(t, err)
		require.Equal(t, []billing.ProviderOperationID{cancelOpID}, destRes.Approved)
		settleOperations(t, fleet)
		require.Equal(t, "succeeded", merchantIntents(t, a)[cancelRow.ID].Status, "destructive_confirmed external cancel must clear disarmed gate and execute")
		require.False(t, p.core.ScheduleLive(*subCancel.RailSubscriptionID), "approved NMI schedule delete must execute on NMI")
		require.False(t, destructiveArmed(t, a.world, a.alpha.MerchantID()), "merchant itself must remain disarmed")
	})

	t.Run("Discard_under_ReadOnly_suppresses_restaging_and_leaves_invoice_unwedged", func(t *testing.T) {
		a, p := newNMIWorld(t)
		fleet := startFleet(t, a.world)

		sub := buyNMIEngine(t, a, p, a.aliceToken, "discard-sub", "1111")

		// Seed a held customer notice job.
		noticeJob, err := fleet.Insert(t.Context(), notice.Args{
			MerchantID: a.alpha.MerchantID().UUID(),
			EventID:    "evt_discard_" + uuid.NewString(),
			ReadOnly:   true,
		}, &river.InsertOpts{ScheduledAt: a.clock.Now().Add(365 * 24 * time.Hour)})
		require.NoError(t, err)

		ro := ops.ProviderWritesReadOnly
		disarmed := false
		setMerchantControls(t, a, &ro, &disarmed, "discard under readonly")

		a.clock.advanceTo(sub.CurrentPeriodEndsAt.Add(time.Hour))
		runRegistered(t, fleet, "openrails.billing_pass", 1)
		settleOperations(t, fleet)

		pending := getPendingActionsHTTP(t, a, a.aliceToken)
		var chargeID string
		for _, it := range pending.Items {
			if it.Kind == "subscription_collection" && it.SubscriptionID != nil && *it.SubscriptionID == sub.ID {
				chargeID = it.ID
			}
		}
		require.NotEmpty(t, chargeID)

		// Discard the staged charge while ReadOnly!
		discRes, err := a.alpha.Merchant().DiscardPendingActions(t.Context(), billing.DiscardPendingActionsParams{
			Items: []billing.PendingActionRef{
				{ID: chargeID, Source: billing.PendingActionSourceAction},
			},
			Reason: "operator discarded before opening controls",
		})
		require.NoError(t, err)
		require.Len(t, discRes.Discarded, 1)
		require.Empty(t, discRes.Skipped)

		// Verify DB status: action='discarded'.
		opID, err := billing.ParseProviderOperationID(chargeID)
		require.NoError(t, err)
		require.Equal(t, "discarded", merchantIntents(t, a)[opID.UUID()].Status)
		_ = noticeJob

		// Run billing pass AGAIN — discarded charge MUST NOT be re-staged!
		runRegistered(t, fleet, "openrails.billing_pass", 1)
		settleOperations(t, fleet)

		pendingAfter := getPendingActionsHTTP(t, a, a.aliceToken)
		for _, it := range pendingAfter.Items {
			require.NotEqual(t, "subscription_collection", it.Kind, "discarded renewal must NOT be re-staged on subsequent billing pass")
		}

		// Verify zero live bound collection actions and no wedged invoice!
		var boundCount int
		require.NoError(t, a.pool.QueryRow(t.Context(),
			"SELECT count(*) FROM "+pgx.Identifier{a.schema, "actions"}.Sanitize()+
				" WHERE merchant_id = $1 AND collection_bound_at IS NOT NULL AND status IN ('pending', 'in_flight', 'unknown_needs_verify', 'failed_retryable')", a.alpha.MerchantID().UUID()).Scan(&boundCount))
		require.Equal(t, 0, boundCount)
	})

	t.Run("OR-J16-S223/a-discarded-past-due-retry-stalls-with-access-kept-and-staff-charge-it-from-now", func(t *testing.T) {
		a, p, sub := nmiEngineMembership(t)
		p.core.SetDecline("4242", "202")
		row := executeEngineRenewal(t, a, sub)
		require.Equal(t, intents.StatusFailedTerminal, row.Status)
		current := subscriptionState(t, a, sub.ID, "past_due")
		require.NotNil(t, current.Dunning)
		require.NotNil(t, current.Dunning.NextRetryAt)
		p.core.SetDecline("4242", "")
		fleet := quietFleet(t, a.world)
		charges := len(p.charges())
		stageAndDiscardRenewal(t, a, fleet, sub, *current.Dunning.NextRetryAt)

		open := incidentsOf(t, a.alpha, incidents.RenewalStalled, incidents.RenewalDiscarded, "")
		require.Len(t, open, 1)
		itemKey := incidents.RenewalPeriodKey(sub.ID.UUID(), *sub.CurrentPeriodEndsAt)
		items, err := invoke[*billing.ListPage[billing.IncidentItem]](t.Context(), a.alpha, "ListIncidentItems", open[0].ID, billing.IncidentItemListParams{})
		require.NoError(t, err)
		require.Len(t, items.Items, 1)
		require.Equal(t, itemKey, items.Items[0].Key)
		require.Contains(t, items.Items[0].Actions, string(incidents.ActionChargeFromNow))
		require.Contains(t, items.Items[0].Actions, string(incidents.ActionEndSubscription))
		current = subscriptionState(t, a, sub.ID, "past_due")
		require.NotNil(t, current.Dunning)
		require.Nil(t, current.Dunning.NextRetryAt)
		require.True(t, entitled(t, a.alpha, sub.CustomerID, "nmi:engine"))

		rt := internalengine.Graph(a.engine).Runtime
		require.NoError(t, rt.DB.RunInMerchantConn(merchant.WithID(t.Context(), a.alpha.MerchantID()), func(ctx context.Context) error {
			_, err := rt.SubscriptionLifecycleService.ReprojectAndSync(ctx, nil, sub.ID.UUID(), a.clock.Now(), subscriptions.ReprojectOptions{})
			return err
		}))
		require.Nil(t, subscriptionState(t, a, sub.ID, "past_due").Dunning.NextRetryAt, "replaying the decline keeps the discarded retry cleared")

		for _, days := range []int{1, 9, 30} {
			a.clock.Advance(time.Duration(days) * 24 * time.Hour)
			runRegistered(t, fleet, "openrails.billing_pass", 1)
			settleOperations(t, fleet)
			runRegistered(t, fleet, "openrails.merchant_health", 1)
			subscriptionState(t, a, sub.ID, "past_due")
			require.True(t, entitled(t, a.alpha, sub.CustomerID, "nmi:engine"))
		}
		stillOpen := incidentsOf(t, a.alpha, incidents.RenewalStalled, incidents.RenewalDiscarded, "")
		require.Len(t, stillOpen, 1)
		require.Equal(t, open[0].ID, stillOpen[0].ID)
		require.Equal(t, []string{itemKey}, incidentItems(t, a.alpha, open[0].ID))
		require.Empty(t, incidentsOf(t, a.alpha, incidents.RenewalStalled, incidents.RenewalHeld, ""))
		require.Len(t, p.charges(), charges)

		approved := approvedSales(p, "4242")
		staff := consoleStaff(t, a, "renewal-recovery", billing.MerchantConfigManage, billing.MerchantCustomerManage)
		status, raw := actOn(t, a, staff, open[0].ID, incidents.ActionChargeFromNow, billing.IncidentActionParams{Reason: "resume billing from today", Expect: ptr(1)})
		require.Equal(t, http.StatusOK, status, string(raw))
		runRegistered(t, fleet, "openrails.billing_pass", 1)
		settleOperations(t, fleet)
		subscriptionState(t, a, sub.ID, "active")
		require.Len(t, p.charges(), charges+1)
		require.Equal(t, approved+1, approvedSales(p, "4242"))
		require.True(t, entitled(t, a.alpha, sub.CustomerID, "nmi:engine"))
		require.Empty(t, incidentItems(t, a.alpha, open[0].ID))
		require.Empty(t, incidentsOf(t, a.alpha, incidents.RenewalStalled, incidents.RenewalDiscarded, ""))
	})

	t.Run("OR-J16-S224/a-discarded-past-due-retry-under-suspend-stalls-without-access-and-staff-end-it", func(t *testing.T) {
		a, p, sub := nmiEngineMembership(t, func(w *world) {
			m := cfgMerchant(w.cfg, "alpha")
			m.MerchantSettings.DunningPolicy = &billing.DunningPolicy{AccessDuringDunning: billing.DunningAccessSuspend}
			setCfgMerchant(&w.cfg, "alpha", m)
		})
		p.core.SetDecline("4242", "202")
		row := executeEngineRenewal(t, a, sub)
		require.Equal(t, intents.StatusFailedTerminal, row.Status)
		current := subscriptionState(t, a, sub.ID, "past_due")
		require.NotNil(t, current.Dunning)
		require.NotNil(t, current.Dunning.NextRetryAt)
		p.core.SetDecline("4242", "")
		fleet := quietFleet(t, a.world)
		charges := len(p.charges())
		stageAndDiscardRenewal(t, a, fleet, sub, *current.Dunning.NextRetryAt)

		open := incidentsOf(t, a.alpha, incidents.RenewalStalled, incidents.RenewalDiscarded, "")
		require.Len(t, open, 1)
		require.Equal(t, []string{incidents.RenewalPeriodKey(sub.ID.UUID(), *sub.CurrentPeriodEndsAt)}, incidentItems(t, a.alpha, open[0].ID))
		current = subscriptionState(t, a, sub.ID, "past_due")
		require.NotNil(t, current.Dunning)
		require.Nil(t, current.Dunning.NextRetryAt)
		require.False(t, entitled(t, a.alpha, sub.CustomerID, "nmi:engine"))

		staff := consoleStaff(t, a, "renewal-recovery", billing.MerchantConfigManage, billing.MerchantCustomerManage)
		status, raw := actOn(t, a, staff, open[0].ID, incidents.ActionEndSubscription, billing.IncidentActionParams{Reason: "end the stalled membership", Expect: ptr(1)})
		require.Equal(t, http.StatusOK, status, string(raw))
		subscriptionState(t, a, sub.ID, "ended")
		require.False(t, entitled(t, a.alpha, sub.CustomerID, "nmi:engine"))
		require.Empty(t, incidentItems(t, a.alpha, open[0].ID))
		require.Empty(t, incidentsOf(t, a.alpha, incidents.RenewalStalled, incidents.RenewalDiscarded, ""))
		require.Len(t, p.charges(), charges)
	})

	t.Run("OR-J16-S225/a-discarded-first-renewal-raises-one-stalled-item-and-staff-can-restart-billing", func(t *testing.T) {
		a, _, sub := nmiEngineMembership(t)
		expiry := sub.CurrentPeriodEndsAt.Add(12 * time.Hour)
		credits, err := a.alpha.Customers().Credit(t.Context(), []billing.CreateCreditGrantParams{{
			CustomerID: sub.CustomerID, Currency: "USD", Amount: decUSD(4_000_000),
			Source: "critical", SourceID: "staged-renewal-credit", ExpiresAt: &expiry,
		}})
		require.NoError(t, err)
		require.Len(t, credits, 1)
		fleet := quietFleet(t, a.world)
		stageAndDiscardRenewal(t, a, fleet, sub, sub.CurrentPeriodEndsAt.Add(time.Hour))
		invoice := renewalInvoice(t, a, sub.ID, *sub.CurrentPeriodEndsAt)
		same(t, decUSD(4_000_000), invoice.CreditedAmount)

		open := incidentsOf(t, a.alpha, incidents.RenewalStalled, incidents.RenewalDiscarded, "")
		require.Len(t, open, 1)
		require.Equal(t, []string{incidents.RenewalPeriodKey(sub.ID.UUID(), *sub.CurrentPeriodEndsAt)}, incidentItems(t, a.alpha, open[0].ID))
		a.clock.Advance(25 * time.Hour)
		runRegistered(t, fleet, "openrails.merchant_health", 1)
		require.Empty(t, incidentsOf(t, a.alpha, incidents.RenewalStalled, incidents.RenewalHeld, ""))
		subscriptionState(t, a, sub.ID, "active")

		staff := consoleStaff(t, a, "renewal-recovery", billing.MerchantConfigManage, billing.MerchantCustomerManage)
		now := a.clock.Now()
		status, raw := actOn(t, a, staff, open[0].ID, incidents.ActionChargeFromNow, billing.IncidentActionParams{Reason: "resume billing from today", Expect: ptr(1)})
		require.Equal(t, http.StatusOK, status, string(raw))
		runRegistered(t, fleet, "openrails.billing_pass", 1)
		settleOperations(t, fleet)
		current := subscriptionState(t, a, sub.ID, "active")
		sameInstant(t, now, *current.CurrentPeriodStartsAt)
		require.Empty(t, incidentItems(t, a.alpha, open[0].ID))
		require.Empty(t, incidentsOf(t, a.alpha, incidents.RenewalStalled, incidents.RenewalDiscarded, ""))

		grants, err := invoke[*billing.ListPage[billing.CreditGrant]](t.Context(), a.alpha, "ListCreditGrants", billing.CreditGrantListParams{
			CustomerID: sub.CustomerID, Currency: "USD",
		})
		require.NoError(t, err)
		require.Len(t, grants.Items, 2)
		for _, grant := range grants.Items {
			same(t, decUSD(0), grant.RemainingAmount)
			require.NotNil(t, grant.ExpiresAt)
			sameInstant(t, expiry, *grant.ExpiresAt)
		}
	})

	t.Run("OR-J16-S227/a-discarded-nmi-schedule-retry-clears-when-the-provider-bills-the-next-period", func(t *testing.T) {
		n := newResumedEnds(t)
		n.card("202")
		n.a.clock.advanceTo(n.due.Add(25 * time.Hour))
		require.NotEmpty(t, n.p.core.RunDue())
		require.NoError(t, n.p.persist(t.Context()))

		limited := ops.ProviderWritesLimited
		setMerchantControls(t, n.a, &limited, nil, "hold the dunning retry")
		fleet := quietFleet(t, n.a.world)
		runRegistered(t, fleet, "openrails.billing_pass", 1)
		declined := subscriptionState(t, n.a, n.sub.ID, "past_due")
		require.NotNil(t, declined.Dunning)
		require.NotNil(t, declined.Dunning.NextRetryAt)
		if declined.Dunning.NextRetryAt.After(n.a.clock.Now()) {
			n.a.clock.advanceTo(declined.Dunning.NextRetryAt.Add(time.Minute))
		}
		runRegistered(t, fleet, "openrails.billing_pass", 1)
		settleOperations(t, fleet)

		charges := len(n.p.charges())
		sales := len(n.p.core.Sales())
		pending := getPendingActionsHTTP(t, n.a, n.a.aliceToken)
		var rebillID string
		for _, item := range pending.Items {
			if item.Kind == "manual_rebill" && item.SubscriptionID != nil && *item.SubscriptionID == n.sub.ID {
				rebillID = item.ID
				break
			}
		}
		require.NotEmpty(t, rebillID)
		result, err := n.a.alpha.Merchant().DiscardPendingActions(t.Context(), billing.DiscardPendingActionsParams{
			Items:  []billing.PendingActionRef{{ID: rebillID, Source: billing.PendingActionSourceAction}},
			Reason: "operator discarded the renewal charge",
		})
		require.NoError(t, err)
		require.Len(t, result.Discarded, 1)
		full := ops.ProviderWritesFull
		setMerchantControls(t, n.a, &full, nil, "lift the hold")

		open := incidentsOf(t, n.a.alpha, incidents.RenewalStalled, incidents.RenewalDiscarded, "")
		require.Len(t, open, 1)
		require.Equal(t, []string{incidents.RenewalPeriodKey(n.sub.ID.UUID(), *declined.CurrentPeriodEndsAt)}, incidentItems(t, n.a.alpha, open[0].ID))
		current := subscriptionState(t, n.a, n.sub.ID, "past_due")
		require.NotNil(t, current.Dunning)
		require.Nil(t, current.Dunning.NextRetryAt)

		n.a.clock.Advance(3 * 24 * time.Hour)
		runRegistered(t, fleet, "openrails.billing_pass", 1)
		settleOperations(t, fleet)
		subscriptionState(t, n.a, n.sub.ID, "past_due")
		require.Len(t, n.p.charges(), charges)
		require.Len(t, n.p.core.Sales(), sales)

		require.True(t, n.p.core.ScheduleLive(n.schedule))
		n.card("")
		n.a.clock.advanceTo(n.p.core.Schedule(n.schedule).NextBilling)
		require.NotEmpty(t, n.p.core.RunDue())
		require.NoError(t, n.p.persist(t.Context()))
		convergeNMISubscription(t, n.a, fleet, n.sub)
		paid := subscriptionState(t, n.a, n.sub.ID, "active")
		require.True(t, paid.CurrentPeriodEndsAt.After(*declined.CurrentPeriodEndsAt))
		require.Empty(t, incidentItems(t, n.a.alpha, open[0].ID))
		require.Empty(t, incidentsOf(t, n.a.alpha, incidents.RenewalStalled, incidents.RenewalDiscarded, ""))
	})

	t.Run("CheckRelevance_supersedes_when_live_state_moves_before_firing", func(t *testing.T) {
		a, p := newNMIWorld(t)
		fleet := startFleet(t, a.world)

		subRenew := buyNMIEngine(t, a, p, a.aliceToken, "rel-renew", "1111")
		subCancel, _ := importNMISchedule(t, a, p, catalog.Field[int]{}, nil)

		baselineSales := len(p.core.Sales())
		ro := ops.ProviderWritesReadOnly
		disarmed := false
		setMerchantControls(t, a, &ro, &disarmed, "stage before state moves")

		// Stage an external NMI provider_cancel for subCancel while ReadOnly.
		mctx := merchant.WithID(t.Context(), a.alpha.MerchantID())
		pspID := subCancel.PSPID.UUID()
		subCancelID := subCancel.ID.UUID()
		custCancelID := subCancel.CustomerID.UUID()
		nowAt := a.clock.Now()
		_, err := a.pool.Exec(t.Context(),
			"UPDATE "+pgx.Identifier{a.schema, "subscriptions"}.Sanitize()+
				" SET status = 'ended', canceled_at = $1, ended_at = $1, end_reason = 'dunning_exhausted', deletion_scheduled_at = $1 WHERE merchant_id = $2 AND id = $3",
			nowAt, a.alpha.MerchantID().UUID(), subCancelID)
		require.NoError(t, err)
		stagedCancel, err := intents.NewStore(internalengine.Graph(a.engine).Runtime.DB).Enqueue(mctx, intents.EnqueueParams{
			MerchantID:     a.alpha.MerchantID().UUID(),
			Provider:       "nmi",
			IntentType:     intents.TypeProviderCancel,
			SubscriptionID: &subCancelID,
			CustomerID:     &custCancelID,
			PspID:          pspID,
			Payload:        intents.NMIDeletePayload{UserID: custCancelID.String(), RailSubscriptionID: *subCancel.RailSubscriptionID},
			IdempotencyKey: intents.NMIDeleteIdempotencyKey(subCancelID, pspID, *subCancel.RailSubscriptionID),
			NextAttemptAt:  nowAt,
			Origin:         intents.OriginSystem,
			OriginReason:   "staged external cancel before resume",
		})
		require.NoError(t, err)

		a.clock.advanceTo(subRenew.CurrentPeriodEndsAt.Add(time.Hour))
		runRegistered(t, fleet, "openrails.billing_pass", 1)
		settleOperations(t, fleet)

		pending := getPendingActionsHTTP(t, a, a.aliceToken)
		var renewActionID, cancelActionID uuid.UUID
		for _, it := range pending.Items {
			opID, err := billing.ParseProviderOperationID(it.ID)
			require.NoError(t, err)
			if it.Kind == "subscription_collection" && it.SubscriptionID != nil && *it.SubscriptionID == subRenew.ID {
				renewActionID = opID.UUID()
			}
			if it.Kind == intents.TypeProviderCancel && it.SubscriptionID != nil && *it.SubscriptionID == subCancel.ID {
				cancelActionID = opID.UUID()
			}
		}
		require.NotEqual(t, uuid.Nil, renewActionID)
		require.Equal(t, stagedCancel.ID, cancelActionID)

		// Live state moves BEFORE opening controls:
		// 1. Alice's subscription is canceled -> staged renewal charge is no longer relevant!
		_, err = a.pool.Exec(t.Context(),
			"UPDATE "+pgx.Identifier{a.schema, "subscriptions"}.Sanitize()+
				" SET status = 'ended', canceled_at = $1, ended_at = $1, end_reason = 'user' WHERE merchant_id = $2 AND id = $3",
			a.clock.Now(), a.alpha.MerchantID().UUID(), subRenew.ID.UUID())
		require.NoError(t, err)
		// 2. subCancel is resumed -> staged NMI provider_cancel is no longer relevant!
		_, err = a.pool.Exec(t.Context(),
			"UPDATE "+pgx.Identifier{a.schema, "subscriptions"}.Sanitize()+
				" SET status = 'active', canceled_at = NULL, ended_at = NULL, end_reason = NULL, deletion_scheduled_at = NULL WHERE merchant_id = $1 AND id = $2",
			a.alpha.MerchantID().UUID(), subCancelID)
		require.NoError(t, err)

		// Now open controls fully — CheckRelevance MUST supersede both with ZERO charges and ZERO NMI deletes!
		full := ops.ProviderWritesFull
		armed := true
		setMerchantControls(t, a, &full, &armed, "open controls after live state moved")
		settleOperations(t, fleet)

		require.Equal(t, baselineSales, len(p.core.Sales()), "CheckRelevance must prevent charging canceled subscription")
		require.True(t, p.core.ScheduleLive(*subCancel.RailSubscriptionID), "CheckRelevance must prevent deleting resumed subscription schedule")
		rows := merchantIntents(t, a)
		require.Equal(t, "superseded", rows[renewActionID].Status, "staged renewal must self-cancel as superseded")
		require.Equal(t, "superseded", rows[cancelActionID].Status, "staged provider_cancel must self-cancel as superseded")

		resumedSub, err := a.alpha.Subscriptions().Get(t.Context(), subCancel.ID)
		require.NoError(t, err)
		require.Equal(t, billing.SubscriptionActive, resumedSub.Status, "resumed subscription must stay active")
	})

	t.Run("Full_drain_executes_staged_charges_and_local_ends", func(t *testing.T) {
		a, p := newNMIWorld(t)
		fleet := startFleet(t, a.world)

		subRenew := buyNMIEngine(t, a, p, a.aliceToken, "drain-renew", "1111")
		subCancel := buyNMIEngine(t, a, p, a.bobToken, "drain-cancel", "2222")
		status, raw := a.request(t, http.MethodPost, "/v1/me/subscriptions/"+subCancel.ID.String()+"/cancel", a.bobToken, map[string]any{})
		require.Equal(t, http.StatusOK, status, string(raw))

		baselineSales := len(p.core.Sales())
		ro := ops.ProviderWritesReadOnly
		disarmed := false
		setMerchantControls(t, a, &ro, &disarmed, "stage for full drain")

		a.clock.advanceTo(subRenew.CurrentPeriodEndsAt.Add(time.Hour))
		runRegistered(t, fleet, "openrails.billing_pass", 1)
		settleOperations(t, fleet)
		require.Equal(t, baselineSales, len(p.core.Sales()))
		// Local period-end cancel already finalized directly under ReadOnly!
		bobSub, err := a.alpha.Subscriptions().Get(t.Context(), subCancel.ID)
		require.NoError(t, err)
		require.Equal(t, billing.SubscriptionEnded, bobSub.Status, "period-end cancel executes directly under ReadOnly")

		// Flip to Full + DestructiveArmed: staged external renewal charge drains cleanly!
		full := ops.ProviderWritesFull
		armed := true
		setMerchantControls(t, a, &full, &armed, "open controls for full drain")
		settleOperations(t, fleet)

		require.Equal(t, baselineSales+1, len(p.core.Sales()), "staged renewal must charge when controls open")
		var paidRenewalInv int
		require.NoError(t, a.pool.QueryRow(t.Context(),
			"SELECT count(*) FROM "+pgx.Identifier{a.schema, "invoices"}.Sanitize()+
				" WHERE merchant_id = $1 AND subscription_id = $2 AND origin = 'subscription' AND subscription_bill_kind = 'renewal' AND status = 'paid'",
			a.alpha.MerchantID().UUID(), subRenew.ID.UUID()).Scan(&paidRenewalInv))
		require.Equal(t, 1, paidRenewalInv, "deferred renewal invoice must be opened and settled atomically when Execute runs")

		// Pending actions queue is now empty!
		pending := getPendingActionsHTTP(t, a, a.aliceToken)
		require.Empty(t, pending.Items, "all staged actions must have drained cleanly")
	})

	t.Run("Review_regressions_discard_destructive_credit_note_validation_and_oracle", func(t *testing.T) {
		a, p := newNMIWorld(t)
		fleet := startFleet(t, a.world)

		sub := buyNMIEngine(t, a, p, a.aliceToken, "reg-sub", "1111")

		// Create an open merchant invoice for $10 due for automatic collection.
		prod, err := invoke[*billing.Product](t.Context(), a.alpha, "CreateProduct", billing.CreateProductParams{Key: "reg-inv", DisplayName: "Reg Inv", Ownership: catalog.OwnershipConsumable, Entitlements: []string{"reg-inv:ok"}})
		require.NoError(t, err)
		price, err := invoke[*billing.Price](t.Context(), a.alpha, "CreatePrice", billing.CreatePriceParams{ProductID: prod.ID, Key: "reg-inv", Currency: "USD", Kind: "fixed", FixedPriceTerms: &billing.FixedPriceTerms{UnitAmount: decUSD(10_000_000)}})
		require.NoError(t, err)
		inv, err := a.alpha.Invoices().Create(t.Context(), billing.CreateInvoiceParams{
			CustomerID: sub.CustomerID,
			Lines:      []billing.LineParams{{PriceID: price.ID}},
		}, openrails.WithIdempotencyKey("reg-inv-1"))
		require.NoError(t, err)
		_, err = a.pool.Exec(t.Context(),
			"UPDATE "+pgx.Identifier{a.schema, "invoices"}.Sanitize()+
				" SET origin = 'merchant', collection_owner = 'engine', collection_method = 'charge_automatically', dunning_declines = 0, dunning_transient_declines = 0, next_collection_attempt_at = $1 WHERE merchant_id = $2 AND id = $3",
			a.clock.Now().Add(-time.Minute), a.alpha.MerchantID().UUID(), inv.ID.UUID())
		require.NoError(t, err)

		baselineSales := len(p.core.Sales())
		ro := ops.ProviderWritesReadOnly
		disarmed := false
		setMerchantControls(t, a, &ro, &disarmed, "review regressions readonly")

		// Stage a $10 invoice_collection and a destructive external NMI provider_cancel under ReadOnly.
		runRegistered(t, fleet, "openrails.usage_invoices", 1)
		mctx := merchant.WithID(t.Context(), a.alpha.MerchantID())
		pspID := onlyPSP(t, a.alpha).UUID()
		custID := sub.CustomerID.UUID()
		subID := sub.ID.UUID()
		endRow, err := intents.NewStore(internalengine.Graph(a.engine).Runtime.DB).Enqueue(mctx, intents.EnqueueParams{
			MerchantID:     a.alpha.MerchantID().UUID(),
			Provider:       "nmi",
			IntentType:     intents.TypeProviderCancel,
			SubscriptionID: &subID,
			CustomerID:     &custID,
			PspID:          pspID,
			Payload:        intents.NMIDeletePayload{RailSubscriptionID: "sched-reg-discard"},
			IdempotencyKey: "reg-nmi-cancel-discard",
			NextAttemptAt:  a.clock.Now(),
			Origin:         intents.OriginSystem,
			OriginReason:   "pre-approved destructive discard test",
		})
		require.NoError(t, err)
		settleOperations(t, fleet)

		// B1: Pre-approve destructive external provider_cancel WITH destructive_confirmed=true under ReadOnly,
		// then discard it under ReadOnly — must NOT 500 and must finish destructive_action as no_effect!
		endOpID := billing.ProviderOperationID(endRow.ID)
		appRes, err := a.alpha.Merchant().ApprovePendingActions(t.Context(), billing.ApprovePendingActionsParams{
			IDs:                  []billing.ProviderOperationID{endOpID},
			Reason:               "pre-approve destructive under readonly",
			DestructiveConfirmed: true,
		})
		require.NoError(t, err)
		require.Equal(t, []billing.ProviderOperationID{endOpID}, appRes.Approved)

		var daID uuid.UUID
		require.NoError(t, a.pool.QueryRow(t.Context(),
			"SELECT destructive_action_id FROM "+pgx.Identifier{a.schema, "actions"}.Sanitize()+" WHERE id = $1", endRow.ID).Scan(&daID))
		require.NotEqual(t, uuid.Nil, daID)

		// M2: PAN and NUL bytes in reason must be rejected with 400 invalid_param.
		_, err = a.alpha.Merchant().DiscardPendingActions(t.Context(), billing.DiscardPendingActionsParams{
			IDs:    []string{endOpID.String()},
			Source: billing.PendingActionSourceAction,
			Reason: "card 4111111111111111 leaked",
		})
		require.Error(t, err)
		_, err = a.alpha.Merchant().DiscardPendingActions(t.Context(), billing.DiscardPendingActionsParams{
			IDs:    []string{endOpID.String()},
			Source: billing.PendingActionSourceAction,
			Reason: "bad\x00reason",
		})
		require.Error(t, err)

		// H3: Batch containing one valid action ID + one malformed action ID must fail validation
		// BEFORE mutating the valid action!
		_, err = a.alpha.Merchant().DiscardPendingActions(t.Context(), billing.DiscardPendingActionsParams{
			Items: []billing.PendingActionRef{
				{ID: endOpID.String(), Source: billing.PendingActionSourceAction},
				{ID: "not-a-valid-action-id", Source: billing.PendingActionSourceAction},
			},
			Reason: "mixed batch validation check",
		})
		require.Error(t, err)
		require.Equal(t, "pending", merchantIntents(t, a)[endRow.ID].Status, "failed batch validation must leave valid action untouched")

		// Now cleanly discard the pre-approved destructive action under ReadOnly (B1)!
		discRes, err := a.alpha.Merchant().DiscardPendingActions(t.Context(), billing.DiscardPendingActionsParams{
			IDs:    []string{endOpID.String()},
			Source: billing.PendingActionSourceAction,
			Reason: "discard pre-approved destructive action",
		})
		require.NoError(t, err)
		require.Len(t, discRes.Discarded, 1)
		require.Equal(t, "discarded", merchantIntents(t, a)[endRow.ID].Status)
		var daState string
		require.NoError(t, a.pool.QueryRow(t.Context(),
			"SELECT state FROM "+pgx.Identifier{a.schema, "destructive_actions"}.Sanitize()+" WHERE id = $1", daID).Scan(&daState))
		require.Equal(t, "no_effect", daState, "discarded destructive action must release admission as no_effect")

		// M1: Discarding another merchant's action must return the exact same neutral skip reason
		// as a nonexistent action ID (zero cross-tenant existence oracle).
		otherActionID := billing.ProviderOperationID(uuid.New())
		nonexistentID := billing.ProviderOperationID(uuid.New())
		oracleRes, err := a.alpha.Merchant().DiscardPendingActions(t.Context(), billing.DiscardPendingActionsParams{
			Items: []billing.PendingActionRef{
				{ID: otherActionID.String(), Source: billing.PendingActionSourceAction},
				{ID: nonexistentID.String(), Source: billing.PendingActionSourceAction},
			},
			Reason: "cross-tenant oracle check",
		})
		require.NoError(t, err)
		require.Empty(t, oracleRes.Discarded)
		require.Len(t, oracleRes.Skipped, 2)
		require.Equal(t, oracleRes.Skipped[0].Reason, oracleRes.Skipped[1].Reason, "cross-tenant and nonexistent action IDs must return identical skip reason")

		// B4: Apply a $4 partial credit (reducing collectible from $10 to $6) while the $10 invoice_collection
		// is held under ReadOnly, then open controls — CheckRelevance must supersede the stale $10 action
		// and NEVER charge the full $10!
		var stagedInvActionID uuid.UUID
		for _, it := range getPendingActionsHTTP(t, a, a.aliceToken).Items {
			if it.Kind == intents.TypeInvoiceCollection {
				opID, perr := billing.ParseProviderOperationID(it.ID)
				require.NoError(t, perr)
				stagedInvActionID = opID.UUID()
			}
		}
		require.NotEqual(t, uuid.Nil, stagedInvActionID)

		_, err = a.pool.Exec(t.Context(),
			"UPDATE "+pgx.Identifier{a.schema, "invoices"}.Sanitize()+
				" SET credited_amount = 4000000 WHERE merchant_id = $1 AND id = $2",
			a.alpha.MerchantID().UUID(), inv.ID.UUID())
		require.NoError(t, err)

		full := ops.ProviderWritesFull
		armed := true
		setMerchantControls(t, a, &full, &armed, "open controls after credit note reduced collectible")
		settleOperations(t, fleet)

		require.Equal(t, "superseded", merchantIntents(t, a)[stagedInvActionID].Status, "stale $10 invoice_collection must self-cancel when credited_amount reduces collectible")
		for _, sale := range p.core.Sales()[baselineSales:] {
			require.NotEqual(t, "10.00", sale.Amount, "must NEVER charge stale pre-credit $10.00 amount")
		}
	})

	t.Run("ReadOnly_and_disarmed_ends_unpaid_past_cutoff_locally_and_holds_only_provider_cancel", func(t *testing.T) {
		n := newResumedEnds(t)
		n.pause(t, 27, "202") // last paid >6 months ago; NMI schedule is still alive at NMI

		// Flip merchant to ReadOnly + DestructiveDisarmed BEFORE reading from NMI.
		ro := ops.ProviderWritesReadOnly
		disarmed := false
		setMerchantControls(t, n.a, &ro, &disarmed, "readonly disarmed cutoff check")

		// Request a provider read of the overdue NMI schedule while readonly + disarmed.
		_, err := invoke[*billing.ProviderReadRequest](t.Context(), n.a.alpha, "CreateProviderRead", billing.CreateProviderReadParams{
			PSP:           onlyPSP(t, n.a.alpha),
			Subscriptions: []billing.SubscriptionID{n.sub.ID},
		})
		require.NoError(t, err)
		verifier := worldVerifier(n.a.world)
		drainReads(t, verifier, n.a.alpha.MerchantID(), onlyPSP(t, n.a.alpha).UUID())

		// Local subscription ending + access revocation execute immediately under
		// writes=readonly and destructive_armed=false.
		ended := subscriptionState(t, n.a, n.sub.ID, "ended")
		require.Equal(t, billing.EndReasonUnpaidCutoff, *ended.EndReason)
		require.Equal(t, "unpaid_past_resume_cutoff", cancelReason(t, n.a.world, n.a.alpha.MerchantID().UUID(), n.sub.ID.UUID()))
		require.False(t, entitled(t, n.a.alpha, n.sub.CustomerID, "nmi:member"), "local access must be revoked immediately")

		// External NMI schedule delete is staged in billing.actions and strictly
		// held by writes=readonly + destructive_armed=false (zero NMI mutations).
		fleet := startFleet(t, n.a.world)
		settleOperations(t, fleet)
		require.True(t, n.p.core.ScheduleLive(n.schedule), "NMI schedule must remain untouched while readonly and disarmed")
		require.Empty(t, n.p.charges(), "zero charges emitted under readonly")

		pending := getPendingActionsHTTP(t, n.a, n.a.aliceToken)
		var cancelItems []billing.PendingActionItem
		for _, it := range pending.Items {
			require.NotEqual(t, "subscription_end", it.Kind, "no local subscription_end may clutter Pending Actions")
			if it.Kind == intents.TypeProviderCancel {
				cancelItems = append(cancelItems, it)
			}
		}
		require.Len(t, cancelItems, 1, "exactly one external provider_cancel waits in Pending Actions")
		require.Contains(t, cancelItems[0].Blockers, billing.BlockerReadonly)
		require.Contains(t, cancelItems[0].Blockers, billing.BlockerDestructiveDisarmed)
	})

	t.Run("ReadOnly_stages_manual_rebill_and_drains_cleanly_on_full", func(t *testing.T) {
		n := newResumedEnds(t)
		// NMI declines the renewal so OpenRails sees a real missed/declined cycle.
		n.card("202")
		n.a.clock.advanceTo(n.due.Add(25 * time.Hour))
		require.NotEmpty(t, n.p.core.RunDue())
		require.NoError(t, n.p.persist(t.Context()))

		// Flip merchant to ReadOnly + DestructiveDisarmed BEFORE running billing_pass.
		ro := ops.ProviderWritesReadOnly
		disarmed := false
		setMerchantControls(t, n.a, &ro, &disarmed, "pure outbox manual_rebill readonly test")
		baselineSales := len(n.p.core.Sales())

		fleet := startFleet(t, n.a.world)
		runRegistered(t, fleet, "openrails.billing_pass", 1)
		declined := subscriptionState(t, n.a, n.sub.ID, "past_due")
		require.NotNil(t, declined.Dunning)
		require.NotNil(t, declined.Dunning.NextRetryAt)
		if declined.Dunning.NextRetryAt.After(n.a.clock.Now()) {
			n.a.clock.advanceTo(declined.Dunning.NextRetryAt.Add(time.Minute))
		}
		runRegistered(t, fleet, "openrails.billing_pass", 1)
		settleOperations(t, fleet)

		// Pure outbox (#1761): manual_rebill IS staged under ReadOnly, visible in
		// Pending Actions with writes_readonly blocker, with ZERO external NMI charges.
		require.Equal(t, baselineSales, len(n.p.core.Sales()), "ReadOnly must emit zero NMI charges")
		require.Empty(t, n.p.charges(), "ReadOnly must emit zero manual rebill charges")
		pending := getPendingActionsHTTP(t, n.a, n.a.aliceToken)
		var rebillItem *billing.PendingActionItem
		for i := range pending.Items {
			if pending.Items[i].Kind == "manual_rebill" && pending.Items[i].SubscriptionID != nil && *pending.Items[i].SubscriptionID == n.sub.ID {
				rebillItem = &pending.Items[i]
				break
			}
		}
		require.NotNil(t, rebillItem, "manual_rebill must be staged and visible in Pending Actions under ReadOnly")
		require.Contains(t, rebillItem.Blockers, billing.BlockerReadonly)

		// Raising to Limited still holds system-origin manual_rebill parked with zero charges.
		lim := ops.ProviderWritesLimited
		setMerchantControls(t, n.a, &lim, nil, "pure outbox limited hold check")
		settleOperations(t, fleet)
		require.Equal(t, baselineSales, len(n.p.core.Sales()), "Limited must still hold system manual_rebill parked")

		// Fixing the card and raising to Full drains the staged manual_rebill cleanly.
		n.card("")
		full := ops.ProviderWritesFull
		setMerchantControls(t, n.a, &full, nil, "pure outbox drain on full")
		settleOperations(t, fleet)

		subscriptionState(t, n.a, n.sub.ID, "active")
		require.Equal(t, baselineSales+1, len(n.p.core.Sales()), "staged manual_rebill must execute once writes flip to full")
		require.Empty(t, getPendingActionsHTTP(t, n.a, n.a.aliceToken).Items, "Pending Actions must be empty after full drain")
	})
}
