//go:build integration

package critical_test

import (
	"encoding/json"
	"fmt"
	"net/http"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/catalog"
	internalengine "github.com/open-rails/openrails/internal/engine"
	"github.com/open-rails/openrails/internal/intents"
	"github.com/open-rails/openrails/internal/nmimock"
	"github.com/open-rails/openrails/internal/stripemock"
)

func TestUnknownBatchVerify(t *testing.T) {
	t.Run("OR-J62-S21/unknown-outcomes-on-a-psp-verify-through-one-batch-read-instead-of-per-operation-polling", func(t *testing.T) {
		t.Run("nmi-batch-verify-and-transactions-read", func(t *testing.T) {
			nmi, journal := newNMIWorld(t)
			fleet := quietFleet(t, nmi.world)
			rt := internalengine.Graph(nmi.engine).Runtime
			pspID := pspIDOf(t, nmi.alpha, "nmi").UUID()

			// Establish the PSP's transactions mark before the sales so
			// ReadNewTransactions later scans the window holding them.
			require.NoError(t, rt.Verifier.ReadNewTransactions(t.Context(), nmi.alpha.MerchantID(), pspID))

			buy := func(key string, card nmimock.Card, hide bool) billing.CheckoutSession {
				t.Helper()
				prod, err := invoke[*billing.Product](t.Context(), nmi.alpha, "CreateProduct", billing.CreateProductParams{
					Key: "batch-" + key, DisplayName: "Batch " + key, Ownership: catalog.OwnershipConsumable, Entitlements: []string{"batch:" + key},
				})
				require.NoError(t, err)
				price, err := invoke[*billing.Price](t.Context(), nmi.alpha, "CreatePrice", billing.CreatePriceParams{
					ProductID: prod.ID, Key: "batch-" + key, Currency: "USD", Kind: "fixed",
					FixedPriceTerms: &billing.FixedPriceTerms{UnitAmount: decUSD(700_000)},
				})
				require.NoError(t, err)
				status, raw := nmi.request(t, http.MethodPost, "/v1/me/checkout-sessions", nmi.aliceToken, billing.CreateMyCheckoutSessionParams{
					Lines: []billing.LineParams{{PriceID: price.ID}},
				})
				require.Contains(t, []int{http.StatusOK, http.StatusCreated}, status, string(raw))
				session := readCheckout(t, raw)

				journal.core.DropSaleResponses(1)
				if hide {
					journal.core.HideSales(1)
				}
				pay := billing.PayParams{
					Payment:       billing.PaymentParams{Token: journal.core.Tokenize(card), BillingDetails: billedTo("US", "10001")},
					ExpectedTotal: decUSD(700_000),
					Reusable:      ptr(false),
				}
				status, raw = nmi.request(t, http.MethodPost, "/v1/me/checkout-sessions/"+session.ID.String()+"/pay", nmi.aliceToken, pay, map[string]string{"Idempotency-Key": "batch-" + key})
				require.Equal(t, http.StatusOK, status, string(raw))
				current, err := nmi.alpha.Checkouts().Get(t.Context(), session.ID)
				require.NoError(t, err)
				require.Equal(t, billing.PaymentIntentProcessing, current.Payment.Status)
				return *current
			}

			approved1 := buy("ok-1", nmimock.Card{Brand: "visa", Last4: "4242", AVS: "Z", CVV: "M"}, false)
			approved2 := buy("ok-2", nmimock.Card{Brand: "mastercard", Last4: "5555", AVS: "Z", CVV: "M"}, false)
			declined := buy("dec-3", nmimock.Card{Brand: "visa", Last4: "1111", AVS: "Z", CVV: "M", Decline: "200"}, false)
			hidden := buy("hid-4", nmimock.Card{Brand: "visa", Last4: "4242", AVS: "Z", CVV: "M"}, true)

			unknownCount := func() int {
				var n int
				require.NoError(t, nmi.pool.QueryRow(t.Context(),
					"SELECT count(*) FROM "+pgx.Identifier{nmi.schema, "actions"}.Sanitize()+
						" WHERE merchant_id=$1 AND psp_id=$2 AND intent_type='card_sale' AND status='unknown_needs_verify'",
					nmi.alpha.MerchantID().UUID(), pspID).Scan(&n))
				return n
			}
			require.Equal(t, 4, unknownCount(), "all 4 lost-response sales must be unknown_needs_verify")

			searchesBefore := len(journal.core.Searches())

			// Advance past NMI observation delay so all 4 unknown operations are due,
			// then wake provider_operation workers.
			nmi.clock.Advance(6 * time.Minute)
			wakeJobs(t, fleet, "openrails.provider_operation")

			eventually(t, func() bool {
				s1, err1 := nmi.alpha.Checkouts().Get(t.Context(), approved1.ID)
				s2, err2 := nmi.alpha.Checkouts().Get(t.Context(), approved2.ID)
				s3, err3 := nmi.alpha.Checkouts().Get(t.Context(), declined.ID)
				if err1 != nil || err2 != nil || err3 != nil {
					return false
				}
				if s1.Status != billing.CheckoutSessionComplete || s2.Status != billing.CheckoutSessionComplete {
					return false
				}
				if s3.Payment.Status != billing.PaymentIntentRequiresPaymentMethod {
					return false
				}
				// Wait until the 4th (hidden) action has also been checked and backed off.
				var nextAt time.Time
				if err := nmi.pool.QueryRow(t.Context(),
					"SELECT next_attempt_at FROM "+pgx.Identifier{nmi.schema, "actions"}.Sanitize()+
						" WHERE merchant_id=$1 AND psp_id=$2 AND intent_type='card_sale' AND status='unknown_needs_verify' AND lease_expires_at IS NULL",
					nmi.alpha.MerchantID().UUID(), pspID).Scan(&nextAt); err != nil {
					return false
				}
				return nextAt.After(nmi.clock.Now())
			}, 20*time.Second, 50*time.Millisecond)

			// Verify ALL 4 unknown actions were checked via ONE single NMI batch query
			// (using start_date), rather than 4-8 per-operation order_id queries.
			batchSearches := journal.core.Searches()[searchesBefore:]
			require.Len(t, batchSearches, 1, "expected 1 NMI batch query for all 4 unknown actions, got %d: %v", len(batchSearches), batchSearches)
			require.NotEmpty(t, batchSearches[0].Get("start_date"), "batch query must use start_date window")
			require.Empty(t, batchSearches[0].Get("order_id"), "batch query must not poll per-operation order_id")

			// Money safety: the unseen NMI sale stays unknown_needs_verify, never assumed absent.
			require.Equal(t, 1, unknownCount(), "unseen NMI sale must stay unknown_needs_verify")
			stillOpen, err := nmi.alpha.Checkouts().Get(t.Context(), hidden.ID)
			require.NoError(t, err)
			require.Equal(t, billing.CheckoutSessionOpen, stillOpen.Status)
			require.Equal(t, billing.PaymentIntentProcessing, stillOpen.Payment.Status)

			// Now reveal the 4th sale while its action is still sleeping on backoff.
			// Running the PSP's batch transactions read resolves it directly from the
			// batch evidence with zero per-operation order_id queries.
			journal.core.Reveal()
			searchesBeforeRead := len(journal.core.Searches())
			require.NoError(t, rt.Verifier.ReadNewTransactions(t.Context(), nmi.alpha.MerchantID(), pspID))

			settled4, err := nmi.alpha.Checkouts().Get(t.Context(), hidden.ID)
			require.NoError(t, err)
			require.Equal(t, billing.CheckoutSessionComplete, settled4.Status, "ReadNewTransactions must resolve observed unknown action directly")
			require.Equal(t, 0, unknownCount())

			readSearches := journal.core.Searches()[searchesBeforeRead:]
			require.Len(t, readSearches, 1, "ReadNewTransactions must settle the observed unknown without per-operation order_id queries, got %v", readSearches)
			require.Empty(t, readSearches[0].Get("order_id"))

			// Strictly 3 approved charges total (zero resends).
			journal.money(t, 3, 210)
		})

		t.Run("stripe-batch-verify-payment-intents", func(t *testing.T) {
			a, p := newPaymentWorld(t)
			fleet := quietFleet(t, a.world)
			pspID := pspIDOf(t, a.alpha, "stripe").UUID()

			// Drop POST /v1/payment_intents responses AFTER Stripe charges the card.
			p.mu.Lock()
			p.lostResponse = true
			p.mu.Unlock()

			var sessions []billing.CheckoutSession
			for i := range 3 {
				key := fmt.Sprintf("stripe-batch-%d", i+1)
				prod, err := invoke[*billing.Product](t.Context(), a.alpha, "CreateProduct", billing.CreateProductParams{
					Key: key, DisplayName: "Stripe " + key, Ownership: catalog.OwnershipConsumable, Entitlements: []string{"sbatch:" + key},
				})
				require.NoError(t, err)
				price, err := invoke[*billing.Price](t.Context(), a.alpha, "CreatePrice", billing.CreatePriceParams{
					ProductID: prod.ID, Key: key, Currency: "USD", Kind: "fixed",
					FixedPriceTerms: &billing.FixedPriceTerms{UnitAmount: decUSD(10_000_000)},
				})
				require.NoError(t, err)
				input := billing.CreateMyCheckoutSessionParams{
					Lines:         []billing.LineParams{{PriceID: price.ID}},
					ExpectedTotal: ptr(decUSD(10_000_000)),
					Reusable:      ptr(true),
					Payment:       &billing.PaymentParams{Token: p.core.NewPaymentMethod(stripemock.Card{Brand: "visa", Last4: "4242"})},
				}
				status, raw := a.request(t, http.MethodPost, "/v1/me/checkout-sessions", a.aliceToken, input, map[string]string{"Idempotency-Key": key})
				require.Contains(t, []int{http.StatusOK, http.StatusCreated}, status, string(raw))
				var s billing.CheckoutSession
				require.NoError(t, json.Unmarshal(raw, &s))
				require.Equal(t, billing.PaymentIntentProcessing, s.Payment.Status)
				sessions = append(sessions, s)
			}

			p.mu.Lock()
			p.lostResponse = false
			p.mu.Unlock()

			var unknownStripe int
			require.NoError(t, a.pool.QueryRow(t.Context(),
				"SELECT count(*) FROM "+pgx.Identifier{a.schema, "actions"}.Sanitize()+
					" WHERE merchant_id=$1 AND psp_id=$2 AND intent_type='card_sale' AND status=$3",
				a.alpha.MerchantID().UUID(), pspID, intents.StatusUnknownNeedsVerify).Scan(&unknownStripe))
			require.Equal(t, 3, unknownStripe, "all 3 lost-response Stripe sales must be unknown_needs_verify")

			piReadsBefore := p.core.Reads("/v1/payment_intents")
			piGetReadsBefore := p.core.Reads("/v1/payment_intents/")
			chargeReadsBefore := p.core.Reads("/v1/charges/")

			a.clock.Advance(2 * time.Minute)
			wakeJobs(t, fleet, "openrails.provider_operation")

			eventually(t, func() bool {
				for _, s := range sessions {
					cur, err := a.alpha.Checkouts().Get(t.Context(), s.ID)
					if err != nil || cur.Status != billing.CheckoutSessionComplete {
						return false
					}
				}
				return true
			}, 20*time.Second, 50*time.Millisecond)

			piTotal := p.core.Reads("/v1/payment_intents") - piReadsBefore
			piGets := p.core.Reads("/v1/payment_intents/") - piGetReadsBefore
			chargeGets := p.core.Reads("/v1/charges/") - chargeReadsBefore
			require.Equal(t, 1, piTotal-piGets, "all 3 Stripe unknown sales must verify through 1 batch list call")
			require.Equal(t, 0, piGets, "must not issue per-operation PaymentIntent GET calls")
			require.Equal(t, 0, chargeGets, "must not issue per-operation Charge GET calls")
			require.Len(t, p.effects(t), 3, "strictly 3 Stripe charges, zero resends")
		})
	})
}
