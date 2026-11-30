package reconcile

import (
	"cmp"
	"context"
	"fmt"
	"slices"
	"time"

	"github.com/google/uuid"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/modules/attempts"
)

type unpricedReport struct {
	ReportedCharge
	id, cycle uuid.UUID
	incoming  bool
	fixed     bool
}

type unpricedRun struct {
	reports  []unpricedReport
	due      time.Time
	currency string
}

func placeUnpricedReports(ctx context.Context, d *db.DB, merchant uuid.UUID, subs []*models.Subscription, incoming map[uuid.UUID][]ReportedCharge, res *ReportedResult) error {
	if len(subs) == 0 {
		return nil
	}
	q := d.Gen(ctx)
	ids := make([]uuid.UUID, 0, len(subs))
	for _, sub := range subs {
		ids = append(ids, sub.ID)
	}
	oldCycles, err := q.LockUnpricedReportedCycles(ctx, gen.LockUnpricedReportedCyclesParams{MerchantID: merchant, SubscriptionIds: ids})
	if err != nil {
		return fmt.Errorf("reported charges: lock provisional cycles: %w", err)
	}
	history, err := q.ListUnpricedReportedHistory(ctx, gen.ListUnpricedReportedHistoryParams{MerchantID: merchant, SubscriptionIds: ids})
	if err != nil {
		return fmt.Errorf("reported charges: load previous attempts: %w", err)
	}
	bySub := make(map[uuid.UUID][]unpricedReport, len(subs))
	for _, r := range history {
		bySub[r.SubscriptionID] = append(bySub[r.SubscriptionID], unpricedReport{
			ReportedCharge: ReportedCharge{SourceID: r.SourceID, TransactionID: r.TransactionID, At: r.ReportedAt, Currency: r.Currency,
				Approved: r.Outcome == string(billing.AttemptApproved)},
			id: r.ReportID, cycle: r.CycleID, fixed: r.Fixed,
		})
	}

	cycles := gen.UpsertReportedCyclesParams{MerchantID: merchant}
	var placements []struct {
		sub *models.Subscription
		run unpricedRun
	}
	for _, sub := range subs {
		history := mergeUnpricedReports(bySub[sub.ID], incoming[sub.ID])
		delete(incoming, sub.ID)
		runs, skipped := groupUnpricedReports(sub, history)
		res.Unplaced += skipped
		var last []RemoteTransaction
		for _, run := range runs {
			last = nil
			if run.currency == "" {
				for _, r := range run.reports {
					if r.incoming {
						res.Unplaced++
					}
				}
				continue
			}
			cycles.SubscriptionIds = append(cycles.SubscriptionIds, sub.ID)
			cycles.CustomerIds = append(cycles.CustomerIds, sub.CustomerID)
			cycles.PspIds = append(cycles.PspIds, sub.PspID)
			cycles.Rails = append(cycles.Rails, string(sub.Rail))
			cycles.Owners = append(cycles.Owners, string(attempts.OwnerOf(sub.CollectionPolicy)))
			cycles.DueAts = append(cycles.DueAts, run.due)
			cycles.Amounts = append(cycles.Amounts, -1)
			cycles.Currencies = append(cycles.Currencies, run.currency)
			cycles.Quantities = append(cycles.Quantities, 0)
			placements = append(placements, struct {
				sub *models.Subscription
				run unpricedRun
			}{sub, run})
			for _, r := range run.reports {
				last = append(last, reportedTxn(r.ReportedCharge))
			}
		}
		if err := reportedFailedEnd(ctx, d, sub, last, nil); err != nil {
			return err
		}
	}
	if len(placements) == 0 {
		return nil
	}
	cycleRows, err := q.UpsertReportedCycles(ctx, cycles)
	if err != nil {
		return fmt.Errorf("reported charges: save provisional cycles: %w", err)
	}
	type cycleKey struct {
		sub uuid.UUID
		due time.Time
	}
	cycleIDs := make(map[cycleKey]uuid.UUID, len(cycleRows))
	for _, row := range cycleRows {
		cycleIDs[cycleKey{row.SubscriptionID, row.DueAt.UTC()}] = row.ID
		oldCycles = append(oldCycles, row.ID)
	}
	move := gen.MoveUnpricedReportedAttemptsParams{MerchantID: merchant}
	insert := gen.InsertReportedAttemptsParams{MerchantID: merchant}
	for _, p := range placements {
		cycleID := cycleIDs[cycleKey{p.sub.ID, p.run.due}]
		for _, r := range p.run.reports {
			if r.id == uuid.Nil {
				appendReported(&insert, r.ReportedCharge, string(p.sub.Rail), "renewal", p.sub.ID, cycleID)
			} else if r.cycle != cycleID {
				move.ReportIds = append(move.ReportIds, r.id)
				move.FromCycles = append(move.FromCycles, r.cycle)
				move.ToCycles = append(move.ToCycles, cycleID)
			}
			if r.incoming {
				res.Placed++
			}
		}
	}
	if len(move.ReportIds) > 0 {
		moved, err := q.MoveUnpricedReportedAttempts(ctx, move)
		if err != nil {
			return fmt.Errorf("reported charges: regroup previous attempts: %w", err)
		}
		if moved != int64(len(move.ReportIds)) {
			return fmt.Errorf("reported charges: history changed while regrouping provisional cycles")
		}
	}
	if len(insert.SourceIds) > 0 {
		if _, err := q.InsertReportedAttempts(ctx, insert); err != nil {
			return fmt.Errorf("reported charges: add provisional attempts: %w", err)
		}
	}
	return q.DeleteEmptyUnpricedReportedCycles(ctx, gen.DeleteEmptyUnpricedReportedCyclesParams{MerchantID: merchant, CycleIds: oldCycles})
}

