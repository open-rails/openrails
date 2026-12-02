package reconcile

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/rivertype"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/convergejob"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/failures"
	"github.com/open-rails/openrails/internal/integrations/nmi"
	"github.com/open-rails/openrails/internal/logx"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/modules/attempts"
	"github.com/open-rails/openrails/internal/modules/mrrhistory"
	"github.com/open-rails/openrails/internal/modules/paymentmethods"
	"github.com/open-rails/openrails/internal/modules/subscriptions"
	"github.com/open-rails/openrails/internal/shared/uuidutil"
	"github.com/open-rails/openrails/internal/subscriptionlog"
	"github.com/open-rails/openrails/internal/wakejobs"
)

// What OpenRails must read of a subscription at its PSP waits in psp_reads,
// never read inline: one job per PSP reads the due rows, oldest first, in
// its rail's batches (PSPReader), paced per account. Whatever the rail, the
// read settles through the same writers and decider.

// PSPReadImport is a subscription an import landed: what its source did not
// know (price, start, end) and its history (charges, declines, refunds,
// chargebacks, its card) are read from its provider.
const PSPReadImport = "import"

// PSPReadResolveSchedule is a subscription a book named only by one of its
// charges (no rail_subscription_id): the read finds the schedule that charge
// billed (ResolveImportedSchedule), or refuses it (ImportUnreadable).
const PSPReadResolveSchedule = "resolve_schedule"

// PSPReadRequested is a subscription a person asked to read now
// (QueueRequestedReads).
const PSPReadRequested = "requested"

// PSPReadRoster is a live provider subscription the roster walk landed.
const PSPReadRoster = "roster"

// MaxRequestedReads bounds the subscriptions one request reads.
const MaxRequestedReads = 1000

// QueueRequestedReads queues a read now of the PSP's subscriptions a person
// named, by id or by customer, in d's transaction, and answers how many it
// queued. Only a rail with a batch reader (NMI) reads them.
func QueueRequestedReads(ctx context.Context, d *db.DB, merchantID, psp uuid.UUID, subscriptions, customers []uuid.UUID, now time.Time) (int, error) {
	ids, err := d.Gen(ctx).ListReadableSubscriptions(ctx, gen.ListReadableSubscriptionsParams{MerchantID: merchantID, PspID: psp,
		Ids: append([]uuid.UUID{}, subscriptions...), CustomerIds: append([]uuid.UUID{}, customers...), RowLimit: MaxRequestedReads})
	if err != nil {
		return 0, err
	}
	_, err = queuePSPReads(ctx, d, merchantID, PSPReadRequested, ids, now)
	return len(ids), err
}

// KindPSPReads reads one PSP's due rows.
const KindPSPReads = "openrails.psp_reads"

// pspReadsPerRun bounds one run of a PSP's job; it continues while rows are due.
const pspReadsPerRun = 1000

// bootstrapRows is the most rows a run reads as live reads do, a record at a
// time; a larger run is a bootstrap's.
const bootstrapRows = 100

// PSPReadsArgs names the PSP whose due rows a job reads.
type PSPReadsArgs struct {
	MerchantID uuid.UUID `json:"merchant_id" river:"unique"`
	PSPID      uuid.UUID `json:"psp_id" river:"unique"`
	// Again follows a run that was running when a read was queued: that run
	// may have checked its queue before the read, so this one reads after it.
	Again bool `json:"again,omitzero" river:"unique"`
}

func (PSPReadsArgs) Kind() string { return KindPSPReads }

// InsertOpts: one job per PSP, so its reads keep one pace.
func (PSPReadsArgs) InsertOpts() river.InsertOpts {
	return river.InsertOpts{Queue: "billing", UniqueOpts: river.UniqueOpts{ByArgs: true, ByState: []rivertype.JobState{
		rivertype.JobStateAvailable, rivertype.JobStatePending, rivertype.JobStateRunning,
		rivertype.JobStateRetryable, rivertype.JobStateScheduled}}}
}

// A PSPReader reads one PSP's subscriptions at its provider, as many to a
// request as the provider allows. It writes nothing.
type PSPReader interface {
	// Batch is the most subscriptions one Read takes.
	Batch() int
	// Read answers what the provider holds of each of subs, by id; one it
	// could not read has Err set.
	Read(ctx context.Context, subs []*models.Subscription, now time.Time) map[uuid.UUID]*PSPRead
	// ChargeSchedules answers, by transaction id, the schedule each charge
	// billed, as the provider's record of it names it or its attachment rule
	// ties it, "" for neither. A charge the provider does not hold is absent.
	ChargeSchedules(ctx context.Context, charges []string) (map[string]string, error)
}

