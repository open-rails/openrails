package messages

import (
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/open-rails/helpers/message"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db/models"
)

var alphaProfile = models.MerchantProfileConfiguration{DisplayName: "Alpha", SupportURL: "https://alpha.example/help",
	BillingURL: "https://alpha.example/billing", SubscribeURL: "https://alpha.example/plans", FromEmail: "billing@alpha.example"}

// alpha is kind's message from Alpha.
func alpha(kind models.NotificationEventType, d models.NotificationData) message.Message {
	return compose(fact{EventType: string(kind), Data: d, OccurredAt: time.Date(2026, 11, 23, 15, 4, 0, 0, time.UTC),
		CustomerID: uuid.New(), Profile: alphaProfile})
}

// text is m as one string: title, body, fields and link.
func text(m message.Message) string {
	out := []string{m.Title, m.Body}
	for _, f := range m.Shown() {
		out = append(out, f.Label+": "+f.Value)
	}
	if m.Link != nil {
		out = append(out, m.Link.Label+": "+m.Link.URL)
	}
	return strings.Join(out, "\n")
}

func requireText(t *testing.T, m message.Message, title string, want ...string) {
	t.Helper()
	if m.Title != title {
		t.Errorf("title %q, want %q", m.Title, title)
	}
	for _, w := range want {
		if !strings.Contains(text(m), w) {
			t.Errorf("lacks %q:\n%s", w, text(m))
		}
	}
}

func amount(v int64) *int64 { return &v }

func TestEveryEventTypeComposesAValidMessage(t *testing.T) {
	at := time.Date(2026, 12, 23, 0, 0, 0, 0, time.UTC)
	full := models.NotificationData{Currency: "USD", Amount: amount(9_990_000), AmountDue: amount(9_990_000), OldAmount: amount(1), NewAmount: amount(2),
		OverdueAmount: amount(3), AvailableAmount: amount(4), ProductName: "Pro", EndedAt: &at, EffectiveAt: &at, DueAt: &at, PeriodEndsAt: &at}
	for _, kind := range EventTypes() {
		for _, d := range []models.NotificationData{full, {}} {
			m := alpha(models.NotificationEventType(kind), d)
			if m.To.Email != "" || strings.HasPrefix(m.Body, "Hi ") || m.Value("customer_name") != "" {
				t.Errorf("%s: a notice names no contact and greets no one: %+v", kind, m)
			}
			m.To.Email = "ada@example.test"
			if err := m.Validate(); err != nil {
				t.Fatalf("%s: %v", kind, err)
			}
			if m.Category != "openrails."+kind || m.Locale != "en" || m.From.Email != "billing@alpha.example" ||
				strings.Contains(m.Title, " to .") || strings.HasSuffix(m.Title, " ") {
				t.Errorf("%s: %+v", kind, m)
			}
		}
		bare := compose(fact{EventType: kind, OccurredAt: at, CustomerID: uuid.New()})
		bare.To.Email = "ada@example.test"
		if err := bare.Validate(); err != nil || bare.From != nil || bare.Link != nil {
			t.Errorf("%s without a profile: %v %+v", kind, err, bare)
		}
	}
}

