package subscriptions

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/config"
	"github.com/open-rails/openrails/internal/controls"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/integrations/stripeapi"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/railresolve"
)

type pspAwareRailSource struct {
	primary *config.ResolvedPSP
	byPSP   map[uuid.UUID]*config.ResolvedPSP
}

func (s *pspAwareRailSource) Armed(context.Context, string) (bool, error) { return true, nil }

func (s *pspAwareRailSource) RailConfig(ctx context.Context, rail, _ string) (*config.ResolvedPSP, error) {
	if rail != string(models.RailStripe) {
		return nil, railresolve.ErrRailNotArmed
	}
	if pspID := db.PSPIDFromContext(ctx); pspID != uuid.Nil {
		if resolved, ok := s.byPSP[pspID]; ok {
			return resolved, nil
		}
		return nil, fmt.Errorf("unexpected psp %s: %w", pspID, railresolve.ErrRailNotArmed)
	}
	return s.primary, nil
}

func (s *pspAwareRailSource) CustodianConfig(context.Context, string, string) (*config.ResolvedCustodian, error) {
	return nil, railresolve.ErrRailNotArmed
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestPushStripeCalendarIntervalsAndNonPrimaryPSP(t *testing.T) {
	primaryPSP := uuid.New()
	secondaryPSP := uuid.New()
	rails := &pspAwareRailSource{
		primary: &config.ResolvedPSP{
			ID: primaryPSP, Rail: models.RailStripe, AccountID: "acct_primary",
			Stripe: &config.StripeRailConfig{SecretKey: "sk_test_primary"},
		},
		byPSP: map[uuid.UUID]*config.ResolvedPSP{
			primaryPSP: {
				ID: primaryPSP, Rail: models.RailStripe, AccountID: "acct_primary",
				Stripe: &config.StripeRailConfig{SecretKey: "sk_test_primary"},
			},
			secondaryPSP: {
				ID: secondaryPSP, Rail: models.RailStripe, AccountID: "acct_secondary",
				Stripe: &config.StripeRailConfig{SecretKey: "sk_test_secondary"},
			},
		},
	}

	start := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	end := time.Date(2026, 4, 1, 0, 0, 0, 0, time.UTC)

	tests := []struct {
		name              string
		months            int
		wantInterval      string
		wantIntervalCount string
	}{
		{name: "quarterly 3-month calendar price", months: 3, wantInterval: "month", wantIntervalCount: "3"},
		{name: "semi-annual 6-month calendar price", months: 6, wantInterval: "month", wantIntervalCount: "6"},
		{name: "annual 12-month calendar price", months: 12, wantInterval: "year", wantIntervalCount: "1"},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var mu sync.Mutex
			var authHeaders []string
			var phasesForm url.Values

			transport := roundTripFunc(func(r *http.Request) (*http.Response, error) {
				if r.Method == http.MethodGet && r.URL.Path == "/v1/account" {
					acct := "acct_primary"
					if r.Header.Get("Authorization") == "Bearer sk_test_secondary" {
						acct = "acct_secondary"
					}
					return &http.Response{
						StatusCode: http.StatusOK,
						Header:     http.Header{"Content-Type": {"application/json"}},
						Request:    r,
						Body:       io.NopCloser(strings.NewReader(`{"object":"account","id":"` + acct + `"}`)),
					}, nil
				}
				if r.Method == http.MethodGet && r.URL.Path == "/v1/balance" {
					return &http.Response{
						StatusCode: http.StatusOK,
						Header:     http.Header{"Content-Type": {"application/json"}},
						Request:    r,
						Body:       io.NopCloser(strings.NewReader(`{"object":"balance","livemode":false}`)),
					}, nil
				}
				var bodyBytes []byte
				if r.Body != nil {
					var err error
					bodyBytes, err = io.ReadAll(r.Body)
					require.NoError(t, err)
				}
				form, err := url.ParseQuery(string(bodyBytes))
				require.NoError(t, err)

				mu.Lock()
				authHeaders = append(authHeaders, r.Header.Get("Authorization"))
				mu.Unlock()

				switch r.URL.Path {
				case "/v1/subscription_schedules":
					require.Equal(t, "sub_secondary_123", form.Get("from_subscription"))
					respJSON := fmt.Sprintf(
						`{"id":"sub_sched_1","subscription":"sub_secondary_123","phases":[{"start_date":%d,"end_date":%d,"items":[{"price":"price_src_secondary","quantity":2}]}]}`,
						start.Unix(), end.Unix(),
					)
					return &http.Response{
						StatusCode: http.StatusOK,
						Header:     http.Header{"Content-Type": {"application/json"}},
						Request:    r,
						Body:       io.NopCloser(strings.NewReader(respJSON)),
					}, nil
				case "/v1/subscription_schedules/sub_sched_1":
					mu.Lock()
					phasesForm = form
					mu.Unlock()
					respJSON := fmt.Sprintf(
						`{"id":"sub_sched_1","subscription":"sub_secondary_123","phases":[{"start_date":%d,"end_date":%d,"items":[{"price":"price_src_secondary","quantity":2}]},{"items":[{"price":"price_dst_secondary","quantity":2}]}]}`,
						start.Unix(), end.Unix(),
					)
					return &http.Response{
						StatusCode: http.StatusOK,
						Header:     http.Header{"Content-Type": {"application/json"}},
						Request:    r,
						Body:       io.NopCloser(strings.NewReader(respJSON)),
					}, nil
				default:
					t.Fatalf("unexpected Stripe request: %s %s", r.Method, r.URL.Path)
					return nil, nil
				}
			})

			mid := uuid.New()
			factory := stripeapi.NewWiredFactory(transport, controls.Fixed(controls.Full))
			factory.RegisterPosture("stripe_primary", mid, primaryPSP, "acct_primary", "sk_test_primary")
			factory.RegisterPosture("stripe_secondary", mid, secondaryPSP, "acct_secondary", "sk_test_secondary")
			stripeSvc := &StripeService{
				StripeClients: factory,
				Rails:         rails,
			}
			svc := &PriceMigrationService{stripe: stripeSvc}

			months := tc.months
			source := &models.Price{
				ID:                    uuid.New(),
				BillingIntervalMonths: &months,
				PSPLinks: map[string]map[string]string{
					"stripe_primary": {
						models.RailKeyRail:          string(models.RailStripe),
						models.RailKeyPSPID:         primaryPSP.String(),
						models.RailKeyStripePriceID: "price_src_primary",
					},
					"stripe_secondary": {
						models.RailKeyRail:          string(models.RailStripe),
						models.RailKeyPSPID:         secondaryPSP.String(),
						models.RailKeyStripePriceID: "price_src_secondary",
					},
				},
			}
			target := &models.Price{
				ID:                    uuid.New(),
				BillingIntervalMonths: &months,
				PSPLinks: map[string]map[string]string{
					"stripe_primary": {
						models.RailKeyRail:          string(models.RailStripe),
						models.RailKeyPSPID:         primaryPSP.String(),
						models.RailKeyStripePriceID: "price_dst_primary",
					},
					"stripe_secondary": {
						models.RailKeyRail:          string(models.RailStripe),
						models.RailKeyPSPID:         secondaryPSP.String(),
						models.RailKeyStripePriceID: "price_dst_secondary",
					},
				},
			}
			sub := &models.Subscription{
				ID:                    uuid.New(),
				PspID:                 secondaryPSP,
				Rail:                  models.RailStripe,
				RailSubscriptionID:    "sub_secondary_123",
				CurrentPeriodStartsAt: &start,
				CurrentPeriodEndsAt:   &end,
			}

			ctx := merchant.WithID(t.Context(), billing.MerchantID(mid))
			err := svc.pushStripe(ctx, uuid.New(), sub, source, target)
			require.NoError(t, err)

			require.Equal(t, []string{"Bearer sk_test_secondary", "Bearer sk_test_secondary"}, authHeaders,
				"must resolve secret key for the subscription's non-primary PSP")
			require.Equal(t, "price_src_secondary", phasesForm.Get("phases[0][items][0][price]"))
			require.Equal(t, "price_dst_secondary", phasesForm.Get("phases[1][items][0][price]"))
			require.Equal(t, tc.wantInterval, phasesForm.Get("phases[1][duration][interval]"))
			require.Equal(t, tc.wantIntervalCount, phasesForm.Get("phases[1][duration][interval_count]"))
		})
	}
}