// PSPRead is what a provider holds of one subscription.
type PSPRead struct {
	// Terms is the provider's record of it, live or ended: its start, plan,
	// amount and customer. Nil when the provider holds none.
	Terms *RemoteSubscription
	// Unheld: the provider answers it holds no such subscription under this
	// account, which proves nothing of it.
	Unheld bool
	// Snapshot is the decider's evidence: the record while live (none when
	// the provider ended it) and every transaction of its history.
	Snapshot *RemoteSnapshot
	// Cards are the provider's current details of the cards OpenRails holds
	// on its customer.
	Cards []PSPCard
	// Billed is the card the provider bills it on, read for a subscription
	// that names none.
	Billed *PSPBilledCard
	Err    error
}

// PSPBilledCard is the provider's card a subscription bills: its customer
// and method references there, and its details.
type PSPBilledCard struct {
	CustomerRef, MethodRef string
	Card                   models.Card
}

// PSPCard is a stored card as its provider now holds it.
type PSPCard struct {
	PaymentMethodID uuid.UUID
	Card            models.Card
	// EventRef names the provider's state of the card: a read that finds it
	// unchanged changes nothing.
	EventRef string
}

// pspReader is the batch reader of a PSP's rail, nil for a rail without one
// yet: its rows wait.
func (v *Verifier) pspReader(provider Provider, armed MerchantPullClients, merchantID, psp uuid.UUID, bootstrap bool) PSPReader {
	if provider == ProviderNMI {
		return v.nmiReader(armed, merchantID, psp, bootstrap)
	}
	if prober := armed.Probers[provider]; prober != nil {
		return probePSPReader{provider: provider, psp: psp, prober: prober, fetcher: armed.Fetchers[provider]}
	}
	return nil
}

// pspReadBackoff is how long a row whose read failed waits: an hour,
// doubling to a day.
func pspReadBackoff(attempts int32) time.Duration {
	return min(time.Hour<<min(attempts, 5), 24*time.Hour)
}

// QueuePSPReads queues a read of each of ids for reason, due now, and runs
// its PSP's job, in d's transaction. Nothing is read here.
func QueuePSPReads(ctx context.Context, d *db.DB, merchantID uuid.UUID, reason string, ids []uuid.UUID, now time.Time) error {
	_, err := queuePSPReads(ctx, d, merchantID, reason, ids, now)
	return err
}

// queuePSPReads is QueuePSPReads answering the PSPs whose reads it queued.
func queuePSPReads(ctx context.Context, d *db.DB, merchantID uuid.UUID, reason string, ids []uuid.UUID, now time.Time) ([]uuid.UUID, error) {
	if len(ids) == 0 {
		return nil, nil
	}
	rows, err := d.Gen(ctx).QueuePSPReads(ctx, gen.QueuePSPReadsParams{Reason: reason, DueAt: now, MerchantID: merchantID, Ids: ids})
	if err != nil {
		return nil, err
	}
	var psps []uuid.UUID
	for _, psp := range rows {
		if slices.Contains(psps, psp) {
			continue
		}
		psps = append(psps, psp)
		if err := WakePSPReads(ctx, d, merchantID, psp); err != nil {
			return nil, fmt.Errorf("queue the PSP's reads: %w", err)
		}
	}
	return psps, nil
}

// WakePSPReads runs the PSP's reads job now, in d's transaction: one asleep
// until a later row is due is woken; one running, which may have checked its
// queue already, is followed by another run (Again), which waits for it.
func WakePSPReads(ctx context.Context, d *db.DB, merchantID, psp uuid.UUID) error {
	res, err := d.InsertRiverJobTx(ctx, d.Tx(), PSPReadsArgs{MerchantID: merchantID, PSPID: psp}, nil)
	if err != nil || res == nil || !res.UniqueSkippedAsDuplicate || res.Job == nil {
		return err
	}
	if res.Job.State == rivertype.JobStateRunning {
		return d.QueueRiverJobNowTx(ctx, d.Tx(), PSPReadsArgs{MerchantID: merchantID, PSPID: psp, Again: true}, nil)
	}
	// Asleep until a later row is due (scheduled, retrying, or a short
	// snooze River keeps available): it runs now.
	return d.RetryRiverJobTx(ctx, d.Tx(), res.Job.ID)
}

// QueueImportReads queues a read of each of ids an import landed whose rail
// has a batch reader (NMI), in d's transaction, and answers the PSPs read.
func QueueImportReads(ctx context.Context, d *db.DB, merchantID uuid.UUID, ids []uuid.UUID, now time.Time) ([]uuid.UUID, error) {
	if len(ids) == 0 {
		return nil, nil
	}
	rows, err := d.Gen(ctx).ListSubscriptionRails(ctx, gen.ListSubscriptionRailsParams{MerchantID: merchantID, Ids: ids})
	if err != nil {
		return nil, err
	}
	var queued []uuid.UUID
	for _, r := range rows {
		if r.Rail == string(models.RailNMI) && r.RailSubscriptionID != nil {
			queued = append(queued, r.ID)
		}
	}
	return queuePSPReads(ctx, d, merchantID, PSPReadImport, queued, now)
}

