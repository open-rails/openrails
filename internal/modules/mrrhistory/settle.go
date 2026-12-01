package mrrhistory

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
)

// pending is a transaction's customers whose MRR rows changed: their
// movements and risk episodes are written once, just before it commits, so
// a cancel and the subscription replacing it in one transaction are one
// movement.
type pending struct {
	customers map[uuid.UUID]map[uuid.UUID]bool
}

func newPending() *pending { return &pending{customers: map[uuid.UUID]map[uuid.UUID]bool{}} }

func (p *pending) Pending() bool { return len(p.customers) > 0 }

func (p *pending) add(merchant uuid.UUID, customers []uuid.UUID) {
	if p.customers[merchant] == nil {
		p.customers[merchant] = map[uuid.UUID]bool{}
	}
	for _, c := range customers {
		p.customers[merchant][c] = true
	}
}

func (p *pending) Merge(released db.CommitStage) {
	for merchant, customers := range released.(*pending).customers {
		p.add(merchant, slices.Collect(maps.Keys(customers)))
	}
}

// Settle writes the customers' movements and risk episodes, merchants and
// then customers in id order.
func (p *pending) Settle(ctx context.Context, tx pgx.Tx) error {
	work := p.customers
	p.customers = map[uuid.UUID]map[uuid.UUID]bool{}
	q := gen.New(tx)
	for _, merchant := range sortedKeys(work) {
		if err := settleCustomers(ctx, q, merchant, sortedKeys(work[merchant])); err != nil {
			return err
		}
	}
	return nil
}

// settleLater has the customers settled before q's transaction commits, or
// now in a transaction OpenRails does not commit.
func settleLater(ctx context.Context, q *gen.Queries, merchant uuid.UUID, customers []uuid.UUID) error {
	if len(customers) == 0 {
		return nil
	}
	if work, ok := db.CommitWork(q, db.StageMRR, newPending); ok {
		work.add(merchant, customers)
		return nil
	}
	return settleCustomers(ctx, q, merchant, customers)
}

// settleCustomers writes each customer's movements and risk episodes from
// its rows' changes the movements have not counted.
func settleCustomers(ctx context.Context, q *gen.Queries, merchant uuid.UUID, customers []uuid.UUID) error {
	for _, customer := range customers {
		if err := settleCustomer(ctx, q, merchant, customer); err != nil {
			return fmt.Errorf("mrr: settle customer %s: %w", customer, err)
		}
	}
	return nil
}

// customerRow is a subscription's MRR row with what its subscription says of
// its end.
type customerRow struct {
	mrrRow
	cancelType *string
	deleted    bool
}

func loadCustomerRows(ctx context.Context, q *gen.Queries, merchant uuid.UUID, customers []uuid.UUID) (map[uuid.UUID][]*customerRow, error) {
	rows, err := q.ListCustomersMRR(ctx, gen.ListCustomersMRRParams{MerchantID: merchant, CustomerIds: customers})
	if err != nil {
		return nil, fmt.Errorf("read MRR rows: %w", err)
	}
	out := map[uuid.UUID][]*customerRow{}
	for _, r := range rows {
		out[r.BillingSubscriptionMrr.CustomerID] = append(out[r.BillingSubscriptionMrr.CustomerID],
			&customerRow{mrrRow: rowOf(r.BillingSubscriptionMrr), cancelType: r.SubscriptionCancelType, deleted: r.SubscriptionDeletedAt != nil})
	}
	return out, nil
}

// movementFact is a recorded movement as a writer reads it.
type movementFact struct {
	currency  string
	at        time.Time
	delta     int64
	cohort    time.Time
	scheduled bool
}

// ledger is one customer's movements: its MRR per currency at any instant is
// the sum of those dated by then, whatever order they were written in.
type ledger []movementFact

func loadLedgers(ctx context.Context, q *gen.Queries, merchant uuid.UUID, customers []uuid.UUID) (map[uuid.UUID]ledger, error) {
	rows, err := q.ListCustomersMRRMovements(ctx, gen.ListCustomersMRRMovementsParams{MerchantID: merchant, CustomerIds: customers})
	if err != nil {
		return nil, fmt.Errorf("read movements: %w", err)
	}
	out := map[uuid.UUID]ledger{}
	for _, r := range rows {
		out[r.CustomerID] = append(out[r.CustomerID], movementFact{currency: r.Currency, at: r.OccurredAt, delta: r.Delta, cohort: r.CohortAt, scheduled: r.Scheduled})
	}
	return out, nil
}

