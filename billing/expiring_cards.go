package billing

import (
	"time"

	"github.com/open-rails/openrails/catalog"
)

// ExpiringCardWindow classifies when a subscription's saved card expires
// relative to the current UTC month.
type ExpiringCardWindow string

const (
	// ExpiringCardWindowExpired is a card whose expiration month has already passed.
	ExpiringCardWindowExpired ExpiringCardWindow = "expired"
	// ExpiringCardWindowThisMonth is a card that expires at the end of the current UTC month.
	ExpiringCardWindowThisMonth ExpiringCardWindow = "this_month"
	// ExpiringCardWindowNext60Days is a card expiring after this month within 60 days.
	ExpiringCardWindowNext60Days ExpiringCardWindow = "next_60_days"
)

// ExpiringCardFilter narrows the expiring-cards list to one expiry group.
type ExpiringCardFilter string

const (
	// ExpiringCardFilterExpired keeps cards already expired.
	ExpiringCardFilterExpired ExpiringCardFilter = "expired"
	// ExpiringCardFilterThisMonth keeps cards expiring at the end of the current month.
	ExpiringCardFilterThisMonth ExpiringCardFilter = "this_month"
	// ExpiringCardFilterNext60Days keeps cards expiring after this month within 60 days.
	ExpiringCardFilterNext60Days ExpiringCardFilter = "next_60_days"
	// ExpiringCardFilterExpiringSoon keeps cards not yet expired that expire within 60 days.
	ExpiringCardFilterExpiringSoon ExpiringCardFilter = "expiring_soon"
)

// ExpiringCardListParams pages active and past_due subscriptions whose card is
// already expired or expiring within 60 days.
type ExpiringCardListParams struct {
	PageRequest
	Window ExpiringCardFilter `form:"window"`
}

// ExpiringCardsSummary summarizes all live subscriptions whose card is already
// expired or expiring within 60 days.
type ExpiringCardsSummary struct {
	// Expired is subscriptions whose card has already expired.
	Expired DunningBucket `json:"expired"`
	// ThisMonth is subscriptions whose card expires at the end of this month.
	ThisMonth DunningBucket `json:"this_month"`
	// Next60Days is subscriptions whose card expires after this month within 60 days.
	Next60Days DunningBucket `json:"next_60_days"`
	// ExpiringSoon is ThisMonth + Next60Days.
	ExpiringSoon DunningBucket `json:"expiring_soon"`
	// Total is Expired + ExpiringSoon (total MRR at risk).
	Total DunningBucket `json:"total"`
	// PastDue is the subset of Total whose subscription is already past_due
	// (and thus already counted in Dunning and Overview past-due risk).
	PastDue DunningBucket `json:"past_due"`
}

// ExpiringCardsResponse is one cursor page of expiring or expired card
// subscriptions alongside merchant-wide summary totals.
type ExpiringCardsResponse struct {
	Data       []ExpiringCard       `json:"data"`
	HasMore    bool                 `json:"has_more"`
	NextCursor *string              `json:"next_cursor"`
	Summary    ExpiringCardsSummary `json:"summary"`
}

// ExpiringCard is one active or past_due subscription whose card is already
// expired or expiring within 60 days.
type ExpiringCard struct {
	SubscriptionID  SubscriptionID     `json:"subscription_id"`
	CustomerID      CustomerID         `json:"customer_id"`
	CustomerContact *CustomerContact   `json:"customer_contact"`
	Status          SubscriptionStatus `json:"status"`
	ProductID       ProductID          `json:"product_id"`
	ProductName     string             `json:"product_name"`
	// MonthlyAmount is the subscription's normalized monthly recurring amount
	// in Currency; null when neither provider terms nor price state one.
	MonthlyAmount *catalog.Decimal   `json:"monthly_amount"`
	Currency      *catalog.Currency  `json:"currency"`
	Card          CardDetails        `json:"card"`
	Window        ExpiringCardWindow `json:"window"`
	NextBillingAt *time.Time         `json:"next_billing_at"`
}
