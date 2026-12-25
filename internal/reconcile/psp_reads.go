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
// leaving the subscription's status and access untouched. A read whose
// settlement keeps failing (retried) stays queued: its PSP stays stale.
func recordPSPReadUnreadable(ctx context.Context, q *gen.Queries, sub *models.Subscription, row gen.ListDuePSPReadsRow, cause error, permanent, retried bool) error {
	reason := truncate(cause.Error(), 400)
	if row.Imported && !retried {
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
	if retried {
		action = fmt.Sprintf("OpenRails read %s subscription %s from its provider but could not record the read after %d attempt(s): %s. The subscription was left unchanged and its read is retried; its PSP stays stale until the read is recorded.",
			sub.Rail, sub.RailSubscriptionID, row.Attempts+1, reason)
	}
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
	st := &readLoopState{}
	err := v.DB.RunInMerchantConn(merchant.WithID(ctx, mid), func(ctx context.Context) error {
		now := v.Clock.Now()
		armed, provider, arming := v.Builder.ArmPSP(ctx, mid, psp)
		switch arming {
		case PSPArmingUnavailable:
			return fmt.Errorf("psp reads %s: %w", psp, ErrPSPConfigUnavailable)
		case PSPDisabled:
			return nil
		case PSPUnarmed:
			// Its credentials are missing: its rows wait on them, polling
			// nothing, until their release wakes this job.
			return v.blockReads(ctx, holds.PSPCredentials(mid.UUID(), psp, "its credentials are missing"))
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
		plan, err := v.planQueuedReads(ctx, q, mid, psp, provider, full, now)
		if err != nil {
			return err
		}
		full = plan.full
		reader := v.pspReaderWith(provider, armed, mid.UUID(), psp, plan.bootstrap, plan.imported)
		if reader == nil {
			v.Log.WarnContext(ctx, "psp reads: the PSP's rail has no reader; its rows wait", "psp_id", psp, "rail", provider)
			at := now.Add(time.Hour)
			next = &at
			return nil
		}
		lc := v.lifecycle()
		if plan.initialImportBeforeHotWindow && len(verify) > 0 {
			verify, err = deferHotWindowVerifyReads(ctx, q, mid.UUID(), psp, verify, now)
			if err != nil {
				return err
			}
		}
		// Decision reads (verify) run first so live verifications never wait on
		// a large preparatory bootstrap.
		if err := v.runReadLoop(ctx, lc, reader, provider, psp, verify, now, readVerify, st); err != nil {
			return err
		}
		runFull := len(full) > 0
		if !st.stopped() && runFull {
			if streamer, ok := reader.(StreamingBootstrapReader); ok {
				var err error
				full, runFull, err = v.runStreamingBootstrap(ctx, q, lc, streamer, provider, mid, psp, full, now, &plan, st)
				if err != nil {
					return err
				}
			}
		}
		if !st.stopped() && runFull {
			if err := v.runReadLoop(ctx, lc, reader, provider, psp, full, now, readFull, st); err != nil {
				return err
			}
		}
		plan.full = full
		next, err = v.finalizeReadQueuedPass(ctx, q, reader, provider, mid, psp, now, &plan, st)
		return err
	})
	return finalizeReadQueuedOutcome(st.backoff, next, err, v.Clock.Now())
}

type readLoopState struct {
	roster       []RemoteSubscription
	backoff      *time.Time
	unread       bool
	credsRefused error
	processed    int
}

func (s *readLoopState) stopped() bool {
	return s.unread || s.backoff != nil || s.credsRefused != nil
}

// recordErr classifies a readBatch / streaming-bootstrap error once:
// credentials refused, pacing backoff, and provider-unread halt the pass
// cleanly; any other error is returned as fatal.
func (s *readLoopState) recordErr(err error) (stopped bool, fatal error) {
	if err == nil {
		return false, nil
	}
	if isCredentialsRefused(err) {
		s.credsRefused = err
		return true, nil
	}
	if until, ok := BackoffUntil(err); ok {
		s.backoff = &until
		return true, nil
	}
	if errors.Is(err, ErrProviderUnread) {
		s.unread = true
		return true, nil
	}
	return false, err
}

func (v *Verifier) runReadLoop(
	ctx context.Context,
	lc *subscriptions.SubscriptionLifecycleService,
	reader PSPReader,
	provider Provider,
	psp uuid.UUID,
	rows []gen.ListDuePSPReadsRow,
	now time.Time,
	mode readMode,
	st *readLoopState,
) error {
	batchSize := max(reader.Batch(), 1)
	for len(rows) > 0 {
		n := min(len(rows), batchSize)
		read, err := v.readBatch(ctx, lc, reader, provider, psp, rows[:n], now, mode)
		if err != nil {
			if errors.Is(err, ErrProviderUnread) {
				st.roster = append(st.roster, read...)
			}
			stopped, fatal := st.recordErr(err)
			if stopped {
				return nil
			}
			return fatal
		}
		st.roster = append(st.roster, read...)
		st.processed += n
		rows = rows[n:]
	}
	return nil
}

type queuedReadPlan struct {
	full                         []gen.ListDuePSPReadsRow
	hadFull                      bool
	hadLiveFull                  bool
	imported                     bool
	hasHistoryProvider           bool
	initialImportBeforeHotWindow bool
	bootstrap                    bool
	deferEndedImport             bool
	pausedEndedImport            bool
	rosterWalkedInStream         bool
	streamDeferredTxns           bool
}

func (v *Verifier) planQueuedReads(
	ctx context.Context,
	q *gen.Queries,
	mid billing.MerchantID,
	psp uuid.UUID,
	provider Provider,
	full []gen.ListDuePSPReadsRow,
	now time.Time,
) (queuedReadPlan, error) {
	plan := queuedReadPlan{
		hadFull:  len(full) > 0,
		imported: slices.ContainsFunc(full, func(r gen.ListDuePSPReadsRow) bool { return r.Imported }),
	}
	if plan.hadFull {
		if _, err := q.NextPreparatoryPSPReadDue(ctx, gen.NextPreparatoryPSPReadDueParams{MerchantID: mid.UUID(), PspID: psp}); err == nil {
			plan.hadLiveFull = true
		} else if !errors.Is(err, pgx.ErrNoRows) {
			return plan, err
		}
	}
	_, plan.hasHistoryProvider = rails.As[HistoryProvider](v.Builder.Rails, models.Rail(provider))
	if plan.hasHistoryProvider {
		if _, syncRows, fErr := PSPFreshness(ctx, q, mid.UUID(), &psp, now); fErr == nil && len(syncRows) == 1 {
			plan.initialImportBeforeHotWindow = shouldDeferInitialImportReads(syncRows[0], plan.imported, now)
		}
	}
	plan.bootstrap = len(full) > bootstrapRows
	plan.deferEndedImport = plan.initialImportBeforeHotWindow
	plan.full, plan.pausedEndedImport = filterPausedEndedImport(full, plan.deferEndedImport)
	return plan, nil
}

func deferHotWindowVerifyReads(
	ctx context.Context,
	q *gen.Queries,
	merchantID, psp uuid.UUID,
	verify []gen.ListDuePSPReadsRow,
	now time.Time,
) ([]gen.ListDuePSPReadsRow, error) {
	verifyIDs := make([]uuid.UUID, len(verify))
	for i, row := range verify {
		verifyIDs[i] = row.SubscriptionID
	}
	waitingIDs, err := q.ListHotWindowUnsettledByIDs(ctx, gen.ListHotWindowUnsettledByIDsParams{
		MerchantID: merchantID, PspID: psp, Ids: verifyIDs,
	})
	if err != nil || len(waitingIDs) == 0 {
		return verify, err
	}
	if err := q.DeferPSPReads(ctx, gen.DeferPSPReadsParams{
		MerchantID: merchantID, Ids: waitingIDs, ReadAt: now, DueAt: now.Add(deferredHotWindowVerifyWait), FullRead: false,
	}); err != nil {
		return nil, err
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
	return filtered, nil
}

func (v *Verifier) runStreamingBootstrap(
	ctx context.Context,
	q *gen.Queries,
	lc *subscriptions.SubscriptionLifecycleService,
	streamer StreamingBootstrapReader,
	provider Provider,
	mid billing.MerchantID,
	psp uuid.UUID,
	full []gen.ListDuePSPReadsRow,
	now time.Time,
	plan *queuedReadPlan,
	st *readLoopState,
) ([]gen.ListDuePSPReadsRow, bool, error) {
	beforeProcessed := st.processed
	streamImported := false
	streamBatchStopped := false
	streamOpts := StreamingBootstrapOptions{
		LandGaps:          plan.imported && !v.pspArchived(ctx, mid, psp),
		DeferTransactions: plan.initialImportBeforeHotWindow,
	}
	streamRes, err := streamer.StreamBootstrap(ctx, streamOpts, func(railKeys []string, pageReader PSPReader) error {
		if len(railKeys) == 0 {
			return nil
		}
		matched, err := q.ListDuePSPReadsByRailRefs(ctx, gen.ListDuePSPReadsByRailRefsParams{
			MerchantID: mid.UUID(), PspID: psp, RailKeys: railKeys, Now: now,
		})
		if err != nil || len(matched) == 0 {
			return err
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
		if err := v.runReadLoop(ctx, lc, pageReader, provider, psp, rows, now, readFull, st); err != nil {
			return err
		}
		if st.stopped() {
			streamBatchStopped = true
			if st.credsRefused != nil {
				return st.credsRefused
			}
			if st.unread {
				return ErrProviderUnread
			}
			return &backoffStopError{until: *st.backoff}
		}
		return nil
	})
	streamed := st.processed - beforeProcessed
	plan.imported = plan.imported || streamImported
	plan.rosterWalkedInStream = streamRes.RosterWalked
	plan.streamDeferredTxns = streamRes.DeferredTransactions
	if qErr := v.queueStreamBootstrapGaps(ctx, mid, psp, provider, streamRes, now); qErr != nil {
		return full, false, qErr
	}
	if err != nil {
		var bs *backoffStopError
		if errors.As(err, &bs) {
			return full, false, nil
		}
		if !streamBatchStopped && (isCredentialsRefused(err) || errors.Is(err, ErrProviderUnread)) {
			recordPSPReads(ctx, v.DB, mid.UUID(), psp, now, err)
		}
		if stopped, fatal := st.recordErr(err); stopped {
			return full, false, nil
		} else if fatal != nil {
			return full, false, fatal
		}
	}
	if streamRes.Handled && streamed > 0 {
		return full, false, nil
	}
	if !streamRes.Handled && streamed > 0 {
		refreshed, rerr := q.ListDuePSPReads(ctx, gen.ListDuePSPReadsParams{MerchantID: mid.UUID(), PspID: psp, Now: now, RowLimit: pspReadsPerRun})
		if rerr != nil {
			return full, false, rerr
		}
		full = full[:0]
		for _, row := range refreshed {
			if row.Preparatory {
				full = append(full, row)
				plan.imported = plan.imported || row.Imported
			}
		}
		var pausedRefreshed bool
		full, pausedRefreshed = filterPausedEndedImport(full, plan.deferEndedImport)
		plan.pausedEndedImport = plan.pausedEndedImport || pausedRefreshed
		return full, len(full) > 0, nil
	}
	return full, true, nil
}

type backoffStopError struct{ until time.Time }

func (e *backoffStopError) Error() string { return "psp read backoff" }

func (v *Verifier) queueStreamBootstrapGaps(ctx context.Context, mid billing.MerchantID, psp uuid.UUID, provider Provider, streamRes StreamingBootstrapResult, now time.Time) error {
	var landedForQueue []uuid.UUID
	if !streamRes.DeferredTransactions {
		landedForQueue = streamRes.LandedGaps
	}
	if len(landedForQueue) > 0 || len(streamRes.ConvergeGaps) > 0 || len(streamRes.LandedGapCustomers) > 0 {
		if err := v.DB.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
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
		}); err != nil {
			return err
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
	return nil
}

func (v *Verifier) finalizeReadQueuedPass(
	ctx context.Context,
	q *gen.Queries,
	reader PSPReader,
	provider Provider,
	mid billing.MerchantID,
	psp uuid.UUID,
	now time.Time,
	plan *queuedReadPlan,
	st *readLoopState,
) (*time.Time, error) {
	if len(st.roster) > 0 {
		w := &PGLocalWriter{DB: v.DB, Now: func() time.Time { return now }}
		if _, err := w.AcceptProviderSchedules(ctx, psp, &RemoteSnapshot{Provider: provider, FetchedAt: now, Subscriptions: st.roster}, false, nil); err != nil {
			v.Log.WarnContext(ctx, "psp reads: provider schedules not accepted", "psp_id", psp, logx.Err(err))
		}
	}
	if st.credsRefused != nil {
		if err := v.blockReads(ctx, holds.PSPCredentials(mid.UUID(), psp, st.credsRefused.Error())); err != nil {
			return nil, err
		}
		return nil, st.credsRefused
	}
	if st.backoff != nil {
		return nil, nil
	}
	var next *time.Time
	at, err := q.NextPSPReadDue(ctx, gen.NextPSPReadDueParams{MerchantID: mid.UUID(), PspID: psp})
	switch {
	case err == nil:
		next = &at
	case !errors.Is(err, pgx.ErrNoRows):
		return nil, err
	}
	if st.unread {
		nowAt := v.Clock.Now()
		next = unreadNextDue(next, nowAt)
		if next != nil {
			if err := q.CooldownPSPReads(ctx, gen.CooldownPSPReadsParams{
				MerchantID: mid.UUID(), PspID: psp, Now: nowAt, DueAt: *next,
			}); err != nil {
				return nil, err
			}
		}
		return next, nil
	}
	if plan.pausedEndedImport && len(plan.full) == 0 {
		if v.DB.RiverProducerBound() {
			if err := v.DB.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
				_, err := v.DB.NewWithPgxTx(tx).InsertRiverJobTx(ctx, tx, PSPHistoryArgs{MerchantID: mid.UUID(), PSPID: psp}, nil)
				return err
			}); err != nil {
				return nil, err
			}
		}
		floor := now.Add(pausedEndedReadsSnooze)
		if next == nil || next.Before(floor) {
			next = &floor
		}
		return next, nil
	}
	if !plan.hadFull {
		return next, nil
	}
	if _, err := q.NextPreparatoryPSPReadDue(ctx, gen.NextPreparatoryPSPReadDueParams{MerchantID: mid.UUID(), PspID: psp}); !errors.Is(err, pgx.ErrNoRows) {
		return next, err
	}
	var landed []uuid.UUID
	var gaps []string
	if plan.imported && !plan.rosterWalkedInStream {
		walk := plan.hadLiveFull
		if !walk {
			var dueErr error
			walk, dueErr = v.rosterWalkDue(ctx, mid.UUID(), psp, now)
			if dueErr != nil {
				return nil, dueErr
			}
		}
		if walk {
			landed, gaps = v.walkRoster(ctx, reader, mid, psp, now)
		}
	}
	err = v.DB.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		txdb := v.DB.NewWithPgxTx(tx)
		if err := queueRosterGaps(ctx, txdb, mid.UUID(), psp, provider, landed, gaps, now); err != nil {
			return err
		}
		if at, err := txdb.Gen(ctx).NextPreparatoryPSPReadDue(ctx, gen.NextPreparatoryPSPReadDueParams{MerchantID: mid.UUID(), PspID: psp}); err == nil {
			if next == nil || at.Before(*next) {
				next = &at
			}
			return nil
		} else if !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
		if err := queueHistoryAfterFullDrain(ctx, txdb, tx, mid.UUID(), psp, plan.hadLiveFull); err != nil {
			return err
		}
		return queueCatchUpAfterFullDrain(ctx, txdb, tx, mid.UUID(), psp, now, plan, &next)
	})
	return next, err
}

