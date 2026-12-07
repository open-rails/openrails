package nmi

import (
	"encoding/xml"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/internal/nmimock"
	"github.com/open-rails/openrails/internal/rails"
)

func TestV5NotFoundClassification(t *testing.T) {
	cases := []struct {
		name         string
		body         string
		wantMissing  bool
		wantCode     string
		wantMessage  string
		wantSubFound bool
		wantSubErr   bool
	}{
		{
			name:         "live_E_RESOURCE_NOT_FOUND_is_ErrV5Missing",
			body:         `{"type":"inputError","error_code":"E_RESOURCE_NOT_FOUND","message":"Subscription not found"}`,
			wantMissing:  true,
			wantSubFound: false,
			wantSubErr:   false,
		},
		{
			name:         "legacy_E_NOT_FOUND_is_ErrV5Missing",
			body:         `{"type":"notFound","error_code":"E_NOT_FOUND","message":"not found"}`,
			wantMissing:  true,
			wantSubFound: false,
			wantSubErr:   false,
		},
		{
			name:         "E_ROUTE_NOT_FOUND_preserves_V5Error_and_is_not_missing",
			body:         `{"type":"notFound","error_code":"E_ROUTE_NOT_FOUND","message":"Route not found"}`,
			wantMissing:  false,
			wantCode:     "E_ROUTE_NOT_FOUND",
			wantMessage:  "Route not found",
			wantSubFound: false,
			wantSubErr:   true,
		},
		{
			name:         "non_JSON_proxy_404_preserves_V5Error_without_code",
			body:         `<html><body>404 Not Found</body></html>`,
			wantMissing:  false,
			wantCode:     "",
			wantMessage:  "",
			wantSubFound: false,
			wantSubErr:   true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			gateway := nmimock.NewUnstarted(nmimock.Options{})
			gateway.Intercept(func(r *http.Request) bool {
				return strings.HasPrefix(r.URL.Path, "/api/v5/")
			}, func(r *http.Request, _ func() *http.Response) (*http.Response, error) {
				return &http.Response{
					StatusCode: http.StatusNotFound,
					Header:     http.Header{"Content-Type": {"application/json"}},
					Body:       io.NopCloser(strings.NewReader(tc.body)),
					Request:    r,
				}, nil
			})
			client := testBulkClient(t, gateway)

			// Direct sendV5Request classification.
			err := client.sendV5Request(t.Context(), http.MethodGet, "/subscriptions/sub_123", nil, &V5Subscription{})
			require.Error(t, err)
			require.ErrorIs(t, err, ErrV5NotFound)
			require.ErrorIs(t, err, rails.ErrNotFound)
			require.NotErrorIs(t, err, rails.ErrCardRefused)

			if tc.wantMissing {
				require.ErrorIs(t, err, ErrV5Missing)
				require.ErrorIs(t, err, rails.ErrVaultMissing)
			} else {
				require.NotErrorIs(t, err, ErrV5Missing)
				require.ErrorIs(t, err, ErrV5Refused)
				var v5Err *V5Error
				require.ErrorAs(t, err, &v5Err)
				require.Equal(t, http.StatusNotFound, v5Err.Status)
				require.Equal(t, http.StatusNotFound, v5Err.HTTPStatus())
				require.Equal(t, tc.wantCode, v5Err.Code)
				require.Equal(t, tc.wantMessage, v5Err.Message)
				require.True(t, v5Err.RequestRejected())
				require.False(t, v5Err.CardRefused())
			}

			// GetSubscription behavior.
			sub, found, subErr := client.GetSubscription(t.Context(), "sub_123")
			require.Equal(t, tc.wantSubFound, found)
			require.Empty(t, sub.ID)
			if tc.wantSubErr {
				require.Error(t, subErr)
				require.ErrorIs(t, subErr, ErrV5NotFound)
				var v5Err *V5Error
				require.ErrorAs(t, subErr, &v5Err)
				require.Equal(t, tc.wantCode, v5Err.Code)
			} else {
				require.NoError(t, subErr)
			}

			// GetCustomerForErasure behavior.
			_, custFound, custErr := client.GetCustomerForErasure(t.Context(), "vault_123")
			require.False(t, custFound)
			if tc.wantMissing {
				require.NoError(t, custErr)
			} else {
				require.Error(t, custErr)
				require.ErrorIs(t, custErr, ErrV5NotFound)
			}
		})
	}
}

