package nmi

import (
	"context"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/blocks"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/identity"
	"github.com/open-rails/openrails/internal/incidents"
	nmiint "github.com/open-rails/openrails/internal/integrations/nmi"
	"github.com/open-rails/openrails/internal/logx"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/modules/subscriptions"
	"github.com/open-rails/openrails/internal/reconcile"
	"github.com/open-rails/openrails/internal/retry"
	"github.com/open-rails/openrails/internal/shared/moneyutil"
)

// nmiPSPReader reads NMI schedules for the queue. NMI batches two reads used
// here: the transaction search by subscription_id, nmiint.MaxQueryIDs schedules
// a request, paged; and by transaction_id, for the schedule a book's charge
// names, nmiint.MaxQueryIDs charges a request (a charge naming none is tied to
// a live schedule on its vault, from the schedule roster read once a run).
// Three reads NMI forces one by one:
//   - a schedule's own record (v5 GET /subscriptions/{id}): its start date,
//     plan, amount, vault, and whether NMI deleted it. The recurring report
//     omits a deleted schedule and states no start or vault, and no NMI read
//     lists deleted ones.
//   - a vault's sales (transaction search by customer_vault_id), read only
//     for a schedule whose start is unknown: the search takes one vault.
//   - a vault's cards (v5 GET /customers/{id}), for a vault OpenRails stores
//     a card on or whose subscription names none, in targeted reads. Bulk card
//     metadata hydration streams GET /v5/customers page-by-page in the
//     background (StepVaultHydration) rather than buffering the full vault
//     roster in RAM.
//   - a schedule's transactions alone when a batch cannot tell whose a
//     transaction is: NMI names no schedule on one, so a batch holds
//     schedules whose vaults differ and a transaction is the one's whose
//     vault it charged. A schedule with no known vault is searched alone, as
//     is a batch's schedule with no transaction when the batch held one on a
//     vault none of it names.
type vaultRead struct {
	cards []vaultCard
	found bool
	err   error
}

type nmiPSPReader struct {
	client      *nmiint.NMIClient
	db          *db.DB
	contacts    identity.Directory
	rosterCache *vaultRosters
	merchantID  uuid.UUID
	pspID       uuid.UUID
	clock       func() time.Time
	bootstrap   bool
	// subs is NMI's live subscription roster, for a bootstrap's run: nil reads
	// each schedule alone.
	subs func(context.Context) (map[string]nmiint.V5Subscription, error)
	// subsFallback records that GET /v5/subscriptions pagination was truncated
	// so subsequent batches in this pass skip re-paging and probe by id.
	subsFallback bool
	// pageSubs holds a single streamed page's live subscriptions for a
	// page-scoped reader; non-nil bypasses roster paging and per-ID GETs.
	pageSubs map[string]nmiint.V5Subscription
	// skipTransactions skips HistoryFloor per-subscription query.php reads
	// during Phase 1 streaming bootstrap (bulk psp_history populates recent
	// and historical transactions instead).
	skipTransactions bool
	// skipCards skips inline GetCustomer / vault reads during Phase 1
	// streaming bootstrap so live MRR/freshness are never blocked on per-sub
	// card hydration.
	skipCards bool
	// streamCards skips expired subscriptions that have no stored payment
	// methods during post-stream mismatch probing (bulk card hydration handles
	// vault metadata in the background).
	streamCards bool
	// sharedVaultReads is an optional bounded per-pass deduplication cache for
	// targeted GetCustomer lookups within a single reader pass. It is never
	// persisted across passes and never caches errors or pacing backoffs.
	sharedVaultReads map[string]*vaultRead
	// vaultLookup overrides vaultsOf in unit tests without a database.
	vaultLookup func(context.Context, []*models.Subscription) (map[uuid.UUID]string, error)
	// methodsLookup overrides ListVaultPaymentMethods in unit tests without a database.
	methodsLookup func(context.Context, *models.Subscription, string) ([]gen.BillingPaymentMethod, error)
	// roster is NMI's live schedules, read once a run (rosterOnce).
	roster    []nmiint.V5Subscription
	rosterErr error
	// subsErr remembers a subscription roster failure for the lifetime of this
	// reader so a transient outage never re-pages NMI across batches in a pass.
	subsErr error
	// onVault is the roster's schedules by the vault each charges.
	onVault map[string][]string
}

func (*nmiPSPReader) Batch() int { return nmiint.MaxQueryIDs }

// IsOverdueCycle reports whether sub is an NMI schedule past its rebill deadline.
func (*nmiPSPReader) IsOverdueCycle(sub *models.Subscription, now time.Time) bool {
	return overdueNMICycle(sub, now)
}

// SettleOverdueCycles settles NMI schedules read past their rebill deadline.
func (n *nmiPSPReader) SettleOverdueCycles(ctx context.Context, database *db.DB, lc *subscriptions.SubscriptionLifecycleService, overdue []*models.Subscription, snaps map[uuid.UUID]*reconcile.RemoteSnapshot, now time.Time) (map[uuid.UUID]error, error) {
	return settleNMICycles(ctx, database, lc, n.client, overdue, snaps, now)
}

var (
	_ reconcile.OverdueCycleSettler      = (*nmiPSPReader)(nil)
	_ reconcile.StreamingBootstrapReader = (*nmiPSPReader)(nil)
)

func (n *nmiPSPReader) now() time.Time {
	if n.clock != nil {
		return n.clock()
	}
	return time.Now().UTC() //openrails:clock fallback only when caller omits clock
}

