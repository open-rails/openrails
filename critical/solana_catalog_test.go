//go:build integration

package critical_test

import (
	"context"
	"encoding/json"
	"net/http"
	"sync"
	"testing"
	"time"

	solanago "github.com/gagliardetto/solana-go"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/catalog"
	internalengine "github.com/open-rails/openrails/internal/engine"
	"github.com/open-rails/openrails/internal/integrations/solana/subscriptions"
	"github.com/open-rails/openrails/internal/shared/moneyutil"
	"github.com/open-rails/openrails/internal/solanafake"
	"github.com/stretchr/testify/require"
)

func solanaCheckoutSubscribe(
	t *testing.T,
	s *solanaWorld,
	token string,
	wallet *solanago.Wallet,
	priceID billing.PriceID,
	taxAddr *billing.TaxAddress,
	idempKey string,
) (billing.CheckoutSession, string, *billing.Subscription) {
	t.Helper()
	status, raw := s.request(t, http.MethodPost, "/v1/me/checkout-sessions", token, billing.CreateMyCheckoutSessionParams{
		Lines:      []billing.LineParams{{PriceID: priceID}},
		TaxAddress: taxAddr,
	})
	require.Equal(t, http.StatusCreated, status, string(raw))
	var session billing.CheckoutSession
	require.NoError(t, json.Unmarshal(raw, &session))

	hasSolana := false
	for _, opt := range session.PaymentOptions {
		if opt.Rail == billing.RailSolana {
			hasSolana = true
			break
		}
	}
	require.True(t, hasSolana, "solana payment option must be offered for recurring checkout")

	path := "/v1/me/checkout-sessions/" + session.ID.String()
	status, raw = s.request(t, http.MethodPost, path+"/pay", token, billing.PayParams{
		ExpectedTotal: session.Total,
		Payment:       billing.PaymentParams{TokenSymbol: "USDC"},
	}, map[string]string{"Idempotency-Key": idempKey})
	require.Equal(t, http.StatusOK, status, string(raw))
	require.NoError(t, json.Unmarshal(raw, &session))
	require.NotNil(t, session.Payment)
	require.NotNil(t, session.Payment.NextAction)

	status, raw = s.request(t, http.MethodPost, "/v1/checkout-sessions/"+session.ID.String()+"/solana-pay", token, map[string]string{
		"account": wallet.PublicKey().String(),
	})
	require.Equal(t, http.StatusOK, status, string(raw))
	var prepared struct {
		Transaction string `json:"transaction"`
	}
	require.NoError(t, json.Unmarshal(raw, &prepared))
	require.NotEmpty(t, prepared.Transaction)

	tx, err := solanago.TransactionFromBase64(prepared.Transaction)
	require.NoError(t, err)
	_, err = tx.PartialSign(func(key solanago.PublicKey) *solanago.PrivateKey {
		if key.Equals(wallet.PublicKey()) {
			return &wallet.PrivateKey
		}
		return nil
	})
	require.NoError(t, err)
	require.NoError(t, tx.VerifySignatures())

	sig, err := s.node.Land(tx, s.clock.Now())
	require.NoError(t, err)

	status, raw = s.request(t, http.MethodPost, path+"/confirm", token, billing.ConfirmParams{Signature: ptr(sig.String())})
	require.Equal(t, http.StatusOK, status, string(raw))
	require.NoError(t, json.Unmarshal(raw, &session))
	require.Equal(t, billing.CheckoutSessionComplete, session.Status)

	subs, err := invoke[*billing.ListPage[billing.Subscription]](t.Context(), s.alpha, "ListSubscriptions", billing.SubscriptionListParams{
		CustomerID: session.CustomerID,
		Status:     billing.SubscriptionActive,
	})
	require.NoError(t, err)
	var matched *billing.Subscription
	for i := range subs.Items {
		if subs.Items[i].PriceID != nil && *subs.Items[i].PriceID == priceID {
			sub, gerr := s.alpha.Subscriptions().Get(t.Context(), subs.Items[i].ID)
			require.NoError(t, gerr)
			matched = sub
			break
		}
	}
	require.NotNil(t, matched, "expected active subscription for price %s", priceID)
	return session, sig.String(), matched
}

