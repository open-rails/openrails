package nmi

import (
	"bytes"
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/open-rails/openrails/internal/config"
	"github.com/open-rails/openrails/internal/nmimock"
)

func testBulkClient(t *testing.T, gateway *nmimock.Mock) *NMIClient {
	t.Helper()
	client, err := NewAccountClient(slog.New(slog.DiscardHandler), uuid.New(), uuid.New(), "gateway", &config.NMIProviderSettings{
		SecurityKey: "key",
		Environment: config.EnvironmentTest,
	})
	if err != nil {
		t.Fatal(err)
	}
	client.LoopbackFixture = true
	client.V5BaseURL = "http://127.0.0.1:9/api/v5"
	client.DirectPostURL = "http://127.0.0.1:9/api/transact.php"
	client.QueryURL = "http://127.0.0.1:9/api/query.php"
	client.UseTransport(gateway.Transport())
	return client
}

func TestQueryRequestUsesLongerTimeoutAndRespectsShorterCallerDeadline(t *testing.T) {
	gateway := nmimock.NewUnstarted(nmimock.Options{})
	vault := gateway.AddVault(nmimock.Card{Brand: "visa", Last4: "4242"})
	sched := gateway.AddSchedule(nmimock.Schedule{Vault: vault, Plan: "monthly", Amount: "10.00", Days: 30})
	client := testBulkClient(t, gateway)

	var mu sync.Mutex
	var queryRemaining, v5Remaining, shortQueryRemaining time.Duration
	gateway.Intercept(func(*http.Request) bool { return true }, func(r *http.Request, serve func() *http.Response) (*http.Response, error) {
		dl, ok := r.Context().Deadline()
		if !ok {
			t.Errorf("request %s had no deadline", r.URL.Path)
		}
		rem := time.Until(dl)
		mu.Lock()
		switch {
		case strings.HasSuffix(r.URL.Path, "/query.php") && queryRemaining == 0:
			queryRemaining = rem
		case strings.HasSuffix(r.URL.Path, "/query.php"):
			shortQueryRemaining = rem
		case strings.Contains(r.URL.Path, "/subscriptions/"):
			v5Remaining = rem
		}
		mu.Unlock()
		return serve(), nil
	})

	if _, err := client.ReadSchedules(Bulk(t.Context()), []string{sched}); err != nil {
		t.Fatal(err)
	}
	if _, _, err := client.GetSubscription(Bulk(t.Context()), sched); err != nil {
		t.Fatal(err)
	}
	shortCtx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	if err := client.ProbeCredentials(shortCtx); err != nil {
		t.Fatal(err)
	}

	if queryRemaining < 50*time.Second || queryRemaining > 61*time.Second {
		t.Fatalf("query.php timeout = %s, want ~%s", queryRemaining, nmiQueryTimeout)
	}
	if v5Remaining < 5*time.Second || v5Remaining > 11*time.Second {
		t.Fatalf("v5 GET timeout = %s, want ~%s", v5Remaining, nmiReadTimeout)
	}
	if shortQueryRemaining > 16*time.Second {
		t.Fatalf("short caller deadline was not respected: remaining %s", shortQueryRemaining)
	}
}

