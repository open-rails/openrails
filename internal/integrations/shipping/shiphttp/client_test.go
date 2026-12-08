package shiphttp

import (
	"context"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/internal/shared/httpx"
)

func allowLoopbackPolicy() httpx.Policy {
	return httpx.Policy{Allow: func(ip net.IP) bool { return ip != nil && ip.IsLoopback() }}
}

func TestValidateBaseURLRefusesSSRFAndHTTP(t *testing.T) {
	strict := httpx.Policy{}
	for _, bad := range []string{
		"",
		"http://shipping.example.com",
		"https://127.0.0.1/api",
		"https://169.254.169.254/latest/meta-data",
		"https://10.0.0.1/rates",
		"https://localhost/rates",
		"https://user:secret@shipping.example.com",
		"https://shipping.example.com?api_key=leak",
		"ftp://shipping.example.com",
	} {
		_, err := ValidateBaseURL(bad, strict, false)
		require.Error(t, err, "expected URL %q to be refused", bad)
	}

	u, err := ValidateBaseURL("https://shipping.example.com/v1/", strict, false)
	require.NoError(t, err)
	require.Equal(t, "https://shipping.example.com/v1", u.String())

	for _, loop := range []string{"http://127.0.0.1:8080", "http://127.0.0.2:8080", "http://[::1]:8080"} {
		lu, err := ValidateBaseURL(loop, allowLoopbackPolicy(), true)
		require.NoError(t, err, loop)
		require.Equal(t, loop, lu.String())
	}
}

func TestTimeoutClamping(t *testing.T) {
	require.Equal(t, DefaultTimeout, ClampTimeout(0))
	require.Equal(t, DefaultTimeout, ClampTimeout(-time.Second))
	require.Equal(t, 5*time.Second, DefaultTimeout)
	require.Equal(t, 2*time.Second, ClampTimeout(2*time.Second))
	require.Equal(t, MaxTimeout, ClampTimeout(60*time.Second))

	cDefault, err := NewClient(Config{
		Provider:              "test",
		BaseURL:               "http://127.0.0.1:9999",
		Policy:                allowLoopbackPolicy(),
		AllowInsecureLoopback: true,
	})
	require.NoError(t, err)
	require.Equal(t, 5*time.Second, cDefault.Timeout())

	cClamped, err := NewClient(Config{
		Provider:              "test",
		BaseURL:               "http://127.0.0.1:9999",
		Policy:                allowLoopbackPolicy(),
		AllowInsecureLoopback: true,
		Timeout:               90 * time.Second,
	})
	require.NoError(t, err)
	require.Equal(t, MaxTimeout, cClamped.Timeout())
}