// mergeUnpricedReports preserves previously reported facts and counts each
// incoming attempt once, including a replay under its transaction ID.
func mergeUnpricedReports(history []unpricedReport, incoming []ReportedCharge) []unpricedReport {
	sources := make(map[string]int, len(history))
	transactions := make(map[string]int, len(history))
	for i, r := range history {
		if r.SourceID != "" {
			sources[r.SourceID] = i
		}
		if r.TransactionID != "" {
			transactions[r.TransactionID] = i
		}
	}
	for _, c := range incoming {
		i, known := sources[c.SourceID]
		if !known && c.TransactionID != "" {
			i, known = transactions[c.TransactionID]
		}
		if known {
			history[i].incoming = true
			continue
		}
		sources[c.SourceID] = len(history)
		if c.TransactionID != "" {
			transactions[c.TransactionID] = len(history)
		}
		history = append(history, unpricedReport{ReportedCharge: c, incoming: true})
	}
	for i := range history {
		history[i].At = history[i].At.UTC().Truncate(time.Microsecond)
	}
	slices.SortFunc(history, func(a, b unpricedReport) int {
		return cmp.Or(a.At.Compare(b.At), cmp.Compare(a.SourceID, b.SourceID), cmp.Compare(a.TransactionID, b.TransactionID))
	})
	return history
}

// groupUnpricedReports places each run of attempts within a dunning window of
// one another. An approval closes its run. Existing provider evidence fixes
// its cycle, and incompatible currencies leave that run's placement alone.
func groupUnpricedReports(sub *models.Subscription, history []unpricedReport) (runs []unpricedRun, skipped int) {
	signupThrough := unpricedSignupThrough(sub, history)
	var previous time.Time
	var approved bool
	for _, r := range history {
		if r.id == uuid.Nil && !r.fixed && (!r.At.After(signupThrough) ||
			sub.EndedAt != nil && r.At.After(sub.EndedAt.Add(reportedWindow+renewalAlignmentSlack))) {
			skipped++
			continue
		}
		if len(runs) == 0 || r.At.After(previous) && (approved || r.At.Sub(previous) > reportedWindow) {
			runs = append(runs, unpricedRun{due: r.At, currency: r.Currency})
			approved = false
		}
		run := &runs[len(runs)-1]
		if r.fixed || r.Currency != run.currency {
			run.currency = ""
		}
		run.reports = append(run.reports, r)
		previous, approved = r.At, approved || r.Approved
	}
	return runs, skipped
}

// A known start excludes signup-day activity. With an unknown start the first
// approved report anchors a known enrollment. Previously placed evidence is
// already a renewal, so a later submission need not repeat the signup.
func unpricedSignupThrough(sub *models.Subscription, history []unpricedReport) time.Time {
	if sub.StartedAt != nil {
		return sub.StartedAt.Add(renewalAlignmentSlack).Add(-time.Nanosecond)
	}
	var firstApproval time.Time
	for _, r := range history {
		if r.id != uuid.Nil || r.fixed {
			return firstApproval
		}
		if r.Approved && firstApproval.IsZero() {
			firstApproval = r.At
		}
	}
	if firstApproval.IsZero() && len(history) != 0 {
		return history[len(history)-1].At
	}
	return firstApproval
}
