package ccbill

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	ccbillint "github.com/open-rails/openrails/internal/integrations/ccbill"
	"github.com/open-rails/openrails/internal/reconcile"
)

// historyDay is one DataLink request: the longest range CCBill answers.
const historyDay = 24 * time.Hour

// historyRunDays bounds the days a test-mode account, which DataLink does not
// pace, reads in one run.
const historyRunDays = 31

// historyStore abstracts StepHistory's persistence calls so the history loop
// can be tested directly without requiring a live Postgres instance.
type historyStore interface {
	refreshWatermark(ctx context.Context) (time.Time, bool, error)
	needsActiveMembers(ctx context.Context) (bool, error)
	applyActiveMembers(ctx context.Context, records []ccbillint.CCBillRecord, now time.Time) error
	setRosterMark(ctx context.Context, at time.Time) error
	historyMark(ctx context.Context, domain string) (time.Time, bool, error)
	setHistoryMark(ctx context.Context, domain string, at time.Time) error
	historyFloor(ctx context.Context) (*time.Time, error)
	applyHistory(ctx context.Context, rows []ccbillint.DataLinkExportRow, now time.Time) error
}

type dbHistoryStore struct {
	database   *db.DB
	merchantID uuid.UUID
	psp        uuid.UUID
}

func (s dbHistoryStore) refreshWatermark(ctx context.Context) (time.Time, bool, error) {
	at, err := s.database.Gen(ctx).GetPSPRefreshWatermark(ctx, gen.GetPSPRefreshWatermarkParams{MerchantID: s.merchantID, PspID: s.psp})
	if errors.Is(err, pgx.ErrNoRows) {
		return time.Time{}, false, nil
	}
	return at.UTC(), err == nil, err
}

func (s dbHistoryStore) needsActiveMembers(ctx context.Context) (bool, error) {
	var rosterWatermark, rosterUpdated time.Time
	hasRoster := false
	err := s.database.Qx(ctx).QueryRow(ctx,
		`SELECT watermark_at, updated_at
		 FROM billing.psp_refresh_watermarks
		 WHERE merchant_id = $1::uuid AND psp_id = $2::uuid AND event_domain = 'roster'`,
		s.merchantID, s.psp,
	).Scan(&rosterWatermark, &rosterUpdated)
	if err == nil {
		hasRoster = true
	} else if !errors.Is(err, pgx.ErrNoRows) {
		return false, err
	}

	if !hasRoster {
		var needed bool
		err := s.database.Qx(ctx).QueryRow(ctx,
			`SELECT EXISTS (
				SELECT 1
				FROM billing.subscriptions s
				WHERE s.merchant_id = $1::uuid
				  AND s.psp_id = $2::uuid
				  AND s.rail = 'ccbill'
				  AND s.deleted_at IS NULL
				  AND s.collection_policy <> 'engine'
				  AND s.rail_subscription_id IS NOT NULL
				  AND s.status IN ('active', 'past_due')
				  AND (
				      s.provider_read_at IS NULL
				      OR s.current_period_ends_at IS NULL
				      OR s.started_at IS NULL
				      OR EXISTS (
				          SELECT 1 FROM billing.psp_reads r
				          WHERE r.merchant_id = s.merchant_id AND r.subscription_id = s.id
				      )
				  )
			)`,
			s.merchantID, s.psp,
		).Scan(&needed)
		return needed, err
	}

	var staleSince *time.Time
	err = s.database.Qx(ctx).QueryRow(ctx,
		`SELECT stale_since
		 FROM billing.psp_sync_state
		 WHERE merchant_id = $1::uuid AND psp_id = $2::uuid`,
		s.merchantID, s.psp,
	).Scan(&staleSince)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return false, err
	}

	if staleSince != nil && staleSince.After(rosterWatermark) {
		var needed bool
		err := s.database.Qx(ctx).QueryRow(ctx,
			`SELECT EXISTS (
				SELECT 1
				FROM billing.subscriptions s
				WHERE s.merchant_id = $1::uuid
				  AND s.psp_id = $2::uuid
				  AND s.rail = 'ccbill'
				  AND s.deleted_at IS NULL
				  AND s.collection_policy <> 'engine'
				  AND s.rail_subscription_id IS NOT NULL
				  AND s.status IN ('active', 'past_due')
				  AND (
				      s.provider_read_at IS NULL
				      OR s.provider_read_at < $3::timestamptz
				      OR s.current_period_ends_at IS NULL
				      OR s.started_at IS NULL
				  )
			)`,
			s.merchantID, s.psp, staleSince.UTC(),
		).Scan(&needed)
		if err != nil || needed {
			return needed, err
		}
	}

	var newlyImported bool
	err = s.database.Qx(ctx).QueryRow(ctx,
		`SELECT EXISTS (
			SELECT 1
			FROM billing.subscriptions s
			WHERE s.merchant_id = $1::uuid
			  AND s.psp_id = $2::uuid
			  AND s.rail = 'ccbill'
			  AND s.deleted_at IS NULL
			  AND s.collection_policy <> 'engine'
			  AND s.rail_subscription_id IS NOT NULL
			  AND s.status IN ('active', 'past_due')
			  AND s.created_at > $3::timestamptz
			  AND s.created_at > $4::timestamptz
			  AND (
			      s.provider_read_at IS NULL
			      OR s.current_period_ends_at IS NULL
			      OR s.started_at IS NULL
			  )
		)`,
		s.merchantID, s.psp, rosterWatermark.UTC(), rosterUpdated.UTC(),
	).Scan(&newlyImported)
	return newlyImported, err
}