func queueHistoryAfterFullDrain(ctx context.Context, txdb *db.DB, tx pgx.Tx, merchantID, psp uuid.UUID, hadLiveFull bool) error {
	if hadLiveFull {
		return queuePSPHistory(ctx, txdb, merchantID, psp)
	}
	_, started, err := HistoryMark(ctx, txdb.Gen(ctx), merchantID, psp, HistoryCursor)
	if err != nil || started {
		return err
	}
	_, err = txdb.InsertRiverJobTx(ctx, tx, PSPHistoryArgs{MerchantID: merchantID, PSPID: psp}, nil)
	return err
}

func queueCatchUpAfterFullDrain(
	ctx context.Context,
	txdb *db.DB,
	tx pgx.Tx,
	merchantID, psp uuid.UUID,
	now time.Time,
	plan *queuedReadPlan,
	next **time.Time,
) error {
	if plan.hasHistoryProvider || !plan.hadLiveFull {
		_, syncRows, err := PSPFreshness(ctx, txdb.Gen(ctx), merchantID, &psp, now)
		if err != nil {
			return err
		}
		if !plan.hadLiveFull && (len(syncRows) != 1 || syncRows[0].StaleSince == nil) {
			return nil
		}
		if plan.hasHistoryProvider && len(syncRows) == 1 && shouldDeferInitialImportReads(syncRows[0], plan.imported, now) {
			deferCatchUp := plan.streamDeferredTxns
			if !deferCatchUp {
				if deferCatchUp, err = txdb.Gen(ctx).HasHotWindowUnsettledSubscriptions(ctx, gen.HasHotWindowUnsettledSubscriptionsParams{MerchantID: merchantID, PspID: psp}); err != nil {
					return err
				}
			}
			if deferCatchUp {
				if floor := now.Add(pausedEndedReadsSnooze); *next != nil && (*next).Before(floor) {
					*next = &floor
				}
				return nil
			}
		}
	}
	if plan.pausedEndedImport {
		if floor := now.Add(pausedEndedReadsSnooze); *next != nil && (*next).Before(floor) {
			*next = &floor
		}
	}
	if !plan.hadLiveFull {
		_, err := txdb.InsertRiverJobTx(ctx, tx, CatchUpArgs{MerchantID: merchantID, PSPID: psp}, nil)
		return err
	}
	return txdb.QueueRiverJobNowTx(ctx, tx, CatchUpArgs{MerchantID: merchantID, PSPID: psp}, nil)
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

type readBatchState struct {
	mid            billing.MerchantID
	provider       Provider
	psp            uuid.UUID
	due            []gen.ListDuePSPReadsRow
	now            time.Time
	mode           readMode
	q              *gen.Queries
	repo           *subscriptions.SubscriptionRepo
	byID           map[uuid.UUID]gen.ListDuePSPReadsRow
	needsVerify    map[uuid.UUID]bool
	subs, charged  []*models.Subscription
	subByID        map[uuid.UUID]*models.Subscription
	gone           []gen.ListDuePSPReadsRow
	charges        map[uuid.UUID]string
	reads          map[uuid.UUID]*PSPRead
	schedules      map[string]string
	chargeErr      error
	providerUnread error
	failed         *apperr.Tally
	settled        map[uuid.UUID]bool
	resolving      map[uuid.UUID]error
	resolved       []uuid.UUID
	live           []*models.Subscription
	snaps          map[uuid.UUID]*RemoteSnapshot
	settlementErr  map[uuid.UUID]error
	unstamped      map[uuid.UUID]readFinding
	conclusive     map[uuid.UUID]bool
	roster         []RemoteSubscription
}

// readBatch reads one batch of rows and settles each in 4 explicit stages:
// load/read from provider, prepare per-row settlements, apply verification &
// history projections, and finalize queue rows.
func (v *Verifier) readBatch(ctx context.Context, lc *subscriptions.SubscriptionLifecycleService, reader PSPReader, provider Provider, psp uuid.UUID, due []gen.ListDuePSPReadsRow, now time.Time, mode readMode) ([]RemoteSubscription, error) {
	st, err := v.loadReadBatch(ctx, reader, provider, psp, due, now, mode)
	if err != nil {
		return nil, err
	}
	v.prepareBatchSettlement(ctx, lc, st)
	if err := v.applyBatchVerification(ctx, lc, reader, st); err != nil {
		return nil, err
	}
	return v.finalizeBatchQueue(ctx, st)
}

// Stage 1: load due subscriptions, fetch remote state, and check batch-level
// context/backoff/unread stops.
func (v *Verifier) loadReadBatch(ctx context.Context, reader PSPReader, provider Provider, psp uuid.UUID, due []gen.ListDuePSPReadsRow, now time.Time, mode readMode) (*readBatchState, error) {
	mid, err := merchant.Require(ctx)
	if err != nil {
		return nil, err
	}
	st := &readBatchState{
		mid:           mid,
		provider:      provider,
		psp:           psp,
		due:           due,
		now:           now,
		mode:          mode,
		q:             v.DB.Gen(ctx),
		repo:          subscriptions.NewSubscriptionRepo(v.DB),
		byID:          make(map[uuid.UUID]gen.ListDuePSPReadsRow, len(due)),
		needsVerify:   make(map[uuid.UUID]bool, len(due)),
		subByID:       make(map[uuid.UUID]*models.Subscription, len(due)),
		failed:        apperr.NewTally("subscriptions"),
		settled:       map[uuid.UUID]bool{},
		snaps:         map[uuid.UUID]*RemoteSnapshot{},
		settlementErr: map[uuid.UUID]error{},
		unstamped:     map[uuid.UUID]readFinding{},
	}
	for _, row := range due {
		st.byID[row.SubscriptionID] = row
		sub, err := st.repo.GetByID(ctx, row.SubscriptionID)
		if errors.Is(err, subscriptions.ErrSubscriptionNotFound) || errors.Is(err, pgx.ErrNoRows) {
			st.gone = append(st.gone, row)
			continue
		} else if err != nil {
			return nil, err
		}
		st.subByID[sub.ID] = sub
		if sub.RailSubscriptionID == "" {
			st.charged = append(st.charged, sub)
			continue
		}
		st.needsVerify[sub.ID] = row.Verifying || (liveStatus(sub.Status) && (sub.ProviderReadAt == nil || sub.CurrentPeriodEndsAt == nil))
		st.subs = append(st.subs, sub)
	}
	charges, err := importCharges(ctx, st.q, mid.UUID(), st.charged)
	if err != nil {
		return nil, err
	}
	st.charges = charges
	var unread error
	if mode == readFull {
		st.reads = reader.Read(ctx, st.subs, now)
	} else {
		st.reads, unread = reader.Verify(ctx, st.subs, now)
	}
	st.providerUnread = firstProviderUnread(unread, readErrs(st.reads)...)
	if len(st.charges) > 0 {
		if unread == nil && st.providerUnread == nil {
			st.schedules, st.chargeErr = reader.ChargeSchedules(ctx, slices.Compact(slices.Sorted(maps.Values(st.charges))))
			st.providerUnread = firstProviderUnread(st.chargeErr)
		} else if st.providerUnread != nil {
			st.chargeErr = st.providerUnread
		}
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err := batchBackoffError(append([]error{unread, st.chargeErr}, readErrs(st.reads)...), func(err error) {
		recordPSPReads(ctx, v.DB, mid.UUID(), psp, now, err)
	}); err != nil {
		return nil, err
	}
	if unread != nil {
		return nil, v.unreadBatch(ctx, mid, psp, due, now, mode, unread)
	}
	if st.providerUnread != nil && allBatchUnread(st.subs, st.reads, st.charges, st.chargeErr) {
		return nil, v.unreadBatch(ctx, mid, psp, due, now, mode, st.providerUnread)
	}
	return st, nil
}

// Stage 2: resolve charge-backed schedules, mirror/settle each read, and
// collect live subscriptions ready for verification.
func (v *Verifier) prepareBatchSettlement(ctx context.Context, lc *subscriptions.SubscriptionLifecycleService, st *readBatchState) {
	for _, row := range st.gone {
		st.settled[row.SubscriptionID] = true
	}
	st.resolving = resolveSchedules(ctx, v.DB, v.Builder.Rails, st.charged, st.charges, st.schedules, st.chargeErr, st.now)
	for id, err := range st.resolving {
		if err != nil {
			st.failed.Add(billing.SubscriptionID(id).String(), err)
		} else {
			st.resolved = append(st.resolved, id)
		}
	}
	w := &PGLocalWriter{DB: v.DB, Now: func() time.Time { return st.now }}
	for _, sub := range st.subs {
		v.settleOneBatchRead(ctx, lc, w, st, sub)
	}
}

func (v *Verifier) settleOneBatchRead(ctx context.Context, lc *subscriptions.SubscriptionLifecycleService, w *PGLocalWriter, st *readBatchState, sub *models.Subscription) {
	read := st.reads[sub.ID]
	if read == nil {
		read = &PSPRead{Err: errors.New("the reader gave no answer")}
		st.reads[sub.ID] = read
	}
	willDecide := read.Err == nil && read.Snapshot != nil && !read.Unheld && liveStatus(sub.Status)
	if read.Err == nil && !willDecide {
		// The mirror is written before anything marks the read: a read that
		// could not mirror waits on the queue with its error.
		if err := MirrorSubscriptionRead(ctx, v.DB, sub, read, st.now, ObservationSourceProbe); err != nil {
			read.Err = fmt.Errorf("mirror the provider schedule: %w", err)
			st.settlementErr[sub.ID] = read.Err
		}
	}
	row := st.byID[sub.ID]
	switch {
	case read.Err != nil:
	case st.mode != readFull:
		if read.Unheld {
			read.Err = recordProviderRecordAbsent(ctx, st.q, sub)
			if read.Err == nil {
				if liveStatus(sub.Status) {
					read.Err = subscriptions.StampUnheldProviderRead(ctx, v.DB, sub.MerchantID, sub.ID, st.now)
				} else {
					read.Err = subscriptions.StampProviderRead(ctx, v.DB, sub.MerchantID, sub.ID, st.now)
				}
			}
		}
	case TraitsFor(st.provider).SettlesFullRead:
		if read.Unheld && st.needsVerify[sub.ID] {
			read.Err = recordProviderRecordAbsent(ctx, st.q, sub)
		}
		if read.Err == nil && (!read.Unheld || row.Imported || !st.needsVerify[sub.ID]) {
			var finding readFinding
			finding, read.Err = settlePSPRead(ctx, v.DB, lc, sub, read, st.now)
			if read.Err != nil {
				st.settlementErr[sub.ID] = read.Err
			} else if liveStatus(sub.Status) && !read.Unheld {
				st.unstamped[sub.ID] = finding
			}
		}
	}
	decide := read.Err == nil && read.Snapshot != nil && !read.Unheld && liveStatus(sub.Status)
	if decide && read.Terms != nil {
		sub, read.Err = acceptReadTerms(ctx, w, st.repo, sub, read.Terms)
	}
	if read.Err == nil && !read.Unheld && !liveStatus(sub.Status) && readSchedulePaused(sub, read) {
		if _, err := StagePausedEndedNMICancel(ctx, v.DB, sub, st.now); err != nil {
			read.Err = err
		}
	}
	if read.Err != nil {
		if !IsWrongAccount(read.Err) {
			st.failed.Add(billing.SubscriptionID(sub.ID).String(), read.Err)
		}
		return
	}
	st.settled[sub.ID] = true
	if decide {
		st.live, st.snaps[sub.ID] = append(st.live, sub), read.Snapshot
		if read.Terms != nil && (read.Terms.NextBillingAt != nil || read.Terms.Paused) {
			st.roster = append(st.roster, *read.Terms)
		}
	}
}

// Stage 3: decide live subscriptions, settle MRR history, recompute access
// projections, and refresh subscription import progress.
func (v *Verifier) applyBatchVerification(ctx context.Context, lc *subscriptions.SubscriptionLifecycleService, reader PSPReader, st *readBatchState) error {
	if len(st.live) > 0 {
		var settler OverdueCycleSettler
		if s, ok := reader.(OverdueCycleSettler); ok && st.mode != readFull {
			settler = s
		}
		var undecided map[uuid.UUID]error
		var err error
		st.conclusive, undecided, err = applyVerified(ctx, v.DB, lc, st.live, st.snaps, st.now, settler)
		if err != nil {
			return err
		}
		for id, uerr := range undecided {
			if isCredentialsRefused(uerr) {
				recordPSPReads(ctx, v.DB, st.mid.UUID(), st.psp, st.now, uerr)
				return uerr
			}
			if _, ok := BackoffUntil(uerr); ok {
				return uerr
			}
			delete(st.settled, id)
			st.reads[id].Err = uerr
			st.failed.Add(billing.SubscriptionID(id).String(), fmt.Errorf("decide: %w", uerr))
		}
	}
	// A live row is marked read once its decision applied.
	for id, finding := range st.unstamped {
		if !st.settled[id] {
			continue
		}
		if err := v.DB.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
			txdb := v.DB.NewWithPgxTx(tx)
			if err := subscriptions.StampProviderRead(ctx, txdb, st.mid.UUID(), id, st.now); err != nil {
				return err
			}
			return finding.raise(ctx, txdb.Gen(ctx), st.mid.UUID(), id)
		}); err != nil {
			delete(st.settled, id)
			st.settlementErr[id] = fmt.Errorf("mark read: %w", err)
			st.failed.Add(billing.SubscriptionID(id).String(), st.settlementErr[id])
		}
	}
	if err := settleHistory(ctx, v.DB, st.mid.UUID(), st.subs, st.reads, st.settled, st.now); err != nil {
		for _, sub := range st.subs {
			if st.settled[sub.ID] {
				delete(st.settled, sub.ID)
				st.settlementErr[sub.ID] = fmt.Errorf("history: %w", err)
			}
		}
		st.failed.Add("history", err)
	}
	if unsettled, err := settleReadEndedBooksAndRecompute(ctx, v.DB, v.lifecycle(), st.mid.UUID(), st.subs, st.reads, st.settled, st.mode == readFull, st.now); err != nil {
		for _, id := range unsettled {
			if st.settled[id] {
				delete(st.settled, id)
				st.settlementErr[id] = fmt.Errorf("access projection: %w", err)
			}
		}
		st.failed.Add("access projection", err)
	}
	read := st.resolved
	for id := range st.settled {
		read = append(read, id)
	}
	if err := RefreshSubscriptionImports(ctx, st.q, st.mid.UUID(), read); err != nil {
		st.failed.Add("import reads", err)
	}
	return nil
}

