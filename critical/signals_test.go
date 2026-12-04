//go:build integration

package critical_test

import (
	"bytes"
	"context"
	"fmt"
	"math/rand/v2"
	"net/http"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel/attribute"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"

	"github.com/open-rails/openrails"
	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/ccbillmock"
	embedded "github.com/open-rails/openrails/internal/engine"
	"github.com/open-rails/openrails/internal/incidents"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/modules/webhooks"
	"github.com/open-rails/openrails/internal/signals"
)

// forgeNMIWebhooks posts n deliveries to account whose signature fails, as
// a forger sends them, from workers at once.
func forgeNMIWebhooks(t *testing.T, a *authorityWorld, account string, n, workers int) {
	t.Helper()
	var wg sync.WaitGroup
	statuses := make(chan int, n)
	for w := range workers {
		wg.Go(func() {
			for i := w; i < n; i += workers {
				body := fmt.Sprintf(`{"event_id":"evt_forged_%d","event_type":"transaction.sale.success","event_body":{"merchant":{"id":%q}}}`, i, account)
				req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, a.server.URL+"/v1/webhooks/nmi/"+account, bytes.NewReader([]byte(body)))
				if err != nil {
					statuses <- 0
					continue
				}
				req.Header.Set("Content-Type", "application/json")
				req.Header.Set("Webhook-Signature", "t=1,s=00")
				res, err := a.server.Client().Do(req)
				if err != nil {
					statuses <- 0
					continue
				}
				_ = res.Body.Close()
				statuses <- res.StatusCode
			}
		})
	}
	wg.Wait()
	close(statuses)
	for status := range statuses {
		require.True(t, status >= 400 && status < 500, "a forged webhook is refused: %d", status)
	}
}

// deliverNMIWebhooks posts n signed deliveries of an event OpenRails takes
// no action on: each is accepted.
func deliverNMIWebhooks(t *testing.T, a *authorityWorld, n int) {
	t.Helper()
	for range n {
		id := uuid.NewString()
		status, body := nmiSignedDelivery(t, a, map[string]any{"event_id": "evt_" + id, "event_type": "critical.probe",
			"event_body": map[string]any{"merchant": map[string]any{"id": "critical-gateway"}}}, id)
		require.Equal(t, http.StatusOK, status, body)
	}
}

// signalCount is what signal_counts holds of a signal, the deployment's when
// deployment.
func signalCount(t *testing.T, w *world, signal string, deployment bool) int64 {
	t.Helper()
	var n int64
	require.NoError(t, w.pool.QueryRow(t.Context(), "SELECT COALESCE(sum(count), 0)::bigint FROM "+pgx.Identifier{w.schema, "signal_counts"}.Sanitize()+
		" WHERE signal = $1 AND (merchant_id IS NULL) = $2", signal, deployment).Scan(&n))
	return n
}

// awaitSignal waits until the processes' counts of a merchant signal reach
// signal_counts.
func awaitSignal(t *testing.T, w *world, signal string, n int64) {
	t.Helper()
	eventually(t, func() bool { return signalCount(t, w, signal, false) == n }, 20*time.Second, 50*time.Millisecond,
		"%d %s counted within a flush", n, signal)
}

