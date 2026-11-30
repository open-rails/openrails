// Package accessreport is a merchant's access reconcile report: every
// subscription holding access, its provider read with the reads the verifier
// makes and sorted by what the provider says against what OpenRails records.
// It changes nothing: each end or access change it finds is a proposal a
// person approves or denies through the pending actions. Its job reads the
// subscriptions page by page, in (PSP, id) order, so a crash loses only the
// page in flight.
package accessreport

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jonboulle/clockwork"
	"github.com/riverqueue/river"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/catalog"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/pagination"
	"github.com/open-rails/openrails/internal/reconcile"
	"github.com/open-rails/openrails/internal/shared/apperr"
	"github.com/open-rails/openrails/internal/shared/timeutil"
)

// JobKind is the River job that reads a report.
const JobKind = "openrails.access_report"

// JobQueue is the queue operator-requested provider reads run on.
const JobQueue = "provider_refresh"

// JobArgs reads one report until it completes or its budget runs out; the
// job then queues its continuation.
type JobArgs struct {
	MerchantID uuid.UUID `json:"merchant_id"`
	ReportID   uuid.UUID `json:"report_id"`
}

func (JobArgs) Kind() string { return JobKind }

func (JobArgs) InsertOpts() river.InsertOpts {
	return river.InsertOpts{Queue: JobQueue, MaxAttempts: 10}
}

// pageSize bounds one page: one NMI read, or as many CCBill and Stripe reads.
const pageSize = 50

// RunBudget is how long one job reads before it hands on to the next.
const RunBudget = 30 * time.Minute

// Reports starts, reads and serves merchants' access reports.
type Reports struct {
	DB      *db.DB
	Builder reconcile.MerchantFetcherBuilder
	Clock   clockwork.Clock
	Log     *slog.Logger
}

func (r *Reports) now() time.Time { return timeutil.FirstClock(r.Clock).Now().UTC() }

// ErrNotFound is a merchant with no report.
var ErrNotFound = apperr.New(404, billing.CodeResourceNotFound, "the merchant has no access report; start one")

// Start replaces the context merchant's report with a new one and queues its
// job, in one transaction.
func (r *Reports) Start(ctx context.Context, requestedBy string) (billing.AccessReport, error) {
	return r.create(ctx, requestedBy, true)
}

// Create replaces the context merchant's report with a new one its caller
// reads with Run (the CLI).
func (r *Reports) Create(ctx context.Context, requestedBy string) (billing.AccessReport, error) {
	return r.create(ctx, requestedBy, false)
}

func (r *Reports) create(ctx context.Context, requestedBy string, queue bool) (billing.AccessReport, error) {
	mid, err := merchant.Require(ctx)
	if err != nil {
		return billing.AccessReport{}, err
	}
	if requestedBy = strings.TrimSpace(requestedBy); requestedBy == "" {
		requestedBy = "unknown"
	}
	var row gen.BillingAccessReport
	err = r.DB.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		d := r.DB.NewWithPgxTx(tx)
		q := d.Gen(ctx)
		if err := q.DeleteAccessReport(ctx, mid.UUID()); err != nil {
			return err
		}
		var err error
		if row, err = q.CreateAccessReport(ctx, gen.CreateAccessReportParams{MerchantID: mid.UUID(), RequestedBy: truncate(requestedBy, 512), StartedAt: r.now()}); err != nil {
			return err
		}
		if !queue {
			return nil
		}
		_, err = d.InsertRiverJob(ctx, JobArgs{MerchantID: mid.UUID(), ReportID: row.ID}, nil)
		return err
	})
	if err != nil {
		return billing.AccessReport{}, err
	}
	return r.view(ctx, row)
}

// ID is the context merchant's report, for its caller's Run.
func (r *Reports) ID(ctx context.Context) (uuid.UUID, error) {
	row, err := r.row(ctx)
	return row.ID, err
}

// Run reads the report until it completes or budget runs out (zero: none),
// reporting whether it completed. A report replaced meanwhile is complete.
// ctx is merchant-scoped.
func (r *Reports) Run(ctx context.Context, id uuid.UUID, budget time.Duration) (bool, error) {
	mid, err := merchant.Require(ctx)
	if err != nil {
		return false, err
	}
	start := r.now()
	readers := map[uuid.UUID]reconcile.AccessReader{}
	for {
		if budget > 0 && r.now().Sub(start) > budget {
			return false, nil
		}
		more, err := r.page(ctx, mid, id, readers)
		if err != nil || more {
			if err != nil {
				return false, err
			}
			continue
		}
		return true, r.finish(ctx, mid, id)
	}
}

