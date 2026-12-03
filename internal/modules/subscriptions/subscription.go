package subscriptions

import (
	"context"
	"errors"
	"net/http"
	"time"

	"github.com/google/uuid"
	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/modules/catalog"
	"github.com/open-rails/openrails/internal/pagination"
	"github.com/open-rails/openrails/internal/shared/apperr"
)

type GetSubscriptionsFilters struct {
	CustomerID     billing.CustomerID
	Status         string
	PriceID        billing.PriceID
	Rail           string
	CreatedAfter   *time.Time
	CreatedBefore  *time.Time
	CanceledAfter  *time.Time
	CanceledBefore *time.Time
	ExpiresBefore  *time.Time
	// ScheduledChangeBefore keeps the subscriptions whose MRR is scheduled to
	// change by then.
	ScheduledChangeBefore *time.Time
	// AtRisk keeps the subscriptions whose MRR is at risk; RiskReason, when
	// set, those at risk for it.
	AtRisk     bool
	RiskReason billing.MRRRiskReason
	// Dunning keeps the subscriptions past_due or awaiting_method.
	Dunning bool
	// State keeps the subscriptions in that state as of the read.
	State     billing.SubscriptionState
	ProductID billing.ProductID
	// StartedAfter and StartedBefore bound a recorded start.
	StartedAfter, StartedBefore *time.Time
	// Sort is the list's order; empty is created_at.
	Sort billing.SubscriptionSort
	// IDs, when not nil, reads those subscriptions instead, in one page.
	IDs []uuid.UUID
}

const (
	RailCCBill = "ccbill"
	RailStripe = "stripe"

	// Uppercase is the canonical internal form and what the DB CHECK accepts.
	// Lowercase belongs only on a rail wire.
	CurrencyUSD = "USD"
	CurrencyEUR = "EUR"

	WebhookSourceCCBill = "ccbill_webhook"
	WebhookSourceNMI    = "nmi_webhook"
	WebhookSourceSystem = "system"

	EventReasonSubscriptionExpired        = "subscription_expired"
	EventReasonSubscriptionDeletedWebhook = "subscription_deleted_via_webhook"
	EventReasonPaymentDeclined            = "payment_declined"

	StatusMessagePending = "pending"
)

func (r *SubscriptionRepo) filters(ctx context.Context, f GetSubscriptionsFilters) (SubscriptionFilters, error) {
	var priceID uuid.UUID
	if !f.PriceID.IsZero() {
		price, err := catalog.NewPriceService(r.db).GetByPublicID(ctx, f.PriceID)
		if err != nil {
			return SubscriptionFilters{}, err
		}
		priceID = price.ID
	}
	var customer string
	if !f.CustomerID.IsZero() {
		customer = f.CustomerID.String()
	}
	now := r.now()
	out := SubscriptionFilters{
		UserID: customer, Status: f.Status, PriceID: priceID, Rail: f.Rail,
		CreatedAfter: f.CreatedAfter, CreatedBefore: f.CreatedBefore,
		CanceledAfter: f.CanceledAfter, CanceledBefore: f.CanceledBefore, ExpiresBefore: f.ExpiresBefore,
		ScheduledChangeBefore: f.ScheduledChangeBefore, AtRisk: f.AtRisk || f.RiskReason != "", RiskReason: string(f.RiskReason),
		Dunning: f.Dunning, Sort: f.Sort, At: now, StartedAfter: f.StartedAfter, StartedBefore: f.StartedBefore,
	}
	if !f.ProductID.IsZero() {
		id := f.ProductID.UUID()
		out.ProductID = &id
	}
	if f.State != "" {
		status, ok := stateStatus[f.State]
		if !ok {
			return SubscriptionFilters{}, ErrInvalidSubscriptionState
		}
		if out.Status != "" && out.Status != string(status) {
			return SubscriptionFilters{}, errKeepsNothing
		}
		out.Status = string(status)
		switch f.State {
		case billing.SubscriptionStateEnding:
			out.EndsAfter = &now
		case billing.SubscriptionStateEnded:
			out.EndedBy = &now
		}
	}
	return out, nil
}

// stateStatus is the stored status each state reads; ending and ended split
// canceled by whether its period runs (CancelScheduled).
var stateStatus = map[billing.SubscriptionState]models.SubscriptionStatus{
	billing.SubscriptionStateActive:             models.StatusActive,
	billing.SubscriptionStateOverdue:            models.StatusPastDue,
	billing.SubscriptionStateNeedsPaymentMethod: models.StatusAwaitingMethod,
	billing.SubscriptionStateEnding:             models.StatusCanceled,
	billing.SubscriptionStateEnded:              models.StatusCanceled,
	billing.SubscriptionStateUnconfirmed:        models.StatusUnverified,
	billing.SubscriptionStatePending:            models.StatusPending,
}

