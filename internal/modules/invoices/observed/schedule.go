package observed

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/incidents"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/shared/calendarutil"
	"github.com/open-rails/openrails/internal/shared/moneyutil"
	"github.com/open-rails/openrails/internal/subscriptionlog"
)

// Terms are a provider-run subscription's recurring terms from a due on:
// what each cycle bills for all its seats, on its price, over a cadence of
// whole days or calendar months.
type Terms struct {
	SubscriptionID, PriceID uuid.UUID
	Amount                  int64
	Currency                string
	// FromDue is the first due the terms govern.
	FromDue time.Time
	// Anchor is the day a calendar cadence keeps across shorter months;
	// zero counts from FromDue.
	Anchor        time.Time
	Hours, Months int
}

// AcceptTerms records recurring provider terms under source. Earlier versions
// (FromDue before the subscription's current terms_due_at) are inserted into
// subscription_changes without overwriting newer terms on the subscription row,
// so any arrival order converges to the same timeline. A second confirmed
// change for the same or later cycle supersedes the current terms; a replay of
// a source or identical terms is idempotent.
func AcceptTerms(ctx context.Context, d *db.DB, source string, t Terms, now time.Time) error {
	t.FromDue = t.FromDue.UTC().Truncate(time.Microsecond)
	anchor := t.FromDue
	if !t.Anchor.IsZero() {
		anchor = t.Anchor.UTC().Truncate(time.Microsecond)
	}
	if t.SubscriptionID == uuid.Nil || t.PriceID == uuid.Nil || t.Amount <= 0 || t.FromDue.IsZero() || !validCadence(t.Hours, t.Months) ||
		strings.TrimSpace(source) == "" || len(source) > 512 {
		return errors.New("accepted provider terms are incomplete")
	}
	if err := ValidTimebase(anchor, t.FromDue, t.Hours, t.Months); err != nil {
		return err
	}
	currency := moneyutil.NormalizeCurrency(t.Currency)
	if err := moneyutil.RequireFiatCurrency(currency); err != nil {
		return err
	}
	hours, err := int32Value(t.Hours)
	if err != nil {
		return errors.New("accepted provider terms cadence is out of range")
	}
	months, err := int32Value(t.Months)
	if err != nil {
		return errors.New("accepted provider terms cadence is out of range")
	}
	mid, err := merchant.Require(ctx)
	if err != nil {
		return err
	}
	q := d.Gen(ctx)
	row, err := q.GetSubscriptionByIDForUpdate(ctx, gen.GetSubscriptionByIDForUpdateParams{MerchantID: mid.UUID(), ID: t.SubscriptionID})
	if err != nil {
		return err
	}
	versions, err := q.ListSubscriptionTerms(ctx, gen.ListSubscriptionTermsParams{MerchantID: mid.UUID(), SubscriptionIds: []uuid.UUID{t.SubscriptionID}})
	if err != nil {
		return err
	}
	sortTermsVersions(versions)
	for _, stored := range versions {
		sameTerms := stored.PriceID == t.PriceID && stored.Amount == t.Amount && stored.Currency == currency &&
			stored.FromDueAt.Equal(t.FromDue) && stored.AnchorAt.Equal(anchor) &&
			stored.CadenceHours == hours && stored.CadenceMonths == months
		if stored.Source == source {
			if !sameTerms {
				return ErrConflict
			}
			return nil
		}
		if sameTerms {
			return nil
		}
	}
	if row.TermsDueAt != nil && t.FromDue.Before(row.TermsDueAt.UTC()) {
		nextDue := row.TermsDueAt.UTC()
		for _, stored := range versions {
			if stored.FromDueAt.After(t.FromDue) && stored.FromDueAt.Before(nextDue) {
				nextDue = stored.FromDueAt.UTC()
			}
		}
		_, err = d.Qx(ctx).Exec(ctx,
			`INSERT INTO billing.subscription_changes (
				merchant_id, subscription_id, kind, occurred_at,
				from_source, from_price_id, from_amount, from_currency,
				from_cadence_hours, from_cadence_months, from_anchor_at, from_due_at, to_due_at
			) VALUES ($1, $2, 'terms', $3, $4, $5, $6, $7, $8, $9, $10, $11, $12)`,
			mid.UUID(), t.SubscriptionID, now,
			source, t.PriceID, t.Amount, currency,
			hours, months, anchor, t.FromDue, nextDue,
		)
		return err
	}
	return subscriptionlog.AcceptTerms(ctx, q, gen.AcceptSubscriptionTermsParams{MerchantID: mid.UUID(), SubscriptionID: t.SubscriptionID, Source: source,
		DueAt: t.FromDue, AnchorAt: anchor, CadenceHours: hours, CadenceMonths: months, PriceID: t.PriceID, Amount: t.Amount, Currency: currency, Now: now})
}

// sortTermsVersions orders accepted terms versions ascending by FromDueAt so
// schedule lookups are independent of the order versions were accepted.
func sortTermsVersions(versions []gen.ListSubscriptionTermsRow) {
	slices.SortStableFunc(versions, func(a, b gen.ListSubscriptionTermsRow) int {
		if !a.FromDueAt.Equal(b.FromDueAt) {
			if a.FromDueAt.Before(b.FromDueAt) {
				return -1
			}
			return 1
		}
		if (a.ToDueAt == nil) != (b.ToDueAt == nil) {
			if a.ToDueAt == nil {
				return 1
			}
			return -1
		}
		if a.ToDueAt != nil && !a.ToDueAt.Equal(*b.ToDueAt) {
			if a.ToDueAt.Before(*b.ToDueAt) {
				return -1
			}
			return 1
		}
		return 0
	})
}

// ValidTimebase reports whether a version's anchor counts its cadence to its
// first due: the same instant, or a calendar day a month cadence keeps.
func ValidTimebase(anchor, fromDue time.Time, hours, months int) error {
	if anchor.Equal(fromDue) {
		return nil
	}
	if months == 0 || anchor.IsZero() || anchor.After(fromDue) {
		return errors.New("accepted calendar anchor contradicts its cadence")
	}
	_, err := scheduleBoundaryIndex(anchor, hours, months, fromDue)
	return err
}

