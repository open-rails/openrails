package reconcile

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/rivertype"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/integrations/ccbill"
	"github.com/open-rails/openrails/internal/merchant"
)

// A CCBill PSP's DataLink history is read back from now, a day per request,
// for what its imported subscriptions did not record: newest first, so a
// rebill names the price a member billed last. A live account's requests
// share its hourly slot with the refresh, which reads current state first:
// while the refresh is a day behind, the history waits. The cursor (the
// history mark) moves only past a day read and applied, so a read resumes
// where it stopped. It reads back to a day before the earliest known start
// still waiting for its price. A start the source did not record is no
// bound, its placeholder being no evidence of when it began: while one
// waits, the read goes on until DataLink's history ends, a stretch longer
// than any cycle with no row at all before the earliest day DataLink
// answered with one. It ends at that point in any case, and once nothing
// waits. It only reads.

// KindCCBillHistory reads a CCBill PSP's DataLink history back for what its
// subscriptions did not record.
const KindCCBillHistory = "openrails.ccbill_history"

// CCBillHistoryArgs names the PSP; one is outstanding per PSP.
type CCBillHistoryArgs struct {
	MerchantID uuid.UUID `json:"merchant_id" river:"unique"`
	PSPID      uuid.UUID `json:"psp_id" river:"unique"`
}

func (CCBillHistoryArgs) Kind() string { return KindCCBillHistory }

func (CCBillHistoryArgs) InsertOpts() river.InsertOpts {
	return river.InsertOpts{Queue: "billing", UniqueOpts: river.UniqueOpts{ByArgs: true, ByState: []rivertype.JobState{
		rivertype.JobStateAvailable, rivertype.JobStatePending, rivertype.JobStateRetryable, rivertype.JobStateRunning, rivertype.JobStateScheduled}}}
}

// QueueCCBillHistory queues each PSP's history read, in d's transaction; one
// already outstanding stands.
func QueueCCBillHistory(ctx context.Context, d *db.DB, psps []uuid.UUID) error {
	mid, err := merchant.Require(ctx)
	if err != nil {
		return err
	}
	for _, psp := range psps {
		args := CCBillHistoryArgs{MerchantID: mid.UUID(), PSPID: psp}
		opts := args.InsertOpts()
		if _, err := d.InsertRiverJob(ctx, args, &opts); err != nil {
			return fmt.Errorf("queue the ccbill history read: %w", err)
		}
	}
	return nil
}

// historyDay is one DataLink request: the longest range CCBill answers.
const historyDay = 24 * time.Hour

// historyQuiet is how long DataLink answers nothing before its history is
// taken to end: longer than a yearly cycle, so an account's live
// subscription shows a row in it. CCBill documents no retention limit.
const historyQuiet = 400 * historyDay

// historyRunDays bounds the days a test-mode account, which DataLink does not
// pace, reads in one run.
const historyRunDays = 31

// History marks (psp_refresh_watermarks event domains).
const (
	historyCursor = "history"
	historyRows   = "history_rows"
)

