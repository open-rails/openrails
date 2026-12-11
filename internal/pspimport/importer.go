package pspimport

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"sort"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jonboulle/clockwork"
	"github.com/riverqueue/river"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/identity"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/merchantdocs"
	"github.com/open-rails/openrails/internal/merchants"
	"github.com/open-rails/openrails/internal/modules/catalog/providercatalog"
	"github.com/open-rails/openrails/internal/pagination"
	"github.com/open-rails/openrails/internal/rails"
	"github.com/open-rails/openrails/internal/reconcile"
	"github.com/open-rails/openrails/internal/retry"
	"github.com/open-rails/openrails/internal/shared/apperr"
	"github.com/open-rails/openrails/internal/shared/timeutil"
	"github.com/open-rails/openrails/internal/shared/uuidutil"
)

// Importer runs PSP imports for the merchant in ctx.
type Importer struct {
	DB        *db.DB
	Merchants *merchants.Service
	Rails     *rails.Registry
	// Catalogs reads the plans and prices the PSP's provider prices bind.
	Catalogs *providercatalog.Catalogs
	// WireClient adjusts each rail client a pull builds (test seam).
	WireClient any
	Directory  identity.Directory
	// Disputes records the disputes a pull reads, as their webhooks would.
	Disputes reconcile.DisputeRecorder
	Clock    clockwork.Clock
	Log      *slog.Logger
}

// ErrNotFound is an import or record the merchant does not have.
var ErrNotFound = apperr.New(404, billing.CodeResourceNotFound, "PSP import not found")

// Step is what an import's job does next.
type Step string

const (
	StepPull Step = "pull"
	// StepRelink links a pulled import again from what its pull read; it
	// reads the provider no more.
	StepRelink Step = "relink"
	StepApply  Step = "apply"
)

// JobKind is the River job that runs one step of an import.
const JobKind = "openrails.import"

// JobAttempts bounds a pull's attempts, each resuming where the last stopped:
// NextRetry waits attempt⁴ seconds, at most an hour, so a provider that does
// not answer is retried for about 14 months.
const JobAttempts = 10_000

// ApplyAttempts bounds a landing's attempts; a person applies again.
const ApplyAttempts = 10

// RetryBudget is how many attempts a step makes at a failure that is not
// Transient (an answer it cannot read, a row the database refuses) before the
// import fails with it.
const RetryBudget = 5

// JobQueue is the River queue import steps run on, apart from renewals and
// dunning.
const JobQueue = "psp_import"

// Transient reports whether a later attempt of a step can outlive err: a
// provider, Vault or the database that did not answer.
func Transient(err error) bool {
	return retry.IsTransient(err) || errors.Is(err, merchantdocs.ErrUnavailable)
}

// Paced reports how long a step waits for its PSP's next request slot (a live
// CCBill account's DataLink answers once an hour): not a failure, and the
// step resumes where it stopped.
func Paced(err error) (time.Duration, bool) { return reconcile.PacedWait(err) }

// RetryCap is the longest wait between two attempts of a step.
const RetryCap = time.Hour

// RetryDelay is how long a step waits after its attempt-th failed attempt:
// attempt⁴ seconds, at most RetryCap.
func RetryDelay(attempt int) time.Duration {
	if attempt > 7 { // 8⁴ s is past the hour
		return RetryCap
	}
	return min(time.Duration(attempt*attempt*attempt*attempt)*time.Second, RetryCap)
}

// JobArgs runs one step of an import: its pull or its landing. It is queued in
// the transaction that admits the step, so a committed step always has its job.
type JobArgs struct {
	MerchantID uuid.UUID `json:"merchant_id"`
	ImportID   uuid.UUID `json:"import_id"`
	Step       Step      `json:"step"`
}

func (JobArgs) Kind() string { return JobKind }

func (a JobArgs) InsertOpts() river.InsertOpts {
	if a.Step == StepApply {
		return river.InsertOpts{Queue: JobQueue, MaxAttempts: ApplyAttempts}
	}
	return river.InsertOpts{Queue: JobQueue, MaxAttempts: JobAttempts}
}

