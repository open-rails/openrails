package pspimport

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
	"github.com/open-rails/openrails/internal/billingimport"
	"github.com/open-rails/openrails/internal/blocks"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/merchants"
	"github.com/open-rails/openrails/internal/rails"
	"github.com/open-rails/openrails/internal/reconcile"
	"github.com/open-rails/openrails/internal/shared/apperr"
	"github.com/open-rails/openrails/internal/shared/moneyutil"
	"github.com/open-rails/openrails/internal/subscriptionlog"
)

// applyCustomers is how many customers one book carries.
const applyCustomers = 50

// Apply lands the import's linked records through the merchant's book
// (billingimport), a book of whole customers at a time, recorded under this
// import: each customer's cards, its customer object at the PSP, and its
// subscriptions on the provider prices mapping their plans, ended ones as the
// provider ended them. Their history is read from the provider afterwards
// (psp_reads). A book the import refuses is retried one customer at a time,
// so one customer's refusal blocks only its own records. What did not land
// becomes orphans of its causes (handOff).
func (im *Importer) Apply(ctx context.Context, id billing.PSPImportID) error {
	row, err := im.row(ctx, id)
	if err != nil || row.Status != string(billing.PSPImportApplying) {
		return err
	}
	scope, found, err := im.Merchants.PSPScopeByID(ctx, billing.MerchantID(row.MerchantID), pspOf(row))
	if err != nil {
		return err
	}
	if !found {
		return Permanent(errors.New("the import's PSP is no longer declared"))
	}
	prices, pspPrices, err := im.providerPrices(ctx, row)
	if err != nil {
		return err
	}
	l := lander{im: im, row: row, scope: scope, prices: prices, pspPrices: pspPrices, asOf: *row.AsOf}
	after := uuid.Nil
	for {
		customers, err := im.DB.Gen(ctx).ListPSPImportLinkedCustomers(ctx, gen.ListPSPImportLinkedCustomersParams{MerchantID: row.MerchantID, ImportID: row.ID, AfterCustomerID: after, RowLimit: applyCustomers})
		if err != nil {
			return err
		}
		if len(customers) == 0 {
			break
		}
		records, err := im.DB.Gen(ctx).ListPSPImportCustomerRecords(ctx, gen.ListPSPImportCustomerRecordsParams{MerchantID: row.MerchantID, ImportID: row.ID, CustomerIds: customers})
		if err != nil {
			return err
		}
		if err := l.land(ctx, group(records)); err != nil {
			return err
		}
		after = customers[len(customers)-1]
	}
	// Applied, its review queue hands what did not land to its orphans.
	return im.DB.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		d := im.DB.NewWithPgxTx(tx)
		n, err := d.Gen(ctx).SetPSPImportApplied(ctx, gen.SetPSPImportAppliedParams{MerchantID: row.MerchantID, ID: row.ID, AppliedAt: im.now()})
		if err != nil || n == 0 {
			return err
		}
		return im.handOff(ctx, d, row)
	})
}

// priceTerms are a provider price and the terms it caches.
type priceTerms struct {
	id       billing.PriceID
	amount   int64
	currency string
	hours    int
	months   int
}

func termsOf(id string, amount int64, currency string, hours, months *int32) priceTerms {
	t := priceTerms{id: billing.PriceID(id), amount: amount, currency: currency}
	if hours != nil {
		t.hours = int(*hours)
	}
	if months != nil {
		t.months = int(*months)
	}
	return t
}

