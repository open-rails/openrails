package pspimport

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/config"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/integrations/ccbill"
	"github.com/open-rails/openrails/internal/logx"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/merchants"
	"github.com/open-rails/openrails/internal/modules/catalog/providercatalog"
	"github.com/open-rails/openrails/internal/modules/payments/rails"
	"github.com/open-rails/openrails/internal/railresolve"
	"github.com/open-rails/openrails/internal/reconcile"
)

// sources are the rails an import reads, each building its read-only source.
var sources = map[string]func(ctx context.Context, im *Importer, mid billing.MerchantID, scope merchants.PSPScope) (source, error){
	"nmi": func(ctx context.Context, im *Importer, mid billing.MerchantID, scope merchants.PSPScope) (source, error) {
		if im.NMI == nil || im.Merchants == nil {
			return nil, errors.New("nmi clients are not wired")
		}
		client, err := im.NMI.Client(ctx, im.Merchants.Secrets(), mid, scope)
		if err != nil {
			return nil, err
		}
		client.ReadOnly = true
		return &nmiSource{client: client, now: im.now}, nil
	},
	"stripe": func(ctx context.Context, im *Importer, mid billing.MerchantID, scope merchants.PSPScope) (source, error) {
		key, err := im.secret(ctx, mid, scope, "secret_key")
		if err != nil {
			return nil, err
		}
		fetcher := reconcile.NewStripeFetcher(key)
		fetcher.HTTPClient = im.Stripe.ReadOnlyClient(30 * time.Second)
		return &stripeSource{fetcher: fetcher}, nil
	},
	"ccbill": func(ctx context.Context, im *Importer, mid billing.MerchantID, scope merchants.PSPScope) (source, error) {
		acc, sub, ok := strings.Cut(strings.TrimSpace(scope.AccountID), "-")
		if !ok || acc == "" || sub == "" {
			return nil, notReadable(fmt.Errorf("CCBill account %q is not clientAccnum-clientSubacc", scope.AccountID))
		}
		username, err := im.secret(ctx, mid, scope, "datalink_username")
		if err != nil {
			return nil, err
		}
		password, err := im.secret(ctx, mid, scope, "datalink_password")
		if err != nil {
			return nil, err
		}
		dl := ccbill.NewDataLinkClient(im.Log, &config.CCBillConfig{ClientAccNum: acc, ClientSubAcc: sub, DataLinkUsername: username, DataLinkPassword: password,
			Sandbox: scope.Environment == config.EnvironmentSandbox})
		dl.ReadOnly, dl.Pacing = true, im.DataLinkPacing
		if im.CCBillDataLinkURL != "" {
			dl.BaseURL, dl.LoopbackFixture = im.CCBillDataLinkURL, true
		}
		if im.WireDataLink != nil {
			im.WireDataLink(dl)
		}
		return &ccbillSource{dl: dl}, nil
	},
}

// secret reads one of the PSP's credentials. One the configuration does not
// declare, or declares empty, is merchants.ErrSecretNotFound.
func (im *Importer) secret(ctx context.Context, mid billing.MerchantID, scope merchants.PSPScope, name string) (string, error) {
	if im.Merchants == nil {
		return "", errors.New("merchant configuration is not wired")
	}
	ref, err := scope.SecretRef(name)
	if err != nil {
		return "", err
	}
	sec, err := merchants.ReadSecretRef(ctx, im.Merchants.Secrets(), mid, ref)
	if err != nil {
		return "", fmt.Errorf("secret %s: %w", name, err)
	}
	if strings.TrimSpace(sec.Value) == "" {
		return "", fmt.Errorf("secret %s is empty: %w", name, merchants.ErrSecretNotFound)
	}
	return strings.TrimSpace(sec.Value), nil
}

// clientError classifies a failure to build a PSP's read client: a credential
// the configuration does not hold cannot be read by retrying; anything else
// (the secret store unreachable) can.
func clientError(scope merchants.PSPScope, err error) error {
	var permanent PermanentError
	switch {
	case errors.As(err, &permanent):
		return err
	case errors.Is(err, merchants.ErrSecretNotFound) || errors.Is(err, railresolve.ErrRailNotArmed):
		return notReadable(fmt.Errorf("PSP %s is not readable: %w", scope.Key, err))
	}
	return fmt.Errorf("PSP %s credentials: %w", scope.Key, err)
}

// historyWindow bounds one transaction read and its commit.
const historyWindow = 30 * 24 * time.Hour

// maxHistoryYears is how far back an import reads history: a history start
// is window after window of provider reads on the queue every merchant
// shares, so an older one is refused, and a provider record dated earlier
// starts the history at the limit.
const maxHistoryYears = 10

// historyFloor is the oldest history start an import at now reads.
func historyFloor(now time.Time) time.Time { return now.AddDate(-maxHistoryYears, 0, 0) }