// level is the customer's MRR in currency from its movements dated by at
// (before it, when strict), and its first movement's cohort there.
func (l ledger) level(currency string, at time.Time, strict bool) (int64, *time.Time) {
	var sum int64
	var first *time.Time
	for _, m := range l {
		if m.currency != currency || m.at.After(at) || strict && m.at.Equal(at) {
			continue
		}
		sum += m.delta
		if first == nil || m.cohort.Before(*first) {
			c := m.cohort
			first = &c
		}
	}
	return sum, first
}

// active counts the currencies the customer has MRR in at at.
func (l ledger) active(at time.Time) int {
	sums := map[string]int64{}
	for _, m := range l {
		if !m.at.After(at) {
			sums[m.currency] += m.delta
		}
	}
	n := 0
	for _, v := range sums {
		if v > 0 {
			n++
		}
	}
	return n
}

// without drops the scheduled movements dated after at: their writer writes
// them again.
func (l ledger) without(at time.Time) ledger {
	return slices.DeleteFunc(l, func(m movementFact) bool { return m.scheduled && m.at.After(at) })
}

// movement is a movement row as its writer encodes it.
type movement struct {
	ID                uuid.UUID `json:"id"`
	CustomerID        uuid.UUID `json:"customer_id"`
	Currency          string    `json:"currency"`
	Kind              string    `json:"kind"`
	Delta             int64     `json:"delta"`
	MRRBefore         int64     `json:"mrr_before"`
	MRRAfter          int64     `json:"mrr_after"`
	LogoDelta         int       `json:"logo_delta"`
	CustomerLogoDelta int       `json:"customer_logo_delta"`
	CohortAt          time.Time `json:"cohort_at"`
	Cause             string    `json:"cause"`
	Voluntary         *bool     `json:"voluntary"`
	OccurredAt        time.Time `json:"occurred_at"`
	Scheduled         bool      `json:"scheduled"`
	Imported          bool      `json:"imported"`
}

// line is a movement line as its writer encodes it.
type line struct {
	ID             uuid.UUID  `json:"id"`
	MovementID     *uuid.UUID `json:"movement_id"`
	SubscriptionID uuid.UUID  `json:"subscription_id"`
	ProductID      uuid.UUID  `json:"product_id"`
	PriceID        uuid.UUID  `json:"price_id"`
	MRRBefore      int64      `json:"mrr_before"`
	MRRAfter       int64      `json:"mrr_after"`
	Cause          string     `json:"cause"`
	OccurredAt     time.Time  `json:"occurred_at"`
	Currency       string     `json:"currency"`
	Imported       bool       `json:"imported"`
}

// facts are the movements and lines one writer writes, in order.
type facts struct {
	movements []movement
	lines     []line
}

func (f *facts) write(ctx context.Context, q *gen.Queries, merchant uuid.UUID) error {
	if len(f.movements) > 0 {
		body, err := json.Marshal(f.movements)
		if err != nil {
			return err
		}
		if err := q.InsertMRRMovements(ctx, gen.InsertMRRMovementsParams{MerchantID: merchant, Rows: body}); err != nil {
			return fmt.Errorf("write movements: %w", err)
		}
	}
	if len(f.lines) > 0 {
		body, err := json.Marshal(f.lines)
		if err != nil {
			return err
		}
		if err := q.InsertMRRMovementLines(ctx, gen.InsertMRRMovementLinesParams{MerchantID: merchant, Rows: body}); err != nil {
			return fmt.Errorf("write movement lines: %w", err)
		}
	}
	return nil
}

func newID() uuid.UUID { return uuid.Must(uuid.NewV7()) }

// voluntary is a churn's: a customer's or a merchant's cancel.
func voluntary(kind, cause string) *bool {
	if kind != "churn" {
		return nil
	}
	v := cause == CauseCanceled || cause == CauseMerchantCanceled
	return &v
}

