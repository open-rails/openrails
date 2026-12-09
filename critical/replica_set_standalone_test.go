//go:build integration

package critical_test

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/goccy/go-yaml"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/open-rails/authkit"
	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/embedded"
	"github.com/open-rails/openrails/internal/controls"
	"github.com/open-rails/openrails/internal/nmimock"
	"github.com/riverqueue/river/rivertype"
	"github.com/stretchr/testify/require"
)

// standaloneDocs are the world's merchant documents as YAML, by slug: what
// its embedded hosts parse and the standalone server's manifest declares.
type standaloneDocs map[string][]byte

// declaredFromYAML declares the world's merchants as a host reading YAML
// does (embedded.ParseMerchantDocument), keeping each document in docs, and
// gives the world the critical Redis, which the standalone server shares.
func declaredFromYAML(t *testing.T, docs standaloneDocs) func(*world) {
	return func(w *world) {
		w.deps.Redis = criticalRedis(t)
		for _, slug := range []string{"alpha", "beta"} {
			declared := cfgMerchant(w.cfg, slug)
			declared.Slug = slug
			declared.Environment = billing.MerchantEnvironmentTest
			raw, err := yaml.Marshal(declared.MerchantDocument)
			require.NoError(t, err)
			doc, ignored, err := embedded.ParseMerchantDocument(raw)
			require.NoError(t, err)
			require.Empty(t, ignored)
			declared.MerchantDocument = doc
			setCfgMerchant(&w.cfg, slug, declared)
			docs[slug] = raw
		}
	}
}

// hostAuthAside keeps the world's own AuthKit off <schema>_auth, which a
// standalone server's AuthKit on the same billing schema takes.
func hostAuthAside(t *testing.T) func(*authkit.Config) {
	return func(c *authkit.Config) {
		schema := strings.TrimSuffix(c.Database.Schema, "_auth") + "_ak"
		c.Database.Schema, c.Database.RiverSchema = schema, schema
		t.Cleanup(func() {
			ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
			defer cancel()
			pool, err := pgxpool.New(ctx, os.Getenv("OPENRAILS_CRITICAL_DSN"))
			require.NoError(t, err)
			defer pool.Close()
			_, err = pool.Exec(ctx, "DROP SCHEMA IF EXISTS "+pgx.Identifier{schema}.Sanitize()+" CASCADE")
			require.NoError(t, err)
		})
	}
}

// standaloneManifest is a boot manifest declaring docs, each entry its
// document without the slug, after change edits it.
func standaloneManifest(t *testing.T, docs standaloneDocs, change func(slug string, entry map[string]any)) []byte {
	t.Helper()
	merchants := map[string]any{}
	for slug, raw := range docs {
		var entry map[string]any
		require.NoError(t, yaml.Unmarshal(raw, &entry))
		delete(entry, "slug")
		if change != nil {
			change(slug, entry)
		}
		merchants[slug] = entry
	}
	out, err := yaml.Marshal(map[string]any{"version": 1, "merchants": merchants})
	require.NoError(t, err)
	return out
}

// standaloneBinary is the CI standalone server: `openrails run-server` with
// its NMI fake named by -nmi-gateway.
func standaloneBinary(t *testing.T) string {
	t.Helper()
	if binary := os.Getenv("OPENRAILS_CRITICAL_STANDALONE_BINARY"); binary != "" {
		info, err := os.Stat(binary)
		require.NoError(t, err, "prebuilt standalone server must exist")
		require.NotZero(t, info.Mode()&0111, "prebuilt standalone server must be executable")
		return binary
	}
	binary := filepath.Join(t.TempDir(), "standalone")
	build := exec.CommandContext(t.Context(), "go", "build", "-p", "2", "-o", binary, "./ci/standalone")
	build.Dir = "../server"
	build.Env = append(os.Environ(), "GOWORK=off", "GOMAXPROCS=2")
	out, err := build.CombinedOutput()
	require.NoError(t, err, string(out))
	return binary
}