// SeedSchedule freezes the future recurring agreement when an accepted initial
// invoice is fulfilled. The caller supplies its accepted provider cadence and
// recurring amount (which can differ from the initial charge). It must
// never be called to reconstruct a schedule from today's subscription period.
func SeedSchedule(ctx context.Context, d *db.DB, invoiceID, subscriptionID uuid.UUID, firstDue time.Time, cadenceHours int, recurringAmount int64, now time.Time) error {
	return SeedScheduleCadence(ctx, d, invoiceID, subscriptionID, firstDue, nil, cadenceHours, 0, recurringAmount, now)
}

// SeedScheduleCadence freezes an accepted provider amendment without turning
// its native calendar months into estimated hours: the terms of the
// subscription's line on the invoice, from firstDue.
func SeedScheduleCadence(ctx context.Context, d *db.DB, invoiceID, subscriptionID uuid.UUID, firstDue time.Time, calendarAnchor *time.Time, cadenceHours, cadenceMonths int, recurringAmount int64, now time.Time) error {
	mid, err := merchant.Require(ctx)
	if err != nil {
		return err
	}
	q := d.Gen(ctx)
	invoice, err := q.GetInvoice(ctx, gen.GetInvoiceParams{MerchantID: mid.UUID(), ID: invoiceID})
	if err != nil {
		return err
	}
	if invoice.CollectionOwner != OwnerNMISchedule && invoice.CollectionOwner != OwnerProvider || invoice.PspID == nil {
		return errors.New("accepted schedule invoice has no provider collection owner")
	}
	sub, err := q.GetSubscriptionByIDForUpdate(ctx, gen.GetSubscriptionByIDForUpdateParams{MerchantID: mid.UUID(), ID: subscriptionID})
	if err != nil || strings.TrimSpace(models.DerefStr(sub.RailSubscriptionID)) == "" {
		return errors.New("accepted schedule requires its provider agreement reference")
	}
	line, err := q.GetInvoiceLineBySubscription(ctx, gen.GetInvoiceLineBySubscriptionParams{MerchantID: mid.UUID(), InvoiceID: invoiceID, SubscriptionID: subscriptionID})
	if err != nil {
		return fmt.Errorf("accepted schedule subscription line: %w", err)
	}
	if line.PriceID == nil || line.ProductID == nil {
		return errors.New("accepted schedule line must identify its product and price")
	}
	t := Terms{SubscriptionID: subscriptionID, PriceID: *line.PriceID, Amount: recurringAmount, Currency: invoice.Currency, FromDue: firstDue, Hours: cadenceHours, Months: cadenceMonths}
	if calendarAnchor != nil {
		if calendarAnchor.IsZero() {
			return errors.New("accepted calendar schedule anchor contradicts its cadence")
		}
		t.Anchor = *calendarAnchor
	}
	return AcceptTerms(ctx, d, "order:"+invoiceID.String(), t, now)
}

// ScheduleReceipt is an executed provider attempt together with a verified
// schedule boundary. Retry counters and changed retry dates are not evidence.
type ScheduleReceipt struct {
	TransactionID             string
	Amount                    int64
	Currency                  string
	OccurredAt, NextBillingAt time.Time
	// DueAt is the billing day the provider says a declined attempt was for.
	DueAt    time.Time
	Approved bool
	// Announced: NextBillingAt is the provider's own next date after this
	// charge (a CCBill callback), which checkCadence holds to the terms.
	// ChargeDay is the provider's date of the charge, when it states one.
	Announced bool
	ChargeDay time.Time
	// HistoryOnly reports that the caller's live read already confirmed the
	// provider holds no active billing schedule (ended at the provider or
	// paused), so a receipt with no accepted terms lands as settled history
	// without inferring a cycle obligation.
	HistoryOnly bool
}

// SourceCycle is the bill identity of a provider schedule's cycle: one bill
// per accepted version and due.
const SourceCycle = "provider_cycle"

