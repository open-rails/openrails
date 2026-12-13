package reconcile

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/holds"
	"github.com/open-rails/openrails/internal/incidents"
	"github.com/open-rails/openrails/internal/jobargs"
	"github.com/open-rails/openrails/internal/logx"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/modules/entitlements"
	"github.com/open-rails/openrails/internal/modules/invoices/observed"
	"github.com/open-rails/openrails/internal/modules/mrrhistory"
	"github.com/open-rails/openrails/internal/modules/payments"
	"github.com/open-rails/openrails/internal/modules/subscriptions"
	"github.com/open-rails/openrails/internal/rails"
	"github.com/open-rails/openrails/internal/reconcile/recommend"
	"github.com/open-rails/openrails/internal/retry"
	"github.com/open-rails/openrails/internal/shared/apperr"
	"github.com/open-rails/openrails/internal/shared/uuidutil"
	"github.com/open-rails/openrails/internal/subscriptionlog"
)

// What OpenRails must read of a subscription at its PSP waits in psp_reads,
// never read inline: one row per subscription, the reasons it was queued for
// a set. One job per PSP reads the due rows, oldest first, in its rail's
// batches (PSPReader), paced per account. Whatever the rail, the read
// settles through the same writers and decider.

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

// pspReadsPerRun bounds one run of a PSP's job; it continues while rows are due.
const pspReadsPerRun = 1000

// bootstrapRows is the most rows a run reads as live reads do, a record at a
// time; a larger run is a bootstrap's.
const bootstrapRows = 100

// unreadRetryCooldown is the minimum pause before ReadQueued re-probes a PSP
// after a batch fails with ErrProviderUnread, preventing remaining due batches
// from immediately re-running with wait=0 and failing in a tight loop.
const unreadRetryCooldown = 5 * time.Minute

// pausedEndedReadsSnooze is how long ReadQueued snoozes when only historical
// ended import rows remain during an initial import whose Phase 2a hot-window
// history has not yet crossed HotHistoryWindow, giving openrails.psp_history
// the provider's full pacing budget until Phase 2a finishes and wakes it.
const pausedEndedReadsSnooze = 5 * time.Minute

// A PSPReader reads one PSP's subscriptions at its provider, as many to a
// request as the provider allows. It writes nothing.
type PSPReader interface {
	// Batch is the most subscriptions one Read or Verify takes.
	Batch() int
	// Read answers what the provider holds of each of subs, by id: its
	// record, its whole history and its cards. One it could not read has Err
	// set.
	Read(ctx context.Context, subs []*models.Subscription, now time.Time) map[uuid.UUID]*PSPRead
	// Verify answers what decides each of subs now, by id: its live record
	// and its transactions since its period ended (Snapshot only), in as few
	// requests as the provider allows. One it could not read has Err set; an
	// error is a provider that answered none of them.
	Verify(ctx context.Context, subs []*models.Subscription, now time.Time) (map[uuid.UUID]*PSPRead, error)
	// ChargeSchedules answers, by transaction id, the schedule each charge
	// billed, as the provider's record of it names it or its attachment rule
	// ties it, "" for neither. A charge the provider does not hold is absent.
	ChargeSchedules(ctx context.Context, charges []string) (map[string]string, error)
}

// StreamingBootstrapOptions configures optional inline roster-gap landing
// during Phase 1 streaming bootstrap.
type StreamingBootstrapOptions struct {
	// LandGaps enables landing live provider subscriptions missing from
	// OpenRails inline during the roster stream (disabled for archived PSPs
	// and non-import runs).
	LandGaps bool
	// DeferTransactions skips inline per-subscription transaction and card
	// reads during an initial import stale episode before hot-window history
	// has landed. Must be false on already-live PSPs or manual bulk reads.
	DeferTransactions bool
}

// StreamingBootstrapResult summarizes one StreamBootstrap call.
type StreamingBootstrapResult struct {
	// Handled is true when the full live roster was streamed to completion.
	Handled bool
	// RosterWalked is true when live roster gaps were already landed inline
	// during this stream or on the warm cached roster serving this pass.
	RosterWalked bool
	// DeferredTransactions is true when Phase 1 streaming deferred transaction
	// reads to bulk psp_history scans.
	DeferredTransactions bool
	// LandedGaps are live subscriptions materialized inline during streaming.
	LandedGaps []uuid.UUID
	// LandedGapCustomers are the distinct customers owning LandedGaps, queued
	// for customer convergence after streaming.
	LandedGapCustomers []uuid.UUID
	// ConvergeGaps are live provider subscription refs that could not be
	// landed inline and must be converged asynchronously.
	ConvergeGaps []string
}

// A StreamingBootstrapReader pages a provider's live subscription roster
// incrementally during a bootstrap run so matched preparatory reads settle
// and commit page-by-page instead of waiting for the entire roster to buffer.
type StreamingBootstrapReader interface {
	// StreamBootstrap streams the provider's live subscription roster, calling
	// onPage for each page with its provider subscription keys and a page-scoped
	// PSPReader backed by that page's records. Handled=true means the full live
	// roster was streamed to completion; Handled=false with err=nil means the
	// caller should proceed with normal batch reading (e.g. warm cache or
	// fallback).
	StreamBootstrap(ctx context.Context, opts StreamingBootstrapOptions, onPage func(railKeys []string, pageReader PSPReader) error) (StreamingBootstrapResult, error)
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
	// TransactionsDeferred reports that Phase 1 streaming verified the live
	// schedule record while deferring transaction reads to bulk psp_history
	// scans, so an unverified live subscription stays awaiting_provider rather
	// than being marked unconfirmed.
	TransactionsDeferred bool
	Err                  error
}

// PSPBilledCard is the provider's card a subscription bills: its customer
// and method references there, and its details.
type PSPBilledCard struct {
	CustomerRef, MethodRef string
	Card                   models.Card
}

// PSPCard is a stored card as its provider now holds it. When Unconfirmed is
// true, the provider read ran for the card's vault but the vault or matching
// card was missing or ambiguous.
type PSPCard struct {
	PaymentMethodID uuid.UUID
	Card            models.Card
	Unconfirmed     bool
}

// pspReader is the batch reader of a PSP's rail, falling back to a
// single-subscription prober reader for rails without a batch reader; nil when
// the rail supports neither.
func (v *Verifier) pspReader(provider Provider, armed MerchantPullClients, merchantID, psp uuid.UUID, bootstrap bool) PSPReader {
	return v.pspReaderWith(provider, armed, merchantID, psp, bootstrap, false)
}

func (v *Verifier) pspReaderWith(provider Provider, armed MerchantPullClients, merchantID, psp uuid.UUID, bootstrap, reuseCachedRoster bool) PSPReader {
	if rp, ok := rails.As[ReaderProvider](v.Builder.Rails, models.Rail(provider)); ok {
		return rp.NewPSPReader(ReaderRequest{
			Armed:             armed,
			DB:                v.DB,
			MerchantID:        merchantID,
			PSPID:             psp,
			Bootstrap:         bootstrap,
			ReuseCachedRoster: reuseCachedRoster,
			Now:               v.Clock.Now,
		})
	}
	if prober := armed.Probers[provider]; prober != nil {
		return probePSPReader{provider: provider, psp: psp, prober: prober, fetcher: armed.Fetchers[provider]}
	}
	return nil
}

// maxPSPReadAttempts caps retries of unclassified non-transient per-subscription
// read errors so a deterministic failure never blocks psp_reads forever.
// Genuine transient, rate-limit, provider-wide outage, and credentials-refused
// errors are never capped.
const maxPSPReadAttempts = 10

const pspReadUnreadableSubject = "psp_read_unreadable"

// isPermanentPSPReadError classifies deterministic per-subscription read errors
// that retrying can never fix (domain invariant errors, deterministic XML
// syntax errors after single-schedule isolation, and explicit 400/422 provider
// request refusals). Transient failures, auth/rate-limit errors, 404/route/proxy
// responses, and JSON parse errors (such as WAF HTML maintenance pages) always
// return false so brief gateway/proxy glitches never abandon rows on attempt 0.
func isPermanentPSPReadError(err error) bool {
	if err == nil {
		return false
	}
	if retry.IsTransient(err) || isCredentialsRefused(err) || errors.Is(err, ErrProviderUnread) || IsWrongAccount(err) {
		return false
	}
	if _, ok := BackoffUntil(err); ok {
		return false
	}
	if errors.Is(err, subscriptions.ErrNoCaseInvoice) || errors.Is(err, observed.ErrNoTerms) {
		return true
	}
	var xmlErr *xml.SyntaxError
	if errors.As(err, &xmlErr) {
		return true
	}
	if status, ok := httpStatusOf(err); ok && (status == http.StatusBadRequest || status == http.StatusUnprocessableEntity) {
		var refusal *rails.CardRefusal
		if errors.As(err, &refusal) {
			if refusal.Code == "" {
				return false
			}
			var requestRejecter interface{ RequestRejected() bool }
			if errors.As(err, &requestRejecter) {
				return requestRejecter.RequestRejected()
			}
			return true
		}
		return true
	}
	return false
}

func httpStatusOf(err error) (int, bool) {
	var httpStatus interface{ HTTPStatus() int }
	if errors.As(err, &httpStatus) && httpStatus.HTTPStatus() > 0 {
		return httpStatus.HTTPStatus(), true
	}
	var refusal *rails.CardRefusal
	if errors.As(err, &refusal) && refusal.StatusCode > 0 {
		return refusal.StatusCode, true
	}
	return 0, false
}

