package billingimport

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jonboulle/clockwork"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/blocks"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/failpoint"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/modules/entitlements"
	"github.com/open-rails/openrails/internal/modules/mrrhistory"
	"github.com/open-rails/openrails/internal/modules/payments"
	"github.com/open-rails/openrails/internal/rails"
	"github.com/open-rails/openrails/internal/reconcile"
	"github.com/open-rails/openrails/internal/shared/apperr"
	"github.com/open-rails/openrails/internal/shared/timeutil"
	"github.com/open-rails/openrails/internal/shared/uuidutil"
	"github.com/open-rails/openrails/internal/subscriptionlog"
)

// The book's vocabulary is the shared Client wire (billing.DeclaredBilling).
type (
	DeclaredCustomer      = billing.DeclaredCustomer
	PSPRef                = billing.PSPRef
	DeclaredPaymentMethod = billing.DeclaredPaymentMethod
	DeclaredPSPCustomer   = billing.DeclaredPSPCustomer
	DeclaredSubscription  = billing.DeclaredSubscription
	DeclaredAdminGrant    = billing.DeclaredAdminGrant
	DeclaredPurchase      = billing.DeclaredPurchase
	DeclaredBilling       = billing.DeclaredBilling
	Result                = billing.BillingImportResult
)

// Options borrows the runtime database; Import never opens or closes
// resources. MerchantID is already resolved: imports never interpret a public
// name.
type Options struct {
	DB         *db.DB
	Rails      *rails.Registry
	MerchantID billing.MerchantID
	Book       DeclaredBilling
	Clock      clockwork.Clock
	// Import is the roster run this book lands for; zero lands it as the
	// merchant's book.
	Import uuid.UUID
	// Preview returns the landing's outcomes and rolls back the transaction.
	Preview bool
}

var errPreviewComplete = errors.New("book import preview complete")

// Record kinds a book writes.
const (
	recordPaymentMethod = "payment_method"
	recordSubscription  = "subscription"
	recordGrant         = "grant"
	recordPurchase      = "purchase"
)

// Record states a book writes.
const (
	stateLanded           = "landed"
	stateAwaitingSchedule = "awaiting_schedule"
	stateAwaitingRead     = "awaiting_read"
	stateUnresolved       = "unresolved"
	stateRead             = "read"
	stateConflict         = "conflict"
	stateBlocked          = "blocked"
	// stateEnded is a comp a book ended: declared again, it is granted again.
	stateEnded = "ended"
)

