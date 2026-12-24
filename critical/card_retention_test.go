//go:build integration

package critical_test

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"os/exec"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/billing/ops"
	"github.com/open-rails/openrails/catalog"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/decline"
	"github.com/open-rails/openrails/internal/destructive"
	internalengine "github.com/open-rails/openrails/internal/engine"
	internalholds "github.com/open-rails/openrails/internal/holds"
	"github.com/open-rails/openrails/internal/incidents"
	"github.com/open-rails/openrails/internal/intents"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/merchants"
	"github.com/open-rails/openrails/internal/modules/payments"
	"github.com/open-rails/openrails/internal/nmimock"
	"github.com/open-rails/openrails/internal/retention"
)

func armRetentionMerchant(t *testing.T, a *authorityWorld, writes ops.ProviderWrites, armed bool) {
	t.Helper()
	_, err := invoke[*ops.MerchantControls](t.Context(), a.alpha, "UpdateMerchantControls", ops.UpdateMerchantControlsParams{
		Writes:           catalog.Value(writes),
		DestructiveArmed: catalog.Value(armed),
		Reason:           "critical: configure merchant controls for card retention",
	})
	require.NoError(t, err)
}

func drainPendingMethodDeletes(t *testing.T, a *authorityWorld) int {
	t.Helper()
	rt := internalengine.Graph(a.engine).Runtime
	runner := rt.IntentRunner()
	ctx := merchant.WithID(t.Context(), a.alpha.MerchantID())
	waitForOperationSlots(t, rt.DB.DataPool(), rt.Clock, a.alpha.MerchantID().UUID())
	rows, err := a.pool.Query(t.Context(),
		"SELECT id FROM "+pgx.Identifier{a.schema, "actions"}.Sanitize()+
			" WHERE merchant_id = $1 AND intent_type = 'method_delete' AND status IN ('pending', 'failed_retryable', 'unknown_needs_verify') ORDER BY created_at, id",
		a.alpha.MerchantID().UUID())
	require.NoError(t, err)
	defer rows.Close()
	var ids []uuid.UUID
	for rows.Next() {
		var id uuid.UUID
		require.NoError(t, rows.Scan(&id))
		ids = append(ids, id)
	}
	require.NoError(t, rows.Err())
	executed := 0
	for _, id := range ids {
		res, err := runner.ExecuteDueByID(ctx, id)
		require.NoError(t, err)
		if res.Status == intents.StatusSucceeded {
			executed++
		}
	}
	return executed
}

func readErasureRow(t *testing.T, a *authorityWorld, pmID uuid.UUID) (erasedAt *time.Time, erasedBy, erasureReason string, dueAt *time.Time, fence *uuid.UUID) {
	t.Helper()
	var by, reason *string
	require.NoError(t, a.pool.QueryRow(t.Context(),
		"SELECT erased_at, erased_by, erasure_reason, retention_due_at, erasure_operation_id FROM "+
			pgx.Identifier{a.schema, "payment_methods"}.Sanitize()+" WHERE merchant_id = $1 AND id = $2",
		a.alpha.MerchantID().UUID(), pmID).Scan(&erasedAt, &by, &reason, &dueAt, &fence))
	if by != nil {
		erasedBy = *by
	}
	if reason != nil {
		erasureReason = *reason
	}
	return erasedAt, erasedBy, erasureReason, dueAt, fence
}