func isRetryableHTTPStatus(status int) bool {
	return status == http.StatusUnauthorized ||
		status == http.StatusForbidden ||
		status == http.StatusRequestTimeout ||
		status == http.StatusTooManyRequests ||
		status >= http.StatusInternalServerError
}

// shouldAbandonPSPRead reports whether a per-subscription read failure should
// stop retrying, record a deduped operator incident, and clear its psp_reads
// row instead of deferring forever.
func shouldAbandonPSPRead(err error, attempts int32) bool {
	if err == nil {
		return false
	}
	if retry.IsTransient(err) || isCredentialsRefused(err) || errors.Is(err, ErrProviderUnread) || IsWrongAccount(err) {
		return false
	}
	if _, ok := BackoffUntil(err); ok {
		return false
	}
	if status, ok := httpStatusOf(err); ok && isRetryableHTTPStatus(status) {
		return false
	}
	return isPermanentPSPReadError(err) || attempts+1 >= maxPSPReadAttempts
}

// canonicalPSPReadUnreadableReason maps a per-subscription error to a stable
// cause string (free of schedule IDs or XML line numbers) so import.review
// incidents coalesce cleanly across affected rows.
func canonicalPSPReadUnreadableReason(cause error, permanent bool) string {
	var xmlErr *xml.SyntaxError
	switch {
	case errors.As(cause, &xmlErr):
		return "its provider returned malformed XML for this subscription"
	case errors.Is(cause, subscriptions.ErrNoCaseInvoice):
		return "the subscription has no open renewal invoice to settle"
	case errors.Is(cause, observed.ErrNoTerms):
		return "the subscription has no accepted terms dating its billing cycle"
	case permanent:
		return "its provider refused the read request for this subscription"
	default:
		return "provider reads for this subscription failed repeatedly"
	}
}

// recordPSPReadUnreadable records a deduped operator incident for a
// subscription whose provider read failed permanently or exhausted retries,
// leaving the subscription's status and access untouched.
func recordPSPReadUnreadable(ctx context.Context, q *gen.Queries, sub *models.Subscription, row gen.ListDuePSPReadsRow, cause error, permanent bool) error {
	reason := truncate(cause.Error(), 400)
	if row.Imported {
		if err := ImportUnreadable(ctx, q, sub.MerchantID, sub.ID, canonicalPSPReadUnreadableReason(cause, permanent)); err != nil {
			return err
		}
	}
	evidence, err := json.Marshal(map[string]any{
		"subscription_id":      billing.SubscriptionID(sub.ID).String(),
		"psp_id":               billing.PSPID(sub.PspID).String(),
		"rail":                 string(sub.Rail),
		"rail_subscription_id": sub.RailSubscriptionID,
		"error":                reason,
		"attempts":             row.Attempts + 1,
		"permanent":            permanent,
	})
	if err != nil {
		return err
	}
	action := fmt.Sprintf("OpenRails could not read %s subscription %s from its provider after %d attempt(s): %s. The subscription was left unchanged and removed from automatic retry; inspect the record at the provider and trigger a manual read once resolved.",
		sub.Rail, sub.RailSubscriptionID, row.Attempts+1, reason)
	severity := incidents.Medium
	if liveStatus(sub.Status) {
		severity = incidents.High
	}
	_, err = incidents.Raise(ctx, q, incidents.Incident{
		Merchant: sub.MerchantID,
		PSP:      &sub.PspID,
		Type:     incidents.ProviderUnapplied,
		Subject:  pspReadUnreadableSubject,
		Severity: severity,
		Action:   action,
		Evidence: evidence,
	}, incidents.Item{Key: subscriptionRecord(sub.ID), Body: evidence})
	return err
}

// recordWrongAccountSubscription records a deduped merchant drift.wrong_account
// incident item for a live subscription whose provider answered that it does
// not belong to this configured account or subaccount (such as CCBill DataLink
// results="-4"). It never auto-cancels the subscription; it offers
// end_subscription (default) and, when the subscription has zero recorded
// payments, soft_delete_subscription.
func recordWrongAccountSubscription(ctx context.Context, q *gen.Queries, sub *models.Subscription, cause error) error {
	pays, err := q.ListPaymentsPage(ctx, gen.ListPaymentsPageParams{
		MerchantID:     sub.MerchantID,
		SubscriptionID: &sub.ID,
		RowLimit:       1,
	})
	if err != nil {
		return fmt.Errorf("check payments for wrong-account subscription %s: %w", billing.SubscriptionID(sub.ID), err)
	}
	hasPayments := len(pays) > 0
	reason := truncate(cause.Error(), 400)
	ev := map[string]any{
		"subscription_id":      billing.SubscriptionID(sub.ID).String(),
		"customer_id":          billing.CustomerID(sub.CustomerID).String(),
		"psp_id":               billing.PSPID(sub.PspID).String(),
		"rail":                 string(sub.Rail),
		"rail_subscription_id": sub.RailSubscriptionID,
		"error":                reason,
		"has_payments":         hasPayments,
	}
	recommend.WrongAccountOffers(
		billing.SubscriptionID(sub.ID),
		billing.PSPID(sub.PspID),
		sub.RailSubscriptionID,
		!hasPayments,
	).Apply(ev)
	evidence, err := json.Marshal(ev)
	if err != nil {
		return err
	}
	action := fmt.Sprintf("Provider %s reported subscription %s is not on this configured account or subaccount (%s). Check whether it belongs to another subaccount in Settings › Payment providers (re-reading after adding the subaccount resolves it automatically), end the subscription as provider_ended to preserve history and revoke stale access, or soft-delete it if it is a zero-payment legacy import error.",
		sub.Rail, sub.RailSubscriptionID, reason)
	_, err = incidents.Raise(ctx, q, incidents.Incident{
		Merchant: sub.MerchantID,
		PSP:      &sub.PspID,
		Type:     incidents.DriftWrongAccount,
		Action:   action,
		Evidence: evidence,
	}, incidents.Item{Key: subscriptionRecord(sub.ID), Body: evidence})
	return err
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
		if err := jobargs.WakePSPReads(ctx, d.Gen(ctx), merchantID, psp); err != nil {
			return nil, fmt.Errorf("queue the PSP's reads: %w", err)
		}
	}
	return psps, nil
}

// QueueImportReads queues a read of each live (status <> 'canceled')
// subscription among ids an import landed whose rail provides a batch
// ReaderProvider capability (NMI), in d's transaction, and answers the PSPs
// read. Already-canceled imported rows are populated in bulk by
// openrails.psp_history date-range scans rather than per-subscription reads.
func QueueImportReads(ctx context.Context, d *db.DB, reg *rails.Registry, merchantID uuid.UUID, ids []uuid.UUID, now time.Time) ([]uuid.UUID, error) {
	return queueImportReads(ctx, d, reg, merchantID, ids, now, false)
}

