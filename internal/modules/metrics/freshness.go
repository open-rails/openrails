package metrics

import (
	"context"
	"fmt"
	"slices"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/reconcile"
	"github.com/open-rails/openrails/internal/shared/calendarutil"
)

// Every read reports each PSP's known-through. A figure or a series point
// summing several PSPs is known only through the earliest known-through of
// the stale PSPs contributing to it: those holding records in the read's
// range, under its filters and the row's own psp or rail. A PSP with none
// there does not hold it back. Past that instant a series reads null, never
// zero nor carried forward; a figure (no time) is its last known value, read
// at it, and the result's KnownThrough dates it. Only measures of what PSPs
// report are held back (fromPSPs). Rebills a stale PSP could not see are left
// out in SQL (pastKnownThrough).

// known is what a read knows of the merchant's PSPs.
type known struct {
	list []billing.PSPKnownThrough
	// held are the stale PSPs holding records in the range.
	held []billing.PSPKnownThrough
}

// heldSQL is the PSPs among $2 holding a subscription live in [$3, $4) or a
// payment in it.
const heldSQL = `SELECT p.id FROM billing.psps p
WHERE p.merchant_id = $1 AND p.id = ANY($2::uuid[]) AND (
    EXISTS (SELECT 1 FROM billing.subscriptions s
             WHERE s.merchant_id = p.merchant_id AND s.psp_id = p.id AND s.deleted_at IS NULL AND COALESCE(s.started_at, s.first_seen_at) < $4
               AND (s.status <> 'canceled' OR COALESCE(s.ended_at, s.canceled_at) > $3))
    OR EXISTS (SELECT 1 FROM billing.payments y
                WHERE y.merchant_id = p.merchant_id AND y.psp_id = p.id AND y.deleted_at IS NULL
                  AND y.purchased_at >= $3 AND y.purchased_at < $4))`

// knownAt reads the merchant's known-throughs at plan.AsOf and which stale
// PSPs hold records in the plan's range.
func (s *Service) knownAt(ctx context.Context, plan *Plan) (*known, error) {
	mid, err := merchant.Require(ctx)
	if err != nil {
		return nil, err
	}
	k := &known{}
	err = s.db.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		list, err := reconcile.KnownThroughs(ctx, s.db.NewWithPgxTx(tx).Gen(ctx), mid.UUID(), plan.AsOf)
		if err != nil {
			return err
		}
		for i := range list {
			list[i].KnownThrough = utcPtr(list[i].KnownThrough)
		}
		k.list = list
		var stale []uuid.UUID
		for _, f := range list {
			if f.HasData && !f.Current {
				stale = append(stale, f.PSPID.UUID())
			}
		}
		if len(stale) == 0 {
			return nil
		}
		rows, err := tx.Query(ctx, heldSQL, mid.UUID(), stale, plan.From, plan.To)
		if err != nil {
			return fmt.Errorf("known-through: records in range: %w", err)
		}
		ids, err := pgx.CollectRows(rows, pgx.RowTo[uuid.UUID])
		if err != nil {
			return fmt.Errorf("known-through: records in range: %w", err)
		}
		for _, f := range list {
			if slices.Contains(ids, f.PSPID.UUID()) {
				k.held = append(k.held, f)
			}
		}
		return nil
	})
	return k, err
}

func utcPtr(t *time.Time) *time.Time {
	if t == nil {
		return nil
	}
	v := t.UTC()
	return &v
}

// through is the earliest known-through of the held PSPs covers takes in;
// held reports whether one does, at nil when one is undated.
func (k *known) through(covers func(billing.PSPKnownThrough) bool) (at *time.Time, held bool) {
	for _, f := range k.held {
		if !covers(f) {
			continue
		}
		if f.KnownThrough == nil {
			return nil, true
		}
		if at == nil || f.KnownThrough.Before(*at) {
			at = f.KnownThrough
		}
		held = true
	}
	return at, held
}

// admits reports whether the plan's psp and rail filters take f in.
func (p *Plan) admits(f billing.PSPKnownThrough) bool {
	if ids, ok := p.Filters["psp"]; ok && !slices.Contains(ids, f.PSPID.String()) {
		return false
	}
	if rails, ok := p.Filters["rail"]; ok && !slices.Contains(rails, string(f.Rail)) {
		return false
	}
	return true
}

// covers is whether a row, its dimensions from offset, sums f: admitted, and
// its psp or rail when it has one.
func (p *Plan) covers(row []any, offset int) func(billing.PSPKnownThrough) bool {
	pspCol, railCol := slices.Index(p.Dims, "psp"), slices.Index(p.Dims, "rail")
	return func(f billing.PSPKnownThrough) bool {
		return p.admits(f) && (pspCol < 0 || row[offset+pspCol] == f.PSPID.String()) && (railCol < 0 || row[offset+railCol] == string(f.Rail))
	}
}

