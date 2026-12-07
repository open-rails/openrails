package nmi

import (
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestProbeCredentialsBoundsDateWindow(t *testing.T) {
	var got url.Values
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		require.NoError(t, err)
		form, err := url.ParseQuery(string(body))
		require.NoError(t, err)
		got = form
		w.Header().Set("Content-Type", "text/xml")
		_, _ = w.Write([]byte(`<nm_response></nm_response>`))
	}))
	defer srv.Close()

	client := &NMIClient{
		SecurityKey: "test-key",
		QueryURL:    srv.URL + "/api/query.php",
		httpClient:  srv.Client(),
	}

	require.NoError(t, client.ProbeCredentials(t.Context()))
	require.Equal(t, "transaction", got.Get("report_type"))
	require.Equal(t, "1", got.Get("result_limit"))
	require.Equal(t, "test-key", got.Get("security_key"))

	start, err := time.Parse(QueryTimeFormat, got.Get("start_date"))
	require.NoError(t, err, "start_date must be YYYYMMDDHHMMSS")
	end, err := time.Parse(QueryTimeFormat, got.Get("end_date"))
	require.NoError(t, err, "end_date must be YYYYMMDDHHMMSS")
	require.Equal(t, time.Hour, end.Sub(start), "probe window must be bounded to 1 hour")
}
