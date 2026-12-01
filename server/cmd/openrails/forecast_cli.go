package main

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/app"
	"github.com/open-rails/openrails/internal/forecast"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/server/internal/hostconfig"
)

// newMerchantForecastCmd prints what OpenRails would do for one merchant were
// its controls open; it writes nothing.
func newMerchantForecastCmd() *cobra.Command {
	var slug, format, at string
	cmd := &cobra.Command{
		Use:   "forecast --merchant NAME [--format table|json] [--at TIME]",
		Short: "Show everything OpenRails would do for a merchant with writes full, rebills released and destructive actions armed (read-only)",
		Long: `Runs the billing pass's own selection and decisions, and the intent runner's
gates for every queued provider operation, as if the merchant's writes were
full, its rebills released and its destructive actions armed, and writes
nothing: no intent, job, row, provider call or message.

Each item is a charge (customer, subscription, amount, card, PSP, why, when),
an end, a provider write, a customer message or a change. HELD is what would
still stop it with the controls open (a record its provider must be read for
first, a PSP that does not arm, a message the merchant turned off); BLOCKERS
are the controls that hold it now. TOTALS count what would happen, charges per
currency. --at (RFC 3339) forecasts a later instant on today's data.`,
		Args: cobra.NoArgs,
		RunE: func(c *cobra.Command, _ []string) error {
			format = strings.ToLower(strings.TrimSpace(format))
			if format != "table" && format != "json" {
				return fmt.Errorf("invalid --format %q: want table or json", format)
			}
			var when time.Time
			if strings.TrimSpace(at) != "" {
				var err error
				if when, err = time.Parse(time.RFC3339, strings.TrimSpace(at)); err != nil {
					return fmt.Errorf("--at must be RFC 3339: %w", err)
				}
			}
			out, err := runMerchantForecast(c.Context(), hostconfig.Engine(c.Context()), slug, when)
			if err != nil {
				return err
			}
			if format == "json" {
				enc := json.NewEncoder(c.OutOrStdout())
				enc.SetIndent("", "  ")
				return enc.Encode(out)
			}
			return forecast.WriteTable(c.OutOrStdout(), out)
		},
	}
	cmd.Flags().StringVar(&slug, "merchant", "", "Merchant public name or id:<uuid> (required)")
	cmd.Flags().StringVar(&format, "format", "table", "Output format: table, json")
	cmd.Flags().StringVar(&at, "at", "", "Instant to forecast, RFC 3339 (default now)")
	return cmd
}

func runMerchantForecast(ctx context.Context, cfg *billing.Config, slug string, at time.Time) (billing.Forecast, error) {
	if cfg == nil {
		return billing.Forecast{}, fmt.Errorf("config not loaded")
	}
	pool, vault, err := cliDeps(ctx)
	if err != nil {
		return billing.Forecast{}, err
	}
	application, err := app.BootstrapWithOptions(ctx, cfg, &app.BootstrapOptions{Logger: slog.Default(), PGXPool: pool, Vault: vault})
	if err != nil {
		return billing.Forecast{}, fmt.Errorf("bootstrap application: %w", err)
	}
	defer func() { _ = application.Close(context.Background()) }()
	// The pass's gates read the merchant's armed credentials: an unarmed PSP
	// holds what it would charge.
	if err := application.Runtime.EnsureMerchantsService(ctx); err != nil {
		return billing.Forecast{}, fmt.Errorf("arm merchant credentials: %w", err)
	}
	mid, err := resolveCLIMerchant(ctx, application.Runtime.DB, slug)
	if err != nil {
		return billing.Forecast{}, err
	}
	var out billing.Forecast
	ctx = merchant.WithID(ctx, mid)
	err = application.Runtime.DB.RunInMerchantConn(ctx, func(ctx context.Context) error {
		out, err = application.Runtime.Forecaster().Forecast(ctx, at)
		return err
	})
	return out, err
}
