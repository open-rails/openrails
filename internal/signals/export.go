package signals

import (
	"context"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"

	"github.com/open-rails/openrails/internal/db"
)

// Export registers OpenRails' instruments on meter, none naming a merchant,
// PSP or customer: openrails.signals, the occurrences of each counted signal
// by signal (the counter NewCounter reports to),
// openrails.incidents.delivery_failures, critical notice failures by type,
// audience and outcome, and openrails.incidents.open,
// the open incidents of every merchant and the deployment by type and
// severity, read from d at each collection until the returned registration
// is unregistered (the engine's Close): the meter may outlive the engine.
func Export(meter metric.Meter, d *db.DB) (metric.Int64Counter, metric.Int64Counter, metric.Registration, error) {
	counted, err := meter.Int64Counter("openrails.signals", metric.WithUnit("{occurrence}"),
		metric.WithDescription("Occurrences of each counted signal, by signal."))
	if err != nil {
		return nil, nil, nil, err
	}
	deliveryFailures, err := meter.Int64Counter("openrails.incidents.delivery_failures", metric.WithUnit("{occurrence}"),
		metric.WithDescription("Critical incident notice delivery failures, by type, audience and outcome."))
	if err != nil {
		return nil, nil, nil, err
	}
	open, err := meter.Int64ObservableGauge("openrails.incidents.open", metric.WithUnit("{incident}"),
		metric.WithDescription("Open incidents, every merchant's and the deployment's, by type and severity."))
	if err != nil {
		return nil, nil, nil, err
	}
	registration, err := meter.RegisterCallback(func(ctx context.Context, o metric.Observer) error {
		rows, err := d.GenDirectory().CountOpenIncidents(ctx)
		if err != nil {
			return err
		}
		for _, r := range rows {
			o.ObserveInt64(open, r.Open, metric.WithAttributeSet(attribute.NewSet(attribute.String("type", r.Type), attribute.String("severity", r.Severity))))
		}
		return nil
	}, open)
	if err != nil {
		return nil, nil, nil, err
	}
	return counted, deliveryFailures, registration, nil
}
