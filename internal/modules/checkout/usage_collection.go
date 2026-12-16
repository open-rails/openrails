package checkout

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/billingauth"
	"github.com/open-rails/openrails/internal/controls"
	"github.com/open-rails/openrails/internal/custodians"
	"github.com/open-rails/openrails/internal/merchants"
	"github.com/open-rails/openrails/internal/modules/payments"
	"github.com/open-rails/openrails/internal/modules/payments/charge"
	"github.com/open-rails/openrails/internal/modules/subscriptions"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/decline"
	"github.com/open-rails/openrails/internal/intents"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/modules/collection"
	"github.com/open-rails/openrails/internal/modules/invoices/usage"
	"github.com/open-rails/openrails/internal/modules/ledger"
	"github.com/open-rails/openrails/internal/modules/merchantconfig"
	"github.com/open-rails/openrails/internal/psphealth"
	"github.com/open-rails/openrails/internal/rails"
	"github.com/open-rails/openrails/internal/shared/moneyutil"
	"github.com/open-rails/openrails/internal/shared/uuidutil"
)

var (
	ErrCustomerPaymentUnsupported    = errors.New("customer-present payment is not supported for this rail")
	ErrUsageNotCollectible           = errors.New("the usage invoice takes no collection now")
	ErrDefaultPaymentMethodRequired  = errors.New("no default payment method")
	ErrDefaultPaymentMethodInvalid   = errors.New("the default payment method cannot pay this invoice")
	ErrCollectionInProgress          = errors.New("a collection of the invoice is in progress")
	ErrCollectionOutcomeUnknown      = errors.New("the invoice's collection outcome is unknown; resolve the operation before another attempt")
	ErrCollectionIdempotencyConflict = errors.New("the key names another collection")
)

// UsageCollectionRequest charges a usage invoice to one of its customer's
// saved cards; one IdempotencyKey is one collection.
type UsageCollectionRequest struct {
	InvoiceID       uuid.UUID
	IdempotencyKey  string
	PaymentMethodID uuid.UUID
}

// UsageCollection is a collection run for a request: its operation, and
// whether the key's first request started it.
type UsageCollection struct {
	Replayed  bool
	Operation gen.BillingAction
}

// DefaultPaymentMethod is the customer's default card, nil without one.
func (s *Collector) DefaultPaymentMethod(ctx context.Context, customer billing.CustomerID) (*uuid.UUID, error) {
	if s == nil || s.deps == nil || s.deps.db == nil {
		return nil, fmt.Errorf("money service not initialized")
	}
	if customer.IsZero() {
		return nil, fmt.Errorf("customer required")
	}
	mid, err := merchant.Require(ctx)
	if err != nil {
		return nil, err
	}
	c, err := ledger.ReadCustomerCollection(ctx, s.deps.db.Gen(ctx), mid.UUID(), customer.UUID())
	return c.Card, err
}

// cardCurrency reports whether a card can collect in currency: card rails
// charge fiat only, so a crypto or merchant-unit account has no default card.
func cardCurrency(currency string) bool {
	return moneyutil.RequireFiatCurrency(currency) == nil
}

// CanCollectUsage reports whether a customer's default card can collect usage
// off-session in currency through one PSP under a live unscheduled mandate.
func (s *Collector) CanCollectUsage(ctx context.Context, q *gen.Queries, merchantID, customerID uuid.UUID, currency string, defaultCard *uuid.UUID) (bool, error) {
	if defaultCard == nil || !cardCurrency(currency) {
		return false, nil
	}
	method, err := s.collectionMethodFor(ctx, q, merchantID, customerID, currency, usageCollectionEnqueue{
		paymentMethodID: defaultCard, initiator: charge.InitiatorMerchant, read: true,
	})
	if errors.Is(err, ErrDefaultPaymentMethodInvalid) || errors.Is(err, ErrDefaultPaymentMethodRequired) || errors.Is(err, payments.ErrAgreementRequired) || errors.Is(err, payments.ErrNoRoute) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return method != nil, nil
}

// CollectDueUsageInvoice stages the scheduled collection of a usage invoice whose
// next charge is due: one invoice_collection action, which its own job charges
// once controls permit (parking on hold.controls while readonly or limited).
func (s *Collector) CollectDueUsageInvoice(ctx context.Context, customer billing.CustomerID, invoiceID uuid.UUID) error {
	if s == nil || s.deps == nil || s.deps.db == nil {
		return fmt.Errorf("money service not initialized")
	}
	if _, err := merchant.Require(ctx); err != nil {
		return err
	}
	_, _, err := s.enqueueUsageCollection(ctx, customer, invoiceID, usageCollectionEnqueue{origin: intents.OriginSystem, originReason: "scheduled usage collection"})
	return err
}

