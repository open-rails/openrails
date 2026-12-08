package nmi

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/open-rails/openrails/internal/config"
	"github.com/open-rails/openrails/internal/nmimock"
)

func seedMockSchedules(gateway *nmimock.Mock, n int, at time.Time) []string {
	ids := make([]string, 0, n)
	for range n {
		vault := gateway.AddVault(nmimock.Card{Brand: "visa", Last4: "4242"})
		sched := gateway.AddSchedule(nmimock.Schedule{
			Vault:       vault,
			Plan:        "monthly",
			Amount:      "10.00",
			Days:        30,
			Created:     at,
			NextBilling: at.Add(30 * 24 * time.Hour),
		})
		ids = append(ids, sched)
	}
	return ids
}

func TestListSubscriptionsPageDefaultsAndCapsPerPageAt50(t *testing.T) {
	at := time.Date(2026, 11, 15, 12, 0, 0, 0, time.UTC)
	gateway := nmimock.NewUnstarted(nmimock.Options{Clock: func() time.Time { return at }})
	seedMockSchedules(gateway, 60, at)
	client := testBulkClient(t, gateway)

	var mu sync.Mutex
	var subPerPages, custPerPages []string
	gateway.Intercept(func(r *http.Request) bool {
		return r.URL.Path == "/api/v5/subscriptions" || r.URL.Path == "/api/v5/customers"
	}, func(r *http.Request, serve func() *http.Response) (*http.Response, error) {
		mu.Lock()
		if r.URL.Path == "/api/v5/subscriptions" {
			subPerPages = append(subPerPages, r.URL.Query().Get("per_page"))
		} else {
			custPerPages = append(custPerPages, r.URL.Query().Get("per_page"))
		}
		mu.Unlock()
		return serve(), nil
	})

	// 0 defaults to 50, 100 is capped at 50, 25 passes through verbatim.
	if _, err := client.ListSubscriptionsPage(t.Context(), "", 0); err != nil {
		t.Fatal(err)
	}
	if _, err := client.ListSubscriptionsPage(t.Context(), "", 100); err != nil {
		t.Fatal(err)
	}
	if _, err := client.ListSubscriptionsPage(t.Context(), "", 25); err != nil {
		t.Fatal(err)
	}
	// Customers endpoint stays at 100.
	if _, err := client.ListCustomersPage(t.Context(), "", 100, ""); err != nil {
		t.Fatal(err)
	}

	wantSubs := []string{"50", "50", "25"}
	if strings.Join(subPerPages, ",") != strings.Join(wantSubs, ",") {
		t.Fatalf("subscriptions per_page = %v, want %v", subPerPages, wantSubs)
	}
	wantCusts := []string{"100"}
	if strings.Join(custPerPages, ",") != strings.Join(wantCusts, ",") {
		t.Fatalf("customers per_page = %v, want %v", custPerPages, wantCusts)
	}
}

