//go:build integration

package critical_test

import (
	"log/slog"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/rivertype"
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
	vault       *vaulttest.Vault
	logs        *capturedLogs
	newPayments bool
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
	eventually(t, func() bool { return h.keyConfigured(t) == 1 }, 20*time.Second, 50*time.Millisecond, "the PSP Vault declares is served")
	p.core.AddPlan(nmimock.Plan{ID: "weekly", Name: "Weekly", Amount: "10.00", Days: 7})
	product, err := invoke[*billing.Product](t.Context(), a.alpha, "CreateProduct", billing.CreateProductParams{Key: "nmi-membership", DisplayName: "NMI membership", Entitlements: []string{"nmi:member"}})
	require.NoError(t, err)
	price, err := invoke[*billing.Price](t.Context(), a.alpha, "CreateProviderPrice", billing.CreateProviderPriceParams{ProductID: product.ID, Key: "nmi-weekly", PSP: "nmi", PlanID: "weekly", Currency: "USD"})
	require.NoError(t, err)
	h.price = price.ID
	return h
}

// putPSP writes the merchant's NMI PSP to Vault, its security key with it or
// not, as an operator's own Vault write: nothing announces it.
func (h *heldWorld) putPSP(t *testing.T, keyed bool) {
	t.Helper()
	if keyed {
		h.putPSPKey(t, "critical-nmi-key")
		return
	}
	h.putPSPKey(t, "")
}

func (h *heldWorld) putPSPKey(t *testing.T, key string) {
	t.Helper()
	secrets := map[string]string{"webhook_signing_secret": "critical-nmi-webhook"}
	if key != "" {
		secrets["security_key"] = key
	}
	h.vault.Put(t, "openrails/merchants/"+h.a.alpha.MerchantID().UUID().String()+"/psps/nmi", merchantdocs.PSP{
		Rail: "nmi", Environment: string(billing.EnvironmentTest), AccountID: "critical-gateway", TakesNewPayments: h.newPayments,
		Settings: map[string]any{"tokenization_key": "critical-collect-key"}, Secrets: secrets,
	})
}

