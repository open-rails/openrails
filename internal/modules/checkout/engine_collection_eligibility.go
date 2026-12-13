package checkout

import (
	"context"
	"errors"
	"fmt"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/custodians"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/intents"
	"github.com/open-rails/openrails/internal/merchants"
	"github.com/open-rails/openrails/internal/modules/payments"
	"github.com/open-rails/openrails/internal/modules/payments/charge"
	"github.com/open-rails/openrails/internal/modules/subscriptions"
)

var ErrCustomerSessionRequired = errors.New("verified customer session required")

// ErrSubscriptionPaymentMethodMissing refuses a renewal with no card to
// charge: none of its own, and no customer default.
var ErrSubscriptionPaymentMethodMissing = errors.New("subscription has no card of its own and its customer no default card")

// ErrEngineMethodUnusable is a renewal refusal only the member can fix: the
// stored method is gone, parked, being deleted, no longer qualified, or on an
// archived account. The due pass routes it to awaiting_method. Every other
// refusal (configuration, a read failure) is a stop the operator fixes.
var ErrEngineMethodUnusable = errors.New("the subscription's payment method cannot be charged; the member must add one")

// CheckEngineTakeoverReady dry-runs engineCollectionMethod for an NMI schedule
// subscription under lock to verify its vaulted card and recurring mandate are
// MIT-ready before taking over from nmi_schedule to engine.
func (s *Collector) CheckEngineTakeoverReady(ctx context.Context, sub *models.Subscription) error {
	if s == nil || s.deps == nil || s.deps.db == nil || sub == nil {
		return errors.New("engine takeover eligibility check unavailable")
	}
	return s.deps.db.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		d := s.deps.db.NewWithPgxTx(tx)
		if _, err := d.Gen(ctx).LockCustomerForSpend(ctx, gen.LockCustomerForSpendParams{MerchantID: sub.MerchantID, ID: sub.CustomerID}); err != nil {
			return err
		}
		locked, err := subscriptions.NewSubscriptionRepo(d).GetByIDForUpdate(ctx, sub.ID)
		if err != nil {
			return err
		}
		_, _, _, err = s.engineCollectionMethod(ctx, d, locked)
		return err
	})
}

