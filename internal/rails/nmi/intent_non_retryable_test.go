package nmi

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/internal/config"
	"github.com/open-rails/openrails/internal/db/gen"
	nmiint "github.com/open-rails/openrails/internal/integrations/nmi"
	"github.com/open-rails/openrails/internal/intents"
)

type stubNMIRoundTripper func(*http.Request) (*http.Response, error)

func (f stubNMIRoundTripper) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

type stubNMIResolver struct {
	client *nmiint.NMIClient
}

func (s stubNMIResolver) ResolveNMIClient(context.Context, uuid.UUID, *uuid.UUID) (*nmiint.NMIClient, bool, error) {
	return s.client, true, nil
}

func newTestVaultDiscardClient(t *testing.T, rt stubNMIRoundTripper) *nmiint.NMIClient {
	t.Helper()
	c, err := nmiint.NewAccountClient(slog.New(slog.DiscardHandler), uuid.New(), uuid.New(), "nmi-test", &config.NMIProviderSettings{
		Environment: config.EnvironmentSandbox,
		SecurityKey: "test_sec_key_" + uuid.NewString(),
	})
	require.NoError(t, err)
	c.LoopbackFixture = true
	c.DirectPostURL = "http://127.0.0.1:1/direct"
	c.QueryURL = "http://127.0.0.1:1/query"
	c.V5BaseURL = "http://127.0.0.1:1/api/v5"
	c.UseTransport(rt)
	return c
}

func TestIsPermanentNMIV5Refusal(t *testing.T) {
	for _, status := range []int{http.StatusBadRequest, http.StatusConflict, http.StatusUnprocessableEntity} {
		require.True(t, isPermanentNMIV5Refusal(&nmiint.V5Error{Status: status, Code: "E_INVALID_SUBMISSION"}), "status %d should be permanent refusal", status)
	}
	for _, status := range []int{http.StatusUnauthorized, http.StatusForbidden, http.StatusNotFound, http.StatusRequestTimeout, http.StatusTooManyRequests, http.StatusInternalServerError} {
		require.False(t, isPermanentNMIV5Refusal(&nmiint.V5Error{Status: status, Code: "ERR"}), "status %d must not be permanent refusal", status)
	}
	require.False(t, isPermanentNMIV5Refusal(errors.New("plain error")))
}

func TestNMIVaultDiscardNonRetryableRefusals(t *testing.T) {
	pspID := uuid.New()
	payload, err := json.Marshal(intents.NMIVaultDiscardPayload{VaultID: "vault_123"})
	require.NoError(t, err)
	baseIntent := gen.BillingAction{
		ID:         uuid.New(),
		MerchantID: uuid.New(),
		PspID:      &pspID,
		Rail:       "nmi",
		Payload:    payload,
		Attempts:   1,
	}

	t.Run("pre-write 401 enforces bounded denial instead of unbounded Retryable", func(t *testing.T) {
		client := newTestVaultDiscardClient(t, func(*http.Request) (*http.Response, error) {
			return &http.Response{
				StatusCode: http.StatusUnauthorized,
				Header:     make(http.Header),
				Body:       io.NopCloser(strings.NewReader(`{"error_code":"E_UNAUTHORIZED","message":"invalid key"}`)),
			}, nil
		})
		h := NewNMIVaultDiscardHandler(stubNMIResolver{client: client})

		intent := baseIntent
		intent.Attempts = 1
		out := h.Execute(t.Context(), intent)
		require.Equal(t, intents.OutcomeRetryable, out.Class)

		intent.Attempts = nmiDenialMaxAttempts
		out = h.Execute(t.Context(), intent)
		require.Equal(t, intents.OutcomeTerminal, out.Class)
	})

	t.Run("DELETE 400 permanent refusal fails terminally when vault still present", func(t *testing.T) {
		client := newTestVaultDiscardClient(t, func(r *http.Request) (*http.Response, error) {
			if r.Method == http.MethodGet {
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     make(http.Header),
					Body:       io.NopCloser(strings.NewReader(`{"id":"vault_123"}`)),
				}, nil
			}
			return &http.Response{
				StatusCode: http.StatusBadRequest,
				Header:     make(http.Header),
				Body:       io.NopCloser(strings.NewReader(`{"error_code":"E_INVALID_SUBMISSION","message":"cannot delete vault"}`)),
			}, nil
		})
		h := NewNMIVaultDiscardHandler(stubNMIResolver{client: client})

		out := h.Execute(t.Context(), baseIntent)
		require.Equal(t, intents.OutcomeTerminal, out.Class, "permanent 400 DELETE refusal must be Terminal, not Ambiguous ping-pong")
	})

	t.Run("DELETE 500 stays Ambiguous for verifier", func(t *testing.T) {
		client := newTestVaultDiscardClient(t, func(r *http.Request) (*http.Response, error) {
			if r.Method == http.MethodGet {
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     make(http.Header),
					Body:       io.NopCloser(strings.NewReader(`{"id":"vault_123"}`)),
				}, nil
			}
			return &http.Response{
				StatusCode: http.StatusInternalServerError,
				Header:     make(http.Header),
				Body:       io.NopCloser(strings.NewReader(`internal error`)),
			}, nil
		})
		h := NewNMIVaultDiscardHandler(stubNMIResolver{client: client})

		out := h.Execute(t.Context(), baseIntent)
		require.Equal(t, intents.OutcomeAmbiguous, out.Class)
	})

	t.Run("DELETE 400 with failed post-refusal re-read stays Ambiguous", func(t *testing.T) {
		var getCalls int
		client := newTestVaultDiscardClient(t, func(r *http.Request) (*http.Response, error) {
			if r.Method == http.MethodGet {
				getCalls++
				if getCalls == 1 {
					return &http.Response{
						StatusCode: http.StatusOK,
						Header:     make(http.Header),
						Body:       io.NopCloser(strings.NewReader(`{"id":"vault_123"}`)),
					}, nil
				}
				return &http.Response{
					StatusCode: http.StatusServiceUnavailable,
					Header:     make(http.Header),
					Body:       io.NopCloser(strings.NewReader(`service unavailable`)),
				}, nil
			}
			return &http.Response{
				StatusCode: http.StatusBadRequest,
				Header:     make(http.Header),
				Body:       io.NopCloser(strings.NewReader(`{"error_code":"E_INVALID_SUBMISSION","message":"cannot delete vault"}`)),
			}, nil
		})
		h := NewNMIVaultDiscardHandler(stubNMIResolver{client: client})

		out := h.Execute(t.Context(), baseIntent)
		require.Equal(t, intents.OutcomeAmbiguous, out.Class, "failed post-refusal re-read must stay Ambiguous, not fall through to Terminal")
	})
}