func logo(before, after int64) int {
	return b2i(after > 0) - b2i(before > 0)
}

func b2i(b bool) int {
	if b {
		return 1
	}
	return 0
}

// pendingLine is one subscription's unrecorded change in one currency.
type pendingLine struct {
	subscription uuid.UUID
	product      uuid.UUID
	price        uuid.UUID
	before       int64
	after        int64
	cause        string
}

// pendingLines are the lines the rows' changes make in currency at at: a row
// that stays in its product and currency changes its level there; one that
// moves leaves one and enters the other.
func pendingLines(rows []*customerRow, currency string, at time.Time) []pendingLine {
	var out []pendingLine
	for _, m := range rows {
		if m.Currency != currency && m.RecordedCurrency != currency {
			continue
		}
		var was, now int64
		if m.RecordedCurrency == currency && (m.RecordedEndsAt == nil || m.RecordedEndsAt.After(at)) {
			was = m.RecordedMRR
		}
		if m.Currency == currency && (m.EndsAt == nil || m.EndsAt.After(at)) {
			now = m.MRR
		}
		cand := []pendingLine{{subscription: m.SubscriptionID, product: m.ProductID, price: m.PriceID, before: was, after: now, cause: m.Cause}}
		if m.RecordedCurrency != m.Currency || m.RecordedProductID != m.ProductID {
			cand = []pendingLine{
				{subscription: m.SubscriptionID, product: m.RecordedProductID, price: m.RecordedPriceID, before: was, after: 0, cause: m.Cause},
				{subscription: m.SubscriptionID, product: m.ProductID, price: m.PriceID, before: 0, after: now, cause: m.Cause},
			}
		}
		for _, c := range cand {
			if c.before != c.after {
				out = append(out, c)
			}
		}
	}
	return out
}

// explain is the cause of a movement of lines: an upgrade explains the
// whole movement, otherwise its largest change does.
func explain(lines []pendingLine) string {
	type key struct {
		sub   uuid.UUID
		cause string
	}
	net := map[key]int64{}
	for _, l := range lines {
		net[key{l.subscription, l.cause}] += l.after - l.before
	}
	var best *key
	var bestNet int64
	for k, n := range net {
		if n == 0 {
			continue
		}
		better := best == nil
		if !better {
			bu, ku := best.cause == CauseUpgrade, k.cause == CauseUpgrade
			switch {
			case ku != bu:
				better = ku
			case abs(n) != abs(bestNet):
				better = abs(n) > abs(bestNet)
			default:
				better = cmp.Compare(k.sub.String(), best.sub.String()) < 0
			}
		}
		if better {
			kk := k
			best, bestNet = &kk, n
		}
	}
	if best == nil {
		return CauseUnknown
	}
	return best.cause
}

func abs(v int64) int64 {
	if v < 0 {
		return -v
	}
	return v
}

// settleCustomer writes one customer's movements from its rows' unrecorded
// changes: one per currency whose MRR changed, dated at the latest change and
// never before a movement already recorded; then its scheduled ends again;
// then its risk episodes; then marks the rows recorded.
func settleCustomer(ctx context.Context, q *gen.Queries, merchant, customer uuid.UUID) error {
	if err := q.LockCustomerMRR(ctx, gen.LockCustomerMRRParams{MerchantID: merchant, CustomerID: customer}); err != nil {
		return err
	}
	all, err := loadCustomerRows(ctx, q, merchant, []uuid.UUID{customer})
	if err != nil {
		return err
	}
	rows := all[customer]
	var dirty []*customerRow
	var at *time.Time
	for _, r := range rows {
		if r.levelDirty() || r.riskDirty() {
			dirty = append(dirty, r)
		}
		if r.levelDirty() && (at == nil || r.ChangedAt.After(*at)) {
			t := r.ChangedAt
			at = &t
		}
	}
	if len(dirty) == 0 {
		return nil
	}
	if at != nil {
		if err := settleMovements(ctx, q, merchant, customer, rows, dirty, *at); err != nil {
			return err
		}
	}
	for _, r := range dirty {
		if err := settleRisk(ctx, q, merchant, r); err != nil {
			return fmt.Errorf("risk of %s: %w", r.SubscriptionID, err)
		}
	}
	ids := make([]uuid.UUID, 0, len(dirty))
	for _, r := range dirty {
		ids = append(ids, r.SubscriptionID)
	}
	return q.MarkMRRRecorded(ctx, gen.MarkMRRRecordedParams{MerchantID: merchant, SubscriptionIds: ids, Risk: true})
}