func TestV5ErrorCardRefusedClassification(t *testing.T) {
	cases := []struct {
		name            string
		err             *V5Error
		wantCardRefused bool
	}{
		{
			name:            "400_E_GENERIC_ERROR_is_card_refused",
			err:             &V5Error{Status: http.StatusBadRequest, Code: "E_GENERIC_ERROR"},
			wantCardRefused: true,
		},
		{
			name:            "400_E_INVALID_is_card_refused",
			err:             &V5Error{Status: http.StatusBadRequest, Code: "E_INVALID"},
			wantCardRefused: true,
		},
		{
			name:            "400_E_INVALID_SUBMISSION_is_not_card_refused",
			err:             &V5Error{Status: http.StatusBadRequest, Code: "E_INVALID_SUBMISSION"},
			wantCardRefused: false,
		},
		{
			name:            "400_empty_code_is_not_card_refused",
			err:             &V5Error{Status: http.StatusBadRequest, Code: ""},
			wantCardRefused: false,
		},
		{
			name:            "400_unrecognized_code_is_not_card_refused",
			err:             &V5Error{Status: http.StatusBadRequest, Code: "E_SOMETHING_ELSE"},
			wantCardRefused: false,
		},
		{
			name:            "404_E_ROUTE_NOT_FOUND_is_not_card_refused",
			err:             &V5Error{Status: http.StatusNotFound, Code: "E_ROUTE_NOT_FOUND", cause: ErrV5NotFound},
			wantCardRefused: false,
		},
		{
			name:            "404_empty_code_is_not_card_refused",
			err:             &V5Error{Status: http.StatusNotFound, cause: ErrV5NotFound},
			wantCardRefused: false,
		},
		{
			name:            "405_method_not_allowed_is_not_card_refused",
			err:             &V5Error{Status: http.StatusMethodNotAllowed, Code: "E_GENERIC_ERROR"},
			wantCardRefused: false,
		},
		{
			name:            "408_request_timeout_is_not_card_refused",
			err:             &V5Error{Status: http.StatusRequestTimeout, Code: "E_GENERIC_ERROR"},
			wantCardRefused: false,
		},
		{
			name:            "409_conflict_is_not_card_refused",
			err:             &V5Error{Status: http.StatusConflict, Code: "E_GENERIC_ERROR"},
			wantCardRefused: false,
		},
		{
			name:            "413_payload_too_large_is_not_card_refused",
			err:             &V5Error{Status: http.StatusRequestEntityTooLarge, Code: "E_GENERIC_ERROR"},
			wantCardRefused: false,
		},
		{
			name:            "415_unsupported_media_type_is_not_card_refused",
			err:             &V5Error{Status: http.StatusUnsupportedMediaType, Code: "E_GENERIC_ERROR"},
			wantCardRefused: false,
		},
		{
			name:            "422_unprocessable_is_not_card_refused",
			err:             &V5Error{Status: http.StatusUnprocessableEntity, Code: "E_GENERIC_ERROR"},
			wantCardRefused: false,
		},
		{
			name:            "401_unauthorized_is_not_card_refused",
			err:             &V5Error{Status: http.StatusUnauthorized, Code: "E_UNAUTHORIZED", cause: ErrCredentialsRejected},
			wantCardRefused: false,
		},
		{
			name:            "429_rate_limited_is_not_card_refused",
			err:             &V5Error{Status: http.StatusTooManyRequests, Code: "E_RATE_LIMITED", cause: ErrRateLimited},
			wantCardRefused: false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			require.Equal(t, tc.wantCardRefused, errors.Is(tc.err, rails.ErrCardRefused))
			if tc.err.Status != http.StatusBadRequest {
				require.True(t, tc.err.RequestRejected(), "every non-400 status must report RequestRejected()")
			}
		})
	}
}