func TestClientRetryableAndNonRetryableClassificationAndNoSecretLeak(t *testing.T) {
	const secretToken = "shippo_live_super_secret_token_99999"

	var statusToReturn atomic.Int32
	var bodyToReturn atomic.Value
	var retryAfterHeader atomic.Value
	var hits atomic.Int32

	bodyToReturn.Store(`{"ok":true}`)
	retryAfterHeader.Store("")

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		require.Equal(t, "ShippoToken "+secretToken, r.Header.Get("Authorization"))
		if ra, _ := retryAfterHeader.Load().(string); ra != "" {
			w.Header().Set("Retry-After", ra)
		}
		st := int(statusToReturn.Load())
		if st >= 300 && st < 400 {
			w.Header().Set("Location", "https://evil.example.com/steal")
			w.WriteHeader(st)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(st)
		body, _ := bodyToReturn.Load().(string)
		_, _ = w.Write([]byte(body))
	}))
	defer srv.Close()

	client, err := NewClient(Config{
		Provider:              "carrier",
		BaseURL:               srv.URL,
		Policy:                allowLoopbackPolicy(),
		AllowInsecureLoopback: true,
		Timeout:               2 * time.Second,
		MaxRetries:            2,
		RetryBaseDelay:        time.Millisecond,
	})
	require.NoError(t, err)

	// 200 OK
	statusToReturn.Store(http.StatusOK)
	bodyToReturn.Store(`{"ok":true}`)
	var out map[string]bool
	err = client.DoJSON(context.Background(), Request{
		Operation: "quote",
		Method:    http.MethodPost,
		Path:      "/rates",
		Body:      map[string]string{"currency": "USD"},
		Headers:   map[string]string{"Authorization": "ShippoToken " + secretToken},
	}, &out)
	require.NoError(t, err)
	require.True(t, out["ok"])
	require.Equal(t, int32(1), hits.Load())

	// 429 Too Many Requests with Retry-After > MaxRetryWait -> fails fast, zero leak, RetryAfter preserved
	hits.Store(0)
	statusToReturn.Store(http.StatusTooManyRequests)
	retryAfterHeader.Store("12")
	bodyToReturn.Store(`{"code":"rate_limited","message":"ShippoToken ` + secretToken + ` exceeded"}`)
	err = client.DoJSON(context.Background(), Request{
		Operation: "quote",
		Method:    http.MethodPost,
		Path:      "/rates",
		Headers:   map[string]string{"Authorization": "ShippoToken " + secretToken},
	}, nil)
	require.Error(t, err)
	require.Equal(t, int32(1), hits.Load())
	require.True(t, IsRetryable(err))
	require.False(t, IsNonRetryable(err))
	require.NotContains(t, err.Error(), secretToken)
	var se *Error
	require.ErrorAs(t, err, &se)
	require.Equal(t, 12*time.Second, se.RetryAfter)
	require.NotContains(t, se.Message, secretToken)

	// 503 -> bounded retries (1 initial + 2 retries = 3 attempts), retryable
	hits.Store(0)
	statusToReturn.Store(http.StatusServiceUnavailable)
	retryAfterHeader.Store("")
	bodyToReturn.Store(`{"code":"upstream_down"}`)
	err = client.DoJSON(context.Background(), Request{
		Operation: "quote",
		Method:    http.MethodPost,
		Path:      "/rates",
		Headers:   map[string]string{"Authorization": "ShippoToken " + secretToken},
	}, nil)
	require.Error(t, err)
	require.Equal(t, int32(3), hits.Load())
	require.True(t, IsRetryable(err))

	// 401 -> non-retryable (1 attempt only), zero secret leak
	hits.Store(0)
	statusToReturn.Store(http.StatusUnauthorized)
	bodyToReturn.Store(`{"code":"unauthorized","message":"invalid api_key ` + secretToken + `"}`)
	err = client.DoJSON(context.Background(), Request{
		Operation: "quote",
		Method:    http.MethodPost,
		Path:      "/rates",
		Headers:   map[string]string{"Authorization": "ShippoToken " + secretToken},
	}, nil)
	require.Error(t, err)
	require.Equal(t, int32(1), hits.Load())
	require.True(t, IsNonRetryable(err))
	require.False(t, IsRetryable(err))
	require.NotContains(t, err.Error(), secretToken)

	// 302 Redirect -> refused immediately (never follows redirect with credentials)
	hits.Store(0)
	statusToReturn.Store(http.StatusFound)
	bodyToReturn.Store("")
	err = client.DoJSON(context.Background(), Request{
		Operation: "quote",
		Method:    http.MethodPost,
		Path:      "/rates",
		Headers:   map[string]string{"Authorization": "ShippoToken " + secretToken},
	}, nil)
	require.Error(t, err)
	require.Equal(t, int32(1), hits.Load())
	require.True(t, IsNonRetryable(err))
	require.Contains(t, err.Error(), "redirect_refused")
}

func TestClientBoundedRetryRecoversOn429And503(t *testing.T) {
	var attempts atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]string
		require.NoError(t, json.NewDecoder(r.Body).Decode(&body))
		require.Equal(t, "US", body["country"])

		n := attempts.Add(1)
		w.Header().Set("Content-Type", "application/json")
		if n == 1 {
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = w.Write([]byte(`{"code":"rate_limited"}`))
			return
		}
		if n == 2 {
			w.WriteHeader(http.StatusBadGateway)
			_, _ = w.Write([]byte(`{"code":"bad_gateway"}`))
			return
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"rate":"9.50"}`))
	}))
	defer srv.Close()

	client, err := NewClient(Config{
		Provider:              "carrier",
		BaseURL:               srv.URL,
		Policy:                allowLoopbackPolicy(),
		AllowInsecureLoopback: true,
		MaxRetries:            2,
		RetryBaseDelay:        time.Millisecond,
	})
	require.NoError(t, err)

	var out map[string]string
	err = client.DoJSON(context.Background(), Request{
		Operation: "quote",
		Method:    http.MethodPost,
		Path:      "/rates",
		Body:      map[string]string{"country": "US"},
	}, &out)
	require.NoError(t, err)
	require.Equal(t, int32(3), attempts.Load())
	require.Equal(t, "9.50", out["rate"])
}

func TestClientTimeoutClassificationAndResponseSizeCap(t *testing.T) {
	slowSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-time.After(500 * time.Millisecond):
			_ = json.NewEncoder(w).Encode(map[string]any{})
		case <-r.Context().Done():
		}
	}))
	defer slowSrv.Close()

	client, err := NewClient(Config{
		Provider:              "carrier",
		BaseURL:               slowSrv.URL,
		Policy:                allowLoopbackPolicy(),
		AllowInsecureLoopback: true,
		Timeout:               50 * time.Millisecond,
		MaxRetries:            -1, // disable retries for crisp timeout check
	})
	require.NoError(t, err)

	err = client.DoJSON(context.Background(), Request{
		Operation: "quote",
		Method:    http.MethodPost,
		Path:      "/rates",
	}, nil)
	require.Error(t, err)
	require.True(t, IsRetryable(err))

	// Oversized response (> MaxResponseBytes) is refused as non-retryable invalid_response.
	bigSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"pad":"` + strings.Repeat("x", int(MaxResponseBytes)+1024) + `"}`))
	}))
	defer bigSrv.Close()

	bigClient, err := NewClient(Config{
		Provider:              "carrier",
		BaseURL:               bigSrv.URL,
		Policy:                allowLoopbackPolicy(),
		AllowInsecureLoopback: true,
		MaxRetries:            -1,
	})
	require.NoError(t, err)

	var decoded map[string]string
	err = bigClient.DoJSON(context.Background(), Request{
		Operation: "quote",
		Method:    http.MethodGet,
		Path:      "/rates",
	}, &decoded)
	require.Error(t, err)
	require.True(t, IsNonRetryable(err))
	var se *Error
	require.ErrorAs(t, err, &se)
	require.Equal(t, "invalid_response", se.Code)
}

