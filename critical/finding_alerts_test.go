//go:build integration

package critical_test

import (
	"context"
	"encoding/json"
	"fmt"
	"github.com/open-rails/authkit/authtest"
	"net/http"
	"net/textproto"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/open-rails/openrails"
	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/config"
	"github.com/open-rails/openrails/internal/findings"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/modules/alerting"
	"github.com/open-rails/openrails/internal/modules/alerting/alertjob"
	"github.com/open-rails/openrails/internal/nmimock"
	riverjobs "github.com/open-rails/openrails/internal/river"
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/rivertype"
	"github.com/stretchr/testify/require"
)

func TestFindingAlerts(t *testing.T) {
	t.Run("OR-J06-S125/an-alert-no-channel-can-deliver-is-a-finding-not-a-retry", func(t *testing.T) {
		a := newAuthorityWorld(t, func(w *world) {
			alertEmail(w)
			w.deps.Email = nil
		})
		fleet := hostFleet(t, a.world)
		fleet.PeriodicJobs().Clear()
		require.NoError(t, a.engine.Start(t.Context(), openrails.WithRiverClient(fleet)))
		require.NoError(t, fleet.Start(t.Context()))
		database := incidentDB(t, a.world)
		raise(t, a.world, database, findings.Observation{FindingType: "life.due_pass.refused", SubjectKey: "subscription"})
		sweepAlerts(t, a.world, database)
		var delivery alertjob.DeliveryArgs
		require.Eventually(t, func() bool {
			jobs, err := fleet.JobList(t.Context(), river.NewJobListParams().Kinds(alertjob.DeliveryKind).First(100))
			require.NoError(t, err)
			for _, job := range jobs.Jobs {
				var args alertjob.DeliveryArgs
				require.NoError(t, json.Unmarshal(job.EncodedArgs, &args))
				if args.Channel != nil && args.Channel.Type == alertjob.ChannelEmail {
					delivery = args
					return job.State == rivertype.JobStateCancelled
				}
			}
			return false
		}, 20*time.Second, 20*time.Millisecond, "email without a sender is canceled, not retryable")
		var findingID billing.FindingID
		require.Eventually(t, func() bool {
			page, err := a.alpha.ListFindings(t.Context(), billing.FindingListParams{Type: "life.alerts.undeliverable"})
			require.NoError(t, err)
			if len(page.Items) != 1 || !findings.IsOpen(string(page.Items[0].Status)) {
				return false
			}
			findingID = page.Items[0].ID
			records, err := a.alpha.ListFindingSubjects(t.Context(), findingID, billing.FindingSubjectListParams{})
			require.NoError(t, err)
			return len(records.Items) == 1 && records.Items[0].SubjectKey == "email"
		}, 20*time.Second, 20*time.Millisecond, "the undeliverable channel has an open finding")

		worker := riverjobs.OperatorAlertWorker{}
		next := worker.NextRetry(&river.Job[alertjob.DeliveryArgs]{JobRow: &rivertype.JobRow{Attempt: 20}})
		require.WithinRange(t, next, time.Now(), time.Now().Add(time.Hour))
		require.Equal(t, 55, (alertjob.DeliveryArgs{}).InsertOpts().MaxAttempts)

		mail := &alertRecoveryMailbox{}
		alerts := alerting.NewService(alerting.Deps{DB: configuredDB(t, a.world), Email: alerting.NewMailSender(mail, nil)})
		require.NoError(t, alerts.Deliver(merchant.WithID(t.Context(), a.alpha.MerchantID()), delivery))
		require.Len(t, mail.sent, 1)
		require.Contains(t, mail.sent[0].Text, "life.due_pass.refused")
		undeliverable, err := a.alpha.GetFinding(t.Context(), findingID)
		require.NoError(t, err)
		require.Empty(t, findingRecords(t, a.alpha, undeliverable.ID), "a successful delivery clears its channel")
		require.False(t, findings.IsOpen(string(undeliverable.Status)))

		alerts = alerting.NewService(alerting.Deps{DB: configuredDB(t, a.world)})
		ctx := merchant.WithID(t.Context(), a.alpha.MerchantID())
		require.ErrorIs(t, alerts.Deliver(ctx, delivery), alerting.ErrUndeliverable)
		m := cfgMerchant(a.cfg, "alpha")
		m.AlertEmail = nil
		setCfgMerchant(&a.cfg, "alpha", m)
		require.NoError(t, alerts.Deliver(ctx, delivery))
		undeliverable, err = a.alpha.GetFinding(t.Context(), findingID)
		require.NoError(t, err)
		require.Empty(t, findingRecords(t, a.alpha, undeliverable.ID), "removing the alert address clears its channel")
		require.False(t, findings.IsOpen(string(undeliverable.Status)))
	})

	t.Run("OR-J06-S122/each-new-record-alerts-and-records-seen-together-alert-once", func(t *testing.T) {
		mail := &alertMailbox{}
		a := newAuthorityWorld(t, func(w *world) {
			alertEmail(w)
			w.deps.Email = mail
		})
		fleet := hostFleet(t, a.world)
		database := incidentDB(t, a.world)
		const kind = "life.price_migration.stopped"
		migration := func(key, severity string) billing.FindingID {
			raise(t, a.world, database, findings.Observation{FindingType: kind, SubjectKey: key, Severity: severity})
			page, err := a.alpha.ListFindings(t.Context(), billing.FindingListParams{Type: kind})
			require.NoError(t, err)
			for _, f := range page.Items {
				if f.CauseKey == key {
					return f.ID
				}
			}
			t.Fatalf("migration %s has no finding", key)
			return billing.FindingID{}
		}
		mig1 := migration("mig-1", findings.SeverityHigh)
		sweepAlerts(t, a.world, database)
		require.Equal(t, 1, fleetFindingAlerts(t, fleet, mig1))

		a.clock.Advance(30 * 24 * time.Hour)
		mig2 := migration("mig-2", findings.SeverityHigh)
		sweepAlerts(t, a.world, database)
		require.Equal(t, 1, fleetFindingAlerts(t, fleet, mig2), "mig-2 alerts while mig-1 remains open")
		migration("mig-2", findings.SeverityCritical)
		sweepAlerts(t, a.world, database)
		require.Equal(t, 2, fleetFindingAlerts(t, fleet, mig2), "mig-2 alerts again when its severity rises")

		_, err := a.alpha.ResolveFinding(t.Context(), mig1, billing.ResolveFindingParams{Outcome: billing.FindingResolve, Notes: "Migration repaired"})
		require.NoError(t, err)
		mig3 := migration("mig-3", findings.SeverityHigh)
		sweepAlerts(t, a.world, database)
		require.Equal(t, 1, fleetFindingAlerts(t, fleet, mig3), "mig-3 alerts after mig-1 closes while mig-2 remains open")

		before, err := fleet.JobList(t.Context(), river.NewJobListParams().Kinds("openrails.operator_alert").First(100))
		require.NoError(t, err)
		var ids []uuid.UUID
		for i, key := range []string{"mig-4", "mig-5", "mig-6"} {
			severity := findings.SeverityHigh
			if i == 2 {
				severity = findings.SeverityCritical
			}
			ids = append(ids, migration(key, severity).UUID())
		}
		slices.SortFunc(ids, func(a, b uuid.UUID) int { return strings.Compare(a.String(), b.String()) })
		sweepAlerts(t, a.world, database)
		after, err := fleet.JobList(t.Context(), river.NewJobListParams().Kinds("openrails.operator_alert").First(100))
		require.NoError(t, err)
		require.Len(t, after.Jobs, len(before.Jobs)+1, "three pending records queue one fan-out alert")
		for _, job := range after.Jobs {
			var args struct {
				Finding *struct {
					ID       uuid.UUID   `json:"id"`
					Batch    []uuid.UUID `json:"batch"`
					Severity string      `json:"severity"`
				} `json:"finding"`
				Channel json.RawMessage `json:"channel"`
			}
			require.NoError(t, json.Unmarshal(job.EncodedArgs, &args))
			if args.Finding != nil && slices.Contains(ids, args.Finding.ID) {
				require.Nil(t, args.Channel)
				require.Equal(t, ids[0], args.Finding.ID, "the lowest-id sender leads")
				require.Equal(t, findings.SeverityCritical, args.Finding.Severity, "the batch carries its gravest severity")
				require.ElementsMatch(t, ids, append([]uuid.UUID{args.Finding.ID}, args.Finding.Batch...))
			}
		}
		for _, id := range ids {
			require.Equal(t, 1, fleetFindingAlerts(t, fleet, billing.FindingID(id)), "each member is named by the batch")
		}

		// Delivery still reaches the current members after the lead closes.
		_, err = a.alpha.ResolveFinding(t.Context(), billing.FindingID(ids[0]), billing.ResolveFindingParams{Outcome: billing.FindingResolve, Notes: "Migration repaired"})
		require.NoError(t, err)
		fleet.PeriodicJobs().Clear()
		require.NoError(t, a.engine.Start(t.Context(), openrails.WithRiverClient(fleet)))
		require.NoError(t, fleet.Start(t.Context()))
		require.Eventually(t, func() bool { return mail.count("Price migration stopped: 2 new") == 1 }, 20*time.Second, 20*time.Millisecond)
		for _, email := range mail.all() {
			if strings.Contains(email.Subject, "Price migration stopped: 2 new") {
				require.True(t, strings.HasPrefix(email.Subject, "[CRITICAL]"))
				require.Contains(t, email.Text, "Affected (2): mig-5, mig-6")
				require.NotContains(t, email.Text, "mig-4")
				require.NotContains(t, email.Text, "mig-2")
			}
		}
	})

	t.Run("OR-J06-S123/an-alert-states-its-findings-severity", func(t *testing.T) {
		mail := &alertMailbox{}
		a := newAuthorityWorld(t, func(w *world) {
			alertEmail(w)
			w.deps.Email = mail
		})
		fleet := hostFleet(t, a.world)
		fleet.PeriodicJobs().Clear()
		require.NoError(t, a.engine.Start(t.Context(), openrails.WithRiverClient(fleet)))
		require.NoError(t, fleet.Start(t.Context()))
		database := incidentDB(t, a.world)
		const kind = "life.due_pass.refused"
		for i, severity := range []string{findings.SeverityHigh, findings.SeverityCritical} {
			raise(t, a.world, database, findings.Observation{FindingType: kind, SubjectKey: "subscription", Severity: severity})
			sweepAlerts(t, a.world, database)
			require.Eventually(t, func() bool { return mail.count(kind) == i+1 }, 20*time.Second, 20*time.Millisecond)
			var sent []openrails.Email
			for _, email := range mail.all() {
				if strings.Contains(email.Text, kind) {
					sent = append(sent, email)
				}
			}
			require.Len(t, sent, i+1)
			require.True(t, strings.HasPrefix(sent[i].Subject, "["+strings.ToUpper(severity)+"]"), "a %s finding has subject %q", severity, sent[i].Subject)
		}
	})

	t.Run("OR-J06-S66/a-refund-the-ledger-cannot-book-alerts-the-operator", func(t *testing.T) {
		mail := &alertMailbox{}
		a := ccbillWebhookWorld(t, func(w *world) {
			alertEmail(w)
			w.deps.Email = mail
		})
		price := ccbillMemberPrice(t, a.alpha)
		now := a.clock.Now().UTC().Truncate(time.Second)
		const ref, sale = "556677889900114455", "0812233445566779911"
		importLegacyCCBill(t, a, now)(legacyCCBillMember(customerOf(a.alice), price, ref, sale, now.Add(5*24*time.Hour)))
		fleet := hostFleet(t, a.world)
		fleet.PeriodicJobs().Clear()
		require.NoError(t, a.engine.Start(t.Context(), openrails.WithRiverClient(fleet)))
		require.NoError(t, fleet.Start(t.Context()))

		// CCBill refunds more than the sale: nothing is booked, a person repairs it.
		status, body := ccbillNotice(t, a, "Refund", map[string]any{"subscriptionId": ref, "transactionId": sale,
			"amount": "15.00", "currencyCode": "840", "reason": "customer request", "timestamp": now.Add(-time.Hour).Format(time.DateTime)})
		require.Equal(t, http.StatusOK, status, body)
		unbooked, err := a.alpha.ListFindings(t.Context(), billing.FindingListParams{Type: "consistency.ledger.unbooked"})
		require.NoError(t, err)
		require.Len(t, unbooked.Items, 1)
		require.Eventually(t, func() bool { return mail.count("consistency.ledger.unbooked") == 1 }, 20*time.Second, 20*time.Millisecond,
			"the critical finding alerts its operator")
		alertsSettled(t, fleet)
		require.Equal(t, 1, mail.count("consistency.ledger.unbooked"), "once")
	})

	t.Run("OR-J06-S71/repairs-of-one-cause-are-one-finding-and-one-alert", func(t *testing.T) {
		mail := &alertMailbox{}
		a := ccbillWebhookWorld(t, func(w *world) {
			alertEmail(w)
			w.deps.Email = mail
		})
		price := ccbillMemberPrice(t, a.alpha)
		now := a.clock.Now().UTC().Truncate(time.Second)
		const ref, sale = "556677889900114466", "0812233445566779922"
		importLegacyCCBill(t, a, now)(legacyCCBillMember(customerOf(a.alice), price, ref, sale, now.Add(5*24*time.Hour)))
		fleet := hostFleet(t, a.world)
		fleet.PeriodicJobs().Clear()
		require.NoError(t, a.engine.Start(t.Context(), openrails.WithRiverClient(fleet)))
		require.NoError(t, fleet.Start(t.Context()))

		// Two refunds of the sale with no time to tell them apart: each is its
		// own record of the one cause, a provider event the ledger cannot book.
		for _, amount := range []string{"2.00", "3.00"} {
			status, body := ccbillNotice(t, a, "Refund", map[string]any{"subscriptionId": ref, "transactionId": sale,
				"amount": amount, "currencyCode": "840", "reason": "customer request", "timestamp": ""})
			require.Equal(t, http.StatusOK, status, body)
		}
		unbooked, err := a.alpha.ListFindings(t.Context(), billing.FindingListParams{Type: "consistency.ledger.unbooked"})
		require.NoError(t, err)
		require.Len(t, unbooked.Items, 1, "one finding per cause")
		require.EqualValues(t, 2, unbooked.Items[0].SubjectCount, "each repair is a record of it")
		records, err := a.alpha.ListFindingSubjects(t.Context(), unbooked.Items[0].ID, billing.FindingSubjectListParams{})
		require.NoError(t, err)
		require.Len(t, records.Items, 2)
		require.Eventually(t, func() bool { return mail.count("consistency.ledger.unbooked") == 1 }, 20*time.Second, 20*time.Millisecond,
			"the finding alerts its operator")
		alertsSettled(t, fleet)
		require.Equal(t, 1, mail.count("consistency.ledger.unbooked"), "once, naming both records")
	})

	t.Run("OR-J06-S67/a-low-cranker-alerts-the-operator", func(t *testing.T) {
		mail := &alertMailbox{}
		s := newSolanaWorld(t, true, solanaFixtureOptions{alerts: mail})
		_, sub := s.subscribe(t)
		due := *sub.CurrentPeriodEndsAt
		s.node.SetSOLBalance(s.cranker.PublicKey(), 1_000)
		fleet := startFleet(t, s.world)
		settleOperations(t, fleet)
		s.clock.Advance(due.Add(pullMargin).Sub(s.clock.Now()))
		wakeOperations(t, fleet)
		require.Eventually(t, func() bool {
			low, err := s.alpha.ListFindings(t.Context(), billing.FindingListParams{Type: "life.solana.cranker_low_gas"})
			return err == nil && len(low.Items) == 1
		}, 20*time.Second, 20*time.Millisecond, "a pull signed with a low cranker raises its finding")
		require.Eventually(t, func() bool { return mail.count("life.solana.cranker_low_gas") == 1 }, 20*time.Second, 20*time.Millisecond,
			"the high finding alerts its operator")
		settleOperations(t, fleet)
		alertsSettled(t, fleet)
		require.Equal(t, 1, mail.count("life.solana.cranker_low_gas"), "once")
	})

	t.Run("OR-J06-S68/a-refused-message-sender-alerts-the-operator-once", func(t *testing.T) {
		// The mail server refuses the sender of customer mail; the operator's
		// alert address still receives.
		mail := &senderRefusingMailbox{}
		a, _ := newPaymentWorld(t, func(w *world) {
			alertEmail(w)
			w.deps.Email = mail
		})
		mail.refuse = a.alice.Email
		alice := customerOf(a.alice)
		paidExternally(t, a, alice, messageSale(t, a), "refused-sender-alert")
		fleet := startFleet(t, a.world)
		require.Eventually(t, func() bool { return mail.count("life.customer.messages_sender_refused") == 1 }, 30*time.Second, 20*time.Millisecond,
			"the high finding alerts its operator")
		refused, err := a.alpha.ListFindings(t.Context(), billing.FindingListParams{Type: "life.customer.messages_sender_refused"})
		require.NoError(t, err)
		require.Len(t, refused.Items, 1)
		alertsSettled(t, fleet)
		require.Equal(t, 1, mail.count("life.customer.messages_sender_refused"), "once, however often the message is retried")
	})

	t.Run("OR-J06-S69/a-rate-limited-customer-alerts-the-operator-once", func(t *testing.T) {
		mail := &alertMailbox{}
		a, _ := newPaymentWorld(t, func(w *world) {
			alertEmail(w)
			w.deps.Email = mail
		})
		alice := customerOf(a.alice)
		lines := messageSale(t, a)
		for i := range 12 {
			paidExternally(t, a, alice, lines, fmt.Sprintf("alert-capped-%02d", i))
		}
		fleet := startFleet(t, a.world)
		settledMessages(t, a.world, alice, 12)
		limited, err := a.alpha.ListFindings(t.Context(), billing.FindingListParams{Type: "life.customer.messages_rate_limited"})
		require.NoError(t, err)
		require.Len(t, limited.Items, 1)
		finding := limited.Items[0].ID.UUID()
		mail.count("")
		alertsSettled(t, fleet)
		jobs, err := fleet.JobList(t.Context(), river.NewJobListParams().Kinds("openrails.operator_alert").First(100))
		require.NoError(t, err)
		alerts := 0
		for _, job := range jobs.Jobs {
			var args struct {
				Finding *struct {
					ID uuid.UUID `json:"id"`
				} `json:"finding"`
				Channel json.RawMessage `json:"channel"`
			}
			require.NoError(t, json.Unmarshal(job.EncodedArgs, &args))
			if args.Finding != nil && args.Finding.ID == finding && args.Channel == nil {
				alerts++
			}
		}
		require.Equal(t, 1, alerts, "two messages past the cap alert once")
		require.Zero(t, mail.count("life.customer.messages_rate_limited"), "a medium finding goes to alert webhooks, not email")
	})

	t.Run("OR-J06-S83/customer-cancels-and-card-removals-share-the-merchant-quota-and-a-trip-alerts-staff-once", func(t *testing.T) {
		a, journal := newNMIWorld(t, alertEmail, merchantHourly(10))
		product, err := a.alpha.CreateProduct(t.Context(), billing.CreateProductParams{Key: "membership", DisplayName: "Membership"})
		require.NoError(t, err)
		price, err := a.alpha.CreatePrice(t.Context(), billing.CreatePriceParams{ProductID: product.ID, Key: "membership-day", Currency: "USD", Kind: "fixed", FixedPriceTerms: &billing.FixedPriceTerms{UnitAmount: 10_000_000, BillingIntervalHours: ptr(24), AccessDurationHours: ptr(24)}})
		require.NoError(t, err)
		psps, err := a.alpha.ListPSPs(t.Context(), billing.PSPListParams{})
		require.NoError(t, err)
		require.Len(t, psps.Items, 1)
		tokens := []string{a.aliceToken, a.bobToken}
		for range 5 {
			tokens = append(tokens, signIn(t, a.auth, authtest.NewUser(t, a.auth)).AccessToken)
		}
		var subs []*billing.Subscription
		for i, token := range tokens {
			input := billing.CreateMyInvoiceParams{Lines: []billing.InvoiceLineParams{{PriceID: price.ID}}, ExpectedTotal: ptr(int64(10_000_000)), Reusable: ptr(true),
				Payment: &billing.InvoicePaymentParams{Token: journal.core.Tokenize(nmimock.Card{Brand: "visa", Last4: "4242", Exp: "1235"}), BillingDetails: billedTo("US", "10001")}}
			status, raw := a.request(t, http.MethodPost, "/v1/me/invoices", token, input, map[string]string{"Idempotency-Key": fmt.Sprintf("wave-%d", i)})
			require.Equal(t, http.StatusCreated, status, string(raw))
			var invoice billing.Invoice
			require.NoError(t, json.Unmarshal(raw, &invoice))
			require.Equal(t, billing.InvoiceComplete, invoice.Status)
			require.NotNil(t, invoice.Lines[0].SubscriptionID)
			sub, err := a.alpha.GetSubscription(t.Context(), *invoice.Lines[0].SubscriptionID)
			require.NoError(t, err)
			require.Equal(t, "engine", sub.CollectionPolicy)
			subs = append(subs, sub)
		}
		cancel := func(i int) (int, []byte) {
			return a.request(t, http.MethodPost, "/v1/me/subscriptions/"+subs[i].ID.String()+"/cancel", tokens[i], map[string]any{"reason": "Stop renewing"})
		}
		for i := range 6 {
			code, raw := cancel(i)
			require.Equal(t, http.StatusOK, code, string(raw))
			require.Equal(t, billing.SubscriptionCanceled, statusOf(t, a.alpha, subs[i].ID))
		}
		require.Empty(t, trips(t, a.alpha), "six cancels are under the merchant's quota")

		methods := make([]*billing.PaymentMethod, 6)
		for i := range methods {
			code, raw := a.request(t, http.MethodPost, "/v1/me/payment-methods", tokens[i], billing.CreatePaymentMethodParams{PSPID: psps.Items[0].ID,
				Token: journal.core.Tokenize(nmimock.Card{Brand: "visa", Last4: "4242", Exp: "1235"}), BillingDetails: billedTo("US", "10001")})
			require.Equal(t, http.StatusCreated, code, string(raw))
			require.NoError(t, json.Unmarshal(raw, &methods[i]))
		}
		remove := func(i int) (int, []byte) {
			return a.request(t, http.MethodDelete, "/v1/me/payment-methods/"+methods[i].ID.String(), tokens[i], nil)
		}
		// Four removals and the six cancels fill the hour's ten; the fifth
		// removal is refused and trips the merchant's breaker.
		for i := range 4 {
			code, raw := remove(i)
			require.Equal(t, http.StatusNoContent, code, string(raw))
		}
		code, raw := remove(4)
		require.Equal(t, http.StatusTooManyRequests, code, string(raw))
		require.Contains(t, string(raw), `"code":"rate_limit_exceeded"`)
		require.Contains(t, string(raw), "try again")
		kept, err := a.alpha.ListPaymentMethods(t.Context(), methods[4].CustomerID, billing.PaymentMethodListParams{})
		require.NoError(t, err)
		index := slices.IndexFunc(kept.Items, func(method billing.PaymentMethod) bool { return method.ID == methods[4].ID })
		require.NotEqual(t, -1, index, "a refused removal preserves the card")
		require.Equal(t, billing.PaymentMethodActive, kept.Items[index].Status)

		// The trip refuses a customer's cancel too.
		code, raw = cancel(6)
		require.Equal(t, http.StatusTooManyRequests, code, string(raw))
		require.Contains(t, string(raw), `"code":"rate_limit_exceeded"`)
		require.Equal(t, billing.SubscriptionActive, statusOf(t, a.alpha, subs[6].ID))
		found := trips(t, a.alpha)
		require.Len(t, found, 1)
		trip := found[0]
		require.Equal(t, "critical", trip.Severity)
		require.Equal(t, "merchant", trip.Evidence["scope"], "the finding names the trip: %v", trip.Evidence)
		require.Equal(t, "delete_payment_method", trip.Evidence["action"])
		require.EqualValues(t, 10, trip.Evidence["observed"])
		require.EqualValues(t, 10, trip.Evidence["ceiling"])
		holds, err := a.alpha.ListDestructiveHolds(t.Context(), billing.DestructiveHoldListParams{})
		require.NoError(t, err)
		require.Len(t, holds.Items, 1)
		require.Equal(t, 1, holdAlerts(t, a.world, holds.Items[0].ID), "staff hear of the trip once")
		database := incidentDB(t, a.world)
		code, raw = remove(4)
		require.Equal(t, http.StatusTooManyRequests, code, string(raw))
		sweepAlerts(t, a.world, database)
		require.Equal(t, 1, holdAlerts(t, a.world, holds.Items[0].ID), "a second refusal while tripped alerts no one again")
		require.Len(t, trips(t, a.alpha), 1)
	})

	t.Run("OR-J06-S70/a-held-terminal-outcome-alerts-the-operator-once", func(t *testing.T) {
		// The switch is off, as it ships: a lost card's final retry passing
		// keeps the member's access, and tells the operator once.
		mail := &alertMailbox{}
		a, p, sub := purchasedMembershipWith(t, 7*24, func(w *world) {
			alertEmail(w)
			w.deps.Email = mail
		})
		p.core.SetDecline("4242", "lost_card")
		a.clock.Advance(sub.CurrentPeriodEndsAt.Sub(a.clock.Now()))
		fleet := hostFleet(t, a.world)
		fleet.PeriodicJobs().Clear()
		require.NoError(t, a.engine.Start(t.Context(), openrails.WithRiverClient(fleet)))
		require.NoError(t, fleet.Start(t.Context()))
		runRegistered(t, fleet, "openrails.billing_pass", 1)
		waiting := subscriptionState(t, a, sub.ID, "awaiting_method")
		a.clock.Advance(waiting.Dunning.FinalRetryAt.Add(2 * time.Hour).Sub(a.clock.Now()))
		runRegistered(t, fleet, "openrails.billing_pass", 1)
		require.Eventually(t, func() bool { return mail.count("life.terminal_outcome.held") == 1 }, 20*time.Second, 20*time.Millisecond,
			"the held outcome alerts its operator")
		subscriptionState(t, a, sub.ID, "awaiting_method")
		a.clock.Advance(time.Hour)
		runRegistered(t, fleet, "openrails.billing_pass", 1)
		alertsSettled(t, fleet)
		require.Equal(t, 1, mail.count("life.terminal_outcome.held"), "once per case")
	})
}

