package nmi_test

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/config"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/destructive"
	"github.com/open-rails/openrails/internal/externalwrite"
	"github.com/open-rails/openrails/internal/integrations/nmi"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/nmimock"
)

type pacingAdmission struct{}

func (pacingAdmission) AdmitExternalWrite(context.Context, destructive.Spend, string, func(context.Context, *db.DB) error) error {
	return nil
}

func pacingSaleContext(t *testing.T, client *nmi.NMIClient) context.Context {
	t.Helper()
	mid, psp := client.AccountIdentity()
	ctx := externalwrite.WithChargeDispatch(db.WithPSPID(merchant.WithID(t.Context(), billing.MerchantID(mid)), psp))
	if err := externalwrite.AdmitCharge(ctx, pacingAdmission{}, destructive.Spend{MerchantID: mid, Class: destructive.Charge}, psp, "pacing_sale", nil); err != nil {
		t.Fatal(err)
	}
	return ctx
}

func pacedClient(t *testing.T, gateway *nmimock.Mock, merchant uuid.UUID) *nmi.NMIClient {
	t.Helper()
	client, err := nmi.NewAccountClient(slog.New(slog.DiscardHandler), merchant, uuid.New(), "gateway", &config.NMIProviderSettings{SecurityKey: "key", Environment: config.EnvironmentTest})
	if err != nil {
		t.Fatal(err)
	}
	// The loopback gateway's URL, served in process.
	client.LoopbackFixture = true
	client.V5BaseURL, client.DirectPostURL, client.QueryURL = "http://127.0.0.1:9/api/v5", "http://127.0.0.1:9/api/transact.php", "http://127.0.0.1:9/api/query.php"
	client.UseTransport(gateway.Transport())
	return client
}

func arrivals(gateway *nmimock.Mock, api string) []nmimock.Arrival {
	var out []nmimock.Arrival
	for _, a := range gateway.Arrivals() {
		if a.API == api {
			out = append(out, a)
		}
	}
	return out
}

// Every client of one account shares its pacing: reads from two clients at
// once are at most two in flight and a third of a second apart.
func TestAccountReadsArePaced(t *testing.T) {
	gateway := nmimock.NewUnstarted(nmimock.Options{})
	gateway.Intercept(func(r *http.Request) bool { return true }, func(_ *http.Request, serve func() *http.Response) (*http.Response, error) {
		time.Sleep(400 * time.Millisecond)
		return serve(), nil
	})
	merchant := uuid.New()
	clients := []*nmi.NMIClient{pacedClient(t, gateway, merchant), pacedClient(t, gateway, merchant)}
	var wg sync.WaitGroup
	errs := make(chan error, 6)
	for i := range 6 {
		wg.Go(func() { errs <- clients[i%2].ProbeCredentials(t.Context()) })
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatal(err)
		}
	}
	reads := arrivals(gateway, "query")
	if len(reads) != 6 {
		t.Fatalf("%d reads arrived", len(reads))
	}
	for i, a := range reads {
		if a.InFlight > 2 {
			t.Fatalf("read %d arrived with %d in flight", i, a.InFlight)
		}
		if i > 0 && a.At.Sub(reads[i-1].At) < time.Second/3-20*time.Millisecond {
			t.Fatalf("read %d arrived %s after the last", i, a.At.Sub(reads[i-1].At))
		}
	}
}

// A bootstrap's bulk reads yield: a live read made while they queue is sent
// at the account's next instant, ahead of every bulk read still waiting.
func TestBulkReadsYieldToLiveReads(t *testing.T) {
	gateway := nmimock.NewUnstarted(nmimock.Options{})
	client := pacedClient(t, gateway, uuid.New())
	var mu sync.Mutex
	var done []string
	finish := func(who string, err error) {
		if err != nil {
			t.Error(err)
		}
		mu.Lock()
		done = append(done, who)
		mu.Unlock()
	}
	var wg sync.WaitGroup
	for range 12 {
		wg.Go(func() { finish("bulk", client.ProbeCredentials(nmi.Bulk(t.Context()))) })
	}
	time.Sleep(450 * time.Millisecond)
	start := time.Now()
	finish("live", client.ProbeCredentials(t.Context()))
	if waited := time.Since(start); waited > 700*time.Millisecond {
		t.Fatalf("the live read waited %s behind the bulk reads", waited)
	}
	wg.Wait()
	mu.Lock()
	defer mu.Unlock()
	after := 0
	for i := len(done) - 1; i >= 0 && done[i] == "bulk"; i-- {
		after++
	}
	if after < 3 {
		t.Fatalf("bulk reads sent after the live read: %d of 12 (%v)", after, done)
	}
}

