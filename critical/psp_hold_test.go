//go:build integration

package critical_test

import (
	"encoding/json"
	"log/slog"
	"os"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/rivertype"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/merchantdocs"
	"github.com/open-rails/openrails/internal/nmimock"
	"github.com/open-rails/openrails/internal/vaulttest"
)

// heldWorld is an NMI claim world whose merchant configuration is in Vault,
// edited there outside OpenRails as an operator does.
type heldWorld struct {
	*claimWorld
	vault *vaulttest.Vault
	logs  *capturedLogs
}

const heldMessage = "PSP held: credentials missing; what needs it waits until they are added"

func newHeldWorld(t *testing.T) *heldWorld {
	t.Helper()
	addr, token := os.Getenv("OPENRAILS_CRITICAL_VAULT_ADDR"), os.Getenv("OPENRAILS_CRITICAL_VAULT_TOKEN")
	require.NotEmpty(t, addr, "critical configuration cases require real Vault")
	require.NotEmpty(t, token)
	t.Setenv(vaulttest.AddrEnv, addr)
	t.Setenv(vaulttest.TokenEnv, token)
	h := &heldWorld{vault: vaulttest.New(t), logs: &capturedLogs{}}
	a, p := newNMIWorld(t, func(w *world) {
		w.deps.Logger = slog.New(slog.NewJSONHandler(h.logs, nil))
		w.cfg.Vault, w.deps.Vault = h.vault.Config(), h.vault.Client()
		merchant := cfgMerchant(w.cfg, "alpha")
		merchant.DisplayName, merchant.PSPs = "", nil
		setCfgMerchant(&w.cfg, "alpha", merchant)
		beta := cfgMerchant(w.cfg, "beta")
		beta.DisplayName = ""
		setCfgMerchant(&w.cfg, "beta", beta)
	})
	h.claimWorld = &claimWorld{a: a, p: p, now: a.clock.Now()}
	h.putPSP(t, true)
	h.announce(t)
	require.Eventually(t, func() bool { return h.keyConfigured(t) == 1 }, 20*time.Second, 50*time.Millisecond, "the PSP Vault declares is served")
	p.core.AddPlan(nmimock.Plan{ID: "weekly", Name: "Weekly", Amount: "10.00", Days: 7})
	product, err := a.alpha.CreateProduct(t.Context(), billing.CreateProductParams{Key: "nmi-membership", DisplayName: "NMI membership", Entitlements: []string{"nmi:member"}})
	require.NoError(t, err)
	price, err := a.alpha.CreateProviderPrice(t.Context(), billing.CreateProviderPriceParams{ProductID: product.ID, Key: "nmi-weekly", PSP: "nmi", PlanID: "weekly", Currency: "USD"})
	require.NoError(t, err)
	h.price = price.ID
	return h
}

// putPSP writes the merchant's NMI PSP to Vault, its security key with it or
// not, as an operator's own Vault write: nothing announces it.
func (h *heldWorld) putPSP(t *testing.T, keyed bool) {
	t.Helper()
	secrets := map[string]string{"webhook_signing_secret": "critical-nmi-webhook"}
	if keyed {
		secrets["security_key"] = "critical-nmi-key"
	}
	h.vault.Put(t, "openrails/merchants/"+h.a.alpha.MerchantID().UUID().String()+"/psps/nmi", merchantdocs.PSP{
		Rail: "nmi", Environment: string(billing.EnvironmentTest), AccountID: "critical-gateway",
		Settings: map[string]any{"tokenization_key": "critical-collect-key"}, Secrets: secrets,
	})
}

// announce tells the replicas the merchant's configuration changed.
func (h *heldWorld) announce(t *testing.T) {
	t.Helper()
	_, err := h.a.pool.Exec(t.Context(), "SELECT pg_notify($1, $2)", merchantdocs.Channel(h.a.schema), h.a.alpha.MerchantID().UUID().String())
	require.NoError(t, err)
}