func settleMovements(ctx context.Context, q *gen.Queries, merchant, customer uuid.UUID, rows, dirty []*customerRow, at time.Time) error {
	ledgers, err := loadLedgers(ctx, q, merchant, []uuid.UUID{customer})
	if err != nil {
		return err
	}
	moves := ledgers[customer]
	for _, m := range moves {
		if !m.scheduled && m.at.After(at) {
			at = m.at
		}
	}
	if err := deleteRewritten(ctx, q, merchant, []uuid.UUID{customer}, at, false); err != nil {
		return err
	}
	moves = moves.without(at)
	active := moves.active(at)
	currencies := map[string]bool{}
	for _, r := range dirty {
		currencies[r.Currency], currencies[r.RecordedCurrency] = true, true
	}
	var out facts
	for _, currency := range sortedKeys(currencies) {
		lines := pendingLines(dirty, currency, at)
		var total int64
		for _, l := range lines {
			total += l.after - l.before
		}
		var movementID *uuid.UUID
		if total != 0 {
			before, first := moves.level(currency, at, false)
			after := before + total
			lg := logo(before, after)
			cause := explain(lines)
			kind := ""
			switch {
			case cause == CausePrune || cause == CauseUndo:
				kind = "correction"
			case before == 0:
				switch {
				case first != nil:
					kind = "reactivation"
				case active > 0:
					kind = "new"
				default:
					moving := make([]uuid.UUID, 0, len(lines))
					for _, l := range lines {
						moving = append(moving, l.subscription)
					}
					paid, err := q.PaidBefore(ctx, gen.PaidBeforeParams{MerchantID: merchant, CustomerID: customer, At: at, Moving: moving})
					if err != nil {
						return err
					}
					kind = map[bool]string{true: "reactivation", false: "new"}[paid]
				}
			case after == 0:
				kind = "churn"
			case total > 0:
				kind = "expansion"
			default:
				kind = "contraction"
			}
			cohort := at
			if first != nil {
				cohort = *first
			}
			active += lg
			id := newID()
			movementID = &id
			out.movements = append(out.movements, movement{ID: id, CustomerID: customer, Currency: currency, Kind: kind, Delta: total,
				MRRBefore: before, MRRAfter: after, LogoDelta: lg, CustomerLogoDelta: b2i(active > 0) - b2i(active-lg > 0), CohortAt: cohort,
				Cause: cause, Voluntary: voluntary(kind, cause), OccurredAt: at})
			moves = append(moves, movementFact{currency: currency, at: at, delta: total, cohort: cohort})
		}
		// A move between products at an equal MRR is lines alone.
		for _, l := range lines {
			out.lines = append(out.lines, line{ID: newID(), MovementID: movementID, SubscriptionID: l.subscription, ProductID: l.product,
				PriceID: l.price, MRRBefore: l.before, MRRAfter: l.after, Cause: l.cause, OccurredAt: at, Currency: currency})
		}
	}
	scheduleEnds(&out, customer, rows, moves, at, active)
	return out.write(ctx, q, merchant)
}