// Import lands one book in one merchant-scoped transaction, keyed by its
// source ids and a subscription by its provider id: what is new is created,
// what the book owns is filled in, and a fact a read of the provider or a
// newer declaration established is never changed. It writes no money, no
// provider intent and cancels nothing. A refused row is an ordinary outcome;
// an infrastructure failure rolls the book back.
func Import(ctx context.Context, logger *slog.Logger, opts Options) (Result, error) {
	res := Result{Imported: []string{}, Updated: []string{}, Skipped: []string{}, Blocked: []string{}, Reasons: map[string]string{}}
	if ctx == nil {
		ctx = context.Background()
	}
	if opts.Book.AsOf.IsZero() {
		return res, apperr.Invalidf("import billing: as_of is required")
	}
	for i, c := range opts.Book.Customers {
		if c.CreatedAt != nil && c.CreatedAt.After(opts.Book.AsOf) {
			return res, apperr.Invalidf("import billing: customers[%d].created_at is after as_of", i)
		}
		if k := c.Contact; k != nil && (len(strings.TrimSpace(k.Email)) > 320 || len(strings.TrimSpace(k.Username)) > 256 || len(strings.TrimSpace(k.Name)) > 256) {
			return res, apperr.Invalidf("import billing: customers[%d].contact is too long (email 320 bytes, username and name 256)", i)
		}
	}
	if err := rejectDeclaredPANs(opts.Book); err != nil {
		return res, err
	}
	database := opts.DB
	if database == nil {
		return res, fmt.Errorf("billing import requires the runtime database")
	}
	merchantID := opts.MerchantID
	if err := database.RequireMerchantID(ctx, merchantID); err != nil {
		return res, err
	}
	ctx = merchant.WithID(ctx, merchantID)
	book := opts.Book
	err := database.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		res = Result{Imported: []string{}, Updated: []string{}, Skipped: []string{}, Blocked: []string{}, Reasons: map[string]string{}}
		txdb := database.NewWithPgxTx(tx)
		q := txdb.Gen(ctx)
		if err := q.LockMerchantImports(ctx, merchantID.UUID()); err != nil {
			return err
		}
		run := opts.Import
		if run == uuid.Nil {
			row, err := q.EnsureBookImport(ctx, gen.EnsureBookImportParams{MerchantID: merchantID.UUID(), AsOf: book.AsOf.UTC()})
			if err != nil {
				return fmt.Errorf("record the import: %w", err)
			}
			run = row.ID
		}
		psps, err := newPSPResolver(ctx, q, merchantID.UUID(), book.DefaultPSP)
		if err != nil {
			return err
		}
		clock := timeutil.FirstClock(opts.Clock)
		l := &landing{db: txdb, tx: tx, q: q, rails: opts.Rails, log: logger, merchant: merchantID.UUID(), run: run, book: book, psps: psps,
			now: clock.Now(), res: &res, bookImport: opts.Import == uuid.Nil}
		if err := l.land(ctx); err != nil {
			return err
		}
		// Only what this book created, ended or contradicts is read again;
		// each PSP read is stale from the book's as_of until it is.
		read, err := reconcile.QueueImportReads(ctx, txdb, opts.Rails, merchantID.UUID(), l.reads, l.now)
		if err != nil {
			return fmt.Errorf("queue the book's provider reads: %w", err)
		}
		if err := reconcile.OpenImportedEpisodes(ctx, txdb, merchantID.UUID(), read, book.AsOf); err != nil {
			return fmt.Errorf("open the book's PSP episodes: %w", err)
		}
		if err := reconcile.RefreshImportReads(ctx, q, merchantID.UUID(), []uuid.UUID{run}); err != nil {
			return fmt.Errorf("count the book's waiting reads: %w", err)
		}
		if opts.Preview {
			return errPreviewComplete
		}
		return failpoint.Hit(ctx, failpoint.Site{Point: failpoint.BeforeComplete, Kind: FailpointKind})
	})
	if err != nil && !errors.Is(err, errPreviewComplete) {
		return res, err
	}
	if !opts.Preview {
		refreshStatistics(ctx, logger, database, len(res.Imported)+len(res.Updated))
		// A response lost after the commit: the book's replay is what recovers.
		if err := failpoint.Hit(ctx, failpoint.Site{Point: failpoint.Committed, Kind: FailpointKind}); err != nil {
			return res, err
		}
	}
	for _, list := range [][]string{res.Imported, res.Updated, res.Skipped, res.Blocked} {
		sort.Strings(list)
	}
	return res, nil
}

// FailpointKind names the import at its failpoints.
const FailpointKind = "billing_import"

// landing is one book landing in its transaction.
type landing struct {
	db         *db.DB
	tx         pgx.Tx
	q          *gen.Queries
	rails      *rails.Registry
	log        *slog.Logger
	merchant   uuid.UUID
	run        uuid.UUID
	book       DeclaredBilling
	psps       *pspResolver
	now        time.Time
	res        *Result
	bookImport bool
	records    []outcome
	// reads are the subscriptions whose provider a read should settle.
	reads []uuid.UUID
	// mrrIDs are the unread, priced, dated subscriptions touched by this book
	// whose imported MRR history should be restated at the book's as_of.
	mrrIDs []uuid.UUID
	// mrrNowIDs are already provider-read subscriptions whose missing price was
	// filled by this book; their MRR history is restated at l.now.
	mrrNowIDs []uuid.UUID
	// unresolved is why a read could not settle a held row, by source id.
	unresolved map[string]string
	// conflicts are the rows the book ends while a read holds them live,
	// each a record of its PSP's conflict finding.
	conflicts []importConflict
}

// outcome is one source id's record in this run.
type outcome struct {
	kind, source, providerRef, state, reason, pendingEnd string
	psp, customer, object                                uuid.UUID
	// recordSource is the account-scoped provider identity of an exact subscription.
	recordSource    string
	observedAt      *time.Time
	firstActiveAsOf *time.Time
}

// reason is a result reason: its stable code, then what happened.
func reason(code billing.ImportReason, detail string) string { return string(code) + ": " + detail }