type abandonedReadRow struct {
	sub       *models.Subscription
	row       gen.ListDuePSPReadsRow
	cause     error
	permanent bool
}

type wrongAccountReadRow struct {
	sub   *models.Subscription
	cause error
}

// Stage 4: classify queue outcomes (done, inconclusive, wrong-account,
// abandoned, deferred), persist updates, and record PSP progress.
func (v *Verifier) finalizeBatchQueue(ctx context.Context, st *readBatchState) ([]RemoteSubscription, error) {
	full := st.mode == readFull
	var done, inconclusive, abandoned, wrongAccount []uuid.UUID
	var abandonedRows []abandonedReadRow
	var wrongAccountRows []wrongAccountReadRow
	for _, row := range st.due {
		id := row.SubscriptionID
		cause, charge := st.resolving[id]
		settleFail := false
		switch {
		case charge && cause == nil:
			continue
		case st.settled[id]:
			if st.needsVerify[id] && !st.conclusive[id] && (st.reads[id] == nil || !st.reads[id].TransactionsDeferred) && st.subByID[id] != nil && liveStatus(st.subByID[id].Status) {
				inconclusive = append(inconclusive, id)
			} else {
				done = append(done, id)
			}
			continue
		case st.settlementErr[id] != nil:
			cause = st.settlementErr[id]
			settleFail = true
		case charge:
		case st.reads[id] != nil && st.reads[id].Err != nil:
			cause = st.reads[id].Err
		default:
			cause = errors.New("the provider read failed")
		}
		if !settleFail && IsWrongAccount(cause) {
			wrongAccount = append(wrongAccount, id)
			if sub := st.subByID[id]; sub != nil {
				wrongAccountRows = append(wrongAccountRows, wrongAccountReadRow{sub: sub, cause: cause})
			}
			continue
		}
		if !settleFail && shouldAbandonPSPRead(cause, row.Attempts) {
			abandoned = append(abandoned, id)
			if sub := st.subByID[id]; sub != nil {
				abandonedRows = append(abandonedRows, abandonedReadRow{
					sub: sub, row: row, cause: cause, permanent: isPermanentPSPReadError(cause),
				})
			}
			continue
		}
		reason := truncate(cause.Error(), 400)
		if settleFail && row.Attempts+1 >= maxPSPReadAttempts && st.subByID[id] != nil {
			if err := v.DB.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
				return recordPSPReadUnreadable(ctx, v.DB.NewWithPgxTx(tx).Gen(ctx), st.subByID[id], row, cause, false, true)
			}); err != nil {
				return nil, err
			}
		}
		if err := st.q.DeferPSPReads(ctx, gen.DeferPSPReadsParams{
			DueAt: st.now.Add(pspReadBackoff(row.Attempts)), LastError: &reason, ReadAt: st.now,
			MerchantID: st.mid.UUID(), Ids: []uuid.UUID{id}, FullRead: full,
		}); err != nil {
			return nil, err
		}
	}
	if err := v.persistWrongAccountReads(ctx, st, wrongAccount, wrongAccountRows); err != nil {
		return nil, err
	}
	if err := v.persistAbandonedReads(ctx, st, abandoned, abandonedRows); err != nil {
		return nil, err
	}
	if err := v.persistSettledReads(ctx, st, done, inconclusive, full); err != nil {
		return nil, err
	}
	if err := st.failed.Err(); err != nil {
		v.Log.WarnContext(ctx, "psp reads: rows deferred", "psp_id", st.psp, logx.Err(err))
	}
	if st.providerUnread != nil {
		recordPSPReads(ctx, v.DB, st.mid.UUID(), st.psp, st.now, st.providerUnread)
		return st.roster, st.providerUnread
	}
	if st.mode == readVerify {
		recordPSPReads(ctx, v.DB, st.mid.UUID(), st.psp, st.now, nil)
	}
	if st.mode == readFull && (batchProviderSettled(st.subs, st.settled, st.resolved, st.charges) > 0 || len(wrongAccount) > 0) {
		recordPSPReadProgress(ctx, v.DB, st.mid.UUID(), st.psp, st.now)
	}
	return st.roster, nil
}