func TestSignalRules(t *testing.T) {
	t.Run("OR-J06-S166/webhooks-failing-verification-raise-one-incident-that-settles-a-day-below-its-clear-level", func(t *testing.T) {
		a, _ := newNMIWorld(t)
		psp := onlyPSP(t, a.alpha)
		fleet := hostFleet(t, a.world)
		fleet.PeriodicJobs().Clear()
		require.NoError(t, a.engine.Start(t.Context()))
		require.NoError(t, fleet.Start(t.Context()))
		rejected := func(state billing.IncidentState) []billing.Incident {
			return incidentsOf(t, a.alpha, incidents.PSPWebhooks, "rejected:", state)
		}

		// The world's clock is at midnight: what is counted now falls in the
		// hour that starts now, which the rules read.
		forgeNMIWebhooks(t, a, "critical-gateway", 9, 1)
		awaitSignal(t, a.world, signals.WebhookRejected, 9)
		runRegistered(t, fleet, "openrails.signal_rules", 1)
		require.Empty(t, rejected(""), "nine refused in an hour is under the raise level")

		forgeNMIWebhooks(t, a, "critical-gateway", 1, 1)
		awaitSignal(t, a.world, signals.WebhookRejected, 10)
		runRegistered(t, fleet, "openrails.signal_rules", 1)
		open := rejected("")
		require.Len(t, open, 1, "ten refused in an hour raises it")
		require.Equal(t, "rejected:"+psp.String(), open[0].Subject)
		require.NotNil(t, open[0].PSPID)
		require.Equal(t, psp, *open[0].PSPID)
		require.EqualValues(t, 10, open[0].Evidence["count"])
		require.Contains(t, *open[0].Action, "forged")

		// A forger who stops and starts again gets the one episode.
		a.clock.Advance(2 * time.Hour)
		runRegistered(t, fleet, "openrails.signal_rules", 1)
		require.Len(t, rejected(""), 1, "an hour without forgeries settles nothing")
		forgeNMIWebhooks(t, a, "critical-gateway", 10, 2)
		awaitSignal(t, a.world, signals.WebhookRejected, 20)
		runRegistered(t, fleet, "openrails.signal_rules", 1)
		open = rejected("")
		require.Len(t, open, 1)
		require.EqualValues(t, 1, open[0].Episode, "starting again is the same episode")

		// Three in an hour within the day hold it; a day under three settles it.
		a.clock.Advance(24 * time.Hour)
		forgeNMIWebhooks(t, a, "critical-gateway", 3, 1)
		awaitSignal(t, a.world, signals.WebhookRejected, 23)
		a.clock.Advance(24 * time.Hour)
		runRegistered(t, fleet, "openrails.signal_rules", 1)
		require.Len(t, rejected(""), 1, "an hour at its clear level within the day holds it")
		a.clock.Advance(2 * time.Hour)
		runRegistered(t, fleet, "openrails.signal_rules", 1)
		require.Empty(t, rejected(""), "a day with every hour under its clear level resolves it")
		closed := rejected(billing.IncidentResolved)
		require.Len(t, closed, 1)
		require.Nil(t, closed[0].ResolvedBy, "OpenRails resolved it")
	})

	t.Run("OR-J06-S167/a-psp-whose-webhooks-fall-silent-raises-an-incident-until-they-arrive-or-it-is-no-longer-used", func(t *testing.T) {
		a, _ := newNMIWorld(t)
		psp := onlyPSP(t, a.alpha)
		fleet := hostFleet(t, a.world)
		fleet.PeriodicJobs().Clear()
		require.NoError(t, a.engine.Start(t.Context()))
		require.NoError(t, fleet.Start(t.Context()))
		silent := func(state billing.IncidentState) []billing.Incident {
			return incidentsOf(t, a.alpha, incidents.PSPWebhooks, "silent:", state)
		}

		// A week of four webhooks a day.
		for day := range 7 {
			if day > 0 {
				a.clock.Advance(24 * time.Hour)
			}
			deliverNMIWebhooks(t, a, 4)
		}
		awaitSignal(t, a.world, signals.WebhookAccepted, 28)
		runRegistered(t, fleet, "openrails.signal_rules", 1)
		require.Empty(t, silent(""), "a PSP whose webhooks arrive is not silent")

		// A day without one, where the week before expects four.
		a.clock.Advance(25 * time.Hour)
		runRegistered(t, fleet, "openrails.signal_rules", 1)
		open := silent("")
		require.Len(t, open, 1, "a busy PSP silent for a day raises it")
		require.Equal(t, "silent:"+psp.String(), open[0].Subject)
		require.Equal(t, "high", open[0].Severity)
		require.True(t, open[0].NeedsPerson)

		deliverNMIWebhooks(t, a, 1)
		awaitSignal(t, a.world, signals.WebhookAccepted, 29)
		runRegistered(t, fleet, "openrails.signal_rules", 1)
		require.Empty(t, silent(""), "a webhook arriving resolves it")

		// Silent again, then for longer than its baseline: a PSP no longer
		// used is not watched for ever.
		a.clock.Advance(25 * time.Hour)
		runRegistered(t, fleet, "openrails.signal_rules", 1)
		open = silent("")
		require.Len(t, open, 1, "silent again, it opens a second episode")
		require.EqualValues(t, 2, open[0].Episode)
		a.clock.Advance(8 * 24 * time.Hour)
		runRegistered(t, fleet, "openrails.signal_rules", 1)
		require.Empty(t, silent(""), "a silence outlasting its baseline resolves")
		a.clock.Advance(time.Hour)
		runRegistered(t, fleet, "openrails.signal_rules", 1)
		require.Empty(t, silent(""), "and is not raised again")
		closed := silent(billing.IncidentResolved)
		require.Len(t, closed, 1)
		require.Nil(t, closed[0].ResolvedBy, "OpenRails resolved it")
	})

	t.Run("OR-J06-S168/a-flood-of-forged-webhooks-costs-a-few-writes", func(t *testing.T) {
		a, _ := newNMIWorld(t)
		psp := onlyPSP(t, a.alpha)
		syncState := pgx.Identifier{a.schema, "psp_sync_state"}.Sanitize()
		_, err := a.pool.Exec(t.Context(), "DELETE FROM "+syncState+" WHERE psp_id = $1", psp.UUID())
		require.NoError(t, err)
		// Every row the flood writes to signal_counts, counted outside
		// OpenRails' schema.
		probe := pgx.Identifier{a.schema + "_writes"}.Sanitize()
		_, err = a.pool.Exec(t.Context(), "CREATE SCHEMA "+probe+"; CREATE TABLE "+probe+".writes (at timestamptz NOT NULL DEFAULT clock_timestamp());"+
			"CREATE FUNCTION "+probe+".write() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN INSERT INTO "+probe+".writes DEFAULT VALUES; RETURN NEW; END $$;"+
			"CREATE TRIGGER critical_writes AFTER INSERT OR UPDATE ON "+pgx.Identifier{a.schema, "signal_counts"}.Sanitize()+" FOR EACH ROW EXECUTE FUNCTION "+probe+".write()")
		require.NoError(t, err)
		t.Cleanup(func() {
			// t.Context() is canceled before cleanups run.
			_, err := a.pool.Exec(context.Background(), "DROP SCHEMA "+probe+" CASCADE")
			require.NoError(t, err)
		})

		forgeNMIWebhooks(t, a, "critical-gateway", 400, 8)
		awaitSignal(t, a.world, signals.WebhookRejected, 400)
		var writes int64
		require.NoError(t, a.pool.QueryRow(t.Context(), "SELECT count(*) FROM "+probe+".writes").Scan(&writes))
		require.Positive(t, writes)
		require.LessOrEqual(t, writes, int64(10), "four hundred refusals cost a write per flush, not one each")

		// A source whose deliveries only ever fail is still measured silent.
		var rows int64
		require.NoError(t, a.pool.QueryRow(t.Context(), "SELECT count(*) FROM "+syncState+" WHERE psp_id = $1 AND last_webhook_at IS NULL", psp.UUID()).Scan(&rows))
		require.EqualValues(t, 1, rows, "the refused source has its sync state row")
	})

	t.Run("OR-J06-S169/the-operator-export-carries-signals-and-incidents-and-no-merchant", func(t *testing.T) {
		reader := sdkmetric.NewManualReader()
		a, _ := newNMIWorld(t, func(w *world) { w.deps.Meter = sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader)) })
		psp := onlyPSP(t, a.alpha)
		fleet := hostFleet(t, a.world)
		fleet.PeriodicJobs().Clear()
		require.NoError(t, a.engine.Start(t.Context()))
		require.NoError(t, fleet.Start(t.Context()))

		forgeNMIWebhooks(t, a, "critical-gateway", 10, 2)
		forgeNMIWebhooks(t, a, "critical-unknown-gateway", 1, 1)
		awaitSignal(t, a.world, signals.WebhookRejected, 10)
		eventually(t, func() bool { return signalCount(t, a.world, signals.WebhookUnresolved, true) == 1 }, 20*time.Second, 50*time.Millisecond,
			"a delivery to no known account is the deployment's")
		runRegistered(t, fleet, "openrails.signal_rules", 1)
		require.Len(t, incidentsOf(t, a.alpha, incidents.PSPWebhooks, "rejected:", ""), 1)

		var rm metricdata.ResourceMetrics
		require.NoError(t, reader.Collect(t.Context(), &rm))
		counted, open := map[string]int64{}, map[string]int64{}
		private := []string{a.alpha.MerchantID().String(), a.beta.MerchantID().String(), psp.String(), psp.UUID().String(), a.alice.ID, a.bob.ID}
		allowed := map[attribute.Key]bool{"signal": true, "type": true, "severity": true}
		for _, scope := range rm.ScopeMetrics {
			for _, m := range scope.Metrics {
				var points []metricdata.DataPoint[int64]
				switch data := m.Data.(type) {
				case metricdata.Sum[int64]:
					points = data.DataPoints
				case metricdata.Gauge[int64]:
					points = data.DataPoints
				default:
					t.Fatalf("%s is a %T", m.Name, m.Data)
				}
				for _, p := range points {
					for _, kv := range p.Attributes.ToSlice() {
						require.True(t, allowed[kv.Key], "%s labels %s", m.Name, kv.Key)
						for _, id := range private {
							require.NotContains(t, kv.Value.String(), id, "%s names a merchant, PSP or customer", m.Name)
						}
					}
					switch m.Name {
					case "openrails.signals":
						signal, _ := p.Attributes.Value("signal")
						counted[signal.AsString()] += p.Value
					case "openrails.incidents.open":
						typ, _ := p.Attributes.Value("type")
						severity, _ := p.Attributes.Value("severity")
						open[typ.AsString()+"/"+severity.AsString()] += p.Value
					}
				}
			}
		}
		require.EqualValues(t, 10, counted[signals.WebhookRejected])
		require.EqualValues(t, 1, counted[signals.WebhookUnresolved])
		require.EqualValues(t, 1, open[incidents.PSPWebhooks+"/high"])
	})

	t.Run("OR-J06-S171/only-a-psp-whose-webhooks-arrived-counts-what-its-reads-find-as-drift", func(t *testing.T) {
		// Each read records its changes and then its pull, as the provider
		// refresh does.
		read := func(t *testing.T, w *world, psp billing.PSPID, changes int) {
			t.Helper()
			rt := embedded.Graph(w.engine).Runtime
			ctx := merchant.WithID(t.Context(), w.alpha.MerchantID())
			require.NoError(t, webhooks.Drift(ctx, rt.DB, rt.Signals, psp.UUID(), changes))
			require.NoError(t, webhooks.StampPull(ctx, rt.DB, psp.UUID(), w.clock.Now()))
			require.NoError(t, rt.Signals.Flush(t.Context()))
			w.clock.Advance(time.Minute)
		}
		drift := func(t *testing.T, w *world) []billing.Incident {
			return incidentsOf(t, w.alpha, incidents.PSPWebhooks, "drift:", "")
		}
		t.Run("a-pull-only-psp-then-one-whose-webhooks-stopped", func(t *testing.T) {
			a, _ := newNMIWorld(t)
			psp := onlyPSP(t, a.alpha)
			fleet := hostFleet(t, a.world)
			fleet.PeriodicJobs().Clear()
			require.NoError(t, a.engine.Start(t.Context()))
			require.NoError(t, fleet.Start(t.Context()))

			for _, changes := range []int{0, 5, 5} {
				read(t, a.world, psp, changes)
			}
			require.Zero(t, signalCount(t, a.world, signals.WebhookDrift, false), "a PSP that never sent a webhook is read, not drifting")
			runRegistered(t, fleet, "openrails.signal_rules", 1)
			require.Empty(t, drift(t, a.world))

			// Once its webhooks have arrived, a read finding what none told
			// since the read before is drift.
			deliverNMIWebhooks(t, a, 1)
			a.clock.Advance(time.Minute)
			read(t, a.world, psp, 0)
			read(t, a.world, psp, 3)
			require.EqualValues(t, 3, signalCount(t, a.world, signals.WebhookDrift, false))
			runRegistered(t, fleet, "openrails.signal_rules", 1)
			require.Len(t, drift(t, a.world), 1, "a PSP whose webhooks stopped while reads find changes raises drift")
		})
		t.Run("a-solana-psp", func(t *testing.T) {
			s := newSolanaWorld(t, false, solanaFixtureOptions{manualFleet: true})
			psp := onlyPSP(t, s.alpha)
			fleet := hostFleet(t, s.world)
			fleet.PeriodicJobs().Clear()
			require.NoError(t, s.engine.Start(t.Context()))
			require.NoError(t, fleet.Start(t.Context()))

			for _, changes := range []int{0, 5, 5, 5} {
				read(t, s.world, psp, changes)
			}
			require.Zero(t, signalCount(t, s.world, signals.WebhookDrift, false), "Solana has no webhooks: its reads are no drift")
			runRegistered(t, fleet, "openrails.signal_rules", 1)
			require.Empty(t, drift(t, s.world))
		})
	})

	t.Run("OR-J06-S172/an-archived-psps-signals-are-not-evaluated", func(t *testing.T) {
		dataLink := ccbillmock.New()
		t.Cleanup(dataLink.Close)
		a, _ := newPSPWorld(t, func(w *world) {
			w.deps.ProviderEndpoints = openrails.ProviderEndpoints{CCBillDataLinkURL: dataLink.URL()}
		})
		dataLink.SetClock(a.clock.Now)
		psp, err := invoke[*billing.PSP](t.Context(), a.alphaRemote, "CreatePSP", billing.CreatePSPParams{Key: "ccbill", Rail: billing.RailCCBill, Environment: billing.EnvironmentSandbox,
			PSPAccount:  billing.PSPAccount{ClientAccnum: fmt.Sprintf("%06d", 100000+rand.IntN(900000)), ClientSubacc: "0001"},
			Credentials: map[string]string{"salt": "critical-ccbill-salt", "datalink_username": "critical-datalink", "datalink_password": "critical-datalink-password"}})
		require.NoError(t, err)
		fleet := hostFleet(t, a.world)
		fleet.PeriodicJobs().Clear()
		require.NoError(t, a.engine.Start(t.Context()))
		require.NoError(t, fleet.Start(t.Context()))
		silent := func(state billing.IncidentState) []billing.Incident {
			return incidentsOf(t, a.alpha, incidents.PSPWebhooks, "silent:", state)
		}

		// A week of its webhooks, as verifying them counts them, then a
		// silent day.
		counter := embedded.Graph(a.engine).Runtime.Signals
		ctx := merchant.WithID(t.Context(), a.alpha.MerchantID())
		for day := range 7 {
			if day > 0 {
				a.clock.Advance(24 * time.Hour)
			}
			counter.Count(ctx, signals.WebhookAccepted, signals.PSP(psp.ID.UUID()), 4)
		}
		require.NoError(t, counter.Flush(t.Context()))
		a.clock.Advance(25 * time.Hour)
		runRegistered(t, fleet, "openrails.signal_rules", 1)
		require.Len(t, silent(""), 1, "a busy PSP silent for a day raises it")

		_, err = invoke[*billing.PSP](t.Context(), a.alphaRemote, "UpdatePSP", psp.ID, billing.UpdatePSPParams{Archived: true, AllowLast: true})
		require.NoError(t, err)
		runRegistered(t, fleet, "openrails.signal_rules", 1)
		require.Empty(t, silent(""), "an archived PSP's silence resolves")
		a.clock.Advance(time.Hour)
		runRegistered(t, fleet, "openrails.signal_rules", 1)
		require.Empty(t, silent(""), "and is not raised again")
		require.Len(t, silent(billing.IncidentResolved), 1)
	})
}