func (l *landing) land(ctx context.Context) error {
	customerIDs, err := l.customers(ctx)
	if err != nil {
		return err
	}
	// Acquire per-customer locks in deterministic sorted UUID order before
	// locking or mutating subscriptions, MRR history, or derived access so
	// concurrent checkouts/webhooks/reconcilers never deadlock (40P01) on
	// customers <-> subscriptions.
	if err := l.lockCustomers(ctx, customerIDs); err != nil {
		return err
	}
	if err := l.contacts(ctx); err != nil {
		return err
	}
	if err := l.paymentMethods(ctx); err != nil {
		return err
	}
	if err := l.pspCustomers(ctx); err != nil {
		return err
	}
	subCtx, flushMRR := mrrhistory.WithDeferredRebuild(ctx)
	if err := l.subscriptions(subCtx); err != nil {
		return err
	}
	if err := flushMRR(ctx, l.q, l.merchant); err != nil {
		return fmt.Errorf("rebuild the book's MRR projection: %w", err)
	}
	if len(l.mrrIDs) > 0 {
		restateAt := l.book.AsOf
		if l.now.Before(restateAt) {
			restateAt = l.now
		}
		if err := mrrhistory.RebuildSubscriptionsMRR(ctx, l.q, l.merchant, l.mrrIDs, restateAt); err != nil {
			return fmt.Errorf("rebuild the book's MRR history: %w", err)
		}
	}
	if len(l.mrrNowIDs) > 0 {
		if err := mrrhistory.RebuildSubscriptionsMRR(ctx, l.q, l.merchant, l.mrrNowIDs, l.now); err != nil {
			return fmt.Errorf("rebuild the book's provider-read MRR history: %w", err)
		}
	}
	if err := l.grants(ctx); err != nil {
		return err
	}
	if err := l.purchases(ctx); err != nil {
		return err
	}
	// Access the book gave may outlast what a renewal notice says.
	if err := entitlements.ResolveOutlastedRenewals(ctx, l.q, l.merchant, customerIDs, l.now); err != nil {
		return fmt.Errorf("resolve outlasted renewal notices: %w", err)
	}
	if err := l.writeRecords(ctx); err != nil {
		return err
	}
	if err := l.dateCustomers(ctx); err != nil {
		return err
	}
	for _, c := range l.conflicts {
		if err := reconcile.ImportConflict(ctx, l.q, l.merchant, c.psp, c.subscription, reason(billing.ImportReasonLiveAtProvider, liveAtProviderDetail)); err != nil {
			return err
		}
	}
	return nil
}

// contacts keeps who each customer is as the book says, dated its as_of; a
// customer the book lists twice keeps its last contact. A username another
// customer holds, here or earlier in the book, is left out and reported
// under the customer's id. Only the built-in notifier keeps contacts: a
// customer whose notices a publishing destination takes keeps none.
func (l *landing) contacts(ctx context.Context) error {
	type contact struct {
		CustomerID  uuid.UUID `json:"customer_id"`
		Email       *string   `json:"email"`
		DisplayName *string   `json:"display_name"`
		UserName    *string   `json:"user_name"`
	}
	var rows []contact
	at := map[uuid.UUID]int{}
	names := map[string]uuid.UUID{}
	for _, c := range l.book.Customers {
		k := c.Contact
		if k == nil || c.Customer.IsZero() {
			continue
		}
		row := contact{CustomerID: c.Customer.UUID(), Email: nilIfEmpty(strings.TrimSpace(k.Email)),
			DisplayName: nilIfEmpty(strings.TrimSpace(k.Name)), UserName: nilIfEmpty(strings.TrimSpace(k.Username))}
		if row.UserName != nil {
			key := strings.ToLower(*row.UserName)
			if holder, ok := names[key]; ok && holder != row.CustomerID {
				l.res.Reasons[c.Customer.String()] = reason(billing.ImportReasonUsernameTaken, "another customer in the book has its username")
				row.UserName = nil
			} else {
				names[key] = row.CustomerID
			}
		}
		if row.Email == nil && row.DisplayName == nil && row.UserName == nil {
			continue
		}
		if i, ok := at[row.CustomerID]; ok {
			rows[i] = row
			continue
		}
		at[row.CustomerID] = len(rows)
		rows = append(rows, row)
	}
	if len(rows) == 0 {
		return nil
	}
	ids := make([]uuid.UUID, len(rows))
	for i, row := range rows {
		ids[i] = row.CustomerID
	}
	published, err := l.published(ctx, ids)
	if err != nil {
		return err
	}
	rows = slices.DeleteFunc(rows, func(row contact) bool { return published[row.CustomerID] })
	if len(rows) == 0 {
		return nil
	}
	body, err := json.Marshal(rows)
	if err != nil {
		return err
	}
	taken, err := l.q.LandBookContacts(ctx, gen.LandBookContactsParams{Rows: body, MerchantID: l.merchant, AsOf: l.book.AsOf.UTC()})
	if err != nil {
		return fmt.Errorf("keep the book's contacts: %w", err)
	}
	for _, id := range taken {
		if id == nil {
			continue
		}
		l.res.Reasons[billing.CustomerID(*id).String()] = reason(billing.ImportReasonUsernameTaken, "another of the merchant's customers holds its username")
	}
	return nil
}

