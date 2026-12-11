package service

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/google/uuid"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/api"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/destructive"
	"github.com/open-rails/openrails/internal/logx"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/merchants"
	"github.com/open-rails/openrails/internal/modules/checkout"
	"github.com/open-rails/openrails/internal/modules/payments"
	"github.com/open-rails/openrails/internal/modules/payments/charge"
	"github.com/open-rails/openrails/internal/modules/subscriptions"
	"github.com/open-rails/openrails/internal/pagination"
	"github.com/open-rails/openrails/internal/shared/timeutil"
	"github.com/open-rails/openrails/internal/shared/uuidutil"
)

// CustomerPaymentMethods is the customer's cards among ids, newest first,
// ended agreements included, as GET
// /v1/customers/{customer_id}/payment-methods naming ids answers them.
func (s *Service) CustomerPaymentMethods(ctx context.Context, customer billing.CustomerID, ids []billing.PaymentMethodID) ([]billing.PaymentMethod, error) {
	if customer.IsZero() {
		return nil, errCustomerID
	}
	ids, err := pagination.IDs("ids", ids)
	switch {
	case err != nil:
		return nil, err
	case len(ids) == 0:
		return []billing.PaymentMethod{}, nil
	}
	ctx, release, err := s.pin(ctx)
	if err != nil {
		return nil, err
	}
	defer release()
	methods, err := payments.NewPaymentMethodRepo(s.rt.DB).ListByIDs(ctx, customer.UUID(), uuidutil.Of(ids))
	if err != nil {
		return nil, err
	}
	return s.PaymentMethodViews(ctx, customer, methods, true)
}

var errCustomerID = api.Coded(billing.CodeInvalidParam, "valid customer_id required").WithParam("customer_id")

// DeletePaymentMethod removes the customer's card once its holder confirms
// it; a retry answers the confirmed removal. Another customer's card is not
// found. A live subscription it pays, the merchant's write posture and the
// actor's destructive-action limits refuse it.
func (s *Service) DeletePaymentMethod(ctx context.Context, customer billing.CustomerID, id billing.PaymentMethodID) error {
	switch {
	case customer.IsZero():
		return errCustomerID
	case id.IsZero():
		return api.Coded(billing.CodeInvalidParam, "invalid payment method id").WithParam("id")
	}
	ctx, release, err := s.pin(ctx)
	if err != nil {
		return err
	}
	defer release()
	pm, err := payments.NewPaymentMethodRepo(s.rt.DB).ValidatePaymentMethodOperation(ctx, id.UUID(), customer.String())
	switch {
	case errors.Is(err, payments.ErrPaymentMethodNotFound), errors.Is(err, payments.ErrPaymentMethodAccessDenied):
		return api.Coded(billing.CodeResourceNotFound, "Payment method not found")
	case err != nil:
		return fmt.Errorf("validate payment method: %w", err)
	}
	log := s.Log.With("payment_method_id", pm.ID, "user_id", customer.String(), "rail", pm.Rail)
	if err := s.rt.RailPaymentMethodService.DeletePaymentMethod(ctx, pm); err != nil {
		return paymentMethodDeleteRefusal(ctx, log, pm, err)
	}
	log.InfoContext(ctx, "Payment method successfully deleted")
	return nil
}

