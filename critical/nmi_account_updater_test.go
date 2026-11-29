//go:build integration

package critical_test

import (
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/open-rails/openrails"
	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/nmimock"
	"github.com/stretchr/testify/require"
)

// nmiACUNotice posts NMI's documented Account Updater summary from testdata
// to the gateway account's webhook, naming vars in place of its placeholders;
// the summary's merchant is the account, as on every NMI event.
func nmiACUNotice(t *testing.T, a *authorityWorld, fixture string, vars map[string]string) {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("testdata", fixture))
	require.NoError(t, err)
	body := strings.ReplaceAll(string(raw), "{{account}}", "critical-gateway")
	for key, value := range vars {
		body = strings.ReplaceAll(body, "{{"+key+"}}", value)
	}
	require.NotContains(t, body, "{{")
	status, answer := nmiSignedBody(t, a, []byte(body), fmt.Sprint(time.Now().Unix()))
	require.Equal(t, http.StatusOK, status, answer)
}

// storedCard is the subscription's card as the merchant reads it.
func storedCard(t *testing.T, a *authorityWorld, sub *billing.Subscription) billing.PaymentMethod {
	t.Helper()
	require.NotNil(t, sub.PaymentMethodID)
	page, err := a.alpha.ListPaymentMethods(t.Context(), sub.CustomerID, billing.PaymentMethodListParams{})
	require.NoError(t, err)
	for _, m := range page.Items {
		if m.ID == *sub.PaymentMethodID {
			return m
		}
	}
	t.Fatalf("payment method %s is not the customer's", *sub.PaymentMethodID)
	return billing.PaymentMethod{}
}