// knownThrough is the instant the result is incomplete from: the earliest
// known-through of the held PSPs the plan admits, when before its end.
func (k *known) knownThrough(plan *Plan) *time.Time {
	if at, held := k.through(plan.admits); held && at != nil && at.Before(plan.To) {
		return at
	}
	return nil
}

// pspColumns are the row positions of the plan's measures of what PSPs
// report, the row's measures starting at offset.
func (p *Plan) pspColumns(offset int) []int {
	var cols []int
	for i, m := range p.Measures {
		if fromPSPs(m) {
			cols = append(cols, offset+len(p.Dims)+i)
		}
	}
	return cols
}

// markSeries nulls each series point at or after the known-through of the
// held PSPs its row sums, or every one when one of them is undated.
func (k *known) markSeries(plan *Plan, rows [][]any) {
	cols := plan.pspColumns(1)
	if len(cols) == 0 || len(k.held) == 0 {
		return
	}
	for _, row := range rows {
		bucket, err := time.Parse(time.RFC3339, row[0].(string))
		if err != nil {
			continue
		}
		if at, held := k.through(plan.covers(row, 1)); held && (at == nil || !bucket.Before(*at)) {
			for _, c := range cols {
				row[c] = nil
			}
		}
	}
}

// heldBuckets reads the bucket a held PSP's known-through falls in as far
// as that PSP is known: its flows through the known-through and its levels
// at it, as a figure of the range reads them, never in full while the figure
// holds them back. Earlier buckets are whole; later ones markSeries left
// unknown.
func (s *Service) heldBuckets(ctx context.Context, plan *Plan, k *known, rows [][]any) error {
	var flows []int
	for i, m := range plan.Measures {
		if fromPSPs(m) {
			flows = append(flows, 1+len(plan.Dims)+i)
		}
	}
	if len(flows) == 0 || len(k.held) == 0 {
		return nil
	}
	ends := map[int64]time.Time{}
	for i, b := range plan.Buckets {
		ends[b.UnixNano()] = plan.To
		if i+1 < len(plan.Buckets) {
			ends[b.UnixNano()] = plan.Buckets[i+1]
		}
	}
	key := func(row []any) string { return fmt.Sprint(row[:1+len(plan.Dims)]) }
	cuts := map[time.Time]map[string][]any{}
	for _, row := range rows {
		bucket, err := time.Parse(time.RFC3339, row[0].(string))
		if err != nil {
			continue
		}
		at, held := k.through(plan.covers(row, 1))
		if !held || at == nil || !bucket.Before(*at) || !at.Before(ends[bucket.UnixNano()]) {
			continue
		}
		cut, ok := cuts[*at]
		if !ok {
			c := plan.cutAt(*at)
			c.Compare = ""
			c.Buckets, _ = calendarutil.Buckets(c.From, c.To, c.Grain, c.zone(), MaxBuckets)
			res, err := s.figures(ctx, c)
			if err != nil {
				return err
			}
			cut = map[string][]any{}
			for _, r := range res.Rows {
				cut[key(r)] = r
			}
			cuts[*at] = cut
		}
		known := cut[key(row)]
		for _, c := range flows {
			if known != nil {
				row[c] = known[c]
			} else {
				row[c] = nil
			}
		}
	}
	return nil
}