// keyConfigured is 1 when the served NMI PSP has its security key, 0 when it
// does not, -1 when no NMI PSP is served.
func (h *heldWorld) keyConfigured(t *testing.T) int {
	t.Helper()
	psps, err := h.a.alpha.ListPSPs(t.Context(), billing.PSPListParams{})
	require.NoError(t, err)
	for _, psp := range psps.Items {
		if psp.Key == "nmi" {
			if psp.Credentials["security_key"].Configured {
				return 1
			}
			return 0
		}
	}
	return -1
}

func recoveryJobs(t *testing.T, fleet *river.Client[pgx.Tx]) []*rivertype.JobRow {
	t.Helper()
	jobs, err := fleet.JobList(t.Context(), recoveryList())
	require.NoError(t, err)
	return jobs.Jobs
}

// recoveryList lists the PSP's read jobs still to run: a copy a configuration
// reload queued takes over from the one it woke, which ends.
func recoveryList() *river.JobListParams {
	return river.NewJobListParams().Kinds("openrails.psp_reads").States(rivertype.JobStateAvailable, rivertype.JobStatePending,
		rivertype.JobStateRunning, rivertype.JobStateRetryable, rivertype.JobStateScheduled)
}

// parked reports the one recovery job asleep for a day after at least
// snoozes parks (a configuration reload may wake it once more); it never
// fails the test itself, so it can poll.
func parked(t *testing.T, fleet *river.Client[pgx.Tx], snoozes int64) bool {
	jobs, err := fleet.JobList(t.Context(), recoveryList())
	if err != nil || len(jobs.Jobs) != 1 {
		return false
	}
	job := jobs.Jobs[0]
	if job.State != rivertype.JobStateScheduled || !job.ScheduledAt.After(time.Now().Add(23*time.Hour)) {
		return false
	}
	var meta struct {
		Snoozes int64 `json:"snoozes"`
	}
	return json.Unmarshal(job.Metadata, &meta) == nil && meta.Snoozes >= snoozes
}

// snoozes is how often the one recovery job has parked.
func snoozes(t *testing.T, fleet *river.Client[pgx.Tx]) int64 {
	t.Helper()
	var meta struct {
		Snoozes int64 `json:"snoozes"`
	}
	require.NoError(t, json.Unmarshal(recoveryJobs(t, fleet)[0].Metadata, &meta))
	return meta.Snoozes
}

// waitParked waits for the recovery's snoozes-th park, showing the job and
// what the world logged when it does not come.
func waitParked(t *testing.T, h *heldWorld, fleet *river.Client[pgx.Tx], snoozes int64, msg string) {
	t.Helper()
	waitRecovery(t, h, fleet, func() bool { return parked(t, fleet, snoozes) }, msg)
}

// waitRecovery waits for cond, showing the recovery job and what the world
// logged when it does not come.
func waitRecovery(t *testing.T, h *heldWorld, fleet *river.Client[pgx.Tx], cond func() bool, msg string) {
	t.Helper()
	if assert.Eventually(t, cond, 20*time.Second, 50*time.Millisecond, msg) {
		return
	}
	for _, job := range recoveryJobs(t, fleet) {
		t.Logf("recovery job %d: %s, attempt %d, scheduled %s from now, errors %v, metadata %s", job.ID, job.State, job.Attempt, time.Until(job.ScheduledAt).Round(time.Second), job.Errors, job.Metadata)
	}
	logs := h.logs.text()
	if len(logs) > 6000 {
		logs = logs[len(logs)-6000:]
	}
	t.Logf("logs: %s", logs)
	t.FailNow()
}