func queueImportReads(ctx context.Context, d *db.DB, reg *rails.Registry, merchantID uuid.UUID, ids []uuid.UUID, now time.Time, includeCanceled bool) ([]uuid.UUID, error) {
	if len(ids) == 0 {
		return nil, nil
	}
	rows, err := d.Gen(ctx).ListSubscriptionRails(ctx, gen.ListSubscriptionRailsParams{MerchantID: merchantID, Ids: ids})
	if err != nil {
		return nil, err
	}
	var queued []uuid.UUID
	for _, r := range rows {
		if _, ok := rails.As[ReaderProvider](reg, models.Rail(r.Rail)); !ok || r.RailSubscriptionID == nil {
			continue
		}
		needsRead := includeCanceled ||
			r.Status != string(models.StatusEnded) ||
			r.EndedAt == nil || r.EndedAt.After(now) ||
			r.StartedAt == nil || r.PriceID == nil
		if needsRead {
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
// clock, nil when none waits. Rows only a verification waits for are read
// first, by the decision read (Verify); the rest by the full read. A row
// whose read failed is due again after its backoff, its error kept on it; a
// PSP that cannot be read leaves its rows waiting an hour.
func (v *Verifier) ReadQueued(ctx context.Context, mid billing.MerchantID, psp uuid.UUID) (*time.Duration, error) {
	v.init()
	var next *time.Time
	var backoff *time.Time
	err := v.DB.RunInMerchantConn(merchant.WithID(ctx, mid), func(ctx context.Context) error {
		now := v.Clock.Now()
		armed, provider, arming := v.Builder.ArmPSP(ctx, mid, psp)
		switch arming {
		case PSPArmingUnavailable:
			return fmt.Errorf("psp reads %s: %w", psp, ErrPSPConfigUnavailable)
		case PSPDisabled:
			return nil
		}
		q := v.DB.Gen(ctx)
		due, err := q.ListDuePSPReads(ctx, gen.ListDuePSPReadsParams{MerchantID: mid.UUID(), PspID: psp, Now: now, RowLimit: pspReadsPerRun})
		if err != nil {
			return err
		}
		var verify, full []gen.ListDuePSPReadsRow
		for _, row := range due {
			if row.Preparatory {
				full = append(full, row)
			} else {
				verify = append(verify, row)
			}
		}
		if arming == PSPUnarmed {
			// Its credentials are missing: its rows wait on them, polling
			// nothing, until their release wakes this job.
			return v.blockReads(ctx, holds.PSPCredentials(mid.UUID(), psp, "its credentials are missing"))
		}
		// The drain that ends an import's live reads walks the PSP's roster
		// and starts Phase 2a history without waiting on historical ended rows.
		hadFull := len(full) > 0
		hadLiveFull := false
		if hadFull {
			if _, err := q.NextPreparatoryPSPReadDue(ctx, gen.NextPreparatoryPSPReadDueParams{MerchantID: mid.UUID(), PspID: psp}); err == nil {
				hadLiveFull = true
			} else if !errors.Is(err, pgx.ErrNoRows) {
				return err
			}
		}
		imported := slices.ContainsFunc(full, func(r gen.ListDuePSPReadsRow) bool { return r.Imported })
		_, hasHistoryProvider := rails.As[HistoryProvider](v.Builder.Rails, models.Rail(provider))
		initialImportBeforeHotWindow := false
		if hasHistoryProvider {
			if _, syncRows, fErr := PSPFreshness(ctx, q, mid.UUID(), &psp, now); fErr == nil && len(syncRows) == 1 {
				initialImportBeforeHotWindow = shouldDeferInitialImportReads(syncRows[0], imported, now)
			}
		}
		// A run of many full reads is a bootstrap's: its reader may read the
		// provider's rosters whole, once, rather than a record at a time.
		bootstrap := len(full) > bootstrapRows
		// While Phase 2a hot-window history is still running on a large initial
		// import (or once only ended import rows remain), defer historical ended
		// import rows so live rows finish and trigger openrails.psp_history
		// immediately without probing thousands of already-ended rows first.
		deferEndedImport := initialImportBeforeHotWindow && (bootstrap || !hadLiveFull)
		var pausedEndedImport bool
		full, pausedEndedImport = filterPausedEndedImport(full, deferEndedImport)
		reader := v.pspReaderWith(provider, armed, mid.UUID(), psp, bootstrap, imported)
		if reader == nil {
			v.Log.WarnContext(ctx, "psp reads: the PSP's rail has no reader; its rows wait", "psp_id", psp, "rail", provider)
			at := now.Add(time.Hour)
			next = &at
			return nil
		}
		lc := v.lifecycle()
		var roster []RemoteSubscription
		unread := false
		var credsRefused error
		// While Phase 2a hot-window history is still running on an initial
		// import, skip decision-verify reads for Phase-1 deferred rows
		// (provider_read_at IS NOT NULL, awaiting_provider) so a slow history
		// pass never triggers a per-subscription Verify storm.
		if initialImportBeforeHotWindow && len(verify) > 0 {
			verifyIDs := make([]uuid.UUID, len(verify))
			for i, row := range verify {
				verifyIDs[i] = row.SubscriptionID
			}
			waitingIDs, err := q.ListHotWindowUnsettledByIDs(ctx, gen.ListHotWindowUnsettledByIDsParams{
				MerchantID: mid.UUID(), PspID: psp, Ids: verifyIDs,
			})
			if err != nil {
				return err
			}
			if len(waitingIDs) > 0 {
				if err := q.DeferPSPReads(ctx, gen.DeferPSPReadsParams{
					MerchantID: mid.UUID(), Ids: waitingIDs, ReadAt: now, DueAt: now.Add(deferredHotWindowVerifyWait), FullRead: false,
				}); err != nil {
					return err
				}
				skip := make(map[uuid.UUID]bool, len(waitingIDs))
				for _, id := range waitingIDs {
					skip[id] = true
				}
				filtered := verify[:0]
				for _, row := range verify {
					if !skip[row.SubscriptionID] {
						filtered = append(filtered, row)
					}
				}
				verify = filtered
			}
		}
		// Decision reads (verify) run first so live verifications never wait on
		// a large preparatory bootstrap.
		for rows := verify; len(rows) > 0; {
			n := min(len(rows), max(reader.Batch(), 1))
			read, err := v.readBatch(ctx, lc, reader, provider, psp, rows[:n], now, readVerify)
			if isCredentialsRefused(err) {
				credsRefused = err
				break
			}
			if until, ok := BackoffUntil(err); ok {
				// The provider's pacing holds the account: the run stops, its
				// rows still due, and sleeps until it may read again.
				backoff = &until
				break
			}
			if errors.Is(err, ErrProviderUnread) {
				// The provider could not be read: stop the pass rather than
				// fail one batch after another, keeping any records already
				// read by a partially settled batch.
				roster = append(roster, read...)
				unread = true
				break
			}
			if err != nil {
				return err
			}
			roster = append(roster, read...)
			rows = rows[n:]
		}
		// Phase 1 (streaming bootstrap): when the reader supports incremental
		// roster streaming, settle matched live preparatory rows page-by-page
		// and land live roster gaps inline before falling back to bounded
		// concurrent probes for any remaining mismatches.
		runFull := len(full) > 0
		rosterWalkedInStream := false
		streamDeferredTxns := false
		if !unread && backoff == nil && credsRefused == nil && len(full) > 0 {
			if streamer, ok := reader.(StreamingBootstrapReader); ok {
				var (
					streamed                int
					streamImported          bool
					streamBatchUnread       bool
					streamBatchCredsRefused bool
				)
				streamOpts := StreamingBootstrapOptions{
					LandGaps:          imported && !v.pspArchived(ctx, mid, psp),
					DeferTransactions: initialImportBeforeHotWindow,
				}
				streamRes, err := streamer.StreamBootstrap(ctx, streamOpts, func(railKeys []string, pageReader PSPReader) error {
					if len(railKeys) == 0 {
						return nil
					}
					matched, err := q.ListDuePSPReadsByRailRefs(ctx, gen.ListDuePSPReadsByRailRefsParams{
						MerchantID: mid.UUID(),
						PspID:      psp,
						RailKeys:   railKeys,
						Now:        now,
					})
					if err != nil {
						return err
					}
					if len(matched) == 0 {
						return nil
					}
					rows := make([]gen.ListDuePSPReadsRow, len(matched))
					for i, m := range matched {
						rows[i] = gen.ListDuePSPReadsRow{
							SubscriptionID: m.SubscriptionID,
							Attempts:       m.Attempts,
							Imported:       m.Imported,
							Preparatory:    m.Preparatory,
							Verifying:      m.Verifying,
						}
						streamImported = streamImported || m.Imported
					}
					batchSize := pageReader.Batch()
					if batchSize <= 0 {
						batchSize = len(rows)
					}
					for len(rows) > 0 {
						n := min(len(rows), batchSize)
						read, err := v.readBatch(ctx, lc, pageReader, provider, psp, rows[:n], now, readFull)
						if isCredentialsRefused(err) {
							streamBatchCredsRefused = true
							return err
						}
						if _, ok := BackoffUntil(err); ok {
							return err
						}
						if errors.Is(err, ErrProviderUnread) {
							roster = append(roster, read...)
							streamBatchUnread = true
							return err
						}
						if err != nil {
							return err
						}
						roster = append(roster, read...)
						streamed += n
						rows = rows[n:]
					}
					return nil
				})
				imported = imported || streamImported
				rosterWalkedInStream = streamRes.RosterWalked
				streamDeferredTxns = streamRes.DeferredTransactions
				var landedForQueue []uuid.UUID
				if !streamRes.DeferredTransactions {
					landedForQueue = streamRes.LandedGaps
				}
				if len(landedForQueue) > 0 || len(streamRes.ConvergeGaps) > 0 || len(streamRes.LandedGapCustomers) > 0 {
					if qErr := v.DB.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
						txdb := v.DB.NewWithPgxTx(tx)
						if len(landedForQueue) > 0 || len(streamRes.ConvergeGaps) > 0 {
							if err := queueRosterGaps(ctx, txdb, mid.UUID(), psp, provider, landedForQueue, streamRes.ConvergeGaps, now); err != nil {
								return err
							}
						}
						for _, cid := range streamRes.LandedGapCustomers {
							if err := jobargs.QueueCustomerConverge(ctx, txdb, mid, cid); err != nil {
								return err
							}
						}
						return nil
					}); qErr != nil {
						return qErr
					}
				}
				if len(streamRes.LandedGaps)+len(streamRes.ConvergeGaps) > 0 {
					v.Log.InfoContext(ctx, "psp reads: live provider subscriptions the book lacked", "psp_id", psp, "landed", len(streamRes.LandedGaps), "converged", len(streamRes.ConvergeGaps))
				}
				if streamRes.Handled && streamRes.RosterWalked {
					if mErr := v.DB.Gen(ctx).UpsertPSPRosterMark(ctx, gen.UpsertPSPRosterMarkParams{MerchantID: mid.UUID(), PspID: psp, WatermarkAt: now}); mErr != nil {
						v.Log.WarnContext(ctx, "psp reads: the roster walk was not marked; the next daily read walks it again", "psp_id", psp, logx.Err(mErr))
					}
				}
				switch {
				case err != nil:
					if isCredentialsRefused(err) {
						if !streamBatchCredsRefused {
							recordPSPReads(ctx, v.DB, mid.UUID(), psp, now, err)
						}
						credsRefused = err
						runFull = false
					} else if until, ok := BackoffUntil(err); ok {
						backoff = &until
						runFull = false
					} else if errors.Is(err, ErrProviderUnread) {
						if !streamBatchUnread {
							recordPSPReads(ctx, v.DB, mid.UUID(), psp, now, err)
						}
						unread = true
						runFull = false
					} else {
						return err
					}
				case streamRes.Handled && streamed > 0:
					// Phase 1 streamed the complete live roster and settled
					// live rows incrementally; skip the stale full slice so
					// remaining mismatch rows read fresh with the warm cache.
					runFull = false
				case !streamRes.Handled && streamed > 0:
					// Mid-stream pagination fallback after settling some pages:
					// refresh full so already-settled rows are not re-read.
					refreshed, err := q.ListDuePSPReads(ctx, gen.ListDuePSPReadsParams{MerchantID: mid.UUID(), PspID: psp, Now: now, RowLimit: pspReadsPerRun})
					if err != nil {
						return err
					}
					full = full[:0]
					for _, row := range refreshed {
						if row.Preparatory {
							full = append(full, row)
							imported = imported || row.Imported
						}
					}
					var pausedRefreshed bool
					full, pausedRefreshed = filterPausedEndedImport(full, deferEndedImport)
					pausedEndedImport = pausedEndedImport || pausedRefreshed
					runFull = len(full) > 0
				}
			}
		}
		if !unread && backoff == nil && credsRefused == nil && runFull {
			for rows := full; len(rows) > 0; {
				n := min(len(rows), max(reader.Batch(), 1))
				read, err := v.readBatch(ctx, lc, reader, provider, psp, rows[:n], now, readFull)
				if isCredentialsRefused(err) {
					credsRefused = err
					break
				}
				if until, ok := BackoffUntil(err); ok {
					// The provider's pacing holds the account: the run stops, its
					// rows still due, and sleeps until it may read again.
					backoff = &until
					break
				}
				if errors.Is(err, ErrProviderUnread) {
					// The provider could not be read: stop the pass rather than
					// fail one batch after another, keeping any records already
					// read by a partially settled batch.
					roster = append(roster, read...)
					unread = true
					break
				}
				if err != nil {
					return err
				}
				roster = append(roster, read...)
				rows = rows[n:]
			}
		}
		// Terms a read could not accept (its price disagrees) are each a
		// finding of this pass over the PSP's unresolved schedules.
		if len(roster) > 0 {
			w := &PGLocalWriter{DB: v.DB, Now: func() time.Time { return now }}
			if _, err := w.AcceptProviderSchedules(ctx, psp, &RemoteSnapshot{Provider: provider, FetchedAt: now, Subscriptions: roster}, false, nil); err != nil {
				v.Log.WarnContext(ctx, "psp reads: provider schedules not accepted", "psp_id", psp, logx.Err(err))
			}
		}
		if credsRefused != nil {
			// Rejected credentials (including CCBill AuthLockoutError, which
			// also implements BackoffUntil) park the PSP's queued reads on a
			// credentials hold and surface the refusal instead of snoozing 1h
			// forever.
			if err := v.blockReads(ctx, holds.PSPCredentials(mid.UUID(), psp, credsRefused.Error())); err != nil {
				return err
			}
			return credsRefused
		}
		if backoff != nil {
			return nil
		}
		at, err := q.NextPSPReadDue(ctx, gen.NextPSPReadDueParams{MerchantID: mid.UUID(), PspID: psp})
		switch {
		case err == nil:
			next = &at
		case !errors.Is(err, pgx.ErrNoRows):
			return err
		}
		if unread {
			nowAt := v.Clock.Now()
			next = unreadNextDue(next, nowAt)
			if next != nil {
				if err := q.CooldownPSPReads(ctx, gen.CooldownPSPReadsParams{
					MerchantID: mid.UUID(),
					PspID:      psp,
					Now:        nowAt,
					DueAt:      *next,
				}); err != nil {
					return err
				}
			}
			return nil
		}
		if pausedEndedImport && len(full) == 0 {
			if v.DB.RiverProducerBound() {
				if err := v.DB.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
					_, err := v.DB.NewWithPgxTx(tx).InsertRiverJobTx(ctx, tx, PSPHistoryArgs{MerchantID: mid.UUID(), PSPID: psp}, nil)
					return err
				}); err != nil {
					return err
				}
			}
			floor := now.Add(pausedEndedReadsSnooze)
			if next == nil || next.Before(floor) {
				next = &floor
			}
			return nil
		}
		if !hadFull {
			return nil
		}
		if _, err := q.NextPreparatoryPSPReadDue(ctx, gen.NextPreparatoryPSPReadDueParams{MerchantID: mid.UUID(), PspID: psp}); !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
		// Its live full reads done, an import's roster gaps land and are read
		// before the PSP's history, which then places their charges; the
		// history is read next, and a stale PSP's catch-up ends its episode
		// with what they found while historical ended rows drain in the
		// background. Verifications keep their own pace. Any other drain walks
		// nothing: the daily read walks the roster once a day.
		var landed []uuid.UUID
		var gaps []string
		if imported && !rosterWalkedInStream {
			walk := hadLiveFull
			if !walk {
				var dueErr error
				walk, dueErr = v.rosterWalkDue(ctx, mid.UUID(), psp, now)
				if dueErr != nil {
					return dueErr
				}
			}
			if walk {
				landed, gaps = v.walkRoster(ctx, reader, mid, psp, now)
			}
		}
		return v.DB.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
			txdb := v.DB.NewWithPgxTx(tx)
			if err := queueRosterGaps(ctx, txdb, mid.UUID(), psp, provider, landed, gaps, now); err != nil {
				return err
			}
			// A live read queued while the drain walked (the walk's gaps, a
			// person's Read now) is read before the drain ends.
			if at, err := txdb.Gen(ctx).NextPreparatoryPSPReadDue(ctx, gen.NextPreparatoryPSPReadDueParams{MerchantID: mid.UUID(), PspID: psp}); err == nil {
				if next == nil || at.Before(*next) {
					next = &at
				}
				return nil
			} else if !errors.Is(err, pgx.ErrNoRows) {
				return err
			}
			// Background batches draining only historical ended rows start
			// history once if it has never begun (an ended-only import),
			// without waking a rate-limited history job or re-queueing a
			// completed one.
			if hadLiveFull {
				if err := queuePSPHistory(ctx, txdb, mid.UUID(), psp); err != nil {
					return err
				}
			} else {
				_, started, err := HistoryMark(ctx, txdb.Gen(ctx), mid.UUID(), psp, HistoryCursor)
				if err != nil {
					return err
				}
				if !started {
					if _, err := txdb.InsertRiverJobTx(ctx, tx, PSPHistoryArgs{MerchantID: mid.UUID(), PSPID: psp}, nil); err != nil {
						return err
					}
				}
			}
			// When Phase 1 streaming deferred transactions during an initial
			// import whose hot-window history has not yet landed, Phase 2a's
			// hot-window history settles live periods and closes/hands off
			// catch-up without firing thousands of per-subscription Verify calls.
			// On an already-live PSP or once hot-window history has already
			// crossed, always queue CatchUpArgs so stale_since cannot strand.
			if hasHistoryProvider || !hadLiveFull {
				_, syncRows, err := PSPFreshness(ctx, txdb.Gen(ctx), mid.UUID(), &psp, now)
				if err != nil {
					return err
				}
				if !hadLiveFull && (len(syncRows) != 1 || syncRows[0].StaleSince == nil) {
					return nil
				}
				if hasHistoryProvider && len(syncRows) == 1 && shouldDeferInitialImportReads(syncRows[0], imported, now) {
					deferCatchUp := streamDeferredTxns
					if !deferCatchUp {
						if deferCatchUp, err = txdb.Gen(ctx).HasHotWindowUnsettledSubscriptions(ctx, gen.HasHotWindowUnsettledSubscriptionsParams{MerchantID: mid.UUID(), PspID: psp}); err != nil {
							return err
						}
					}
					if deferCatchUp {
						if floor := now.Add(pausedEndedReadsSnooze); next != nil && next.Before(floor) {
							next = &floor
						}
						return nil
					}
				}
			}
			if pausedEndedImport {
				if floor := now.Add(pausedEndedReadsSnooze); next != nil && next.Before(floor) {
					next = &floor
				}
			}
			if !hadLiveFull {
				_, err := txdb.InsertRiverJobTx(ctx, tx, CatchUpArgs{MerchantID: mid.UUID(), PSPID: psp}, nil)
				return err
			}
			return txdb.QueueRiverJobNowTx(ctx, tx, CatchUpArgs{MerchantID: mid.UUID(), PSPID: psp}, nil)
		})
	})
	return finalizeReadQueuedOutcome(backoff, next, err, v.Clock.Now())
}

