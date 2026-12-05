//go:build integration

package critical_test

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"testing"
	"time"

	"github.com/open-rails/authkit/authtest"
	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/billingimport"
	"github.com/open-rails/openrails/internal/ccbillmock"
	"github.com/open-rails/openrails/internal/failpoint"
	"github.com/open-rails/openrails/internal/stripemock"
	"github.com/riverqueue/river/rivertype"
	"github.com/stretchr/testify/require"
)

func TestPSPImportSafeguards(t *testing.T) {
	t.Run("OR-J38-S76/a-failed-import-is-never-applied", func(t *testing.T) {
		iw := bootImportWorld(t, "stripe")
		start := iw.clock.Now().Add(-10 * 24 * time.Hour).Truncate(time.Second)
		iw.stripe.AddProduct("prod_basic", "Basic")
		iw.stripe.AddPrice(stripemock.Price{ID: "price_basic", Product: "prod_basic", Amount: 999, Interval: "month"})
		iw.stripe.AddSubscription(iw.stripe.AddCustomer(iw.bob.Email, "Bob", nil), "pm_bob", "price_basic", 999, start, start.AddDate(0, 1, 0))
		iw.clock.Advance(time.Minute)
		iw.start(t)
		id := iw.pull(t, billing.CreatePSPImportParams{PSP: billing.PSPRef{Key: "stripe"}}).ID
		_, err := invoke[*billing.Product](t.Context(), iw.api, "CreateProduct", billing.CreateProductParams{Key: "basic", DisplayName: "basic", Entitlements: []string{"member:basic"}})
		require.NoError(t, err)
		_, err = invoke[*billing.Price](t.Context(), iw.api, "CreateProviderPrice", billing.CreateProviderPriceParams{ProductKey: "basic", Key: "stripe-basic", PSP: "stripe", PriceID: "price_basic", Archived: true})
		require.NoError(t, err)
		require.NoError(t, iw.link(t, id, billing.LinkPSPImportParams{}))

		// Every landing of the import's book fails before it commits: the
		// apply fails. (One that loses its answer after committing is not a
		// failure: the next attempt finds the book landed.)
		remove := failpoint.Set(func(_ context.Context, site failpoint.Site) error {
			if site.Point == failpoint.BeforeComplete && site.Kind == billingimport.FailpointKind {
				return errors.New("billing import landing failed")
			}
			return nil
		})
		t.Cleanup(remove)
		_, err = invoke[*billing.PSPImport](t.Context(), iw.alpha, "ApplyPSPImport", id)
		require.NoError(t, err)
		var last string
		if !await(func() bool {
			imp, err := invoke[*billing.PSPImport](t.Context(), iw.api, "GetPSPImport", id)
			if err != nil {
				last = err.Error()
				return false
			}
			if imp.Status == billing.PSPImportFailed {
				return true
			}
			var jobs []string
			for _, job := range iw.jobs(t, id) {
				var errs []string
				for _, e := range job.Errors {
					errs = append(errs, e.Error)
				}
				jobs = append(jobs, fmt.Sprintf("%s attempt %d errors %q", job.State, job.Attempt, errs))
				if job.State == rivertype.JobStateRetryable {
					_, _ = iw.fleet.JobRetry(t.Context(), job.ID)
				}
			}
			last = fmt.Sprintf("status %s, error %v; jobs %v", imp.Status, deref(imp.Error), jobs)
			return false
		}, 60*time.Second, 50*time.Millisecond) {
			t.Fatalf("the apply fails: %s", last)
		}
		remove()

		_, err = invoke[*billing.PSPImport](t.Context(), iw.alpha, "ApplyPSPImport", id)
		status, code := refusalCode(t, err)
		require.Equal(t, http.StatusConflict, status)
		require.Equal(t, billing.CodeResourceConflict, code)
		imp, err := invoke[*billing.PSPImport](t.Context(), iw.api, "GetPSPImport", id)
		require.NoError(t, err)
		require.Equal(t, billing.PSPImportFailed, imp.Status, "a person creates a failed import again")
	})

	t.Run("OR-J38-S142/an-import-reads-at-most-ten-years-of-history", func(t *testing.T) {
		iw := bootImportWorld(t, "stripe")
		now := iw.clock.Now().Truncate(time.Second)
		started := now.AddDate(-20, 0, 0)
		iw.stripe.AddProduct("prod_basic", "Basic")
		iw.stripe.AddPrice(stripemock.Price{ID: "price_basic", Product: "prod_basic", Amount: 999, Interval: "month"})
		iw.stripe.AddSubscription(iw.stripe.AddCustomer(iw.bob.Email, "Bob", nil), "pm_bob", "price_basic", 999, started, now.Add(20*24*time.Hour))
		iw.clock.Advance(time.Minute)
		iw.start(t)

		tooOld := iw.clock.Now().AddDate(-11, 0, 0)
		_, err := invoke[*billing.PSPImport](t.Context(), iw.api, "CreatePSPImport", billing.CreatePSPImportParams{PSP: billing.PSPRef{Key: "stripe"}, HistorySince: &tooOld})
		status, code := refusalCode(t, err)
		require.Equal(t, http.StatusBadRequest, status)
		require.Equal(t, billing.CodeInvalidParam, code)

		// A start just inside ten calendar years is read as asked, never moved.
		asked := iw.clock.Now().AddDate(-10, 0, 0).Add(time.Hour).Truncate(time.Second)
		imp := iw.pull(t, billing.CreatePSPImportParams{PSP: billing.PSPRef{Key: "stripe"}, HistorySince: &asked})
		require.NotNil(t, imp.HistorySince)
		require.True(t, asked.Equal(*imp.HistorySince), "history starts where asked: %s, not %s", asked, *imp.HistorySince)

		// A provider record twenty years old starts the history ten years back.
		imp = iw.pull(t, billing.CreatePSPImportParams{PSP: billing.PSPRef{Key: "stripe"}})
		require.NotNil(t, imp.HistorySince)
		floor := iw.clock.Now().AddDate(-10, 0, 0)
		require.WithinDuration(t, floor, *imp.HistorySince, time.Hour, "history starts at the ten-year limit, not at %s", started)
	})

	t.Run("OR-J38-S77/a-price-picked-for-an-import-record-is-never-deleted", func(t *testing.T) {
		iw := newImportWorld(t, "ccbill")
		for _, key := range []string{"picked", "current"} {
			_, err := invoke[*billing.Product](t.Context(), iw.alphaRemote, "CreateProduct", billing.CreateProductParams{Key: key, DisplayName: key, Entitlements: []string{"member:" + key}})
			require.NoError(t, err)
		}
		price := func(product, key string, archived bool) *billing.Price {
			t.Helper()
			created, err := invoke[*billing.Price](t.Context(), iw.alphaRemote, "CreateProviderPrice", billing.CreateProviderPriceParams{ProductKey: product, Key: key, PSP: "ccbill", FlexID: "681cb38f-afb9-4665-931f-2b896072178a",
				RecurringBillingOptionID: "0000000023", UnitAmount: ptr(decUSD(23_000_000)), Currency: "USD", BillingIntervalHours: ptr(720), Archived: archived})
			require.NoError(t, err)
			return created
		}
		picked := price("picked", "ccbill-23-legacy", true)
		dave := authtest.NewUser(t, iw.auth)
		next := iw.clock.Now().Add(20 * 24 * time.Hour)
		ref := iw.ccbill.AddMember(ccbillmock.Member{Username: dave.Username, Email: dave.Email, Signup: iw.clock.Now().Add(-40 * 24 * time.Hour), Rebill: &next})
		imp := iw.pull(t, billing.CreatePSPImportParams{PSP: billing.PSPRef{Key: "ccbill"}})
		record := iw.records(t, imp.ID)[ref]
		require.NoError(t, iw.link(t, imp.ID, billing.LinkPSPImportParams{Prices: []billing.PSPImportPriceLink{{Record: record.ID, Price: &picked.ID}}}))
		// A live price of another product takes over the provider object: the
		// picked price keeps no PSP link.
		price("current", "ccbill-23", false)

		status, code := refusalCode(t, invokeErr(t.Context(), iw.alphaRemote, "DeleteProduct", picked.ProductID, billing.DeleteProductParams{}))
		require.Equal(t, http.StatusConflict, status)
		require.Equal(t, billing.CodeProductInUse, code)
		kept, err := invoke[*billing.Price](t.Context(), iw.alphaRemote, "GetPrice", picked.ID)
		require.NoError(t, err)
		require.Equal(t, picked.ID, kept.ID)
		require.Equal(t, picked.ID, *iw.records(t, imp.ID)[ref].ManualPrice, "the pick still names it")
	})
}