// ScheduleBill resolves a receipt to a previously accepted cycle. A receipt
// already placed replays to its invoice: an approved one is its payment's, a
// declined one the one its attempt names, even after the provider moves its
// next billing date or OpenRails recovers the cycle. New ambiguous receipts
// remain unresolved; a transaction ID alone never creates an obligation.
func ScheduleBill(ctx context.Context, d *db.DB, sub *models.Subscription, receipt ScheduleReceipt) (Bill, error) {
	receipt.OccurredAt = receipt.OccurredAt.UTC().Truncate(time.Microsecond)
	if sub == nil || receipt.TransactionID == "" || receipt.OccurredAt.IsZero() {
		return Bill{}, errors.New("provider cycle receipt is incomplete")
	}
	q := d.Gen(ctx)
	var placed gen.BillingInvoice
	var ok bool
	var err error
	if receipt.Approved {
		placed, ok, err = receiptInvoice(ctx, q, sub, receipt.TransactionID)
		if source := models.DerefStr(placed.SourceKind); source != SourceCycle && source != SourceUnpricedRenewal {
			ok = false
		}
	} else {
		placed, ok, err = declineInvoice(ctx, q, sub, receipt.TransactionID)
	}
	if err != nil {
		return Bill{}, err
	}
	if ok {
		if !sameID(placed.SubscriptionID, &sub.ID) {
			return Bill{}, ErrConflict
		}
		return recorded(ctx, q, placed)
	}
	// Settle or link against an already-open provider_cycle invoice covering
	// this receipt's window even if terms_due_at has already moved to the next cycle.
	if sub.Status.Live() && !receipt.HistoryOnly {
		if openInv, ok, err := openCycleInvoiceForReceipt(ctx, q, sub, receipt); err != nil {
			return Bill{}, err
		} else if ok {
			return recorded(ctx, q, openInv)
		}
	}
	versions, err := q.ListSubscriptionTerms(ctx, gen.ListSubscriptionTermsParams{MerchantID: sub.MerchantID, SubscriptionIds: []uuid.UUID{sub.ID}})
	if err != nil {
		return Bill{}, err
	}
	sortTermsVersions(versions)
	if receipt.Approved && receipt.Announced && len(versions) > 0 {
		if versions, err = checkCadence(ctx, d, sub, versions, receipt); err != nil {
			return Bill{}, err
		}
		sortTermsVersions(versions)
	}
	var terms gen.ListSubscriptionTermsRow
	var due time.Time
	var lead bool
	var paidDues []time.Time
	matches, paid := 0, false
	for i, candidate := range versions {
		if _, _, err := termsTimebase(candidate); err != nil {
			return Bill{}, err
		}
		attempt := receipt
		if !attempt.Approved && attempt.Amount == 0 {
			attempt.Amount, attempt.Currency = candidate.Amount, candidate.Currency
		}
		if attempt.Amount != candidate.Amount || !strings.EqualFold(attempt.Currency, candidate.Currency) {
			continue
		}
		if i == 0 {
			if leadDue, ok, lerr := leadCycleForReceipt(ctx, q, sub, candidate, receipt); lerr != nil {
				return Bill{}, lerr
			} else if ok {
				leadPaid := false
				if paidStart, perr := q.LatestPaidRenewalStart(ctx, gen.LatestPaidRenewalStartParams{MerchantID: sub.MerchantID, SubscriptionID: sub.ID}); perr == nil {
					leadPaid = !paidStart.UTC().Truncate(24 * time.Hour).Before(leadDue.UTC().Truncate(24 * time.Hour))
				} else if !db.IsNotFound(perr) {
					return Bill{}, perr
				}
				if !attempt.Approved && leadPaid {
					paid = true
					paidDues = append(paidDues, leadDue)
					continue
				}
				matches++
				terms, due, lead = candidate, leadDue, true
				continue
			}
		}
		var candidateDue time.Time
		allowEarlySkew := matches == 0
		if attempt.Approved {
			candidateDue, err = approvedReceiptCycle(candidate, attempt, allowEarlySkew)
		} else {
			unpaid, uerr := firstUnsettledCycle(ctx, q, sub, candidate)
			if uerr != nil {
				return Bill{}, uerr
			}
			candidateDue, err = declinedReceiptCycle(candidate, unpaid, attempt, allowEarlySkew)
		}
		if err != nil && !errors.Is(err, errNoCycle) && !errors.Is(err, ErrCyclePaid) {
			return Bill{}, err
		}
		paid = paid || errors.Is(err, ErrCyclePaid)
		if errors.Is(err, errNoCycle) || i+1 < len(versions) && (!candidateDue.Before(versions[i+1].FromDueAt) || !receipt.OccurredAt.Before(versions[i+1].FromDueAt.UTC().Truncate(24*time.Hour))) {
			continue
		}
		if err != nil {
			paidDues = append(paidDues, candidateDue)
			continue
		}
		matches++
		terms, due, lead = candidate, candidateDue, false
	}
	if len(versions) == 0 && sub.PriceID == uuid.Nil {
		// No price and so no accepted terms: the provider's own receipt
		// is the renewal.
		return unpricedRenewal(ctx, q, sub, receipt)
	}
	if matches == 0 && paid {
		out := &CyclePaidError{}
		if len(paidDues) == 1 {
			out.Due = paidDues[0]
		}
		return Bill{}, out
	}
	if matches != 1 {
		return Bill{}, errors.New(ReasonScheduleVersionUnproven)
	}
	return cycleBill(ctx, q, sub, terms, due, lead)
}

// checkCadence holds a provider's own next billing date to the terms in force
// then. On their cadence, a day either side for the provider's zone, it
// resolves the subscription's off-cadence incident. One cycle after the
// charge's day but off the cadence, the provider moved its billing date: the
// same terms are accepted from that next date, and the charge is billed as
// before it (paying a declined cycle a moved retry settles). Any other cycle
// length raises its OffCadence incident, one item per charge; the charge is billed
// as any is. It answers the terms as they now stand.
func checkCadence(ctx context.Context, d *db.DB, sub *models.Subscription, versions []gen.ListSubscriptionTermsRow, receipt ScheduleReceipt) ([]gen.ListSubscriptionTermsRow, error) {
	v := versions[0]
	for _, c := range versions {
		if !c.FromDueAt.After(receipt.NextBillingAt) {
			v = c
		}
	}
	anchor, _, err := termsTimebase(v)
	if err != nil || v.CadenceMonths > 0 || receipt.NextBillingAt.IsZero() {
		return versions, nil // a provider dating its own next charge bills in days
	}
	q, cause := d.Gen(ctx), "subscription:"+sub.ID.String()
	hours := int(v.CadenceHours)
	for _, skew := range []time.Duration{0, -24 * time.Hour, 24 * time.Hour} {
		if _, err := scheduleBoundaryIndex(anchor, hours, 0, receipt.NextBillingAt.Add(skew)); err == nil {
			_, err := incidents.Resolve(ctx, q, sub.MerchantID, incidents.SubscriptionTerms, &sub.PspID, OffCadence+cause)
			return versions, err
		}
	}
	day, slack := receipt.OccurredAt.UTC().Truncate(24*time.Hour), 24*time.Hour
	if !receipt.ChargeDay.IsZero() {
		day, slack = receipt.ChargeDay.UTC().Truncate(24*time.Hour), 0
	}
	next, cycle := receipt.NextBillingAt.UTC().Truncate(24*time.Hour), time.Duration(hours)*time.Hour
	if (next.Sub(day) - cycle).Abs() <= slack {
		err := AcceptTerms(ctx, d, "rebased:"+receipt.TransactionID, Terms{SubscriptionID: sub.ID, PriceID: v.PriceID, Amount: v.Amount, Currency: v.Currency,
			FromDue: next, Hours: hours}, receipt.OccurredAt)
		if err != nil {
			return versions, err
		}
		return q.ListSubscriptionTerms(ctx, gen.ListSubscriptionTermsParams{MerchantID: sub.MerchantID, SubscriptionIds: []uuid.UUID{sub.ID}})
	}
	action := fmt.Sprintf("Subscription %s's provider bills it every %d days, its accepted terms every %d: charge %s names its next billing on %s. "+
		"Map it to the price its provider bills, or correct the price.", billing.SubscriptionID(sub.ID), int(next.Sub(day)/(24*time.Hour)), hours/24,
		receipt.TransactionID, next.Format(time.DateOnly))
	evidence, err := json.Marshal(map[string]any{"subscription_id": billing.SubscriptionID(sub.ID).String(), "transaction_id": receipt.TransactionID,
		"next_billing_at": next, "cadence_hours": hours})
	if err != nil {
		return versions, err
	}
	_, err = incidents.Raise(ctx, q, incidents.Incident{Merchant: sub.MerchantID, Type: incidents.SubscriptionTerms, PSP: &sub.PspID, Subject: OffCadence + cause,
		Action: action, Evidence: evidence}, incidents.Item{Key: receipt.TransactionID, Body: evidence})
	return versions, err
}

