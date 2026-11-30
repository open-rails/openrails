package reconcile

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/integrations/nmi"
	"github.com/open-rails/openrails/internal/modules/attempts"
	"github.com/open-rails/openrails/internal/modules/money"
	"github.com/open-rails/openrails/internal/modules/payments/charge"
	"github.com/open-rails/openrails/internal/modules/subscriptions"
)

// ReportedCharge is a charge attempt a host book reported: its outcome and
// time as the source recorded them, unconfirmed by the provider.
type ReportedCharge struct {
	PSPID, CustomerID uuid.UUID
	// SourceID is the source's record of it, unique per PSP.
	SourceID string
	// Checkout is a new signup's charge: kept, never a renewal's.
	Checkout bool
	// RailSubscriptionID is the schedule the book names; "" means the
	// customer's one subscription on the PSP whose life spans At.
	RailSubscriptionID string
	// SubscriptionID is the subscription the book attaches it to, when known.
	SubscriptionID *uuid.UUID
	// TransactionID is NMI's id, "" when the source kept none.
	TransactionID string
	Approved      bool
	At            time.Time
	// Currency is the currency the source charged in, "" when unknown.
	Currency string
}

// ReportedTerms are a subscription's cycle terms when its price has none: the
// schedule its book accepted.
type ReportedTerms = billing.DeclaredProviderSchedule

// ReportedResult counts a book's reported charges.
type ReportedResult = billing.ReportedAttemptCounts

// reportedWindow is how long after a cycle's due date its retries may run:
// the dunning window closes a cycle at 15 days.
const reportedWindow = 15 * 24 * time.Hour