// published are the customers among ids whose notices a publishing
// destination takes (db.NoticeDestinations): the built-in notifier keeps no
// contact for them.
func (l *landing) published(ctx context.Context, ids []uuid.UUID) (map[uuid.UUID]bool, error) {
	out := map[uuid.UUID]bool{}
	destinations := db.NoticeDestinationsOf(l.q)
	if destinations == nil {
		return out, nil
	}
	customers, err := l.q.ListCustomersByIDs(ctx, gen.ListCustomersByIDsParams{MerchantID: l.merchant, Ids: ids})
	if err != nil {
		return nil, err
	}
	publishes := map[string]bool{}
	for _, c := range customers {
		issuer := ""
		if c.Issuer != nil {
			issuer = *c.Issuer
		}
		p, seen := publishes[issuer]
		if !seen {
			if p, err = destinations.PublishesEndpoint(ctx, billing.MerchantID(l.merchant), issuer); err != nil {
				return nil, err
			}
			publishes[issuer] = p
		}
		out[c.ID] = p
	}
	return out, nil
}

// dateCustomers dates each customer the book dates, once what the book
// landed of them is recorded: its creation never follows its first record.
func (l *landing) dateCustomers(ctx context.Context) error {
	type dated struct {
		ID        uuid.UUID `json:"id"`
		CreatedAt time.Time `json:"created_at"`
	}
	var rows []dated
	for _, c := range l.book.Customers {
		if c.CreatedAt != nil && !c.Customer.IsZero() {
			rows = append(rows, dated{ID: c.Customer.UUID(), CreatedAt: c.CreatedAt.UTC()})
		}
	}
	if len(rows) == 0 {
		return nil
	}
	body, err := json.Marshal(rows)
	if err != nil {
		return err
	}
	if err := l.q.DateCustomers(ctx, gen.DateCustomersParams{MerchantID: l.merchant, Rows: body}); err != nil {
		return fmt.Errorf("date the book's customers: %w", err)
	}
	return nil
}

// result files source under its outcome and its record.
func (l *landing) imported(o outcome) {
	l.res.Imported = append(l.res.Imported, o.source)
	l.records = append(l.records, o)
}

func (l *landing) updated(o outcome) {
	l.res.Updated = append(l.res.Updated, o.source)
	if o.reason != "" {
		l.res.Reasons[o.source] = o.reason
	}
	l.records = append(l.records, o)
}

func (l *landing) skipped(o outcome) {
	l.res.Skipped = append(l.res.Skipped, o.source)
	if o.reason != "" {
		l.res.Reasons[o.source] = o.reason
	}
	l.records = append(l.records, o)
}

// blocked refuses one row; its record keeps what an earlier run landed.
func (l *landing) blocked(kind, source string, code billing.ImportReason, detail string) {
	why := reason(code, detail)
	l.res.Blocked = append(l.res.Blocked, source)
	l.res.Reasons[source] = why
	l.records = append(l.records, outcome{kind: kind, source: source, state: stateBlocked, reason: why})
}

