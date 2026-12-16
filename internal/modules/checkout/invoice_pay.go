package checkout

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/catalog"
	"github.com/open-rails/openrails/internal/billingauth"
	"github.com/open-rails/openrails/internal/cardguard"
	"github.com/open-rails/openrails/internal/config"
	"github.com/open-rails/openrails/internal/custodians"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/decline"
	"github.com/open-rails/openrails/internal/failpoint"
	"github.com/open-rails/openrails/internal/intents"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/modules/invoices"
	"github.com/open-rails/openrails/internal/modules/merchantconfig"
	"github.com/open-rails/openrails/internal/modules/payments"
	"github.com/open-rails/openrails/internal/modules/payments/charge"
	"github.com/open-rails/openrails/internal/rails"
	"github.com/open-rails/openrails/internal/shared/apperr"
	"github.com/open-rails/openrails/internal/shared/moneyutil"
	"github.com/open-rails/openrails/internal/shared/normalize"
	"github.com/open-rails/openrails/internal/shared/uuidutil"
)

// Invoices and checkout sessions are paid by collections. A card collection is
// the sale operation itself: its admission, submission fence, receipt and
// verification, settling the payable's own lines.

// collectionTTL bounds a page collection; a session's expiry bounds it too.
const collectionTTL = 24 * time.Hour

// cardSaleAttendance is how long a background worker waits before picking up a
// direct-card sale so the originating request carrying the card executes first.
const cardSaleAttendance = time.Minute

// InvoiceOption is one PSP that can take every line of an invoice. Hosted: the
// invoice can be paid on the PSP's own page (Stripe Checkout for one-time
// lines, a CCBill FlexForm for one subscription). Custodian is the kind of
// the third party holding the cards the PSP charges, CustodianID its
// account; "" when the PSP holds its own.
type InvoiceOption struct {
	PSPID                 uuid.UUID
	PSPKey                string
	Rail                  string
	Hosted                bool
	Custodian             string
	CustodianID           *uuid.UUID
	SavedPaymentMethodIDs []uuid.UUID
	// PriceID is the product's CCBill provider price whose FlexForm sells an
	// invoice's one line of ours on the same terms; nil for the line's own.
	PriceID uuid.UUID
}

// Solana reports a Solana Pay option.
func (o InvoiceOption) Solana() bool { return models.Rail(o.Rail) == models.RailSolana }

// Accepts is how the option is paid: saved_card, new_card and on a hosted
// page redirect; or solana_pay. A Basis Theory PSP takes the card its
// Elements collected.
func (o InvoiceOption) Accepts() []string {
	custDesc, _ := custodians.DescriptorOf(o.Custodian)
	switch {
	case o.Solana():
		return []string{"solana_pay"}
	case models.Rail(o.Rail) == models.RailCCBill:
		return []string{"redirect"}
	case custDesc.CaptureMode == custodians.CaptureTokenIntent:
		if len(o.SavedPaymentMethodIDs) > 0 {
			return []string{"new_card", "saved_card"}
		}
		return []string{"new_card"}
	case o.Hosted:
		return []string{"saved_card", "new_card", "redirect"}
	}
	return []string{"saved_card", "new_card"}
}

// InvoiceOptions are the PSPs that sell every line: a card on NMI or Stripe,
// every recurring line an engine-owned subscription; a Solana wallet, for
// one-time lines or the one line of a price with a Solana plan; or a CCBill
// FlexForm, for the one line of a recurring price. A Basis Theory
// custodian's PSP sells one-time lines.
func (s *Collector) InvoiceOptions(ctx context.Context, prices []*models.Price, products []*models.Product) ([]InvoiceOption, error) {
	if len(prices) == 0 || len(prices) != len(products) {
		return []InvoiceOption{}, nil
	}
	// Routing reads each price's PSP links, which a quote's rows lack.
	linked := make([]*models.Price, len(prices))
	for i, price := range prices {
		copied := *price
		linked[i] = &copied
	}
	if err := s.deps.db.LoadPricePSPBindings(ctx, linked, nil); err != nil {
		return nil, err
	}
	var out []InvoiceOption
	for i, price := range linked {
		decision, err := s.Route(ctx, RoutingInput{Price: price, Product: products[i], Mode: purchaseModeForRail(price, "")})
		if err != nil && !errors.Is(err, ErrNoRoutableProcessor) {
			return nil, err
		}
		var line []InvoiceOption
		for _, c := range decision.Candidates {
			rail := models.Rail(c.Rail)
			if products[i].CreditGrant != nil && price.IsRecurring() && !rails.SupportsRecurringCreditGrant(rail) {
				continue // recurring credit is delivered by the engine's renewal invoice
			}
			if c.Skip != "" || c.PSPID == uuid.Nil || (rail != models.RailNMI && rail != models.RailStripe && rail != models.RailSolana && rail != models.RailCCBill) {
				continue
			}
			// A recurring Solana checkout subscribes an invoice of its one line
			// (lazily minting or reusing a Plan PDA at subscribe time); so does
			// a CCBill FlexForm, which sells nothing else.
			plan := rail == models.RailSolana && len(linked) == 1 && price.IsRecurring()
			form := rail == models.RailCCBill && len(linked) == 1 && price.IsRecurring()
			if rail == models.RailCCBill && !form {
				continue
			}
			if price.IsRecurring() && !plan && !form && (rail == models.RailSolana || rails.NewSubscriptionFor(rail) != rails.NewSubscriptionEngine) {
				continue
			}
			if i == 0 || containsOption(out, c.PSPID) {
				line = append(line, InvoiceOption{PSPID: c.PSPID, PSPKey: c.Selector, Rail: c.Rail})
			}
		}
		out = line
	}
	if len(linked) == 1 && products[0].CreditGrant == nil {
		stand, err := s.ccbillStandIns(ctx, linked[0], products[0])
		if err != nil {
			return nil, err
		}
		out = append(out, stand...)
	}
	oneTime := true
	for _, price := range prices {
		oneTime = oneTime && !price.IsRecurring()
	}
	options := []InvoiceOption{}
	for _, o := range out {
		if models.Rail(o.Rail) == models.RailNMI || models.Rail(o.Rail) == models.RailStripe {
			var err error
			if o.Custodian, o.CustodianID, err = s.custodyOf(ctx, o); err != nil {
				return nil, err
			}
		}
		stripeNeutral := models.Rail(o.Rail) == models.RailStripe && o.Custodian != "" && !models.PSPVault(o.Custodian)
		o.Hosted = oneTime && models.Rail(o.Rail) == models.RailStripe && !stripeNeutral || models.Rail(o.Rail) == models.RailCCBill
		options = append(options, o)
	}
	return options, nil
}

// ccbillStandIns are the CCBill options for an invoice's one recurring line of
// ours: the product's live CCBill provider prices on the same terms, each sold
// on its own FlexForm. Ours never sell through CCBill; its prices do.
func (s *Collector) ccbillStandIns(ctx context.Context, price *models.Price, product *models.Product) ([]InvoiceOption, error) {
	if price.ProviderOwned || !price.SellsVia(catalog.SellViaCard) || !price.IsRecurring() || s.deps.prices == nil || product == nil {
		return nil, nil
	}
	candidates, err := s.deps.prices.GetActiveByProductID(ctx, product.ID)
	if err != nil {
		return nil, err
	}
	var out []InvoiceOption
	for _, candidate := range candidates {
		_, link, ok := candidate.ProviderLink()
		if !ok || link[models.RailKeyRail] != string(models.RailCCBill) || !sameSaleTerms(price, candidate) {
			continue
		}
		decision, err := s.Route(ctx, RoutingInput{Price: candidate, Product: product, Mode: models.PurchaseSubscription})
		if err != nil && !errors.Is(err, ErrNoRoutableProcessor) {
			return nil, err
		}
		for _, c := range decision.Candidates {
			if c.Skip == "" && c.PSPID != uuid.Nil && models.Rail(c.Rail) == models.RailCCBill && !containsOption(out, c.PSPID) {
				out = append(out, InvoiceOption{PSPID: c.PSPID, PSPKey: c.Selector, Rail: c.Rail, PriceID: candidate.ID})
			}
		}
	}
	return out, nil
}

// sameSaleTerms reports two prices a customer pays and is granted alike.
func sameSaleTerms(a, b *models.Price) bool {
	eq := func(x, y *int) bool { return x == nil && y == nil || x != nil && y != nil && *x == *y }
	return a.Amount == b.Amount && a.Currency == b.Currency && eq(a.BillingIntervalHours, b.BillingIntervalHours) && eq(a.BillingIntervalMonths, b.BillingIntervalMonths) && eq(a.AccessDurationHours, saleAccessHours(b)) &&
		a.Quantity == nil && b.Quantity == nil
}

// A CCBill default is its declared fixed service interval. Calendar providers
// never stand in for our prices; only equal accepted card-sale terms can.
func saleAccessHours(p *models.Price) *int {
	if p.ProviderAccessDefault {
		return p.BillingIntervalHours
	}
	return p.AccessDurationHours
}

// OptionFilter describes adjustments on an invoice or checkout quote that may
// restrict which fixed-price payment rails can collect it.
type OptionFilter struct {
	Discounted    bool
	Shipping      bool
	Taxed         bool
	Credited      bool
	ZeroRecurring bool
}

