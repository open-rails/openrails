package metrics

import (
	"context"
	"fmt"
	"slices"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db/gen"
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
	// min(book.as_of, plan.AsOf) when they hold imported MRR levels, or
	// max(plan.To, plan.AsOf) when a catching-up PSP's overlapping window is
	// fully verified. Used only for book-reconstructed MRR measures; list
	// (result.Freshness) remains strictly provider evidence.
	bookThrough map[billing.PSPID]time.Time
	// bookUnpriced maps stale held undated PSPs from a landed book import that
	// hold zero priced subscriptions and zero imported MRR (e.g., unpriced
	// CCBill rows) to min(book.as_of, plan.AsOf). Prevents an unpriced zero-MRR
	// PSP from blanking another PSP's MRR while still returning null when
	// queried alone.
	bookUnpriced map[billing.PSPID]time.Time
	// bookAsOf maps any stale held undated PSP from a landed book import to
	// min(book.as_of, plan.AsOf). Used to expose known_through on Members
	// (shading the projected trailing window grey) without nulling projected
	// member counts.
	bookAsOf map[billing.PSPID]time.Time
	// bookIncomplete marks stale held undated PSPs whose overlapping window has
	// unread/queued subscriptions missing price_id, started_at, or (for
	// canceled rows) ended_at. Cohort retention requires complete windows so
	// incomplete history never introduces survivorship bias.
	bookIncomplete map[billing.PSPID]bool
	// testExcluded marks non-live PSPs of a merchant that has at least one
	// live PSP, matching moneyutil.ExcludedTestPSP. Excluded from holding back live-money
	// measures whose SQL leaves out test PSPs.
	testExcluded map[billing.PSPID]bool
}

type throughMode int

const (
	throughProvider throughMode = iota
	throughLiveMoney
	throughLiveRisk
	throughBookMRR
	throughBookCohort
	throughMembers
)

func (m throughMode) excludesTest() bool {
	return m == throughLiveMoney || m == throughLiveRisk || m == throughBookMRR || m == throughBookCohort
}

func (m throughMode) usesOtherMRR() bool {
	return m == throughLiveRisk || m == throughBookMRR || m == throughBookCohort
}

// heldSQL is the PSPs among $2 holding a subscription live in [$3, $4) or a
// payment in it. One whose start or canceled end no read has stated may have
// been live in any range: unknown, never absent.
const heldSQL = `SELECT p.id FROM billing.psps p
WHERE p.merchant_id = $1 AND p.id = ANY($2::uuid[]) AND (
    EXISTS (SELECT 1 FROM billing.subscriptions s
             WHERE s.merchant_id = p.merchant_id AND s.psp_id = p.id AND s.deleted_at IS NULL
               AND (s.started_at IS NULL OR s.started_at < $4)
               AND (s.status <> 'ended' OR s.ended_at IS NULL OR s.ended_at >= $3))
    OR EXISTS (SELECT 1 FROM billing.payments y
                WHERE y.merchant_id = p.merchant_id AND y.psp_id = p.id AND y.deleted_at IS NULL
                  AND y.occurred_at >= $3 AND y.occurred_at < $4))`

