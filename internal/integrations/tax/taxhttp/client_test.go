package taxhttp

import (
	"context"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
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
		"http://tax.example.com",
		"https://127.0.0.1/api",
		"https://169.254.169.254/latest/meta-data",
		"https://10.0.0.1/tax",
		"https://localhost/tax",
		"https://user:secret@tax.example.com",
		"https://tax.example.com?api_key=leak",
		"ftp://tax.example.com",
	} {
		_, err := ValidateBaseURL(bad, strict, false)
		require.Error(t, err, "expected URL %q to be refused", bad)
	}

	u, err := ValidateBaseURL("https://tax.example.com/v1/", strict, false)
	require.NoError(t, err)
	require.Equal(t, "https://tax.example.com/v1", u.String())

	// Any literal loopback IP (e.g. 127.0.0.2, ::1) is accepted when loopback is permitted.
	for _, loop := range []string{"http://127.0.0.1:8080", "http://127.0.0.2:8080", "http://[::1]:8080"} {
		lu, err := ValidateBaseURL(loop, allowLoopbackPolicy(), true)
		require.NoError(t, err, loop)
		require.Equal(t, loop, lu.String())
	}
}

func TestClientRetryableAndNonRetryableClassificationAndNoSecretLeak(t *testing.T) {
	const secretToken = "sk_live_super_secret_token_99999"

	var statusToReturn int
	var bodyToReturn string
	var retryAfterHeader string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		require.Equal(t, "Bearer "+secretToken, r.Header.Get("Authorization"))
		if retryAfterHeader != "" {
			w.Header().Set("Retry-After", retryAfterHeader)
		}
		if statusToReturn >= 300 && statusToReturn < 400 {
			w.Header().Set("Location", "https://evil.example.com/steal")
			w.WriteHeader(statusToReturn)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(statusToReturn)
		_, _ = w.Write([]byte(bodyToReturn))
	}))
	defer srv.Close()

	client, err := NewClient(Config{
		Provider:              "http",
		BaseURL:               srv.URL,
		Policy:                allowLoopbackPolicy(),
		AllowInsecureLoopback: true,
		Timeout:               2 * time.Second,
	})
	require.NoError(t, err)

	// 200 OK
	statusToReturn = http.StatusOK
	bodyToReturn = `{"ok":true}`
	var out map[string]bool
	err = client.DoJSON(context.Background(), Request{
		Operation: "calculate",
		Method:    http.MethodPost,
		Path:      "/calculate",
		Body:      map[string]string{"currency": "USD"},
		Headers:   map[string]string{"Authorization": "Bearer " + secretToken},
	}, &out)
	require.NoError(t, err)
	require.True(t, out["ok"])

	// 429 Too Many Requests -> retryable with Retry-After
	statusToReturn = http.StatusTooManyRequests
	retryAfterHeader = "12"
	bodyToReturn = `{"code":"rate_limited","message":"Bearer ` + secretToken + ` exceeded"}`
	err = client.DoJSON(context.Background(), Request{
		Operation: "commit",
		Method:    http.MethodPost,
		Path:      "/commit",
		Headers:   map[string]string{"Authorization": "Bearer " + secretToken},
	}, nil)
	require.Error(t, err)
	require.True(t, IsRetryable(err))
	require.False(t, IsNonRetryable(err))
	require.NotContains(t, err.Error(), secretToken)
	var te *Error
	require.ErrorAs(t, err, &te)
	require.Equal(t, 12*time.Second, te.RetryAfter)
	require.NotContains(t, te.Message, secretToken)

	// 503 -> retryable
	statusToReturn = http.StatusServiceUnavailable
	retryAfterHeader = ""
	bodyToReturn = `{"code":"upstream_down"}`
	err = client.DoJSON(context.Background(), Request{
		Operation: "calculate",
		Method:    http.MethodPost,
		Path:      "/calculate",
		Headers:   map[string]string{"Authorization": "Bearer " + secretToken},
	}, nil)
	require.Error(t, err)
	require.True(t, IsRetryable(err))

	// 401 -> non-retryable, zero secret leak
	statusToReturn = http.StatusUnauthorized
	bodyToReturn = `{"code":"unauthorized","message":"invalid api_key ` + secretToken + `"}`
	err = client.DoJSON(context.Background(), Request{
		Operation: "calculate",
		Method:    http.MethodPost,
		Path:      "/calculate",
		Headers:   map[string]string{"Authorization": "Bearer " + secretToken},
	}, nil)
	require.Error(t, err)
	require.True(t, IsNonRetryable(err))
	require.False(t, IsRetryable(err))
	require.NotContains(t, err.Error(), secretToken)

	// 302 Redirect -> refused (never follows redirect with Authorization header)
	statusToReturn = http.StatusFound
	bodyToReturn = ""
	err = client.DoJSON(context.Background(), Request{
		Operation: "calculate",
		Method:    http.MethodPost,
		Path:      "/calculate",
		Headers:   map[string]string{"Authorization": "Bearer " + secretToken},
	}, nil)
	require.Error(t, err)
	require.True(t, IsNonRetryable(err))
	require.Contains(t, err.Error(), "redirect_refused")
}