func (v *Verifier) persistWrongAccountReads(ctx context.Context, st *readBatchState, ids []uuid.UUID, rows []wrongAccountReadRow) error {
	if len(ids) == 0 {
		return nil
	}
	if err := v.DB.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		txdb := v.DB.NewWithPgxTx(tx)
		q := txdb.Gen(ctx)
		for _, w := range rows {
			if liveStatus(w.sub.Status) {
				if err := recordWrongAccountSubscription(ctx, q, w.sub, w.cause); err != nil {
					return err
				}
				if _, err := q.MarkImportUnresolved(ctx, gen.MarkImportUnresolvedParams{
					MerchantID: w.sub.MerchantID, ObjectID: w.sub.ID, Reason: "wrong_account",
				}); err != nil && !errors.Is(err, pgx.ErrNoRows) {
					return err
				}
				if err := subscriptions.StampUnheldProviderRead(ctx, txdb, w.sub.MerchantID, w.sub.ID, st.now); err != nil {
					return err
				}
			} else {
				if err := subscriptions.StampProviderRead(ctx, txdb, w.sub.MerchantID, w.sub.ID, st.now); err != nil {
					return err
				}
			}
		}
		return q.DeletePSPReads(ctx, gen.DeletePSPReadsParams{MerchantID: st.mid.UUID(), Ids: ids})
	}); err != nil {
		return err
	}
	v.Log.WarnContext(ctx, "psp reads: isolated wrong-account subscriptions into incident", "psp_id", st.psp, "rows", len(ids))
	return nil
}