// bookThroughSQL evaluates held undated PSPs ($2) over [$4, $5) as of $3.
// For each PSP it reports:
//   - book_as_of: LEAST(latest landed book import as_of, $3), NULL if none
//   - has_imported_mrr: whether imported MRR level rows exist on the PSP
//   - has_priced_sub: whether any non-deleted subscription on the PSP has a price_id
//   - window_complete: whether no unread/queued subscription overlapping [$4, $5)
//     is missing price_id, started_at, or (for canceled rows) ended_at — required
//     for cohort_retention (preventing survivorship bias) and window_verified.
//   - window_verified: whether window_complete holds AND every subscription
//     overlapping [$4, $5) is already provider-read, not queued in psp_reads,
//     not in a catch-up status (past_due/awaiting_method/unverified), and not
//     overdue at $3 (used only for initial-import catching_up PSPs with
//     KnownThrough == nil so ancient canceled rows still draining in psp_reads
//     do not blank recent MRR windows while non-MRR cash/payment/health metrics
//     stay held until CatchUp finishes).
const bookThroughSQL = `WITH base AS MATERIALIZED (
    SELECT p.id, p.merchant_id, bk.as_of AS raw_book_as_of, st.stale_since,
           (unk.hit IS NULL AND null_end.hit IS NULL) AS window_complete
    FROM billing.psps p
    LEFT JOIN billing.psp_sync_state st ON st.merchant_id = p.merchant_id AND st.psp_id = p.id
    LEFT JOIN LATERAL (
        SELECT COALESCE(
            (SELECT max(ir.applied_as_of)
             FROM billing.import_records ir
             WHERE ir.merchant_id = p.merchant_id
               AND ir.import_id = i.id
               AND ir.kind = 'subscription'
               AND ir.psp_id = p.id
               AND ir.applied_as_of IS NOT NULL),
            CASE WHEN NOT EXISTS (
                SELECT 1
                FROM billing.import_records ir2
                WHERE ir2.merchant_id = p.merchant_id
                  AND ir2.import_id = i.id
                  AND ir2.kind = 'subscription'
                  AND ir2.applied_as_of IS NOT NULL
            ) THEN i.as_of END
        ) AS as_of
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
          AND (s.status <> 'ended' OR s.ended_at IS NULL OR s.ended_at >= $4)
          AND (s.provider_read_at IS NULL
               OR EXISTS (SELECT 1 FROM billing.psp_reads r
                           WHERE r.merchant_id = s.merchant_id AND r.subscription_id = s.id))
        LIMIT 1
    ) unk ON true
    LEFT JOIN LATERAL (
        SELECT 1 AS hit
        FROM billing.subscriptions s
        WHERE s.merchant_id = p.merchant_id AND s.psp_id = p.id AND s.deleted_at IS NULL
          AND s.status = 'ended' AND s.ended_at IS NULL
          AND (s.started_at IS NULL OR s.started_at < $5)
          AND (s.provider_read_at IS NULL
               OR EXISTS (SELECT 1 FROM billing.psp_reads r
                           WHERE r.merchant_id = s.merchant_id AND r.subscription_id = s.id))
        LIMIT 1
    ) null_end ON true
    WHERE p.merchant_id = $1 AND p.id = ANY($2::uuid[])
)
SELECT b.id,
       CASE WHEN b.raw_book_as_of IS NOT NULL THEN LEAST(b.raw_book_as_of, $3::timestamptz) END AS book_as_of,
       (imp.hit IS NOT NULL) AS has_imported_mrr,
       (priced.hit IS NOT NULL) AS has_priced_sub,
       b.window_complete,
       (b.window_complete AND draining.hit IS NOT NULL AND live_pending.hit IS NULL AND cancel_pending.hit IS NULL) AS window_verified
FROM base b
LEFT JOIN LATERAL (
    SELECT 1 AS hit
    FROM billing.mrr_movement_lines ml
    WHERE ml.merchant_id = b.merchant_id AND ml.psp_id = b.id
    LIMIT 1
) imp ON true
LEFT JOIN LATERAL (
    SELECT 1 AS hit
    FROM billing.subscriptions s
    WHERE s.merchant_id = b.merchant_id AND s.psp_id = b.id AND s.deleted_at IS NULL
      AND s.price_id IS NOT NULL
    LIMIT 1
) priced ON true
LEFT JOIN LATERAL (
    SELECT 1 AS hit
    FROM billing.psp_reads r
    WHERE r.merchant_id = b.merchant_id AND r.psp_id = b.id
    ORDER BY r.due_at
    LIMIT 1
) draining ON true
LEFT JOIN LATERAL (
    SELECT 1 AS hit
    FROM billing.subscriptions s
    WHERE s.merchant_id = b.merchant_id AND s.psp_id = b.id AND s.deleted_at IS NULL
      AND s.status <> 'ended'
      AND (s.started_at IS NULL OR s.started_at < $5)
      AND (s.provider_read_at IS NULL
           OR (b.stale_since IS NOT NULL AND s.provider_read_at < b.stale_since)
           OR s.status = 'past_due'
           OR (s.collection_policy <> 'engine' AND s.current_period_ends_at IS NULL)
           OR (s.status = 'active' AND NOT s.cancel_at_period_end AND s.collection_policy <> 'engine'
               AND s.current_period_ends_at IS NOT NULL AND s.current_period_ends_at <= $3)
           OR EXISTS (SELECT 1 FROM billing.psp_reads r
                       WHERE r.merchant_id = s.merchant_id AND r.subscription_id = s.id))
    LIMIT 1
) live_pending ON true
LEFT JOIN LATERAL (
    SELECT 1 AS hit
    FROM billing.subscriptions s
    WHERE s.merchant_id = b.merchant_id AND s.psp_id = b.id AND s.deleted_at IS NULL
      AND s.ended_at IS NOT NULL AND s.ended_at >= $4
      AND (s.started_at IS NULL OR s.started_at < $5)
      AND (s.provider_read_at IS NULL
           OR (b.stale_since IS NOT NULL AND s.provider_read_at < b.stale_since)
           OR EXISTS (SELECT 1 FROM billing.psp_reads r
                       WHERE r.merchant_id = s.merchant_id AND r.subscription_id = s.id))
    LIMIT 1
) cancel_pending ON true`

// excludedTestPSPs returns the non-live PSPs excluded by moneyutil.ExcludedTestPSP: none
// until the merchant has at least one live PSP (including archived ones), then
// every non-live PSP.
func excludedTestPSPs(rows []gen.ListPSPFreshnessRow) map[billing.PSPID]bool {
	hasLive := false
	for _, row := range rows {
		if row.Live {
			hasLive = true
			break
		}
	}
	if !hasLive {
		return nil
	}
	var out map[billing.PSPID]bool
	for _, row := range rows {
		if !row.Live {
			if out == nil {
				out = map[billing.PSPID]bool{}
			}
			out[billing.PSPID(row.PspID)] = true
		}
	}
	return out
}