// providerPrices are the live provider prices mapping the plans the linked
// subscriptions name, by plan. A rail whose subscriptions name no plan
// (CCBill) instead takes every live provider price of the PSP, archived ones
// included, by price.
func (im *Importer) providerPrices(ctx context.Context, row gen.BillingImport) (map[string]priceTerms, map[uuid.UUID]priceTerms, error) {
	var recurring map[uuid.UUID]priceTerms
	// A plan-less rail's subscriptions land on the PSP's recurring prices.
	if !planned[railOf(row)] {
		rows, err := im.DB.Gen(ctx).ListPSPProviderPricesOfPSP(ctx, gen.ListPSPProviderPricesOfPSPParams{MerchantID: row.MerchantID, PspID: pspOf(row)})
		if err != nil {
			return nil, nil, err
		}
		recurring = make(map[uuid.UUID]priceTerms, len(rows))
		for _, r := range rows {
			// A subscription lands only on a recurring price.
			if t := termsOf(r.PublicID, models.DerefInt64(r.Amount), models.DerefStr(r.Currency), r.BillingIntervalHours, r.BillingIntervalMonths); t.period() > 0 {
				recurring[r.ID] = t
			}
		}
	}
	if !planned[railOf(row)] {
		return nil, recurring, nil
	}
	out := map[string]priceTerms{}
	plans, err := im.DB.Gen(ctx).ListPSPImportLinkedPlans(ctx, gen.ListPSPImportLinkedPlansParams{MerchantID: row.MerchantID, ImportID: row.ID})
	if err != nil {
		return nil, nil, err
	}
	refs := make([]string, 0, len(plans))
	for _, p := range plans {
		if p != nil {
			refs = append(refs, *p)
		}
	}
	if len(refs) == 0 {
		return out, recurring, nil
	}
	rows, err := im.DB.Gen(ctx).ListPSPProviderPrices(ctx, gen.ListPSPProviderPricesParams{MerchantID: row.MerchantID, PspID: pspOf(row), Refs: refs})
	if err != nil {
		return nil, nil, err
	}
	for _, r := range rows {
		out[r.Ref] = termsOf(r.PublicID, models.DerefInt64(r.Amount), models.DerefStr(r.Currency), r.BillingIntervalHours, r.BillingIntervalMonths)
	}
	return out, recurring, nil
}

// planned are the rails whose subscriptions name a provider plan or price.
var planned = map[string]bool{"nmi": true, "stripe": true}

// customerGroup is one customer's linked and landed records.
type customerGroup struct {
	customer uuid.UUID
	records  []gen.BillingImportRecord
}

func group(records []gen.BillingImportRecord) []customerGroup {
	var out []customerGroup
	for _, r := range records {
		if r.CustomerID == nil {
			continue
		}
		if len(out) == 0 || out[len(out)-1].customer != *r.CustomerID {
			out = append(out, customerGroup{customer: *r.CustomerID})
		}
		out[len(out)-1].records = append(out[len(out)-1].records, r)
	}
	return out
}

type lander struct {
	im    *Importer
	row   gen.BillingImport
	scope merchants.PSPScope
	// prices map plans to provider prices; pspPrices are a plan-less rail's.
	prices    map[string]priceTerms
	pspPrices map[uuid.UUID]priceTerms
	asOf      time.Time
}

