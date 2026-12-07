package checkout

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/controls"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/hostevents"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/modules/payments"
	"github.com/open-rails/openrails/internal/modules/payments/charge"
	"github.com/open-rails/openrails/internal/rails"
	"github.com/open-rails/openrails/internal/shared/uuidutil"
)

// A Stripe card is saved in one call: the page's Stripe fields make a pm_,
// and OpenRails creates and confirms a SetupIntent with it. When the bank
// asks for 3-D Secure the method is requires_action until the customer
// completes it in the page and confirms.

// SetupAbandonAfter is how long a card being saved waits for the customer.
const SetupAbandonAfter = 24 * time.Hour

// setupLapsed reports a card save waiting past its cutoff: SetupAbandonAfter
// since it began, or its capture's own expiry.
func setupLapsed(row gen.BillingPaymentMethod, now time.Time) bool {
	if row.CreatedAt.Before(now.Add(-SetupAbandonAfter)) {
		return true
	}
	var capture struct {
		ExpiresAt *time.Time `json:"expires_at"`
	}
	return len(row.Capture) > 0 && json.Unmarshal(row.Capture, &capture) == nil && capture.ExpiresAt != nil && !capture.ExpiresAt.After(now)
}

// SavedCard is a saved card or the next action needed to finish storing it.
type SavedCard struct {
	Method *models.PaymentMethod
	// NextAction is the bank's authentication while the method requires
	// action; its client secret is never stored.
	NextAction *billing.NextAction
}

// stripeCardSave is the account and customer one Stripe card is saved to.
type stripeCardSave struct {
	setup    rails.CardSetupAdapter
	target   rails.PSPTarget
	params   rails.CardSetupParams
	customer uuid.UUID
	psp      uuid.UUID
}

func (s *Collector) stripeCardAccount(ctx context.Context, psp uuid.UUID, user *CustomerIdentity, railReg *rails.Registry) (*stripeCardSave, error) {
	mid, err := merchant.Require(ctx)
	if err != nil {
		return nil, err
	}
	customer, err := uuid.Parse(user.ID)
	if err != nil || customer == uuid.Nil {
		return nil, errors.New("Stripe card save needs its customer")
	}
	if railReg == nil && s != nil && s.deps != nil {
		railReg = s.deps.railsRegistry
	}
	if s == nil || s.deps == nil || s.deps.db == nil || s.deps.config == nil || railReg == nil {
		return nil, errors.New("Stripe card save unavailable")
	}
	account, err := s.deps.db.Gen(ctx).GetPSP(ctx, gen.GetPSPParams{MerchantID: mid.UUID(), ID: psp})
	if err != nil || account.Rail != string(models.RailStripe) {
		return nil, ErrCollectionValidation
	}
	setup, ok := rails.As[rails.CardSetupAdapter](railReg, models.RailStripe)
	if !ok {
		return nil, errors.New("Stripe account unavailable")
	}
	target := rails.PSPTarget{MerchantID: mid, ID: psp, Rail: models.RailStripe}
	if checker, ok := rails.As[rails.WriteReadinessChecker](railReg, models.RailStripe); ok {
		armed, err := checker.CheckArmed(ctx, target)
		if err != nil {
			return nil, err
		}
		if !armed {
			return nil, errors.New("Stripe account unavailable")
		}
	}
	return &stripeCardSave{setup: setup, target: target, customer: customer, psp: psp,
		params: rails.CardSetupParams{MerchantID: mid.UUID(), PSPID: psp, CustomerID: customer}}, nil
}

// StripeCardID is the method a customer's token becomes: a retry of the same
// save finds it.
func StripeCardID(merchantID, customer uuid.UUID, token string) uuid.UUID {
	return uuidutil.DerivedV7(uuidutil.TimeOf(customer), uuid.NameSpaceURL, "openrails:stripe-card:"+merchantID.String()+":"+customer.String()+":"+token)
}