// FilterInvoiceOptions removes provider options that cannot collect the
// adjusted total: $0 first-cycle recurring checkouts keep only direct card
// rails (NMI/Stripe with Hosted disabled); CCBill FlexForms cannot collect
// discounted, shipped, taxed, or credited totals; recurring Solana
// subscriptions support exclusive tax via lazy on-chain Plan PDAs keyed by the
// taxed recurring total, while still excluding one-off shipping, credits, and
// discounts.
func FilterInvoiceOptions(options []InvoiceOption, filter OptionFilter, prices []*models.Price) []InvoiceOption {
	if filter.ZeroRecurring {
		filtered := make([]InvoiceOption, 0, len(options))
		for _, o := range options {
			rail := models.Rail(o.Rail)
			if rail != models.RailNMI && rail != models.RailStripe {
				continue
			}
			o.Hosted = false
			filtered = append(filtered, o)
		}
		return filtered
	}
	ccbillDrop := filter.Discounted || filter.Shipping || filter.Taxed || filter.Credited
	solanaDrop := filter.Discounted || filter.Shipping || filter.Credited
	if !ccbillDrop && !solanaDrop {
		return options
	}
	recurring := false
	for _, p := range prices {
		if p != nil && p.IsRecurring() {
			recurring = true
			break
		}
	}
	filtered := make([]InvoiceOption, 0, len(options))
	for _, o := range options {
		rail := models.Rail(o.Rail)
		if rail == models.RailCCBill && ccbillDrop {
			continue
		}
		if rail == models.RailSolana && recurring && solanaDrop {
			continue
		}
		filtered = append(filtered, o)
	}
	return filtered
}

// FilterDiscountedOptions removes fixed-amount provider options (CCBill
// FlexForm and recurring Solana plans) that cannot collect a discounted or
// variable-shipping total.
func FilterDiscountedOptions(options []InvoiceOption, discounted bool, prices []*models.Price) []InvoiceOption {
	return FilterInvoiceOptions(options, OptionFilter{Discounted: discounted}, prices)
}

// CustomerInvoiceOptions adds saved platform cards with active reuse consent on
// an offered NMI account. Changing custody for new cards does not move these cards.
func (s *Collector) CustomerInvoiceOptions(ctx context.Context, customer uuid.UUID, prices []*models.Price, products []*models.Product) ([]InvoiceOption, error) {
	options, err := s.InvoiceOptions(ctx, prices, products)
	if err != nil || customer == uuid.Nil {
		return options, err
	}
	if !slices.ContainsFunc(options, func(o InvoiceOption) bool {
		return o.Rail == string(models.RailNMI) || o.Rail == string(models.RailStripe)
	}) {
		return options, nil
	}
	mid, err := merchant.Require(ctx)
	if err != nil {
		return nil, err
	}
	q := s.deps.db.Gen(ctx)
	methods, err := q.ListPaymentMethodsByCustomer(ctx, gen.ListPaymentMethodsByCustomerParams{MerchantID: mid.UUID(), CustomerID: customer})
	if err != nil {
		return nil, err
	}
	var ids []uuid.UUID
	for _, method := range methods {
		if desc, ok := custodians.DescriptorOf(method.Custodian); ok && desc.CaptureMode == custodians.CaptureTokenIntent && (method.Rail == string(models.RailNMI) || method.Rail == string(models.RailStripe)) && payments.Chargeable(method) && method.RailMethodRef != nil && *method.RailMethodRef != "" {
			ids = append(ids, method.ID)
		}
	}
	if len(ids) == 0 {
		return options, nil
	}
	agreements, err := q.ListLiveMandatesOfPaymentMethods(ctx, gen.ListLiveMandatesOfPaymentMethodsParams{MerchantID: mid.UUID(), CustomerID: customer, PaymentMethodIds: ids})
	if err != nil {
		return nil, err
	}
	reuse := []string{string(charge.AgreementCardOnFile)}
	for _, agreement := range agreements {
		for i := range options {
			if (options[i].Rail == string(models.RailNMI) || options[i].Rail == string(models.RailStripe)) && payments.MandateCites(agreement, options[i].PSPID, reuse) {
				options[i].SavedPaymentMethodIDs = append(options[i].SavedPaymentMethodIDs, *agreement.PaymentMethodID)
			}
		}
	}
	return options, nil
}

// FailedAttempts counts an invoice's failed collections by PSP.
func (s *Collector) FailedAttempts(ctx context.Context, invoice uuid.UUID) (map[uuid.UUID]int, error) {
	mid, err := merchant.Require(ctx)
	if err != nil {
		return nil, err
	}
	rows, err := s.deps.db.Gen(ctx).CountInvoiceFailedCollectionsByPSP(ctx, gen.CountInvoiceFailedCollectionsByPSPParams{MerchantID: mid.UUID(), InvoiceID: invoice})
	if err != nil {
		return nil, err
	}
	out := make(map[uuid.UUID]int, len(rows))
	for _, row := range rows {
		out[row.PspID] = int(row.Failed)
	}
	return out, nil
}

// CheckoutFailedAttempts counts a checkout session's failed collections by PSP.
func (s *Collector) CheckoutFailedAttempts(ctx context.Context, session uuid.UUID) (map[uuid.UUID]int, error) {
	mid, err := merchant.Require(ctx)
	if err != nil {
		return nil, err
	}
	rows, err := s.deps.db.Gen(ctx).CountCheckoutSessionFailedCollectionsByPSP(ctx, gen.CountCheckoutSessionFailedCollectionsByPSPParams{MerchantID: mid.UUID(), CheckoutSessionID: session})
	if err != nil {
		return nil, err
	}
	out := make(map[uuid.UUID]int, len(rows))
	for _, row := range rows {
		out[row.PspID] = int(row.Failed)
	}
	return out, nil
}

// custodyOf is who holds the cards an NMI option's PSP charges.
func (s *Collector) custodyOf(ctx context.Context, o InvoiceOption) (string, *uuid.UUID, error) {
	mid, err := merchant.Require(ctx)
	if err != nil {
		return "", nil, err
	}
	target, err := s.resolveRailTargetForPSP(ctx, o.Rail, o.PSPID)
	if err != nil {
		return "", nil, err
	}
	if target.Scope == nil || target.Scope.CustodianID == nil {
		return "", nil, nil
	}
	custodian, err := s.deps.db.Gen(ctx).GetCustodian(ctx, gen.GetCustodianParams{MerchantID: mid.UUID(), ID: *target.Scope.CustodianID})
	if err != nil {
		return "", nil, err
	}
	return custodian.Kind, target.Scope.CustodianID, nil
}

func containsOption(options []InvoiceOption, psp uuid.UUID) bool {
	for _, o := range options {
		if o.PSPID == psp {
			return true
		}
	}
	return false
}

// InvoicePayInput pays an invoice with a saved card (PaymentMethodID), a card
// just entered (Card) or a Solana wallet (Solana). Key is the request's
// scoped Idempotency-Key: one key is one attempt, forever.
type InvoicePayInput struct {
	Invoice         *invoices.Invoice
	PaymentMethodID uuid.UUID
	Card            *InvoiceCard
	Solana          *InvoiceSolana
	Hosted          *InvoiceHosted
	Key             string
	User            *CustomerIdentity
	// Identify fills User's verified email and username, which a provider's
	// own page (a CCBill FlexForm) names the customer by.
	Identify func(context.Context, *CustomerIdentity) error
	Prices   []*models.Price
	Products []*models.Product
	// KeepDefault: the card pays without becoming the customer's default.
	KeepDefault bool
}

// InvoiceCard is a card just entered in a PSP's own fields: its single-use
// token, the PSP whose fields made it (zero: the one option that takes new
// cards), its billing details and the customer's reuse choice.
type InvoiceCard struct {
	Token    string
	Card     *cardguard.Card
	PSPID    uuid.UUID
	Billing  *billing.BillingDetails
	Reusable *bool
}

// CheckDirectCardOption enforces that deployment pci_compliance is saq_d and
// option is a non-custodial PSP on a rail that supports direct-card submission.
func (s *Collector) CheckDirectCardOption(option InvoiceOption) error {
	var cfg *billing.Config
	if s != nil && s.deps != nil {
		cfg = s.deps.effectiveConfig()
	}
	if !config.DirectCardEnabled(cfg) {
		return payments.ErrDirectCardNotEnabled
	}
	if !rails.SupportsServerCardEntry(models.Rail(option.Rail)) || option.Custodian != "" {
		return apperr.Invalidf("direct card pass-through is not supported on this PSP").WithParam("payment.card")
	}
	return nil
}

// InvoiceCharge is what paying did: Failed when its attempt ended without
// moving money, Declined when the issuer declined it.
type InvoiceCharge struct{ Failed, Declined bool }

// ErrInvoicePSPRequired: more than one PSP takes new cards for the invoice.
var ErrInvoicePSPRequired = apperr.Invalidf("more than one PSP takes this payment for the invoice: name payment.psp_id").WithParam("payment.psp_id")

// TakesInvoices refuses while the merchant's provider writes are fenced or
// held: such a merchant takes no invoices.
func (s *Collector) TakesInvoices(ctx context.Context) error {
	return s.requireProviderWrites(ctx)
}

// CollectionID is the collection a request key makes on an invoice or
// checkout session: a replayed key finds it.
func CollectionID(merchantID, payableID uuid.UUID, key string) uuid.UUID {
	return uuidutil.DerivedV7(uuidutil.TimeOf(payableID), uuid.NameSpaceURL, "openrails:order-attempt:"+merchantID.String()+":"+payableID.String()+":"+key)
}

// PayInvoice starts (or, for the same key, resumes) one attempt on the invoice
// and runs its charge inline. The invoice reflects the outcome: complete, open
// with last_payment_error, awaiting the customer's action, or processing. A
// new card is charged and saved in one provider request.
func (s *Collector) PayInvoice(ctx context.Context, in InvoicePayInput) (InvoiceCharge, error) {
	payments := 0
	for _, named := range []bool{in.PaymentMethodID != uuid.Nil, in.Card != nil, in.Solana != nil, in.Hosted != nil} {
		if named {
			payments++
		}
	}
	if in.Invoice == nil || in.User == nil || in.Key == "" || payments != 1 {
		return InvoiceCharge{}, errors.New("invoice payment needs its invoice, customer, key and one payment")
	}
	if in.Invoice.CollectionOwner != string(billing.InvoiceCollectionEngine) {
		return InvoiceCharge{}, invoices.ErrNotPayable
	}
	if err := s.requireEngineInvoice(ctx, in.Invoice); err != nil {
		return InvoiceCharge{}, err
	}
	switch {
	case in.Solana != nil:
		return s.payInvoiceSolana(ctx, in)
	case in.Hosted != nil:
		return s.payInvoiceHosted(ctx, in)
	}
	return s.payCardWithGuard(ctx, in, invoicePayable(in.Invoice))
}