// land lands the groups' linked records as one book. The book records the
// subscriptions' outcomes on their records (they share source ids); the
// customer records it carried land as their customer, and a subscription it
// could not declare is blocked with why.
func (l *lander) land(ctx context.Context, groups []customerGroup) error {
	book, customers, blocked, err := l.declare(groups)
	if err != nil {
		return err
	}
	if len(book.Customers) > 0 {
		_, err = billingimport.Import(ctx, l.im.Log, billingimport.Options{DB: l.im.DB, Rails: l.im.Rails, MerchantID: billing.MerchantID(l.row.MerchantID), Book: book,
			Clock: l.im.Clock, Import: l.row.ID})
	}
	var refusal *apperr.Error
	switch {
	case errors.As(err, &refusal) && refusal.Status < 500 && len(groups) > 1:
		for _, g := range groups {
			if err := l.land(ctx, []customerGroup{g}); err != nil {
				return err
			}
		}
		return nil
	case errors.As(err, &refusal) && refusal.Status < 500:
		for _, g := range groups {
			for _, r := range g.records {
				if r.State == string(billing.PSPImportLinked) {
					blocked[r.ID] = blockedRecord{customer: g.customer, reason: "the book refused this customer: " + refusal.Error()}
				}
			}
		}
		customers = nil
	case err != nil:
		return err
	}
	q := l.im.DB.Gen(ctx)
	if l.scope.Rail == string(models.RailCCBill) {
		for _, g := range groups {
			for _, r := range g.records {
				if billing.PSPImportRecordKind(r.Kind) != billing.PSPImportSubscription {
					continue
				}
				if _, isBlocked := blocked[r.ID]; isBlocked {
					continue
				}
				var data SubscriptionData
				if json.Unmarshal(r.Data, &data) != nil {
					continue
				}
				subacc := strings.TrimSpace(data.Subaccount)
				if subacc == "" && data.Remote != nil {
					subacc = strings.TrimSpace(data.Remote.PlanID)
				}
				if subacc == "" {
					continue
				}
				row, err := q.GetSubscriptionByPSPSubID(ctx, gen.GetSubscriptionByPSPSubIDParams{
					MerchantID:         l.row.MerchantID,
					PspID:              l.scope.ID,
					Rail:               string(models.RailCCBill),
					RailSubscriptionID: refOf(r),
				})
				if err != nil {
					continue
				}
				_, _ = subscriptionlog.SetCCBillSubacc(ctx, q, gen.SetSubscriptionCCBillSubaccParams{
					MerchantID: l.row.MerchantID,
					ID:         row.ID,
					Subacc:     subacc,
					Now:        l.asOf,
				})
			}
		}
	}
	if len(customers) > 0 {
		if err := q.SetPSPImportRecordsLanded(ctx, gen.SetPSPImportRecordsLandedParams{MerchantID: l.row.MerchantID, ImportID: l.row.ID, Ids: customers}); err != nil {
			return err
		}
	}
	return l.im.writeBlocked(ctx, l.row, blocked)
}

// declare is the book of the groups' linked records: each customer's cards
// and customer object at the PSP, and its subscriptions. blocked says why a
// subscription is not in it.
func (l *lander) declare(groups []customerGroup) (billing.DeclaredBilling, []uuid.UUID, map[uuid.UUID]blockedRecord, error) {
	pspID := billing.PSPID(l.scope.ID)
	psp := billing.PSPRef{ID: &pspID}
	book := billing.DeclaredBilling{AsOf: l.asOf, DefaultPSP: psp}
	var customers []uuid.UUID
	blocked := map[uuid.UUID]blockedRecord{}
	for _, g := range groups {
		customer := billing.CustomerID(g.customer)
		book.Customers = append(book.Customers, billing.DeclaredCustomer{Customer: customer})
		if err := l.declarePSPCustomer(&book, customer, g.records); err != nil {
			return book, nil, nil, err
		}
		rebills := rebillsOf(l.scope.Rail, g.records)
		for _, r := range g.records {
			if r.State != string(billing.PSPImportLinked) {
				continue
			}
			switch billing.PSPImportRecordKind(r.Kind) {
			case billing.PSPImportCustomer:
				var data CustomerData
				if err := json.Unmarshal(r.Data, &data); err != nil {
					return book, nil, nil, err
				}
				for _, c := range data.Cards {
					book.PaymentMethods = append(book.PaymentMethods, billing.DeclaredPaymentMethod{SourceID: r.SourceID + ":" + c.MethodRef, Customer: customer,
						Rail: billing.Rail(l.scope.Rail), PSP: psp, RailCustomerRef: refOf(r), RailMethodRef: c.MethodRef})
				}
				customers = append(customers, r.ID)
			case billing.PSPImportSubscription:
				sub, reason, err := l.subscription(customer, r, rebills[rails.SubscriptionKey(l.scope.Rail, refOf(r))])
				if err != nil {
					return book, nil, nil, err
				}
				if reason != "" {
					blocked[r.ID] = blockedRecord{customer: g.customer, reason: reason}
					continue
				}
				book.Subscriptions = append(book.Subscriptions, sub)
			}
		}
	}
	return book, customers, blocked, nil
}