// page reads the report's next page and records its lines and proposals,
// reporting whether one was read.
func (r *Reports) page(ctx context.Context, mid billing.MerchantID, id uuid.UUID, readers map[uuid.UUID]reconcile.AccessReader) (bool, error) {
	q := r.DB.Gen(ctx)
	report, err := q.GetAccessReport(ctx, mid.UUID())
	if errors.Is(err, pgx.ErrNoRows) || err == nil && (report.ID != id || report.Status != string(billing.AccessReportRunning)) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	rows, err := q.ListAccessReportSubjects(ctx, gen.ListAccessReportSubjectsParams{MerchantID: mid.UUID(), At: report.StartedAt,
		AfterPspID: deref(report.AfterPspID), AfterSubscriptionID: deref(report.AfterSubscriptionID), RowLimit: pageSize})
	if err != nil || len(rows) == 0 {
		return false, err
	}
	// One PSP per page: its reader reads them together.
	for i := range rows {
		if rows[i].PspID != rows[0].PspID {
			rows = rows[:i]
			break
		}
	}
	psp := rows[0].PspID
	reader, armed := readers[psp]
	if !armed {
		reader = r.Builder.AccessReader(ctx, mid, psp)
		readers[psp] = reader
	}
	subjects, err := reconcile.LoadAccessSubjects(ctx, r.DB, mid.UUID(), rows)
	if err != nil {
		return false, err
	}
	now := r.now()
	lines, err := reconcile.ReadAccess(ctx, r.DB, reader, subjects, now)
	if err != nil {
		return false, err
	}
	last := rows[len(rows)-1]
	err = r.DB.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		d := r.DB.NewWithPgxTx(tx)
		q := d.Gen(ctx)
		locked, err := q.LockAccessReport(ctx, gen.LockAccessReportParams{MerchantID: mid.UUID(), ID: id})
		if errors.Is(err, pgx.ErrNoRows) {
			return nil // replaced or finished meanwhile
		}
		if err != nil {
			return err
		}
		if deref(locked.AfterSubscriptionID) != deref(report.AfterSubscriptionID) {
			return nil // another run read this page
		}
		store := &reconcile.PGStore{DB: d, Now: func() time.Time { return now }}
		for _, l := range lines {
			params, err := lineParams(mid.UUID(), id, l)
			if err != nil {
				return err
			}
			if l.Proposal != nil {
				rec, err := store.UpsertFinding(ctx, id, *l.Proposal)
				if err != nil {
					return fmt.Errorf("access report: propose for %s: %w", l.Subject.Sub.ID, err)
				}
				params.ProposalID = &rec.ID
			}
			if err := q.InsertAccessReportLine(ctx, params); err != nil {
				return err
			}
		}
		return q.AdvanceAccessReport(ctx, gen.AdvanceAccessReportParams{MerchantID: mid.UUID(), ID: id, AfterPspID: last.PspID, AfterSubscriptionID: last.ID})
	})
	return err == nil, err
}

// finish completes the report and resolves the paid-through proposals of
// earlier reports that a PSP read in full no longer raises.
func (r *Reports) finish(ctx context.Context, mid billing.MerchantID, id uuid.UUID) error {
	psps, err := r.DB.Gen(ctx).AccessReportPSPs(ctx, gen.AccessReportPSPsParams{MerchantID: mid.UUID(), ReportID: id})
	if err != nil {
		return err
	}
	store := &reconcile.PGStore{DB: r.DB, Now: r.now}
	for _, p := range psps {
		if p.Unread > 0 {
			continue
		}
		if _, err := store.AutoResolveVanished(ctx, p.PspID, id, []reconcile.FindingType{reconcile.FindingPaidThroughUncovered}); err != nil {
			return err
		}
	}
	_, err = r.DB.Gen(ctx).FinishAccessReport(ctx, gen.FinishAccessReportParams{MerchantID: mid.UUID(), ID: id, Status: string(billing.AccessReportCompleted), CompletedAt: r.now()})
	return err
}

