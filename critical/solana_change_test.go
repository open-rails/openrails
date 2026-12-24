//go:build integration

package critical_test

import (
	"encoding/json"
	"net/http"
	"testing"
	"time"

	solanago "github.com/gagliardetto/solana-go"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/catalog"
	"github.com/open-rails/openrails/internal/incidents"
	"github.com/open-rails/openrails/internal/solanafake"
	"github.com/riverqueue/river"
	"github.com/stretchr/testify/require"
)

// planTier adds a plan to the subscribed product's tier group: gold costs
// more per hour than the 10 USD weekly plan, basic less.
func (s *solanaWorld) planTier(t *testing.T, sub *billing.Subscription, key string, rank int, amount int64, hours int) *billing.Price {
	t.Helper()
	_, err := invoke[*billing.Product](t.Context(), s.alpha, "UpdateProduct", sub.ProductID, billing.UpdateProductParams{TierGroup: catalog.Value("chain-plans"), TierRank: catalog.Value(2)})
	require.NoError(t, err)
	product, err := invoke[*billing.Product](t.Context(), s.alpha, "CreateProduct", billing.CreateProductParams{Key: "chain-" + key, DisplayName: "Chain " + key, Ownership: catalog.OwnershipUnique,
		TierGroup: ptr("chain-plans"), TierRank: rank, Entitlements: []string{"chain:" + key}})
	require.NoError(t, err)
	price, err := invoke[*billing.Price](t.Context(), s.alpha, "CreatePrice", billing.CreatePriceParams{ProductID: product.ID, Currency: "USD", Kind: "fixed", FixedPriceTerms: &billing.FixedPriceTerms{UnitAmount: decUSD(amount), SellVia: []catalog.SellVia{catalog.SellViaSolana},
		BillingIntervalHours: ptr(hours), AccessDurationHours: ptr(hours)}})
	require.NoError(t, err)
	return price
}

// prepareChange asks for the plan change and signs its transaction as the
// subscriber's wallet does. Nothing is sent.
func (s *solanaWorld) prepareChange(t *testing.T, sub *billing.Subscription, price *billing.Price) (billing.SubscriptionChange, *solanago.Transaction) {
	t.Helper()
	status, raw := s.request(t, http.MethodPost, "/v1/me/subscriptions/"+sub.ID.String()+"/change", s.aliceToken, map[string]any{"price_id": price.ID})
	require.Equal(t, http.StatusOK, status, string(raw))
	var change billing.SubscriptionChange
	require.NoError(t, json.Unmarshal(raw, &change))
	require.Equal(t, "requires_action", change.Status)
	require.NotNil(t, change.NextAction)
	require.Equal(t, "solana_sign_transactions", change.NextAction.Type)
	require.Len(t, change.NextAction.Transactions, 1)
	tx, err := solanago.TransactionFromBase64(change.NextAction.Transactions[0])
	require.NoError(t, err)
	_, err = tx.PartialSign(func(key solanago.PublicKey) *solanago.PrivateKey {
		if key.Equals(s.payer.PublicKey()) {
			return &s.payer.PrivateKey
		}
		return nil
	})
	require.NoError(t, err)
	require.NoError(t, tx.VerifySignatures())
	return change, tx
}

// confirmChange repeats the change request with the landed signature.
func (s *solanaWorld) confirmChange(t *testing.T, sub *billing.Subscription, price *billing.Price, signature string) billing.SubscriptionChange {
	t.Helper()
	status, raw := s.request(t, http.MethodPost, "/v1/me/subscriptions/"+sub.ID.String()+"/change", s.aliceToken, map[string]any{"price_id": price.ID, "signature": signature})
	require.Equal(t, http.StatusOK, status, string(raw))
	var change billing.SubscriptionChange
	require.NoError(t, json.Unmarshal(raw, &change))
	require.Equal(t, "succeeded", change.Status)
	require.NotNil(t, change.SubscriptionID)
	return change
}