// declarePSPCustomer links the customer to its customer object at a PSP whose
// rail has one (a Stripe cus_), so later provider events on it attribute to
// the customer. Of several, it picks the one a live subscription bills, else
// the newest.
func (l *lander) declarePSPCustomer(book *billing.DeclaredBilling, customer billing.CustomerID, records []gen.BillingImportRecord) error {
	if !rails.HasRemoteCustomer(models.Rail(l.scope.Rail)) {
		return nil
	}
	billed := map[string]bool{}
	var linked []gen.BillingImportRecord
	for _, r := range records {
		switch billing.PSPImportRecordKind(r.Kind) {
		case billing.PSPImportCustomer:
			if r.State == string(billing.PSPImportLinked) {
				linked = append(linked, r)
			}
		case billing.PSPImportSubscription:
			var data SubscriptionData
			if err := json.Unmarshal(r.Data, &data); err != nil {
				return err
			}
			if !data.Ended && r.CustomerRef != nil {
				billed[*r.CustomerRef] = true
			}
		}
	}
	if len(linked) == 0 {
		return nil
	}
	created := func(r gen.BillingImportRecord) time.Time {
		if r.OccurredAt == nil {
			return time.Time{}
		}
		return *r.OccurredAt
	}
	newer := func(a, b gen.BillingImportRecord) bool {
		return created(a).After(created(b)) || created(a).Equal(created(b)) && refOf(a) > refOf(b)
	}
	pick := linked[0]
	for _, r := range linked[1:] {
		if billed[refOf(r)] != billed[refOf(pick)] {
			if billed[refOf(r)] {
				pick = r
			}
			continue
		}
		if newer(r, pick) {
			pick = r
		}
	}
	pspID := billing.PSPID(l.scope.ID)
	book.PSPCustomers = append(book.PSPCustomers, billing.DeclaredPSPCustomer{SourceID: pick.SourceID, Customer: customer, Rail: billing.Rail(l.scope.Rail),
		PSP: billing.PSPRef{ID: &pspID}, RemoteCustomerRef: refOf(pick)})
	return nil
}

// subscription declares one staged subscription on the provider price its
// plan maps to; reason says why it cannot, as for one the provider bills as
// several prices. An ended one ends as the provider states it ended, its
// reason when the provider states one.
func (l *lander) subscription(customer billing.CustomerID, r gen.BillingImportRecord, rebill rebills) (billing.DeclaredSubscription, string, error) {
	var data SubscriptionData
	if err := json.Unmarshal(r.Data, &data); err != nil {
		return billing.DeclaredSubscription{}, "", err
	}
	if data.Items > 1 {
		return billing.DeclaredSubscription{}, fmt.Sprintf("the provider bills it as %d prices, and a subscription lands on one: give it one at the provider", data.Items), nil
	}
	price, reason := l.priceOf(r, data.Plan, data.Stated, rebill, rebill.cadence(data.NextBillingAt))
	if reason != "" {
		return billing.DeclaredSubscription{}, reason, nil
	}
	pspID := billing.PSPID(l.scope.ID)
	sub := billing.DeclaredSubscription{SourceID: r.SourceID, Customer: customer, Price: price.id, Rail: billing.Rail(l.scope.Rail),
		RailSubscriptionID: refOf(r), PSP: billing.PSPRef{ID: &pspID}}
	if data.Ended {
		end := &billing.DeclaredEnd{EndReason: providerEndReason(data.EndKind)}
		if data.EndedAt != nil {
			end.At = *data.EndedAt
		}
		if data.CanceledAt != nil && (end.At.IsZero() || !data.CanceledAt.After(end.At)) && !data.CanceledAt.After(l.asOf) {
			at := *data.CanceledAt
			end.CanceledAt = &at
		}
		sub.End = end
	}
	return sub, "", nil
}

