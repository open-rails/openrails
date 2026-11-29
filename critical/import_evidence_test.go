//go:build integration

package critical_test

import (
	"testing"
	"time"

	solanago "github.com/gagliardetto/solana-go"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/solanafake"
)

// An import's claims settle only on its provider's evidence, and what its
// source did not record stays unknown until the provider's record fills it.

func TestImportEvidence(t *testing.T) {
	t.Run("OR-J55-S01/a-historical-sale-of-no-recorded-price-names-its-product-and-takes-its-usdc-amount-and-sender-from-the-chain", func(t *testing.T) {
		s := newSolanaWorld(t, false, solanaFixtureOptions{manualFleet: true})
		product, err := s.alpha.CreateProduct(t.Context(), billing.CreateProductParams{Key: "member", DisplayName: "Member", Entitlements: []string{"member:access"}})
		require.NoError(t, err)
		customer := billing.CustomerID(uuid.MustParse(s.alice.ID))
		paidAt := s.clock.Now().Add(-time.Hour)
		sender := solanago.NewWallet().PublicKey()
		pay := func(at time.Time) string {
			t.Helper()
			sig, err := s.node.Pay(solanafake.Transfer{Payer: s.payer.PublicKey(), Sender: sender, Recipient: s.treasury.PublicKey().String(), Mint: solanafake.DevnetUSDCMint,
				Amount: 24_000_000, Reference: solanago.NewWallet().PublicKey().String(), BlockTime: at})
			require.NoError(t, err)
			return sig
		}
		windowed, unwindowed, misdated := pay(paidAt), pay(paidAt), pay(paidAt.Add(-72*time.Hour))
		ends := s.clock.Now().Add(29 * 24 * time.Hour)
		sale := func(source, signature string, line map[string]any) map[string]any {
			return map[string]any{"source_id": source, "customer": customer, "rail": "solana", "transaction_id": signature, "currency": "USD",
				"paid_at": paidAt, "lines": []any{line}}
		}
		// Legacy recorded the product and the signature; no price, no amount.
		res, err := s.alpha.ImportBilling(t.Context(), declaredBook(t, map[string]any{"as_of": s.clock.Now(), "default_psp": map[string]any{"key": "solana"},
			"customers": []any{map[string]any{"customer": customer}}, "purchases": []any{
				sale("windowed", windowed, map[string]any{"product": product.ID, "access_ends_at": ends}),
				sale("unwindowed", unwindowed, map[string]any{"product": product.ID}),
				sale("misdated", misdated, map[string]any{"product": product.ID}),
				sale("both", windowed+"x", map[string]any{"product": product.ID, "price": "price_x"}),
			}}))
		require.NoError(t, err)
		require.ElementsMatch(t, []string{"windowed", "unwindowed", "misdated"}, res.Imported, "%v", res.Reasons)
		require.Equal(t, []string{"both"}, res.Blocked)
		require.Contains(t, res.Reasons["both"], "price or product, not both")
		require.True(t, entitled(t, s.alpha, customer, "member:access"), "the window its source recorded grants access")
		rows := func(table, where string, args ...any) int {
			t.Helper()
			var n int
			require.NoError(t, s.pool.QueryRow(t.Context(), "SELECT count(*) FROM "+pgx.Identifier{s.schema, table}.Sanitize()+" WHERE merchant_id = $1 AND "+where,
				append([]any{s.alpha.MerchantID().UUID()}, args...)...).Scan(&n))
			return n
		}
		require.Equal(t, 3, rows("unpriced_purchases", "payment_id IS NULL"))

		fleet := quietFleet(t, s.world)
		wakeJobs(t, fleet, "openrails.import_recovery")
		require.Eventually(t, func() bool {
			return rows("payments", "transaction_id = $2 AND amount = 24000000", windowed) == 1 && rows("payments", "transaction_id = $2 AND amount = 24000000", unwindowed) == 1
		}, 20*time.Second, 20*time.Millisecond, "each price-less USDC sale is recorded at the quantity the chain shows")
		require.Equal(t, 1, rows("invoice_lines", "price_id IS NULL AND product_id = $2 AND amount = 24000000 AND access_duration_hours IS NOT NULL", product.ID.UUID()),
			"the windowed line sold its product at no recorded price, over the window its source recorded")
		require.Equal(t, 1, rows("invoice_lines", "price_id IS NULL AND product_id = $2 AND amount = 24000000 AND access_duration_hours IS NULL", product.ID.UUID()))
		require.Equal(t, 2, rows("payments", "metadata->'settlement'->>'from_wallet' = $2", sender.String()), "the sender is the wallet the token left, not the fee payer")
		require.Zero(t, rows("payments", "metadata->'settlement'->>'from_wallet' = $2", s.payer.PublicKey().String()))
		require.Equal(t, 1, rows("product_access", "source_type = 'purchase' AND customer_id = $2 AND product_id = $3 AND revoked_at IS NULL AND ends_at IS NOT NULL", customer.UUID(), product.ID.UUID()),
			"only the windowed sale grants access, until its recorded end; the others sold no window")
		require.Equal(t, 1, rows("product_access", "source_type = 'purchase' AND customer_id = $2", customer.UUID()))
		require.Eventually(t, func() bool {
			return rows("reconciliation_findings", "finding_type = 'life.import.purchase_amount_unknown' AND subject_key = 'purchase:misdated' AND resolved_at IS NULL AND evidence->>'chain' LIKE '%the chain dates the transaction%'") == 1
		}, 20*time.Second, 20*time.Millisecond, "a transaction the chain dates days from the sale is not taken as its payment")
		require.Zero(t, rows("payments", "transaction_id = $2", misdated))

		s.clock.Advance(30 * 24 * time.Hour)
		require.False(t, entitled(t, s.alpha, customer, "member:access"), "and not after its recorded end")
	})
}