// A bootstrap's bulk reads go ten a second, up to four at once, until NMI
// first refuses the account for its rate limit; from then on they go at the
// steady read pace, one at a time.
func TestBulkReadsSlowAfterARefusal(t *testing.T) {
	gateway := nmimock.NewUnstarted(nmimock.Options{})
	gateway.Intercept(func(r *http.Request) bool { return true }, func(_ *http.Request, serve func() *http.Response) (*http.Response, error) {
		time.Sleep(250 * time.Millisecond)
		return serve(), nil
	})
	client := pacedClient(t, gateway, uuid.New())
	burst := func(n int) []nmimock.Arrival {
		mark := len(gateway.Arrivals())
		var wg sync.WaitGroup
		for range n {
			wg.Go(func() {
				if err := client.ProbeCredentials(nmi.Bulk(t.Context())); err != nil {
					t.Error(err)
				}
			})
		}
		wg.Wait()
		return gateway.Arrivals()[mark:]
	}

	fast := burst(8)
	most := 0
	for i, a := range fast {
		most = max(most, a.InFlight)
		if i > 0 && a.At.Sub(fast[i-1].At) < time.Second/10-20*time.Millisecond {
			t.Fatalf("bulk read %d arrived %s after the last", i, a.At.Sub(fast[i-1].At))
		}
	}
	if most < 2 || most > 4 {
		t.Fatalf("bulk reads in flight at most %d, not two to four", most)
	}
	if span := fast[len(fast)-1].At.Sub(fast[0].At); span >= 7*time.Second/3 {
		t.Fatalf("eight bulk reads took %s: not faster than the steady pace", span)
	}

	gateway.TooManyRequests(func(r *http.Request) bool { return strings.HasSuffix(r.URL.Path, "/query.php") }, 1, time.Second)
	refused := burst(1)
	if len(refused) != 2 || !refused[0].Fault {
		t.Fatalf("the refused read and its retry: %+v", refused)
	}

	slow := burst(5)
	for i, a := range slow {
		if a.InFlight > 1 {
			t.Fatalf("bulk read %d arrived with %d in flight after the refusal", i, a.InFlight)
		}
		if i > 0 && a.At.Sub(slow[i-1].At) < time.Second/3-20*time.Millisecond {
			t.Fatalf("bulk read %d arrived %s after the last, after the refusal", i, a.At.Sub(slow[i-1].At))
		}
	}
}

// A read that meets the account's backoff past the read wait is not held in
// process: it answers at once with the instant it may be sent, so its job
// can sleep until then.
func TestReadBackoffAnswersItsInstant(t *testing.T) {
	gateway := nmimock.NewUnstarted(nmimock.Options{})
	client := pacedClient(t, gateway, uuid.New())
	gateway.TooManyRequests(func(r *http.Request) bool { return strings.HasSuffix(r.URL.Path, "/query.php") }, 1, 10*time.Minute)
	start := time.Now()
	_, err := client.ReadSchedules(nmi.Bulk(t.Context()), []string{"1001"})
	var backoff *nmi.Backoff
	if !errors.As(err, &backoff) || !errors.Is(err, nmi.ErrRateLimited) {
		t.Fatalf("a read past its backoff answers its instant: %v", err)
	}
	if waited := time.Since(start); waited > 5*time.Second {
		t.Fatalf("the read waited %s in process", waited)
	}
	if backoff.Until.Before(start.Add(9 * time.Minute)) {
		t.Fatalf("the backoff ends at %s, not Retry-After's ten minutes", backoff.Until)
	}
}

