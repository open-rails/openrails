package stripe

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/internal/config"
	"github.com/open-rails/openrails/internal/controls"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/integrations/stripeapi"
	"github.com/open-rails/openrails/internal/intents"
	"github.com/open-rails/openrails/internal/shared/transient"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

type stubStripeRailSource struct {
	secret string
}

func (s stubStripeRailSource) Armed(context.Context, string) (bool, error) { return true, nil }
func (s stubStripeRailSource) RailConfig(context.Context, string, string) (*config.ResolvedPSP, error) {
	return &config.ResolvedPSP{
		Rail:        "stripe",
		Environment: config.EnvironmentSandbox,
		AccountID:   "acct_test",
		Stripe:      &config.StripeRailConfig{SecretKey: s.secret},
	}, nil
}
func (s stubStripeRailSource) CustodianConfig(context.Context, string, string) (*config.ResolvedCustodian, error) {
	return nil, nil
}

func TestStripeAPIErrorClassification(t *testing.T) {
	for _, status := range []int{http.StatusUnauthorized, http.StatusForbidden} {
		err := &APIError{Status: status, Code: "invalid_api_key", Message: "Invalid API Key"}
		require.ErrorIs(t, err, stripeapi.ErrKeyRefused, "status %d must match ErrKeyRefused", status)
		require.NotErrorIs(t, err, transient.ErrUnavailable, "status %d must not match ErrUnavailable", status)
	}

	for _, status := range []int{http.StatusRequestTimeout, http.StatusTooManyRequests, http.StatusInternalServerError, http.StatusBadGateway, http.StatusServiceUnavailable} {
		err := &APIError{Status: status, Message: "busy"}
		require.ErrorIs(t, err, transient.ErrUnavailable, "status %d must match ErrUnavailable", status)
		require.NotErrorIs(t, err, stripeapi.ErrKeyRefused, "status %d must not match ErrKeyRefused", status)
	}

	for _, status := range []int{http.StatusBadRequest, http.StatusNotFound, http.StatusConflict, http.StatusUnprocessableEntity} {
		err := &APIError{Status: status, Code: "invalid_request_error", Message: "bad request"}
		require.NotErrorIs(t, err, stripeapi.ErrKeyRefused, "status %d must not match ErrKeyRefused", status)
		require.NotErrorIs(t, err, transient.ErrUnavailable, "status %d must not match ErrUnavailable", status)
	}
}

func TestHTTPStripeLivenessProberErrorClassification(t *testing.T) {
	probeWith := func(status int, body string) (StripeLivenessRecord, error) {
		p := &HTTPStripeLivenessProber{
			SecretKey: "sk_test_123",
			HTTPClient: &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
				return &http.Response{
					StatusCode: status,
					Header:     make(http.Header),
					Body:       io.NopCloser(strings.NewReader(body)),
				}, nil
			})},
		}
		return p.ProbeSubscription(t.Context(), "sub_123")
	}

	t.Run("401 and 403 classify as ErrKeyRefused", func(t *testing.T) {
		for _, status := range []int{http.StatusUnauthorized, http.StatusForbidden} {
			_, err := probeWith(status, `{"error":{"message":"Invalid key"}}`)
			require.ErrorIs(t, err, stripeapi.ErrKeyRefused)
			require.NotErrorIs(t, err, transient.ErrUnavailable)
		}
	})

	t.Run("429 and 5xx classify as transient.ErrUnavailable", func(t *testing.T) {
		for _, status := range []int{http.StatusTooManyRequests, http.StatusInternalServerError, http.StatusBadGateway} {
			_, err := probeWith(status, `{"error":{"message":"try later"}}`)
			require.ErrorIs(t, err, transient.ErrUnavailable)
			require.NotErrorIs(t, err, stripeapi.ErrKeyRefused)
		}
	})

	t.Run("permanent 4xx returns typed APIError without ErrUnavailable or ErrKeyRefused", func(t *testing.T) {
		for _, status := range []int{http.StatusBadRequest, http.StatusNotFound, http.StatusUnprocessableEntity} {
			_, err := probeWith(status, `{"error":{"code":"invalid_request","message":"bad param"}}`)
			require.Error(t, err)
			require.NotErrorIs(t, err, transient.ErrUnavailable)
			require.NotErrorIs(t, err, stripeapi.ErrKeyRefused)
			var apiErr *APIError
			require.True(t, errors.As(err, &apiErr))
			require.Equal(t, status, apiErr.Status)
		}
	})

	t.Run("404 resource_missing still reports Found=false without error", func(t *testing.T) {
		rec, err := probeWith(http.StatusNotFound, `{"error":{"code":"resource_missing","message":"No such subscription"}}`)
		require.NoError(t, err)
		require.False(t, rec.Found)
	})
}

