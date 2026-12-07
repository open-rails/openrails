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
	// bookThrough maps stale held PSPs with no provider known-through yet to
	// min(book.as_of, plan.AsOf) when they hold imported MRR levels. Used only
	// for book-reconstructed MRR measures; list (result.Freshness) remains
	// strictly provider evidence.
	bookThrough map[billing.PSPID]time.Time
}

// heldSQL is the PSPs among $2 holding a subscription live in [$3, $4) or a
// payment in it. One whose start or canceled end no read has stated may have
// been live in any range: unknown, never absent.
const heldSQL = `SELECT p.id FROM billing.psps p
WHERE p.merchant_id = $1 AND p.id = ANY($2::uuid[]) AND (
    EXISTS (SELECT 1 FROM billing.subscriptions s
             WHERE s.merchant_id = p.merchant_id AND s.psp_id = p.id AND s.deleted_at IS NULL
               AND (s.started_at IS NULL OR s.started_at < $4)
               AND (s.status <> 'canceled' OR s.ended_at IS NULL OR s.ended_at >= $3))
    OR EXISTS (SELECT 1 FROM billing.payments y
                WHERE y.merchant_id = p.merchant_id AND y.psp_id = p.id AND y.deleted_at IS NULL
                  AND y.occurred_at >= $3 AND y.occurred_at < $4))`

