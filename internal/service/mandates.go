package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/catalog"
	"github.com/open-rails/openrails/internal/billingfact"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/hostevents"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/modules/invoices/usage"
	"github.com/open-rails/openrails/internal/modules/ledger"
	"github.com/open-rails/openrails/internal/modules/payments"
	"github.com/open-rails/openrails/internal/modules/payments/charge"
	"github.com/open-rails/openrails/internal/modules/subscriptions"
	"github.com/open-rails/openrails/internal/pagination"
	"github.com/open-rails/openrails/internal/shared/apperr"
	"github.com/open-rails/openrails/internal/shared/moneyutil"
	"github.com/open-rails/openrails/internal/shared/uuidutil"
)

// ErrMandateNotFound answers a mandate that is not the customer's live one.
var ErrMandateNotFound = apperr.New(http.StatusNotFound, billing.CodeResourceNotFound, "mandate not found")

// openUsageInvoiceLimit bounds the open usage invoices a revocation stops: each
// is a closed billing window, so a customer has a few.
const openUsageInvoiceLimit = 100

// ListMandates is one page of the customer's live charge mandates, newest first.
func (s *Service) ListMandates(ctx context.Context, customer billing.CustomerID, page billing.PageRequest) (billing.ListPage[billing.Mandate], error) {
	ctx, release, err := s.pin(ctx)
	if err != nil {
		return billing.ListPage[billing.Mandate]{}, err
	}
	defer release()
	mid, err := merchant.Require(ctx)
	if err != nil {
		return billing.ListPage[billing.Mandate]{}, err
	}
	limit, err := pagination.Limit(page)
	if err != nil {
		return billing.ListPage[billing.Mandate]{}, err
	}
	type position struct {
		At time.Time `json:"a"`
		I  uuid.UUID `json:"i"`
	}
	var after position
	present, err := pagination.Decode(page.Cursor, &after)
	if err != nil {
		return billing.ListPage[billing.Mandate]{}, err
	}
	params := gen.ListLiveAgreementsPageParams{MerchantID: mid.UUID(), CustomerID: customer.UUID(), RowLimit: pagination.Fetch(limit)}
	if present {
		params.AfterAt, params.AfterID = &after.At, &after.I
	}
	rows, err := s.rt.DB.Gen(ctx).ListLiveAgreementsPage(ctx, params)
	if err != nil {
		return billing.ListPage[billing.Mandate]{}, err
	}
	cut := pagination.Cut(rows, limit, func(m gen.BillingMandate) any { return position{At: m.CreatedAt, I: m.ID} })
	items, err := s.mandates(ctx, customer, cut.Items)
	return billing.ListPage[billing.Mandate]{Items: items, HasMore: cut.HasMore, Next: cut.Next}, err
}