func TestReceipts(t *testing.T) {
	purchase := alpha(models.NotificationOneOffPurchaseCompleted, models.NotificationData{Amount: amount(12_500_000), Currency: "USD", ProductName: "Guide", InvoiceNumber: 1001})
	requireText(t, purchase, "Your receipt from Alpha", "Purchased: Guide\nAmount paid: 12.50 USD\nInvoice: 1001\nDate: November 23, 2026", "Questions? https://alpha.example/help")
	jpy := alpha(models.NotificationOneOffPurchaseCompleted, models.NotificationData{Amount: amount(5_000_000), Currency: "JPY", ProductName: "Guide"})
	requireText(t, jpy, "Your receipt from Alpha", "Amount paid: 500 JPY")
	refund := alpha(models.NotificationRefundCompleted, models.NotificationData{Amount: amount(4_000_000), Currency: "USD", ProductName: "Guide", InvoiceNumber: 1001})
	requireText(t, refund, "Your refund from Alpha", "We refunded 4.00 USD for Guide.", "Invoice: 1001\nRefunded: 4.00 USD\nDate: November 23, 2026")
	void := alpha(models.NotificationRefundCompleted, models.NotificationData{Amount: amount(4_000_000), Currency: "USD", ProductName: "Guide", Voided: true})
	requireText(t, void, "Your payment to Alpha was canceled", "Your payment of 4.00 USD for Guide was canceled; you weren't charged.", "Canceled: 4.00 USD")
	if strings.Contains(text(void), "efund") {
		t.Errorf("a void is no refund:\n%s", text(void))
	}
	start, end := time.Date(2026, 11, 23, 0, 0, 0, 0, time.UTC), time.Date(2026, 12, 23, 0, 0, 0, 0, time.UTC)
	subscribed := alpha(models.NotificationSubscriptionStarted, models.NotificationData{Amount: amount(9_990_000), Currency: "USD", ProductName: "Pro", PeriodStartsAt: &start, PeriodEndsAt: &end})
	requireText(t, subscribed, "Your subscription to Alpha has started", "Thank you for subscribing to Pro.",
		"Amount paid: 9.99 USD\nBilling period: November 23, 2026 to December 23, 2026\nDate: November 23, 2026")
}

func TestCancellationsAndEndingsSayTheirCause(t *testing.T) {
	ends := time.Date(2026, 12, 23, 0, 0, 0, 0, time.UTC)
	canceled := func(reason string) message.Message {
		return alpha(models.NotificationSubscriptionCanceled, models.NotificationData{Reason: reason, EndedAt: &ends, ProductName: "Pro"})
	}
	requireText(t, canceled("user_cancel"), "You canceled your subscription to Alpha", "This confirms that you canceled your subscription to Pro.",
		"You keep your access until December 23, 2026. You won't be charged again.", "Resume your subscription: https://alpha.example/billing")
	staff := canceled("admin")
	requireText(t, staff, "Your subscription to Alpha was canceled", "Your subscription to Pro was canceled by Alpha.", "Contact us: https://alpha.example/help")
	if strings.Contains(text(staff), "Questions?") {
		t.Errorf("support is the action already:\n%s", text(staff))
	}
	requireText(t, canceled("rail_cancel"), "Your subscription to Alpha is canceled", "Subscribe again: https://alpha.example/plans")
	ended := func(reason string, due *int64) message.Message {
		return alpha(models.NotificationSubscriptionEnded, models.NotificationData{Reason: reason, EndedAt: &ends, AccessEnded: true, ProductName: "Pro", AmountDue: due, Currency: "USD"})
	}
	requireText(t, ended("expired", amount(10_000_000)), "Your subscription to Alpha has ended",
		"We couldn't take your renewal payment of 10.00 USD, so your subscription to Pro has ended.", "Your access ended on December 23, 2026. You won't be charged again.")
	requireText(t, ended("non_recoverable", nil), "Your subscription to Alpha has ended", "Your bank told us your card can no longer be charged")
	neutral := ended("access_ended", nil)
	requireText(t, neutral, "Your subscription to Alpha has ended",
		"Your subscription to Pro has ended.",
		"Your access ended on December 23, 2026.",
		"We'd love to have you back. Subscribe again any time.",
		"Subscribe again: https://alpha.example/plans")
	if strings.Contains(text(neutral), "charged") || strings.Contains(text(neutral), "payment") {
		t.Errorf("an access_ended notice makes no claim about charges or failed payments:\n%s", text(neutral))
	}
	stopped := alpha(models.NotificationInvoiceCollectionStopped, models.NotificationData{Reason: "schedule_exhausted", AmountDue: amount(30_000_000), Currency: "USD"})
	requireText(t, stopped, "We stopped charging your card for Alpha", "Your payments failed several times, so we have stopped trying to collect the 30.00 USD you owe.")
}