// stageBatch bounds one staging write.
const stageBatch = 500

// Pull reads the import's PSP: what OpenRails holds of it (the basis), its
// roster and the plans and prices its provider prices bind once, then its transaction history window by window,
// each committed with how far it reached, so a retried job resumes. It then
// links what it staged; it lands nothing. A relink reads nothing: it links
// what the pull read. A provider refusing the credentials is
// permanent, ErrCredentialsRejected; so is a PSP or credential the
// configuration no longer declares.
func (im *Importer) Pull(ctx context.Context, id billing.PSPImportID, relink bool) error {
	row, err := im.row(ctx, id)
	if err != nil || row.Status != string(billing.PSPImportPulling) {
		return err
	}
	mid := billing.MerchantID(row.MerchantID)
	scope, found, err := im.Merchants.PSPScopeByID(ctx, mid, pspOf(row))
	if err != nil {
		return err
	}
	if !found {
		return notReadable(errors.New("the import's PSP is no longer declared"))
	}
	err = im.pull(ctx, row, scope, relink)
	if err == nil || !rejected(err) {
		return err
	}
	return PermanentError{Err: fmt.Errorf("%w: %w", ErrCredentialsRejected, err), Code: billing.PSPImportCredentialsRejected}
}

func (im *Importer) pull(ctx context.Context, row gen.BillingImport, scope merchants.PSPScope, relink bool) error {
	mid := billing.MerchantID(row.MerchantID)
	var src source
	// A read that finished (a relink) reads the provider no more.
	if row.AsOf == nil || row.HistoryThrough == nil || row.HistoryThrough.Before(*row.AsOf) {
		build, ok := sources[scope.Rail]
		if !ok {
			return notReadable(fmt.Errorf("%s has no import", scope.Rail))
		}
		var err error
		if src, err = build(ctx, im, mid, scope); err != nil {
			return clientError(scope, err)
		}
	}
	q := im.DB.Gen(ctx)
	if row.AsOf == nil {
		observed := im.now()
		recs, err := src.roster(ctx)
		if err != nil {
			return err
		}
		// A roster the breaker refuses records nothing; an empty one reads
		// no bound object: wrong credentials read another account, where
		// each is gone.
		plausible, err := im.plausibleRoster(ctx, row, scope, recs)
		if err != nil {
			return err
		}
		if err := im.stage(ctx, row, recs); err != nil {
			return err
		}
		if plausible {
			if err := im.refreshBound(ctx, scope); err != nil {
				return err
			}
		}
		since := row.HistorySince
		if since == nil {
			since = &observed
			for _, r := range recs {
				if !r.occurredAt.IsZero() && r.occurredAt.Before(*since) {
					t := r.occurredAt
					since = &t
				}
			}
			if floor := historyFloor(observed); since.Before(floor) {
				since = &floor
			}
		}
		if err := q.SetPSPImportRoster(ctx, gen.SetPSPImportRosterParams{MerchantID: row.MerchantID, ID: row.ID, PulledAt: observed, HistorySince: since}); err != nil {
			return err
		}
		row.AsOf, row.HistoryThrough = &observed, since
	}
	attrib, err := im.attribution(ctx, row)
	if err != nil {
		return err
	}
	window := historyWindow
	if w, ok := src.(interface{ window() time.Duration }); ok {
		window = w.window()
	}
	for through := *row.HistoryThrough; through.Before(*row.AsOf); {
		until := through.Add(window)
		if until.After(*row.AsOf) {
			until = *row.AsOf
		}
		recs, err := src.history(ctx, through, until, !until.Before(*row.AsOf))
		if err != nil {
			return err
		}
		for i := range recs {
			attrib.place(&recs[i])
		}
		if err := im.stage(ctx, row, recs); err != nil {
			return err
		}
		im.recordDisputes(ctx, src, scope, through, until)
		if err := q.SetPSPImportHistoryThrough(ctx, gen.SetPSPImportHistoryThroughParams{MerchantID: row.MerchantID, ID: row.ID, HistoryThrough: until}); err != nil {
			return err
		}
		through = until
	}
	if err := im.link(ctx, row); err != nil {
		return err
	}
	_, err = q.SetPSPImportStatus(ctx, gen.SetPSPImportStatusParams{MerchantID: row.MerchantID, ID: row.ID, Status: string(billing.PSPImportPulled)})
	return err
}

// disputeSource is a source that reads the PSP's disputes: each case, and the
// chargebacks among them as transactions of the subscriptions they charge
// back.
type disputeSource interface {
	disputes(ctx context.Context, since, until time.Time) ([]json.RawMessage, []reconcile.RemoteTransaction, error)
}