type recordingJurisdictionTaxCalculator struct {
	mu      sync.Mutex
	commits []billing.TaxCommitRequest
}

func (c *recordingJurisdictionTaxCalculator) Calculate(_ context.Context, req billing.TaxCalculationRequest) (billing.TaxCalculationResult, error) {
	ratePPM := 0
	jurisdiction := "US-OR"
	displayName := "Oregon Tax 0%"
	if req.Address != nil && req.Address.State == "CA" {
		ratePPM = 88_000 // 8.8% -> $0.88 on $10.00
		jurisdiction = "US-CA"
		displayName = "California Sales Tax 8.8%"
	}
	lines := make([]billing.TaxCalculatedLine, 0, len(req.Lines))
	var totalTaxCents int64
	for _, l := range req.Lines {
		amtCents, err := moneyutil.DecimalToRailMinor(string(req.Currency), string(l.Amount))
		if err != nil {
			return billing.TaxCalculationResult{}, err
		}
		taxCents := (int64(amtCents)*int64(ratePPM) + 500_000) / 1_000_000
		totalTaxCents += taxCents
		pos := l.Position
		lines = append(lines, billing.TaxCalculatedLine{
			LinePosition:     &pos,
			DisplayName:      displayName,
			Jurisdiction:     jurisdiction,
			TaxType:          billing.TaxTypeSalesTax,
			RatePPM:          ratePPM,
			Inclusive:        false,
			TaxableAmount:    l.Amount,
			TaxAmount:        formatCentsDecimal(taxCents),
			TaxabilityReason: billing.TaxabilityStandard,
			ProviderRef:      "jurisdiction_line_" + jurisdiction,
		})
	}
	return billing.TaxCalculationResult{
		CalculationID:      "calc_" + jurisdiction + "_" + uuid.NewString()[:8],
		ProviderKey:        "external-jurisdiction",
		TaxAmount:          formatCentsDecimal(totalTaxCents),
		TaxInclusiveAmount: "0",
		Lines:              lines,
	}, nil
}

func (c *recordingJurisdictionTaxCalculator) Commit(_ context.Context, req billing.TaxCommitRequest) (billing.TaxCommitResult, error) {
	c.mu.Lock()
	c.commits = append(c.commits, req)
	c.mu.Unlock()
	return billing.TaxCommitResult{TransactionID: "tax_txn_" + req.InvoiceID.String()}, nil
}

func (c *recordingJurisdictionTaxCalculator) Reverse(_ context.Context, req billing.TaxReversalRequest) (billing.TaxReversalResult, error) {
	return billing.TaxReversalResult{ReversalID: "tax_rev_" + req.InvoiceID.String()}, nil
}

func (c *recordingJurisdictionTaxCalculator) committedFor(customerID billing.CustomerID) []billing.TaxCommitRequest {
	c.mu.Lock()
	defer c.mu.Unlock()
	var out []billing.TaxCommitRequest
	for _, r := range c.commits {
		if r.CustomerID == customerID {
			out = append(out, r)
		}
	}
	return out
}