// NMI's Automatic Card Updater replaces vault cards on its own schedule and
// sends a summary naming them: OpenRails reads each named vault, and a
// schedule waiting on a reissued card resumes on it.
func TestNMIAccountUpdater(t *testing.T) {
	t.Run("OR-J12-S20/an-nmi-updater-notice-resumes-a-schedule-waiting-on-an-expired-card", func(t *testing.T) {
		for _, tc := range []struct {
			name  string
			named func(vault, billingID, schedule string) map[string]string
		}{
			{"named-by-its-vault", func(vault, billingID, _ string) map[string]string {
				return map[string]string{"vault": vault, "billing": billingID, "schedule": "281474976710720"}
			}},
			{"named-by-its-schedule", func(_, _, schedule string) map[string]string {
				return map[string]string{"vault": "1039486483", "billing": "1408598861", "schedule": schedule}
			}},
		} {
			t.Run(tc.name, func(t *testing.T) {
				a, p, sub := nmiMembership(t)
				due := *sub.CurrentPeriodEndsAt
				sale := p.core.AddScheduleSale(*sub.RailSubscriptionID, due)
				p.core.EditSale(sale.TransactionID, func(s *nmimock.Sale) { s.Declined, s.DeclineText = "223", "Expired card" })
				p.core.EditSchedule(*sub.RailSubscriptionID, func(s *nmimock.Schedule) { s.NextBilling = due.Add(7 * 24 * time.Hour) })
				a.clock.Advance(due.Sub(a.clock.Now()) + time.Hour)
				fleet := hostFleet(t, a.world)
				fleet.PeriodicJobs().Clear()
				require.NoError(t, a.engine.Start(t.Context(), openrails.WithRiverClient(fleet)))
				require.NoError(t, fleet.Start(t.Context()))
				convergeNMISubscription(t, a, fleet, sub)
				rebill := awaitAttempt(t, a, sub.ID, "rebill")
				require.Equal(t, billing.DeclineExpiredCard, rebill.Reason)
				waiting := subscriptionState(t, a, sub.ID, "awaiting_method")
				require.NotNil(t, waiting.Dunning)
				require.Nil(t, waiting.Dunning.NextRetryAt, "an expired card is not retried")

				// The updater's monthly run replaces the vault's card.
				vault := p.core.Vault(p.core.Schedule(*sub.RailSubscriptionID).Vault)
				p.core.EditVault(vault.ID, func(v *nmimock.Vault) { v.Card.Last4, v.Card.Exp = "1881", "0931" })
				vars := tc.named(vault.ID, vault.BillingID, *sub.RailSubscriptionID)
				vars["event"] = uuid.NewString()
				nmiACUNotice(t, a, "nmi_acu_automaticallyupdated.json", vars)
				require.Eventually(t, func() bool {
					card := storedCard(t, a, sub).Card
					return card != nil && card.Last4 != nil && *card.Last4 == "1881"
				}, 20*time.Second, 20*time.Millisecond, "the stored card takes the vault's reissue")
				resumed := subscriptionState(t, a, sub.ID, "past_due")
				require.NotNil(t, resumed.Dunning)
				require.NotNil(t, resumed.Dunning.NextRetryAt, "the reissued card is retried")

				a.clock.Advance(time.Minute)
				runRegistered(t, fleet, "openrails.billing_pass", 1)
				retry := awaitAttempt(t, a, sub.ID, "dunning_retry")
				require.Equal(t, billing.AttemptApproved, retry.Outcome)
				require.NotNil(t, retry.Card)
				require.Equal(t, "1881", *retry.Card.Last4)
				require.Eventually(t, func() bool {
					current, err := a.alpha.GetSubscription(t.Context(), sub.ID)
					return err == nil && current.Status == billing.SubscriptionActive && current.CurrentPeriodEndsAt.After(due)
				}, 20*time.Second, 20*time.Millisecond, "the schedule's renewal is collected on the new card")
			})
		}
	})
	t.Run("OR-J12-S21/an-nmi-updater-advice-asks-for-another-card-and-never-cancels", func(t *testing.T) {
		for _, tc := range []struct {
			name, fixture string
			named         func(vault, billingID, schedule string) map[string]string
			status        billing.PaymentMethodStatus
		}{
			{"a-closed-account-named-by-its-vault-closes-the-card", "nmi_acu_closedaccount.json", func(vault, billingID, _ string) map[string]string {
				return map[string]string{"vault": vault, "billing": billingID, "schedule": "281474976710727"}
			}, billing.PaymentMethodClosed},
			{"contact-customer-named-by-its-schedule-keeps-a-visa-card", "nmi_acu_contactcustomer.json", func(_, _, schedule string) map[string]string {
				return map[string]string{"vault": "40403043545", "billing": "34544356", "schedule": schedule}
			}, billing.PaymentMethodActive},
		} {
			t.Run(tc.name, func(t *testing.T) {
				a, p, sub := nmiMembership(t)
				fleet := hostFleet(t, a.world)
				fleet.PeriodicJobs().Clear()
				require.NoError(t, a.engine.Start(t.Context(), openrails.WithRiverClient(fleet)))
				require.NoError(t, fleet.Start(t.Context()))
				vault := p.core.Vault(p.core.Schedule(*sub.RailSubscriptionID).Vault)
				vars := tc.named(vault.ID, vault.BillingID, *sub.RailSubscriptionID)
				vars["event"] = uuid.NewString()
				nmiACUNotice(t, a, tc.fixture, vars)
				card := storedCard(t, a, sub)
				require.Equal(t, tc.status, card.Status)
				if tc.status == billing.PaymentMethodActive {
					require.NotNil(t, card.ContactCardholderAt, "the cardholder is to contact the issuer")
				}
				require.Eventually(t, func() bool { return noticeCount(t, a, "payment_method_update_required") == 1 }, 20*time.Second, 20*time.Millisecond, "the customer is asked for a card")
				nmiACUNotice(t, a, tc.fixture, vars)
				require.Equal(t, tc.status, storedCard(t, a, sub).Status, "a redelivered summary changes nothing")
				current, err := a.alpha.GetSubscription(t.Context(), sub.ID)
				require.NoError(t, err)
				require.Equal(t, billing.SubscriptionActive, current.Status, "advice never cancels")
			})
		}
	})
	t.Run("OR-J12-S22/a-schedule-nmi-paused-for-an-advised-card-waits-for-another-card", func(t *testing.T) {
		for _, tc := range []struct {
			name, fixture string
			named         func(vault, billingID, schedule string) map[string]string
		}{
			{"closed-account", "nmi_acu_closedaccount.json", func(vault, billingID, _ string) map[string]string {
				return map[string]string{"vault": vault, "billing": billingID, "schedule": "281474976710727"}
			}},
			{"contact-customer", "nmi_acu_contactcustomer.json", func(_, _, schedule string) map[string]string {
				return map[string]string{"vault": "40403043545", "billing": "34544356", "schedule": schedule}
			}},
		} {
			t.Run(tc.name, func(t *testing.T) {
				a, p, sub := nmiMembership(t)
				fleet := hostFleet(t, a.world)
				fleet.PeriodicJobs().Clear()
				require.NoError(t, a.engine.Start(t.Context(), openrails.WithRiverClient(fleet)))
				require.NoError(t, fleet.Start(t.Context()))
				vault := p.core.Vault(p.core.Schedule(*sub.RailSubscriptionID).Vault)
				vars := tc.named(vault.ID, vault.BillingID, *sub.RailSubscriptionID)
				vars["event"] = uuid.NewString()
				nmiACUNotice(t, a, tc.fixture, vars)
				// NMI's updater pauses the schedule: its renewal never charges.
				p.core.EditSchedule(*sub.RailSubscriptionID, func(s *nmimock.Schedule) { s.Paused = true })
				due := *sub.CurrentPeriodEndsAt
				sales := len(p.core.CallsTo(http.MethodPost, "transact.php", nil))
				a.clock.Advance(due.Sub(a.clock.Now()) + 25*time.Hour)
				convergeNMISubscription(t, a, fleet, sub)
				waiting := subscriptionState(t, a, sub.ID, "awaiting_method")
				require.NotNil(t, waiting.Dunning)
				require.True(t, waiting.Dunning.WaitingForNewCard)
				require.Nil(t, waiting.Dunning.NextRetryAt, "nothing is charged on the advised card")
				require.Eventually(t, func() bool { return noticeCount(t, a, "payment_method_update_required") == 2 }, 20*time.Second, 20*time.Millisecond,
					"the customer is asked at the notice and again for the renewal")
				require.Len(t, p.core.CallsTo(http.MethodPost, "transact.php", nil), sales, "no charge is sent")
			})
		}
	})
}