// StreamBootstrap streams GET /v5/subscriptions page-by-page during a cold
// bootstrap run, invoking onPage with each page's subscription keys and a
// page-scoped reader so live rows verify and commit incrementally without
// waiting for the full roster, per-subscription query.php pulls, or inline
// /v5/customers card reads. When opts.LandGaps is enabled, live NMI
// subscriptions missing from OpenRails are landed inline on each page instead
// of deferring a second roster walk. Only after PageSubscriptions finishes
// cleanly (has_more=false) is the complete live subscription roster cached in
// rosterCache for mismatch probing and WalkRoster.
func (n *nmiPSPReader) StreamBootstrap(ctx context.Context, opts reconcile.StreamingBootstrapOptions, onPage func(railKeys []string, pageReader reconcile.PSPReader) error) (reconcile.StreamingBootstrapResult, error) {
	var res reconcile.StreamingBootstrapResult
	if n.rosterCache != nil {
		if _, walked, streamed, ok := n.rosterCache.cachedSubsMeta(n.merchantID, n.pspID, n.now()); ok {
			res.RosterWalked = walked
			res.DeferredTransactions = opts.DeferTransactions && streamed
			if res.DeferredTransactions {
				// Warm-cache mismatch probing after Phase 1 streaming defers
				// per-subscription transaction and card reads to bulk
				// psp_history and StepVaultHydration.
				n.skipTransactions = true
				n.skipCards = true
				n.streamCards = true
			}
			return res, nil
		}
	}
	if !n.bootstrap || n.rosterCache == nil || n.subs == nil || n.subsFallback {
		return res, nil
	}
	if n.subsErr != nil {
		return res, n.subsErr
	}
	liveSubs := map[string]nmiint.V5Subscription{}
	landedCustSeen := map[uuid.UUID]bool{}
	passStartedAt := n.now().UTC()
	var pages int
	var callbackErr error
	err := n.client.PageSubscriptions(nmiint.Bulk(ctx), func(page []nmiint.V5Subscription) error {
		pages++
		pageMap := make(map[string]nmiint.V5Subscription, len(page))
		keys := make([]string, 0, len(page))
		gapRefs := make([]string, 0, len(page))
		for _, s := range page {
			id := strings.TrimSpace(s.ID)
			if id == "" {
				continue
			}
			liveSubs[id] = s
			if _, seen := pageMap[id]; !seen {
				keys = append(keys, id)
				if s.BookID() == "" {
					gapRefs = append(gapRefs, id)
				}
			}
			pageMap[id] = s
		}
		if len(keys) == 0 {
			return nil
		}
		if n.db != nil && n.merchantID != uuid.Nil && n.pspID != uuid.Nil {
			n.mirrorRosterPage(ctx, page, passStartedAt)
		}
		if onPage != nil {
			pageReader := &nmiPSPReader{
				client:           n.client,
				db:               n.db,
				contacts:         n.contacts,
				rosterCache:      n.rosterCache,
				merchantID:       n.merchantID,
				pspID:            n.pspID,
				clock:            n.clock,
				pageSubs:         pageMap,
				skipTransactions: opts.DeferTransactions,
				skipCards:        opts.DeferTransactions,
				vaultLookup:      n.vaultLookup,
				methodsLookup:    n.methodsLookup,
			}
			if cbErr := onPage(keys, pageReader); cbErr != nil {
				callbackErr = cbErr
				return cbErr
			}
		}
		if opts.LandGaps && n.db != nil && len(gapRefs) > 0 {
			landed, landedCusts, converge, gErr := n.landRosterGaps(ctx, n.pspID, pageMap, gapRefs, n.now(), opts.DeferTransactions)
			res.LandedGaps = append(res.LandedGaps, landed...)
			for _, cid := range landedCusts {
				if !landedCustSeen[cid] {
					landedCustSeen[cid] = true
					res.LandedGapCustomers = append(res.LandedGapCustomers, cid)
				}
			}
			res.ConvergeGaps = append(res.ConvergeGaps, converge...)
			if gErr != nil {
				callbackErr = gErr
				return gErr
			}
		}
		return nil
	})
	if err != nil {
		if callbackErr != nil {
			return res, callbackErr
		}
		if errors.Is(err, nmiint.ErrSubscriptionPaginationIncomplete) && !shouldAbortRead(ctx, err) {
			n.subsFallback = true
			if opts.DeferTransactions {
				n.skipTransactions = true
				n.skipCards = true
				n.streamCards = true
				res.DeferredTransactions = true
			}
			if n.db != nil && n.db.Log != nil {
				n.db.Log.WarnContext(ctx, "psp reads: NMI bootstrap subscription roster truncated during streaming; falling back to per-subscription reads",
					"psp_id", n.pspID, "pages", pages, "live_subscriptions", len(liveSubs), logx.Err(err))
			}
			return res, nil
		}
		err = markProviderUnread(ctx, fmt.Errorf("nmi schedule roster: %w", err))
		if errors.Is(err, reconcile.ErrProviderUnread) {
			n.subsErr = err
		}
		return res, err
	}
	if opts.LandGaps && n.db != nil && len(liveSubs) > 0 {
		nonBook := make(map[string]nmiint.V5Subscription, len(liveSubs))
		for id, s := range liveSubs {
			if s.BookID() == "" {
				nonBook[id] = s
			}
		}
		rechecked, recheckedCusts, rErr := n.recheckWaitingOrphans(ctx, n.pspID, nonBook, n.now(), opts.DeferTransactions)
		if rErr != nil && n.db.Log != nil {
			n.db.Log.WarnContext(ctx, "psp reads: rechecking waiting NMI orphans after roster stream failed", "psp_id", n.pspID, logx.Err(rErr))
		}
		res.LandedGaps = append(res.LandedGaps, rechecked...)
		for _, cid := range recheckedCusts {
			if !landedCustSeen[cid] {
				landedCustSeen[cid] = true
				res.LandedGapCustomers = append(res.LandedGapCustomers, cid)
			}
		}
	}
	walked := opts.LandGaps && n.db != nil
	n.rosterCache.putSubsMeta(n.merchantID, n.pspID, liveSubs, walked, opts.DeferTransactions, n.now())
	if n.db != nil && n.merchantID != uuid.Nil && n.pspID != uuid.Nil && len(liveSubs) > 0 {
		if _, _, sErr := reconcile.SweepAbsentProviderSchedules(ctx, n.db, n.merchantID, n.pspID, reconcile.ProviderNMI, passStartedAt, len(liveSubs), reconcile.RosterBreaker{}); sErr != nil && n.db.Log != nil {
			n.db.Log.WarnContext(ctx, "psp reads: provider schedule absence sweep after NMI roster stream failed", "psp_id", n.pspID, logx.Err(sErr))
		}
	}
	if opts.DeferTransactions {
		n.skipTransactions = true
		n.skipCards = true
		n.streamCards = true
	}
	res.Handled = true
	res.RosterWalked = walked
	res.DeferredTransactions = opts.DeferTransactions
	if n.db != nil && n.db.Log != nil {
		n.db.Log.InfoContext(ctx, "psp reads: NMI bootstrap subscription roster streamed",
			"psp_id", n.pspID, "pages", pages, "live_subscriptions", len(liveSubs),
			"landed_gaps", len(res.LandedGaps), "converge_gaps", len(res.ConvergeGaps),
			"deferred_transactions", opts.DeferTransactions)
	}
	return res, nil
}

// markProviderUnread tags a provider-wide read failure (such as a failed
// roster pull or batch charge lookup) with reconcile.ErrProviderUnread so
// Verifier.ReadQueued aborts the pass cleanly instead of hammering subsequent
// batches. Caller cancellations and pacing backoffs stay untagged so their own
// control paths win.
func markProviderUnread(ctx context.Context, err error) error {
	if err == nil || ctx.Err() != nil {
		return err
	}
	if _, backoff := reconcile.BackoffUntil(err); backoff {
		return err
	}
	if errors.Is(err, reconcile.ErrProviderUnread) {
		return err
	}
	return fmt.Errorf("%w: %w", reconcile.ErrProviderUnread, err)
}

// ChargeSchedules reads the charges by transaction id, nmiint.MaxQueryIDs a
// request. One NMI names no schedule on is tied by NMI's attachment rule
// (tieCharges) to a live schedule on the vault it charged.
func (n *nmiPSPReader) ChargeSchedules(ctx context.Context, charges []string) (map[string]string, error) {
	ctx = nmiint.Bulk(ctx)
	valid := make([]string, 0, len(charges))
	for _, id := range charges {
		id = strings.TrimSpace(id)
		if id == "" || strings.Contains(id, ",") {
			continue
		}
		valid = append(valid, id)
	}
	if len(valid) == 0 {
		return map[string]string{}, nil
	}
	txns, err := n.client.TransactionsByID(ctx, valid)
	if err != nil {
		return nil, markProviderUnread(ctx, err)
	}
	out := make(map[string]string, len(txns))
	candidates := map[string][]string{}
	for id, t := range txns {
		if out[id] = strings.TrimSpace(t.SubscriptionID); out[id] != "" || t.Vault() == "" {
			continue
		}
		onVault, err := n.liveSchedules(ctx)
		if err != nil {
			return nil, err
		}
		if s := onVault[t.Vault()]; len(s) > 0 {
			candidates[id] = s
		}
	}
	ties, err := tieCharges(ctx, n.client, candidates)
	if err != nil {
		return nil, markProviderUnread(ctx, err)
	}
	maps.Copy(out, ties)
	return out, nil
}

// rosterOnce is NMI's live schedules (v5 GET /subscriptions, paged whole),
// read once a run, when needed. A provider-unread failure is remembered for
// this reader pass so subsequent batches abort cleanly instead of re-paging
// NMI in a tight loop; caller cancellations and temporary pacing backoffs are
// not cached.
func (n *nmiPSPReader) rosterOnce(ctx context.Context) ([]nmiint.V5Subscription, error) {
	if n.roster != nil {
		return n.roster, nil
	}
	if n.rosterErr != nil {
		return nil, n.rosterErr
	}
	roster, err := readNMIRoster(nmiint.Bulk(ctx), n.client)
	if err != nil {
		err = markProviderUnread(ctx, fmt.Errorf("nmi schedule roster: %w", err))
		if errors.Is(err, reconcile.ErrProviderUnread) {
			n.rosterErr = err
		}
		return nil, err
	}
	n.roster = append([]nmiint.V5Subscription{}, roster...)
	return n.roster, nil
}

func (n *nmiPSPReader) subsOnce(ctx context.Context) (map[string]nmiint.V5Subscription, error) {
	if n.subsErr != nil {
		return nil, n.subsErr
	}
	subs, err := n.subs(ctx)
	if err != nil {
		err = markProviderUnread(ctx, err)
		if errors.Is(err, reconcile.ErrProviderUnread) {
			n.subsErr = err
		}
		return nil, err
	}
	return subs, nil
}

// liveSchedules is NMI's live schedules by the vault each charges. Only its
// whole roster states their vaults. In bootstrap mode it reuses the cached
// bootstrap subscription roster (n.subs) so multi-run drains page once.
func (n *nmiPSPReader) liveSchedules(ctx context.Context) (map[string][]string, error) {
	if n.onVault != nil {
		return n.onVault, nil
	}
	if n.roster == nil && n.subs != nil && !n.subsFallback {
		subs, err := n.subsOnce(ctx)
		if err != nil {
			return nil, err
		}
		n.onVault = map[string][]string{}
		for _, s := range subs {
			if vault, id := strings.TrimSpace(s.CustomerVaultID), strings.TrimSpace(s.ID); vault != "" && id != "" {
				n.onVault[vault] = append(n.onVault[vault], id)
			}
		}
		return n.onVault, nil
	}
	roster, err := n.rosterOnce(ctx)
	if err != nil {
		return nil, err
	}
	n.onVault = map[string][]string{}
	for _, s := range roster {
		if vault, id := strings.TrimSpace(s.CustomerVaultID), strings.TrimSpace(s.ID); vault != "" && id != "" {
			n.onVault[vault] = append(n.onVault[vault], id)
		}
	}
	return n.onVault, nil
}

