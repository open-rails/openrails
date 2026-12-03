package signals

import (
	"context"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"

	"github.com/open-rails/openrails/internal/db"
)

// Export registers OpenRails' instruments on meter, none naming a merchant,
// PSP or customer: openrails.signals, the occurrences of each counted signal
// by signal (the counter NewCounter reports to), and openrails.incidents.open,
// the open incidents of every merchant and the deployment by type and
// severity, read from d at each collection.
func Export(meter metric.Meter, d *db.DB) (metric.Int64Counter, error) {
	counted, err := meter.Int64Counter("openrails.signals", metric.WithUnit("{occurrence}"),
		metric.WithDescription("Occurrences of each counted signal, by signal."))
	if err != nil {
		return nil, err
	}
	_, err = meter.Int64ObservableGauge("openrails.incidents.open", metric.WithUnit("{incident}"),
		metric.WithDescription("Open incidents, every merchant's and the deployment's, by type and severity."),
		metric.WithInt64Callback(func(ctx context.Context, o metric.Int64Observer) error {
			rows, err := d.GenDirectory().CountOpenIncidents(ctx)
			if err != nil {
				return err
			}
			for _, r := range rows {
				o.Observe(r.Open, metric.WithAttributeSet(attribute.NewSet(attribute.String("type", r.Type), attribute.String("severity", r.Severity))))
			}
			return nil
		}))
	if err != nil {
		return nil, err
	}
	return counted, nil
}