func TestNMIXMLParsesHTMLEntitiesAcrossAllParsers(t *testing.T) {
	t.Run("ParseTransactionReport", func(t *testing.T) {
		raw := `<?xml version="1.0" encoding="UTF-8"?>
<nm_response>
  <transaction>
    <transaction_id>txn-html-1</transaction_id>
    <subscription_id>sub-html-1</subscription_id>
    <order_id>ord-1</order_id>
    <order_description>M&uuml;ller &auml;nd Stra&szlig;e &ecirc;tre O&rsquo;Brien&nbsp;Co &amp; Sons</order_description>
    <currency>USD</currency>
    <action>
      <amount>10.00</amount>
      <action_type>sale</action_type>
      <date>20261201120000</date>
      <success>1</success>
      <response_code>100</response_code>
      <response_text>Approved&nbsp;for&nbsp;M&uuml;ller</response_text>
    </action>
  </transaction>
</nm_response>`
		report, err := ParseTransactionReport(raw)
		require.NoError(t, err)
		require.Len(t, report.Transactions, 1)
		txn := report.Transactions[0]
		require.Equal(t, "txn-html-1", txn.TransactionID)
		require.Equal(t, "Müller änd Straße être O’Brien\u00a0Co & Sons", txn.OrderDescription)
		require.Len(t, txn.Actions, 1)
		require.Equal(t, "Approved\u00a0for\u00a0Müller", txn.Actions[0].ResponseText)
	})

	t.Run("ParseRecurringReport", func(t *testing.T) {
		raw := `<?xml version="1.0" encoding="UTF-8"?>
<nm_response>
  <subscription>
    <subscription_id>sub-1</subscription_id>
    <orderid>ord-1</orderid>
    <ponumber>po-1</ponumber>
    <email>muller@example.com</email>
    <first_name>J&uuml;rgen&nbsp;B&auml;r</first_name>
    <last_name>Wei&szlig;&ecirc; O&rsquo;Neil</last_name>
    <plan><plan_id>gold</plan_id></plan>
  </subscription>
</nm_response>`
		rows, err := ParseRecurringReport(raw)
		require.NoError(t, err)
		require.Len(t, rows, 1)
		require.Equal(t, "Jürgen\u00a0Bär", rows[0].FirstName)
		require.Equal(t, "Weißê O’Neil", rows[0].LastName)
		require.Equal(t, "gold", rows[0].PlanID)
	})

	t.Run("ReadSchedules", func(t *testing.T) {
		gateway := nmimock.NewUnstarted(nmimock.Options{})
		gateway.Intercept(func(r *http.Request) bool {
			return strings.HasSuffix(r.URL.Path, "/query.php")
		}, func(r *http.Request, _ func() *http.Response) (*http.Response, error) {
			xmlBody := `<?xml version="1.0" encoding="UTF-8"?><nm_response><subscription><subscription_id>sub-ent</subscription_id><first_name>M&uuml;ller</first_name><last_name>Gro&szlig;&auml;r&ecirc;&rsquo;&nbsp;</last_name><plan><plan_id>monthly</plan_id></plan><next_charge_date>2026-12-30</next_charge_date></subscription></nm_response>`
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": {"text/xml"}},
				Body:       io.NopCloser(strings.NewReader(xmlBody)),
				Request:    r,
			}, nil
		})
		client := testBulkClient(t, gateway)
		recs, err := client.ReadSchedules(t.Context(), []string{"sub-ent"})
		require.NoError(t, err)
		rec, ok := recs["sub-ent"]
		require.True(t, ok)
		require.Equal(t, "Müller", rec.FirstName)
		require.Equal(t, "Großärê’", rec.LastName)
	})

	t.Run("ProbeCredentials_and_readGatewayTestMode_error_with_entities", func(t *testing.T) {
		gateway := nmimock.NewUnstarted(nmimock.Options{})
		gateway.Intercept(func(r *http.Request) bool {
			return strings.HasSuffix(r.URL.Path, "/query.php")
		}, func(r *http.Request, _ func() *http.Response) (*http.Response, error) {
			xmlBody := `<?xml version="1.0" encoding="UTF-8"?><nm_response><error_response>Authentication&nbsp;failed&rsquo;s&nbsp;security key</error_response></nm_response>`
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": {"text/xml"}},
				Body:       io.NopCloser(strings.NewReader(xmlBody)),
				Request:    r,
			}, nil
		})
		client := testBulkClient(t, gateway)
		err := client.ProbeCredentials(t.Context())
		require.ErrorIs(t, err, ErrCredentialsRejected)

		_, err = client.readGatewayTestMode(t.Context())
		require.ErrorIs(t, err, ErrCredentialsRejected)
	})

	t.Run("ReadEnrollmentEvidence_with_entities", func(t *testing.T) {
		gateway := nmimock.NewUnstarted(nmimock.Options{})
		vault := gateway.AddVault(nmimock.Card{Brand: "visa", Last4: "4242"})
		sched := gateway.AddSchedule(nmimock.Schedule{Vault: vault, Plan: "monthly", Amount: "10.00", Days: 30})
		gateway.Intercept(func(r *http.Request) bool {
			return strings.HasSuffix(r.URL.Path, "/query.php")
		}, func(r *http.Request, _ func() *http.Response) (*http.Response, error) {
			xmlBody := `<?xml version="1.0" encoding="UTF-8"?><nm_response><subscription><subscription_id>` + sched + `</subscription_id><orderid>ord-1</orderid><ponumber>po-1</ponumber><first_name>M&uuml;ller</first_name><last_name>Stra&szlig;e&rsquo;s</last_name><next_charge_date>2026-12-30</next_charge_date><plan><plan_id>monthly</plan_id></plan></subscription></nm_response>`
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": {"text/xml"}},
				Body:       io.NopCloser(strings.NewReader(xmlBody)),
				Request:    r,
			}, nil
		})
		client := testBulkClient(t, gateway)
		ev, found, err := client.ReadEnrollmentEvidence(t.Context(), sched)
		require.NoError(t, err)
		require.True(t, found)
		require.Equal(t, "ord-1", ev.OrderReference)
	})

	t.Run("bare_ampersands_and_numeric_entities_decode_cleanly", func(t *testing.T) {
		raw := `<?xml version="1.0" encoding="UTF-8"?>
<nm_response>
  <transaction>
    <transaction_id>txn-amp-1</transaction_id>
    <order_description>AT&T & B&Q &amp; M&uuml;ller &#39;ok&#x2019; a&b=1</order_description>
    <currency>USD</currency>
  </transaction>
</nm_response>`
		report, err := ParseTransactionReport(raw)
		require.NoError(t, err)
		require.Len(t, report.Transactions, 1)
		require.Equal(t, "AT&T & B&Q & Müller 'ok’ a&b=1", report.Transactions[0].OrderDescription)
	})

	t.Run("strict_mode_rejects_stray_closing_tag_and_unclosed_inner_element", func(t *testing.T) {
		strayClose := `<?xml version="1.0" encoding="UTF-8"?>
<nm_response>
  <transaction>
    <transaction_id>txn-1</transaction_id>
    <order_description>a</b>b</order_description>
  </transaction>
  <transaction>
    <transaction_id>txn-2</transaction_id>
  </transaction>
</nm_response>`
		_, err := ParseTransactionReport(strayClose)
		require.Error(t, err)
		var syntaxErr *xml.SyntaxError
		require.ErrorAs(t, err, &syntaxErr, "stray closing tag must fail strictly instead of silently dropping subsequent transactions")

		unclosedInner := `<?xml version="1.0" encoding="UTF-8"?><nm_response><transaction><transaction_id>1</transaction_id></nm_response>`
		_, err = ParseTransactionReport(unclosedInner)
		require.Error(t, err)
		require.ErrorAs(t, err, &syntaxErr, "unclosed inner element must fail strictly with *xml.SyntaxError")
	})

	t.Run("truncated_XML_still_returns_SyntaxError", func(t *testing.T) {
		_, err := ParseTransactionReport(`<?xml version="1.0" encoding="UTF-8"?><nm_response><transaction><transaction_id>cut-off`)
		require.Error(t, err)
		var syntaxErr *xml.SyntaxError
		require.ErrorAs(t, err, &syntaxErr)
	})
}