// WalkRoster lands each live schedule of NMI's roster the book neither
// holds nor keeps unplaced, one an OpenRails book stamped aside (its purchase lands
// it): on the one customer holding its vault, from NMI's record, as the
// history lands a schedule it charged. One it cannot land so (its vault held
// by none or several, its plan unmapped, an import holding it) is left to
// converge.
func (n *nmiPSPReader) WalkRoster(ctx context.Context, psp uuid.UUID, now time.Time) ([]uuid.UUID, []string, error) {
	if _, err := merchant.Require(ctx); err != nil {
		return nil, nil, err
	}
	var roster []nmiint.V5Subscription
	var err error
	if n.roster == nil && n.subs != nil && !n.subsFallback {
		subs, err := n.subsOnce(ctx)
		if err != nil {
			return nil, nil, err
		}
		roster = make([]nmiint.V5Subscription, 0, len(subs))
		for _, s := range subs {
			roster = append(roster, s)
		}
	} else {
		roster, err = n.rosterOnce(ctx)
		if err != nil {
			return nil, nil, err
		}
	}
	if n.db != nil && n.merchantID != uuid.Nil && len(roster) > 0 {
		passStartedAt := now.UTC()
		n.mirrorRosterPage(ctx, roster, passStartedAt)
		if _, _, sErr := reconcile.SweepAbsentProviderSchedules(ctx, n.db, n.merchantID, psp, reconcile.ProviderNMI, passStartedAt, len(roster), reconcile.RosterBreaker{}); sErr != nil && n.db.Log != nil {
			n.db.Log.WarnContext(ctx, "psp reads: provider schedule absence sweep after NMI roster walk failed", "psp_id", psp, logx.Err(sErr))
		}
	}
	byID := make(map[string]nmiint.V5Subscription, len(roster))
	refs := make([]string, 0, len(roster))
	for _, s := range roster {
		if id := strings.TrimSpace(s.ID); id != "" && s.BookID() == "" {
			byID[id] = s
			refs = append(refs, id)
		}
	}
	if len(refs) == 0 {
		return nil, nil, nil
	}
	landed, _, rest, err := n.landRosterGaps(ctx, psp, byID, refs, now, false)
	if err != nil {
		return landed, rest, err
	}
	rechecked, _, rErr := n.recheckWaitingOrphans(ctx, psp, byID, now, false)
	landed = append(landed, rechecked...)
	return landed, rest, rErr
}

// batchReadSchedules reads NMI's recurring report (report_type=recurring) for
// refs in chunks of MaxQueryIDs, returning whatever records succeeded.
func batchReadSchedules(ctx context.Context, client *nmiint.NMIClient, log *slog.Logger, refs []string) map[string]nmiint.ScheduleRecord {
	out := make(map[string]nmiint.ScheduleRecord, len(refs))
	if len(refs) == 0 || client == nil {
		return out
	}
	for start := 0; start < len(refs); start += nmiint.MaxQueryIDs {
		end := min(start+nmiint.MaxQueryIDs, len(refs))
		got, err := client.ReadSchedules(nmiint.Bulk(ctx), refs[start:end])
		if err != nil {
			if log != nil {
				log.WarnContext(ctx, "psp reads: recurring report email lookup for roster schedules failed; falling back to converge", "count", end-start, logx.Err(err))
			}
			if shouldAbortRead(ctx, err) {
				break
			}
			continue
		}
		for id, rec := range got {
			out[id] = rec
		}
	}
	return out
}

// resolveRosterOwners resolves the unambiguous owner customer UUID for each ref
// in refs: a vault with exactly 1 local owner wins immediately; a vault with >1
// owners is never guessed; a vaultless schedule or a vault with 0 local owners
// falls back to batched ReadSchedules + resolveCustomerByEmail (kept contacts +
// wired identity.Directory).
func (n *nmiPSPReader) resolveRosterOwners(ctx context.Context, q *gen.Queries, mid billing.MerchantID, psp uuid.UUID, byID map[string]nmiint.V5Subscription, refs []string) (map[string]uuid.UUID, error) {
	ownerByRef := make(map[string]uuid.UUID, len(refs))
	vaultCache := map[string][]uuid.UUID{}
	var needEmail []string
	for _, ref := range refs {
		vault := strings.TrimSpace(byID[ref].CustomerVaultID)
		if vault != "" {
			owners, cached := vaultCache[vault]
			if !cached {
				var err error
				owners, err = q.ListVaultOwners(ctx, gen.ListVaultOwnersParams{MerchantID: mid.UUID(), PspID: psp, Vault: vault})
				if err != nil {
					return ownerByRef, err
				}
				vaultCache[vault] = owners
			}
			switch len(owners) {
			case 1:
				ownerByRef[ref] = owners[0]
			case 0:
				needEmail = append(needEmail, ref)
			}
			continue
		}
		needEmail = append(needEmail, ref)
	}
	var logger *slog.Logger
	if n.db != nil {
		logger = n.db.Log
	}
	schedRecords := batchReadSchedules(ctx, n.client, logger, needEmail)
	emailCache := map[string][]uuid.UUID{}
	for _, ref := range needEmail {
		email := strings.TrimSpace(schedRecords[ref].Email)
		if email == "" {
			continue
		}
		key := strings.ToLower(email)
		owners, cached := emailCache[key]
		if !cached {
			var err error
			owners, err = resolveCustomerByEmail(ctx, q, n.contacts, mid, email)
			if err != nil {
				if logger != nil {
					logger.WarnContext(ctx, "psp reads: directory email attribution failed; leaving schedule for converge", "rail_subscription_id", ref, logx.Err(err))
				}
				continue
			}
			emailCache[key] = owners
		}
		if len(owners) == 1 {
			ownerByRef[ref] = owners[0]
		}
	}
	return ownerByRef, nil
}

// landRosterRecord validates that rec can land on a mapped price with a start
// date, ensures the customer row exists (needed when matched through
// identity.Directory before any local customer row exists), lands the schedule,
// and optionally stamps provider_read_at.
func (n *nmiPSPReader) landRosterRecord(ctx context.Context, mid billing.MerchantID, psp, owner uuid.UUID, rec nmiint.V5Subscription, now time.Time, stampRead bool) (uuid.UUID, string, error) {
	terms := nmiTerms(rec, true, now)
	price, why, err := reconcile.ProviderPrice(ctx, n.db.Gen(ctx), &models.Subscription{MerchantID: mid.UUID(), PspID: psp, Rail: models.RailNMI}, terms)
	if err != nil {
		return uuid.Nil, "", err
	}
	if price == nil {
		return uuid.Nil, why, nil
	}
	if terms.StartedAt == nil {
		return uuid.Nil, "NMI's record states no start and no approved charge dates it", nil
	}
	if err := n.db.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		return db.EnsureCustomerRowQ(ctx, n.db.NewWithPgxTx(tx).Gen(ctx), mid.UUID(), owner)
	}); err != nil {
		return uuid.Nil, "", err
	}
	proven, err := readStandaloneScheduleSales(ctx, n.db, n.client, mid.UUID(), psp, owner, strings.TrimSpace(rec.ID))
	if err != nil {
		return uuid.Nil, "", err
	}
	id, why, err := landNMIRecordWithHistory(ctx, n.db, mid.UUID(), psp, owner, rec, true, nil, proven, now)
	if err != nil || id == uuid.Nil {
		return id, why, err
	}
	if stampRead {
		if sErr := n.db.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
			return subscriptions.StampProviderRead(ctx, n.db.NewWithPgxTx(tx), mid.UUID(), id, now)
		}); sErr != nil && n.db.Log != nil {
			n.db.Log.WarnContext(ctx, "psp reads: could not stamp inline-landed roster gap", "subscription_id", id, logx.Err(sErr))
		}
	}
	return id, "", nil
}