// filterPausedEndedImport removes historical ended import rows while Phase 2a
// hot-window history is incomplete, keeping live rows and explicit non-import
// requested reads so live mismatches finish and start psp_history immediately.
func filterPausedEndedImport(rows []gen.ListDuePSPReadsRow, deferEnded bool) ([]gen.ListDuePSPReadsRow, bool) {
	if !deferEnded || len(rows) == 0 {
		return rows, false
	}
	kept := make([]gen.ListDuePSPReadsRow, 0, len(rows))
	paused := false
	for _, row := range rows {
		if row.Ended && row.Imported {
			paused = true
			continue
		}
		kept = append(kept, row)
	}
	return kept, paused
}

func finalizeReadQueuedOutcome(backoff, next *time.Time, err error, now time.Time) (*time.Duration, error) {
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
	wait := max(next.Sub(now), 0)
	return &wait, nil
}

// BlockReads makes the PSP's queued reads wait on its hold (a held PSP's
// credentials, holds.PSPCredentials): none is read and nothing polls them
// until its incident closes and wakes the PSP's job.
func (v *Verifier) BlockReads(ctx context.Context, h holds.Hold) error {
	v.init()
	return v.DB.RunInMerchantConn(merchant.WithID(ctx, billing.MerchantID(h.Merchant)), func(ctx context.Context) error {
		return v.blockReads(ctx, h)
	})
}