// mandates are mandates as their customer reads them: the stored-credential
// record enriched with the card and, for a recurring one, its subscription's
// terms.
func (s *Service) mandates(ctx context.Context, customer billing.CustomerID, rows []gen.BillingMandate) ([]billing.Mandate, error) {
	mid, err := merchant.Require(ctx)
	if err != nil {
		return nil, err
	}
	var methodIDs, subIDs []uuid.UUID
	for _, m := range rows {
		if m.PaymentMethodID != nil {
			methodIDs = append(methodIDs, *m.PaymentMethodID)
		}
		if m.SubscriptionID != nil {
			subIDs = append(subIDs, *m.SubscriptionID)
		}
	}
	cards := map[uuid.UUID]*billing.CardDetails{}
	if len(methodIDs) > 0 {
		methods, err := s.rt.DB.Gen(ctx).ListCustomerPaymentMethodsByIDs(ctx, gen.ListCustomerPaymentMethodsByIDsParams{MerchantID: mid.UUID(), Ids: methodIDs, CustomerID: customer.UUID()})
		if err != nil {
			return nil, err
		}
		for _, pm := range methods {
			cards[pm.ID] = models.CardFromColumns(pm.CardBrand, pm.CardLast4, pm.CardExpMonth, pm.CardExpYear).Details()
		}
	}
	subs := map[uuid.UUID]billing.Subscription{}
	if len(subIDs) > 0 {
		page, err := s.rt.CustomerSubscriptionService.ListCustomerSubscriptions(ctx, customer.String(), subscriptions.GetSubscriptionsFilters{IDs: subIDs}, billing.PageRequest{Limit: len(subIDs)})
		if err != nil {
			return nil, err
		}
		for _, sub := range page.Items {
			view, err := sub.View()
			if err != nil {
				return nil, err
			}
			subs[view.ID.UUID()] = view
		}
	}
	out := make([]billing.Mandate, 0, len(rows))
	for _, m := range rows {
		a := payments.MandateView(m)
		a.CreatedAt = a.CreatedAt.UTC()
		if a.AcceptedAt != nil {
			at := a.AcceptedAt.UTC()
			a.AcceptedAt = &at
		}
		if a.EndedAt != nil {
			at := a.EndedAt.UTC()
			a.EndedAt = &at
		}
		if m.PaymentMethodID != nil {
			a.Card = cards[*m.PaymentMethodID]
		}
		if m.SubscriptionID != nil {
			sub, ok := subs[*m.SubscriptionID]
			terms := &billing.MandateSubscription{ID: billing.SubscriptionID(*m.SubscriptionID)}
			if ok {
				var err error
				if terms.Product, terms.NextChargeAt, err = mandateTerms(sub, terms); err != nil {
					return nil, err
				}
				if sub.Price != nil {
					currency := sub.Price.Currency
					a.Currency = &currency
				}
			}
			a.Subscription = terms
		}
		out = append(out, a)
	}
	return out, nil
}

// mandateTerms fills what a subscription charges: its amount every
// interval, next at its period's end while it renews.
func mandateTerms(sub billing.Subscription, terms *billing.MandateSubscription) (string, *time.Time, error) {
	product := ""
	if sub.Product != nil {
		product = sub.Product.DisplayName
	}
	if sub.Price != nil {
		quantity := int64(1)
		if sub.Quantity != nil && *sub.Quantity > 0 {
			quantity = int64(*sub.Quantity)
		}
		code := string(sub.Price.Currency)
		unit, err := moneyutil.ParseMoney(code, sub.Price.UnitAmount)
		if err != nil {
			return "", nil, err
		}
		if terms.Amount, err = moneyutil.FormatMoney(unit*quantity, code); err != nil {
			return "", nil, err
		}
		terms.BillingIntervalHours = sub.Price.BillingIntervalHours
		terms.BillingIntervalMonths = sub.Price.BillingIntervalMonths
	}
	if sub.CancelAtPeriodEnd || sub.Status == billing.SubscriptionEnded || sub.CurrentPeriodEndsAt == nil {
		return product, nil, nil
	}
	next := sub.CurrentPeriodEndsAt.UTC()
	return product, &next, nil
}