// StateOf is sub's state at now, as stateStatus reads it.
func StateOf(sub *models.Subscription, now time.Time) billing.SubscriptionState {
	if sub.Status == models.StatusCanceled {
		if CancelScheduled(sub, now) {
			return billing.SubscriptionStateEnding
		}
		return billing.SubscriptionStateEnded
	}
	for state, status := range stateStatus {
		if status == sub.Status {
			return state
		}
	}
	return billing.SubscriptionState(sub.Status)
}

// errKeepsNothing is filters no subscription can match: a status and a state
// that disagree.
var errKeepsNothing = errors.New("subscriptions: the filters keep nothing")

// ErrInvalidSubscriptionState is a state the subscription list does not know.
var ErrInvalidSubscriptionState = apperr.New(http.StatusBadRequest, billing.CodeInvalidQuery, "state is invalid").WithParam("state")

// ListSubscribers is one page of the merchant's subscriptions matching f, in
// f.Sort's order. A cursor of another invoice is refused.
func (r *SubscriptionRepo) ListSubscribers(ctx context.Context, f GetSubscriptionsFilters, page billing.PageRequest) (billing.ListPage[*models.Subscription], error) {
	sortKey := subscriptionSortKey(f.Sort)
	if sortKey == nil && f.Sort != "" && f.Sort != billing.SubscriptionSortCreatedAt {
		return billing.ListPage[*models.Subscription]{}, ErrInvalidSubscriptionSort
	}
	if f.IDs != nil {
		rows, err := r.ListByIDs(ctx, f.IDs)
		return billing.ListPage[*models.Subscription]{Items: rows}, err
	}
	limit, err := pagination.Limit(page)
	if err != nil {
		return billing.ListPage[*models.Subscription]{}, err
	}
	position := func(sub *models.Subscription) any { return pagination.TimeID{At: sub.CreatedAt, ID: sub.ID} }
	var afterAt *time.Time
	var afterID *uuid.UUID
	switch f.Sort {
	case "", billing.SubscriptionSortCreatedAt:
		afterAt, afterID, err = pagination.After(page.Cursor)
	default:
		afterAt, afterID, err = pagination.AfterSorted(page.Cursor, string(f.Sort))
		position = func(sub *models.Subscription) any {
			return pagination.SortedTimeID{Sort: string(f.Sort), At: *sortKey(sub), ID: sub.ID}
		}
	}
	if err != nil {
		return billing.ListPage[*models.Subscription]{}, err
	}
	filter, err := r.filters(ctx, f)
	if db.IsNotFound(err) || errors.Is(err, errKeepsNothing) {
		return billing.ListPage[*models.Subscription]{Items: []*models.Subscription{}}, nil
	}
	if err != nil {
		return billing.ListPage[*models.Subscription]{}, err
	}
	rows, err := r.ListPage(ctx, filter, pagination.Fetch(limit), afterAt, afterID)
	if err != nil {
		return billing.ListPage[*models.Subscription]{}, err
	}
	return pagination.Cut(rows, limit, position), nil
}

// ErrInvalidSubscriptionSort is a sort the subscription list does not offer.
var ErrInvalidSubscriptionSort = apperr.New(http.StatusBadRequest, billing.CodeInvalidQuery, "sort is invalid").WithParam("sort")

// subscriptionSortKey is the time a non-default order sorts by; nil for
// created_at or an unknown order. Its rows always carry it.
func subscriptionSortKey(sort billing.SubscriptionSort) func(*models.Subscription) *time.Time {
	switch sort {
	case billing.SubscriptionSortCurrentPeriodEndsAt:
		return func(sub *models.Subscription) *time.Time { return sub.CurrentPeriodEndsAt }
	case billing.SubscriptionSortCanceledAt:
		return func(sub *models.Subscription) *time.Time { return sub.CanceledAt }
	case billing.SubscriptionSortStartedAt:
		return startedKey
	}
	return nil
}

// startedKey is the time the started_at order sorts by: the start, else (no
// read has dated it) when OpenRails recorded it.
func startedKey(sub *models.Subscription) *time.Time {
	if sub.StartedAt != nil {
		return sub.StartedAt
	}
	at := sub.CreatedAt
	return &at
}