// changeOperations are the statuses of the pending-change operations, oldest first.
func (s *solanaWorld) changeOperations(t *testing.T) []string {
	t.Helper()
	rows, err := s.pool.Query(t.Context(), "SELECT status FROM "+pgx.Identifier{s.schema, "actions"}.Sanitize()+" WHERE intent_type = 'tier_change' ORDER BY created_at, id")
	require.NoError(t, err)
	statuses, err := pgx.CollectRows(rows, pgx.RowTo[string])
	require.NoError(t, err)
	return statuses
}

// look runs the operations due at the scenario's clock, delay later.
func (s *solanaWorld) look(t *testing.T, fleet *river.Client[pgx.Tx], delay time.Duration) {
	t.Helper()
	settleOperations(t, fleet)
	s.clock.Advance(delay)
	wakeOperations(t, fleet)
}

// changedTo waits for the customer's one active subscription to be on price
// and returns it; the subscription changed from is canceled.
func (s *solanaWorld) changedTo(t *testing.T, from *billing.Subscription, price *billing.Price) *billing.Subscription {
	t.Helper()
	var active *billing.Subscription
	eventually(t, func() bool {
		subs, err := invoke[*billing.ListPage[billing.Subscription]](t.Context(), s.alpha, "ListSubscriptions", billing.SubscriptionListParams{CustomerID: from.CustomerID, Status: billing.SubscriptionActive})
		if err != nil || len(subs.Items) != 1 || *subs.Items[0].PriceID != price.ID {
			return false
		}
		active, err = s.alpha.Subscriptions().Get(t.Context(), subs.Items[0].ID)
		return err == nil
	}, 20*time.Second, 20*time.Millisecond, "the landed change is recorded from the chain")
	old, err := s.alpha.Subscriptions().Get(t.Context(), from.ID)
	require.NoError(t, err)
	require.Equal(t, billing.SubscriptionEnded, old.Status)
	require.NotEqual(t, from.ID, active.ID)
	require.Equal(t, billing.RailSolana, active.Rail)
	return active
}

func (s *solanaWorld) entitled(t *testing.T, customer billing.CustomerID, entitlement string) bool {
	t.Helper()
	access, err := s.alpha.Entitlements().Check(t.Context(), billing.CheckEntitlementsParams{CustomerID: customer, Entitlements: []string{entitlement}})
	require.NoError(t, err)
	return access.Entitlements[entitlement]
}

// charges are the amounts of the customer's succeeded payments of more than
// nothing that signature settled.
func (s *solanaWorld) charges(t *testing.T, customer billing.CustomerID, signature string) []int64 {
	t.Helper()
	payments, err := invoke[*billing.ListPage[billing.Payment]](t.Context(), s.alpha, "ListPayments", billing.PaymentListParams{CustomerID: customer})
	require.NoError(t, err)
	var amounts []int64
	for _, payment := range payments.Items {
		if payment.TransactionID == signature {
			if amt := parseUSD(t, payment.Amount); amt > 0 {
				require.Equal(t, billing.PaymentSucceeded, payment.Status)
				amounts = append(amounts, amt)
			}
		}
	}
	return amounts
}

func (s *solanaWorld) unbooked(t *testing.T) []billing.Incident {
	t.Helper()
	page, err := invoke[*billing.ListPage[billing.Incident]](t.Context(), s.alpha, "ListIncidents", billing.IncidentListParams{Type: incidents.LedgerUnbooked})
	require.NoError(t, err)
	return page.Items
}

