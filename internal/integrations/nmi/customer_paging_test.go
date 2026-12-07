package nmi

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/internal/config"
)

func newCustomerPagingTestClient(t *testing.T, fn func(*http.Request) (*http.Response, error)) *NMIClient {
	t.Helper()
	client, err := NewAccountClient(slog.New(slog.DiscardHandler), uuid.New(), uuid.New(), "cust-paging", &config.NMIProviderSettings{
		SecurityKey: "key",
		Environment: config.EnvironmentTest,
	})
	require.NoError(t, err)
	client.LoopbackFixture = true
	client.V5BaseURL = "http://127.0.0.1:9/api/v5"
	client.UseTransport(roundTripFunc(fn))
	return client
}

func jsonHTTPResponse(req *http.Request, status int, payload any) *http.Response {
	raw, _ := json.Marshal(payload)
	return &http.Response{
		StatusCode: status,
		Header:     http.Header{"Content-Type": {"application/json"}},
		Body:       io.NopCloser(strings.NewReader(string(raw))),
		Request:    req,
	}
}

func TestPageCustomersStreamingAndBoundedCursorHandoff(t *testing.T) {
	pages := []CustomerPage{
		{
			Customers:  []V5Customer{{ID: "v1"}, {ID: "v2"}},
			NextCursor: "cur-2",
			HasMore:    true,
		},
		{
			// Empty mid-stream page is legal; must continue until has_more=false.
			Customers:  []V5Customer{},
			NextCursor: "cur-3",
			HasMore:    true,
		},
		{
			Customers:  []V5Customer{{ID: "v3"}, {ID: "v4"}},
			NextCursor: "cur-4",
			HasMore:    true,
		},
		{
			Customers:  []V5Customer{{ID: "v5"}},
			NextCursor: "",
			HasMore:    false,
		},
	}

	var calls atomic.Int32
	client := newCustomerPagingTestClient(t, func(req *http.Request) (*http.Response, error) {
		calls.Add(1)
		cur := req.URL.Query().Get("cursor")
		var idx int
		switch cur {
		case "":
			idx = 0
		case "cur-2":
			idx = 1
		case "cur-3":
			idx = 2
		case "cur-4":
			idx = 3
		default:
			t.Fatalf("unexpected cursor %q", cur)
		}
		return jsonHTTPResponse(req, http.StatusOK, pages[idx]), nil
	})

	// Unbounded PageCustomers streams all 4 pages incrementally.
	var seen []string
	var maxPageLen int
	err := client.PageCustomers(t.Context(), func(page []V5Customer) error {
		if len(page) > maxPageLen {
			maxPageLen = len(page)
		}
		for _, c := range page {
			seen = append(seen, c.ID)
		}
		return nil
	})
	require.NoError(t, err)
	require.Equal(t, []string{"v1", "v2", "v3", "v4", "v5"}, seen)
	require.Equal(t, 2, maxPageLen)
	require.Equal(t, int32(4), calls.Load())

	// Bounded PageCustomersFrom with maxPages=2 hands off cursor cleanly across 2 steps.
	var stepped []string
	next, hasMore, err := client.PageCustomersFrom(t.Context(), "", 2, func(page []V5Customer) error {
		for _, c := range page {
			stepped = append(stepped, c.ID)
		}
		return nil
	})
	require.NoError(t, err)
	require.True(t, hasMore)
	require.Equal(t, "cur-3", next)
	require.Equal(t, []string{"v1", "v2"}, stepped)

	next2, hasMore2, err := client.PageCustomersFrom(t.Context(), next, 2, func(page []V5Customer) error {
		for _, c := range page {
			stepped = append(stepped, c.ID)
		}
		return nil
	})
	require.NoError(t, err)
	require.False(t, hasMore2)
	require.Empty(t, next2)
	require.Equal(t, []string{"v1", "v2", "v3", "v4", "v5"}, stepped)
}