// runStandaloneBeside runs the standalone server with its boot manifest on
// w's database, billing schema, Redis and ClickHouse, sending to NMI at
// gateway, and returns its URL once it runs its background work.
func runStandaloneBeside(t *testing.T, w *world, manifest []byte, gateway string) string {
	t.Helper()
	dir := t.TempDir()
	path := filepath.Join(dir, "merchants.yaml")
	require.NoError(t, os.WriteFile(path, manifest, 0o600))
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	port := listener.Addr().(*net.TCPAddr).Port
	require.NoError(t, listener.Close())
	base := fmt.Sprintf("http://127.0.0.1:%d", port)
	settings, err := json.Marshal(map[string]any{
		"database":   map[string]string{"url": os.Getenv("OPENRAILS_CRITICAL_DSN"), "schema": w.schema},
		"redis":      map[string]string{"url": os.Getenv("OPENRAILS_CRITICAL_REDIS_URL")},
		"clickhouse": map[string]string{"url": "clickhouse://" + os.Getenv("OPENRAILS_CRITICAL_CLICKHOUSE_ADDR") + "/" + w.schema},
		"public_url": base, "port": port,
		"auth": map[string]any{"keys": map[string]any{"path": staffKeys(t)}},
	})
	require.NoError(t, err)
	config := filepath.Join(dir, "config.yaml")
	require.NoError(t, os.WriteFile(config, settings, 0o600))
	cmd := exec.CommandContext(t.Context(), standaloneBinary(t), "-config", config, "-merchant-manifest", path, "-nmi-gateway", gateway, "-max-lifetime", "10m")
	for _, item := range os.Environ() {
		if !strings.HasPrefix(item, "DB_") && !strings.HasPrefix(item, "DATABASE_") && !strings.HasPrefix(item, "REDIS_") && !strings.HasPrefix(item, "CLICKHOUSE_") {
			cmd.Env = append(cmd.Env, item)
		}
	}
	cmd.Env = append(cmd.Env, "GOMAXPROCS=2")
	log := &lockedBuffer{}
	cmd.Stdout, cmd.Stderr = log, log
	require.NoError(t, cmd.Start())
	t.Cleanup(func() {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
		if t.Failed() {
			out := log.String()
			t.Logf("standalone server log (last 64 KiB): %s", out[max(0, len(out)-64<<10):])
		}
	})
	eventually(t, func() bool { return strings.Contains(log.String(), "OpenRails background work running") }, 90*time.Second, 200*time.Millisecond,
		"the standalone server starts its background work")
	return base
}

// nmiGateway is the world's NMI fake, as its engines reach it.
func nmiGateway(w *world) string { return w.deps.NMITransport.(loopbackWire).target.String() }

// vaultSales are the sales charged to a saved card: renewals, not checkout.
func vaultSales(p *nmiJournal) int {
	return len(p.core.CallsTo(http.MethodPost, "transact.php", func(v url.Values) bool {
		return v.Get("type") == "sale" && v.Get("customer_vault_id") != ""
	}))
}

// declaredBy waits until n replicas report alpha's and beta's configuration
// and returns how many fingerprints each merchant has among them.
func declaredBy(t *testing.T, w *world, n int) (alpha, beta int) {
	t.Helper()
	replicas := pgx.Identifier{w.schema, "replicas"}.Sanitize()
	eventually(t, func() bool {
		var reporting int
		require.NoError(t, w.pool.QueryRow(t.Context(), "SELECT count(*) FROM "+replicas+" WHERE merchant_configs ? 'alpha:test' AND merchant_configs ? 'beta:test'").Scan(&reporting))
		return reporting == n
	}, 30*time.Second, 100*time.Millisecond, "every replica reports the merchants it declares")
	require.NoError(t, w.pool.QueryRow(t.Context(), "SELECT count(DISTINCT merchant_configs->>'alpha:test'), count(DISTINCT merchant_configs->>'beta:test') FROM "+replicas).Scan(&alpha, &beta))
	return alpha, beta
}

// awayFromTheHour waits out a UTC hour's last four minutes, which a world,
// its hosts and a standalone server take to start: the pass a leader queues
// at the top of the hour would race the scenario's own.
func awayFromTheHour() {
	if left := time.Until(nextHour(time.Now())); left < 4*time.Minute {
		time.Sleep(left + 5*time.Second)
	}
}

// besideStandalone is a world of two embedded hosts sharing Redis and alpha's
// weekly NMI membership, bought a week and ten minutes ago, its renewal due
// by the wall clock the standalone server keeps. Its hosts have run the
// hour's billing pass, at the purchase, which found nothing due.
func besideStandalone(t *testing.T) (*authorityWorld, *nmiJournal, *billing.Subscription, *replicaSet, standaloneDocs) {
	t.Helper()
	awayFromTheHour()
	docs := standaloneDocs{}
	a, p := newNMIWorldWithAuth(t, hostAuthAside(t), behindWall(7*24*time.Hour+10*time.Minute, "the standalone server bills on the wall clock"), declaredFromYAML(t, docs))
	sub := nmiEngineMembershipOn(t, a, p, 7*24)
	set := newReplicaSet(t, a.world, 2, nil)
	set.mount(t, embedded.Routes{Auth: a.auth.Authenticator()})
	set.start(t, false)
	eventually(t, func() bool {
		for _, job := range set.jobs(t, "openrails.billing_pass") {
			if job.State == rivertype.JobStateCompleted {
				return true
			}
		}
		return false
	}, time.Minute, 100*time.Millisecond, "the hosts' leader runs the hour's billing pass")
	return a, p, sub, set, docs
}