// OpenImportedEpisodes makes each PSP a book queued reads of stale from the
// book's as_of, in d's transaction: what OpenRails records of it is complete
// through no later instant until the reads are done and its catch-up ends
// the episode with what they found.
func OpenImportedEpisodes(ctx context.Context, d *db.DB, merchantID uuid.UUID, psps []uuid.UUID, asOf time.Time) error {
	if len(psps) == 0 {
		return nil
	}
	return d.Gen(ctx).OpenImportedPSPEpisodes(ctx, gen.OpenImportedPSPEpisodesParams{MerchantID: merchantID, PspIds: psps, AsOf: asOf.UTC()})
}

// ReadQueued reads up to pspReadsPerRun of the PSP's due rows in its rail's
// batches and answers how long until its next row is due, on the Verifier's
// clock, nil when none waits. A row
// whose read failed is due again after its backoff, its error kept on it; a
// PSP that cannot be read leaves its rows waiting an hour.
func (v *Verifier) ReadQueued(ctx context.Context, mid billing.MerchantID, psp uuid.UUID) (*time.Duration, error) {
	return v.readQueued(ctx, mid, psp, false)
}

func (v *Verifier) readQueued(ctx context.Context, mid billing.MerchantID, psp uuid.UUID, manual bool) (*time.Duration, error) {
	v.init()
	var next *time.Time
	var backoff *time.Time
	err := v.DB.RunInMerchantConn(merchant.WithID(ctx, mid), func(ctx context.Context) error {
		now := v.Clock.Now().UTC()
		armed, provider, arming := v.Builder.ArmPSP(ctx, mid, psp)
		if arming == PSPArmingUnavailable {
			return fmt.Errorf("psp reads %s: %w", psp, ErrPSPConfigUnavailable)
		}
		q := v.DB.Gen(ctx)
		due, err := q.ListDuePSPReads(ctx, gen.ListDuePSPReadsParams{MerchantID: mid.UUID(), PspID: psp, Now: now, RowLimit: pspReadsPerRun})
		if err != nil {
			return err
		}
		// A run of many rows is a bootstrap's: its reader may read the
		// provider's rosters whole, once, rather than a record at a time.
		reader := v.pspReader(provider, armed, mid.UUID(), psp, len(due) > bootstrapRows)
		if arming != PSPArmed || reader == nil {
			v.Log.WarnContext(ctx, "psp reads: the PSP cannot be read; its rows wait", "psp_id", psp, "rail", provider, "armed", arming == PSPArmed)
			at := now.Add(time.Hour)
			next = &at
			return nil
		}
		// A large manual refresh can read the live roster whole. An
		// omitted schedule still needs its own record or tombstone.
		if nmiReader, ok := reader.(*nmiPSPReader); ok && manual && len(due) > 200 {
			roster, err := nmiReader.rosterOnce(ctx)
			if err != nil {
				return err
			}
			nmiReader.rosterByID = make(map[string]nmi.V5Subscription, len(roster))
			for _, record := range roster {
				nmiReader.rosterByID[record.ID] = record
			}
		}
		// The drain that ends an import's reads walks the PSP's roster.
		imported := slices.ContainsFunc(due, func(r gen.ListDuePSPReadsRow) bool { return r.Imported })
		preparatory := slices.ContainsFunc(due, func(r gen.ListDuePSPReadsRow) bool { return r.Preparatory })
		lc := v.lifecycle()
		var roster []RemoteSubscription
		for len(due) > 0 {
			n := min(len(due), reader.Batch())
			read, err := v.readBatch(ctx, lc, reader, provider, psp, due[:n], now, manual)
			if until, ok := BackoffUntil(err); ok {
				// The provider's pacing holds the account: the run stops, its
				// rows still due, and sleeps until it may read again.
				backoff = &until
				break
			}
			if err != nil {
				return err
			}
			roster = append(roster, read...)
			due = due[n:]
		}
		// Terms a read could not accept (its price disagrees) are each a
		// finding of this pass over the PSP's unresolved schedules.
		if backoff != nil {
			return nil
		}
		if len(roster) > 0 {
			w := &PGLocalWriter{DB: v.DB, Now: func() time.Time { return now }}
			if _, err := w.AcceptProviderSchedules(ctx, psp, &RemoteSnapshot{Provider: provider, FetchedAt: now, Subscriptions: roster}, false, nil); err != nil {
				v.Log.WarnContext(ctx, "psp reads: provider schedules not accepted", "psp_id", psp, logx.Err(err))
			}
		}
		at, err := q.NextPSPReadDue(ctx, gen.NextPSPReadDueParams{MerchantID: mid.UUID(), PspID: psp})
		switch {
		case err == nil:
			next = &at
		case !errors.Is(err, pgx.ErrNoRows):
			return err
		}
		if !preparatory {
			return nil
		}
		if _, err := q.NextPreparatoryPSPReadDue(ctx, gen.NextPreparatoryPSPReadDueParams{MerchantID: mid.UUID(), PspID: psp}); !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
		// The import's queued reads finished. Its roster gaps land before
		// the history deals with their charges. Inconclusive verifications
		// keep waiting independently of this initial read.
		var landed []uuid.UUID
		var gaps []string
		if imported {
			landed, gaps = v.walkRoster(ctx, reader, mid, psp, now)
		}
		return v.DB.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
			txdb := v.DB.NewWithPgxTx(tx)
			if err := queueRosterGaps(ctx, txdb, mid.UUID(), psp, provider, landed, gaps, now); err != nil {
				return err
			}
			// A new import or request may have been queued during the walk.
			if at, err := txdb.Gen(ctx).NextPreparatoryPSPReadDue(ctx, gen.NextPreparatoryPSPReadDueParams{MerchantID: mid.UUID(), PspID: psp}); err == nil {
				if next == nil || at.Before(*next) {
					next = &at
				}
				return nil
			} else if !errors.Is(err, pgx.ErrNoRows) {
				return err
			}
			if err := queuePSPHistory(ctx, txdb, mid.UUID(), psp); err != nil {
				return err
			}
			return txdb.QueueRiverJobNowTx(ctx, tx, CatchUpArgs{MerchantID: mid.UUID(), PSPID: psp}, nil)
		})
	})
	if err != nil {
		return nil, err
	}
	if backoff != nil {
		// A backoff is the pacing's, on the wall clock.
		wait := max(time.Until(*backoff), time.Second)
		return &wait, nil
	}
	if next == nil {
		return nil, nil
	}
	wait := max(next.Sub(v.Clock.Now()), 0)
	return &wait, nil
}

