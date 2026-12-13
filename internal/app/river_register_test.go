package app

import (
	"context"
	"log/slog"
	"slices"
	"sync/atomic"
	"testing"

	"github.com/google/uuid"
	"github.com/jonboulle/clockwork"
	"github.com/riverqueue/river"
	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/abusestate"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/incidents"
	"github.com/open-rails/openrails/internal/integrations/ccbill"
	"github.com/open-rails/openrails/internal/intents"
	"github.com/open-rails/openrails/internal/logx"
	"github.com/open-rails/openrails/internal/merchantdocs"
	"github.com/open-rails/openrails/internal/modules/checkout"
	"github.com/open-rails/openrails/internal/rails"
	ccbillrail "github.com/open-rails/openrails/internal/rails/ccbill"
	"github.com/open-rails/openrails/internal/retention"
	riverjobs "github.com/open-rails/openrails/internal/river"
)

type loggedWorker struct {
	riverjobs.WorkerDefaults[incidents.NoticeArgs]
	Log *slog.Logger
}

func (loggedWorker) Work(context.Context, *river.Job[incidents.NoticeArgs]) error { return nil }

// A walk of the runtime reaches every worker addWorker registered.
func TestUnsetReachesRegisteredWorkers(t *testing.T) {
	workers := &workerSet{river: river.NewWorkers()}
	require.NoError(t, addWorker(workers, &loggedWorker{}))
	r := &Runtime{Log: slog.Default(), riverWorkers: workers.added}
	require.True(t, slices.Contains(logx.Unset(r), "*app.Runtime.riverWorkers[].Log"), logx.Unset(r))
}

type configWorker struct {
	riverjobs.WorkerDefaults[incidents.NoticeArgs]
	Config *merchantdocs.Cache
	Log    *slog.Logger
}

func (configWorker) Work(context.Context, *river.Job[incidents.NoticeArgs]) error { return nil }

type countingSource struct {
	*merchantdocs.FileSource
	loads atomic.Int64
}

func (s *countingSource) Load(ctx context.Context, id billing.MerchantID) (merchantdocs.Set, error) {
	s.loads.Add(1)
	return s.FileSource.Load(ctx, id)
}

// addWorker registers a worker whose graph the runtime is serving, as
// provider posture loads merchants and announced edits reload them, and
// reads none of that state.
func TestAddWorkerWhileMerchantConfigLoads(t *testing.T) {
	logger := slog.New(slog.DiscardHandler)
	for name, serve := range map[string]func(context.Context, *merchantdocs.Cache, billing.MerchantID){
		"posture loads a merchant": func(ctx context.Context, c *merchantdocs.Cache, _ billing.MerchantID) {
			_, _ = c.Get(ctx, billing.MerchantID(uuid.New()))
		},
		"an announced edit reloads one": func(_ context.Context, c *merchantdocs.Cache, id billing.MerchantID) {
			c.Invalidate(id)
		},
	} {
		t.Run(name, func(t *testing.T) {
			source := &countingSource{FileSource: merchantdocs.NewFileSource()}
			id := billing.MerchantID(uuid.New())
			source.Put(id, merchantdocs.Set{PSPs: map[string]merchantdocs.Doc[merchantdocs.PSP]{"card": {}}, Rejected: map[string]string{}})
			cache := merchantdocs.NewCache(logger, source)
			t.Cleanup(cache.Close)
			_, err := cache.Get(t.Context(), id)
			require.NoError(t, err)
			done := make(chan struct{})
			go func() {
				defer close(done)
				for source.loads.Load() < 200 {
					serve(t.Context(), cache, id)
				}
			}()
			for running := true; running; {
				select {
				case <-done:
					running = false
				default:
				}
				require.NoError(t, addWorker(&workerSet{river: river.NewWorkers()}, &configWorker{Config: cache, Log: logger}))
			}
		})
	}
}

// The registered refresh and import read a live CCBill account's DataLink a
// request per slot of the runtime's abuse state, on its clock.
func TestRegisteredWorkersPaceLiveDataLink(t *testing.T) {
	clock := clockwork.NewFakeClock()
	r := &Runtime{AbuseState: abusestate.New(slog.Default(), nil), Clock: clock, Log: slog.Default(), DB: &db.DB{Log: slog.Default()}}
	r.WireRails()
	refresh, paced := r.refreshWorkers(clock)
	if paced.Refresh != refresh {
		t.Fatal("the paced refresh runs another refresh's reads")
	}
	if refresh.Rails != r.Rails {
		t.Fatal("the refresh does not use the runtime's rail registry")
	}
	if r.PSPImporter().Rails != r.Rails {
		t.Fatal("the importer does not use the runtime's rail registry")
	}
	rail, ok := rails.As[*ccbillrail.Rail](r.Rails, models.RailCCBill)
	if !ok {
		t.Fatal("the runtime registers no CCBill rail")
	}
	pacing := rail.DataLinkPacing()
	if pacing.Slots != ccbill.Slots(r.AbuseState) {
		t.Errorf("ccbill rail: slots %v, want the runtime's abuse state", pacing.Slots)
	}
	if pacing.Now == nil || !pacing.Now().Equal(clock.Now()) {
		t.Errorf("ccbill rail: pacing is not on the runtime's clock")
	}
	if refresh.WireDataLink != nil || r.PSPImporter().WireClient != nil {
		t.Error("a registered worker carries the test seam")
	}
	workers := &workerSet{river: river.NewWorkers()}
	if err := addWorker(workers, refresh); err != nil {
		t.Fatal(err)
	}
	if err := addWorker(workers, paced); err != nil {
		t.Fatal(err)
	}
}

// Every intent type retention deletes is one a registered handler runs.
func TestOutboxIntentTypesHaveHandlers(t *testing.T) {
	r := &Runtime{Log: slog.Default(), DB: &db.DB{Log: slog.Default()}, Collector: checkout.NewCollector(checkout.Deps{DB: &db.DB{Log: slog.Default()}}), CollectionResolver: &checkout.MerchantCollectionAdapterBuilder{}}
	registered := r.buildIntentRegistry(clockwork.NewFakeClock()).Types()
	for _, typ := range retention.OutboxIntentTypes {
		require.Contains(t, registered, typ, "retention.OutboxIntentTypes names %q, which no handler runs", typ)
	}
	require.Contains(t, registered, intents.TypePriceMigrationPush)
	require.Contains(t, registered, intents.TypePriceMigrationRelease)
}

func TestDefaultRiverQueuesIsolateConvergeFromBilling(t *testing.T) {
	queues := defaultRiverQueues()
	require.Equal(t, riverBillingQueueMaxWorkers, queues[riverjobs.QueueBilling])
	require.Equal(t, riverConvergeQueueMaxWorkers, queues[riverjobs.QueueConverge])
	require.Greater(t, queues[riverjobs.QueueConverge], 0)
	require.Less(t, queues[riverjobs.QueueConverge], queues[riverjobs.QueueBilling])
}