// RevokeMandate revokes one of the customer's live charge mandates: the
// merchant charges its card under it no more. A recurring one cancels its
// subscription at the period's end, through the customer's own cancel; when
// that cannot run (a provider-billed schedule while the merchant's
// destructive actions are disarmed) nothing is revoked. An unscheduled one
// bills the usage owed until now in each currency as an open usage invoice
// the customer pays themselves, stops collecting every open usage invoice,
// and leaves each balance only what it holds until the customer sets a
// default card again.
// The merchant hears mandate.revoked; the customer gets the confirmation.
func (s *Service) RevokeMandate(ctx context.Context, customer billing.CustomerID, id billing.MandateID) (billing.MandateRevocation, error) {
	ctx, release, err := s.pin(ctx)
	if err != nil {
		return billing.MandateRevocation{}, err
	}
	defer release()
	mid, err := merchant.Require(ctx)
	if err != nil {
		return billing.MandateRevocation{}, err
	}
	m, err := s.rt.DB.Gen(ctx).GetLiveAgreement(ctx, gen.GetLiveAgreementParams{MerchantID: mid.UUID(), ID: id.UUID(), CustomerID: customer.UUID()})
	switch {
	case db.IsNotFound(err):
		return billing.MandateRevocation{}, ErrMandateNotFound
	case err != nil:
		return billing.MandateRevocation{}, err
	}
	out := billing.MandateRevocation{UsageInvoices: []billing.Invoice{}}
	switch billing.MandateKind(m.Kind) {
	case billing.MandateRecurring:
		if out.Subscription, err = s.revokeRecurring(ctx, customer, m); err != nil {
			return billing.MandateRevocation{}, err
		}
	case billing.MandateUnscheduled:
		if out.UsageInvoices, err = s.revokeUnscheduled(ctx, customer, m); err != nil {
			return billing.MandateRevocation{}, err
		}
	default:
		return billing.MandateRevocation{}, ErrMandateNotFound
	}
	revoked, err := s.rt.DB.Gen(ctx).GetMandate(ctx, gen.GetMandateParams{MerchantID: mid.UUID(), ID: m.ID})
	if err != nil {
		return billing.MandateRevocation{}, err
	}
	views, err := s.mandates(ctx, customer, []gen.BillingMandate{revoked})
	if err != nil {
		return billing.MandateRevocation{}, err
	}
	out.Mandate = views[0]
	return out, nil
}

// ReconsentMandate resolves one mandate awaiting the customer's fresh consent
// (status requires_reconsent, after its card was reissued under another brand):
// runs a customer-present verification on the card's account, ends the waiting
// mandate as brand_changed, records a new active mandate citing the fresh
// verification lineage and acceptance instant, and wakes a subscription waiting
// on that recurring mandate.
func (s *Service) ReconsentMandate(ctx context.Context, customer billing.CustomerID, id billing.MandateID, requestKey string) (billing.Mandate, error) {
	ctx, release, err := s.pin(ctx)
	if err != nil {
		return billing.Mandate{}, err
	}
	defer release()
	rt, err := s.runtime()
	if err != nil {
		return billing.Mandate{}, err
	}
	mid, err := merchant.Require(ctx)
	if err != nil {
		return billing.Mandate{}, err
	}
	m, err := rt.DB.Gen(ctx).GetMandate(ctx, gen.GetMandateParams{MerchantID: mid.UUID(), ID: id.UUID()})
	if db.IsNotFound(err) || (err == nil && m.CustomerID != customer.UUID()) {
		return billing.Mandate{}, ErrMandateNotFound
	}
	if err != nil {
		return billing.Mandate{}, err
	}
	if m.Status != payments.MandateStatusRequiresReconsent {
		return billing.Mandate{}, apperr.Conflictf("mandate is %s and does not require re-consent", m.Status)
	}
	if m.PaymentMethodID == nil {
		return billing.Mandate{}, ErrPaymentMethodNotUsable
	}
	methodID := *m.PaymentMethodID
	method, err := s.liveMethod(ctx, mid.UUID(), customer.UUID(), methodID)
	if err != nil {
		return billing.Mandate{}, err
	}
	kind := charge.Agreement(m.Kind)
	lineage, err := s.verifyMandate(ctx, method, m.PspID, kind, requestKey)
	if err != nil {
		return billing.Mandate{}, err
	}
	if lineage.InitialTransactionID == "" {
		return billing.Mandate{}, ErrPaymentMethodEditUnsupported
	}
	now := s.now()
	var replacement gen.BillingMandate
	err = rt.DB.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		d := rt.DB.NewWithPgxTx(tx)
		q := d.Gen(ctx)
		locked, err := q.GetPaymentMethodForUpdate(ctx, gen.GetPaymentMethodForUpdateParams{MerchantID: mid.UUID(), ID: methodID})
		if err != nil {
			return err
		}
		if locked.CustomerID != customer.UUID() || !payments.Chargeable(locked) {
			return ErrPaymentMethodNotUsable
		}
		if err := payments.RecordAttempt(ctx, q, payments.Attempt{
			MerchantID: mid.UUID(), CustomerID: customer.UUID(), PSPID: m.PspID, Rail: m.Rail,
			Kind: payments.AttemptKindVerify, Approved: true, TransactionID: lineage.InitialTransactionID,
			PaymentMethodID: &methodID, Step: "verify:" + string(kind), At: now,
			TokenType: payments.DefaultTokenType(m.Rail, locked.Custodian),
		}); err != nil {
			return err
		}
		awaiting, err := payments.MandatesAwaitingConsent(ctx, q, mid.UUID(), methodID)
		if err != nil {
			return err
		}
		var target *gen.BillingMandate
		for i := range awaiting {
			if awaiting[i].ID == m.ID {
				target = &awaiting[i]
				break
			}
		}
		if target == nil {
			return apperr.Conflictf("mandate %s is no longer awaiting re-consent", id)
		}
		replacement, err = payments.ReconsentMandate(ctx, q, *target, lineage, now)
		if err != nil {
			return err
		}
		if target.Kind == string(charge.AgreementRecurring) && target.SubscriptionID != nil {
			return subscriptions.WakeSubscriptionForReplacedMethod(ctx, d, mid.UUID(), *target.SubscriptionID, methodID, now, rt.SubscriptionLifecycleService.ProviderCancelScheduler())
		}
		return nil
	})
	if err != nil {
		return billing.Mandate{}, err
	}
	views, err := s.mandates(ctx, customer, []gen.BillingMandate{replacement})
	if err != nil {
		return billing.Mandate{}, err
	}
	return views[0], nil
}

