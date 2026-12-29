package messages

import (
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/open-rails/helpers/message"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/currency"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/shared/moneyutil"
)

// Category is the message category of a fact of eventType.
func Category(eventType string) string { return "openrails." + eventType }

// fact is what a message is about and whom: the customer by id only, its
// receiver holding its contact.
type fact struct {
	EventType  string
	Data       models.NotificationData
	OccurredAt time.Time
	CustomerID uuid.UUID
	// ProductName is the subscription's product when the fact names none.
	ProductName string
	Profile     models.MerchantProfileConfiguration
	// Units are the merchant's own units, whose amounts show at their scale.
	Units currency.Registry
	// CardLast4 is the card the fact is about, if any.
	CardLast4 string
	// Locale is the customer's observed BCP-47 language tag, if any.
	Locale string
	// DefaultLocale is the merchant's default BCP-47 language tag, if any.
	DefaultLocale string
}

// draft is a message being written: a blank paragraph or field is left out.
type draft struct {
	title  string
	body   []string
	fields []message.Field
	link   *message.Link
}

func (d *draft) say(paragraphs ...string) {
	for _, p := range paragraphs {
		if p = strings.TrimSpace(p); p != "" {
			d.body = append(d.body, p)
		}
	}
}

// field shows a fact under label; key names it for a host's template.
func (d *draft) field(key, label, value string) {
	if value != "" {
		d.fields = append(d.fields, message.Field{Key: key, Label: label, Value: value})
	}
}

func (d *draft) act(label, url string) {
	if url != "" {
		d.link = &message.Link{Label: label, URL: url}
	}
}

// data adds what f names, keyed for a host's template, as data fields the
// direct senders do not show: each key a shown field has not set.
func (d *draft) data(f fact, amount func(*int64) string, product, to string) {
	n, p := f.Data, f.Profile
	id := func(zero bool, s string) string {
		if zero {
			return ""
		}
		return s
	}
	flag := func(b bool) string {
		if b {
			return "true"
		}
		return ""
	}
	retries := ""
	if n.RetriesLeft != nil {
		retries = strconv.Itoa(*n.RetriesLeft)
	}
	billingURL := or(p.BillingURL, p.SupportURL)
	for _, kv := range [][2]string{
		{"merchant_name", p.DisplayName}, {"support_url", p.SupportURL}, {"billing_url", billingURL},
		{"product_name", product}, {"from_product_name", n.FromProductName}, {"to_product_name", to},
		{"currency", string(n.Currency)}, {"amount", amount(n.Amount)}, {"amount_due", amount(n.AmountDue)},
		{"old_amount", amount(n.OldAmount)}, {"new_amount", amount(n.NewAmount)}, {"overdue_amount", amount(n.OverdueAmount)},
		{"available_amount", amount(n.AvailableAmount)}, {"owed_amount", amount(n.OwedAmount)}, {"low_balance_amount", amount(n.LowBalanceAmount)},
		{"amount_due_line", amount(n.AmountDueLine)},
		{"occurred_at", day(&f.OccurredAt)}, {"ended_at", day(n.EndedAt)}, {"effective_at", day(n.EffectiveAt)},
		{"period_starts_at", day(n.PeriodStartsAt)}, {"period_ends_at", day(n.PeriodEndsAt)}, {"due_at", day(n.DueAt)},
		{"next_attempt_at", day(n.NextAttemptAt)}, {"overdue_started_at", day(n.OverdueStartedAt)},
		{"billing_interval", billingIntervalText(n.BillingIntervalMonths, n.BillingIntervalHours)},
		{"billing_interval_months", quantity(n.BillingIntervalMonths)},
		{"billing_interval_hours", quantity(n.BillingIntervalHours)},
		{"invoice_id", id(n.InvoiceID.IsZero(), n.InvoiceID.String())}, {"invoice_number", count(n.InvoiceNumber)},
		{"payment_id", id(n.PaymentID.IsZero(), n.PaymentID.String())},
		{"refunded_payment_id", id(n.RefundedPaymentID.IsZero(), n.RefundedPaymentID.String())},
		{"subscription_id", id(n.SubscriptionID.IsZero(), n.SubscriptionID.String())}, {"card_last4", f.CardLast4},
		{"quantity", quantity(n.Quantity)}, {"overdue_invoices", count(int64(n.OverdueInvoices))}, {"retries_left", retries},
		{"reason", n.Reason}, {"retry_status", string(n.RetryStatus)}, {"recovery_action", string(n.RecoveryAction)},
		{"collection_method", string(n.CollectionMethod)},
		{"discount_id", id(n.DiscountID.IsZero(), n.DiscountID.String())},
		{"discount_duration", string(n.DiscountDuration)},
		{"discount_duration_cycles", quantity(n.DiscountDurationCycles)},
		{"discount_expires_at", day(n.DiscountExpiresAt)},
		{"voided", flag(n.Voided)}, {"access_ended", flag(n.AccessEnded)}, {"downgrade_applied", flag(n.DowngradeApplied)},
	} {
		if kv[1] != "" && !slices.ContainsFunc(d.fields, func(x message.Field) bool { return x.Key == kv[0] }) {
			d.fields = append(d.fields, message.Field{Key: kv[0], Value: kv[1], Type: message.FieldData})
		}
	}
}