// writeRecords records every source id's outcome under this run, and counts it.
func (l *landing) writeRecords(ctx context.Context) error {
	if len(l.records) > 0 {
		p := gen.UpsertImportOutcomesParams{MerchantID: l.merchant, ImportID: l.run, Book: l.bookImport}
		indices := make(map[[2]string]int, len(l.records))
		records := make([]outcome, 0, len(l.records))
		for _, o := range l.records {
			if o.recordSource == "" {
				o.recordSource = o.source
			}
			key := [2]string{o.kind, o.recordSource}
			if i, exists := indices[key]; exists {
				if records[i].state == stateBlocked && o.state != stateBlocked {
					records[i] = o
				}
				continue
			}
			indices[key] = len(records)
			records = append(records, o)
		}
		for _, o := range records {
			p.Kinds, p.SourceIds, p.PspIds, p.ProviderRefs = append(p.Kinds, o.kind), append(p.SourceIds, o.recordSource), append(p.PspIds, o.psp), append(p.ProviderRefs, o.providerRef)
			p.CustomerIds, p.ObjectIds, p.States, p.Reasons = append(p.CustomerIds, o.customer), append(p.ObjectIds, o.object), append(p.States, o.state), append(p.Reasons, o.reason)
			p.PendingEnds = append(p.PendingEnds, o.pendingEnd)
			var observed string
			if o.observedAt != nil {
				observed = o.observedAt.UTC().Truncate(time.Microsecond).Format(time.RFC3339Nano)
			}
			p.ObservedAts = append(p.ObservedAts, observed)
			var firstActive string
			if o.firstActiveAsOf != nil {
				firstActive = o.firstActiveAsOf.UTC().Truncate(time.Microsecond).Format(time.RFC3339Nano)
			}
			p.FirstActiveAsOfs = append(p.FirstActiveAsOfs, firstActive)
		}
		if err := l.q.UpsertImportOutcomes(ctx, p); err != nil {
			return fmt.Errorf("record the import's outcomes: %w", err)
		}
		var subIDs []uuid.UUID
		seenSub := make(map[uuid.UUID]struct{})
		for _, o := range records {
			if o.kind == recordSubscription && o.object != uuid.Nil {
				if _, ok := seenSub[o.object]; !ok {
					seenSub[o.object] = struct{}{}
					subIDs = append(subIDs, o.object)
				}
			}
		}
		if len(subIDs) > 0 {
			if err := subscriptionlog.SyncBookAccess(ctx, l.q, l.merchant, subIDs); err != nil {
				return fmt.Errorf("materialize book access projection: %w", err)
			}
		}
	}
	return l.q.AddImportCounts(ctx, gen.AddImportCountsParams{MerchantID: l.merchant, ID: l.run,
		Imported: int32(len(l.res.Imported)), Updated: int32(len(l.res.Updated)), Skipped: int32(len(l.res.Skipped)), Blocked: int32(len(l.res.Blocked))}) // #nosec G115 -- bounded by the request body
}

// customers ensures a row for every customer the book names, in one write, and
// returns their deduplicated IDs in deterministic sorted UUID order.
func (l *landing) customers(ctx context.Context) ([]uuid.UUID, error) {
	seen := map[uuid.UUID]bool{}
	var ids []uuid.UUID
	add := func(c billing.CustomerID) {
		if !c.IsZero() && !seen[c.UUID()] {
			seen[c.UUID()] = true
			ids = append(ids, c.UUID())
		}
	}
	for _, c := range l.book.Customers {
		add(c.Customer)
	}
	for _, m := range l.book.PaymentMethods {
		add(m.Customer)
	}
	for _, c := range l.book.PSPCustomers {
		add(c.Customer)
	}
	for _, s := range l.book.Subscriptions {
		add(s.Customer)
	}
	for _, g := range l.book.AdminGrants {
		add(g.Customer)
	}
	for _, p := range l.book.Purchases {
		add(p.Customer)
	}
	if len(ids) == 0 {
		return nil, nil
	}
	slices.SortFunc(ids, func(a, b uuid.UUID) int { return strings.Compare(a.String(), b.String()) })
	if err := db.EnsureCustomerRowsQ(ctx, l.q, l.merchant, ids); err != nil {
		return nil, fmt.Errorf("ensure the book's customers: %w", err)
	}
	return ids, nil
}