// PayUsageNow is the customer paying their usage invoice with a saved card,
// in person. It is called only by the verified-customer command; its
// customer-present posture is frozen in the accepted operation.
func (s *Collector) PayUsageNow(ctx context.Context, runner *intents.Runner, principal billingauth.Payer, request UsageCollectionRequest) (*UsageCollection, error) {
	mid, err := merchant.Require(ctx)
	if err != nil {
		return nil, err
	}
	customer, err := billing.ParseCustomerID(principal.SubjectID)
	if err != nil || customer.IsZero() || billingauth.ValidatePayer(&principal) != nil || principal.CredentialClass != billingauth.CredentialClassUserSession || principal.Invoker != "" || principal.MerchantID != mid {
		return nil, ErrCustomerSessionRequired
	}
	return s.collectUsage(ctx, runner, customer, request)
}

func (s *Collector) collectUsage(ctx context.Context, runner *intents.Runner, customer billing.CustomerID, request UsageCollectionRequest) (*UsageCollection, error) {
	if s == nil || s.deps == nil || s.deps.db == nil {
		return nil, fmt.Errorf("money service not initialized")
	}
	if runner == nil {
		return nil, fmt.Errorf("intent runner required")
	}
	if customer.IsZero() {
		return nil, fmt.Errorf("customer required")
	}
	if request.InvoiceID == uuid.Nil || request.PaymentMethodID == uuid.Nil {
		return nil, fmt.Errorf("invoice and payment method required")
	}
	request.IdempotencyKey = strings.TrimSpace(request.IdempotencyKey)
	if request.IdempotencyKey == "" || len(request.IdempotencyKey) > 255 {
		return nil, fmt.Errorf("idempotency_key must be between 1 and 255 bytes")
	}
	key := payments.CustomerPaymentKey(TypeInvoiceCollection, customer.UUID(), request.IdempotencyKey)
	pm := request.PaymentMethodID
	intentID, replayed, err := s.enqueueUsageCollection(ctx, customer, request.InvoiceID, usageCollectionEnqueue{
		manual: true, paymentMethodID: &pm, operationKey: key, origin: intents.OriginUser, originReason: "verified customer usage payment", initiator: charge.InitiatorCustomer,
	})
	if err != nil {
		return nil, err
	}
	if intentID == uuid.Nil {
		return nil, ErrUsageNotCollectible
	}
	operation, err := runner.ExecuteFirstByID(ctx, intentID)
	if err != nil {
		return nil, fmt.Errorf("collect usage invoice: %w", err)
	}
	// If CIT usage payment cascaded onto a backup hop, execute follow-up hops
	// synchronously so the customer sees the final outcome in one request.
	if operation.FailoverGroupID != nil {
		store := intents.NewStore(s.deps.db)
		for range merchantconfig.MaxFailoverHops {
			latest, lerr := store.GetLatestByFailoverGroup(ctx, *operation.FailoverGroupID)
			if lerr != nil || latest.ID == operation.ID {
				break
			}
			if latest.Status != intents.StatusPending && latest.Status != intents.StatusFailedRetryable {
				operation = latest
				break
			}
			nextOp, eerr := runner.ExecuteFirstByID(ctx, latest.ID)
			if eerr != nil {
				return nil, fmt.Errorf("collect usage invoice failover hop: %w", eerr)
			}
			operation = nextOp
		}
	}
	return &UsageCollection{Replayed: replayed, Operation: operation}, nil
}

func scheduledUsageCollectionKey(invoiceID uuid.UUID, ordinal int64) string {
	return fmt.Sprintf("%s:%s:attempt:%d", TypeInvoiceCollection, invoiceID, ordinal)
}

// collectible is what a scheduled collection of a usage or merchant invoice
// charges: a usage invoice's unpaid part, a merchant invoice's remaining due.
func collectible(invoice gen.BillingInvoice) int64 {
	if invoice.Origin == string(billing.InvoiceOriginUsage) {
		return usage.Due(invoice)
	}
	return max(invoice.Total-invoice.CreditedAmount, 0)
}

func scheduledUsageCollectionEligible(invoice gen.BillingInvoice, now time.Time) bool {
	if invoice.CollectionOwner != string(billing.InvoiceCollectionEngine) || invoice.Status != string(billing.InvoiceOpen) || invoice.PaymentStatus == string(billing.PaymentIntentProcessing) || invoice.CollectionMethod != ledger.CollectionChargeAutomatically ||
		collectible(invoice) <= 0 {
		return false
	}
	return invoice.NextCollectionAttemptAt != nil && !invoice.NextCollectionAttemptAt.After(now)
}

type usageCollectionEnqueue struct {
	initiator charge.Initiator
	// read resolves the method without locks: whether a collection could
	// charge, as a read-only snapshot asks it.
	read            bool
	manual          bool
	paymentMethodID *uuid.UUID
	operationKey    string
	origin          intents.Origin
	originReason    string
}