// PlaceReportedCharges places a book's reported charges on the rebill cycles
// they tried to collect, as recordScheduleAttempts places a schedule's: the
// first renewal is due a cycle after the start (after the first approved
// charge when the start is unknown); the first charge at or after a due date,
// less the alignment slack, is its rebill and later ones its retries; an
// approved one, or a charge in the next cycle's opening, moves the due date on.
// Nothing reaches the ledger and nothing is decided from them. An id the
// provider already answered is compared, never reported. An unknown end whose
// last cycle its reported declines lost is a failed payment.
func PlaceReportedCharges(ctx context.Context, d *db.DB, merchant uuid.UUID, charges []ReportedCharge, terms map[uuid.UUID]*ReportedTerms, now time.Time) (ReportedResult, error) {
	var res ReportedResult
	if len(charges) == 0 {
		return res, nil
	}
	// A charge the book reports twice (a declared charge and a reported
	// attempt) counts once.
	seen := map[string]bool{}
	charges = slices.DeleteFunc(slices.Clone(charges), func(c ReportedCharge) bool {
		keys := []string{c.PSPID.String() + "\x1fs" + c.SourceID}
		if c.TransactionID != "" {
			keys = append(keys, c.PSPID.String()+"\x1ft"+c.TransactionID)
		}
		dup := false
		for _, k := range keys {
			dup = dup || seen[k]
			seen[k] = true
		}
		return dup
	})
	q := d.Gen(ctx)
	if err := attachReported(ctx, q, merchant, charges); err != nil {
		return res, err
	}
	answered, err := providerAnswers(ctx, q, merchant, charges)
	if err != nil {
		return res, err
	}
	in := gen.InsertReportedAttemptsParams{MerchantID: merchant}
	bySub := map[uuid.UUID][]ReportedCharge{}
	for _, c := range charges {
		if a, ok := answered[c.PSPID.String()+"\x1f"+c.TransactionID]; ok && c.TransactionID != "" {
			r := attempts.Reported{Approved: c.Approved, At: c.At, SubscriptionID: c.SubscriptionID}
			if why := attempts.Contradiction(r, a); why != "" {
				if err := attempts.RecordContradiction(ctx, q, merchant, c.PSPID, c.TransactionID, r, a, why); err != nil {
					return res, err
				}
				res.Contradicted++
			} else {
				res.Confirmed++
			}
			continue
		}
		switch {
		case c.Checkout:
			appendReported(&in, c, string(models.RailNMI), "checkout", uuid.Nil, uuid.Nil)
			res.Checkouts++
		case c.SubscriptionID == nil:
			res.Unplaced++
		default:
			bySub[*c.SubscriptionID] = append(bySub[*c.SubscriptionID], c)
		}
	}
	ids := make([]uuid.UUID, 0, len(bySub))
	for id := range bySub {
		ids = append(ids, id)
	}
	subs, err := subscriptions.NewSubscriptionRepo(d).ListByIDs(ctx, ids)
	if err != nil {
		return res, fmt.Errorf("reported charges: load subscriptions: %w", err)
	}
	var cycles gen.UpsertReportedCyclesParams
	type pending struct {
		charge ReportedCharge
		sub    *models.Subscription
		due    time.Time
	}
	var placed []pending
	lost := map[uuid.UUID][]RemoteTransaction{}
	cycles.MerchantID = merchant
	for _, sub := range subs {
		list := bySub[sub.ID]
		delete(bySub, sub.ID)
		hours, months, amount, currency, quantity := reportedCycle(sub, terms[sub.ID])
		owner := attempts.OwnerOf(sub.CollectionPolicy)
		slices.SortStableFunc(list, func(a, b ReportedCharge) int { return a.At.Compare(b.At) })
		if hours <= 0 && months <= 0 && owner != attempts.OwnerNone {
			// No terms: each run of attempts is a cycle of its own.
			runs, skipped, currency := evidenceRuns(sub, list)
			res.Unplaced += skipped
			for _, run := range runs {
				due := run[0].At.UTC().Truncate(time.Microsecond)
				cycles.SubscriptionIds = append(cycles.SubscriptionIds, sub.ID)
				cycles.CustomerIds = append(cycles.CustomerIds, sub.CustomerID)
				cycles.PspIds = append(cycles.PspIds, sub.PspID)
				cycles.Rails = append(cycles.Rails, string(sub.Rail))
				cycles.Owners = append(cycles.Owners, string(owner))
				cycles.DueAts = append(cycles.DueAts, due)
				cycles.Amounts = append(cycles.Amounts, -1)
				cycles.Currencies = append(cycles.Currencies, currency)
				cycles.Quantities = append(cycles.Quantities, 0)
				lost[sub.ID] = nil
				for _, c := range run {
					placed = append(placed, pending{charge: c, sub: sub, due: due})
					lost[sub.ID] = append(lost[sub.ID], reportedTxn(c))
				}
			}
			continue
		}
		if hours <= 0 && months <= 0 || owner == attempts.OwnerNone || currency == "" {
			res.Unplaced += len(list)
			continue
		}
		var due time.Time
		if sub.StartedAt != nil {
			due = addCycle(sub.StartedAt.UTC().Truncate(time.Microsecond), hours, months)
		}
		var last time.Time
		for _, c := range list {
			if due.IsZero() {
				// An unknown start: the first approved charge anchors.
				if c.Approved {
					due = addCycle(c.At.UTC().Truncate(time.Microsecond), hours, months)
				}
				res.Unplaced++
				continue
			}
			start := addCycle(due, -hours, -months)
			slack := AlignmentSlack(&start, &due)
			if c.At.Before(due.Add(-slack)) {
				res.Unplaced++
				continue
			}
			// A charge in a later cycle's opening leaves this one lost, or
			// never attempted.
			for next := addCycle(due, hours, months); !c.At.Before(next.Add(-slack)); next = addCycle(due, hours, months) {
				due = next
			}
			if sub.EndedAt != nil && due.After(sub.EndedAt.Add(slack)) {
				res.Unplaced++
				continue
			}
			if !due.Equal(last) {
				last = due
				cycles.SubscriptionIds = append(cycles.SubscriptionIds, sub.ID)
				cycles.CustomerIds = append(cycles.CustomerIds, sub.CustomerID)
				cycles.PspIds = append(cycles.PspIds, sub.PspID)
				cycles.Rails = append(cycles.Rails, string(sub.Rail))
				cycles.Owners = append(cycles.Owners, string(owner))
				cycles.DueAts = append(cycles.DueAts, due)
				cycles.Amounts = append(cycles.Amounts, amount)
				cycles.Currencies = append(cycles.Currencies, currency)
				cycles.Quantities = append(cycles.Quantities, quantity)
				lost[sub.ID] = nil
			}
			placed = append(placed, pending{charge: c, sub: sub, due: due})
			lost[sub.ID] = append(lost[sub.ID], reportedTxn(c))
			if c.Approved {
				due = addCycle(due, hours, months)
			}
		}
	}
	for _, list := range bySub {
		res.Unplaced += len(list)
	}
	cycleIDs := map[string]uuid.UUID{}
	if len(placed) > 0 {
		rows, err := q.UpsertReportedCycles(ctx, cycles)
		if err != nil {
			return res, fmt.Errorf("reported charges: record cycles: %w", err)
		}
		for _, r := range rows {
			cycleIDs[r.SubscriptionID.String()+"\x1f"+r.DueAt.UTC().Format(time.RFC3339Nano)] = r.ID
		}
	}
	for _, p := range placed {
		appendReported(&in, p.charge, string(p.sub.Rail), "renewal", p.sub.ID, cycleIDs[p.sub.ID.String()+"\x1f"+p.due.UTC().Format(time.RFC3339Nano)])
	}
	if len(in.SourceIds) == 0 {
		return res, nil
	}
	if _, err := q.InsertReportedAttempts(ctx, in); err != nil {
		return res, fmt.Errorf("reported charges: record attempts: %w", err)
	}
	res.Placed = len(placed)
	// A live subscription whose current renewal they report declined is at
	// risk; one an approval now follows is no longer.
	touched := make([]uuid.UUID, 0, len(subs))
	for _, sub := range subs {
		touched = append(touched, sub.ID)
	}
	if err := q.RecordRenewalDeclines(ctx, gen.RecordRenewalDeclinesParams{MerchantID: merchant, SubscriptionIds: touched, Now: now}); err != nil {
		return res, fmt.Errorf("reported charges: renewal declines: %w", err)
	}
	for _, sub := range subs {
		if err := reportedFailedEnd(ctx, d, sub, lost[sub.ID], terms[sub.ID]); err != nil {
			return res, err
		}
	}
	return res, nil
}