// A PSPRosterWalker reads its provider's live roster whole and lands what
// the book lacks.
type PSPRosterWalker interface {
	// WalkRoster lands each live subscription the book neither holds nor
	// parks that it can land on its customer, and answers those it landed
	// and those it left to converge.
	WalkRoster(ctx context.Context, psp uuid.UUID, now time.Time) (landed []uuid.UUID, converge []string, err error)
}

// RosterWalkInterval is how often the daily read walks a PSP's roster; an
// import's drain walks it whatever the interval.
const RosterWalkInterval = 24 * time.Hour

// rosterWalkSlack lets a daily read that runs a little early still walk.
const rosterWalkSlack = time.Hour

// walkRoster walks the PSP's roster, when its reader reads one and the PSP
// is not archived (it takes no new subscriptions; its own drain through
// their reads), and marks the walk (psp_refresh_watermarks, roster). A gap
// the walk cannot land is converged as a webhook naming it would be:
// converge parks it on its cause (an unmapped plan, a provider customer
// linked to no customer) with that cause's finding, and a fix of the cause
// wakes it. Absence from the roster ends nothing; a roster not read is not
// marked, and the next daily read walks it.
func (v *Verifier) walkRoster(ctx context.Context, reader PSPReader, mid billing.MerchantID, psp uuid.UUID, now time.Time) ([]uuid.UUID, []string) {
	w, ok := reader.(PSPRosterWalker)
	if !ok || v.pspArchived(ctx, mid, psp) {
		return nil, nil
	}
	landed, gaps, err := w.WalkRoster(ctx, psp, now)
	if err != nil {
		v.Log.WarnContext(ctx, "psp reads: the PSP's roster was not walked; its gaps wait for the next walk", "psp_id", psp, logx.Err(err))
	} else if err := v.DB.Gen(ctx).UpsertPSPRosterMark(ctx, gen.UpsertPSPRosterMarkParams{MerchantID: mid.UUID(), PspID: psp, WatermarkAt: now}); err != nil {
		v.Log.WarnContext(ctx, "psp reads: the roster walk was not marked; the next daily read walks it again", "psp_id", psp, logx.Err(err))
	}
	if len(landed)+len(gaps) > 0 {
		v.Log.InfoContext(ctx, "psp reads: live provider subscriptions the book lacked", "psp_id", psp, "landed", len(landed), "converged", len(gaps))
	}
	return landed, gaps
}

// walkRosterDaily walks the PSP's roster when a day has passed since its
// last walk, or it was never walked, and queues what the walk found.
func (v *Verifier) walkRosterDaily(ctx context.Context, armed MerchantPullClients, provider Provider, mid billing.MerchantID, psp uuid.UUID, now time.Time) error {
	last, err := v.DB.Gen(ctx).GetPSPRosterMark(ctx, gen.GetPSPRosterMarkParams{MerchantID: mid.UUID(), PspID: psp})
	switch {
	case err == nil && now.Before(last.Add(RosterWalkInterval-rosterWalkSlack)):
		return nil
	case err != nil && !errors.Is(err, pgx.ErrNoRows):
		return err
	}
	reader := v.pspReader(provider, armed, mid.UUID(), psp, false)
	if reader == nil {
		return nil
	}
	landed, gaps := v.walkRoster(ctx, reader, mid, psp, now)
	if len(landed)+len(gaps) == 0 {
		return nil
	}
	return v.DB.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		return queueRosterGaps(ctx, v.DB.NewWithPgxTx(tx), mid.UUID(), psp, provider, landed, gaps, now)
	})
}

