package stripe

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	"github.com/open-rails/openrails/internal/rails"
)

// StripeTierChangeKeyMetadata stamps the tier-change operation id on the
// Stripe objects it mutates, so a read-back is attributable to exactly one
// operation.
const StripeTierChangeKeyMetadata = "openrails_tier_change"

// StripePriceMigrationKeyMetadata stamps the price-migration move key
// (<migration_id>:<subscription_id>) on the Stripe schedule it plants, so a
// cancel's release targets only the schedule that migration created.
const StripePriceMigrationKeyMetadata = "openrails_price_migration"

type (
	StripeSubscriptionState    = rails.StripeSubscriptionState
	StripePriceChangeParams    = rails.StripePriceChangeParams
	StripeSchedulePhase        = rails.StripeSchedulePhase
	StripeScheduleState        = rails.StripeScheduleState
	StripeSchedulePhasesParams = rails.StripeSchedulePhasesParams
)

func priceChangeValues(p StripePriceChangeParams) url.Values {
	values := url.Values{}
	values.Set("items[0][id]", p.ItemID)
	values.Set("items[0][price]", p.StripePriceID)
	values.Set("metadata[internal_price_id]", p.InternalPriceID)
	values.Set("metadata["+StripeTierChangeKeyMetadata+"]", p.Key)
	if p.ProrationBehavior != "" {
		values.Set("proration_behavior", p.ProrationBehavior)
	}
	if p.BillingCycleAnchor != "" {
		values.Set("billing_cycle_anchor", p.BillingCycleAnchor)
	}
	if p.PaymentBehavior != "" {
		values.Set("payment_behavior", p.PaymentBehavior)
	}
	return values
}

// ChangeSubscriptionPrice swaps the subscription's line item to the frozen
// price under the operation's idempotency key and returns the object Stripe
// answered with. The caller matches it against the frozen facts.
func (s *StripeService) ChangeSubscriptionPrice(ctx context.Context, p StripePriceChangeParams) (StripeSubscriptionState, error) {
	if strings.TrimSpace(p.SubscriptionID) == "" || strings.TrimSpace(p.ItemID) == "" || strings.TrimSpace(p.StripePriceID) == "" || strings.TrimSpace(p.InternalPriceID) == "" || strings.TrimSpace(p.Key) == "" {
		return StripeSubscriptionState{}, errors.New("subscription, item, price, local price and operation key are required")
	}
	body, err := s.stripePostForm(ctx, "/v1/subscriptions/"+url.PathEscape(p.SubscriptionID), priceChangeValues(p), p.Key+":update")
	if err != nil {
		return StripeSubscriptionState{}, err
	}
	return parseStripeSubscriptionState(body)
}

// GetSubscriptionState reads one Stripe subscription by its exact id.
// found=false on 404.
func (s *StripeService) GetSubscriptionState(ctx context.Context, subscriptionID string) (StripeSubscriptionState, bool, error) {
	subscriptionID = strings.TrimSpace(subscriptionID)
	if subscriptionID == "" {
		return StripeSubscriptionState{}, false, errors.New("stripe subscription id is required")
	}
	body, status, err := s.stripeGet(ctx, "/v1/subscriptions/"+url.PathEscape(subscriptionID), nil)
	if err != nil {
		return StripeSubscriptionState{}, false, err
	}
	if status == http.StatusNotFound {
		return StripeSubscriptionState{}, false, nil
	}
	if status >= 400 {
		return StripeSubscriptionState{}, false, parseStripeAPIError(status, body)
	}
	state, hasMore, err := parseStripeSubscriptionStateWithMore(body)
	if err != nil {
		return StripeSubscriptionState{}, false, err
	}
	if hasMore {
		allItems, err := s.listSubscriptionStateItems(ctx, state.ID, state.Items)
		if err != nil {
			return StripeSubscriptionState{}, false, err
		}
		state.Items = allItems
		if state.ItemID == "" && len(state.Items) > 0 {
			state.ItemID, state.PriceID = state.Items[0].ID, state.Items[0].PriceID
		}
	}
	return state, true, nil
}

