package replicaset

import (
	"context"
	"log/slog"
	"sync"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/logx"
)

func strPtr(s string) *string { return &s }

type capturedRecord struct {
	level slog.Level
	msg   string
	attrs map[string]string
}

type captureHandler struct {
	mu      sync.Mutex
	records []capturedRecord
}

func (h *captureHandler) Enabled(context.Context, slog.Level) bool { return true }

func (h *captureHandler) Handle(_ context.Context, r slog.Record) error {
	rec := capturedRecord{
		level: r.Level,
		msg:   r.Message,
		attrs: map[string]string{},
	}
	r.Attrs(func(a slog.Attr) bool {
		rec.attrs[a.Key] = a.Value.String()
		return true
	})
	h.mu.Lock()
	h.records = append(h.records, rec)
	h.mu.Unlock()
	return nil
}

func (h *captureHandler) WithAttrs([]slog.Attr) slog.Handler { return h }
func (h *captureHandler) WithGroup(string) slog.Handler      { return h }

func (h *captureHandler) snapshot() []capturedRecord {
	h.mu.Lock()
	defer h.mu.Unlock()
	out := make([]capturedRecord, len(h.records))
	copy(out, h.records)
	return out
}

func TestUnconfiguredRedisReplicas(t *testing.T) {
	t.Run("zero or single replica stays quiet", func(t *testing.T) {
		require.Equal(t, 0, UnconfiguredRedisReplicas(nil))
		require.Equal(t, 0, UnconfiguredRedisReplicas([]gen.BillingReplica{
			{ID: uuid.New(), Redis: strPtr(none)},
		}))
	})

	t.Run("multiple replicas with configured Redis stays quiet", func(t *testing.T) {
		require.Equal(t, 0, UnconfiguredRedisReplicas([]gen.BillingReplica{
			{ID: uuid.New(), Redis: strPtr("redis-cluster-1")},
			{ID: uuid.New(), Redis: strPtr("redis-cluster-1")},
		}))
	})

	t.Run("multiple replicas with unconfigured Redis detected", func(t *testing.T) {
		require.Equal(t, 2, UnconfiguredRedisReplicas([]gen.BillingReplica{
			{ID: uuid.New(), Redis: strPtr(none)},
			{ID: uuid.New(), Redis: strPtr(none)},
		}))
		require.Equal(t, 3, UnconfiguredRedisReplicas([]gen.BillingReplica{
			{ID: uuid.New(), Redis: strPtr(none)},
			{ID: uuid.New(), Redis: strPtr("")},
			{ID: uuid.New(), Redis: strPtr(" none ")},
		}))
	})

	t.Run("mixed configured or unread Redis defers to Redis disagreement", func(t *testing.T) {
		require.Equal(t, 0, UnconfiguredRedisReplicas([]gen.BillingReplica{
			{ID: uuid.New(), Redis: strPtr("redis-cluster-1")},
			{ID: uuid.New(), Redis: strPtr(none)},
		}))
		require.Equal(t, 0, UnconfiguredRedisReplicas([]gen.BillingReplica{
			{ID: uuid.New(), Redis: nil},
			{ID: uuid.New(), Redis: strPtr(none)},
		}))
	})
}

func TestNoRedisWarningAndActionText(t *testing.T) {
	require.Empty(t, NoRedisWarning(0))
	require.Empty(t, NoRedisWarning(1))
	require.Equal(t, "no Redis (2 replicas)", NoRedisWarning(2))

	action := noRedisAction(2)
	require.Contains(t, action, "2 replicas run OpenRails on this billing database with no Redis")
	require.Contains(t, action, "gateway 429 backoffs")
	require.Contains(t, action, "redis.url")
	require.NotContains(t, action, "different builds")
}