// revokeRecurring cancels the agreement's subscription at the period's end,
// as the customer's own cancel does, then revokes the agreement.
func (s *Service) revokeRecurring(ctx context.Context, customer billing.CustomerID, m gen.BillingMandate) (*billing.Subscription, error) {
	sub, err := s.rt.SubscriptionRepo.GetByID(ctx, *m.SubscriptionID)
	if err != nil {
		return nil, err
	}
	if sub.Status != models.StatusEnded && !sub.CancelAtPeriodEnd {
		if err := s.CancelSubscriptionForCustomer(ctx, customer, sub, "payment agreement revoked"); err != nil {
			return nil, err
		}
	}
	page, err := s.rt.CustomerSubscriptionService.ListCustomerSubscriptions(ctx, customer.String(), subscriptions.GetSubscriptionsFilters{IDs: []uuid.UUID{sub.ID}}, billing.PageRequest{Limit: 1})
	if err != nil || len(page.Items) == 0 {
		return nil, errors.Join(err, errors.New("revoked agreement: subscription not found"))
	}
	view, err := page.Items[0].View()
	if err != nil {
		return nil, err
	}
	var currency *catalog.Currency
	if view.Price != nil {
		currency = &view.Price.Currency
	}
	if err := s.endAgreement(ctx, m, currency, nil); err != nil {
		return nil, err
	}
	return &view, nil
}