// providerEndReason is the end reason a provider's end kind states, "" for
// none.
func providerEndReason(kind string) billing.EndReason {
	switch kind {
	case "user_canceled":
		return billing.EndReasonUser
	case "chargeback":
		return billing.EndReasonChargeback
	case "payment_failed":
		return billing.EndReasonDunningExhausted
	}
	return ""
}

// blockedRecord is a linked record that did not land: its customer, kept so
// that clearing its cause (a plan mapped) makes it linked again, and why.
type blockedRecord struct {
	customer uuid.UUID
	reason   string
}

// writeBlocked records why linked records did not land.
func (im *Importer) writeBlocked(ctx context.Context, row gen.BillingImport, blocked map[uuid.UUID]blockedRecord) error {
	if len(blocked) == 0 {
		return nil
	}
	p := gen.SetPSPImportRecordLinksParams{MerchantID: row.MerchantID, ImportID: row.ID}
	for id, b := range blocked {
		reason := b.reason
		if len(reason) > 2000 {
			reason = reason[:2000]
		}
		p.Ids, p.States, p.CustomerIds = append(p.Ids, id), append(p.States, string(billing.PSPImportBlocked)), append(p.CustomerIds, b.customer)
		p.LinkedVias, p.Reasons = append(p.LinkedVias, ""), append(p.Reasons, reason)
	}
	return im.DB.Gen(ctx).SetPSPImportRecordLinks(ctx, p)
}

// rebills are a subscription's latest two currency-less charges: the
// latest's amount and when each was.
type rebills struct {
	decimal        string
	at, previousAt time.Time
}

// rebillsOf is each subscription's latest rebills.
func rebillsOf(rail string, records []gen.BillingImportRecord) map[string]rebills {
	out := map[string]rebills{}
	for _, r := range records {
		if r.Kind != string(billing.PSPImportTransaction) || r.SubscriptionRef == nil {
			continue
		}
		var data TransactionData
		if json.Unmarshal(r.Data, &data) != nil || data.Decimal == "" || data.Type != "sale" || !data.Success {
			continue
		}
		ref, at := rails.SubscriptionKey(rail, *r.SubscriptionRef), data.OccurredAt
		switch rb := out[ref]; {
		case at.After(rb.at):
			out[ref] = rebills{decimal: data.Decimal, at: at, previousAt: rb.at}
		case at.Before(rb.at) && at.After(rb.previousAt):
			rb.previousAt = at
			out[ref] = rb
		}
	}
	return out
}

// cadence is how often the subscription rebills, as observed, in whole
// calendar days: from its latest rebill to the next the provider schedules
// (or to the expiry of a canceled one), else between its latest two rebills;
// 0 when unknown. The provider schedules dates, not times: a rebill counts by
// its date, so the time of day it ran never shifts the cadence.
func (rb rebills) cadence(next *time.Time) time.Duration {
	at, previous := calendarDay(rb.at), calendarDay(rb.previousAt)
	switch {
	case rb.at.IsZero():
		return 0
	case next != nil && calendarDay(*next).After(at):
		return calendarDay(*next).Sub(at)
	case !rb.previousAt.IsZero() && at.After(previous):
		return at.Sub(previous)
	}
	return 0
}

// calendarDay is t's date, as the provider stated it (parsed as UTC).
func calendarDay(t time.Time) time.Time { return t.UTC().Truncate(24 * time.Hour) }

// period is a price's billing interval, 0 for a price that does not recur.
// A calendar month counts its average length.
func (t priceTerms) period() time.Duration {
	if t.months > 0 {
		return time.Duration(t.months) * 730 * time.Hour
	}
	return time.Duration(t.hours) * time.Hour
}