func TestNotices(t *testing.T) {
	from := time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC)
	reprice := alpha(models.NotificationSubscriptionRepriceScheduled, models.NotificationData{OldAmount: amount(10_000_000), NewAmount: amount(12_000_000), Currency: "USD", EffectiveAt: &from})
	requireText(t, reprice, "The price of your subscription to Alpha is changing", "is changing from 10.00 USD to 12.00 USD, starting January 1, 2027.",
		"Manage your subscription: https://alpha.example/billing")
	expiring := alpha(models.NotificationPaymentMethodUpdateRequired, models.NotificationData{Reason: "card_expiring", PeriodEndsAt: &from, ProductName: "Pro"})
	requireText(t, expiring, "Update your payment method for Alpha", "The card on file for Pro expires before your next renewal on January 1, 2027.")
	auto := alpha(models.NotificationInvoiceDue, models.NotificationData{AmountDue: amount(1_000_000), Currency: "USD", CollectionMethod: billing.CollectChargeAutomatically})
	requireText(t, auto, "Payment due to Alpha", "We'll charge your payment method")
	if auto.Link != nil {
		t.Error("an invoice charged automatically asks for no payment")
	}
	months12 := 12
	upcoming := alpha(models.NotificationSubscriptionRenewalUpcoming, models.NotificationData{
		Amount: amount(99_000_000), Currency: "USD", PeriodEndsAt: &from, ProductName: "Pro Annual",
		BillingIntervalMonths: &months12, Reason: "annual",
	})
	requireText(t, upcoming, "Your subscription to Alpha renews soon",
		"Your Pro Annual subscription will renew automatically on January 1, 2027 for 99.00 USD.",
		"Plan: Pro Annual",
		"Renewal amount: 99.00 USD",
		"Renewal date: January 1, 2027",
		"Billing interval: Yearly",
		"Manage or cancel your subscription: https://alpha.example/billing")
	if upcoming.Value("billing_interval_months") != "12" || upcoming.Value("billing_url") != "https://alpha.example/billing" || upcoming.Value("reason") != "annual" {
		t.Errorf("upcoming renewal data fields: %+v", upcoming.Fields)
	}
	months1 := 1
	discountedRenewal := alpha(models.NotificationAccessRenewalRequired, models.NotificationData{
		ProductName: "Pro", EndedAt: &from, Currency: "USD",
		Amount: amount(14_950_000), OldAmount: amount(24_950_000),
		DiscountDuration: billing.DiscountDurationForever, DiscountExpiresAt: &from,
		BillingIntervalMonths: &months1, RecoveryAction: billing.NotificationRecoveryResubscribe,
	})
	requireText(t, discountedRenewal, "Action required: renew your Pro access",
		"Your Pro access ends on January 1, 2027.",
		"Your grandfathered rate of 14.95 USD per month (regularly 24.95 USD) applies automatically at checkout when you subscribe before January 1, 2027.",
		"Plan: Pro",
		"Access ends: January 1, 2027",
		"Your rate: 14.95 USD",
		"Regular price: 24.95 USD",
		"Billing interval: Monthly",
		"Renew membership: https://alpha.example/plans")
	earlierOffer := time.Date(2026, 12, 28, 0, 0, 0, 0, time.UTC)
	onceDiscountRenewal := alpha(models.NotificationAccessRenewalRequired, models.NotificationData{
		ProductName: "Pro", EndedAt: &from, Currency: "USD",
		Amount: amount(14_950_000), OldAmount: amount(24_950_000),
		DiscountDuration: billing.DiscountDurationOnce, DiscountExpiresAt: &earlierOffer,
		BillingIntervalMonths: &months1, RecoveryAction: billing.NotificationRecoveryResubscribe,
	})
	requireText(t, onceDiscountRenewal, "Action required: renew your Pro access",
		"Your Pro access ends on January 1, 2027.",
		"Your discounted first payment of 14.95 USD applies automatically at checkout when you subscribe before December 28, 2026.",
		"After it, the regular price of 24.95 USD per month applies.",
		"Your first payment: 14.95 USD",
		"Offer expires: December 28, 2026")
	repeatingRenewal := alpha(models.NotificationAccessRenewalRequired, models.NotificationData{
		ProductName: "Pro", EndedAt: &from, Currency: "USD",
		Amount: amount(14_950_000), OldAmount: amount(24_950_000),
		DiscountDuration: billing.DiscountDurationRepeating, DiscountDurationCycles: new(3), DiscountExpiresAt: &from,
		BillingIntervalMonths: &months1, RecoveryAction: billing.NotificationRecoveryResubscribe,
	})
	requireText(t, repeatingRenewal, "Action required: renew your Pro access",
		"Your discounted rate of 14.95 USD per month for your first 3 payments applies automatically at checkout when you subscribe before January 1, 2027.",
		"After them, the regular price of 24.95 USD per month applies.",
		"Your first 3 payments: 14.95 USD")
	if strings.Contains(text(onceDiscountRenewal), "grandfathered") {
		t.Errorf("non-forever discount must not claim grandfathered rate:\n%s", text(onceDiscountRenewal))
	}
	reminderRenewal := alpha(models.NotificationAccessRenewalReminder, models.NotificationData{
		ProductName: "Pro", EndedAt: &from, Currency: "USD",
		Amount: amount(14_950_000), OldAmount: amount(24_950_000),
		DiscountDuration: billing.DiscountDurationForever, DiscountExpiresAt: &from,
		BillingIntervalMonths: &months1, RecoveryAction: billing.NotificationRecoveryResubscribe,
	})
	requireText(t, reminderRenewal, "Final reminder: your Pro access ends on January 1, 2027",
		"This is a final reminder that your Pro access ends on January 1, 2027.",
		"Your grandfathered rate of 14.95 USD per month (regularly 24.95 USD) applies automatically at checkout when you subscribe before January 1, 2027.",
		"Renew membership: https://alpha.example/plans")
	standardRenewal := alpha(models.NotificationAccessRenewalRequired, models.NotificationData{
		ProductName: "Pro", EndedAt: &from, Currency: "USD",
		Amount: amount(24_950_000), BillingIntervalMonths: &months1,
		RecoveryAction: billing.NotificationRecoveryResubscribe,
	})
	requireText(t, standardRenewal, "Action required: renew your Pro access",
		"Your Pro access ends on January 1, 2027.",
		"Subscribe before January 1, 2027 to keep uninterrupted access.",
		"Plan: Pro",
		"Access ends: January 1, 2027",
		"Price: 24.95 USD",
		"Billing interval: Monthly",
		"Renew membership: https://alpha.example/plans")
	if strings.Contains(text(standardRenewal), "grandfathered") {
		t.Errorf("standard renewal must not mention grandfathered rate:\n%s", text(standardRenewal))
	}
}