// enqueueUsageCollection freezes one collection atomically: the intent and
// the invoice's live attempt commit together, or nothing does. A client key is
// looked up under the invoice lock, so two equal concurrent requests serialize
// on the row and the second replays the first's operation (replayed=true).
// intentID == Nil means the invoice was not eligible (scheduled path); the
// manual path reports why.
func (s *Collector) enqueueUsageCollection(ctx context.Context, customer billing.CustomerID, invoiceID uuid.UUID, opts usageCollectionEnqueue) (intentID uuid.UUID, replayed bool, err error) {
	tid, err := merchant.Require(ctx)
	if err != nil {
		return uuid.Nil, false, err
	}
	now := s.now()
	if opts.initiator == "" {
		opts.initiator = charge.InitiatorMerchant
	}
	var admittedProbeToken uint64
	var admittedSkipped []failoverSkippedPSP
	err = s.deps.db.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		q := gen.New(tx)
		if _, err := q.LockCustomerForSpend(ctx, gen.LockCustomerForSpendParams{MerchantID: tid.UUID(), ID: customer.UUID()}); err != nil {
			return fmt.Errorf("lock usage customer: %w", err)
		}
		invoice, err := q.LockCollectedInvoice(ctx, gen.LockCollectedInvoiceParams{MerchantID: tid.UUID(), CustomerID: customer.UUID(), ID: invoiceID})
		if errors.Is(err, pgx.ErrNoRows) && !opts.manual {
			return nil
		}
		if err != nil {
			return fmt.Errorf("lock invoice: %w", err)
		}
		// A customer pays a merchant invoice on its pay URL, not here.
		if invoice.CollectionOwner != string(billing.InvoiceCollectionEngine) || opts.manual && invoice.Origin != string(billing.InvoiceOriginUsage) {
			if opts.manual {
				return ErrUsageActionNotAllowed
			}
			return nil
		}
		if opts.operationKey != "" {
			prior, err := q.GetActionByIdempotencyKey(ctx, gen.GetActionByIdempotencyKeyParams{MerchantID: tid.UUID(), IdempotencyKey: opts.operationKey})
			switch {
			case err == nil:
				frozen, err := intents.DecodeInvoiceCollectionPayload(prior)
				if err != nil {
					return err
				}
				if frozen.InvoiceID != invoiceID || frozen.CustomerID != customer.UUID() || opts.paymentMethodID == nil || frozen.PaymentMethodID != *opts.paymentMethodID || frozen.Initiator != opts.initiator {
					return ErrCollectionIdempotencyConflict
				}
				intentID, replayed = prior.ID, true
				return nil
			case !errors.Is(err, pgx.ErrNoRows):
				return fmt.Errorf("load collection operation: %w", err)
			}
		}
		if invoice.PaymentStatus == string(billing.PaymentIntentProcessing) {
			if !opts.manual {
				return nil
			}
			if invoice.CollectionActionID != nil {
				live, err := q.GetAction(ctx, gen.GetActionParams{MerchantID: tid.UUID(), ID: *invoice.CollectionActionID})
				if err == nil && live.Status == intents.StatusUnknownNeedsVerify {
					return ErrCollectionOutcomeUnknown
				}
			}
			return ErrCollectionInProgress
		}
		// A page the customer opened on it may still be paid: nothing else
		// collects the invoice until its provider says.
		if invoice.PaymentStatus == string(billing.PaymentIntentRequiresAction) && invoice.CollectionID != nil {
			waiting, err := q.GetCollection(ctx, gen.GetCollectionParams{MerchantID: tid.UUID(), ID: *invoice.CollectionID})
			if err != nil && !errors.Is(err, pgx.ErrNoRows) {
				return err
			}
			if err == nil && waiting.Status == models.OperationRequiresAction {
				if !opts.manual {
					return nil
				}
				return ErrCollectionInProgress
			}
		}
		if !opts.manual {
			existing, err := q.GetLatestSystemInvoiceCollection(ctx, gen.GetLatestSystemInvoiceCollectionParams{MerchantID: tid.UUID(), InvoiceID: invoiceID})
			if err == nil {
				if existing.Status == intents.StatusDiscarded {
					// Operator discarded this invoice's scheduled collection: suppress re-staging.
					return nil
				}
				intentID, replayed = existing.ID, true
				return nil
			}
			if !errors.Is(err, pgx.ErrNoRows) {
				return fmt.Errorf("check existing invoice collection: %w", err)
			}
		}
		// Ensure at most one concurrent live invoice_collection action exists
		// for this invoice across both system and user origins (even while
		// held/deferred before collection_bound_at binds it).
		if live, found, lerr := findLiveInvoiceCollection(ctx, q, tid.UUID(), invoiceID); lerr != nil {
			return lerr
		} else if found {
			if !opts.manual {
				intentID, replayed = live.ID, true
				return nil
			}
			if live.Origin == string(intents.OriginSystem) {
				n, serr := q.SupersedeUnsubmittedSystemAction(ctx, gen.SupersedeUnsubmittedSystemActionParams{
					MerchantID: tid.UUID(),
					ID:         live.ID,
					Reason:     "superseded by customer self-service usage payment",
				})
				if serr != nil {
					return fmt.Errorf("supersede held system invoice collection: %w", serr)
				}
				if n == 0 {
					if live.Status == intents.StatusUnknownNeedsVerify {
						return ErrCollectionOutcomeUnknown
					}
					return ErrCollectionInProgress
				}
			} else {
				if live.Status == intents.StatusUnknownNeedsVerify {
					return ErrCollectionOutcomeUnknown
				}
				return ErrCollectionInProgress
			}
		}
		next, err := s.usageCharge(ctx, q, tid.UUID(), customer.UUID(), invoice, opts, now)
		if err != nil {
			return err
		}
		readOnly := !opts.manual && (controls.View{DB: s.deps.db.NewWithPgxTx(tx)}).Posture(ctx, tid.UUID()).ReadOnly()
		switch next.kind {
		case usageChargeNone:
			return nil
		case usageChargeAgreementStop:
			if readOnly {
				return nil
			}
			return stopCollectionForAgreement(ctx, s.deps.db.NewWithPgxTx(tx), invoice, now)
		case usageChargePolicySpent:
			if readOnly {
				return nil
			}
			return endSpentCollection(ctx, s.deps.db.NewWithPgxTx(tx), invoice, now)
		case usageChargeNoCard:
			if readOnly {
				return nil
			}
			// No card can pay it: charging waits until one is designated.
			_, err := q.ParkUsageCollection(ctx, gen.ParkUsageCollectionParams{MerchantID: tid.UUID(), ID: invoice.ID, Now: now})
			return err
		case usageChargeObserved:
			if readOnly {
				return nil
			}
			local := NewCollector(Deps{DB: s.deps.db.NewWithPgxTx(tx), Clock: s.Clock()})
			_, err := local.RecoverObservedUsagePayment(ctx, next.receipt)
			return err // committed readback; no new operation or invented initiator
		}
		method, psp, pspRail, custody, instrument, due, amountMinor, providerCustomerRef := next.method, next.psp, next.rail, next.custody, next.instrument, next.due, next.amountMinor, next.providerCustomerRef
		admittedProbeToken = next.probeToken
		admittedSkipped = next.skipped
		key := opts.operationKey
		if key == "" {
			ordinal, err := q.CountInvoiceCollections(ctx, gen.CountInvoiceCollectionsParams{MerchantID: tid.UUID(), InvoiceID: invoiceID})
			if err != nil {
				return err
			}
			key = scheduledUsageCollectionKey(invoiceID, ordinal)
		}
		paymentID := uuidutil.NewV7()
		custID := customer.UUID()
		invID := invoiceID
		methodID := method.ID
		amount := due
		// Defer binding billing.actions.collection_bound_at and setting
		// invoices.payment_status='processing' until Execute claims the action
		// so staged charges can be cleanly discarded while held.
		intent, err := intents.NewStore(s.deps.db.NewWithPgxTx(tx)).Enqueue(ctx, intents.EnqueueParams{
			MerchantID: tid.UUID(), Provider: pspRail, PspID: psp, IntentType: TypeInvoiceCollection,
			CustomerID: &custID, InvoiceID: &invID, PaymentMethodID: &methodID, Amount: &amount, Currency: invoice.Currency,
			Payload: intents.InvoiceCollectionPayload{
				InvoiceCaptchaSubjects: intents.InvoiceCaptchaSubjects(ctx),
				InvoiceID:              invoiceID, CustomerID: customer.UUID(), PaymentID: paymentID, PaymentMethodID: method.ID, Initiator: opts.initiator,
				Rail: pspRail, Instrument: instrument,
				CustodianBinding: custody,
				Currency:         invoice.Currency, Amount: due, AmountMinor: amountMinor,
				ProviderCustomerRef: providerCustomerRef,
				// The provider's description names the invoice as the invoice it
				// renders; recovery finds a collection's sale by it.
				Description: fmt.Sprintf("invoice %s", invoiceID),
			},
			// A customer's own payment runs in its request; a scheduled one in
			// its operation's job.
			IdempotencyKey: key, NextAttemptAt: now, Origin: opts.origin, OriginReason: opts.originReason, Inline: opts.manual,
			FailoverGroupID: next.failoverGroupID, FailoverHop: 0,
			Actor: func() string {
				if opts.initiator == charge.InitiatorCustomer {
					return customer.UUID().String()
				}
				return ""
			}(),
		})
		if err != nil {
			return fmt.Errorf("enqueue invoice collection: %w", err)
		}
		if intent.Status == intents.StatusDiscarded {
			return nil
		}
		canonical, err := intents.DecodeInvoiceCollectionPayload(intent)
		if err != nil {
			return err
		}
		if canonical.InvoiceID != invoiceID || canonical.CustomerID != customer.UUID() || canonical.PaymentMethodID != method.ID || canonical.Initiator != opts.initiator {
			return ErrCollectionIdempotencyConflict
		}
		if canonical.PaymentID != paymentID {
			intentID, replayed = intent.ID, true
			return nil
		}
		intentID = intent.ID
		return nil
	})
	if err != nil {
		return uuid.Nil, false, err
	}
	if !replayed && intentID != uuid.Nil {
		rememberActionProbeToken(intentID, admittedProbeToken)
		if len(admittedSkipped) > 0 {
			recordFailoverSkippedEvidence(ctx, s.deps.db, intentID, admittedSkipped)
		}
	}
	return intentID, replayed, nil
}

