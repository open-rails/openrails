package subscriptions

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/custodians"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/lifecycle"
	"github.com/open-rails/openrails/internal/logx"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/merchants"
	"github.com/open-rails/openrails/internal/modules/attempts"
	"github.com/open-rails/openrails/internal/modules/mandates"
	"github.com/open-rails/openrails/internal/modules/paymentmethods"
	"github.com/open-rails/openrails/internal/modules/payments/charge"
	"github.com/open-rails/openrails/internal/shared/apperr"
	"github.com/open-rails/openrails/internal/shared/uuidutil"
)

// RecurringVerifier runs a customer-present $0 verification declaring a
// recurring agreement on an NMI card through psp, returning NMI's
// transaction id.
type RecurringVerifier func(ctx context.Context, psp uuid.UUID, method gen.BillingPaymentMethod, invoice string) (string, error)

// PreferredPSPs is the merchant's routing preference for renewals of price on
// rail: the PSPs of the rail that could sell it as a subscription now, most
// preferred first.
type PreferredPSPs func(ctx context.Context, price uuid.UUID, rail models.Rail) ([]uuid.UUID, error)

// renewalRoute is what a renewal routes by: its price and rail.
type renewalRoute struct {
	price uuid.UUID
	rail  models.Rail
}

func routeOf(sub *models.Subscription) renewalRoute { return renewalRoute{sub.PriceID, sub.Rail} }

// ErrCardUnusable: the saved card can no longer be charged.
var ErrCardUnusable = apperr.New(http.StatusPaymentRequired, billing.CodePaymentMethodStale, "the card can no longer be charged; add it again")

// ErrRecurringAgreementRequired: the card has no recurring agreement on the
// subscription's account and none can be verified here.
var ErrRecurringAgreementRequired = apperr.Conflictf("the card requires a qualified recurring agreement")

// UpdateEnginePaymentMethod sets a subscription's own card, or with methodID
// nil clears it so the subscription follows its customer's default for its
// currency. Its recurring mandate moves to the card it then charges, citing
// the card's recurring lineage on the subscription's account, or a recurring
// verification run now when the card has none (NMI cards held by the PSP or platform).
// The customer being present, the subscription first moves to the merchant's
// preferred PSP for the card (preferPSP), where that verification then runs;
// one the preferred PSP refuses leaves it where it is.
// It never changes schedule ownership or issues a provider schedule mutation.
// Accepted uncertain payments keep their frozen instrument until resolved.
func (s *SubscriptionLifecycleService) UpdateEnginePaymentMethod(ctx context.Context, subscriptionID, customer uuid.UUID, methodID *uuid.UUID, verify RecurringVerifier) error {
	return s.updateEnginePaymentMethod(ctx, subscriptionID, customer, methodID, verify, true)
}

// UpdateEnginePaymentMethodForStaff selects the card without resuming stopped
// dunning, bringing a scheduled retry forward or moving the subscription to
// another PSP: only the customer-owned payment-method operation may.
func (s *SubscriptionLifecycleService) UpdateEnginePaymentMethodForStaff(ctx context.Context, subscriptionID, customer uuid.UUID, methodID *uuid.UUID, verify RecurringVerifier) error {
	return s.updateEnginePaymentMethod(ctx, subscriptionID, customer, methodID, verify, false)
}

func (s *SubscriptionLifecycleService) updateEnginePaymentMethod(ctx context.Context, subscriptionID, customer uuid.UUID, methodID *uuid.UUID, verify RecurringVerifier, present bool) error {
	mid, err := merchant.Require(ctx)
	if err != nil {
		return err
	}
	var preferred map[renewalRoute][]uuid.UUID
	if present {
		if observed, err := NewSubscriptionRepo(s.DB).GetByID(ctx, subscriptionID); err == nil && observed.CollectionPolicy == models.CollectionPolicyEngine {
			preferred = s.preference(ctx, routeOf(observed))
		}
	}
	verified := map[uuid.UUID]*charge.Mandate{}
	for {
		var needs *verification
		err := s.DB.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
			var err error
			needs, err = s.moveEngineMethod(ctx, s.DB.NewWithPgxTx(tx), mid.UUID(), subscriptionID, customer, methodID, verified, preferred, present)
			return err
		})
		if err != nil || needs == nil {
			return err
		}
		mandate, err := s.verifyRecurring(ctx, verify, *needs)
		if err != nil && needs.move {
			s.Log.WarnContext(ctx, "preferred PSP refused the verification: the subscription stays on its PSP", logx.Err(err), "subscription_id", subscriptionID, "psp_id", needs.psp)
			preferred = nil
			continue
		}
		if err != nil {
			return err
		}
		verified[needs.psp] = mandate
	}
}

