package merchantdocs

import (
	"context"
	"errors"
	"log/slog"
	"runtime"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/google/uuid"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/logx"
)

func TestReloadTimesOutWhileItsLoadStillLands(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		source := NewFileSource()
		id := billing.MerchantID(uuid.New())
		source.Put(id, Set{Merchant: Doc[Merchant]{Value: Merchant{DisplayName: "old"}}, HasMerchant: true})
		c := NewCache(slog.New(slog.DiscardHandler), source)
		defer c.Close()
		if _, err := c.Get(t.Context(), id); err != nil {
			t.Fatal(err)
		}
		source.Put(id, Set{Merchant: Doc[Merchant]{Value: Merchant{DisplayName: "new"}}, HasMerchant: true})
		release := make(chan struct{})
		c.SetSync(func(ctx context.Context, _ billing.MerchantID, _, loaded Set) (Set, error) {
			select {
			case <-release:
				return loaded, nil
			case <-ctx.Done():
				return Set{}, ctx.Err()
			}
		})
		started := time.Now()
		if _, err := c.Reload(t.Context(), id); !errors.Is(err, ErrUnavailable) {
			t.Fatalf("Reload = %v, want ErrUnavailable", err)
		}
		if elapsed := time.Since(started); elapsed != writeTimeout {
			t.Fatalf("Reload waited %s, want %s", elapsed, writeTimeout)
		}
		if set, err := c.Get(t.Context(), id); err != nil || set.Merchant.Value.DisplayName != "old" {
			t.Fatalf("the cached configuration must stay readable: %+v, %v", set, err)
		}
		ctx, cancel := context.WithTimeout(t.Context(), time.Second)
		defer cancel()
		if _, err := c.Reload(ctx, id); !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("Reload = %v, want the caller's deadline", err)
		}
		ctx, cancel = context.WithCancel(t.Context())
		cancel()
		if _, err := c.Reload(ctx, id); !errors.Is(err, context.Canceled) {
			t.Fatalf("Reload = %v, want the caller's cancellation", err)
		}
		close(release)
		if err := c.Settled(t.Context(), id); err != nil {
			t.Fatal(err)
		}
		if set, err := c.Get(t.Context(), id); err != nil || set.Merchant.Value.DisplayName != "new" {
			t.Fatalf("the load must still land: %+v, %v", set, err)
		}
	})
}

type stalledWriteSource struct{ *FileSource }

func (s *stalledWriteSource) Writable() bool { return true }

func (s *stalledWriteSource) PutMerchant(ctx context.Context, _ billing.MerchantID, _ Merchant, _ int64) (Doc[Merchant], error) {
	<-ctx.Done()
	return Doc[Merchant]{}, ctx.Err()
}

func TestWriteBoundAndCallerCancellation(t *testing.T) {
	for _, caller := range []string{"write-bound", "deadline", "canceled"} {
		t.Run(caller, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				c := NewCache(slog.New(slog.DiscardHandler), &stalledWriteSource{NewFileSource()})
				defer c.Close()
				ctx := t.Context()
				want, elapsed := ErrUnavailable, writeTimeout
				switch caller {
				case "deadline":
					var cancel context.CancelFunc
					ctx, cancel = context.WithTimeout(ctx, time.Second)
					defer cancel()
					want, elapsed = context.DeadlineExceeded, time.Second
				case "canceled":
					var cancel context.CancelFunc
					ctx, cancel = context.WithCancel(ctx)
					defer cancel()
					time.AfterFunc(time.Second, cancel)
					want, elapsed = context.Canceled, time.Second
				}
				id := billing.MerchantID(uuid.New())
				started := time.Now()
				if _, err := c.PutMerchant(ctx, id, Merchant{}, 0); !errors.Is(err, want) {
					t.Fatalf("PutMerchant = %v, want %v", err, want)
				}
				if took := time.Since(started); took != elapsed {
					t.Fatalf("PutMerchant waited %s, want %s", took, elapsed)
				}
			})
		})
	}
}

type countingSource struct {
	*FileSource
	loads atomic.Int64
}

func (s *countingSource) Load(ctx context.Context, id billing.MerchantID) (Set, error) {
	s.loads.Add(1)
	return s.FileSource.Load(ctx, id)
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