// with is prefix+v+suffix, or nothing without v.
func with(prefix, v string, suffix ...string) string {
	if v == "" {
		return ""
	}
	return prefix + v + strings.Join(suffix, "")
}

// or is the first of vs that is set.
func or(vs ...string) string {
	for _, v := range vs {
		if v != "" {
			return v
		}
	}
	return ""
}

// compose writes f's message in English: its words, facts and one action,
// from the merchant's profile, greeting no one. Layout is the sender's.
func compose(f fact) message.Message {
	d, p := f.Data, f.Profile
	amount := func(v *int64) string {
		if v == nil || d.Currency == "" {
			return ""
		}
		if u, ok := f.Units.Unit(string(d.Currency)); ok {
			return moneyutil.FormatUnits(*v, u)
		}
		return moneyutil.FormatAmount(*v, string(d.Currency))
	}
	product := or(d.ProductName, f.ProductName)
	to := or(d.ToProductName, d.NewProduct)
	merchant := p.DisplayName
	billingURL := or(p.BillingURL, p.SupportURL)
	resubscribe := or(p.SubscribeURL, billingURL)
	occurred := day(&f.OccurredAt)
	statement := with("The charge appears on your statement as ", p.StatementDescriptor, ".")
	charged := map[string]bool{"user_cancel": true, "admin": true, "expired": true, "non_recoverable": true}
	contact := "If you didn't expect this, please contact us."

	m := &draft{}
	switch models.NotificationEventType(f.EventType) {
	case models.NotificationOneOffPurchaseCompleted:
		m.title = "Your receipt" + with(" from ", merchant)
		m.say("Thank you for your purchase.", statement)
		m.field("product_name", "Purchased", product)
		m.field("amount", "Amount paid", amount(d.Amount))
		m.field("invoice_number", "Invoice", count(d.InvoiceNumber))
		m.field("occurred_at", "Date", occurred)
		m.act("Your account", billingURL)
	case models.NotificationUsageCharged:
		m.title = "Your receipt" + with(" from ", merchant)
		m.say(with("We charged ", amount(d.Amount), " for your usage."), statement)
		m.field("invoice_number", "Invoice", count(d.InvoiceNumber))
		m.field("amount", "Amount paid", amount(d.Amount))
		m.field("occurred_at", "Date", occurred)
	case models.NotificationRefundCompleted:
		m.field("invoice_number", "Invoice", count(d.InvoiceNumber))
		if d.Voided {
			m.title = "Your payment" + with(" to ", merchant) + " was canceled"
			m.say("Your payment"+with(" of ", amount(d.Amount))+with(" for ", product)+" was canceled; you weren't charged.",
				"If it shows on your statement as pending, it drops off in a few days.")
			m.field("amount", "Canceled", amount(d.Amount))
		} else {
			m.title = "Your refund" + with(" from ", merchant)
			m.say("We refunded "+or(amount(d.Amount), "your payment")+with(" for ", product)+".",
				"It can take a few days to reach your account"+with(", and it shows on your statement as ", p.StatementDescriptor)+".")
			m.field("amount", "Refunded", amount(d.Amount))
		}
		m.field("occurred_at", "Date", occurred)
	case models.NotificationDuplicateBillingResolved:
		m.title = "Your duplicate billing" + with(" with ", merchant) + " has been resolved"
		m.say("We found and stopped a duplicate subscription"+with(" for ", product)+" on your account. Your primary subscription remains active.",
			"We added "+or(amount(d.Amount), "credit")+" to your account balance, which will automatically apply to your upcoming renewals and invoices.",
			"If you prefer a cash refund to your original payment method for eligible charges instead, contact support with your resolution ID.")
		m.field("credit_amount", "Account credit added", amount(d.Amount))
		if !d.ResolutionID.IsZero() {
			m.field("resolution_id", "Resolution ID", d.ResolutionID.String())
		}
		m.field("product_name", "Plan", product)
		m.field("occurred_at", "Date", occurred)
		m.act("View your billing account", billingURL)
	case models.NotificationSubscriptionStarted:
		m.title = "Your subscription" + with(" to ", merchant) + " has started"
		m.say("Thank you for subscribing" + with(" to ", product) + ". Your subscription is active.")
		if d.Amount != nil {
			m.say(statement)
		}
		m.field("amount", "Amount paid", amount(d.Amount))
		if d.PeriodEndsAt != nil {
			m.field("billing_period", "Billing period", day(d.PeriodStartsAt)+" to "+day(d.PeriodEndsAt))
		}
		m.field("occurred_at", "Date", occurred)
		m.act("Manage or cancel your subscription", billingURL)
	case models.NotificationSubscriptionRenewed:
		m.title = "Your subscription" + with(" to ", merchant) + " has renewed"
		m.say("Your " + with("", product, " ") + "subscription has renewed" + with(" and runs until ", day(d.PeriodEndsAt)) + ".")
		if d.DowngradeApplied {
			m.say(with("As you asked, it is now ", to, "."))
		}
		m.field("amount", "Amount", amount(d.Amount))
		m.act("Manage or cancel your subscription", billingURL)
	case models.NotificationSubscriptionRenewalUpcoming:
		interval := billingIntervalText(d.BillingIntervalMonths, d.BillingIntervalHours)
		m.title = "Your subscription" + with(" to ", merchant) + " renews soon"
		m.say("Your "+with("", product, " ")+"subscription will renew automatically"+
			with(" on ", day(d.PeriodEndsAt))+with(" for ", amount(d.Amount))+".",
			"You don't need to do anything to keep your subscription. If you'd rather not continue, you can cancel before then.")
		m.field("product_name", "Plan", product)
		m.field("amount", "Renewal amount", amount(d.Amount))
		m.field("period_ends_at", "Renewal date", day(d.PeriodEndsAt))
		m.field("billing_interval", "Billing interval", interval)
		m.act("Manage or cancel your subscription", billingURL)
	case models.NotificationSubscriptionEnded:
		yours := "your subscription" + with(" to ", product)
		switch d.Reason {
		case "user_cancel":
			m.title = "You canceled your subscription" + with(" to ", merchant)
			m.say("This confirms that you canceled " + yours + ".")
		case "admin":
			m.title = "Your subscription" + with(" to ", merchant) + " was canceled"
			m.say("Your subscription" + with(" to ", product) + " was canceled by " + or(merchant, "us") + ".")
		case "expired":
			m.title = "Your subscription" + with(" to ", merchant) + " has ended"
			m.say("We couldn't take your renewal payment" + with(" of ", amount(d.AmountDue)) + ", so " + yours + " has ended.")
		case "non_recoverable":
			m.title = "Your subscription" + with(" to ", merchant) + " has ended"
			m.say("Your bank told us your card can no longer be charged, so " + yours + " has ended." +
				with(" We couldn't take your renewal payment of ", amount(d.AmountDue), "."))
		default:
			m.title = "Your subscription" + with(" to ", merchant) + " has ended"
			m.say("Your subscription" + with(" to ", product) + " has ended.")
		}
		ended := with("Your access ended on ", day(d.EndedAt), ". ")
		if charged[d.Reason] {
			ended += "You won't be charged again."
		}
		m.say(ended)
		if d.Reason == "admin" {
			m.say(contact)
			m.act("Contact us", p.SupportURL)
		} else {
			m.say("We'd love to have you back. Subscribe again any time.")
			m.act("Subscribe again", resubscribe)
		}
	case models.NotificationSubscriptionCanceled:
		yours := "your subscription" + with(" to ", product)
		switch d.Reason {
		case "user_cancel":
			m.title = "You canceled your subscription" + with(" to ", merchant)
			m.say("This confirms that you canceled " + yours + ".")
		case "admin":
			m.title = "Your subscription" + with(" to ", merchant) + " was canceled"
			m.say("Your subscription" + with(" to ", product) + " was canceled by " + or(merchant, "us") + ".")
		case "expired":
			m.title = "Your subscription" + with(" to ", merchant) + " is canceled"
			m.say("We couldn't take your renewal payment, so " + yours + " is canceled.")
		case "non_recoverable":
			m.title = "Your subscription" + with(" to ", merchant) + " is canceled"
			m.say("Your bank told us your card can no longer be charged, so " + yours + " is canceled.")
		default:
			m.title = "Your subscription" + with(" to ", merchant) + " is canceled"
			m.say("Your subscription" + with(" to ", product) + " is canceled.")
		}
		m.say(with("You keep your access until ", day(d.EndedAt), ". ") + "You won't be charged again.")
		switch d.Reason {
		case "user_cancel":
			m.say("Changed your mind? You can resume it before it ends.")
			m.act("Resume your subscription", billingURL)
		case "admin":
			m.say(contact)
			m.act("Contact us", p.SupportURL)
		default:
			m.say("You can subscribe again any time.")
			m.act("Subscribe again", resubscribe)
		}
	case models.NotificationPaymentMethodFailed:
		m.title = "Your payment" + with(" to ", merchant) + " didn't go through"
		m.say("We couldn't take your payment"+with(" of ", or(amount(d.Amount), amount(d.AmountDue)))+with(" for ", product)+"."+
			with(" We'll try again on ", day(d.NextAttemptAt), "."), "To keep your access, update your payment method.")
		m.act("Update your payment method", billingURL)
	case models.NotificationPaymentMethodUpdateRequired:
		m.title = "Update your payment method" + with(" for ", merchant)
		if d.Reason == "card_expiring" {
			m.say("The card on file" + with(" for ", product) + " expires before your next renewal" + with(" on ", day(d.PeriodEndsAt)) + ".")
		} else {
			m.say("Your bank declined the card on file" + with(" for ", product) + ", and it won't work for future payments, so we've stopped charging it.")
		}
		m.say("Add or update a card to keep your access.")
		m.act("Update your card", billingURL)
	case models.NotificationPaymentAuthenticationRequired:
		m.title = "Confirm your payment" + with(" to ", merchant)
		m.say("Your bank asks you to confirm your payment" + with(" of ", amount(d.Amount)) + with(" for ", product) + " before it goes through.")
		m.act("Confirm your payment", billingURL)
	case models.NotificationInvoiceCollectionStopped:
		m.title = "We stopped charging your card" + with(" for ", merchant)
		cause := "Your payments failed several times"
		if d.Reason == "non_recoverable" {
			cause = "Your bank told us your card can no longer be charged"
		}
		m.say(cause+", so we have stopped trying to collect"+with(" the ", amount(d.AmountDue), " you owe")+".",
			"The amount is still owed, and you can settle it yourself: pay it or add another payment method.")
		m.act("Pay or add a payment method", billingURL)
	case models.NotificationAccountDelinquent:
		m.title = "Your account" + with(" with ", merchant) + " is overdue"
		m.say("You have " + or(amount(d.OverdueAmount), "a balance") + " overdue" + with(" across ", count(int64(d.OverdueInvoices)), " invoices") +
			". Until it is paid, new purchases may be refused.")
		m.act("Pay now", billingURL)
	case models.NotificationAccountDelinquencyClosed:
		m.title = "Your account" + with(" with ", merchant) + " is up to date"
		m.say("Thank you: your overdue balance is settled and your account is in good standing again.")
	case models.NotificationAgreementRevoked:
		m.title = "Your payment agreement" + with(" with ", merchant) + " has ended"
		m.say("As you asked, we will no longer charge your payment method automatically" + with(" from ", day(d.EffectiveAt)) + "." +
			with(" You still owe ", amount(d.AmountDue), ", which you can pay yourself."))
		if d.AmountDue != nil {
			m.act("Pay now", billingURL)
		}
	case models.NotificationBalanceDepleted:
		m.title = "Your balance" + with(" with ", merchant) + " has run out"
		if d.Reason == "expired" {
			m.say("Your credits have expired, so new usage may be refused.")
		} else {
			m.say("Your balance has run out, so new usage may be refused.")
		}
		m.say("Add funds to keep going.")
		m.act("Add funds", billingURL)
	case models.NotificationBalanceLow:
		m.title = "Your balance" + with(" with ", merchant) + " is running low"
		m.say("Your balance is down to "+or(amount(d.AvailableAmount), "a little")+".", "Add funds to keep going.")
		m.act("Add funds", billingURL)
	case models.NotificationReceivableHigh:
		m.title = "Your balance due" + with(" to ", merchant) + " has grown"
		m.say("You now owe " + or(amount(d.AmountDue), "more than your alert line") + ".")
		m.act("Review your billing", billingURL)
	case models.NotificationInvoiceDue:
		m.title = "Payment due" + with(" to ", merchant)
		m.say("You owe " + or(amount(d.AmountDue), "a balance") + with(", due on ", day(d.DueAt)) + ".")
		if d.CollectionMethod == billing.CollectChargeAutomatically {
			m.say("We'll charge your payment method; there's nothing you need to do.")
		} else {
			m.act("Pay now", billingURL)
		}
	case models.NotificationInvoiceOverdue:
		m.title = "Your payment" + with(" to ", merchant) + " is overdue"
		m.say("Your payment" + with(" of ", amount(d.AmountDue)) + with(" was due on ", day(d.DueAt), " and") + " is now overdue.")
		m.act("Pay now", billingURL)
	case models.NotificationPaymentMethodAutoUpdated:
		m.title = "Your card on file" + with(" with ", merchant) + " was updated"
		m.say("Your bank sent us your card's new details, so your payments carry on as before. There's nothing you need to do.")
		m.act("Review your payment methods", billingURL)
	case models.NotificationSubscriptionChanged:
		m.title = "Your subscription" + with(" to ", merchant) + " has changed"
		m.say("As you asked, your subscription has changed" + with(" to ", to) + with(", with ", quantity(d.Quantity), " seats") +
			with(", from ", day(d.EffectiveAt)) + "." + with(" You were charged ", amount(d.Amount), " for the change."))
		m.act("Manage your subscription", billingURL)
	case models.NotificationSubscriptionPlanChangeScheduled:
		m.title = "Your subscription" + with(" to ", merchant) + " is changing"
		m.say("Your subscription is changing"+with(" to ", to)+with(" at ", amount(d.NewAmount))+with(", starting ", day(d.EffectiveAt))+".",
			"If you'd rather not continue, you can cancel before then.")
		m.act("Manage your subscription", billingURL)
	case models.NotificationSubscriptionRepriceScheduled:
		m.title = "The price of your subscription" + with(" to ", merchant) + " is changing"
		change := ""
		if old, next := amount(d.OldAmount), amount(d.NewAmount); old != "" && next != "" {
			change = " from " + old + " to " + next
		}
		m.say("The price of your "+with("", product, " ")+"subscription is changing"+change+with(", starting ", day(d.EffectiveAt))+".",
			"Nothing else changes, and you don't need to do anything to keep your subscription.",
			"If you'd rather not continue, you can cancel before then.")
		m.act("Manage your subscription", billingURL)
	case models.NotificationAccessRenewalRequired:
		composeAccessRenewal(m, false, d, product, resubscribe, amount)
	case models.NotificationAccessRenewalReminder:
		composeAccessRenewal(m, true, d, product, resubscribe, amount)
	}
	if m.link == nil || m.link.URL != p.SupportURL {
		m.say(with("Questions? ", p.SupportURL))
	}
	m.data(f, amount, product, to)
	out := message.Message{
		To:       message.Recipient{UserID: f.CustomerID.String()},
		Category: Category(f.EventType), Title: m.title, Body: strings.Join(m.body, "\n\n"), Fields: m.fields, Link: m.link, Locale: resolveLocale(f.Locale, f.DefaultLocale),
	}
	if p.FromEmail != "" {
		out.From = &message.Address{Name: p.DisplayName, Email: p.FromEmail}
	}
	return out
}

