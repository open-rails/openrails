package service

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/controls"
	"github.com/open-rails/openrails/internal/custodians"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/hostevents"
	"github.com/open-rails/openrails/internal/intents"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/merchants"
	"github.com/open-rails/openrails/internal/modules/payments"
	"github.com/open-rails/openrails/internal/modules/payments/charge"
	"github.com/open-rails/openrails/internal/modules/subscriptions"
	"github.com/open-rails/openrails/internal/rails"
	"github.com/open-rails/openrails/internal/shared/apperr"
	"github.com/open-rails/openrails/internal/shared/uuidutil"
)

var (
	// ErrPaymentMethodNotUsable: the card is closed, replaced, removed or held.
	ErrPaymentMethodNotUsable = errors.New("payment method cannot be used in its current state")
	// ErrPaymentMethodEditUnsupported: the card's holder takes no such change.
	ErrPaymentMethodEditUnsupported = errors.New("payment method's holder does not take this change through OpenRails")
	// ErrPaymentMethodEditRefused: the holder refused the change.
	ErrPaymentMethodEditRefused = errors.New("the payment provider refused the change")
)

// EditPaymentMethod edits a customer's saved card in place: its
// expiry and billing details, pushed to its holder first, and whether it is
// kept for one-click reuse. An expiry edit is a card version; the card number
// never changes.
func (s *Service) EditPaymentMethod(ctx context.Context, customerID, methodID uuid.UUID, edit billing.UpdatePaymentMethodParams) error {
	rt, err := s.runtime()
	if err != nil {
		return err
	}
	mid, err := merchant.Require(ctx)
	if err != nil {
		return err
	}
	method, err := s.liveMethod(ctx, mid.UUID(), customerID, methodID)
	if err != nil {
		return err
	}
	expMonth, expYear := 0, 0
	if edit.ExpMonth != nil && edit.ExpYear != nil {
		expMonth, expYear = *edit.ExpMonth, *edit.ExpYear
	}
	if expMonth > 0 || edit.BillingDetails != nil {
		if err := s.pushCardEdit(ctx, method, expMonth, expYear, edit.BillingDetails); err != nil {
			return err
		}
	}
	now := s.now()

	err = rt.DB.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		d := rt.DB.NewWithPgxTx(tx)
		q := d.Gen(ctx)
		locked, err := q.GetPaymentMethodForUpdate(ctx, gen.GetPaymentMethodForUpdateParams{MerchantID: mid.UUID(), ID: methodID})
		if err != nil {
			return err
		}
		if locked.CustomerID != customerID || !payments.Chargeable(locked) {
			return ErrPaymentMethodNotUsable
		}

		billingUpdated := false
		if edit.BillingDetails != nil {
			current, err := models.BillingDetailsFromColumn(locked.BillingDetails)
			if err != nil {
				return err
			}
			raw, err := models.BillingDetailsColumn(models.MergeBillingDetails(current, edit.BillingDetails))
			if err != nil {
				return err
			}
			n, err := q.SetPaymentMethodBillingDetails(ctx, gen.SetPaymentMethodBillingDetailsParams{MerchantID: mid.UUID(), ID: methodID, BillingDetails: raw, UpdatedAt: now})
			if err != nil {
				return err
			}
			billingUpdated = n > 0
		}
		cardChanged := false
		if expMonth > 0 {
			life, _, err := rt.SubscriptionLifecycleService.ApplyCardLifecycle(ctx, d, payments.CardEvent{MerchantID: mid.UUID(), PaymentMethodID: methodID,
				Source: payments.SourceCustomerEdit, Card: payments.Card{Card: models.Card{ExpMonth: expMonth, ExpYear: expYear}}, At: now})
			if err != nil {
				return err
			}
			cardChanged = life.Change != ""
		}
		if billingUpdated && !cardChanged {
			if err := hostevents.RecordPaymentMethod(ctx, q, mid.UUID(), billing.HostEventPaymentMethodUpdated, billing.PaymentMethodHostEvent{
				PaymentMethodID: billing.PaymentMethodID(locked.ID),
				CustomerID:      billing.CustomerID(locked.CustomerID),
				Rail:            billing.Rail(locked.Rail),
				Status:          locked.Status,
				CardBrand:       models.DerefStr(locked.CardBrand),
				CardLast4:       models.DerefStr(locked.CardLast4),
				CardExpMonth:    locked.CardExpMonth,
				CardExpYear:     locked.CardExpYear,
				Change:          "billing_details",
			}, now, "payment_method.updated:"+locked.ID.String()+":billing:"+uuidutil.NewV7().String()); err != nil {
				return err
			}
		}
		if edit.Reusable != nil {
			if !*edit.Reusable {
				return payments.RevokeMandateReuse(ctx, q, mid.UUID(), methodID, now)
			}
			psp, err := reusePSP(ctx, payments.CustodyOf(d), locked)
			if err != nil {
				return err
			}
			return payments.ReuseMandate(ctx, q, mid.UUID(), customerID, methodID, psp, locked.Rail, now)
		}
		return nil
	})
	if err != nil {
		return err
	}
	return nil
}