func (s *Collector) payCardWithGuard(ctx context.Context, in InvoicePayInput, target payable) (InvoiceCharge, error) {
	if err := s.GuardCardAttempt(ctx, in.User, in.PaymentMethodID != uuid.Nil); err != nil {
		return InvoiceCharge{}, err
	}
	out, err := s.payCard(ctx, in, target)
	if out.Declined || err != nil && cardAttemptFailed(err) {
		s.NoteCardAttempt(ctx, in.User)
	}
	return out, err
}

// PayCheckout collects the frozen session through the same rail services as a
// bill. The attempt remains attached to the session when settlement issues
// the invoice.
func (s *Collector) PayCheckout(ctx context.Context, session *Session, in InvoicePayInput) (InvoiceCharge, error) {
	if session == nil || session.CustomerID == nil || in.User == nil || in.User.ID != session.CustomerID.String() || in.Key == "" {
		return InvoiceCharge{}, ErrCollectionValidation
	}
	target := checkoutPayable(session)
	switch {
	case in.Solana != nil:
		return s.paySolana(ctx, in, target)
	case in.Hosted != nil:
		return s.payHosted(ctx, in, target)
	case in.Card != nil || in.PaymentMethodID != uuid.Nil:
		return s.payCardWithGuard(ctx, in, target)
	default:
		return InvoiceCharge{}, invoices.ErrOptionMissing
	}
}

// requireEngineInvoice rechecks a cached read before entering a generic pay or
// confirm path, including an existing intent's replay. New attempt admission
// checks again in the transaction that binds that attempt.
func (s *Collector) requireEngineInvoice(ctx context.Context, invoice *invoices.Invoice) error {
	mid, err := merchant.Require(ctx)
	if err != nil {
		return err
	}
	return s.deps.db.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		current, err := s.deps.db.NewWithPgxTx(tx).Gen(ctx).LockInvoice(ctx, gen.LockInvoiceParams{MerchantID: mid.UUID(), ID: invoice.ID})
		if err != nil {
			return err
		}
		if current.CustomerID != invoice.CustomerID || current.CollectionOwner != string(billing.InvoiceCollectionEngine) {
			return invoices.ErrNotPayable
		}
		return nil
	})
}

// invoiceComplete reports whether the invoice is complete now.
func (s *Collector) invoiceComplete(ctx context.Context, id uuid.UUID) bool {
	mid, err := merchant.Require(ctx)
	if err != nil {
		return false
	}
	var current gen.BillingInvoice
	err = s.deps.db.RunInMerchantConn(ctx, func(ctx context.Context) error {
		current, err = s.deps.db.Gen(ctx).GetInvoice(ctx, gen.GetInvoiceParams{MerchantID: mid.UUID(), ID: id})
		return err
	})
	return err == nil && current.Status == string(billing.InvoicePaid)
}

// newCard is a card just entered, as the invoice's charge saves it.
type newCard struct {
	instrument  payments.FrozenInstrument
	token       string
	directCard  bool
	billing     *payments.NewCardBilling
	card        *models.Card
	fingerprint string
	reuse       bool
	// saved is the customer's own method for the card, when they saved it
	// before: the invoice charges that instead, presenting collected when a
	// custodian holds it.
	saved     uuid.UUID
	collected string
}