func (im *Importer) now() time.Time { return timeutil.FirstClock(im.Clock).Now() }

// Create stages a new import of one PSP and queues its pull with it.
func (im *Importer) Create(ctx context.Context, p billing.CreatePSPImportParams) (*billing.PSPImport, error) {
	mid, err := merchant.Require(ctx)
	if err != nil {
		return nil, err
	}
	if _, err := compileRules(p.Rules); err != nil {
		return nil, err
	}
	scope, err := im.psp(ctx, mid, p.PSP)
	if err != nil {
		return nil, err
	}
	if scope.Archived {
		return nil, apperr.Invalidf("PSP %q is archived; unarchive it first", scope.Key).WithParam("psp")
	}
	if _, ok := rails.As[rails.ImportSourceProvider](im.Rails, models.Rail(scope.Rail)); !ok {
		return nil, apperr.Invalidf("PSP %q is on %s, which has no import yet", scope.Key, scope.Rail).WithParam("psp")
	}
	// Rules default to the PSP's latest import's.
	rules, err := im.DB.Gen(ctx).GetLatestPSPImportRules(ctx, gen.GetLatestPSPImportRulesParams{MerchantID: mid.UUID(), PspID: scope.ID})
	if p.Rules != nil || errors.Is(err, pgx.ErrNoRows) {
		rules, err = encodeRules(p.Rules)
	}
	if err != nil {
		return nil, err
	}
	var since *time.Time
	if p.HistorySince != nil {
		t := p.HistorySince.UTC()
		if t.Before(historyFloor(im.now())) {
			return nil, apperr.Invalidf("history_since is at most %d years before now", maxHistoryYears).WithParam("history_since")
		}
		since = &t
	}
	var row gen.BillingImport
	err = im.DB.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		d := im.DB.NewWithPgxTx(tx)
		var err error
		if row, err = d.Gen(ctx).CreatePSPImport(ctx, gen.CreatePSPImportParams{MerchantID: mid.UUID(), PspID: scope.ID, Rail: scope.Rail,
			HistorySince: since, Rules: rules}); err != nil {
			return inFlight(err)
		}
		_, err = d.InsertRiverJob(ctx, JobArgs{MerchantID: mid.UUID(), ImportID: row.ID, Step: StepPull}, nil)
		return err
	})
	if err != nil {
		return nil, err
	}
	return im.view(ctx, row)
}

// errInFlight refuses a second import of a PSP while one pulls or applies.
var errInFlight = apperr.New(409, billing.CodePSPImportInProgress, "another import of the PSP is pulling or applying; wait for it to finish")

// inFlight is errInFlight for the in-flight index's refusal.
func inFlight(err error) error {
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) && pgErr.Code == "23505" && pgErr.ConstraintName == "imports_in_flight_key" {
		return errInFlight
	}
	return err
}

// psp resolves a PSP reference to one of the merchant's PSPs.
func (im *Importer) psp(ctx context.Context, mid billing.MerchantID, ref billing.PSPRef) (merchants.PSPScope, error) {
	if ref.IsZero() || (ref.ID != nil && !ref.ID.IsZero() && strings.TrimSpace(ref.Key) != "") {
		return merchants.PSPScope{}, apperr.Invalidf("psp names one PSP by id or key").WithParam("psp")
	}
	var scope merchants.PSPScope
	var found bool
	var err error
	if ref.ID != nil && !ref.ID.IsZero() {
		scope, found, err = im.Merchants.PSPScopeByID(ctx, mid, ref.ID.UUID())
	} else {
		scope, found, err = im.Merchants.PSPScopeByKey(ctx, mid, ref.Key)
	}
	if err != nil {
		return scope, err
	}
	if !found {
		if ref.ID == nil || ref.ID.IsZero() {
			if archived, archErr := im.Merchants.PSPKeyArchived(ctx, mid, ref.Key); archErr == nil && archived {
				return scope, apperr.Invalidf("PSP %q is archived; unarchive it first", ref.Key).WithParam("psp")
			}
		}
		return scope, apperr.New(404, billing.CodeResourceNotFound, fmt.Sprintf("PSP %s not found", ref.String())).WithParam("psp")
	}
	return scope, nil
}

