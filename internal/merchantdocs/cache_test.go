package merchantdocs

import (
	"context"
	"errors"
	"log/slog"
	"os"
	"reflect"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/logx"
	postgresmigrations "github.com/open-rails/openrails/internal/migrate/postgres"
)

type countingSource struct {
	*FileSource
	loads atomic.Int64
}

func (s *countingSource) Load(ctx context.Context, id billing.MerchantID) (Set, error) {
	s.loads.Add(1)
	return s.FileSource.Load(ctx, id)
}

type failedReadbackSource struct {
	*FileSource
	failNextLoad atomic.Bool
}

func (s *failedReadbackSource) Writable() bool { return true }

func (s *failedReadbackSource) PutMerchant(_ context.Context, id billing.MerchantID, doc Merchant, cas int64) (Doc[Merchant], error) {
	written := Doc[Merchant]{Value: doc, Revision: cas + 1}
	s.Put(id, Set{HasMerchant: true, Merchant: written})
	s.failNextLoad.Store(true)
	return written, nil
}

func (s *failedReadbackSource) Load(ctx context.Context, id billing.MerchantID) (Set, error) {
	if s.failNextLoad.Swap(false) {
		return Set{}, errors.New("temporary source read failure")
	}
	return s.FileSource.Load(ctx, id)
}

func TestAcknowledgedWriteWithFailedReadback(t *testing.T) {
	id := billing.MerchantID(uuid.New())
	source := &failedReadbackSource{FileSource: NewFileSource()}
	source.Put(id, Set{HasMerchant: true, Merchant: Doc[Merchant]{Value: Merchant{DisplayName: "Before"}, Revision: 6}})
	c := NewCache(slog.New(slog.DiscardHandler), source)
	t.Cleanup(c.Close)
	c.fingerprintKey = make([]byte, 32)
	var announced atomic.Int32
	c.SetAnnounce(func(context.Context, billing.MerchantID) error {
		announced.Add(1)
		return nil
	})
	refreshed := make(chan struct{}, 1)
	c.SetSync(func(_ context.Context, _ billing.MerchantID, _, loaded Set) (Set, error) {
		if loaded.Merchant.Revision == 7 {
			refreshed <- struct{}{}
		}
		return loaded, nil
	})
	if _, err := c.Get(t.Context(), id); err != nil {
		t.Fatal(err)
	}

	set, err := c.PutMerchant(t.Context(), id, Merchant{DisplayName: "After"}, 6)
	if err != nil {
		t.Fatalf("acknowledged write: %v", err)
	}
	if set.Revision != 7 || set.Status != billing.ConfigurationPending {
		t.Fatalf("write response has revision %d and status %s", set.Revision, set.Status)
	}
	if set.Merchant.Revision != 6 {
		t.Fatalf("served revision %d advanced before validation", set.Merchant.Revision)
	}
	if announced.Load() != 1 {
		t.Fatalf("announced %d edits, want one", announced.Load())
	}
	select {
	case <-refreshed:
	case <-time.After(5 * time.Second):
		t.Fatal("the background refresh did not load the committed revision")
	}
}

// Close returns with no reload running, so a walk of the cache after it
// races nothing while edits are still being announced.
func TestCloseWaitsForReloads(t *testing.T) {
	for range 20 {
		source := &countingSource{FileSource: NewFileSource()}
		id := billing.MerchantID(uuid.New())
		source.Put(id, Set{PSPs: map[string]Doc[PSP]{"card": {}}})
		c := NewCache(slog.New(slog.DiscardHandler), source)
		if _, err := c.Get(t.Context(), id); err != nil {
			t.Fatal(err)
		}
		stop, done := make(chan struct{}), make(chan struct{})
		go func() {
			defer close(done)
			for {
				select {
				case <-stop:
					return
				default:
					c.Invalidate(id)
				}
			}
		}()
		for source.loads.Load() < 10 {
			runtime.Gosched()
		}
		c.Close()
		if unset := logx.Unset(c); len(unset) > 0 {
			t.Fatalf("Unset = %v", unset)
		}
		close(stop)
		<-done
	}
}

// A load is the process's: neither the caller's context values (its pinned
// connection, its transaction) nor its end reach it, and concurrent callers
// share one load.
func TestLoadRunsOnTheCachesOwnContext(t *testing.T) {
	source := &countingSource{FileSource: NewFileSource()}
	id := billing.MerchantID(uuid.New())
	source.Put(id, Set{})
	c := NewCache(slog.New(slog.DiscardHandler), source)
	defer c.Close()
	type callerKey struct{}
	release := make(chan struct{})
	var syncs atomic.Int64
	leaked := make(chan string, 2)
	c.SetSync(func(ctx context.Context, _ billing.MerchantID, _, loaded Set) (Set, error) {
		syncs.Add(1)
		if ctx.Value(callerKey{}) != nil {
			leaked <- "the caller's context values"
		}
		<-release
		if ctx.Err() != nil {
			leaked <- "the caller's end"
		}
		return loaded, nil
	})
	caller, cancel := context.WithCancel(context.WithValue(t.Context(), callerKey{}, true))
	errs := make(chan error, 8)
	for range 8 {
		go func() {
			_, err := c.Get(caller, id)
			errs <- err
		}()
	}
	for syncs.Load() == 0 {
		runtime.Gosched()
	}
	cancel()
	for range 8 {
		if err := <-errs; !errors.Is(err, context.Canceled) {
			t.Fatalf("a caller that gave up got %v", err)
		}
	}
	close(release)
	if _, err := c.Get(t.Context(), id); err != nil {
		t.Fatal(err)
	}
	if n := syncs.Load(); n != 1 {
		t.Fatalf("%d loads ran; the callers share one", n)
	}
	select {
	case what := <-leaked:
		t.Fatalf("%s reached the load", what)
	default:
	}
}