// recordDisputes records the disputes filed in [since, until] as their
// webhooks would have: a case whose webhook was missed is the pull's. A
// failure is the next pull's to record.
func (im *Importer) recordDisputes(ctx context.Context, src source, scope merchants.PSPScope, since, until time.Time) {
	read, ok := src.(disputeSource)
	if !ok || im.Disputes == nil {
		return
	}
	cases, _, err := read.disputes(ctx, since, until)
	if err == nil && len(cases) > 0 {
		err = im.Disputes.RecordPulledDisputes(ctx, scope.ID, reconcile.Provider(scope.Rail), cases)
	}
	if err != nil {
		im.Log.WarnContext(ctx, "psp import: recording pulled disputes failed; the next pull records them", logx.Err(err), "psp_id", scope.ID)
	}
}

// refreshBound reads each plan or price a provider price of the PSP binds
// and flags its binding with what it saw.
func (im *Importer) refreshBound(ctx context.Context, scope merchants.PSPScope) error {
	if im.Catalogs == nil {
		return Permanent(errors.New("the provider catalog is not wired"))
	}
	reader, err := im.Catalogs.Reader(ctx, scope)
	if errors.Is(err, providercatalog.ErrNoCatalog) {
		return nil
	}
	if err != nil {
		return clientError(scope, err)
	}
	return im.Catalogs.Refresh(ctx, reader, scope)
}

// attribution indexes the import's staged subscriptions.
func (im *Importer) attribution(ctx context.Context, row gen.BillingImport) (*attribution, error) {
	out := newAttribution()
	err := im.eachRecord(ctx, row, billing.PSPImportSubscription, func(r gen.BillingImportRecord) error {
		var f facts
		if err := json.Unmarshal(r.Facts, &f); err != nil {
			return err
		}
		var started time.Time
		if r.OccurredAt != nil {
			started = *r.OccurredAt
		}
		out.addSubscription(refOf(r), deref(r.CustomerRef), f, started)
		return nil
	})
	return out, err
}

// eachRecord walks one kind of the import's records in id order.
func (im *Importer) eachRecord(ctx context.Context, row gen.BillingImport, kind billing.PSPImportRecordKind, fn func(gen.BillingImportRecord) error) error {
	after := uuid.Nil
	for {
		page, err := im.DB.Gen(ctx).ListPSPImportRecordsByKind(ctx, gen.ListPSPImportRecordsByKindParams{MerchantID: row.MerchantID, ImportID: row.ID, Kind: string(kind), AfterID: after, RowLimit: stageBatch})
		if err != nil {
			return err
		}
		for _, r := range page {
			if err := fn(r); err != nil {
				return err
			}
		}
		if len(page) < stageBatch {
			return nil
		}
		after = page[len(page)-1].ID
	}
}

// stage upserts what a source read; merged records fill in after the rest.
func (im *Importer) stage(ctx context.Context, row gen.BillingImport, recs []staged) error {
	whole, partial := make([]staged, 0, len(recs)), []staged(nil)
	for _, r := range recs {
		if r.merge {
			partial = append(partial, r)
		} else {
			whole = append(whole, r)
		}
	}
	rail := railOf(row)
	// A fresh roster can report one CCBill subscription under alternate spellings.
	// Keep the newest complete observation, with a stable spelling to break ties.
	slices.SortStableFunc(whole, func(a, b staged) int {
		if c := strings.Compare(stageRecordKey(rail, string(a.kind), a.ref), stageRecordKey(rail, string(b.kind), b.ref)); c != 0 {
			return c
		}
		if c := b.occurredAt.Compare(a.occurredAt); c != 0 {
			return c
		}
		return strings.Compare(a.ref, b.ref)
	})
	whole = slices.CompactFunc(whole, func(a, b staged) bool {
		return stageRecordKey(rail, string(a.kind), a.ref) == stageRecordKey(rail, string(b.kind), b.ref)
	})
	if err := im.stageBatches(ctx, row, whole, false); err != nil {
		return err
	}
	return im.stageBatches(ctx, row, partial, true)
}

func (im *Importer) stageBatches(ctx context.Context, row gen.BillingImport, recs []staged, merge bool) error {
	for start := 0; start < len(recs); start += stageBatch {
		chunk := recs[start:min(start+stageBatch, len(recs))]
		p := gen.UpsertPSPImportRecordsParams{MerchantID: row.MerchantID, ImportID: row.ID, PspID: pspOf(row)}
		for _, r := range chunk {
			if r.ref == "" {
				continue
			}
			f, err := json.Marshal(r.facts)
			if err != nil {
				return err
			}
			d, err := json.Marshal(r.data)
			if err != nil {
				return err
			}
			p.Kinds, p.Refs = append(p.Kinds, string(r.kind)), append(p.Refs, r.ref)
			p.CustomerRefs, p.SubscriptionRefs = append(p.CustomerRefs, r.customerRef), append(p.SubscriptionRefs, r.subscriptionRef)
			p.OccurredAts, p.Facts, p.Data = append(p.OccurredAts, r.occurredAt.UTC()), append(p.Facts, f), append(p.Data, d)
		}
		if len(p.Refs) == 0 {
			continue
		}
		var err error
		if merge {
			err = im.mergeRecords(ctx, railOf(row), gen.MergePSPImportRecordsParams(p))
		} else {
			err = im.DB.Gen(ctx).UpsertPSPImportRecords(ctx, p)
		}
		if err != nil {
			return fmt.Errorf("stage records: %w", err)
		}
	}
	return nil
}