func encodeRules(rules []billing.PSPImportRule) ([]byte, error) {
	if rules == nil {
		rules = billing.DefaultPSPImportRules()
	}
	return json.Marshal(rules)
}

// Get reads one import with its records counted.
func (im *Importer) Get(ctx context.Context, id billing.PSPImportID) (*billing.PSPImport, error) {
	row, err := im.row(ctx, id)
	if err != nil {
		return nil, err
	}
	return im.view(ctx, row)
}

func (im *Importer) row(ctx context.Context, id billing.PSPImportID) (gen.BillingImport, error) {
	mid, err := merchant.Require(ctx)
	if err != nil {
		return gen.BillingImport{}, err
	}
	row, err := im.DB.Gen(ctx).GetPSPImport(ctx, gen.GetPSPImportParams{MerchantID: mid.UUID(), ID: id.UUID()})
	if errors.Is(err, pgx.ErrNoRows) {
		return row, ErrNotFound
	}
	return row, err
}

// List reads the merchant's imports, newest first.
func (im *Importer) List(ctx context.Context, p billing.PSPImportListParams) (billing.ListPage[billing.PSPImport], error) {
	var out billing.ListPage[billing.PSPImport]
	mid, err := merchant.Require(ctx)
	if err != nil {
		return out, err
	}
	if p.IDs != nil {
		rows, err := im.DB.Gen(ctx).ListPSPImportsByIDs(ctx, gen.ListPSPImportsByIDsParams{MerchantID: mid.UUID(), Ids: uuidutil.Of(p.IDs)})
		if err != nil {
			return out, err
		}
		for _, row := range rows {
			v, err := im.view(ctx, row)
			if err != nil {
				return out, err
			}
			out.Items = append(out.Items, *v)
		}
		return out, nil
	}
	page := p.PageRequest
	limit, err := pagination.Limit(page)
	if err != nil {
		return out, err
	}
	afterAt, afterID, err := pagination.After(page.Cursor)
	if err != nil {
		return out, err
	}
	params := gen.ListPSPImportsPageParams{MerchantID: mid.UUID(), AfterAt: afterAt, AfterID: afterID, RowLimit: pagination.Fetch(limit)}
	if ref, err := billing.ParsePSPRef(p.PSP); err != nil {
		return out, apperr.Invalidf("psp names a PSP by id or key").WithParam("psp")
	} else if !ref.IsZero() {
		scope, err := im.psp(ctx, mid, ref)
		if err != nil {
			return out, err
		}
		params.PspID = &scope.ID
	}
	rows, err := im.DB.Gen(ctx).ListPSPImportsPage(ctx, params)
	if err != nil {
		return out, err
	}
	items := make([]billing.PSPImport, 0, len(rows))
	for _, row := range rows {
		v, err := im.view(ctx, row)
		if err != nil {
			return out, err
		}
		items = append(items, *v)
	}
	return pagination.Cut(items, limit, func(v billing.PSPImport) any {
		return pagination.TimeID{At: v.CreatedAt, ID: v.ID.UUID()}
	}), nil
}

// Update replaces the import's rules.
func (im *Importer) Update(ctx context.Context, id billing.PSPImportID, p billing.UpdatePSPImportParams) (*billing.PSPImport, error) {
	row, err := im.row(ctx, id)
	if err != nil {
		return nil, err
	}
	if row.Kind != "roster" {
		return nil, apperr.Conflictf("book imports cannot be updated")
	}
	if p.Rules == nil {
		return im.view(ctx, row)
	}
	if _, err := compileRules(*p.Rules); err != nil {
		return nil, err
	}
	r, err := encodeRules(*p.Rules)
	if err != nil {
		return nil, err
	}
	row, err = im.DB.Gen(ctx).UpdatePSPImportRules(ctx, gen.UpdatePSPImportRulesParams{MerchantID: row.MerchantID, ID: row.ID, Rules: r})
	if err != nil {
		return nil, err
	}
	return im.view(ctx, row)
}