func TestClientTimeoutClassification(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-time.After(500 * time.Millisecond):
			_ = json.NewEncoder(w).Encode(map[string]any{})
		case <-r.Context().Done():
		}
	}))
	defer srv.Close()

	client, err := NewClient(Config{
		Provider:              "http",
		BaseURL:               srv.URL,
		Policy:                allowLoopbackPolicy(),
		AllowInsecureLoopback: true,
		Timeout:               50 * time.Millisecond,
	})
	require.NoError(t, err)

	err = client.DoJSON(context.Background(), Request{
		Operation: "calculate",
		Method:    http.MethodPost,
		Path:      "/calculate",
	}, nil)
	require.Error(t, err)
	require.True(t, IsRetryable(err))
}

func TestSanitizeTokenStripsControlCharsAndDoJSONRejectsHostHijack(t *testing.T) {
	require.Equal(t, "bad_input", sanitizeToken("bad_\r\n\tinput\x00", 64))
	require.Equal(t, "", sanitizeToken("Bearer \x07sk_secret", 64))
	require.Equal(t, "", sanitizeToken("missing X-API-KEY header", 64))
	require.Equal(t, "", sanitizeToken("invalid api-key provided", 64))
	// Secret check must run BEFORE truncation so long messages with trailing credential markers are scrubbed.
	require.Equal(t, "", sanitizeToken("error prefix "+strings.Repeat("a", 100)+" x-api-key leaked", 32))
	// UTF-8 rune-safe truncation never splits multi-byte runes.
	trunc := sanitizeToken("héllo€world", 8)
	require.LessOrEqual(t, len(trunc), 8)
	require.Equal(t, "héllo", trunc)

	// Non-127.0.0.1 loopback literals (e.g. 127.0.0.2) match ValidateLoopbackGatewayURL.
	u, err := ValidateBaseURL("http://127.0.0.2:18080/v1", allowLoopbackPolicy(), true)
	require.NoError(t, err)
	require.Equal(t, "http://127.0.0.2:18080/v1", u.String())

	require.Equal(t, "", sanitizeToken("Basic dXNlcjpwYXNz", 64))
	require.Equal(t, "", sanitizeToken("invalid account_id value", 64))
	// Secret appearing past maxLen must still trigger redaction before truncation.
	padded := strings.Repeat("a", 80) + " Basic dXNlcjpwYXNz"
	require.Equal(t, "", sanitizeToken(padded, 32))
	// Multi-byte UTF-8 truncation must always stay valid UTF-8.
	utf8Out := sanitizeToken("ééééé", 5)
	require.True(t, utf8.ValidString(utf8Out))
	require.Equal(t, "éé", utf8Out)

	// Preserves distinct AvaTax details[0] code/description alongside top-level message.
	code, msg := readSanitizedError(strings.NewReader(`{
		"error": {
			"code": "DocumentStatusError",
			"message": "Document cannot be modified",
			"details": [{
				"code": "CannotModifyLockedTransaction",
				"message": "Document cannot be modified",
				"description": "This document is locked because it has been filed."
			}]
		}
	}`))
	require.Equal(t, "DocumentStatusError", code)
	require.Contains(t, msg, "CannotModifyLockedTransaction")
	require.Contains(t, msg, "locked")

	client, err := NewClient(Config{
		Provider:              "http",
		BaseURL:               "http://127.0.0.1:9999",
		Policy:                allowLoopbackPolicy(),
		AllowInsecureLoopback: true,
	})
	require.NoError(t, err)

	// Malformed path that would alter host/authority must be refused before sending.
	err = client.DoJSON(context.Background(), Request{
		Operation: "calculate",
		Method:    http.MethodPost,
		Path:      "http://evil.example/steal",
	}, nil)
	require.Error(t, err)
	require.True(t, IsNonRetryable(err))
}

func TestReadSanitizedErrorStringAndDetailAndLoopbackIPs(t *testing.T) {
	// Full loopback range (e.g. 127.0.0.2) matches net.IP.IsLoopback.
	u, err := ValidateBaseURL("http://127.0.0.2:18080", allowLoopbackPolicy(), true)
	require.NoError(t, err)
	require.Equal(t, "http://127.0.0.2:18080", u.String())

	// String error and detail fields are extracted and sanitized.
	code, msg := readSanitizedError(strings.NewReader(`{"error":"calculation expired"}`))
	require.Equal(t, "", code)
	require.Equal(t, "calculation expired", msg)

	code, msg = readSanitizedError(strings.NewReader(`{"code":"not_found","detail":"calculation not found"}`))
	require.Equal(t, "not_found", code)
	require.Equal(t, "calculation not found", msg)

	code, msg = readSanitizedError(strings.NewReader(`{"error":{"code":"bad","detail":"Bearer secret_token"}}`))
	require.Equal(t, "bad", code)
	require.Equal(t, "", msg)
}