// usageChargeKind is what a collection of a usage invoice does.
type usageChargeKind int

const (
	// usageChargeNone: the invoice is not eligible now.
	usageChargeNone usageChargeKind = iota
	// usageChargeCard charges its card.
	usageChargeCard
	// usageChargeAgreementStop stops collection: the card's agreement does
	// not cover it.
	usageChargeAgreementStop
	// usageChargeNoCard waits: no card can pay it.
	usageChargeNoCard
	// usageChargePolicySpent ends the case: the current policy allows no
	// more retries.
	usageChargePolicySpent
	// usageChargeObserved books a payment the provider already took.
	usageChargeObserved
)

// usageCharge is one collection of a usage invoice, frozen.
type usageCharge struct {
	kind                usageChargeKind
	method              *gen.BillingPaymentMethod
	psp                 uuid.UUID
	rail                string
	custody             custodians.FrozenBinding
	instrument          payments.FrozenInstrument
	due                 int64
	amountMinor         moneyutil.Cents
	providerCustomerRef string
	receipt             ObservedNMIUsageReceipt
	failoverGroupID     *uuid.UUID
	probeToken          uint64
	skipped             []failoverSkippedPSP
}

// usageCharge decides one collection of invoice, locked in q's transaction,
// at now, and writes nothing: whether it is eligible, the card that pays it
// and the PSP it goes through, or why none does.
func (s *Collector) usageCharge(ctx context.Context, q *gen.Queries, merchantID, customerID uuid.UUID, invoice gen.BillingInvoice, opts usageCollectionEnqueue, now time.Time) (usageCharge, error) {
	eligible := scheduledUsageCollectionEligible(invoice, now)
	if opts.manual {
		eligible = opts.initiator == charge.InitiatorCustomer && usage.Due(invoice) > 0 &&
			invoice.PaymentStatus != string(billing.PaymentIntentProcessing) &&
			(invoice.Status == string(billing.InvoiceOpen) || invoice.Status == string(billing.InvoiceUncollectible))
	}
	if !eligible {
		return usageCharge{}, nil
	}
	// A scheduled retry on a case the merchant's current, lowered policy
	// already spends ends it, uncharged.
	if c, ok := collection.CaseOf(invoice); ok && !opts.manual && c.Declines > 0 {
		policy, err := subscriptions.DunningPolicy(ctx, s.deps.db)
		if err != nil {
			return usageCharge{}, err
		}
		if spent, err := c.Spent(policy); err == nil && spent {
			return usageCharge{kind: usageChargePolicySpent}, nil
		}
	}
	method, err := s.collectionMethodFor(ctx, q, merchantID, customerID, invoice.Currency, opts)
	if errors.Is(err, payments.ErrAgreementRequired) && !opts.manual {
		return usageCharge{kind: usageChargeAgreementStop}, nil
	}
	if !opts.manual && (err == nil && method == nil || errors.Is(err, ErrDefaultPaymentMethodInvalid)) {
		return usageCharge{kind: usageChargeNoCard}, nil
	}
	if err != nil || method == nil {
		return usageCharge{}, err
	}
	// The account the charge goes through: the card's own PSP, or the primary
	// reachable PSP on its neutral vault (with optional failover pre-dispatch
	// circuit-breaker skip).
	psp, pspRail, instrument, failoverGroupID, probeToken, skipped, err := s.selectUsageCollectionTarget(ctx, q, merchantID, customerID, invoice, *method, opts)
	if err != nil {
		return usageCharge{}, fmt.Errorf("route invoice %s collection: %w", invoice.ID, err)
	}
	if invoice.Origin == string(billing.InvoiceOriginUsage) {
		receipt, found, err := s.findObservedUsagePayment(ctx, q, merchantID, invoice.ID, psp)
		if err != nil {
			return usageCharge{}, err
		}
		if found {
			return usageCharge{kind: usageChargeObserved, method: method, psp: psp, rail: pspRail, receipt: receipt}, nil
		}
	}
	custody, err := payments.FreezeCustodianBinding(ctx, s.custodiansRegistry(), q, payments.CustodyOf(s.deps.db), *method, psp, s.deps.hyperSwitchDeploymentURL())
	if err != nil {
		return usageCharge{}, err
	}
	due := collectible(invoice)
	toMinor := moneyutil.NativeToRailMinor
	if invoice.Origin != string(billing.InvoiceOriginUsage) {
		// A merchant invoice is charged its total exactly; no rounding credit.
		toMinor = moneyutil.NativeToRailMinorExact
	}
	amountMinor, err := toMinor(invoice.Currency, due)
	if err != nil {
		return usageCharge{}, fmt.Errorf("invoice %s amount is not representable on rail %s: %w", invoice.ID, pspRail, err)
	}
	providerCustomerRef := ""
	if pspRail == "stripe" && !instrument.Proxied() {
		providerCustomerRef, err = q.GetPSPCustomerRef(ctx, gen.GetPSPCustomerRefParams{MerchantID: merchantID, CustomerID: customerID, PspID: psp})
		if err != nil {
			return usageCharge{}, fmt.Errorf("freeze Stripe customer on accepted account: %w", err)
		}
		if strings.TrimSpace(providerCustomerRef) == "" {
			return usageCharge{}, errors.New("Stripe collection customer mapping is empty")
		}
	}
	if _, err := moneyutil.RailMinorToNative(invoice.Currency, amountMinor); err != nil {
		return usageCharge{}, fmt.Errorf("invoice %s rounded charge is not representable: %w", invoice.ID, err)
	}
	return usageCharge{
		kind: usageChargeCard, method: method, psp: psp, rail: pspRail, custody: custody, instrument: instrument,
		due: due, amountMinor: amountMinor, providerCustomerRef: providerCustomerRef,
		failoverGroupID: failoverGroupID, probeToken: probeToken, skipped: skipped,
	}, nil
}