// scheduleEnds writes each end still ahead of at, by when it comes: churn,
// or contraction when other MRR stays. active counts the customer's
// currencies with MRR at at.
func scheduleEnds(out *facts, customer uuid.UUID, rows []*customerRow, moves ledger, at time.Time, active int) {
	type end struct {
		currency string
		at       time.Time
	}
	ends := map[end][]*customerRow{}
	for _, r := range rows {
		if r.MRR > 0 && r.EndsAt != nil && r.EndsAt.After(at) {
			k := end{r.Currency, *r.EndsAt}
			ends[k] = append(ends[k], r)
		}
	}
	keys := slices.Collect(maps.Keys(ends))
	slices.SortFunc(keys, func(a, b end) int {
		return cmp.Or(a.at.Compare(b.at), cmp.Compare(a.currency, b.currency))
	})
	for _, k := range keys {
		group := ends[k]
		// The cause of its largest subscription's end.
		slices.SortFunc(group, func(a, b *customerRow) int {
			return cmp.Or(cmp.Compare(b.MRR, a.MRR), cmp.Compare(a.SubscriptionID.String(), b.SubscriptionID.String()))
		})
		var level int64
		for _, r := range group {
			level += r.MRR
		}
		cause := CancelCause(group[0].cancelType)
		before, first := moves.level(k.currency, k.at, true)
		after := before - level
		lg := -b2i(after == 0)
		kind := "contraction"
		if after == 0 {
			kind = "churn"
		}
		active += lg
		cohort := k.at
		if first != nil {
			cohort = *first
		}
		id := newID()
		out.movements = append(out.movements, movement{ID: id, CustomerID: customer, Currency: k.currency, Kind: kind, Delta: -level,
			MRRBefore: before, MRRAfter: after, LogoDelta: lg, CustomerLogoDelta: b2i(active > 0) - b2i(active-lg > 0), CohortAt: cohort,
			Cause: cause, Voluntary: voluntary(kind, cause), OccurredAt: k.at, Scheduled: true})
		moves = append(moves, movementFact{currency: k.currency, at: k.at, delta: -level, cohort: cohort, scheduled: true})
		slices.SortFunc(group, func(a, b *customerRow) int { return cmp.Compare(a.SubscriptionID.String(), b.SubscriptionID.String()) })
		for _, r := range group {
			out.lines = append(out.lines, line{ID: newID(), MovementID: &id, SubscriptionID: r.SubscriptionID, ProductID: r.ProductID,
				PriceID: r.PriceID, MRRBefore: r.MRR, Cause: CancelCause(r.cancelType), OccurredAt: k.at, Currency: k.currency})
		}
	}
}

// deleteRewritten deletes the customers' scheduled movements dated after at
// and, with imported, those a history wrote: their writer writes them again.
func deleteRewritten(ctx context.Context, q *gen.Queries, merchant uuid.UUID, customers []uuid.UUID, at time.Time, imported bool) error {
	if err := q.DeleteRewrittenMRRLines(ctx, gen.DeleteRewrittenMRRLinesParams{MerchantID: merchant, CustomerIds: customers, At: at, Imported: imported}); err != nil {
		return fmt.Errorf("delete rewritten lines: %w", err)
	}
	if err := q.DeleteRewrittenMRRMovements(ctx, gen.DeleteRewrittenMRRMovementsParams{MerchantID: merchant, CustomerIds: customers, At: at, Imported: imported}); err != nil {
		return fmt.Errorf("delete rewritten movements: %w", err)
	}
	return nil
}