// bookThroughSQL evaluates held undated PSPs ($2) for book-reconstructed MRR
// history (fromBookMRR) over [$4, $5) as of $3. A PSP is returned only when no
// unread/queued subscription overlapping [$4, $5) is missing price_id,
// started_at, or (for canceled rows) ended_at — preventing survivorship bias
// when historical canceled subscriptions have not yet been provider-read.
// For each eligible PSP it reports:
//   - book_as_of: LEAST(latest landed book import as_of, $3), NULL if none
//   - has_imported_mrr: whether imported MRR level rows exist on the PSP
//   - window_verified: whether every subscription overlapping [$4, $5) is
//     already provider-read, not queued in psp_reads, not in a catch-up status
//     (past_due/awaiting_method/unverified), and not overdue at $3 (used only
//     for initial-import catching_up PSPs with KnownThrough == nil so ancient
//     canceled rows still draining in psp_reads do not blank recent MRR windows
//     while non-MRR cash/payment/health metrics stay held until CatchUp finishes).
const bookThroughSQL = `WITH base AS MATERIALIZED (
    SELECT p.id, p.merchant_id, bk.as_of AS raw_book_as_of, st.stale_since
    FROM billing.psps p
    LEFT JOIN billing.psp_sync_state st ON st.merchant_id = p.merchant_id AND st.psp_id = p.id
    LEFT JOIN LATERAL (
        SELECT i.as_of
        FROM billing.imports i
        WHERE i.merchant_id = p.merchant_id AND i.kind = 'book' AND i.status = 'landed'
        ORDER BY i.as_of DESC
        LIMIT 1
    ) bk ON true
    LEFT JOIN LATERAL (
        SELECT 1 AS hit
        FROM billing.subscriptions s
        WHERE s.merchant_id = p.merchant_id AND s.psp_id = p.id AND s.deleted_at IS NULL
          AND (s.price_id IS NULL OR s.started_at IS NULL)
          AND (s.started_at IS NULL OR s.started_at < $5)
          AND (s.status <> 'canceled' OR s.ended_at IS NULL OR s.ended_at >= $4)
          AND (s.provider_read_at IS NULL
               OR EXISTS (SELECT 1 FROM billing.psp_reads r
                           WHERE r.merchant_id = s.merchant_id AND r.subscription_id = s.id))
        LIMIT 1
    ) unk ON true
    WHERE p.merchant_id = $1 AND p.id = ANY($2::uuid[])
      AND unk.hit IS NULL
),
complete AS MATERIALIZED (
    SELECT b.id, b.merchant_id, b.raw_book_as_of, b.stale_since
    FROM base b
    LEFT JOIN LATERAL (
        SELECT 1 AS hit
        FROM billing.subscriptions s
        WHERE s.merchant_id = b.merchant_id AND s.psp_id = b.id AND s.deleted_at IS NULL
          AND s.status = 'canceled' AND s.ended_at IS NULL
          AND (s.started_at IS NULL OR s.started_at < $5)
          AND (s.provider_read_at IS NULL
               OR EXISTS (SELECT 1 FROM billing.psp_reads r
                           WHERE r.merchant_id = s.merchant_id AND r.subscription_id = s.id))
        LIMIT 1
    ) null_end ON true
    WHERE null_end.hit IS NULL
)
SELECT c.id,
       CASE WHEN c.raw_book_as_of IS NOT NULL THEN LEAST(c.raw_book_as_of, $3::timestamptz) END AS book_as_of,
       (imp.hit IS NOT NULL) AS has_imported_mrr,
       (draining.hit IS NOT NULL AND live_pending.hit IS NULL AND cancel_pending.hit IS NULL) AS window_verified
FROM complete c
LEFT JOIN LATERAL (
    SELECT 1 AS hit
    FROM billing.mrr_log ml
    JOIN billing.subscriptions s ON s.merchant_id = ml.merchant_id AND s.id = ml.subscription_id
    WHERE ml.merchant_id = c.merchant_id AND ml.kind = 'level' AND ml.imported IS TRUE
      AND s.psp_id = c.id AND s.deleted_at IS NULL
    LIMIT 1
) imp ON true
LEFT JOIN LATERAL (
    SELECT 1 AS hit
    FROM billing.psp_reads r
    WHERE r.merchant_id = c.merchant_id AND r.psp_id = c.id
    ORDER BY r.due_at
    LIMIT 1
) draining ON true
LEFT JOIN LATERAL (
    SELECT 1 AS hit
    FROM billing.subscriptions s
    WHERE s.merchant_id = c.merchant_id AND s.psp_id = c.id AND s.deleted_at IS NULL
      AND s.status <> 'canceled'
      AND (s.started_at IS NULL OR s.started_at < $5)
      AND (s.provider_read_at IS NULL
           OR (c.stale_since IS NOT NULL AND s.provider_read_at < c.stale_since)
           OR s.status IN ('past_due', 'awaiting_method', 'unverified')
           OR (s.status = 'active' AND NOT s.cancel_at_period_end AND s.collection_policy <> 'engine'
               AND s.current_period_ends_at IS NOT NULL AND s.current_period_ends_at <= $3)
           OR EXISTS (SELECT 1 FROM billing.psp_reads r
                       WHERE r.merchant_id = s.merchant_id AND r.subscription_id = s.id))
    LIMIT 1
) live_pending ON true
LEFT JOIN LATERAL (
    SELECT 1 AS hit
    FROM billing.subscriptions s
    WHERE s.merchant_id = c.merchant_id AND s.psp_id = c.id AND s.deleted_at IS NULL
      AND s.ended_at IS NOT NULL AND s.ended_at >= $4
      AND (s.started_at IS NULL OR s.started_at < $5)
      AND (s.provider_read_at IS NULL
           OR (c.stale_since IS NOT NULL AND s.provider_read_at < c.stale_since)
           OR EXISTS (SELECT 1 FROM billing.psp_reads r
                       WHERE r.merchant_id = s.merchant_id AND r.subscription_id = s.id))
    LIMIT 1
) cancel_pending ON true`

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
		var undated []uuid.UUID
		catchingUp := map[billing.PSPID]bool{}
		for _, f := range list {
			if slices.Contains(ids, f.PSPID.UUID()) {
				k.held = append(k.held, f)
				if f.KnownThrough == nil {
					undated = append(undated, f.PSPID.UUID())
					if f.Cause == billing.PSPCatchingUp {
						catchingUp[f.PSPID] = true
					}
				}
			}
		}
		if len(undated) == 0 {
			return nil
		}
		brows, err := tx.Query(ctx, bookThroughSQL, mid.UUID(), undated, plan.AsOf, plan.From, plan.To)
		if err != nil {
			return fmt.Errorf("known-through: book MRR history: %w", err)
		}
		defer brows.Close()
		for brows.Next() {
			var pspID uuid.UUID
			var bookAsOf *time.Time
			var hasImportedMRR, windowVerified bool
			if err := brows.Scan(&pspID, &bookAsOf, &hasImportedMRR, &windowVerified); err != nil {
				return fmt.Errorf("known-through: book MRR history: %w", err)
			}
			pid := billing.PSPID(pspID)
			var through *time.Time
			switch {
			case catchingUp[pid] && windowVerified:
				at := plan.To.UTC()
				if plan.AsOf.After(at) {
					at = plan.AsOf.UTC()
				}
				through = &at
			case hasImportedMRR && bookAsOf != nil:
				at := bookAsOf.UTC()
				through = &at
			}
			if through != nil {
				if k.bookThrough == nil {
					k.bookThrough = map[billing.PSPID]time.Time{}
				}
				k.bookThrough[pid] = *through
			}
		}
		if err := brows.Err(); err != nil {
			return fmt.Errorf("known-through: book MRR history: %w", err)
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
	return k.throughFor(covers, false)
}

