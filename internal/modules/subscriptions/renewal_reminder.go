package subscriptions

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/catalog"
	"github.com/open-rails/openrails/internal/billingfact"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	catalogmod "github.com/open-rails/openrails/internal/modules/catalog"
	"github.com/open-rails/openrails/internal/shared/uuidutil"
)

const (
	// AnnualRenewalReminderNotice is the default advance notice window for
	// annual-or-longer subscriptions (California ARL / UK DMCC compliant).
	AnnualRenewalReminderNotice = 30 * 24 * time.Hour
	// UpcomingRenewalReminderNotice is the default advance notice window for
	// shorter-term subscriptions when a merchant enables upcoming renewal
	// reminders.
	UpcomingRenewalReminderNotice = 7 * 24 * time.Hour
	// MaxRenewalReminderLeadDays bounds configurable reminder lead times so
	// every emitted fact stays within the 90-day event log deduplication window.
	MaxRenewalReminderLeadDays = 60

	// RenewalReminderReasonAnnual marks a renewal reminder for an annual-or-longer
	// billing term (>= 12 calendar months or >= 365 days), enabled by default.
	RenewalReminderReasonAnnual = "annual"
	// RenewalReminderReasonUpcoming marks an opt-in renewal reminder for a
	// shorter billing term.
	RenewalReminderReasonUpcoming = "upcoming"

	annualIntervalMonths = 12
	annualIntervalHours  = 365 * 24
)

// RenewalReminderPolicy resolves a merchant's lead times for annual-or-longer
// subscriptions and shorter-term subscriptions from its messages document.
// Zero means that class of subscription emits no upcoming renewal reminder.
func RenewalReminderPolicy(settings billing.MessageSettings) (annualLead, generalLead time.Duration) {
	ev, hasEv := settings.Events[string(models.NotificationSubscriptionRenewalUpcoming)]
	if hasEv && ev.Enabled != nil && !*ev.Enabled {
		return 0, 0
	}
	annualLead = AnnualRenewalReminderNotice
	if hasEv && ev.LeadDays != nil && *ev.LeadDays > 0 {
		lead := time.Duration(*ev.LeadDays) * 24 * time.Hour
		annualLead = lead
		if ev.Enabled != nil && *ev.Enabled {
			generalLead = lead
		}
		return annualLead, generalLead
	}
	if hasEv && ev.Enabled != nil && *ev.Enabled {
		generalLead = UpcomingRenewalReminderNotice
	}
	return annualLead, generalLead
}

// IsAnnualRenewalCadence reports whether a subscription's recurring cadence is
// annual or longer (>= 12 calendar months or >= 365 days). When neither cadence
// field is set (for example an imported provider subscription without explicit
// cadence), it falls back to the observed current period length.
func IsAnnualRenewalCadence(months, hours *int, periodStart, periodEnd *time.Time) bool {
	if months != nil && *months > 0 {
		return *months >= annualIntervalMonths
	}
	if hours != nil && *hours > 0 {
		return *hours >= annualIntervalHours
	}
	if periodStart != nil && periodEnd != nil && !periodStart.IsZero() && !periodEnd.IsZero() {
		return periodEnd.Sub(*periodStart) >= time.Duration(annualIntervalHours)*time.Hour
	}
	return false
}

// RenewalReminderNoticeID is the deterministic notification event ID for one
// subscription's upcoming renewal reminder of periodEndsAt, so retries and
// repeated passes never emit duplicate reminders for the same period.
func RenewalReminderNoticeID(subID uuid.UUID, periodEndsAt time.Time) uuid.UUID {
	at := periodEndsAt.UTC()
	return uuidutil.DerivedV7(at, subID, string(models.NotificationSubscriptionRenewalUpcoming)+":"+at.Format(time.RFC3339Nano))
}

// RemindUpcomingRenewal records a subscription_renewal_upcoming fact for an
// active, verified, renewing subscription inside its applicable reminder
// window, idempotently per (subscription_id, current_period_ends_at).
func (s *SubscriptionLifecycleService) RemindUpcomingRenewal(ctx context.Context, d *db.DB, id uuid.UUID, now time.Time, annualLead, generalLead time.Duration) (*models.NotificationEvent, error) {
	if annualLead <= 0 && generalLead <= 0 {
		return nil, nil
	}
	sub, err := NewSubscriptionRepo(d).GetByID(ctx, id)
	if err != nil {
		return nil, fmt.Errorf("remind upcoming renewal on %s: %w", id, err)
	}
	if sub.Status != models.StatusActive || (sub.CollectionPolicy != models.CollectionPolicyEngine && sub.ProviderReadAt == nil) || sub.CancelAtPeriodEnd || sub.CurrentPeriodEndsAt == nil {
		return nil, nil
	}
	renewal := sub.CurrentPeriodEndsAt.UTC()
	if !renewal.After(now) {
		return nil, nil
	}
	noticeID := RenewalReminderNoticeID(sub.ID, renewal)
	exists, err := d.Gen(ctx).NotificationFactExists(ctx, gen.NotificationFactExistsParams{
		MerchantID: sub.MerchantID,
		ID:         billingfact.EventID(noticeID),
	})
	if err != nil || exists {
		return nil, err
	}

	preview, err := upcomingRenewalSummary(ctx, d, sub, renewal)
	if err != nil {
		return nil, fmt.Errorf("remind upcoming renewal terms on %s: %w", id, err)
	}

	isAnnual := IsAnnualRenewalCadence(preview.months, preview.hours, sub.CurrentPeriodStartsAt, sub.CurrentPeriodEndsAt)
	lead, reason := generalLead, RenewalReminderReasonUpcoming
	if isAnnual {
		lead, reason = annualLead, RenewalReminderReasonAnnual
	}
	if lead <= 0 || renewal.After(now.Add(lead)) {
		return nil, nil
	}
	if sub.CurrentPeriodStartsAt != nil && !sub.CurrentPeriodStartsAt.Before(renewal.Add(-lead)) {
		return nil, nil
	}

	data := models.NotificationData{
		SubscriptionID:        billing.SubscriptionID(sub.ID),
		ProductID:             billing.ProductID(preview.productID),
		ProductName:           preview.productName,
		Currency:              catalog.Currency(preview.currency),
		Amount:                preview.amount,
		PeriodEndsAt:          &renewal,
		BillingIntervalMonths: preview.months,
		BillingIntervalHours:  preview.hours,
		Quantity:              preview.quantity,
		Reason:                reason,
		Rail:                  billing.Rail(sub.Rail),
		RailSubscriptionID:    sub.RailSubscriptionID,
	}
	n := &models.NotificationEvent{
		ID:         noticeID,
		MerchantID: sub.MerchantID,
		CustomerID: sub.CustomerID,
		EventType:  models.NotificationSubscriptionRenewalUpcoming,
		Data:       data,
		CreatedAt:  now,
	}
	if err := CreateNotificationIfAbsent(ctx, d, n); err != nil {
		return nil, fmt.Errorf("queue upcoming renewal reminder for %s: %w", sub.ID, err)
	}
	return n, nil
}