func (s *Collector) payCard(ctx context.Context, in InvoicePayInput, document payable) (InvoiceCharge, error) {
	if in.Card != nil {
		defer in.Card.Card.Zero()
		if in.Card.Card != nil && (s == nil || s.deps == nil || !config.DirectCardEnabled(s.deps.effectiveConfig())) {
			return InvoiceCharge{}, payments.ErrDirectCardNotEnabled
		}
	}
	if s == nil || s.deps == nil || s.deps.intents == nil || s.deps.invoices == nil {
		return InvoiceCharge{}, errors.New("invoice payment is unavailable")
	}
	if err := s.requireProviderWrites(ctx); err != nil {
		return InvoiceCharge{}, err
	}
	mid, err := merchant.Require(ctx)
	if err != nil {
		return InvoiceCharge{}, err
	}
	attemptID := CollectionID(mid.UUID(), document.id, in.Key)
	fingerprint := invoiceSaleFingerprint(document.id, in, in.Key)
	var invoiceID, sessionID uuid.UUID
	description := "Invoice " + document.publicID
	if document.session != nil {
		sessionID, description = document.id, "Checkout "+document.publicID
		fingerprint, err = checkoutCardFingerprint(document.id, in)
		if err != nil {
			return InvoiceCharge{}, err
		}
	} else {
		invoiceID = document.id
	}
	operationKey := NMISaleIdempotencyKey("order:" + attemptID.String())
	ownsHop := func(expectedID uuid.UUID) func(gen.BillingAction) error {
		return func(intent gen.BillingAction) error {
			p, err := payments.DecodeNMISalePayload(intent)
			if err != nil {
				return err
			}
			if intent.ID != expectedID || p.InvoiceID != invoiceID || p.CheckoutSessionID != sessionID || p.UserID != document.customer.String() || p.RequestFingerprint != fingerprint {
				return fmt.Errorf("%w: %w", ErrCollectionConflict, billing.ErrIdempotencyKeyReused)
			}
			return nil
		}
	}
	owns := ownsHop(attemptID)
	prior, err := intents.NewStore(s.deps.db).GetByIdempotencyKey(ctx, operationKey)
	switch {
	case err == nil:
		if err := owns(prior); err != nil {
			return InvoiceCharge{}, err
		}
		if prior.FailoverGroupID != nil {
			latest, lerr := intents.NewStore(s.deps.db).GetLatestByFailoverGroup(ctx, *prior.FailoverGroupID)
			if lerr != nil && !db.IsNotFound(lerr) {
				return InvoiceCharge{}, lerr
			}
			if lerr == nil {
				if intents.EvidenceBool(latest, "answer_booked") ||
					latest.Status == intents.StatusSucceeded ||
					latest.Status == intents.StatusFailedTerminal ||
					latest.Status == intents.StatusUnknownNeedsVerify ||
					latest.Status == intents.StatusInFlight {
					return s.afterCardCharge(ctx, document, latest.ID, latest)
				}
				execCtx := ctx
				if in.Card != nil && in.Card.Card != nil {
					execCtx = cardguard.WithCard(ctx, in.Card.Card)
				}
				latest, err = s.deps.intents.EnqueueOwnedAndExecute(execCtx, saleReplayParams(latest), ownsHop(latest.ID))
				if err != nil {
					return InvoiceCharge{}, err
				}
				return s.afterCardCharge(ctx, document, latest.ID, latest)
			}
		}
		execCtx := ctx
		if in.Card != nil && in.Card.Card != nil {
			execCtx = cardguard.WithCard(ctx, in.Card.Card)
		}
		intent, err := s.deps.intents.EnqueueOwnedAndExecute(execCtx, saleReplayParams(prior), owns)
		if err != nil {
			return InvoiceCharge{}, err
		}
		return s.afterCardCharge(ctx, document, attemptID, intent)
	case !db.IsNotFound(err):
		return InvoiceCharge{}, err
	}

	if document.session != nil && document.session.Status != string(billing.CheckoutSessionOpen) {
		return InvoiceCharge{}, ErrNotPayable
	}
	if document.session != nil && !document.recurring && document.total == 0 {
		return InvoiceCharge{}, invoices.ErrOptionMissing
	}
	// The key already opened a page or wallet on this payable.
	if _, err := s.deps.db.Gen(ctx).GetCollection(ctx, gen.GetCollectionParams{MerchantID: mid.UUID(), ID: attemptID}); err == nil {
		return InvoiceCharge{}, billing.ErrIdempotencyKeyReused
	} else if !db.IsNotFound(err) {
		return InvoiceCharge{}, err
	}
	// A card is charged in whole minor units; a sub-minor total has no card option.
	if _, err := moneyutil.NativeToRailMinorExact(document.currency, document.total); err != nil {
		return InvoiceCharge{}, invoices.ErrOptionMissing
	}

	options, err := s.CustomerInvoiceOptions(ctx, document.customer, in.Prices, in.Products)
	if err != nil {
		return InvoiceCharge{}, err
	}
	var chosen *InvoiceOption
	var card *newCard
	var savedMethod *models.PaymentMethod
	methodID := in.PaymentMethodID
	// collected is a custodian's fresh collection of a card the customer
	// already holds: the charge presents it on that PSP.
	var collected string
	if in.Card != nil {
		if chosen, err = NewCardOption(options, in.Card.PSPID); err != nil {
			return InvoiceCharge{}, err
		}
		if card, err = s.prepareNewCard(ctx, in, document.customer, *chosen); err != nil {
			return InvoiceCharge{}, err
		}
		if card.saved != uuid.Nil {
			methodID, collected, card = card.saved, card.collected, nil
		}
	}
	if card == nil {
		method, err := payments.NewPaymentMethodRepo(s.deps.db).ValidatePaymentMethodOperation(ctx, methodID, in.User.ID)
		if err != nil {
			if errors.Is(err, payments.ErrPaymentMethodNotFound) || errors.Is(err, payments.ErrPaymentMethodAccessDenied) {
				return InvoiceCharge{}, fmt.Errorf("%w: %w", ErrPaymentMethodStale, err)
			}
			return InvoiceCharge{}, err
		}
		savedMethod = method
		if method.Status != payments.CardStatusActive || (method.Rail != models.RailNMI && method.Rail != models.RailStripe) {
			return InvoiceCharge{}, fmt.Errorf("%w: the payment method cannot pay this invoice", ErrPaymentMethodStale)
		}
		// A HyperSwitch-held card pays an invoice that opens a subscription
		// (its proxy takes no one-time card-on-file charge); a Basis Theory
		// card pays after collection, or by saved platform consent. Only platform
		// custody supports recurring invoices through the proxy.
		if collected != "" {
			// A fresh collection presents the saved card on the PSP it was
			// collected for.
			if err := payments.MayChargeCard(ctx, s.deps.db.Gen(ctx), mid.UUID(), method, chosen.PSPID); err != nil {
				return InvoiceCharge{}, err
			}
		}
		methodDesc, _ := custodians.DescriptorOf(method.Custodian)
		switch {
		case method.InPSPVault():
		case methodDesc.CaptureMode == custodians.CaptureSession && document.recurring && collected == "":
		case methodDesc.CaptureMode == custodians.CaptureTokenIntent:
		default:
			return InvoiceCharge{}, invoices.ErrOptionMissing
		}
		if collected == "" {
			chosen = nil
			var refused error
			for i, o := range options {
				if methodDesc.CaptureMode == custodians.CaptureTokenIntent {
					if slices.Contains(o.SavedPaymentMethodIDs, methodID) {
						chosen = &options[i]
						break
					}
					continue
				}
				// A card in a PSP's own vault is charged only on that rail/PSP; a
				// neutral vault's card through any PSP serving that vault.
				if method.InPSPVault() && !rails.SameRail(method.Rail, models.Rail(o.Rail)) || !method.InPSPVault() && (o.CustodianID == nil || *o.CustodianID != method.CustodianID) {
					continue
				}
				if err := payments.MayChargeCard(ctx, s.deps.db.Gen(ctx), mid.UUID(), method, o.PSPID); errors.Is(err, payments.ErrPSPCannotCharge) {
					refused = err
					continue
				} else if err != nil {
					return InvoiceCharge{}, err
				}
				chosen = &options[i]
				break
			}
			if chosen == nil && refused != nil {
				return InvoiceCharge{}, refused
			}
			if chosen == nil {
				return InvoiceCharge{}, invoices.ErrOptionMissing
			}
		}
	}
	plan := s.resolveCITFailoverPlan(ctx, document, in, options, *chosen, card, savedMethod)
	defer plan.releaseUnusedProbes(s.deps.breaker, mid.UUID(), 0)

	hop0Cand := plan.candidates[0]
	hop0Opt := hop0Cand.Option
	target, err := s.resolveRailTargetForPSP(ctx, hop0Opt.Rail, hop0Opt.PSPID)
	if err != nil {
		return InvoiceCharge{}, err
	}
	if err := s.requireArmed(ctx, target); err != nil {
		return InvoiceCharge{}, err
	}
	var failoverGroupID *uuid.UUID
	if plan.eligible {
		gid := attemptID
		failoverGroupID = &gid
	}
	network := s.clientNetwork(ctx, in.User)
	var frozenAmount int64
	var frozenCurrency string
	var intent gen.BillingAction
	err = s.deps.db.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		d := s.deps.db.NewWithPgxTx(tx)
		q := d.Gen(ctx)
		attempt, err := s.lockPayable(ctx, d, mid.UUID(), document, attemptID)
		if err != nil {
			return err
		}
		frozenAmount, frozenCurrency = attempt.Amount, attempt.Currency
		now := attempt.Now
		payload, charged, custodianID, err := s.buildSalePayload(ctx, d, mid.UUID(), document, in, fingerprint, description, invoiceID, sessionID, network, attempt.Amount, attempt.Currency, now, hop0Opt, target, card, methodID, collected, failoverGroupID != nil && hop0Opt.PSPID != chosen.PSPID)
		if err != nil {
			return err
		}
		nextAttemptAt := now
		if card != nil && card.directCard {
			nextAttemptAt = now.Add(cardSaleAttendance)
		}
		intent, err = intents.NewStore(d).Enqueue(ctx, intents.EnqueueParams{
			MerchantID: mid.UUID(), Provider: target.Rail, PspID: hop0Opt.PSPID, CustodianID: custodianID,
			IntentType: payments.TypeCardSale, OperationID: attemptID, Payload: payload, IdempotencyKey: operationKey,
			NextAttemptAt: nextAttemptAt, Origin: intents.OriginUser, OriginReason: "purchase payment", Inline: true,
			FailoverGroupID: failoverGroupID, FailoverHop: 0,
		})
		if err != nil {
			return err
		}
		return startActionPayable(ctx, q, mid.UUID(), document, intent.ID, hop0Opt.PSPID, charged, now)
	})
	if err != nil {
		var pgErr interface{ SQLState() string }
		if errors.As(err, &pgErr) && pgErr.SQLState() == "23505" {
			return InvoiceCharge{}, invoices.ErrInProgress
		}
		return InvoiceCharge{}, err
	}
	if len(plan.skipped) > 0 {
		recordFailoverSkippedEvidence(ctx, s.deps.db, intent.ID, plan.skipped)
	}
	execBaseCtx := ctx
	if in.Card != nil && in.Card.Card != nil {
		execBaseCtx = cardguard.WithCard(ctx, in.Card.Card)
	}
	hop0Tok := hop0Cand.ProbeToken
	plan.candidates[0].ProbeToken = 0
	hopCtx := withSaleFailoverCtx(execBaseCtx, saleFailoverCtx{
		cfg:         plan.cfg,
		hasMoreHops: plan.eligible && len(plan.candidates) > 1,
		probeTokens: map[uuid.UUID]uint64{hop0Opt.PSPID: hop0Tok},
	})
	intent, err = s.deps.intents.EnqueueOwnedAndExecute(hopCtx, saleReplayParams(intent), owns)
	if err != nil {
		return InvoiceCharge{}, err
	}

	if plan.eligible && failoverGroupID != nil {
		policy := merchantconfig.FailoverPolicyOf(plan.cfg)
		for hop := 1; hop < len(plan.candidates); hop++ {
			if intents.EvidenceBool(intent, "answer_booked") || intent.Status == intents.StatusSucceeded || intent.Status != intents.StatusFailedTerminal {
				break
			}
			if _, ferr := intents.CheckFailoverFence(intent); ferr != nil {
				break
			}
			var prevEv map[string]any
			_ = json.Unmarshal(intent.ResultEvidence, &prevEv)
			if okCascade, _ := canCascadeSaleEvidence(intent.Rail, prevEv, policy); !okCascade {
				break
			}

			nextCand := plan.candidates[hop]
			nextOpt := nextCand.Option
			nextTarget, terr := s.resolveRailTargetForPSP(ctx, nextOpt.Rail, nextOpt.PSPID)
			if terr != nil {
				if derr := s.finalizeAbortedCITFailover(ctx, document, intent, prevEv); derr != nil {
					return InvoiceCharge{}, derr
				}
				break
			}
			if aerr := s.requireArmed(ctx, nextTarget); aerr != nil {
				if derr := s.finalizeAbortedCITFailover(ctx, document, intent, prevEv); derr != nil {
					return InvoiceCharge{}, derr
				}
				break
			}

			nextOpID := intents.FailoverHopOperationID(*failoverGroupID, int16(hop)) // #nosec G115 -- bounded by MaxFailoverHops
			nextKey := intents.FailoverHopIdempotencyKey(operationKey, int16(hop))   // #nosec G115 -- bounded by MaxFailoverHops
			var nextIntent gen.BillingAction
			admitErr := s.deps.db.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
				d := s.deps.db.NewWithPgxTx(tx)
				q := d.Gen(ctx)
				prevLocked, lerr := intents.NewStore(d).LockForFailover(ctx, intent.ID)
				if lerr != nil {
					return lerr
				}
				if _, ferr := intents.CheckFailoverFence(prevLocked); ferr != nil {
					return ferr
				}
				now := s.now().UTC().Truncate(time.Microsecond)
				payload, _, custodianID, perr := s.buildSalePayload(ctx, d, mid.UUID(), document, in, fingerprint, description, invoiceID, sessionID, network, frozenAmount, frozenCurrency, now, nextOpt, nextTarget, card, methodID, collected, true)
				if perr != nil {
					return perr
				}
				prevID := prevLocked.ID
				nextIntent, perr = intents.NewStore(d).Enqueue(ctx, intents.EnqueueParams{
					MerchantID: mid.UUID(), Provider: nextTarget.Rail, PspID: nextOpt.PSPID, CustodianID: custodianID,
					IntentType: payments.TypeCardSale, OperationID: nextOpID, Payload: payload, IdempotencyKey: nextKey,
					NextAttemptAt: now, Origin: intents.OriginUser, OriginReason: "purchase payment failover", Inline: true,
					FailoverGroupID: failoverGroupID, FailoverHop: int16(hop), FailoverFromActionID: &prevID, // #nosec G115 -- bounded by MaxFailoverHops
				})
				if perr != nil {
					return perr
				}
				return advanceActionPayable(ctx, q, mid.UUID(), document, prevID, nextIntent.ID, nextOpt.PSPID, now)
			})
			if admitErr != nil {
				if derr := s.finalizeAbortedCITFailover(ctx, document, intent, prevEv); derr != nil {
					return InvoiceCharge{}, derr
				}
				break
			}

			hopTok := nextCand.ProbeToken
			plan.candidates[hop].ProbeToken = 0
			nextHopCtx := withSaleFailoverCtx(execBaseCtx, saleFailoverCtx{
				cfg:         plan.cfg,
				hasMoreHops: hop+1 < len(plan.candidates),
				probeTokens: map[uuid.UUID]uint64{nextOpt.PSPID: hopTok},
			})
			nextIntent, err = s.deps.intents.EnqueueOwnedAndExecute(nextHopCtx, saleReplayParams(nextIntent), ownsHop(nextOpID))
			if err != nil {
				return InvoiceCharge{}, err
			}
			intent = nextIntent
		}
	}

	return s.afterCardCharge(ctx, document, intent.ID, intent)
}