func TestPSPHolds(t *testing.T) {
	t.Run("OR-J15-S99/a-recovery-read-of-a-psp-without-credentials-waits-for-them-and-runs-once-they-are-added", func(t *testing.T) {
		h := newHeldWorld(t)
		c := h.claimWorld
		price, err := c.a.alpha.GetPrice(t.Context(), c.price)
		require.NoError(t, err)
		m := c.schedule(t, c.now.Add(-20*claimDay), c.now.Add(claimDay))
		vault := c.p.core.Vault(m.vault)
		require.NoError(t, c.p.persist(t.Context()))

		// The operator's key is not in Vault yet.
		h.putPSP(t, false)
		h.announce(t)
		require.Eventually(t, func() bool { return h.keyConfigured(t) == 0 }, 20*time.Second, 50*time.Millisecond, "the PSP is served without its key")

		// The import lands the member without its price and queues the read.
		res, err := c.a.alpha.ImportBilling(t.Context(), billing.DeclaredBilling{AsOf: c.now, DefaultPSP: billing.PSPRef{Key: "nmi"},
			Customers:      []billing.DeclaredCustomer{{Customer: m.customer}},
			PaymentMethods: []billing.DeclaredPaymentMethod{{SourceID: "card", Customer: m.customer, Rail: "nmi", RailCustomerRef: m.vault, RailMethodRef: vault.BillingID}},
			Subscriptions:  []billing.DeclaredSubscription{{SourceID: "unpriced", Customer: m.customer, Product: price.ProductID, Rail: "nmi", RailSubscriptionID: m.schedule}},
		})
		require.NoError(t, err)
		require.Empty(t, res.Blocked, "%v", res.Reasons)
		id := uuid.UUID(onlySubscription(t, c.a.alpha, m.customer).ID)
		fleet := quietFleet(t, c.a.world)
		require.Len(t, recoveryJobs(t, fleet), 1, "the import queues one read of the PSP")

		// The read waits a day for the key: no error, no retry, no attempt.
		waitRecovery(t, h, fleet, func() bool {
			jobs := recoveryJobs(t, fleet)
			return parked(t, fleet, 1) || len(jobs) == 1 && len(jobs[0].Errors) > 0
		}, "the recovery parks or fails")
		require.Empty(t, recoveryJobs(t, fleet)[0].Errors, "a held PSP is no error")
		waitParked(t, h, fleet, 1, "the recovery parks a day")
		// Woken before the key, it parks again; it logs nothing more.
		before := snoozes(t, fleet)
		wakeJobs(t, fleet, "openrails.psp_reads")
		waitParked(t, h, fleet, before+1, "woken early, it parks again")
		time.Sleep(2 * time.Second)
		require.LessOrEqual(t, snoozes(t, fleet), before+2, "nothing keeps waking it")
		require.Equal(t, 0, recoveryJobs(t, fleet)[0].Attempt, "parking spends no attempt")
		require.Zero(t, c.count(t, "subscriptions", "id = $2 AND price_id IS NOT NULL", id), "no price is read without the key")
		held := logged(t, h.logs, heldMessage)
		require.Len(t, held, 1, "the held PSP logs once, not per run: %s", h.logs.text())
		require.Equal(t, "nmi", held[0]["psp"])
		require.Contains(t, held[0]["detail"], "security_key", "it names the missing secret")
		require.Empty(t, logged(t, h.logs, "jobexecutor.JobExecutor: Job errored; retrying"), "River logs no error for a held PSP")
		require.Empty(t, logged(t, h.logs, "provider pull: rail not armed — merchant secret missing"))

		// The operator adds the key in Vault, announcing nothing: the
		// parked read runs without anyone queuing it.
		h.putPSP(t, true)
		advanceTo(c.a.world, c.a.clock.Now().Add(time.Minute))
		require.Eventually(t, func() bool {
			return c.count(t, "subscriptions", "id = $2 AND price_id IS NOT NULL", id) == 1
		}, 30*time.Second, 50*time.Millisecond, "the key wakes the read, which takes the price from NMI's plan")
		read := onlySubscription(t, c.a.alpha, m.customer)
		require.NotNil(t, read.PriceID)
		require.Equal(t, c.price, *read.PriceID)
		require.Len(t, logged(t, h.logs, heldMessage), 1)
		require.Len(t, logged(t, h.logs, "PSP no longer held"), 1)
	})
}
