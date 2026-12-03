//go:build integration

package critical_test

import (
	"bytes"
	"fmt"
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

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/incidents"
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
	t.Run("OR-J06-S166/webhooks-failing-verification-raise-their-incident-which-holds-to-its-clear-level", func(t *testing.T) {
		a, _ := newNMIWorld(t)
		psp := onlyPSP(t, a.alpha)
		fleet := hostFleet(t, a.world)
		fleet.PeriodicJobs().Clear()
		require.NoError(t, a.engine.Start(t.Context()))
		require.NoError(t, fleet.Start(t.Context()))
		rejected := func(state billing.IncidentState) []billing.Incident {
			return incidentsOf(t, a.alpha, incidents.PSPWebhooks, "rejected:", state)
		}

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

		// Two hours on, three refused in the hour hold it at its clear level.
		a.clock.Advance(2 * time.Hour)
		forgeNMIWebhooks(t, a, "critical-gateway", 3, 1)
		awaitSignal(t, a.world, signals.WebhookRejected, 13)
		runRegistered(t, fleet, "openrails.signal_rules", 1)
		require.Len(t, rejected(""), 1, "three in the hour hold what ten raised")

		a.clock.Advance(2 * time.Hour)
		runRegistered(t, fleet, "openrails.signal_rules", 1)
		require.Empty(t, rejected(""), "none in the hour is under its clear level")
		closed := rejected(billing.IncidentResolved)
		require.Len(t, closed, 1)
		require.Nil(t, closed[0].ResolvedBy, "OpenRails resolved it")
	})

	t.Run("OR-J06-S167/a-psp-whose-webhooks-fall-silent-raises-an-incident-until-they-arrive", func(t *testing.T) {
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

		// Silent for longer than its baseline, it stays open.
		a.clock.Advance(8 * 24 * time.Hour)
		runRegistered(t, fleet, "openrails.signal_rules", 1)
		require.Len(t, silent(""), 1, "a silence outlasting its week stays raised")

		deliverNMIWebhooks(t, a, 1)
		awaitSignal(t, a.world, signals.WebhookAccepted, 29)
		runRegistered(t, fleet, "openrails.signal_rules", 1)
		require.Empty(t, silent(""), "a webhook arriving resolves it")
		closed := silent(billing.IncidentResolved)
		require.Len(t, closed, 1)
		require.Nil(t, closed[0].ResolvedBy, "OpenRails resolved it")
	})

	t.Run("OR-J06-S168/a-flood-of-forged-webhooks-costs-a-few-writes", func(t *testing.T) {
		a, _ := newNMIWorld(t)
		// Every row the flood writes to signal_counts, counted outside
		// OpenRails' schema.
		probe := pgx.Identifier{a.schema + "_writes"}.Sanitize()
		_, err := a.pool.Exec(t.Context(), "CREATE SCHEMA "+probe+"; CREATE TABLE "+probe+".writes (at timestamptz NOT NULL DEFAULT clock_timestamp());"+
			"CREATE FUNCTION "+probe+".write() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN INSERT INTO "+probe+".writes DEFAULT VALUES; RETURN NEW; END $$;"+
			"CREATE TRIGGER critical_writes AFTER INSERT OR UPDATE ON "+pgx.Identifier{a.schema, "signal_counts"}.Sanitize()+" FOR EACH ROW EXECUTE FUNCTION "+probe+".write()")
		require.NoError(t, err)
		t.Cleanup(func() {
			_, err := a.pool.Exec(t.Context(), "DROP SCHEMA "+probe+" CASCADE")
			require.NoError(t, err)
		})

		forgeNMIWebhooks(t, a, "critical-gateway", 400, 8)
		awaitSignal(t, a.world, signals.WebhookRejected, 400)
		var writes int64
		require.NoError(t, a.pool.QueryRow(t.Context(), "SELECT count(*) FROM "+probe+".writes").Scan(&writes))
		require.Positive(t, writes)
		require.LessOrEqual(t, writes, int64(10), "four hundred refusals cost a write per flush, not one each")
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
							require.NotContains(t, kv.Value.Emit(), id, "%s names a merchant, PSP or customer", m.Name)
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
}