// knownAt reads the merchant's known-throughs at plan.AsOf and which stale
// PSPs hold records in the plan's range.
func (s *Service) knownAt(ctx context.Context, plan *Plan) (*known, error) {
	mid, err := merchant.Require(ctx)
	if err != nil {
		return nil, err
	}
	k := &known{}
	err = s.db.ReadMerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		list, pspRows, err := reconcile.KnownThroughs(ctx, s.db.NewWithPgxTx(tx).Gen(ctx), mid.UUID(), plan.AsOf)
		if err != nil {
			return err
		}
		for i := range list {
			list[i].KnownThrough = utcPtr(list[i].KnownThrough)
			list[i].HistoryKnownFrom = utcPtr(list[i].HistoryKnownFrom)
		}
		k.list = list
		k.testExcluded = excludedTestPSPs(pspRows)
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
			var hasImportedMRR, hasPricedSub, windowComplete, windowVerified bool
			if err := brows.Scan(&pspID, &bookAsOf, &hasImportedMRR, &hasPricedSub, &windowComplete, &windowVerified); err != nil {
				return fmt.Errorf("known-through: book MRR history: %w", err)
			}
			pid := billing.PSPID(pspID)
			if !windowComplete {
				if k.bookIncomplete == nil {
					k.bookIncomplete = map[billing.PSPID]bool{}
				}
				k.bookIncomplete[pid] = true
			}
			if bookAsOf != nil {
				if k.bookAsOf == nil {
					k.bookAsOf = map[billing.PSPID]time.Time{}
				}
				k.bookAsOf[pid] = bookAsOf.UTC()
			}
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
			case !hasPricedSub && bookAsOf != nil:
				if k.bookUnpriced == nil {
					k.bookUnpriced = map[billing.PSPID]time.Time{}
				}
				k.bookUnpriced[pid] = bookAsOf.UTC()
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
	return k.throughFor(covers, throughProvider)
}

// liveMoneyThrough is like through, skipping non-live PSPs excluded by
// moneyutil.ExcludedTestPSP once the merchant has a live PSP.
func (k *known) liveMoneyThrough(covers func(billing.PSPKnownThrough) bool) (at *time.Time, held bool) {
	return k.throughFor(covers, throughLiveMoney)
}

// liveRiskThrough is like liveMoneyThrough, skipping unpriced zero-MRR book
// PSPs (bookUnpriced) when another covered live-money PSP has MRR data so an
// unconfigured unpriced PSP neither blanks nor rewinds live at-risk MRR while
// stale priced PSPs still gate risk measures by provider freshness.
func (k *known) liveRiskThrough(covers func(billing.PSPKnownThrough) bool) (at *time.Time, held bool) {
	return k.throughFor(covers, throughLiveRisk)
}

// bookMRRThrough is like liveMoneyThrough, falling back to bookThrough (and
// bookUnpriced when another covered live-money PSP has MRR data) for held PSPs
// with no provider evidence yet. Used strictly for non-cohort fromBookMRR
// measures.
func (k *known) bookMRRThrough(covers func(billing.PSPKnownThrough) bool) (at *time.Time, held bool) {
	return k.throughFor(covers, throughBookMRR)
}

// bookCohortThrough is like bookMRRThrough but requires complete windows
// (!bookIncomplete) for bookThrough so incomplete historical cancellations on a
// priced PSP never introduce survivorship bias into cohort_retention. Unpriced
// zero-MRR PSPs still fall back to bookUnpriced when another covered live-money
// PSP has MRR data.
func (k *known) bookCohortThrough(covers func(billing.PSPKnownThrough) bool) (at *time.Time, held bool) {
	return k.throughFor(covers, throughBookCohort)
}

func (k *known) hasOtherMRR(covers func(billing.PSPKnownThrough) bool) bool {
	if len(k.bookUnpriced) == 0 {
		return false
	}
	for _, f := range k.list {
		if k.testExcluded[f.PSPID] || !covers(f) || !f.HasData {
			continue
		}
		if f.Current || f.KnownThrough != nil {
			return true
		}
		if _, ok := k.bookThrough[f.PSPID]; ok {
			return true
		}
	}
	return false
}

func (k *known) skipsUnpriced(f billing.PSPKnownThrough, mode throughMode, hasOtherMRR bool) bool {
	if !mode.usesOtherMRR() || !hasOtherMRR || f.KnownThrough != nil {
		return false
	}
	_, ok := k.bookUnpriced[f.PSPID]
	return ok
}

// hasSynced reports whether at least one covered PSP with data (excluding
// test-excluded PSPs when mode excludes them) has provider freshness evidence.
// Owner decision (2026-12-11): when at least one PSP is synced and another is
// undated, combined All-PSPs views compute from synced PSPs rather than
// blanking to null while result.Freshness reports the undated PSP(s).
func (k *known) hasSynced(covers func(billing.PSPKnownThrough) bool, mode throughMode) bool {
	for _, f := range k.list {
		if mode.excludesTest() && k.testExcluded[f.PSPID] {
			continue
		}
		if !covers(f) || !f.HasData {
			continue
		}
		if f.Current || f.KnownThrough != nil {
			return true
		}
	}
	return false
}