// moveEngineMethod returns the verification the move needs first when the
// card has no recurring lineage on the subscription's account and verified
// has none run there; that pass writes nothing. preferred is the routing
// preference read before it (preference), nil to move nothing; present: the
// customer is, and may resume dunning.
func (s *SubscriptionLifecycleService) moveEngineMethod(ctx context.Context, d *db.DB, merchantID, subscriptionID, customer uuid.UUID, methodID *uuid.UUID, verified map[uuid.UUID]*charge.Mandate, preferred map[renewalRoute][]uuid.UUID, present bool) (*verification, error) {
	q := d.Gen(ctx)
	if _, err := q.LockCustomerForSpend(ctx, gen.LockCustomerForSpendParams{MerchantID: merchantID, ID: customer}); err != nil {
		return nil, err
	}
	sub, err := NewSubscriptionRepo(d).GetByIDForUpdate(ctx, subscriptionID)
	if err != nil {
		return nil, err
	}
	if sub.CustomerID != customer {
		return nil, pgx.ErrNoRows
	}
	resumable := Resumable(sub, s.now())
	if sub.CollectionPolicy != models.CollectionPolicyEngine || (sub.Rail != models.RailNMI && sub.Rail != models.RailStripe) || (sub.Status != models.StatusActive && sub.Status != models.StatusPastDue && sub.Status != models.StatusAwaitingMethod && !resumable) {
		return nil, apperr.Conflictf("subscription cannot select an engine payment method")
	}
	if err := RefuseOwnedRebillTerms(ctx, d, sub); err != nil {
		return nil, err
	}
	before, err := PaymentMethodOf(ctx, q, sub)
	if err != nil {
		return nil, err
	}
	sub.PaymentMethodID = methodID
	target, err := PaymentMethodOf(ctx, q, sub)
	if err != nil {
		return nil, err
	}
	if target == nil {
		return nil, ErrDefaultPaymentMethodRequired
	}
	from := sub.PspID
	if err := s.preferPSP(ctx, q, sub, *target, preferred[routeOf(sub)]); err != nil {
		return nil, err
	}
	method, err := s.engineCard(ctx, d, sub, *target)
	if err != nil {
		return nil, err
	}
	lineage, needs, err := recurringLineage(ctx, q, sub, method, verified[sub.PspID])
	if err != nil {
		return nil, err
	}
	if needs != nil {
		needs.move = sub.PspID != from
		return needs, nil
	}
	if before == nil || *before != *target {
		if err := ForgetAdvice(ctx, d, sub); err != nil {
			return nil, err
		}
	}
	return nil, s.moveRecurring(ctx, d, sub, method.ID, lineage, s.now(), present)
}

// preference reads the merchant's routing preference for each route,
// before the transaction that may move a subscription: a renewal routes like
// its price's purchase. An unread preference is none, and the subscription
// stays where it is.
func (s *SubscriptionLifecycleService) preference(ctx context.Context, routes ...renewalRoute) map[renewalRoute][]uuid.UUID {
	out := map[renewalRoute][]uuid.UUID{}
	if s.preferredPSPs == nil {
		return out
	}
	for _, r := range routes {
		if _, read := out[r]; read {
			continue
		}
		psps, err := s.preferredPSPs(ctx, r.price, r.rail)
		if err != nil {
			s.Log.WarnContext(ctx, "routing preference unread: subscriptions stay on their PSP", logx.Err(err), "price_id", r.price)
		}
		out[r] = psps
	}
	return out
}

// preferPSP moves sub, in memory, to the first of preferred that may charge
// card when that is not its own, so the agreement its customer is present to
// store lands there: a renewal cites only its own account's references. Only
// a card a neutral vault presents through Basis Theory's proxy moves, which
// any NMI account it reaches can verify; a PSP's own vault binds its card,
// and a provider-run subscription never moves. Writing sub moves its open
// renewal invoices too (renewals.Repoint).
func (s *SubscriptionLifecycleService) preferPSP(ctx context.Context, q *gen.Queries, sub *models.Subscription, card uuid.UUID, preferred []uuid.UUID) error {
	if len(preferred) == 0 || sub.CollectionPolicy != models.CollectionPolicyEngine {
		return nil
	}
	method, err := q.GetPaymentMethodByID(ctx, gen.GetPaymentMethodByIDParams{MerchantID: sub.MerchantID, ID: card})
	if err != nil || method.CustomerID != sub.CustomerID || custodians.ProtocolOf(method.Custodian) != custodians.ProtocolBasisTheory {
		return err
	}
	for _, psp := range preferred {
		if psp == sub.PspID {
			return nil
		}
		err := charge.MayCharge(ctx, q, method, psp)
		if err == nil {
			sub.PspID = psp
			return nil
		}
		if !errors.Is(err, charge.ErrPSPCannotCharge) {
			return err
		}
	}
	return nil
}

