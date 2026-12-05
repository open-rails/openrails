package handlers

import (
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	httprequest "github.com/open-rails/openrails/internal/http/request"
)

func TestReadLimitedWebhookBodyPassesResponseWriterToMaxBytesReader(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		r := httprequest.New(slog.Default(), w, req, nil)
		body, ok := readLimitedWebhookBody(r, 32)
		if ok || body != nil {
			t.Errorf("expected oversized body rejection, got ok=%v len=%d", ok, len(body))
		}
	}))
	t.Cleanup(srv.Close)

	resp, err := srv.Client().Post(srv.URL+"/v1/webhooks/stripe/acct_1", "application/json", strings.NewReader(strings.Repeat("a", 128)))
	require.NoError(t, err)
	defer resp.Body.Close()

	require.Equal(t, http.StatusRequestEntityTooLarge, resp.StatusCode)
	// net/http sets Connection: close (resp.Close == true) ONLY when
	// http.MaxBytesReader received the server's ResponseWriter (not nil) so it
	// can invoke requestTooLarge() and prevent keep-alive reuse/drain.
	require.True(t, resp.Close, "http.MaxBytesReader must receive the real ResponseWriter so net/http closes the connection")
}
