//go:build integration

package critical_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/textproto"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/open-rails/authkit/authtest"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/open-rails/openrails"
	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db"
	embedded "github.com/open-rails/openrails/internal/engine"
	"github.com/open-rails/openrails/internal/findings"
	"github.com/open-rails/openrails/internal/modules/alerting/alertjob"
	"github.com/open-rails/openrails/internal/nmimock"
	riverjobs "github.com/open-rails/openrails/internal/river"
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/rivertype"
	"github.com/stretchr/testify/require"
)

func TestFindingAlerts(t *testing.T) {
	t.Run("OR-J06-S125/an-alert-its-channel-cannot-deliver-raises-a-finding-and-waits-for-the-channel", func(t *testing.T) {
		a := newAuthorityWorld(t, func(w *world) {
			alertEmail(w)
			w.deps.Email = nil
		})
		fleet := hostFleet(t, a.world)
		fleet.PeriodicJobs().Clear()
		require.NoError(t, a.engine.Start(t.Context()))
		require.NoError(t, fleet.Start(t.Context()))
		database := incidentDB(t, a.world)
		raise(t, a.world, database, findings.Observation{FindingType: "life.due_pass.refused", SubjectKey: "subscription"})
		sweepAlerts(t, a.world, database)
		require.Eventually(t, func() bool {
			job := emailDelivery(t, fleet)
			return job != nil && job.State == rivertype.JobStateScheduled && job.ScheduledAt.After(time.Now().Add(30*time.Minute))
		}, 20*time.Second, 20*time.Millisecond, "email without a sender waits for one: neither canceled nor retried at once")
		undeliverable := undeliverableChannels(t, a.world, "email")

		// A sender is wired: the waiting alert goes out at its next try, once,
		// and clears the channel's finding.
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		require.NoError(t, fleet.StopAndCancel(ctx))
		mail := &alertMailbox{}
		a.deps.Email = mail
		a.restart(t)
		fleet = hostFleet(t, a.world)
		fleet.PeriodicJobs().Clear()
		require.NoError(t, a.engine.Start(t.Context()))
		require.NoError(t, fleet.Start(t.Context()))
		wakeJobs(t, fleet, alertjob.DeliveryKind)
		require.Eventually(t, func() bool { return mail.count("life.due_pass.refused") == 1 }, 20*time.Second, 20*time.Millisecond,
			"the alert claimed while the channel was down is delivered")
		require.Eventually(t, func() bool {
			f, err := invoke[*billing.Finding](t.Context(), a.alpha, "GetFinding", undeliverable)
			require.NoError(t, err)
			return !findings.IsOpen(string(f.Status))
		}, 20*time.Second, 20*time.Millisecond, "a delivery clears its channel")
		alertsSettled(t, fleet)
		require.Equal(t, 1, mail.count("life.due_pass.refused"), "delivered once")
	})

	t.Run("OR-J06-S130/a-delivery-whose-retries-run-out-raises-a-finding-and-waits-for-the-channel", func(t *testing.T) {
		mail := &alertMailbox{refuse: 2}
		a := newAuthorityWorld(t, func(w *world) {
			alertEmail(w)
			w.deps.Email = mail
		})
		fleet := hostFleet(t, a.world)
		database := incidentDB(t, a.world)
		raise(t, a.world, database, findings.Observation{FindingType: "life.due_pass.refused", SubjectKey: "subscription"})
		id := onlyFinding(t, a.world, "life.due_pass.refused").ID
		sweepAlerts(t, a.world, database)
		jobs, err := fleet.JobList(t.Context(), river.NewJobListParams().Kinds(alertjob.DeliveryKind).First(100))
		require.NoError(t, err)
		var delivery alertjob.DeliveryArgs
		for _, job := range jobs.Jobs {
			var args alertjob.DeliveryArgs
			require.NoError(t, json.Unmarshal(job.EncodedArgs, &args))
			if args.Finding != nil && args.Finding.ID == id.UUID() {
				delivery = args
			}
		}
		require.NotNil(t, delivery.Finding, "the sweep queued the finding's alert")
		delivery.Channel = &alertjob.ChannelRef{Type: alertjob.ChannelEmail}
		rt := embedded.Graph(a.engine).Runtime
		worker := riverjobs.OperatorAlertWorker{DB: rt.DB, Alerts: rt.AlertService}
		attempt := func(n int) error {
			return worker.Work(t.Context(), &river.Job[alertjob.DeliveryArgs]{JobRow: &rivertype.JobRow{Attempt: n, MaxAttempts: delivery.InsertOpts().MaxAttempts}, Args: delivery})
		}

		// A failure with attempts left is retried, and is no finding yet.
		err = attempt(1)
		require.Error(t, err)
		var snooze *river.JobSnoozeError
		require.NotErrorAs(t, err, &snooze)
		page, err := invoke[*billing.ListPage[billing.Finding]](t.Context(), a.alpha, "ListFindings", billing.FindingListParams{Type: "life.alerts.undeliverable"})
		require.NoError(t, err)
		require.Empty(t, page.Items)

		// Its last attempt fails too: the channel is a finding and the
		// delivery waits for it, an hour at a time, spending no attempt.
		err = attempt(delivery.InsertOpts().MaxAttempts)
		require.ErrorAs(t, err, &snooze)
		require.Equal(t, time.Hour, snooze.Duration)
		undeliverable := undeliverableChannels(t, a.world, "email")

		// The mail server recovers: the waiting delivery's next try sends it
		// and clears the finding.
		require.NoError(t, attempt(delivery.InsertOpts().MaxAttempts))
		require.Equal(t, 1, mail.count("life.due_pass.refused"))
		f, err := invoke[*billing.Finding](t.Context(), a.alpha, "GetFinding", undeliverable)
		require.NoError(t, err)
		require.False(t, findings.IsOpen(string(f.Status)), "a delivery clears its channel")
	})

	t.Run("OR-J06-S122/records-of-one-subject-alert-once-per-type-and-psp-while-one-stays-open", func(t *testing.T) {
		a := newAuthorityWorld(t)
		fleet := hostFleet(t, a.world)
		database := incidentDB(t, a.world)
		const kind = "life.payment_page.unreachable"
		page1 := raiseSubject(t, a.world, database, kind, "page-1", "")
		sweepAlerts(t, a.world, database)
		require.Equal(t, 1, fleetFindingAlerts(t, fleet, page1))

		page2 := raiseSubject(t, a.world, database, kind, "page-2", "")
		page3 := raiseSubject(t, a.world, database, kind, "page-3", "")
		sweepAlerts(t, a.world, database)
		require.Zero(t, fleetFindingAlerts(t, fleet, page2), "the group alerted while page-1 stays open")
		require.Zero(t, fleetFindingAlerts(t, fleet, page3))

		_, err := invoke[*billing.FindingResolution](t.Context(), a.alpha, "ResolveFinding", page1, billing.ResolveFindingParams{Outcome: billing.FindingResolve, Notes: "Page repaired"})
		require.NoError(t, err)
		page4 := raiseSubject(t, a.world, database, kind, "page-4", "")
		sweepAlerts(t, a.world, database)
		require.Zero(t, fleetFindingAlerts(t, fleet, page4), "page-2 and page-3 still stand for the group's alert")

		for _, id := range []billing.FindingID{page2, page3, page4} {
			_, err := invoke[*billing.FindingResolution](t.Context(), a.alpha, "ResolveFinding", id, billing.ResolveFindingParams{Outcome: billing.FindingResolve, Notes: "Page repaired"})
			require.NoError(t, err)
		}
		page5 := raiseSubject(t, a.world, database, kind, "page-5", "")
		sweepAlerts(t, a.world, database)
		require.Equal(t, 1, fleetFindingAlerts(t, fleet, page5), "with none of the group open, a new record alerts")
	})

	t.Run("OR-J06-S129/a-record-graver-than-its-groups-alert-alerts-again", func(t *testing.T) {
		mail := &alertMailbox{}
		a := newAuthorityWorld(t, func(w *world) {
			alertEmail(w)
			w.deps.Email = mail
		})
		fleet := hostFleet(t, a.world)
		database := incidentDB(t, a.world)
		const kind = "life.payment_page.unreachable"
		page1 := raiseSubject(t, a.world, database, kind, "page-1", findings.SeverityHigh)
		sweepAlerts(t, a.world, database)
		require.Equal(t, 1, fleetFindingAlerts(t, fleet, page1))
		page2 := raiseSubject(t, a.world, database, kind, "page-2", findings.SeverityHigh)
		sweepAlerts(t, a.world, database)
		require.Zero(t, fleetFindingAlerts(t, fleet, page2), "as grave as the group's alert")
		page3 := raiseSubject(t, a.world, database, kind, "page-3", findings.SeverityCritical)
		sweepAlerts(t, a.world, database)
		require.Equal(t, 1, fleetFindingAlerts(t, fleet, page3), "graver than the group's alert")
		page4 := raiseSubject(t, a.world, database, kind, "page-4", findings.SeverityCritical)
		raiseSubject(t, a.world, database, kind, "page-2", findings.SeverityCritical)
		sweepAlerts(t, a.world, database)
		require.Zero(t, fleetFindingAlerts(t, fleet, page4), "the group alerted at critical")
		require.Zero(t, fleetFindingAlerts(t, fleet, page2), "page-2 grew only as grave as the group's alert")

		// Records first seen together alert once, at the gravest of them,
		// naming it first.
		for _, id := range []billing.FindingID{page1, page2, page3, page4} {
			_, err := invoke[*billing.FindingResolution](t.Context(), a.alpha, "ResolveFinding", id, billing.ResolveFindingParams{Outcome: billing.FindingResolve, Notes: "Page repaired"})
			require.NoError(t, err)
		}
		page5 := raiseSubject(t, a.world, database, kind, "page-5", findings.SeverityHigh)
		page6 := raiseSubject(t, a.world, database, kind, "page-6", findings.SeverityCritical)
		sweepAlerts(t, a.world, database)
		require.Zero(t, fleetFindingAlerts(t, fleet, page5))
		require.Equal(t, 1, fleetFindingAlerts(t, fleet, page6))
		fleet.PeriodicJobs().Clear()
		require.NoError(t, a.engine.Start(t.Context()))
		require.NoError(t, fleet.Start(t.Context()))
		require.Eventually(t, func() bool { return mail.count("Payment page unreachable: 2 affected") == 1 }, 20*time.Second, 20*time.Millisecond)
		alertsSettled(t, fleet)
		require.Equal(t, 1, mail.count("Payment page unreachable"), "closed records' alerts send nothing")
		for _, email := range mail.all() {
			if strings.Contains(email.Subject, "Payment page unreachable") {
				require.True(t, strings.HasPrefix(email.Subject, "[CRITICAL]"), email.Subject)
				require.Contains(t, email.Text, "Affected (2): page-6, page-5")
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
		require.NoError(t, a.engine.Start(t.Context()))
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
		require.NoError(t, a.engine.Start(t.Context()))
		require.NoError(t, fleet.Start(t.Context()))

		// CCBill refunds more than the sale: nothing is booked, a person repairs it.
		status, body := ccbillNotice(t, a, "Refund", map[string]any{"subscriptionId": ref, "transactionId": sale,
			"amount": "15.00", "currencyCode": "840", "reason": "customer request", "timestamp": now.Add(-time.Hour).Format(time.DateTime)})
		require.Equal(t, http.StatusOK, status, body)
		unbooked, err := invoke[*billing.ListPage[billing.Finding]](t.Context(), a.alpha, "ListFindings", billing.FindingListParams{Type: "consistency.ledger.unbooked"})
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
		require.NoError(t, a.engine.Start(t.Context()))
		require.NoError(t, fleet.Start(t.Context()))

		// Two refunds of the sale with no time to tell them apart: each is its
		// own record of the one cause, a provider event the ledger cannot book.
		for _, amount := range []string{"2.00", "3.00"} {
			status, body := ccbillNotice(t, a, "Refund", map[string]any{"subscriptionId": ref, "transactionId": sale,
				"amount": amount, "currencyCode": "840", "reason": "customer request", "timestamp": ""})
			require.Equal(t, http.StatusOK, status, body)
		}
		unbooked, err := invoke[*billing.ListPage[billing.Finding]](t.Context(), a.alpha, "ListFindings", billing.FindingListParams{Type: "consistency.ledger.unbooked"})
		require.NoError(t, err)
		require.Len(t, unbooked.Items, 1, "one finding per cause")
		require.EqualValues(t, 2, unbooked.Items[0].SubjectCount, "each repair is a record of it")
		records, err := invoke[*billing.ListPage[billing.FindingSubject]](t.Context(), a.alpha, "ListFindingSubjects", unbooked.Items[0].ID, billing.FindingSubjectListParams{})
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
			low, err := invoke[*billing.ListPage[billing.Finding]](t.Context(), s.alpha, "ListFindings", billing.FindingListParams{Type: "life.solana.cranker_low_gas"})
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
		refused, err := invoke[*billing.ListPage[billing.Finding]](t.Context(), a.alpha, "ListFindings", billing.FindingListParams{Type: "life.customer.messages_sender_refused"})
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
		require.Eventually(t, func() bool {
			jobs, err := fleet.JobList(t.Context(), river.NewJobListParams().Kinds("openrails.customer_message").States(rivertype.JobStateScheduled))
			return err == nil && len(jobs.Jobs) == 2
		}, 30*time.Second, 20*time.Millisecond, "both messages past the cap wait")
		limited, err := invoke[*billing.ListPage[billing.Finding]](t.Context(), a.alpha, "ListFindings", billing.FindingListParams{Type: "life.customer.messages_rate_limited"})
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
		product, err := invoke[*billing.Product](t.Context(), a.alpha, "CreateProduct", billing.CreateProductParams{Key: "membership", DisplayName: "Membership"})
		require.NoError(t, err)
		price, err := invoke[*billing.Price](t.Context(), a.alpha, "CreatePrice", billing.CreatePriceParams{ProductID: product.ID, Key: "membership-day", Currency: "USD", Kind: "fixed", FixedPriceTerms: &billing.FixedPriceTerms{UnitAmount: 10_000_000, BillingIntervalHours: ptr(24), AccessDurationHours: ptr(24)}})
		require.NoError(t, err)
		psps, err := invoke[*billing.ListPage[billing.PSP]](t.Context(), a.alpha, "ListPSPs", billing.PSPListParams{})
		require.NoError(t, err)
		require.Len(t, psps.Items, 1)
		tokens := []string{a.aliceToken, a.bobToken}
		for range 5 {
			tokens = append(tokens, signIn(t, a.auth, authtest.NewUser(t, a.auth)).AccessToken)
		}
		var subs []*billing.Subscription
		for i, token := range tokens {
			input := billing.CreateMyCheckoutSessionParams{Lines: []billing.LineParams{{PriceID: price.ID}}, ExpectedTotal: ptr(int64(10_000_000)), Reusable: ptr(true),
				Payment: &billing.PaymentParams{Token: journal.core.Tokenize(nmimock.Card{Brand: "visa", Last4: "4242", Exp: "1235"}), BillingDetails: billedTo("US", "10001")}}
			status, raw := a.request(t, http.MethodPost, "/v1/me/checkout-sessions", token, input, map[string]string{"Idempotency-Key": fmt.Sprintf("wave-%d", i)})
			require.Equal(t, http.StatusCreated, status, string(raw))
			invoice := paidCheckoutInvoice(t, a, raw)
			require.Equal(t, billing.InvoicePaid, invoice.Status)
			require.NotNil(t, invoice.Lines[0].SubscriptionID)
			sub, err := a.alpha.Subscriptions().Get(t.Context(), *invoice.Lines[0].SubscriptionID)
			require.NoError(t, err)
			require.Equal(t, "engine", sub.CollectionPolicy)
			subs = append(subs, sub)
		}
		cancel := func(i int) (int, []byte) {
			return a.request(t, http.MethodPost, "/v1/me/subscriptions/"+subs[i].ID.String()+"/cancel", tokens[i], map[string]any{})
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
		kept, err := invoke[*billing.ListPage[billing.PaymentMethod]](t.Context(), a.alpha, "ListPaymentMethods", methods[4].CustomerID, billing.PaymentMethodListParams{})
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
		holds, err := invoke[*billing.ListPage[billing.DestructiveHold]](t.Context(), a.alpha, "ListDestructiveHolds", billing.DestructiveHoldListParams{})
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
		require.NoError(t, a.engine.Start(t.Context()))
		require.NoError(t, fleet.Start(t.Context()))
		runRegistered(t, fleet, "openrails.billing_pass", 1)
		waiting := subscriptionState(t, a, sub.ID, "awaiting_method")
		a.clock.Advance(waiting.Dunning.FinalRetryAt.Add(2 * time.Hour).Sub(a.clock.Now()))
		runRegistered(t, fleet, "openrails.billing_pass", 1)
		// It waits on the merchant's destructive arming, under that cause's
		// finding.
		require.Eventually(t, func() bool { return mail.count("life.block.destructive") == 1 }, 20*time.Second, 20*time.Millisecond,
			"the held outcome alerts its operator")
		subscriptionState(t, a, sub.ID, "awaiting_method")
		a.clock.Advance(time.Hour)
		runRegistered(t, fleet, "openrails.billing_pass", 1)
		alertsSettled(t, fleet)
		require.Equal(t, 1, mail.count("life.block.destructive"), "once per case")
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

// raiseSubject raises the record key of a type whose records are each their
// own finding, at severity ("" the type's), and answers its finding.
func raiseSubject(t *testing.T, w *world, database *db.DB, findingType, key, severity string) billing.FindingID {
	t.Helper()
	raise(t, w, database, findings.Observation{FindingType: findingType, SubjectKey: key, Severity: severity})
	page, err := invoke[*billing.ListPage[billing.Finding]](t.Context(), w.alpha, "ListFindings", billing.FindingListParams{Type: findingType})
	require.NoError(t, err)
	for _, f := range page.Items {
		if f.CauseKey == key {
			return f.ID
		}
	}
	t.Fatalf("%s %s has no open finding", findingType, key)
	return billing.FindingID{}
}

// emailDelivery is the queued alert delivery to the alert email, if any.
func emailDelivery(t *testing.T, fleet *river.Client[pgx.Tx]) *rivertype.JobRow {
	t.Helper()
	jobs, err := fleet.JobList(t.Context(), river.NewJobListParams().Kinds(alertjob.DeliveryKind).First(100))
	require.NoError(t, err)
	for _, job := range jobs.Jobs {
		var args alertjob.DeliveryArgs
		require.NoError(t, json.Unmarshal(job.EncodedArgs, &args))
		if args.Channel != nil && args.Channel.Type == alertjob.ChannelEmail {
			return job
		}
	}
	return nil
}

// undeliverableChannels waits for alpha's open life.alerts.undeliverable
// finding to name exactly channels, and answers it.
func undeliverableChannels(t *testing.T, w *world, channels ...string) billing.FindingID {
	t.Helper()
	var id billing.FindingID
	require.Eventually(t, func() bool {
		page, err := invoke[*billing.ListPage[billing.Finding]](t.Context(), w.alpha, "ListFindings", billing.FindingListParams{Type: "life.alerts.undeliverable"})
		require.NoError(t, err)
		if len(page.Items) != 1 {
			return false
		}
		id = page.Items[0].ID
		return slices.Equal(findingRecords(t, w.alpha, id), channels)
	}, 20*time.Second, 20*time.Millisecond, "alerts cannot reach %v", channels)
	return id
}