// SaveStripeCard saves the card behind token, a pm_ the page's Stripe fields
// made, to the customer.
func (s *Collector) SaveStripeCard(ctx context.Context, psp uuid.UUID, token string, user *CustomerIdentity, railReg *rails.Registry) (SavedCard, error) {
	token = strings.TrimSpace(token)
	account, err := s.stripeCardAccount(ctx, psp, user, railReg)
	if err != nil {
		return SavedCard{}, err
	}
	d := s.deps.db
	id := StripeCardID(account.params.MerchantID, account.customer, token)
	if existing, err := d.Gen(ctx).GetPaymentMethodByID(ctx, gen.GetPaymentMethodByIDParams{MerchantID: account.params.MerchantID, ID: id}); err == nil {
		return s.ConfirmStripeCard(ctx, existing.ID, user, railReg)
	} else if !db.IsNotFound(err) {
		return SavedCard{}, err
	}
	if (controls.View{DB: d}).Posture(ctx, account.params.MerchantID).ReadOnly() {
		return SavedCard{}, errors.New("Stripe card save unavailable: provider writes are disabled")
	}
	account.params.CustomerRef, err = resolveStripeCustomerWith(ctx, d, account.setup, account.target, user)
	if err != nil {
		return SavedCard{}, err
	}
	if account.params.CustomerRef == "" {
		return SavedCard{}, errors.New("Stripe customer mapping unavailable")
	}
	read, found, err := account.setup.ReadPaymentMethodCard(ctx, account.target, token)
	if err != nil {
		return SavedCard{}, err
	}
	if !found || read.Card.Last4 == "" || read.CustomerRef != "" && read.CustomerRef != account.params.CustomerRef {
		return SavedCard{}, fmt.Errorf("%w: Stripe has no card %s for this customer", ErrPaymentMethodStale, token)
	}
	account.params.SessionID = id
	setup, err := account.setup.ConfirmCardSetup(ctx, account.target, account.params, token)
	var declined *rails.CardRefusal
	if errors.As(err, &declined) {
		code := declined.DeclineCode
		if code == "" {
			code = declined.Code
		}
		return SavedCard{}, &payments.PaymentMethodError{Err: err, LocalizationID: code, Message: "card verification failed", Rail: string(models.RailStripe)}
	}
	if err != nil {
		return SavedCard{}, err
	}
	now := s.now()
	method := &models.PaymentMethod{ID: id, CustomerID: account.customer, PspID: &account.psp, Rail: models.RailStripe,
		RailCustomerRef: account.params.CustomerRef, RailMethodRef: token, Card: read.Card, Fingerprint: read.Fingerprint, CreatedAt: now, UpdatedAt: now}
	switch setup.Status {
	case "succeeded":
	case "requires_action":
		method.SetupRef = setup.ID
	default:
		return SavedCard{}, &payments.PaymentMethodError{Err: errors.New("the bank did not save the card"), Message: "card verification failed", Rail: string(models.RailStripe)}
	}
	err = d.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		td := d.NewWithPgxTx(tx)
		if err := payments.NewPaymentMethodRepo(td).Create(ctx, method); err != nil {
			return err
		}
		if method.SetupRef != "" {
			return nil
		}
		return recordStripeCardStored(ctx, td.Gen(ctx), method, setup.ID, now)
	})
	if err != nil {
		return SavedCard{}, err
	}
	out := SavedCard{Method: method}
	if method.SetupRef != "" {
		method.Status = payments.CardStatusRequiresAction
		out.NextAction = stripeSetupAction(account.psp, setup)
	} else {
		method.Status = payments.CardStatusActive
	}
	return out, nil
}

