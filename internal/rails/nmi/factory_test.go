package nmi

import (
	"log/slog"
	"net/http"
	"sync"
	"testing"

	"github.com/google/uuid"

	"github.com/open-rails/openrails/billing"
	nmiint "github.com/open-rails/openrails/internal/integrations/nmi"
	"github.com/open-rails/openrails/internal/merchants"
)

func TestNMIFactoryReusesSharedTransportAcrossCalls(t *testing.T) {
	factory := &NMIFactory{Log: slog.New(slog.DiscardHandler)}
	mid := billing.MerchantID(uuid.New())
	scopeA := merchants.PSPScope{
		ID:          uuid.New(),
		Key:         "nmi-a",
		Rail:        "nmi",
		Environment: "test",
		AccountID:   "gw_a",
		Declared:    true,
	}
	scopeB := merchants.PSPScope{
		ID:          uuid.New(),
		Key:         "nmi-b",
		Rail:        "nmi",
		Environment: "test",
		AccountID:   "gw_b",
		Declared:    true,
	}

	c1, err := factory.ClientFor(t.Context(), mid, scopeA, &billing.NMIPSP{
		SecurityKey: "key-v1",
		Environment: billing.EnvironmentTest,
	})
	if err != nil {
		t.Fatal(err)
	}
	c2, err := factory.ClientFor(t.Context(), mid, scopeB, &billing.NMIPSP{
		SecurityKey: "key-v2",
		Environment: billing.EnvironmentTest,
	})
	if err != nil {
		t.Fatal(err)
	}

	tr1, ok := c1.Transport().(*http.Transport)
	if !ok || tr1 == nil {
		t.Fatalf("c1.Transport() = %T, want non-nil *http.Transport", c1.Transport())
	}
	tr2, ok := c2.Transport().(*http.Transport)
	if !ok || tr2 != tr1 {
		t.Fatalf("expected shared *http.Transport across ClientFor calls: got %p vs %p", tr1, tr2)
	}
	// Credentials remain uncached per call.
	if c1.SecurityKey != "key-v1" || c2.SecurityKey != "key-v2" {
		t.Fatalf("credentials were not kept per client: %q vs %q", c1.SecurityKey, c2.SecurityKey)
	}

	// Concurrent Wire/ClientFor calls also converge on the single transport.
	var wg sync.WaitGroup
	errs := make(chan error, 16)
	for range 16 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			c, err := factory.ClientFor(t.Context(), mid, scopeA, &billing.NMIPSP{
				SecurityKey: "key-concurrent",
				Environment: billing.EnvironmentTest,
			})
			if err != nil {
				errs <- err
				return
			}
			if c.Transport() != tr1 {
				t.Errorf("concurrent client got transport %p, want %p", c.Transport(), tr1)
			}
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatal(err)
	}

	// A separate factory with no explicit Transport gets its own shared transport.
	other := &NMIFactory{Log: slog.New(slog.DiscardHandler)}
	c3, err := other.ClientFor(t.Context(), mid, scopeA, &billing.NMIPSP{
		SecurityKey: "key-other",
		Environment: billing.EnvironmentTest,
	})
	if err != nil {
		t.Fatal(err)
	}
	if c3.Transport() == tr1 {
		t.Fatal("distinct NMIFactory instances unexpectedly shared a transport")
	}

	// Direct NewAccountClient falls back to nmiint.DefaultTransport rather than allocating per call.
	d1, err := nmiint.NewAccountClient(slog.New(slog.DiscardHandler), mid.UUID(), scopeA.ID, "gw_a", &billing.NMIPSP{
		SecurityKey: "key-d1",
		Environment: billing.EnvironmentTest,
	})
	if err != nil {
		t.Fatal(err)
	}
	d2, err := nmiint.NewAccountClient(slog.New(slog.DiscardHandler), mid.UUID(), scopeB.ID, "gw_b", &billing.NMIPSP{
		SecurityKey: "key-d2",
		Environment: billing.EnvironmentTest,
	})
	if err != nil {
		t.Fatal(err)
	}
	if d1.Transport() != nmiint.DefaultTransport() || d2.Transport() != nmiint.DefaultTransport() {
		t.Fatalf("NewAccountClient transports = %p / %p, want DefaultTransport %p", d1.Transport(), d2.Transport(), nmiint.DefaultTransport())
	}

	// NMIArmer without an explicit Factory reuses its lazily constructed default factory.
	armer := &NMIArmer{Log: slog.New(slog.DiscardHandler)}
	firstFactory := armer.factory()
	secondFactory := armer.factory()
	if firstFactory != secondFactory {
		t.Fatal("NMIArmer.factory() allocated a new factory per call")
	}
}
