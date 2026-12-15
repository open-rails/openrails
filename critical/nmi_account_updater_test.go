//go:build integration

package critical_test

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/incidents"
	"github.com/open-rails/openrails/internal/modules/webhooks"
	"github.com/open-rails/openrails/internal/nmimock"
	nmirail "github.com/open-rails/openrails/internal/rails/nmi"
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
	return storedCardByID(t, a, sub.CustomerID, chargedCard(t, a, sub))
}

// storedCardByID is card as the merchant reads it for customer.
func storedCardByID(t *testing.T, a *authorityWorld, customer billing.CustomerID, card billing.PaymentMethodID) billing.PaymentMethod {
	t.Helper()
	page, err := invoke[*billing.ListPage[billing.PaymentMethod]](t.Context(), a.alpha, "ListPaymentMethods", customer, billing.PaymentMethodListParams{})
	require.NoError(t, err)
	for _, m := range page.Items {
		if m.ID == card {
			return m
		}
	}
	t.Fatalf("payment method %s is not the customer's", card)
	return billing.PaymentMethod{}
}

// awaitSubscriptionActions waits until every action for sub has finished.
func awaitSubscriptionActions(t *testing.T, a *authorityWorld, sub billing.SubscriptionID) {
	t.Helper()
	eventually(t, func() bool {
		var open int
		err := a.pool.QueryRow(t.Context(),
			"SELECT count(*) FROM "+pgx.Identifier{a.schema, "actions"}.Sanitize()+
				" WHERE merchant_id = $1 AND subscription_id = $2 AND status NOT IN ('succeeded', 'superseded', 'failed_terminal')",
			a.alpha.MerchantID().UUID(), sub.UUID()).Scan(&open)
		require.NoError(t, err)
		return open == 0
	}, 20*time.Second, 20*time.Millisecond, "the subscription's queued actions finish")
}

// providerCancelCount counts provider_cancel actions recorded for sub.
func providerCancelCount(t *testing.T, a *authorityWorld, sub billing.SubscriptionID) int {
	t.Helper()
	var count int
	require.NoError(t, a.pool.QueryRow(t.Context(),
		"SELECT count(*) FROM "+pgx.Identifier{a.schema, "actions"}.Sanitize()+
			" WHERE merchant_id = $1 AND subscription_id = $2 AND intent_type = 'provider_cancel'",
		a.alpha.MerchantID().UUID(), sub.UUID()).Scan(&count))
	return count
}