func (s *Collector) buildSalePayload(
	ctx context.Context,
	d *db.DB,
	merchantID uuid.UUID,
	document payable,
	in InvoicePayInput,
	fingerprint, description string,
	invoiceID, sessionID uuid.UUID,
	network string,
	amount int64,
	currency string,
	now time.Time,
	opt InvoiceOption,
	target railTarget,
	card *newCard,
	methodID uuid.UUID,
	collected string,
	allowFailoverCITStoring bool,
) (payments.NMISalePayload, *uuid.UUID, uuid.UUID, error) {
	q := d.Gen(ctx)
	payload := payments.NMISalePayload{
		InvoiceCaptchaSubjects: intents.InvoiceCaptchaSubjects(ctx),
		RequestFingerprint:     fingerprint, Provider: target.Rail, PSP: target.PSP,
		Amount: amount, Currency: currency, Description: description,
		UserID: document.customer.String(), PaymentID: uuidutil.NewV7(), AcceptedAt: now,
		InvoiceID: invoiceID, CheckoutSessionID: sessionID, Recurring: document.recurring,
		ClientNetwork: network, KeepDefault: in.KeepDefault,
	}
	var charged *uuid.UUID
	if card != nil {
		inst := card.instrument
		inst.PSPID = opt.PSPID
		payload.PaymentMethodID, payload.Instrument, payload.NewCard, payload.DirectCard = uuidutil.NewV7(), inst, true, card.directCard
		payload.Token, payload.Billing, payload.Card, payload.Fingerprint = card.token, card.billing, card.card, card.fingerprint
		payload.Reuse, payload.PurchaseScoped = card.reuse, !payload.Recurring && !card.reuse
	} else {
		row, err := q.GetPaymentMethodForShare(ctx, gen.GetPaymentMethodForShareParams{MerchantID: merchantID, ID: methodID})
		if err != nil {
			return payments.NMISalePayload{}, nil, uuid.Nil, err
		}
		instrument, agreement := payments.FreezeInstrument(row, opt.PSPID), charge.AgreementCardOnFile
		if document.recurring {
			agreement = charge.AgreementRecurring
		}
		rowDesc, _ := custodians.DescriptorOf(row.Custodian)
		if rowDesc.CaptureMode == custodians.CaptureTokenIntent && collected == "" {
			consent, err := payments.CitableMandateOf(ctx, q, merchantID, document.customer, methodID, opt.PSPID, []string{string(charge.AgreementCardOnFile)})
			if err != nil {
				return payments.NMISalePayload{}, nil, uuid.Nil, err
			}
			if consent == nil && !allowFailoverCITStoring {
				return payments.NMISalePayload{}, nil, uuid.Nil, invoices.ErrOptionMissing
			}
			if consent != nil {
				if document.recurring {
					payload.ReuseConsent = consent
				} else {
					instrument.Mandate = consent
				}
			}
		} else if !(document.recurring && target.Rail == string(models.RailStripe)) {
			if instrument.Mandate, err = payments.CitableMandate(ctx, q, merchantID, document.customer, methodID, opt.PSPID, target.Rail, agreement); err != nil {
				return payments.NMISalePayload{}, nil, uuid.Nil, err
			}
		}
		var deploymentURL string
		if cfg := s.deps.effectiveConfig(); cfg != nil {
			deploymentURL = cfg.HyperSwitch.APIBaseURL
		}
		binding, err := payments.FreezeCustodianBinding(ctx, s.deps.custodians, q, payments.CustodyOf(d), row, opt.PSPID, deploymentURL)
		if err != nil {
			return payments.NMISalePayload{}, nil, uuid.Nil, fmt.Errorf("%w: %w", ErrPaymentMethodStale, err)
		}
		payload.CustodianBinding = binding
		payload.PaymentMethodID, payload.Instrument, payload.Token, charged = methodID, instrument, collected, &methodID
	}
	custodianID := uuid.Nil
	if instDesc, ok := custodians.DescriptorOf(payload.Instrument.Custodian); ok && instDesc.CaptureMode == custodians.CaptureTokenIntent {
		custodianID = payload.Instrument.CustodianID
	}
	return payload, charged, custodianID, nil
}

func (s *Collector) finalizeAbortedCITFailover(ctx context.Context, document payable, failedHop gen.BillingAction, prevEv map[string]any) error {
	failure := invoiceFailure(failedHop.Rail, prevEv)
	return s.deps.db.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		d := s.deps.db.NewWithPgxTx(tx)
		if document.session != nil {
			return s.sessions.Declined(ctx, d, document.id, failedHop.ID, failure)
		}
		return s.deps.invoices.Declined(ctx, d, document.id, failedHop.ID, failure)
	})
}

// NewCardOption is the PSP a new card's token belongs to: the one named, or
// the only option that takes new cards.
func NewCardOption(options []InvoiceOption, psp uuid.UUID) (*InvoiceOption, error) {
	return pickOption(options, psp, false)
}

// SolanaOption is the Solana PSP that takes the invoice: the one named, or the
// only one.
func SolanaOption(options []InvoiceOption, psp uuid.UUID) (*InvoiceOption, error) {
	return pickOption(options, psp, true)
}

func pickOption(options []InvoiceOption, psp uuid.UUID, solana bool) (*InvoiceOption, error) {
	return pick(options, psp, func(o InvoiceOption) bool { return o.Solana() == solana && models.Rail(o.Rail) != models.RailCCBill })
}

// pick is the option of kind that takes the invoice: the one named, or the
// only one.
func pick(options []InvoiceOption, psp uuid.UUID, kind func(InvoiceOption) bool) (*InvoiceOption, error) {
	var found []*InvoiceOption
	for i := range options {
		if kind(options[i]) && (psp == uuid.Nil || options[i].PSPID == psp) {
			found = append(found, &options[i])
		}
	}
	switch len(found) {
	case 0:
		return nil, invoices.ErrOptionMissing
	case 1:
		return found[0], nil
	}
	return nil, ErrInvoicePSPRequired
}

// prepareNewCard is a new card's instrument, facts and reuse: an NMI token is
// charged as is; a Stripe payment method is read, charged on the customer's
// Stripe customer, and saved by the same PaymentIntent.
func (s *Collector) prepareNewCard(ctx context.Context, in InvoicePayInput, customer uuid.UUID, option InvoiceOption) (*newCard, error) {
	if in.Card.Card != nil {
		if strings.TrimSpace(in.Card.Token) != "" {
			return nil, apperr.Invalidf("provide either payment.card or payment.token, not both").WithParam("payment")
		}
		if err := s.CheckDirectCardOption(option); err != nil {
			return nil, err
		}
		details, err := s.NewCardBilling(ctx, option, in.Card.Billing)
		if err != nil {
			return nil, err
		}
		var billingCountry string
		if details != nil && details.Address != nil && details.Address.Country != nil {
			billingCountry = *details.Address.Country
		}
		mid, err := merchant.Require(ctx)
		if err != nil {
			return nil, err
		}
		instrument, err := payments.PSPVaultInstrument(ctx, s.deps.db.Gen(ctx), mid.UUID(), option.PSPID)
		if err != nil {
			return nil, err
		}
		return &newCard{
			instrument: instrument,
			directCard: true,
			billing:    newCardBilling(details, in.User),
			card:       directCardDisplay(in.Card.Card),
			reuse:      payments.KeepsNewCard(in.Card.Reusable, billingCountry, ""),
		}, nil
	}
	token := strings.TrimSpace(in.Card.Token)
	if token == "" || len(token) > 255 || cardguard.ContainsPAN(token) {
		return nil, apperr.Invalidf("payment.token is a PSP's single-use card token").WithParam("payment.token")
	}
	details, err := s.NewCardBilling(ctx, option, in.Card.Billing)
	if err != nil {
		return nil, err
	}
	var billingCountry string
	if details != nil && details.Address != nil && details.Address.Country != nil {
		billingCountry = *details.Address.Country
	}
	if optDesc, ok := custodians.DescriptorOf(option.Custodian); ok && optDesc.CaptureMode == custodians.CaptureTokenIntent {
		return s.prepareTokenVaultCard(ctx, in, customer, option, token, billingCountry)
	}
	mid, err := merchant.Require(ctx)
	if err != nil {
		return nil, err
	}
	instrument, err := payments.PSPVaultInstrument(ctx, s.deps.db.Gen(ctx), mid.UUID(), option.PSPID)
	if err != nil {
		return nil, err
	}
	out := &newCard{instrument: instrument}
	if models.Rail(option.Rail) != models.RailStripe {
		out.token, out.billing = token, newCardBilling(details, in.User)
		out.reuse = payments.KeepsNewCard(in.Card.Reusable, billingCountry, "")
		return out, nil
	}
	setupAdapter, ok := rails.As[rails.CardSetupAdapter](s.deps.railsRegistry, models.RailStripe)
	if !ok {
		return nil, errors.New("Stripe card sales are not configured")
	}
	psp := option.PSPID
	target := rails.PSPTarget{MerchantID: mid, ID: psp, Rail: models.RailStripe}
	if checker, ok := rails.As[rails.WriteReadinessChecker](s.deps.railsRegistry, models.RailStripe); ok {
		if armed, err := checker.CheckArmed(ctx, target); err != nil {
			return nil, err
		} else if !armed {
			return nil, errors.New("Stripe sale account unavailable")
		}
	}
	method, found, err := setupAdapter.ReadPaymentMethodCard(ctx, target, token)
	if err != nil {
		return nil, err
	}
	if !found || !method.HasCard {
		return nil, fmt.Errorf("%w: Stripe has no card %s", ErrPaymentMethodStale, token)
	}
	customerRef, err := resolveStripeCustomerWith(ctx, s.deps.db, setupAdapter, target, in.User)
	if err != nil {
		return nil, err
	}
	if customerRef == "" {
		return nil, errors.New("Stripe customer mapping unavailable")
	}
	if method.CustomerRef != "" && method.CustomerRef != customerRef {
		return nil, fmt.Errorf("%w: the card belongs to another customer", ErrPaymentMethodStale)
	}
	if method.CustomerRef != "" {
		row, err := s.deps.db.Gen(ctx).GetPaymentMethodByRailMethodRefForPSP(ctx, gen.GetPaymentMethodByRailMethodRefForPSPParams{MerchantID: mid.UUID(), Rail: string(models.RailStripe), PspID: psp, RailMethodRef: token})
		switch {
		case err == nil && row.CustomerID.String() == in.User.ID:
			out.saved = row.ID
			return out, nil
		case err != nil && !db.IsNotFound(err):
			return nil, err
		}
	}
	if billingCountry == "" {
		billingCountry = method.BillingCountry
	}
	out.instrument.RailCustomerRef, out.instrument.RailMethodRef = customerRef, token
	cardCopy := method.Card
	out.card, out.fingerprint = &cardCopy, method.Fingerprint
	out.reuse = payments.KeepsNewCard(in.Card.Reusable, billingCountry, method.CardCountry)
	return out, nil
}