func TestStripePaymentMethodDomainPreWriteAuthBoundedDenial(t *testing.T) {
	pspID := uuid.New()
	payload, err := json.Marshal(intents.StripePaymentMethodDomainPayload{DomainName: "pay.example.com"})
	require.NoError(t, err)

	makeHandler := func(rt roundTripFunc) *StripePaymentMethodDomainHandler {
		return NewStripePaymentMethodDomainHandler(
			stubStripeRailSource{secret: "sk_test_key"},
			stripeapi.NewFactory(rt, controls.Fixed(controls.Full)),
		)
	}

	h := makeHandler(func(*http.Request) (*http.Response, error) {
		return &http.Response{
			StatusCode: http.StatusUnauthorized,
			Header:     make(http.Header),
			Body:       io.NopCloser(strings.NewReader(`{"error":{"message":"Invalid API key"}}`)),
		}, nil
	})

	intent := gen.BillingAction{
		ID:             uuid.New(),
		MerchantID:     uuid.New(),
		PspID:          &pspID,
		Payload:        payload,
		IdempotencyKey: "domain:1",
		Attempts:       1,
	}

	out := h.Execute(t.Context(), intent)
	require.Equal(t, intents.OutcomeRetryable, out.Class, "attempt 1 on 401 should retry cleanly")

	intent.Attempts = stripeDomainDenialMaxAttempts
	out = h.Execute(t.Context(), intent)
	require.Equal(t, intents.OutcomeTerminal, out.Class, "exhausted bounded retries on pre-write 401 must fail terminally")

	t.Run("408 write timeout classifies as Ambiguous", func(t *testing.T) {
		out, done := h.classify(intent, http.StatusRequestTimeout, nil, nil)
		require.True(t, done)
		require.Equal(t, intents.OutcomeAmbiguous, out.Class)
	})
}