func TestComposeLocaleResolution(t *testing.T) {
	at := time.Date(2026, 11, 23, 15, 4, 0, 0, time.UTC)
	base := fact{EventType: string(models.NotificationSubscriptionRenewalUpcoming), OccurredAt: at, CustomerID: uuid.New(), Profile: alphaProfile}

	if got := compose(base).Locale; got != "en" {
		t.Fatalf("empty locale fell back to %q, want en", got)
	}
	f := base
	f.DefaultLocale = "pt_br"
	if got := compose(f).Locale; got != "pt-BR" {
		t.Fatalf("merchant default locale = %q, want pt-BR", got)
	}
	f.Locale = "ja"
	if got := compose(f).Locale; got != "ja" {
		t.Fatalf("customer locale = %q, want ja", got)
	}
	f.Locale = "not a tag!!!"
	if got := compose(f).Locale; got != "pt-BR" {
		t.Fatalf("invalid customer locale fell back to %q, want pt-BR", got)
	}
}

// sample is a fact of kind with every field its producers fill.
func sample(kind string) fact {
	at := time.Date(2026, 11, 23, 15, 4, 0, 0, time.UTC)
	later, sooner := at.AddDate(0, 1, 0), at.AddDate(0, 0, 7)
	seats, retries := 3, 2
	d := models.NotificationData{Currency: "USD"}
	invoice, payment := billing.InvoiceID(uuid.MustParse("019a0000-0000-7000-8000-000000000001")), billing.PaymentID(uuid.MustParse("019a0000-0000-7000-8000-000000000002"))
	sub := billing.SubscriptionID(uuid.MustParse("019a0000-0000-7000-8000-000000000003"))
	switch models.NotificationEventType(kind) {
	case models.NotificationOneOffPurchaseCompleted, models.NotificationUsageCharged:
		d.Amount, d.ProductName, d.PaymentID, d.InvoiceID, d.InvoiceNumber = amount(12_500_000), "Field guide", payment, invoice, 1001
	case models.NotificationRefundCompleted:
		d.Amount, d.ProductName, d.PaymentID, d.InvoiceID, d.InvoiceNumber = amount(12_500_000), "Field guide", payment, invoice, 1001
		d.RefundedPaymentID = billing.PaymentID(uuid.MustParse("019a0000-0000-7000-8000-000000000004"))
	case models.NotificationSubscriptionStarted, models.NotificationSubscriptionRenewed:
		d.SubscriptionID, d.Amount, d.PeriodStartsAt, d.PeriodEndsAt = sub, amount(9_990_000), &at, &later
	case models.NotificationSubscriptionRenewalUpcoming:
		months := 12
		d.SubscriptionID, d.Amount, d.PeriodEndsAt, d.BillingIntervalMonths, d.Reason = sub, amount(99_000_000), &later, &months, "annual"
	case models.NotificationSubscriptionEnded:
		d.SubscriptionID, d.Reason, d.EndedAt, d.AccessEnded = sub, "user_cancel", &at, true
	case models.NotificationSubscriptionCanceled:
		d.SubscriptionID, d.Reason, d.EndedAt = sub, "user_cancel", &later
	case models.NotificationPaymentMethodFailed:
		d.SubscriptionID, d.Amount, d.NextAttemptAt, d.RetriesLeft = sub, amount(9_990_000), &sooner, &retries
		d.RetryStatus, d.RecoveryAction = billing.NotificationRetryScheduled, billing.NotificationRecoveryUpdatePaymentMethod
	case models.NotificationPaymentMethodUpdateRequired:
		d.SubscriptionID, d.Reason, d.PeriodEndsAt = sub, "card_expiring", &later
		d.RetryStatus, d.RecoveryAction = billing.NotificationRetryPaymentMethodRequired, billing.NotificationRecoveryUpdatePaymentMethod
	case models.NotificationPaymentAuthenticationRequired:
		d.Amount, d.ProductName, d.InvoiceID = amount(9_990_000), "Pro plan", invoice
		d.RetryStatus, d.RecoveryAction = billing.NotificationRetryStopped, billing.NotificationRecoveryAuthenticatePayment
	case models.NotificationInvoiceCollectionStopped:
		d.InvoiceID, d.AmountDue, d.Reason = invoice, amount(30_000_000), "schedule_exhausted"
		d.RetryStatus, d.RecoveryAction = billing.NotificationRetryStopped, billing.NotificationRecoveryUpdatePaymentMethod
	case models.NotificationAccountDelinquent, models.NotificationAccountDelinquencyClosed:
		d.OverdueAmount, d.OverdueInvoices, d.OverdueStartedAt = amount(30_000_000), 2, &at
	case models.NotificationBalanceLow, models.NotificationBalanceDepleted:
		d.AvailableAmount, d.OwedAmount, d.LowBalanceAmount = amount(4_000_000), amount(0), amount(5_000_000)
	case models.NotificationInvoiceDue, models.NotificationInvoiceOverdue:
		d.InvoiceID, d.AmountDue, d.DueAt, d.CollectionMethod = invoice, amount(30_000_000), &sooner, billing.CollectSendInvoice
	case models.NotificationSubscriptionRepriceScheduled:
		d.SubscriptionID, d.OldAmount, d.NewAmount, d.EffectiveAt = sub, amount(10_000_000), amount(12_000_000), &later
	case models.NotificationSubscriptionPlanChangeScheduled:
		d.SubscriptionID, d.OldAmount, d.NewAmount, d.EffectiveAt, d.ToProductName = sub, amount(10_000_000), amount(20_000_000), &later, "Team plan"
	case models.NotificationSubscriptionChanged:
		d.SubscriptionID, d.Amount, d.Quantity, d.EffectiveAt, d.ToProductName = sub, amount(5_000_000), &seats, &at, "Team plan"
	case models.NotificationAgreementRevoked:
		d.EffectiveAt, d.AmountDue, d.InvoiceID = &at, amount(3_000_000), invoice
	case models.NotificationDuplicateBillingResolved:
		d.SubscriptionID, d.Amount, d.ProductName = sub, amount(19_980_000), "Pro plan"
		d.ResolutionID = billing.DuplicateResolutionID(uuid.MustParse("019a0000-0000-7000-8000-000000000005"))
	case models.NotificationAccessRenewalRequired, models.NotificationAccessRenewalReminder:
		months := 1
		d.ProductID = billing.ProductID(uuid.MustParse("019a0000-0000-7000-8000-000000000006"))
		d.DiscountID = billing.DiscountID(uuid.MustParse("019a0000-0000-7000-8000-000000000007"))
		d.DiscountDuration = billing.DiscountDurationForever
		d.DiscountExpiresAt = &later
		d.ProductName, d.EndedAt = "Pro plan", &later
		d.Amount, d.OldAmount, d.BillingIntervalMonths = amount(14_950_000), amount(24_950_000), &months
		d.RecoveryAction = billing.NotificationRecoveryResubscribe
	}
	return fact{EventType: kind, Data: d, OccurredAt: at, CustomerID: uuid.New(),
		ProductName: "Pro plan", Profile: alphaProfile, CardLast4: "4242"}
}

