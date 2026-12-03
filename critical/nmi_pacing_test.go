//go:build integration

package critical_test

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/billing"
	embedded "github.com/open-rails/openrails/internal/engine"
	"github.com/open-rails/openrails/internal/intents"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/nmimock"
)

// nmiReads are the gateway's arrivals that read: Query API posts and v5 GETs.
func nmiReads(arrivals []nmimock.Arrival) []nmimock.Arrival {
	var out []nmimock.Arrival
	for _, a := range arrivals {
		if a.API == "query" || a.API == "v5" && a.Method == http.MethodGet {
			out = append(out, a)
		}
	}
	return out
}

// afterFault is the one arrival a fault answered and the arrival after it.
func afterFault(t *testing.T, arrivals []nmimock.Arrival) (nmimock.Arrival, nmimock.Arrival) {
	t.Helper()
	for i, a := range arrivals {
		if a.Fault {
			require.Greater(t, len(arrivals), i+1, "a request followed the fault")
			return a, arrivals[i+1]
		}
	}
	t.Fatal("no fault answered a request")
	return nmimock.Arrival{}, nmimock.Arrival{}
}

// mostInOneSecond is the most arrivals any one second holds.
func mostInOneSecond(arrivals []nmimock.Arrival) int {
	most := 0
	for i := range arrivals {
		n := 0
		for _, b := range arrivals[i:] {
			if b.At.Sub(arrivals[i].At) < time.Second {
				n++
			}
		}
		most = max(most, n)
	}
	return most
}

// nmiHistoryRead matches a Query API read other than the posture probe's.
func nmiHistoryRead(r *http.Request) bool {
	if !strings.HasSuffix(r.URL.Path, "/query.php") {
		return false
	}
	form := formOf(r)
	return form.Get("report_type") != "test_mode_status"
}

// formOf is r's form, its body left to be read again.
func formOf(r *http.Request) url.Values {
	body, _ := io.ReadAll(r.Body)
	r.Body = io.NopCloser(bytes.NewReader(body))
	form, _ := url.ParseQuery(string(body))
	return form
}