func TestProbeSubscriptionStateRejectsMalformed200(t *testing.T) {
	cases := []struct {
		name       string
		status     int
		body       string
		wantState  SubscriptionProbeState
		wantErr    bool
		wantGetErr bool
	}{
		{
			name:      "200_active_is_live",
			status:    http.StatusOK,
			body:      `{"id":"sub_123","delayed_condition":"active"}`,
			wantState: SubscriptionStateLive,
		},
		{
			name:      "200_inactive_is_tombstone",
			status:    http.StatusOK,
			body:      `{"id":"sub_123","delayed_condition":"inactive"}`,
			wantState: SubscriptionStateTombstone,
		},
		{
			name:      "404_E_RESOURCE_NOT_FOUND_is_not_found",
			status:    http.StatusNotFound,
			body:      `{"error_code":"E_RESOURCE_NOT_FOUND","message":"missing"}`,
			wantState: SubscriptionStateNotFound,
		},
		{
			name:      "404_E_NOT_FOUND_is_not_found",
			status:    http.StatusNotFound,
			body:      `{"error_code":"E_NOT_FOUND","message":"missing"}`,
			wantState: SubscriptionStateNotFound,
		},
		{
			name:       "200_empty_body_is_error_never_not_found",
			status:     http.StatusOK,
			body:       ``,
			wantState:  SubscriptionStateUnknown,
			wantErr:    true,
			wantGetErr: true,
		},
		{
			name:       "200_empty_json_object_is_error_never_not_found",
			status:     http.StatusOK,
			body:       `{}`,
			wantState:  SubscriptionStateUnknown,
			wantErr:    true,
			wantGetErr: true,
		},
		{
			name:       "200_inactive_missing_id_is_error_never_not_found",
			status:     http.StatusOK,
			body:       `{"delayed_condition":"inactive"}`,
			wantState:  SubscriptionStateUnknown,
			wantErr:    true,
			wantGetErr: true,
		},
		{
			name:       "200_mismatched_id_is_error_in_probe",
			status:     http.StatusOK,
			body:       `{"id":"sub_other","delayed_condition":"active"}`,
			wantState:  SubscriptionStateUnknown,
			wantErr:    true,
			wantGetErr: false,
		},
		{
			name:       "404_route_not_found_is_error_never_not_found",
			status:     http.StatusNotFound,
			body:       `{"error_code":"E_ROUTE_NOT_FOUND"}`,
			wantState:  SubscriptionStateUnknown,
			wantErr:    true,
			wantGetErr: true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			gateway := nmimock.NewUnstarted(nmimock.Options{})
			gateway.Intercept(func(r *http.Request) bool {
				return strings.HasPrefix(r.URL.Path, "/api/v5/")
			}, func(r *http.Request, _ func() *http.Response) (*http.Response, error) {
				return &http.Response{
					StatusCode: tc.status,
					Header:     http.Header{"Content-Type": {"application/json"}},
					Body:       io.NopCloser(strings.NewReader(tc.body)),
					Request:    r,
				}, nil
			})
			client := testBulkClient(t, gateway)

			_, state, err := client.ProbeSubscriptionState(t.Context(), "sub_123")
			require.Equal(t, tc.wantState, state)
			if tc.wantErr {
				require.Error(t, err)
			} else {
				require.NoError(t, err)
			}

			_, _, getErr := client.GetSubscription(t.Context(), "sub_123")
			if tc.wantGetErr {
				require.Error(t, getErr)
			} else {
				require.NoError(t, getErr)
			}
		})
	}
}