func (s *StripeService) listSubscriptionStateItems(ctx context.Context, subscriptionID string, initial []rails.StripeSubscriptionItemState) ([]rails.StripeSubscriptionItemState, error) {
	items := make([]rails.StripeSubscriptionItemState, 0, len(initial)+10)
	seen := make(map[string]struct{}, len(initial)+10)
	var cursor string
	for _, it := range initial {
		if it.ID != "" {
			seen[it.ID] = struct{}{}
			cursor = it.ID
		}
		items = append(items, it)
	}
	for {
		params := url.Values{
			"subscription": {subscriptionID},
			"limit":        {"100"},
		}
		if cursor != "" {
			params.Set("starting_after", cursor)
		}
		body, status, err := s.stripeGet(ctx, "/v1/subscription_items", params)
		if err != nil {
			return nil, fmt.Errorf("stripe list subscription items %s: %w", subscriptionID, err)
		}
		if status >= 400 {
			return nil, parseStripeAPIError(status, body)
		}
		var page struct {
			HasMore bool `json:"has_more"`
			Data    []struct {
				ID       string `json:"id"`
				Quantity *int   `json:"quantity"`
				Price    struct {
					ID string `json:"id"`
				} `json:"price"`
			} `json:"data"`
		}
		if err := json.Unmarshal(body, &page); err != nil {
			return nil, fmt.Errorf("parse stripe subscription items page for %s: %w", subscriptionID, err)
		}
		if len(page.Data) == 0 {
			break
		}
		lastID := ""
		for _, item := range page.Data {
			id := strings.TrimSpace(item.ID)
			if id != "" {
				lastID = id
				if _, dup := seen[id]; dup {
					continue
				}
				seen[id] = struct{}{}
			}
			st := rails.StripeSubscriptionItemState{
				ID:             id,
				SubscriptionID: subscriptionID,
				PriceID:        strings.TrimSpace(item.Price.ID),
			}
			if item.Quantity != nil && *item.Quantity > 0 {
				q := *item.Quantity
				st.Quantity = &q
			}
			items = append(items, st)
		}
		if !page.HasMore {
			break
		}
		if lastID == "" || lastID == cursor {
			return nil, fmt.Errorf("stripe subscription items pagination did not advance for %s", subscriptionID)
		}
		cursor = lastID
	}
	return items, nil
}

func parseStripeSubscriptionState(body []byte) (StripeSubscriptionState, error) {
	state, _, err := parseStripeSubscriptionStateWithMore(body)
	return state, err
}

func parseStripeSubscriptionStateWithMore(body []byte) (StripeSubscriptionState, bool, error) {
	var raw struct {
		ID          string            `json:"id"`
		Status      string            `json:"status"`
		Metadata    map[string]string `json:"metadata"`
		PeriodStart int64             `json:"current_period_start"`
		PeriodEnd   int64             `json:"current_period_end"`
		Schedule    json.RawMessage   `json:"schedule"`
		Invoice     json.RawMessage   `json:"latest_invoice"`
		Items       struct {
			HasMore bool `json:"has_more"`
			Data    []struct {
				ID       string `json:"id"`
				Quantity *int   `json:"quantity"`
				Price    struct {
					ID string `json:"id"`
				} `json:"price"`
				PeriodStart int64 `json:"current_period_start"`
				PeriodEnd   int64 `json:"current_period_end"`
			} `json:"data"`
		} `json:"items"`
	}
	if err := json.Unmarshal(body, &raw); err != nil {
		return StripeSubscriptionState{}, false, fmt.Errorf("parse stripe subscription: %w", err)
	}
	if strings.TrimSpace(raw.ID) == "" {
		return StripeSubscriptionState{}, false, errors.New("stripe subscription response has no id")
	}
	out := StripeSubscriptionState{ID: raw.ID, Status: raw.Status,
		InternalPriceID: strings.TrimSpace(raw.Metadata["internal_price_id"]),
		TierChangeKey:   strings.TrimSpace(raw.Metadata[StripeTierChangeKeyMetadata]),
		ScheduleID:      stripeObjectID(raw.Schedule), LatestInvoiceID: stripeObjectID(raw.Invoice)}
	// Current API versions report the period on the item; older ones on the
	// subscription itself.
	out.PeriodStart, out.PeriodEnd = raw.PeriodStart, raw.PeriodEnd
	if len(raw.Items.Data) > 0 {
		out.Items = make([]rails.StripeSubscriptionItemState, 0, len(raw.Items.Data))
		for _, item := range raw.Items.Data {
			st := rails.StripeSubscriptionItemState{
				ID:             strings.TrimSpace(item.ID),
				SubscriptionID: raw.ID,
				PriceID:        strings.TrimSpace(item.Price.ID),
			}
			if item.Quantity != nil && *item.Quantity > 0 {
				q := *item.Quantity
				st.Quantity = &q
			}
			out.Items = append(out.Items, st)
		}
		item := raw.Items.Data[0]
		out.ItemID, out.PriceID = strings.TrimSpace(item.ID), strings.TrimSpace(item.Price.ID)
		if item.PeriodEnd > 0 {
			out.PeriodStart, out.PeriodEnd = item.PeriodStart, item.PeriodEnd
		}
	}
	return out, raw.Items.HasMore, nil
}