// queueRosterGaps converges each gap a walk could not land and queues a read
// of each it landed, in d's transaction.
func queueRosterGaps(ctx context.Context, d *db.DB, merchantID, psp uuid.UUID, provider Provider, landed []uuid.UUID, gaps []string, now time.Time) error {
	for _, ref := range gaps {
		if err := wakejobs.Enqueue(ctx, wakejobs.Tx{DB: d}, wakejobs.SubscriptionConvergeArgs{MerchantID: merchantID, PSPID: psp, Rail: string(provider), SubscriptionReference: ref}, 0); err != nil {
			return fmt.Errorf("converge roster gap %s: %w", ref, err)
		}
	}
	_, err := queuePSPReads(ctx, d, merchantID, PSPReadRoster, landed, now)
	return err
}

// pspArchived reports an archived PSP, or one whose configuration cannot
// say it is not: its roster is not walked.
func (v *Verifier) pspArchived(ctx context.Context, mid billing.MerchantID, psp uuid.UUID) bool {
	if v.Builder.Merchants == nil {
		return true
	}
	scope, ok, err := v.Builder.Merchants.PSPScopeByID(ctx, mid, psp)
	return err != nil || !ok || scope.Archived
}

// readBatch reads one batch of rows and settles each: a row its read settled
// is deleted, one whose read failed is deferred.
// It answers the live records the batch read, the terms a run accepts.
func (v *Verifier) readBatch(ctx context.Context, lc *subscriptions.SubscriptionLifecycleService, reader PSPReader, provider Provider, psp uuid.UUID, due []gen.ListDuePSPReadsRow, now time.Time, catchUp bool) ([]RemoteSubscription, error) {
	mid, err := merchant.Require(ctx)
	if err != nil {
		return nil, err
	}
	q := v.DB.Gen(ctx)
	var roster []RemoteSubscription
	verifying := slices.ContainsFunc(due, func(row gen.ListDuePSPReadsRow) bool { return row.Verification && !row.Imported })
	byID := make(map[uuid.UUID]gen.ListDuePSPReadsRow, len(due))
	unverified := make(map[uuid.UUID]bool, len(due))
	repo := subscriptions.NewSubscriptionRepo(v.DB)
	var subs, charged []*models.Subscription
	var gone []gen.ListDuePSPReadsRow
	for _, row := range due {
		byID[row.SubscriptionID] = row
		sub, err := repo.GetByID(ctx, row.SubscriptionID)
		if errors.Is(err, subscriptions.ErrSubscriptionNotFound) || errors.Is(err, pgx.ErrNoRows) {
			gone = append(gone, row)
			continue
		} else if err != nil {
			return nil, err
		}
		if sub.RailSubscriptionID == "" {
			// No schedule to read: its book's charge finds it.
			charged = append(charged, sub)
			continue
		}
		unverified[sub.ID] = sub.Status == models.StatusUnverified
		subs = append(subs, sub)
	}
	charges, err := importCharges(ctx, q, mid.UUID(), charged)
	if err != nil {
		return nil, err
	}
	readCtx := ctx
	if !verifying {
		readCtx = nmi.Bulk(readCtx)
	}
	reads := reader.Read(readCtx, subs, now)
	var schedules map[string]string
	var chargeErr error
	if len(charges) > 0 {
		schedules, chargeErr = reader.ChargeSchedules(readCtx, slices.Compact(slices.Sorted(maps.Values(charges))))
	}
	if err := ctx.Err(); err != nil {
		// The job ended (a shutdown): no read failed, and its rows stay due.
		return nil, err
	}
	if _, ok := BackoffUntil(chargeErr); ok {
		return nil, chargeErr
	}
	for _, r := range reads {
		if r != nil {
			if _, ok := BackoffUntil(r.Err); ok {
				// Nothing of the batch is settled or deferred: its rows stay due.
				return nil, r.Err
			}
		}
	}
	failed := failures.New("subscriptions")
	settled := map[uuid.UUID]bool{}
	for _, row := range gone {
		settled[row.SubscriptionID] = true
	}
	resolving := resolveSchedules(ctx, v.DB, charged, charges, schedules, chargeErr, now)
	var resolved []uuid.UUID
	for id, err := range resolving {
		if err != nil {
			failed.Add(billing.SubscriptionID(id).String(), err)
		} else {
			resolved = append(resolved, id)
		}
	}
	var live []*models.Subscription
	snaps := map[uuid.UUID]*RemoteSnapshot{}
	w := &PGLocalWriter{DB: v.DB, Now: func() time.Time { return now }}
	for _, sub := range subs {
		read := reads[sub.ID]
		if read == nil {
			read = &PSPRead{Err: errors.New("the reader gave no answer")}
		}
		row := byID[sub.ID]
		if read.Err == nil && provider == ProviderNMI {
			if read.Unheld && unverified[sub.ID] {
				read.Err = recordProviderRecordAbsent(ctx, q, sub)
			}
			if read.Err == nil && (!read.Unheld || row.Imported || !unverified[sub.ID]) {
				read.Err = settlePSPRead(ctx, v.DB, lc, sub, read, now)
			}
		}
		decide := read.Err == nil && read.Snapshot != nil && !read.Unheld && liveStatus(sub.Status)
		if decide && read.Terms != nil {
			// It is decided as its read settled it (its price and start), on
			// the terms the read states: its charges then land in their cycles.
			sub, read.Err = acceptReadTerms(ctx, w, repo, sub, read.Terms)
		}
		if read.Err != nil {
			failed.Add(billing.SubscriptionID(sub.ID).String(), read.Err)
			continue
		}
		settled[sub.ID] = true
		if decide {
			live, snaps[sub.ID] = append(live, sub), read.Snapshot
			if read.Terms != nil && read.Terms.NextBillingAt != nil {
				roster = append(roster, *read.Terms)
			}
		}
	}
	// A live subscription is decided from its read as the verifier decides
	// any: its cancels pass the cancel gate together.
	if len(live) > 0 {
		var nmiClient *nmi.NMIClient
		if nmiReader, ok := reader.(*nmiPSPReader); ok && (verifying || catchUp) {
			nmiClient = nmiReader.client
		}
		if err := applyVerified(readCtx, v.DB, lc, provider, psp, live, snaps, now, nmiClient); err != nil {
			if _, paced := BackoffUntil(err); paced {
				return nil, err
			}
			failed.Add("decide", err)
			for _, sub := range live {
				delete(settled, sub.ID)
				reads[sub.ID].Err = err
			}
		}
	}
	// The MRR history the facts each settled row's read recorded give: a row
	// that fails is read again.
	if err := settleHistory(ctx, v.DB, mid.UUID(), subs, reads, settled, now); err != nil {
		for _, sub := range subs {
			delete(settled, sub.ID)
		}
		failed.Add("history", err)
	}
	// The access books supplied the settled rows ends where their reads date
	// them paid through: a row that fails is read again.
	if unsettled, err := settleReadBookAccess(ctx, v.DB, mid.UUID(), psp, subs, reads, settled, now); err != nil {
		for _, id := range unsettled {
			delete(settled, id)
		}
		failed.Add("book access", err)
	}
	// What the batch settled counts down its imports' waiting reads.
	read := resolved
	for id := range settled {
		read = append(read, id)
	}
	if err := RefreshSubscriptionImports(ctx, q, mid.UUID(), read); err != nil {
		failed.Add("import reads", err)
	}
	var done, inconclusive []uuid.UUID
	for _, row := range due {
		id := row.SubscriptionID
		cause, charge := resolving[id]
		switch {
		case charge && cause == nil:
			continue // its resolution took it off the queue
		case settled[id]:
			done = append(done, id)
			if unverified[id] {
				inconclusive = append(inconclusive, id)
			}
			continue
		case charge:
		case reads[id] != nil && reads[id].Err != nil:
			cause = reads[id].Err
		default:
			cause = errors.New("the provider read failed")
		}
		reason := truncate(cause.Error(), 400)
		if err := q.DeferPSPReads(ctx, gen.DeferPSPReadsParams{DueAt: now.Add(pspReadBackoff(row.Attempts)), LastError: &reason, ReadAt: now,
			MerchantID: mid.UUID(), Ids: []uuid.UUID{id}}); err != nil {
			return nil, err
		}
	}
	if len(done) > 0 {
		// Its customer converges on what the read settled: a duplicate pair
		// waits for both reads (ConDuplicateSubscriptions).
		customers := map[uuid.UUID]bool{}
		for _, sub := range append(subs, charged...) {
			if slices.Contains(done, sub.ID) {
				customers[sub.CustomerID] = true
			}
		}
		if err := v.DB.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
			txdb := v.DB.NewWithPgxTx(tx)
			q := txdb.Gen(ctx)
			if err := q.CompleteOtherPSPReads(ctx, gen.CompleteOtherPSPReadsParams{MerchantID: mid.UUID(), Ids: done}); err != nil {
				return err
			}
			// A conclusive decision removes its verification row when it
			// leaves unverified. An inconclusive one keeps its original age.
			if len(inconclusive) > 0 {
				if _, err := subscriptionlog.Write(ctx, q, mid.UUID(), inconclusive, subscriptionlog.By(ctx, ""), func(q *gen.Queries) ([]gen.BillingSubscription, error) {
					return q.MarkSubscriptionsUnconfirmed(ctx, gen.MarkSubscriptionsUnconfirmedParams{MerchantID: mid.UUID(), Ids: inconclusive, ReadAt: now})
				}); err != nil {
					return err
				}
				if err := q.DeferPSPReads(ctx, gen.DeferPSPReadsParams{MerchantID: mid.UUID(), Ids: inconclusive, ReadAt: now, DueAt: now.Add(time.Hour)}); err != nil {
					return err
				}
			}
			for customer := range customers {
				if err := convergejob.Queue(ctx, txdb, mid, customer); err != nil {
					return err
				}
			}
			return nil
		}); err != nil {
			return nil, err
		}
	}
	if readErr := failed.Err(); readErr != nil {
		if catchUp {
			return roster, readErr
		}
		v.Log.WarnContext(ctx, "psp reads: rows deferred", "psp_id", psp, logx.Err(readErr))
	}
	if verifying && !catchUp {
		recordPSPReads(ctx, v.DB, mid.UUID(), psp, now, failed.Err())
	}
	return roster, nil
}

