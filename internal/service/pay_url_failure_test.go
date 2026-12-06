package service

import (
	"context"
	"log/slog"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel/metric"
	"go.opentelemetry.io/otel/metric/noop"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/abusestate"
	"github.com/open-rails/openrails/internal/app"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/signals"
)

type recordingInt64Counter struct {
	noop.Int64Counter
	total int64
}

func (c *recordingInt64Counter) Add(_ context.Context, incr int64, _ ...metric.AddOption) {
	c.total += incr
}

func TestReportPortalFailureValidationAndRateLimit(t *testing.T) {
	rec := &recordingInt64Counter{}
	rt := &app.Runtime{
		AbuseState: abusestate.New(slog.New(slog.DiscardHandler), nil),
		Signals:    signals.NewCounter(nil, nil, slog.New(slog.DiscardHandler), rec),
	}
	svc := &Service{rt: rt, Log: slog.New(slog.DiscardHandler)}
	mid := billing.MerchantID(uuid.New())
	ctx := merchant.WithID(context.Background(), mid)

	// Invalid enum values are rejected.
	require.Error(t, svc.ReportPortalFailure(ctx, "203.0.113.10", billing.ReportPortalFailureParams{
		Surface: "invalid", Driver: billing.PortalFailureDriverPlatform, Reason: billing.PortalFailureElementsMountFailed,
	}))
	require.Error(t, svc.ReportPortalFailure(ctx, "203.0.113.10", billing.ReportPortalFailureParams{
		Surface: billing.PortalFailureSurfaceDirect, Driver: "invalid", Reason: billing.PortalFailureElementsMountFailed,
	}))
	require.Error(t, svc.ReportPortalFailure(ctx, "203.0.113.10", billing.ReportPortalFailureParams{
		Surface: billing.PortalFailureSurfaceDirect, Driver: billing.PortalFailureDriverPlatform, Reason: "arbitrary error message",
	}))

	// Free-text, URL, or PAN in payable_id is rejected.
	for _, bad := range []string{"https://example.com/pay", "4242424242424242", "alice@example.com", "not_an_id"} {
		b := bad
		require.Error(t, svc.ReportPortalFailure(ctx, "203.0.113.10", billing.ReportPortalFailureParams{
			PayableID: &b,
			Surface:   billing.PortalFailureSurfacePayURL,
			Driver:    billing.PortalFailureDriverPage,
			Reason:    billing.PortalFailureCSPBlocked,
		}), "bad payable_id %q", bad)
	}
	require.Equal(t, int64(0), rec.total)

	// Valid payable_id (cs_ or in_) and psp_id are accepted and counted.
	csID := billing.CheckoutSessionID(uuid.New()).String()
	inID := billing.InvoiceID(uuid.New()).String()
	pspID := billing.PSPID(uuid.New())
	require.NoError(t, svc.ReportPortalFailure(ctx, "203.0.113.10", billing.ReportPortalFailureParams{
		PayableID: &csID,
		PSPID:     &pspID,
		Surface:   billing.PortalFailureSurfaceDirect,
		Driver:    billing.PortalFailureDriverCollectJS,
		Reason:    billing.PortalFailureElementsMountTimeout,
	}))
	require.NoError(t, svc.ReportPortalFailure(ctx, "203.0.113.10", billing.ReportPortalFailureParams{
		PayableID: &inID,
		Surface:   billing.PortalFailureSurfacePayURL,
		Driver:    billing.PortalFailureDriverCaptcha,
		Reason:    billing.PortalFailureCaptchaFailed,
	}))
	require.Equal(t, int64(2), rec.total)

	// Per-(merchant, client_ip) rate limit silently drops reports past cap (returns nil -> HTTP 204).
	for range portalFailureRateLimitPerMinute + 10 {
		require.NoError(t, svc.ReportPortalFailure(ctx, "203.0.113.10", billing.ReportPortalFailureParams{
			Surface: billing.PortalFailureSurfaceEmbedded,
			Driver:  billing.PortalFailureDriverIframe,
			Reason:  billing.PortalFailureIframeLoadTimeout,
		}))
	}
	require.Equal(t, int64(portalFailureRateLimitPerMinute), rec.total, "counts capped at per-minute limit")

	// A different IP for the same merchant is still counted independently.
	require.NoError(t, svc.ReportPortalFailure(ctx, "203.0.113.11", billing.ReportPortalFailureParams{
		Surface: billing.PortalFailureSurfaceEmbedded,
		Driver:  billing.PortalFailureDriverIframe,
		Reason:  billing.PortalFailureIframeLoadTimeout,
	}))
	require.Equal(t, int64(portalFailureRateLimitPerMinute+1), rec.total)
}
