//go:build integration

package critical_test

import (
	"fmt"
	"math"
	"net/http"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/catalog"
	internalengine "github.com/open-rails/openrails/internal/engine"
	"github.com/stretchr/testify/require"
)

func TestCredits(t *testing.T) {
	t.Run("OR-J22-S01/usage-is-pending-at-once-and-posts-at-its-periods-end", func(t *testing.T) {
		w := newWorld(t, calendarMonthsAtMonthEnd)
		customer := billing.CustomerID(uuid.New())
		grants, err := w.alpha.Customers().Credit(t.Context(), []billing.CreateCreditGrantParams{{CustomerID: customer, Currency: walletUnit, Amount: decCredits(1000), Source: "critical", SourceID: "funding"}})
		require.NoError(t, err)
		require.Len(t, grants, 1)
		walletBalance(t, w.alpha, customer, 1000, 0, 1000)

		product, err := invoke[*billing.Product](t.Context(), w.alpha, "CreateProduct", billing.CreateProductParams{Key: "compute", DisplayName: "Compute"})
		require.NoError(t, err)
		_, err = setMeterAndPrice(t.Context(), w.alpha, "compute", billing.SetMeterParams{
			EventType: "compute", ValueProperty: "units", Aggregation: catalog.AggregationSum,
		}, billing.CreatePriceParams{Kind: catalog.PriceMetered, ProductID: product.ID, Metered: &catalog.MeteredPrice{MeteredTerms: catalog.MeteredTerms{Pricing: catalog.RatePrice{Model: catalog.ModelDynamic}}}, Currency: walletUnit},
		)
		require.NoError(t, err)

		// A gate's hold on the balance names its currency and moves no money;
		// the usage that settles takes its place.
		stream := newStream()
		_, err = invoke[*billing.SyncUsageResult](t.Context(), w.alpha, "SyncUsage", billing.SyncUsageParams{SessionID: stream, Holds: []billing.UsageHold{{CustomerID: customer, Allowance: "balance", Unit: "units", Amount: decQty(600)}}})
		require.Equal(t, "holds[0].unit", *requireCode(t, err, billing.CodeInvalidParam).Param)
		syncUsage(t, w.alpha, billing.SyncUsageParams{SessionID: stream, Holds: []billing.UsageHold{{CustomerID: customer, Allowance: catalog.BalanceAllowance, Unit: walletUnit, Amount: decCredits(600)}}})
		walletBalance(t, w.alpha, customer, 1000, 0, 1000)
		item := []billing.UsageEvent{billing.UsageEvent{CustomerID: customer, Invoker: customer.String(), Currency: walletUnit,
			EventType: "compute", Properties: billing.UsageProperties{"units": 1}, Amount: ptr(decCredits(450)), Source: "critical", ID: "reserved-work"}}
		settleUsage(t, w.alpha, stream, item...)
		// The 450 is pending, off what the customer may spend at once; the
		// ledger has not moved.
		walletBalance(t, w.alpha, customer, 550, 450, 1000)
		resendUsage(t, w.alpha, stream, item...)
		walletBalance(t, w.alpha, customer, 550, 450, 1000)
		// A billing pass within the period posts nothing; the one past its
		// end posts it.
		fleet := quietFleet(t, w)
		postDays(t, fleet)
		walletBalance(t, w.alpha, customer, 550, 450, 1000)
		nextDay(w)
		postDays(t, fleet)
		walletBalance(t, w.alpha, customer, 550, 0, 550)
		transactions, err := invoke[*billing.ListPage[billing.CreditTransaction]](t.Context(), w.alpha, "ListCreditTransactions", customer, billing.CreditTransactionListParams{Currency: walletUnit})
		require.NoError(t, err)
		require.Len(t, transactions.Items, 2)
		amounts := []int64{parseCredits(t, transactions.Items[0].Amount), parseCredits(t, transactions.Items[1].Amount)}
		require.ElementsMatch(t, []int64{1000, -450}, amounts)
		deductions := usageDeductions(t, w.alpha, customer)
		require.Len(t, deductions, 1, "the deduction names the period's usage invoice")
		invoice := postedOn(t, w.alpha, deductions[0])
		require.Equal(t, [2]any{decCredits(450), billing.InvoicePaid}, [2]any{invoice.Total, invoice.Status})
		foreign, err := invoke[*billing.ListPage[billing.CreditTransaction]](t.Context(), w.beta, "ListCreditTransactions", customer, billing.CreditTransactionListParams{Currency: walletUnit})
		require.NoError(t, err)
		require.Empty(t, foreign.Items)
	})
	t.Run("OR-J22-S12/a-staff-member-grants-a-full-batch-once-a-minute", func(t *testing.T) {
		a := newAuthorityWorld(t)
		// Windows are minute-aligned: count them on the world's clock, which
		// stands still.
		internalengine.Graph(a.engine).Runtime.AbuseState.SetClock(a.clock.Now)
		staff := a.remote(t, a.alpha.MerchantID(), a.aliceToken)
		batch := func(source string, n int) []billing.CreateCreditGrantParams {
			items := make([]billing.CreateCreditGrantParams, n)
			for i := range items {
				items[i] = billing.CreateCreditGrantParams{CustomerID: billing.CustomerID(uuid.New()), Currency: walletUnit, Amount: decCredits(1000), Source: "critical", SourceID: fmt.Sprintf("%s-%d", source, i)}
			}
			return items
		}
		grants, err := staff.Customers().Credit(t.Context(), batch("promotion", billing.MaxBatchItems))
		require.NoError(t, err, "a full batch is within a person's limit")
		require.Len(t, grants, billing.MaxBatchItems)
		_, err = staff.Customers().Credit(t.Context(), batch("past-the-minute", 1))
		var failure *billing.StatusError
		require.ErrorAs(t, err, &failure)
		require.Equal(t, http.StatusTooManyRequests, failure.Status, "past one batch a minute the person is locked out")
		// The merchant's application acting as itself is not metered.
		grants, err = a.alphaRemote.Customers().Credit(t.Context(), batch("backend", billing.MaxBatchItems))
		require.NoError(t, err)
		require.Len(t, grants, billing.MaxBatchItems)
	})
	t.Run("OR-J22-S54/a-grant-that-has-already-expired-or-overflows-is-refused", func(t *testing.T) {
		a := newAuthorityWorld(t)
		for i, expiresAt := range []time.Time{a.clock.Now(), a.clock.Now().Add(-time.Hour)} {
			_, err := a.alphaRemote.Customers().Credit(t.Context(), []billing.CreateCreditGrantParams{{
				CustomerID: billing.CustomerID(uuid.New()), Currency: walletUnit, Amount: decCredits(1000),
				Source: "critical", SourceID: fmt.Sprintf("expired-%d", i), ExpiresAt: &expiresAt,
			}})
			failure := requireCode(t, err, billing.CodeInvalidParam)
			require.Equal(t, http.StatusBadRequest, failure.Status)
			require.Equal(t, "items[0].expires_at", *failure.Param)
		}

		short := []billing.CreateCreditGrantParams{{
			CustomerID: billing.CustomerID(uuid.New()), Currency: walletUnit, Amount: decCredits(1000),
			Source: "critical", SourceID: "short", ExpiresAt: ptr(a.clock.Now().Add(time.Second)),
		}}
		grants, err := a.alphaRemote.Customers().Credit(t.Context(), short)
		require.NoError(t, err)
		require.Len(t, grants, 1)
		a.clock.Advance(2 * time.Second)
		grants, err = a.alphaRemote.Customers().Credit(t.Context(), short)
		require.NoError(t, err)
		require.Len(t, grants, 1)
		require.True(t, grants[0].Replayed)

		// A balance is the customer's own: a grant it cannot hold is refused.
		full := billing.CustomerID(uuid.New())
		_, err = a.alphaRemote.Customers().Credit(t.Context(), []billing.CreateCreditGrantParams{{
			CustomerID: full, Currency: walletUnit, Amount: decCredits(1000), Source: "critical", SourceID: "before-overflow",
		}})
		require.NoError(t, err)
		_, err = a.alphaRemote.Customers().Credit(t.Context(), []billing.CreateCreditGrantParams{{
			CustomerID: full, Currency: walletUnit, Amount: decCredits(math.MaxInt64 - 999),
			Source: "critical", SourceID: "overflow",
		}})
		failure := requireCode(t, err, billing.CodeInvalidParam)
		require.Equal(t, http.StatusBadRequest, failure.Status)
		require.Equal(t, "items[0].amount", *failure.Param)
		grants, err = a.alphaRemote.Customers().Credit(t.Context(), []billing.CreateCreditGrantParams{{
			CustomerID: billing.CustomerID(uuid.New()), Currency: walletUnit, Amount: decCredits(1000),
			Source: "critical", SourceID: "after-overflow",
		}})
		require.NoError(t, err)
		require.Len(t, grants, 1)
	})
}