// agrees reports whether an observed cadence is the price's interval, give
// or take a tenth of it (at least two days): calendar months and date-only
// provider schedules drift by days.
func (t priceTerms) agrees(cadence time.Duration) bool {
	period := t.period()
	tolerance := max(period/10, 48*time.Hour)
	diff := cadence - period
	return -tolerance <= diff && diff <= tolerance
}

// priceOf is the provider price a subscription lands on, or why it has none.
// A plan lands on the live provider price mapping it. A plan-less (CCBill)
// subscription lands on the price picked for it by hand, else on the one
// recurring provider price of the PSP its latest rebill's USD accounting
// amount equals, whose interval agrees with the cadence it rebills at when
// that is known; one that never rebilled, on the terms it signed up for. A
// PSP with a price in another currency matches none: an accounting amount
// cannot tell which it bills.
func (l *lander) priceOf(r gen.BillingImportRecord, plan string, stated *StatedTerms, rebill rebills, cadence time.Duration) (priceTerms, string) {
	if planned[l.scope.Rail] {
		if plan == "" {
			return priceTerms{}, "the provider names no plan for it"
		}
		if price, ok := l.prices[plan]; ok {
			return price, ""
		}
		return priceTerms{}, blocks.UnmappedPlanReason(plan)
	}
	const pick = "pick its price with LinkPSPImport prices"
	if r.ManualPriceID != nil {
		if price, ok := l.pspPrices[*r.ManualPriceID]; ok {
			return price, ""
		}
		return priceTerms{}, "its picked price is no longer a live recurring provider price of this PSP: " + pick
	}
	terms := "its latest rebill"
	if rebill.decimal == "" && stated != nil && stated.Decimal != "" {
		terms, rebill.decimal, cadence = "its signup's recurring amount", stated.Decimal, time.Duration(stated.IntervalHours)*time.Hour
	}
	if rebill.decimal == "" {
		return priceTerms{}, "it has no rebill: 0 match among this PSP's recurring provider prices; " + pick
	}
	var match []priceTerms
	accountingCurrency := l.accountingCurrency()
	for _, t := range l.pspPrices {
		if why := accountingCurrencyMismatch(accountingCurrency, t.currency); why != "" {
			return priceTerms{}, why + "; " + pick
		}
		minor, err := moneyutil.DecimalToRailMinor(t.currency, rebill.decimal)
		if err != nil {
			continue
		}
		if native, err := moneyutil.RailMinorToNative(t.currency, minor); err == nil && native == t.amount && (cadence == 0 || t.agrees(cadence)) {
			match = append(match, t)
		}
	}
	if len(match) != 1 {
		every := ""
		if cadence > 0 {
			every = fmt.Sprintf(" every %d days", int(cadence/(24*time.Hour)))
		}
		return priceTerms{}, fmt.Sprintf("%s %s%s: %d match among this PSP's recurring provider prices; %s", terms, rebill.decimal, every, len(match), pick)
	}
	return match[0], ""
}

// AccountingCurrencyProvider is optionally implemented by rails whose import
// exports report amounts in a fixed accounting currency (e.g., CCBill DataLink
// reporting USD regardless of the billed currency).
type AccountingCurrencyProvider interface {
	ImportAccountingCurrency() string
}

func (l *lander) accountingCurrency() string {
	if l.im != nil && l.im.Rails != nil {
		if p, ok := rails.As[AccountingCurrencyProvider](l.im.Rails, models.Rail(l.scope.Rail)); ok {
			return p.ImportAccountingCurrency()
		}
	}
	return reconcile.CCBillAccountingCurrency
}

// accountingCurrencyMismatch refuses an export's accounting amount as an
// amount in another currency: it is no billed amount there.
func accountingCurrencyMismatch(accountingCurrency, local string) string {
	if accountingCurrency != "" && !strings.EqualFold(local, accountingCurrency) {
		return fmt.Sprintf("CCBill DataLink reports a %s accounting amount, not a billed amount in %s", accountingCurrency, local)
	}
	return ""
}