// reportedTxn is a reported charge as the decline rules read one.
func reportedTxn(c ReportedCharge) RemoteTransaction {
	kind := TransactionTypeDecline
	if c.Approved {
		kind = TransactionTypeSale
	}
	return RemoteTransaction{Type: kind, Success: c.Approved, OccurredAt: c.At}
}

// evidenceRuns groups the reported attempts of a subscription with no terms
// into the cycles their own evidence shows: a run of attempts, each within a
// dunning window of the last, closed by an approval (first-try approved, or
// recovered after declines) or left by the subscription's end (lost). The
// initial sale is no renewal: attempts within a day of a known start, else
// through the first approval, are skipped, as are attempts past the end's
// dunning window. All the run's attempts must name one currency, which the
// cycle takes; with none or several they are skipped.
func evidenceRuns(sub *models.Subscription, list []ReportedCharge) (runs [][]ReportedCharge, skipped int, currency string) {
	i := 0
	if sub.StartedAt != nil {
		for i < len(list) && list[i].At.Before(sub.StartedAt.Add(renewalAlignmentSlack)) {
			i++
		}
	} else {
		for i < len(list) {
			i++
			if list[i-1].Approved {
				break
			}
		}
	}
	skipped = i
	for _, c := range list[i:] {
		if c.Currency == "" || currency != "" && c.Currency != currency {
			return nil, len(list), ""
		}
		currency = c.Currency
	}
	for _, c := range list[i:] {
		if sub.EndedAt != nil && c.At.After(sub.EndedAt.Add(reportedWindow+renewalAlignmentSlack)) {
			skipped++
			continue
		}
		n := len(runs)
		if n == 0 || runs[n-1][len(runs[n-1])-1].Approved || c.At.Sub(runs[n-1][len(runs[n-1])-1].At) > reportedWindow {
			runs = append(runs, nil)
			n++
		}
		runs[n-1] = append(runs[n-1], c)
	}
	return runs, skipped, currency
}

// reportedCycle is the cadence and amount of the cycles a subscription bills:
// its price's, else the schedule its book accepted.
func reportedCycle(sub *models.Subscription, accepted *ReportedTerms) (hours, months int, amount int64, currency string, quantity int32) {
	if sub.Quantity != nil {
		quantity = int32(*sub.Quantity)
	}
	if p := sub.Price; p != nil && (p.BillingIntervalHours != nil || p.BillingIntervalMonths != nil) {
		if p.BillingIntervalMonths != nil && *p.BillingIntervalMonths > 0 {
			months = *p.BillingIntervalMonths
		} else {
			hours = *p.BillingIntervalHours
		}
		return hours, months, p.Amount * int64(max(quantity, 1)), p.Currency, quantity
	}
	if accepted != nil {
		return accepted.IntervalHours, accepted.IntervalMonths, accepted.Amount, string(accepted.Currency), quantity
	}
	return 0, 0, 0, "", quantity
}