func (v *Verifier) blockReads(ctx context.Context, h holds.Hold) error {
	return v.DB.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		q := v.DB.NewWithPgxTx(tx).Gen(ctx)
		id, err := holds.Park(ctx, q, h)
		if err != nil {
			return err
		}
		n, err := q.BlockPSPReads(ctx, gen.BlockPSPReadsParams{MerchantID: h.Merchant, PspID: *h.PSP, IncidentID: id})
		if err == nil && n > 0 {
			v.Log.InfoContext(ctx, "psp reads: the PSP's reads wait on its holding incident until it closes", "psp_id", *h.PSP, "incident_id", id, "reads", n)
		}
		return err
	})
}

// A PSPRosterWalker reads its provider's live roster whole and lands what
// the book lacks.
type PSPRosterWalker interface {
	// WalkRoster lands each live subscription the book neither holds nor
	// keeps unplaced that it can land on its customer, and answers those it
	// landed and those it left to converge.
	WalkRoster(ctx context.Context, psp uuid.UUID, now time.Time) (landed []uuid.UUID, converge []string, err error)
}

// RosterWalkInterval is how often the daily read walks a PSP's roster; an
// import's drain walks it whatever the interval.
const RosterWalkInterval = 24 * time.Hour

// rosterWalkSlack lets a daily read that runs a little early still walk.
const rosterWalkSlack = time.Hour

// walkRoster walks the PSP's roster, when its reader reads one and the PSP
// is not archived (it takes no new subscriptions; its own drain through
// their reads), and marks the walk (psp_sync_state.roster_watermark_at). A gap
// the walk cannot land is converged as a webhook naming it would be:
// converge keeps it as an orphan of its cause (an unmapped plan, a provider
// customer linked to no customer), and the cause's fix places it. Absence from the roster ends nothing; a roster not read is not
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

// rosterWalkLockKey derives a deterministic 64-bit Postgres advisory lock key
// for one (schema, merchant, PSP) tuple so concurrent daily/catch-up
// ReadNewTransactions runs serialize their daily roster walk check and write.
func rosterWalkLockKey(schema string, mid, psp uuid.UUID) int64 {
	h := sha256.New()
	_, _ = h.Write([]byte("openrails:psp_roster_walk\x00"))
	_, _ = h.Write([]byte(schema))
	_, _ = h.Write([]byte{0})
	_, _ = h.Write(mid[:])
	_, _ = h.Write(psp[:])
	var sum [sha256.Size]byte
	h.Sum(sum[:0])
	return int64(binary.BigEndian.Uint64(sum[:8])) // #nosec G115 -- 64-bit hash reinterpreted as signed bigint advisory lock key
}

// acquireRosterWalkLock acquires a blocking, session-scoped Postgres advisory
// lock for (schema, mid, psp) on a dedicated session (safe behind PgBouncer
// transaction mode). Returns a no-op release when no DB pool is wired.
func acquireRosterWalkLock(ctx context.Context, database *db.DB, mid, psp uuid.UUID) (func(), error) {
	if database == nil || database.Pool() == nil {
		return func() {}, nil
	}
	conn, err := database.ConnectSession(ctx)
	if err != nil {
		return nil, fmt.Errorf("psp roster walk lock: connect session: %w", err)
	}
	key := rosterWalkLockKey(database.DataPool().Schema(), mid, psp)
	if _, err := conn.Exec(ctx, "SELECT pg_advisory_lock($1::bigint)", key); err != nil { //openrails:session conn is a dedicated session dialed for the roster walk lock
		closeCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		_ = conn.Close(closeCtx)
		cancel()
		return nil, fmt.Errorf("psp roster walk lock: acquire: %w", err)
	}
	return func() {
		releaseCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_, _ = conn.Exec(releaseCtx, "SELECT pg_advisory_unlock($1::bigint)", key) //openrails:session conn is a dedicated session dialed for the roster walk lock
		_ = conn.Close(releaseCtx)
	}, nil
}

// walkRosterDaily walks the PSP's roster when a day has passed since its
// last walk, or it was never walked, and queues what the walk found.
// Serializes per-PSP via a dedicated session advisory lock so concurrent daily
// or catch-up transaction reads cannot double-walk the roster within a day.
func (v *Verifier) walkRosterDaily(ctx context.Context, armed MerchantPullClients, provider Provider, mid billing.MerchantID, psp uuid.UUID, now time.Time) error {
	due, err := v.rosterWalkDue(ctx, mid.UUID(), psp, now)
	if err != nil || !due {
		return err
	}
	reader := v.pspReader(provider, armed, mid.UUID(), psp, false)
	if reader == nil {
		return nil
	}
	release, err := acquireRosterWalkLock(ctx, v.DB, mid.UUID(), psp)
	if err != nil {
		return err
	}
	defer release()
	due, err = v.rosterWalkDue(ctx, mid.UUID(), psp, now)
	if err != nil || !due {
		return err
	}
	landed, gaps := v.walkRoster(ctx, reader, mid, psp, now)
	if len(landed)+len(gaps) == 0 {
		return nil
	}
	return v.DB.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		return queueRosterGaps(ctx, v.DB.NewWithPgxTx(tx), mid.UUID(), psp, provider, landed, gaps, now)
	})
}

func (v *Verifier) rosterWalkDue(ctx context.Context, merchantID, psp uuid.UUID, now time.Time) (bool, error) {
	last, err := v.DB.Gen(ctx).GetPSPRosterMark(ctx, gen.GetPSPRosterMarkParams{MerchantID: merchantID, PspID: psp})
	switch {
	case err == nil && now.Before(last.Add(RosterWalkInterval-rosterWalkSlack)):
		return false, nil
	case err != nil && !errors.Is(err, pgx.ErrNoRows):
		return false, err
	}
	return true, nil
}