func (s dbHistoryStore) applyActiveMembers(ctx context.Context, records []ccbillint.CCBillRecord, now time.Time) error {
	return ApplyActiveMembers(ctx, s.database, s.merchantID, s.psp, records, now)
}

func (s dbHistoryStore) setRosterMark(ctx context.Context, at time.Time) error {
	return s.database.Gen(ctx).UpsertPSPRosterMark(ctx, gen.UpsertPSPRosterMarkParams{MerchantID: s.merchantID, PspID: s.psp, WatermarkAt: at})
}

func (s dbHistoryStore) historyMark(ctx context.Context, domain string) (time.Time, bool, error) {
	at, err := s.database.Gen(ctx).GetPSPHistoryMark(ctx, gen.GetPSPHistoryMarkParams{MerchantID: s.merchantID, PspID: s.psp, EventDomain: domain})
	if errors.Is(err, pgx.ErrNoRows) {
		return time.Time{}, false, nil
	}
	return at.UTC(), err == nil, err
}

func (s dbHistoryStore) setHistoryMark(ctx context.Context, domain string, at time.Time) error {
	return s.database.Gen(ctx).UpsertPSPHistoryMark(ctx, gen.UpsertPSPHistoryMarkParams{MerchantID: s.merchantID, PspID: s.psp, EventDomain: domain, WatermarkAt: at})
}

func (s dbHistoryStore) historyFloor(ctx context.Context) (*time.Time, error) {
	return historyFloor(ctx, s.database.Gen(ctx), s.merchantID, s.psp)
}

func (s dbHistoryStore) applyHistory(ctx context.Context, rows []ccbillint.DataLinkExportRow, now time.Time) error {
	return ApplyHistory(ctx, s.database, s.merchantID, s.psp, rows, now)
}

// StepHistory reads the PSP's next days of DataLink history back from its
// cursor and applies them. When live CCBill subscriptions await initial
// hydration, DataLink slot #1 pulls ACTIVEMEMBERS first in a single CSV export
// before walking 24h historical transaction windows on subsequent slots.
// It answers when to read again: zero once the history is read back to what
// waits, or nothing waits.
func StepHistory(ctx context.Context, database *db.DB, merchantID, psp uuid.UUID, dl *ccbillint.DataLinkClient, now time.Time) (time.Duration, error) {
	return stepHistory(ctx, dbHistoryStore{database: database, merchantID: merchantID, psp: psp}, dl, now)
}