// Fail marks the report failed with why.
func (r *Reports) Fail(ctx context.Context, id uuid.UUID, cause error) error {
	mid, err := merchant.Require(ctx)
	if err != nil {
		return err
	}
	why := truncate(cause.Error(), 2000)
	_, err = r.DB.Gen(ctx).FinishAccessReport(ctx, gen.FinishAccessReportParams{MerchantID: mid.UUID(), ID: id, Status: string(billing.AccessReportFailed), CompletedAt: r.now(), Failure: &why})
	return err
}

func (r *Reports) row(ctx context.Context) (gen.BillingAccessReport, error) {
	mid, err := merchant.Require(ctx)
	if err != nil {
		return gen.BillingAccessReport{}, err
	}
	row, err := r.DB.Gen(ctx).GetAccessReport(ctx, mid.UUID())
	if errors.Is(err, pgx.ErrNoRows) {
		return row, ErrNotFound
	}
	return row, err
}

// Get is the context merchant's report with its totals so far.
func (r *Reports) Get(ctx context.Context) (billing.AccessReport, error) {
	row, err := r.row(ctx)
	if err != nil {
		return billing.AccessReport{}, err
	}
	return r.view(ctx, row)
}

func (r *Reports) view(ctx context.Context, row gen.BillingAccessReport) (billing.AccessReport, error) {
	q := r.DB.Gen(ctx)
	out := billing.AccessReport{Status: billing.AccessReportStatus(row.Status), RequestedBy: row.RequestedBy, StartedAt: row.StartedAt.UTC(),
		CompletedAt: row.CompletedAt, Failure: row.Failure, PSPs: []billing.AccessReportPSP{},
		Totals: billing.AccessReportTotals{Verdicts: []billing.AccessVerdictTotal{}, ConfirmedMRR: []billing.AccessAmount{}, UnconfirmedMRR: []billing.AccessAmount{}}}
	psps, err := q.AccessReportPSPs(ctx, gen.AccessReportPSPsParams{MerchantID: row.MerchantID, ReportID: row.ID})
	if err != nil {
		return out, err
	}
	for _, p := range psps {
		v := billing.AccessReportPSP{PSPID: billing.PSPID(p.PspID), Rail: billing.Rail(p.Rail), Subscriptions: int(p.Lines)}
		if p.Unread == p.Lines && p.UnreadReason != "" {
			reason := p.UnreadReason
			v.Unread = &reason
		}
		out.PSPs = append(out.PSPs, v)
		out.Lines += int(p.Lines)
	}
	totals, err := q.AccessReportVerdictTotals(ctx, gen.AccessReportVerdictTotalsParams{MerchantID: row.MerchantID, ReportID: row.ID})
	if err != nil {
		return out, err
	}
	byVerdict := map[billing.AccessVerdict]*billing.AccessVerdictTotal{}
	for _, verdict := range billing.AccessVerdicts() {
		byVerdict[verdict] = &billing.AccessVerdictTotal{Verdict: verdict, MRR: []billing.AccessAmount{}}
	}
	for _, t := range totals {
		v := byVerdict[billing.AccessVerdict(t.Verdict)]
		if v == nil {
			continue
		}
		v.Count += int(t.Lines)
		if t.Currency == "" {
			continue
		}
		amount := billing.AccessAmount{Amount: t.Mrr, Currency: catalog.Currency(t.Currency)}
		v.MRR = append(v.MRR, amount)
		switch v.Verdict {
		case billing.AccessCurrent:
			out.Totals.ConfirmedMRR = addAmount(out.Totals.ConfirmedMRR, amount)
		case billing.AccessLegacyClaim, billing.AccessUnread:
			out.Totals.UnconfirmedMRR = addAmount(out.Totals.UnconfirmedMRR, amount)
		}
	}
	for _, verdict := range billing.AccessVerdicts() {
		out.Totals.Verdicts = append(out.Totals.Verdicts, *byVerdict[verdict])
	}
	changes, err := q.AccessReportChangeTotals(ctx, gen.AccessReportChangeTotalsParams{MerchantID: row.MerchantID, ReportID: row.ID, At: row.StartedAt})
	if err != nil {
		return out, err
	}
	out.Totals.Ends, out.Totals.Shortened, out.Totals.AccessLostNow = int(changes.Ends), int(changes.Shortened), int(changes.LostNow)
	return out, nil
}

func addAmount(list []billing.AccessAmount, a billing.AccessAmount) []billing.AccessAmount {
	for i := range list {
		if list[i].Currency == a.Currency {
			list[i].Amount += a.Amount
			return list
		}
	}
	return append(list, a)
}