// queueRosterGaps converges each gap a walk could not land and queues a read
// of each it landed, in d's transaction.
func queueRosterGaps(ctx context.Context, d *db.DB, merchantID, psp uuid.UUID, provider Provider, landed []uuid.UUID, gaps []string, now time.Time) error {
	for _, ref := range gaps {
		if err := jobargs.EnqueueWake(ctx, jobargs.WakeTx{DB: d}, jobargs.SubscriptionConvergeArgs{MerchantID: merchantID, PSPID: psp, Rail: string(provider), SubscriptionReference: ref}, 0); err != nil {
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

// readMode is how a batch reads its rows.
type readMode int

const (
	// readFull reads what the provider holds of each row (PSPReader.Read).
	readFull readMode = iota
	// readVerify reads what decides each queued verification (PSPReader.Verify).
	readVerify
	// readCatchUp reads a stale PSP's gap as readVerify does; only a failed
	// read of the PSP is recorded on it, and the catch-up ends the episode.
	readCatchUp
)

// ErrProviderUnread marks a provider-wide read failure (such as a failed
// decision batch or a failed roster pull): the current batch defers and the
// pass stops instead of hammering subsequent batches in a tight loop.
var ErrProviderUnread = errors.New("the provider could not be read")

// readBatch reads one batch of rows and settles each: a row its read settled
// is deleted, one whose read failed is deferred with its error, the rest of
// the batch settling without it. It answers the live records the batch read,
// the terms a run accepts. A decision or provider-wide read its provider did
// not answer returns ErrProviderUnread.
func (v *Verifier) readBatch(ctx context.Context, lc *subscriptions.SubscriptionLifecycleService, reader PSPReader, provider Provider, psp uuid.UUID, due []gen.ListDuePSPReadsRow, now time.Time, mode readMode) ([]RemoteSubscription, error) {
	mid, err := merchant.Require(ctx)
	if err != nil {
		return nil, err
	}
	q := v.DB.Gen(ctx)
	var roster []RemoteSubscription
	byID := make(map[uuid.UUID]gen.ListDuePSPReadsRow, len(due))
	needsVerify := make(map[uuid.UUID]bool, len(due))
	repo := subscriptions.NewSubscriptionRepo(v.DB)
	var subs, charged []*models.Subscription
	subByID := make(map[uuid.UUID]*models.Subscription, len(due))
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
		subByID[sub.ID] = sub
		if sub.RailSubscriptionID == "" {
			// No schedule to read: its book's charge finds it.
			charged = append(charged, sub)
			continue
		}
		needsVerify[sub.ID] = row.Verifying || (liveStatus(sub.Status) && (sub.ProviderReadAt == nil || sub.CurrentPeriodEndsAt == nil))
		subs = append(subs, sub)
	}
	charges, err := importCharges(ctx, q, mid.UUID(), charged)
	if err != nil {
		return nil, err
	}
	var reads map[uuid.UUID]*PSPRead
	var unread error
	if mode == readFull {
		reads = reader.Read(ctx, subs, now)
	} else {
		reads, unread = reader.Verify(ctx, subs, now)
	}
	providerUnread := firstProviderUnread(unread, readErrs(reads)...)
	var schedules map[string]string
	var chargeErr error
	if len(charges) > 0 {
		if unread == nil && providerUnread == nil {
			schedules, chargeErr = reader.ChargeSchedules(ctx, slices.Compact(slices.Sorted(maps.Values(charges))))
			providerUnread = firstProviderUnread(chargeErr)
		} else if providerUnread != nil {
			chargeErr = providerUnread
		}
	}
	if err := ctx.Err(); err != nil {
		// The job ended (a shutdown): no read failed, and its rows stay due.
		return nil, err
	}
	if err := batchBackoffError(append([]error{unread, chargeErr}, readErrs(reads)...), func(err error) {
		recordPSPReads(ctx, v.DB, mid.UUID(), psp, now, err)
	}); err != nil {
		// Nothing of the batch is settled or deferred: its rows stay due.
		return nil, err
	}
	if unread != nil {
		return nil, v.unreadBatch(ctx, mid, psp, due, now, mode, unread)
	}
	if providerUnread != nil && allBatchUnread(subs, reads, charges, chargeErr) {
		return nil, v.unreadBatch(ctx, mid, psp, due, now, mode, providerUnread)
	}
	failed := apperr.NewTally("subscriptions")
	settled := map[uuid.UUID]bool{}
	for _, row := range gone {
		settled[row.SubscriptionID] = true
	}
	resolving := resolveSchedules(ctx, v.DB, v.Builder.Rails, charged, charges, schedules, chargeErr, now)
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
			reads[sub.ID] = read
		}
		if read.Err == nil {
			if mErr := MirrorSubscriptionRead(ctx, v.DB, sub, read, now, ObservationSourceProbe); mErr != nil {
				v.Log.WarnContext(ctx, "psp reads: mirroring provider schedule failed", "subscription_id", sub.ID, "psp_id", psp, logx.Err(mErr))
			}
		}
		row := byID[sub.ID]
		switch {
		case read.Err != nil:
		case mode != readFull:
			// A decision read states no terms: a schedule its provider says
			// it never held is a finding, and nothing is decided of it.
			// Already-ended rows settle normally; live unheld rows stamp
			// provider_read_at and evidence-based started_at without marking
			// their unresolved import_record as read so import.review
			// (unreadable:absent) stays open.
			if read.Unheld {
				read.Err = recordProviderRecordAbsent(ctx, q, sub)
				if read.Err == nil {
					if liveStatus(sub.Status) {
						read.Err = subscriptions.StampUnheldProviderRead(ctx, q, sub.MerchantID, sub.ID, now)
					} else {
						read.Err = subscriptions.StampProviderRead(ctx, q, sub.MerchantID, sub.ID, now)
					}
				}
			}
		case TraitsFor(provider).SettlesFullRead:
			if read.Unheld && needsVerify[sub.ID] {
				read.Err = recordProviderRecordAbsent(ctx, q, sub)
			}
			if read.Err == nil && (!read.Unheld || row.Imported || !needsVerify[sub.ID]) {
				read.Err = settlePSPRead(ctx, v.DB, lc, sub, read, now)
			}
		}
		decide := read.Err == nil && read.Snapshot != nil && !read.Unheld && liveStatus(sub.Status)
		if decide && read.Terms != nil {
			// It is decided as its read settled it (its price and start), on
			// the terms the read states: its charges then land in their cycles.
			sub, read.Err = acceptReadTerms(ctx, w, repo, sub, read.Terms)
		}
		if read.Err == nil && !read.Unheld && !liveStatus(sub.Status) && readSchedulePaused(sub, read) {
			if _, err := StagePausedEndedNMICancel(ctx, v.DB, sub, now); err != nil {
				read.Err = err
			}
		}
		if read.Err != nil {
			if !IsWrongAccount(read.Err) {
				failed.Add(billing.SubscriptionID(sub.ID).String(), read.Err)
			}
			continue
		}
		settled[sub.ID] = true
		if decide {
			live, snaps[sub.ID] = append(live, sub), read.Snapshot
			if read.Terms != nil && (read.Terms.NextBillingAt != nil || read.Terms.Paused) {
				roster = append(roster, *read.Terms)
			}
		}
	}
	// A live subscription is decided from its read as the verifier decides
	// any. A decision read on a rail with overdue-cycle settlement then
	// settles its overdue cycles.
	var conclusive map[uuid.UUID]bool
	if len(live) > 0 {
		var settler OverdueCycleSettler
		if s, ok := reader.(OverdueCycleSettler); ok && mode != readFull {
			settler = s
		}
		var undecided map[uuid.UUID]error
		conclusive, undecided, err = applyVerified(ctx, v.DB, lc, live, snaps, now, settler)
		if err != nil {
			return nil, err
		}
		for id, err := range undecided {
			if isCredentialsRefused(err) {
				recordPSPReads(ctx, v.DB, mid.UUID(), psp, now, err)
				return nil, err
			}
			if _, ok := BackoffUntil(err); ok {
				return nil, err
			}
			delete(settled, id)
			reads[id].Err = err
			failed.Add(billing.SubscriptionID(id).String(), fmt.Errorf("decide: %w", err))
		}
		// An active CCBill subscription whose price is not yet known has no
		// billing cycle for ccbillFirstPeriod, leaving current_period_ends_at
		// NULL even though viewSubscriptionStatus confirmed a future
		// next_billing_at. Bound its first paid period cleanly from that future
		// schedule boundary without inventing a price or inflating MRR.
		for _, sub := range live {
			if sub.Rail != models.RailCCBill || !settled[sub.ID] || sub.CancelAtPeriodEnd {
				continue
			}
			snap := snaps[sub.ID]
			if snap == nil {
				continue
			}
			var remote *RemoteSubscription
			for i := range snap.Subscriptions {
				r := &snap.Subscriptions[i]
				if !rails.SameSubscription(string(sub.Rail), r.RailSubscriptionID, sub.RailSubscriptionID) {
					continue
				}
				if r.Status != SubscriptionStatusActive {
					remote = nil
					break
				}
				remote = r
			}
			if remote == nil || remote.Paused || remote.NextBillingAt == nil || !remote.NextBillingAt.After(now) {
				continue
			}
			cur, rerr := repo.GetByID(ctx, sub.ID)
			if rerr != nil || cur.Status != models.StatusActive || cur.CancelAtPeriodEnd || cur.CurrentPeriodEndsAt != nil {
				continue
			}
			cycle := billingCycle{}
			if cur.PriceID != uuid.Nil {
				if h, m, cerr := cycleOf(ctx, v.DB, cur); cerr == nil {
					cycle = billingCycle{h, m}
				}
			}
			if !cycle.known() && (remote.IntervalDays > 0 || remote.IntervalMonths > 0) {
				cycle = billingCycle{remote.IntervalDays * 24, remote.IntervalMonths}
			}
			to := remote.NextBillingAt.UTC()
			var fromPtr *time.Time
			if from := ccbillSchedulePeriodStart(cur, cycle, latestCharge(snap.Transactions), remote.LastBilledAt, to, now); !from.IsZero() {
				fromPtr = &from
			}
			applied, aerr := ApplyDecision(mrrhistory.ForRestate(ctx), v.DB, lc, cur, Decision{
				Kind:             TransitionFirstPeriod,
				NewPeriodStart:   fromPtr,
				NewPeriodEnd:     &to,
				ReadAt:           snap.FetchedAt,
				DecidedStatus:    string(cur.Status),
				DecidedPeriodEnd: cur.CurrentPeriodEndsAt,
				Reason:           "ccbill_first_period_from_schedule",
			}, now)
			if aerr != nil {
				v.Log.WarnContext(ctx, "psp reads: could not bound active CCBill period from provider schedule", "subscription_id", sub.ID, logx.Err(aerr))
				continue
			}
			if applied {
				if conclusive == nil {
					conclusive = map[uuid.UUID]bool{}
				}
				conclusive[sub.ID] = true
			}
		}
	}
	settlementErr := map[uuid.UUID]error{}
	// The MRR history the facts each settled row's read recorded give: a row
	// that fails is read again.
	if err := settleHistory(ctx, v.DB, mid.UUID(), subs, reads, settled, now); err != nil {
		for _, sub := range subs {
			if settled[sub.ID] {
				delete(settled, sub.ID)
				settlementErr[sub.ID] = fmt.Errorf("history: %w", err)
			}
		}
		failed.Add("history", err)
	}
	// Settle ended book subscriptions' paid-through end dates on full reads,
	// and recompute derived customer access for every settled row.
	if unsettled, err := settleReadEndedBooksAndRecompute(ctx, v.DB, mid.UUID(), subs, reads, settled, mode == readFull, now); err != nil {
		for _, id := range unsettled {
			if settled[id] {
				delete(settled, id)
				settlementErr[id] = fmt.Errorf("access projection: %w", err)
			}
		}
		failed.Add("access projection", err)
	}
	// What the batch settled counts down its imports' waiting reads.
	read := resolved
	for id := range settled {
		read = append(read, id)
	}
	if err := RefreshSubscriptionImports(ctx, q, mid.UUID(), read); err != nil {
		failed.Add("import reads", err)
	}
	// A full read answers each of its rows' reasons; a decision read only
	// their verifications, a reason queued meanwhile waiting for its own.
	full := mode == readFull
	type abandonedRow struct {
		sub       *models.Subscription
		row       gen.ListDuePSPReadsRow
		cause     error
		permanent bool
	}
	type wrongAccountRow struct {
		sub   *models.Subscription
		cause error
	}
	var done, inconclusive, abandoned, wrongAccount []uuid.UUID
	var abandonedRows []abandonedRow
	var wrongAccountRows []wrongAccountRow
	for _, row := range due {
		id := row.SubscriptionID
		cause, charge := resolving[id]
		settleFail := false
		switch {
		case charge && cause == nil:
			continue // its resolution took it off the queue
		case settled[id]:
			if needsVerify[id] && !conclusive[id] {
				if reads[id] != nil && reads[id].TransactionsDeferred {
					done = append(done, id)
				} else if sub := subByID[id]; sub != nil && liveStatus(sub.Status) {
					inconclusive = append(inconclusive, id)
				} else {
					done = append(done, id)
				}
			} else {
				done = append(done, id)
			}
			continue
		case settlementErr[id] != nil:
			// The provider read succeeded and only post-read DB settlement
			// failed: preserve the DB error and retry instead of abandoning.
			cause = settlementErr[id]
			settleFail = true
		case charge:
		case reads[id] != nil && reads[id].Err != nil:
			cause = reads[id].Err
		default:
			cause = errors.New("the provider read failed")
		}
		if !settleFail && IsWrongAccount(cause) {
			wrongAccount = append(wrongAccount, id)
			if sub := subByID[id]; sub != nil {
				wrongAccountRows = append(wrongAccountRows, wrongAccountRow{
					sub:   sub,
					cause: cause,
				})
			}
			continue
		}
		if !settleFail && shouldAbandonPSPRead(cause, row.Attempts) {
			abandoned = append(abandoned, id)
			if sub := subByID[id]; sub != nil {
				abandonedRows = append(abandonedRows, abandonedRow{
					sub:       sub,
					row:       row,
					cause:     cause,
					permanent: isPermanentPSPReadError(cause),
				})
			}
			continue
		}
		reason := truncate(cause.Error(), 400)
		if err := q.DeferPSPReads(ctx, gen.DeferPSPReadsParams{DueAt: now.Add(pspReadBackoff(row.Attempts)), LastError: &reason, ReadAt: now,
			MerchantID: mid.UUID(), Ids: []uuid.UUID{id}, FullRead: full}); err != nil {
			return nil, err
		}
	}
	if len(wrongAccount) > 0 {
		if err := v.DB.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
			q := v.DB.NewWithPgxTx(tx).Gen(ctx)
			for _, w := range wrongAccountRows {
				if liveStatus(w.sub.Status) {
					if err := recordWrongAccountSubscription(ctx, q, w.sub, w.cause); err != nil {
						return err
					}
					if _, err := q.MarkImportUnresolved(ctx, gen.MarkImportUnresolvedParams{
						MerchantID: w.sub.MerchantID,
						ObjectID:   w.sub.ID,
						Reason:     "wrong_account",
					}); err != nil && !errors.Is(err, pgx.ErrNoRows) {
						return err
					}
					if err := subscriptions.StampUnheldProviderRead(ctx, q, w.sub.MerchantID, w.sub.ID, now); err != nil {
						return err
					}
				} else {
					if err := subscriptions.StampProviderRead(ctx, q, w.sub.MerchantID, w.sub.ID, now); err != nil {
						return err
					}
				}
			}
			return q.DeletePSPReads(ctx, gen.DeletePSPReadsParams{MerchantID: mid.UUID(), Ids: wrongAccount})
		}); err != nil {
			return nil, err
		}
		v.Log.WarnContext(ctx, "psp reads: isolated wrong-account subscriptions into incident", "psp_id", psp, "rows", len(wrongAccount))
	}
	if len(abandoned) > 0 {
		if err := v.DB.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
			q := v.DB.NewWithPgxTx(tx).Gen(ctx)
			for _, a := range abandonedRows {
				if err := recordPSPReadUnreadable(ctx, q, a.sub, a.row, a.cause, a.permanent); err != nil {
					return err
				}
			}
			return q.DeletePSPReads(ctx, gen.DeletePSPReadsParams{MerchantID: mid.UUID(), Ids: abandoned})
		}); err != nil {
			return nil, err
		}
		v.Log.WarnContext(ctx, "psp reads: abandoned non-retryable rows", "psp_id", psp, "rows", len(abandoned))
	}
	if len(done) > 0 || len(inconclusive) > 0 {
		// Its customer converges on what the read settled: a duplicate pair
		// waits for both reads (ConDuplicateSubscriptions).
		customers := map[uuid.UUID]bool{}
		var wrongAccountCleared []string
		for _, sub := range subs {
			if settled[sub.ID] && reads[sub.ID] != nil && reads[sub.ID].Err == nil && !reads[sub.ID].Unheld {
				wrongAccountCleared = append(wrongAccountCleared, subscriptionRecord(sub.ID))
			}
		}
		for _, sub := range append(subs, charged...) {
			if slices.Contains(done, sub.ID) || slices.Contains(inconclusive, sub.ID) {
				customers[sub.CustomerID] = true
			}
		}
		if err := v.DB.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
			txdb := v.DB.NewWithPgxTx(tx)
			q := txdb.Gen(ctx)
			if len(done) > 0 {
				if err := q.SettlePSPReads(ctx, gen.SettlePSPReadsParams{MerchantID: mid.UUID(), Ids: done, FullRead: full}); err != nil {
					return err
				}
				if err := mrrhistory.RecordUnverifiedRisk(ctx, q, mid.UUID(), done, false, now); err != nil {
					return err
				}
			}
			// A live row the provider read could not settle keeps a
			// verification read in billing.psp_reads with exponential backoff
			// (1h -> 2h -> 4h -> 8h -> 16h -> 24h, weekly once attempts >= 10).
			if len(inconclusive) > 0 {
				if err := q.ParkInconclusivePSPReads(ctx, gen.ParkInconclusivePSPReadsParams{
					MerchantID: mid.UUID(),
					Ids:        inconclusive,
					ReadAt:     now,
					FullRead:   full,
				}); err != nil {
					return err
				}
				if err := mrrhistory.RecordUnverifiedRisk(ctx, q, mid.UUID(), inconclusive, true, now); err != nil {
					return err
				}
			}
			if len(wrongAccountCleared) > 0 {
				if _, err := incidents.Clear(ctx, q, mid.UUID(), incidents.DriftWrongAccount, wrongAccountCleared...); err != nil {
					return err
				}
			}
			for customer := range customers {
				if err := jobargs.QueueCustomerConverge(ctx, txdb, mid, customer); err != nil {
					return err
				}
			}
			return nil
		}); err != nil {
			return nil, err
		}
	}
	if err := failed.Err(); err != nil {
		v.Log.WarnContext(ctx, "psp reads: rows deferred", "psp_id", psp, logx.Err(err))
	}
	if providerUnread != nil {
		recordPSPReads(ctx, v.DB, mid.UUID(), psp, now, providerUnread)
		return roster, providerUnread
	}
	// The provider answered: the queue's decision reads keep its known-through.
	if mode == readVerify {
		recordPSPReads(ctx, v.DB, mid.UUID(), psp, now, nil)
	}
	if mode == readFull && (batchProviderSettled(subs, settled, resolved, charges) > 0 || len(wrongAccount) > 0) {
		recordPSPReadProgress(ctx, v.DB, mid.UUID(), psp, now)
	}
	return roster, nil
}