// pushCardEdit sets the expiry and billing details at the card's holder: the
// NMI vault entry, or the Stripe payment method. A custodian's card takes
// billing details here only.
func (s *Service) pushCardEdit(ctx context.Context, method gen.BillingPaymentMethod, expMonth, expYear int, details *billing.BillingDetails) error {
	switch {
	case method.Custodian == models.CustodianNMI, method.Custodian == models.CustodianStripe:
		rail := models.RailNMI
		if method.Custodian == models.CustodianStripe {
			rail = models.RailStripe
		}
		editor, ok := rails.As[rails.CardEditAdapter](s.rt.Rails, rail)
		if !ok {
			return payments.ErrPaymentMethodProviderUnavailable
		}
		target := methodPSPTarget(method, rail)
		key := "pmedit:" + uuidutil.NewV7().String()
		if err := editor.EditVaultedCard(ctx, target, models.DerefStr(method.RailCustomerRef), models.DerefStr(method.RailMethodRef), expMonth, expYear, details, key); err != nil {
			if errors.Is(err, rails.ErrAccountNotArmed) {
				return fmt.Errorf("%w: %v", payments.ErrPaymentMethodProviderUnavailable, err)
			}
			if rails.IsTransportAmbiguous(err) {
				return fmt.Errorf("card edit outcome unknown: %w", err)
			}
			return fmt.Errorf("%w: %v", ErrPaymentMethodEditRefused, err)
		}
		return nil
	case expMonth > 0:
		return ErrPaymentMethodEditUnsupported
	}
	return nil
}

// reconsentCard re-establishes a card's agreements after its issuer
// reissued it under another brand, in the customer's presence (paying an
// invoice with it): one verification on the card's own account per agreement
// sequence, and each mandate waiting for consent is replaced by an active one
// citing it. Subscriptions waiting on the card resume. A card with nothing
// waiting is left as it is.
func (s *Service) reconsentCard(ctx context.Context, customerID, methodID uuid.UUID, requestKey string) error {
	rt, err := s.runtime()
	if err != nil {
		return err
	}
	mid, err := merchant.Require(ctx)
	if err != nil {
		return err
	}
	method, err := s.liveMethod(ctx, mid.UUID(), customerID, methodID)
	if err != nil {
		return err
	}
	waiting, err := rt.DB.Gen(ctx).ListLiveMandatesOfPaymentMethods(ctx, gen.ListLiveMandatesOfPaymentMethodsParams{MerchantID: mid.UUID(), CustomerID: customerID, PaymentMethodIds: []uuid.UUID{methodID}})
	if err != nil {
		return err
	}
	recurring, unscheduled := false, false
	for _, m := range waiting {
		if m.Status != payments.MandateStatusRequiresReconsent {
			continue
		}
		if method.PspID == nil || m.PspID != *method.PspID {
			return ErrPaymentMethodEditUnsupported
		}
		if m.Kind == string(charge.AgreementRecurring) {
			recurring = true
		} else {
			unscheduled = true
		}
	}
	if !recurring && !unscheduled {
		return nil
	}
	lineages, err := s.verifyCard(ctx, method, recurring, unscheduled, requestKey)
	if err != nil {
		return err
	}
	now := s.now()
	return rt.DB.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		d := rt.DB.NewWithPgxTx(tx)
		q := d.Gen(ctx)
		locked, err := q.GetPaymentMethodForUpdate(ctx, gen.GetPaymentMethodForUpdateParams{MerchantID: mid.UUID(), ID: methodID})
		if err != nil {
			return err
		}
		if !payments.Chargeable(locked) {
			return ErrPaymentMethodNotUsable
		}
		for _, l := range lineages {
			if err := payments.RecordAttempt(ctx, q, payments.Attempt{MerchantID: mid.UUID(), CustomerID: customerID, PSPID: *method.PspID, Rail: method.Rail, Kind: payments.AttemptKindVerify,
				Approved: true, TransactionID: l.InitialTransactionID, PaymentMethodID: &methodID, Step: "verify:" + string(l.Kind), At: now, TokenType: charge.TokenTypePSPToken}); err != nil {
				return err
			}
		}
		awaiting, err := payments.MandatesAwaitingConsent(ctx, q, mid.UUID(), methodID)
		if err != nil {
			return err
		}
		for _, m := range awaiting {
			l := lineages[charge.AgreementUnscheduled]
			if m.Kind == string(charge.AgreementRecurring) && method.Rail != string(models.RailStripe) {
				l = lineages[charge.AgreementRecurring]
			}
			if l.InitialTransactionID == "" {
				continue
			}
			if _, err := payments.ReconsentMandate(ctx, q, m, l, now); err != nil {
				return err
			}
		}
		return subscriptions.WakeForReplacedMethod(ctx, d, mid.UUID(), methodID, now, rt.SubscriptionLifecycleService.ProviderCancelScheduler())
	})
}