func composeAccessRenewal(m *draft, reminder bool, d models.NotificationData, product, resubscribe string, amount func(*int64) string) {
	accessName := or(product, "membership")
	endsAt := day(d.EndedAt)
	interval := billingIntervalText(d.BillingIntervalMonths, d.BillingIntervalHours)
	intervalUnit := billingIntervalUnit(d.BillingIntervalMonths, d.BillingIntervalHours)
	if reminder {
		if endsAt != "" {
			m.title = "Final reminder: your " + accessName + " access ends on " + endsAt
			m.say("This is a final reminder that your " + accessName + " access ends on " + endsAt + ".")
		} else {
			m.title = "Final reminder: renew your " + accessName + " access"
			m.say("This is a final reminder that your " + accessName + " access requires renewal.")
		}
	} else {
		m.title = "Action required: renew your " + accessName + " access"
		if endsAt != "" {
			m.say("Your " + accessName + " access ends on " + endsAt + ".")
		} else {
			m.say("Your " + accessName + " access requires renewal.")
		}
	}
	if d.OldAmount != nil && d.Amount != nil && *d.OldAmount > *d.Amount && amount(d.Amount) != "" {
		per := with(" per ", intervalUnit)
		rate, regular := amount(d.Amount), amount(d.OldAmount)
		claimBy := endsAt
		earlierOfferDeadline := false
		if discountEndsAt := day(d.DiscountExpiresAt); discountEndsAt != "" && (d.EndedAt == nil || d.DiscountExpiresAt.Before(*d.EndedAt)) {
			claimBy = discountEndsAt
			earlierOfferDeadline = discountEndsAt != endsAt
		}
		atCheckout := " applies automatically at checkout" + with(" when you subscribe before ", claimBy) + "."
		rateLabel := "Your rate"
		switch cycles := d.DiscountDurationCycles; {
		case d.DiscountDuration == billing.DiscountDurationForever:
			m.say("Your grandfathered rate of " + rate + per + " (regularly " + regular + ")" + atCheckout)
		case d.DiscountDuration == billing.DiscountDurationRepeating && (cycles == nil || *cycles > 1):
			payments := "first payments"
			if cycles != nil {
				payments = fmt.Sprintf("first %d payments", *cycles)
			}
			rateLabel = "Your " + payments
			m.say("Your discounted rate of "+rate+per+" for your "+payments+atCheckout,
				"After them, the regular price of "+regular+per+" applies.")
		default:
			rateLabel = "Your first payment"
			m.say("Your discounted first payment of "+rate+atCheckout,
				"After it, the regular price of "+regular+per+" applies.")
		}
		m.field("product_name", "Plan", product)
		m.field("ends_at", "Access ends", endsAt)
		if earlierOfferDeadline {
			m.field("discount_expires_at", "Offer expires", claimBy)
		}
		m.field("amount", rateLabel, rate)
		m.field("old_amount", "Regular price", regular)
		m.field("billing_interval", "Billing interval", interval)
	} else {
		m.say("Subscribe" + with(" before ", endsAt) + " to keep uninterrupted access.")
		m.field("product_name", "Plan", product)
		m.field("ends_at", "Access ends", endsAt)
		m.field("amount", "Price", amount(d.Amount))
		m.field("billing_interval", "Billing interval", interval)
	}
	m.act("Renew membership", resubscribe)
}