// A sale NMI answers with its rate limit was not processed: never a decline,
// and the account waits before its next request.
func TestRateLimitedSaleIsNotDispatched(t *testing.T) {
	gateway := nmimock.NewUnstarted(nmimock.Options{})
	vault := gateway.AddVault(nmimock.Card{Brand: "visa", Last4: "4242"})
	client := pacedClient(t, gateway, uuid.New())
	gateway.RateLimitPayments(1)
	sale := nmi.SaleParams{CustomerVaultID: vault, Amount: 1000, Currency: "USD", OrderID: "order-1"}
	ctx := pacingSaleContext(t, client)
	_, err := client.RunSale(ctx, sale)
	var refusal *nmi.CustomerVaultError
	if !errors.Is(err, nmi.ErrNotDispatched) || !errors.Is(err, nmi.ErrRateLimited) || nmi.RequiresVerification(err) || errors.As(err, &refusal) {
		t.Fatalf("rate-limited sale: %v", err)
	}
	if len(gateway.Sales()) != 0 {
		t.Fatal("the gateway acted on a rate-limited sale")
	}
	if _, err := client.RunSale(ctx, sale); err != nil {
		t.Fatal(err)
	}
	sent := arrivals(gateway, "direct")
	if len(sent) != 2 || sent[1].At.Sub(sent[0].At) < time.Second {
		t.Fatalf("the next sale did not wait out the backoff: %+v", sent)
	}
}

func TestUnadmittedSaleNeverReachesGateway(t *testing.T) {
	gateway := nmimock.NewUnstarted(nmimock.Options{})
	vault := gateway.AddVault(nmimock.Card{Brand: "visa", Last4: "4242"})
	client := pacedClient(t, gateway, uuid.New())
	mid, psp := client.AccountIdentity()
	ctx := db.WithPSPID(merchant.WithID(t.Context(), billing.MerchantID(mid)), psp)
	_, err := client.RunSale(ctx, nmi.SaleParams{CustomerVaultID: vault, Amount: 1000, Currency: "USD", OrderID: "unadmitted"})
	if !errors.Is(err, nmi.ErrNotDispatched) || !errors.Is(err, externalwrite.ErrChargeNotAdmitted) || len(arrivals(gateway, "direct")) != 0 {
		t.Fatalf("unadmitted sale reached the gateway: %v", err)
	}
}

// A read answered 429 waits the Retry-After it names, then resumes.
func TestTooManyRequestsHonoursRetryAfter(t *testing.T) {
	gateway := nmimock.NewUnstarted(nmimock.Options{})
	client := pacedClient(t, gateway, uuid.New())
	gateway.TooManyRequests(func(r *http.Request) bool { return strings.HasSuffix(r.URL.Path, "/query.php") }, 1, 2*time.Second)
	if err := client.ProbeCredentials(t.Context()); err != nil {
		t.Fatal(err)
	}
	reads := arrivals(gateway, "query")
	if len(reads) != 2 || reads[1].At.Sub(reads[0].At) < 2*time.Second {
		t.Fatalf("the read did not wait out Retry-After: %+v", reads)
	}
}

// A write reserves the account's next instant ahead of reads waiting for an
// idle schedule.
func TestWritesGoBeforeWaitingReads(t *testing.T) {
	gateway := nmimock.NewUnstarted(nmimock.Options{})
	vault := gateway.AddVault(nmimock.Card{Brand: "visa", Last4: "4242"})
	merchant := uuid.New()
	reader, writer := pacedClient(t, gateway, merchant), pacedClient(t, gateway, merchant)
	gateway.TooManyRequests(func(r *http.Request) bool { return strings.HasSuffix(r.URL.Path, "/query.php") }, 1, time.Second)
	var wg sync.WaitGroup
	wg.Go(func() {
		if err := reader.ProbeCredentials(t.Context()); err != nil {
			t.Error(err)
		}
	})
	// The read's 429 shuts the schedule for a second; the sale asked during
	// it is sent when it opens, before the read's retry.
	for len(arrivals(gateway, "query")) == 0 {
		time.Sleep(5 * time.Millisecond)
	}
	time.Sleep(100 * time.Millisecond)
	if _, err := writer.RunSale(pacingSaleContext(t, writer), nmi.SaleParams{CustomerVaultID: vault, Amount: 1000, Currency: "USD", OrderID: "order-1"}); err != nil {
		t.Fatal(err)
	}
	wg.Wait()
	all := gateway.Arrivals()
	if len(all) != 3 || all[1].API != "direct" || all[2].API != "query" {
		t.Fatalf("arrivals: %+v", all)
	}
}