// acceptReadTerms accepts the recurring terms a read of a live provider
// record states as the subscription's provider schedule, and answers the
// subscription as its read left it.
func acceptReadTerms(ctx context.Context, w *PGLocalWriter, repo *subscriptions.SubscriptionRepo, sub *models.Subscription, terms *RemoteSubscription) (*models.Subscription, error) {
	current, err := repo.GetByID(ctx, sub.ID)
	if err != nil {
		return sub, err
	}
	if err := w.AcceptReadSchedule(ctx, current, terms); err != nil {
		return sub, fmt.Errorf("accept the provider's terms: %w", err)
	}
	return current, nil
}

// settleHistory writes the settled rows' MRR history from what their reads
// recorded, the terms they accepted included (mrrhistory.Restate), in one
// transaction.
func settleHistory(ctx context.Context, d *db.DB, merchantID uuid.UUID, subs []*models.Subscription, reads map[uuid.UUID]*PSPRead, settled map[uuid.UUID]bool, now time.Time) error {
	var ids []uuid.UUID
	for _, sub := range subs {
		if r := reads[sub.ID]; settled[sub.ID] && r != nil && !r.Unheld {
			ids = append(ids, sub.ID)
		}
	}
	if len(ids) == 0 {
		return nil
	}
	return d.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		q := d.NewWithPgxTx(tx).Gen(ctx)
		return mrrhistory.Restate(ctx, q, merchantID, ids, now)
	})
}