func (k *known) pspThrough(f billing.PSPKnownThrough, mode throughMode, hasOtherMRR bool) *time.Time {
	if f.KnownThrough != nil {
		return f.KnownThrough
	}
	switch mode {
	case throughBookMRR:
		if b, ok := k.bookThrough[f.PSPID]; ok {
			v := b
			return &v
		}
		if hasOtherMRR {
			if b, ok := k.bookUnpriced[f.PSPID]; ok {
				v := b
				return &v
			}
		}
	case throughBookCohort:
		if !k.bookIncomplete[f.PSPID] {
			if b, ok := k.bookThrough[f.PSPID]; ok {
				v := b
				return &v
			}
		}
		if hasOtherMRR {
			if b, ok := k.bookUnpriced[f.PSPID]; ok {
				v := b
				return &v
			}
		}
	case throughMembers:
		if b, ok := k.bookThrough[f.PSPID]; ok {
			v := b
			return &v
		}
		if b, ok := k.bookAsOf[f.PSPID]; ok {
			v := b
			return &v
		}
	}
	return nil
}

func (k *known) throughFor(covers func(billing.PSPKnownThrough) bool, mode throughMode) (at *time.Time, held bool) {
	otherMRR := mode.usesOtherMRR() && k.hasOtherMRR(covers)
	synced := k.hasSynced(covers, mode)
	for _, f := range k.held {
		if mode.excludesTest() && k.testExcluded[f.PSPID] {
			continue
		}
		if !covers(f) {
			continue
		}
		if k.skipsUnpriced(f, mode, otherMRR) {
			continue
		}
		kt := k.pspThrough(f, mode, otherMRR)
		if kt == nil {
			// Skip undated PSPs when another covered PSP has synced provider
			// data so combined views emit partial/lower-bound figures instead
			// of blanking; cohort_retention still blocks on incomplete priced
			// book imports to prevent survivorship bias.
			if synced && !(mode == throughBookCohort && k.bookIncomplete[f.PSPID]) {
				continue
			}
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
// Book-reconstructed MRR measures fall back to bookThrough (requiring complete
// windows for cohort_retention); live risk measures skip unpriced zero-MRR book
// PSPs when another live-money PSP has MRR; member measures fall back to
// bookAsOf so charts shade the projected window grey without nulling projected
// counts.
func (k *known) knownThrough(plan *Plan) *time.Time {
	cols := plan.splitPSPColumns(0)
	var modes []throughMode
	if len(cols.provider) > 0 {
		modes = append(modes, throughProvider)
	}
	if len(cols.liveMoney) > 0 {
		modes = append(modes, throughLiveMoney)
	}
	if len(cols.liveRisk) > 0 {
		modes = append(modes, throughLiveRisk)
	}
	if len(cols.bookCohort) > 0 {
		modes = append(modes, throughBookCohort)
	}
	if len(cols.bookMRR) > 0 {
		modes = append(modes, throughBookMRR)
	}
	if len(modes) == 0 && plan.hasMemberMeasure() {
		modes = append(modes, throughMembers)
	}
	if len(modes) == 0 {
		return nil
	}
	var earliest *time.Time
	for _, mode := range modes {
		at, held := k.throughFor(plan.admits, mode)
		if !held {
			continue
		}
		if at == nil {
			return nil
		}
		if earliest == nil || at.Before(*earliest) {
			earliest = at
		}
	}
	if earliest != nil && earliest.Before(plan.To) {
		return earliest
	}
	return nil
}

// hasUndatedHeld reports whether any freshness mode affecting plan is held by
// an unread PSP (known through no instant yet). Results computed while an
// affecting PSP is unread must not be written to the result cache, or stale
// pre-sync zeros would be served after that PSP catches up.
func (k *known) hasUndatedHeld(plan *Plan) bool {
	if k == nil || len(k.held) == 0 {
		return false
	}
	cols := plan.splitPSPColumns(0)
	var modes []throughMode
	if len(cols.provider) > 0 {
		modes = append(modes, throughProvider)
	}
	if len(cols.liveMoney) > 0 {
		modes = append(modes, throughLiveMoney)
	}
	if len(cols.liveRisk) > 0 {
		modes = append(modes, throughLiveRisk)
	}
	if len(cols.bookCohort) > 0 {
		modes = append(modes, throughBookCohort)
	}
	if len(cols.bookMRR) > 0 {
		modes = append(modes, throughBookMRR)
	}
	if len(modes) == 0 && plan.hasMemberMeasure() {
		modes = append(modes, throughMembers)
	}
	for _, mode := range modes {
		if at, held := k.throughFor(plan.admits, mode); held && at == nil {
			return true
		}
	}
	return false
}

type pspColumns struct {
	provider   []int
	liveMoney  []int
	liveRisk   []int
	bookMRR    []int
	bookCohort []int
}

func (c pspColumns) empty() bool {
	return len(c.provider) == 0 && len(c.liveMoney) == 0 && len(c.liveRisk) == 0 && len(c.bookMRR) == 0 && len(c.bookCohort) == 0
}

func (c pspColumns) modes() []throughMode {
	var modes []throughMode
	if len(c.provider) > 0 {
		modes = append(modes, throughProvider)
	}
	if len(c.liveMoney) > 0 {
		modes = append(modes, throughLiveMoney)
	}
	if len(c.liveRisk) > 0 {
		modes = append(modes, throughLiveRisk)
	}
	if len(c.bookCohort) > 0 {
		modes = append(modes, throughBookCohort)
	}
	if len(c.bookMRR) > 0 {
		modes = append(modes, throughBookMRR)
	}
	return modes
}

// splitPSPColumns partitions the row positions of the plan's PSP-gated
// measures into non-live-money PSP columns, provider-evidence live-money
// columns, live risk columns, book-reconstructed MRR columns, and
// book-reconstructed cohort columns, the row's measures starting at offset.
func (p *Plan) splitPSPColumns(offset int) pspColumns {
	var cols pspColumns
	for i, m := range p.Measures {
		if !fromPSPs(m) {
			continue
		}
		col := offset + len(p.Dims) + i
		switch {
		case fromBookCohort(m):
			cols.bookCohort = append(cols.bookCohort, col)
		case fromBookMRR(m):
			cols.bookMRR = append(cols.bookMRR, col)
		case fromLiveRisk(m):
			cols.liveRisk = append(cols.liveRisk, col)
		case fromLiveMoney(m):
			cols.liveMoney = append(cols.liveMoney, col)
		default:
			cols.provider = append(cols.provider, col)
		}
	}
	return cols
}

func (p *Plan) hasMemberMeasure() bool {
	for _, m := range p.Measures {
		if isMemberMeasure(m) {
			return true
		}
	}
	return false
}

// markSeries nulls each series point at or after the known-through of the
// held PSPs its row sums, or every one when one of them is undated.
func (k *known) markSeries(plan *Plan, rows [][]any) {
	cols := plan.splitPSPColumns(1)
	if cols.empty() || len(k.held) == 0 {
		return
	}
	for _, row := range rows {
		bucket, err := time.Parse(time.RFC3339, row[0].(string))
		if err != nil {
			continue
		}
		covers := plan.covers(row, 1)
		if len(cols.provider) > 0 {
			if at, held := k.through(covers); held && (at == nil || !bucket.Before(*at)) {
				for _, c := range cols.provider {
					row[c] = nil
				}
			}
		}
		if len(cols.liveMoney) > 0 {
			if at, held := k.liveMoneyThrough(covers); held && (at == nil || !bucket.Before(*at)) {
				for _, c := range cols.liveMoney {
					row[c] = nil
				}
			}
		}
		if len(cols.liveRisk) > 0 {
			if at, held := k.liveRiskThrough(covers); held && (at == nil || !bucket.Before(*at)) {
				for _, c := range cols.liveRisk {
					row[c] = nil
				}
			}
		}
		if len(cols.bookMRR) > 0 {
			if at, held := k.bookMRRThrough(covers); held && (at == nil || !bucket.Before(*at)) {
				for _, c := range cols.bookMRR {
					row[c] = nil
				}
			}
		}
		if len(cols.bookCohort) > 0 {
			if at, held := k.bookCohortThrough(covers); held && (at == nil || !bucket.Before(*at)) {
				for _, c := range cols.bookCohort {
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
	cols := plan.splitPSPColumns(1)
	if cols.empty() || len(k.held) == 0 {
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
		start := later(bucket, plan.From)
		origEnd := earlier(ends[bucket.UnixNano()], plan.To)
		cutMonths := monthsIn(start, *at, plan.zone())
		origMonths := monthsIn(start, origEnd, plan.zone())
		for _, c := range cols {
			if known != nil {
				row[c] = rescaleCutCell(plan.Measures[c-1-len(plan.Dims)], known[c], cutMonths, origMonths)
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
		if len(cols.provider) > 0 {
			at, held := k.through(covers)
			if err := applyCols(row, bucket, cols.provider, at, held); err != nil {
				return err
			}
		}
		if len(cols.liveMoney) > 0 {
			at, held := k.liveMoneyThrough(covers)
			if err := applyCols(row, bucket, cols.liveMoney, at, held); err != nil {
				return err
			}
		}
		if len(cols.liveRisk) > 0 {
			at, held := k.liveRiskThrough(covers)
			if err := applyCols(row, bucket, cols.liveRisk, at, held); err != nil {
				return err
			}
		}
		if len(cols.bookMRR) > 0 {
			at, held := k.bookMRRThrough(covers)
			if err := applyCols(row, bucket, cols.bookMRR, at, held); err != nil {
				return err
			}
		}
		if len(cols.bookCohort) > 0 {
			at, held := k.bookCohortThrough(covers)
			if err := applyCols(row, bucket, cols.bookCohort, at, held); err != nil {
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

type lastKnownColGroup struct {
	cols, flows []int
	mode        throughMode
}

type indexedCut struct {
	res     *Result
	primary map[string][]any
	compare map[string][]any
}

func indexCutRows(rows [][]any, dimCount int) map[string][]any {
	if len(rows) == 0 {
		return nil
	}
	idx := make(map[string][]any, len(rows))
	for _, r := range rows {
		k := fmt.Sprint(r[:dimCount])
		if _, exists := idx[k]; !exists {
			idx[k] = r
		}
	}
	return idx
}

func (c *indexedCut) row(isPrimary bool, key string) []any {
	if isPrimary {
		return c.primary[key]
	}
	return c.compare[key]
}

func (c *indexedCut) rows(isPrimary bool) [][]any {
	if isPrimary {
		return c.res.Rows
	}
	return c.res.CompareRows
}

func clearCols(row []any, cols []int) {
	for _, c := range cols {
		row[c] = nil
	}
}

func lastKnownColumnGroups(plan *Plan, cols pspColumns) (others []int, groups []lastKnownColGroup) {
	var flows pspColumns
	for i, m := range plan.Measures {
		c := len(plan.Dims) + i
		if !fromPSPs(m) {
			others = append(others, c)
			continue
		}
		if snapshot(m) {
			continue
		}
		switch {
		case fromBookCohort(m):
			flows.bookCohort = append(flows.bookCohort, c)
		case fromBookMRR(m):
			flows.bookMRR = append(flows.bookMRR, c)
		case fromLiveRisk(m):
			flows.liveRisk = append(flows.liveRisk, c)
		case fromLiveMoney(m):
			flows.liveMoney = append(flows.liveMoney, c)
		default:
			flows.provider = append(flows.provider, c)
		}
	}
	for _, g := range []lastKnownColGroup{
		{cols: cols.provider, flows: flows.provider, mode: throughProvider},
		{cols: cols.liveMoney, flows: flows.liveMoney, mode: throughLiveMoney},
		{cols: cols.liveRisk, flows: flows.liveRisk, mode: throughLiveRisk},
		{cols: cols.bookMRR, flows: flows.bookMRR, mode: throughBookMRR},
		{cols: cols.bookCohort, flows: flows.bookCohort, mode: throughBookCohort},
	} {
		if len(g.cols) > 0 {
			groups = append(groups, g)
		}
	}
	return others, groups
}

type lastKnownRunner struct {
	ctx             context.Context
	plan            *Plan
	k               *known
	figures         func(context.Context, *Plan) (*Result, error)
	others          []int
	groups          []lastKnownColGroup
	cuts            map[time.Time]*indexedCut
	cutCompareRange *RangeOut
}

func (r *lastKnownRunner) rowKey(row []any) string {
	return fmt.Sprint(row[:len(r.plan.Dims)])
}

func (r *lastKnownRunner) read(at time.Time, isPrimary bool) (*indexedCut, error) {
	cut, ok := r.cuts[at]
	if !ok {
		res, err := r.figures(r.ctx, r.plan.cutAt(at))
		if err != nil {
			return nil, err
		}
		dimCount := len(r.plan.Dims)
		cut = &indexedCut{
			res:     res,
			primary: indexCutRows(res.Rows, dimCount),
			compare: indexCutRows(res.CompareRows, dimCount),
		}
		r.cuts[at] = cut
	}
	if !isPrimary {
		r.recordCompareRange(cut.res.CompareRange)
	}
	return cut, nil
}

func (r *lastKnownRunner) recordCompareRange(rg *RangeOut) {
	if rg == nil {
		return
	}
	if r.cutCompareRange == nil || rg.To.Before(r.cutCompareRange.To) || (rg.To.Equal(r.cutCompareRange.To) && rg.From.After(r.cutCompareRange.From)) {
		cp := *rg
		r.cutCompareRange = &cp
	}
}

func (r *lastKnownRunner) applyGroup(merged []any, covers func(billing.PSPKnownThrough) bool, k2 string, g lastKnownColGroup, isPrimary bool) (bool, error) {
	at, held := r.k.throughFor(covers, g.mode)
	switch {
	case !held || at != nil && !at.Before(r.plan.To):
		return true, nil
	case at == nil || (!at.After(r.plan.From) && len(g.cols) == len(g.flows)):
		clearCols(merged, g.cols)
		return true, nil
	}
	cut, err := r.read(*at, isPrimary)
	if err != nil {
		return false, err
	}
	match := cut.row(isPrimary, k2)
	if match == nil {
		clearCols(merged, g.cols)
		return false, nil
	}
	for _, c := range g.cols {
		merged[c] = match[c]
	}
	if !at.After(r.plan.From) {
		clearCols(merged, g.flows)
	}
	return true, nil
}

func (r *lastKnownRunner) takeRow(row []any, seen map[string]bool, out *[][]any, isPrimary bool) error {
	k2 := r.rowKey(row)
	if seen[k2] {
		return nil
	}
	seen[k2] = true
	covers := r.plan.covers(row, 0)
	merged := append([]any(nil), row...)
	kept := len(r.others) > 0
	for _, g := range r.groups {
		groupKept, err := r.applyGroup(merged, covers, k2, g, isPrimary)
		if err != nil {
			return err
		}
		kept = kept || groupKept
	}
	if kept {
		*out = append(*out, merged)
	}
	return nil
}

// appendUnsplitCutRows adds rows present at a group's cut instant that vanished
// by plan.To (e.g. MRR ended since), skipping pure-flow cuts at or before plan.From.
func (r *lastKnownRunner) appendUnsplitCutRows(seen map[string]bool, out *[][]any, isPrimary bool) error {
	for _, g := range r.groups {
		gkt, held := r.k.throughFor(r.plan.admits, g.mode)
		if !held || gkt == nil || !gkt.Before(r.plan.To) || (!gkt.After(r.plan.From) && len(g.cols) == len(g.flows)) {
			continue
		}
		cut, err := r.read(*gkt, isPrimary)
		if err != nil {
			return err
		}
		for _, row := range cut.rows(isPrimary) {
			if err := r.takeRow(row, seen, out, isPrimary); err != nil {
				return err
			}
		}
	}
	return nil
}

func (r *lastKnownRunner) appendSplitCutRowsForHeld(f billing.PSPKnownThrough, otherMRR bool, seen map[string]bool, out *[][]any, isPrimary bool) error {
	for _, g := range r.groups {
		if g.mode.excludesTest() && r.k.testExcluded[f.PSPID] {
			continue
		}
		modeOtherMRR := g.mode.usesOtherMRR() && otherMRR
		if r.k.skipsUnpriced(f, g.mode, modeOtherMRR) {
			continue
		}
		gkt := r.k.pspThrough(f, g.mode, modeOtherMRR)
		if gkt == nil || !gkt.Before(r.plan.To) || (!gkt.After(r.plan.From) && len(g.cols) == len(g.flows)) {
			continue
		}
		cut, err := r.read(*gkt, isPrimary)
		if err != nil {
			return err
		}
		for _, row := range cut.rows(isPrimary) {
			at, held := r.k.throughFor(r.plan.covers(row, 0), g.mode)
			if !held || at == nil || !at.Equal(*gkt) {
				continue
			}
			if err := r.takeRow(row, seen, out, isPrimary); err != nil {
				return err
			}
		}
	}
	return nil
}

func (r *lastKnownRunner) pick(base [][]any, isPrimary bool) ([][]any, error) {
	var out [][]any
	seen := make(map[string]bool, len(base))
	for _, row := range base {
		if err := r.takeRow(row, seen, &out, isPrimary); err != nil {
			return nil, err
		}
	}
	splitsPSP := slices.Contains(r.plan.Dims, "psp") || slices.Contains(r.plan.Dims, "rail")
	if !splitsPSP {
		if err := r.appendUnsplitCutRows(seen, &out, isPrimary); err != nil {
			return nil, err
		}
		return out, nil
	}
	otherMRR := r.k.hasOtherMRR(r.plan.admits)
	for _, f := range r.k.held {
		if !r.plan.admits(f) {
			continue
		}
		if err := r.appendSplitCutRowsForHeld(f, otherMRR, seen, &out, isPrimary); err != nil {
			return nil, err
		}
	}
	return out, nil
}

func (s *Service) lastKnownWith(ctx context.Context, plan *Plan, k *known, res *Result, figures func(context.Context, *Plan) (*Result, error)) (*Result, error) {
	cols := plan.splitPSPColumns(0)
	if cols.empty() || len(k.held) == 0 {
		return res, nil
	}
	others, groups := lastKnownColumnGroups(plan, cols)
	runner := &lastKnownRunner{
		ctx:     ctx,
		plan:    plan,
		k:       k,
		figures: figures,
		others:  others,
		groups:  groups,
		cuts:    map[time.Time]*indexedCut{},
	}
	rows, err := runner.pick(res.Rows, true)
	if err != nil {
		return nil, err
	}
	compare, err := runner.pick(res.CompareRows, false)
	if err != nil {
		return nil, err
	}
	res.Rows = rows
	if res.CompareRows != nil || len(compare) > 0 {
		res.CompareRows = compare
	}
	if runner.cutCompareRange != nil && res.CompareRange != nil {
		res.CompareRange = runner.cutCompareRange
	}
	return res, nil
}

// cutAt is the plan read through at: its range ends there while keeping p.AsOf
// so backdated facts already recorded by p.AsOf with effective dates before at
// stay visible and Layer-3 MRR rollups remain eligible. A range starting after
// at keeps its length, ending at at: only its snapshots are then the range's
// (lastKnown nulls its flows).
func (p *Plan) cutAt(at time.Time) *Plan {
	c := *p
	// A cut covers its own span, so it keys by From and To.
	c.Window = ""
	c.To = at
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
	cols := plan.splitPSPColumns(0)
	if cols.empty() {
		return false
	}
	if slices.Contains(plan.Dims, "psp") || slices.Contains(plan.Dims, "rail") {
		return true
	}
	for _, mode := range cols.modes() {
		if _, held := k.throughFor(plan.admits, mode); held {
			return true
		}
	}
	return false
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
	cols := plan.splitPSPColumns(0)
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
	if len(cols.provider) > 0 {
		if at, held := k.through(plan.admits); held {
			addAt(at)
		}
	}
	if len(cols.liveMoney) > 0 {
		if at, held := k.liveMoneyThrough(plan.admits); held {
			addAt(at)
		}
	}
	if len(cols.liveRisk) > 0 {
		if at, held := k.liveRiskThrough(plan.admits); held {
			addAt(at)
		}
	}
	if len(cols.bookMRR) > 0 {
		if at, held := k.bookMRRThrough(plan.admits); held {
			addAt(at)
		}
	}
	if len(cols.bookCohort) > 0 {
		if at, held := k.bookCohortThrough(plan.admits); held {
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
			FamScheduled, FamRunoff, FamCheckouts, FamRenewalsDue, FamForecast, FamNewSalesForecast, FamMembers, FamMemberMoves, FamUnconfirmed:
		default:
			return true
		}
	}
	return false
}

// fromLiveMoney reports a PSP-gated measure whose SQL facts leave out test
// PSPs once the merchant has a live PSP (livemoney). A test PSP excluded from
// the measure's SQL cannot hold back its known-through or null its rows.
func fromLiveMoney(m *Measure) bool {
	if !fromPSPs(m) {
		return false
	}
	for _, leaf := range m.components() {
		if leaf.Prior {
			continue
		}
		switch leaf.Family {
		case FamMRR, FamMRRFlows, FamMRRBase, FamMRRTrailing, FamExpansion, FamPlanMoves, FamEntries,
			FamCommitted, FamCommittedNRR, FamCancellations, FamCohort, FamRisk, FamRiskMoves,
			FamPayments, FamDisputes, FamRevenue, FamBalances, FamCreditsSold:
		default:
			return false
		}
	}
	return true
}

// fromLiveRisk reports a live-money PSP-gated risk measure (mrr_at_risk,
// net_new_mrr_at_risk). Like throughLiveMoney it requires provider freshness
// from priced PSPs, but skips unpriced zero-MRR book PSPs (bookUnpriced) when
// another covered live-money PSP has MRR so an unconfigured unpriced PSP
// neither blanks nor rewinds live at-risk MRR back to book.as_of.
func fromLiveRisk(m *Measure) bool {
	if !fromLiveMoney(m) {
		return false
	}
	for _, leaf := range m.components() {
		if leaf.Prior {
			continue
		}
		switch leaf.Family {
		case FamRisk, FamRiskMoves:
		default:
			return false
		}
	}
	return true
}

// fromBookMRR reports a PSP-gated measure whose facts are reconstructed from
// imported MRR history when a PSP has no provider evidence yet.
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
		case FamMRR, FamMRRFlows, FamMRRBase, FamMRRTrailing, FamExpansion, FamPlanMoves, FamEntries, FamCommitted, FamCommittedNRR, FamCancellations, FamCohort:
		default:
			return false
		}
	}
	return true
}

// fromBookCohort reports a book-reconstructed measure that requires complete
// historical windows (cohort_retention) to avoid survivorship bias.
func fromBookCohort(m *Measure) bool {
	if !fromBookMRR(m) {
		return false
	}
	for _, leaf := range m.components() {
		if !leaf.Prior && leaf.Family == FamCohort {
			return true
		}
	}
	return false
}

// isMemberMeasure reports a membership access measure (members, net_new_members)
// whose trailing window is projected rather than nulled while still exposing
// known_through so charts shade the projected window grey.
func isMemberMeasure(m *Measure) bool {
	for _, leaf := range m.components() {
		if !leaf.Prior && (leaf.Family == FamMembers || leaf.Family == FamMemberMoves) {
			return true
		}
	}
	return false
}

// cohortLTVKnownFrom returns the latest non-nil HistoryKnownFrom across
// admitted live-money PSPs holding data. Payment history before this instant is
// incomplete, so cumulative cohort LTV for cohorts starting before it cannot be
// stated reliably.
func (k *known) cohortLTVKnownFrom(plan *Plan) *time.Time {
	if k == nil {
		return nil
	}
	var latest *time.Time
	for _, f := range k.list {
		if k.testExcluded[f.PSPID] || !f.HasData || !plan.admits(f) || f.HistoryKnownFrom == nil {
			continue
		}
		if latest == nil || f.HistoryKnownFrom.After(*latest) {
			t := f.HistoryKnownFrom.UTC()
			latest = &t
		}
	}
	return latest
}

// gateCohortLTV nulls cohort_ltv cells for cohorts whose opening month begins
// before the latest admitted PSP's HistoryKnownFrom while keeping the rows so
// callers can render them as unknown/gated.
func (k *known) gateCohortLTV(plan *Plan, res *Result) {
	if k == nil || plan == nil || res == nil {
		return
	}
	cohortIdx := slices.Index(plan.Dims, "cohort")
	if cohortIdx < 0 {
		return
	}
	offset := 0
	if plan.HasTime {
		offset = 1
	}
	var ltvCols []int
	for i, m := range plan.Measures {
		if isCohortLTVMeasure(m) {
			ltvCols = append(ltvCols, offset+len(plan.Dims)+i)
		}
	}
	if len(ltvCols) == 0 {
		return
	}
	from := k.cohortLTVKnownFrom(plan)
	if from == nil {
		return
	}
	zone := plan.zone()
	gateRows := func(rows [][]any) {
		for _, row := range rows {
			if offset+cohortIdx >= len(row) {
				continue
			}
			label, ok := row[offset+cohortIdx].(string)
			if !ok {
				continue
			}
			cohortStart, ok := parseCohortStart(label, zone)
			if !ok || !cohortStart.Before(*from) {
				continue
			}
			for _, c := range ltvCols {
				if c < len(row) {
					row[c] = nil
				}
			}
		}
	}
	gateRows(res.Rows)
	gateRows(res.CompareRows)
}

// pastKnownThrough is SQL true when the row's instant at falls after the
// known-through of its PSP, stale: what OpenRails could not see. Its evidence
// is reconcile.KnownThroughs'.
func pastKnownThrough(merchant, psp, at string) string {
	return `EXISTS (SELECT 1 FROM billing.psp_sync_state kt
		WHERE kt.merchant_id = ` + merchant + ` AND kt.psp_id = ` + psp + ` AND kt.stale_since IS NOT NULL
		AND ` + at + ` > COALESCE(greatest(kt.read_at, kt.last_webhook_at, kt.last_pull_at), '-infinity'::timestamptz))`
}