// collectionMethodFor resolves the customer-owned saved method the collection
// charges: the explicitly bound one (a retry or the customer's payment) or
// the customer's default card, which a non-fiat currency has none of and a
// revoked collection gives the merchant none of. The account that vaulted
// the instrument takes the money. The row is read under
// a shared lock so the instrument the operation freezes cannot be remapped
// before it commits; a read (opts.read) takes none.
func (s *Collector) collectionMethodFor(ctx context.Context, q *gen.Queries, merchantID, customerID uuid.UUID, currency string, opts usageCollectionEnqueue) (*gen.BillingPaymentMethod, error) {
	id := opts.paymentMethodID
	if id == nil {
		c, err := ledger.ReadCustomerCollection(ctx, q, merchantID, customerID)
		if err != nil {
			return nil, fmt.Errorf("load collection settings: %w", err)
		}
		// Revocation alone stops the merchant, whatever mandate a racing
		// settlement left.
		if cardCurrency(currency) && !(c.Revoked && opts.initiator != charge.InitiatorCustomer) {
			id = c.Card
		}
		if id == nil {
			if opts.manual {
				return nil, ErrDefaultPaymentMethodRequired
			}
			return nil, nil
		}
	}
	var method gen.BillingPaymentMethod
	var err error
	if opts.read {
		method, err = q.GetPaymentMethodByID(ctx, gen.GetPaymentMethodByIDParams{MerchantID: merchantID, ID: *id})
	} else {
		method, err = q.GetPaymentMethodForShare(ctx, gen.GetPaymentMethodForShareParams{MerchantID: merchantID, ID: *id})
	}
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, ErrDefaultPaymentMethodInvalid
		}
		return nil, fmt.Errorf("load collection payment method: %w", err)
	}
	if method.MerchantID != merchantID || method.CustomerID != customerID || !payments.Chargeable(method) {
		return nil, ErrDefaultPaymentMethodInvalid
	}
	if descriptor, ok := rails.Lookup(models.Rail(method.Rail)); !ok || !descriptor.SupportsChargeSavedMethod {
		return nil, ErrDefaultPaymentMethodInvalid
	}
	if opts.initiator == charge.InitiatorCustomer {
		custDesc, ok := custodians.DescriptorOf(method.Custodian)
		if !ok || !custDesc.SupportsCustomerInitiatedCollection || !custDesc.SupportsRail(models.Rail(method.Rail)) {
			return nil, ErrCustomerPaymentUnsupported
		}
	}
	if opts.initiator == charge.InitiatorMerchant {
		if err := requireCollectionAgreement(ctx, q, payments.CustodyOf(s.deps.db), method, opts.read); err != nil {
			if opts.manual && errors.Is(err, payments.ErrAgreementRequired) {
				return nil, fmt.Errorf("%w: %w", ErrDefaultPaymentMethodInvalid, err)
			}
			return nil, err
		}
	}
	return &method, nil
}