// nmiNoticeAt posts an NMI notice for the authority world's gateway to the
// process at base.
func nmiNoticeAt(t *testing.T, base string, event map[string]any) {
	t.Helper()
	body, err := json.Marshal(event)
	require.NoError(t, err)
	nonce := uuid.NewString()
	h := hmac.New(sha256.New, []byte("critical-nmi-webhook"))
	_, _ = h.Write([]byte(nonce + "."))
	_, _ = h.Write(body)
	r, err := http.NewRequestWithContext(t.Context(), http.MethodPost, base+"/v1/webhooks/nmi/critical-gateway", bytes.NewReader(body))
	require.NoError(t, err)
	r.Header.Set("Content-Type", "application/json")
	r.Header.Set("Webhook-Signature", "t="+nonce+",s="+hex.EncodeToString(h.Sum(nil)))
	res, err := http.DefaultClient.Do(r)
	require.NoError(t, err)
	defer res.Body.Close()
	out, _ := io.ReadAll(res.Body)
	require.Equal(t, http.StatusOK, res.StatusCode, string(out))
}

func TestReplicaSetWithStandalone(t *testing.T) {
	t.Run("OR-J04-S121/a-standalone-server-beside-two-embedded-hosts-runs-one-pass-charges-a-due-renewal-once-and-applies-a-webhook-once", func(t *testing.T) {
		a, p, sub, set, docs := besideStandalone(t)
		standalone := runStandaloneBeside(t, a.world, standaloneManifest(t, docs, nil), nmiGateway(a.world))

		// One periodic pass: the standalone server joins the hosts' queue and
		// queues no second one.
		holds(t, func() bool { return len(set.jobs(t, "openrails.billing_pass")) <= 1 }, 5*time.Second, 100*time.Millisecond)
		var leaders int
		require.NoError(t, a.pool.QueryRow(t.Context(), "SELECT count(*) FROM "+pgx.Identifier{a.schema + "_river", "river_leader"}.Sanitize()).Scan(&leaders))
		require.Equal(t, 1, leaders)

		// Its boot manifest reports the hosts' fingerprint: no hold.
		alpha, beta := declaredBy(t, a.world, 3)
		require.Equal(t, 1, alpha, "one document, one fingerprint, from a manifest or a host's code")
		require.Equal(t, 1, beta)
		var reported string
		require.NoError(t, a.pool.QueryRow(t.Context(), "SELECT DISTINCT merchant_configs->>'alpha:test' FROM "+pgx.Identifier{a.schema, "replicas"}.Sanitize()).Scan(&reported))
		require.Equal(t, cfgMerchant(a.cfg, "alpha").SourceDigest, reported)
		backdateReplicas(t, a.world, 10*time.Minute)
		require.False(t, controls.View{DB: worldDB(t, a.world)}.Posture(t.Context(), a.alpha.MerchantID().UUID()).ReadOnly(), "no hold")
		for _, r := range set.replicas {
			require.NoError(t, replicaProbe(t, r.engine)(t.Context()))
		}

		// The renewal is due by every process's clock and is charged once,
		// whichever runs it.
		due := *sub.CurrentPeriodEndsAt
		require.Zero(t, vaultSales(p))
		a.clock.advanceTo(time.Now())
		require.True(t, a.clock.Now().After(due))
		passOnEveryReplica(t, set)
		eventually(t, func() bool {
			renewed, err := a.alpha.Subscriptions().Get(t.Context(), sub.ID)
			require.NoError(t, err)
			payments, err := invoke[*billing.ListPage[billing.Payment]](t.Context(), a.alpha, "ListPayments", billing.PaymentListParams{CustomerID: sub.CustomerID})
			require.NoError(t, err)
			return renewed.CurrentPeriodEndsAt.After(due) && len(payments.Items) == 2
		}, 60*time.Second, 100*time.Millisecond, "the renewal settles")
		holds(t, func() bool { return vaultSales(p) <= 1 }, 3*time.Second, 100*time.Millisecond)
		require.Equal(t, 1, vaultSales(p), "charged once")

		// A notice NMI sends to every process is applied once: a schedule on
		// a price no product maps lands as one orphan.
		p.core.AddPlan(nmimock.Plan{ID: "gold", Name: "Gold", Amount: "20.00", Days: 30})
		vault := p.core.AddVault(nmimock.Card{Brand: "visa", Last4: "4242"})
		bob := billing.CustomerID(uuid.MustParse(a.bob.ID))
		_, err := a.alpha.Merchant().Import(t.Context(), billing.DeclaredBilling{AsOf: a.clock.Now(), DefaultPSP: billing.PSPRef{Key: "nmi"},
			Customers:      []billing.DeclaredCustomer{{Customer: bob}},
			PaymentMethods: []billing.DeclaredPaymentMethod{{SourceID: "card-" + vault, Customer: bob, Rail: "nmi", PSP: billing.PSPRef{Key: "nmi"}, RailCustomerRef: vault, RailMethodRef: p.core.Vault(vault).BillingID}}})
		require.NoError(t, err)
		start := a.clock.Now().Add(-2 * 24 * time.Hour).Truncate(24 * time.Hour)
		schedule := p.core.AddSchedule(nmimock.Schedule{Vault: vault, Plan: "gold", Amount: "20.00", Days: 30, Created: start, NextBilling: start.AddDate(0, 0, 30), Order: "legacy-" + vault})
		p.core.AddScheduleSale(schedule, start)
		processes := []string{set.replicas[0].url, set.replicas[1].url, standalone}
		var sent sync.WaitGroup
		gate := make(chan struct{})
		for _, base := range processes {
			sent.Go(func() {
				<-gate
				nmiNoticeAt(t, base, map[string]any{"event_id": "evt_every_process", "event_type": "recurring.subscription.add",
					"event_body": map[string]any{"subscription_id": schedule, "merchant": map[string]string{"id": "critical-gateway"}}})
			})
		}
		close(gate)
		sent.Wait()
		set.settle(t, kindConverge, kindPlace)
		var ops, rows int
		require.NoError(t, a.pool.QueryRow(t.Context(), "SELECT count(DISTINCT op), count(*) FROM "+pgx.Identifier{a.schema, "webhook_events"}.Sanitize()+
			" WHERE event_id LIKE '%evt_every_process%'").Scan(&ops, &rows))
		require.NotZero(t, rows, "the event was taken")
		require.Equal(t, ops, rows, "once per step, however many processes it reached")
		require.Len(t, openOrphans(t, a.world), 1, "applied once")
	})

	t.Run("OR-J04-S122/a-standalone-server-declaring-a-merchant-differently-from-the-embedded-hosts-holds-its-writes", func(t *testing.T) {
		a, p, sub, set, docs := besideStandalone(t)
		runStandaloneBeside(t, a.world, standaloneManifest(t, docs, func(slug string, entry map[string]any) {
			if slug == "alpha" {
				entry["display_name"] = "Alpha, as the standalone server declares it"
			}
		}), nmiGateway(a.world))
		alpha, beta := declaredBy(t, a.world, 3)
		require.Equal(t, 2, alpha, "the standalone server's alpha is another document")
		require.Equal(t, 1, beta)
		backdateReplicas(t, a.world, 10*time.Minute)
		posture := func(m billing.MerchantID) controls.Posture {
			return controls.View{DB: worldDB(t, a.world)}.Posture(t.Context(), m.UUID())
		}
		held := posture(a.alpha.MerchantID())
		require.True(t, held.ReadOnly())
		require.Contains(t, held.Reason, "merchant configuration")
		require.False(t, posture(a.beta.MerchantID()).ReadOnly(), "a merchant every process declares alike writes on")
		checkReplicaSet(t, set)
		severity, open := replicaIncident(t, a.world, a.alpha.MerchantID())
		require.True(t, open)
		require.Equal(t, "critical", severity)
		for _, r := range set.replicas {
			err := replicaProbe(t, r.engine)(t.Context())
			require.Error(t, err)
			require.Contains(t, err.Error(), "merchant configuration")
		}

		// The renewal due by every clock is not charged.
		a.clock.advanceTo(time.Now())
		require.True(t, a.clock.Now().After(*sub.CurrentPeriodEndsAt))
		passOnEveryReplica(t, set)
		holds(t, func() bool { return vaultSales(p) == 0 }, 5*time.Second, 100*time.Millisecond, "no renewal is charged")
		payments, err := invoke[*billing.ListPage[billing.Payment]](t.Context(), a.alpha, "ListPayments", billing.PaymentListParams{CustomerID: sub.CustomerID})
		require.NoError(t, err)
		require.Len(t, payments.Items, 1)
	})
}