func stepHistory(ctx context.Context, store historyStore, dl *ccbillint.DataLinkClient, now time.Time) (time.Duration, error) {
	now = now.UTC().Truncate(time.Second)
	if dl.Paced() {
		at, ok, err := store.refreshWatermark(ctx)
		switch {
		case err != nil:
			return 0, err
		case ok && now.Sub(at) > historyDay:
			return ccbillint.DataLinkInterval, nil // current state first
		}
	}
	needActiveMembers, err := store.needsActiveMembers(ctx)
	if err != nil {
		return 0, err
	}
	if needActiveMembers {
		records, err := dl.FetchActiveMembers(ctx)
		if wait, paced := ccbillint.PacedFor(err); paced {
			return wait, nil
		}
		if err != nil {
			return 0, fmt.Errorf("ccbill active members: %w", err)
		}
		if err := store.applyActiveMembers(ctx, records, now); err != nil {
			return 0, err
		}
		if err := store.setRosterMark(ctx, now); err != nil {
			return 0, err
		}
		if dl.Paced() {
			floor, err := store.historyFloor(ctx)
			if err != nil || floor == nil {
				return 0, err
			}
			return ccbillint.DataLinkInterval, nil
		}
	}
	for read := 0; ; read++ {
		floor, err := store.historyFloor(ctx)
		if err != nil || floor == nil {
			return 0, err
		}
		cursor, started, err := store.historyMark(ctx, reconcile.HistoryCursor)
		if err != nil {
			return 0, err
		}
		if !started {
			// The read begins now: DataLink's history is answered to here.
			cursor = now
			if err := store.setHistoryMark(ctx, reconcile.HistoryRows, now); err != nil {
				return 0, err
			}
		}
		answered, _, err := store.historyMark(ctx, reconcile.HistoryRows)
		if err != nil {
			return 0, err
		}
		*floor = effectiveHistoryFloor(*floor, answered)
		if !cursor.After(*floor) {
			return 0, nil
		}
		if read == historyRunDays {
			return time.Second, nil
		}
		from := cursor.Add(-historyDay)
		if from.Before(*floor) {
			from = *floor
		}
		rows, err := dl.FetchTransactionExport(ctx, from, cursor, HistoryTypes)
		if wait, paced := ccbillint.PacedFor(err); paced {
			return wait, nil
		}
		if err != nil {
			return 0, fmt.Errorf("ccbill history [%s, %s): %w", from.Format(time.RFC3339), cursor.Format(time.RFC3339), err)
		}
		if err := store.applyHistory(ctx, rows, now); err != nil {
			return 0, err
		}
		if len(rows) > 0 {
			if err := store.setHistoryMark(ctx, reconcile.HistoryRows, from); err != nil {
				return 0, err
			}
		}
		if err := store.setHistoryMark(ctx, reconcile.HistoryCursor, from); err != nil {
			return 0, err
		}
		if dl.Paced() {
			return ccbillint.DataLinkInterval, nil
		}
	}
}

// effectiveHistoryFloor combines the waiting floor, quiet-history bound, and
// reconcile.HistoryFloor so StepHistory never walks earlier than HistoryFloor.
func effectiveHistoryFloor(floor, answered time.Time) time.Time {
	end := answered.Add(-reconcile.HistoryQuiet) // where DataLink's history ends
	if floor.Before(end) {
		floor = end
	}
	if floor.Before(reconcile.HistoryFloor) {
		floor = reconcile.HistoryFloor
	}
	return floor
}

// historyFloor is how far back the PSP's history is read while something
// waits: a day before the earliest known start still waiting for its price,
// or, while a start is unknown, bounded by reconcile.HistoryFloor. Nil when
// nothing waits.
func historyFloor(ctx context.Context, q *gen.Queries, merchantID, psp uuid.UUID) (*time.Time, error) {
	unknownStart, err := q.CCBillHistoryWaitsForStart(ctx, gen.CCBillHistoryWaitsForStartParams{MerchantID: merchantID, PspID: psp})
	if err != nil {
		return nil, err
	}
	if unknownStart {
		return boundedHistoryFloor(true, nil), nil
	}
	earliest, err := q.CCBillHistoryFloor(ctx, gen.CCBillHistoryFloorParams{MerchantID: merchantID, PspID: psp})
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return boundedHistoryFloor(false, earliest), nil
}

// boundedHistoryFloor computes the earliest timestamp CCBill history should
// walk back to, capped at reconcile.HistoryFloor.
func boundedHistoryFloor(unknownStart bool, earliest *time.Time) *time.Time {
	if unknownStart {
		floor := reconcile.HistoryFloor
		return &floor
	}
	if earliest == nil || earliest.IsZero() {
		return nil
	}
	floor := earliest.UTC().Add(-historyDay).Truncate(time.Second)
	if floor.Before(reconcile.HistoryFloor) {
		floor = reconcile.HistoryFloor
	}
	return &floor
}