func TestSanitizeTokenSecretRedactionAndNegativeCases(t *testing.T) {
	require.Equal(t, "bad_input", sanitizeToken("bad_\r\n\tinput\x00", 64))
	require.Equal(t, "", sanitizeToken("Bearer \x07sk_secret", 64))
	require.Equal(t, "", sanitizeToken("Basic dXNlcjpwYXNz", 64))
	require.Equal(t, "", sanitizeToken("ShippoToken shippo_live_abc123", 64))
	require.Equal(t, "", sanitizeToken("missing X-API-KEY header", 64))
	require.Equal(t, "", sanitizeToken("invalid api-key provided", 64))
	require.Equal(t, "", sanitizeToken("rejected key EZAK1234567890abcdef", 64))
	require.Equal(t, "", sanitizeToken("rejected key EZTK1234567890abcdef", 64))
	require.Equal(t, "", sanitizeToken("token shippo_test_abcdef123456 invalid", 64))

	// Secret check must run BEFORE truncation so trailing credentials are scrubbed.
	require.Equal(t, "", sanitizeToken("error prefix "+strings.Repeat("a", 100)+" x-api-key leaked", 32))
	require.Equal(t, "", sanitizeToken(strings.Repeat("a", 80)+" EZAK1234567890abcdef", 32))

	// Negative cases: innocent words containing partial prefixes or shipping terms must NOT be redacted.
	require.Equal(t, "invalid postal_code for destination", sanitizeToken("invalid postal_code for destination", 64))
	require.Equal(t, "campus_plan weight exceeds carrier limit", sanitizeToken("campus_plan weight exceeds carrier limit", 64))
	require.Equal(t, "ezakaria warehouse closed", sanitizeToken("ezakaria warehouse closed", 64))

	// UTF-8 rune-safe truncation never splits multi-byte runes.
	trunc := sanitizeToken("héllo€world", 8)
	require.LessOrEqual(t, len(trunc), 8)
	require.Equal(t, "héllo", trunc)
	utf8Out := sanitizeToken("ééééé", 5)
	require.True(t, utf8.ValidString(utf8Out))
	require.Equal(t, "éé", utf8Out)

	// Provider-shaped error envelopes (EasyPost, ShipEngine, Shippo).
	code, msg := readSanitizedError(strings.NewReader(`{
		"error": {
			"code": "ADDRESS.VERIFY.FAILURE",
			"message": "Unable to verify address.",
			"errors": [{"message": "Street1 is required"}]
		}
	}`))
	require.Equal(t, "ADDRESS.VERIFY.FAILURE", code)
	require.Contains(t, msg, "Unable to verify address.")
	require.Contains(t, msg, "Street1 is required")

	code, msg = readSanitizedError(strings.NewReader(`{
		"errors": [{"error_code": "invalid_field_value", "message": "postal_code is invalid"}]
	}`))
	require.Equal(t, "invalid_field_value", code)
	require.Equal(t, "postal_code is invalid", msg)

	code, msg = readSanitizedError(strings.NewReader(`{"detail":"No rates returned for destination"}`))
	require.Equal(t, "", code)
	require.Equal(t, "No rates returned for destination", msg)

	// Malformed path that would alter host/authority must be refused before sending.
	client, err := NewClient(Config{
		Provider:              "carrier",
		BaseURL:               "http://127.0.0.1:9999",
		Policy:                allowLoopbackPolicy(),
		AllowInsecureLoopback: true,
	})
	require.NoError(t, err)
	for _, badPath := range []string{"http://evil.example/steal", "//evil.example/steal"} {
		err = client.DoJSON(context.Background(), Request{
			Operation: "quote",
			Method:    http.MethodPost,
			Path:      badPath,
		}, nil)
		require.Error(t, err, badPath)
		require.True(t, IsNonRetryable(err))
	}
}
