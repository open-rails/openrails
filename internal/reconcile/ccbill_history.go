package reconcile

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/integrations/ccbill"
)

// A CCBill PSP's DataLink history is read back from now, a day per request,
// for what its imported subscriptions did not record: newest first, so a
// rebill names the price a member billed last. A live account's requests
// share its hourly slot with the refresh, which reads current state first:
// while the refresh is a day behind, the history waits. The cursor (the
// history watermark) moves only past a day read and applied, so a read
// resumes where it stopped. It ends a day before the earliest start of the
// PSP's subscriptions still waiting for their price or start, or once none
// waits. It only reads.

// historyDay is one DataLink request: the longest range CCBill answers.
const historyDay = 24 * time.Hour

// historyRunDays bounds the days a test-mode account, which DataLink does not
// pace, reads in one run.
const historyRunDays = 31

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
	for read := 0; ; read++ {
		earliest, err := q.CCBillHistoryFloor(ctx, gen.CCBillHistoryFloorParams{MerchantID: merchantID, PspID: psp})
		if errors.Is(err, pgx.ErrNoRows) {
			return 0, nil
		}
		if err != nil {
			return 0, err
		}
		floor := earliest.UTC().Add(-historyDay).Truncate(time.Second)
		cursor, err := q.GetPSPHistoryWatermark(ctx, gen.GetPSPHistoryWatermarkParams{MerchantID: merchantID, PspID: psp})
		if errors.Is(err, pgx.ErrNoRows) {
			cursor, err = now, nil
		}
		if err != nil {
			return 0, err
		}
		if !cursor.After(floor) {
			return 0, nil
		}
		if read == historyRunDays {
			return time.Second, nil
		}
		from := cursor.Add(-historyDay)
		if from.Before(floor) {
			from = floor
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
		if err := q.UpsertPSPHistoryWatermark(ctx, gen.UpsertPSPHistoryWatermarkParams{MerchantID: merchantID, PspID: psp, WatermarkAt: from}); err != nil {
			return 0, err
		}
		if dl.Paced() {
			return ccbill.DataLinkInterval, nil
		}
	}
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
