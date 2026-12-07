package nmi

import (
	"io"
	"log/slog"
	"net/http"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/internal/config"
	"github.com/open-rails/openrails/internal/providerposture"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestCheckPostureClassifiesPermanentRefusalsAsRefused(t *testing.T) {
	newClient := func(rt roundTripFunc) *NMIClient {
		c, err := NewAccountClient(slog.New(slog.DiscardHandler), uuid.New(), uuid.New(), "nmi-live", &config.NMIProviderSettings{
			Environment: config.EnvironmentLive,
			SecurityKey: "dead_key_" + uuid.NewString(),
		})
		require.NoError(t, err)
		c.UseTransport(rt)
		return c
	}

	refusedCases := []struct {
		name   string
		status int
		body   string
	}{
		{name: "HTTP 401 unauthorized", status: http.StatusUnauthorized},
		{name: "HTTP 403 forbidden", status: http.StatusForbidden},
		{name: "XML authentication failed", status: http.StatusOK, body: "<nm_response><error_response>Authentication Failed</error_response></nm_response>"},
		{name: "HTTP 400 bad request", status: http.StatusBadRequest},
		{name: "HTTP 404 not found", status: http.StatusNotFound},
		{name: "HTTP 422 unprocessable entity", status: http.StatusUnprocessableEntity},
	}

	for _, tc := range refusedCases {
		t.Run("refused/"+tc.name, func(t *testing.T) {
			c := newClient(func(*http.Request) (*http.Response, error) {
				return &http.Response{
					StatusCode: tc.status,
					Header:     make(http.Header),
					Body:       io.NopCloser(strings.NewReader(tc.body)),
				}, nil
			})
			verdict, err := c.CheckPosture(t.Context())
			require.Error(t, err)
			require.Equal(t, providerposture.Refused, verdict)
		})
	}

	transientCases := []struct {
		name   string
		status int
	}{
		{name: "HTTP 500 internal server error", status: http.StatusInternalServerError},
		{name: "HTTP 503 service unavailable", status: http.StatusServiceUnavailable},
		{name: "HTTP 408 request timeout", status: http.StatusRequestTimeout},
	}

	for _, tc := range transientCases {
		t.Run("unknown/"+tc.name, func(t *testing.T) {
			c := newClient(func(*http.Request) (*http.Response, error) {
				return &http.Response{
					StatusCode: tc.status,
					Header:     make(http.Header),
					Body:       io.NopCloser(strings.NewReader("")),
				}, nil
			})
			verdict, err := c.CheckPosture(t.Context())
			require.Error(t, err)
			require.Equal(t, providerposture.Unknown, verdict)
		})
	}
}
