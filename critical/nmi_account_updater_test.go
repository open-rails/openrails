//go:build integration

package critical_test

import (
	"fmt"
	"net/http"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/open-rails/openrails"
	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/nmimock"
	"github.com/stretchr/testify/require"
)

// runAccountUpdater runs NMI's Automatic Card Updater over cards and posts
// its summary to the gateway account's webhook, as NMI does; it returns the
// summary for a redelivery.
func runAccountUpdater(t *testing.T, a *authorityWorld, p *nmiJournal, result nmimock.ACUResult, cards ...nmimock.ACUCard) []byte {
	t.Helper()
	summary := p.core.RunAccountUpdater("critical-gateway", uuid.NewString(), result, cards...)
	deliverACU(t, a, summary)
	return summary
}

func deliverACU(t *testing.T, a *authorityWorld, summary []byte) {
	t.Helper()
	status, answer := nmiSignedBody(t, a, summary, fmt.Sprint(time.Now().Unix()))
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
			named func(vault *nmimock.Vault, schedule string) nmimock.ACUCard
		}{
			{"named-by-its-vault", func(vault *nmimock.Vault, _ string) nmimock.ACUCard {
				return nmimock.ACUCard{Vault: vault.ID, BillingID: vault.BillingID, Last4: "1881", Exp: "0931"}
			}},
			{"named-by-its-schedule", func(_ *nmimock.Vault, schedule string) nmimock.ACUCard {
				return nmimock.ACUCard{Schedule: schedule, Last4: "1881", Exp: "0931"}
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

				// The updater's monthly run replaces the vault's card; it also
				// reports a card OpenRails does not store.
				vault := p.core.Vault(p.core.Schedule(*sub.RailSubscriptionID).Vault)
				other := p.core.AddVault(nmimock.Card{Brand: "visa", Last4: "0009"})
				runAccountUpdater(t, a, p, nmimock.ACUUpdated, tc.named(vault, *sub.RailSubscriptionID), nmimock.ACUCard{Vault: other, Exp: "0150"})
				require.Eventually(t, func() bool {
					card := storedCard(t, a, sub).Card
					return card != nil && card.Last4 != nil && *card.Last4 == "1881"
				}, 20*time.Second, 20*time.Millisecond, "the stored card takes the vault's reissue")
				resumed := subscriptionState(t, a, sub.ID, "past_due")
				require.NotNil(t, resumed.Dunning)
				require.NotNil(t, resumed.Dunning.NextRetryAt, "the reissued card is retried")

				a.clock.Advance(time.Minute)
				runRegistered(t, fleet, "openrails.billing_pass", 1)
				require.Eventually(t, func() bool {
					sale := p.core.LastSale()
					return sale != nil && sale.At.After(due) && sale.Card.Last4 == "1881"
				}, 20*time.Second, 20*time.Millisecond, "the retry is charged to the reissued card")
				require.Eventually(t, func() bool {
					current, err := a.alpha.GetSubscription(t.Context(), sub.ID)
					return err == nil && current.Status == billing.SubscriptionActive && current.CurrentPeriodEndsAt.After(due)
				}, 20*time.Second, 20*time.Millisecond, "the schedule's renewal is collected on the new card")
			})
		}
	})
	t.Run("OR-J12-S21/an-nmi-updater-advice-asks-for-another-card-and-never-cancels", func(t *testing.T) {
		for _, tc := range []struct {
			name   string
			result nmimock.ACUResult
			named  func(vault *nmimock.Vault, schedule string) nmimock.ACUCard
			status billing.PaymentMethodStatus
		}{
			{"a-closed-account-named-by-its-vault-closes-the-card", nmimock.ACUClosedAccount, func(vault *nmimock.Vault, _ string) nmimock.ACUCard {
				return nmimock.ACUCard{Vault: vault.ID, BillingID: vault.BillingID}
			}, billing.PaymentMethodClosed},
			{"contact-customer-named-by-its-schedule-keeps-a-visa-card", nmimock.ACUContactCustomer, func(_ *nmimock.Vault, schedule string) nmimock.ACUCard {
				return nmimock.ACUCard{Schedule: schedule}
			}, billing.PaymentMethodActive},
		} {
			t.Run(tc.name, func(t *testing.T) {
				a, p, sub := nmiMembership(t)
				fleet := hostFleet(t, a.world)
				fleet.PeriodicJobs().Clear()
				require.NoError(t, a.engine.Start(t.Context(), openrails.WithRiverClient(fleet)))
				require.NoError(t, fleet.Start(t.Context()))
				vault := p.core.Vault(p.core.Schedule(*sub.RailSubscriptionID).Vault)
				summary := runAccountUpdater(t, a, p, tc.result, tc.named(vault, *sub.RailSubscriptionID))
				require.True(t, p.core.Schedule(*sub.RailSubscriptionID).Paused, "NMI pauses the schedule")
				card := storedCard(t, a, sub)
				require.Equal(t, tc.status, card.Status)
				if tc.status == billing.PaymentMethodActive {
					require.NotNil(t, card.ContactCardholderAt, "the cardholder is to contact the issuer")
				}
				require.Eventually(t, func() bool { return noticeCount(t, a, "payment_method_update_required") == 1 }, 20*time.Second, 20*time.Millisecond, "the customer is asked for a card")
				deliverACU(t, a, summary)
				require.Equal(t, tc.status, storedCard(t, a, sub).Status, "a redelivered summary changes nothing")
				current, err := a.alpha.GetSubscription(t.Context(), sub.ID)
				require.NoError(t, err)
				require.Equal(t, billing.SubscriptionActive, current.Status, "advice never cancels")
			})
		}
	})
	t.Run("OR-J12-S22/a-schedule-nmi-paused-for-an-advised-card-waits-for-another-card", func(t *testing.T) {
		for _, tc := range []struct {
			name   string
			result nmimock.ACUResult
			named  func(vault *nmimock.Vault, schedule string) nmimock.ACUCard
		}{
			{"closed-account", nmimock.ACUClosedAccount, func(vault *nmimock.Vault, _ string) nmimock.ACUCard {
				return nmimock.ACUCard{Vault: vault.ID, BillingID: vault.BillingID}
			}},
			{"contact-customer", nmimock.ACUContactCustomer, func(_ *nmimock.Vault, schedule string) nmimock.ACUCard {
				return nmimock.ACUCard{Schedule: schedule}
			}},
		} {
			t.Run(tc.name, func(t *testing.T) {
				a, p, sub := nmiMembership(t)
				fleet := hostFleet(t, a.world)
				fleet.PeriodicJobs().Clear()
				require.NoError(t, a.engine.Start(t.Context(), openrails.WithRiverClient(fleet)))
				require.NoError(t, fleet.Start(t.Context()))
				vault := p.core.Vault(p.core.Schedule(*sub.RailSubscriptionID).Vault)
				// The updater pauses the schedule: its renewal never charges.
				runAccountUpdater(t, a, p, tc.result, tc.named(vault, *sub.RailSubscriptionID))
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