// alertEmail gives alpha an operator alert address.
func alertEmail(w *world) {
	m := cfgMerchant(w.cfg, "alpha")
	m.AlertEmail = ptr("ops@alpha.example")
	setCfgMerchant(&w.cfg, "alpha", m)
}

// senderRefusingMailbox is an alertMailbox whose mail server refuses the
// sender of anything sent to refuse.
type senderRefusingMailbox struct {
	alertMailbox
	mu     sync.Mutex
	refuse string
}

func (m *senderRefusingMailbox) Send(ctx context.Context, email openrails.Email) error {
	m.mu.Lock()
	refused := m.refuse != "" && email.To == m.refuse
	m.mu.Unlock()
	if refused {
		return fmt.Errorf("smtp: MAIL FROM: %w", &textproto.Error{Code: 553, Msg: "5.7.1 sender address rejected"})
	}
	return m.alertMailbox.Send(ctx, email)
}

// alertRecoveryMailbox records a delivery through the internal sender seam.
type alertRecoveryMailbox struct{ sent []config.Email }

func (m *alertRecoveryMailbox) Send(_ context.Context, email config.Email) error {
	m.sent = append(m.sent, email)
	return nil
}

func (m *alertRecoveryMailbox) CheckHealth(context.Context) error { return nil }
