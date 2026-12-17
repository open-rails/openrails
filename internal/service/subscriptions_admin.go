package service

import (
	"context"
	"errors"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/logx"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/modules/payments"
	"github.com/open-rails/openrails/internal/modules/subscriptions"
	"github.com/open-rails/openrails/internal/pagination"
	"github.com/open-rails/openrails/internal/shared/apperr"
	"github.com/open-rails/openrails/internal/shared/timeutil"
	"github.com/open-rails/openrails/internal/shared/uuidutil"
)

// ListSubscriptions is one page of the merchant's subscriptions, newest
// first, each with its customer's contact, MRR and mandate.
func (s *Service) ListSubscriptions(ctx context.Context, p billing.SubscriptionListParams) (billing.ListPage[billing.Subscription], error) {
	var out billing.ListPage[billing.Subscription]
	ids, err := pagination.IDs("ids", p.IDs)
	if err != nil {
		return out, err
	}
	if p.Status != "" && !slices.Contains(billing.SubscriptionStatuses(), p.Status) {
		return out, apperr.Invalidf("status is one of active, past_due or ended").WithParam("status")
	}
	if p.DunningState != "" && !slices.Contains(billing.DunningStates(), p.DunningState) {
		return out, apperr.Invalidf("dunning_state is invalid").WithParam("dunning_state")
	}
	if p.EndReason != "" && !slices.Contains(billing.EndReasons(), p.EndReason) {
		return out, apperr.Invalidf("end_reason is invalid").WithParam("end_reason")
	}
	if p.RiskReason != "" && !slices.Contains(billing.MRRRiskReasons(), p.RiskReason) {
		return out, apperr.Invalidf("risk_reason is one of past_due, needs_payment_method, unverified, card_expiring or delinquent").WithParam("risk_reason")
	}
	switch p.View {
	case "", billing.SubscriptionViewRenewingSoon, billing.SubscriptionViewAwaitingMethod:
	default:
		return out, apperr.Invalidf("view is one of renewing_soon or awaiting_method").WithParam("view")
	}
	svc, err := s.adminSubscriptions()
	if err != nil {
		return out, err
	}
	ctx, release, err := s.pin(ctx)
	if err != nil {
		return out, err
	}
	defer release()
	filters := subscriptions.GetSubscriptionsFilters{
		CustomerID: p.CustomerID, Status: string(p.Status), DunningState: string(p.DunningState), EndReason: string(p.EndReason), CancelAtPeriodEnd: p.CancelAtPeriodEnd, PriceID: p.PriceID, Rail: string(p.Rail),
		CreatedAfter: timeutil.Instant(p.CreatedAfter), CreatedBefore: timeutil.Instant(p.CreatedBefore), CanceledAfter: timeutil.Instant(p.CanceledAfter),
		CanceledBefore: timeutil.Instant(p.CanceledBefore), ExpiresBefore: timeutil.Instant(p.ExpiresBefore),
		ScheduledChangeBefore: timeutil.Instant(p.ScheduledChangeBefore), AtRisk: p.AtRisk, RiskReason: p.RiskReason,
		Dunning: p.Dunning, Sort: p.Sort,
		ProductID: p.ProductID, StartedAfter: timeutil.Instant(p.StartedAfter), StartedBefore: timeutil.Instant(p.StartedBefore),
		IDs: uuidutil.Of(ids),
	}
	now := s.now()
	switch p.View {
	case billing.SubscriptionViewRenewingSoon:
		today := now.UTC().Truncate(24 * time.Hour)
		through := today.AddDate(0, 0, 7)
		filters.RenewingFrom = &today
		if filters.ExpiresBefore == nil || filters.ExpiresBefore.After(through) {
			filters.ExpiresBefore = &through
		}
		if filters.Sort == "" {
			filters.Sort = billing.SubscriptionSortCurrentPeriodEndsAt
		}
	case billing.SubscriptionViewAwaitingMethod:
		filters.AwaitingMethod = true
	}
	subs, err := svc.ListSubscriptions(ctx, filters, p.PageRequest)
	if err != nil {
		return out, err
	}
	out, err = pagination.MapErr(subs, func(sub *subscriptions.AdminSubscriptionResponse) (billing.Subscription, error) {
		return subscriptions.SubscriptionView(sub.Subscription, sub.Price, sub.Dunning, now)
	})
	if err != nil {
		return out, err
	}
	customers := make([]billing.CustomerID, len(out.Items))
	for i, sub := range out.Items {
		customers[i] = sub.CustomerID
	}
	contacts := s.CustomerContacts(ctx, customers)
	for i := range out.Items {
		out.Items[i].CustomerContact = contacts[out.Items[i].CustomerID]
	}
	return out, s.MerchantSubscriptionViews(ctx, out.Items)
}

// GetSubscription reads one of the merchant's subscriptions with its MRR and
// mandate.
func (s *Service) GetSubscription(ctx context.Context, id billing.SubscriptionID) (*billing.Subscription, error) {
	if id.IsZero() {
		return nil, apperr.Invalidf("invalid subscription ID")
	}
	svc, err := s.adminSubscriptions()
	if err != nil {
		return nil, err
	}
	ctx, release, err := s.pin(ctx)
	if err != nil {
		return nil, err
	}
	defer release()
	sub, err := svc.GetSubscriptionByID(ctx, id.UUID())
	if err != nil {
		return nil, err
	}
	view, err := subscriptions.SubscriptionView(sub.Subscription, sub.Price, sub.Dunning, s.now())
	if err != nil {
		return nil, err
	}
	one := []billing.Subscription{view}
	if err := s.MerchantSubscriptionViews(ctx, one); err != nil {
		return nil, err
	}
	return &one[0], nil
}