func day(t *time.Time) string {
	if t == nil || t.IsZero() {
		return ""
	}
	return t.UTC().Format("January 2, 2006")
}

func count(n int64) string {
	if n <= 0 {
		return ""
	}
	return strconv.FormatInt(n, 10)
}

func quantity(n *int) string {
	if n == nil {
		return ""
	}
	return strconv.Itoa(*n)
}

func billingIntervalText(months, hours *int) string {
	if months != nil && *months > 0 {
		switch {
		case *months == 1:
			return "Monthly"
		case *months == 12:
			return "Yearly"
		case *months%12 == 0:
			return fmt.Sprintf("Every %d years", *months/12)
		default:
			return fmt.Sprintf("Every %d months", *months)
		}
	}
	if hours != nil && *hours > 0 {
		switch {
		case *hours == 24:
			return "Daily"
		case *hours == 7*24:
			return "Weekly"
		case *hours == 365*24:
			return "Yearly"
		case *hours%24 == 0:
			return fmt.Sprintf("Every %d days", *hours/24)
		default:
			return fmt.Sprintf("Every %d hours", *hours)
		}
	}
	return ""
}

func billingIntervalUnit(months, hours *int) string {
	if months != nil && *months > 0 {
		switch {
		case *months == 1:
			return "month"
		case *months == 12:
			return "year"
		case *months%12 == 0:
			return fmt.Sprintf("%d years", *months/12)
		default:
			return fmt.Sprintf("%d months", *months)
		}
	}
	if hours != nil && *hours > 0 {
		switch {
		case *hours == 24:
			return "day"
		case *hours == 7*24:
			return "week"
		case *hours == 365*24:
			return "year"
		case *hours%24 == 0:
			return fmt.Sprintf("%d days", *hours/24)
		case *hours == 1:
			return "hour"
		default:
			return fmt.Sprintf("%d hours", *hours)
		}
	}
	return ""
}