func TestPageTransactionsCachesTerminalPartialPageAndSkipsNothingOnShrink(t *testing.T) {
	t.Run("caches_terminal_partial_page", func(t *testing.T) {
		at := time.Date(2026, 11, 1, 10, 0, 0, 0, time.UTC)
		gateway := nmimock.NewUnstarted(nmimock.Options{Clock: func() time.Time { return at.Add(time.Hour) }})
		vault := gateway.AddVault(nmimock.Card{Brand: "visa", Last4: "4242"})
		const total = 4*QueryPageLimit + 500
		for range total {
			gateway.AddSale(nmimock.Sale{Vault: vault, Amount: "1.00", At: at})
		}

		var mu sync.Mutex
		pageCounts := map[string]int{}
		gateway.Intercept(func(r *http.Request) bool {
			return strings.HasSuffix(r.URL.Path, "/query.php")
		}, func(r *http.Request, serve func() *http.Response) (*http.Response, error) {
			body, _ := io.ReadAll(r.Body)
			r.Body = io.NopCloser(bytes.NewReader(body))
			form, _ := url.ParseQuery(string(body))
			mu.Lock()
			pageCounts[form.Get("page_number")]++
			mu.Unlock()
			return serve(), nil
		})

		client := testBulkClient(t, gateway)
		filter := QueryFilter{
			StartDate: at.Add(-time.Minute).Format(QueryTimeFormat),
			EndDate:   at.Add(time.Minute).Format(QueryTimeFormat),
		}
		seen := map[string]bool{}
		if err := client.PageTransactions(Bulk(t.Context()), filter, time.Time{}, func(page []QueryTransaction) error {
			for _, txn := range page {
				seen[txn.TransactionID] = true
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		if len(seen) != total {
			t.Fatalf("read %d transactions, want %d", len(seen), total)
		}
		if pageCounts["4"] != 1 {
			t.Fatalf("terminal partial page 4 fetched %d times, want 1 (counts=%v)", pageCounts["4"], pageCounts)
		}
		if pageCounts["3"] != 1 {
			t.Fatalf("interior page 3 fetched %d times, want 1 (counts=%v)", pageCounts["3"], pageCounts)
		}
	})

	t.Run("shrinking_window_between_probe_and_backward_pass_skips_nothing", func(t *testing.T) {
		at := time.Date(2026, 11, 1, 10, 0, 0, 0, time.UTC)
		gateway := nmimock.NewUnstarted(nmimock.Options{Clock: func() time.Time { return at.Add(time.Hour) }})
		vault := gateway.AddVault(nmimock.Card{Brand: "visa", Last4: "4242"})
		const total = 4*QueryPageLimit + 500
		sales := make([]string, 0, total)
		for range total {
			sales = append(sales, gateway.AddSale(nmimock.Sale{Vault: vault, Amount: "1.00", At: at}).TransactionID)
		}

		// After lastPage probes pages 0, 1, 2, 4, settle sales[0] just before
		// the backward pass fetches page 3 so sales[3000] shifts from page 3
		// onto page 2. Re-reading pages 2, 1, 0 fresh must deliver sales[3000].
		var settled sync.Once
		gateway.Intercept(func(r *http.Request) bool {
			if !strings.HasSuffix(r.URL.Path, "/query.php") {
				return false
			}
			body, _ := io.ReadAll(r.Body)
			r.Body = io.NopCloser(bytes.NewReader(body))
			form, _ := url.ParseQuery(string(body))
			return form.Get("page_number") == "3"
		}, func(_ *http.Request, serve func() *http.Response) (*http.Response, error) {
			settled.Do(func() { gateway.Settle(sales[0]) })
			return serve(), nil
		})

		client := testBulkClient(t, gateway)
		filter := QueryFilter{
			StartDate: at.Add(-time.Minute).Format(QueryTimeFormat),
			EndDate:   at.Add(time.Minute).Format(QueryTimeFormat),
		}
		seen := map[string]bool{}
		if err := client.PageTransactions(Bulk(t.Context()), filter, time.Time{}, func(page []QueryTransaction) error {
			for _, txn := range page {
				seen[txn.TransactionID] = true
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		for i, id := range sales[1:] {
			if !seen[id] {
				t.Fatalf("surviving sale[%d] (%s) was skipped when window shrank mid-pagination", i+1, id)
			}
		}
	})
}

func TestScheduleTransactionsStopsOnRepeatedPage(t *testing.T) {
	at := time.Date(2026, 11, 1, 10, 0, 0, 0, time.UTC)
	gateway := nmimock.NewUnstarted(nmimock.Options{Clock: func() time.Time { return at.Add(time.Hour) }})
	client := testBulkClient(t, gateway)

	var b strings.Builder
	b.WriteString(`<?xml version="1.0" encoding="UTF-8"?><nm_response>`)
	for i := range QueryPageLimit {
		b.WriteString(`<transaction><transaction_id>txn-repeat-` + strconv.Itoa(i) + `</transaction_id><currency>USD</currency></transaction>`)
	}
	b.WriteString(`</nm_response>`)
	body := b.String()

	var requests atomic.Int32
	gateway.Intercept(func(r *http.Request) bool {
		return strings.HasSuffix(r.URL.Path, "/query.php")
	}, func(r *http.Request, _ func() *http.Response) (*http.Response, error) {
		requests.Add(1)
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": {"text/xml"}},
			Body:       io.NopCloser(strings.NewReader(body)),
			Request:    r,
		}, nil
	})

	_, err := client.ScheduleTransactions(Bulk(t.Context()), []string{"sched-1"}, at)
	if err == nil || !strings.Contains(err.Error(), "repeated page") {
		t.Fatalf("expected repeated page error, got %v", err)
	}
	if got := requests.Load(); got != 2 {
		t.Fatalf("expected pagination to abort on 2nd request, made %d requests", got)
	}
}

func TestScheduleTransactionsEnforcesMaxPagesCap(t *testing.T) {
	at := time.Date(2026, 11, 1, 10, 0, 0, 0, time.UTC)
	gateway := nmimock.NewUnstarted(nmimock.Options{Clock: func() time.Time { return at.Add(time.Hour) }})
	client := testBulkClient(t, gateway)
	// Bypass bulk spacing sleep in this cap test by driving the client's
	// pacer clock forward by bulkSpacing on every call.
	var offset atomic.Int64
	clockFn := func() time.Time {
		return time.Now().Add(time.Duration(offset.Add(int64(2 * bulkSpacing))))
	}
	client.pacer().clock.Store(&clockFn)

	var tail strings.Builder
	for i := 1; i < QueryPageLimit; i++ {
		tail.WriteString(`<transaction><transaction_id>txn-fill-` + strconv.Itoa(i) + `</transaction_id><currency>USD</currency></transaction>`)
	}
	tailXML := tail.String()

	var requests atomic.Int32
	gateway.Intercept(func(r *http.Request) bool {
		return strings.HasSuffix(r.URL.Path, "/query.php")
	}, func(r *http.Request, _ func() *http.Response) (*http.Response, error) {
		body, _ := io.ReadAll(r.Body)
		form, _ := url.ParseQuery(string(body))
		if form.Get("result_order") != "standard" {
			t.Errorf("expected result_order=standard, got %q", form.Get("result_order"))
		}
		n := requests.Add(1)
		xmlBody := `<?xml version="1.0" encoding="UTF-8"?><nm_response><transaction><transaction_id>txn-page-` +
			strconv.Itoa(int(n)) + `</transaction_id><currency>USD</currency></transaction>` + tailXML + `</nm_response>`
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": {"text/xml"}},
			Body:       io.NopCloser(strings.NewReader(xmlBody)),
			Request:    r,
		}, nil
	})

	_, err := client.ScheduleTransactions(Bulk(t.Context()), []string{"sched-1"}, at)
	if err == nil || !strings.Contains(err.Error(), "exceeded") {
		t.Fatalf("expected maxScheduleTransactionPages error, got %v", err)
	}
	if got := requests.Load(); got != maxScheduleTransactionPages {
		t.Fatalf("expected exactly %d requests before cap, got %d", maxScheduleTransactionPages, got)
	}
}

func TestReadCycleTransactionsBoundsZeroSince(t *testing.T) {
	gateway := nmimock.NewUnstarted(nmimock.Options{})
	client := testBulkClient(t, gateway)

	var startDate string
	gateway.Intercept(func(r *http.Request) bool {
		return strings.HasSuffix(r.URL.Path, "/query.php")
	}, func(r *http.Request, serve func() *http.Response) (*http.Response, error) {
		body, _ := io.ReadAll(r.Body)
		r.Body = io.NopCloser(bytes.NewReader(body))
		form, _ := url.ParseQuery(string(body))
		startDate = form.Get("start_date")
		return serve(), nil
	})

	if _, err := client.ReadCycleTransactions(Bulk(t.Context()), CycleScope{OrderIDs: []string{"order-1"}}, time.Time{}); err != nil {
		t.Fatal(err)
	}
	if startDate == "" {
		t.Fatal("expected start_date floor when since is zero")
	}
	parsed, err := time.ParseInLocation(QueryTimeFormat, startDate, time.UTC)
	if err != nil {
		t.Fatalf("unparseable start_date %q: %v", startDate, err)
	}
	want := time.Now().UTC().Add(-defaultCycleLookback)
	if diff := parsed.Sub(want); diff < -time.Minute || diff > time.Minute {
		t.Fatalf("start_date = %s, want ~%s", parsed, want)
	}
}

func TestReadRefundTransactionsNarrowsByVaultOrOrder(t *testing.T) {
	at := time.Date(2026, 11, 1, 10, 0, 0, 0, time.UTC)
	gateway := nmimock.NewUnstarted(nmimock.Options{Clock: func() time.Time { return at.Add(2 * time.Hour) }})
	vault := gateway.AddVault(nmimock.Card{Brand: "visa", Last4: "4242"})
	sale := gateway.AddSale(nmimock.Sale{Vault: vault, OrderID: "ord-123", Amount: "10.00", At: at})
	refundID := gateway.Refund(sale.TransactionID, 1000)
	client := testBulkClient(t, gateway)

	var forms []url.Values
	gateway.Intercept(func(r *http.Request) bool {
		return strings.HasSuffix(r.URL.Path, "/query.php")
	}, func(r *http.Request, serve func() *http.Response) (*http.Response, error) {
		body, _ := io.ReadAll(r.Body)
		r.Body = io.NopCloser(bytes.NewReader(body))
		form, _ := url.ParseQuery(string(body))
		forms = append(forms, form)
		return serve(), nil
	})

	// Vault fast-path hit: returns after only the scoped query (never scans unfiltered).
	ids, err := client.ReadRefundTransactions(Bulk(t.Context()), sale.TransactionID, at.Add(-time.Minute), RefundScope{CustomerVaultID: vault, OrderID: "ord-123"})
	if err != nil || len(ids) != 1 || ids[0] != refundID {
		t.Fatalf("vault-scoped refund read: ids=%v err=%v", ids, err)
	}
	if len(forms) == 0 {
		t.Fatal("expected at least one scoped query")
	}
	for _, f := range forms {
		if f.Get("action_type") != "refund" || f.Get("customer_vault_id") != vault || f.Get("order_id") != "" {
			t.Fatalf("unexpected vault-scoped form: %v", f)
		}
	}

	// Order fast-path hit when vault is absent.
	forms = nil
	ids, err = client.ReadRefundTransactions(Bulk(t.Context()), sale.TransactionID, at.Add(-time.Minute), RefundScope{OrderID: "ord-123"})
	if err != nil || len(ids) != 1 || ids[0] != refundID {
		t.Fatalf("order-scoped refund read: ids=%v err=%v", ids, err)
	}
	for _, f := range forms {
		if f.Get("action_type") != "refund" || f.Get("order_id") != "ord-123" || f.Get("customer_vault_id") != "" {
			t.Fatalf("unexpected order-scoped form: %v", f)
		}
	}

	// Scoped miss falls back to unfiltered search so portal/manual refunds with
	// a mismatched order_id or missing/deleted vault are never missed.
	forms = nil
	ids, err = client.ReadRefundTransactions(Bulk(t.Context()), sale.TransactionID, at.Add(-time.Minute), RefundScope{CustomerVaultID: "deleted-vault", OrderID: "different-order"})
	if err != nil || len(ids) != 1 || ids[0] != refundID {
		t.Fatalf("scoped miss must fall back to unfiltered refund read: ids=%v err=%v", ids, err)
	}
	sawScoped, sawUnfiltered := false, false
	for _, f := range forms {
		if f.Get("action_type") != "refund" {
			t.Fatalf("expected action_type=refund, got %v", f)
		}
		if f.Get("customer_vault_id") == "deleted-vault" {
			sawScoped = true
		} else if f.Get("customer_vault_id") == "" && f.Get("order_id") == "" {
			sawUnfiltered = true
		}
	}
	if !sawScoped || !sawUnfiltered {
		t.Fatalf("expected scoped query followed by unfiltered fallback, saw forms=%v", forms)
	}

	// Falls back directly to unfiltered when neither vault nor order_id exists.
	forms = nil
	ids, err = client.ReadRefundTransactions(Bulk(t.Context()), sale.TransactionID, at.Add(-time.Minute))
	if err != nil || len(ids) != 1 || ids[0] != refundID {
		t.Fatalf("unfiltered refund read: ids=%v err=%v", ids, err)
	}
	for _, f := range forms {
		if f.Get("action_type") != "refund" || f.Get("customer_vault_id") != "" || f.Get("order_id") != "" {
			t.Fatalf("unexpected unfiltered form: %v", f)
		}
	}
}

func TestBulkThrottleDecaysAfterCooldown(t *testing.T) {
	gateway := nmimock.NewUnstarted(nmimock.Options{})
	gateway.Intercept(func(*http.Request) bool { return true }, func(_ *http.Request, serve func() *http.Response) (*http.Response, error) {
		time.Sleep(250 * time.Millisecond)
		return serve(), nil
	})
	client := testBulkClient(t, gateway)

	var offset atomic.Int64
	clockFn := func() time.Time { return time.Now().Add(time.Duration(offset.Load())) }
	pace := client.pacer()
	pace.clock.Store(&clockFn)

	burst := func(n int) []nmimock.Arrival {
		mark := len(gateway.Arrivals())
		var wg sync.WaitGroup
		for range n {
			wg.Go(func() {
				if err := client.ProbeCredentials(Bulk(t.Context())); err != nil {
					t.Error(err)
				}
			})
		}
		wg.Wait()
		return gateway.Arrivals()[mark:]
	}

	// Trigger a 429 refusal so bulk throttling engages.
	gateway.TooManyRequests(func(r *http.Request) bool { return strings.HasSuffix(r.URL.Path, "/query.php") }, 1, time.Second)
	_ = burst(1)
	if !pace.isThrottled() {
		t.Fatal("expected pacer to be throttled immediately after 429")
	}

	slow := burst(4)
	for i, a := range slow {
		if a.InFlight > 1 {
			t.Fatalf("throttled bulk read %d had %d in flight, want <= 1", i, a.InFlight)
		}
		if i > 0 && a.At.Sub(slow[i-1].At) < readSpacing-20*time.Millisecond {
			t.Fatalf("throttled bulk read %d arrived %s after prior, want >= %s", i, a.At.Sub(slow[i-1].At), readSpacing)
		}
	}

	// Advance past the cooldown window; bulk concurrency and pace must recover.
	offset.Add(int64(throttleCooldown + time.Minute))
	if pace.isThrottled() {
		t.Fatal("expected throttle latch to decay after cooldown")
	}

	recovered := burst(8)
	most := 0
	for _, a := range recovered {
		most = max(most, a.InFlight)
	}
	if most < 2 || most > bulkInFlight {
		t.Fatalf("recovered bulk reads in flight at most %d, want 2..%d", most, bulkInFlight)
	}
	if span := recovered[len(recovered)-1].At.Sub(recovered[0].At); span >= 7*readSpacing {
		t.Fatalf("recovered 8 bulk reads took %s, not faster than steady pace", span)
	}
}