// CancelSubscription is the merchant's cancel: at period end, or with
// p.RevokeAccess at once; p.StopDunning ends one in dunning now. It answers
// the subscription.
func (s *Service) CancelSubscription(ctx context.Context, id billing.SubscriptionID, p billing.CancelSubscriptionParams) (*billing.Subscription, error) {
	if id.IsZero() {
		return nil, apperr.Invalidf("invalid subscription ID").WithParam("id")
	}
	svc, err := s.adminSubscriptions()
	if err != nil {
		return nil, err
	}
	ctx, release, err := s.pin(ctx)
	if err != nil {
		return nil, err
	}
	defer release()
	sub, err := svc.Subscription(ctx, id.UUID())
	if err != nil {
		return nil, err
	}
	reason := strings.TrimSpace(p.Reason)
	if p.StopDunning {
		err = svc.StopDunning(ctx, sub, reason)
	} else {
		err = svc.CancelSubscription(ctx, sub, reason, p.RevokeAccess, p.AccountDeletion)
	}
	if err != nil {
		return nil, err
	}
	return s.GetSubscription(ctx, id)
}

// UpdateSubscription updates mutable engine-owned subscription settings such as
// consolidate_with_usage and returns the updated subscription.
func (s *Service) UpdateSubscription(ctx context.Context, id billing.SubscriptionID, p billing.UpdateSubscriptionParams) (*billing.Subscription, error) {
	if id.IsZero() {
		return nil, apperr.Invalidf("invalid subscription ID").WithParam("id")
	}
	svc, err := s.adminSubscriptions()
	if err != nil {
		return nil, err
	}
	ctx, release, err := s.pin(ctx)
	if err != nil {
		return nil, err
	}
	defer release()
	if p.ConsolidateWithUsage != nil {
		if err := svc.UpdateConsolidateWithUsage(ctx, id.UUID(), *p.ConsolidateWithUsage); err != nil {
			return nil, err
		}
	}
	return s.GetSubscription(ctx, id)
}

// MerchantSubscriptionViews sets what a merchant's view of each subscription
// adds: its MRR and the mandate it renews under.
func (s *Service) MerchantSubscriptionViews(ctx context.Context, subs []billing.Subscription) error {
	if len(subs) == 0 {
		return nil
	}
	mid, err := merchant.Require(ctx)
	if err != nil {
		return err
	}
	ids := make([]uuid.UUID, len(subs))
	for i, sub := range subs {
		ids[i] = sub.ID.UUID()
	}
	mrr, err := subscriptions.MRRViews(ctx, s.rt.DB, mid.UUID(), ids, s.now())
	if err != nil {
		return err
	}
	for i := range subs {
		view := mrr[subs[i].ID.UUID()]
		subs[i].MRR, subs[i].MRRRisk = view.MRR, view.Risk
	}
	if err := s.SubscriptionProviderSchedules(ctx, subs); err != nil {
		return err
	}
	return s.SubscriptionMandates(ctx, subs)
}

// SubscriptionMandates sets each subscription's MandateID: the agreement it
// renews under.
func (s *Service) SubscriptionMandates(ctx context.Context, subs []billing.Subscription) error {
	if len(subs) == 0 {
		return nil
	}
	mid, err := merchant.Require(ctx)
	if err != nil {
		return err
	}
	ids := make([]uuid.UUID, len(subs))
	for i, sub := range subs {
		ids[i] = sub.ID.UUID()
	}
	byID, err := payments.MandatesForSubscriptions(ctx, s.rt.DB.Gen(ctx), mid.UUID(), ids)
	if err != nil {
		return err
	}
	for i := range subs {
		if m, ok := byID[subs[i].ID.UUID()]; ok {
			id := billing.MandateID(m)
			subs[i].MandateID = &id
		}
	}
	return nil
}

// CustomerContacts are the directory contacts of a staff list's customers,
// in one lookup. A directory that cannot answer leaves them out: the list
// still loads, each row naming its customer by id.
func (s *Service) CustomerContacts(ctx context.Context, customers []billing.CustomerID) map[billing.CustomerID]*billing.CustomerContact {
	mid, err := merchant.Require(ctx)
	if s.rt.Contacts == nil || len(customers) == 0 || err != nil {
		return nil
	}
	seen := map[billing.CustomerID]bool{}
	var ids []uuid.UUID
	for _, id := range customers {
		if !seen[id] {
			seen[id] = true
			ids = append(ids, id.UUID())
		}
	}
	found, err := s.rt.Contacts.Contacts(ctx, mid, ids)
	if err != nil {
		s.Log.WarnContext(ctx, "list customer contacts unavailable", logx.Err(err))
		return nil
	}
	out := make(map[billing.CustomerID]*billing.CustomerContact, len(found))
	for id, contact := range found {
		out[billing.CustomerID(id)] = contact.Customer()
	}
	return out
}

func (s *Service) adminSubscriptions() (*subscriptions.AdminSubscriptionService, error) {
	if s.rt.AdminSubscriptionService == nil {
		return nil, errors.New("admin subscription service unavailable")
	}
	return s.rt.AdminSubscriptionService, nil
}