// lineCursor is a lines page's position.
type lineCursor struct {
	ID uuid.UUID `json:"i"`
}

// Lines pages the context merchant's report's lines in subscription order.
func (r *Reports) Lines(ctx context.Context, p billing.AccessReportLineListParams) (billing.ListPage[billing.AccessReportLine], error) {
	out := billing.ListPage[billing.AccessReportLine]{Items: []billing.AccessReportLine{}}
	if p.Verdict != "" && !validVerdict(p.Verdict) {
		return out, apperr.Invalidf("unknown verdict %q", p.Verdict).WithParam("verdict")
	}
	limit, err := pagination.Limit(p.PageRequest)
	if err != nil {
		return out, err
	}
	var cursor lineCursor
	if _, err := pagination.Decode(p.Cursor, &cursor); err != nil {
		return out, err
	}
	row, err := r.row(ctx)
	if err != nil {
		return out, err
	}
	params := gen.ListAccessReportLinesParams{MerchantID: row.MerchantID, ReportID: row.ID, AfterSubscriptionID: cursor.ID, RowLimit: pagination.Fetch(limit)}
	if p.Verdict != "" {
		v := string(p.Verdict)
		params.Verdict = &v
	}
	if !p.PSPID.IsZero() {
		psp := p.PSPID.UUID()
		params.PspID = &psp
	}
	rows, err := r.DB.Gen(ctx).ListAccessReportLines(ctx, params)
	if err != nil {
		return out, err
	}
	page := pagination.Cut(rows, limit, func(l gen.BillingAccessReportLine) any { return lineCursor{ID: l.SubscriptionID} })
	out.Next = page.Next
	for _, l := range page.Items {
		v, err := lineView(l)
		if err != nil {
			return out, err
		}
		out.Items = append(out.Items, v)
	}
	return out, nil
}

func validVerdict(v billing.AccessVerdict) bool {
	for _, known := range billing.AccessVerdicts() {
		if v == known {
			return true
		}
	}
	return false
}

func lineParams(mid, report uuid.UUID, l reconcile.AccessLine) (gen.InsertAccessReportLineParams, error) {
	s := l.Subject.Sub
	recorded, err := json.Marshal(l.Recorded)
	if err != nil {
		return gen.InsertAccessReportLineParams{}, err
	}
	provider, err := json.Marshal(l.Provider)
	if err != nil {
		return gen.InsertAccessReportLineParams{}, err
	}
	p := gen.InsertAccessReportLineParams{MerchantID: mid, ReportID: report, SubscriptionID: s.ID, CustomerID: s.CustomerID, PspID: s.PspID, Rail: string(s.Rail),
		Verdict: string(l.Verdict), Reason: truncate(l.Reason, 1000), Recorded: recorded, Provider: provider, AccessEndsAt: l.AccessEndsAt, ReadAt: l.Provider.ReadAt}
	if l.Subject.MRR != nil {
		currency := l.Subject.Currency
		p.Mrr, p.Currency = l.Subject.MRR, &currency
	}
	if l.Change != nil {
		change := string(*l.Change)
		p.Change = &change
	}
	return p, nil
}

func lineView(l gen.BillingAccessReportLine) (billing.AccessReportLine, error) {
	v := billing.AccessReportLine{SubscriptionID: billing.SubscriptionID(l.SubscriptionID), CustomerID: billing.CustomerID(l.CustomerID), PSPID: billing.PSPID(l.PspID),
		Rail: billing.Rail(l.Rail), Verdict: billing.AccessVerdict(l.Verdict), Reason: l.Reason, MRR: l.Mrr, AccessEndsAt: l.AccessEndsAt}
	if err := json.Unmarshal(l.Recorded, &v.Recorded); err != nil {
		return v, err
	}
	if err := json.Unmarshal(l.Provider, &v.Provider); err != nil {
		return v, err
	}
	if l.Currency != nil {
		c := catalog.Currency(*l.Currency)
		v.Currency = &c
	}
	if l.Change != nil {
		c := billing.AccessChange(*l.Change)
		v.Change = &c
	}
	if l.ProposalID != nil {
		id := billing.FindingID(*l.ProposalID)
		v.Proposal = &id
	}
	return v, nil
}

func deref(id *uuid.UUID) uuid.UUID {
	if id == nil {
		return uuid.Nil
	}
	return *id
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n]
}
