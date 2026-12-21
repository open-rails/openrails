package nmi

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/incidents"
	nmiint "github.com/open-rails/openrails/internal/integrations/nmi"
	"github.com/open-rails/openrails/internal/intents"
	"github.com/open-rails/openrails/internal/modules/payments"
	"github.com/open-rails/openrails/internal/providerposture"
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
	c, err := nmiint.NewAccountClient(slog.New(slog.DiscardHandler), uuid.New(), uuid.New(), "nmi-test", &billing.NMIPSP{
		Environment: billing.EnvironmentSandbox,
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

func TestNMIWriteErrorOutcomes(t *testing.T) {
	// The provider still has the target on the read after a deterministic refusal.
	client := newTestVaultDiscardClient(t, func(r *http.Request) (*http.Response, error) {
		require.Equal(t, http.MethodGet, r.Method)
		body := `{"id":"sub_999","paused_subscription":false}`
		if strings.Contains(r.URL.Path, "customers") {
			body = `{"id":"vault_123"}`
		}
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     make(http.Header),
			Body:       io.NopCloser(strings.NewReader(body)),
		}, nil
	})
	cancel := &NMICancelAdapter{}
	takeover := &NMIScheduleTakeoverHandler{}
	pause := &NMISchedulePauseHandler{}
	source := &NMIPaymentSourceUpdateHandler{}
	pspID := uuid.New()
	intent := gen.BillingAction{ID: uuid.New(), MerchantID: uuid.New(), PspID: &pspID, Attempts: 1}

	handlers := []struct {
		name string
		run  func(gen.BillingAction, error) intents.Outcome
	}{
		{"card_delete", cardDeleteWriteOutcome},
		{"retired_delete", retiredDeleteWriteOutcome},
		{"cancel", func(in gen.BillingAction, err error) intents.Outcome {
			return cancel.deleteWriteOutcome(t.Context(), client, in, "sub_999", err)
		}},
		{"takeover", func(in gen.BillingAction, err error) intents.Outcome {
			return takeover.deleteWriteOutcome(t.Context(), client, in, intents.NMIScheduleTakeoverPayload{RailSubscriptionID: "sub_999"}, err)
		}},
		{"vault_discard", func(in gen.BillingAction, err error) intents.Outcome {
			return vaultDiscardWriteOutcome(t.Context(), client, in, intents.NMIVaultDiscardPayload{VaultID: "vault_123"}, err)
		}},
		{"schedule_pause", func(in gen.BillingAction, err error) intents.Outcome {
			return pause.classifyPauseWriteError(t.Context(), client, in, intents.NMISchedulePausePayload{RailSubscriptionID: "sub_999", Paused: true}, err)
		}},
		{"payment_source", func(in gen.BillingAction, err error) intents.Outcome {
			return source.writeErrorOutcome(t.Context(), in, intents.NMIPaymentSourceUpdatePayload{}, "vault_123", err)
		}},
	}

	type expectedOutcome struct {
		class        intents.OutcomeClass
		beforeEffect bool
		pspHold      bool
	}
	retry := expectedOutcome{class: intents.OutcomeRetryable}
	ambiguous := expectedOutcome{class: intents.OutcomeAmbiguous}
	terminal := expectedOutcome{class: intents.OutcomeTerminal}
	parked := expectedOutcome{class: intents.OutcomeParked}
	parkedBeforeEffect := expectedOutcome{class: intents.OutcomeParked, beforeEffect: true}
	held := expectedOutcome{class: intents.OutcomeParked, pspHold: true}
	heldBeforeEffect := expectedOutcome{class: intents.OutcomeParked, beforeEffect: true, pspHold: true}

	// Unhandled NMI errors retain each handler's default outcome.
	type outcomes = [7]expectedOutcome
	fallback := outcomes{retry, ambiguous, ambiguous, ambiguous, ambiguous, ambiguous, terminal}
	preflight := outcomes{retry, retry, retry, retry, retry, retry, retry}
	cases := []struct {
		name string
		err  error
		want outcomes
	}{
		{"readonly", nmiint.ErrProviderReadOnly, outcomes{parkedBeforeEffect, parkedBeforeEffect, parkedBeforeEffect, parkedBeforeEffect, parkedBeforeEffect, parkedBeforeEffect, parked}},
		{"readonly not dispatched", errors.Join(nmiint.ErrNotDispatched, nmiint.ErrProviderReadOnly), outcomes{parkedBeforeEffect, parkedBeforeEffect, parkedBeforeEffect, parkedBeforeEffect, parkedBeforeEffect, parkedBeforeEffect, parked}},
		{"disarmed", providerposture.ErrDisarmed, outcomes{heldBeforeEffect, heldBeforeEffect, heldBeforeEffect, heldBeforeEffect, heldBeforeEffect, heldBeforeEffect, terminal}},
		{"disarmed not dispatched", errors.Join(nmiint.ErrNotDispatched, providerposture.ErrDisarmed), outcomes{heldBeforeEffect, heldBeforeEffect, heldBeforeEffect, heldBeforeEffect, heldBeforeEffect, heldBeforeEffect, retry}},
		{"credentials rejected", nmiint.ErrCredentialsRejected, outcomes{held, held, heldBeforeEffect, heldBeforeEffect, heldBeforeEffect, heldBeforeEffect, heldBeforeEffect}},
		{"credentials rejected before dispatch", errors.Join(nmiint.ErrNotDispatched, nmiint.ErrCredentialsRejected), outcomes{held, held, heldBeforeEffect, heldBeforeEffect, heldBeforeEffect, heldBeforeEffect, heldBeforeEffect}},
		{"v5 credentials rejected", errors.Join(nmiint.ErrCredentialsRejected, &nmiint.V5Error{Status: http.StatusUnauthorized, Code: "E_UNAUTHORIZED"}), outcomes{held, held, heldBeforeEffect, heldBeforeEffect, heldBeforeEffect, heldBeforeEffect, heldBeforeEffect}},
		{"not dispatched", fmt.Errorf("request failed: %w", nmiint.ErrNotDispatched), preflight},
		{"rate limited", nmiint.ErrRateLimited, fallback},
		{"rate limited before dispatch", errors.Join(nmiint.ErrNotDispatched, nmiint.ErrRateLimited), preflight},
		{"direct post refused", nmiint.ErrDirectPostRefused, outcomes{retry, ambiguous, ambiguous, ambiguous, ambiguous, terminal, terminal}},
		{"v5 not found", nmiint.ErrV5NotFound, outcomes{ambiguous, ambiguous, ambiguous, ambiguous, ambiguous, ambiguous, terminal}},
		{"v5 missing", errors.Join(nmiint.ErrV5Missing, nmiint.ErrV5NotFound), outcomes{ambiguous, ambiguous, ambiguous, ambiguous, ambiguous, ambiguous, terminal}},
		{"v5 missing sentinel alone", nmiint.ErrV5Missing, fallback},
		{"v5 refusal sentinel alone", nmiint.ErrV5Refused, fallback},
		{"v5 permanent refusal", &nmiint.V5Error{Status: http.StatusUnprocessableEntity, Code: "E_INVALID_SUBMISSION"}, outcomes{terminal, terminal, terminal, terminal, terminal, ambiguous, terminal}},
		{"transport ambiguous", &nmiint.TransportAmbiguousError{Err: io.ErrUnexpectedEOF}, outcomes{ambiguous, ambiguous, ambiguous, ambiguous, ambiguous, ambiguous, ambiguous}},
		{"retired vault unqualified", errors.Join(payments.ErrPaymentMethodVaultUnqualified, nmiint.ErrNotDispatched), outcomes{retry, parkedBeforeEffect, retry, retry, retry, retry, retry}},
		{"retired vault unsafe", payments.ErrPaymentMethodDeleteUnsafe, outcomes{retry, parkedBeforeEffect, ambiguous, ambiguous, ambiguous, ambiguous, terminal}},
		{"response too large", nmiint.ErrResponseTooLarge, fallback},
		{"duplicate transaction", nmiint.ErrDuplicateTransaction, fallback},
		{"sale refused", nmiint.ErrSaleRefused, fallback},
		{"environment mismatch", nmiint.ErrEnvironmentMismatch, fallback},
		{"sale reversed", nmiint.ErrSaleReversed, fallback},
		{"not an invoice receipt", nmiint.ErrNotInvoiceReceipt, fallback},
		{"receipt mismatch", nmiint.ErrReceiptMismatch, fallback},
		{"partial approval", nmiint.ErrPartialApproval, fallback},
		{"customer pagination incomplete", nmiint.ErrCustomerPaginationIncomplete, fallback},
		{"subscription pagination incomplete", nmiint.ErrSubscriptionPaginationIncomplete, fallback},
		{"plain error", errors.New("gateway error"), fallback},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			for i, handler := range handlers {
				out := handler.run(intent, tc.err)
				want := tc.want[i]
				actual := expectedOutcome{out.Class, out.Evidence["destructive_before_effect"] == true, out.Hold.Held()}
				require.Equal(t, want, actual, "%s: %s", handler.name, out.Reason)
				if tc.name == "not dispatched" || tc.name == "rate limited before dispatch" {
					require.ErrorIs(t, tc.err, nmiint.ErrNotDispatched)
					require.Contains(t, out.Reason, tc.err.Error(), handler.name)
					require.Equal(t, 1, strings.Count(out.Reason, "not dispatched"), handler.name)
				}
				if want.pspHold {
					require.Equal(t, &pspID, out.Hold.PSP, handler.name)
				}
			}
		})
	}

	t.Run("credentials rejected at the retry limit", func(t *testing.T) {
		intent.Attempts = nmiDenialMaxAttempts
		want := outcomes{held, held, heldBeforeEffect, heldBeforeEffect, heldBeforeEffect, heldBeforeEffect, heldBeforeEffect}
		for i, handler := range handlers {
			out := handler.run(intent, nmiint.ErrCredentialsRejected)
			require.Equal(t, want[i].class, out.Class, handler.name)
		}
		intent.PspID = nil
		require.Equal(t, intents.OutcomeTerminal, cardDeleteWriteOutcome(intent, nmiint.ErrCredentialsRejected).Class)
		require.Equal(t, intents.OutcomeRetryable, retiredDeleteWriteOutcome(intent, nmiint.ErrCredentialsRejected).Class)
	})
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

	t.Run("pre-write 401 holds on the PSP credentials", func(t *testing.T) {
		client := newTestVaultDiscardClient(t, func(*http.Request) (*http.Response, error) {
			return &http.Response{
				StatusCode: http.StatusUnauthorized,
				Header:     make(http.Header),
				Body:       io.NopCloser(strings.NewReader(`{"error_code":"E_UNAUTHORIZED","message":"invalid key"}`)),
			}, nil
		})
		h := NewNMIVaultDiscardHandler(stubNMIResolver{client: client})

		intent := baseIntent
		intent.Attempts = nmiDenialMaxAttempts
		out := h.Execute(t.Context(), intent)
		require.Equal(t, intents.OutcomeParked, out.Class)
		require.Equal(t, incidents.HoldPSPCredentials, out.Hold.Type)
		require.Equal(t, intent.PspID, out.Hold.PSP)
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

func TestNMIDirectPostCredentialRefusal(t *testing.T) {
	const denied = "response=3&response_code=300&responsetext=Authentication+Failed"
	_, err := nmiint.ParseSaleResponse(denied, 100, "USD")
	require.ErrorIs(t, err, nmiint.ErrCredentialsRejected)
	require.ErrorIs(t, err, nmiint.ErrNotDispatched)

	_, err = nmiint.ParseSaleResponse(denied+"&transactionid=123", 100, "USD")
	require.NotErrorIs(t, err, nmiint.ErrCredentialsRejected)
	require.True(t, nmiint.RequiresVerification(err))

	client := newTestVaultDiscardClient(t, func(r *http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(denied)), Request: r}, nil
	})
	require.ErrorIs(t, client.UpdateSubscriptionPaymentSource(t.Context(), "sub_999", "vault_123"), nmiint.ErrCredentialsRejected)
}

func TestNMISchedulePauseDirectPostClassification(t *testing.T) {
	payload := intents.NMISchedulePausePayload{RailSubscriptionID: "sub_999", Paused: true}

	t.Run("Direct Post 300 Authentication Failed holds on the PSP", func(t *testing.T) {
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
		psp := uuid.New()
		out := h.classifyPauseWriteError(t.Context(), client, gen.BillingAction{ID: uuid.New(), PspID: &psp}, payload, err)
		require.Equal(t, intents.OutcomeParked, out.Class)
		require.Equal(t, incidents.HoldPSPCredentials, out.Hold.Type)
		require.Equal(t, &psp, out.Hold.PSP)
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