// liveStatus: a subscription not ended, which a read is decided for.
func liveStatus(s models.SubscriptionStatus) bool { return s != models.StatusCanceled }

// settlePSPRead records what a provider's read gives of one subscription:
// its start and, through its plan, its price, where no source recorded them.
// An ended subscription's transactions are recorded here; a live one's by
// its decision. The read then settles the row (subscriptions.StampProviderRead),
// dating what its provider did not from the evidence recorded; one the
// provider does not hold, or whose price its record does not give, is an
// import.subscription.unreadable finding.
func settlePSPRead(ctx context.Context, d *db.DB, lc *subscriptions.SubscriptionLifecycleService, sub *models.Subscription, read *PSPRead, now time.Time) error {
	if read.Unheld {
		// An ended subscription its provider no longer holds is history: read.
		if !liveStatus(sub.Status) {
			return d.RunInTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
				return subscriptions.StampProviderRead(ctx, d.NewWithPgxTx(tx).Gen(ctx), sub.MerchantID, sub.ID, now)
			})
		}
		return importUnreadable(ctx, d.Gen(ctx), sub.MerchantID, sub.ID, "absent", "its provider holds no such subscription under the PSP's credentials")
	}
	var price *models.Price
	reason := ""
	if sub.PriceID == uuid.Nil && read.Terms != nil {
		var err error
		if price, reason, err = providerPrice(ctx, d.Gen(ctx), sub, read.Terms); err != nil {
			return fmt.Errorf("plan price: %w", err)
		}
	}
	var start *time.Time
	if read.Terms != nil && read.Terms.StartedAt != nil && (sub.StartedAt == nil || read.Terms.StartedAt.Before(*sub.StartedAt)) {
		start = read.Terms.StartedAt
	}
	var txns []RemoteTransaction
	if read.Snapshot != nil {
		txns = read.Snapshot.Transactions
	}
	err := d.RunInTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		refused, err := FillSubscriptionUnknowns(ctx, d.NewWithPgxTx(tx), sub.ID, price, start, now, nil)
		if refused != "" {
			reason = refused
		}
		return err
	})
	if err != nil {
		return err
	}
	// Its card is secondary to its start, terms and charges: one the read
	// cannot record leaves the rest of its settlement standing.
	if sub.PaymentMethodID == nil && read.Billed != nil {
		if err := d.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
			return linkBilledCard(ctx, d.NewWithPgxTx(tx), sub, *read.Billed, now)
		}); err != nil {
			d.Log.WarnContext(ctx, "psp reads: the card its provider bills was not linked", "subscription_id", sub.ID, logx.Err(err))
		}
	}
	// A live schedule's recurring agreement, which OpenRails' own recovery
	// charges cite, from its history.
	if liveStatus(sub.Status) {
		if err := d.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
			return readRecurringAgreement(ctx, d.NewWithPgxTx(tx), sub.ID, txns, now)
		}); err != nil {
			d.Log.WarnContext(ctx, "psp reads: the schedule's recurring agreement was not recorded", "subscription_id", sub.ID, logx.Err(err))
		}
	}
	if !liveStatus(sub.Status) && len(txns) > 0 {
		// Its charges are its paid cycles; its declines, its attempts. They
		// wait for its price; a receipt no bill can hold is kept as a finding.
		current, err := subscriptions.NewSubscriptionRepo(d).GetByID(ctx, sub.ID)
		if err != nil {
			return err
		}
		if current.PriceID != uuid.Nil {
			var unresolved *UnresolvedReceiptError
			if _, err := backfillSubscriptionPayments(ctx, d, current, txns, now, historyLookback); err != nil && !errors.As(err, &unresolved) {
				return fmt.Errorf("record charges: %w", err)
			}
			if err := recordScheduleAttempts(attempts.ObservedVia(ctx, "pull"), d.Gen(ctx), current, txns); err != nil {
				return fmt.Errorf("record attempts: %w", err)
			}
		}
	}
	// The card details come before the stamp, so a read that settles the
	// subscription has stated its cards.
	if err := applyPSPCards(ctx, d, lc, sub.MerchantID, read.Cards, now); err != nil {
		d.Log.WarnContext(ctx, "psp reads: the provider's card details were not applied", "subscription_id", sub.ID, logx.Err(err))
	}
	err = d.RunInTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		q := d.NewWithPgxTx(tx).Gen(ctx)
		if err := subscriptions.StampProviderRead(ctx, q, sub.MerchantID, sub.ID, now); err != nil {
			return err
		}
		if reason != "" {
			if plan := planOf(read.Terms); plan != "" && reason == unmappedPlanReason(plan, sub.PspID) {
				return importUnreadable(ctx, q, sub.MerchantID, sub.ID, "plan:"+plan, reason)
			}
			return ImportUnreadable(ctx, q, sub.MerchantID, sub.ID, reason)
		}
		return nil
	})
	return err
}