// Delete removes an import and its staged records. What it landed stays.
func (im *Importer) Delete(ctx context.Context, id billing.PSPImportID) error {
	row, err := im.row(ctx, id)
	if err != nil {
		return err
	}
	if row.Kind != "roster" {
		return apperr.Conflictf("book imports cannot be deleted")
	}
	if busy(row.Status) {
		return apperr.Conflictf("the import is %s; delete it when its job finishes", row.Status)
	}
	// What it staged is no import's once it is gone: its orphans'. The row
	// is locked first, so a converge asking whether it holds a subscription
	// waits for the hand-off.
	return im.DB.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		d := im.DB.NewWithPgxTx(tx)
		if _, err := d.Gen(ctx).LockPSPImport(ctx, gen.LockPSPImportParams{MerchantID: row.MerchantID, ID: row.ID}); err != nil {
			return err
		}
		if err := im.handOff(ctx, d, row); err != nil {
			return err
		}
		_, err := d.Gen(ctx).DeletePSPImport(ctx, gen.DeletePSPImportParams{MerchantID: row.MerchantID, ID: row.ID})
		return err
	})
}

func busy(status string) bool {
	return status == string(billing.PSPImportPulling) || status == string(billing.PSPImportApplying)
}

// ListRecords reads an import's staged records in id order.
func (im *Importer) ListRecords(ctx context.Context, id billing.PSPImportID, p billing.PSPImportRecordListParams) (billing.ListPage[billing.PSPImportRecord], error) {
	var out billing.ListPage[billing.PSPImportRecord]
	row, err := im.row(ctx, id)
	if err != nil {
		return out, err
	}
	if p.IDs != nil {
		rows, err := im.DB.Gen(ctx).ListPSPImportRecordsByIDs(ctx, gen.ListPSPImportRecordsByIDsParams{MerchantID: row.MerchantID, ImportID: row.ID, Ids: uuidutil.Of(p.IDs)})
		if err != nil {
			return out, err
		}
		out.Items, err = im.recordViews(ctx, rows)
		return out, err
	}
	limit, err := pagination.Limit(p.PageRequest)
	if err != nil {
		return out, err
	}
	var after recordPosition
	if _, err := pagination.Decode(p.Cursor, &after); err != nil {
		return out, err
	}
	params := gen.ListPSPImportRecordsPageParams{MerchantID: row.MerchantID, ImportID: row.ID, AfterID: after.ID, RowLimit: pagination.Fetch(limit)}
	if p.Status != "" {
		params.State = new(string(p.Status))
	}
	if p.Kind != "" {
		params.Kind = new(string(p.Kind))
	}
	rows, err := im.DB.Gen(ctx).ListPSPImportRecordsPage(ctx, params)
	if err != nil {
		return out, err
	}
	items, err := im.recordViews(ctx, rows)
	if err != nil {
		return out, err
	}
	return pagination.Cut(items, limit, func(v billing.PSPImportRecord) any { return recordPosition{ID: v.ID.UUID()} }), nil
}