// stripeObjectID reads an expandable reference: a bare id string or an
// expanded object with an id.
func stripeObjectID(raw json.RawMessage) string {
	if len(raw) == 0 {
		return ""
	}
	var id string
	if json.Unmarshal(raw, &id) == nil {
		return strings.TrimSpace(id)
	}
	var obj struct {
		ID string `json:"id"`
	}
	_ = json.Unmarshal(raw, &obj)
	return strings.TrimSpace(obj.ID)
}

// CreateScheduleFromSubscription attaches a schedule to the subscription
// under the operation's idempotency key. Stripe copies the current phase
// from the subscription; other parameters cannot be combined with
// from_subscription.
func (s *StripeService) CreateScheduleFromSubscription(ctx context.Context, subscriptionID, key string) (StripeScheduleState, error) {
	if strings.TrimSpace(subscriptionID) == "" || strings.TrimSpace(key) == "" {
		return StripeScheduleState{}, errors.New("subscription and operation key are required")
	}
	body, err := s.stripePostForm(ctx, "/v1/subscription_schedules", url.Values{"from_subscription": {subscriptionID}}, key+":schedule")
	if err != nil {
		return StripeScheduleState{}, err
	}
	return parseStripeScheduleState(body)
}

func schedulePhasesValues(p StripeSchedulePhasesParams) url.Values {
	values := schedulePhasesForm(p.Current, p.NewPriceID, p.BillingCycleDays, p.BillingIntervalMonths)
	values.Set("metadata["+StripeTierChangeKeyMetadata+"]", p.Key)
	return values
}

// schedulePhasesForm is the two-phase schedule every price change at period
// end writes: the current phase as Stripe copied it from the subscription,
// then the new price for the same seats, released when it ends.
func schedulePhasesForm(current StripeSchedulePhase, newPriceID string, billingCycleDays, billingIntervalMonths *int) url.Values {
	interval, intervalCount := "month", 1
	switch {
	case billingIntervalMonths != nil && *billingIntervalMonths > 0:
		if *billingIntervalMonths%12 == 0 {
			interval, intervalCount = "year", *billingIntervalMonths/12
		} else {
			interval, intervalCount = "month", *billingIntervalMonths
		}
	case billingCycleDays != nil && *billingCycleDays > 0:
		interval, intervalCount = billingCycleDaysToStripeRecurring(*billingCycleDays)
	}
	seats := strconv.FormatInt(max(current.Quantity, 1), 10)
	values := url.Values{}
	values.Set("end_behavior", "release")
	values.Set("proration_behavior", "none")
	values.Set("phases[0][items][0][price]", current.PriceID)
	values.Set("phases[0][items][0][quantity]", seats)
	values.Set("phases[0][start_date]", strconv.FormatInt(current.StartDate, 10))
	values.Set("phases[0][end_date]", strconv.FormatInt(current.EndDate, 10))
	values.Set("phases[1][items][0][price]", newPriceID)
	values.Set("phases[1][items][0][quantity]", seats)
	values.Set("phases[1][duration][interval]", interval)
	values.Set("phases[1][duration][interval_count]", strconv.Itoa(intervalCount))
	return values
}

func billingCycleDaysToStripeRecurring(days int) (string, int) {
	switch {
	case days == 1:
		return "day", 1
	case days == 7:
		return "week", 1
	case days >= 28 && days <= 31:
		return "month", 1
	case days >= 365 && days <= 366:
		return "year", 1
	case days%365 == 0:
		return "year", days / 365
	case days%30 == 0:
		return "month", days / 30
	case days%7 == 0:
		return "week", days / 7
	default:
		return "day", days
	}
}

// SetSchedulePhases writes the frozen phases under the operation's
// idempotency key and returns the schedule Stripe answered with.
func (s *StripeService) SetSchedulePhases(ctx context.Context, p StripeSchedulePhasesParams) (StripeScheduleState, error) {
	if strings.TrimSpace(p.ScheduleID) == "" || strings.TrimSpace(p.Key) == "" || strings.TrimSpace(p.Current.PriceID) == "" || strings.TrimSpace(p.NewPriceID) == "" || p.Current.StartDate <= 0 || p.Current.EndDate <= p.Current.StartDate {
		return StripeScheduleState{}, errors.New("schedule, operation key, current phase and new price are required")
	}
	body, err := s.stripePostForm(ctx, "/v1/subscription_schedules/"+url.PathEscape(p.ScheduleID), schedulePhasesValues(p), p.Key+":phases")
	if err != nil {
		return StripeScheduleState{}, err
	}
	return parseStripeScheduleState(body)
}