// requireCollectionAgreement refuses a merchant-initiated collection on a
// card without the customer's active unscheduled mandate on it, on one of the
// accounts that can charge it: never given, or waiting for consent after the
// card was reissued under another brand.
func requireCollectionAgreement(ctx context.Context, q *gen.Queries, custody *merchants.Service, method gen.BillingPaymentMethod, read bool) error {
	cands, err := payments.RoutePSPCandidates(ctx, custody, method)
	if err != nil {
		return err
	}
	if len(cands) == 1 {
		if read {
			_, err = payments.ReadMandateForCollection(ctx, q, method.MerchantID, method.CustomerID, method.ID, cands[0])
		} else {
			_, err = payments.MandateForCollection(ctx, q, method.MerchantID, method.CustomerID, method.ID, cands[0])
		}
		return err
	}
	// Multi-PSP neutral vault: accept if the live unscheduled mandate belongs
	// to any reachable PSP on this neutral vault.
	var lastErr error
	for _, psp := range cands {
		if read {
			_, err = payments.ReadMandateForCollection(ctx, q, method.MerchantID, method.CustomerID, method.ID, psp)
		} else {
			_, err = payments.MandateForCollection(ctx, q, method.MerchantID, method.CustomerID, method.ID, psp)
		}
		if err == nil {
			return nil
		}
		lastErr = err
	}
	return lastErr
}