// A read the load's own reconciliation makes of its merchant answers
// ErrUnavailable, not a wait on the load itself.
func TestFirstLoadDoesNotWaitOnItself(t *testing.T) {
	source := NewFileSource()
	id := billing.MerchantID(uuid.New())
	source.Put(id, Set{Merchant: Doc[Merchant]{Value: Merchant{DisplayName: "loaded"}}, HasMerchant: true})
	c := NewCache(slog.New(slog.DiscardHandler), source)
	defer c.Close()
	nested := make(chan error, 1)
	c.SetSync(func(ctx context.Context, id billing.MerchantID, _, loaded Set) (Set, error) {
		_, err := c.Get(ctx, id)
		nested <- err
		return loaded, nil
	})
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	set, err := c.Get(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	if !set.HasMerchant || set.Merchant.Value.DisplayName != "loaded" {
		t.Fatalf("got %+v, want the loaded merchant", set)
	}
	select {
	case err := <-nested:
		if !errors.Is(err, ErrUnavailable) {
			t.Fatalf("the load's own read got %v, want ErrUnavailable", err)
		}
	case <-ctx.Done():
		t.Fatal("the load's own read did not return")
	}
}

// A hook's follow-up that waits on Settled sees the set it was given served,
// not the one before: Settled returns only once the load has stored it.
func TestSettledWaitsForTheLoadToStore(t *testing.T) {
	source := &countingSource{FileSource: NewFileSource()}
	id := billing.MerchantID(uuid.New())
	source.Put(id, Set{Merchant: Doc[Merchant]{Value: Merchant{DisplayName: "old"}}, HasMerchant: true})
	c := NewCache(slog.New(slog.DiscardHandler), source)
	defer c.Close()
	if _, err := c.Get(t.Context(), id); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
	defer cancel()
	if err := c.Settled(ctx, billing.MerchantID(uuid.New())); err != nil {
		t.Fatal(err)
	}

	source.Put(id, Set{Merchant: Doc[Merchant]{Value: Merchant{DisplayName: "new"}}, HasMerchant: true})
	release, started := make(chan struct{}), make(chan struct{})
	defer func() {
		select {
		case <-release:
		default:
			close(release)
		}
	}()
	got := make(chan string, 1)
	c.SetSync(func(_ context.Context, _ billing.MerchantID, _, loaded Set) (Set, error) {
		if loaded.Merchant.Value.DisplayName == "new" {
			go func() {
				close(started)
				if err := c.Settled(context.Background(), id); err != nil {
					got <- err.Error()
					return
				}
				set, _ := c.Get(context.Background(), id)
				got <- set.Merchant.Value.DisplayName
			}()
			<-release
		}
		return loaded, nil
	})
	reloaded := make(chan error, 1)
	go func() {
		_, err := c.Reload(t.Context(), id)
		reloaded <- err
	}()
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("the hook did not start its follow-up")
	}
	select {
	case name := <-got:
		t.Fatalf("Settled returned before the load stored: %q", name)
	case <-time.After(100 * time.Millisecond):
	}
	close(release)
	select {
	case name := <-got:
		if name != "new" {
			t.Fatalf("got %q, want new", name)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Settled did not return after the load stored")
	}
	select {
	case err := <-reloaded:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Reload did not return")
	}
}

// A first load that failed answers its error until loadRetry has passed, so
// a failure every caller would meet is not run again for each of them.
func TestFailedLoadIsNotRunAgainForEveryCaller(t *testing.T) {
	source := &countingSource{FileSource: NewFileSource()}
	id := billing.MerchantID(uuid.New())
	c := NewCache(slog.New(slog.DiscardHandler), source)
	defer c.Close()
	now := time.Now()
	c.now = func() time.Time { return now }
	broken := errors.New("database out of reach")
	var syncs atomic.Int64
	c.SetSync(func(context.Context, billing.MerchantID, Set, Set) (Set, error) {
		syncs.Add(1)
		return Set{}, broken
	})
	for range 5 {
		if _, err := c.Get(t.Context(), id); !errors.Is(err, broken) {
			t.Fatalf("got %v, want the load's failure", err)
		}
	}
	if n := syncs.Load(); n != 1 {
		t.Fatalf("%d loads ran within loadRetry", n)
	}
	now = now.Add(loadRetry)
	_, _ = c.Get(t.Context(), id)
	if n := syncs.Load(); n != 2 {
		t.Fatalf("%d loads ran; want a second after loadRetry", n)
	}
}

// A load's reconciliation that reads its own merchant (an incident it raises
// reads the merchant's settings) is answered what is served, never waits on
// the load it runs in: a first load is unavailable to it, a reload serves the
// set before.
func TestALoadReadingItsMerchantNeverWaitsOnItself(t *testing.T) {
	source := NewFileSource()
	id := billing.MerchantID(uuid.New())
	source.Put(id, Set{Merchant: Doc[Merchant]{Value: Merchant{DisplayName: "first"}}, HasMerchant: true})
	c := NewCache(slog.New(slog.DiscardHandler), source)
	defer c.Close()
	type read struct {
		name string
		err  error
	}
	reads := make(chan read, 4)
	c.SetSync(func(ctx context.Context, _ billing.MerchantID, _, loaded Set) (Set, error) {
		set, err := c.Get(ctx, id)
		reads <- read{set.Merchant.Value.DisplayName, err}
		set, err = c.Reload(ctx, id)
		reads <- read{set.Merchant.Value.DisplayName, err}
		return loaded, nil
	})
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	set, err := c.Reload(ctx, id)
	if err != nil || set.Merchant.Value.DisplayName != "first" {
		t.Fatalf("first load: %q, %v", set.Merchant.Value.DisplayName, err)
	}
	for range 2 {
		if r := <-reads; !errors.Is(r.err, ErrUnavailable) {
			t.Fatalf("a read during the first load got %q, %v; want unavailable", r.name, r.err)
		}
	}
	source.Put(id, Set{Merchant: Doc[Merchant]{Value: Merchant{DisplayName: "second"}}, HasMerchant: true})
	if set, err = c.Reload(ctx, id); err != nil || set.Merchant.Value.DisplayName != "second" {
		t.Fatalf("reload: %q, %v", set.Merchant.Value.DisplayName, err)
	}
	for range 2 {
		if r := <-reads; r.err != nil || r.name != "first" {
			t.Fatalf("a read during the reload got %q, %v; want the served set", r.name, r.err)
		}
	}
}

func TestDocumentKindsInConfigurationHistory(t *testing.T) {
	set := Set{
		HasMerchant: true, HasMessages: true,
		PSPs:              map[string]Doc[PSP]{"one": {}},
		Custodians:        map[string]Doc[Custodian]{"one": {}},
		TaxProviders:      map[string]Doc[TaxProvider]{"one": {}},
		ShippingProviders: map[string]Doc[ShippingProvider]{"one": {}},
	}
	kinds := map[string]billing.LogObjectType{
		MerchantDoc: billing.LogObjectMerchant, MessagesDoc: billing.LogObjectMessages,
		PSPDoc("one"): billing.LogObjectPSP, CustodianDoc("one"): billing.LogObjectCustodian,
		TaxProviderDoc("one"): billing.LogObjectTaxProvider, ShippingProviderDoc("one"): billing.LogObjectShippingProvider,
	}
	// Every document field needs a sample, including a kind introduced after this test.
	count := 0
	for field := range reflect.TypeFor[Set]().Fields() {
		typ := field.Type
		if typ.Kind() == reflect.Map {
			typ = typ.Elem()
		}
		if strings.HasPrefix(typ.Name(), "Doc[") {
			count++
		}
	}
	docs := set.Documents()
	if len(docs) != count {
		t.Fatalf("history represents %d of %d document kinds", len(docs), count)
	}
	query, err := os.ReadFile("../db/queries/merchant_config_changes.sql")
	if err != nil {
		t.Fatal(err)
	}
	baseline, err := postgresmigrations.FS.ReadDir(".")
	if err != nil {
		t.Fatal(err)
	}
	objectTypes := regexp.MustCompile(`object_type IN \(([^)]+)\)`)
	allowed := ""
	for _, migration := range baseline {
		body, err := postgresmigrations.FS.ReadFile(migration.Name())
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(body), "merchant_config_changes") {
			if match := objectTypes.FindSubmatch(body); match != nil {
				allowed = string(match[1])
			}
		}
	}
	match := objectTypes.FindStringSubmatch(string(query))
	if match == nil {
		t.Fatal("configuration history query has no object type filter")
	}
	filter := strings.Split(match[1], ", ")
	if len(filter) != count {
		t.Errorf("configuration history query selects %d of %d document kinds", len(filter), count)
	}
	for name := range docs {
		objectType := "'" + string(kinds[name]) + "'"
		if !slices.Contains(filter, objectType) || !slices.Contains(strings.Split(allowed, ", "), objectType) {
			t.Errorf("%s (%s) must appear in the reconstruction query and schema constraint", name, objectType)
		}
	}
}