// NewCardBilling applies the merchant's billing fields to a new card's
// details on option (merchantconfig.AdmitBillingDetails): a Stripe card's
// address is Stripe's Payment Element's to collect, so it is kept as sent.
func (s *Collector) NewCardBilling(ctx context.Context, option InvoiceOption, details *billing.BillingDetails) (*billing.BillingDetails, error) {
	if models.Rail(option.Rail) == models.RailStripe {
		return details, nil
	}
	fields := merchantconfig.DefaultBillingFields
	if s.deps.db != nil {
		var err error
		if fields, err = merchantconfig.NewStore(s.deps.db).BillingFields(ctx); err != nil {
			return nil, err
		}
	}
	return merchantconfig.AdmitBillingDetails(fields, details, "payment.billing_details")
}

// prepareTokenVaultCard is a card the page collected into a token intent,
// charged through the custodian's proxy. A number the customer's custodian
// already holds is that card.
func (s *Collector) prepareTokenVaultCard(ctx context.Context, in InvoicePayInput, customer uuid.UUID, option InvoiceOption, token, billingCountry string) (*newCard, error) {
	if option.CustodianID == nil {
		return nil, errors.New("token-vault custody is not configured")
	}
	_, creds, capture, err := s.tokenCapture(db.WithCustodianID(ctx, *option.CustodianID), option.PSPID)
	if err != nil {
		return nil, err
	}
	intent, err := capture.InspectTokenIntent(ctx, creds, token)
	if errors.Is(err, custodians.ErrTokenIntentNotFound) {
		return nil, apperr.Invalidf("payment.token is no live token intent: collect the card again").WithParam("payment.token")
	}
	if errors.Is(err, custodians.ErrTokenOwnershipMismatch) {
		return nil, apperr.Invalidf("payment.token was not collected in this merchant's vault").WithParam("payment.token")
	}
	if err != nil {
		return nil, err
	}
	mid, err := merchant.Require(ctx)
	if err != nil {
		return nil, err
	}
	if fingerprint := strings.TrimSpace(intent.Fingerprint); fingerprint != "" {
		held, err := s.deps.db.Gen(ctx).GetPaymentMethodByFingerprint(ctx, gen.GetPaymentMethodByFingerprintParams{MerchantID: mid.UUID(), CustomerID: customer,
			CardVaultID: *option.CustodianID, Fingerprint: fingerprint})
		switch {
		case err == nil && payments.Chargeable(held):
			return &newCard{saved: held.ID, collected: token}, nil
		case err != nil && !db.IsNotFound(err):
			return nil, err
		}
	}
	out := &newCard{instrument: payments.FrozenInstrument{PSPID: option.PSPID, Custodian: option.Custodian, CustodianID: *option.CustodianID},
		token: token, reuse: payments.KeepsNewCard(in.Card.Reusable, billingCountry, "")}
	if intent.Card != nil {
		card := *intent.Card
		out.card = &card
	}
	return out, nil
}

// newCardBilling is who a new NMI card bills: the details entered with it,
// the customer's email otherwise.
func newCardBilling(d *billing.BillingDetails, user *CustomerIdentity) *payments.NewCardBilling {
	out := &payments.NewCardBilling{}
	text := func(v *string) string {
		if v == nil {
			return ""
		}
		return strings.TrimSpace(*v)
	}
	if d != nil {
		out.FirstName, out.LastName = cardguard.CardholderNameParts(text(d.Name), "", "")
		out.Email, out.Phone = text(d.Email), text(d.Phone)
		if a := d.Address; a != nil {
			out.Address1, out.Address2, out.City = text(a.Line1), text(a.Line2), text(a.City)
			out.State, out.Zip, out.Country = text(a.State), text(a.PostalCode), text(a.Country)
		}
	}
	if out.Email == "" && user != nil && user.Email != nil {
		out.Email = strings.TrimSpace(*user.Email)
	}
	return out
}

// afterCardCharge records an unfinished charge on its document: a Stripe
// payment awaiting authentication requires the customer's action, anything
// else in flight is processing. A booked charge settled the invoice in its
// own transaction, even if its read-back is pending.
func (s *Collector) afterCardCharge(ctx context.Context, target payable, attemptID uuid.UUID, intent gen.BillingAction) (InvoiceCharge, error) {
	if intents.EvidenceBool(intent, "answer_booked") {
		return InvoiceCharge{}, nil
	}
	switch intent.Status {
	case intents.StatusSucceeded:
		return InvoiceCharge{}, nil
	case intents.StatusFailedTerminal:
		var evidence map[string]any
		_ = json.Unmarshal(intent.ResultEvidence, &evidence)
		return InvoiceCharge{Failed: true, Declined: evidence["declined"] == true}, nil
	}
	status := billing.PaymentIntentProcessing
	if (intents.EvidenceString(intent, stripeSaleIntentKey) != "" || intents.EvidenceString(intent, stripeSetupIntentKey) != "") && authenticationRequired(intent) {
		status = billing.PaymentIntentRequiresAction
	}
	if err := failpoint.Hit(ctx, failpoint.Site{Point: failpoint.BeforePending, Kind: intent.IntentType, Operation: intent.ID}); err != nil {
		return InvoiceCharge{}, err
	}
	if target.session == nil {
		return InvoiceCharge{}, s.deps.invoices.Pending(ctx, target.id, attemptID, status)
	}
	return InvoiceCharge{}, s.deps.db.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		d := s.deps.db.NewWithPgxTx(tx)
		q := d.Gen(ctx)
		now := s.now()
		_, err := q.SetCheckoutPaymentPending(ctx, gen.SetCheckoutPaymentPendingParams{
			MerchantID: intent.MerchantID, ID: target.id, OperationID: attemptID, PaymentStatus: string(status), Now: now,
		})
		return err
	})
}

func directCardDisplay(c *cardguard.Card) *models.Card {
	if c == nil {
		return nil
	}
	month, year := c.ExpiryMonthYear()
	return &models.Card{
		Brand:    c.Brand(),
		Last4:    c.LastFour(),
		ExpMonth: month,
		ExpYear:  year,
	}
}

func invoiceSaleFingerprint(invoice uuid.UUID, in InvoicePayInput, key string) string {
	payment := in.PaymentMethodID.String()
	if in.Card != nil {
		if in.Card.Card != nil {
			card := directCardDisplay(in.Card.Card)
			reusable := "nil"
			if in.Card.Reusable != nil {
				reusable = fmt.Sprintf("%t", *in.Card.Reusable)
			}
			payment = fmt.Sprintf("card:%s:%s:%s:%02d:%04d:%s:%t",
				in.Card.PSPID, card.Brand, card.Last4, card.ExpMonth, card.ExpYear, reusable, in.KeepDefault)
		} else {
			payment = "token:" + strings.TrimSpace(in.Card.Token)
		}
	}
	sum := sha256.Sum256([]byte(invoice.String() + "\x00" + payment + "\x00" + key))
	return hex.EncodeToString(sum[:])
}

type checkoutCardFingerprintCard struct {
	Token    string
	Card     *models.Card
	PSPID    uuid.UUID
	Billing  *billing.BillingDetails
	Reusable *bool
}

// checkoutCardFingerprint binds a key to the checkout card request, including
// card storage and default choices and billing details (using non-PCI display
// metadata only for direct cards). The provider intent retains its hash.
func checkoutCardFingerprint(id uuid.UUID, in InvoicePayInput) (string, error) {
	var card *checkoutCardFingerprintCard
	if in.Card != nil {
		card = &checkoutCardFingerprintCard{
			Token:    in.Card.Token,
			Card:     directCardDisplay(in.Card.Card),
			PSPID:    in.Card.PSPID,
			Billing:  in.Card.Billing,
			Reusable: in.Card.Reusable,
		}
	}
	raw, err := json.Marshal(struct {
		ID, Method  uuid.UUID
		Card        *checkoutCardFingerprintCard
		Key         string
		KeepDefault bool
	}{ID: id, Method: in.PaymentMethodID, Card: card, Key: in.Key, KeepDefault: in.KeepDefault})
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:]), nil
}

// InvoiceOperation is a payable's card collection, as its runner reads it.
func (s *Collector) InvoiceOperation(ctx context.Context, operationID uuid.UUID) (gen.BillingAction, error) {
	return intents.NewStore(s.deps.db).Get(ctx, operationID)
}