// recheckWaitingOrphans re-checks open NMI unattributed (awaiting_host_customer
// and customer_missing) and unlinked-vault (customer.unlinked) subscription
// items flagged email_present=true that are still live in byID, landing any
// whose customer now matches uniquely. Landing inserts through subscriptionlog,
// which clears the orphan item.
func (n *nmiPSPReader) recheckWaitingOrphans(ctx context.Context, psp uuid.UUID, byID map[string]nmiint.V5Subscription, now time.Time, stampRead bool) ([]uuid.UUID, []uuid.UUID, error) {
	if n.db == nil || len(byID) == 0 {
		return nil, nil, nil
	}
	mid, err := merchant.Require(ctx)
	if err != nil {
		return nil, nil, err
	}
	q := n.db.Gen(ctx)
	seen := map[string]struct{}{}
	var waiting []string
	collect := func(incidentType, prefix, exactSubject string) error {
		rows, err := q.ListOpenItemsOnPSP(ctx, gen.ListOpenItemsOnPSPParams{
			MerchantID: mid.UUID(),
			Type:       incidentType,
			PspID:      psp,
			Prefix:     prefix,
		})
		if err != nil {
			return err
		}
		for _, row := range rows {
			if exactSubject != "" && row.Subject != exactSubject {
				continue
			}
			if row.BillingIncidentItem.DismissedAt != nil {
				continue
			}
			ref, ok := strings.CutPrefix(row.BillingIncidentItem.Key, string(blocks.OrphanSubscription)+":")
			if !ok || ref == "" {
				continue
			}
			if _, live := byID[ref]; !live {
				continue
			}
			if _, dup := seen[ref]; dup {
				continue
			}
			var body struct {
				EmailPresent bool `json:"email_present"`
			}
			if err := json.Unmarshal(row.BillingIncidentItem.Body, &body); err != nil || !body.EmailPresent {
				continue
			}
			seen[ref] = struct{}{}
			waiting = append(waiting, ref)
		}
		return nil
	}
	if err := collect(blocks.Unattributed, "awaiting_host_customer", "awaiting_host_customer"); err != nil {
		return nil, nil, err
	}
	if err := collect(blocks.Unattributed, "customer_missing", "customer_missing"); err != nil {
		return nil, nil, err
	}
	if err := collect(incidents.OrphanUnplaced, string(blocks.KindCustomerUnlinked)+":", ""); err != nil {
		return nil, nil, err
	}
	if len(waiting) == 0 {
		return nil, nil, nil
	}
	ownerByRef, err := n.resolveRosterOwners(ctx, q, mid, psp, byID, waiting)
	if err != nil {
		return nil, nil, err
	}
	var landed []uuid.UUID
	var landedCustomers []uuid.UUID
	for _, ref := range waiting {
		owner := ownerByRef[ref]
		if owner == uuid.Nil {
			continue
		}
		owned, err := blocks.ImportHolds(ctx, q, mid.UUID(), psp, ref)
		if err != nil {
			return landed, landedCustomers, err
		}
		if owned {
			continue
		}
		id, why, err := n.landRosterRecord(ctx, mid, psp, owner, byID[ref], now, stampRead)
		switch {
		case err != nil:
			if n.db.Log != nil {
				n.db.Log.WarnContext(ctx, "psp reads: waiting NMI orphan did not land on recheck", "rail_subscription_id", ref, logx.Err(err))
			}
		case id == uuid.Nil:
			if n.db.Log != nil {
				n.db.Log.InfoContext(ctx, "psp reads: waiting NMI orphan skipped on recheck", "rail_subscription_id", ref, "why", why)
			}
		default:
			if n.db.Log != nil {
				n.db.Log.InfoContext(ctx, "psp reads: waiting NMI orphan landed on recheck", "rail_subscription_id", ref, "subscription_id", id, "customer_id", owner)
			}
			landed = append(landed, id)
			landedCustomers = append(landedCustomers, owner)
		}
	}
	return landed, landedCustomers, nil
}

// landRosterGaps lands live NMI schedules from byID/refs that OpenRails
// neither holds nor keeps unplaced. When stampRead is true (Phase 1 inline
// gap landing with deferred transactions), landed rows are stamped
// provider_read_at=now immediately so they settle in Phase 2a without
// triggering a second pass of psp_reads.
func (n *nmiPSPReader) landRosterGaps(ctx context.Context, psp uuid.UUID, byID map[string]nmiint.V5Subscription, refs []string, now time.Time, stampRead bool) ([]uuid.UUID, []uuid.UUID, []string, error) {
	mid, err := merchant.Require(ctx)
	if err != nil {
		return nil, nil, nil, err
	}
	q := n.db.Gen(ctx)
	gaps, err := q.ListRosterGaps(ctx, gen.ListRosterGapsParams{MerchantID: mid.UUID(), PspID: psp, Refs: refs, Types: blocks.UnplacedIncidentTypes()})
	if err != nil {
		return nil, nil, nil, err
	}
	ownerByRef, err := n.resolveRosterOwners(ctx, q, mid, psp, byID, gaps)
	if err != nil {
		return nil, nil, gaps, err
	}
	var landed []uuid.UUID
	var landedCustomers []uuid.UUID
	var rest []string
	for _, ref := range gaps {
		owner := ownerByRef[ref]
		owned, err := blocks.ImportHolds(ctx, q, mid.UUID(), psp, ref)
		if err != nil {
			return landed, landedCustomers, append(rest, ref), err
		}
		if owner == uuid.Nil || owned {
			rest = append(rest, ref)
			continue
		}
		id, why, err := n.landRosterRecord(ctx, mid, psp, owner, byID[ref], now, stampRead)
		switch {
		case err != nil:
			if n.db.Log != nil {
				n.db.Log.WarnContext(ctx, "psp reads: a roster gap did not land; converge reads it", "rail_subscription_id", ref, logx.Err(err))
			}
			rest = append(rest, ref)
		case id == uuid.Nil:
			if n.db.Log != nil {
				n.db.Log.InfoContext(ctx, "psp reads: a roster gap is converged", "rail_subscription_id", ref, "why", why)
			}
			rest = append(rest, ref)
		default:
			landed = append(landed, id)
			landedCustomers = append(landedCustomers, owner)
		}
	}
	return landed, landedCustomers, rest, nil
}

// nmiRead is one schedule's read in progress.
type nmiRead struct {
	sub    *models.Subscription
	vault  string
	record nmiint.V5Subscription
	txns   []nmiScheduleTransaction
	out    *reconcile.PSPRead
}

func (r *nmiRead) schedule() string { return strings.TrimSpace(r.sub.RailSubscriptionID) }

// shouldAbortRead reports whether a batch loop should stop immediately rather
// than hammering the account pacer for remaining items: either the caller's
// context is done or NMI's pacer returned a Backoff hold.
func shouldAbortRead(ctx context.Context, err error) bool {
	if ctx.Err() != nil {
		return true
	}
	_, backoff := reconcile.BackoffUntil(err)
	return backoff
}

// nmiReadCounts are one batch's NMI requests, by kind, as the batch logs them.
type nmiReadCounts struct{ records, searches, alone, vaultCards int }

func (n *nmiPSPReader) Read(ctx context.Context, subs []*models.Subscription, now time.Time) map[uuid.UUID]*reconcile.PSPRead {
	// A bootstrap's reads yield to the account's live ones.
	ctx = nmiint.Bulk(ctx)
	out := make(map[uuid.UUID]*reconcile.PSPRead, len(subs))
	if len(subs) == 0 {
		return out
	}
	var cards map[uuid.UUID]string
	var err error
	if n.vaultLookup != nil {
		cards, err = n.vaultLookup(ctx, subs)
	} else if n.db != nil {
		cards, err = vaultsOf(ctx, n.db, subs)
	}
	reads := make([]*nmiRead, 0, len(subs))
	for _, sub := range subs {
		r := &nmiRead{sub: sub, vault: cards[sub.ID], out: &reconcile.PSPRead{}}
		out[sub.ID] = r.out
		if err != nil {
			r.out.Err = err
			continue
		}
		reads = append(reads, r)
	}
	var counts nmiReadCounts
	held, aborted := n.readRecords(ctx, reads, now, &counts)
	if aborted {
		return out
	}
	if !n.skipTransactions {
		n.readTransactions(ctx, held, &counts)
		if ctx.Err() != nil {
			return out
		}
		for _, r := range held {
			if shouldAbortRead(ctx, r.out.Err) {
				return out
			}
		}
	}
	for _, r := range held {
		if r.out.Err != nil {
			continue
		}
		snap := &reconcile.RemoteSnapshot{Provider: reconcile.ProviderNMI, FetchedAt: now,
			Coverage: reconcile.SnapshotCoverage{SubscriptionsExhaustive: true}, Capabilities: reconcile.Capabilities{Subscriptions: true, Transactions: !n.skipTransactions}}
		if r.out.Terms.Status != reconcile.SubscriptionStatusExpired {
			snap.Subscriptions = []reconcile.RemoteSubscription{*r.out.Terms}
		}
		if n.skipTransactions && r.out.Terms != nil && r.out.Terms.Status == reconcile.SubscriptionStatusActive && !r.out.Terms.Paused {
			r.out.TransactionsDeferred = true
		}
		for _, t := range r.txns {
			if err := qualifyNMITransaction(t.QueryTransaction); err != nil {
				r.out.Err = err
				break
			}
			scheduleProven := t.RecurringScheduleID() != "" || t.filteredAlone
			for _, txn := range normalizeNMITransaction(t.QueryTransaction) {
				txn.ScheduleProven = scheduleProven
				if txn.SubscriptionID == "" {
					txn.SubscriptionID = r.schedule()
				}
				txn.NextBillingAt = r.out.Terms.NextBillingAt
				snap.Transactions = append(snap.Transactions, txn)
			}
		}
		r.out.Snapshot = snap
	}
	if !n.skipCards && (n.db != nil || n.methodsLookup != nil) {
		n.readCards(ctx, held, &counts)
		if n.db != nil && n.db.Log != nil {
			n.db.Log.InfoContext(ctx, "psp reads: NMI batch", "schedules", len(subs), "records_read_alone", counts.records,
				"schedule_searches", counts.searches, "schedules_searched_alone", counts.alone, "vaults_read_alone", counts.vaultCards)
		}
	}
	return out
}