// lockCustomers locks every affected customer row in deterministic sorted UUID
// order (canonical customers -> subscriptions lock order).
func (l *landing) lockCustomers(ctx context.Context, ids []uuid.UUID) error {
	for _, id := range ids {
		if _, err := l.q.LockCustomerForSpend(ctx, gen.LockCustomerForSpendParams{MerchantID: l.merchant, ID: id}); err != nil {
			return fmt.Errorf("lock customer %s: %w", billing.CustomerID(id), err)
		}
	}
	return nil
}

// paymentMethods records each card reference, idempotent by its PSP-scoped
// identity. One another customer holds, or on another rail, is refused alone.
func (l *landing) paymentMethods(ctx context.Context) error {
	if len(l.book.PaymentMethods) == 0 {
		return nil
	}
	sources := make([]string, 0, len(l.book.PaymentMethods))
	for _, pm := range l.book.PaymentMethods {
		sources = append(sources, pm.SourceID)
	}
	records, err := l.recordsOf(ctx, recordPaymentMethod, sources)
	if err != nil {
		return err
	}
	seen := map[string]bool{}
	var landed []landedVault
	for i, pm := range l.book.PaymentMethods {
		if why := validSource(pm.SourceID); why != "" {
			return fmt.Errorf("%w: payment_methods[%d]: %s", ErrInvalidDeclaredInput, i, why)
		}
		psp, err := l.psps.resolve(pm.PSP, string(pm.Rail), fmt.Sprintf("payment method %s", pm.SourceID))
		if err != nil {
			return err
		}
		switch {
		case seen[pm.SourceID]:
			l.blocked(recordPaymentMethod, pm.SourceID, billing.ImportReasonInvalid, "source_id is repeated in the book")
			continue
		case pm.Rail == "" || pm.RailCustomerRef == "" || pm.Customer.IsZero():
			l.blocked(recordPaymentMethod, pm.SourceID, billing.ImportReasonInvalid, "rail, rail_customer_ref and customer are required")
			continue
		}
		seen[pm.SourceID] = true
		o := outcome{kind: recordPaymentMethod, source: pm.SourceID, psp: psp, providerRef: pm.RailCustomerRef, customer: pm.Customer.UUID(), state: stateLanded}
		if strings.EqualFold(strings.TrimSpace(string(pm.Rail)), string(models.RailNMI)) {
			if _, err := l.q.LockCustomerForSpend(ctx, gen.LockCustomerForSpendParams{MerchantID: l.merchant, ID: pm.Customer.UUID()}); err != nil {
				return err
			}
			if err := payments.LockNativeVault(ctx, l.q, l.merchant, psp, pm.RailCustomerRef); err != nil {
				return err
			}
			err := payments.RequireNativeVaultAvailable(ctx, l.q, l.merchant, psp, pm.RailCustomerRef, pm.RailMethodRef)
			switch {
			case errors.Is(err, payments.ErrPaymentMethodDeleteProcessing):
				l.blocked(recordPaymentMethod, pm.SourceID, billing.ImportReasonDeleting, "the card is being deleted at its provider")
				continue
			case errors.Is(err, payments.ErrPaymentMethodDeleteUnsafe):
				l.blocked(recordPaymentMethod, pm.SourceID, billing.ImportReasonInvalid, "the card was erased, or its refs are padded")
				continue
			case err != nil:
				return err
			}
		}
		existing, err := l.q.GetPaymentMethodByPSPRefs(ctx, gen.GetPaymentMethodByPSPRefsParams{
			MerchantID: l.merchant, PspID: psp, RailCustomerRef: pm.RailCustomerRef, RailMethodRef: pm.RailMethodRef,
		})
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return fmt.Errorf("lookup payment method %s: %w", pm.SourceID, err)
		}
		if errors.Is(err, pgx.ErrNoRows) {
			if rec := records[pm.SourceID]; rec.ObjectID != nil {
				card, err := l.q.GetPaymentMethodForUpdate(ctx, gen.GetPaymentMethodForUpdateParams{MerchantID: l.merchant, ID: *rec.ObjectID})
				if err != nil && !errors.Is(err, pgx.ErrNoRows) {
					return fmt.Errorf("lock payment method %s: %w", pm.SourceID, err)
				}
				if err == nil && card.Status == payments.CardStatusActive && card.CustomerID == pm.Customer.UUID() &&
					card.PspID != nil && *card.PspID == psp && card.ErasedAt == nil && card.ErasureOperationID == nil {
					var methodRef *string
					if pm.RailMethodRef != "" {
						methodRef = &pm.RailMethodRef
					}
					// It keeps its last known card, so the verify read of the new
					// vault records any change of card as one (re-consent, reissue);
					// nothing the old vault drew (a retention date, a contact advice)
					// carries over.
					if _, err := l.q.SetPaymentMethodCard(ctx, gen.SetPaymentMethodCardParams{
						MerchantID: l.merchant, ID: card.ID, UpdatedAt: l.now,
						RailCustomerRef: &pm.RailCustomerRef, RailMethodRef: methodRef,
						CardBrand: card.CardBrand, CardLast4: card.CardLast4, CardExpMonth: card.CardExpMonth, CardExpYear: card.CardExpYear, Fingerprint: card.Fingerprint,
						NetworkTokenID: card.NetworkTokenID, NetworkTokenStatus: card.NetworkTokenStatus, NetworkTokenPar: card.NetworkTokenPar,
						Status: card.Status, CardChangedAt: card.CardChangedAt,
					}); err != nil {
						return fmt.Errorf("move payment method %s: %w", pm.SourceID, err)
					}
					if _, err := l.q.MarkPaymentMethodUnverified(ctx, gen.MarkPaymentMethodUnverifiedParams{MerchantID: l.merchant, ID: card.ID, UpdatedAt: l.now}); err != nil {
						return fmt.Errorf("mark payment method %s unverified: %w", pm.SourceID, err)
					}
					o.object = card.ID
					landed = append(landed, landedVault{psp, pm.RailCustomerRef})
					l.updated(o)
					continue
				}
			}
			// Guard CreatePaymentMethod with a savepoint so a concurrent
			// checkout/webhook/vault-hydration creating the same card does not
			// abort the import transaction on 23505.
			o.object = uuidutil.NewV7()
			created, createErr := l.createPaymentMethod(ctx, o.object, psp, pm)
			if createErr != nil {
				return createErr
			}
			if created {
				landed = append(landed, landedVault{psp, pm.RailCustomerRef})
				l.imported(o)
				continue
			}
			existing, err = l.q.GetPaymentMethodByPSPRefs(ctx, gen.GetPaymentMethodByPSPRefsParams{
				MerchantID: l.merchant, PspID: psp, RailCustomerRef: pm.RailCustomerRef, RailMethodRef: pm.RailMethodRef,
			})
			if err != nil {
				return fmt.Errorf("lookup payment method %s after conflict: %w", pm.SourceID, err)
			}
		}
		switch {
		case existing.CustomerID != pm.Customer.UUID():
			l.blocked(recordPaymentMethod, pm.SourceID, billing.ImportReasonForeignCustomer, "another customer holds this card")
		case !strings.EqualFold(existing.Rail, string(pm.Rail)):
			l.blocked(recordPaymentMethod, pm.SourceID, billing.ImportReasonInvalid, fmt.Sprintf("the card is stored on rail %q", existing.Rail))
		case existing.ErasedAt != nil:
			l.blocked(recordPaymentMethod, pm.SourceID, billing.ImportReasonInvalid, "the card was erased")
		case existing.ErasureOperationID != nil:
			l.blocked(recordPaymentMethod, pm.SourceID, billing.ImportReasonDeleting, "the card is being deleted at its provider")
		default:
			o.object = existing.ID
			if rec, ok := records[pm.SourceID]; ok && rec.ObjectID != nil && *rec.ObjectID == existing.ID {
				l.skipped(o)
			} else {
				l.updated(o)
			}
		}
	}
	// A vault landing links its provider customer: the orphans waiting for it
	// are placed again, released in one lock order.
	slices.SortFunc(landed, func(a, b landedVault) int {
		if c := strings.Compare(a.psp.String(), b.psp.String()); c != 0 {
			return c
		}
		return strings.Compare(a.vault, b.vault)
	})
	for _, v := range slices.Compact(landed) {
		if err := blocks.ReleaseOrphans(ctx, l.q, l.merchant, blocks.CustomerUnlinked(v.psp, v.vault)); err != nil {
			return err
		}
	}
	return nil
}