// cycleBill is the bill of the cycle due at due on terms: their amount on
// their price, named and owned as the subscription's last bill of the
// price's product named and owned it. lead also takes exact cadence cycles
// before the terms' first due: NMI rolls next_billing_at forward across
// consecutive declined cycles, so an unpaid cycle reconstructed from history
// can lie multiple cycles before the first accepted next_billing_at.
func cycleBill(ctx context.Context, q *gen.Queries, sub *models.Subscription, terms gen.ListSubscriptionTermsRow, due time.Time, lead bool) (Bill, error) {
	hours, months := int(terms.CadenceHours), int(terms.CadenceMonths)
	anchor, offset, err := termsTimebase(terms)
	if err != nil {
		return Bill{}, err
	}
	var index int
	if lead {
		if idx, ok := leadBoundaryIndex(anchor, hours, months, offset, due); ok {
			index = idx
		} else {
			if index, err = scheduleBoundaryIndex(anchor, hours, months, due); err != nil {
				return Bill{}, err
			}
			if index < offset {
				return Bill{}, ErrConflict
			}
		}
	} else {
		if index, err = scheduleBoundaryIndex(anchor, hours, months, due); err != nil {
			return Bill{}, err
		}
		if index < offset {
			return Bill{}, ErrConflict
		}
	}
	line, err := renewalLine(ctx, q, sub, terms)
	if err != nil {
		return Bill{}, err
	}
	return Bill{PSPID: sub.PspID, CustomerID: sub.CustomerID, SubscriptionID: &sub.ID, Owner: string(sub.CollectionPolicy), Kind: "renewal",
		SourceKind: SourceCycle, SourceKey: cycleSourceKey(sub.ID, terms.Source, due), ProviderReference: sub.RailSubscriptionID,
		Currency: terms.Currency, Total: terms.Amount, PeriodStart: due, PeriodEnd: scheduleBoundary(anchor, hours, months, index+1), DueAt: due,
		Lines: []Line{line}}, nil
}

// renewalLine is a renewal's line on terms. Its name, ownership and access
// are the subscription's last line of the product: what was accepted, never
// a rename since.
func renewalLine(ctx context.Context, q *gen.Queries, sub *models.Subscription, terms gen.ListSubscriptionTermsRow) (Line, error) {
	price, err := q.GetPriceByID(ctx, gen.GetPriceByIDParams{MerchantID: sub.MerchantID, ID: terms.PriceID})
	if err != nil {
		return Line{}, err
	}
	seats := int64(1)
	if sub.Quantity != nil && *sub.Quantity > 0 {
		seats = int64(*sub.Quantity)
	}
	line := Line{PriceID: &price.ID, ProductID: &price.ProductID, Quantity: sub.Quantity, UnitAmount: terms.Amount / seats, Amount: terms.Amount}
	if terms.CadenceHours > 0 {
		hours := int(terms.CadenceHours)
		line.BillingIntervalHours = &hours
	}
	last, err := q.GetSubscriptionLastLine(ctx, gen.GetSubscriptionLastLineParams{MerchantID: sub.MerchantID, SubscriptionID: sub.ID, ProductID: price.ProductID})
	switch {
	case err == nil:
		line.Description, line.Ownership, line.ClaimKey = last.Description, models.DerefStr(last.Ownership), models.DerefStr(last.ClaimKey)
		line.AccessDurationHours, line.ProviderAccessDefault = models.DerefIntPtr(last.AccessDurationHours), last.ProviderAccessDefault
		return line, nil
	case !db.IsNotFound(err):
		return Line{}, err
	}
	// No bill of it yet: the product's name and the subscription's access.
	line.Description = "Subscription"
	if product, err := q.GetProductByID(ctx, gen.GetProductByIDParams{MerchantID: sub.MerchantID, ID: price.ProductID}); err == nil && strings.TrimSpace(product.DisplayName) != "" {
		line.Description = product.DisplayName
	} else if err != nil && !db.IsNotFound(err) {
		return Line{}, err
	}
	line.AccessDurationHours, line.ProviderAccessDefault = sub.AccessDurationHoursSnapshot, sub.ProviderAccessDefaultSnapshot
	return line, nil
}

var errNoCycle = errors.New("provider receipt matches no accepted cycle")

// OffCadence prefixes the subscription.terms subject of a provider billing a
// subscription on another cadence than its accepted terms.
const OffCadence = "off_cadence:"

// ErrCyclePaid is a provider decline of a cycle already paid that no attempt
// places: it bills nothing. A placed decline replays to its invoice.
// ScheduleBill answers it as a *CyclePaidError.
var ErrCyclePaid = errors.New("the declined cycle is already paid: it bills nothing")

// CyclePaidError is ErrCyclePaid of the cycle due at Due, zero when no one
// accepted version proves which.
type CyclePaidError struct{ Due time.Time }

func (e *CyclePaidError) Error() string { return ErrCyclePaid.Error() }
func (e *CyclePaidError) Unwrap() error { return ErrCyclePaid }

// firstUnsettledCycle is the index, from the version's first, of its earliest
// cycle after the subscription's latest paid renewal, whoever collected it (a
// provider receipt or OpenRails' own decline recovery).
func firstUnsettledCycle(ctx context.Context, q *gen.Queries, sub *models.Subscription, terms gen.ListSubscriptionTermsRow) (int, error) {
	hours, months := int(terms.CadenceHours), int(terms.CadenceMonths)
	anchor, offset, err := termsTimebase(terms)
	if err != nil {
		return 0, err
	}
	index := 0
	paid, err := q.LatestPaidRenewalStart(ctx, gen.LatestPaidRenewalStartParams{MerchantID: sub.MerchantID, SubscriptionID: sub.ID})
	switch {
	case err == nil:
		if !paid.Before(terms.FromDueAt) {
			index = max(boundaryAfter(anchor, hours, months, paid)-offset, 0)
		}
	case !db.IsNotFound(err):
		return 0, err
	}
	// The cycles before the renewal the subscription is due were passed over
	// unbilled when collection resumed after a pause: none is unsettled.
	if due := sub.CurrentPeriodEndsAt; due != nil {
		if floor, err := scheduleBoundaryIndex(anchor, hours, months, *due); err == nil && floor-offset > index {
			index = floor - offset
		}
	}
	return index, nil
}