// engineCard reads, under its shared row lock, a saved card of sub's customer
// that can pay sub's renewals through sub's account.
func (s *SubscriptionLifecycleService) engineCard(ctx context.Context, d *db.DB, sub *models.Subscription, methodID uuid.UUID) (gen.BillingPaymentMethod, error) {
	q := d.Gen(ctx)
	merchantID := sub.MerchantID
	observed, err := q.GetPaymentMethodByID(ctx, gen.GetPaymentMethodByIDParams{MerchantID: merchantID, ID: methodID})
	if err != nil {
		return gen.BillingPaymentMethod{}, err
	}
	if observed.PspID == nil {
		handle := paymentmethods.CustodianHandle{Custodian: observed.CustodianID, Method: models.DerefStr(observed.RailMethodRef)}
		if err := paymentmethods.LockCustodianHandles(ctx, q, merchantID, handle); err != nil {
			return gen.BillingPaymentMethod{}, err
		}
		if err := paymentmethods.RequireCustodianHandleAvailable(ctx, q, merchantID, handle); err != nil {
			return gen.BillingPaymentMethod{}, err
		}
	}
	method, err := q.GetPaymentMethodForShare(ctx, gen.GetPaymentMethodForShareParams{MerchantID: merchantID, ID: methodID})
	if err != nil {
		return method, err
	}
	if method.CustomerID != sub.CustomerID {
		// Another customer's method is indistinguishable from a missing one.
		return method, apperr.New(http.StatusNotFound, billing.CodeResourceNotFound, "payment method not found")
	}
	if method.Rail != string(sub.Rail) {
		return method, fmt.Errorf("%w: subscription %s", ErrCardNotForSubscription, billing.SubscriptionID(sub.ID))
	}
	if err := charge.MayCharge(ctx, q, method, sub.PspID); err != nil {
		return method, err
	}
	if !paymentmethods.Chargeable(method) || method.ChargeVia != "pan_proxy" {
		return method, ErrCardUnusable
	}
	if err := charge.FreezeInstrument(observed, sub.PspID).Matches(method); err != nil {
		return method, err
	}
	configuration := merchants.Of(d)
	if configuration == nil {
		return method, errors.New("merchant configuration is unavailable")
	}
	psp, ok, err := configuration.PSPScopeByID(ctx, billing.MerchantID(merchantID), sub.PspID)
	if err != nil {
		return method, err
	}
	if !ok || psp.Archived || psp.Rail != method.Rail {
		return method, apperr.Conflictf("payment account is archived")
	}
	var binding custodians.FrozenBinding
	if method.Custodian == models.CustodianHyperSwitch {
		if s.Config == nil || s.Config.HyperSwitch == (billing.HyperSwitchConfig{}) {
			return method, errors.New("HyperSwitch deployment is unavailable")
		}
		frozen, err := charge.FreezeCustodianBinding(ctx, configuration.Custodians(), q, configuration, method, sub.PspID, s.Config.HyperSwitch.APIBaseURL)
		if err != nil {
			return method, err
		}
		binding = frozen
		custodian, ok, err := configuration.CustodianScopeByID(ctx, billing.MerchantID(merchantID), method.CustodianID)
		if err != nil {
			return method, err
		}
		if !ok || custodian.Archived {
			return method, apperr.Conflictf("payment custodian is archived")
		}
	}
	if err := charge.ValidateEngineInstrumentWith(configuration.Custodians(), method.Rail, charge.FreezeInstrument(method, sub.PspID), binding); err != nil {
		return method, ErrRecurringAgreementRequired
	}
	return method, nil
}

// verification is a recurring verification a move needs on a card through
// one account before it commits.
type verification struct {
	method gen.BillingPaymentMethod
	psp    uuid.UUID
	// move: psp is the preferred PSP the subscription would move to.
	move bool
}

