package reconcile

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jonboulle/clockwork"
	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/merchants"
	"github.com/open-rails/openrails/internal/rails"
)

type stubFetcher struct {
	name     string
	paced    bool
	interval time.Duration
}

func (f stubFetcher) Name() string               { return f.name }
func (f stubFetcher) Capabilities() Capabilities { return Capabilities{Subscriptions: true} }
func (f stubFetcher) Fetch(context.Context, FetchParams) (*RemoteSnapshot, error) {
	return &RemoteSnapshot{Provider: Provider(f.name)}, nil
}
func (f stubFetcher) Paced() bool                   { return f.paced }
func (f stubFetcher) PacingInterval() time.Duration { return f.interval }

type stubProber struct{ name string }

func (p stubProber) Name() string { return p.name }
func (p stubProber) ProbeSubscription(context.Context, ProbeSubject) (*RemoteSnapshot, error) {
	return &RemoteSnapshot{Provider: Provider(p.name)}, nil
}

type stubPSPReader struct{ batch int }

func (r stubPSPReader) Batch() int { return r.batch }
func (r stubPSPReader) Read(context.Context, []*models.Subscription, time.Time) map[uuid.UUID]*PSPRead {
	return nil
}
func (r stubPSPReader) Verify(context.Context, []*models.Subscription, time.Time) (map[uuid.UUID]*PSPRead, error) {
	return nil, nil
}
func (r stubPSPReader) ChargeSchedules(context.Context, []string) (map[string]string, error) {
	return nil, nil
}

type stubRail struct {
	rails.StaticRail
	fetcher      RailFetcher
	prober       SubscriptionProber
	reader       PSPReader
	standing     ChargeStanding
	armCalls     int
	lastWireSeen any
}

func newStubRail(id models.Rail) *stubRail {
	return &stubRail{StaticRail: rails.NewStaticRail(rails.Descriptor{Rail: id})}
}

func (r *stubRail) ArmPull(_ context.Context, _ billing.MerchantID, _ merchants.PSPScope, opts ArmOptions) ArmedRail {
	r.armCalls++
	r.lastWireSeen = opts.WireClient
	return ArmedRail{Fetcher: r.fetcher, Prober: r.prober}
}

func (r *stubRail) NewPSPReader(ReaderRequest) PSPReader { return r.reader }

func (r *stubRail) ReadCharge(context.Context, MerchantPullClients, string, time.Time) (ChargeStanding, error) {
	return r.standing, nil
}

type stubPacedErr struct{ wait time.Duration }

func (e stubPacedErr) Error() string            { return "paced" }
func (e stubPacedErr) PacedWait() time.Duration { return e.wait }

func TestCapabilitiesRegistryDispatch(t *testing.T) {
	customID := models.Rail("custom_psp")
	custom := newStubRail(customID)
	custom.fetcher = stubFetcher{name: string(customID), paced: true, interval: 45 * time.Minute}
	custom.prober = stubProber{name: string(customID)}
	custom.reader = stubPSPReader{batch: 25}
	custom.standing = ChargeStanding{Settled: true, Reversed: false}

	probeOnlyID := models.Rail("probe_only")
	probeOnly := rails.NewStaticRail(rails.Descriptor{Rail: probeOnlyID})

	reg := rails.NewRegistry(custom, probeOnly)

	t.Run("arm dispatches to FetcherProvider via registry", func(t *testing.T) {
		seam := "wire-seam"
		builder := MerchantFetcherBuilder{Rails: reg, WireClient: seam}
		out := newPullClients()
		scope := merchants.PSPScope{ID: uuid.New(), Rail: string(customID), AccountID: "acct_custom"}
		builder.arm(t.Context(), billing.MerchantID(uuid.New()), scope, &out)

		require.Equal(t, 1, custom.armCalls)
		require.Equal(t, seam, custom.lastWireSeen)
		require.NotNil(t, out.Fetchers[Provider(customID)])
		require.NotNil(t, out.Probers[Provider(customID)])
		require.True(t, Paced(out.Fetchers[Provider(customID)]))
		require.Equal(t, 45*time.Minute, PacingInterval(out.Fetchers[Provider(customID)]))
		require.Equal(t, custom.fetcher, UnwrapFetcher(out.Fetchers[Provider(customID)]))
	})

	t.Run("pspReader prefers ReaderProvider and falls back to probePSPReader", func(t *testing.T) {
		v := &Verifier{
			Clock:   clockwork.NewFakeClock(),
			Builder: MerchantFetcherBuilder{Rails: reg},
		}
		armed := newPullClients()
		armed.Probers[Provider(customID)] = custom.prober
		armed.Probers[Provider(probeOnlyID)] = stubProber{name: string(probeOnlyID)}

		r := v.pspReader(Provider(customID), armed, uuid.New(), uuid.New(), false)
		require.Equal(t, custom.reader, r)

		fallback := v.pspReader(Provider(probeOnlyID), armed, uuid.New(), uuid.New(), false)
		_, isProbe := fallback.(probePSPReader)
		require.True(t, isProbe)

		none := v.pspReader(Provider("unknown"), armed, uuid.New(), uuid.New(), false)
		require.Nil(t, none)
	})

	t.Run("PacedWait unwraps generic pacing holds", func(t *testing.T) {
		wait, ok := PacedWait(fmt.Errorf("wrapped: %w", stubPacedErr{wait: 30 * time.Minute}))
		require.True(t, ok)
		require.Equal(t, 30*time.Minute, wait)

		wait, ok = PacedWait(stubPacedErr{wait: 100 * time.Millisecond})
		require.True(t, ok)
		require.Equal(t, time.Second, wait)

		_, ok = PacedWait(nil)
		require.False(t, ok)
	})

	t.Run("FetchScope bitmask", func(t *testing.T) {
		var s FetchScope
		require.False(t, s.Has(FetchScopeSkipPlanDiscovery))
		s |= FetchScopeSkipPlanDiscovery
		require.True(t, s.Has(FetchScopeSkipPlanDiscovery))
	})
}
