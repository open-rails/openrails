package stripemock

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestWebhookHTTPClientHasBoundedTimeout(t *testing.T) {
	require.Equal(t, 10*time.Second, webhookHTTPClient.Timeout)
	require.NotSame(t, http.DefaultClient, webhookHTTPClient)

	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		select {
		case <-release:
		case <-r.Context().Done():
		}
	}))
	defer func() {
		close(release)
		srv.Close()
	}()

	m := NewUnstarted(Options{})
	m.SendWebhooksTo(srv.URL, "whsec_test_secret")

	ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer cancel()
	err := m.deliver(ctx, []byte(`{"id":"evt_test"}`))
	require.ErrorIs(t, err, context.DeadlineExceeded)
}