func (v *Verifier) persistAbandonedReads(ctx context.Context, st *readBatchState, ids []uuid.UUID, rows []abandonedReadRow) error {
	if len(ids) == 0 {
		return nil
	}
	if err := v.DB.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		q := v.DB.NewWithPgxTx(tx).Gen(ctx)
		for _, a := range rows {
			if err := recordPSPReadUnreadable(ctx, q, a.sub, a.row, a.cause, a.permanent, false); err != nil {
				return err
			}
		}
		return q.DeletePSPReads(ctx, gen.DeletePSPReadsParams{MerchantID: st.mid.UUID(), Ids: ids})
	}); err != nil {
		return err
	}
	v.Log.WarnContext(ctx, "psp reads: abandoned non-retryable rows", "psp_id", st.psp, "rows", len(ids))
	return nil
}

func (v *Verifier) persistSettledReads(ctx context.Context, st *readBatchState, done, inconclusive []uuid.UUID, full bool) error {
	if len(done) == 0 && len(inconclusive) == 0 {
		return nil
	}
	customers := map[uuid.UUID]bool{}
	var wrongAccountCleared []string
	for _, sub := range st.subs {
		if st.settled[sub.ID] && st.reads[sub.ID] != nil && st.reads[sub.ID].Err == nil && !st.reads[sub.ID].Unheld {
			wrongAccountCleared = append(wrongAccountCleared, subscriptionRecord(sub.ID))
		}
	}
	for _, sub := range append(st.subs, st.charged...) {
		if slices.Contains(done, sub.ID) || slices.Contains(inconclusive, sub.ID) {
			customers[sub.CustomerID] = true
		}
	}
	return v.DB.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		txdb := v.DB.NewWithPgxTx(tx)
		q := txdb.Gen(ctx)
		if len(done) > 0 {
			if err := q.SettlePSPReads(ctx, gen.SettlePSPReadsParams{MerchantID: st.mid.UUID(), Ids: done, FullRead: full}); err != nil {
				return err
			}
			if err := mrrhistory.RecordUnverifiedRisk(ctx, q, st.mid.UUID(), done, false, st.now); err != nil {
				return err
			}
		}
		if len(inconclusive) > 0 {
			if err := q.ParkInconclusivePSPReads(ctx, gen.ParkInconclusivePSPReadsParams{
				MerchantID: st.mid.UUID(), Ids: inconclusive, ReadAt: st.now, FullRead: full,
			}); err != nil {
				return err
			}
			if err := mrrhistory.RecordUnverifiedRisk(ctx, q, st.mid.UUID(), inconclusive, true, st.now); err != nil {
				return err
			}
		}
		if len(wrongAccountCleared) > 0 {
			if _, err := incidents.Clear(ctx, q, st.mid.UUID(), incidents.DriftWrongAccount, wrongAccountCleared...); err != nil {
				return err
			}
		}
		recorded := make([]string, 0, len(done)+len(inconclusive))
		for _, id := range slices.Concat(done, inconclusive) {
			recorded = append(recorded, subscriptionRecord(id))
		}
		if _, err := incidents.ClearSubject(ctx, q, st.mid.UUID(), incidents.ProviderUnapplied, pspReadUnreadableSubject, recorded...); err != nil {
			return err
		}
		for customer := range customers {
			if err := jobargs.QueueCustomerConverge(ctx, txdb, st.mid, customer); err != nil {
				return err
			}
		}
		return nil
	})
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
		return mrrhistory.RebuildSubscriptionsMRR(ctx, q, merchantID, ids, now)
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
// when full-read charge evidence dates their paid-through.
func settleReadEndedBooksAndRecompute(ctx context.Context, d *db.DB, lc *subscriptions.SubscriptionLifecycleService, merchantID uuid.UUID, subs []*models.Subscription, reads map[uuid.UUID]*PSPRead, settled map[uuid.UUID]bool, fullRead bool, now time.Time) ([]uuid.UUID, error) {
	if !fullRead {
		return nil, nil
	}
	var failed []uuid.UUID
	var errs error
	repo := subscriptions.NewSubscriptionRepo(d)
	for _, sub := range subs {
		r := reads[sub.ID]
		if !settled[sub.ID] || r == nil || r.Unheld {
			continue
		}
		cur, err := repo.GetByID(ctx, sub.ID)
		if errors.Is(err, subscriptions.ErrSubscriptionNotFound) || errors.Is(err, pgx.ErrNoRows) {
			continue
		}
		if err != nil {
			failed = append(failed, sub.ID)
			errs = errors.Join(errs, fmt.Errorf("settle ended book period %s: %w", billing.SubscriptionID(sub.ID), err))
			continue
		}
		if !((cur.Status == models.StatusEnded && cur.EndedAt != nil) ||
			(cur.Status == models.StatusActive && cur.CancelAtPeriodEnd && cur.CurrentPeriodEndsAt != nil)) {
			continue
		}
		if _, err := lc.ReprojectAndSync(ctx, d, sub.ID, now, subscriptions.ReprojectOptions{
			SuppressEndedNotice:    true,
			SuppressCanceledNotice: true,
			IgnorePSPStale:         true,
		}); err != nil {
			failed = append(failed, sub.ID)
			errs = errors.Join(errs, fmt.Errorf("settle ended book period %s: %w", billing.SubscriptionID(sub.ID), err))
		}
	}
	return failed, errs
}