func TestV5ListTimeoutUsesBulkBoundForBulkAndKeepsSingleReadFast(t *testing.T) {
	if nmiBulkListTimeout != 60*time.Second {
		t.Fatalf("nmiBulkListTimeout = %s, want 60s", nmiBulkListTimeout)
	}
	if nmiClientBackstopTimeout <= nmiBulkListTimeout || nmiClientBackstopTimeout <= nmiQueryTimeout {
		t.Fatalf("nmiClientBackstopTimeout (%s) must be strictly greater than nmiBulkListTimeout (%s) and nmiQueryTimeout (%s)",
			nmiClientBackstopTimeout, nmiBulkListTimeout, nmiQueryTimeout)
	}

	// Verify production client construction sets backstop > bulk/query timeouts
	// and configures an explicit DialContext on its custom http.Transport.
	realClient, err := newClient(slog.New(slog.DiscardHandler), "gateway", &config.NMIProviderSettings{
		SecurityKey: "test-key",
		Environment: config.EnvironmentTest,
	})
	if err != nil {
		t.Fatal(err)
	}
	if realClient.httpClient.Timeout != nmiClientBackstopTimeout {
		t.Fatalf("httpClient.Timeout = %s, want %s", realClient.httpClient.Timeout, nmiClientBackstopTimeout)
	}
	tr, ok := realClient.httpClient.Transport.(*http.Transport)
	if !ok || tr.DialContext == nil || !tr.ForceAttemptHTTP2 {
		t.Fatalf("httpClient.Transport must be *http.Transport with explicit DialContext and ForceAttemptHTTP2=true")
	}

	bare := &NMIClient{}
	bare.UseTransport(tr)
	if bare.httpClient.Timeout != nmiClientBackstopTimeout {
		t.Fatalf("UseTransport httpClient.Timeout = %s, want %s", bare.httpClient.Timeout, nmiClientBackstopTimeout)
	}

	at := time.Date(2026, 11, 15, 12, 0, 0, 0, time.UTC)
	gateway := nmimock.NewUnstarted(nmimock.Options{Clock: func() time.Time { return at }})
	gateway.AddPlan(nmimock.Plan{ID: "monthly", Name: "Monthly", Amount: "10.00", Days: 30})
	ids := seedMockSchedules(gateway, 5, at)
	client := testBulkClient(t, gateway)

	var mu sync.Mutex
	var got []time.Duration
	gateway.Intercept(func(r *http.Request) bool {
		return strings.HasPrefix(r.URL.Path, "/api/v5/subscriptions") || r.URL.Path == "/api/v5/plans"
	}, func(r *http.Request, serve func() *http.Response) (*http.Response, error) {
		dl, ok := r.Context().Deadline()
		if !ok {
			t.Errorf("request %s had no deadline", r.URL.Path)
		}
		mu.Lock()
		got = append(got, time.Until(dl))
		mu.Unlock()
		return serve(), nil
	})

	// 0: single-item read under Bulk stays at nmiReadTimeout (10s).
	if _, _, err := client.GetSubscription(Bulk(t.Context()), ids[0]); err != nil {
		t.Fatal(err)
	}
	// 1: non-bulk list read uses nmiReadTimeout (10s).
	if _, err := client.ListSubscriptionsPage(t.Context(), "", DefaultV5SubscriptionPageLimit); err != nil {
		t.Fatal(err)
	}
	// 2: bulk list read gets nmiBulkListTimeout (60s).
	if _, err := client.ListSubscriptionsPage(Bulk(t.Context()), "", DefaultV5SubscriptionPageLimit); err != nil {
		t.Fatal(err)
	}
	// 3: shorter caller deadline always wins.
	shortCtx, cancel := context.WithTimeout(Bulk(t.Context()), 4*time.Second)
	defer cancel()
	if _, err := client.ListSubscriptionsPage(shortCtx, "", DefaultV5SubscriptionPageLimit); err != nil {
		t.Fatal(err)
	}
	// 4: non-bulk ListRecurringPlans uses nmiReadTimeout (10s).
	if _, err := client.ListRecurringPlans(t.Context()); err != nil {
		t.Fatal(err)
	}
	// 5: bulk ListRecurringPlans uses nmiBulkListTimeout (60s).
	if _, err := client.ListRecurringPlans(Bulk(t.Context())); err != nil {
		t.Fatal(err)
	}

	if len(got) != 6 {
		t.Fatalf("observed %d requests, want 6", len(got))
	}
	if got[0] < 8*time.Second || got[0] > 11*time.Second {
		t.Fatalf("single-item bulk GetSubscription timeout = %s, want ~%s", got[0], nmiReadTimeout)
	}
	if got[1] < 8*time.Second || got[1] > 11*time.Second {
		t.Fatalf("non-bulk ListSubscriptionsPage timeout = %s, want ~%s", got[1], nmiReadTimeout)
	}
	if got[2] < 58*time.Second || got[2] > 61*time.Second {
		t.Fatalf("bulk ListSubscriptionsPage timeout = %s, want ~%s", got[2], nmiBulkListTimeout)
	}
	if got[3] > 5*time.Second {
		t.Fatalf("shorter caller deadline was not respected: remaining %s", got[3])
	}
	if got[4] < 8*time.Second || got[4] > 11*time.Second {
		t.Fatalf("non-bulk ListRecurringPlans timeout = %s, want ~%s", got[4], nmiReadTimeout)
	}
	if got[5] < 58*time.Second || got[5] > 61*time.Second {
		t.Fatalf("bulk ListRecurringPlans timeout = %s, want ~%s", got[5], nmiBulkListTimeout)
	}
}

