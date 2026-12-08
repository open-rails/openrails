package service

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"strings"
	"sync"
	"testing"

	"github.com/google/uuid"
	"github.com/redis/go-redis/v9"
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

type keyCapturingHook struct {
	mu     sync.Mutex
	keys   []string
	counts map[string]int64
	values map[string][]byte
}

func (h *keyCapturingHook) DialHook(redis.DialHook) redis.DialHook {
	return func(context.Context, string, string) (net.Conn, error) { return nil, errors.New("no dial") }
}

func (h *keyCapturingHook) ProcessHook(redis.ProcessHook) redis.ProcessHook {
	return func(_ context.Context, cmd redis.Cmder) error {
		h.mu.Lock()
		defer h.mu.Unlock()
		return h.exec(cmd)
	}
}

func (h *keyCapturingHook) ProcessPipelineHook(redis.ProcessPipelineHook) redis.ProcessPipelineHook {
	return func(_ context.Context, cmds []redis.Cmder) error {
		h.mu.Lock()
		defer h.mu.Unlock()
		for _, cmd := range cmds {
			_ = h.exec(cmd)
		}
		return nil
	}
}

func (h *keyCapturingHook) exec(cmd redis.Cmder) error {
	args := cmd.Args()
	switch strings.ToLower(cmd.Name()) {
	case "ping":
		cmd.(*redis.StatusCmd).SetVal("PONG")
	case "set":
		key := fmt.Sprint(args[1])
		h.keys = append(h.keys, key)
		if bcmd, ok := cmd.(*redis.BoolCmd); ok {
			bcmd.SetVal(true)
		} else {
			cmd.(*redis.StatusCmd).SetVal("OK")
		}
	case "incrby":
		key := fmt.Sprint(args[1])
		h.keys = append(h.keys, key)
		h.counts[key]++
		cmd.(*redis.IntCmd).SetVal(h.counts[key])
	case "evalsha", "eval":
		key := fmt.Sprint(args[3])
		h.keys = append(h.keys, key)
		if kept, ok := h.values[key]; ok {
			cmd.(*redis.Cmd).SetVal(string(kept))
		} else {
			v := fmt.Sprint(args[4])
			h.values[key] = []byte(v)
			cmd.(*redis.Cmd).SetVal(v)
		}
	}
	return nil
}

func TestReportPortalFailureHashesClientIPInRedisKeys(t *testing.T) {
	hook := &keyCapturingHook{counts: map[string]int64{}, values: map[string][]byte{}}
	rdb := redis.NewClient(&redis.Options{Addr: "127.0.0.1:0", MaxRetries: 0})
	rdb.AddHook(hook)
	t.Cleanup(func() { _ = rdb.Close() })

	abuse := abusestate.New(slog.New(slog.DiscardHandler), rdb)
	require.NoError(t, abuse.Probe(t.Context()))

	rt := &app.Runtime{
		AbuseState: abuse,
		Signals:    signals.NewCounter(nil, nil, slog.New(slog.DiscardHandler), &recordingInt64Counter{}),
	}
	svc := &Service{rt: rt, Log: slog.New(slog.DiscardHandler)}
	mid := billing.MerchantID(uuid.New())
	ctx := merchant.WithID(context.Background(), mid)

	const rawIP = "203.0.113.42"
	require.NoError(t, svc.ReportPortalFailure(ctx, rawIP, billing.ReportPortalFailureParams{
		Surface: billing.PortalFailureSurfaceEmbedded,
		Driver:  billing.PortalFailureDriverIframe,
		Reason:  billing.PortalFailureIframeLoadTimeout,
	}))

	hook.mu.Lock()
	defer hook.mu.Unlock()
	require.NotEmpty(t, hook.keys)
	for _, k := range hook.keys {
		require.True(t, strings.HasPrefix(k, "openrails:"), "key %q missing openrails: prefix", k)
		require.NotContains(t, k, rawIP, "raw client IP must never appear in Redis key %q", k)
	}
}