// GetScheduleState reads one Stripe subscription schedule by its exact id.
// found=false on 404.
func (s *StripeService) GetScheduleState(ctx context.Context, scheduleID string) (StripeScheduleState, bool, error) {
	scheduleID = strings.TrimSpace(scheduleID)
	if scheduleID == "" {
		return StripeScheduleState{}, false, errors.New("stripe schedule id is required")
	}
	body, status, err := s.stripeGet(ctx, "/v1/subscription_schedules/"+url.PathEscape(scheduleID), nil)
	if err != nil {
		return StripeScheduleState{}, false, err
	}
	if status == http.StatusNotFound {
		return StripeScheduleState{}, false, nil
	}
	if status >= 400 {
		return StripeScheduleState{}, false, parseStripeAPIError(status, body)
	}
	state, err := parseStripeScheduleState(body)
	if err != nil {
		return StripeScheduleState{}, false, err
	}
	return state, true, nil
}

// ReleaseSubscriptionSchedule releases an active or not-yet-started Stripe
// subscription schedule (POST /v1/subscription_schedules/{id}/release) so the
// subscription continues billing its current price without the scheduled
// phase change. Retrying on an already-released, canceled, or completed
// schedule reads back the schedule state and returns it cleanly.
func (s *StripeService) ReleaseSubscriptionSchedule(ctx context.Context, scheduleID, idempotencyKey string) (StripeScheduleState, error) {
	scheduleID = strings.TrimSpace(scheduleID)
	if scheduleID == "" {
		return StripeScheduleState{}, errors.New("stripe schedule id is required")
	}
	body, err := s.stripePostForm(ctx, "/v1/subscription_schedules/"+url.PathEscape(scheduleID)+"/release", nil, idempotencyKey)
	if err == nil {
		return parseStripeScheduleState(body)
	}
	var apiErr *StripeAPIError
	if errors.As(err, &apiErr) {
		if apiErr.StatusCode == http.StatusNotFound && apiErr.Code == "resource_missing" {
			return StripeScheduleState{}, rails.ErrNotFound
		}
		if apiErr.StatusCode == http.StatusBadRequest {
			if state, found, getErr := s.GetScheduleState(ctx, scheduleID); getErr == nil && found &&
				(state.Status == "released" || state.Status == "canceled" || state.Status == "completed" || state.SubscriptionID == "") {
				return state, nil
			}
		}
	}
	return StripeScheduleState{}, err
}

func parseStripeScheduleState(body []byte) (StripeScheduleState, error) {
	var raw struct {
		ID           string            `json:"id"`
		Status       string            `json:"status"`
		EndBehavior  string            `json:"end_behavior"`
		Metadata     map[string]string `json:"metadata"`
		Subscription json.RawMessage   `json:"subscription"`
		Phases       []struct {
			StartDate int64 `json:"start_date"`
			EndDate   int64 `json:"end_date"`
			Items     []struct {
				Price    json.RawMessage `json:"price"`
				Quantity int64           `json:"quantity"`
			} `json:"items"`
		} `json:"phases"`
	}
	if err := json.Unmarshal(body, &raw); err != nil {
		return StripeScheduleState{}, fmt.Errorf("parse stripe subscription schedule: %w", err)
	}
	if strings.TrimSpace(raw.ID) == "" {
		return StripeScheduleState{}, errors.New("stripe subscription schedule response has no id")
	}
	out := StripeScheduleState{
		ID:                raw.ID,
		Status:            raw.Status,
		EndBehavior:       raw.EndBehavior,
		SubscriptionID:    stripeObjectID(raw.Subscription),
		TierChangeKey:     strings.TrimSpace(raw.Metadata[StripeTierChangeKeyMetadata]),
		PriceMigrationKey: strings.TrimSpace(raw.Metadata[StripePriceMigrationKeyMetadata]),
	}
	for _, phase := range raw.Phases {
		p := StripeSchedulePhase{StartDate: phase.StartDate, EndDate: phase.EndDate}
		if len(phase.Items) > 0 {
			p.PriceID, p.Quantity = stripeObjectID(phase.Items[0].Price), phase.Items[0].Quantity
		}
		out.Phases = append(out.Phases, p)
	}
	return out, nil
}