func (s *Collector) selectUsageCollectionTarget(
	ctx context.Context,
	q *gen.Queries,
	merchantID, customerID uuid.UUID,
	invoice gen.BillingInvoice,
	method gen.BillingPaymentMethod,
	opts usageCollectionEnqueue,
) (uuid.UUID, string, payments.FrozenInstrument, *uuid.UUID, uint64, []failoverSkippedPSP, error) {
	custody := payments.CustodyOf(s.deps.db)
	cands, err := payments.RoutePSPCandidates(ctx, custody, method)
	if err != nil {
		return uuid.Nil, "", payments.FrozenInstrument{}, nil, 0, nil, err
	}

	primaryPSP := cands[0]
	if opts.initiator == charge.InitiatorMerchant && len(cands) > 1 {
		for _, candidate := range cands {
			if _, merr := payments.MandateForCollection(ctx, q, merchantID, customerID, method.ID, candidate); merr == nil {
				primaryPSP = candidate
				break
			}
		}
	}

	primaryRail := normalizeRail(method.Rail)
	primaryKey := ""
	if custody != nil {
		if sc, found, serr := custody.PSPScopeByID(ctx, billing.MerchantID(merchantID), primaryPSP); serr == nil && found {
			primaryKey = sc.Key
			if sc.Rail != "" {
				primaryRail = normalizeRail(sc.Rail)
			}
		}
	}

	instrument, err := collectionInstrument(ctx, q, method, primaryPSP, opts.initiator)
	if err != nil {
		return uuid.Nil, "", payments.FrozenInstrument{}, nil, 0, nil, err
	}

	// Only neutral-vaulted cards participate in cascading failover.
	if method.PspID != nil {
		return primaryPSP, primaryRail, instrument, nil, 0, nil, nil
	}
	fc := loadPaymentFailoverConfig(ctx, s.deps.db)
	failoverEligible := fc != nil && fc.Enabled && (opts.initiator == charge.InitiatorCustomer || fc.AllowMIT)
	if !failoverEligible {
		return primaryPSP, primaryRail, instrument, nil, 0, nil, nil
	}

	gid := uuidutil.NewV7()
	groupID := &gid
	primaryRes, primarySkip := filterHealthyPSPCandidates(ctx, merchantID, []psphealth.Candidate{
		{PSPID: primaryPSP, Key: primaryKey, Rail: primaryRail},
	}, s.deps.breaker, merchantconfig.BreakerConfigOf(fc), s.deps.pspDisarmed)
	if len(primaryRes.Healthy) == 1 && !primaryRes.AllOpenFailSafe {
		return primaryPSP, primaryRail, instrument, groupID, primaryRes.Healthy[0].ProbeToken, nil, nil
	}
	if len(primaryRes.Healthy) == 1 && primaryRes.Healthy[0].ProbeToken != 0 && s.deps.breaker != nil {
		s.deps.breaker.ReleaseProbe(merchantID, primaryRes.Healthy[0].PSPID, primaryRes.Healthy[0].ProbeToken)
	}

	ri := RoutingInput{Mode: models.PurchaseOneOff, Price: &models.Price{Currency: invoice.Currency}}
	exclude := map[uuid.UUID]bool{primaryPSP: true}
	var backups []mitFailoverCandidate
	var extraSkip []failoverSkippedPSP
	if opts.initiator == charge.InitiatorMerchant {
		backups, extraSkip, err = resolveMITFailoverCandidates(ctx, s.deps.db, custody, s.deps.breaker, s.deps.pspDisarmed, fc, method, instrument.Mandate, charge.AgreementUnscheduled, ri, exclude)
	} else {
		backups, extraSkip, err = resolveCITInvoiceFailoverCandidates(ctx, s.deps.db, custody, s.deps.breaker, s.deps.pspDisarmed, fc, method, ri, exclude)
	}
	if err != nil || len(backups) == 0 {
		return primaryPSP, primaryRail, instrument, groupID, 0, primarySkip, nil
	}
	for i := 1; i < len(backups); i++ {
		if backups[i].ProbeToken != 0 && s.deps.breaker != nil {
			s.deps.breaker.ReleaseProbe(merchantID, backups[i].PSPID, backups[i].ProbeToken)
		}
	}
	chosen := backups[0]
	backupInst := payments.FreezeInstrument(method, chosen.PSPID)
	if opts.initiator == charge.InitiatorMerchant {
		backupInst.Mandate = chosen.Mandate
		if chosen.NetworkTransactionID != "" {
			backupInst.NetworkTransactionID = chosen.NetworkTransactionID
		}
	} else {
		backupInst.Mandate, _ = payments.CitableMandate(ctx, q, merchantID, customerID, method.ID, chosen.PSPID, chosen.Rail, charge.AgreementCardOnFile)
	}
	if len(primarySkip) == 0 {
		primarySkip = []failoverSkippedPSP{{Key: primaryKey, PSPID: primaryPSP.String(), Rail: primaryRail, Reason: string(psphealth.SkipReasonCircuitOpen)}}
	}
	return chosen.PSPID, normalizeRail(chosen.Rail), backupInst, groupID, chosen.ProbeToken, append(primarySkip, extraSkip...), nil
}