// verifyCard runs the customer-present verifications: on NMI one declaring
// recurring and one for card-on-file use, as the waiting agreements need; on
// Stripe one confirmed SetupIntent covers every later off-session use.
func (s *Service) verifyCard(ctx context.Context, method gen.BillingPaymentMethod, recurring, unscheduled bool, requestKey string) (map[charge.Agreement]charge.Mandate, error) {
	out := map[charge.Agreement]charge.Mandate{}
	switch {
	case method.Custodian == models.CustodianNMI:
		vault, ok := rails.As[rails.CardVaultAdapter](s.rt.Rails, models.RailNMI)
		if !ok {
			return nil, payments.ErrPaymentMethodProviderUnavailable
		}
		target := methodPSPTarget(method, models.RailNMI)
		verify := func(declareRecurring bool) (string, error) {
			ref, err := vault.VerifyStoredCredential(ctx, target, models.DerefStr(method.RailCustomerRef), models.DerefStr(method.RailMethodRef), "pmv-"+uuidutil.NewV7().String(), declareRecurring)
			if errors.Is(err, rails.ErrAccountNotArmed) {
				return "", fmt.Errorf("%w: %v", payments.ErrPaymentMethodProviderUnavailable, err)
			}
			var refusal *rails.CardRefusal
			if errors.As(err, &refusal) && refusal.HardDecline {
				return "", &payments.PaymentMethodError{Err: err, LocalizationID: refusal.Code, Rail: "nmi"}
			}
			return ref, err
		}
		if recurring {
			ref, err := verify(true)
			if err != nil {
				return nil, err
			}
			out[charge.AgreementRecurring] = charge.Mandate{Kind: charge.AgreementRecurring, InitialTransactionID: ref}
		}
		if unscheduled {
			ref, err := verify(false)
			if err != nil {
				return nil, err
			}
			out[charge.AgreementUnscheduled] = charge.Mandate{Kind: charge.AgreementUnscheduled, InitialTransactionID: ref}
		}
		return out, nil
	case method.Custodian == models.CustodianStripe:
		engine, ok := rails.As[rails.CardEngineAdapter](s.rt.Rails, models.RailStripe)
		setup, setupOK := rails.As[rails.CardSetupAdapter](s.rt.Rails, models.RailStripe)
		if !ok || !setupOK {
			return nil, payments.ErrPaymentMethodProviderUnavailable
		}
		target := methodPSPTarget(method, models.RailStripe)
		key := "pmverify:" + method.ID.String() + ":" + strings.TrimSpace(requestKey)
		if strings.TrimSpace(requestKey) == "" {
			key = "pmverify:" + uuidutil.NewV7().String()
		}
		verified, err := engine.VerifyPaymentMethod(ctx, target, models.DerefStr(method.RailCustomerRef), models.DerefStr(method.RailMethodRef), key)
		if errors.Is(err, rails.ErrAccountNotArmed) {
			return nil, fmt.Errorf("%w: %v", payments.ErrPaymentMethodProviderUnavailable, err)
		}
		var refusal *rails.CardRefusal
		if errors.As(err, &refusal) && refusal.StatusCode == 402 {
			code := refusal.DeclineCode
			if code == "" {
				code = refusal.Code
			}
			return nil, &payments.PaymentMethodError{Err: err, LocalizationID: code, Rail: "stripe"}
		}
		if err != nil {
			return nil, err
		}
		if verified.Status != "succeeded" {
			// The issuer asked for authentication, which this route cannot
			// run; the setup is canceled so nothing is left waiting.
			_ = setup.CancelCardSetup(ctx, target, verified.ID, key+":cancel")
			return nil, &payments.PaymentMethodError{Err: fmt.Errorf("stripe setup %s is %s", verified.ID, verified.Status), Rail: "stripe", Reason: billing.DeclineAuthenticationRequired}
		}
		lineage := charge.Mandate{Kind: charge.AgreementUnscheduled, InitialTransactionID: verified.ID}
		out[charge.AgreementUnscheduled] = lineage
		return out, nil
	}
	return nil, ErrPaymentMethodEditUnsupported
}