const maxConcurrentScheduleReads = 8

func isXMLSyntaxError(err error) bool {
	var syntaxErr *xml.SyntaxError
	return errors.As(err, &syntaxErr)
}

// shouldAbortScheduleRead reports whether a fallback GetSubscription pool or
// bisected XML query should stop remaining probes immediately: caller context
// done, NMI pacing Backoff hold, rejected credentials, or any transient
// transport/timeout/5xx error.
func shouldAbortScheduleRead(ctx context.Context, err error) bool {
	return shouldAbortRead(ctx, err) ||
		errors.Is(err, nmiint.ErrCredentialsRejected) ||
		retry.IsTransient(err)
}

// readRecords resolves each schedule's NMI record. In bootstrap mode it pages
// GET /v5/subscriptions once and satisfies live rows from memory, skipping
// per-subscription GETs for already-canceled rows whose price, start date, and
// vault are already known when the exhaustive live roster is non-empty.
// Locally non-canceled rows absent from the roster, rows missing price/start/vault,
// empty rosters, and non-bootstrap runs fall back to bounded concurrent
// GetSubscription calls so tombstone vs E_RESOURCE_NOT_FOUND/E_NOT_FOUND and
// metadata-recovery invariants hold without serializing 50 HTTP probes.
func (n *nmiPSPReader) readRecords(ctx context.Context, reads []*nmiRead, now time.Time, counts *nmiReadCounts) ([]*nmiRead, bool) {
	var subRoster map[string]nmiint.V5Subscription
	if n.pageSubs != nil {
		subRoster = n.pageSubs
	} else if n.subs != nil && !n.subsFallback {
		var err error
		subRoster, err = n.subsOnce(ctx)
		if err != nil {
			if errors.Is(err, nmiint.ErrSubscriptionPaginationIncomplete) && !shouldAbortRead(ctx, err) {
				// A truncated roster page falls back to per-ID GetSubscription
				// reads rather than wedging the batch; gateway outages/503s
				// still abort with ErrProviderUnread.
				n.subsFallback = true
				if n.db != nil && n.db.Log != nil {
					n.db.Log.WarnContext(ctx, "psp reads: NMI bootstrap subscription roster truncated; falling back to per-subscription reads", logx.Err(err))
				}
				subRoster = nil
			} else {
				for _, r := range reads {
					r.out.Err = err
				}
				return nil, true
			}
		}
	}

	fetchSlot := make([]int, len(reads))
	var toFetch []int
	for i, r := range reads {
		if ctx.Err() != nil {
			return nil, true
		}
		if rec, ok := subRoster[r.schedule()]; ok {
			live := !strings.EqualFold(strings.TrimSpace(rec.DelayedCondition), "inactive")
			r.record = rec
			if v := strings.TrimSpace(rec.CustomerVaultID); v != "" {
				r.vault = v
			}
			r.out.Terms = nmiTerms(rec, live, now)
			fetchSlot[i] = -1
			continue
		}
		if n.pageSubs == nil && len(subRoster) > 0 && r.sub.Status == models.StatusEnded && r.sub.PriceID != uuid.Nil && r.sub.StartedAt != nil && (r.vault != "" || n.skipTransactions) {
			r.out.Terms = &reconcile.RemoteSubscription{
				RailSubscriptionID: r.schedule(),
				Status:             reconcile.SubscriptionStatusExpired,
				CustomerID:         r.vault,
			}
			fetchSlot[i] = -1
			continue
		}
		fetchSlot[i] = len(toFetch)
		toFetch = append(toFetch, i)
	}

	type subFetchResult struct {
		rec   nmiint.V5Subscription
		found bool
		err   error
	}
	results := make([]subFetchResult, len(toFetch))
	var abortErr error
	if len(toFetch) > 0 {
		// Preserve live-before-ended ordering (OR-J60-S26): fetch non-canceled
		// schedules to completion before starting canceled schedule probes,
		// keeping up to maxConcurrentScheduleReads concurrency within each wave.
		var liveWave, canceledWave []int
		for j, readIdx := range toFetch {
			if reads[readIdx].sub.Status == models.StatusEnded {
				canceledWave = append(canceledWave, j)
			} else {
				liveWave = append(liveWave, j)
			}
		}
		markOutage := len(toFetch) > 1
		var (
			mu        sync.Mutex
			callCount int
		)
		runWave := func(wave []int) {
			if len(wave) == 0 || abortErr != nil || ctx.Err() != nil {
				return
			}
			fetchCtx, cancelFetch := context.WithCancel(ctx)
			defer cancelFetch()
			jobs := make(chan int, len(wave))
			for _, j := range wave {
				jobs <- j
			}
			close(jobs)
			var wg sync.WaitGroup
			workers := min(maxConcurrentScheduleReads, len(wave))
			for range workers {
				wg.Add(1)
				go func() {
					defer wg.Done()
					for j := range jobs {
						if fetchCtx.Err() != nil {
							return
						}
						r := reads[toFetch[j]]
						rec, found, err := n.client.GetSubscription(fetchCtx, r.schedule())
						mu.Lock()
						if err != nil {
							if abortErr != nil && fetchCtx.Err() != nil && ctx.Err() == nil {
								mu.Unlock()
								return
							}
							callCount++
							wrapped := fmt.Errorf("nmi schedule read: %w", err)
							if shouldAbortScheduleRead(ctx, err) {
								if abortErr == nil {
									if _, isBackoff := reconcile.BackoffUntil(err); !isBackoff && ctx.Err() == nil && (markOutage || errors.Is(err, nmiint.ErrCredentialsRejected)) {
										abortErr = markProviderUnread(ctx, wrapped)
									} else {
										abortErr = wrapped
									}
								}
								results[j] = subFetchResult{err: abortErr}
								cancelFetch()
								mu.Unlock()
								return
							}
							results[j] = subFetchResult{err: wrapped}
						} else {
							callCount++
							results[j] = subFetchResult{rec: rec, found: found}
						}
						mu.Unlock()
					}
				}()
			}
			wg.Wait()
		}
		runWave(liveWave)
		runWave(canceledWave)
		counts.records += callCount
	}

	if abortErr != nil {
		for _, r := range reads {
			if r.out.Err == nil {
				r.out.Err = abortErr
			}
		}
		return nil, true
	}
	if ctx.Err() != nil {
		return nil, true
	}

	held := make([]*nmiRead, 0, len(reads))
	for i, r := range reads {
		slot := fetchSlot[i]
		if slot < 0 {
			held = append(held, r)
			continue
		}
		res := results[slot]
		switch {
		case res.err != nil:
			r.out.Err = res.err
			continue
		case strings.TrimSpace(res.rec.ID) == "":
			// E_RESOURCE_NOT_FOUND / E_NOT_FOUND: NMI never held it under this key.
			r.out.Unheld = true
			continue
		}
		r.record = res.rec
		if v := strings.TrimSpace(res.rec.CustomerVaultID); v != "" {
			r.vault = v
		}
		r.out.Terms = nmiTerms(res.rec, res.found, now)
		held = append(held, r)
	}
	return held, false
}

func (n *nmiPSPReader) mirrorRosterPage(ctx context.Context, page []nmiint.V5Subscription, passStartedAt time.Time) {
	if n.db == nil || n.merchantID == uuid.Nil || n.pspID == uuid.Nil || len(page) == 0 {
		return
	}
	q := n.db.Gen(ctx)
	for _, s := range page {
		rs, err := RemoteSubscription(s, passStartedAt)
		if err != nil {
			continue
		}
		seenAt := passStartedAt
		if mErr := reconcile.MirrorProviderSchedule(ctx, q, n.merchantID, n.pspID, reconcile.ProviderNMI, rs, passStartedAt, reconcile.ObservationSourceRoster, &seenAt); mErr != nil && n.db.Log != nil {
			n.db.Log.WarnContext(ctx, "psp reads: mirroring NMI roster schedule failed", "psp_id", n.pspID, "rail_subscription_id", rs.RailSubscriptionID, logx.Err(mErr))
		}
	}
}