// InvoiceNextAction is what the customer completes for an invoice awaiting them:
// Stripe's in-page authentication of the attempt's payment, or the Solana
// Pay transaction request their wallet opens.
func (s *Collector) InvoiceNextAction(ctx context.Context, invoice *invoices.Invoice, principal billingauth.Payer, railReg *rails.Registry) (*billing.NextAction, error) {
	if invoice.CollectionOwner != string(billing.InvoiceCollectionEngine) || !invoice.AwaitsCustomer() {
		return nil, nil
	}
	if invoice.CollectionID != nil {
		attempt, solana, err := s.invoiceSolanaAttempt(ctx, *invoice.CollectionID)
		switch {
		case err != nil:
			return nil, err
		case solana:
			return s.invoiceSolanaAction(invoice, attempt), nil
		case stripeCheckoutCollection(attempt), ccbillCollection(attempt):
			return invoiceHostedAction(attempt), nil
		}
		return nil, nil
	}
	if invoice.CollectionActionID == nil {
		return nil, nil
	}
	if railReg == nil && s.deps != nil {
		railReg = s.deps.railsRegistry
	}
	if railReg == nil {
		return nil, errors.New("invoice authentication is unavailable")
	}
	operation, err := s.InvoiceOperation(ctx, *invoice.CollectionActionID)
	if err != nil {
		return nil, err
	}
	return s.authenticateAction(ctx, operation, principal, railReg)
}

// ConfirmInvoice reads the provider for the invoice's live attempt after the
// customer acted: the verifier settles it, or it stays where it is. Failed
// reports an attempt that ended without moving money.
func (s *Collector) ConfirmInvoice(ctx context.Context, invoice *invoices.Invoice, principal billingauth.Payer, signature string) (InvoiceCharge, error) {
	if s.deps.invoices == nil {
		return InvoiceCharge{}, errors.New("invoices are unavailable")
	}
	// A settled invoice answers as it stands, whoever collects it now (a
	// settled enrollment hands its invoice to the provider). Any other invoice
	// is confirmed only while the engine collects it.
	if invoice.Status == string(billing.InvoicePaid) {
		return InvoiceCharge{}, nil
	}
	if invoice.CollectionOwner != string(billing.InvoiceCollectionEngine) {
		return InvoiceCharge{}, invoices.ErrNotPayable
	}
	if err := s.requireEngineInvoice(ctx, invoice); err != nil {
		// Settled since it was read (the poller enrolled it): it answers as
		// it stands.
		if errors.Is(err, invoices.ErrNotPayable) && s.invoiceComplete(ctx, invoice.ID) {
			return InvoiceCharge{}, nil
		}
		return InvoiceCharge{}, err
	}
	if !invoice.AwaitsCustomer() && invoice.PaymentStatus != string(billing.PaymentIntentProcessing) {
		return InvoiceCharge{}, nil
	}
	if invoice.CollectionID != nil {
		attempt, solana, err := s.invoiceSolanaAttempt(ctx, *invoice.CollectionID)
		switch {
		case err != nil:
			return InvoiceCharge{}, err
		case solana:
			return InvoiceCharge{}, s.confirmInvoiceSolana(ctx, attempt, signature)
		case stripeCheckoutCollection(attempt):
			return s.confirmInvoiceHosted(ctx, attempt)
		case ccbillCollection(attempt):
			return s.confirmInvoiceCCBill(ctx, attempt)
		}
		return InvoiceCharge{}, nil
	}
	if invoice.CollectionActionID == nil {
		return InvoiceCharge{}, nil
	}
	operation, err := s.InvoiceOperation(ctx, *invoice.CollectionActionID)
	if err != nil {
		return InvoiceCharge{}, err
	}
	if operation.Rail == string(models.RailStripe) {
		if _, err := s.confirmStripeAuthentication(ctx, operation.ID, principal); err != nil {
			return InvoiceCharge{}, err
		}
	} else if s.deps.intents != nil {
		if _, err := s.deps.intents.VerifyByID(ctx, operation.ID); err != nil {
			return InvoiceCharge{}, err
		}
	}
	current, err := intents.NewStore(s.deps.db).Get(ctx, operation.ID)
	if err != nil {
		return InvoiceCharge{}, err
	}
	return s.afterCardCharge(ctx, invoicePayable(invoice), *invoice.CollectionActionID, current)
}

// invoiceClosedKey marks the sale of an invoice canceled or expired while its
// payment awaited the customer.
const invoiceClosedKey = "invoice_closed"

// AbandonCollection closes the provider side of a closed payable's
// collection that awaited the customer: the challenged payment is canceled at the
// provider. A payment that completed first settles the invoice late instead.
func (s *Collector) AbandonCollection(ctx context.Context, attemptID uuid.UUID) error {
	// A Solana attempt has nothing to cancel: a transfer landing after the
	// invoice closed is recorded for review.
	attempt, solana, err := s.invoiceSolanaAttempt(ctx, attemptID)
	switch {
	case err != nil && !db.IsNotFound(err):
		return err
	case err == nil && solana:
		return nil
	case err == nil && stripeCheckoutCollection(attempt):
		return s.abandonInvoiceHosted(ctx, attempt)
	case err == nil && ccbillCollection(attempt):
		// Nothing to close at CCBill: a sale reported later settles late.
		return nil
	}
	operation, err := s.InvoiceOperation(ctx, attemptID)
	if err != nil || operation.Status == intents.StatusSucceeded || operation.Status == intents.StatusFailedTerminal {
		return err
	}
	if err := intents.NewStore(s.deps.db).MarkInvoiceClosed(ctx, operation.ID); err != nil {
		return err
	}
	if s.deps.intents != nil {
		_, err = s.deps.intents.VerifyByID(ctx, operation.ID)
	}
	return err
}

// invoiceSolanaAttempt is the collection, and whether it is on Solana.
func (s *Collector) invoiceSolanaAttempt(ctx context.Context, attemptID uuid.UUID) (gen.BillingPaymentCollection, bool, error) {
	mid, err := merchant.Require(ctx)
	if err != nil {
		return gen.BillingPaymentCollection{}, false, err
	}
	attempt, err := s.deps.db.Gen(ctx).GetCollection(ctx, gen.GetCollectionParams{MerchantID: mid.UUID(), ID: attemptID})
	if err != nil {
		return gen.BillingPaymentCollection{}, false, err
	}
	return attempt, attempt.Rail == string(models.RailSolana), nil
}

func uuidOrNil(id *uuid.UUID) uuid.UUID {
	if id == nil {
		return uuid.Nil
	}
	return *id
}

// completeCardSale settles the verified card result in the intent's transaction.
// saved is the payment method created by this charge, when there is one.
func (h *CardSaleIntentHandler) completeCardSale(ctx context.Context, d *db.DB, in gen.BillingAction, p payments.NMISalePayload, customer uuid.UUID, receipt *intents.CollectedReceipt, success bool, evidence map[string]any, outcome intents.Outcome, now time.Time, saved *models.PaymentMethod) error {
	if h.Collector.deps.invoices == nil || (p.CheckoutSessionID != uuid.Nil && h.Collector.sessions == nil) {
		return errors.New("card sale settlement is unavailable")
	}
	stripe := in.Rail == string(models.RailStripe)
	// The method this sale charged, once it exists: a new card's only when
	// the charge saved it.
	var method *uuid.UUID
	if !p.NewCard {
		method = &p.PaymentMethodID
	}
	if success {
		var metadata map[string]any
		storing := receipt.TransactionID()
		if stripe {
			if p.ZeroVerify() {
				storing = receipt.StripeSetupIntentID()
				metadata = map[string]any{"stripe_setup_intent_id": storing}
			} else {
				storing = receipt.StripeEnginePaymentIntentID()
				metadata = map[string]any{"stripe_payment_intent_id": storing}
			}
		}
		// A saved card's storing one-click charge establishes its card-on-file
		// agreement (a Stripe-vaulted card has its own from its setup); a new
		// card is kept for one-click buys when the customer keeps it.
		reuse := !p.Recurring && p.Instrument.Mandate == nil && (!stripe || p.Instrument.Proxied())
		if p.NewCard {
			// A card a custodian could not keep pays without being kept.
			reuse = p.Reuse && saved != nil
			if saved != nil {
				// Saved at the sale's instant, the clock every reader dates it by.
				saved.CreatedAt, saved.UpdatedAt = now, now
				if saved.NetworkTransactionID == "" {
					saved.NetworkTransactionID = receipt.NetworkTransactionID()
				}
				if err := payments.NewPaymentMethodRepo(d).Create(ctx, saved); err != nil {
					return err
				}
				method = &saved.ID
			}
		}
		if p.ZeroVerify() && method == nil {
			return errors.New("zero-amount recurring verification requires a saved payment method")
		}
		paid := invoices.Charge{PaymentID: p.PaymentID, OperationID: in.ID, PSPID: *in.PspID, Rail: in.Rail,
			TransactionID: receipt.TransactionID(), Amount: p.Amount, Currency: p.Currency, PurchasedAt: p.AcceptedAt,
			TokenType: saleTokenType(in.Rail, p), Metadata: metadata, Cites: p.Instrument.Mandate, StoringRef: storing,
			NetworkTransactionID: receipt.NetworkTransactionID(), Reuse: reuse, KeepDefault: p.KeepDefault}
		switch {
		case method != nil:
			paid.PaymentMethodID = *method
		case p.Card != nil:
			paid.Card = *p.Card
		default:
			paid.Card = receipt.NMICard()
		}
		if p.CheckoutSessionID != uuid.Nil {
			if _, err := h.Collector.sessions.Settle(ctx, d, p.CheckoutSessionID, &paid); err != nil {
				return err
			}
		} else {
			if _, err := h.Collector.deps.invoices.Paid(ctx, d, p.InvoiceID, paid); err != nil {
				return err
			}
			if saved != nil {
				if _, err := d.Gen(ctx).SetInvoicePaymentMethod(ctx, gen.SetInvoicePaymentMethodParams{MerchantID: in.MerchantID, ID: p.InvoiceID, PaymentMethodID: saved.ID, Now: now}); err != nil {
					return err
				}
			}
		}
		// The payment names the subscription an invoice of one bought; so does
		// its attempt.
		payment, err := d.Gen(ctx).GetPaymentByID(ctx, gen.GetPaymentByIDParams{MerchantID: in.MerchantID, ID: p.PaymentID})
		if err != nil {
			return err
		}
		if err := recordSaleAttempt(ctx, d, in, p, customer, method, payments.Attempt{Approved: true, TransactionID: receipt.TransactionID(), PaymentID: &p.PaymentID, SubscriptionID: payment.SubscriptionID}, now); err != nil {
			return err
		}
		// The agreements the charge stored on its card name its attempt.
		if method != nil {
			if err := d.Gen(ctx).LinkMandateStoringAttempt(ctx, gen.LinkMandateStoringAttemptParams{MerchantID: in.MerchantID, PaymentMethodID: *method, PspID: *in.PspID, InitialTransactionID: storing}); err != nil {
				return err
			}
		}
		evidence["transaction_id"], evidence["payment_id"] = receipt.TransactionID(), p.PaymentID.String()
		return nil
	}
	for key, value := range outcome.Evidence {
		evidence[key] = value
	}
	intermediate, certainty := willCascadeSale(ctx, in, evidence)
	if evidence["declined"] == true || (in.FailoverGroupID != nil && (evidence["gateway_refused"] == true || evidence["request_refused"] == true && evidence["duplicate_refused"] != true)) {
		code := evidenceText(evidence, "localization_id")
		if code == "" {
			code = evidenceText(evidence, "decline_code")
		}
		if code == "" || code == "0" || evidence["gateway_refused"] == true {
			if rc := evidenceText(evidence, "response_code"); rc != "" && rc != "0" {
				code = rc
			}
		}
		if code == "" && evidence["request_refused"] == true {
			code = "processing_error"
		}
		answer := decline.Evidence{
			Code:          code,
			Text:          evidenceText(evidence, "response_text"),
			AVS:           evidenceText(evidence, "avs_response"),
			CVV:           evidenceText(evidence, "cvv_response"),
			Advice:        evidenceText(evidence, "advice_code"),
			NetworkAdvice: evidenceText(evidence, "network_advice_code"),
			IssuerCode:    evidenceText(evidence, "network_decline_code"),
			CardBrand:     evidenceText(evidence, "card_brand"),
			CardLast4:     evidenceText(evidence, "card_last4"),
		}
		if err := recordSaleAttempt(ctx, d, in, p, customer, method, payments.Attempt{
			Answer:               answer,
			TransactionID:        evidenceText(evidence, "decline_transaction_id"),
			OutcomeCertainty:     certainty,
			IntermediateFailover: intermediate,
		}, now); err != nil {
			return err
		}
	}
	if intermediate {
		return nil
	}
	failure := invoiceFailure(in.Rail, evidence)
	if p.CheckoutSessionID != uuid.Nil {
		return h.Collector.sessions.Declined(ctx, d, p.CheckoutSessionID, in.ID, failure)
	}
	return h.Collector.deps.invoices.Declined(ctx, d, p.InvoiceID, in.ID, failure)
}