// engineCollectionMethod checks the local instrument and account facts shared
// by admission and recovery readback. Call with the customer/subscription locked;
// the handle lock precedes the method lock, as it does in method retirement.
func (s *Collector) engineCollectionMethod(ctx context.Context, d *db.DB, sub *models.Subscription) (gen.BillingPaymentMethod, payments.FrozenInstrument, custodians.FrozenBinding, error) {
	var method gen.BillingPaymentMethod
	var instrument payments.FrozenInstrument
	var binding custodians.FrozenBinding
	unsupported := func(err error) (gen.BillingPaymentMethod, payments.FrozenInstrument, custodians.FrozenBinding, error) {
		return method, instrument, binding, fmt.Errorf("%w: %w", intents.ErrRebillUnsupported, err)
	}
	unusable := func(err error) (gen.BillingPaymentMethod, payments.FrozenInstrument, custodians.FrozenBinding, error) {
		return method, instrument, binding, fmt.Errorf("%w: %w: %w", intents.ErrRebillUnsupported, ErrEngineMethodUnusable, err)
	}
	readFailure := func(err error) (gen.BillingPaymentMethod, payments.FrozenInstrument, custodians.FrozenBinding, error) {
		if errors.Is(err, pgx.ErrNoRows) {
			return unusable(err)
		}
		return method, instrument, binding, err
	}
	q := d.Gen(ctx)
	// The card it charges: its own, else the default it follows.
	charged, err := subscriptions.PaymentMethodOf(ctx, q, sub)
	if err != nil {
		return readFailure(err)
	}
	if charged == nil {
		return unusable(ErrSubscriptionPaymentMethodMissing)
	}
	observed, err := q.GetPaymentMethodByID(ctx, gen.GetPaymentMethodByIDParams{MerchantID: sub.MerchantID, ID: *charged})
	if err != nil {
		return readFailure(err)
	}
	if observed.PspID == nil {
		handle := payments.CustodianHandle{Custodian: observed.CardVaultID, Method: models.DerefStr(observed.RailMethodRef)}
		if err := payments.LockCustodianHandles(ctx, q, sub.MerchantID, handle); err != nil {
			return readFailure(err)
		}
		if err := payments.RequireCustodianHandleAvailable(ctx, q, sub.MerchantID, handle); err != nil {
			if errors.Is(err, payments.ErrPaymentMethodDeleteUnsafe) || errors.Is(err, payments.ErrPaymentMethodDeleteProcessing) {
				return unusable(err)
			}
			return readFailure(err)
		}
	}
	method, err = q.GetPaymentMethodForShare(ctx, gen.GetPaymentMethodForShareParams{MerchantID: sub.MerchantID, ID: *charged})
	if err != nil {
		return readFailure(err)
	}
	if err := payments.FreezeInstrument(observed, sub.PspID).Matches(method); err != nil {
		return unusable(err)
	}
	if method.CustomerID != sub.CustomerID || method.Rail != string(sub.Rail) || !payments.Chargeable(method) {
		return unusable(errors.New("engine recurring method is not qualified for this obligation"))
	}
	if err := payments.MayCharge(ctx, q, method, sub.PspID); errors.Is(err, payments.ErrPSPCannotCharge) {
		return unusable(err)
	} else if err != nil {
		return readFailure(err)
	}
	configuration := merchants.Of(s.deps.db)
	if configuration == nil {
		return readFailure(errors.New("merchant configuration is unavailable"))
	}
	agreement, err := payments.SubscriptionAgreement(ctx, q, sub.MerchantID, sub.CustomerID, sub.ID, method.ID)
	if err != nil {
		if errors.Is(err, payments.ErrMandateMissing) || errors.Is(err, payments.ErrMandateNotActive) {
			return unusable(err)
		}
		return readFailure(err)
	}
	psp := sub.PspID
	custDesc, _ := custodians.DescriptorOf(method.Custodian)
	portable := custDesc.PortableAcrossPSPs
	if portable {
		psp, err = portableRenewalAccount(ctx, q, configuration, method, agreement)
		if err != nil {
			return unsupported(err)
		}
	} else if agreement.PspID != psp {
		return unusable(payments.ErrMandateMissing)
	}
	account, ok, err := configuration.PSPScopeByID(ctx, billing.MerchantID(sub.MerchantID), psp)
	if err != nil {
		return readFailure(err)
	}
	if ok && !account.Declared {
		if portable {
			return unsupported(account.ErrUndeclared())
		}
		return unusable(account.ErrUndeclared())
	}
	if !ok || account.Archived {
		if portable {
			return unsupported(errors.New("renewal account is unavailable"))
		}
		return unusable(errors.New("archived account cannot admit a new engine renewal"))
	}
	if method.PspID == nil {
		custodian, ok, err := configuration.CustodianScopeByID(ctx, billing.MerchantID(sub.MerchantID), method.CardVaultID)
		if err != nil {
			return readFailure(err)
		}
		if !ok || custodian.Archived {
			return unusable(errors.New("archived custodian cannot admit a new engine renewal"))
		}
	}
	binding, err = engineCollectionBinding(ctx, s.custodiansRegistry(), q, configuration, method, psp, s.deps.hyperSwitchDeploymentURL())
	if err != nil {
		return unsupported(err)
	}
	instrument = payments.FreezeInstrument(method, psp)
	if err := payments.ValidateEngineInstrumentWith(s.custodiansRegistry(), method.Rail, instrument, binding); err != nil {
		return unusable(err)
	}
	instrument.Mandate = payments.MandateLineage(agreement)
	return method, instrument, binding, nil
}

// portableRenewalAccount selects an account for a new attempt on a portable
// custodian card, not a retry of an accepted operation: one the card's record
// lets charge it (payments.MayCharge) that can use the recurring reference.
func portableRenewalAccount(ctx context.Context, q *gen.Queries, configuration *merchants.Service, method gen.BillingPaymentMethod, agreement gen.BillingMandate) (uuid.UUID, error) {
	mid := billing.MerchantID(method.MerchantID)
	accounts, err := configuration.ActivePSPScopesForRail(ctx, mid, method.Rail)
	if err != nil {
		return uuid.Nil, err
	}
	for _, account := range accounts {
		if !account.Declared || account.DuplicateAccount {
			continue
		}
		if err := payments.MayCharge(ctx, q, method, account.ID); errors.Is(err, payments.ErrPSPCannotCharge) {
			continue
		} else if err != nil {
			return uuid.Nil, err
		}
		switch account.Rail {
		case string(models.RailNMI):
			if agreement.Rail != account.Rail || charge.ValidateRecurringAccount(agreement.PspID, account.ID) != nil || account.Secret("security_key") == "" {
				continue
			}
			return account.ID, nil
		}
	}
	return uuid.Nil, fmt.Errorf("%w: no configured account can use the recurring reference from account %s", payments.ErrNoRoute, agreement.PspID)
}