// NMI's Automatic Card Updater replaces vault cards on its own schedule and
// sends a summary naming them: OpenRails reads each named vault, and a
// schedule waiting on a reissued card resumes on it.
func TestNMIAccountUpdater(t *testing.T) {
	t.Run("OR-J12-S251/an-updater-read-cannot-overwrite-a-card-edited-or-moved-while-nmi-replies", func(t *testing.T) {
		for _, remap := range []bool{false, true} {
			name := "newer-edit"
			if remap {
				name = "different-vault"
			}
			t.Run(name, func(t *testing.T) {
				c := newClaimWorld(t)
				a, p := c.a, c.p
				fleet := quietFleet(t, a.world)
				psp := pspIDOf(t, a.alpha, "nmi")
				card := saveStoredCard(t, a, a.aliceToken, psp, p.core.Tokenize(nmimock.Card{Brand: "visa", Last4: "4242", Exp: "1235"}))
				vault := p.core.Vault(vaultHolding(t, p, "4242"))
				book := billing.DeclaredBilling{PaymentMethods: []billing.DeclaredPaymentMethod{
					{SourceID: "card", Customer: card.CustomerID, Rail: billing.RailNMI, RailCustomerRef: vault.ID, RailMethodRef: vault.BillingID},
				}}
				require.Empty(t, c.post(t, book).Blocked)
				version := func() int {
					t.Helper()
					var v int
					require.NoError(t, a.pool.QueryRow(t.Context(), "SELECT version FROM "+booksTable(a.world, "payment_methods")+" WHERE merchant_id = $1 AND id = $2",
						a.alpha.MerchantID().UUID(), card.ID.UUID()).Scan(&v))
					return v
				}
				before := version()
				captured, release := make(chan struct{}), make(chan struct{})
				releaseReply := sync.OnceFunc(func() { close(release) })
				defer releaseReply()
				var reads atomic.Int32
				p.core.Intercept(func(r *http.Request) bool {
					return r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/customers/"+vault.ID)
				}, func(r *http.Request, serve func() *http.Response) (*http.Response, error) {
					reply := serve()
					if reads.Add(1) != 1 {
						return reply, nil
					}
					close(captured)
					select {
					case <-release:
						return reply, nil
					case <-r.Context().Done():
						reply.Body.Close()
						return nil, r.Context().Err()
					}
				})
				runAccountUpdater(t, a, p, nmimock.ACUUpdated, nmimock.ACUCard{Vault: vault.ID, BillingID: vault.BillingID, Exp: "0936"})
				select {
				case <-captured:
				case <-time.After(10 * time.Second):
					t.Fatal("account updater did not read the old vault")
				}
				wantMonth := 2
				if remap {
					replacement := p.core.Vault(p.core.AddVault(nmimock.Card{Brand: "visa", Last4: "4242", Exp: "1235"}))
					book.PaymentMethods[0].RailCustomerRef, book.PaymentMethods[0].RailMethodRef = replacement.ID, replacement.BillingID
					require.Equal(t, []string{"card"}, c.post(t, book).Updated)
					wantMonth = 12
				} else {
					status, raw := a.request(t, http.MethodPatch, "/v1/me/payment-methods/"+card.ID.String(), a.aliceToken,
						billing.UpdatePaymentMethodParams{ExpMonth: ptr(2), ExpYear: ptr(2036)})
					require.Equal(t, http.StatusOK, status, string(raw))
				}
				require.Equal(t, before+1, version())
				releaseReply()
				jobs := settle(t, fleet, webhooks.KindNMICardUpdate)
				require.Len(t, jobs, 1)
				if remap {
					require.EqualValues(t, 1, reads.Load(), "the old vault is not read again")
				} else {
					require.EqualValues(t, 3, reads.Load(), "the updater re-reads after the edit's preflight read")
					require.Equal(t, "0236", p.core.Vault(vault.ID).Card.Exp)
				}
				require.Equal(t, before+1, version(), "the stale read cannot create a card version")
				require.Equal(t, ptr(wantMonth), storedCardByID(t, a, card.CustomerID, card.ID).Card.ExpMonth)
			})
		}
	})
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
				a.clock.advanceTo(due.Add(time.Hour))
				fleet := quietFleet(t, a.world)
				convergeNMISubscription(t, a, fleet, sub)
				rebill := awaitAttempt(t, a, sub.ID, "rebill")
				require.Equal(t, billing.DeclineExpiredCard, rebill.Reason)
				waiting := subscriptionSubState(t, a, sub.ID, "past_due", "awaiting_method")
				require.NotNil(t, waiting.Dunning)
				require.Nil(t, waiting.Dunning.NextRetryAt, "an expired card is not retried")

				// The updater's monthly run replaces the vault's card; it also
				// reports a card OpenRails does not store.
				vault := p.core.Vault(p.core.Schedule(*sub.RailSubscriptionID).Vault)
				other := p.core.AddVault(nmimock.Card{Brand: "visa", Last4: "0009"})
				runAccountUpdater(t, a, p, nmimock.ACUUpdated, tc.named(vault, *sub.RailSubscriptionID), nmimock.ACUCard{Vault: other, Exp: "0150"})
				eventually(t, func() bool {
					card := storedCard(t, a, sub).Card
					return card != nil && card.Last4 != nil && *card.Last4 == "1881"
				}, 20*time.Second, 20*time.Millisecond, "the stored card takes the vault's reissue")
				resumed := subscriptionSubState(t, a, sub.ID, "past_due", "retrying")
				require.NotNil(t, resumed.Dunning)
				require.NotNil(t, resumed.Dunning.NextRetryAt, "the reissued card is retried")

				a.clock.Advance(time.Minute)
				runRegistered(t, fleet, "openrails.billing_pass", 1)
				eventually(t, func() bool {
					sale := p.core.LastSale()
					return sale != nil && sale.At.After(due) && sale.Card.Last4 == "1881"
				}, 20*time.Second, 20*time.Millisecond, "the retry is charged to the reissued card")
				eventually(t, func() bool {
					current, err := a.alpha.Subscriptions().Get(t.Context(), sub.ID)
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
				quietFleet(t, a.world)
				vault := p.core.Vault(p.core.Schedule(*sub.RailSubscriptionID).Vault)
				summary := runAccountUpdater(t, a, p, tc.result, tc.named(vault, *sub.RailSubscriptionID))
				require.True(t, p.core.Schedule(*sub.RailSubscriptionID).Paused, "NMI pauses the schedule")
				card := storedCard(t, a, sub)
				require.Equal(t, tc.status, card.Status)
				if tc.status == billing.PaymentMethodActive {
					require.NotNil(t, card.ContactCardholderAt, "the cardholder is to contact the issuer")
				}
				eventually(t, func() bool { return noticeCount(t, a, "payment_method_update_required") == 1 }, 20*time.Second, 20*time.Millisecond, "the customer is asked for a card")
				deliverACU(t, a, summary)
				require.Equal(t, tc.status, storedCard(t, a, sub).Status, "a redelivered summary changes nothing")
				current, err := a.alpha.Subscriptions().Get(t.Context(), sub.ID)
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
				fleet := quietFleet(t, a.world)
				vault := p.core.Vault(p.core.Schedule(*sub.RailSubscriptionID).Vault)
				// The updater pauses the schedule: its renewal never charges.
				runAccountUpdater(t, a, p, tc.result, tc.named(vault, *sub.RailSubscriptionID))
				due := *sub.CurrentPeriodEndsAt
				sales := len(p.core.CallsTo(http.MethodPost, "transact.php", nil))
				a.clock.advanceTo(due.Add(25 * time.Hour))
				convergeNMISubscription(t, a, fleet, sub)
				waiting := subscriptionSubState(t, a, sub.ID, "past_due", "awaiting_method")
				require.NotNil(t, waiting.Dunning)
				require.True(t, waiting.Dunning.WaitingForNewCard)
				require.Nil(t, waiting.Dunning.NextRetryAt, "nothing is charged on the advised card")
				eventually(t, func() bool { return noticeCount(t, a, "payment_method_update_required") == 2 }, 20*time.Second, 20*time.Millisecond,
					"the customer is asked at the notice and again for the renewal")
				require.Len(t, p.core.CallsTo(http.MethodPost, "transact.php", nil), sales, "no charge is sent")
			})
		}
	})
	t.Run("OR-J12-S241/a-schedule-named-advice-for-a-card-the-schedule-no-longer-charges-changes-nothing", func(t *testing.T) {
		a, p, sub := nmiMembership(t)
		quietFleet(t, a.world)
		last4 := *storedCard(t, a, sub).Card.Last4
		summary := p.core.RunAccountUpdater("critical-gateway", uuid.NewString(), nmimock.ACUClosedAccount, nmimock.ACUCard{Schedule: *sub.RailSubscriptionID})
		// The notice names a card the schedule charged before (another last four).
		stale := bytes.Replace(summary, []byte("******"+last4), []byte("******0000"), 1)
		require.NotEqual(t, summary, stale, "the summary carries the masked card number")
		deliverACU(t, a, stale)
		holds(t, func() bool {
			return storedCard(t, a, sub).Status == billing.PaymentMethodActive && noticeCount(t, a, "payment_method_update_required") == 0
		}, 3*time.Second, 50*time.Millisecond, "the schedule's current card stays active and the customer is not asked")
		current, err := a.alpha.Subscriptions().Get(t.Context(), sub.ID)
		require.NoError(t, err)
		require.Equal(t, billing.SubscriptionActive, current.Status)
	})
	t.Run("OR-J12-S242/an-nmi-updater-notice-for-a-vault-nmi-no-longer-has-raises-card-missing", func(t *testing.T) {
		a, p, sub := nmiMembership(t)
		quietFleet(t, a.world)
		vault := p.core.Vault(p.core.Schedule(*sub.RailSubscriptionID).Vault)
		card := storedCard(t, a, sub)
		summary := p.core.RunAccountUpdater("critical-gateway", uuid.NewString(), nmimock.ACUUpdated, nmimock.ACUCard{Vault: vault.ID, BillingID: vault.BillingID, Exp: "0931"})
		// The vault is deleted at NMI before the notice is processed.
		p.core.RemoveVault(vault.ID)
		deliverACU(t, a, summary)
		eventually(t, func() bool {
			return len(incidentsOf(t, a.alpha, incidents.CardMissing, nmirail.UpdaterVaultMissing, "")) == 1
		}, 20*time.Second, 20*time.Millisecond, "staff are told the updater named a vault NMI no longer has")
		missing := incidentsOf(t, a.alpha, incidents.CardMissing, nmirail.UpdaterVaultMissing, "")
		require.Contains(t, incidentItems(t, a.alpha, missing[0].ID), card.ID.UUID().String())
		require.Equal(t, billing.PaymentMethodActive, storedCard(t, a, sub).Status, "the card is not parked or closed")
		current, err := a.alpha.Subscriptions().Get(t.Context(), sub.ID)
		require.NoError(t, err)
		require.Equal(t, billing.SubscriptionActive, current.Status)
	})
	t.Run("OR-J12-S230/reconsent-route-resolves-brand-changed-mandate-and-renews-on-fresh-lineage", func(t *testing.T) {
		a, p := newNMIWorld(t)
		sub := buyWithNewCard(t, a, p, "reconsent", "4242", false)
		due := *sub.CurrentPeriodEndsAt

		listMandates := func() []billing.Mandate {
			status, raw := a.request(t, http.MethodGet, "/v1/me/mandates", a.aliceToken, nil)
			require.Equal(t, http.StatusOK, status, string(raw))
			var page billing.ListPage[billing.Mandate]
			require.NoError(t, json.Unmarshal(raw, &page))
			return page.Items
		}
		findKind := func(items []billing.Mandate, kind billing.MandateKind) billing.Mandate {
			for _, item := range items {
				if item.Kind == kind {
					return item
				}
			}
			t.Fatalf("no %s mandate in %+v", kind, items)
			return billing.Mandate{}
		}

		initial := listMandates()
		initialRecurring := findKind(initial, billing.MandateRecurring)
		require.Equal(t, billing.MandateActive, initialRecurring.Status)
		require.NotNil(t, initialRecurring.InitialTransactionID)

		// An already-active mandate refuses re-consent.
		status, raw := a.request(t, http.MethodPost, "/v1/me/mandates/"+initialRecurring.ID.String()+"/reconsent", a.aliceToken, nil)
		require.Equal(t, http.StatusConflict, status, string(raw))
		require.Equal(t, billing.CodeResourceConflict, wireErrorCode(t, raw))

		// NMI Account Updater reissues the card under another brand (Visa -> Mastercard),
		// holding every live mandate on the card in requires_reconsent.
		vault := p.core.Vault(vaultHolding(t, p, "4242"))
		fleet := quietFleet(t, a.world)
		runAccountUpdater(t, a, p, nmimock.ACUUpdated, nmimock.ACUCard{
			Vault: vault.ID, BillingID: vault.BillingID, Brand: "mastercard", Last4: "5555", Exp: "0931",
		})
		eventually(t, func() bool {
			items := listMandates()
			return findKind(items, billing.MandateRecurring).Status == billing.MandateRequiresReconsent
		}, 20*time.Second, 20*time.Millisecond, "brand change holds mandates in requires_reconsent")

		waiting := listMandates()
		waitingRecurring := findKind(waiting, billing.MandateRecurring)
		waitingUnscheduled := findKind(waiting, billing.MandateUnscheduled)
		require.Equal(t, billing.MandateRequiresReconsent, waitingRecurring.Status)
		require.Equal(t, billing.MandateRequiresReconsent, waitingUnscheduled.Status)

		// Another customer cannot resolve Alice's mandate.
		status, raw = a.request(t, http.MethodPost, "/v1/me/mandates/"+waitingRecurring.ID.String()+"/reconsent", a.bobToken, nil)
		require.Equal(t, http.StatusNotFound, status, string(raw))
		require.Equal(t, billing.CodeResourceNotFound, wireErrorCode(t, raw))

		// Alice re-consents the recurring mandate on its own.
		a.clock.Advance(time.Hour)
		reconsentedAt := a.clock.Now().UTC().Truncate(time.Microsecond)
		status, raw = a.request(t, http.MethodPost, "/v1/me/mandates/"+waitingRecurring.ID.String()+"/reconsent", a.aliceToken, nil)
		require.Equal(t, http.StatusOK, status, string(raw))
		var refreshed billing.Mandate
		require.NoError(t, json.Unmarshal(raw, &refreshed))
		require.NotEqual(t, waitingRecurring.ID, refreshed.ID)
		require.Equal(t, billing.MandateActive, refreshed.Status)
		require.Equal(t, billing.MandateRecurring, refreshed.Kind)
		require.NotNil(t, refreshed.SubscriptionID)
		require.Equal(t, sub.ID, *refreshed.SubscriptionID)
		require.NotNil(t, refreshed.CardBrand)
		require.Equal(t, "mastercard", *refreshed.CardBrand)
		require.NotNil(t, refreshed.InitialTransactionID)
		require.NotEmpty(t, *refreshed.InitialTransactionID)
		require.NotEqual(t, *initialRecurring.InitialTransactionID, *refreshed.InitialTransactionID)
		require.NotNil(t, refreshed.StoringAttemptID)
		require.NotNil(t, refreshed.AcceptedAt)
		sameInstant(t, reconsentedAt, *refreshed.AcceptedAt)

		// The superseded mandate and the new active mandate both refuse re-consent.
		status, raw = a.request(t, http.MethodPost, "/v1/me/mandates/"+waitingRecurring.ID.String()+"/reconsent", a.aliceToken, nil)
		require.Equal(t, http.StatusConflict, status, string(raw))
		status, raw = a.request(t, http.MethodPost, "/v1/me/mandates/"+refreshed.ID.String()+"/reconsent", a.aliceToken, nil)
		require.Equal(t, http.StatusConflict, status, string(raw))

		// Consenting to the recurring mandate leaves the unscheduled mandate waiting
		// until the customer explicitly consents to it too.
		afterFirst := listMandates()
		require.Equal(t, refreshed.ID, findKind(afterFirst, billing.MandateRecurring).ID)
		require.Equal(t, billing.MandateRequiresReconsent, findKind(afterFirst, billing.MandateUnscheduled).Status)

		status, raw = a.request(t, http.MethodPost, "/v1/me/mandates/"+waitingUnscheduled.ID.String()+"/reconsent", a.aliceToken, nil)
		require.Equal(t, http.StatusOK, status, string(raw))
		var refreshedUnscheduled billing.Mandate
		require.NoError(t, json.Unmarshal(raw, &refreshedUnscheduled))
		require.Equal(t, billing.MandateActive, refreshedUnscheduled.Status)
		require.Equal(t, billing.MandateUnscheduled, refreshedUnscheduled.Kind)
		require.NotNil(t, refreshedUnscheduled.InitialTransactionID)

		// The subscription's next engine renewal succeeds on the re-consented card.
		a.clock.advanceTo(due.Add(time.Minute))
		runRegistered(t, fleet, "openrails.billing_pass", 1)
		eventually(t, func() bool {
			current, err := a.alpha.Subscriptions().Get(t.Context(), sub.ID)
			return err == nil && current.Status == billing.SubscriptionActive && current.CurrentPeriodEndsAt != nil && current.CurrentPeriodEndsAt.After(due)
		}, 20*time.Second, 20*time.Millisecond, "renewal collects under the re-consented mandate")
	})
	t.Run("OR-J12-S243/a-closed-default-card-asks-every-subscription-following-it-and-never-cancels", func(t *testing.T) {
		t.Run("an-imported-nmi-schedule", func(t *testing.T) {
			a, p := newNMIWorld(t)
			sub, card := followingSchedule(t, a, p)
			quietFleet(t, a.world)
			awaitSubscriptionActions(t, a, sub.ID)
			// NMI's updater reports after the swap, not at its instant.
			a.clock.Advance(time.Hour)
			vault := p.core.Vault(p.core.Schedule(*sub.RailSubscriptionID).Vault)
			runAccountUpdater(t, a, p, nmimock.ACUClosedAccount, nmimock.ACUCard{Vault: vault.ID, BillingID: vault.BillingID})
			require.True(t, p.core.Schedule(*sub.RailSubscriptionID).Paused, "NMI pauses the schedule")
			require.Equal(t, billing.PaymentMethodClosed, storedCardByID(t, a, sub.CustomerID, card.ID).Status)
			require.Nil(t, defaultCard(t, a.alpha, sub.CustomerID), "a closed default is released")
			eventually(t, func() bool { return noticeCount(t, a, "payment_method_update_required") == 1 }, 20*time.Second, 20*time.Millisecond,
				"the customer following the closed default is asked for a card")
			current, err := a.alpha.Subscriptions().Get(t.Context(), sub.ID)
			require.NoError(t, err)
			require.Equal(t, billing.SubscriptionActive, current.Status, "advice never cancels")
			require.Zero(t, providerCancelCount(t, a, sub.ID), "advice never cancels")
		})
		t.Run("an-engine-subscription", func(t *testing.T) {
			a, p := newNMIWorld(t)
			sub := buyWithNewCard(t, a, p, "closed-default", "1881", false)
			require.Nil(t, ownCard(t, a, sub.ID))
			cardID := defaultCard(t, a.alpha, sub.CustomerID)
			require.NotNil(t, cardID)
			quietFleet(t, a.world)
			vault := p.core.Vault(vaultHolding(t, p, "1881"))
			runAccountUpdater(t, a, p, nmimock.ACUClosedAccount, nmimock.ACUCard{Vault: vault.ID, BillingID: vault.BillingID})
			require.Equal(t, billing.PaymentMethodClosed, storedCardByID(t, a, sub.CustomerID, *cardID).Status)
			require.Nil(t, defaultCard(t, a.alpha, sub.CustomerID), "a closed default is released")
			eventually(t, func() bool { return noticeCount(t, a, "payment_method_update_required") == 1 }, 20*time.Second, 20*time.Millisecond,
				"the customer following the closed default is asked for a card")
			current, err := a.alpha.Subscriptions().Get(t.Context(), sub.ID)
			require.NoError(t, err)
			require.Equal(t, billing.SubscriptionActive, current.Status, "advice never cancels")
			require.Zero(t, providerCancelCount(t, a, sub.ID), "advice never cancels")
		})
	})
	t.Run("OR-J12-S244/a-schedule-following-a-closed-default-waits-for-another-card-and-is-never-ended", func(t *testing.T) {
		a, p := newNMIWorld(t)
		sub, _ := followingSchedule(t, a, p)
		fleet := quietFleet(t, a.world)
		awaitSubscriptionActions(t, a, sub.ID)
		// NMI's updater reports after the swap, not at its instant.
		a.clock.Advance(time.Hour)
		vault := p.core.Vault(p.core.Schedule(*sub.RailSubscriptionID).Vault)
		// The updater pauses the schedule: its renewal never charges.
		runAccountUpdater(t, a, p, nmimock.ACUClosedAccount, nmimock.ACUCard{Vault: vault.ID, BillingID: vault.BillingID})
		due := *sub.CurrentPeriodEndsAt
		sales := len(p.core.CallsTo(http.MethodPost, "transact.php", nil))
		a.clock.advanceTo(due.Add(25 * time.Hour))
		convergeNMISubscription(t, a, fleet, sub)
		waiting := subscriptionSubState(t, a, sub.ID, "past_due", "awaiting_method")
		require.Nil(t, waiting.EndReason, "a closed default never ends the schedule")
		require.NotNil(t, waiting.Dunning)
		require.True(t, waiting.Dunning.WaitingForNewCard)
		require.Nil(t, waiting.Dunning.NextRetryAt, "nothing is charged on the advised card")
		require.Zero(t, providerCancelCount(t, a, sub.ID), "advice never cancels")
		eventually(t, func() bool { return noticeCount(t, a, "payment_method_update_required") == 2 }, 20*time.Second, 20*time.Millisecond,
			"the customer is asked at the notice and again for the renewal")
		require.Len(t, p.core.CallsTo(http.MethodPost, "transact.php", nil), sales, "no charge is sent")
	})
}