// reportedFailedEnd gives an end of unknown reason the failed payment its
// reported declines show: the last attempts of its last cycle, more than one,
// with no approval after them.
func reportedFailedEnd(ctx context.Context, d *db.DB, sub *models.Subscription, txns []RemoteTransaction, accepted *ReportedTerms) error {
	if len(txns) == 0 || sub.Status != models.StatusCanceled || sub.CancelType == nil || *sub.CancelType != models.CancelTypeUnknown || sub.EndedAt == nil {
		return nil
	}
	hours, months, _, _, _ := reportedCycle(sub, accepted)
	cycle := cycleSpan(hours, months)
	if cycle == 0 {
		// A cycle of its own evidence spans its attempts.
		cycle = max(0, sub.EndedAt.Sub(txns[0].OccurredAt)) + renewalAlignmentSlack
	}
	if !failedBeforeEnd(txns, *sub.EndedAt, cycle, reportedWindow) {
		return nil
	}
	_, err := recoverEndReason(ctx, d.Gen(ctx), sub, models.CancelTypeExpired, nil, recoveredFromReported)
	return err
}

// appendReported adds one attempt to the insert: a renewal on its cycle, a
// checkout on none.
func appendReported(in *gen.InsertReportedAttemptsParams, c ReportedCharge, rail, kind string, sub, cycle uuid.UUID) {
	outcome := string(billing.AttemptDeclined)
	if c.Approved {
		outcome = string(billing.AttemptApproved)
	}
	in.PspIds = append(in.PspIds, c.PSPID)
	in.Rails = append(in.Rails, rail)
	in.SourceIds = append(in.SourceIds, c.SourceID)
	in.Kinds = append(in.Kinds, kind)
	in.TransactionIds = append(in.TransactionIds, c.TransactionID)
	in.CustomerIds = append(in.CustomerIds, c.CustomerID)
	in.SubscriptionIds = append(in.SubscriptionIds, sub)
	in.CycleIds = append(in.CycleIds, cycle)
	in.Outcomes = append(in.Outcomes, outcome)
	in.ReportedAts = append(in.ReportedAts, c.At.UTC())
}

// attachReported attaches each renewal its book did not attach: to the
// customer's subscription on the PSP with the schedule it names, else to the
// customer's one subscription there whose life spans it. Anything else stays
// unplaced.
func attachReported(ctx context.Context, q *gen.Queries, merchant uuid.UUID, charges []ReportedCharge) error {
	customers := map[uuid.UUID][]uuid.UUID{}
	for _, c := range charges {
		if c.SubscriptionID == nil && !c.Checkout && !slices.Contains(customers[c.PSPID], c.CustomerID) {
			customers[c.PSPID] = append(customers[c.PSPID], c.CustomerID)
		}
	}
	for psp, ids := range customers {
		rows, err := q.ListCustomersPSPSubscriptions(ctx, gen.ListCustomersPSPSubscriptionsParams{MerchantID: merchant, PspID: psp, Rail: string(models.RailNMI), CustomerIds: ids})
		if err != nil {
			return fmt.Errorf("reported charges: the customers' subscriptions: %w", err)
		}
		for i := range charges {
			c := &charges[i]
			if c.SubscriptionID != nil || c.Checkout || c.PSPID != psp {
				continue
			}
			var match *uuid.UUID
			n := 0
			for _, r := range rows {
				if r.CustomerID != c.CustomerID {
					continue
				}
				named := c.RailSubscriptionID != "" && r.RailSubscriptionID != nil && *r.RailSubscriptionID == c.RailSubscriptionID
				spans := c.RailSubscriptionID == "" && (r.StartedAt == nil || !c.At.Before(r.StartedAt.Add(-renewalAlignmentSlack))) &&
					(r.EndedAt == nil || !c.At.After(r.EndedAt.Add(reportedWindow+renewalAlignmentSlack)))
				if named || spans {
					id := r.ID
					match, n = &id, n+1
				}
			}
			if n == 1 {
				c.SubscriptionID = match
			}
		}
	}
	return nil
}