func TestCardRetention(t *testing.T) {
	t.Run("OR-J12-S225/card-retention-erases-dead-classes-and-keeps-valid-unexpired-and-unknown-expiry-cards", func(t *testing.T) {
		a, journal, vendor := custodyWorld(t, true)
		armRetentionMerchant(t, a, ops.ProviderWritesFull, true)

		// Create one native NMI PSP and one Basis Theory neutral-vault PSP.
		nmiPSP, err := invoke[*billing.PSP](t.Context(), a.alphaRemote, "CreatePSP", nmiAccount("nmi-native", "critical-ret-nmi"))
		require.NoError(t, err)
		setNewPayments(t, a, nmiPSP.ID, true)
		btPSP, err := invoke[*billing.PSP](t.Context(), a.alphaRemote, "CreatePSP", nmiStoragePSP("owned"))
		require.NoError(t, err)

		rt := internalengine.Graph(a.engine).Runtime
		mid := a.alpha.MerchantID()
		customerID := uuid.MustParse(a.alice.ID)

		// 1. Closed card (Mastercard contact_cardholder -> normalized to closed, due +30d).
		closedCard := saveStoredCard(t, a, a.aliceToken, nmiPSP.ID, journal.core.Tokenize(nmimock.Card{Brand: "mastercard", Last4: "4444", Exp: "1235"}))
		// 2. Compromised card (confirmed stolen_card decline, due +45d).
		compCard := saveStoredCard(t, a, a.aliceToken, nmiPSP.ID, journal.core.Tokenize(nmimock.Card{Brand: "visa", Last4: "5555", Exp: "1235"}))
		// 3. Valid unexpired card of a churned customer (must be kept).
		validCard := saveStoredCard(t, a, a.aliceToken, nmiPSP.ID, journal.core.Tokenize(nmimock.Card{Brand: "visa", Last4: "6666", Exp: "1235"}))
		// 4. Expired card (expires end of next month; due 13 months after expiry).
		now := a.clock.Now().UTC()
		expMonth := now.AddDate(0, 1, 0)
		expMMYY := expMonth.Format("0106")
		expiredCard := saveStoredCard(t, a, a.aliceToken, nmiPSP.ID, journal.core.Tokenize(nmimock.Card{Brand: "visa", Last4: "7777", Exp: expMMYY}))
		// 5. Unknown-expiry legacy card (imported without expiry -> must never erase as expired).
		legacyVault := journal.core.AddVault(nmimock.Card{Brand: "visa", Last4: "8888", Exp: "1235"})
		legacyBilling := journal.core.Vault(legacyVault).BillingID
		imported, err := a.alpha.Merchant().Import(t.Context(), billing.DeclaredBilling{
			AsOf:       now,
			DefaultPSP: billing.PSPRef{Key: "nmi-native"},
			Customers:  []billing.DeclaredCustomer{{Customer: billing.CustomerID(customerID)}},
			PaymentMethods: []billing.DeclaredPaymentMethod{
				{SourceID: "legacy-no-exp", Customer: billing.CustomerID(customerID), Rail: "nmi", RailCustomerRef: legacyVault, RailMethodRef: legacyBilling},
			},
		})
		require.NoError(t, err)
		require.Empty(t, imported.Blocked)
		var legacyID uuid.UUID
		require.NoError(t, a.pool.QueryRow(t.Context(),
			"SELECT id FROM "+pgx.Identifier{a.schema, "payment_methods"}.Sanitize()+" WHERE merchant_id = $1 AND rail_customer_ref = $2",
			mid.UUID(), legacyVault).Scan(&legacyID))
		// Ensure legacy card has NULL expiry.
		_, err = a.pool.Exec(t.Context(),
			"UPDATE "+pgx.Identifier{a.schema, "payment_methods"}.Sanitize()+" SET card_exp_month = NULL, card_exp_year = NULL, retention_due_at = NULL WHERE merchant_id = $1 AND id = $2",
			mid.UUID(), legacyID)
		require.NoError(t, err)

		// 6. Superseded Basis Theory handle via card rotation (ApplyCardLifecycle -> retired_credentials due +7d).
		btCard := saveStoredCard(t, a, a.aliceToken, btPSP.ID, vendor.collect(merchantBTTenant))
		var oldBTToken string
		require.NoError(t, a.pool.QueryRow(t.Context(),
			"SELECT rail_method_ref FROM "+pgx.Identifier{a.schema, "payment_methods"}.Sanitize()+" WHERE merchant_id = $1 AND id = $2",
			mid.UUID(), btCard.ID.UUID()).Scan(&oldBTToken))
		require.NotEmpty(t, oldBTToken)

		// Mint a fresh replacement token directly in the Basis Theory fake vault
		// (as Basis Theory Account Updater does on rotation, with no second DB row).
		vendor.mu.Lock()
		oldTokenRec := vendor.tokens[oldBTToken]
		rotatedBTToken := "tok_rotated_" + uuid.NewString()
		rotatedRec := oldTokenRec
		rotatedRec.ID = rotatedBTToken
		vendor.tokens[rotatedBTToken] = rotatedRec
		vendor.mu.Unlock()

		// Apply lifecycle events + compromised decline in merchant scope.
		require.NoError(t, rt.DB.RunInMerchantScope(t.Context(), mid, "seed-retention-events", func(ctx context.Context) error {
			q := rt.DB.Gen(ctx)
			// Close closedCard via Mastercard contact_cardholder -> closed (+30d).
			life, err := payments.ApplyCardLifecycle(ctx, q, payments.CardEvent{
				MerchantID:      mid.UUID(),
				PaymentMethodID: closedCard.ID.UUID(),
				Source:          payments.SourceNMIACU,
				Advice:          payments.AdviceContactCardholder,
				At:              now,
			})
			require.NoError(t, err)
			require.Equal(t, payments.CardClosed, life.Change)
			require.NotNil(t, life.Method.RetentionDueAt)

			// Rotate btCard from oldBTToken -> rotatedBTToken (+7d retired_credentials).
			rot, err := payments.ApplyCardLifecycle(ctx, q, payments.CardEvent{
				MerchantID:      mid.UUID(),
				PaymentMethodID: btCard.ID.UUID(),
				Source:          payments.SourceBasisTheoryUpdater,
				Card:            payments.Card{RailMethodRef: rotatedBTToken},
				At:              now,
			})
			require.NoError(t, err)
			require.Equal(t, payments.CardUpdated, rot.Change)

			// Record confirmed stolen_card decline on compCard (+45d).
			pmID := compCard.ID.UUID()
			err = payments.RecordAttempt(ctx, q, payments.Attempt{
				MerchantID:      mid.UUID(),
				CustomerID:      customerID,
				PSPID:           nmiPSP.ID.UUID(),
				Rail:            "nmi",
				Kind:            payments.AttemptKindCollection,
				Approved:        false,
				Answer:          decline.Evidence{Rail: "nmi", Code: "252", Text: "Pick up card - S"},
				TransactionID:   "txn-stolen-ret-1",
				Amount:          10_000_000,
				Currency:        "USD",
				At:              now,
				PaymentMethodID: &pmID,
			})
			require.NoError(t, err)
			return nil
		}))

		// Verify retired_credentials row recorded with due = now + 7d.
		var rcCount int
		require.NoError(t, a.pool.QueryRow(t.Context(),
			"SELECT count(*) FROM "+pgx.Identifier{a.schema, "retired_credentials"}.Sanitize()+" WHERE merchant_id = $1 AND rail_method_ref = $2 AND erased_at IS NULL",
			mid.UUID(), oldBTToken).Scan(&rcCount))
		require.Equal(t, 1, rcCount)

		worker := rt.CardRetentionWorker(a.clock)

		// Day +6: nothing due yet.
		a.clock.Advance(6 * 24 * time.Hour)
		st, err := worker.Pass(t.Context())
		require.NoError(t, err)
		require.Zero(t, st.ErasedCards)
		require.Zero(t, st.ErasedRetired)

		// Day +8: superseded Basis Theory token stages into billing.actions and erases on drain;
		// closed/compromised/expired stay unerased.
		a.clock.Advance(2 * 24 * time.Hour)
		st, err = worker.Pass(t.Context())
		require.NoError(t, err)
		require.Equal(t, 1, st.ErasedRetired)
		require.Zero(t, st.ErasedCards)
		require.Equal(t, 1, drainPendingMethodDeletes(t, a))
		var rcErasedAt *time.Time
		require.NoError(t, a.pool.QueryRow(t.Context(),
			"SELECT erased_at FROM "+pgx.Identifier{a.schema, "retired_credentials"}.Sanitize()+" WHERE merchant_id = $1 AND rail_method_ref = $2",
			mid.UUID(), oldBTToken).Scan(&rcErasedAt))
		require.NotNil(t, rcErasedAt)

		// Verify old BT token is gone from fake vault while rotated token remains present.
		vendor.mu.Lock()
		_, oldStillPresent := vendor.tokens[oldBTToken]
		_, newStillPresent := vendor.tokens[rotatedBTToken]
		vendor.mu.Unlock()
		require.False(t, oldStillPresent, "superseded BT token must be deleted after 7 days")
		require.True(t, newStillPresent, "active rotated BT token must stay intact")

		// Day +29: closed card still not due (30d required).
		a.clock.Advance(21 * 24 * time.Hour)
		st, err = worker.Pass(t.Context())
		require.NoError(t, err)
		require.Zero(t, st.ErasedCards)

		// Day +31: closed card erases (erased_by=retention, erasure_reason=closed) and mandates end.
		a.clock.Advance(2 * 24 * time.Hour)
		st, err = worker.Pass(t.Context())
		require.NoError(t, err)
		require.Equal(t, 1, st.ErasedCards)
		require.Equal(t, 1, drainPendingMethodDeletes(t, a))
		erasedAt, by, reason, _, fence := readErasureRow(t, a, closedCard.ID.UUID())
		require.NotNil(t, erasedAt)
		require.Equal(t, "retention", by)
		require.Equal(t, "closed", reason)
		require.Nil(t, fence)
		var liveMandates int
		require.NoError(t, a.pool.QueryRow(t.Context(),
			"SELECT count(*) FROM "+pgx.Identifier{a.schema, "mandates"}.Sanitize()+" WHERE merchant_id = $1 AND payment_method_id = $2 AND status IN ('active', 'requires_reconsent')",
			mid.UUID(), closedCard.ID.UUID()).Scan(&liveMandates))
		require.Zero(t, liveMandates, "erasure must end the card's mandates")

		// Day +44: compromised card still not due (45d required).
		a.clock.Advance(13 * 24 * time.Hour)
		st, err = worker.Pass(t.Context())
		require.NoError(t, err)
		require.Zero(t, st.ErasedCards)

		// Day +46: compromised card erases (erased_by=retention, erasure_reason=compromised).
		a.clock.Advance(2 * 24 * time.Hour)
		st, err = worker.Pass(t.Context())
		require.NoError(t, err)
		require.Equal(t, 1, st.ErasedCards)
		require.Equal(t, 1, drainPendingMethodDeletes(t, a))
		erasedAt, by, reason, _, _ = readErasureRow(t, a, compCard.ID.UUID())
		require.NotNil(t, erasedAt)
		require.Equal(t, "retention", by)
		require.Equal(t, "compromised", reason)

		// Advance past expiredCard's expiry + 13 months (~15 months from start).
		expiryAt, ok := retention.CardExpiryAt(expMonth.Year(), int(expMonth.Month()))
		require.True(t, ok)
		expiredDue := retention.ExpiredCardDueAt(expiryAt)
		a.clock.Advance(expiredDue.Sub(a.clock.Now()) + 24*time.Hour)
		st, err = worker.Pass(t.Context())
		require.NoError(t, err)
		require.Equal(t, 1, st.ErasedCards)
		require.Equal(t, 1, drainPendingMethodDeletes(t, a))
		erasedAt, by, reason, _, _ = readErasureRow(t, a, expiredCard.ID.UUID())
		require.NotNil(t, erasedAt)
		require.Equal(t, "retention", by)
		require.Equal(t, "expired", reason)

		// Valid unexpired card (2035-12) and unknown-expiry legacy card must STILL be unerased!
		validErased, _, _, _, _ := readErasureRow(t, a, validCard.ID.UUID())
		require.Nil(t, validErased, "valid unexpired card of churned customer must be kept")
		legacyErased, _, _, _, _ := readErasureRow(t, a, legacyID)
		require.Nil(t, legacyErased, "unknown-expiry legacy card must never qualify as expired")
	})

	t.Run("OR-J12-S226/card-retention-blockers-hold-and-reschedule-cleanly", func(t *testing.T) {
		a, journal := newNMIWorld(t)
		armRetentionMerchant(t, a, ops.ProviderWritesFull, true)
		psps, err := invoke[*billing.ListPage[billing.PSP]](t.Context(), a.alpha, "ListPSPs", billing.PSPListParams{})
		require.NoError(t, err)
		require.Len(t, psps.Items, 1)
		pspID := psps.Items[0].ID

		rt := internalengine.Graph(a.engine).Runtime
		mid := a.alpha.MerchantID()
		now := a.clock.Now().UTC()

		// Save four cards that will be closed at `now`, each held by a distinct blocker:
		// (1) customer active default, (2) live subscription, (3) pending operation, (4) environment mismatch.
		cardDefault := saveStoredCard(t, a, a.aliceToken, pspID, journal.core.Tokenize(nmimock.Card{Brand: "visa", Last4: "1001", Exp: "1235"}))
		cardSub := saveStoredCard(t, a, a.aliceToken, pspID, journal.core.Tokenize(nmimock.Card{Brand: "visa", Last4: "1002", Exp: "1235"}))
		cardOp := saveStoredCard(t, a, a.aliceToken, pspID, journal.core.Tokenize(nmimock.Card{Brand: "visa", Last4: "1003", Exp: "1235"}))
		cardEnv := saveStoredCard(t, a, a.aliceToken, pspID, journal.core.Tokenize(nmimock.Card{Brand: "visa", Last4: "1004", Exp: "1235"}))

		// Make cardDefault the customer's active default BEFORE checking out on
		// cardSub so the subscription pins cardSub as its own card (rather than
		// following cardDefault) while cardDefault remains the customer's default.
		status, raw := a.request(t, http.MethodPut, "/v1/me/default-payment-method", a.aliceToken, billing.SetDefaultPaymentMethodParams{PaymentMethodID: cardDefault.ID})
		require.Equal(t, http.StatusOK, status, string(raw))

		// Attach live subscription to cardSub via checkout (keeping cardDefault as default).
		prod, err := invoke[*billing.Product](t.Context(), a.alpha, "CreateProduct", billing.CreateProductParams{Key: "ret-sub-block", DisplayName: "Ret Sub Block"})
		require.NoError(t, err)
		price, err := invoke[*billing.Price](t.Context(), a.alpha, "CreatePrice", billing.CreatePriceParams{ProductID: prod.ID, Currency: "USD", Kind: "fixed", FixedPriceTerms: &billing.FixedPriceTerms{UnitAmount: decUSD(9_990_000), BillingIntervalHours: ptr(720)}})
		require.NoError(t, err)
		status, raw = a.request(t, http.MethodPost, "/v1/me/checkout-sessions", a.aliceToken, billing.CreateMyCheckoutSessionParams{
			Lines:         []billing.LineParams{{PriceID: price.ID}},
			ExpectedTotal: ptr(decUSD(9_990_000)),
			Payment:       &billing.PaymentParams{PaymentMethodID: &cardSub.ID},
		}, map[string]string{"Idempotency-Key": "ret-blocker-sub"})
		require.Equal(t, http.StatusCreated, status, string(raw))
		subs, err := invoke[*billing.ListPage[billing.Subscription]](t.Context(), a.alpha, "ListSubscriptions", billing.SubscriptionListParams{CustomerID: cardSub.CustomerID})
		require.NoError(t, err)
		require.Len(t, subs.Items, 1)
		// Pin cardSub explicitly on the subscription and keep cardDefault as the customer's default.
		status, raw = a.request(t, http.MethodPut, "/v1/me/subscriptions/"+subs.Items[0].ID.String()+"/payment-method", a.aliceToken, billing.SetSubscriptionPaymentMethodParams{PaymentMethodID: &cardSub.ID})
		require.Equal(t, http.StatusOK, status, string(raw))
		status, raw = a.request(t, http.MethodPut, "/v1/me/default-payment-method", a.aliceToken, billing.SetDefaultPaymentMethodParams{PaymentMethodID: cardDefault.ID})
		require.Equal(t, http.StatusOK, status, string(raw))

		// Close cardSub, cardOp, cardEnv and schedule cardDefault compromised so all 4 become due!
		require.NoError(t, rt.DB.RunInMerchantScope(t.Context(), mid, "seed-blockers", func(ctx context.Context) error {
			q := rt.DB.Gen(ctx)
			for _, id := range []uuid.UUID{cardSub.ID.UUID(), cardOp.ID.UUID(), cardEnv.ID.UUID()} {
				_, err := payments.ApplyCardLifecycle(ctx, q, payments.CardEvent{
					MerchantID: mid.UUID(), PaymentMethodID: id, Source: payments.SourceNMIACU, Advice: payments.AdviceClosed, At: now,
				})
				require.NoError(t, err)
			}
			// Keep cardDefault active (so it stays the customer's default) with a confirmed stolen_card decline.
			pmID := cardDefault.ID.UUID()
			require.NoError(t, payments.RecordAttempt(ctx, q, payments.Attempt{
				MerchantID: mid.UUID(), CustomerID: uuid.MustParse(a.alice.ID), PSPID: pspID.UUID(),
				Rail: "nmi", Kind: payments.AttemptKindCollection, Approved: false,
				Answer: decline.Evidence{Rail: "nmi", Code: "252", Text: "Pick up card - S"}, TransactionID: "txn-def-blocker",
				Amount: 1000000, Currency: "USD", At: now, PaymentMethodID: &pmID,
			}))
			return nil
		}))

		// Seed pending operation naming cardOp.
		opID := uuid.New()
		_, err = a.pool.Exec(t.Context(),
			"INSERT INTO "+pgx.Identifier{a.schema, "actions"}.Sanitize()+
				" (id, merchant_id, rail, psp_id, intent_type, payment_method_id, idempotency_key, status, next_attempt_at, origin, payload) "+
				"VALUES ($1, $2, 'nmi', $3, 'account_updater', $4, $5, 'pending', $6, 'system', '{}'::jsonb)",
			opID, mid.UUID(), pspID.UUID(), cardOp.ID.UUID(), "ret-blocker-op:"+opID.String(), now.Add(time.Hour))
		require.NoError(t, err)

		// Mark cardEnv as vaulted in live while the active NMI PSP is test.
		_, err = a.pool.Exec(t.Context(),
			"UPDATE "+pgx.Identifier{a.schema, "payment_methods"}.Sanitize()+" SET vault_environment = 'live' WHERE merchant_id = $1 AND id = $2",
			mid.UUID(), cardEnv.ID.UUID())
		require.NoError(t, err)

		// Advance +46 days so all four dead cards are past their retention windows.
		a.clock.Advance(46 * 24 * time.Hour)
		checkTime := a.clock.Now().UTC()
		worker := rt.CardRetentionWorker(a.clock)
		st, err := worker.Pass(t.Context())
		require.NoError(t, err)
		require.Zero(t, st.ErasedCards, "every blocked card must be held")
		require.Equal(t, 4, st.Blocked)

		wantRecheck := checkTime.Add(retention.CardRetentionBlockedRecheck)
		for _, id := range []uuid.UUID{cardDefault.ID.UUID(), cardSub.ID.UUID(), cardOp.ID.UUID(), cardEnv.ID.UUID()} {
			erasedAt, _, _, dueAt, _ := readErasureRow(t, a, id)
			require.Nil(t, erasedAt)
			require.NotNil(t, dueAt)
			sameInstant(t, wantRecheck, *dueAt)
		}

		// Clear the pending operation on cardOp and advance 30 days: cardOp now erases!
		_, err = a.pool.Exec(t.Context(),
			"UPDATE "+pgx.Identifier{a.schema, "actions"}.Sanitize()+" SET status = 'succeeded', executed_at = $3 WHERE merchant_id = $1 AND id = $2",
			mid.UUID(), opID, a.clock.Now().UTC())
		require.NoError(t, err)
		a.clock.Advance(30 * 24 * time.Hour)
		st, err = worker.Pass(t.Context())
		require.NoError(t, err)
		require.Equal(t, 1, st.ErasedCards)
		require.Equal(t, 1, drainPendingMethodDeletes(t, a))
		erasedAt, by, reason, _, _ := readErasureRow(t, a, cardOp.ID.UUID())
		require.NotNil(t, erasedAt)
		require.Equal(t, "retention", by)
		require.Equal(t, "closed", reason)
	})

	t.Run("OR-J12-S227/card-retention-daily-cap-retention-only-breaker-mode-defer-and-idempotency", func(t *testing.T) {
		a, journal := newNMIWorld(t)
		psps, err := invoke[*billing.ListPage[billing.PSP]](t.Context(), a.alpha, "ListPSPs", billing.PSPListParams{})
		require.NoError(t, err)
		pspID := psps.Items[0].ID
		rt := internalengine.Graph(a.engine).Runtime
		mid := a.alpha.MerchantID()
		now := a.clock.Now().UTC()

		// Save 3 dead (closed) cards.
		c1 := saveStoredCard(t, a, a.aliceToken, pspID, journal.core.Tokenize(nmimock.Card{Brand: "visa", Last4: "2001", Exp: "1235"}))
		c2 := saveStoredCard(t, a, a.aliceToken, pspID, journal.core.Tokenize(nmimock.Card{Brand: "visa", Last4: "2002", Exp: "1235"}))
		c3 := saveStoredCard(t, a, a.aliceToken, pspID, journal.core.Tokenize(nmimock.Card{Brand: "visa", Last4: "2003", Exp: "1235"}))
		require.NoError(t, rt.DB.RunInMerchantScope(t.Context(), mid, "close-three-cards", func(ctx context.Context) error {
			q := rt.DB.Gen(ctx)
			for _, id := range []uuid.UUID{c1.ID.UUID(), c2.ID.UUID(), c3.ID.UUID()} {
				_, err := payments.ApplyCardLifecycle(ctx, q, payments.CardEvent{
					MerchantID: mid.UUID(), PaymentMethodID: id, Source: payments.SourceNMIACU, Advice: payments.AdviceClosed, At: now,
				})
				require.NoError(t, err)
			}
			return nil
		}))

		// Set daily cap to 2 before running under readonly / disarmed: sweep
		// stages up to the cap into billing.actions, parks cleanly on
		// hold.controls without touching the vault, and holds the 3rd for cap.
		limits := destructive.DefaultLimits
		limits.CardRetentionPerDay = 2
		rt.DestructiveAdmissions.SetLimits(limits)

		// Advance +31 days while merchant is STILL readonly / disarmed: stages
		// 2 due erasures into billing.actions, but 0 execute against the vault.
		a.clock.Advance(31 * 24 * time.Hour)
		armRetentionMerchant(t, a, ops.ProviderWritesReadOnly, false)
		worker := rt.CardRetentionWorker(a.clock)
		st, err := worker.Pass(t.Context())
		require.NoError(t, err)
		require.Equal(t, 2, st.ErasedCards, "readonly/disarmed merchant stages up to daily cap into billing.actions")
		require.Equal(t, 1, st.CappedMerchants)
		require.Zero(t, drainPendingMethodDeletes(t, a), "readonly/disarmed must hold staged method_delete actions parked")
		require.Len(t, journal.core.Vaults(), 3, "readonly/disarmed must not delete any vaulted card")

		// Arm full + destructive_armed: the 2 staged erasures now execute cleanly; 3rd waits for next day.
		armRetentionMerchant(t, a, ops.ProviderWritesFull, true)
		require.Equal(t, 2, drainPendingMethodDeletes(t, a))

		// Re-running immediately is idempotent and respects the 2/day cap.
		st, err = worker.Pass(t.Context())
		require.NoError(t, err)
		require.Zero(t, st.ErasedCards)
		require.Equal(t, 1, st.CappedMerchants)

		// Advance 25 hours: budget resets and the 3rd card erases cleanly.
		a.clock.Advance(25 * time.Hour)
		st, err = worker.Pass(t.Context())
		require.NoError(t, err)
		require.Equal(t, 1, st.ErasedCards)
		require.Equal(t, 1, drainPendingMethodDeletes(t, a))

		// Re-running again with nothing left is an idempotent no-op.
		st, err = worker.Pass(t.Context())
		require.NoError(t, err)
		require.Zero(t, st.ErasedCards)

		// Retention-only breaker: tripping BreakerCardRetention halts card retention
		// while leaving BreakerActions (e.g. a customer subscription cancel) unblocked!
		_, err = rt.DestructiveAdmissions.TripCardRetentionBreaker(t.Context(), mid.UUID(), 5, 5, "simulated admission mismatch")
		require.NoError(t, err)

		// Another dead card waits because the retention-only breaker is open.
		c4 := saveStoredCard(t, a, a.aliceToken, pspID, journal.core.Tokenize(nmimock.Card{Brand: "visa", Last4: "2004", Exp: "1235"}))
		require.NoError(t, rt.DB.RunInMerchantScope(t.Context(), mid, "close-c4", func(ctx context.Context) error {
			_, err := payments.ApplyCardLifecycle(ctx, rt.DB.Gen(ctx), payments.CardEvent{
				MerchantID: mid.UUID(), PaymentMethodID: c4.ID.UUID(), Source: payments.SourceNMIACU, Advice: payments.AdviceClosed, At: a.clock.Now().UTC(),
			})
			return err
		}))
		a.clock.Advance(31 * 24 * time.Hour)
		// Re-trip because TripHold is 24h and we advanced 31d.
		_, err = rt.DestructiveAdmissions.TripCardRetentionBreaker(t.Context(), mid.UUID(), 5, 5, "simulated admission mismatch")
		require.NoError(t, err)
		st, err = worker.Pass(t.Context())
		require.NoError(t, err)
		require.Zero(t, st.ErasedCards, "retention-only breaker must halt card retention")
		require.Equal(t, 1, st.HeldMerchants)

		// Meanwhile, holds.Check for BreakerActions (subscription cancel) is NOT held!
		require.NoError(t, rt.DB.RunInMerchantScope(t.Context(), mid, "check-actions-unblocked", func(ctx context.Context) error {
			c, cerr := rt.Posture().Get(ctx, mid.UUID())
			require.NoError(t, cerr)
			actionsHold, cerr := internalholds.Check(ctx, rt.DB.Gen(ctx), c, internalholds.Work{
				Merchant: mid.UUID(), Write: true, Breaker: internalholds.BreakerActions,
			}, a.clock.Now().UTC())
			require.NoError(t, cerr)
			require.False(t, actionsHold.Held(), "retention-only breaker must never block BreakerActions (subscription cancels)")

			retHold, cerr := internalholds.Check(ctx, rt.DB.Gen(ctx), c, internalholds.Work{
				Merchant: mid.UUID(), Write: true, System: true, Armed: true, Breaker: internalholds.BreakerCardRetention,
			}, a.clock.Now().UTC())
			require.NoError(t, cerr)
			require.True(t, retHold.Held(), "retention-only breaker must hold BreakerCardRetention")
			require.Equal(t, incidents.HoldBreaker, retHold.Type)
			return nil
		}))
	})

	t.Run("OR-J12-S228/card-retention-preview-cli-reports-counts-without-mutating-state", func(t *testing.T) {
		a, journal := newNMIWorld(t)
		psps, err := invoke[*billing.ListPage[billing.PSP]](t.Context(), a.alpha, "ListPSPs", billing.PSPListParams{})
		require.NoError(t, err)
		pspID := psps.Items[0].ID
		rt := internalengine.Graph(a.engine).Runtime
		mid := a.alpha.MerchantID()
		now := a.clock.Now().UTC()

		cClosed := saveStoredCard(t, a, a.aliceToken, pspID, journal.core.Tokenize(nmimock.Card{Brand: "visa", Last4: "3001", Exp: "1235"}))
		cBlocked := saveStoredCard(t, a, a.aliceToken, pspID, journal.core.Tokenize(nmimock.Card{Brand: "visa", Last4: "3002", Exp: "1235"}))
		// Make cBlocked the customer's default so it reports as blocked.
		status, raw := a.request(t, http.MethodPut, "/v1/me/default-payment-method", a.aliceToken, billing.SetDefaultPaymentMethodParams{PaymentMethodID: cBlocked.ID})
		require.Equal(t, http.StatusOK, status, string(raw))

		require.NoError(t, rt.DB.RunInMerchantScope(t.Context(), mid, "seed-preview", func(ctx context.Context) error {
			q := rt.DB.Gen(ctx)
			_, err := payments.ApplyCardLifecycle(ctx, q, payments.CardEvent{
				MerchantID: mid.UUID(), PaymentMethodID: cClosed.ID.UUID(), Source: payments.SourceNMIACU, Advice: payments.AdviceClosed, At: now,
			})
			require.NoError(t, err)
			pmID := cBlocked.ID.UUID()
			require.NoError(t, payments.RecordAttempt(ctx, q, payments.Attempt{
				MerchantID: mid.UUID(), CustomerID: uuid.MustParse(a.alice.ID), PSPID: pspID.UUID(),
				Rail: "nmi", Kind: payments.AttemptKindCollection, Approved: false,
				Answer: decline.Evidence{Rail: "nmi", Code: "252", Text: "Pick up card - S"}, TransactionID: "txn-preview-comp",
				Amount: 1000000, Currency: "USD", At: now, PaymentMethodID: &pmID,
			}))
			vault, err := q.GetPSPVault(ctx, gen.GetPSPVaultParams{MerchantID: mid.UUID(), PspID: pspID.UUID()})
			require.NoError(t, err)
			pspUUID := pspID.UUID()
			require.NoError(t, payments.RecordRetiredCredential(ctx, q, payments.RetiredCredentialInput{
				MerchantID: mid.UUID(), Custodian: "nmi", CardVaultID: vault.ID, PSPID: &pspUUID,
				RailCustomerRef: "orphaned-vault-preview", RailMethodRef: "orphaned-bill-preview",
				VaultEnvironment: "test", Reason: payments.RetiredReasonCustodyRemap, RetiredAt: now,
			}))
			return nil
		}))

		var slug, env string
		require.NoError(t, a.pool.QueryRow(t.Context(),
			"SELECT slug, environment FROM "+pgx.Identifier{a.schema, "merchants"}.Sanitize()+" WHERE id = $1",
			mid.UUID()).Scan(&slug, &env))
		selector := slug
		if env != "" && env != "live" {
			selector = slug + ":" + env
		}
		asOf := now.Add(46 * 24 * time.Hour).UTC().Format(time.RFC3339)
		cmd := hostCLICommand(t, a.world, nil, "card-retention", "preview", "--merchant", selector, "--as-of", asOf)
		stdout, err := cmd.Output()
		if err != nil {
			var ee *exec.ExitError
			if errors.As(err, &ee) {
				require.NoError(t, err, string(ee.Stderr))
			}
			require.NoError(t, err)
		}

		var report payments.CardRetentionPreview
		require.NoError(t, json.Unmarshal(stdout, &report), string(stdout))
		require.Equal(t, 1, report.Closed.Due)
		require.Equal(t, 0, report.Closed.Blocked)
		require.Equal(t, 0, report.Compromised.Due)
		require.Equal(t, 1, report.Compromised.Blocked)
		require.Equal(t, 1, report.Superseded.Due)
		require.Equal(t, 2, report.TotalDue)
		require.Equal(t, 1, report.TotalBlocked)
		require.Equal(t, 1, report.BlockedByReason["live_mandate"], "default card holds an active unscheduled mandate: %+v", report.BlockedByReason)

		// Preview must mutate nothing: no actions queued, no cards erased, no vaults deleted.
		var actionCount int
		require.NoError(t, a.pool.QueryRow(t.Context(),
			"SELECT count(*) FROM "+pgx.Identifier{a.schema, "actions"}.Sanitize()+" WHERE merchant_id = $1 AND intent_type = 'method_delete'",
			mid.UUID()).Scan(&actionCount))
		require.Zero(t, actionCount)
		erasedAt, _, _, _, _ := readErasureRow(t, a, cClosed.ID.UUID())
		require.Nil(t, erasedAt)
		require.Len(t, journal.core.Vaults(), 2)
	})

	t.Run("OR-J12-S229/merchant-purge-erases-platform-vault-only-and-leaves-merchant-nmi-vault-untouched", func(t *testing.T) {
		a, journal, vendor := custodyWorld(t, true)
		armRetentionMerchant(t, a, ops.ProviderWritesFull, true)

		// Create one platform-custody PSP and one merchant-owned NMI PSP.
		platPSP, err := invoke[*billing.PSP](t.Context(), a.alphaRemote, "CreatePSP", nmiStoragePSP("platform"))
		require.NoError(t, err)
		nmiPSP, err := invoke[*billing.PSP](t.Context(), a.alphaRemote, "CreatePSP", nmiAccount("nmi-owned", "critical-purge-nmi"))
		require.NoError(t, err)
		setNewPayments(t, a, nmiPSP.ID, true)

		// Save one card in the platform vault and one card in the merchant's own NMI vault.
		platCard := saveStoredCard(t, a, a.aliceToken, platPSP.ID, vendor.collect(merchantBTTenant))
		_ = saveStoredCard(t, a, a.aliceToken, nmiPSP.ID, journal.core.Tokenize(nmimock.Card{Brand: "visa", Last4: "9001", Exp: "1235"}))

		var platToken string
		mid := a.alpha.MerchantID()
		require.NoError(t, a.pool.QueryRow(t.Context(),
			"SELECT rail_method_ref FROM "+pgx.Identifier{a.schema, "payment_methods"}.Sanitize()+" WHERE merchant_id = $1 AND id = $2",
			mid.UUID(), platCard.ID.UUID()).Scan(&platToken))
		require.NotEmpty(t, platToken)
		require.Len(t, journal.core.Vaults(), 1, "merchant NMI vault holds its card")

		rt := internalengine.Graph(a.engine).Runtime

		// A stale inventory with the true row count is refused before any
		// platform credential erasure is queued.
		stale, err := rt.Merchants.TakePurgeInventory(t.Context(), mid)
		require.NoError(t, err)
		_, err = a.pool.Exec(t.Context(), "INSERT INTO "+pgx.Identifier{a.schema, "customers"}.Sanitize()+" (merchant_id, id, key) VALUES ($1, $2, 'after-inventory')",
			mid.UUID(), uuid.New())
		require.NoError(t, err)
		_, err = rt.Merchants.Purge(t.Context(), mid, billing.PurgeMerchantParams{
			InventoryID:   stale.ID,
			ExpectRows:    stale.TotalRows + 1,
			ConfirmPhrase: stale.ConfirmPhrase,
			Actor:         "critical operator",
		})
		var staleErr *merchants.ErrPurgeInventoryStale
		require.ErrorAs(t, err, &staleErr)
		var erasures int
		require.NoError(t, a.pool.QueryRow(t.Context(),
			"SELECT count(*) FROM "+pgx.Identifier{a.schema, "actions"}.Sanitize()+" WHERE merchant_id = $1 AND intent_type = 'method_delete'",
			mid.UUID()).Scan(&erasures))
		require.Zero(t, erasures, "a stale inventory queues no erasure")

		// First purge attempt must refuse until platform-held credentials are erased,
		// while queueing durable erasure for the platform card.
		inv, err := rt.Merchants.TakePurgeInventory(t.Context(), mid)
		require.NoError(t, err)
		_, err = rt.Merchants.Purge(t.Context(), mid, billing.PurgeMerchantParams{
			InventoryID:   inv.ID,
			ExpectRows:    inv.TotalRows,
			ConfirmPhrase: inv.ConfirmPhrase,
			Actor:         "critical operator",
		})
		var blocked *merchants.ErrPurgeBlockedByPlatformCredentials
		require.ErrorAs(t, err, &blocked)
		require.EqualValues(t, 1, blocked.Remaining)
		require.Equal(t, 1, blocked.Queued)

		// Execute the queued platform method_delete action.
		require.Equal(t, 1, drainPendingMethodDeletes(t, a))
		erasedAt, by, reason, _, _ := readErasureRow(t, a, platCard.ID.UUID())
		require.NotNil(t, erasedAt)
		require.Equal(t, "purge", by)
		require.Equal(t, "merchant_purge", reason)

		vendor.mu.Lock()
		_, platStillInVault := vendor.tokens[platToken]
		vendor.mu.Unlock()
		require.False(t, platStillInVault, "platform-held token must be erased from platform vault")
		require.Len(t, journal.core.Vaults(), 1, "merchant-owned NMI vault must stay untouched")

		// Fresh inventory + second purge succeeds and deletes local rows,
		// while the merchant's own NMI vault STILL holds its card untouched!
		inv2, err := rt.Merchants.TakePurgeInventory(t.Context(), mid)
		require.NoError(t, err)
		purged, err := rt.Merchants.Purge(t.Context(), mid, billing.PurgeMerchantParams{
			InventoryID:   inv2.ID,
			ExpectRows:    inv2.TotalRows,
			ConfirmPhrase: inv2.ConfirmPhrase,
			Actor:         "critical operator",
		})
		require.NoError(t, err)
		require.Greater(t, purged.Rows, 0)
		require.Len(t, journal.core.Vaults(), 1, "merchant-owned NMI vault must remain untouched after merchant purge")
	})

	t.Run("OR-J12-S246/every-blocker-that-refuses-a-removal-holds-the-card-from-retention", func(t *testing.T) {
		c := newClaimWorld(t)
		mid := c.a.alpha.MerchantID()
		pspID := pspIDs(t, c.a.alpha)["nmi"]
		var priceID, productID uuid.UUID
		require.NoError(t, c.a.pool.QueryRow(t.Context(),
			"SELECT id, product_id FROM "+pgx.Identifier{c.a.schema, "prices"}.Sanitize()+" WHERE merchant_id = $1 AND key = 'nmi-weekly'",
			mid.UUID()).Scan(&priceID, &productID))

		type parityCase struct {
			name     string
			blocker  string
			customer billing.CustomerID
			vault    string
			cardID   uuid.UUID
		}
		cases := []parityCase{
			{name: "control"},
			{name: "live_subscription", blocker: "live_subscription"},
			{name: "unlinked_nmi_schedule", blocker: "nmi_schedule_dependency"},
			{name: "unresolved_provider_stop", blocker: "unresolved_provider_stop"},
			{name: "unresolved_action_naming_card", blocker: "pending_operation"},
			{name: "in_flight_subscription_action", blocker: "pending_operation"},
			{name: "open_payable", blocker: "open_payable"},
			{name: "unresolved_refund", blocker: "unresolved_refund"},
			{name: "customer_default", blocker: "customer_default"},
			{name: "live_mandate", blocker: "live_mandate"},
		}

		var book billing.DeclaredBilling
		for i := range cases {
			cases[i].customer = billing.CustomerID(uuid.New())
			cases[i].vault = c.p.core.AddVault(nmimock.Card{Brand: "visa", Last4: "4242", Exp: "1235"})
			book.Customers = append(book.Customers, billing.DeclaredCustomer{Customer: cases[i].customer})
			book.PaymentMethods = append(book.PaymentMethods, billing.DeclaredPaymentMethod{
				SourceID:        "ret-parity-" + cases[i].name,
				Customer:        cases[i].customer,
				Rail:            "nmi",
				RailCustomerRef: cases[i].vault,
				RailMethodRef:   c.p.core.Vault(cases[i].vault).BillingID,
			})
		}
		res := c.post(t, book)
		require.Empty(t, res.Blocked, "%v", res.Reasons)

		methodsTable := pgx.Identifier{c.a.schema, "payment_methods"}.Sanitize()
		byName := make(map[string]parityCase, len(cases))
		for i := range cases {
			require.NoError(t, c.a.pool.QueryRow(t.Context(),
				"SELECT id FROM "+methodsTable+" WHERE merchant_id = $1 AND rail_customer_ref = $2",
				mid.UUID(), cases[i].vault).Scan(&cases[i].cardID))
			byName[cases[i].name] = cases[i]
		}

		rt := internalengine.Graph(c.a.engine).Runtime
		now := c.a.clock.Now().UTC()
		require.NoError(t, rt.DB.RunInMerchantScope(t.Context(), mid, "close-parity-cards", func(ctx context.Context) error {
			q := rt.DB.Gen(ctx)
			for _, tc := range cases {
				_, err := payments.ApplyCardLifecycle(ctx, q, payments.CardEvent{
					MerchantID: mid.UUID(), PaymentMethodID: tc.cardID, Source: payments.SourceNMIACU, Advice: payments.AdviceClosed, At: now,
				})
				require.NoError(t, err)
			}
			return nil
		}))

		subsTable := pgx.Identifier{c.a.schema, "subscriptions"}.Sanitize()
		actionsTable := pgx.Identifier{c.a.schema, "actions"}.Sanitize()
		sessionsTable := pgx.Identifier{c.a.schema, "checkout_sessions"}.Sanitize()
		paymentsTable := pgx.Identifier{c.a.schema, "payments"}.Sanitize()
		customersTable := pgx.Identifier{c.a.schema, "customers"}.Sanitize()
		mandatesTable := pgx.Identifier{c.a.schema, "mandates"}.Sanitize()

		// (1) Live subscription paid by the card.
		tc := byName["live_subscription"]
		_, err := c.a.pool.Exec(t.Context(),
			"INSERT INTO "+subsTable+
				" (id, merchant_id, customer_id, product_id, price_id, status, rail, psp_id, collection_policy, card_subscription, payment_method_id, started_at, current_period_starts_at, current_period_ends_at) "+
				"VALUES ($1, $2, $3, $4, $5, 'active', 'nmi', $6, 'engine', true, $7, $8, $8, $9)",
			uuid.New(), mid.UUID(), tc.customer.UUID(), productID, priceID, pspID, tc.cardID, now, now.Add(7*claimDay))
		require.NoError(t, err)

		// (2) Unlinked live NMI schedule that may bill the card.
		tc = byName["unlinked_nmi_schedule"]
		schedStart := c.now.Add(-20 * claimDay)
		unlinkedSched := c.p.core.AddSchedule(nmimock.Schedule{
			Vault: tc.vault, Plan: "weekly", Amount: "10.00", Days: 7,
			Created: schedStart, NextBilling: c.now.Add(2 * claimDay), Order: "legacy-" + tc.vault,
		})
		c.p.core.AddScheduleSale(unlinkedSched, schedStart)
		res = c.post(t, billing.DeclaredBilling{
			Customers:     []billing.DeclaredCustomer{{Customer: tc.customer}},
			Subscriptions: []billing.DeclaredSubscription{c.subscription(claimed{customer: tc.customer, schedule: unlinkedSched}, "legacy-"+unlinkedSched, nil)},
		})
		require.Empty(t, res.Blocked, "%v", res.Reasons)

		// (3) Unresolved provider_cancel action for a subscription the card pays (cancel_at_period_end avoids category 1).
		tc = byName["unresolved_provider_stop"]
		stopSubID := uuid.New()
		_, err = c.a.pool.Exec(t.Context(),
			"INSERT INTO "+subsTable+
				" (id, merchant_id, customer_id, product_id, price_id, status, rail, psp_id, collection_policy, card_subscription, rail_subscription_id, payment_method_id, started_at, current_period_starts_at, current_period_ends_at, cancel_at_period_end, canceled_at, end_reason, provider_read_at) "+
				"VALUES ($1, $2, $3, $4, $5, 'active', 'nmi', $6, 'nmi_schedule', true, $7, $8, $9, $9, $10, true, $9, 'user', $9)",
			stopSubID, mid.UUID(), tc.customer.UUID(), productID, priceID, pspID, "sub-stop-"+stopSubID.String(), tc.cardID, now, now.Add(7*claimDay))
		require.NoError(t, err)
		stopActionID := uuid.New()
		_, err = c.a.pool.Exec(t.Context(),
			"INSERT INTO "+actionsTable+
				" (id, merchant_id, rail, psp_id, intent_type, subscription_id, idempotency_key, status, next_attempt_at, origin, payload) "+
				"VALUES ($1, $2, 'nmi', $3, 'provider_cancel', $4, $5, 'pending', $6, 'system', '{}'::jsonb)",
			stopActionID, mid.UUID(), pspID, stopSubID, "ret-parity-stop:"+stopActionID.String(), now.Add(time.Hour))
		require.NoError(t, err)

		// (4) Unresolved action naming the card.
		tc = byName["unresolved_action_naming_card"]
		opID := uuid.New()
		_, err = c.a.pool.Exec(t.Context(),
			"INSERT INTO "+actionsTable+
				" (id, merchant_id, rail, psp_id, intent_type, payment_method_id, idempotency_key, status, next_attempt_at, origin, payload) "+
				"VALUES ($1, $2, 'nmi', $3, 'account_updater', $4, $5, 'pending', $6, 'system', '{}'::jsonb)",
			opID, mid.UUID(), pspID, tc.cardID, "ret-parity-op:"+opID.String(), now.Add(time.Hour))
		require.NoError(t, err)

		// (5) In-flight action of a subscription the card pays (cancel_at_period_end avoids category 1).
		tc = byName["in_flight_subscription_action"]
		inFlightSubID := uuid.New()
		_, err = c.a.pool.Exec(t.Context(),
			"INSERT INTO "+subsTable+
				" (id, merchant_id, customer_id, product_id, price_id, status, rail, psp_id, collection_policy, card_subscription, payment_method_id, started_at, current_period_starts_at, current_period_ends_at, cancel_at_period_end, canceled_at, end_reason) "+
				"VALUES ($1, $2, $3, $4, $5, 'active', 'nmi', $6, 'engine', true, $7, $8, $8, $9, true, $8, 'user')",
			inFlightSubID, mid.UUID(), tc.customer.UUID(), productID, priceID, pspID, tc.cardID, now, now.Add(7*claimDay))
		require.NoError(t, err)
		inFlightActionID := uuid.New()
		_, err = c.a.pool.Exec(t.Context(),
			"INSERT INTO "+actionsTable+
				" (id, merchant_id, rail, psp_id, intent_type, subscription_id, idempotency_key, status, next_attempt_at, lease_expires_at, origin, payload) "+
				"VALUES ($1, $2, 'nmi', $3, 'subscription_collection', $4, $5, 'in_flight', $6, $6, 'system', '{}'::jsonb)",
			inFlightActionID, mid.UUID(), pspID, inFlightSubID, "ret-parity-inflight:"+inFlightActionID.String(), now.Add(time.Hour))
		require.NoError(t, err)

		// (6) Open payable naming the card.
		tc = byName["open_payable"]
		_, err = c.a.pool.Exec(t.Context(),
			"INSERT INTO "+sessionsTable+
				" (id, merchant_id, customer_id, origin, status, currency, subtotal, discount_amount, shipping_amount, tax_amount, tax_inclusive_amount, total, tax_provider, tax_exempt, payment_method_id, payment_status, expires_at) "+
				"VALUES ($1, $2, $3, 'customer', 'open', 'USD', 10000000, 0, 0, 0, 0, 10000000, 'none', 'none', $4, 'processing', $5)",
			uuid.New(), mid.UUID(), tc.customer.UUID(), tc.cardID, now.Add(time.Hour))
		require.NoError(t, err)

		// (7) Unresolved refund of a payment charged to the card.
		tc = byName["unresolved_refund"]
		refundSessionID := uuid.New()
		_, err = c.a.pool.Exec(t.Context(),
			"INSERT INTO "+sessionsTable+
				" (id, merchant_id, customer_id, origin, status, currency, subtotal, discount_amount, shipping_amount, tax_amount, tax_inclusive_amount, total, tax_provider, tax_exempt, payment_status, expires_at, expired_at) "+
				"VALUES ($1, $2, $3, 'customer', 'expired', 'USD', 10000000, 0, 0, 0, 0, 10000000, 'none', 'none', 'requires_payment_method', $4, $4)",
			refundSessionID, mid.UUID(), tc.customer.UUID(), now)
		require.NoError(t, err)
		origPayID := uuid.New()
		_, err = c.a.pool.Exec(t.Context(),
			"INSERT INTO "+paymentsTable+
				" (id, merchant_id, customer_id, channel, rail, psp_id, transaction_id, amount, currency, occurred_at, checkout_session_id, payment_method_id) "+
				"VALUES ($1, $2, $3, 'rail', 'nmi', $4, $5, 10000000, 'USD', $6, $7, $8)",
			origPayID, mid.UUID(), tc.customer.UUID(), pspID, "txn-parity-orig-"+origPayID.String(), now.Add(-claimDay), refundSessionID, tc.cardID)
		require.NoError(t, err)
		refundPayID := uuid.New()
		_, err = c.a.pool.Exec(t.Context(),
			"INSERT INTO "+paymentsTable+
				" (id, merchant_id, customer_id, channel, rail, psp_id, transaction_id, amount, currency, status, reversal_kind, refunded_payment_id, refund_reason, occurred_at, checkout_session_id) "+
				"VALUES ($1, $2, $3, 'rail', 'nmi', $4, $5, -10000000, 'USD', 'pending', 'refund', $6, 'requested_by_customer', $7, $8)",
			refundPayID, mid.UUID(), tc.customer.UUID(), pspID, "txn-parity-refund-"+refundPayID.String(), origPayID, now, refundSessionID)
		require.NoError(t, err)
		refundActionID := uuid.New()
		_, err = c.a.pool.Exec(t.Context(),
			"INSERT INTO "+actionsTable+
				" (id, merchant_id, rail, psp_id, intent_type, payment_id, idempotency_key, status, next_attempt_at, origin, payload) "+
				"VALUES ($1, $2, 'nmi', $3, 'refund', $4, $5, 'pending', $6, 'system', '{}'::jsonb)",
			refundActionID, mid.UUID(), pspID, origPayID, "ret-parity-refund:"+refundActionID.String(), now.Add(time.Hour))
		require.NoError(t, err)

		// (8) Card is the customer's default.
		tc = byName["customer_default"]
		_, err = c.a.pool.Exec(t.Context(),
			"UPDATE "+customersTable+" SET default_payment_method_id = $3 WHERE merchant_id = $1 AND id = $2",
			mid.UUID(), tc.customer.UUID(), tc.cardID)
		require.NoError(t, err)

		// (9) Live recurring or unscheduled mandate on the card.
		tc = byName["live_mandate"]
		_, err = c.a.pool.Exec(t.Context(),
			"INSERT INTO "+mandatesTable+
				" (id, merchant_id, customer_id, payment_method_id, psp_id, rail, kind, status, card_brand, accepted_at) "+
				"VALUES ($1, $2, $3, $4, $5, 'nmi', 'unscheduled', 'active', 'visa', $6)",
			uuid.New(), mid.UUID(), tc.customer.UUID(), tc.cardID, pspID, now)
		require.NoError(t, err)

		evalAt := now.Add(retention.ClosedCardRetention + time.Hour)
		require.NoError(t, rt.DB.RunInMerchantScope(t.Context(), mid, "check-retention-parity", func(ctx context.Context) error {
			q := rt.DB.Gen(ctx)
			ids := make([]uuid.UUID, len(cases))
			for i, tc := range cases {
				ids[i] = tc.cardID
			}
			facts, err := payments.LoadCardRetentionFacts(ctx, q, mid.UUID(), ids, evalAt)
			require.NoError(t, err)
			byID := make(map[uuid.UUID]payments.CardRetentionFacts, len(facts))
			for _, f := range facts {
				byID[f.ID] = f
			}
			for _, tc := range cases {
				f, ok := byID[tc.cardID]
				require.True(t, ok, "category %s: card missing from LoadCardRetentionFacts", tc.name)
				delErr := intents.CheckDeletionMethodUnused(ctx, q, mid.UUID(), tc.cardID, 0, true, evalAt)
				dec := payments.EvaluateCardRetention(f, evalAt)
				if tc.blocker != "" {
					require.ErrorIs(t, delErr, payments.ErrPaymentMethodInUse, "category %s: CheckDeletionMethodUnused must block", tc.name)
					require.Equal(t, payments.CardRetentionBlocked, dec.Action, "category %s: EvaluateCardRetention must block (got action=%s blocker=%q)", tc.name, dec.Action, dec.Blocker)
				} else {
					require.NoError(t, delErr, "category %s: CheckDeletionMethodUnused must allow", tc.name)
					require.Equal(t, payments.CardRetentionErase, dec.Action, "category %s: EvaluateCardRetention must erase (got action=%s blocker=%q)", tc.name, dec.Action, dec.Blocker)
				}
				require.Equal(t, tc.blocker, dec.Blocker, "category %s", tc.name)
			}
			return nil
		}))
	})
}