// nmiTerms is NMI's record of a schedule: ended when NMI deleted it (its
// tombstone keeps its plan and start).
func nmiTerms(rec nmiint.V5Subscription, live bool, now time.Time) *reconcile.RemoteSubscription {
	t := reconcile.RemoteSubscription{RailSubscriptionID: strings.TrimSpace(rec.ID), Status: reconcile.SubscriptionStatusExpired, RawStatus: strings.TrimSpace(rec.DelayedCondition),
		CustomerID: strings.TrimSpace(rec.CustomerVaultID), Amount: rec.DeclaredAmount(), Paused: rec.Paused(),
		Raw: reconcile.RawJSON(map[string]any{"source": "nmi_recurring_v5", "subscription": rec})}
	if rec.Plan != nil {
		t.PlanID = strings.TrimSpace(rec.Plan.ID)
		t.IntervalDays, _ = strconv.Atoi(strings.TrimSpace(rec.Plan.DayFrequency))
		t.IntervalMonths, _ = strconv.Atoi(strings.TrimSpace(rec.Plan.MonthFrequency))
	}
	if at, err := rec.Start(); err == nil {
		t.StartedAt = &at
	}
	if live {
		if t.Paused {
			t.Status, t.RawStatus = reconcile.SubscriptionStatusUnknown, "paused"
		} else {
			next, _ := rec.NextBilling()
			entry := nmiRosterEntry(t.RailSubscriptionID, next, now)
			t.Status, t.NextBillingAt = entry.Status, entry.NextBillingAt
		}
	}
	return &t
}

// readTransactions reads every transaction of each schedule's history.
func (n *nmiPSPReader) readTransactions(ctx context.Context, reads []*nmiRead, counts *nmiReadCounts) {
	refs := make([]nmiScheduleRef, len(reads))
	for i, r := range reads {
		refs[i] = nmiScheduleRef{ID: r.schedule(), Vault: r.vault}
	}
	txns, failed := searchSchedules(ctx, n.client, refs, func(string) time.Time { return reconcile.HistoryFloor }, counts)
	for _, r := range reads {
		if err := failed[r.schedule()]; err != nil {
			r.out.Err = fmt.Errorf("nmi transaction search: %w", err)
		}
		r.txns = txns[r.schedule()]
	}
}

// nmiScheduleRef is a schedule and the vault it charges, "" when unknown.
type nmiScheduleRef struct{ ID, Vault string }

type nmiScheduleTransaction struct {
	nmiint.QueryTransaction
	filteredAlone bool // Report requested exactly the schedule of this job.
}

// searchSchedules reads each schedule's transactions changed since its
// since: one search for up to nmiint.MaxQueryIDs schedules whose vaults differ,
// as NMI names no schedule on a transaction and a transaction is the one's
// whose vault it charged. A schedule with no known vault is searched alone,
// as is a batch's schedule with no transaction when the batch held one on a
// vault none of it names.
func searchSchedules(ctx context.Context, client *nmiint.NMIClient, refs []nmiScheduleRef, since func(string) time.Time, counts *nmiReadCounts) (map[string][]nmiScheduleTransaction, map[string]error) {
	out := map[string][]nmiScheduleTransaction{}
	failed := map[string]error{}
	type batch struct {
		ids    []string
		vaults map[string]string // vault -> schedule
	}
	var batches []*batch
	var alone []string
	for _, ref := range refs {
		if ref.Vault == "" {
			alone = append(alone, ref.ID)
			continue
		}
		var into *batch
		for _, b := range batches {
			if _, taken := b.vaults[ref.Vault]; len(b.ids) < nmiint.MaxQueryIDs && !taken {
				into = b
				break
			}
		}
		if into == nil {
			into = &batch{vaults: map[string]string{}}
			batches = append(batches, into)
		}
		into.ids, into.vaults[ref.Vault] = append(into.ids, ref.ID), ref.ID
	}
	completed := map[string]bool{}
	failRemaining := func(abortErr error) {
		if abortErr == nil {
			abortErr = ctx.Err()
		}
		for _, ref := range refs {
			if !completed[ref.ID] && failed[ref.ID] == nil {
				failed[ref.ID] = abortErr
			}
		}
	}
	subBatch := func(ids []string, parentVaults map[string]string) *batch {
		keep := make(map[string]bool, len(ids))
		for _, id := range ids {
			keep[id] = true
		}
		sb := &batch{ids: ids, vaults: make(map[string]string, len(ids))}
		for v, id := range parentVaults {
			if keep[id] {
				sb.vaults[v] = id
			}
		}
		return sb
	}
	for len(batches) > 0 {
		b := batches[0]
		batches = batches[1:]
		if err := ctx.Err(); err != nil {
			failRemaining(err)
			return out, failed
		}
		from := time.Time{}
		named := map[string]bool{}
		for _, id := range b.ids {
			named[id] = true
			if s := since(id); from.IsZero() || s.Before(from) {
				from = s
			}
		}
		counts.searches++
		txns, err := client.ScheduleTransactions(ctx, b.ids, from)
		if err != nil {
			if shouldAbortRead(ctx, err) {
				for _, id := range b.ids {
					failed[id] = err
				}
				failRemaining(err)
				return out, failed
			}
			if len(b.ids) > 1 && isXMLSyntaxError(err) {
				mid := len(b.ids) / 2
				leftIDs, rightIDs := b.ids[:mid], b.ids[mid:]
				var next []*batch
				if len(leftIDs) == 1 {
					alone = append(alone, leftIDs[0])
				} else {
					next = append(next, subBatch(leftIDs, b.vaults))
				}
				if len(rightIDs) == 1 {
					alone = append(alone, rightIDs[0])
				} else {
					next = append(next, subBatch(rightIDs, b.vaults))
				}
				batches = append(next, batches...)
				continue
			}
			for _, id := range b.ids {
				failed[id] = err
			}
			continue
		}
		unplaced := false
		var latestUnplaced time.Time
		for _, t := range txns {
			switch id := t.RecurringScheduleID(); {
			case named[id]:
				out[id] = append(out[id], nmiScheduleTransaction{QueryTransaction: t})
			case b.vaults[t.Vault()] != "":
				out[b.vaults[t.Vault()]] = append(out[b.vaults[t.Vault()]], nmiScheduleTransaction{QueryTransaction: t})
			default:
				unplaced = true
				for _, rt := range normalizeNMITransaction(t) {
					if !rt.OccurredAt.IsZero() && rt.OccurredAt.After(latestUnplaced) {
						latestUnplaced = rt.OccurredAt.UTC()
					}
				}
			}
		}
		for _, id := range b.ids {
			if unplaced && !hasApprovedScheduleCharge(out[id], since(id), latestUnplaced) {
				alone = append(alone, id)
			} else {
				completed[id] = true
			}
		}
	}
	if len(alone) > 0 {
		if err := ctx.Err(); err != nil {
			failRemaining(err)
			return out, failed
		}
		type aloneJob struct {
			id   string
			from time.Time
		}
		fetchCtx, cancelFetch := context.WithCancel(ctx)
		defer cancelFetch()
		jobs := make(chan aloneJob, len(alone))
		for _, id := range alone {
			jobs <- aloneJob{id: id, from: since(id)}
		}
		close(jobs)
		var (
			mu        sync.Mutex
			wg        sync.WaitGroup
			abortErr  error
			callCount int
		)
		workers := min(maxConcurrentScheduleReads, len(alone))
		for range workers {
			wg.Add(1)
			go func() {
				defer wg.Done()
				for job := range jobs {
					if fetchCtx.Err() != nil {
						return
					}
					txns, err := client.ScheduleTransactions(fetchCtx, []string{job.id}, job.from)
					mu.Lock()
					if err != nil {
						if abortErr != nil && fetchCtx.Err() != nil && ctx.Err() == nil {
							mu.Unlock()
							return
						}
						callCount++
						failed[job.id] = err
						if shouldAbortRead(ctx, err) {
							if abortErr == nil {
								abortErr = err
							}
							cancelFetch()
							mu.Unlock()
							return
						}
					} else {
						callCount++
						rows := make([]nmiScheduleTransaction, len(txns))
						for i, t := range txns {
							rows[i] = nmiScheduleTransaction{QueryTransaction: t, filteredAlone: true}
						}
						out[job.id] = rows
						completed[job.id] = true
					}
					mu.Unlock()
				}
			}()
		}
		wg.Wait()
		counts.alone += callCount
		if abortErr != nil {
			failRemaining(abortErr)
			return out, failed
		}
		if err := ctx.Err(); err != nil {
			failRemaining(err)
			return out, failed
		}
	}
	return out, failed
}