type renewalSummary struct {
	productID   uuid.UUID
	productName string
	currency    string
	amount      *int64
	months      *int
	hours       *int
	quantity    *int
}

func upcomingRenewalSummary(ctx context.Context, d *db.DB, sub *models.Subscription, renewal time.Time) (renewalSummary, error) {
	out := renewalSummary{
		productID: sub.ProductID,
		quantity:  CloneQuantity(sub.Quantity),
	}
	if sub.Product != nil {
		out.productName = productLabel(sub.Product)
	}

	price := sub.Price
	if sub.Pending != nil && sub.Pending.IsDue(renewal) {
		p, err := catalogmod.NewPriceService(d).GetByID(ctx, sub.Pending.PriceID)
		if err != nil {
			return out, err
		}
		price = p
		out.productID = p.ProductID
		if sub.Pending.Quantity != nil {
			out.quantity = CloneQuantity(sub.Pending.Quantity)
		}
		prod, err := catalogmod.NewProductService(d).GetByID(ctx, p.ProductID)
		if err != nil {
			return out, err
		}
		out.productName = productLabel(prod)
	}

	if price != nil {
		out.currency = price.Currency
		out.months = cloneIntPtr(price.BillingIntervalMonths)
		out.hours = cloneIntPtr(price.RecurringCycleHours())
		total, err := Seats(price.Amount, SeatCount(out.quantity))
		if err != nil {
			return out, err
		}
		addOnTotal, err := upcomingAddOnTotal(ctx, d, sub, renewal, price.Currency)
		if err != nil {
			return out, err
		}
		total += addOnTotal
		out.amount = &total
		return out, nil
	}

	if sub.ProviderTerms != nil {
		out.currency = sub.ProviderTerms.Currency
		if sub.ProviderTerms.Amount > 0 {
			amt := sub.ProviderTerms.Amount
			out.amount = &amt
		}
		if sub.ProviderTerms.Months > 0 {
			m := sub.ProviderTerms.Months
			out.months = &m
		} else if sub.ProviderTerms.Hours > 0 {
			h := sub.ProviderTerms.Hours
			out.hours = &h
		}
	}
	return out, nil
}

func upcomingAddOnTotal(ctx context.Context, d *db.DB, sub *models.Subscription, renewal time.Time, currencyCode string) (int64, error) {
	items, err := d.Gen(ctx).ListLiveSubscriptionItems(ctx, gen.ListLiveSubscriptionItemsParams{
		MerchantID:     sub.MerchantID,
		SubscriptionID: sub.ID,
	})
	if err != nil || len(items) <= 1 {
		return 0, err
	}
	priceSvc := catalogmod.NewPriceService(d)
	var sum int64
	for _, item := range items {
		if item.IsPrimary {
			continue
		}
		if item.PendingRemove && (item.PendingEffectiveAt == nil || !item.PendingEffectiveAt.After(renewal)) {
			continue
		}
		priceID := item.PriceID
		qty := models.DerefIntPtr(item.Quantity)
		if item.PendingEffectiveAt != nil && !item.PendingEffectiveAt.After(renewal) {
			if item.PendingPriceID != nil {
				priceID = item.PendingPriceID
			}
			if item.PendingQuantity != nil {
				qty = models.DerefIntPtr(item.PendingQuantity)
			}
		}
		if priceID == nil || *priceID == uuid.Nil {
			continue
		}
		p, err := priceSvc.GetByID(ctx, *priceID)
		if err != nil {
			return 0, err
		}
		if p.Currency != currencyCode {
			continue
		}
		amt, err := Seats(p.Amount, SeatCount(qty))
		if err != nil {
			return 0, err
		}
		sum += amt
	}
	return sum, nil
}

func productLabel(p *models.Product) string {
	if p == nil {
		return ""
	}
	if name := strings.TrimSpace(p.DisplayName); name != "" {
		return name
	}
	return p.Key
}

func cloneIntPtr(v *int) *int {
	if v == nil {
		return nil
	}
	cp := *v
	return &cp
}