// revokeUnscheduled bills the usage owed until now in every currency, then in
// one transaction revokes the agreement, stops collecting every open usage
// invoice, limits every balance to what it holds and tells the customer what
// it owes in each currency. The default card stays.
func (s *Service) revokeUnscheduled(ctx context.Context, customer billing.CustomerID, m gen.BillingMandate) ([]billing.Invoice, error) {
	mid, err := merchant.Require(ctx)
	if err != nil {
		return nil, err
	}
	now := s.now()
	currencies, err := s.rt.DB.Gen(ctx).ListCustomerMoneyCurrencies(ctx, gen.ListCustomerMoneyCurrenciesParams{MerchantID: mid.UUID(), CustomerID: customer.UUID()})
	if err != nil {
		return nil, err
	}
	var billed []uuid.UUID
	for _, currency := range currencies {
		// A merchant's own units are never owed.
		if ledger.IsMerchantUnit(currency) {
			continue
		}
		// What the customer's usage cost is billed before the agreement ends.
		invoice, err := s.rt.LedgerService.BillUsageNow(ctx, customer.UUID(), currency, now)
		if err != nil {
			return nil, err
		}
		if invoice != nil {
			billed = append(billed, invoice.ID)
		}
	}
	err = s.endAgreement(ctx, m, nil, func(ctx context.Context, q *gen.Queries) error {
		if err := q.RevokeCustomerCollection(ctx, gen.RevokeCustomerCollectionParams{MerchantID: mid.UUID(), CustomerID: customer.UUID(), Now: now}); err != nil {
			return err
		}
		// Each balance now spends only what it holds, watched as a prepaid one.
		for _, currency := range currencies {
			if err := db.MarkBalanceChanged(ctx, q, mid.UUID(), customer.UUID(), currency); err != nil {
				return err
			}
		}
		open, err := q.ListOpenUsageInvoices(ctx, gen.ListOpenUsageInvoicesParams{MerchantID: mid.UUID(), CustomerID: customer.UUID(), RowLimit: openUsageInvoiceLimit})
		if err != nil {
			return err
		}
		failure := billing.PaymentFailure{Reason: payments.AgreementRequiredCode, Message: "The customer revoked the agreement to charge its card for usage; it pays this invoice itself."}
		type owed struct {
			due    int64
			latest uuid.UUID
		}
		var owing []string
		byCurrency := map[string]*owed{}
		for _, o := range open {
			d := byCurrency[o.Currency]
			if d == nil {
				d = &owed{}
				byCurrency[o.Currency] = d
				owing = append(owing, o.Currency)
			}
			d.due += usage.Due(o)
			d.latest = o.ID
			if o.CollectionMethod != "charge_automatically" || o.NextCollectionAttemptAt == nil && o.DunningWait != nil {
				continue
			}
			if err := usage.StopCollection(ctx, q, mid.UUID(), o.ID, failure, now); err != nil {
				return err
			}
		}
		// The customer hears what it owes in each currency, or, owing
		// nothing, that the agreement ended.
		if len(owing) == 0 {
			return s.recordAgreementRevoked(ctx, q, m, models.NotificationData{Reason: "agreement_revoked", EffectiveAt: &now}, now)
		}
		for _, currency := range owing {
			d := byCurrency[currency]
			data := models.NotificationData{Reason: "agreement_revoked", Currency: catalog.Currency(currency), EffectiveAt: &now, InvoiceID: billing.InvoiceID(d.latest)}
			if d.due > 0 {
				due := d.due
				data.AmountDue = &due
			}
			if err := s.recordAgreementRevoked(ctx, q, m, data, now); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	invoices := make([]billing.Invoice, 0, len(billed))
	for _, id := range billed {
		invoice, err := s.GetInvoice(ctx, InvoiceActor{Customer: customer}, billing.InvoiceID(id))
		if err != nil {
			return nil, err
		}
		invoices = append(invoices, *invoice)
	}
	return invoices, nil
}

// recordAgreementRevoked tells the customer its unscheduled agreement ended:
// one fact per currency it owes in (data.Currency), else one.
func (s *Service) recordAgreementRevoked(ctx context.Context, q *gen.Queries, m gen.BillingMandate, data models.NotificationData, now time.Time) error {
	raw, err := json.Marshal(data)
	if err != nil {
		return err
	}
	parts := []string{string(models.NotificationAgreementRevoked), m.MerchantID.String(), m.ID.String()}
	if data.Currency != "" {
		parts = append(parts, string(data.Currency))
	}
	_, err = billingfact.Record(ctx, q, billingfact.Fact{
		ID:         uuidutil.DerivedV7(uuidutil.TimeOf(m.ID), uuidutil.DeterministicNamespace, uuidutil.Name(parts...)),
		MerchantID: m.MerchantID, CustomerID: m.CustomerID, EventType: string(models.NotificationAgreementRevoked), Data: raw, CreatedAt: now,
	})
	return err
}

// endAgreement revokes the agreement and tells the merchant, with the kind's
// own writes (also), in one transaction; currency is what a recurring one
// charged in. also runs first: an unscheduled revocation locks the customer
// before the mandate, in the order a settlement recording an agreement takes
// them (mandates.RecordStored).
func (s *Service) endAgreement(ctx context.Context, m gen.BillingMandate, currency *catalog.Currency, also func(context.Context, *gen.Queries) error) error {
	now := s.now()
	return s.rt.DB.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		q := gen.New(tx)
		if also != nil {
			if err := also(ctx, q); err != nil {
				return err
			}
		}
		n, err := q.EndMandate(ctx, gen.EndMandateParams{MerchantID: m.MerchantID, ID: m.ID, Reason: string(billing.MandateEndCustomerRevoked), Now: now})
		if err != nil {
			return err
		}
		if n == 0 {
			return ErrMandateNotFound
		}
		event := billing.MandateHostEvent{MandateID: billing.MandateID(m.ID), Kind: billing.MandateKind(m.Kind), CustomerID: billing.CustomerID(m.CustomerID), Currency: currency, RevokedAt: now}
		if m.SubscriptionID != nil {
			sub := billing.SubscriptionID(*m.SubscriptionID)
			event.SubscriptionID = &sub
		}
		raw, err := json.Marshal(event)
		if err != nil {
			return err
		}
		return hostevents.Record(ctx, q, hostevents.Fact{MerchantID: m.MerchantID, EventType: "mandate.revoked", SubjectType: "mandate", SubjectID: m.ID,
			OccurredAt: now, Data: raw, DedupeKey: "mandate.revoked:" + m.ID.String()})
	})
}

// CancelSubscriptionForCustomer is the customer's own cancel at the
// period's end. Destructive arming and the card-removal budget never refuse it.
// reason is the system's, kept on the cancel decision; the customer's own
// cancel has none.
func (s *Service) CancelSubscriptionForCustomer(ctx context.Context, customer billing.CustomerID, sub *models.Subscription, reason string) error {
	if sub == nil || customer.IsZero() || sub.CustomerID != customer.UUID() {
		return subscriptions.ErrSubscriptionNotFound
	}
	rt, err := s.runtime()
	if err != nil {
		return err
	}
	if rt.SubscriptionRepo == nil {
		return fmt.Errorf("subscription service unavailable")
	}
	current, err := rt.SubscriptionRepo.GetByID(ctx, sub.ID)
	if err != nil {
		return err
	}
	if current.CustomerID != customer.UUID() || current.MerchantID != sub.MerchantID {
		return subscriptions.ErrSubscriptionNotFound
	}
	sub = current
	if sub.Status == models.StatusEnded || (sub.CancelAtPeriodEnd && sub.CollectionPolicy != models.CollectionPolicyNMISchedule) {
		return nil
	}
	if !sub.Status.Live() {
		return subscriptions.ErrSubscriptionNotActive
	}

	ctx = db.WithPSPID(ctx, sub.PspID)
	err = s.cancelForCustomer(ctx, customer, sub, reason)
	if sub.CancelAtPeriodEnd && errors.Is(err, subscriptions.ErrSubscriptionNotActive) {
		return nil
	}
	return err
}

// cancelForCustomer records the cancel at once, admitted against the
// destructive-action breaker. A provider-billed schedule is stopped by a
// durable provider intent committed with it, scheduled before expiry when the
// rail supports a cancellation undo window.
func (s *Service) cancelForCustomer(ctx context.Context, customer billing.CustomerID, sub *models.Subscription, reason string) error {
	if s.rt.CustomerSubscriptionService == nil {
		return fmt.Errorf("user subscription service unavailable")
	}
	return s.rt.CustomerSubscriptionService.CancelCustomerSubscription(ctx, customer.String(), sub.ID, reason)
}