// applyPSPCards gives each stored card the details its provider now holds.
func applyPSPCards(ctx context.Context, d *db.DB, lc *subscriptions.SubscriptionLifecycleService, merchantID uuid.UUID, cards []PSPCard, now time.Time) error {
	if len(cards) == 0 {
		return nil
	}
	return d.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		txdb := d.NewWithPgxTx(tx)
		for _, c := range cards {
			ref := c.EventRef
			if ref == "" {
				ref = "provider_read:" + now.UTC().Format(time.RFC3339Nano)
			}
			ev := paymentmethods.CardEvent{MerchantID: merchantID, PaymentMethodID: c.PaymentMethodID, Source: paymentmethods.SourceProviderRead, EventRef: ref,
				Card: paymentmethods.Card{Card: c.Card}, At: now}
			if _, _, err := lc.ApplyCardLifecycle(ctx, txdb, ev); err != nil {
				return err
			}
		}
		return nil
	})
}

// linkBilledCard gives a subscription that names no card the one its
// provider bills: the customer's stored card of those references, recorded
// from the provider's read when OpenRails stores none. A card another
// customer holds is not linked.
func linkBilledCard(ctx context.Context, d *db.DB, sub *models.Subscription, billed PSPBilledCard, now time.Time) error {
	q := d.Gen(ctx)
	psp := sub.PspID
	existing, err := q.GetPaymentMethodByPSPRefs(ctx, gen.GetPaymentMethodByPSPRefsParams{MerchantID: sub.MerchantID, PspID: psp, RailCustomerRef: billed.CustomerRef, RailMethodRef: billed.MethodRef})
	id := existing.ID
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		id = uuidutil.NewV7()
		brand, last4, month, year := billed.Card.Columns()
		if _, err := q.CreatePaymentMethod(ctx, gen.CreatePaymentMethodParams{ID: id, MerchantID: sub.MerchantID, CustomerID: sub.CustomerID, Rail: string(sub.Rail),
			RailCustomerRef: billed.CustomerRef, RailMethodRef: billed.MethodRef, PspID: &psp, Custodian: models.CustodianPSP,
			CardBrand: brand, CardLast4: last4, CardExpMonth: month, CardExpYear: year, CreatedAt: now, UpdatedAt: now}); err != nil {
			return err
		}
	case err != nil:
		return err
	case existing.CustomerID != sub.CustomerID:
		return nil
	}
	_, err = subscriptionlog.Write(ctx, q, sub.MerchantID, []uuid.UUID{sub.ID}, subscriptionlog.By(ctx, ""), func(q *gen.Queries) ([]gen.BillingSubscription, error) {
		return q.LinkImportedSubscriptionPaymentMethod(ctx, gen.LinkImportedSubscriptionPaymentMethodParams{PaymentMethodID: id, ID: sub.ID, MerchantID: sub.MerchantID})
	})
	return err
}

// BackoffUntil is when a read its provider's pacing held back may be sent
// again, when err is such a hold.
func BackoffUntil(err error) (time.Time, bool) {
	var b interface{ BackoffUntil() time.Time }
	if err == nil || !errors.As(err, &b) {
		return time.Time{}, false
	}
	return b.BackoffUntil(), true
}