// newCardMethod is the payment method a new card's successful invoice charge
// saved, read from its holder: the NMI vault the sale created, or the Stripe
// card the PaymentIntent attached. nil when the charge saved nothing.
func (h *CardSaleIntentHandler) newCardMethod(ctx context.Context, in gen.BillingAction, p payments.NMISalePayload, receipt *intents.CollectedReceipt) (*models.PaymentMethod, error) {
	if !p.SavesCard() || receipt == nil {
		return nil, nil
	}
	customer, err := uuid.Parse(p.UserID)
	if err != nil {
		return nil, err
	}
	if desc, ok := custodians.DescriptorOf(p.Instrument.Custodian); ok && desc.CaptureMode == custodians.CaptureTokenIntent {
		return h.tokenVaultMethod(ctx, in, p, customer)
	}
	psp := *in.PspID
	method := &models.PaymentMethod{ID: p.PaymentMethodID, CustomerID: customer, PspID: &psp, Rail: models.Rail(in.Rail)}
	if in.Rail == string(models.RailStripe) {
		if p.Card == nil {
			return nil, errors.New("new Stripe card has no reported facts")
		}
		method.RailCustomerRef, method.RailMethodRef, method.Card, method.Fingerprint = p.Instrument.RailCustomerRef, p.Instrument.RailMethodRef, *p.Card, p.Fingerprint
		return method, nil
	}
	vault := receipt.NMICustomerVaultID()
	vaultAdapter, ok := rails.As[rails.CardVaultAdapter](h.Collector.deps.railsRegistry, models.Rail(in.Rail))
	if !ok {
		return nil, fmt.Errorf("NMI account for the new card's vault: adapter unavailable")
	}
	read, found, err := vaultAdapter.ReadVaultedCard(ctx, rails.PSPTarget{MerchantID: billing.MerchantID(in.MerchantID), ID: psp, Rail: models.Rail(in.Rail)}, vault)
	if err != nil || !found {
		return nil, fmt.Errorf("read the new card's vault %s: found=%v: %v", vault, found, err)
	}
	if read.MethodRef == "" {
		return nil, fmt.Errorf("vault %s holds no card", vault)
	}
	method.RailCustomerRef, method.RailMethodRef, method.Card = vault, read.MethodRef, read.Card
	if p.Card != nil {
		if method.Card.Brand == "" {
			method.Card.Brand = p.Card.Brand
		}
		if method.Card.Last4 == "" {
			method.Card.Last4 = p.Card.Last4
		}
		if method.Card.ExpMonth == 0 && method.Card.ExpYear == 0 {
			method.Card.ExpMonth, method.Card.ExpYear = p.Card.ExpMonth, p.Card.ExpYear
		}
	}
	if b := p.Billing; b != nil {
		var details billing.BillingDetails
		if name := cardguard.CanonicalCardholderName("", b.FirstName, b.LastName); name != "" {
			details.Name = &name
		}
		details.Email = normalize.OptionalString(b.Email)
		details.Phone = normalize.OptionalString(b.Phone)
		details.Address = &billing.BillingAddress{
			Line1:      normalize.OptionalString(b.Address1),
			Line2:      normalize.OptionalString(b.Address2),
			City:       normalize.OptionalString(b.City),
			State:      normalize.OptionalString(b.State),
			PostalCode: normalize.OptionalString(b.Zip),
			Country:    normalize.OptionalString(b.Country),
		}
		method.BillingDetails = models.NormalizeBillingDetails(&details)
	}
	return method, nil
}

// tokenVaultMethod is the card a token-vault sale charged, converted to the
// custodian's durable token. A token intent that expired before its conversion
// leaves the invoice paid with no card kept.
func (h *CardSaleIntentHandler) tokenVaultMethod(ctx context.Context, in gen.BillingAction, p payments.NMISalePayload, customer uuid.UUID) (*models.PaymentMethod, error) {
	_, creds, capture, err := h.Collector.tokenCapture(db.WithCustodianID(ctx, p.Instrument.CustodianID), *in.PspID)
	if err != nil {
		return nil, err
	}
	reference := payments.NMISaleOrderReference(in.ID, p.E2ERunID)
	token, err := capture.ConvertTokenIntent(ctx, creds, custodians.ConvertTokenIntentRequest{
		TokenIntentID:  p.Token,
		IdempotencyKey: "btconv:" + reference,
	})
	if errors.Is(err, custodians.ErrTokenIntentNotFound) {
		h.Log.ErrorContext(ctx, "custodian token intent expired before conversion: the invoice is paid with no card kept", "order_reference", reference)
		return nil, nil
	}
	if errors.Is(err, custodians.ErrTokenOwnershipMismatch) {
		return nil, errors.New("platform vault conversion returned a token outside the merchant container")
	}
	if err != nil {
		return nil, err
	}
	method := &models.PaymentMethod{
		ID: p.PaymentMethodID, CustomerID: customer, Rail: models.Rail(in.Rail),
		RailMethodRef: token.ID, Custodian: p.Instrument.Custodian,
		CustodianID: p.Instrument.CustodianID, Fingerprint: token.Fingerprint, ChargeVia: chargeViaPANProxy,
	}
	if token.Card != nil {
		method.Card = *token.Card
	}
	return method, nil
}

// provisionNetworkToken gives a new custodian-held card its network token when
// the custodian provisions them; never load-bearing.
func (h *CardSaleIntentHandler) provisionNetworkToken(ctx context.Context, in gen.BillingAction, p payments.NMISalePayload, saved *models.PaymentMethod) {
	h.Collector.provisionNetworkToken(ctx, *in.PspID, in.MerchantID, saved.ID, saved.RailMethodRef, payments.NMISaleOrderReference(in.ID, p.E2ERunID))
}

func evidenceText(evidence map[string]any, key string) string {
	switch v := evidence[key].(type) {
	case string:
		return strings.TrimSpace(v)
	case nil:
		return ""
	default:
		return strings.TrimSpace(fmt.Sprint(v))
	}
}

// invoiceFailure is the customer-facing reason an invoice's charge failed.
func invoiceFailure(rail string, evidence map[string]any) *billing.PaymentFailure {
	reason := billing.DeclineProcessingError
	switch {
	case evidence["declined"] == true || evidence["gateway_refused"] == true:
		code := evidenceText(evidence, "localization_id")
		if code == "" {
			code = evidenceText(evidence, "decline_code")
		}
		if code == "" || code == "0" || evidence["gateway_refused"] == true {
			code = evidenceText(evidence, "response_code")
		}
		// The gateway's AVS and CVV letters name the field to correct.
		reason = decline.ClassifyEvidence(decline.Evidence{Rail: rail, Code: code,
			AVS: evidenceText(evidence, "avs_response"), CVV: evidenceText(evidence, "cvv_response")}).Reason
		if decline.ProviderFault(reason) {
			reason = billing.DeclineProcessingError
		}
	case evidence["duplicate_refused"] == true:
		reason = billing.DeclineDuplicateTransaction
	case evidenceText(evidence, "decline_code") == "authentication_required":
		reason = billing.DeclineAuthenticationRequired
	}
	failure := reason.Failure()
	return &failure
}