func TestLogChangeDistinguishesNoRedisWarningFromDisagreement(t *testing.T) {
	var states logx.States
	h := &captureHandler{}
	log := slog.New(h)

	// Quiet when healthy.
	logChange(t.Context(), &states, log, "")
	require.Empty(t, h.snapshot())

	// Pure multi-replica no-Redis warning logs at WARN (non-holding), deduplicated.
	logChange(t.Context(), &states, log, NoRedisWarning(2))
	logChange(t.Context(), &states, log, NoRedisWarning(2))
	recs := h.snapshot()
	require.Len(t, recs, 1)
	require.Equal(t, slog.LevelWarn, recs[0].level)
	require.Contains(t, recs[0].msg, "without Redis")
	require.Contains(t, recs[0].msg, "writes are not held")
	require.Equal(t, "no Redis (2 replicas)", recs[0].attrs["warning"])
	require.Contains(t, recs[0].attrs["remediation"], "redis.url")

	// Scaling to 3 replicas logs once more with the updated count.
	logChange(t.Context(), &states, log, NoRedisWarning(3))
	recs = h.snapshot()
	require.Len(t, recs, 2)
	require.Equal(t, slog.LevelWarn, recs[1].level)
	require.Equal(t, "no Redis (3 replicas)", recs[1].attrs["warning"])

	// Clearing after no-Redis logs INFO without claiming writes resumed.
	logChange(t.Context(), &states, log, "")
	recs = h.snapshot()
	require.Len(t, recs, 3)
	require.Equal(t, slog.LevelInfo, recs[2].level)
	require.Contains(t, recs[2].msg, "Redis is now shared")

	// Actual replica disagreement logs ERROR, and clearing logs INFO that writes resume.
	logChange(t.Context(), &states, log, "Redis")
	recs = h.snapshot()
	require.Len(t, recs, 4)
	require.Equal(t, slog.LevelError, recs[3].level)
	require.Equal(t, "Redis", recs[3].attrs["disagree_on"])

	logChange(t.Context(), &states, log, "")
	recs = h.snapshot()
	require.Len(t, recs, 5)
	require.Equal(t, slog.LevelInfo, recs[4].level)
	require.Contains(t, recs[4].msg, "provider writes resume")
}

func TestDeclareKeysTestEnvironmentBySelector(t *testing.T) {
	doc := billing.MerchantDocument{
		Slug:        "alpha",
		Environment: billing.MerchantEnvironmentTest,
		DisplayName: "Alpha",
	}
	embedded := NewMember(Config{Declarations: []billing.MerchantDeclaration{{MerchantDocument: doc}}})
	standalone := NewMember(Config{})
	standalone.Declare(map[string]billing.MerchantDocument{"alpha": doc})

	require.Contains(t, embedded.configs, "alpha:test")
	require.Contains(t, standalone.configs, "alpha:test")
	require.NotContains(t, standalone.configs, "alpha")
	require.Equal(t, embedded.configs["alpha:test"], standalone.configs["alpha:test"])
}

func TestMerchantNeedsSettle(t *testing.T) {
	live1 := parseLiveReplicaConfigs([]gen.BillingReplica{
		{ID: uuid.New(), MerchantConfigs: []byte(`{"alpha":"fp1","alpha:test":"fp-test"}`), MerchantConfigDefault: "undeclared"},
	})
	live2Agree := parseLiveReplicaConfigs([]gen.BillingReplica{
		{ID: uuid.New(), MerchantConfigs: []byte(`{"alpha":"fp1","alpha:test":"fp-test"}`), MerchantConfigDefault: "undeclared"},
		{ID: uuid.New(), MerchantConfigs: []byte(`{"alpha":"fp1","alpha:test":"fp-test"}`), MerchantConfigDefault: "undeclared"},
	})
	live2DifferLive := parseLiveReplicaConfigs([]gen.BillingReplica{
		{ID: uuid.New(), MerchantConfigs: []byte(`{"alpha":"fp1"}`), MerchantConfigDefault: "undeclared"},
		{ID: uuid.New(), MerchantConfigs: []byte(`{"alpha":"fp2"}`), MerchantConfigDefault: "undeclared"},
	})
	live2FallbackAgree := parseLiveReplicaConfigs([]gen.BillingReplica{
		{ID: uuid.New(), MerchantConfigs: []byte(`{}`), MerchantConfigDefault: "vault:kv/prod"},
		{ID: uuid.New(), MerchantConfigs: []byte(`{"alpha":"vault:kv/prod"}`), MerchantConfigDefault: "vault:kv/prod"},
	})

	require.False(t, merchantNeedsSettle("", nil, "alpha", "live", false))
	require.False(t, merchantNeedsSettle("", live1, "alpha", "live", false))
	require.True(t, merchantNeedsSettle("", live1, "alpha", "live", true), "open incident must always settle")
	require.False(t, merchantNeedsSettle("", live2Agree, "alpha", "live", false))
	require.False(t, merchantNeedsSettle("", live2Agree, "alpha", "test", false))
	require.False(t, merchantNeedsSettle("", live2FallbackAgree, "alpha", "live", false))
	require.True(t, merchantNeedsSettle("", live2DifferLive, "alpha", "live", false))
	require.True(t, merchantNeedsSettle("Redis", live2Agree, "alpha", "live", false), "deployment disagreement must settle merchants")
}