// paymentMethodDeleteRefusal is a removal's failure as its routes answer it.
func paymentMethodDeleteRefusal(ctx context.Context, log *slog.Logger, pm *models.PaymentMethod, err error) error {
	var processing *payments.PaymentMethodDeleteProcessingError
	var terminal *payments.PaymentMethodDeleteFailedError
	switch {
	case errors.Is(err, payments.ErrPaymentMethodDeleteProcessing):
		log.InfoContext(ctx, "Payment method deletion was not confirmed", logx.Err(err))
		if !errors.As(err, &processing) {
			return api.Coded(billing.CodeServiceUnavailable, "Card removal could not be confirmed. Please try again.")
		}
		removal := billing.PaymentMethodRemoval{Status: billing.PaymentMethodRemovalPending, Reference: billing.ProviderOperationID(processing.Reference)}
		message := "Card removal is pending. You can retry this removal."
		if processing.NeedsSupport {
			removal.Status = billing.PaymentMethodRemovalNeedsSupport
			message = "Support needs to finish removing this card. Share the removal reference when you contact support."
		}
		return api.Coded(billing.CodeServiceUnavailable, message).WithMetadata(map[string]any{"removal": removal})
	case errors.Is(err, payments.ErrPaymentMethodInUse):
		return api.Coded(billing.CodeResourceConflict, "A subscription still uses this payment method: add a new card first")
	case errors.Is(err, payments.ErrPaymentMethodDeleteUnsafe):
		return api.Coded(billing.CodeResourceConflict, "Payment method cannot be deleted safely; contact support")
	case errors.Is(err, payments.ErrPaymentMethodVaultUnqualified):
		log.InfoContext(ctx, "Payment method deletion refused for an unqualified vault", logx.Err(err))
		return api.Coded(billing.CodePaymentMethodDeleteUnsupported, "This card can't be removed here. Contact support to remove it.")
	case errors.Is(err, payments.ErrPaymentMethodCustodianUnsupported):
		return api.Coded(billing.CodePaymentMethodDeleteUnsupported, err.Error()).WithMetadata(map[string]any{"card_vault": pm.Custodian})
	case errors.Is(err, payments.ErrPaymentMethodsUnsupportedOnRail):
		return api.Coded(billing.CodePaymentMethodDeleteUnsupported, err.Error()).WithMetadata(map[string]any{"rail": pm.Rail})
	case errors.Is(err, destructive.ErrHeld):
		return err
	case errors.Is(err, merchants.ErrConfigUnavailable), errors.Is(err, payments.ErrPaymentMethodProviderUnavailable):
		log.WarnContext(ctx, "Payment method delete unavailable because provider credentials could not be loaded", logx.Err(err))
		return api.Coded(billing.CodeServiceUnavailable, "Payment rail credentials are temporarily unavailable")
	case errors.As(err, &terminal):
		log.ErrorContext(ctx, "Payment method deletion failed permanently at the provider", logx.Err(err))
		return api.Coded(billing.CodePaymentMethodDeleteFailed, "Payment method could not be deleted at the payment provider")
	}
	return err
}

// PaymentMethodViews builds the wire methods of one customer: each card's
// derived health, the subscriptions it pays, whether it is the default and
// its agreements (ended ones too when ended).
func (s *Service) PaymentMethodViews(ctx context.Context, customer billing.CustomerID, methods []*models.PaymentMethod, ended bool) ([]billing.PaymentMethod, error) {
	out := make([]billing.PaymentMethod, 0, len(methods))
	if len(methods) == 0 {
		return out, nil
	}
	charges, err := payments.NewPaymentMethodRepo(s.rt.DB).LatestCharges(ctx, methods)
	if err != nil {
		return nil, err
	}
	def, err := checkout.NewCollector(checkout.Deps{DB: s.rt.DB, Clock: timeutil.FirstClock(s.rt.Clock)}).DefaultPaymentMethod(ctx, customer)
	if err != nil {
		return nil, err
	}
	mid, err := merchant.Require(ctx)
	if err != nil {
		return nil, err
	}
	ids := make([]uuid.UUID, len(methods))
	for i, pm := range methods {
		ids[i] = pm.ID
	}
	agreements, err := payments.MandatesForPaymentMethods(ctx, s.rt.DB.ReadGen(ctx), mid.UUID(), ids, ended)
	if err != nil {
		return nil, err
	}
	now := time.Now().UTC() //openrails:clock card expiry follows the real calendar
	var expiredIDs []uuid.UUID
	for _, pm := range methods {
		if expires := pm.Card.ExpiresAt(); !expires.IsZero() && !now.Before(expires) {
			expiredIDs = append(expiredIDs, pm.ID)
		}
	}
	latestApproved := map[uuid.UUID]time.Time{}
	if len(expiredIDs) > 0 {
		rows, err := s.rt.DB.ReadGen(ctx).ListLatestApprovedActivityByPaymentMethodIDs(ctx, gen.ListLatestApprovedActivityByPaymentMethodIDsParams{
			MerchantID: mid.UUID(),
			Ids:        expiredIDs,
		})
		if err != nil {
			return nil, err
		}
		for _, row := range rows {
			latestApproved[row.PaymentMethodID] = row.LatestAt
		}
	}
	custody := payments.CustodyOf(s.rt.DB).NewCustodianRouter()
	for _, pm := range methods {
		var latest *models.PaymentMethodCharge
		if c, ok := charges[pm.ID]; ok {
			latest = &c
		}
		var approvedAt *time.Time
		if at, ok := latestApproved[pm.ID]; ok {
			approvedAt = &at
		}
		view := paymentMethodView(pm, latest, approvedAt, def != nil && *def == pm.ID, now, ended)
		for _, row := range agreements[pm.ID] {
			m := payments.MandateView(row)
			view.Mandates = append(view.Mandates, m)
			view.Reusable = view.Reusable || (m.Kind == billing.MandateCardOnFile && m.Status == billing.MandateActive)
		}
		_, _, err := subscriptions.DefaultCandidate(ctx, custody, mid.UUID(), pm, func(psp uuid.UUID, kinds []string) (*charge.Mandate, error) {
			return payments.CiteMandate(agreements[pm.ID], psp, kinds), nil
		})
		if err != nil && !errors.Is(err, subscriptions.ErrDefaultPaymentMethodInvalid) {
			return nil, err
		}
		view.DefaultEligible = err == nil
		out = append(out, view)
	}
	return out, nil
}