// ConfirmStripeCard reads the SetupIntent of a card the bank asked to
// authenticate: succeeded saves it; still waiting answers its next action; a
// refusal removes it.
func (s *Collector) ConfirmStripeCard(ctx context.Context, methodID uuid.UUID, user *CustomerIdentity, railReg *rails.Registry) (SavedCard, error) {
	mid, err := merchant.Require(ctx)
	if err != nil {
		return SavedCard{}, err
	}
	d := s.deps.db
	row, err := d.Gen(ctx).GetPaymentMethodByID(ctx, gen.GetPaymentMethodByIDParams{MerchantID: mid.UUID(), ID: methodID})
	if db.IsNotFound(err) || err == nil && row.CustomerID.String() != user.ID {
		return SavedCard{}, payments.ErrPaymentMethodNotFound
	}
	if err != nil {
		return SavedCard{}, err
	}
	method, err := models.PaymentMethodFromGen(row)
	if err != nil {
		return SavedCard{}, err
	}
	if row.Status != payments.CardStatusRequiresAction || row.Rail != string(models.RailStripe) || row.PspID == nil {
		return SavedCard{Method: method}, nil
	}
	if now := s.now(); setupLapsed(row, now) {
		// Waited past its cutoff: removed, as the expiry pass removes it.
		if _, err := d.Gen(ctx).AbandonPaymentMethodSetup(ctx, gen.AbandonPaymentMethodSetupParams{MerchantID: mid.UUID(), ID: row.ID, Now: now}); err != nil {
			return SavedCard{}, err
		}
		if row, err = d.Gen(ctx).GetPaymentMethodByID(ctx, gen.GetPaymentMethodByIDParams{MerchantID: mid.UUID(), ID: methodID}); err != nil {
			return SavedCard{}, err
		}
		method, err = models.PaymentMethodFromGen(row)
		return SavedCard{Method: method}, err
	}
	account, err := s.stripeCardAccount(ctx, *row.PspID, user, railReg)
	if err != nil {
		return SavedCard{}, err
	}
	account.params.SessionID = row.ID
	// Recovery uses the customer accepted when this card was saved. Resolving
	// a customer again could create one while provider writes are held.
	account.params.CustomerRef = method.RailCustomerRef
	setup, found, err := account.setup.ReadCardSetup(ctx, account.target, account.params, method.SetupRef)
	if err != nil {
		return SavedCard{}, err
	}
	now := s.now()
	switch {
	case found && setup.Status == "requires_action":
		return SavedCard{Method: method, NextAction: stripeSetupAction(account.psp, setup)}, nil
	case found && setup.Status == "succeeded":
		err = d.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
			q := gen.New(tx)
			n, err := q.CompletePaymentMethodSetup(ctx, gen.CompletePaymentMethodSetupParams{MerchantID: mid.UUID(), ID: row.ID, Now: now})
			if err != nil || n == 0 {
				return err
			}
			brand, last4, month, year := method.Card.Columns()
			if err := hostevents.RecordPaymentMethod(ctx, q, mid.UUID(), billing.HostEventPaymentMethodAttached, billing.PaymentMethodHostEvent{
				PaymentMethodID: billing.PaymentMethodID(row.ID),
				CustomerID:      billing.CustomerID(method.CustomerID),
				Rail:            billing.Rail(method.Rail),
				Status:          payments.CardStatusActive,
				CardBrand:       models.DerefStr(brand),
				CardLast4:       models.DerefStr(last4),
				CardExpMonth:    month,
				CardExpYear:     year,
			}, now, "payment_method.attached:"+row.ID.String()); err != nil {
				return err
			}
			return recordStripeCardStored(ctx, q, method, setup.ID, now)
		})
		if err != nil {
			return SavedCard{}, err
		}
		method.Status, method.SetupRef = payments.CardStatusActive, ""
		return SavedCard{Method: method}, nil
	}
	if _, err := d.Gen(ctx).AbandonPaymentMethodSetup(ctx, gen.AbandonPaymentMethodSetupParams{MerchantID: mid.UUID(), ID: row.ID, Now: now}); err != nil {
		return SavedCard{}, err
	}
	return SavedCard{}, &payments.PaymentMethodError{Err: errors.New("the card's authentication failed"), LocalizationID: "authentication_required",
		Message: "card verification failed", Rail: string(models.RailStripe), Reason: billing.DeclineAuthenticationRequired}
}

// recordStripeCardStored records the card-on-file agreement the confirmed
// off-session SetupIntent stored.
func recordStripeCardStored(ctx context.Context, q *gen.Queries, method *models.PaymentMethod, setupID string, at time.Time) error {
	return payments.RecordStoredMandate(ctx, q, payments.StoredMandate{MerchantID: merchantOf(ctx), CustomerID: method.CustomerID, PaymentMethodID: method.ID, PSPID: *method.PspID,
		Rail: string(models.RailStripe), Lineage: charge.Mandate{InitialTransactionID: setupID}, AcceptedAt: at})
}

func merchantOf(ctx context.Context) uuid.UUID {
	mid, _ := merchant.Require(ctx)
	return mid.UUID()
}

// stripeSetupAction is the bank's authentication of a card being saved,
// which Stripe.js runs in the page (handleNextAction).
func stripeSetupAction(psp uuid.UUID, setup rails.CardSetupResult) *billing.NextAction {
	id := billing.PSPID(psp)
	return &billing.NextAction{Type: "authenticate", PSPID: &id, Transactions: []string{},
		Payload: map[string]string{"client_secret": setup.ClientSecret, "setup_intent_id": setup.ID}}
}