func TestSolanaPlanChanges(t *testing.T) {
	usdc := solanago.MustPublicKeyFromBase58(solanafake.DevnetUSDCMint)
	t.Run("OR-J37-S64/an-upgrade-the-wallet-lands-and-never-confirms-is-recorded-from-the-chain", func(t *testing.T) {
		s := newSolanaWorld(t, true)
		_, sub := s.subscribe(t)
		gold := s.planTier(t, sub, "gold", 3, amount("40 USD"), 336)
		for _, body := range []map[string]any{{"quantity": 2}, {"price_id": gold.ID}} {
			for _, id := range []billing.SubscriptionID{sub.ID, billing.SubscriptionID(uuid.New())} {
				status, raw := s.request(t, http.MethodPost, "/v1/me/subscriptions/"+id.String()+"/change", s.bobToken, body, map[string]string{"Idempotency-Key": "non-owner-change"})
				require.Equal(t, http.StatusNotFound, status, string(raw))
				var response struct {
					Error billing.ErrorDetails `json:"error"`
				}
				require.NoError(t, json.Unmarshal(raw, &response))
				require.Equal(t, billing.CodeResourceNotFound, response.Error.Code)
				require.Equal(t, "subscription not found", response.Error.Message)
				require.Equal(t, ptr("subscription"), response.Error.Param)
			}
		}
		fleet := startFleet(t, s.world)
		settleOperations(t, fleet)

		change, tx := s.prepareChange(t, sub, gold)
		require.Equal(t, "now", change.Effective)
		dueNow := parseUSD(t, change.AmountDueNow)
		require.Positive(t, dueNow)
		require.Equal(t, []string{"pending"}, s.changeOperations(t), "the change is durable before the wallet signs")
		confirmStatus, confirmRaw := s.request(t, http.MethodPost, "/v1/me/subscriptions/"+sub.ID.String()+"/confirm", s.aliceToken, map[string]any{})
		require.Equal(t, http.StatusConflict, confirmStatus, string(confirmRaw))
		landedAt := s.clock.Now()
		sig, err := s.node.Land(tx, landedAt)
		require.NoError(t, err)
		// The tab closes: no request names the signature.
		s.look(t, fleet, 10*time.Second)
		upgraded := s.changedTo(t, sub, gold)
		sameInstant(t, landedAt.Add(336*time.Hour), *upgraded.CurrentPeriodEndsAt)
		require.True(t, s.entitled(t, sub.CustomerID, "chain:gold"))
		require.Equal(t, []int64{dueNow}, s.charges(t, sub.CustomerID, sig.String()), "the landed transaction is the upgrade's one payment")
		require.EqualValues(t, 10_000_000+dueNow, s.node.Balance(s.treasury.PublicKey(), usdc))
		settleOperations(t, fleet)
		require.Equal(t, []string{"succeeded"}, s.changeOperations(t))
		var payloadPresent bool
		require.NoError(t, s.pool.QueryRow(t.Context(),
			"SELECT payload IS NOT NULL FROM "+pgx.Identifier{s.schema, "actions"}.Sanitize()+
				" WHERE intent_type = 'tier_change' AND rail = 'solana' AND status = 'succeeded'").Scan(&payloadPresent))
		require.False(t, payloadPresent, "succeeded Solana tier_change prunes its payload")

		// The old period ends: its pull is not sent, and nothing is revoked.
		sends := s.wire.sends()
		s.look(t, fleet, sub.CurrentPeriodEndsAt.Add(pullMargin).Sub(s.clock.Now()))
		settleOperations(t, fleet)
		require.Equal(t, sends, s.wire.sends(), "the subscription changed from is never pulled again")
		require.True(t, s.entitled(t, sub.CustomerID, "chain:gold"))

		// The new plan is pulled at its own renewal.
		due := *upgraded.CurrentPeriodEndsAt
		s.look(t, fleet, due.Add(pullMargin).Sub(s.clock.Now()))
		eventually(t, func() bool {
			current, err := s.alpha.Subscriptions().Get(t.Context(), upgraded.ID)
			return err == nil && current.CurrentPeriodEndsAt != nil && current.CurrentPeriodEndsAt.After(due)
		}, 20*time.Second, 20*time.Millisecond, "the new plan renews")
		require.EqualValues(t, 50_000_000+dueNow, s.node.Balance(s.treasury.PublicKey(), usdc))
		require.True(t, s.entitled(t, sub.CustomerID, "chain:gold"))
		require.Empty(t, s.unbooked(t))
	})
	t.Run("OR-J37-S65/a-downgrade-the-wallet-lands-and-never-confirms-is-recorded-from-the-chain", func(t *testing.T) {
		s := newSolanaWorld(t, true)
		_, sub := s.subscribe(t)
		basic := s.planTier(t, sub, "basic", 1, amount("5 USD"), 168)
		fleet := startFleet(t, s.world)
		settleOperations(t, fleet)

		change, tx := s.prepareChange(t, sub, basic)
		require.Equal(t, "period_end", change.Effective)
		require.Equal(t, decUSD(0), change.AmountDueNow)
		sig, err := s.node.Land(tx, s.clock.Now())
		require.NoError(t, err)
		s.look(t, fleet, 10*time.Second)
		downgraded := s.changedTo(t, sub, basic)
		sameInstant(t, *sub.CurrentPeriodEndsAt, *downgraded.CurrentPeriodEndsAt, "the lower plan takes over when the paid period ends")
		require.True(t, s.entitled(t, sub.CustomerID, "chain:basic"))
		require.Empty(t, s.charges(t, sub.CustomerID, sig.String()), "a downgrade charges nothing")
		require.EqualValues(t, 10_000_000, s.node.Balance(s.treasury.PublicKey(), usdc))

		// At the old period end the new plan is pulled, the old one is not.
		due := *downgraded.CurrentPeriodEndsAt
		sends := s.wire.sends()
		s.look(t, fleet, due.Add(pullMargin).Sub(s.clock.Now()))
		eventually(t, func() bool {
			current, err := s.alpha.Subscriptions().Get(t.Context(), downgraded.ID)
			return err == nil && current.CurrentPeriodEndsAt != nil && current.CurrentPeriodEndsAt.After(due)
		}, 20*time.Second, 20*time.Millisecond, "the lower plan renews")
		settleOperations(t, fleet)
		require.Equal(t, sends+1, s.wire.sends())
		require.EqualValues(t, 15_000_000, s.node.Balance(s.treasury.PublicKey(), usdc))
		require.True(t, s.entitled(t, sub.CustomerID, "chain:basic"))
		require.Empty(t, s.unbooked(t))
	})
	t.Run("OR-J37-S66/a-prepared-change-that-never-landed-is-released", func(t *testing.T) {
		s := newSolanaWorld(t, true)
		_, sub := s.subscribe(t)
		gold := s.planTier(t, sub, "gold", 3, amount("40 USD"), 336)
		fleet := startFleet(t, s.world)
		settleOperations(t, fleet)

		// The wallet is shown the transaction and never sends it.
		s.prepareChange(t, sub, gold)
		s.look(t, fleet, 10*time.Second)
		settleOperations(t, fleet)
		require.Equal(t, []string{"pending"}, s.changeOperations(t), "its blockhash can still land: the change stays pending")

		// The cluster finalizes past the last block that could include it.
		s.node.AdvanceBlocks(200)
		s.look(t, fleet, time.Minute)
		eventually(t, func() bool {
			states := s.changeOperations(t)
			return len(states) == 1 && states[0] == "superseded"
		}, 20*time.Second, 20*time.Millisecond, "a change proven never to have landed is released")
		current, err := s.alpha.Subscriptions().Get(t.Context(), sub.ID)
		require.NoError(t, err)
		require.Equal(t, billing.SubscriptionActive, current.Status)
		require.Equal(t, sub.PriceID, current.PriceID)
		require.False(t, s.entitled(t, sub.CustomerID, "chain:gold"))

		// The subscription renews on its own plan as if nothing was asked.
		due := *sub.CurrentPeriodEndsAt
		s.look(t, fleet, due.Add(pullMargin).Sub(s.clock.Now()))
		s.renewed(t, sub, s.clock.Now().Add(168*time.Hour))
	})
	t.Run("OR-J37-S67/a-confirm-that-arrives-and-the-chain-read-record-one-change", func(t *testing.T) {
		s := newSolanaWorld(t, true)
		_, sub := s.subscribe(t)
		gold := s.planTier(t, sub, "gold", 3, amount("40 USD"), 336)
		fleet := startFleet(t, s.world)
		settleOperations(t, fleet)

		change, tx := s.prepareChange(t, sub, gold)
		sig, err := s.node.Land(tx, s.clock.Now())
		require.NoError(t, err)
		confirmed := s.confirmChange(t, sub, gold, sig.String())
		require.Equal(t, change.AmountDueNow, confirmed.AmountDueNow)
		upgraded := s.changedTo(t, sub, gold)
		require.Equal(t, upgraded.ID, *confirmed.SubscriptionID)

		// The operation reads the chain afterwards and finds the change recorded.
		s.look(t, fleet, 10*time.Second)
		eventually(t, func() bool {
			states := s.changeOperations(t)
			return len(states) == 1 && states[0] == "succeeded"
		}, 20*time.Second, 20*time.Millisecond, "the chain read settles the same change")
		settleOperations(t, fleet)
		// A confirm arriving after the chain read answers the same change.
		again := s.confirmChange(t, sub, gold, sig.String())
		require.Equal(t, *confirmed.SubscriptionID, *again.SubscriptionID)
		s.changedTo(t, sub, gold)
		dueNow := parseUSD(t, change.AmountDueNow)
		require.Equal(t, []int64{dueNow}, s.charges(t, sub.CustomerID, sig.String()), "one upgrade charge")
		require.EqualValues(t, 10_000_000+dueNow, s.node.Balance(s.treasury.PublicKey(), usdc))
		require.Empty(t, s.unbooked(t))
	})
	t.Run("OR-J37-S98/a-confirm-before-the-change-is-final-is-in-flight-and-a-repeat-settles-it-once", func(t *testing.T) {
		s := newSolanaWorld(t, true)
		_, sub := s.subscribe(t)
		gold := s.planTier(t, sub, "gold", 3, amount("40 USD"), 336)
		fleet := startFleet(t, s.world)
		settleOperations(t, fleet)

		change, tx := s.prepareChange(t, sub, gold)
		sig, err := s.node.LandConfirmed(tx, s.clock.Now())
		require.NoError(t, err)
		confirm := func() (int, []byte) {
			return s.request(t, http.MethodPost, "/v1/me/subscriptions/"+sub.ID.String()+"/change", s.aliceToken,
				map[string]any{"price_id": gold.ID, "signature": sig.String()}, map[string]string{"Idempotency-Key": "gold-change"})
		}

		// Confirmed is not final: the change is unresolved, not refused.
		status, raw := confirm()
		require.Equal(t, http.StatusConflict, status, string(raw))
		var refusal struct {
			Error billing.ErrorDetails `json:"error"`
		}
		require.NoError(t, json.Unmarshal(raw, &refusal))
		require.Equal(t, billing.CodeSubscriptionChangeInFlight, refusal.Error.Code)
		require.Equal(t, []string{"pending"}, s.changeOperations(t))
		current, err := s.alpha.Subscriptions().Get(t.Context(), sub.ID)
		require.NoError(t, err)
		require.Equal(t, billing.SubscriptionActive, current.Status)
		require.Equal(t, sub.PriceID, current.PriceID)
		require.Empty(t, s.charges(t, sub.CustomerID, sig.String()))

		// Finalized, the same confirm records the change once.
		s.node.Finalize(sig.String())
		status, raw = confirm()
		require.Equal(t, http.StatusOK, status, string(raw))
		var confirmed billing.SubscriptionChange
		require.NoError(t, json.Unmarshal(raw, &confirmed))
		require.Equal(t, "succeeded", confirmed.Status)
		upgraded := s.changedTo(t, sub, gold)
		require.Equal(t, upgraded.ID, *confirmed.SubscriptionID)
		status, raw = confirm()
		require.Equal(t, http.StatusOK, status, string(raw))
		dueNow := parseUSD(t, change.AmountDueNow)
		require.Equal(t, []int64{dueNow}, s.charges(t, sub.CustomerID, sig.String()), "one upgrade charge")
		require.EqualValues(t, 10_000_000+dueNow, s.node.Balance(s.treasury.PublicKey(), usdc))
		require.Empty(t, s.unbooked(t))
	})
	t.Run("OR-J37-S68/a-pull-due-while-its-change-is-pending-waits-for-it-and-cancels-nothing", func(t *testing.T) {
		s := newSolanaWorld(t, true)
		_, sub := s.subscribe(t)
		gold := s.planTier(t, sub, "gold", 3, amount("40 USD"), 336)
		fleet := startFleet(t, s.world)
		settleOperations(t, fleet)

		// The change lands and no finalized read shows it yet; no request
		// names its signature.
		_, tx := s.prepareChange(t, sub, gold)
		sig, err := s.node.LandConfirmed(tx, s.clock.Now())
		require.NoError(t, err)

		// The old period ends: its pull waits for the pending change, which
		// may take the period, and signs nothing.
		sends := s.wire.sends()
		s.look(t, fleet, sub.CurrentPeriodEndsAt.Add(pullMargin).Sub(s.clock.Now()))
		settleOperations(t, fleet)
		require.Equal(t, sends, s.wire.sends(), "the old subscription's pull waits for the pending change")
		current, err := s.alpha.Subscriptions().Get(t.Context(), sub.ID)
		require.NoError(t, err)
		require.Equal(t, billing.SubscriptionActive, current.Status, "a pull waiting on a plan change is no cancellation")
		require.True(t, s.entitled(t, sub.CustomerID, "chain:paid"))
		require.Equal(t, []string{"pending"}, s.changeOperations(t))

		// The change finalizes and is recorded; the customer kept access throughout.
		s.node.Finalize(sig.String())
		s.look(t, fleet, 10*time.Minute)
		s.changedTo(t, sub, gold)
		require.True(t, s.entitled(t, sub.CustomerID, "chain:gold"))
		settleOperations(t, fleet)
		require.Equal(t, sends, s.wire.sends(), "the old period is never pulled")
		require.Empty(t, s.unbooked(t))
	})
	t.Run("OR-J37-S91/an-operator-cancel-leaves-a-plan-change-the-wallet-may-still-land", func(t *testing.T) {
		s := newSolanaWorld(t, true)
		_, sub := s.subscribe(t)
		gold := s.planTier(t, sub, "gold", 3, amount("40 USD"), 336)
		fleet := startFleet(t, s.world)
		settleOperations(t, fleet)
		operations := pgx.Identifier{s.schema, "actions"}.Sanitize()

		// The wallet holds the transaction: no cancel ends the change.
		change, tx := s.prepareChange(t, sub, gold)
		var id uuid.UUID
		require.NoError(t, s.pool.QueryRow(t.Context(), "SELECT id FROM "+operations+" WHERE intent_type = 'tier_change'").Scan(&id))
		for _, filter := range []billing.CancelProviderOperationsParams{
			{Type: "tier_change", Reason: "set aside"},
			{IDs: []billing.ProviderOperationID{billing.ProviderOperationID(id)}, Reason: "set aside"},
		} {
			result, err := invoke[*billing.ProviderOperationCancelResult](t.Context(), s.alpha, "CancelProviderOperations", filter)
			require.NoError(t, err)
			require.Empty(t, result.Canceled)
			require.Len(t, result.Skipped, 1)
		}
		require.Equal(t, []string{"pending"}, s.changeOperations(t))

		// It lands after all and is recorded, its charge with it.
		sig, err := s.node.Land(tx, s.clock.Now())
		require.NoError(t, err)
		s.look(t, fleet, 10*time.Second)
		s.changedTo(t, sub, gold)
		require.True(t, s.entitled(t, sub.CustomerID, "chain:gold"))
		require.Equal(t, []int64{parseUSD(t, change.AmountDueNow)}, s.charges(t, sub.CustomerID, sig.String()))

		// One proven never to land is canceled.
		psps, err := invoke[*billing.ListPage[billing.PSP]](t.Context(), s.alpha, "ListPSPs", billing.PSPListParams{})
		require.NoError(t, err)
		var psp billing.PSPID
		for _, p := range psps.Items {
			if p.Rail == billing.RailSolana {
				psp = p.ID
			}
		}
		var expired uuid.UUID
		require.NoError(t, s.pool.QueryRow(t.Context(), "INSERT INTO "+operations+
			" (merchant_id, rail, intent_type, idempotency_key, status, next_attempt_at, origin, psp_id, result_evidence)"+
			" VALUES ($1, 'solana', 'tier_change', $2, 'pending', now() + interval '1 day', 'user', $3, jsonb_build_object('never_landed', now()::text)) RETURNING id",
			s.alpha.MerchantID().UUID(), "critical-"+uuid.NewString(), psp.UUID()).Scan(&expired))
		result, err := invoke[*billing.ProviderOperationCancelResult](t.Context(), s.alpha, "CancelProviderOperations", billing.CancelProviderOperationsParams{IDs: []billing.ProviderOperationID{billing.ProviderOperationID(expired)}, Reason: "expired"})
		require.NoError(t, err)
		require.Len(t, result.Canceled, 1)
		require.Empty(t, s.unbooked(t))
	})
	t.Run("OR-J37-S79/an-upgrade-after-a-pulled-renewal-credits-what-the-pull-paid", func(t *testing.T) {
		// The crank pulls the second week's $10; halfway through it the
		// customer upgrades to $40 a fortnight: its unused half, $5, is credited.
		s := newSolanaWorld(t, true)
		_, sub := s.subscribe(t)
		due := *sub.CurrentPeriodEndsAt
		fleet := startFleet(t, s.world)
		settleOperations(t, fleet)
		s.clock.advanceTo(due.Add(pullMargin))
		pulledAt := s.clock.Now()
		wakeOperations(t, fleet)
		s.renewed(t, sub, pulledAt.Add(168*time.Hour))
		settleOperations(t, fleet)
		renewed, err := s.alpha.Subscriptions().Get(t.Context(), sub.ID)
		require.NoError(t, err)
		sameInstant(t, pulledAt, *renewed.CurrentPeriodStartsAt)
		lines := s.pool.QueryRow(t.Context(), "SELECT count(*) FROM "+pgx.Identifier{s.schema, "invoice_lines"}.Sanitize()+
			" WHERE merchant_id = $1 AND subscription_id = $2 AND service_starts_at = $3 AND service_ends_at = $4 AND amount = 10000000",
			s.alpha.MerchantID().UUID(), sub.ID.UUID(), pulledAt, pulledAt.Add(168*time.Hour))
		var served int
		require.NoError(t, lines.Scan(&served))
		require.Equal(t, 1, served, "the pulled renewal's invoice line serves the period it paid")

		gold := s.planTier(t, sub, "gold", 3, amount("40 USD"), 336)
		s.clock.Advance(84 * time.Hour)
		change, _ := s.prepareChange(t, sub, gold)
		require.Equal(t, "now", change.Effective)
		require.Equal(t, decUSD(35_000_000), change.AmountDueNow, "$40 less the pulled period's unused $5")
	})
	t.Run("OR-J37-S85/a-plan-change-and-the-renewal-pull-never-both-take-a-period", func(t *testing.T) {
		t.Run("a-change-prepared-before-the-pull", func(t *testing.T) {
			s := newSolanaWorld(t, true)
			_, sub := s.subscribe(t)
			gold := s.planTier(t, sub, "gold", 3, amount("40 USD"), 336)
			fleet := startFleet(t, s.world)
			settleOperations(t, fleet)
			// Thirty seconds past the period end, before its pull is due, the
			// customer prepares an upgrade (which lazily mints the target Plan PDA).
			s.clock.advanceTo(sub.CurrentPeriodEndsAt.Add(30 * time.Second))
			change, tx := s.prepareChange(t, sub, gold)
			sends := s.wire.sends()
			// The pull comes due and waits for the pending change.
			s.look(t, fleet, 30*time.Second)
			settleOperations(t, fleet)
			require.Equal(t, sends, s.wire.sends(), "the pull signs nothing while the change may take the period")
			// The change lands fifteen seconds later.
			s.clock.Advance(15 * time.Second)
			sig, err := s.node.Land(tx, s.clock.Now())
			require.NoError(t, err)
			s.look(t, fleet, 10*time.Second)
			s.changedTo(t, sub, gold)
			// Past the pull's wait: the subscription it would renew is canceled.
			s.look(t, fleet, 10*time.Minute)
			settleOperations(t, fleet)
			require.Equal(t, sends, s.wire.sends(), "the old plan's period is never pulled")
			require.Equal(t, []int64{parseUSD(t, change.AmountDueNow)}, s.charges(t, sub.CustomerID, sig.String()))
			require.EqualValues(t, 10_000_000+parseUSD(t, change.AmountDueNow), s.node.Balance(s.treasury.PublicKey(), usdc), "the period is paid once, by the change")
			require.Zero(t, s.pulls(t, "succeeded"))
		})
		t.Run("a-change-asked-while-the-pull-is-signed", func(t *testing.T) {
			s := newSolanaWorld(t, true)
			_, sub := s.subscribe(t)
			gold := s.planTier(t, sub, "gold", 3, amount("40 USD"), 336)
			due := *sub.CurrentPeriodEndsAt
			s.clock.advanceTo(due.Add(pullMargin))
			gate := &wireGate{arrived: make(chan struct{}), release: make(chan struct{})}
			defer gate.unblock()
			s.wire.mu.Lock()
			s.wire.gate = gate
			s.wire.mu.Unlock()
			sends := s.wire.sends()
			fleet := startFleet(t, s.world)
			select {
			case <-gate.arrived:
			case <-time.After(20 * time.Second):
				t.Fatal("the pull never reached its send")
			}
			<-s.wire.signed
			// The pull is signed and on its way: a change now is refused.
			status, raw := s.request(t, http.MethodPost, "/v1/me/subscriptions/"+sub.ID.String()+"/change", s.aliceToken, map[string]any{"price_id": gold.ID})
			require.Equal(t, http.StatusConflict, status, string(raw))
			require.Contains(t, string(raw), string(billing.CodeSubscriptionChangeProviderConflict))
			require.Empty(t, s.changeOperations(t), "nothing is prepared")
			gate.unblock()
			s.renewed(t, sub, due.Add(pullMargin).Add(168*time.Hour))
			settleOperations(t, fleet)
			require.Equal(t, sends+1, s.wire.sends(), "one pull for the period")
			require.Equal(t, 1, s.pulls(t, "succeeded"))
			// Settled, the change is offered with the pulled period's credit.
			change, _ := s.prepareChange(t, sub, gold)
			require.Equal(t, "now", change.Effective)
			require.Less(t, parseUSD(t, change.AmountDueNow), int64(40_000_000), "the pulled period is credited")
		})
	})
}

// pulls counts the Solana pull operations in status.
func (s *solanaWorld) pulls(t *testing.T, status string) int {
	t.Helper()
	var n int
	require.NoError(t, s.pool.QueryRow(t.Context(), "SELECT count(*) FROM "+pgx.Identifier{s.schema, "actions"}.Sanitize()+
		" WHERE intent_type = 'solana_pull' AND status = $1", status).Scan(&n))
	return n
}
