package server

import (
	"bytes"
	"context"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/eventnotice"
)

// The engine's instruments read as Prometheus series: a counter as _total,
// a gauge as itself, each attribute a label.
func TestInstrumentsRenderAsPrometheus(t *testing.T) {
	reader := sdkmetric.NewManualReader()
	meter := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader)).Meter("test")
	counted, err := meter.Int64Counter("openrails.signals", metric.WithDescription("Occurrences of each counted signal, by signal."))
	if err != nil {
		t.Fatal(err)
	}
	counted.Add(context.Background(), 3, metric.WithAttributes(attribute.String("signal", "webhook.rejected")))
	if _, err := meter.Int64ObservableGauge("openrails.incidents.open", metric.WithInt64Callback(func(_ context.Context, o metric.Int64Observer) error {
		o.Observe(2, metric.WithAttributes(attribute.String("type", "psp.webhooks"), attribute.String("severity", "high")))
		return nil
	})); err != nil {
		t.Fatal(err)
	}
	var rm metricdata.ResourceMetrics
	if err := reader.Collect(context.Background(), &rm); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	writeInstruments(&out, rm)
	for _, line := range []string{
		"# TYPE openrails_signals_total counter",
		`openrails_signals_total{signal="webhook.rejected"} 3`,
		"# TYPE openrails_incidents_open gauge",
		`openrails_incidents_open{severity="high",type="psp.webhooks"} 2`,
	} {
		if !strings.Contains(out.String(), line+"\n") {
			t.Errorf("missing %q in\n%s", line, out.String())
		}
	}
}

func TestWorkerHealthRendersTerminalWakeFailure(t *testing.T) {
	mid := billing.MerchantID(uuid.MustParse("00000000-0000-0000-0000-000000000001"))
	workers := []billing.WorkerHealth{{
		Kind: eventnotice.Kind,
		TerminalFailures: []billing.WorkerTerminalFailure{{
			MerchantID: mid,
			Cause:      "invalid_destination",
			FailedAt:   time.Unix(42, 0),
		}},
	}}
	out := httptest.NewRecorder()
	writeMetrics(out, nil, nil, workers)
	want := "openrails_job_terminal_failure_timestamp_seconds{kind=\"openrails.event_notice\",merchant_id=\"00000000-0000-0000-0000-000000000001\",cause=\"invalid_destination\"} 42\n"
	if !strings.Contains(out.Body.String(), want) {
		t.Errorf("missing %q in\n%s", want, out.Body.String())
	}
}

func TestWorkerHealthCacheCoalescesAndCaches(t *testing.T) {
	var cache workerHealthCache
	var calls atomic.Int32
	gate := make(chan struct{})
	fetch := func(context.Context) ([]billing.WorkerHealth, error) {
		calls.Add(1)
		<-gate
		return []billing.WorkerHealth{{Kind: "openrails.billing_pass"}}, nil
	}

	var wg sync.WaitGroup
	results := make([][]billing.WorkerHealth, 4)
	errs := make([]error, 4)
	for i := range results {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			results[idx], errs[idx] = cache.get(context.Background(), fetch)
		}(i)
	}
	close(gate)
	wg.Wait()

	if calls.Load() != 1 {
		t.Fatalf("expected concurrent scrapes to coalesce into 1 fetch, got %d", calls.Load())
	}
	for i := range results {
		if errs[i] != nil {
			t.Fatalf("caller %d error: %v", i, errs[i])
		}
		if len(results[i]) != 1 || results[i][0].Kind != "openrails.billing_pass" {
			t.Fatalf("caller %d unexpected result: %+v", i, results[i])
		}
	}

	got, err := cache.get(context.Background(), func(context.Context) ([]billing.WorkerHealth, error) {
		calls.Add(1)
		return nil, nil
	})
	if err != nil {
		t.Fatalf("cached get: %v", err)
	}
	if calls.Load() != 1 {
		t.Fatalf("expected cached hit within TTL without refetch, got %d calls", calls.Load())
	}
	if len(got) != 1 || got[0].Kind != "openrails.billing_pass" {
		t.Fatalf("unexpected cached result: %+v", got)
	}
}