// liveStatus: a subscription not ended, which a read is decided for.
func liveStatus(s models.SubscriptionStatus) bool { return s != models.StatusEnded }

// settlePSPRead records what a provider's read gives of one subscription:
// its start and, through its plan, its price, where no source recorded them.
// An ended subscription's transactions are recorded here; a live one's by
// its decision. The read then settles an ended row
// (subscriptions.StampProviderRead), dating what its provider did not from the
// evidence recorded; a live row is settled once its decision applied. One the
// provider does not hold, or whose price its record does not give, is an
// import.subscription.unreadable finding.
func settlePSPRead(ctx context.Context, d *db.DB, lc *subscriptions.SubscriptionLifecycleService, sub *models.Subscription, read *PSPRead, now time.Time) (readFinding, error) {
	if read.Unheld {
		// An ended subscription (or one already scheduled to cancel at period
		// end) its provider no longer holds is history / already canceled: read.
		if !liveStatus(sub.Status) || sub.CancelAtPeriodEnd {
			return readFinding{}, d.RunInTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
				return subscriptions.StampProviderRead(ctx, d.NewWithPgxTx(tx), sub.MerchantID, sub.ID, now)
			})
		}
		return readFinding{}, importUnreadable(ctx, d.Gen(ctx), sub.MerchantID, sub.ID, "absent", "its provider holds no such subscription under the PSP's credentials")
	}
	var price *models.Price
	reason := ""
	if sub.PriceID == uuid.Nil && read.Terms != nil {
		var err error
		if price, reason, err = providerPrice(ctx, d.Gen(ctx), sub, read.Terms); err != nil {
			return readFinding{}, fmt.Errorf("plan price: %w", err)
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
		return readFinding{}, err
	}
	billed := read.Billed
	live := liveStatus(sub.Status)
	if !live && len(txns) > 0 {
		// History can name the card linked by this read. Commit the link
		// before booking receipts, which are replayed independently.
		if billed != nil {
			if err := d.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
				return linkBilledCard(ctx, d.NewWithPgxTx(tx), sub, *billed, now)
			}); err != nil {
				return readFinding{}, fmt.Errorf("link the billed card: %w", err)
			}
			billed = nil
		}
		// Its charges are its paid cycles; its declines, its attempts. They
		// wait for its price; a receipt no bill can hold is kept as a finding.
		current, err := subscriptions.NewSubscriptionRepo(d).GetByID(ctx, sub.ID)
		if err != nil {
			return readFinding{}, err
		}
		if current.PriceID != uuid.Nil {
			var unresolved *UnresolvedReceiptError
			if _, err := backfillSubscriptionPayments(ctx, d, current, txns, now, historyLookback); err != nil && !errors.As(err, &unresolved) {
				return readFinding{}, fmt.Errorf("record charges: %w", err)
			}
		}
	}
	var finding readFinding
	if reason != "" {
		finding = readFinding{cause: causeKey(reason), why: reason}
		if plan := planOf(read.Terms); plan != "" && reason == unmappedPlanReason(plan, sub.PspID) {
			finding.cause = "plan:" + plan
		}
	}
	err = d.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		txdb := d.NewWithPgxTx(tx)
		q := txdb.Gen(ctx)
		if billed != nil {
			if err := linkBilledCard(ctx, txdb, sub, *billed, now); err != nil {
				return fmt.Errorf("link the billed card: %w", err)
			}
		} else if !live && len(read.Cards) > 0 {
			if _, err := q.LockCustomerForSpend(ctx, gen.LockCustomerForSpendParams{MerchantID: sub.MerchantID, ID: sub.CustomerID}); err != nil {
				return err
			}
		}
		if live {
			if err := readRecurringAgreement(ctx, txdb, sub.ID, txns, now); errors.Is(err, ErrAgreementConflict) {
				d.Log.WarnContext(ctx, "psp reads: the existing recurring agreement stands", "subscription_id", sub.ID, logx.Err(err))
			} else if err != nil {
				return fmt.Errorf("record the recurring agreement: %w", err)
			}
		}
		if err := applyPSPCards(ctx, txdb, lc, sub.MerchantID, read.Cards, now); err != nil {
			return fmt.Errorf("apply card details: %w", err)
		}
		if live {
			return nil
		}
		if err := subscriptions.StampProviderRead(ctx, txdb, sub.MerchantID, sub.ID, now); err != nil {
			return err
		}
		return finding.raise(ctx, q, sub.MerchantID, sub.ID)
	})
	if err != nil || !live {
		return readFinding{}, err
	}
	// A live read is marked, and its finding raised, once its decision applied.
	return finding, nil
}