// paymentMethodView is a stored card on the wire; def: it is its customer's
// default; admin: expose erasure metadata and ended history.
func paymentMethodView(pm *models.PaymentMethod, latest *models.PaymentMethodCharge, latestApprovedAt *time.Time, def bool, now time.Time, admin bool) billing.PaymentMethod {
	subs := make([]billing.PaymentMethodSubscription, 0, len(pm.Subscriptions))
	for _, s := range pm.Subscriptions {
		if s == nil || s.CancelAtPeriodEnd || (s.Status != models.StatusActive && s.Status != models.StatusPastDue) {
			continue
		}
		item := billing.PaymentMethodSubscription{ID: billing.SubscriptionID(s.ID), CreatedAt: s.CreatedAt}
		if s.Product != nil {
			item.DisplayName = s.Product.DisplayName
		}
		subs = append(subs, item)
	}
	out := billing.PaymentMethod{
		ID:                  billing.PaymentMethodID(pm.ID),
		CustomerID:          billing.CustomerID(pm.CustomerID),
		Rail:                billing.Rail(pm.Rail),
		Status:              billing.PaymentMethodStatus(pm.Status),
		SyncStatus:          models.NormalizeSyncStatus(string(pm.SyncStatus)),
		Card:                pm.Card.Details(),
		BillingDetails:      pm.BillingDetails,
		Health:              paymentMethodHealth(pm.Card, latest, latestApprovedAt, now),
		ContactCardholderAt: pm.ContactCardholderAt,
		Mandates:            []billing.Mandate{},
		Subscriptions:       subs,
		Default:             def,
		CreatedAt:           pm.CreatedAt,
	}
	if !pm.Chargeable() {
		out.Health.Active = false
	}
	if pm.ReplacedByID != nil {
		replacement := billing.PaymentMethodID(*pm.ReplacedByID)
		out.ReplacedBy = &replacement
	}
	if pm.PspID != nil {
		psp := billing.PSPID(*pm.PspID)
		out.PSPID = &psp
	}
	if admin && pm.ErasedAt != nil {
		at := *pm.ErasedAt
		out.ErasedAt = &at
		if pm.ErasedBy != "" {
			by := billing.PaymentMethodErasedBy(pm.ErasedBy)
			out.ErasedBy = &by
		}
		if pm.ErasureReason != "" {
			reason := billing.PaymentMethodErasureReason(pm.ErasureReason)
			out.ErasureReason = &reason
		}
	}
	return out
}

// paymentMethodHealth derives the card's standing: active unless it expired
// (without newer approved billing proving network account-updater continuity)
// or its most recent charge failed.
func paymentMethodHealth(card models.Card, latest *models.PaymentMethodCharge, latestApprovedAt *time.Time, now time.Time) billing.PaymentMethodHealth {
	h := billing.PaymentMethodHealth{Active: true}
	if expires := card.ExpiresAt(); !expires.IsZero() {
		status := billing.CardExpiryValid
		autoUpdated := (latest != nil && latest.Status == "succeeded" && !latest.LastChargedAt.Before(expires)) ||
			(latestApprovedAt != nil && !latestApprovedAt.Before(expires))
		switch {
		case !now.Before(expires) && !autoUpdated:
			status = billing.CardExpiryExpired
			h.Active = false
		case now.Before(expires) && now.AddDate(0, 0, 60).After(expires):
			status = billing.CardExpiryExpiringSoon
		}
		h.ExpiryStatus = &status
	}
	if latest != nil {
		at, outcome := latest.LastChargedAt, billing.ChargeSucceeded
		if latest.Status != "succeeded" {
			outcome = billing.ChargeFailed
			h.Active = false
		}
		h.LastChargedAt, h.LastChargeOutcome = &at, &outcome
	}
	return h
}