// takeNewPayments enables new checkouts on the NMI PSP and waits until it is
// served that way.
func (h *heldWorld) takeNewPayments(t *testing.T) {
	t.Helper()
	h.newPayments = true
	h.putPSPKey(t, "critical-nmi-key")
	h.announce(t)
	eventually(t, func() bool {
		psps, err := invoke[*billing.ListPage[billing.PSP]](t.Context(), h.a.alpha, "ListPSPs", billing.PSPListParams{})
		require.NoError(t, err)
		for _, psp := range psps.Items {
			if psp.Key == "nmi" {
				return psp.TakesNewPayments
			}
		}
		return false
	}, 20*time.Second, 50*time.Millisecond, "the NMI PSP takes new payments")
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
	psps, err := invoke[*billing.ListPage[billing.PSP]](t.Context(), h.a.alpha, "ListPSPs", billing.PSPListParams{})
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

// queuedReads counts alpha's subscriptions queued for a read of their PSP.
func queuedReads(t *testing.T, w *world) int {
	t.Helper()
	var n int
	require.NoError(t, w.pool.QueryRow(t.Context(), "SELECT count(*) FROM "+pgx.Identifier{w.schema, "psp_reads"}.Sanitize()+" WHERE merchant_id = $1",
		w.alpha.MerchantID().UUID()).Scan(&n))
	return n
}

// blockedReads counts alpha's subscriptions whose queued PSP read waits on
// psp's open hold.psp_credentials incident.
func blockedReads(t *testing.T, w *world, psp billing.PSPID) int {
	t.Helper()
	var n int
	require.NoError(t, w.pool.QueryRow(t.Context(), "SELECT count(*) FROM "+pgx.Identifier{w.schema, "psp_reads"}.Sanitize()+" r JOIN "+pgx.Identifier{w.schema, "incidents"}.Sanitize()+
		" h ON h.id = r.blocked_by WHERE r.merchant_id = $1 AND h.type = 'hold.psp_credentials' AND h.psp_id = $2 AND h.state = 'open'",
		w.alpha.MerchantID().UUID(), psp.UUID()).Scan(&n))
	return n
}

// waitRecovery waits for cond, showing the recovery jobs and what the world
// logged when it does not come.
func waitRecovery(t *testing.T, h *heldWorld, fleet *river.Client[pgx.Tx], cond func() bool, msg string) {
	t.Helper()
	if await(cond, 20*time.Second, 50*time.Millisecond) {
		return
	}
	for _, job := range recoveryJobs(t, fleet) {
		t.Logf("recovery job %d: %s, attempt %d, scheduled %s from now, errors %v, metadata %s", job.ID, job.State, job.Attempt, job.ScheduledAt.Sub(riverNow(fleet)).Round(time.Second), job.Errors, job.Metadata)
	}
	logs := h.logs.text()
	if len(logs) > 6000 {
		logs = logs[len(logs)-6000:]
	}
	t.Logf("logs: %s", logs)
	t.Fatal(msg)
}

func TestPSPHolds(t *testing.T) {
	t.Run("OR-J15-S99/a-recovery-read-of-a-psp-without-credentials-waits-for-them-and-runs-once-they-are-added", func(t *testing.T) {
		h := newHeldWorld(t)
		c := h.claimWorld
		price, err := invoke[*billing.Price](t.Context(), c.a.alpha, "GetPrice", c.price)
		require.NoError(t, err)
		m := c.schedule(t, c.now.Add(-20*claimDay), c.now.Add(claimDay))
		vault := c.p.core.Vault(m.vault)
		require.NoError(t, c.p.persist(t.Context()))

		// The operator's key is not in Vault yet.
		h.putPSP(t, false)
		h.announce(t)
		eventually(t, func() bool { return h.keyConfigured(t) == 0 }, 20*time.Second, 50*time.Millisecond, "the PSP is served without its key")

		// The import lands the member without its price and queues the read.
		res, err := c.a.alpha.Merchant().Import(t.Context(), billing.DeclaredBilling{AsOf: c.now, DefaultPSP: billing.PSPRef{Key: "nmi"},
			Customers:      []billing.DeclaredCustomer{{Customer: m.customer}},
			PaymentMethods: []billing.DeclaredPaymentMethod{{SourceID: "card", Customer: m.customer, Rail: "nmi", RailCustomerRef: m.vault, RailMethodRef: vault.BillingID}},
			Subscriptions:  []billing.DeclaredSubscription{{SourceID: "unpriced", Customer: m.customer, Product: price.ProductID, Rail: "nmi", RailSubscriptionID: m.schedule}},
		})
		require.NoError(t, err)
		require.Empty(t, res.Blocked, "%v", res.Reasons)
		id := uuid.UUID(onlySubscription(t, c.a.alpha, m.customer).ID)
		fleet := quietFleet(t, c.a.world)
		// One subscription waits to be read, queued for the import and as
		// unverified. The PSP's reads job may run twice, a run following one
		// already going when it was queued.
		require.Equal(t, 1, queuedReads(t, c.a.world), "the import queues one read")

		// The read waits on the PSP's credentials: its row names their
		// incident and its job ends, with no error, no retry and no attempt
		// left to poll it.
		psp := pspIDOf(t, c.a.alpha, "nmi")
		waitRecovery(t, h, fleet, func() bool { return blockedReads(t, c.a.world, psp) == 1 && len(recoveryJobs(t, fleet)) == 0 }, "the read waits on the PSP's credentials")
		jobs, err := fleet.JobList(t.Context(), river.NewJobListParams().Kinds("openrails.psp_reads"))
		require.NoError(t, err)
		require.NotEmpty(t, jobs.Jobs)
		for _, job := range jobs.Jobs {
			require.Equal(t, rivertype.JobStateCompleted, job.State)
			require.Empty(t, job.Errors, "a held PSP is no error")
			require.Equal(t, 1, job.Attempt, "it ran once")
		}
		require.Zero(t, c.count(t, "subscriptions", "id = $2 AND price_id IS NOT NULL", id), "no price is read without the key")
		held := logged(t, h.logs, heldMessage)
		require.Len(t, held, 1, "the held PSP logs once, not per run: %s", h.logs.text())
		require.Equal(t, "nmi", held[0]["psp"])
		require.Contains(t, held[0]["detail"], "security_key", "it names the missing secret")
		require.Empty(t, logged(t, h.logs, "jobexecutor.JobExecutor: Job errored; retrying"), "River logs no error for a held PSP")
		for _, record := range h.logs.records(t) {
			msg, _ := record["msg"].(string)
			require.False(t, strings.HasPrefix(msg, "provider pull: ") && strings.Contains(msg, "not armed"), "a held PSP is no unarmed pull: %s", msg)
		}

		// The operator adds the key in Vault, announcing nothing: its release
		// runs the read without anyone queuing it.
		h.putPSP(t, true)
		c.a.clock.Advance(time.Minute)
		eventually(t, func() bool {
			return c.count(t, "subscriptions", "id = $2 AND price_id IS NOT NULL", id) == 1
		}, 30*time.Second, 50*time.Millisecond, "the key wakes the read, which takes the price from NMI's plan")
		read := onlySubscription(t, c.a.alpha, m.customer)
		require.NotNil(t, read.PriceID)
		require.Equal(t, c.price, *read.PriceID)
		require.Len(t, logged(t, h.logs, heldMessage), 1)
		require.Len(t, logged(t, h.logs, "PSP no longer held"), 1)
	})
}
