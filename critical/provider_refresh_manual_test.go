//go:build integration

package critical_test

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/open-rails/openrails"
	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db/gen"
	embedded "github.com/open-rails/openrails/internal/engine"
	"github.com/open-rails/openrails/internal/merchant"
	riverjobs "github.com/open-rails/openrails/internal/river"
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/rivertype"
	"github.com/stretchr/testify/require"
)

func TestManualProviderRefresh(t *testing.T) {
	t.Run("OR-J38-S78/recent-stripe-receipt-recovers-while-an-old-invoice-is-unreadable", func(t *testing.T) {
		a, accounts, sub := stripeMembership(t, func(w *world) {
			// Payment rows enforce a PostgreSQL wall-clock ceiling. Both
			// fixture renewals must remain in the past.
			w.clock.Advance(-70 * 24 * time.Hour)
		})
		const secret = "sk_test_old"
		core := accounts.accounts[secret].core
		remote := *sub.RailSubscriptionID

		a.clock.Advance(31 * 24 * time.Hour)
		older := core.RenewSubscription(remote, true)
		oldCharge, oldPath := core.LatestCharge(remote), "/v1/invoices/"+older["id"].(string)
		oldWatermark := a.clock.Now().UTC().Truncate(time.Second)
		a.clock.Advance(31 * 24 * time.Hour)
		core.RenewSubscription(remote, true)
		recentCharge := core.LatestCharge(remote)
		a.clock.Advance(time.Hour)

		// Every historical retry is refused until the fixture restores its read.
		core.Intercept(func(r *http.Request) bool {
			return r.Method == http.MethodGet && r.URL.Path == oldPath
		}, func(r *http.Request, _ func() *http.Response) (*http.Response, error) {
			return &http.Response{Request: r, StatusCode: http.StatusServiceUnavailable, Header: http.Header{"Content-Type": {"application/json"}},
				Body: io.NopCloser(strings.NewReader(`{"error":{"code":"api_error","message":"invoice temporarily unavailable"}}`))}, nil
		})
		rt := embedded.Graph(a.engine).Runtime
		w := riverjobs.ProviderRefreshWorker{DB: rt.DB, Config: rt.Config, Endpoints: rt.ProviderEndpoints, Clock: a.clock,
			Merchants: rt.Merchants, Contacts: rt.Contacts, StripeClients: rt.StripeClients, Log: slog.Default()}
		mid, psp := a.alpha.MerchantID().UUID(), sub.PSPID.UUID()
		scoped := func(fn func(context.Context, *gen.Queries) error) {
			t.Helper()
			require.NoError(t, rt.DB.RunInMerchantConn(merchant.WithID(t.Context(), a.alpha.MerchantID()), func(ctx context.Context) error {
				return fn(ctx, rt.DB.Gen(ctx))
			}))
		}
		scoped(func(ctx context.Context, q *gen.Queries) error {
			return q.UpsertPSPAppliedRefreshWatermark(ctx, gen.UpsertPSPAppliedRefreshWatermarkParams{MerchantID: mid, PspID: psp, WatermarkAt: oldWatermark})
		})
		appliedThrough := func() time.Time {
			t.Helper()
			var at time.Time
			scoped(func(ctx context.Context, q *gen.Queries) (err error) {
				at, err = q.GetPSPAppliedRefreshWatermark(ctx, gen.GetPSPAppliedRefreshWatermarkParams{MerchantID: mid, PspID: psp})
				return err
			})
			return at.UTC()
		}
		count := func(charge string) int {
			t.Helper()
			page, err := a.alpha.ListPayments(t.Context(), billing.PaymentListParams{TransactionID: charge})
			require.NoError(t, err)
			return len(page.Items)
		}
		refresh := func() error {
			return w.Work(t.Context(), &river.Job[riverjobs.ProviderRefreshRequestArgs]{JobRow: &rivertype.JobRow{}, Args: riverjobs.ProviderRefreshRequestArgs{MerchantID: mid}})
		}

		require.Zero(t, count(recentCharge))
		require.Zero(t, count(oldCharge))
		require.ErrorContains(t, refresh(), "incomplete")
		require.True(t, accounts.read(secret, oldPath), "the historic invoice was attempted")
		require.Equal(t, 1, count(recentCharge), "a verified current payment should land while older history is unreadable")
		require.Zero(t, count(oldCharge))
		require.Equal(t, oldWatermark, appliedThrough(), "a current receipt is no proof the historical window is complete")
		require.ErrorContains(t, refresh(), "incomplete")
		require.Equal(t, 1, count(recentCharge), "a retry does not duplicate a settled receipt")
		require.Equal(t, oldWatermark, appliedThrough())

		core.ClearIntercepts()
		var next *rivertype.JobSnoozeError
		require.ErrorAs(t, refresh(), &next, "the historical pass catches up one window at a time")
		require.Equal(t, 1, count(oldCharge))
		require.Equal(t, 1, count(recentCharge))
		require.True(t, appliedThrough().After(oldWatermark))
	})

	t.Run("OR-J38-S72/operator-refresh-coalesces-requests-and-retries", func(t *testing.T) {
		a, p, _ := nmiMembership(t)
		ctx := t.Context()
		fleet := hostFleet(t, a.world)

		type receipt struct {
			JobID         int64              `json:"job_id"`
			MerchantID    billing.MerchantID `json:"merchant_id"`
			RiverSchema   string             `json:"river_schema"`
			Queue         string             `json:"queue"`
			AlreadyQueued bool               `json:"already_queued"`
		}
		request := func() receipt {
			var out receipt
			require.NoError(t, json.Unmarshal([]byte(hostCLI(t, a.world, "provider-refresh", "--merchant", "alpha")), &out))
			require.Positive(t, out.JobID)
			require.Equal(t, a.alpha.MerchantID(), out.MerchantID)
			require.Equal(t, a.schema+"_river", out.RiverSchema)
			require.Equal(t, "provider_refresh", out.Queue)
			return out
		}
		var rosterReads atomic.Int32
		var providerDown atomic.Bool
		p.core.FailRequests(func(req *http.Request) bool {
			if req.Method != http.MethodGet || !strings.HasSuffix(req.URL.Path, "/v5/subscriptions") {
				return false
			}
			rosterReads.Add(1)
			return providerDown.Load()
		}, http.StatusServiceUnavailable, 100)
		providerDown.Store(true)
		require.NoError(t, a.engine.Start(ctx, openrails.WithRiverClient(fleet)))
		require.NoError(t, fleet.Start(ctx))
		require.Eventually(t, func() bool {
			jobs, err := fleet.JobList(ctx, river.NewJobListParams().Kinds("openrails.billing_pass").States(rivertype.JobStateCompleted))
			return err == nil && len(jobs.Jobs) > 0
		}, 20*time.Second, 25*time.Millisecond, "startup billing pass finishes")
		jobs, err := fleet.JobList(ctx, river.NewJobListParams().Kinds((refreshMerchantJob{}).Kind()))
		require.NoError(t, err)
		require.Empty(t, jobs.Jobs, "starting the workers queues no provider refresh")
		require.Zero(t, rosterReads.Load())

		first := request()
		require.False(t, first.AlreadyQueued)
		duplicate := request()
		require.True(t, duplicate.AlreadyQueued)
		require.Equal(t, first.JobID, duplicate.JobID)
		require.Eventually(t, func() bool {
			job, err := fleet.JobGet(ctx, first.JobID)
			return err == nil && job.State == rivertype.JobStateRetryable && len(job.Errors) > 0 && strings.Contains(job.Errors[0].Error, "incomplete")
		}, 30*time.Second, 25*time.Millisecond, "a provider error leaves the requested job retryable")
		require.Positive(t, rosterReads.Load())
		providerDown.Store(false)
		_, err = fleet.JobRetry(ctx, first.JobID)
		require.NoError(t, err)
		require.Eventually(t, func() bool {
			job, err := fleet.JobGet(ctx, first.JobID)
			return err == nil && job.State == rivertype.JobStateCompleted
		}, 75*time.Second, 25*time.Millisecond, "the same job resumes and completes")
	})
}