// recurringLineage is the lineage moving sub's recurring agreement onto
// method cites: the card's own recurring lineage on sub's account, else
// verified. Without either, an NMI card held by the PSP or platform needs a verification.
func recurringLineage(ctx context.Context, q *gen.Queries, sub *models.Subscription, method gen.BillingPaymentMethod, verified *charge.Mandate) (*charge.Mandate, *verification, error) {
	lineage, err := mandates.Citable(ctx, q, sub.MerchantID, sub.CustomerID, method.ID, sub.PspID, method.Rail, charge.AgreementRecurring)
	if err != nil || lineage != nil {
		return lineage, nil, err
	}
	if verified != nil {
		return verified, nil, nil
	}
	if protocol := custodians.ProtocolOf(method.Custodian); method.Rail == string(models.RailNMI) && (protocol == custodians.ProtocolPSP || protocol == custodians.ProtocolBasisTheory) {
		return nil, &verification{method: method, psp: sub.PspID}, nil
	}
	return nil, nil, ErrRecurringAgreementRequired
}

// verifyRecurring runs the one customer-present recurring verification a move
// needs and records it; its transaction is the storing transaction the moved
// agreements cite.
func (s *SubscriptionLifecycleService) verifyRecurring(ctx context.Context, verify RecurringVerifier, v verification) (*charge.Mandate, error) {
	if verify == nil {
		return nil, ErrRecurringAgreementRequired
	}
	ref, err := verify(ctx, v.psp, v.method, "pmr-"+uuidutil.NewV7().String())
	if err != nil {
		return nil, err
	}
	tokenType := charge.TokenTypePSPToken
	if charge.Proxied(v.method.Custodian) {
		tokenType = charge.TokenTypePANViaProxy
	}
	err = s.DB.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		return attempts.Record(ctx, s.DB.NewWithPgxTx(tx).Gen(ctx), attempts.Attempt{MerchantID: v.method.MerchantID, CustomerID: v.method.CustomerID, PSPID: v.psp, Rail: v.method.Rail,
			Kind: attempts.Verify, Approved: true, TransactionID: ref, PaymentMethodID: &v.method.ID, Step: "verify", At: s.now(), TokenType: tokenType})
	})
	if err != nil {
		return nil, err
	}
	return &charge.Mandate{Kind: charge.AgreementRecurring, InitialTransactionID: ref}, nil
}

// moveRecurring makes sub's recurring mandate the one on methodID citing
// lineage, and stores sub with the card it now has (its own, or none to follow
// the default). Customer-authorized selection can resume dunning; staff
// selection preserves its existing state and retry schedule.
func (s *SubscriptionLifecycleService) moveRecurring(ctx context.Context, d *db.DB, sub *models.Subscription, methodID uuid.UUID, lineage *charge.Mandate, now time.Time, resumeDunning bool) error {
	paidEnrollment := false
	if resumeDunning && sub.Status == models.StatusAwaitingMethod && sub.CurrentPeriodEndsAt.After(now) {
		history, err := d.Gen(ctx).HasSubscriptionMandate(ctx, gen.HasSubscriptionMandateParams{MerchantID: sub.MerchantID, CustomerID: sub.CustomerID, SubscriptionID: sub.ID})
		if err != nil {
			return err
		}
		paidEnrollment = !history
	}
	if _, err := mandates.Replace(ctx, d.Gen(ctx), mandates.Agreement{MerchantID: sub.MerchantID, CustomerID: sub.CustomerID, PaymentMethodID: methodID, PSPID: sub.PspID, Rail: string(sub.Rail),
		Kind: charge.AgreementRecurring, SubscriptionID: &sub.ID, Lineage: lineage, AcceptedAt: now}, now); err != nil {
		return err
	}
	if paidEnrollment {
		// The invoice paid, but card storage failed before its first agreement.
		// Choosing a card completes enrollment; there is no debt to retry.
		if _, err := Transition(sub, lifecycle.Reinstate{PeriodStart: *sub.CurrentPeriodStartsAt, PeriodEnd: *sub.CurrentPeriodEndsAt}, now); err != nil {
			return err
		}
		if err := s.newLifecycleEntitlementService(d).RevokeSourcesForSubscriptionAsOf(ctx, sub.CustomerID.String(), sub.ID, now, models.AccessRevokeDunning, models.AccessSourceGrace); err != nil {
			return err
		}
		if err := s.EnsureRenewalGrace(ctx, d, sub); err != nil {
			return err
		}
	} else if resumeDunning && (sub.Status == models.StatusActive || sub.Status == models.StatusPastDue || sub.Status == models.StatusAwaitingMethod) {
		if err := ReplaceMethod(ctx, d, sub, now); err != nil {
			return err
		}
	}
	if err := NewSubscriptionRepo(d).UpdateAt(ctx, sub, now); err != nil {
		return err
	}
	return ResolveMethodNotice(ctx, d, sub, now)
}