// ListPlans reads the plans an import's staged subscriptions name, in ref
// order, from what it staged: no provider is read.
func (im *Importer) ListPlans(ctx context.Context, id billing.PSPImportID, p billing.PSPImportPlanListParams) (billing.ListPage[billing.PSPImportPlan], error) {
	var out billing.ListPage[billing.PSPImportPlan]
	row, err := im.row(ctx, id)
	if err != nil {
		return out, err
	}
	limit, err := pagination.Limit(p.PageRequest)
	if err != nil {
		return out, err
	}
	var after planPosition
	if _, err := pagination.Decode(p.Cursor, &after); err != nil {
		return out, err
	}
	rows, err := im.DB.Gen(ctx).ListPSPImportPlans(ctx, gen.ListPSPImportPlansParams{MerchantID: row.MerchantID, ImportID: row.ID, PspID: pspOf(row),
		After: after.Ref, Mapped: p.Mapped, RowLimit: pagination.Fetch(limit)})
	if err != nil {
		return out, err
	}
	items := make([]billing.PSPImportPlan, 0, len(rows))
	for _, r := range rows {
		item := billing.PSPImportPlan{Ref: r.Plan, Subscriptions: int(r.Subscriptions)}
		if len(r.Terms) > 0 {
			var terms providercatalog.Price
			if err := json.Unmarshal(r.Terms, &terms); err != nil {
				return out, fmt.Errorf("plan %s terms: %w", r.Plan, err)
			}
			item.Terms = terms.Terms()
			if terms.Name != "" {
				item.Name = new(terms.Name)
			}
		}
		if r.Price != "" {
			item.Price = new(billing.PriceID(r.Price))
		}
		items = append(items, item)
	}
	return pagination.Cut(items, limit, func(v billing.PSPImportPlan) any { return planPosition{Ref: v.Ref} }), nil
}

// planPosition is a plan list's keyset position.
type planPosition struct {
	Ref string `json:"r"`
}

// recordPosition is a record list's keyset position: records list in id order.
type recordPosition struct {
	ID uuid.UUID `json:"i"`
}

// RequestApply checks an import can land, marks it applying in the name of
// the person who asked and queues its landing in the same transaction.
func (im *Importer) RequestApply(ctx context.Context, id billing.PSPImportID, requestedBy string) (*billing.PSPImport, error) {
	if strings.TrimSpace(requestedBy) == "" {
		return nil, errors.New("pspimport: an apply names the person who asked")
	}
	var out gen.BillingImport
	err := im.DB.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		d := im.DB.NewWithPgxTx(tx)
		q := d.Gen(ctx)
		mid, err := merchant.Require(ctx)
		if err != nil {
			return err
		}
		row, err := q.LockPSPImport(ctx, gen.LockPSPImportParams{MerchantID: mid.UUID(), ID: id.UUID()})
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrNotFound
		}
		if err != nil {
			return err
		}
		if row.Status == string(billing.PSPImportFailed) {
			return apperr.Conflictf("the import failed: %s; create it again", deref(row.Error))
		}
		if busy(row.Status) || row.AsOf == nil || row.HistoryThrough == nil || row.HistoryThrough.Before(*row.AsOf) {
			return apperr.Conflictf("the import is %s; it lands once its pull finished", row.Status)
		}
		if err := superseded(ctx, q, row); err != nil {
			return err
		}
		if out, err = q.RequestPSPImportApply(ctx, gen.RequestPSPImportApplyParams{MerchantID: row.MerchantID, ID: row.ID, RequestedBy: requestedBy}); err != nil {
			return inFlight(err)
		}
		_, err = d.InsertRiverJob(ctx, JobArgs{MerchantID: row.MerchantID, ImportID: row.ID, Step: StepApply}, nil)
		return err
	})
	if err != nil {
		return nil, err
	}
	return im.view(ctx, out)
}

// stepStatus maps a job step to the in-progress import status it owns.
func stepStatus(step Step) (billing.PSPImportStatus, bool) {
	switch step {
	case StepPull, StepRelink:
		return billing.PSPImportPulling, true
	case StepApply:
		return billing.PSPImportApplying, true
	}
	return "", false
}

// Fail records why an import's job gave up, with the PermanentError's code
// when cause has one. The person who created the import reads it there. A
// failed import holds nothing: what it staged becomes orphans. A rescued job
// whose phase already settled leaves the import untouched.
func (im *Importer) Fail(ctx context.Context, id billing.PSPImportID, step Step, cause error) error {
	from, ok := stepStatus(step)
	if !ok {
		return nil
	}
	row, err := im.row(ctx, id)
	if errors.Is(err, ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	msg := strings.TrimSpace(cause.Error())
	if msg == "" {
		msg = "failed"
	}
	params := gen.FailPSPImportParams{MerchantID: row.MerchantID, ID: row.ID, FromStatus: string(from), Error: &msg}
	var permanent PermanentError
	if errors.As(cause, &permanent) && permanent.Code != "" {
		params.ErrorCode = new(string(permanent.Code))
	}
	return im.DB.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		d := im.DB.NewWithPgxTx(tx)
		failed, err := d.Gen(ctx).FailPSPImport(ctx, params)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		return im.handOff(ctx, d, failed)
	})
}