func TestNMISchedulePauseDirectPostClassification(t *testing.T) {
	payload := intents.NMISchedulePausePayload{RailSubscriptionID: "sub_999", Paused: true}

	t.Run("Direct Post 300 Authentication Failed wraps ErrCredentialsRejected with bounded retries", func(t *testing.T) {
		client := newTestVaultDiscardClient(t, func(*http.Request) (*http.Response, error) {
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     make(http.Header),
				Body:       io.NopCloser(strings.NewReader("response=3&responsetext=Authentication+Failed&response_code=300")),
			}, nil
		})
		err := client.SetRecurringSubscriptionPaused(t.Context(), "sub_999", true)
		require.ErrorIs(t, err, nmiint.ErrCredentialsRejected)

		h := NewNMISchedulePauseHandler(nil, nil, nil)
		out1 := h.classifyPauseWriteError(t.Context(), client, gen.BillingAction{ID: uuid.New(), Attempts: 1}, payload, err)
		require.Equal(t, intents.OutcomeRetryable, out1.Class)

		out3 := h.classifyPauseWriteError(t.Context(), client, gen.BillingAction{ID: uuid.New(), Attempts: nmiDenialMaxAttempts}, payload, err)
		require.Equal(t, intents.OutcomeTerminal, out3.Class)
	})

	t.Run("Direct Post transient processor codes 400/410/440 stay Ambiguous", func(t *testing.T) {
		h := NewNMISchedulePauseHandler(nil, nil, nil)
		for _, code := range []string{"400", "410", "440"} {
			client := newTestVaultDiscardClient(t, func(*http.Request) (*http.Response, error) {
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     make(http.Header),
					Body:       io.NopCloser(strings.NewReader("response=3&responsetext=Processor+error&response_code=" + code)),
				}, nil
			})
			err := client.SetRecurringSubscriptionPaused(t.Context(), "sub_999", true)
			require.True(t, nmiint.IsTransportAmbiguous(err), "code %s must be marked ambiguous", code)
			out := h.classifyPauseWriteError(t.Context(), client, gen.BillingAction{ID: uuid.New(), Attempts: 1}, payload, err)
			require.Equal(t, intents.OutcomeAmbiguous, out.Class, "code %s must stay Ambiguous, never Terminal on attempt 1", code)
		}
	})

	t.Run("Direct Post unclassified 300 stays Ambiguous", func(t *testing.T) {
		client := newTestVaultDiscardClient(t, func(*http.Request) (*http.Response, error) {
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     make(http.Header),
				Body:       io.NopCloser(strings.NewReader("response=3&responsetext=Gateway+error&response_code=300")),
			}, nil
		})
		err := client.SetRecurringSubscriptionPaused(t.Context(), "sub_999", true)
		h := NewNMISchedulePauseHandler(nil, nil, nil)
		out := h.classifyPauseWriteError(t.Context(), client, gen.BillingAction{ID: uuid.New(), Attempts: 1}, payload, err)
		require.Equal(t, intents.OutcomeAmbiguous, out.Class)
	})

	t.Run("Direct Post permanent refusal returns Terminal when confirmed unsettled and Ambiguous when re-read fails", func(t *testing.T) {
		clientUnsettled := newTestVaultDiscardClient(t, func(r *http.Request) (*http.Response, error) {
			if r.Method == http.MethodGet {
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     make(http.Header),
					Body:       io.NopCloser(strings.NewReader(`{"id":"sub_999","paused_subscription":false}`)),
				}, nil
			}
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     make(http.Header),
				Body:       io.NopCloser(strings.NewReader("response=3&responsetext=Invalid+subscription_id&response_code=300")),
			}, nil
		})
		err := clientUnsettled.SetRecurringSubscriptionPaused(t.Context(), "sub_999", true)
		require.ErrorIs(t, err, nmiint.ErrDirectPostRefused)

		h := NewNMISchedulePauseHandler(nil, nil, nil)
		outTerm := h.classifyPauseWriteError(t.Context(), clientUnsettled, gen.BillingAction{ID: uuid.New(), Attempts: 1}, payload, err)
		require.Equal(t, intents.OutcomeTerminal, outTerm.Class)

		clientReadFail := newTestVaultDiscardClient(t, func(*http.Request) (*http.Response, error) {
			return &http.Response{
				StatusCode: http.StatusServiceUnavailable,
				Header:     make(http.Header),
				Body:       io.NopCloser(strings.NewReader(`unavailable`)),
			}, nil
		})
		outAmb := h.classifyPauseWriteError(t.Context(), clientReadFail, gen.BillingAction{ID: uuid.New(), Attempts: 1}, payload, err)
		require.Equal(t, intents.OutcomeAmbiguous, outAmb.Class)
	})
}