// unreadBatch defers every row of a batch its provider did not answer, its
// error kept on it, records the PSP's failed read and answers ErrProviderUnread.
func (v *Verifier) unreadBatch(ctx context.Context, mid billing.MerchantID, psp uuid.UUID, due []gen.ListDuePSPReadsRow, now time.Time, mode readMode, cause error) error {
	q := v.DB.Gen(ctx)
	reason := truncate(cause.Error(), 400)
	for _, row := range due {
		if err := q.DeferPSPReads(ctx, gen.DeferPSPReadsParams{DueAt: now.Add(pspReadBackoff(row.Attempts)), LastError: &reason, ReadAt: now,
			MerchantID: mid.UUID(), Ids: []uuid.UUID{row.SubscriptionID}, FullRead: mode == readFull}); err != nil {
			return err
		}
	}
	v.Log.WarnContext(ctx, "psp reads: the provider could not be read; the batch waits", "psp_id", psp, "rows", len(due), "catch_up", mode == readCatchUp, logx.Err(cause))
	recordPSPReads(ctx, v.DB, mid.UUID(), psp, now, cause)
	if errors.Is(cause, ErrProviderUnread) {
		return cause
	}
	return fmt.Errorf("%w: %w", ErrProviderUnread, cause)
}

func unreadNextDue(next *time.Time, now time.Time) *time.Time {
	if next == nil {
		return nil
	}
	floor := now.Add(unreadRetryCooldown)
	if next.Before(floor) {
		return &floor
	}
	return next
}

func firstProviderUnread(first error, rest ...error) error {
	if errors.Is(first, ErrProviderUnread) {
		return first
	}
	for _, err := range rest {
		if errors.Is(err, ErrProviderUnread) {
			return err
		}
	}
	return nil
}

func allBatchUnread(subs []*models.Subscription, reads map[uuid.UUID]*PSPRead, charges map[uuid.UUID]string, chargeErr error) bool {
	if len(subs) == 0 && len(charges) == 0 {
		return false
	}
	if len(charges) > 0 && chargeErr == nil {
		return false
	}
	for _, sub := range subs {
		r := reads[sub.ID]
		if r == nil || r.Err == nil {
			return false
		}
	}
	return true
}