type landedVault struct {
	psp   uuid.UUID
	vault string
}

// createPaymentMethod inserts a payment method inside a savepoint so a
// concurrent 23505 on payment_methods_card_vault_instrument_key rolls back only
// the insert rather than aborting the outer import transaction.
func (l *landing) createPaymentMethod(ctx context.Context, id, psp uuid.UUID, pm DeclaredPaymentMethod) (bool, error) {
	sp, err := l.tx.Begin(ctx)
	if err != nil {
		return false, fmt.Errorf("begin savepoint for payment method %s: %w", pm.SourceID, err)
	}
	_, err = l.db.NewWithPgxTx(sp).Gen(ctx).CreatePaymentMethod(ctx, gen.CreatePaymentMethodParams{
		ID: id, MerchantID: l.merchant, CustomerID: pm.Customer.UUID(), Rail: string(pm.Rail),
		RailCustomerRef: pm.RailCustomerRef, RailMethodRef: pm.RailMethodRef, PspID: &psp,
		SyncStatus: string(models.SyncStatusUnverified),
		CreatedAt:  l.now, UpdatedAt: l.now,
	})
	if err == nil {
		if err := sp.Commit(ctx); err != nil {
			return false, fmt.Errorf("release savepoint for payment method %s: %w", pm.SourceID, err)
		}
		return true, nil
	}
	_ = sp.Rollback(ctx)
	if constraint, ok := db.UniqueViolation(err); ok && constraint == "payment_methods_card_vault_instrument_key" {
		return false, nil
	}
	return false, fmt.Errorf("create payment method %s: %w", pm.SourceID, err)
}

