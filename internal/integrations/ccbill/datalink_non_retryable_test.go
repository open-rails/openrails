package ccbill

import (
	"bufio"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/internal/config"
	"github.com/open-rails/openrails/internal/shared/transient"
)

func TestStreamDataLinkDoesNotRetryNonTransientHTTPStatuses(t *testing.T) {
	statuses := []int{
		http.StatusFound,
		http.StatusBadRequest,
		http.StatusNotFound,
		http.StatusMethodNotAllowed,
		http.StatusUnprocessableEntity,
	}

	for _, status := range statuses {
		t.Run(http.StatusText(status), func(t *testing.T) {
			var hits atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				hits.Add(1)
				if status == http.StatusFound {
					w.Header().Set("Location", "https://example.com/other")
				}
				w.WriteHeader(status)
			}))
			t.Cleanup(srv.Close)

			c := NewDataLinkClient(slog.New(slog.DiscardHandler), &config.CCBillConfig{
				ClientAccNum:     "945280",
				ClientSubAcc:     "0001",
				DataLinkUsername: "user-non-retry",
				DataLinkPassword: "secret-password",
				Sandbox:          true,
			})
			c.BaseURL = srv.URL

			start := time.Now()
			err := c.streamDataLink(t.Context(), nil, func(*bufio.Reader) error { return nil })
			elapsed := time.Since(start)

			require.Error(t, err)
			require.False(t, transient.Is(err), "status %d must not be classified transient", status)
			require.NotErrorIs(t, err, transient.ErrUnavailable)
			require.Equal(t, int32(1), hits.Load(), "non-transient status %d must not retry 5x", status)
			require.Less(t, elapsed, time.Second, "non-transient status %d must fail immediately without sleeping", status)
		})
	}
}

func TestStreamDataLinkRetriesHTTP408(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if hits.Add(1) == 1 {
			w.WriteHeader(http.StatusRequestTimeout)
			return
		}
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(srv.Close)

	c := NewDataLinkClient(slog.New(slog.DiscardHandler), &config.CCBillConfig{
		ClientAccNum:     "945280",
		ClientSubAcc:     "0001",
		DataLinkUsername: "user-408-retry",
		DataLinkPassword: "secret-password",
		Sandbox:          true,
	})
	c.BaseURL = srv.URL

	err := c.streamDataLink(t.Context(), nil, func(*bufio.Reader) error { return nil })
	require.NoError(t, err)
	require.Equal(t, int32(2), hits.Load(), "HTTP 408 must be retried rather than failing fast")
}