func TestKeyedFields(t *testing.T) {
	for _, kind := range EventTypes() {
		m := compose(sample(kind))
		seen := map[string]bool{}
		for _, f := range m.Fields {
			if f.Key == "" || seen[f.Key] || f.Key != strings.ToLower(f.Key) {
				t.Errorf("%s: field %+v: every field has its own lowercase key", kind, f)
			}
			seen[f.Key] = true
		}
		for _, key := range []string{"merchant_name", "support_url", "occurred_at", "card_last4"} {
			if m.Value(key) == "" {
				t.Errorf("%s: no %s", kind, key)
			}
		}
	}
	receipt := compose(sample(string(models.NotificationOneOffPurchaseCompleted)))
	for key, want := range map[string]string{"amount": "12.50 USD", "currency": "USD", "invoice_number": "1001", "invoice_id": "in_019a0000-0000-7000-8000-000000000001",
		"payment_id": "pay_019a0000-0000-7000-8000-000000000002", "product_name": "Field guide", "card_last4": "4242", "occurred_at": "November 23, 2026"} {
		if got := receipt.Value(key); got != want {
			t.Errorf("receipt %s: %q, want %q", key, got, want)
		}
	}
	if len(receipt.Shown()) != 4 {
		t.Errorf("a receipt shows its four fields: %+v", receipt.Shown())
	}
	started := compose(sample(string(models.NotificationSubscriptionStarted)))
	if started.Value("billing_period") != "November 23, 2026 to December 23, 2026" || started.Value("period_starts_at") != "November 23, 2026" ||
		started.Value("period_ends_at") != "December 23, 2026" || started.Value("subscription_id") == "" {
		t.Errorf("subscription_started: %+v", started.Fields)
	}
}