// pspCustomers records each declared customer object at its PSP, insert if
// absent. A ref another customer holds refuses the book; a customer already
// mapping another ref on the PSP keeps it, and the result says so.
func (l *landing) pspCustomers(ctx context.Context) error {
	for _, pc := range l.book.PSPCustomers {
		ref := pc.RemoteCustomerRef
		if pc.Customer.IsZero() || ref == "" || strings.TrimSpace(ref) != ref {
			return apperr.Invalidf("declared PSP customer requires customer and an unpadded remote_customer_ref").WithParam("psp_customers")
		}
		if !rails.HasRemoteCustomer(models.Rail(strings.ToLower(strings.TrimSpace(string(pc.Rail))))) {
			return apperr.Invalidf("declared PSP customer %s: rail %q has no customer object", ref, pc.Rail).WithParam("psp_customers")
		}
		psp, err := l.psps.resolve(pc.PSP, string(pc.Rail), "PSP customer "+ref)
		if err != nil {
			return err
		}
		customer := pc.Customer.UUID()
		// A claim wakes the subscriptions parked waiting for this customer.
		claimed, err := payments.ClaimPSPCustomer(ctx, l.db, customer, psp, ref, l.now)
		if err != nil {
			return fmt.Errorf("record PSP customer %s: %w", ref, err)
		}
		if claimed {
			continue
		}
		holder, err := l.q.GetPSPCustomerByRef(ctx, gen.GetPSPCustomerByRefParams{MerchantID: l.merchant, PspID: psp, RemoteCustomerRef: ref})
		switch {
		case err == nil && holder != customer.String():
			return apperr.Conflictf("PSP customer %s already belongs to customer %s, not %s", ref, holder, pc.Customer)
		case err == nil:
			continue
		case !errors.Is(err, pgx.ErrNoRows):
			return fmt.Errorf("read PSP customer %s: %w", ref, err)
		}
		kept, err := l.q.GetPSPCustomerRef(ctx, gen.GetPSPCustomerRefParams{MerchantID: l.merchant, CustomerID: customer, PspID: psp})
		if err != nil {
			return fmt.Errorf("read customer %s's PSP customer: %w", pc.Customer, err)
		}
		if pc.SourceID != "" {
			l.res.Reasons[pc.SourceID] = reason(billing.ImportReasonPSPCustomerKept, fmt.Sprintf("the customer already maps %s on this PSP; %s was not linked", kept, ref))
		}
	}
	return nil
}

// validSource is "" for a usable source id, else why not.
func validSource(id string) string {
	switch {
	case strings.TrimSpace(id) == "" || strings.TrimSpace(id) != id:
		return "source_id is required, unpadded"
	case len(id) > 300:
		return "source_id is longer than 300 bytes"
	}
	return ""
}

// importConflict is a subscription a book ends while a read holds it live.
type importConflict struct{ psp, subscription uuid.UUID }