func TestNMIPacing(t *testing.T) {
	t.Run("OR-J15-S87/a-burst-of-attribution-and-catch-up-reads-stays-paced", func(t *testing.T) {
		a, p := newNMIWorld(t, unconnectedNMI, func(w *world) { w.deps.Redis = criticalRedis(t) })
		b := importNMIBookAttributing(t, a, p, "nmi", 150, 3*24*time.Hour, 10*24*time.Hour)
		fleet := quietFleet(t, a.world)
		cause := "psp.credentials:" + pspIDOf(t, a.alpha, "nmi").UUID().String()
		require.Eventually(t, func() bool { return blockedReads(t, a.world, cause) == len(b.subs) && len(recoveryJobs(t, fleet)) == 0 }, 20*time.Second, 20*time.Millisecond,
			"the import's reads wait for credentials, with no job polling them")
		a.clock.Advance(24 * 24 * time.Hour)
		p.core.RunDue()
		require.NoError(t, p.persist(t.Context()))
		runRegistered(t, fleet, "openrails.billing_pass", 1)
		catchUpsSettled(t, fleet)

		fleet = connectNMI(t, a, fleet)
		mark := len(p.core.Arrivals())
		a.clock.Advance(time.Hour)
		// Restarted with its key, the PSP holds no longer: the recheck of
		// the open causes releases the reads.
		runRegistered(t, fleet, "openrails.block_recheck", 1)
		wakeJobs(t, fleet, "openrails.psp_reads")
		runRegistered(t, fleet, "openrails.billing_pass", 1)
		waiting := func() int {
			var n int
			require.NoError(t, a.pool.QueryRow(t.Context(), "SELECT count(*) FROM "+pgx.Identifier{a.schema, "psp_reads"}.Sanitize()+" WHERE merchant_id = $1 AND reasons <> '{unverified}'",
				a.alpha.MerchantID().UUID()).Scan(&n))
			return n
		}
		require.Eventually(t, func() bool {
			return pspFreshness(t, a.alpha, "nmi").Current && waiting() == 0
		}, 60*time.Second, 50*time.Millisecond, "the catch-up and the import's reads both finish")
		catchUpsSettled(t, fleet)
		require.EqualValues(t, 2, pspFreshness(t, a.alpha, "nmi").CatchUp.Renewed, "the gap hid two renewals")
		for i, id := range b.subs {
			sub, err := a.alpha.Subscriptions().Get(t.Context(), id)
			require.NoError(t, err)
			require.True(t, sub.CurrentPeriodEndsAt.Equal(b.dues[i].Add(720*time.Hour)))
		}

		arrived := nmiReads(p.core.Arrivals()[mark:])
		require.GreaterOrEqual(t, len(arrived), 7, "each schedule's record, its transactions, its vault's cards, the history and the catch-up's reads")
		for _, r := range arrived {
			require.LessOrEqual(t, r.InFlight, 4, "at most four bulk reads of one account in flight")
		}
		require.LessOrEqual(t, mostInOneSecond(arrived), 10, "at most ten bulk reads a second, two jobs' reads on one schedule")
		require.GreaterOrEqual(t, arrived[len(arrived)-1].At.Sub(arrived[0].At), time.Duration(len(arrived)-1)*time.Second/10)
		require.Empty(t, p.core.Unexpected())
	})

	t.Run("OR-J15-S88/a-query-api-429-backs-off-and-the-read-resumes", func(t *testing.T) {
		a, p, _, fleet := staleImport(t)
		fleet = connectNMI(t, a, fleet)
		p.core.TooManyRequests(nmiHistoryRead, 1, 2*time.Second)
		mark := len(p.core.Arrivals())
		a.clock.Advance(time.Hour)
		runRegistered(t, fleet, "openrails.billing_pass", 1)
		require.Eventually(t, func() bool { return pspFreshness(t, a.alpha, "nmi").Current }, 20*time.Second, 20*time.Millisecond,
			"the catch-up's read waits out the 429 and the PSP is current in the same pass")
		catchUpsSettled(t, fleet)
		f := pspFreshness(t, a.alpha, "nmi")
		require.Empty(t, f.Cause, "a rate limit is not an unreachable PSP")
		require.NotNil(t, f.CatchUp)
		require.EqualValues(t, 2, f.CatchUp.Renewed)

		limited, next := afterFault(t, p.core.Arrivals()[mark:])
		require.Equal(t, "query", limited.API)
		require.GreaterOrEqual(t, next.At.Sub(limited.At), 2*time.Second, "nothing reaches the account before the Retry-After NMI named")
	})

	t.Run("OR-J26-S66/a-renewal-sale-nmi-rate-limits-is-not-a-decline-and-waits-out-the-backoff", func(t *testing.T) {
		a, p, sub := nmiEngineMembership(t)
		p.core.RateLimitPayments(1)
		mark := len(p.core.Arrivals())
		row := executeEngineRenewal(t, a, sub)
		require.Equal(t, intents.StatusFailedTerminal, row.Status, "a rate-limited sale was not processed: nothing to verify")
		var proof struct {
			NotExecuted bool   `json:"not_executed"`
			Code        string `json:"not_executed_code"`
			Declined    bool   `json:"declined"`
		}
		require.NoError(t, json.Unmarshal(row.ResultEvidence, &proof))
		require.True(t, proof.NotExecuted)
		require.Equal(t, "not_dispatched", proof.Code)
		require.False(t, proof.Declined)
		_, declined, err := intents.LoadRecurringDecline(row)
		require.NoError(t, err)
		require.False(t, declined, "never a decline")
		current, err := a.alpha.Subscriptions().Get(t.Context(), sub.ID)
		require.NoError(t, err)
		require.Equal(t, billing.SubscriptionActive, current.Status)
		require.Nil(t, current.Dunning, "a rate limit opens no dunning")
		p.money(t, 1, 1000)

		// The renewal is sent again at once: NMI hears nothing until the
		// account's backoff ends.
		executeEngineRenewal(t, a, sub)
		require.Eventually(t, func() bool {
			s, err := a.alpha.Subscriptions().Get(t.Context(), sub.ID)
			return err == nil && s.CurrentPeriodEndsAt.After(*sub.CurrentPeriodEndsAt)
		}, 20*time.Second, 20*time.Millisecond, "the second sale renews the subscription")
		p.money(t, 2, 2000)
		limited, next := afterFault(t, p.core.Arrivals()[mark:])
		require.Equal(t, "direct", limited.API)
		require.GreaterOrEqual(t, next.At.Sub(limited.At), time.Second, "no request reaches the account before its backoff ends")

		renewals, err := invoke[*billing.ListPage[billing.Renewal]](t.Context(), a.alpha, "ListRenewals", billing.RenewalListParams{SubscriptionID: sub.ID})
		require.NoError(t, err)
		require.NotEmpty(t, renewals.Items)
		cycle, err := invoke[*billing.Renewal](t.Context(), a.alpha, "GetRenewal", renewals.Items[0].ID)
		require.NoError(t, err)
		require.Equal(t, "approved", cycle.FirstOutcome, "the rate-limited send is no attempt")
		require.Len(t, cycle.Attempts, 1)
	})

	t.Run("OR-J26-S78/a-renewal-whose-order-read-fails-before-any-sale-is-no-submitted-charge-and-is-collected-once-nmi-answers", func(t *testing.T) {
		a, p, sub := nmiEngineMembership(t)
		var down atomic.Bool
		down.Store(true)
		p.core.FailRequests(func(r *http.Request) bool {
			if !down.Load() || !strings.HasSuffix(r.URL.Path, "/query.php") {
				return false
			}
			body, _ := io.ReadAll(r.Body)
			r.Body = io.NopCloser(bytes.NewReader(body))
			form, _ := url.ParseQuery(string(body))
			return form.Get("order_id") != ""
		}, http.StatusServiceUnavailable, 1_000_000)
		row := executeEngineRenewal(t, a, sub)
		require.Equal(t, intents.StatusFailedRetryable, row.Status, "the read sent nothing: it is retried")
		require.Empty(t, intents.EvidenceString(row, "submitted_at"), "no sale was fenced")
		findings, err := invoke[*billing.ListPage[billing.Finding]](t.Context(), a.alpha, "ListFindings", billing.FindingListParams{Type: "life.submission.unresolved"})
		require.NoError(t, err)
		require.Empty(t, findings.Items, "no sale was sent, so no charge is in doubt")
		p.money(t, 1, 1000)

		// NMI answers again: the next attempt reads the order and sends once.
		down.Store(false)
		rt := embedded.Graph(a.engine).Runtime
		require.NoError(t, rt.DB.RunInMerchantConn(merchant.WithID(t.Context(), a.alpha.MerchantID()), func(ctx context.Context) error {
			var err error
			row, err = rt.IntentRunner().ExecuteNowByID(ctx, row.ID)
			return err
		}))
		require.Eventually(t, func() bool {
			s, err := a.alpha.Subscriptions().Get(t.Context(), sub.ID)
			return err == nil && s.CurrentPeriodEndsAt.After(*sub.CurrentPeriodEndsAt)
		}, 20*time.Second, 20*time.Millisecond, "the renewal is collected")
		p.money(t, 2, 2000)
		findings, err = invoke[*billing.ListPage[billing.Finding]](t.Context(), a.alpha, "ListFindings", billing.FindingListParams{Type: "life.submission.unresolved"})
		require.NoError(t, err)
		require.Empty(t, findings.Items)
	})
}