func TestListSubscriptionsPageAdaptiveHalvesOnPerRequestTimeout(t *testing.T) {
	at := time.Date(2026, 11, 15, 12, 0, 0, 0, time.UTC)

	t.Run("halves_50_to_25_to_10_on_same_cursor", func(t *testing.T) {
		gateway := nmimock.NewUnstarted(nmimock.Options{Clock: func() time.Time { return at }})
		seedMockSchedules(gateway, 30, at)
		client := testBulkClient(t, gateway)

		var mu sync.Mutex
		var attempts []string
		gateway.Intercept(func(r *http.Request) bool {
			return r.URL.Path == "/api/v5/subscriptions"
		}, func(r *http.Request, serve func() *http.Response) (*http.Response, error) {
			per := r.URL.Query().Get("per_page")
			cur := r.URL.Query().Get("cursor")
			mu.Lock()
			attempts = append(attempts, per+"@"+cur)
			mu.Unlock()
			n, _ := strconv.Atoi(per)
			if n > MinV5SubscriptionPageLimit {
				return nil, context.DeadlineExceeded
			}
			return serve(), nil
		})

		page, effective, err := client.ListSubscriptionsPageAdaptive(Bulk(t.Context()), "5", DefaultV5SubscriptionPageLimit)
		if err != nil {
			t.Fatalf("expected adaptive halving to succeed at 10, got %v", err)
		}
		if effective != 10 {
			t.Fatalf("effective per_page = %d, want 10", effective)
		}
		if len(page.Subscriptions) != 10 {
			t.Fatalf("returned %d subscriptions, want 10", len(page.Subscriptions))
		}
		want := []string{"50@5", "25@5", "10@5"}
		if strings.Join(attempts, ",") != strings.Join(want, ",") {
			t.Fatalf("attempts = %v, want %v", attempts, want)
		}
	})

	t.Run("stops_at_floor_10_when_all_sizes_timeout", func(t *testing.T) {
		gateway := nmimock.NewUnstarted(nmimock.Options{Clock: func() time.Time { return at }})
		seedMockSchedules(gateway, 5, at)
		client := testBulkClient(t, gateway)

		var mu sync.Mutex
		var perPages []string
		gateway.Intercept(func(r *http.Request) bool {
			return r.URL.Path == "/api/v5/subscriptions"
		}, func(r *http.Request, _ func() *http.Response) (*http.Response, error) {
			mu.Lock()
			perPages = append(perPages, r.URL.Query().Get("per_page"))
			mu.Unlock()
			return nil, context.DeadlineExceeded
		})

		_, effective, err := client.ListSubscriptionsPageAdaptive(Bulk(t.Context()), "", DefaultV5SubscriptionPageLimit)
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("expected DeadlineExceeded, got %v", err)
		}
		if effective != MinV5SubscriptionPageLimit {
			t.Fatalf("effective = %d, want %d", effective, MinV5SubscriptionPageLimit)
		}
		want := []string{"50", "25", "10"}
		if strings.Join(perPages, ",") != strings.Join(want, ",") {
			t.Fatalf("perPages = %v, want %v", perPages, want)
		}
	})

	t.Run("does_not_retry_when_parent_ctx_canceled_or_expired", func(t *testing.T) {
		gateway := nmimock.NewUnstarted(nmimock.Options{Clock: func() time.Time { return at }})
		seedMockSchedules(gateway, 5, at)
		client := testBulkClient(t, gateway)

		ctx, cancel := context.WithCancel(Bulk(t.Context()))
		var calls atomic.Int32
		gateway.Intercept(func(r *http.Request) bool {
			return r.URL.Path == "/api/v5/subscriptions"
		}, func(_ *http.Request, _ func() *http.Response) (*http.Response, error) {
			calls.Add(1)
			cancel()
			return nil, context.DeadlineExceeded
		})

		_, _, err := client.ListSubscriptionsPageAdaptive(ctx, "", DefaultV5SubscriptionPageLimit)
		if err == nil {
			t.Fatal("expected error when parent ctx canceled")
		}
		if got := calls.Load(); got != 1 {
			t.Fatalf("made %d requests, want 1 (must not retry when parent ctx is canceled)", got)
		}
	})

	t.Run("does_not_retry_on_non_timeout_500_error", func(t *testing.T) {
		gateway := nmimock.NewUnstarted(nmimock.Options{Clock: func() time.Time { return at }})
		seedMockSchedules(gateway, 5, at)
		client := testBulkClient(t, gateway)

		var calls atomic.Int32
		gateway.Intercept(func(r *http.Request) bool {
			return r.URL.Path == "/api/v5/subscriptions"
		}, func(r *http.Request, _ func() *http.Response) (*http.Response, error) {
			calls.Add(1)
			return &http.Response{
				StatusCode: http.StatusInternalServerError,
				Header:     http.Header{"Content-Type": {"application/json"}},
				Body:       io.NopCloser(strings.NewReader(`{"message":"upstream failure"}`)),
				Request:    r,
			}, nil
		})

		_, _, err := client.ListSubscriptionsPageAdaptive(Bulk(t.Context()), "", DefaultV5SubscriptionPageLimit)
		if err == nil {
			t.Fatal("expected error on HTTP 500")
		}
		if got := calls.Load(); got != 1 {
			t.Fatalf("made %d requests, want 1 (must not halve on HTTP 500)", got)
		}
	})
}

