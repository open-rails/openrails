package mrrhistory

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/ccoveille/go-safecast/v2"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/open-rails/openrails/internal/db/gen"
)

// DefaultInlineCatchUpLimit is the maximum number of queued dirty customers
// that a read path will drain inline before falling back to the SQL CTE path.
const DefaultInlineCatchUpLimit = 50

// DefaultProjectorBatchSize is the default number of customers processed per
// ACID transaction in DrainQueue.
const DefaultProjectorBatchSize = 100

// TxPool is the minimal transaction opener satisfied by both *db.Pool (with
// schema relocation) and *pgxpool.Pool.
type TxPool interface {
	Begin(ctx context.Context) (pgx.Tx, error)
}

// ProjectionStatus reports whether a merchant's persisted Layer-2/Layer-3 MRR
// projection is backfilled, caught up, and safe to serve at a given as-of instant.
type ProjectionStatus struct {
	Backfilled       bool
	Ready            bool
	PendingCustomers int64
	MaxLogOccurredAt *time.Time
}

// DrainQueue claims up to batchSize distinct dirty customers from
// billing.mrr_recompute_queue for merchantID, recomputes their Layer-2 derived
// rows in Go, applies exact (-old, +new) compensating deltas to the Layer-3
// rollup tables, bumps mrr_checkpoint_watermark.dirty_from, and deletes the
// processed queue entries in a single ACID transaction.
//
// Returns the number of customers processed in this batch.
func DrainQueue(ctx context.Context, pool TxPool, merchantID uuid.UUID, batchSize int) (int, error) {
	if pool == nil {
		return 0, errors.New("mrr projector: nil pool")
	}
	if batchSize <= 0 {
		batchSize = DefaultProjectorBatchSize
	}
	tx, err := pool.Begin(ctx)
	if err != nil {
		return 0, fmt.Errorf("mrr projector: begin tx: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	q := gen.New(tx)
	scanLimit := batchSize * 8
	if scanLimit < 200 {
		scanLimit = 200
	}
	claimedRows, err := q.ClaimMRRRecomputeRows(ctx, gen.ClaimMRRRecomputeRowsParams{
		MerchantID: merchantID,
		ScanLimit:  int32(scanLimit),
		BatchLimit: int32(batchSize),
	})
	if err != nil {
		return 0, fmt.Errorf("mrr projector: claim rows: %w", err)
	}
	if len(claimedRows) == 0 {
		return 0, nil
	}

	claimedIDs := make([]int64, len(claimedRows))
	seenCust := make(map[uuid.UUID]struct{}, batchSize)
	customerIDs := make([]uuid.UUID, 0, batchSize)
	var maxQueueID int64
	for i, r := range claimedRows {
		claimedIDs[i] = r.ID
		if r.ID > maxQueueID {
			maxQueueID = r.ID
		}
		if _, ok := seenCust[r.CustomerID]; !ok {
			seenCust[r.CustomerID] = struct{}{}
			customerIDs = append(customerIDs, r.CustomerID)
		}
	}
	slices.SortFunc(customerIDs, compareUUID)

	// Shared checkpoint lock allows concurrent drains on disjoint customers while
	// strictly excluding AdvanceCheckpoints so dirty_from can never be cleared
	// while a DrainQueue transaction's bump is in flight.
	if err := q.LockMRRMerchantCheckpointShared(ctx, merchantID.String()); err != nil {
		return 0, fmt.Errorf("mrr projector: lock checkpoint shared: %w", err)
	}

	// Serialize concurrent projectors per (merchant, customer) in deterministic UUID order.
	if err := q.LockMRRCustomers(ctx, gen.LockMRRCustomersParams{
		MerchantID:  merchantID.String(),
		CustomerIds: customerIDs,
	}); err != nil {
		return 0, fmt.Errorf("mrr projector: lock customers: %w", err)
	}

	// Load old persisted Layer-2 rows to compute exact (-old, +new) rollup deltas.
	oldMovRows, err := q.ListPersistedMRRMovementsByCustomers(ctx, gen.ListPersistedMRRMovementsByCustomersParams{
		MerchantID:  merchantID,
		CustomerIds: customerIDs,
	})
	if err != nil {
		return 0, fmt.Errorf("mrr projector: load old movements: %w", err)
	}
	oldLineRows, err := q.ListPersistedMRRMovementLinesByCustomers(ctx, gen.ListPersistedMRRMovementLinesByCustomersParams{
		MerchantID:  merchantID,
		CustomerIds: customerIDs,
	})
	if err != nil {
		return 0, fmt.Errorf("mrr projector: load old movement lines: %w", err)
	}

	oldMovsByCust := map[uuid.UUID][]Movement{}
	for _, r := range oldMovRows {
		oldMovsByCust[r.CustomerID] = append(oldMovsByCust[r.CustomerID], Movement{
			ID:                r.ID,
			CustomerID:        r.CustomerID,
			Currency:          r.Currency,
			OccurredAt:        r.OccurredAt.UTC(),
			Delta:             r.Delta,
			MRRBefore:         r.MrrBefore,
			MRRAfter:          r.MrrAfter,
			LogoDelta:         r.LogoDelta,
			CustomerLogoDelta: r.CustomerLogoDelta,
			CohortAt:          r.CohortAt.UTC(),
			RunStartedAt:      r.RunStartedAt,
			Cause:             r.Cause,
			Kind:              r.Kind,
			Voluntary:         r.Voluntary,
			Scheduled:         r.Scheduled,
		})
	}
	oldLinesByCust := map[uuid.UUID][]MovementLine{}
	for _, r := range oldLineRows {
		oldLinesByCust[r.CustomerID] = append(oldLinesByCust[r.CustomerID], MovementLine{
			ID:                 r.ID,
			MovementID:         r.MovementID,
			SubscriptionID:     r.SubscriptionID,
			SubscriptionItemID: r.SubscriptionItemID,
			CustomerID:         r.CustomerID,
			PSPID:              r.PspID,
			Currency:           r.Currency,
			ProductID:          r.ProductID,
			ProductGroup:       r.ProductGroup,
			PriceID:            r.PriceID,
			PlanKey:            r.PlanKey,
			OccurredAt:         r.OccurredAt.UTC(),
			MRRBefore:          r.MrrBefore,
			MRRAfter:           r.MrrAfter,
			Delta:              r.Delta,
			SubscriberDelta:    r.SubscriberDelta,
			SubRunStartedAt:    r.SubRunStartedAt,
			Cause:              r.Cause,
			Imported:           r.Imported,
			Returned:           r.Returned,
			Scheduled:          r.Scheduled,
		})
	}

	// Load raw billing.mrr_log facts for the batch of customers.
	rawLogs, err := q.ListCustomerMRRLogs(ctx, gen.ListCustomerMRRLogsParams{
		MerchantID:  merchantID,
		CustomerIds: customerIDs,
	})
	if err != nil {
		return 0, fmt.Errorf("mrr projector: load mrr_log: %w", err)
	}

	logsByCust := map[uuid.UUID][]MRRLogRow{}
	var subIDs, prodIDs, priceIDs []uuid.UUID
	var maxLogAt *time.Time
	for _, r := range rawLogs {
		occ := r.OccurredAt.UTC()
		if maxLogAt == nil || occ.After(*maxLogAt) {
			t := occ
			maxLogAt = &t
		}
		subIDs = append(subIDs, r.SubscriptionID)
		if r.ProductID != nil {
			prodIDs = append(prodIDs, *r.ProductID)
		}
		if r.PriceID != nil {
			priceIDs = append(priceIDs, *r.PriceID)
		}
		logsByCust[r.CustomerID] = append(logsByCust[r.CustomerID], MRRLogRow{
			MerchantID:         r.MerchantID,
			ID:                 r.ID,
			SubscriptionID:     r.SubscriptionID,
			SubscriptionItemID: r.SubscriptionItemID,
			CustomerID:         r.CustomerID,
			Kind:               r.Kind,
			OccurredAt:         occ,
			ChangeID:           r.ChangeID,
			Currency:           r.Currency,
			ProductID:          r.ProductID,
			PriceID:            r.PriceID,
			MRRBefore:          r.MrrBefore,
			MRR:                r.Mrr,
			Cause:              r.Cause,
			Imported:           r.Imported,
			Returned:           r.Returned,
			Action:             r.Action,
			CancelType:         r.CancelType,
			DecidedAt:          r.DecidedAt,
			EndsAt:             r.EndsAt,
			RiskReason:         r.RiskReason,
		})
	}

	meta, err := loadCustomerMeta(ctx, q, merchantID, subIDs, prodIDs, priceIDs)
	if err != nil {
		return 0, err
	}

	var (
		allIntervals []ItemInterval
		allMovements []Movement
		allLines     []MovementLine
		allEpisodes  []CancelEpisode
		allRiskCases []RiskCase
		batchDiff    = newCustomerRollups()
	)
	for _, cid := range customerIDs {
		proj := ProjectCustomer(logsByCust[cid], meta)
		allIntervals = append(allIntervals, proj.Intervals...)
		allMovements = append(allMovements, proj.Movements...)
		allLines = append(allLines, proj.MovementLines...)
		allEpisodes = append(allEpisodes, proj.CancelEpisodes...)
		allRiskCases = append(allRiskCases, proj.RiskCases...)

		oldR := BuildCustomerRollups(oldMovsByCust[cid], oldLinesByCust[cid])
		newR := BuildCustomerRollups(proj.Movements, proj.MovementLines)
		MergeRollups(&batchDiff, DiffCustomerRollups(oldR, newR))
	}

	// Replace Layer-2 rows for the locked customers.
	if err := replaceCustomerLayer2(ctx, q, merchantID, customerIDs, allIntervals, allMovements, allLines, allEpisodes, allRiskCases); err != nil {
		return 0, err
	}

	// Apply exact (-old, +new) compensating deltas to Layer-3 rollups.
	dirtyFrom, err := applyRollupDeltas(ctx, q, merchantID, batchDiff)
	if err != nil {
		return 0, err
	}

	// Advance watermark and delete claimed queue rows up to each customer's max_id.
	if err := q.BumpMRRCheckpointWatermark(ctx, gen.BumpMRRCheckpointWatermarkParams{
		MerchantID:         merchantID,
		DirtyFrom:          dirtyFrom,
		ProjectedThroughID: maxQueueID,
		MaxLogOccurredAt:   maxLogAt,
	}); err != nil {
		return 0, fmt.Errorf("mrr projector: bump watermark: %w", err)
	}

	if err := q.DeleteMRRRecomputeQueueByIDs(ctx, gen.DeleteMRRRecomputeQueueByIDsParams{
		MerchantID: merchantID,
		Ids:        claimedIDs,
	}); err != nil {
		return 0, fmt.Errorf("mrr projector: delete claimed queue rows: %w", err)
	}

	if err := tx.Commit(ctx); err != nil {
		return 0, fmt.Errorf("mrr projector: commit: %w", err)
	}
	return len(customerIDs), nil
}

func loadCustomerMeta(ctx context.Context, q *gen.Queries, merchantID uuid.UUID, subIDs, prodIDs, priceIDs []uuid.UUID) (CustomerMeta, error) {
	meta := CustomerMeta{
		SubPSP:       map[uuid.UUID]uuid.UUID{},
		ProductGroup: map[uuid.UUID]string{},
		PricePlan:    map[uuid.UUID]string{},
	}
	if subs := sortedUnique(subIDs); len(subs) > 0 {
		rows, err := q.ListCustomerMRRSubPSPs(ctx, gen.ListCustomerMRRSubPSPsParams{
			MerchantID:      merchantID,
			SubscriptionIds: subs,
		})
		if err != nil {
			return CustomerMeta{}, fmt.Errorf("mrr projector: load subscription psps: %w", err)
		}
		for _, r := range rows {
			meta.SubPSP[r.ID] = r.PspID
		}
	}
	if prods := sortedUnique(prodIDs); len(prods) > 0 {
		rows, err := q.ListMRRProductGroups(ctx, gen.ListMRRProductGroupsParams{
			MerchantID: merchantID,
			ProductIds: prods,
		})
		if err != nil {
			return CustomerMeta{}, fmt.Errorf("mrr projector: load product groups: %w", err)
		}
		for _, r := range rows {
			meta.ProductGroup[r.ID] = r.ProductGroup
		}
	}
	if prices := sortedUnique(priceIDs); len(prices) > 0 {
		rows, err := q.ListMRRPricePlans(ctx, gen.ListMRRPricePlansParams{
			MerchantID: merchantID,
			PriceIds:   prices,
		})
		if err != nil {
			return CustomerMeta{}, fmt.Errorf("mrr projector: load price plans: %w", err)
		}
		for _, r := range rows {
			meta.PricePlan[r.ID] = r.PlanKey
		}
	}
	return meta, nil
}

func replaceCustomerLayer2(
	ctx context.Context,
	q *gen.Queries,
	merchantID uuid.UUID,
	customerIDs []uuid.UUID,
	intervals []ItemInterval,
	movements []Movement,
	lines []MovementLine,
	episodes []CancelEpisode,
	riskCases []RiskCase,
) error {
	if err := q.DeletePersistedMRRItemIntervalsByCustomers(ctx, gen.DeletePersistedMRRItemIntervalsByCustomersParams{
		MerchantID: merchantID, CustomerIds: customerIDs,
	}); err != nil {
		return fmt.Errorf("mrr projector: delete intervals: %w", err)
	}
	if err := q.DeletePersistedMRRMovementsByCustomers(ctx, gen.DeletePersistedMRRMovementsByCustomersParams{
		MerchantID: merchantID, CustomerIds: customerIDs,
	}); err != nil {
		return fmt.Errorf("mrr projector: delete movements: %w", err)
	}
	if err := q.DeletePersistedMRRMovementLinesByCustomers(ctx, gen.DeletePersistedMRRMovementLinesByCustomersParams{
		MerchantID: merchantID, CustomerIds: customerIDs,
	}); err != nil {
		return fmt.Errorf("mrr projector: delete movement lines: %w", err)
	}
	if err := q.DeletePersistedMRRCancelEpisodesByCustomers(ctx, gen.DeletePersistedMRRCancelEpisodesByCustomersParams{
		MerchantID: merchantID, CustomerIds: customerIDs,
	}); err != nil {
		return fmt.Errorf("mrr projector: delete cancel episodes: %w", err)
	}
	if err := q.DeletePersistedMRRRiskCasesByCustomers(ctx, gen.DeletePersistedMRRRiskCasesByCustomersParams{
		MerchantID: merchantID, CustomerIds: customerIDs,
	}); err != nil {
		return fmt.Errorf("mrr projector: delete risk cases: %w", err)
	}

	if len(intervals) > 0 {
		body, err := json.Marshal(intervals)
		if err != nil {
			return err
		}
		if err := q.InsertMRRItemIntervals(ctx, gen.InsertMRRItemIntervalsParams{MerchantID: merchantID, Rows: body}); err != nil {
			return fmt.Errorf("mrr projector: insert intervals: %w", err)
		}
	}
	if len(movements) > 0 {
		body, err := json.Marshal(movements)
		if err != nil {
			return err
		}
		if err := q.InsertMRRMovements(ctx, gen.InsertMRRMovementsParams{MerchantID: merchantID, Rows: body}); err != nil {
			return fmt.Errorf("mrr projector: insert movements: %w", err)
		}
	}
	if len(lines) > 0 {
		body, err := json.Marshal(lines)
		if err != nil {
			return err
		}
		if err := q.InsertMRRMovementLines(ctx, gen.InsertMRRMovementLinesParams{MerchantID: merchantID, Rows: body}); err != nil {
			return fmt.Errorf("mrr projector: insert movement lines: %w", err)
		}
	}
	if len(episodes) > 0 {
		body, err := json.Marshal(episodes)
		if err != nil {
			return err
		}
		if err := q.InsertMRRCancelEpisodes(ctx, gen.InsertMRRCancelEpisodesParams{MerchantID: merchantID, Rows: body}); err != nil {
			return fmt.Errorf("mrr projector: insert cancel episodes: %w", err)
		}
	}
	if len(riskCases) > 0 {
		body, err := json.Marshal(riskCases)
		if err != nil {
			return err
		}
		if err := q.InsertMRRRiskCases(ctx, gen.InsertMRRRiskCasesParams{MerchantID: merchantID, Rows: body}); err != nil {
			return fmt.Errorf("mrr projector: insert risk cases: %w", err)
		}
	}
	return nil
}

func applyRollupDeltas(ctx context.Context, q *gen.Queries, merchantID uuid.UUID, diff CustomerRollups) (pgtype.Date, error) {
	var dirtyFrom pgtype.Date

	if len(diff.Hourly) > 0 {
		type hourlyRow struct {
			Currency              string    `json:"currency"`
			ProductID             uuid.UUID `json:"product_id"`
			PSPID                 uuid.UUID `json:"psp_id"`
			BucketAt              time.Time `json:"bucket_at"`
			MRRDelta              int64     `json:"mrr_delta"`
			LogoDelta             int64     `json:"logo_delta"`
			CustomerLogoDelta     int64     `json:"customer_logo_delta"`
			NewMRR                int64     `json:"new_mrr"`
			ExpansionMRR          int64     `json:"expansion_mrr"`
			ContractionMRR        int64     `json:"contraction_mrr"`
			ChurnMRR              int64     `json:"churn_mrr"`
			ReactivationMRR       int64     `json:"reactivation_mrr"`
			CorrectionMRR         int64     `json:"correction_mrr"`
			NewLogos              int64     `json:"new_logos"`
			ReactivationLogos     int64     `json:"reactivation_logos"`
			ChurnLogos            int64     `json:"churn_logos"`
			CorrectionLogos       int64     `json:"correction_logos"`
			VoluntaryChurnLogos   int64     `json:"voluntary_churn_logos"`
			InvoluntaryChurnLogos int64     `json:"involuntary_churn_logos"`
			ChargebackChurnLogos  int64     `json:"chargeback_churn_logos"`
			UnknownChurnLogos     int64     `json:"unknown_churn_logos"`
			ScheduledChurnMRR     int64     `json:"scheduled_churn_mrr"`
		}
		type hourlyKeyJSON struct {
			Currency  string    `json:"currency"`
			ProductID uuid.UUID `json:"product_id"`
			PSPID     uuid.UUID `json:"psp_id"`
			BucketAt  time.Time `json:"bucket_at"`
		}
		rows := make([]hourlyRow, 0, len(diff.Hourly))
		keys := make([]hourlyKeyJSON, 0, len(diff.Hourly))
		var minDay time.Time
		for k, v := range diff.Hourly {
			b := k.BucketAt.UTC()
			day := time.Date(b.Year(), b.Month(), b.Day(), 0, 0, 0, 0, time.UTC)
			if minDay.IsZero() || day.Before(minDay) {
				minDay = day
			}
			rows = append(rows, hourlyRow{
				Currency:              k.Currency,
				ProductID:             k.ProductID,
				PSPID:                 k.PSPID,
				BucketAt:              b,
				MRRDelta:              v.MRRDelta,
				LogoDelta:             v.LogoDelta,
				CustomerLogoDelta:     v.CustomerLogoDelta,
				NewMRR:                v.NewMRR,
				ExpansionMRR:          v.ExpansionMRR,
				ContractionMRR:        v.ContractionMRR,
				ChurnMRR:              v.ChurnMRR,
				ReactivationMRR:       v.ReactivationMRR,
				CorrectionMRR:         v.CorrectionMRR,
				NewLogos:              v.NewLogos,
				ReactivationLogos:     v.ReactivationLogos,
				ChurnLogos:            v.ChurnLogos,
				CorrectionLogos:       v.CorrectionLogos,
				VoluntaryChurnLogos:   v.VoluntaryChurnLogos,
				InvoluntaryChurnLogos: v.InvoluntaryChurnLogos,
				ChargebackChurnLogos:  v.ChargebackChurnLogos,
				UnknownChurnLogos:     v.UnknownChurnLogos,
				ScheduledChurnMRR:     v.ScheduledChurnMRR,
			})
			keys = append(keys, hourlyKeyJSON{
				Currency: k.Currency, ProductID: k.ProductID, PSPID: k.PSPID, BucketAt: b,
			})
		}
		slices.SortFunc(rows, func(a, b hourlyRow) int {
			return cmp.Or(cmp.Compare(a.Currency, b.Currency), compareUUID(a.ProductID, b.ProductID), compareUUID(a.PSPID, b.PSPID), compareTime(a.BucketAt, b.BucketAt))
		})
		body, err := json.Marshal(rows)
		if err != nil {
			return dirtyFrom, err
		}
		if err := q.ApplyMRRRollupHourlyDeltas(ctx, gen.ApplyMRRRollupHourlyDeltasParams{MerchantID: merchantID, Rows: body}); err != nil {
			return dirtyFrom, fmt.Errorf("mrr projector: apply hourly deltas: %w", err)
		}
		keyBody, err := json.Marshal(keys)
		if err != nil {
			return dirtyFrom, err
		}
		if err := q.PruneZeroMRRRollupHourly(ctx, gen.PruneZeroMRRRollupHourlyParams{MerchantID: merchantID, Keys: keyBody}); err != nil {
			return dirtyFrom, fmt.Errorf("mrr projector: prune zero hourly rows: %w", err)
		}
		dirtyFrom = pgtype.Date{Time: minDay, Valid: true}
	}

	if len(diff.Cohort) > 0 {
		type cohortRow struct {
			Currency      string    `json:"currency"`
			ProductID     uuid.UUID `json:"product_id"`
			CohortMonth   string    `json:"cohort_month"`
			ActivityMonth string    `json:"activity_month"`
			CohortMembers int64     `json:"cohort_members"`
			MRRDelta      int64     `json:"mrr_delta"`
			LogoDelta     int64     `json:"logo_delta"`
		}
		type cohortKeyJSON struct {
			Currency      string    `json:"currency"`
			ProductID     uuid.UUID `json:"product_id"`
			CohortMonth   string    `json:"cohort_month"`
			ActivityMonth string    `json:"activity_month"`
		}
		rows := make([]cohortRow, 0, len(diff.Cohort))
		keys := make([]cohortKeyJSON, 0, len(diff.Cohort))
		for k, v := range diff.Cohort {
			rows = append(rows, cohortRow{
				Currency:      k.Currency,
				ProductID:     k.ProductID,
				CohortMonth:   k.CohortMonth,
				ActivityMonth: k.ActivityMonth,
				CohortMembers: v.CohortMembers,
				MRRDelta:      v.MRRDelta,
				LogoDelta:     v.LogoDelta,
			})
			keys = append(keys, cohortKeyJSON{
				Currency: k.Currency, ProductID: k.ProductID, CohortMonth: k.CohortMonth, ActivityMonth: k.ActivityMonth,
			})
		}
		slices.SortFunc(rows, func(a, b cohortRow) int {
			return cmp.Or(cmp.Compare(a.Currency, b.Currency), compareUUID(a.ProductID, b.ProductID), cmp.Compare(a.CohortMonth, b.CohortMonth), cmp.Compare(a.ActivityMonth, b.ActivityMonth))
		})
		body, err := json.Marshal(rows)
		if err != nil {
			return dirtyFrom, err
		}
		if err := q.ApplyMRRCohortMonthlyDeltas(ctx, gen.ApplyMRRCohortMonthlyDeltasParams{MerchantID: merchantID, Rows: body}); err != nil {
			return dirtyFrom, fmt.Errorf("mrr projector: apply cohort deltas: %w", err)
		}
		keyBody, err := json.Marshal(keys)
		if err != nil {
			return dirtyFrom, err
		}
		if err := q.PruneZeroMRRCohortMonthly(ctx, gen.PruneZeroMRRCohortMonthlyParams{MerchantID: merchantID, Keys: keyBody}); err != nil {
			return dirtyFrom, fmt.Errorf("mrr projector: prune zero cohort rows: %w", err)
		}
	}

	if len(diff.Retention) > 0 {
		type retRow struct {
			Currency           string    `json:"currency"`
			ProductID          uuid.UUID `json:"product_id"`
			MonthUTC           string    `json:"month_utc"`
			BaseMRRDrop        int64     `json:"base_mrr_drop"`
			BaseMRRLost        int64     `json:"base_mrr_lost"`
			BaseMRRCorrected   int64     `json:"base_mrr_corrected"`
			BasePruned         int64     `json:"base_pruned"`
			ChurnedVoluntary   int64     `json:"churned_voluntary"`
			ChurnedInvoluntary int64     `json:"churned_involuntary"`
			ChurnedChargeback  int64     `json:"churned_chargeback"`
			ChurnedUnknown     int64     `json:"churned_unknown"`
		}
		type retKeyJSON struct {
			Currency  string    `json:"currency"`
			ProductID uuid.UUID `json:"product_id"`
			MonthUTC  string    `json:"month_utc"`
		}
		rows := make([]retRow, 0, len(diff.Retention))
		keys := make([]retKeyJSON, 0, len(diff.Retention))
		for k, v := range diff.Retention {
			rows = append(rows, retRow{
				Currency:           k.Currency,
				ProductID:          k.ProductID,
				MonthUTC:           k.MonthUTC,
				BaseMRRDrop:        v.BaseMRRDrop,
				BaseMRRLost:        v.BaseMRRLost,
				BaseMRRCorrected:   v.BaseMRRCorrected,
				BasePruned:         v.BasePruned,
				ChurnedVoluntary:   v.ChurnedVoluntary,
				ChurnedInvoluntary: v.ChurnedInvoluntary,
				ChurnedChargeback:  v.ChurnedChargeback,
				ChurnedUnknown:     v.ChurnedUnknown,
			})
			keys = append(keys, retKeyJSON{
				Currency: k.Currency, ProductID: k.ProductID, MonthUTC: k.MonthUTC,
			})
		}
		slices.SortFunc(rows, func(a, b retRow) int {
			return cmp.Or(cmp.Compare(a.Currency, b.Currency), compareUUID(a.ProductID, b.ProductID), cmp.Compare(a.MonthUTC, b.MonthUTC))
		})
		body, err := json.Marshal(rows)
		if err != nil {
			return dirtyFrom, err
		}
		if err := q.ApplyMRRRetentionMonthlyDeltas(ctx, gen.ApplyMRRRetentionMonthlyDeltasParams{MerchantID: merchantID, Rows: body}); err != nil {
			return dirtyFrom, fmt.Errorf("mrr projector: apply retention deltas: %w", err)
		}
		keyBody, err := json.Marshal(keys)
		if err != nil {
			return dirtyFrom, err
		}
		if err := q.PruneZeroMRRRetentionMonthly(ctx, gen.PruneZeroMRRRetentionMonthlyParams{MerchantID: merchantID, Keys: keyBody}); err != nil {
			return dirtyFrom, fmt.Errorf("mrr projector: prune zero retention rows: %w", err)
		}
	}

	return dirtyFrom, nil
}

// AdvanceCheckpoints rolls billing.mrr_checkpoint_daily forward from the
// merchant's dirty_from UTC date using billing.mrr_rollup_hourly in a single
// ACID transaction and clears dirty_from.
func AdvanceCheckpoints(ctx context.Context, pool TxPool, merchantID uuid.UUID) error {
	if pool == nil {
		return errors.New("mrr projector: nil pool")
	}
	tx, err := pool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("mrr checkpoint: begin tx: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	q := gen.New(tx)
	if err := q.LockMRRMerchantCheckpoint(ctx, merchantID.String()); err != nil {
		return fmt.Errorf("mrr checkpoint: lock merchant: %w", err)
	}
	wm, err := q.GetMRRCheckpointWatermark(ctx, merchantID)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("mrr checkpoint: read watermark: %w", err)
	}
	if !wm.DirtyFrom.Valid {
		return nil
	}

	if err := q.DeleteMRRCheckpointsAfter(ctx, gen.DeleteMRRCheckpointsAfterParams{
		MerchantID: merchantID,
		DirtyFrom:  wm.DirtyFrom,
	}); err != nil {
		return fmt.Errorf("mrr checkpoint: delete stale checkpoints: %w", err)
	}
	if err := q.RebuildMRRCheckpointsAfter(ctx, gen.RebuildMRRCheckpointsAfterParams{
		MerchantID: merchantID,
		DirtyFrom:  wm.DirtyFrom,
	}); err != nil {
		return fmt.Errorf("mrr checkpoint: rebuild checkpoints: %w", err)
	}
	if err := q.ClearMRRCheckpointDirty(ctx, merchantID); err != nil {
		return fmt.Errorf("mrr checkpoint: clear dirty: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("mrr checkpoint: commit: %w", err)
	}
	return nil
}

// BackfillMerchant enqueues all existing billing.mrr_log customers for
// merchantID in chunks, drains the queue, advances daily checkpoints, and marks
// the merchant as backfilled. Idempotent: safe to re-run at any time.
func BackfillMerchant(ctx context.Context, pool TxPool, merchantID uuid.UUID) (int, error) {
	if pool == nil {
		return 0, errors.New("mrr projector: nil pool")
	}
	const chunkSize = 500
	cursor := uuid.Nil
	for {
		var chunk []uuid.UUID
		tx, err := pool.Begin(ctx)
		if err != nil {
			return 0, fmt.Errorf("mrr backfill: begin chunk tx: %w", err)
		}
		q := gen.New(tx)
		chunk, err = q.ListMRRBackfillCustomersChunk(ctx, gen.ListMRRBackfillCustomersChunkParams{
			MerchantID:      merchantID,
			AfterCustomerID: cursor,
			ChunkLimit:      chunkSize,
		})
		if err != nil {
			_ = tx.Rollback(ctx)
			return 0, fmt.Errorf("mrr backfill: list customers: %w", err)
		}
		if len(chunk) > 0 {
			if err := q.EnqueueMRRRecompute(ctx, gen.EnqueueMRRRecomputeParams{
				MerchantID:  merchantID,
				CustomerIds: chunk,
			}); err != nil {
				_ = tx.Rollback(ctx)
				return 0, fmt.Errorf("mrr backfill: enqueue chunk: %w", err)
			}
		}
		if err := tx.Commit(ctx); err != nil {
			return 0, fmt.Errorf("mrr backfill: commit chunk: %w", err)
		}
		if len(chunk) == 0 {
			break
		}
		cursor = chunk[len(chunk)-1]
		if len(chunk) < chunkSize {
			break
		}
	}

	total := 0
	for {
		n, err := DrainQueue(ctx, pool, merchantID, DefaultProjectorBatchSize)
		if err != nil {
			return total, err
		}
		total += n
		if n == 0 {
			break
		}
	}
	if err := AdvanceCheckpoints(ctx, pool, merchantID); err != nil {
		return total, err
	}

	tx, err := pool.Begin(ctx)
	if err != nil {
		return total, fmt.Errorf("mrr backfill: begin mark tx: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if err := gen.New(tx).MarkMRRMerchantBackfilled(ctx, merchantID); err != nil {
		return total, fmt.Errorf("mrr backfill: mark backfilled: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return total, fmt.Errorf("mrr backfill: commit mark: %w", err)
	}
	return total, nil
}

// CatchUpIfSmall checks whether merchantID is backfilled and has fewer than
// maxDirty queued customers. If so, it drains those customers inline, advances
// checkpoints if dirty, and returns whether the persisted Layer-2/Layer-3
// tables are ready to serve reads at asOf.
//
// If the merchant is not backfilled, has >= maxDirty queued customers, asOf
// precedes max_log_occurred_at (historical cut), or the connection is
// read-only, CatchUpIfSmall returns (false, nil) so the caller falls back
// cleanly to the SQL CTE path.
func CatchUpIfSmall(ctx context.Context, pool TxPool, merchantID uuid.UUID, asOf time.Time, maxDirty int) (bool, error) {
	if pool == nil {
		return false, nil
	}
	if maxDirty <= 0 {
		maxDirty = DefaultInlineCatchUpLimit
	}

	status, err := readWatermarkStatus(ctx, pool, merchantID, maxDirty)
	if err != nil {
		return false, err
	}
	if !status.Backfilled {
		return false, nil
	}
	if status.PendingCustomers >= int64(maxDirty) {
		return false, nil
	}

	// Drain up to 3 bounded passes so steady-state reads stay sub-10ms without
	// starving under heavy concurrent writes.
	for pass := 0; pass < 3 && status.PendingCustomers > 0; pass++ {
		n, err := DrainQueue(ctx, pool, merchantID, maxDirty)
		if err != nil {
			if isReadOnlyPGError(err) {
				return false, nil
			}
			return false, err
		}
		if n == 0 {
			break
		}
		status, err = readWatermarkStatus(ctx, pool, merchantID, maxDirty)
		if err != nil {
			return false, err
		}
	}
	if status.PendingCustomers > 0 {
		return false, nil
	}

	if err := AdvanceCheckpoints(ctx, pool, merchantID); err != nil {
		if isReadOnlyPGError(err) {
			return false, nil
		}
		return false, err
	}

	// Re-check watermark for max_log_occurred_at after draining.
	status, err = readWatermarkStatus(ctx, pool, merchantID, 1)
	if err != nil {
		return false, err
	}
	if !status.Backfilled || status.PendingCustomers > 0 {
		return false, nil
	}
	if status.MaxLogOccurredAt != nil && asOf.Before(*status.MaxLogOccurredAt) {
		return false, nil
	}
	return true, nil
}

func readWatermarkStatus(ctx context.Context, pool TxPool, merchantID uuid.UUID, capLimit int) (ProjectionStatus, error) {
	tx, err := pool.Begin(ctx)
	if err != nil {
		return ProjectionStatus{}, fmt.Errorf("mrr status: begin tx: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	q := gen.New(tx)
	wm, err := q.GetMRRCheckpointWatermark(ctx, merchantID)
	if errors.Is(err, pgx.ErrNoRows) {
		return ProjectionStatus{}, nil
	}
	if err != nil {
		return ProjectionStatus{}, fmt.Errorf("mrr status: read watermark: %w", err)
	}
	if wm.BackfilledAt == nil {
		return ProjectionStatus{}, nil
	}
	cap32, err := safecast.Convert[int32](capLimit)
	if err != nil {
		return ProjectionStatus{}, fmt.Errorf("mrr status: cap limit out of range: %w", err)
	}
	pending, err := q.CountMRRRecomputeQueueCustomers(ctx, gen.CountMRRRecomputeQueueCustomersParams{
		MerchantID: merchantID,
		Cap:        cap32,
	})
	if err != nil {
		return ProjectionStatus{}, fmt.Errorf("mrr status: count queue: %w", err)
	}
	return ProjectionStatus{
		Backfilled:       true,
		Ready:            pending == 0 && !wm.DirtyFrom.Valid,
		PendingCustomers: pending,
		MaxLogOccurredAt: wm.MaxLogOccurredAt,
	}, nil
}

func isReadOnlyPGError(err error) bool {
	var pgErr *pgconn.PgError
	return errors.As(err, &pgErr) && pgErr.Code == "25006"
}

// DefaultBackfillChunkSize is the bounded number of customers enqueued per
// background backfill slice for a merchant.
const DefaultBackfillChunkSize = 500

// DefaultMaxBatchesPerMerchant caps how many DrainQueue batches one background
// pass processes for a single merchant so a large bulk import never starves
// peer merchants or times out a periodic job.
const DefaultMaxBatchesPerMerchant = 10

// BackfillMerchantChunk advances incremental background backfill for one
// merchant by up to chunkSize customers, drains up to maxBatches batches,
// advances checkpoints, and marks the merchant backfilled once all customers
// have been enqueued and drained.
func BackfillMerchantChunk(ctx context.Context, pool TxPool, merchantID uuid.UUID, chunkSize, batchSize, maxBatches int) (int, bool, error) {
	if pool == nil {
		return 0, false, errors.New("mrr projector: nil pool")
	}
	if chunkSize <= 0 {
		chunkSize = DefaultBackfillChunkSize
	}
	if batchSize <= 0 {
		batchSize = DefaultProjectorBatchSize
	}
	if maxBatches <= 0 {
		maxBatches = DefaultMaxBatchesPerMerchant
	}

	tx, err := pool.Begin(ctx)
	if err != nil {
		return 0, false, fmt.Errorf("mrr backfill chunk: begin tx: %w", err)
	}
	q := gen.New(tx)
	cursor := uuid.Nil
	wm, err := q.GetMRRCheckpointWatermark(ctx, merchantID)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		_ = tx.Rollback(ctx)
		return 0, false, fmt.Errorf("mrr backfill chunk: read watermark: %w", err)
	}
	if err == nil {
		if wm.BackfilledAt != nil {
			_ = tx.Rollback(ctx)
			return 0, true, nil
		}
		if wm.BackfillCursor != nil {
			cursor = *wm.BackfillCursor
		}
	}
	chunk, err := q.ListMRRBackfillCustomersChunk(ctx, gen.ListMRRBackfillCustomersChunkParams{
		MerchantID:      merchantID,
		AfterCustomerID: cursor,
		ChunkLimit:      int32(chunkSize),
	})
	if err != nil {
		_ = tx.Rollback(ctx)
		return 0, false, fmt.Errorf("mrr backfill chunk: list customers: %w", err)
	}
	if len(chunk) > 0 {
		if err := q.EnqueueMRRRecompute(ctx, gen.EnqueueMRRRecomputeParams{
			MerchantID:  merchantID,
			CustomerIds: chunk,
		}); err != nil {
			_ = tx.Rollback(ctx)
			return 0, false, fmt.Errorf("mrr backfill chunk: enqueue: %w", err)
		}
		last := chunk[len(chunk)-1]
		if err := q.SetMRRBackfillCursor(ctx, gen.SetMRRBackfillCursorParams{
			MerchantID:     merchantID,
			BackfillCursor: &last,
		}); err != nil {
			_ = tx.Rollback(ctx)
			return 0, false, fmt.Errorf("mrr backfill chunk: set cursor: %w", err)
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return 0, false, fmt.Errorf("mrr backfill chunk: commit enqueue: %w", err)
	}

	drained := 0
	for b := 0; b < maxBatches; b++ {
		n, err := DrainQueue(ctx, pool, merchantID, batchSize)
		if err != nil {
			return drained, false, err
		}
		drained += n
		if n == 0 {
			break
		}
	}
	if err := AdvanceCheckpoints(ctx, pool, merchantID); err != nil {
		return drained, false, err
	}

	// Only mark backfilled once the customer cursor reached the end AND queue is empty.
	if len(chunk) < chunkSize {
		tx2, err := pool.Begin(ctx)
		if err != nil {
			return drained, false, fmt.Errorf("mrr backfill chunk: begin finish tx: %w", err)
		}
		defer func() { _ = tx2.Rollback(ctx) }()
		q2 := gen.New(tx2)
		pending, err := q2.CountMRRRecomputeQueueCustomers(ctx, gen.CountMRRRecomputeQueueCustomersParams{
			MerchantID: merchantID,
			Cap:        1,
		})
		if err != nil {
			return drained, false, fmt.Errorf("mrr backfill chunk: check queue: %w", err)
		}
		if pending == 0 {
			if err := q2.MarkMRRMerchantBackfilled(ctx, merchantID); err != nil {
				return drained, false, fmt.Errorf("mrr backfill chunk: mark backfilled: %w", err)
			}
			if err := tx2.Commit(ctx); err != nil {
				return drained, false, fmt.Errorf("mrr backfill chunk: commit mark: %w", err)
			}
			return drained, true, nil
		}
	}
	return drained, false, nil
}

// RunProjectorPass advances unbackfilled merchants by a bounded chunk, drains
// queued customers (capped per merchant so bulk imports never starve peers),
// and advances daily checkpoints across up to maxMerchants merchants. Suitable
// for a periodic River worker.
func RunProjectorPass(ctx context.Context, pool TxPool, maxMerchants, batchSize int) (int, error) {
	if pool == nil {
		return 0, errors.New("mrr projector: nil pool")
	}
	if maxMerchants <= 0 {
		maxMerchants = 100
	}
	if batchSize <= 0 {
		batchSize = DefaultProjectorBatchSize
	}

	tx, err := pool.Begin(ctx)
	if err != nil {
		return 0, fmt.Errorf("mrr projector pass: begin discovery tx: %w", err)
	}
	q := gen.New(tx)
	unbackfilled, err := q.ListUnbackfilledMRRMerchants(ctx, int32(maxMerchants))
	if err != nil {
		_ = tx.Rollback(ctx)
		return 0, fmt.Errorf("mrr projector pass: list unbackfilled merchants: %w", err)
	}
	workMerchants, err := q.ListMRRWorkMerchants(ctx, int32(maxMerchants))
	_ = tx.Rollback(ctx)
	if err != nil {
		return 0, fmt.Errorf("mrr projector pass: list work merchants: %w", err)
	}

	total := 0
	handled := make(map[uuid.UUID]struct{}, len(unbackfilled))
	for _, mid := range unbackfilled {
		n, _, err := BackfillMerchantChunk(ctx, pool, mid, DefaultBackfillChunkSize, batchSize, DefaultMaxBatchesPerMerchant)
		if err != nil {
			return total, err
		}
		total += n
		handled[mid] = struct{}{}
	}
	for _, mid := range workMerchants {
		if _, ok := handled[mid]; ok {
			continue
		}
		for b := 0; b < DefaultMaxBatchesPerMerchant; b++ {
			n, err := DrainQueue(ctx, pool, mid, batchSize)
			if err != nil {
				return total, err
			}
			total += n
			if n < batchSize {
				break
			}
		}
		if err := AdvanceCheckpoints(ctx, pool, mid); err != nil {
			return total, err
		}
	}
	return total, nil
}

// IsProjectedSnapshotConsistent verifies inside an already-open read
// transaction tx that merchantID is backfilled, has zero unprojected rows in
// billing.mrr_recompute_queue in tx's MVCC snapshot, has clean daily
// checkpoints (dirty_from IS NULL), and has asOf >= max_log_occurred_at.
func IsProjectedSnapshotConsistent(ctx context.Context, tx pgx.Tx, merchantID uuid.UUID, asOf time.Time) (bool, error) {
	if tx == nil {
		return false, nil
	}
	q := gen.New(tx)
	wm, err := q.GetMRRCheckpointWatermark(ctx, merchantID)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("mrr snapshot check: read watermark: %w", err)
	}
	if wm.BackfilledAt == nil || wm.DirtyFrom.Valid {
		return false, nil
	}
	if wm.MaxLogOccurredAt != nil && asOf.Before(*wm.MaxLogOccurredAt) {
		return false, nil
	}
	pending, err := q.CountMRRRecomputeQueueCustomers(ctx, gen.CountMRRRecomputeQueueCustomersParams{
		MerchantID: merchantID,
		Cap:        1,
	})
	if err != nil {
		return false, fmt.Errorf("mrr snapshot check: count queue: %w", err)
	}
	return pending == 0, nil
}

// CanServeLayer2 reports whether every MRR derived relation referenced by sql
// is backed directly by a persisted Layer-2 table (mrr_mv, mrr_ln, mrr_ep,
// mrr_ep_items, mrr_rc).
func CanServeLayer2(sql string) bool {
	refs := ReferencedTables(sql)
	if len(refs) == 0 {
		return false
	}
	for _, name := range refs {
		switch name {
		case "mrr_mv", "mrr_ln", "mrr_ep", "mrr_ep_items", "mrr_rc":
		default:
			return false
		}
	}
	return true
}

// WithLayer2 wraps sql with non-materialized CTE aliases pointing each
// referenced derived MRR relation directly at its tenant-scoped persisted
// Layer-2 table so Postgres uses the merchant-leading indexes directly without
// replaying billing.mrr_log or scanning across tenants.
func WithLayer2(sql, merchantArg string) string {
	refs := ReferencedTables(sql)
	if len(refs) == 0 {
		return sql
	}
	parts := make([]string, 0, len(refs))
	for _, name := range refs {
		switch name {
		case "mrr_mv":
			parts = append(parts, "mrr_mv AS NOT MATERIALIZED (SELECT merchant_id, id, customer_id, currency, occurred_at, delta, mrr_before, mrr_after, logo_delta, customer_logo_delta, cohort_at, cause, kind, voluntary, scheduled FROM billing.mrr_movements WHERE merchant_id = "+merchantArg+")")
		case "mrr_ln":
			parts = append(parts, "mrr_ln AS NOT MATERIALIZED (SELECT merchant_id, id, subscription_id, subscription_item_id, customer_id, currency, product_id, price_id, occurred_at, mrr_before, mrr_after, delta, subscriber_delta, cause, imported, returned, movement_id FROM billing.mrr_movement_lines WHERE merchant_id = "+merchantArg+")")
		case "mrr_ep":
			parts = append(parts, "mrr_ep AS NOT MATERIALIZED (SELECT merchant_id, subscription_id, customer_id, id, cancel_type, decided_at, ends_at, stated_at, reversed_at FROM billing.mrr_cancel_episodes WHERE merchant_id = "+merchantArg+")")
		case "mrr_ep_items":
			parts = append(parts, "mrr_ep_items AS NOT MATERIALIZED (SELECT merchant_id, subscription_id, customer_id, id, cancel_type, decided_at, ends_at, stated_at, reversed_at FROM billing.mrr_cancel_episodes WHERE merchant_id = "+merchantArg+" AND has_items)")
		case "mrr_rc":
			parts = append(parts, "mrr_rc AS NOT MATERIALIZED (SELECT merchant_id, subscription_id, currency, opened_at, entry_reason, closed_at, outcome, mrr_at_exit, voluntary, product_id FROM billing.mrr_risk_cases WHERE merchant_id = "+merchantArg+" AND closed_at IS NOT NULL)")
		}
	}
	if len(parts) == 0 {
		return sql
	}
	ctes := joinStrings(parts, ",\n")
	if len(sql) >= 5 && sql[:5] == "WITH " {
		return "WITH " + ctes + ",\n" + sql[5:]
	}
	return "WITH " + ctes + "\n" + sql
}

func joinStrings(parts []string, sep string) string {
	if len(parts) == 0 {
		return ""
	}
	n := len(sep) * (len(parts) - 1)
	for _, p := range parts {
		n += len(p)
	}
	buf := make([]byte, 0, n)
	for i, p := range parts {
		if i > 0 {
			buf = append(buf, sep...)
		}
		buf = append(buf, p...)
	}
	return string(buf)
}