// verifyMandate runs one customer-present verification for a mandate awaiting
// re-consent on pspID, covering both PSP-vaulted cards (NMI, Stripe) and
// neutral custodian cards.
func (s *Service) verifyMandate(ctx context.Context, method gen.BillingPaymentMethod, pspID uuid.UUID, kind charge.Agreement, requestKey string) (charge.Mandate, error) {
	if blocked, reason := intents.GateExecution(ctx, controls.View{DB: s.rt.DB}, method.MerchantID, intents.OriginUser); blocked {
		return charge.Mandate{}, apperr.New(http.StatusServiceUnavailable, billing.CodeServiceUnavailable, "mandate re-consent cannot be sent: "+reason)
	}
	if err := payments.MayCharge(ctx, s.rt.DB.Gen(ctx), method, pspID); err != nil {
		return charge.Mandate{}, ErrPaymentMethodEditUnsupported
	}
	recurring := kind == charge.AgreementRecurring
	if desc, ok := custodians.DescriptorOf(method.Custodian); ok && !desc.Bound {
		if s.rt.CollectionResolver == nil {
			return charge.Mandate{}, payments.ErrPaymentMethodProviderUnavailable
		}
		orderRef := "pmv-" + uuidutil.NewV7().String()
		if trimmed := strings.TrimSpace(requestKey); trimmed != "" {
			orderRef = "pmverify:" + method.ID.String() + ":" + trimmed
		}
		ref, err := s.rt.CollectionResolver.VerifyCustodian(ctx, method, pspID, orderRef, recurring)
		if errors.Is(err, rails.ErrAccountNotArmed) {
			return charge.Mandate{}, fmt.Errorf("%w: %v", payments.ErrPaymentMethodProviderUnavailable, err)
		}
		var refusal *rails.CardRefusal
		if errors.As(err, &refusal) {
			switch {
			case refusal.StatusCode == 402:
				code := refusal.DeclineCode
				if code == "" {
					code = refusal.Code
				}
				return charge.Mandate{}, &payments.PaymentMethodError{Err: err, LocalizationID: code, Rail: "stripe"}
			case refusal.HardDecline:
				return charge.Mandate{}, &payments.PaymentMethodError{Err: err, LocalizationID: refusal.Code, Rail: method.Rail}
			}
		}
		if err != nil {
			return charge.Mandate{}, err
		}
		return charge.Mandate{Kind: kind, InitialTransactionID: ref}, nil
	}
	if method.PspID == nil || *method.PspID != pspID {
		return charge.Mandate{}, ErrPaymentMethodEditUnsupported
	}
	lineages, err := s.verifyCard(ctx, method, recurring, !recurring, requestKey)
	if err != nil {
		return charge.Mandate{}, err
	}
	if method.Rail == string(models.RailStripe) {
		return lineages[charge.AgreementUnscheduled], nil
	}
	if recurring {
		return lineages[charge.AgreementRecurring], nil
	}
	return lineages[charge.AgreementUnscheduled], nil
}

// liveMethod is a customer's active card; another customer's is missing.
func (s *Service) liveMethod(ctx context.Context, merchantID, customerID, methodID uuid.UUID) (gen.BillingPaymentMethod, error) {
	method, err := s.rt.DB.Gen(ctx).GetPaymentMethodByID(ctx, gen.GetPaymentMethodByIDParams{MerchantID: merchantID, ID: methodID})
	if db.IsNotFound(err) || err == nil && method.CustomerID != customerID {
		return method, payments.ErrPaymentMethodNotFound
	}
	if err != nil {
		return method, err
	}
	if !payments.Chargeable(method) {
		return method, ErrPaymentMethodNotUsable
	}
	return method, nil
}

func methodPSPTarget(method gen.BillingPaymentMethod, rail models.Rail) rails.PSPTarget {
	target := rails.PSPTarget{MerchantID: billing.MerchantID(method.MerchantID), Rail: rail}
	if method.PspID != nil {
		target.ID = *method.PspID
	}
	return target
}

// reusePSP is the account a card's reuse consent belongs to: the one routing
// picks for it (payments.RoutePSP).
func reusePSP(ctx context.Context, custody *merchants.Service, method gen.BillingPaymentMethod) (uuid.UUID, error) {
	psp, err := payments.RoutePSP(ctx, custody, method)
	if errors.Is(err, payments.ErrNoRoute) {
		return uuid.Nil, ErrPaymentMethodEditUnsupported
	}
	return psp, err
}