// readFinding is the import.subscription.unreadable cause a read found, raised
// after the read is marked (marking reads the import's record).
type readFinding struct{ cause, why string }

func (f readFinding) raise(ctx context.Context, q *gen.Queries, merchantID, subscription uuid.UUID) error {
	if f.why == "" {
		return nil
	}
	return importUnreadable(ctx, q, merchantID, subscription, f.cause, f.why)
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
	q := d.Gen(ctx)
	for _, c := range cards {
		if c.Unconfirmed {
			if _, err := payments.MarkPaymentMethodUnconfirmed(ctx, q, merchantID, c.PaymentMethodID, now); err != nil {
				return err
			}
			continue
		}
		ev := payments.CardEvent{MerchantID: merchantID, PaymentMethodID: c.PaymentMethodID, Source: payments.SourceProviderRead,
			Card: payments.Card{Card: c.Card}, At: now}
		if _, _, err := lc.ApplyCardLifecycle(ctx, d, ev); err != nil {
			return err
		}
		if _, err := payments.MarkPaymentMethodVerified(ctx, q, merchantID, c.PaymentMethodID, now); err != nil {
			return err
		}
	}
	return nil
}

// linkBilledCard gives a subscription that names no card the one its
// provider bills: the customer's stored card of those references, recorded
// from the provider's read when OpenRails stores none, or filling missing
// card details when the row already exists without them. A card another
// customer holds is not linked, nor is one on a vault being deleted or erased.
func linkBilledCard(ctx context.Context, d *db.DB, sub *models.Subscription, billed PSPBilledCard, now time.Time) error {
	q := d.Gen(ctx)
	psp := sub.PspID
	if _, err := q.LockCustomerForSpend(ctx, gen.LockCustomerForSpendParams{MerchantID: sub.MerchantID, ID: sub.CustomerID}); err != nil {
		return err
	}
	if err := payments.LockNativeVault(ctx, q, sub.MerchantID, psp, billed.CustomerRef); err != nil {
		return err
	}
	if err := payments.RequireNativeVaultAvailable(ctx, q, sub.MerchantID, psp, billed.CustomerRef, billed.MethodRef); err != nil {
		if errors.Is(err, payments.ErrPaymentMethodDeleteProcessing) || errors.Is(err, payments.ErrPaymentMethodDeleteUnsafe) {
			return nil
		}
		return err
	}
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
	default:
		if hasCardDetails(billed.Card) {
			if _, err := adoptPaymentMethodInTx(ctx, nil, q, sub.MerchantID, AdoptPaymentMethodAction{
				PaymentMethodID: id,
				Card:            billed.Card,
				FillMissingOnly: true,
			}, now); err != nil {
				return err
			}
		}
	}
	_, err = subscriptionlog.LinkImportedPaymentMethod(ctx, q, subscriptionlog.By(ctx, ""), gen.LinkImportedSubscriptionPaymentMethodParams{PaymentMethodID: id, ID: sub.ID, MerchantID: sub.MerchantID})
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