// settleRisk opens, chains, splits or closes the subscription's risk case
// and episodes for a change of its reasons, or of its MRR, end or currency
// while at risk. Each case has an episode of reason any.
func settleRisk(ctx context.Context, q *gen.Queries, merchant uuid.UUID, r *customerRow) error {
	riskChanged := !slices.Equal(r.Risk, r.RecordedRisk)
	if !riskChanged && (len(r.RecordedRisk) == 0 ||
		r.Currency == r.RecordedCurrency && r.MRR == r.RecordedMRR && sameTime(r.EndsAt, r.RecordedEndsAt)) {
		return nil
	}
	moved := len(r.RecordedRisk) > 0 && r.Currency != r.RecordedCurrency
	// Dated at the change of its reasons, else of its MRR.
	at := r.ChangedAt
	if riskChanged && r.RiskChangedAt != nil {
		at = *r.RiskChangedAt
	}
	cases, err := q.GetMRRRiskCaseAt(ctx, gen.GetMRRRiskCaseAtParams{MerchantID: merchant, SubscriptionID: r.SubscriptionID, At: at})
	if err != nil {
		return err
	}
	var caseID *uuid.UUID
	if len(cases) == 1 {
		c := cases[0]
		caseID = &c.ID
		if c.ClosedAt != nil {
			if err := q.ReopenMRRRiskCase(ctx, gen.ReopenMRRRiskCaseParams{MerchantID: merchant, ID: c.ID, ClosedAt: *c.ClosedAt}); err != nil {
				return err
			}
		}
	}
	if caseID != nil {
		kept := r.Risk
		if moved {
			kept = []string{}
		}
		if err := q.CloseMRRRiskEpisodes(ctx, gen.CloseMRRRiskEpisodesParams{MerchantID: merchant, CaseID: *caseID, At: at, MrrAtExit: r.RecordedMRR, Kept: kept}); err != nil {
			return err
		}
		switch {
		case moved || len(r.Risk) == 0:
			// Healthy again while adding MRR is recovered; MRR that ended
			// churned; a prune, an upgrade or a new currency supersedes.
			outcome, exit := "churned", r.RecordedMRR
			switch {
			case moved || r.deleted || r.cancelType != nil && *r.cancelType == "upgrade":
				outcome = "superseded"
			case r.MRR > 0:
				outcome, exit = "recovered", r.MRR
			}
			if err := q.CloseMRRRiskEpisodes(ctx, gen.CloseMRRRiskEpisodesParams{MerchantID: merchant, CaseID: *caseID, At: at, MrrAtExit: r.RecordedMRR, AllReasons: true, Kept: []string{}}); err != nil {
				return err
			}
			var vol *bool
			if outcome == "churned" {
				vol = cancelVoluntary(r.cancelType)
			}
			if err := q.CloseMRRRiskCase(ctx, gen.CloseMRRRiskCaseParams{MerchantID: merchant, ID: *caseID, At: at, Outcome: outcome, MrrAtExit: exit, Voluntary: vol}); err != nil {
				return err
			}
			caseID = nil
		case r.MRR != r.RecordedMRR:
			// Its MRR changed while at risk: what stays at risk stays at the
			// new amount.
			if err := q.CloseMRRRiskEpisodes(ctx, gen.CloseMRRRiskEpisodesParams{MerchantID: merchant, CaseID: *caseID, At: at, MrrAtExit: r.RecordedMRR, AllReasons: true, Kept: []string{}}); err != nil {
				return err
			}
		}
	}
	if len(r.Risk) == 0 {
		return nil
	}
	if caseID == nil {
		// A case opens with the subscription's first reason.
		id, err := q.OpenMRRRiskCase(ctx, gen.OpenMRRRiskCaseParams{MerchantID: merchant, SubscriptionID: r.SubscriptionID, CustomerID: r.CustomerID,
			Currency: r.Currency, EntryReason: r.Risk[0], At: at, Mrr: r.MRR})
		if err != nil {
			return err
		}
		caseID = &id
	}
	if err := q.OpenMRRRiskEpisodes(ctx, gen.OpenMRRRiskEpisodesParams{MerchantID: merchant, CaseID: *caseID, SubscriptionID: r.SubscriptionID,
		Currency: r.Currency, Reasons: append(slices.Clone(r.Risk), "any"), At: at, Mrr: r.MRR}); err != nil {
		return err
	}
	// Canceled at its period end, its MRR ends there at risk: the case
	// closes churned at the end, and a change before it reopens.
	if r.EndsAt != nil && r.EndsAt.After(at) {
		if err := q.CloseMRRRiskEpisodes(ctx, gen.CloseMRRRiskEpisodesParams{MerchantID: merchant, CaseID: *caseID, At: *r.EndsAt, MrrAtExit: r.MRR, AllReasons: true, Kept: []string{}}); err != nil {
			return err
		}
		return q.CloseMRRRiskCase(ctx, gen.CloseMRRRiskCaseParams{MerchantID: merchant, ID: *caseID, At: *r.EndsAt, Outcome: "churned", MrrAtExit: r.MRR,
			Voluntary: cancelVoluntary(r.cancelType)})
	}
	return nil
}

// cancelVoluntary is whether a churned case's cancel was the customer's or
// the merchant's.
func cancelVoluntary(cancelType *string) *bool {
	v := cancelType != nil && (*cancelType == "user" || *cancelType == "merchant")
	return &v
}