// lastKnown is a figure's rows, each its last known value: read at the
// known-through of the held PSPs it sums when before the range's end, null
// when one of them is undated.
func (s *Service) lastKnown(ctx context.Context, plan *Plan, k *known, res *Result) (*Result, error) {
	cols := plan.pspColumns(0)
	if len(cols) == 0 || len(k.held) == 0 {
		return res, nil
	}
	// Measures not held back keep the read's values.
	var others []int
	for i := range plan.Measures {
		if c := len(plan.Dims) + i; !slices.Contains(cols, c) {
			others = append(others, c)
		}
	}
	// A range starting after the instant holds none of its flows.
	var flows []int
	for i, m := range plan.Measures {
		if fromPSPs(m) && !snapshot(m) {
			flows = append(flows, len(plan.Dims)+i)
		}
	}
	cuts := map[time.Time]*Result{}
	read := func(at time.Time) (*Result, error) {
		if res, ok := cuts[at]; ok {
			return res, nil
		}
		res, err := s.figures(ctx, plan.cutAt(at))
		if err != nil {
			return nil, err
		}
		cuts[at] = res
		return res, nil
	}
	pick := func(rows func(*Result) [][]any) ([][]any, error) {
		key := func(row []any) string { return fmt.Sprint(row[:len(plan.Dims)]) }
		var out [][]any
		seen := map[string]bool{}
		take := func(row []any) error {
			k2 := key(row)
			if seen[k2] {
				return nil
			}
			seen[k2] = true
			at, held := k.through(plan.covers(row, 0))
			switch {
			case !held || at != nil && !at.Before(plan.To):
				out = append(out, row)
			case at == nil:
				for _, c := range cols {
					row[c] = nil
				}
				out = append(out, row)
			default:
				cut, err := read(*at)
				if err != nil {
					return err
				}
				for _, r := range rows(cut) {
					if key(r) != k2 {
						continue
					}
					if !at.After(plan.From) {
						for _, c := range flows {
							r[c] = nil
						}
					}
					for _, c := range others {
						r[c] = row[c]
					}
					out = append(out, r)
					break
				}
			}
			return nil
		}
		for _, row := range rows(res) {
			if err := take(row); err != nil {
				return nil, err
			}
		}
		// A row whose figures the range's end no longer holds, such as MRR
		// ended since, is still the last known value.
		for _, f := range k.held {
			if f.KnownThrough == nil || !f.KnownThrough.Before(plan.To) || !plan.admits(f) {
				continue
			}
			cut, err := read(*f.KnownThrough)
			if err != nil {
				return nil, err
			}
			for _, r := range rows(cut) {
				if at, held := k.through(plan.covers(r, 0)); held && at != nil && at.Equal(*f.KnownThrough) {
					if err := take(r); err != nil {
						return nil, err
					}
				}
			}
		}
		return out, nil
	}
	rows, err := pick(func(r *Result) [][]any { return r.Rows })
	if err != nil {
		return nil, err
	}
	compare, err := pick(func(r *Result) [][]any { return r.CompareRows })
	if err != nil {
		return nil, err
	}
	res.Rows = rows
	if res.CompareRows != nil || len(compare) > 0 {
		res.CompareRows = compare
	}
	return res, nil
}

// cutAt is the plan read at at: its range ends there and its state is as of
// it. A range starting after at keeps its length, ending at at: only its
// snapshots are then the range's (lastKnown nulls its flows).
func (p *Plan) cutAt(at time.Time) *Plan {
	c := *p
	c.AsOf, c.To = at, at
	if !at.After(p.From) {
		c.From = at.Add(-p.To.Sub(p.From))
	}
	return &c
}

// snapshot reports a measure read at an instant (state, not a flow).
func snapshot(m *Measure) bool {
	for _, leaf := range m.components() {
		switch leaf.Family {
		case FamMRR, FamCommitted, FamUnconfirmed, FamMembers, FamSubsSnapshot, FamEntitlSnapshot, FamRisk, FamBalances:
		default:
			return false
		}
	}
	return true
}

// fromPSPs reports a measure any of whose facts PSPs report: usage, limits,
// findings and webhook health are OpenRails' or the host's own, as are who
// holds access and what awaits a provider (members, unconfirmed MRR);
// scheduled MRR, runoff, renewals due and their forecast look ahead, cohorts read by cohort,
// and a forecast's rates read the months before its range.
func fromPSPs(m *Measure) bool {
	for _, leaf := range m.components() {
		if leaf.Prior {
			continue
		}
		switch leaf.Family {
		case FamUsage, FamUsageCharged, FamLimitsReached, FamFindings, FamWebhookHealth, FamWebhookDaily, FamDepletion,
			FamScheduled, FamRunoff, FamCohort, FamCheckouts, FamRenewalsDue, FamForecast, FamUndated, FamMembers, FamMemberMoves, FamUnconfirmed:
		default:
			return true
		}
	}
	return false
}

// pastKnownThrough is SQL true when the row's instant at falls after the
// known-through of its PSP, stale: what OpenRails could not see. Its evidence
// is reconcile.KnownThroughs'.
func pastKnownThrough(merchant, psp, at string) string {
	return `EXISTS (SELECT 1 FROM billing.psp_freshness kt
		LEFT JOIN billing.webhook_health kw ON kw.merchant_id = kt.merchant_id AND kw.psp_id = kt.psp_id
		WHERE kt.merchant_id = ` + merchant + ` AND kt.psp_id = ` + psp + ` AND kt.stale_since IS NOT NULL
		AND ` + at + ` > COALESCE(greatest(kt.read_at, kt.imported_through, kw.last_accepted_at, kw.last_pull_at), '-infinity'::timestamptz))`
}
