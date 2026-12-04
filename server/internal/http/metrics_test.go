package server

import (
	"bytes"
	"context"
	"strings"
	"testing"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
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