// boundaryAfter is the index of the cadence's first boundary on a day after t's.
func boundaryAfter(first time.Time, hours, months int, t time.Time) int {
	day := t.UTC().Truncate(24 * time.Hour)
	first = first.UTC()
	index := 0
	if months > 0 {
		index = max(((day.Year()-first.Year())*12+int(day.Month()-first.Month()))/months-1, 0)
	} else if hours > 0 {
		index = max(int(day.Sub(first)/(time.Duration(hours)*time.Hour))-1, 0)
	}
	for !scheduleBoundary(first, hours, months, index).Truncate(24 * time.Hour).After(day) {
		index++
	}
	return index
}

func cycleSourceKey(subscriptionID uuid.UUID, termsSource string, due time.Time) string {
	version := sha256.Sum256([]byte(termsSource))
	return fmt.Sprintf("%s:%x:%s", subscriptionID, version[:16], due.UTC().Format(time.RFC3339Nano))
}

// cycleForReceiptTime resolves the cadence cycle index and due instant on terms
// whose [due, nextDue) window contains at's UTC day, with index >= offset.
// When allowEarlySkew is true and the cadence spans more than 2 days, a receipt
// dated 1 UTC day before FromDueAt (e.g. NMI merchant local-time vs UTC skew)
// resolves to the version's first due boundary.
func cycleForReceiptTime(terms gen.ListSubscriptionTermsRow, at time.Time, allowEarlySkew bool) (int, time.Time, error) {
	first, offset, err := termsTimebase(terms)
	if err != nil {
		return 0, time.Time{}, err
	}
	hours, months := int(terms.CadenceHours), int(terms.CadenceMonths)
	day := at.UTC().Truncate(24 * time.Hour)
	fromDay := terms.FromDueAt.UTC().Truncate(24 * time.Hour)
	if day.Before(fromDay) {
		if allowEarlySkew && (months > 0 || hours > 48) && fromDay.Sub(day) == 24*time.Hour {
			return offset, scheduleBoundary(first, hours, months, offset), nil
		}
		return 0, time.Time{}, errNoCycle
	}
	index := max(boundaryAfter(first, hours, months, day)-1, offset)
	due := scheduleBoundary(first, hours, months, index)
	end := scheduleBoundary(first, hours, months, index+1)
	if day.Before(due.Truncate(24*time.Hour)) || !day.Before(end.Truncate(24*time.Hour)) {
		return 0, time.Time{}, errNoCycle
	}
	return index, due, nil
}

// approvedReceiptCycle resolves an approved schedule charge directly to the
// cycle whose cadence window contains receipt.OccurredAt so attribution is
// independent of arrival order and mutable subscription period state. When
// receipt.NextBillingAt names a boundary on the cadence (allowing ±1-day
// merchant-timezone skew on cycles > 48h), the receipt must fall strictly
// before it and after the version's first due.
func approvedReceiptCycle(terms gen.ListSubscriptionTermsRow, receipt ScheduleReceipt, allowEarlySkew bool) (time.Time, error) {
	first, offset, err := termsTimebase(terms)
	if err != nil {
		return time.Time{}, err
	}
	hours, months := int(terms.CadenceHours), int(terms.CadenceMonths)
	day := receipt.OccurredAt.UTC().Truncate(24 * time.Hour)
	if next, berr := scheduleBoundaryIndexWithSkew(first, hours, months, receipt.NextBillingAt); berr == nil {
		nextDue := scheduleBoundary(first, hours, months, next)
		if next < offset+1 || !day.Before(nextDue.Truncate(24*time.Hour)) {
			return time.Time{}, errNoCycle
		}
		index, due, cerr := cycleForReceiptTime(terms, receipt.OccurredAt, allowEarlySkew)
		if cerr != nil || index >= next {
			return time.Time{}, errNoCycle
		}
		return due, nil
	}
	_, due, cerr := cycleForReceiptTime(terms, receipt.OccurredAt, allowEarlySkew)
	return due, cerr
}

// declinedReceiptCycle is the unpaid cycle a decline attempted: the billing
// day the provider names, when it is an unpaid day of the accepted cadence,
// else the unpaid cycle whose window holds the attempt. A decline of a cycle
// of the version already paid is ErrCyclePaid, with that cycle's due.
func declinedReceiptCycle(terms gen.ListSubscriptionTermsRow, unpaid int, receipt ScheduleReceipt, allowEarlySkew bool) (time.Time, error) {
	first, offset, err := termsTimebase(terms)
	if err != nil {
		return time.Time{}, err
	}
	hours, months := int(terms.CadenceHours), int(terms.CadenceMonths)
	if !receipt.DueAt.IsZero() {
		index, err := scheduleBoundaryIndexWithSkew(first, hours, months, receipt.DueAt)
		switch {
		case err != nil || index < offset:
			return time.Time{}, errNoCycle
		case index < offset+unpaid:
			return scheduleBoundary(first, hours, months, index), ErrCyclePaid
		}
		return scheduleBoundary(first, hours, months, index), nil
	}
	// NMI declines each cycle on its own day while nothing pays the earlier
	// ones: the attempt is the unpaid cycle its day falls in.
	day := receipt.OccurredAt.UTC().Truncate(24 * time.Hour)
	firstDay := scheduleBoundary(first, hours, months, offset).Truncate(24 * time.Hour)
	if day.Before(firstDay) {
		if allowEarlySkew && (months > 0 || hours > 48) && firstDay.Sub(day) == 24*time.Hour {
			day = firstDay
		} else {
			return time.Time{}, errNoCycle
		}
	}
	index := offset + unpaid
	if day.Before(scheduleBoundary(first, hours, months, index).Truncate(24 * time.Hour)) {
		paid := offset
		for paid+1 < index && !day.Before(scheduleBoundary(first, hours, months, paid+1).Truncate(24*time.Hour)) {
			paid++
		}
		return scheduleBoundary(first, hours, months, paid), ErrCyclePaid
	}
	for !day.Before(scheduleBoundary(first, hours, months, index+1).Truncate(24 * time.Hour)) {
		index++
	}
	return scheduleBoundary(first, hours, months, index), nil
}