func TestSolanaCatalog(t *testing.T) {
	usdc := solanago.MustPublicKeyFromBase58(solanafake.DevnetUSDCMint)

	t.Run("OR-J37-S95/tax-exclusive-solana-recurring-charges-and-renews-ca-and-or-subscribers-on-one-price", func(t *testing.T) {
		taxCalc := &recordingJurisdictionTaxCalculator{}
		s := newSolanaWorld(t, true, solanaFixtureOptions{
			manualFleet:   true,
			taxCalculator: taxCalc,
			taxSettings: &billing.TaxSettings{
				Mode:            billing.TaxModeExternal,
				DefaultBehavior: billing.TaxBehaviorExclusive,
				RequireAddress:  true,
			},
		})

		// Create ONE $10.00/168h recurring price sold via Solana: zero Solana RPC writes during catalog write!
		product, err := invoke[*billing.Product](t.Context(), s.alpha, "CreateProduct", billing.CreateProductParams{
			Key:          "solana-tax-excl",
			DisplayName:  "Solana Tax Exclusive",
			Ownership:    catalog.OwnershipUnique,
			Entitlements: []string{"solana:tax:paid"},
		})
		require.NoError(t, err)
		price, err := invoke[*billing.Price](t.Context(), s.alpha, "CreatePrice", billing.CreatePriceParams{
			ProductID: product.ID,
			Key:       "weekly",
			Currency:  "USD",
			Kind:      "fixed",
			FixedPriceTerms: &billing.FixedPriceTerms{
				UnitAmount:           decUSD(10_000_000),
				SellVia:              []catalog.SellVia{catalog.SellViaSolana},
				BillingIntervalHours: ptr(168),
				AccessDurationHours:  ptr(168),
			},
		})
		require.NoError(t, err)
		require.Zero(t, s.wire.sends(), "creating a recurring Solana price must not broadcast any on-chain transaction")

		aliceWallet := s.payer
		bobWallet := solanago.NewWallet()
		s.node.SetSOLBalance(bobWallet.PublicKey(), 10_000_000_000)
		s.node.Fund(bobWallet.PublicKey(), usdc, 100_000_000)
		require.NoError(t, s.node.Authority(bobWallet.PublicKey(), usdc, 456))

		// 1. California subscriber ($10.00 + $0.88 exclusive tax = $10.88 USDC).
		caSession, _, caSub := solanaCheckoutSubscribe(t, s, s.aliceToken, aliceWallet, price.ID, &billing.TaxAddress{
			Country: "US", State: "CA", PostalCode: "94107",
		}, "ca-solana-sub")
		require.Equal(t, decUSD(10_000_000), caSession.Subtotal)
		require.Equal(t, decUSD(880_000), caSession.TaxAmount)
		require.Equal(t, decUSD(10_880_000), caSession.Total)
		require.EqualValues(t, 100_000_000-10_880_000, s.node.Balance(aliceWallet.PublicKey(), usdc))

		// 2. Oregon subscriber ($10.00 + $0.00 tax = $10.00 USDC) on the EXACT SAME catalog price.
		orSession, _, orSub := solanaCheckoutSubscribe(t, s, s.bobToken, bobWallet, price.ID, &billing.TaxAddress{
			Country: "US", State: "OR", PostalCode: "97201",
		}, "or-solana-sub")
		require.Equal(t, decUSD(10_000_000), orSession.Subtotal)
		require.Equal(t, decUSD(0), orSession.TaxAmount)
		require.Equal(t, decUSD(10_000_000), orSession.Total)
		require.EqualValues(t, 100_000_000-10_000_000, s.node.Balance(bobWallet.PublicKey(), usdc))
		require.EqualValues(t, 20_880_000, s.node.Balance(s.treasury.PublicKey(), usdc))

		// Verify two distinct lazy on-chain Plan PDAs were minted: 10_880_000 (CA) and 10_000_000 (OR).
		var caPlanPDA, orPlanPDA string
		var caPlanAmt, orPlanAmt int64
		require.NoError(t, s.pool.QueryRow(t.Context(), "SELECT p.plan_pda, p.amount_base_units FROM "+
			pgx.Identifier{s.schema, "subscriptions"}.Sanitize()+" s JOIN "+pgx.Identifier{s.schema, "solana_plans"}.Sanitize()+
			" p ON p.merchant_id = s.merchant_id AND p.psp_id = s.psp_id AND p.plan_pda = s.rail_state ->> 'plan_pda' WHERE s.id = $1", caSub.ID.UUID()).Scan(&caPlanPDA, &caPlanAmt))
		require.NoError(t, s.pool.QueryRow(t.Context(), "SELECT p.plan_pda, p.amount_base_units FROM "+
			pgx.Identifier{s.schema, "subscriptions"}.Sanitize()+" s JOIN "+pgx.Identifier{s.schema, "solana_plans"}.Sanitize()+
			" p ON p.merchant_id = s.merchant_id AND p.psp_id = s.psp_id AND p.plan_pda = s.rail_state ->> 'plan_pda' WHERE s.id = $1", orSub.ID.UUID()).Scan(&orPlanPDA, &orPlanAmt))
		require.NotEqual(t, caPlanPDA, orPlanPDA)
		require.EqualValues(t, 10_880_000, caPlanAmt)
		require.EqualValues(t, 10_000_000, orPlanAmt)

		rawCA, ok := s.node.Account(solanago.MustPublicKeyFromBase58(caPlanPDA))
		require.True(t, ok)
		onchainCA, err := subscriptions.DecodePlanAccount(rawCA)
		require.NoError(t, err)
		require.EqualValues(t, 10_880_000, onchainCA.Amount)

		rawOR, ok := s.node.Account(solanago.MustPublicKeyFromBase58(orPlanPDA))
		require.True(t, ok)
		onchainOR, err := subscriptions.DecodePlanAccount(rawOR)
		require.NoError(t, err)
		require.EqualValues(t, 10_000_000, onchainOR.Amount)

		// Start fleet and confirm initial CA tax commit is reported to TaxCalculator.
		fleet := startFleet(t, s.world)
		eventually(t, func() bool {
			return len(taxCalc.committedFor(caSub.CustomerID)) >= 1
		}, 20*time.Second, 20*time.Millisecond, "initial CA invoice tax commit reported to TaxCalculator")
		caInitCommits := taxCalc.committedFor(caSub.CustomerID)
		require.Equal(t, decUSD(880_000), caInitCommits[0].TaxAmount)
		require.Equal(t, decUSD(10_880_000), caInitCommits[0].Total)

		// 3. Advance past first period end and renew BOTH subscriptions at their exact taxed totals.
		due := *caSub.CurrentPeriodEndsAt
		if orSub.CurrentPeriodEndsAt.After(due) {
			due = *orSub.CurrentPeriodEndsAt
		}
		s.clock.advanceTo(due.Add(pullMargin))
		wakeOperations(t, fleet)

		eventually(t, func() bool {
			c1, e1 := s.alpha.Subscriptions().Get(t.Context(), caSub.ID)
			c2, e2 := s.alpha.Subscriptions().Get(t.Context(), orSub.ID)
			return e1 == nil && e2 == nil &&
				c1.CurrentPeriodEndsAt != nil && c1.CurrentPeriodEndsAt.After(due) &&
				c2.CurrentPeriodEndsAt != nil && c2.CurrentPeriodEndsAt.After(due)
		}, 20*time.Second, 20*time.Millisecond, "both CA and OR Solana subscriptions renew")
		settleOperations(t, fleet)

		require.EqualValues(t, 100_000_000-2*10_880_000, s.node.Balance(aliceWallet.PublicKey(), usdc), "CA wallet pulled $10.88 on initial + $10.88 on renewal")
		require.EqualValues(t, 100_000_000-2*10_000_000, s.node.Balance(bobWallet.PublicKey(), usdc), "OR wallet pulled $10.00 on initial + $10.00 on renewal")
		require.EqualValues(t, 2*20_880_000, s.node.Balance(s.treasury.PublicKey(), usdc), "treasury received exact taxed CA + untaxed OR amounts")

		// Verify renewal invoices and TaxCalculator commits.
		eventually(t, func() bool {
			return len(taxCalc.committedFor(caSub.CustomerID)) >= 2
		}, 20*time.Second, 20*time.Millisecond, "CA renewal invoice tax commit reported to TaxCalculator")
		caCommits := taxCalc.committedFor(caSub.CustomerID)
		require.Len(t, caCommits, 2)
		for _, commit := range caCommits {
			require.Equal(t, decUSD(10_000_000), commit.Subtotal)
			require.Equal(t, decUSD(880_000), commit.TaxAmount)
			require.Equal(t, decUSD(10_880_000), commit.Total)
		}

		caPayments, err := invoke[*billing.ListPage[billing.Payment]](t.Context(), s.alpha, "ListPayments", billing.PaymentListParams{CustomerID: caSub.CustomerID})
		require.NoError(t, err)
		require.Len(t, caPayments.Items, 2)
		for _, pmt := range caPayments.Items {
			require.Equal(t, decUSD(10_880_000), pmt.Amount)
		}

		orPayments, err := invoke[*billing.ListPage[billing.Payment]](t.Context(), s.alpha, "ListPayments", billing.PaymentListParams{CustomerID: orSub.CustomerID})
		require.NoError(t, err)
		require.Len(t, orPayments.Items, 2)
		for _, pmt := range orPayments.Items {
			require.Equal(t, decUSD(10_000_000), pmt.Amount)
		}
	})

	t.Run("OR-J37-S96/lazy-solana-plan-pdas-reuse-across-subscribers-and-allocate-next-slot-for-same-wallet", func(t *testing.T) {
		planOwner := solanago.NewWallet()
		s := newSolanaWorld(t, true, solanaFixtureOptions{planOwner: planOwner, unlimitedPurchase: true})

		// Creating recurring prices via API and catalog apply sends ZERO create_plan transactions.
		prodA, err := invoke[*billing.Product](t.Context(), s.alpha, "CreateProduct", billing.CreateProductParams{
			Key:          "lazy-alpha",
			DisplayName:  "Lazy Alpha",
			Ownership:    catalog.OwnershipUnique,
			Entitlements: []string{"lazy:alpha"},
		})
		require.NoError(t, err)
		priceA, err := invoke[*billing.Price](t.Context(), s.alpha, "CreatePrice", billing.CreatePriceParams{
			ProductID: prodA.ID,
			Key:       "weekly",
			Currency:  "USD",
			Kind:      "fixed",
			FixedPriceTerms: &billing.FixedPriceTerms{
				UnitAmount:           decUSD(10_000_000),
				SellVia:              []catalog.SellVia{catalog.SellViaSolana},
				BillingIntervalHours: ptr(168),
				AccessDurationHours:  ptr(168),
			},
		})
		require.NoError(t, err)

		prodB, err := invoke[*billing.Product](t.Context(), s.alpha, "CreateProduct", billing.CreateProductParams{
			Key:          "lazy-beta",
			DisplayName:  "Lazy Beta",
			Ownership:    catalog.OwnershipUnique,
			Entitlements: []string{"lazy:beta"},
		})
		require.NoError(t, err)
		priceB, err := invoke[*billing.Price](t.Context(), s.alpha, "CreatePrice", billing.CreatePriceParams{
			ProductID: prodB.ID,
			Key:       "weekly",
			Currency:  "USD",
			Kind:      "fixed",
			FixedPriceTerms: &billing.FixedPriceTerms{
				UnitAmount:           decUSD(10_000_000),
				SellVia:              []catalog.SellVia{catalog.SellViaSolana},
				BillingIntervalHours: ptr(168),
				AccessDurationHours:  ptr(168),
			},
		})
		require.NoError(t, err)
		require.Zero(t, s.wire.createPlansCount(), "catalog writes must not eagerly mint Solana plans")
		require.Zero(t, s.wire.sends(), "catalog writes must send zero Solana transactions")

		aliceWallet := s.payer
		bobWallet := solanago.NewWallet()
		s.node.SetSOLBalance(bobWallet.PublicKey(), 10_000_000_000)
		s.node.Fund(bobWallet.PublicKey(), usdc, 100_000_000)
		require.NoError(t, s.node.Authority(bobWallet.PublicKey(), usdc, 789))

		// 1. Alice subscribes to prodA ($10/168h) -> mints slot 0 (1 create_plan tx).
		_, _, aliceSubA := solanaCheckoutSubscribe(t, s, s.aliceToken, aliceWallet, priceA.ID, nil, "alice-alpha")
		require.Equal(t, 1, s.wire.createPlansCount(), "first subscriber at $10/168h lazily mints slot 0")

		// 2. Bob (different wallet) subscribes to prodA ($10/168h) -> reuses slot 0 (still 1 create_plan tx!).
		_, _, bobSubA := solanaCheckoutSubscribe(t, s, s.bobToken, bobWallet, priceA.ID, nil, "bob-alpha")
		require.Equal(t, 1, s.wire.createPlansCount(), "second subscriber with same total reuses cached Plan PDA (no 2nd create_plan)")

		var alicePlanA, bobPlanA string
		require.NoError(t, s.pool.QueryRow(t.Context(), "SELECT rail_state ->> 'plan_pda' FROM "+
			pgx.Identifier{s.schema, "subscriptions"}.Sanitize()+" WHERE id = $1", aliceSubA.ID.UUID()).Scan(&alicePlanA))
		require.NoError(t, s.pool.QueryRow(t.Context(), "SELECT rail_state ->> 'plan_pda' FROM "+
			pgx.Identifier{s.schema, "subscriptions"}.Sanitize()+" WHERE id = $1", bobSubA.ID.UUID()).Scan(&bobPlanA))
		require.Equal(t, alicePlanA, bobPlanA, "Alice and Bob share the exact same on-chain Plan PDA")

		// 3. Alice subscribes to prodB ($10/168h) using the SAME wallet -> slot 0's (planPDA, wallet) is occupied,
		//    so OpenRails lazily allocates slot 1 (2nd create_plan tx) and lands cleanly on-chain!
		_, _, aliceSubB := solanaCheckoutSubscribe(t, s, s.aliceToken, aliceWallet, priceB.ID, nil, "alice-beta")
		require.Equal(t, 2, s.wire.createPlansCount(), "same wallet subscribing twice at identical terms allocates slot 1")

		var alicePlanB string
		require.NoError(t, s.pool.QueryRow(t.Context(), "SELECT rail_state ->> 'plan_pda' FROM "+
			pgx.Identifier{s.schema, "subscriptions"}.Sanitize()+" WHERE id = $1", aliceSubB.ID.UUID()).Scan(&alicePlanB))
		require.NotEqual(t, alicePlanA, alicePlanB, "same wallet's second subscription uses slot 1 Plan PDA")

		// Verify SyncSolanaPlanPullers covers ALL cached lazy Plan PDAs (both slot 0 and slot 1).
		cranker2 := solanago.NewWallet()
		s.node.SetSOLBalance(cranker2.PublicKey(), 10_000_000_000)
		rt := internalengine.Graph(s.engine).Runtime
		rt.ReloadSolanaCrankers(billing.SolanaConfig{
			Owners:   []billing.SolanaCrankerConfig{{Mode: "local_keypair", PrivateKey: planOwner.PrivateKey.String()}},
			Crankers: []billing.SolanaCrankerConfig{{Mode: "local_keypair", PrivateKey: cranker2.PrivateKey.String()}},
		})
		synced, err := rt.SyncSolanaPlanPullers(t.Context(), s.alpha.MerchantID(), false)
		require.NoError(t, err)
		require.Len(t, synced, 2, "SyncSolanaPlanPullers must reconcile every active lazy Plan PDA")
		for _, item := range synced {
			require.NoError(t, item.Err)
			require.True(t, item.Changed)
			require.Equal(t, []string{cranker2.PublicKey().String()}, item.After)
		}
	})
}