func TestListAllSubscriptionsKeepsReducedPageSizeAndNeverReturnsPartialRoster(t *testing.T) {
	at := time.Date(2026, 11, 15, 12, 0, 0, 0, time.UTC)

	t.Run("keeps_lowered_page_size_for_remaining_pages", func(t *testing.T) {
		gateway := nmimock.NewUnstarted(nmimock.Options{Clock: func() time.Time { return at }})
		seedMockSchedules(gateway, 80, at)
		client := testBulkClient(t, gateway)

		var mu sync.Mutex
		var perPages []string
		gateway.Intercept(func(r *http.Request) bool {
			return r.URL.Path == "/api/v5/subscriptions"
		}, func(r *http.Request, serve func() *http.Response) (*http.Response, error) {
			per := r.URL.Query().Get("per_page")
			mu.Lock()
			perPages = append(perPages, per)
			mu.Unlock()
			if per == "50" {
				return nil, context.DeadlineExceeded
			}
			return serve(), nil
		})

		subs, err := client.ListAllSubscriptions(Bulk(t.Context()))
		if err != nil {
			t.Fatalf("ListAllSubscriptions failed: %v", err)
		}
		if len(subs) != 80 {
			t.Fatalf("got %d subscriptions, want 80", len(subs))
		}
		// 1 timeout at 50, then 4 pages at 25 (25+25+25+5 = 80).
		want := []string{"50", "25", "25", "25", "25"}
		if strings.Join(perPages, ",") != strings.Join(want, ",") {
			t.Fatalf("perPages = %v, want %v", perPages, want)
		}
	})

	t.Run("mid_scan_cancel_returns_nil_never_partial", func(t *testing.T) {
		gateway := nmimock.NewUnstarted(nmimock.Options{Clock: func() time.Time { return at }})
		seedMockSchedules(gateway, 120, at)
		client := testBulkClient(t, gateway)

		ctx, cancel := context.WithCancel(Bulk(t.Context()))
		var pages atomic.Int32
		gateway.Intercept(func(r *http.Request) bool {
			return r.URL.Path == "/api/v5/subscriptions"
		}, func(_ *http.Request, serve func() *http.Response) (*http.Response, error) {
			if pages.Add(1) == 1 {
				resp := serve()
				cancel()
				return resp, nil
			}
			return serve(), nil
		})

		subs, err := client.ListAllSubscriptions(ctx)
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("expected context.Canceled, got %v", err)
		}
		if subs != nil {
			t.Fatalf("expected nil roster on cancel, got %d rows", len(subs))
		}
		if got := pages.Load(); got != 1 {
			t.Fatalf("expected scan to stop after page 1 on cancel, made %d requests", got)
		}
	})

	t.Run("trims_next_cursor_and_rejects_whitespace_only_cursor", func(t *testing.T) {
		gateway := nmimock.NewUnstarted(nmimock.Options{Clock: func() time.Time { return at }})
		client := testBulkClient(t, gateway)

		gateway.Intercept(func(r *http.Request) bool {
			return r.URL.Path == "/api/v5/subscriptions"
		}, func(r *http.Request, _ func() *http.Response) (*http.Response, error) {
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": {"application/json"}},
				Body:       io.NopCloser(strings.NewReader(`{"subscriptions":[],"next_cursor":"   ","has_more":true}`)),
				Request:    r,
			}, nil
		})

		if _, err := client.ListSubscriptionsPage(t.Context(), "", DefaultV5SubscriptionPageLimit); err == nil {
			t.Fatal("expected error for whitespace-only next_cursor when has_more=true")
		}
	})
}