// providerAnswers is the provider's answer to each charge OpenRails already
// recorded, by PSP and transaction id.
func providerAnswers(ctx context.Context, q *gen.Queries, merchant uuid.UUID, charges []ReportedCharge) (map[string]attempts.Answered, error) {
	in := gen.ListProviderAttemptsByTransactionParams{MerchantID: merchant}
	for _, c := range charges {
		if c.TransactionID == "" {
			continue
		}
		in.PspIds = append(in.PspIds, c.PSPID)
		in.TransactionIds = append(in.TransactionIds, c.TransactionID)
	}
	rows, err := q.ListProviderAttemptsByTransaction(ctx, in)
	if err != nil {
		return nil, fmt.Errorf("reported charges: the provider's answers: %w", err)
	}
	out := make(map[string]attempts.Answered, len(rows))
	for _, r := range rows {
		out[r.PspID.String()+"\x1f"+r.TransactionID] = attempts.Answered{Outcome: r.Outcome, At: r.AttemptedAt, SubscriptionID: r.SubscriptionID}
	}
	return out, nil
}

// confirmReported records NMI's answer to a charge its book reported, on the
// cycle the report holds; the report then gives way to it (attempts.Record).
// One NMI's record ties to another schedule leaves its report, which a
// finding keeps: no cycle of the other schedule is reconstructed.
func confirmReported(ctx context.Context, database *db.DB, r gen.BillingProviderChargeAttribution, t nmi.QueryTransaction, schedule string) error {
	q := database.Gen(ctx)
	rep, err := q.GetReportedAttemptCycle(ctx, gen.GetReportedAttemptCycleParams{MerchantID: r.MerchantID, PspID: r.PspID, TransactionID: r.TransactionID})
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	sale := chargeAction(t)
	if sale == nil {
		return nil
	}
	sub, err := subscriptions.NewSubscriptionRepo(database).GetByID(ctx, rep.SubscriptionID)
	if err != nil {
		return fmt.Errorf("confirm reported %s: %w", r.TransactionID, err)
	}
	approved := sale.Success && sale.Type != TransactionTypeDecline
	if schedule != "" && schedule != sub.RailSubscriptionID {
		taken, err := q.TakeReportedAttempt(ctx, gen.TakeReportedAttemptParams{MerchantID: r.MerchantID, PspID: r.PspID, TransactionID: r.TransactionID})
		if err != nil {
			return err
		}
		if taken.CycleID != nil {
			if err := q.DeleteUnattemptedRebillCycle(ctx, gen.DeleteUnattemptedRebillCycleParams{MerchantID: r.MerchantID, ID: *taken.CycleID}); err != nil {
				return err
			}
		}
		outcome := string(billing.AttemptDeclined)
		if approved {
			outcome = string(billing.AttemptApproved)
		}
		return attempts.RecordContradiction(ctx, q, r.MerchantID, r.PspID, r.TransactionID,
			attempts.Reported{Approved: rep.Outcome == string(billing.AttemptApproved), At: rep.ReportedAt, SubscriptionID: &rep.SubscriptionID},
			attempts.Answered{Outcome: outcome, At: sale.OccurredAt}, "the provider's record ties it to schedule "+schedule)
	}
	owner := attempts.OwnerOf(sub.CollectionPolicy)
	currency := money.NormalizeCurrency(sale.Currency)
	amount, _ := sale.nativeIn(currency)
	kind := attempts.Rebill
	if rep.Retry {
		kind = attempts.DunningRetry
	}
	var quantity *int
	if rep.Quantity != nil {
		v := int(*rep.Quantity)
		quantity = &v
	}
	a := attempts.Attempt{
		MerchantID: sub.MerchantID, CustomerID: sub.CustomerID, PSPID: sub.PspID, Rail: string(sub.Rail),
		Kind: kind, Owner: owner, ProviderSchedule: true, ObservedVia: "pull", Approved: approved, Answer: sale.Evidence(""),
		TransactionID: r.TransactionID, Amount: amount, Currency: currency, At: sale.OccurredAt,
		Cycle: &attempts.Cycle{SubscriptionID: sub.ID, DueAt: rep.DueAt, Quantity: quantity},
	}
	if owner == attempts.OwnerNMISchedule {
		a.TokenType = charge.TokenTypePSPToken
	}
	return attempts.Record(ctx, q, a)
}
