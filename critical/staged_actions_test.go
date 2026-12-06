//go:build integration

package critical_test

import (
	"encoding/json"
	"net/http"
	"strconv"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/rivertype"
	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails"
	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/billing/ops"
	"github.com/open-rails/openrails/catalog"
	internalengine "github.com/open-rails/openrails/internal/engine"
	"github.com/open-rails/openrails/internal/intents"
	"github.com/open-rails/openrails/internal/merchant"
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

func setMerchantControls(t *testing.T, a *authorityWorld, writes *ops.ProviderWrites, rebillsHeld, destructiveArmed *bool, reason string) {
	t.Helper()
	p := ops.UpdateMerchantControlsParams{Reason: reason}
	if writes != nil {
		p.Writes = catalog.Value(*writes)
	}
	if rebillsHeld != nil {
		p.RebillsHeld = catalog.Value(*rebillsHeld)
	}
	if destructiveArmed != nil {
		p.DestructiveArmed = catalog.Value(*destructiveArmed)
	}
	_, err := a.alpha.Merchant().UpdateControls(t.Context(), p)
	require.NoError(t, err)
}

func TestStagedActions(t *testing.T) {
	t.Run("ReadOnly_stages_all_categories_with_zero_writes_and_zero_revocations", func(t *testing.T) {
		a, p := newNMIWorld(t)
		fleet := startFleet(t, a.world)

		// 1. Engine-billed renewal subscription (subscription_collection)
		renewalSub := buyNMIEngine(t, a, p, a.aliceToken, "stage-renewal", "1111")
		// 2. Period-end cancel subscription (period_end_cancel)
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

		// 4. Held webhook endpoint & pending delivery
		var epID uuid.UUID
		require.NoError(t, a.pool.QueryRow(t.Context(),
			"INSERT INTO "+pgx.Identifier{a.schema, "webhook_endpoints"}.Sanitize()+
				" (merchant_id, url, event_types, secret_hint) VALUES ($1, $2, ARRAY['*'], 'abcd') RETURNING id",
			a.alpha.MerchantID().UUID(), "https://merchant.example.test/webhooks/staged").Scan(&epID))
		var whID uuid.UUID
		require.NoError(t, a.pool.QueryRow(t.Context(),
			"INSERT INTO "+pgx.Identifier{a.schema, "webhook_deliveries"}.Sanitize()+
				" (merchant_id, endpoint_id, event_id, event_type, status, next_retry_at) VALUES ($1, $2, $3, 'invoice.paid', 'pending', $4) RETURNING id",
			a.alpha.MerchantID().UUID(), epID, "evt_wh_"+uuid.NewString(), dueAt).Scan(&whID))

		// Snapshot baseline provider sales and flip merchant into ReadOnly + RebillsHeld + DestructiveDisarmed.
		baselineSales := len(p.core.Sales())
		ro := ops.ProviderWritesReadOnly
		held := true
		disarmed := false
		setMerchantControls(t, a, &ro, &held, &disarmed, "stage under readonly")

		// 5. Held customer notice River job (scheduled far enough ahead to stay held while ReadOnly)
		_, err = fleet.Insert(t.Context(), notice.Args{
			MerchantID: a.alpha.MerchantID().UUID(),
			EventID:    "evt_staged_" + uuid.NewString(),
			ReadOnly:   true,
		}, &river.InsertOpts{ScheduledAt: a.clock.Now().Add(365 * 24 * time.Hour)})
		require.NoError(t, err)

		// Stage a genuinely drifting local reconcile_apply action (simulating held pull card metadata overwrite).
		mctx := merchant.WithID(t.Context(), a.alpha.MerchantID())
		custID := renewalSub.CustomerID.UUID()
		var pmID uuid.UUID
		require.NoError(t, a.pool.QueryRow(t.Context(),
			"SELECT id FROM "+pgx.Identifier{a.schema, "payment_methods"}.Sanitize()+
				" WHERE merchant_id = $1 AND customer_id = $2 LIMIT 1",
			a.alpha.MerchantID().UUID(), custID).Scan(&pmID))
		adoptRaw, err := json.Marshal(map[string]any{
			"PaymentMethodID": pmID,
			"Card":            map[string]any{"Brand": "visa", "Last4": "9999", "ExpMonth": 12, "ExpYear": 2030},
		})
		require.NoError(t, err)
		_, err = intents.NewStore(internalengine.Graph(a.engine).Runtime.DB).Enqueue(mctx, intents.EnqueueParams{
			MerchantID:      a.alpha.MerchantID().UUID(),
			Provider:        intents.RailLocal,
			IntentType:      intents.TypeReconcileApply,
			PaymentMethodID: &pmID,
			CustomerID:      &custID,
			Payload: intents.ReconcileApplyPayload{
				Kind:            intents.ReconcileKindAdoptPaymentMethod,
				SubjectKey:      "payment_method:" + pmID.String(),
				StateDigest:     intents.ReconcileStateDigest("9999", "12/2030"),
				Reason:          "held pull card metadata overwrite",
				PaymentMethodID: &pmID,
				CustomerID:      &custID,
				Adopt:           adoptRaw,
			},
			IdempotencyKey: intents.ReconcileApplyKey(intents.ReconcileKindAdoptPaymentMethod, "payment_method:"+pmID.String(), "test"),
			NextAttemptAt:  a.clock.Now(),
			Origin:         intents.OriginSystem,
			OriginReason:   "held pull card metadata overwrite",
		})
		require.NoError(t, err)

		// Advance past period end for both subscriptions and run billing pass, period_end_cancel, and usage collection workers!
		a.clock.advanceTo(renewalSub.CurrentPeriodEndsAt.Add(time.Hour))
		runRegistered(t, fleet, "openrails.billing_pass", 1)
		runRegistered(t, fleet, "openrails.usage_invoices", 1)
		settleOperations(t, fleet)

		// ASSERT: ZERO provider writes and ZERO local access revocations under ReadOnly!
		require.Equal(t, baselineSales, len(p.core.Sales()), "ReadOnly must emit zero NMI sales")
		stillActiveCancel, err := a.alpha.Subscriptions().Get(t.Context(), cancelSub.ID)
		require.NoError(t, err)
		require.Equal(t, billing.SubscriptionActive, stillActiveCancel.Status, "period_end_cancel must NOT mutate subscription under ReadOnly")
		stillActiveRenewal, err := a.alpha.Subscriptions().Get(t.Context(), renewalSub.ID)
		require.NoError(t, err)
		require.Equal(t, billing.SubscriptionActive, stillActiveRenewal.Status, "renewal subscription must stay active under ReadOnly")

		// ASSERT: Staged charge deferred BOTH renewal invoice opening AND payment_collections binding!
		var renewalInvCount int
		require.NoError(t, a.pool.QueryRow(t.Context(),
			"SELECT count(*) FROM "+pgx.Identifier{a.schema, "invoices"}.Sanitize()+
				" WHERE merchant_id = $1 AND subscription_id = $2 AND origin = 'subscription' AND subscription_bill_kind = 'renewal'",
			a.alpha.MerchantID().UUID(), renewalSub.ID.UUID()).Scan(&renewalInvCount))
		require.Equal(t, 0, renewalInvCount, "staging under ReadOnly must NOT open numbered renewal invoices")
		var pcCount int
		require.NoError(t, a.pool.QueryRow(t.Context(),
			"SELECT count(*) FROM "+pgx.Identifier{a.schema, "payment_collections"}.Sanitize()+
				" WHERE merchant_id = $1 AND status = 'processing'", a.alpha.MerchantID().UUID()).Scan(&pcCount))
		require.Equal(t, 0, pcCount, "staging under ReadOnly must NOT create processing payment_collections rows")
		var invPayStatus string
		require.NoError(t, a.pool.QueryRow(t.Context(),
			"SELECT payment_status FROM "+pgx.Identifier{a.schema, "invoices"}.Sanitize()+
				" WHERE merchant_id = $1 AND id = $2", a.alpha.MerchantID().UUID(), inv.ID.UUID()).Scan(&invPayStatus))
		require.NotEqual(t, "processing", invPayStatus, "staged invoice_collection must NOT wedge invoice into processing")

		// ASSERT: GET /v1/pending-actions unions billing.actions (charge, end, reconcile) + webhook + message!
		pending := getPendingActionsHTTP(t, a, a.aliceToken)
		require.Equal(t, "readonly", pending.Controls.Writes)
		require.True(t, pending.Controls.RebillsHeld)
		require.False(t, pending.Controls.DestructiveArmed)
		require.True(t, pending.Controls.BookArmed)

		kinds := map[string]billing.PendingActionItem{}
		sources := map[billing.PendingActionSource]int{}
		for _, it := range pending.Items {
			kinds[it.Kind] = it
			sources[it.Source]++
			require.Contains(t, it.Blockers, billing.BlockerReadonly, "every item must report writes_readonly blocker: %+v", it)
		}
		require.Contains(t, kinds, "subscription_collection")
		require.Contains(t, kinds, intents.TypePeriodEndCancel)
		require.Contains(t, kinds, intents.TypeInvoiceCollection)
		require.Contains(t, kinds, intents.TypeReconcileApply)
		require.GreaterOrEqual(t, sources[billing.PendingActionSourceWebhook], 1, "held webhook delivery must appear under ReadOnly")
		require.GreaterOrEqual(t, sources[billing.PendingActionSourceMessage], 1, "held customer notice must appear under ReadOnly")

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
		held := true
		disarmed := false
		setMerchantControls(t, a, &ro, &held, &disarmed, "readonly pre-approve test")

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

		// Now flip Writes -> Limited (still RebillsHeld=true, DestructiveArmed=false):
		// ONLY approved subA executes immediately; unapproved subB stays parked!
		lim := ops.ProviderWritesLimited
		setMerchantControls(t, a, &lim, nil, nil, "lift readonly to limited")
		settleOperations(t, fleet)

		require.Equal(t, baselineSales+1, len(p.core.Sales()), "exactly one approved renewal must execute under Limited")
		rows = merchantIntents(t, a)
		require.Equal(t, "succeeded", rows[idA.UUID()].Status, "approved subA must succeed")
		require.Equal(t, "pending", rows[idB.UUID()].Status, "unapproved subB must remain parked under Limited")

		// Also verify destructive_confirmed clears disarmed for ONE destructive action under Limited without arming the merchant!
		mctx := merchant.WithID(t.Context(), a.alpha.MerchantID())
		endKeyA := intents.SubscriptionEndKey(subB.ID.UUID(), subB.CurrentPeriodEndsAt, "awaiting_method")
		subBID := subB.ID.UUID()
		custBID := subB.CustomerID.UUID()
		endRow, err := intents.NewStore(internalengine.Graph(a.engine).Runtime.DB).Enqueue(mctx, intents.EnqueueParams{
			MerchantID:     a.alpha.MerchantID().UUID(),
			Provider:       intents.RailLocal,
			IntentType:     intents.TypeSubscriptionEnd,
			SubscriptionID: &subBID,
			CustomerID:     &custBID,
			Payload: intents.SubscriptionEndPayload{
				SubscriptionID: subBID,
				CustomerID:     custBID,
				PeriodEnd:      subB.CurrentPeriodEndsAt,
				EndKind:        "awaiting_method",
			},
			IdempotencyKey: endKeyA,
			NextAttemptAt:  a.clock.Now(),
			Origin:         intents.OriginSystem,
			OriginReason:   "test single-action destructive confirm",
		})
		require.NoError(t, err)
		settleOperations(t, fleet)
		require.Equal(t, "pending", merchantIntents(t, a)[endRow.ID].Status, "subscription_end must park while disarmed")

		endOpID := billing.ProviderOperationID(endRow.ID)
		// Approve WITH DestructiveConfirmed=true -> records single-action destructive admission and wakes it!
		// (CheckRelevance will supersede it cleanly because subB isn't actually awaiting_method expired, proving it woke past disarmed!)
		destRes, err := a.alpha.Merchant().ApprovePendingActions(t.Context(), billing.ApprovePendingActionsParams{
			IDs:                  []billing.ProviderOperationID{endOpID},
			Reason:               "confirm single destructive end",
			DestructiveConfirmed: true,
		})
		require.NoError(t, err)
		require.Equal(t, []billing.ProviderOperationID{endOpID}, destRes.Approved)
		settleOperations(t, fleet)
		require.Equal(t, "superseded", merchantIntents(t, a)[endRow.ID].Status, "destructive_confirmed action must clear disarmed gate and run CheckRelevance")
	})

	t.Run("Discard_under_ReadOnly_suppresses_restaging_and_leaves_invoice_unwedged", func(t *testing.T) {
		a, p := newNMIWorld(t)
		fleet := startFleet(t, a.world)

		sub := buyNMIEngine(t, a, p, a.aliceToken, "discard-sub", "1111")

		// Seed a pending webhook delivery and a held customer notice job.
		var epID uuid.UUID
		require.NoError(t, a.pool.QueryRow(t.Context(),
			"INSERT INTO "+pgx.Identifier{a.schema, "webhook_endpoints"}.Sanitize()+
				" (merchant_id, url, event_types, secret_hint) VALUES ($1, $2, ARRAY['*'], 'efgh') RETURNING id",
			a.alpha.MerchantID().UUID(), "https://merchant.example.test/webhooks/discard").Scan(&epID))
		var whID uuid.UUID
		require.NoError(t, a.pool.QueryRow(t.Context(),
			"INSERT INTO "+pgx.Identifier{a.schema, "webhook_deliveries"}.Sanitize()+
				" (merchant_id, endpoint_id, event_id, event_type, status, next_retry_at) VALUES ($1, $2, $3, 'subscription.renewed', 'pending', $4) RETURNING id",
			a.alpha.MerchantID().UUID(), epID, "evt_wh_"+uuid.NewString(), a.clock.Now()).Scan(&whID))
		noticeJob, err := fleet.Insert(t.Context(), notice.Args{
			MerchantID: a.alpha.MerchantID().UUID(),
			EventID:    "evt_discard_" + uuid.NewString(),
			ReadOnly:   true,
		}, &river.InsertOpts{ScheduledAt: a.clock.Now().Add(365 * 24 * time.Hour)})
		require.NoError(t, err)

		ro := ops.ProviderWritesReadOnly
		held := true
		disarmed := false
		setMerchantControls(t, a, &ro, &held, &disarmed, "discard under readonly")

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

		// Discard all 3 sources (action, webhook, message) in one call while ReadOnly!
		discRes, err := a.alpha.Merchant().DiscardPendingActions(t.Context(), billing.DiscardPendingActionsParams{
			Items: []billing.PendingActionRef{
				{ID: chargeID, Source: billing.PendingActionSourceAction},
				{ID: whID.String(), Source: billing.PendingActionSourceWebhook},
				{ID: strconv.FormatInt(noticeJob.Job.ID, 10), Source: billing.PendingActionSourceMessage},
			},
			Reason: "operator discarded before opening controls",
		})
		require.NoError(t, err)
		require.Len(t, discRes.Discarded, 3)
		require.Empty(t, discRes.Skipped)

		// Verify DB statuses: action='discarded', webhook='skipped', River job='cancelled'.
		opID, err := billing.ParseProviderOperationID(chargeID)
		require.NoError(t, err)
		require.Equal(t, "discarded", merchantIntents(t, a)[opID.UUID()].Status)

		var whStatus string
		var whDetail *string
		require.NoError(t, a.pool.QueryRow(t.Context(),
			"SELECT status, last_error_detail FROM "+pgx.Identifier{a.schema, "webhook_deliveries"}.Sanitize()+" WHERE id = $1", whID).Scan(&whStatus, &whDetail))
		require.Equal(t, "failed", whStatus)
		require.NotNil(t, whDetail)
		require.Contains(t, *whDetail, "discarded")

		jobRow, err := fleet.JobGet(t.Context(), noticeJob.Job.ID)
		require.NoError(t, err)
		require.Equal(t, rivertype.JobStateCancelled, jobRow.State)

		// Run billing pass AGAIN — discarded charge MUST NOT be re-staged!
		runRegistered(t, fleet, "openrails.billing_pass", 1)
		settleOperations(t, fleet)

		pendingAfter := getPendingActionsHTTP(t, a, a.aliceToken)
		for _, it := range pendingAfter.Items {
			require.NotEqual(t, "subscription_collection", it.Kind, "discarded renewal must NOT be re-staged on subsequent billing pass")
		}

		// Verify zero processing payment_collections rows and no wedged invoice!
		var pcCount int
		require.NoError(t, a.pool.QueryRow(t.Context(),
			"SELECT count(*) FROM "+pgx.Identifier{a.schema, "payment_collections"}.Sanitize()+
				" WHERE merchant_id = $1 AND status = 'processing'", a.alpha.MerchantID().UUID()).Scan(&pcCount))
		require.Equal(t, 0, pcCount)
	})

	t.Run("CheckRelevance_supersedes_when_live_state_moves_before_firing", func(t *testing.T) {
		a, p := newNMIWorld(t)
		fleet := startFleet(t, a.world)

		subRenew := buyNMIEngine(t, a, p, a.aliceToken, "rel-renew", "1111")
		subCancel := buyNMIEngine(t, a, p, a.bobToken, "rel-cancel", "2222")
		status, raw := a.request(t, http.MethodPost, "/v1/me/subscriptions/"+subCancel.ID.String()+"/cancel", a.bobToken, map[string]any{})
		require.Equal(t, http.StatusOK, status, string(raw))

		baselineSales := len(p.core.Sales())
		ro := ops.ProviderWritesReadOnly
		held := true
		disarmed := false
		setMerchantControls(t, a, &ro, &held, &disarmed, "stage before state moves")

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
			if it.Kind == intents.TypePeriodEndCancel && it.SubscriptionID != nil && *it.SubscriptionID == subCancel.ID {
				cancelActionID = opID.UUID()
			}
		}
		require.NotEqual(t, uuid.Nil, renewActionID)
		require.NotEqual(t, uuid.Nil, cancelActionID)

		// Live state moves BEFORE opening controls:
		// 1. Alice's subscription is canceled -> staged renewal charge is no longer relevant!
		_, err := a.pool.Exec(t.Context(),
			"UPDATE "+pgx.Identifier{a.schema, "subscriptions"}.Sanitize()+
				" SET status = 'canceled', canceled_at = $1, cancel_type = 'user' WHERE merchant_id = $2 AND id = $3",
			a.clock.Now(), a.alpha.MerchantID().UUID(), subRenew.ID.UUID())
		require.NoError(t, err)
		// 2. Bob resumes subscription (cancel_at_period_end = false) -> staged period_end_cancel is no longer relevant!
		_, err = a.pool.Exec(t.Context(),
			"UPDATE "+pgx.Identifier{a.schema, "subscriptions"}.Sanitize()+
				" SET cancel_at_period_end = false WHERE merchant_id = $1 AND id = $2",
			a.alpha.MerchantID().UUID(), subCancel.ID.UUID())
		require.NoError(t, err)

		// Now open controls fully — CheckRelevance MUST supersede both with ZERO charges and ZERO cancellations!
		full := ops.ProviderWritesFull
		released := false
		armed := true
		setMerchantControls(t, a, &full, &released, &armed, "open controls after live state moved")
		settleOperations(t, fleet)

		require.Equal(t, baselineSales, len(p.core.Sales()), "CheckRelevance must prevent charging canceled subscription")
		rows := merchantIntents(t, a)
		require.Equal(t, "superseded", rows[renewActionID].Status, "staged renewal must self-cancel as superseded")
		require.Equal(t, "superseded", rows[cancelActionID].Status, "staged period_end_cancel must self-cancel as superseded")

		bobSub, err := a.alpha.Subscriptions().Get(t.Context(), subCancel.ID)
		require.NoError(t, err)
		require.Equal(t, billing.SubscriptionActive, bobSub.Status, "resumed subscription must stay active")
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
		held := true
		disarmed := false
		setMerchantControls(t, a, &ro, &held, &disarmed, "stage for full drain")

		a.clock.advanceTo(subRenew.CurrentPeriodEndsAt.Add(time.Hour))
		runRegistered(t, fleet, "openrails.billing_pass", 1)
		settleOperations(t, fleet)
		require.Equal(t, baselineSales, len(p.core.Sales()))

		// Flip to Full + RebillsReleased + DestructiveArmed: staged actions drain cleanly!
		full := ops.ProviderWritesFull
		released := false
		armed := true
		setMerchantControls(t, a, &full, &released, &armed, "open controls for full drain")
		settleOperations(t, fleet)

		require.Equal(t, baselineSales+1, len(p.core.Sales()), "staged renewal must charge when controls open")
		var paidRenewalInv int
		require.NoError(t, a.pool.QueryRow(t.Context(),
			"SELECT count(*) FROM "+pgx.Identifier{a.schema, "invoices"}.Sanitize()+
				" WHERE merchant_id = $1 AND subscription_id = $2 AND origin = 'subscription' AND subscription_bill_kind = 'renewal' AND status = 'paid'",
			a.alpha.MerchantID().UUID(), subRenew.ID.UUID()).Scan(&paidRenewalInv))
		require.Equal(t, 1, paidRenewalInv, "deferred renewal invoice must be opened and settled atomically when Execute runs")
		bobSub, err := a.alpha.Subscriptions().Get(t.Context(), subCancel.ID)
		require.NoError(t, err)
		require.Equal(t, billing.SubscriptionCanceled, bobSub.Status, "staged period_end_cancel must finalize when controls open")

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
		held := true
		disarmed := false
		setMerchantControls(t, a, &ro, &held, &disarmed, "review regressions readonly")

		// Stage a $10 invoice_collection and a genuinely drifting destructive reconcile_apply under ReadOnly.
		runRegistered(t, fleet, "openrails.usage_invoices", 1)
		mctx := merchant.WithID(t.Context(), a.alpha.MerchantID())
		custID := sub.CustomerID.UUID()
		var pmID uuid.UUID
		require.NoError(t, a.pool.QueryRow(t.Context(),
			"SELECT id FROM "+pgx.Identifier{a.schema, "payment_methods"}.Sanitize()+
				" WHERE merchant_id = $1 AND customer_id = $2 LIMIT 1",
			a.alpha.MerchantID().UUID(), custID).Scan(&pmID))
		adoptRaw, err := json.Marshal(map[string]any{
			"PaymentMethodID": pmID,
			"Card":            map[string]any{"Brand": "visa", "Last4": "8888", "ExpMonth": 12, "ExpYear": 2030},
		})
		require.NoError(t, err)
		endRow, err := intents.NewStore(internalengine.Graph(a.engine).Runtime.DB).Enqueue(mctx, intents.EnqueueParams{
			MerchantID:      a.alpha.MerchantID().UUID(),
			Provider:        intents.RailLocal,
			IntentType:      intents.TypeReconcileApply,
			PaymentMethodID: &pmID,
			CustomerID:      &custID,
			Payload: intents.ReconcileApplyPayload{
				Kind:            intents.ReconcileKindAdoptPaymentMethod,
				SubjectKey:      "payment_method:" + pmID.String(),
				StateDigest:     intents.ReconcileStateDigest("8888", "12/2030"),
				Reason:          "pre-approved destructive discard test",
				PaymentMethodID: &pmID,
				CustomerID:      &custID,
				Adopt:           adoptRaw,
			},
			IdempotencyKey: intents.ReconcileApplyKey(intents.ReconcileKindAdoptPaymentMethod, "payment_method:"+pmID.String(), "reg"),
			NextAttemptAt:  a.clock.Now(),
			Origin:         intents.OriginSystem,
			OriginReason:   "pre-approved destructive discard test",
		})
		require.NoError(t, err)
		settleOperations(t, fleet)

		// B1: Pre-approve destructive subscription_end WITH destructive_confirmed=true under ReadOnly,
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

		// H3: Batch containing one valid action ID + one malformed webhook ID must fail validation
		// BEFORE mutating the valid action!
		_, err = a.alpha.Merchant().DiscardPendingActions(t.Context(), billing.DiscardPendingActionsParams{
			Items: []billing.PendingActionRef{
				{ID: endOpID.String(), Source: billing.PendingActionSourceAction},
				{ID: "not-a-valid-webhook-id", Source: billing.PendingActionSourceWebhook},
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

		// M1: Discarding another merchant's notice job must return the exact same neutral "customer notice job not found"
		// as a nonexistent job ID (zero cross-tenant existence oracle).
		otherNotice, err := fleet.Insert(t.Context(), notice.Args{
			MerchantID: a.beta.MerchantID().UUID(),
			EventID:    "evt_other_" + uuid.NewString(),
			ReadOnly:   true,
		}, &river.InsertOpts{ScheduledAt: a.clock.Now().Add(365 * 24 * time.Hour)})
		require.NoError(t, err)
		oracleRes, err := a.alpha.Merchant().DiscardPendingActions(t.Context(), billing.DiscardPendingActionsParams{
			Items: []billing.PendingActionRef{
				{ID: strconv.FormatInt(otherNotice.Job.ID, 10), Source: billing.PendingActionSourceMessage},
				{ID: "999999999", Source: billing.PendingActionSourceMessage},
			},
			Reason: "cross-tenant oracle check",
		})
		require.NoError(t, err)
		require.Empty(t, oracleRes.Discarded)
		require.Len(t, oracleRes.Skipped, 2)
		require.Equal(t, oracleRes.Skipped[0].Reason, oracleRes.Skipped[1].Reason, "cross-tenant and nonexistent job IDs must return identical skip reason")
		require.Equal(t, "customer notice job not found", oracleRes.Skipped[0].Reason)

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
		released := false
		armed := true
		setMerchantControls(t, a, &full, &released, &armed, "open controls after credit note reduced collectible")
		settleOperations(t, fleet)

		require.Equal(t, "superseded", merchantIntents(t, a)[stagedInvActionID].Status, "stale $10 invoice_collection must self-cancel when credited_amount reduces collectible")
		for _, sale := range p.core.Sales()[baselineSales:] {
			require.NotEqual(t, "10.00", sale.Amount, "must NEVER charge stale pre-credit $10.00 amount")
		}
	})
}