// termsTimebase is a version's anchor and the index of its first due on it:
// a calendar version keeps its original day, one counting from its first due
// is at index 0.
func termsTimebase(terms gen.ListSubscriptionTermsRow) (time.Time, int, error) {
	hours, months := int(terms.CadenceHours), int(terms.CadenceMonths)
	if !validCadence(hours, months) || terms.FromDueAt.IsZero() || ValidTimebase(terms.AnchorAt, terms.FromDueAt, hours, months) != nil {
		return time.Time{}, 0, ErrConflict
	}
	index, err := scheduleBoundaryIndex(terms.AnchorAt, hours, months, terms.FromDueAt)
	return terms.AnchorAt.UTC(), index, err
}

// CalendarScheduleAnchor proves a future amendment boundary on the original
// immutable calendar agreement; a clamped February date never replaces its day.
func CalendarScheduleAnchor(terms gen.ListSubscriptionTermsRow, boundary time.Time) (*time.Time, error) {
	anchor, offset, err := termsTimebase(terms)
	if err != nil || terms.CadenceMonths == 0 {
		return nil, ErrConflict
	}
	index, err := scheduleBoundaryIndex(anchor, int(terms.CadenceHours), int(terms.CadenceMonths), boundary)
	if err != nil || index < offset {
		return nil, ErrConflict
	}
	return &anchor, nil
}

// NextScheduledDue is the first due instant of sub's accepted provider terms
// after t, read without locks: when the provider bills next. ok is false
// without accepted terms that date it.
func NextScheduledDue(ctx context.Context, q *gen.Queries, sub *models.Subscription, t time.Time) (time.Time, bool, error) {
	if sub == nil || sub.RailSubscriptionID == "" {
		return time.Time{}, false, nil
	}
	versions, err := q.ListSubscriptionTerms(ctx, gen.ListSubscriptionTermsParams{MerchantID: sub.MerchantID, SubscriptionIds: []uuid.UUID{sub.ID}})
	if err != nil {
		return time.Time{}, false, err
	}
	sortTermsVersions(versions)
	for i, terms := range versions {
		// A version governs from its first due until the next one's.
		later := i+1 < len(versions)
		if later && !versions[i+1].FromDueAt.After(t) {
			continue
		}
		anchor, index, err := termsTimebase(terms)
		if err != nil {
			return time.Time{}, false, nil
		}
		hours, months := int(terms.CadenceHours), int(terms.CadenceMonths)
		if hours > 0 {
			index = max(index, int(t.Sub(anchor)/(time.Duration(hours)*time.Hour)))
		} else {
			index = max(index, ((t.Year()-anchor.Year())*12+int(t.Month()-anchor.Month()))/months-1)
		}
		next := scheduleBoundary(anchor, hours, months, index)
		for !next.After(t) {
			index++
			next = scheduleBoundary(anchor, hours, months, index)
		}
		if later && versions[i+1].FromDueAt.Before(next) {
			next = versions[i+1].FromDueAt.UTC()
		}
		return next, true, nil
	}
	return time.Time{}, false, nil
}

// NMI and CCBill expose billing days. Match that declared boundary to the
// immutable accepted cadence; do not round an arbitrary changed retry date or
// infer from the subscription's mutable paid-through value.
func validCadence(hours, months int) bool {
	return hours > 0 && int64(hours) <= math.MaxInt64/int64(time.Hour) && hours%24 == 0 && months == 0 || hours == 0 && months > 0 && months <= 1200
}

// Calendar boundaries retain the original day (clamped in shorter months), so
// a January 31 schedule returns to March 31 after February's shorter month.
func scheduleBoundary(first time.Time, hours, months, index int) time.Time {
	first = first.UTC()
	if months == 0 {
		return first.Add(time.Duration(index) * time.Duration(hours) * time.Hour)
	}
	return calendarutil.AddMonths(first, index*months)
}

func scheduleBoundaryIndex(first time.Time, hours, months int, boundary time.Time) (int, error) {
	if !validCadence(hours, months) || boundary.IsZero() {
		return 0, errors.New("provider receipt lacks a verified accepted schedule boundary")
	}
	anchor, target := first.UTC().Truncate(24*time.Hour), boundary.UTC().Truncate(24*time.Hour)
	index := 0
	if months > 0 {
		delta := (target.Year()-anchor.Year())*12 + int(target.Month()-anchor.Month())
		if delta < 0 || delta%months != 0 {
			return 0, errors.New("provider schedule boundary differs from accepted calendar cadence")
		}
		index = delta / months
	} else {
		period := time.Duration(hours) * time.Hour
		delta := target.Sub(anchor)
		if delta < 0 || delta%period != 0 {
			return 0, errors.New("provider schedule boundary differs from accepted cadence")
		}
		index = int(delta / period)
	}
	if !scheduleBoundary(first, hours, months, index).Truncate(24 * time.Hour).Equal(target) {
		return 0, errors.New("provider schedule boundary differs from accepted billing day")
	}
	return index, nil
}

// leadBoundaryIndex matches boundary strictly before offset on the exact
// accepted cadence (e.g. offset-1, offset-2 for consecutive declined NMI
// cycles before the first observed next_billing_at).
func leadBoundaryIndex(first time.Time, hours, months, offset int, boundary time.Time) (int, bool) {
	if !validCadence(hours, months) || boundary.IsZero() {
		return 0, false
	}
	anchor, target := first.UTC().Truncate(24*time.Hour), boundary.UTC().Truncate(24*time.Hour)
	var index int
	if months > 0 {
		delta := (target.Year()-anchor.Year())*12 + int(target.Month()-anchor.Month())
		if delta%months != 0 {
			return 0, false
		}
		index = delta / months
	} else {
		period := time.Duration(hours) * time.Hour
		delta := target.Sub(anchor)
		if delta%period != 0 {
			return 0, false
		}
		index = int(delta / period)
	}
	if index >= offset {
		return 0, false
	}
	return index, scheduleBoundary(first, hours, months, index).Truncate(24 * time.Hour).Equal(target)
}

// scheduleBoundaryIndexWithSkew matches boundary to a cadence boundary,
// allowing ±1-day merchant-timezone vs UTC skew on cadences longer than 48h.
func scheduleBoundaryIndexWithSkew(first time.Time, hours, months int, boundary time.Time) (int, error) {
	idx, err := scheduleBoundaryIndex(first, hours, months, boundary)
	if err == nil || (months == 0 && hours <= 48) {
		return idx, err
	}
	for _, skew := range []time.Duration{-24 * time.Hour, 24 * time.Hour} {
		if idx, serr := scheduleBoundaryIndex(first, hours, months, boundary.Add(skew)); serr == nil {
			return idx, nil
		}
	}
	return 0, err
}