// hasApprovedScheduleCharge reports whether txns already holds an approved
// charge at or after both from and latestUnplaced, so an unplaced renewal on
// an updated vault is never dropped behind an earlier decline or older sale.
func hasApprovedScheduleCharge(txns []nmiScheduleTransaction, from, latestUnplaced time.Time) bool {
	if len(txns) == 0 || latestUnplaced.IsZero() {
		return false
	}
	cutoff := from.UTC()
	if latestUnplaced.After(cutoff) {
		cutoff = latestUnplaced.UTC()
	}
	for _, t := range txns {
		for _, rt := range normalizeNMITransaction(t.QueryTransaction) {
			if (rt.Type == reconcile.TransactionTypeSale || rt.Type == reconcile.TransactionTypeSettlement) &&
				rt.Success && !rt.OccurredAt.IsZero() && !rt.OccurredAt.UTC().Before(cutoff) {
				return true
			}
		}
	}
	return false
}

// vaultCard is one card of a vault: what linking a subscription needs and
// nothing of its holder.
type vaultCard struct {
	BillingID string
	Priority  *int
	Card      models.Card
	// Complete: NMI states its brand, last four and expiry.
	Complete bool
}

// vaultCardsOf is the cards of an NMI vault customer.
func vaultCardsOf(c nmiint.V5Customer) []vaultCard {
	out := make([]vaultCard, 0, len(c.Billing))
	for _, b := range c.Billing {
		card, err := NMIVaultCard(c, b.ID)
		out = append(out, vaultCard{BillingID: strings.TrimSpace(b.ID), Priority: b.Priority, Card: card, Complete: err == nil})
	}
	return out
}

// primaryCard is the vault's priority-1 card, else its first.
func primaryCard(cards []vaultCard) *vaultCard {
	for i := range cards {
		if cards[i].Priority != nil && *cards[i].Priority == 1 {
			return &cards[i]
		}
	}
	if len(cards) > 0 {
		return &cards[0]
	}
	return nil
}

const streamVaultConcurrency = 4

// cardsComplete reports whether every stored card on the vault already carries
// brand, last four, expiry, and verified sync_status.
func cardsComplete(methods []gen.BillingPaymentMethod) bool {
	if len(methods) == 0 {
		return false
	}
	for _, m := range methods {
		if models.NormalizeSyncStatus(m.SyncStatus) != models.SyncStatusVerified ||
			strings.TrimSpace(models.DerefStr(m.CardBrand)) == "" ||
			strings.TrimSpace(models.DerefStr(m.CardLast4)) == "" ||
			m.CardExpMonth == nil || *m.CardExpMonth < 1 || *m.CardExpMonth > 12 ||
			m.CardExpYear == nil || *m.CardExpYear <= 0 {
			return false
		}
	}
	return true
}

func cacheableVaultRead(vr *vaultRead) bool {
	return vr != nil && vr.err == nil
}

// readCards reads each schedule's vault once: for the cards OpenRails
// stores on it, as NMI now holds them, and for the card a subscription that
// names none bills (the vault's primary entry). Vault metadata is fetched via
// bounded concurrent single-vault GetCustomer calls (deduplicated per batch
// and optional per-pass sharedVaultReads) without ever buffering the full
// /v5/customers roster in RAM; bulk card hydration runs asynchronously via
// StepVaultHydration.
func (n *nmiPSPReader) readCards(ctx context.Context, reads []*nmiRead, counts *nmiReadCounts) {
	// Step 1: sequential DB lookups (never issue concurrent pgx queries on the
	// pinned merchant connection).
	type pendingCardRead struct {
		read    *nmiRead
		methods []gen.BillingPaymentMethod
	}
	var pending []pendingCardRead
	var neededVaults []string
	seenVault := map[string]bool{}
	for _, r := range reads {
		if ctx.Err() != nil {
			return
		}
		if r.out.Err != nil || r.vault == "" {
			continue
		}
		var methods []gen.BillingPaymentMethod
		var err error
		if n.methodsLookup != nil {
			methods, err = n.methodsLookup(ctx, r.sub, r.vault)
		} else {
			methods, err = n.db.Gen(ctx).ListVaultPaymentMethods(ctx, gen.ListVaultPaymentMethodsParams{MerchantID: r.sub.MerchantID, PspID: r.sub.PspID, RailCustomerRef: r.vault})
		}
		if err != nil {
			r.out.Err = err
			continue
		}
		if len(methods) == 0 && r.sub.PaymentMethodID != nil {
			continue
		}
		if r.sub.Status == models.StatusEnded && r.sub.PaymentMethodID != nil && cardsComplete(methods) {
			continue
		}
		if r.sub.Status == models.StatusEnded && r.out.Terms != nil && r.out.Terms.Status == reconcile.SubscriptionStatusExpired && len(methods) == 0 {
			// An ended subscription has no card to read. Linking its vault's card would fabricate one.
			continue
		}
		if n.streamCards && r.out.Terms != nil && r.out.Terms.Status == reconcile.SubscriptionStatusExpired && len(methods) == 0 {
			continue
		}
		pending = append(pending, pendingCardRead{read: r, methods: methods})
		if !seenVault[r.vault] {
			seenVault[r.vault] = true
			neededVaults = append(neededVaults, r.vault)
		}
	}
	if len(pending) == 0 {
		return
	}

	// Step 2: pure-HTTP targeted GetCustomer vault reads.
	results := make(map[string]*vaultRead, len(neededVaults))
	var missing []string
	for _, vault := range neededVaults {
		if n.sharedVaultReads != nil {
			if prev := n.sharedVaultReads[vault]; prev != nil {
				results[vault] = prev
				continue
			}
		}
		missing = append(missing, vault)
	}
	if len(missing) > 0 {
		fetchCtx, cancelFetch := context.WithCancel(ctx)
		defer cancelFetch()
		jobs := make(chan string, len(missing))
		for _, vault := range missing {
			jobs <- vault
		}
		close(jobs)
		var (
			mu        sync.Mutex
			wg        sync.WaitGroup
			abortErr  error
			fetched   = make(map[string]*vaultRead, len(missing))
			callCount int
		)
		workers := min(streamVaultConcurrency, len(missing))
		for range workers {
			wg.Add(1)
			go func() {
				defer wg.Done()
				for vault := range jobs {
					if fetchCtx.Err() != nil {
						return
					}
					customer, found, err := n.client.GetCustomer(fetchCtx, vault)
					mu.Lock()
					callCount++
					if err != nil {
						wrapped := fmt.Errorf("nmi vault read: %w", err)
						if shouldAbortRead(ctx, err) {
							if abortErr == nil {
								abortErr = wrapped
							}
							cancelFetch()
							mu.Unlock()
							return
						}
						if fetchCtx.Err() != nil && ctx.Err() == nil {
							mu.Unlock()
							return
						}
						fetched[vault] = &vaultRead{err: wrapped}
					} else {
						fetched[vault] = &vaultRead{cards: vaultCardsOf(customer), found: found}
					}
					mu.Unlock()
				}
			}()
		}
		wg.Wait()
		counts.vaultCards += callCount
		for vault, vr := range fetched {
			results[vault] = vr
			if n.sharedVaultReads != nil && cacheableVaultRead(vr) {
				n.sharedVaultReads[vault] = vr
			}
		}
		if abortErr != nil {
			for _, p := range pending {
				if results[p.read.vault] == nil {
					p.read.out.Err = abortErr
				}
			}
			return
		}
	}

	// Step 3: sequential assignment to outputs.
	for _, p := range pending {
		if ctx.Err() != nil {
			return
		}
		r := p.read
		v := results[r.vault]
		if v == nil {
			continue
		}
		if v.err != nil {
			r.out.Err = v.err
			if shouldAbortRead(ctx, v.err) {
				return
			}
			continue
		}
		if !v.found {
			for _, m := range p.methods {
				r.out.Cards = append(r.out.Cards, reconcile.PSPCard{PaymentMethodID: m.ID, Unconfirmed: true})
			}
			continue
		}
		for _, m := range p.methods {
			// A card stored with no entry is the vault's primary one.
			var held *vaultCard
			if ref := strings.TrimSpace(models.DerefStr(m.RailMethodRef)); ref == "" {
				held = primaryCard(v.cards)
			} else {
				for i := range v.cards {
					if v.cards[i].BillingID == ref {
						held = &v.cards[i]
						break
					}
				}
			}
			if held != nil && held.Complete {
				r.out.Cards = append(r.out.Cards, reconcile.PSPCard{PaymentMethodID: m.ID, Card: held.Card})
			} else {
				r.out.Cards = append(r.out.Cards, reconcile.PSPCard{PaymentMethodID: m.ID, Unconfirmed: true})
			}
		}
		if r.sub.PaymentMethodID == nil {
			if p := primaryCard(v.cards); p != nil && p.Complete {
				r.out.Billed = &reconcile.PSPBilledCard{CustomerRef: r.vault, MethodRef: p.BillingID, Card: p.Card}
			}
		}
	}
}