func (im *Importer) view(ctx context.Context, row gen.BillingImport) (*billing.PSPImport, error) {
	status := billing.PSPImportStatus(row.Status)
	appliedAt := row.AppliedAt
	if row.Kind == "book" && row.Status == "landed" {
		status = billing.PSPImportApplied
		appliedAt = row.AsOf
	}
	out := &billing.PSPImport{ID: billing.PSPImportID(row.ID), PSP: billing.PSPID(pspOf(row)), Rail: billing.Rail(railOf(row)),
		Status: status, HistorySince: row.HistorySince, HistoryThrough: row.HistoryThrough, PulledAt: row.AsOf, AppliedAt: appliedAt,
		Error: row.Error, CreatedAt: row.CreatedAt, UpdatedAt: row.UpdatedAt, Rules: []billing.PSPImportRule{}, Counts: []billing.PSPImportCount{}}
	if row.ErrorCode != nil {
		out.ErrorCode = new(billing.PSPImportErrorCode(*row.ErrorCode))
	}
	if len(row.Rules) > 0 {
		if err := json.Unmarshal(row.Rules, &out.Rules); err != nil {
			return nil, err
		}
	}
	counts, err := im.DB.Gen(ctx).CountPSPImportRecords(ctx, gen.CountPSPImportRecordsParams{MerchantID: row.MerchantID, ImportID: row.ID})
	if err != nil {
		return nil, err
	}
	for _, c := range counts {
		out.Counts = append(out.Counts, billing.PSPImportCount{Kind: billing.PSPImportRecordKind(c.Kind), Status: billing.PSPImportRecordStatus(c.State), Records: int(c.Records)})
	}
	return out, nil
}

// recordViews are records as the API shows them, manual prices by their ids.
func (im *Importer) recordViews(ctx context.Context, rows []gen.BillingImportRecord) ([]billing.PSPImportRecord, error) {
	var priced []uuid.UUID
	for _, r := range rows {
		if r.ManualPriceID != nil {
			priced = append(priced, *r.ManualPriceID)
		}
	}
	refs, err := db.PriceReferences(ctx, im.DB.Gen(ctx), priced)
	if err != nil {
		return nil, err
	}
	out := make([]billing.PSPImportRecord, 0, len(rows))
	for _, r := range rows {
		v := recordView(r)
		if r.ManualPriceID != nil {
			if ref, ok := refs[*r.ManualPriceID]; ok {
				v.ManualPrice = &ref
			}
		}
		out = append(out, v)
	}
	return out, nil
}

func recordView(r gen.BillingImportRecord) billing.PSPImportRecord {
	ref := refOf(r)
	if ref == "" {
		ref = r.SourceID
	}
	out := billing.PSPImportRecord{ID: billing.PSPImportRecordID(r.ID), Import: billing.PSPImportID(r.ImportID), Kind: billing.PSPImportRecordKind(r.Kind), Ref: ref,
		CustomerRef: r.CustomerRef, SubscriptionRef: r.SubscriptionRef, OccurredAt: r.OccurredAt, Status: billing.PSPImportRecordStatus(r.State),
		LinkedVia: r.LinkedVia, Reason: r.Reason, UpdatedAt: r.UpdatedAt, Facts: []billing.PSPImportFact{}}
	if r.CustomerID != nil {
		c := billing.CustomerID(*r.CustomerID)
		out.Customer = &c
	}
	var f facts
	_ = json.Unmarshal(r.Facts, &f)
	names := make([]string, 0, len(f))
	for name := range f {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		for _, v := range f[name] {
			out.Facts = append(out.Facts, billing.PSPImportFact{Name: name, Value: v})
		}
	}
	return out
}