// SourceUnpricedRenewal is the bill identity of a provider renewal of a
// subscription whose price is unknown: one bill per provider transaction.
const SourceUnpricedRenewal = "provider_unpriced_renewal"

// unpricedRenewalCap bounds the period a provider's next billing date gives an
// unpriced renewal: no rail rebills less often than yearly.
const unpricedRenewalCap = 366 * 24 * time.Hour

// unpricedRenewal is the bill of an approved provider renewal of a
// subscription whose price its source did not record: the provider's amount
// on a line naming the product alone, paying from the charge to the
// provider's next billing date. It adds no MRR (no price) and no schedule is
// inferred from it. A decline, or a receipt without a next billing date,
// stays unknown.
func unpricedRenewal(ctx context.Context, q *gen.Queries, sub *models.Subscription, receipt ScheduleReceipt) (Bill, error) {
	next := receipt.NextBillingAt.UTC().Truncate(time.Microsecond)
	if !receipt.Approved || receipt.Amount <= 0 || receipt.Currency == "" || !next.After(receipt.OccurredAt) {
		return Bill{}, ErrPriceUnknown
	}
	if limit := receipt.OccurredAt.Add(unpricedRenewalCap); next.After(limit) {
		next = limit
	}
	description := "Subscription"
	if product, err := q.GetProductByID(ctx, gen.GetProductByIDParams{MerchantID: sub.MerchantID, ID: sub.ProductID}); err == nil && strings.TrimSpace(product.DisplayName) != "" {
		description = product.DisplayName
	} else if err != nil && !db.IsNotFound(err) {
		return Bill{}, err
	}
	// Derive period start deterministically from the receipt timestamp so
	// out-of-order arrivals produce identical bills regardless of mutable
	// subscription period state.
	start := receipt.OccurredAt
	product := sub.ProductID
	return Bill{PSPID: sub.PspID, CustomerID: sub.CustomerID, SubscriptionID: &sub.ID, Owner: string(sub.CollectionPolicy), Kind: "renewal",
		SourceKind: SourceUnpricedRenewal, SourceKey: receipt.TransactionID, ProviderReference: sub.RailSubscriptionID,
		Currency: moneyutil.NormalizeCurrency(receipt.Currency), Total: receipt.Amount,
		PeriodStart: start, PeriodEnd: next, DueAt: start,
		Lines: []Line{{ProductID: &product, Description: description, UnitAmount: receipt.Amount, Amount: receipt.Amount, ProviderAccessDefault: true}}}, nil
}

// CycleInvoice is the bill of an NMI schedule's cycle due at due, on the
// terms in force then: the invoice NMI's own receipt of that cycle records,
// recorded unpaid here when no receipt has. A dunning case OpenRails opens
// without a decline of NMI's (a proven skip, a resumed renewal) runs on it.
// The first terms also bill the cycle NMI's record was in when they were
// accepted from its next charge: the unpaid one a first read resumes.
// ErrNoTerms when no accepted terms date the cycle.
func CycleInvoice(ctx context.Context, d *db.DB, sub *models.Subscription, due, now time.Time) (gen.BillingInvoice, error) {
	q := d.Gen(ctx)
	versions, err := q.ListSubscriptionTerms(ctx, gen.ListSubscriptionTermsParams{MerchantID: sub.MerchantID, SubscriptionIds: []uuid.UUID{sub.ID}})
	if err != nil {
		return gen.BillingInvoice{}, err
	}
	sortTermsVersions(versions)
	for i, terms := range versions {
		if i+1 < len(versions) && !versions[i+1].FromDueAt.After(due) {
			continue
		}
		bill, err := cycleBill(ctx, q, sub, terms, due.UTC(), i == 0)
		if err != nil {
			return gen.BillingInvoice{}, err
		}
		result, err := Record(ctx, d, bill, now)
		return result.Invoice, err
	}
	return gen.BillingInvoice{}, ErrNoTerms
}

// ErrNoTerms is a cycle no accepted terms date: OpenRails bills nothing for it.
var ErrNoTerms = errors.New("no accepted terms date the cycle")

// PaidCycleBill resolves the existing paid renewal invoice for sub's cycle due
// at due so a late-arriving decline for an already-paid cycle still attaches to
// that invoice (payment_attempts.invoice_id) regardless of arrival order.
func PaidCycleBill(ctx context.Context, d *db.DB, sub *models.Subscription, due time.Time) (uuid.UUID, Bill, bool, error) {
	if sub == nil || due.IsZero() {
		return uuid.Nil, Bill{}, false, nil
	}
	q := d.Gen(ctx)
	paidStatus := "paid"
	subOrigin := "subscription"
	rows, err := q.ListInvoicesPage(ctx, gen.ListInvoicesPageParams{
		MerchantID:     sub.MerchantID,
		SubscriptionID: &sub.ID,
		Status:         &paidStatus,
		Origin:         &subOrigin,
		RowLimit:       20,
	})
	if err != nil {
		return uuid.Nil, Bill{}, false, err
	}
	dueDay := due.UTC().Truncate(24 * time.Hour)
	var matched *gen.BillingInvoice
	for i := range rows {
		inv := rows[i]
		if models.DerefStr(inv.SubscriptionBillKind) != "renewal" || inv.PeriodStartsAt == nil {
			continue
		}
		if !inv.PeriodStartsAt.UTC().Truncate(24 * time.Hour).Equal(dueDay) {
			continue
		}
		if matched == nil || (models.DerefStr(inv.SourceKind) == SourceCycle && models.DerefStr(matched.SourceKind) != SourceCycle) {
			c := inv
			matched = &c
		}
	}
	if matched == nil {
		return uuid.Nil, Bill{}, false, nil
	}
	bill, err := recorded(ctx, q, *matched)
	if err != nil {
		return uuid.Nil, Bill{}, false, err
	}
	return matched.ID, bill, true, nil
}