func TestPageCustomersFromPreservesCursorOnMidStepError(t *testing.T) {
	var attempts atomic.Int32
	client := newCustomerPagingTestClient(t, func(req *http.Request) (*http.Response, error) {
		n := attempts.Add(1)
		switch req.URL.Query().Get("cursor") {
		case "":
			return jsonHTTPResponse(req, http.StatusOK, CustomerPage{
				Customers:  []V5Customer{{ID: "v1"}},
				NextCursor: "cur-2",
				HasMore:    true,
			}), nil
		case "cur-2":
			if n <= 3 {
				return &http.Response{
					StatusCode: http.StatusTooManyRequests,
					Header:     http.Header{"Retry-After": {"60"}},
					Body:       io.NopCloser(strings.NewReader(`{"error_code":"E_RATE_LIMIT","message":"slow down"}`)),
					Request:    req,
				}, nil
			}
			return jsonHTTPResponse(req, http.StatusOK, CustomerPage{
				Customers: []V5Customer{{ID: "v2"}},
				HasMore:   false,
			}), nil
		default:
			t.Fatalf("unexpected cursor %q", req.URL.Query().Get("cursor"))
			return nil, nil
		}
	})

	var committed []string
	next, hasMore, err := client.PageCustomersFrom(Bulk(t.Context()), "", 5, func(page []V5Customer) error {
		for _, c := range page {
			committed = append(committed, c.ID)
		}
		return nil
	})
	require.Error(t, err)
	require.Equal(t, []string{"v1"}, committed, "page 1 must have been processed before page 2 errored")
	require.True(t, hasMore, "mid-step error after page 1 must report hasMore=true")
	require.Equal(t, "cur-2", next, "mid-step error must return the exact cursor of the first uncommitted page")
}

func TestListCustomersPageAdaptiveHalvesOnPerRequestTimeout(t *testing.T) {
	var seenPerPage []int
	client := newCustomerPagingTestClient(t, func(req *http.Request) (*http.Response, error) {
		n, _ := strconv.Atoi(req.URL.Query().Get("per_page"))
		seenPerPage = append(seenPerPage, n)
		if n > 25 {
			return nil, context.DeadlineExceeded
		}
		return jsonHTTPResponse(req, http.StatusOK, CustomerPage{
			Customers: []V5Customer{{ID: "v-ok"}},
			HasMore:   false,
		}), nil
	})

	page, effective, err := client.ListCustomersPageAdaptive(t.Context(), "", DefaultV5CustomerPageLimit)
	require.NoError(t, err)
	require.Equal(t, 25, effective)
	require.Equal(t, []int{100, 50, 25}, seenPerPage)
	require.Len(t, page.Customers, 1)
	require.Equal(t, "v-ok", page.Customers[0].ID)

	// Caller context deadline must NOT retry/halve.
	ctx, cancel := context.WithDeadline(t.Context(), time.Now().Add(-time.Second))
	defer cancel()
	_, _, err = client.ListCustomersPageAdaptive(ctx, "", DefaultV5CustomerPageLimit)
	require.ErrorIs(t, err, context.DeadlineExceeded)
}

func TestPageCustomersRejectsRepeatedOrMissingCursor(t *testing.T) {
	t.Run("repeated_cursor", func(t *testing.T) {
		client := newCustomerPagingTestClient(t, func(req *http.Request) (*http.Response, error) {
			return jsonHTTPResponse(req, http.StatusOK, CustomerPage{
				Customers:  []V5Customer{{ID: "v1"}},
				NextCursor: "loop-cur",
				HasMore:    true,
			}), nil
		})
		err := client.PageCustomers(t.Context(), nil)
		require.ErrorIs(t, err, ErrCustomerPaginationIncomplete)
	})

	t.Run("missing_cursor_with_has_more", func(t *testing.T) {
		client := newCustomerPagingTestClient(t, func(req *http.Request) (*http.Response, error) {
			return jsonHTTPResponse(req, http.StatusOK, CustomerPage{
				Customers:  []V5Customer{{ID: "v1"}},
				NextCursor: "",
				HasMore:    true,
			}), nil
		})
		err := client.PageCustomers(t.Context(), nil)
		require.ErrorIs(t, err, ErrCustomerPaginationIncomplete)
	})
}