// NewPSPReader constructs the NMI batch reconcile.PSPReader for a PSP. When
// bootstrap is true and vaults is non-nil, live schedules are read from NMI's
// paged subscription roster cache rather than one schedule per request.
func NewPSPReader(client *nmiint.NMIClient, database *db.DB, vaults *vaultRosters, merchantID, psp uuid.UUID, bootstrap bool, now func() time.Time) reconcile.PSPReader {
	if client == nil {
		return nil
	}
	clock := func() time.Time {
		if now != nil {
			return now()
		}
		return time.Now().UTC() //openrails:clock fallback only when caller omits clock
	}
	if vaults != nil {
		vaults.evictExpired(clock())
	}
	r := &nmiPSPReader{
		client:      client,
		db:          database,
		rosterCache: vaults,
		merchantID:  merchantID,
		pspID:       psp,
		clock:       clock,
		bootstrap:   bootstrap,
	}
	if bootstrap && vaults != nil {
		r.subs = func(ctx context.Context) (map[string]nmiint.V5Subscription, error) {
			return vaults.nmiSubs(ctx, client, merchantID, psp, clock())
		}
	}
	return r
}

const (
	// vaultRosterTTL is how long an actively used paged bootstrap roster serves
	// a drain: each hit slides the idle deadline forward up to
	// vaultRosterMaxAge so multi-hour drains avoid re-paging mid-flight while
	// idle entries expire naturally.
	vaultRosterTTL = 12 * time.Hour
	// vaultRosterMaxAge caps the total lifetime of a paged bootstrap roster
	// even under continuous sliding hits.
	vaultRosterMaxAge = 24 * time.Hour
)

// vaultRosters keeps, per merchant and PSP, the live subscription roster a
// bootstrap paged. Customer vault metadata is never buffered whole in RAM;
// background hydration streams GET /v5/customers page-by-page instead.
type vaultRosters struct {
	mu       sync.Mutex
	subsByID map[[2]uuid.UUID]*subRoster
}

type subRoster struct {
	created  time.Time
	at       time.Time
	subs     map[string]nmiint.V5Subscription
	walked   bool
	streamed bool
}

func rosterExpired(created, lastHit, now time.Time) bool {
	return now.Sub(lastHit) >= vaultRosterTTL || now.Sub(created) >= vaultRosterMaxAge
}

func (r *vaultRosters) evictExpired(now time.Time) {
	r.mu.Lock()
	r.evictExpiredLocked(now)
	r.mu.Unlock()
}

func (r *vaultRosters) evictExpiredLocked(now time.Time) {
	for k, v := range r.subsByID {
		if rosterExpired(v.created, v.at, now) {
			delete(r.subsByID, k)
		}
	}
}

func (r *vaultRosters) cachedSubs(merchantID, psp uuid.UUID, now time.Time) (map[string]nmiint.V5Subscription, bool) {
	subs, _, _, ok := r.cachedSubsMeta(merchantID, psp, now)
	return subs, ok
}

func (r *vaultRosters) cachedSubsMeta(merchantID, psp uuid.UUID, now time.Time) (map[string]nmiint.V5Subscription, bool, bool, bool) {
	if r == nil {
		return nil, false, false, false
	}
	key := [2]uuid.UUID{merchantID, psp}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.evictExpiredLocked(now)
	if kept := r.subsByID[key]; kept != nil {
		kept.at = now
		return kept.subs, kept.walked, kept.streamed, true
	}
	return nil, false, false, false
}

func (r *vaultRosters) putSubs(merchantID, psp uuid.UUID, subs map[string]nmiint.V5Subscription, now time.Time) {
	r.putSubsMeta(merchantID, psp, subs, false, false, now)
}

func (r *vaultRosters) putSubsMeta(merchantID, psp uuid.UUID, subs map[string]nmiint.V5Subscription, walked, streamed bool, now time.Time) {
	if r == nil {
		return
	}
	key := [2]uuid.UUID{merchantID, psp}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.evictExpiredLocked(now)
	if r.subsByID == nil {
		r.subsByID = map[[2]uuid.UUID]*subRoster{}
	}
	r.subsByID[key] = &subRoster{created: now, at: now, subs: subs, walked: walked, streamed: streamed}
}

// nmiSubs is the PSP's live NMI subscription roster, paged whole
// (GET /v5/subscriptions, 50 a page with adaptive timeout halving) when none
// younger than vaultRosterTTL / vaultRosterMaxAge is kept.
func (r *vaultRosters) nmiSubs(ctx context.Context, client *nmiint.NMIClient, merchantID, psp uuid.UUID, now time.Time) (map[string]nmiint.V5Subscription, error) {
	if subs, ok := r.cachedSubs(merchantID, psp, now); ok {
		return subs, nil
	}
	roster, err := readNMIRoster(nmiint.Bulk(ctx), client)
	if err != nil {
		return nil, fmt.Errorf("nmi schedule roster: %w", err)
	}
	subs := make(map[string]nmiint.V5Subscription, len(roster))
	for _, s := range roster {
		if id := strings.TrimSpace(s.ID); id != "" {
			subs[id] = s
		}
	}
	r.putSubs(merchantID, psp, subs, now)
	return subs, nil
}

// NMIReader is the merchant's armed NMI client and the PSP it reads.
func nmiReader(armed reconcile.MerchantPullClients) (*nmiint.NMIClient, uuid.UUID) {
	p, ok := armed.Probers[reconcile.ProviderNMI].(*SubscriptionProber)
	if !ok || p.Client == nil {
		return nil, uuid.Nil
	}
	return p.Client, armed.Coverage[reconcile.ProviderNMI].Binding.ID
}

func nmiRosterEntry(id string, next time.Time, now time.Time) reconcile.RemoteSubscription {
	entry := reconcile.RemoteSubscription{RailSubscriptionID: id, Status: reconcile.SubscriptionStatusUnknown}
	if !next.IsZero() {
		n := next
		entry.NextBillingAt = &n
		entry.Status = reconcile.SubscriptionStatusActive
		if next.Before(now.Truncate(24 * time.Hour)) {
			entry.Status = reconcile.SubscriptionStatusPastDue
		}
	}
	return entry
}

// vaultsOf maps each row to the NMI vault its stored card lives in.
func vaultsOf(ctx context.Context, database *db.DB, subs []*models.Subscription) (map[uuid.UUID]string, error) {
	mid, err := merchant.Require(ctx)
	if err != nil {
		return nil, err
	}
	ids := make([]uuid.UUID, 0, len(subs))
	for _, s := range subs {
		ids = append(ids, s.ID)
	}
	rows, err := database.Gen(ctx).ListSubscriptionVaultRefs(ctx, gen.ListSubscriptionVaultRefsParams{MerchantID: mid.UUID(), Ids: ids})
	if err != nil {
		return nil, fmt.Errorf("verify: load vaults: %w", err)
	}
	out := map[uuid.UUID]string{}
	for _, row := range rows {
		out[row.ID] = strings.TrimSpace(row.RailCustomerRef)
	}
	return out, nil
}

func remoteSale(sale nmiint.SaleAction, railSubID string) (reconcile.RemoteTransaction, error) {
	if err := moneyutil.RequireFiatCurrency(sale.Currency); err != nil {
		return reconcile.RemoteTransaction{}, err
	}
	if sale.At.IsZero() {
		return reconcile.RemoteTransaction{}, errors.New("NMI sale has no readable action time")
	}
	amount, err := moneyutil.DecimalToRailMinor(sale.Currency, sale.Amount)
	if err != nil {
		return reconcile.RemoteTransaction{}, err
	}
	t := reconcile.RemoteTransaction{TransactionID: sale.TransactionID, SubscriptionID: railSubID, Type: reconcile.TransactionTypeSale, Success: sale.Success,
		AmountCents: int64(amount), Currency: sale.Currency, OccurredAt: sale.At, Answer: sale.Evidence, CustomerRef: sale.Vault}
	if !sale.Success {
		t.Type, t.DeclineReason, t.DeclineCode = reconcile.TransactionTypeDecline, sale.Evidence.Text, sale.Evidence.Code
	}
	return t, nil
}

func minTime(a, b time.Time) time.Time {
	if a.Before(b) {
		return a
	}
	return b
}

func maxTime(a, b time.Time) time.Time {
	if a.After(b) {
		return a
	}
	return b
}