// openCycleInvoiceForReceipt finds an existing open provider_cycle invoice on
// sub whose cycle window holds receipt (or whose due day matches receipt.DueAt).
func openCycleInvoiceForReceipt(ctx context.Context, q *gen.Queries, sub *models.Subscription, receipt ScheduleReceipt) (gen.BillingInvoice, bool, error) {
	if sub == nil || receipt.OccurredAt.IsZero() {
		return gen.BillingInvoice{}, false, nil
	}
	openStatus := "open"
	subOrigin := "subscription"
	rows, err := q.ListInvoicesPage(ctx, gen.ListInvoicesPageParams{
		MerchantID:     sub.MerchantID,
		SubscriptionID: &sub.ID,
		Status:         &openStatus,
		Origin:         &subOrigin,
		RowLimit:       20,
	})
	if err != nil {
		return gen.BillingInvoice{}, false, err
	}
	day := receipt.OccurredAt.UTC().Truncate(24 * time.Hour)
	var dueDay time.Time
	if !receipt.DueAt.IsZero() {
		dueDay = receipt.DueAt.UTC().Truncate(24 * time.Hour)
	}
	currency := moneyutil.NormalizeCurrency(receipt.Currency)
	var matched *gen.BillingInvoice
	for i := range rows {
		inv := rows[i]
		if models.DerefStr(inv.SourceKind) != SourceCycle || inv.PeriodStartsAt == nil || inv.PeriodEndsAt == nil {
			continue
		}
		if receipt.Approved {
			if receipt.Amount != inv.Total || !strings.EqualFold(currency, inv.Currency) {
				continue
			}
		} else if receipt.Amount != 0 && (receipt.Amount != inv.Total || !strings.EqualFold(currency, inv.Currency)) {
			continue
		}
		startDay := inv.PeriodStartsAt.UTC().Truncate(24 * time.Hour)
		endDay := inv.PeriodEndsAt.UTC().Truncate(24 * time.Hour)
		slack := time.Duration(0)
		if endDay.Sub(startDay) >= 48*time.Hour {
			slack = 24 * time.Hour
		}
		inWindow := !day.Before(startDay.Add(-slack)) && day.Before(endDay)
		dueMatch := !dueDay.IsZero() && dueDay.Equal(startDay)
		if !inWindow && !dueMatch {
			continue
		}
		if matched == nil || inv.PeriodStartsAt.Before(*matched.PeriodStartsAt) {
			c := inv
			matched = &c
		}
	}
	if matched == nil {
		return gen.BillingInvoice{}, false, nil
	}
	return *matched, true, nil
}

// leadCycleForReceipt reports whether receipt belongs to the live lead cycle
// immediately preceding first.FromDueAt (index offset-1), which occurs when a
// schedule read advances terms_due_at ahead of the current cycle's transaction
// pull (including NMI advancing next_billing_at even on declines).
func leadCycleForReceipt(ctx context.Context, q *gen.Queries, sub *models.Subscription, first gen.ListSubscriptionTermsRow, receipt ScheduleReceipt) (time.Time, bool, error) {
	if sub == nil || !sub.Status.Live() || receipt.HistoryOnly || receipt.OccurredAt.IsZero() {
		return time.Time{}, false, nil
	}
	anchor, offset, err := termsTimebase(first)
	if err != nil {
		return time.Time{}, false, nil
	}
	hours, months := int(first.CadenceHours), int(first.CadenceMonths)
	leadDue := scheduleBoundary(anchor, hours, months, offset-1)
	leadDay := leadDue.UTC().Truncate(24 * time.Hour)
	firstDay := first.FromDueAt.UTC().Truncate(24 * time.Hour)
	day := receipt.OccurredAt.UTC().Truncate(24 * time.Hour)
	if !day.Before(firstDay) {
		return time.Time{}, false, nil
	}
	if receipt.Approved && !receipt.NextBillingAt.IsZero() {
		if nextIdx, berr := scheduleBoundaryIndexWithSkew(anchor, hours, months, receipt.NextBillingAt); berr == nil && nextIdx > offset {
			return time.Time{}, false, nil
		}
	}
	if sub.StartedAt != nil {
		startedDay := sub.StartedAt.UTC().Truncate(24 * time.Hour)
		if receipt.Approved {
			if !day.After(startedDay) {
				return time.Time{}, false, nil
			}
		} else {
			if day.Before(startedDay) {
				return time.Time{}, false, nil
			}
			if day.Equal(startedDay) {
				dueMatch := !receipt.DueAt.IsZero() && receipt.DueAt.UTC().Truncate(24*time.Hour).Equal(leadDay)
				if !day.Equal(leadDay) && !dueMatch {
					return time.Time{}, false, nil
				}
				// Do not treat a same-day declined initial attempt as a lead-cycle
				// renewal if an approved charge already paid the cycle starting on leadDay.
				if q != nil {
					if latestPayment, perr := q.GetLatestChargeBySubscriptionID(ctx, gen.GetLatestChargeBySubscriptionIDParams{
						SubscriptionID: &sub.ID,
						MerchantID:     sub.MerchantID,
					}); perr == nil {
						if !latestPayment.OccurredAt.UTC().Truncate(24 * time.Hour).Before(leadDay) {
							return time.Time{}, false, nil
						}
					} else if !db.IsNotFound(perr) {
						return time.Time{}, false, perr
					}
				}
			}
		}
	}
	currency := moneyutil.NormalizeCurrency(receipt.Currency)
	if receipt.Approved {
		if receipt.Amount != first.Amount || !strings.EqualFold(currency, first.Currency) {
			return time.Time{}, false, nil
		}
	} else if receipt.Amount != 0 && (receipt.Amount != first.Amount || !strings.EqualFold(currency, first.Currency)) {
		return time.Time{}, false, nil
	}
	slack := time.Duration(0)
	if first.FromDueAt.Sub(leadDue) >= 48*time.Hour && sub.CurrentPeriodEndsAt != nil && sub.CurrentPeriodEndsAt.UTC().Truncate(24*time.Hour).Equal(leadDay) {
		slack = 24 * time.Hour
	}
	inWindow := !day.Before(leadDay.Add(-slack)) && day.Before(firstDay)
	dueMatch := !receipt.DueAt.IsZero() && receipt.DueAt.UTC().Truncate(24*time.Hour).Equal(leadDay)
	if !inWindow && !dueMatch {
		return time.Time{}, false, nil
	}
	if sub.CurrentPeriodEndsAt != nil && sub.CurrentPeriodEndsAt.UTC().Truncate(24*time.Hour).After(firstDay) {
		return time.Time{}, false, nil
	}
	return leadDue, true, nil
}