func TestStripeCancelAndResumeClassifyPermanent4xxTerminally(t *testing.T) {
	activeSubJSON := `{"id":"sub_123","status":"active","cancel_at_period_end":false}`
	cancelAtEndSubJSON := `{"id":"sub_123","status":"active","cancel_at_period_end":true}`
	resumedSubJSON := `{"id":"sub_123","status":"active","cancel_at_period_end":false}`

	t.Run("StripeCancelAdapter permanent 4xx while still active returns Terminal; 409 and failed re-probe stay Ambiguous", func(t *testing.T) {
		rt := roundTripFunc(func(*http.Request) (*http.Response, error) {
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     make(http.Header),
				Body:       io.NopCloser(strings.NewReader(activeSubJSON)),
			}, nil
		})
		adapter := NewStripeCancelAdapter(nil, nil, stripeapi.NewFactory(rt, controls.Fixed(controls.Full)), nil)
		intent := gen.BillingAction{ID: uuid.New(), Attempts: 1}

		for _, status := range []int{http.StatusBadRequest, http.StatusUnprocessableEntity} {
			out := adapter.classifyCancelWrite(t.Context(), intent, "sk_test_123", "sub_123", "end", status, "invalid_request", "cannot cancel", nil)
			require.Equal(t, intents.OutcomeTerminal, out.Class, "status %d must fail terminally instead of Ambiguous ping-pong", status)
		}

		// HTTP 409 Conflict (e.g. idempotency_key_in_use) must NOT be Terminal.
		out409 := adapter.classifyCancelWrite(t.Context(), intent, "sk_test_123", "sub_123", "end", http.StatusConflict, "idempotency_key_in_use", "in progress", nil)
		require.Equal(t, intents.OutcomeAmbiguous, out409.Class)

		out500 := adapter.classifyCancelWrite(t.Context(), intent, "sk_test_123", "sub_123", "end", http.StatusInternalServerError, "", "boom", nil)
		require.Equal(t, intents.OutcomeAmbiguous, out500.Class)

		out408 := adapter.classifyCancelWrite(t.Context(), intent, "sk_test_123", "sub_123", "end", http.StatusRequestTimeout, "", "timeout", nil)
		require.Equal(t, intents.OutcomeAmbiguous, out408.Class)

		// Post-refusal re-probe failure must stay Ambiguous, never fall through to Terminal.
		rtProbeFail := roundTripFunc(func(*http.Request) (*http.Response, error) {
			return &http.Response{
				StatusCode: http.StatusServiceUnavailable,
				Header:     make(http.Header),
				Body:       io.NopCloser(strings.NewReader(`{"error":{"message":"unavailable"}}`)),
			}, nil
		})
		adapterProbeFail := NewStripeCancelAdapter(nil, nil, stripeapi.NewFactory(rtProbeFail, controls.Fixed(controls.Full)), nil)
		outProbeFail := adapterProbeFail.classifyCancelWrite(t.Context(), intent, "sk_test_123", "sub_123", "end", http.StatusBadRequest, "invalid_request", "bad request", nil)
		require.Equal(t, intents.OutcomeAmbiguous, outProbeFail.Class)
	})

	t.Run("StripeResumeHandler permanent 4xx while still canceling returns Terminal; 409 and failed re-probe stay Ambiguous; race settled returns Succeeded", func(t *testing.T) {
		rtStillCanceling := roundTripFunc(func(*http.Request) (*http.Response, error) {
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     make(http.Header),
				Body:       io.NopCloser(strings.NewReader(cancelAtEndSubJSON)),
			}, nil
		})
		h := NewStripeResumeHandler(nil, nil, stripeapi.NewFactory(rtStillCanceling, controls.Fixed(controls.Full)), nil)
		intent := gen.BillingAction{ID: uuid.New(), Attempts: 1}

		for _, status := range []int{http.StatusBadRequest, http.StatusUnprocessableEntity} {
			out := h.classifyResumeWrite(t.Context(), intent, "sk_test_123", "sub_123", status, "cannot resume", nil)
			require.Equal(t, intents.OutcomeTerminal, out.Class, "status %d must fail terminally", status)
		}

		// HTTP 409 Conflict must NOT be Terminal.
		out409 := h.classifyResumeWrite(t.Context(), intent, "sk_test_123", "sub_123", http.StatusConflict, "idempotency conflict", nil)
		require.Equal(t, intents.OutcomeAmbiguous, out409.Class)

		out500 := h.classifyResumeWrite(t.Context(), intent, "sk_test_123", "sub_123", http.StatusInternalServerError, "boom", nil)
		require.Equal(t, intents.OutcomeAmbiguous, out500.Class)

		// Post-refusal re-probe failure must stay Ambiguous.
		rtProbeFail := roundTripFunc(func(*http.Request) (*http.Response, error) {
			return &http.Response{
				StatusCode: http.StatusBadGateway,
				Header:     make(http.Header),
				Body:       io.NopCloser(strings.NewReader(`bad gateway`)),
			}, nil
		})
		hProbeFail := NewStripeResumeHandler(nil, nil, stripeapi.NewFactory(rtProbeFail, controls.Fixed(controls.Full)), nil)
		outProbeFail := hProbeFail.classifyResumeWrite(t.Context(), intent, "sk_test_123", "sub_123", http.StatusBadRequest, "bad request", nil)
		require.Equal(t, intents.OutcomeAmbiguous, outProbeFail.Class)

		rtAlreadyResumed := roundTripFunc(func(*http.Request) (*http.Response, error) {
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     make(http.Header),
				Body:       io.NopCloser(strings.NewReader(resumedSubJSON)),
			}, nil
		})
		hRace := NewStripeResumeHandler(nil, nil, stripeapi.NewFactory(rtAlreadyResumed, controls.Fixed(controls.Full)), nil)
		outRace := hRace.classifyResumeWrite(t.Context(), intent, "sk_test_123", "sub_123", http.StatusBadRequest, "already active", nil)
		require.Equal(t, intents.OutcomeSucceeded, outRace.Class)
	})
}
