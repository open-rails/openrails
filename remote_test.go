package openrails

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/sdktransport"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestNewRemoteTimeoutPolicyPreservesStreamingAndBoundsJSONCalls(t *testing.T) {
	mid := billing.MerchantID(uuid.New())
	creds := map[billing.MerchantID]RemoteCredential{mid: {APIKey: "test-key"}}

	t.Run("noRedirects_leaves_client_Timeout_zero_and_preserves_custom_HTTPClient_Timeout", func(t *testing.T) {
		rDefault, err := NewRemote("https://openrails.test", RemoteOptions{Credentials: creds})
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = rDefault.Close(context.Background()) }()
		if rDefault.client.Timeout != 0 {
			t.Fatalf("rDefault.client.Timeout = %s, want 0 (per-call context deadlines govern without clipping streams)", rDefault.client.Timeout)
		}

		rWithOpts, err := NewRemote("https://openrails.test", RemoteOptions{
			Credentials: creds,
			Timeout:     2 * time.Minute,
		})
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = rWithOpts.Close(context.Background()) }()
		if rWithOpts.client.Timeout != 0 {
			t.Fatalf("rWithOpts.client.Timeout = %s, want 0 (avoid racing context.WithTimeout)", rWithOpts.client.Timeout)
		}

		rCustom, err := NewRemote("https://openrails.test", RemoteOptions{
			Credentials: creds,
			HTTPClient:  &http.Client{Timeout: 45 * time.Second},
		})
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = rCustom.Close(context.Background()) }()
		if rCustom.client.Timeout != 45*time.Second {
			t.Fatalf("rCustom.client.Timeout = %s, want 45s", rCustom.client.Timeout)
		}
	})

	t.Run("JSON_calls_get_30s_default_deadline_without_clipping_longer_ctx_deadlines", func(t *testing.T) {
		var hasDL bool
		var gotRemaining time.Duration
		tr := roundTripFunc(func(req *http.Request) (*http.Response, error) {
			dl, ok := req.Context().Deadline()
			hasDL = ok
			if ok {
				gotRemaining = time.Until(dl)
			}
			h := http.Header{"Content-Type": {"application/json"}}
			h.Set(merchant.BoundHeader, mid.String())
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     h,
				Body:       io.NopCloser(strings.NewReader(`{"schema_version":1}`)),
				Request:    req,
			}, nil
		})

		r, err := NewRemote("https://openrails.test", RemoteOptions{
			Credentials: creds,
			HTTPClient:  &http.Client{Transport: tr},
			ReadCache:   billing.ReadCache{billing.ReadCatalog: {}},
		})
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = r.Close(context.Background()) }()
		c, err := r.Merchant(mid)
		if err != nil {
			t.Fatal(err)
		}

		// Background context gets the 30s default deadline.
		if _, err := c.Catalog().GetDocument(context.Background()); err != nil {
			t.Fatal(err)
		}
		if !hasDL || gotRemaining < 28*time.Second || gotRemaining > 31*time.Second {
			t.Fatalf("JSON call default deadline: hasDL=%v remaining=%s, want ~%s", hasDL, gotRemaining, defaultRemoteTimeout)
		}

		// Explicit longer per-call context deadline is NOT clipped to 30s.
		longCtx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
		defer cancel()
		if _, err := c.Catalog().GetDocument(longCtx); err != nil {
			t.Fatal(err)
		}
		if !hasDL || gotRemaining < 110*time.Second {
			t.Fatalf("longer explicit ctx deadline was clipped: hasDL=%v remaining=%s, want ~2m", hasDL, gotRemaining)
		}
	})

	t.Run("streaming_calls_are_not_clipped_at_30s_when_opts_Timeout_is_zero", func(t *testing.T) {
		var hasDL bool
		var gotRemaining time.Duration
		tr := roundTripFunc(func(req *http.Request) (*http.Response, error) {
			dl, ok := req.Context().Deadline()
			hasDL = ok
			if ok {
				gotRemaining = time.Until(dl)
			}
			h := http.Header{"Content-Type": {"application/octet-stream"}}
			h.Set(merchant.BoundHeader, mid.String())
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     h,
				Body:       io.NopCloser(strings.NewReader("archive-bytes")),
				Request:    req,
			}, nil
		})

		r, err := NewRemote("https://openrails.test", RemoteOptions{
			Credentials: creds,
			HTTPClient:  &http.Client{Transport: tr},
		})
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = r.Close(context.Background()) }()
		c, err := r.Merchant(mid)
		if err != nil {
			t.Fatal(err)
		}

		// Unbounded stream (--timeout 0) stays unclipped.
		err = sdktransport.StreamHTTP(context.Background(), c, http.MethodGet, "/v1/merchant/archive", nil, nil, func(resp *http.Response) error {
			_, _ = io.Copy(io.Discard, resp.Body)
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
		if hasDL {
			t.Fatalf("unbounded streaming call unexpectedly received deadline %s", gotRemaining)
		}

		// Explicit 10m stream deadline is preserved.
		streamCtx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
		defer cancel()
		err = sdktransport.StreamHTTP(streamCtx, c, http.MethodGet, "/v1/merchant/archive", nil, nil, func(resp *http.Response) error {
			_, _ = io.Copy(io.Discard, resp.Body)
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
		if !hasDL || gotRemaining < 9*time.Minute {
			t.Fatalf("10m streaming deadline was clipped: hasDL=%v remaining=%s", hasDL, gotRemaining)
		}
	})
}

func TestRemoteReadyBoundsHangingServersAndSetsDefaultDeadline(t *testing.T) {
	mid := billing.MerchantID(uuid.New())
	creds := map[billing.MerchantID]RemoteCredential{mid: {APIKey: "test-key"}}

	t.Run("honors_opts_Timeout_against_hanging_server", func(t *testing.T) {
		release := make(chan struct{})
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			select {
			case <-release:
			case <-r.Context().Done():
			}
		}))
		defer func() {
			close(release)
			srv.Close()
		}()

		r, err := NewRemote(srv.URL, RemoteOptions{
			Credentials: creds,
			Timeout:     50 * time.Millisecond,
		})
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = r.Close(context.Background()) }()

		start := time.Now()
		err = r.Ready(context.Background())
		elapsed := time.Since(start)
		if !errors.Is(err, billing.ErrUnreachable) {
			t.Fatalf("Ready err = %v, want ErrUnreachable", err)
		}
		if elapsed > 2*time.Second {
			t.Fatalf("Ready took %s, expected ~50ms bound", elapsed)
		}
	})

	t.Run("applies_10s_default_deadline_when_ctx_has_no_deadline", func(t *testing.T) {
		var gotRemaining time.Duration
		r, err := NewRemote("https://openrails.test", RemoteOptions{
			Credentials: creds,
			HTTPClient: &http.Client{
				Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
					dl, ok := req.Context().Deadline()
					if !ok {
						t.Errorf("Ready request had no deadline")
					} else {
						gotRemaining = time.Until(dl)
					}
					return &http.Response{
						StatusCode: http.StatusOK,
						Header:     http.Header{},
						Body:       io.NopCloser(strings.NewReader("ok")),
						Request:    req,
					}, nil
				}),
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = r.Close(context.Background()) }()

		if err := r.Ready(context.Background()); err != nil {
			t.Fatal(err)
		}
		if gotRemaining < 8*time.Second || gotRemaining > 11*time.Second {
			t.Fatalf("Ready default deadline remaining = %s, want ~%s", gotRemaining, defaultRemoteReadyTimeout)
		}
	})
}