// stopCollectionForAgreement stops collecting a usage invoice whose collection
// card carries no agreement for a merchant-initiated charge, and asks the
// customer to act. Designating a card resumes it.
func stopCollectionForAgreement(ctx context.Context, d *db.DB, invoice gen.BillingInvoice, now time.Time) error {
	failure := billing.PaymentFailure{Reason: payments.AgreementRequiredCode, Message: payments.ErrAgreementRequired.Error()}
	if err := usage.StopCollection(ctx, d.Gen(ctx), invoice.MerchantID, invoice.ID, failure, now); err != nil {
		return err
	}
	action := collection.Decision{Outcome: collection.AwaitMethod, Action: decline.FixPaymentMethod}
	// No attempt or decline names this stop: once stopped, the invoice is not
	// stopped again until a card resumes it.
	return queueCollectionOutcome(ctx, d, uuidutil.NewV7(), invoice, action, payments.AgreementRequiredCode, now)
}

// endSpentCollection ends a case the merchant's lowered policy spends, at its
// due retry, and tells the customer collection stopped, as a spent schedule
// after a decline is: a usage invoice is uncollectible, a merchant invoice
// stays open, charged no more.
func endSpentCollection(ctx context.Context, d *db.DB, invoice gen.BillingInvoice, now time.Time) error {
	c, _ := collection.CaseOf(invoice)
	if invoice.Origin == string(billing.InvoiceOriginUsage) {
		ended, err := usage.MarkUncollectible(ctx, d, invoice, now)
		if err != nil || !ended {
			return err
		}
	} else {
		spent := c
		spent.Close()
		if _, err := d.Gen(ctx).SaveDunningCase(ctx, spent.Save(invoice.MerchantID, now)); err != nil {
			return err
		}
	}
	spent := collection.Decision{Outcome: collection.Exhausted, Action: decline.Retry, Case: c}
	return queueCollectionOutcome(ctx, d, uuidutil.ChildV7(invoice.ID, fmt.Sprintf("policy_spent:%d", c.Declines)), invoice, spent, "schedule_exhausted", now)
}

// collectionInstrument freezes a collection's card and the mandate it cites:
// a merchant-initiated collection runs under the customer's active
// unscheduled mandate; a customer-present payment cites the card's
// unscheduled lineage, or stores it.
func collectionInstrument(ctx context.Context, q *gen.Queries, method gen.BillingPaymentMethod, psp uuid.UUID, initiator charge.Initiator) (payments.FrozenInstrument, error) {
	instrument := payments.FreezeInstrument(method, psp)
	var err error
	if initiator == charge.InitiatorMerchant {
		instrument.Mandate, err = payments.MandateForCollection(ctx, q, method.MerchantID, method.CustomerID, method.ID, psp)
		return instrument, err
	}
	instrument.Mandate, err = payments.CitableMandate(ctx, q, method.MerchantID, method.CustomerID, method.ID, psp, method.Rail, charge.AgreementCardOnFile)
	return instrument, err
}

// findLiveInvoiceCollection returns any unresolved invoice_collection action
// for invoiceID regardless of origin (system or user).
func findLiveInvoiceCollection(ctx context.Context, q *gen.Queries, merchantID, invoiceID uuid.UUID) (gen.BillingAction, bool, error) {
	after := uuid.Nil
	intentType := TypeInvoiceCollection
	const pageSize = 200
	for {
		rows, err := q.ListPendingActions(ctx, gen.ListPendingActionsParams{
			MerchantID: merchantID,
			IntentType: &intentType,
			AfterID:    after,
			RowLimit:   pageSize,
		})
		if err != nil {
			return gen.BillingAction{}, false, fmt.Errorf("check live invoice collections: %w", err)
		}
		for _, row := range rows {
			if row.InvoiceID != nil && *row.InvoiceID == invoiceID {
				return row, true, nil
			}
		}
		if len(rows) < pageSize {
			break
		}
		after = rows[len(rows)-1].ID
	}
	return gen.BillingAction{}, false, nil
}