// readErrs are the reads' errors.
func readErrs(reads map[uuid.UUID]*PSPRead) []error {
	out := make([]error, 0, len(reads))
	for _, r := range reads {
		if r != nil && r.Err != nil {
			out = append(out, r.Err)
		}
	}
	return out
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
// settleHistory writes the MRR history for each settled row in the batch.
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

// latestCharge is the latest successful charge among txns, nil for none.
func latestCharge(txns []RemoteTransaction) *time.Time {
	var at *time.Time
	for i := range txns {
		t := &txns[i]
		if t.Success && (t.Type == TransactionTypeSale || t.Type == TransactionTypeSettlement) && !t.OccurredAt.IsZero() && (at == nil || t.OccurredAt.After(*at)) {
			at = &t.OccurredAt
		}
	}
	return at
}

// settleReadEndedBooksAndRecompute settles ended_at on ended book subscriptions
// when full-read charge evidence dates their paid-through, and recomputes
// derived product_access for every settled customer in the batch.
func settleReadEndedBooksAndRecompute(ctx context.Context, d *db.DB, merchantID uuid.UUID, subs []*models.Subscription, reads map[uuid.UUID]*PSPRead, settled map[uuid.UUID]bool, fullRead bool, now time.Time) ([]uuid.UUID, error) {
	var failed []uuid.UUID
	var errs error
	recomputed := map[uuid.UUID]bool{}
	for _, sub := range subs {
		r := reads[sub.ID]
		if !settled[sub.ID] || r == nil || r.Unheld {
			continue
		}
		var charged *time.Time
		if fullRead && r.Snapshot != nil && !r.TransactionsDeferred {
			charged = latestCharge(r.Snapshot.Transactions)
		}
		err := d.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
			txdb := d.NewWithPgxTx(tx)
			if sub.CustomerID != uuid.Nil {
				if _, err := txdb.Gen(ctx).LockCustomerForSpend(ctx, gen.LockCustomerForSpendParams{MerchantID: sub.MerchantID, ID: sub.CustomerID}); err != nil && !errors.Is(err, pgx.ErrNoRows) {
					return err
				}
			}
			cur, err := subscriptions.NewSubscriptionRepo(txdb).GetByIDForUpdate(ctx, sub.ID)
			if err != nil {
				return err
			}
			if fullRead && ((cur.Status == models.StatusEnded && cur.EndedAt != nil) ||
				(cur.Status == models.StatusActive && cur.CancelAtPeriodEnd && cur.CurrentPeriodEndsAt != nil)) {
				if _, err := subscriptions.SettleEndedBookPeriod(ctx, txdb, cur, charged, nil, now); err != nil {
					return err
				}
				recomputed[cur.CustomerID] = true
				return nil
			}
			if recomputed[cur.CustomerID] {
				return nil
			}
			if err := entitlements.NewEntitlementService(txdb).RecomputeCustomerAccessAt(ctx, cur.CustomerID, now); err != nil {
				return err
			}
			recomputed[cur.CustomerID] = true
			return nil
		})
		if err != nil {
			failed = append(failed, sub.ID)
			errs = errors.Join(errs, fmt.Errorf("settle access projection %s: %w", billing.SubscriptionID(sub.ID), err))
		}
	}
	return failed, errs
}

// liveStatus: a subscription not ended, which a read is decided for.
func liveStatus(s models.SubscriptionStatus) bool { return s != models.StatusEnded }

// settlePSPRead records what a provider's read gives of one subscription:
// its start and, through its plan, its price, where no source recorded them.
// An ended subscription's transactions are recorded here; a live one's by
// its decision. The read then settles the row (subscriptions.StampProviderRead),
// dating what its provider did not from the evidence recorded; one the
// provider does not hold, or whose price its record does not give, is an
// import.subscription.unreadable finding.
func settlePSPRead(ctx context.Context, d *db.DB, lc *subscriptions.SubscriptionLifecycleService, sub *models.Subscription, read *PSPRead, now time.Time) error {
	if read.Unheld {
		// An ended subscription (or one already scheduled to cancel at period
		// end) its provider no longer holds is history / already canceled: read.
		if !liveStatus(sub.Status) || sub.CancelAtPeriodEnd {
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
	var txns []RemoteTransaction
	if read.Snapshot != nil {
		txns = read.Snapshot.Transactions
	}
	var start *time.Time
	if read.Terms != nil && ShouldRecoverStart(sub, read.Terms.StartedAt, now) {
		start = read.Terms.StartedAt
	} else if sub.StartedAt != nil && sub.StartedAt.After(now) {
		recovered := recoverFutureStart(ctx, d, sub, read, txns, now)
		start = &recovered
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
			if err := recordScheduleAttempts(payments.ObservedVia(ctx, "pull"), d.Gen(ctx), current, txns); err != nil {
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

// recoverFutureStart derives a past-or-present started_at when a persisted
// subscription carries a future started_at (e.g. from an NMI delayed-start
// start_date): earliest approved charge <= now, else one billing cycle before
// its declared start or next billing date when <= now, else now.
func recoverFutureStart(ctx context.Context, d *db.DB, sub *models.Subscription, read *PSPRead, txns []RemoteTransaction, now time.Time) time.Time {
	now = now.UTC()
	var earliest *time.Time
	for i := range txns {
		t := &txns[i]
		if !t.Success || (t.Type != TransactionTypeSale && t.Type != TransactionTypeSettlement) || t.OccurredAt.IsZero() || t.OccurredAt.After(now) {
			continue
		}
		at := t.OccurredAt.UTC()
		if earliest == nil || at.Before(*earliest) {
			earliest = &at
		}
	}
	if earliest != nil {
		return *earliest
	}
	var anchor *time.Time
	var hours, months int
	if read != nil && read.Terms != nil {
		if read.Terms.StartedAt != nil && !read.Terms.StartedAt.IsZero() {
			t := read.Terms.StartedAt.UTC()
			anchor = &t
		} else if read.Terms.NextBillingAt != nil && !read.Terms.NextBillingAt.IsZero() {
			t := read.Terms.NextBillingAt.UTC()
			anchor = &t
		}
		hours, months = read.Terms.IntervalDays*24, read.Terms.IntervalMonths
	}
	if anchor == nil {
		if sub.CurrentPeriodEndsAt != nil && !sub.CurrentPeriodEndsAt.IsZero() {
			t := sub.CurrentPeriodEndsAt.UTC()
			anchor = &t
		} else if sub.StartedAt != nil && !sub.StartedAt.IsZero() {
			t := sub.StartedAt.UTC()
			anchor = &t
		}
	}
	if hours <= 0 && months <= 0 && sub.ProviderTerms != nil {
		hours, months = sub.ProviderTerms.Hours, sub.ProviderTerms.Months
	}
	if hours <= 0 && months <= 0 && sub.PriceID != uuid.Nil {
		if h, m, err := cycleOf(ctx, d, sub); err == nil {
			hours, months = h, m
		}
	}
	if anchor != nil && (hours > 0 || months > 0) {
		if origin := addCycle(*anchor, -1, hours, months); !origin.After(now) {
			return origin
		}
	}
	return now
}

// applyPSPCards gives each stored card the details its provider now holds
// and stamps its verification standing (verified or unconfirmed).
func applyPSPCards(ctx context.Context, d *db.DB, lc *subscriptions.SubscriptionLifecycleService, merchantID uuid.UUID, cards []PSPCard, now time.Time) error {
	if len(cards) == 0 {
		return nil
	}
	return d.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		txdb := d.NewWithPgxTx(tx)
		q := txdb.Gen(ctx)
		for _, c := range cards {
			if c.Unconfirmed {
				if _, err := payments.MarkPaymentMethodUnconfirmed(ctx, q, merchantID, c.PaymentMethodID, now); err != nil {
					return err
				}
				continue
			}
			ev := payments.CardEvent{MerchantID: merchantID, PaymentMethodID: c.PaymentMethodID, Source: payments.SourceProviderRead,
				Card: payments.Card{Card: c.Card}, At: now}
			if _, _, err := lc.ApplyCardLifecycle(ctx, txdb, ev); err != nil {
				return err
			}
			if _, err := payments.MarkPaymentMethodVerified(ctx, q, merchantID, c.PaymentMethodID, now); err != nil {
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
			RailCustomerRef: billed.CustomerRef, RailMethodRef: billed.MethodRef, PspID: &psp,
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

// batchBackoffError returns the first error in errs carrying a provider backoff.
// When that backoff is also a credentials refusal (e.g. CCBill auth-lockout
// circuit breaker), onCredentialsRefused runs first so the PSP transitions to
// credentials_refused and fires unavailability alerts while rows remain due.
func batchBackoffError(errs []error, onCredentialsRefused func(error)) error {
	for _, err := range errs {
		if _, ok := BackoffUntil(err); ok {
			if isCredentialsRefused(err) && onCredentialsRefused != nil {
				onCredentialsRefused(err)
			}
			return err
		}
	}
	return nil
}

// batchProviderSettled counts subscriptions in a batch that were actually
// answered and settled from the provider (excluding rows that were only
// dropped because the local subscription was already gone, and charge
// resolutions that had no valid provider charge ID to query).
func batchProviderSettled(subs []*models.Subscription, settled map[uuid.UUID]bool, resolved []uuid.UUID, charges map[uuid.UUID]string) int {
	n := 0
	for _, id := range resolved {
		if c := strings.TrimSpace(charges[id]); c != "" && !strings.Contains(c, ",") {
			n++
		}
	}
	for _, sub := range subs {
		if settled[sub.ID] {
			n++
		}
	}
	return n
}