func stageRecordKey(rail, kind, ref string) string {
	if kind == string(billing.PSPImportSubscription) {
		ref = rails.SubscriptionKey(rail, ref)
	}
	return kind + "\x1f" + ref
}

// mergeRecords merges partial reads one at a time where a batch names a
// record twice: one INSERT cannot touch a row twice.
func (im *Importer) mergeRecords(ctx context.Context, rail string, p gen.MergePSPImportRecordsParams) error {
	for from := 0; from < len(p.Refs); {
		seen, to := map[string]bool{}, from
		for ; to < len(p.Refs); to++ {
			key := stageRecordKey(rail, p.Kinds[to], p.Refs[to])
			if seen[key] {
				break
			}
			seen[key] = true
		}
		batch := gen.MergePSPImportRecordsParams{MerchantID: p.MerchantID, ImportID: p.ImportID, PspID: p.PspID, Kinds: p.Kinds[from:to], Refs: p.Refs[from:to],
			CustomerRefs: p.CustomerRefs[from:to], SubscriptionRefs: p.SubscriptionRefs[from:to], OccurredAts: p.OccurredAts[from:to],
			Facts: p.Facts[from:to], Data: p.Data[from:to]}
		if err := im.DB.Gen(ctx).MergePSPImportRecords(ctx, batch); err != nil {
			return err
		}
		from = to
	}
	return nil
}

// PermanentError is a job failure retrying cannot fix. Code names one only a
// change to the PSP's configuration fixes.
type PermanentError struct {
	Err  error
	Code billing.PSPImportErrorCode
}

func (e PermanentError) Error() string { return e.Err.Error() }
func (e PermanentError) Unwrap() error { return e.Err }

// Permanent marks err as one a retry cannot fix.
func Permanent(err error) error { return PermanentError{Err: err} }

// notReadable is a PSP the configuration gives no way to read: gone, on a
// rail without an import, or missing a credential.
func notReadable(err error) error {
	return PermanentError{Err: err, Code: billing.PSPImportNotReadable}
}

// Run runs one step of the import in ctx's merchant scope.
func (im *Importer) Run(ctx context.Context, mid billing.MerchantID, id billing.PSPImportID, step Step) error {
	return im.DB.RunInMerchantScope(ctx, mid, "psp import "+string(step), func(ctx context.Context) error {
		if _, err := merchant.Require(ctx); err != nil {
			return err
		}
		switch step {
		case StepPull:
			return im.Pull(ctx, id, false)
		case StepRelink:
			return im.Pull(ctx, id, true)
		case StepApply:
			return im.Apply(ctx, id)
		}
		return Permanent(fmt.Errorf("unknown step %q", step))
	})
}

func deref(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}

// refOf is a staged record's provider ref.
func refOf(r gen.BillingImportRecord) string { return deref(r.ProviderRef) }

// pspOf is a roster import's PSP.
func pspOf(row gen.BillingImport) uuid.UUID {
	if row.PspID == nil {
		return uuid.Nil
	}
	return *row.PspID
}

// railOf is a roster import's rail.
func railOf(row gen.BillingImport) string { return deref(row.Rail) }

// plausibleRoster is whether a pull's roster may prove absence: it lists a
// subscription and, from NMI, is not implausibly small against the local live
// book. One the breaker refuses fails the import before anything is recorded.
func (im *Importer) plausibleRoster(ctx context.Context, row gen.BillingImport, scope merchants.PSPScope, recs []staged) (bool, error) {
	roster := 0
	for _, r := range recs {
		if r.kind == billing.PSPImportSubscription {
			roster++
		}
	}
	if roster == 0 || reconcile.Provider(scope.Rail) != reconcile.ProviderNMI {
		return roster > 0, nil
	}
	live, err := im.DB.Gen(ctx).CountLiveLinkedSubscriptionsForPSP(ctx, gen.CountLiveLinkedSubscriptionsForPSPParams{MerchantID: row.MerchantID, PspID: pspOf(row)})
	if err != nil {
		return false, err
	}
	if tripped, reason := (reconcile.RosterBreaker{}).Implausible(reconcile.ProviderNMI, roster, int(live)); tripped {
		return false, PermanentError{Err: errors.New(reason), Code: billing.PSPImportRosterImplausible}
	}
	return true, nil
}