// CCBillHistoryStep reads the PSP's next days of DataLink history back from
// its cursor and applies them. It answers when to read again: zero once the
// history is read back to what waits, or nothing waits.
func CCBillHistoryStep(ctx context.Context, database *db.DB, merchantID, psp uuid.UUID, dl *ccbill.DataLinkClient, now time.Time) (time.Duration, error) {
	q := database.Gen(ctx)
	now = now.UTC().Truncate(time.Second)
	if dl.Paced() {
		at, err := q.GetPSPRefreshWatermark(ctx, gen.GetPSPRefreshWatermarkParams{MerchantID: merchantID, PspID: psp})
		switch {
		case err == nil && now.Sub(at) > historyDay:
			return ccbill.DataLinkInterval, nil // current state first
		case err != nil && !errors.Is(err, pgx.ErrNoRows):
			return 0, err
		}
	}
	mark := func(domain string) (time.Time, bool, error) {
		at, err := q.GetPSPHistoryMark(ctx, gen.GetPSPHistoryMarkParams{MerchantID: merchantID, PspID: psp, EventDomain: domain})
		if errors.Is(err, pgx.ErrNoRows) {
			return time.Time{}, false, nil
		}
		return at.UTC(), err == nil, err
	}
	setMark := func(domain string, at time.Time) error {
		return q.UpsertPSPHistoryMark(ctx, gen.UpsertPSPHistoryMarkParams{MerchantID: merchantID, PspID: psp, EventDomain: domain, WatermarkAt: at})
	}
	for read := 0; ; read++ {
		floor, err := ccbillHistoryFloor(ctx, q, merchantID, psp)
		if err != nil || floor == nil {
			return 0, err
		}
		cursor, started, err := mark(historyCursor)
		if err != nil {
			return 0, err
		}
		if !started {
			// The read begins now: DataLink's history is answered to here.
			cursor = now
			if err := setMark(historyRows, now); err != nil {
				return 0, err
			}
		}
		answered, _, err := mark(historyRows)
		if err != nil {
			return 0, err
		}
		end := answered.Add(-historyQuiet) // where DataLink's history ends
		if floor.Before(end) {
			*floor = end
		}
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
		rows, err := dl.FetchTransactionExport(ctx, from, cursor, CCBillHistoryTypes)
		if wait, paced := ccbill.PacedFor(err); paced {
			return wait, nil
		}
		if err != nil {
			return 0, fmt.Errorf("ccbill history [%s, %s): %w", from.Format(time.RFC3339), cursor.Format(time.RFC3339), err)
		}
		if err := ApplyCCBillHistory(ctx, database, merchantID, psp, rows, now); err != nil {
			return 0, err
		}
		if len(rows) > 0 {
			if err := setMark(historyRows, from); err != nil {
				return 0, err
			}
		}
		if err := setMark(historyCursor, from); err != nil {
			return 0, err
		}
		if dl.Paced() {
			return ccbill.DataLinkInterval, nil
		}
	}
}

// ccbillHistoryFloor is how far back the PSP's history is read while
// something waits: a day before the earliest known start still waiting for
// its price, or, while a start is unknown, no bound but the end of DataLink's
// history (the zero time). Nil when nothing waits.
func ccbillHistoryFloor(ctx context.Context, q *gen.Queries, merchantID, psp uuid.UUID) (*time.Time, error) {
	unknownStart, err := q.CCBillHistoryWaitsForStart(ctx, gen.CCBillHistoryWaitsForStartParams{MerchantID: merchantID, PspID: psp})
	if err != nil {
		return nil, err
	}
	if unknownStart {
		return &time.Time{}, nil
	}
	earliest, err := q.CCBillHistoryFloor(ctx, gen.CCBillHistoryFloorParams{MerchantID: merchantID, PspID: psp})
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	floor := earliest.UTC().Add(-historyDay).Truncate(time.Second)
	return &floor, nil
}

// ErrCCBillUnarmed is a CCBill PSP declared without DataLink credentials:
// nothing of it can be read, so nothing waits on a retry.
var ErrCCBillUnarmed = errors.New("ccbill psp has no datalink credentials")

// CCBillDataLink arms the PSP's DataLink client: ErrCCBillUnarmed when it
// has no credentials, another error when its configuration could not be
// read, for a retry.
func (b MerchantFetcherBuilder) CCBillDataLink(ctx context.Context, mid billing.MerchantID, psp uuid.UUID) (*ccbill.DataLinkClient, error) {
	armed, provider, arming := b.ArmPSP(ctx, mid, psp)
	prober, ok := armed.Probers[ProviderCCBill].(*CCBillSubscriptionProber)
	switch {
	case provider == ProviderCCBill && arming == PSPArmed && ok && prober.Client != nil:
		return prober.Client, nil
	case arming == PSPUnarmed:
		return nil, fmt.Errorf("psp %s: %w", psp, ErrCCBillUnarmed)
	}
	return nil, fmt.Errorf("psp %s: ccbill datalink unavailable", psp)
}