// bookMRRThrough is like through, falling back to bookThrough for held PSPs
// with no provider evidence yet. Used strictly for fromBookMRR measures.
func (k *known) bookMRRThrough(covers func(billing.PSPKnownThrough) bool) (at *time.Time, held bool) {
	return k.throughFor(covers, true)
}

func (k *known) throughFor(covers func(billing.PSPKnownThrough) bool, useBook bool) (at *time.Time, held bool) {
	for _, f := range k.held {
		if !covers(f) {
			continue
		}
		kt := f.KnownThrough
		if kt == nil && useBook {
			if b, ok := k.bookThrough[f.PSPID]; ok {
				v := b
				kt = &v
			}
		}
		if kt == nil {
			return nil, true
		}
		if at == nil || kt.Before(*at) {
			at = kt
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
// When every PSP-gated measure in the plan is reconstructed from imported MRR
// history (fromBookMRR), undated held PSPs fall back to bookThrough.
func (k *known) knownThrough(plan *Plan) *time.Time {
	pspCols, mrrCols := plan.splitPSPColumns(0)
	useBook := len(mrrCols) > 0 && len(pspCols) == 0
	if at, held := k.throughFor(plan.admits, useBook); held && at != nil && at.Before(plan.To) {
		return at
	}
	return nil
}

// splitPSPColumns partitions the row positions of the plan's PSP-gated
// measures into non-MRR PSP columns and book-reconstructed MRR columns, the
// row's measures starting at offset.
func (p *Plan) splitPSPColumns(offset int) (pspCols, mrrCols []int) {
	for i, m := range p.Measures {
		if !fromPSPs(m) {
			continue
		}
		col := offset + len(p.Dims) + i
		if fromBookMRR(m) {
			mrrCols = append(mrrCols, col)
		} else {
			pspCols = append(pspCols, col)
		}
	}
	return pspCols, mrrCols
}

// markSeries nulls each series point at or after the known-through of the
// held PSPs its row sums, or every one when one of them is undated.
func (k *known) markSeries(plan *Plan, rows [][]any) {
	pspCols, mrrCols := plan.splitPSPColumns(1)
	if (len(pspCols) == 0 && len(mrrCols) == 0) || len(k.held) == 0 {
		return
	}
	for _, row := range rows {
		bucket, err := time.Parse(time.RFC3339, row[0].(string))
		if err != nil {
			continue
		}
		covers := plan.covers(row, 1)
		if len(pspCols) > 0 {
			if at, held := k.through(covers); held && (at == nil || !bucket.Before(*at)) {
				for _, c := range pspCols {
					row[c] = nil
				}
			}
		}
		if len(mrrCols) > 0 {
			if at, held := k.bookMRRThrough(covers); held && (at == nil || !bucket.Before(*at)) {
				for _, c := range mrrCols {
					row[c] = nil
				}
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
	return s.heldBucketsWith(ctx, plan, k, rows, s.figures)
}

func (s *Service) heldBucketsWith(ctx context.Context, plan *Plan, k *known, rows [][]any, figures func(context.Context, *Plan) (*Result, error)) error {
	pspCols, mrrCols := plan.splitPSPColumns(1)
	if (len(pspCols) == 0 && len(mrrCols) == 0) || len(k.held) == 0 {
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
	cutAt := func(at time.Time) (map[string][]any, error) {
		if cut, ok := cuts[at]; ok {
			return cut, nil
		}
		c := plan.cutAt(at)
		c.Compare = ""
		c.Buckets, _ = calendarutil.Buckets(c.From, c.To, c.Grain, c.zone(), MaxBuckets)
		res, err := figures(ctx, c)
		if err != nil {
			return nil, err
		}
		cut := map[string][]any{}
		for _, r := range res.Rows {
			cut[key(r)] = r
		}
		cuts[at] = cut
		return cut, nil
	}
	applyCols := func(row []any, bucket time.Time, cols []int, at *time.Time, held bool) error {
		if len(cols) == 0 || !held || at == nil || !bucket.Before(*at) || !at.Before(ends[bucket.UnixNano()]) {
			return nil
		}
		cut, err := cutAt(*at)
		if err != nil {
			return err
		}
		known := cut[key(row)]
		for _, c := range cols {
			if known != nil {
				row[c] = known[c]
			} else {
				row[c] = nil
			}
		}
		return nil
	}
	for _, row := range rows {
		bucket, err := time.Parse(time.RFC3339, row[0].(string))
		if err != nil {
			continue
		}
		covers := plan.covers(row, 1)
		if len(pspCols) > 0 {
			at, held := k.through(covers)
			if err := applyCols(row, bucket, pspCols, at, held); err != nil {
				return err
			}
		}
		if len(mrrCols) > 0 {
			at, held := k.bookMRRThrough(covers)
			if err := applyCols(row, bucket, mrrCols, at, held); err != nil {
				return err
			}
		}
	}
	return nil
}

// lastKnown is a figure's rows, each its last known value: read at the
// known-through of the held PSPs it sums when before the range's end, null
// when one of them is undated.
func (s *Service) lastKnown(ctx context.Context, plan *Plan, k *known, res *Result) (*Result, error) {
	return s.lastKnownWith(ctx, plan, k, res, s.figures)
}

func (s *Service) lastKnownWith(ctx context.Context, plan *Plan, k *known, res *Result, figures func(context.Context, *Plan) (*Result, error)) (*Result, error) {
	pspCols, mrrCols := plan.splitPSPColumns(0)
	if (len(pspCols) == 0 && len(mrrCols) == 0) || len(k.held) == 0 {
		return res, nil
	}
	// Measures not held back keep the read's values.
	var others []int
	for i, m := range plan.Measures {
		if !fromPSPs(m) {
			others = append(others, len(plan.Dims)+i)
		}
	}
	// A range starting after the instant holds none of its flows.
	var pspFlows, mrrFlows []int
	for i, m := range plan.Measures {
		if !fromPSPs(m) || snapshot(m) {
			continue
		}
		c := len(plan.Dims) + i
		if fromBookMRR(m) {
			mrrFlows = append(mrrFlows, c)
		} else {
			pspFlows = append(pspFlows, c)
		}
	}
	cuts := map[time.Time]*Result{}
	read := func(at time.Time) (*Result, error) {
		if res, ok := cuts[at]; ok {
			return res, nil
		}
		res, err := figures(ctx, plan.cutAt(at))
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
			covers := plan.covers(row, 0)
			if len(pspCols) == 0 || len(mrrCols) == 0 {
				cols, flows, useBook := pspCols, pspFlows, false
				if len(pspCols) == 0 {
					cols, flows, useBook = mrrCols, mrrFlows, true
				}
				at, held := k.throughFor(covers, useBook)
				switch {
				case !held || at != nil && !at.Before(plan.To):
					out = append(out, row)
				case at == nil || (!at.After(plan.From) && len(cols) == len(flows)):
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
			merged := append([]any(nil), row...)
			kept := len(others) > 0
			applyGroup := func(cols, flows []int, useBook bool) error {
				at, held := k.throughFor(covers, useBook)
				switch {
				case !held || at != nil && !at.Before(plan.To):
					kept = true
				case at == nil || (!at.After(plan.From) && len(cols) == len(flows)):
					for _, c := range cols {
						merged[c] = nil
					}
					kept = true
				default:
					cut, err := read(*at)
					if err != nil {
						return err
					}
					found := false
					for _, r := range rows(cut) {
						if key(r) != k2 {
							continue
						}
						for _, c := range cols {
							merged[c] = r[c]
						}
						if !at.After(plan.From) {
							for _, c := range flows {
								merged[c] = nil
							}
						}
						found, kept = true, true
						break
					}
					if !found {
						for _, c := range cols {
							merged[c] = nil
						}
					}
				}
				return nil
			}
			if err := applyGroup(pspCols, pspFlows, false); err != nil {
				return err
			}
			if err := applyGroup(mrrCols, mrrFlows, true); err != nil {
				return err
			}
			if kept {
				out = append(out, merged)
			}
			return nil
		}
		for _, row := range rows(res) {
			if err := take(row); err != nil {
				return nil, err
			}
		}
		// A row whose figures the range's end no longer holds, such as MRR
		// ended since, is still the last known value. Skip cut reads at or
		// before plan.From for pure-flow groups (e.g. cohort_retention) so we
		// never shift From backwards and emit out-of-range rows.
		for _, f := range k.held {
			if !plan.admits(f) {
				continue
			}
			if len(pspCols) > 0 && f.KnownThrough != nil && f.KnownThrough.Before(plan.To) &&
				(f.KnownThrough.After(plan.From) || len(pspCols) != len(pspFlows)) {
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
			if len(mrrCols) > 0 {
				mkt := f.KnownThrough
				if mkt == nil {
					if b, ok := k.bookThrough[f.PSPID]; ok {
						v := b
						mkt = &v
					}
				}
				if mkt != nil && mkt.Before(plan.To) &&
					(mkt.After(plan.From) || len(mrrCols) != len(mrrFlows)) {
					cut, err := read(*mkt)
					if err != nil {
						return nil, err
					}
					for _, r := range rows(cut) {
						if at, held := k.bookMRRThrough(plan.covers(r, 0)); held && at != nil && at.Equal(*mkt) {
							if err := take(r); err != nil {
								return nil, err
							}
						}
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

// needsFreshnessCut reports whether plan may trigger heldBuckets or lastKnown
// cut queries given k.
func needsFreshnessCut(plan *Plan, k *known) bool {
	if k == nil || len(k.held) == 0 {
		return false
	}
	pspCols, mrrCols := plan.splitPSPColumns(0)
	return len(pspCols) > 0 || len(mrrCols) > 0
}

// plannedCutPlans returns the cutAt plans that heldBuckets or lastKnown will
// read for plan when its dimensions do not split by psp or rail. Used by Batch
// to run cache-missed MRR cut reads together in one temp-table transaction per
// distinct cut timestamp.
func plannedCutPlans(plan *Plan, k *known) []*Plan {
	if !needsFreshnessCut(plan, k) {
		return nil
	}
	if slices.Contains(plan.Dims, "psp") || slices.Contains(plan.Dims, "rail") {
		return nil
	}
	pspCols, mrrCols := plan.splitPSPColumns(0)
	var ats []time.Time
	addAt := func(at *time.Time) {
		if at == nil {
			return
		}
		for _, existing := range ats {
			if existing.Equal(*at) {
				return
			}
		}
		ats = append(ats, *at)
	}
	if len(pspCols) > 0 {
		if at, held := k.through(plan.admits); held {
			addAt(at)
		}
	}
	if len(mrrCols) > 0 {
		if at, held := k.bookMRRThrough(plan.admits); held {
			addAt(at)
		}
	}
	if !plan.HasTime {
		hasSnapshot := false
		for _, m := range plan.Measures {
			if fromPSPs(m) && snapshot(m) {
				hasSnapshot = true
				break
			}
		}
		for _, f := range k.held {
			if !plan.admits(f) {
				continue
			}
			if len(pspCols) > 0 && f.KnownThrough != nil && f.KnownThrough.Before(plan.To) {
				addAt(f.KnownThrough)
			}
			if len(mrrCols) > 0 {
				mkt := f.KnownThrough
				if mkt == nil {
					if b, ok := k.bookThrough[f.PSPID]; ok {
						v := b
						mkt = &v
					}
				}
				if mkt != nil && mkt.Before(plan.To) {
					addAt(mkt)
				}
			}
		}
		var out []*Plan
		for _, at := range ats {
			if at.Before(plan.To) && (at.After(plan.From) || hasSnapshot) {
				out = append(out, plan.cutAt(at))
			}
		}
		return out
	}
	// Time series: heldBuckets only cuts when at falls strictly inside a bucket.
	var out []*Plan
	for _, at := range ats {
		inside := false
		for i, b := range plan.Buckets {
			end := plan.To
			if i+1 < len(plan.Buckets) {
				end = plan.Buckets[i+1]
			}
			if b.Before(at) && at.Before(end) {
				inside = true
				break
			}
		}
		if inside {
			c := plan.cutAt(at)
			c.Compare = ""
			c.Buckets, _ = calendarutil.Buckets(c.From, c.To, c.Grain, c.zone(), MaxBuckets)
			out = append(out, c)
		}
	}
	return out
}

// snapshot reports a measure read at an instant (state, not a flow).
func snapshot(m *Measure) bool {
	for _, leaf := range m.components() {
		switch leaf.Family {
		case FamMRR, FamCommitted, FamUnconfirmed, FamMembers, FamSubsSnapshot, FamRisk, FamBalances:
		default:
			return false
		}
	}
	return true
}

// fromPSPs reports a measure any of whose facts PSPs report: usage, limits,
// findings and webhook health are OpenRails' or the host's own, as are who
// holds access and what awaits a provider (members, unconfirmed MRR);
// scheduled MRR, runoff, renewals due and their forecast look ahead, and a
// forecast's rates read the months before its range.
func fromPSPs(m *Measure) bool {
	for _, leaf := range m.components() {
		if leaf.Prior {
			continue
		}
		switch leaf.Family {
		case FamUsage, FamUsageCharged, FamIncidents, FamWebhookHealth, FamSignals, FamDepletion,
			FamScheduled, FamRunoff, FamCheckouts, FamRenewalsDue, FamForecast, FamMembers, FamMemberMoves, FamUnconfirmed:
		default:
			return true
		}
	}
	return false
}

// fromBookMRR reports a PSP-gated measure whose facts are reconstructed from
// imported MRR history (mrr_log) when a PSP has no provider evidence yet.
// Non-MRR PSP measures (cash, payments, attempts, authorization_rate,
// vamp_ratio, rebill_rate, etc.) are never eligible.
func fromBookMRR(m *Measure) bool {
	if !fromPSPs(m) {
		return false
	}
	for _, leaf := range m.components() {
		if leaf.Prior {
			continue
		}
		switch leaf.Family {
		case FamMRR, FamMRRFlows, FamMRRBase, FamMRRTrailing, FamExpansion, FamPlanMoves, FamEntries, FamCommitted, FamCancellations, FamCohort:
		default:
			return false
		}
	}
	return true
}

// pastKnownThrough is SQL true when the row's instant at falls after the
// known-through of its PSP, stale: what OpenRails could not see. Its evidence
// is reconcile.KnownThroughs'.
func pastKnownThrough(merchant, psp, at string) string {
	return `EXISTS (SELECT 1 FROM billing.psp_sync_state kt
		WHERE kt.merchant_id = ` + merchant + ` AND kt.psp_id = ` + psp + ` AND kt.stale_since IS NOT NULL
		AND ` + at + ` > COALESCE(greatest(kt.read_at, kt.last_webhook_at, kt.last_pull_at), '-infinity'::timestamptz))`
}
