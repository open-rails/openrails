package reconcile

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/catalog"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/hostevents"
	"github.com/open-rails/openrails/internal/incidents"
	"github.com/open-rails/openrails/internal/jobargs"
	"github.com/open-rails/openrails/internal/logx"
	"github.com/open-rails/openrails/internal/rails"
	"github.com/open-rails/openrails/internal/shared/moneyutil"
)

// Known-through per PSP: the instant through which OpenRails' record of a
// PSP is complete. A PSP whose reads succeed is current (complete through
// now). A failed read opens a stale episode (a failed history read only when
// the provider refuses the credentials): the overdue detector and the
// passes that infer from absence skip the PSP's subscriptions, which keep
// their last known state, until a catch-up reads its gap. The evidence is
// psp_sync_state; nothing is configured.

// PSPFailure is why a PSP's reads fail.
type PSPFailure string

const (
	// PSPNotConfigured: no credentials resolve to read with.
	PSPNotConfigured PSPFailure = "not_configured"
	// PSPCredentialsRefused: the provider refused the credentials.
	PSPCredentialsRefused PSPFailure = "credentials_refused"
	// PSPUnreachable: the provider did not answer, or answered an error.
	PSPUnreachable PSPFailure = "unreachable"
)

// ErrPSPNotArmed is a read of a PSP whose credentials do not resolve.
var ErrPSPNotArmed = errors.New("PSP is not armed")

var (
	credentialsRefusedMu       sync.RWMutex
	credentialsRefusedMatchers []func(error) bool
)

// RegisterCredentialsRefusedMatcher registers a rail-specific predicate
// reporting whether err represents a provider refusing the PSP's credentials.
func RegisterCredentialsRefusedMatcher(fn func(error) bool) {
	if fn == nil {
		return
	}
	credentialsRefusedMu.Lock()
	defer credentialsRefusedMu.Unlock()
	credentialsRefusedMatchers = append(credentialsRefusedMatchers, fn)
}

// IsCredentialsRefused reports whether err represents a provider refusing the
// PSP's credentials (401/403, auth lockout, or a rail-registered refusal).
func IsCredentialsRefused(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, rails.ErrKeyRefused) {
		return true
	}
	var c interface{ CredentialsRefused() bool }
	if errors.As(err, &c) && c.CredentialsRefused() {
		return true
	}
	credentialsRefusedMu.RLock()
	defer credentialsRefusedMu.RUnlock()
	for _, match := range credentialsRefusedMatchers {
		if match(err) {
			return true
		}
	}
	return false
}

func isCredentialsRefused(err error) bool {
	return IsCredentialsRefused(err)
}

// ReadFailureOf classifies a failed provider read.
func ReadFailureOf(err error) PSPFailure {
	switch {
	case errors.Is(err, ErrPSPNotArmed):
		return PSPNotConfigured
	case isCredentialsRefused(err):
		return PSPCredentialsRefused
	default:
		return PSPUnreachable
	}
}

// RenewalDeadline is how long past its period end a renewal of rail may go
// unseen before it is overdue.
func RenewalDeadline(rail string) time.Duration {
	if d := TraitsFor(Provider(rail)).RenewalDeadline; d > 0 {
		return d
	}
	return PeriodGrace
}

// KindPSPCatchUp is the job that catches a stale PSP up.
const KindPSPCatchUp = jobargs.KindPSPCatchUp

// CatchUpArgs asks whether a PSP can be read and, if it is stale and can,
// reads its gap. Queued by a read that succeeds while the PSP is stale, when
// an archived PSP is unarchived, and every hour for each stale PSP.
type CatchUpArgs = jobargs.PSPCatchUpArgs

// RecordPSPRead records one provider read of psp at `at`; readErr nil is a
// success. A failure opens a stale episode; a success clears the failure
// and, while stale, queues the catch-up. Merchant-scoped.
func RecordPSPRead(ctx context.Context, database *db.DB, mid, psp uuid.UUID, at time.Time, readErr error) error {
	return recordPSPRead(ctx, database, mid, psp, at, readErr, true)
}

// recordPSPRead is RecordPSPRead; a failure opens a stale episode only when
// opensEpisode.
func recordPSPRead(ctx context.Context, database *db.DB, mid, psp uuid.UUID, at time.Time, readErr error, opensEpisode bool) error {
	return database.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		txdb := database.NewWithPgxTx(tx)
		q := txdb.Gen(ctx)
		if readErr != nil {
			if _, err := q.RecordPSPReadFailed(ctx, gen.RecordPSPReadFailedParams{MerchantID: mid, PspID: psp, FailedAt: at.UTC(), Failure: string(ReadFailureOf(readErr)), OpensEpisode: opensEpisode}); err != nil {
				return err
			}
			return notifyPSPStale(ctx, txdb, mid, psp, at, readErr)
		}
		stale, err := q.RecordPSPReadSucceeded(ctx, gen.RecordPSPReadSucceededParams{MerchantID: mid, PspID: psp, ReadAt: at.UTC()})
		if err != nil {
			return err
		}
		// It answers again: what waited for an answer runs.
		if _, err := incidents.Resolve(ctx, q, mid, incidents.PSPUnavailable, &psp, ""); err != nil {
			return err
		}
		if stale == nil {
			return nil
		}
		_, err = txdb.InsertRiverJob(ctx, CatchUpArgs{MerchantID: mid, PSPID: psp}, nil)
		return err
	})
}

// RecordPSPReadProgress records that a preparatory provider read of psp
// succeeded at `at`: it clears any recorded failure, resolves an open
// psp.unavailable incident, and advances read_at when no stale episode is
// open. Unlike RecordPSPRead, it does not enqueue a CatchUp job while
// preparatory reads are still draining (ReadQueued enqueues CatchUp once the
// drain completes), and it never sets caught_up_at or clears stale_since.
// Merchant-scoped.
func RecordPSPReadProgress(ctx context.Context, database *db.DB, mid, psp uuid.UUID, at time.Time) error {
	return database.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		q := database.NewWithPgxTx(tx).Gen(ctx)
		if _, err := q.RecordPSPReadSucceeded(ctx, gen.RecordPSPReadSucceededParams{MerchantID: mid, PspID: psp, ReadAt: at.UTC()}); err != nil {
			return err
		}
		_, err := incidents.Resolve(ctx, q, mid, incidents.PSPUnavailable, &psp, "")
		return err
	})
}

// recordPSPReadProgress records preparatory read progress; a failure to record
// is logged, never the read's.
func recordPSPReadProgress(ctx context.Context, database *db.DB, mid, psp uuid.UUID, at time.Time) {
	if err := RecordPSPReadProgress(ctx, database, mid, psp, at); err != nil {
		database.Log.WarnContext(ctx, "known-through: could not record the PSP read progress", logx.Err(err), "psp_id", psp)
	}
}

// recordPSPReads records a read of each PSP the subscriptions belong to; a
// failure to record is logged, never the read's.
func recordPSPReads(ctx context.Context, database *db.DB, mid uuid.UUID, psp uuid.UUID, at time.Time, readErr error) {
	if err := RecordPSPRead(ctx, database, mid, psp, at, readErr); err != nil {
		database.Log.WarnContext(ctx, "known-through: could not record the PSP read", logx.Err(err), "psp_id", psp)
	}
}

// PSPFreshness reads the known-through of the merchant's PSPs at now (one,
// when psp is set), each keyed by its id, with what awaits each.
func PSPFreshness(ctx context.Context, q *gen.Queries, mid uuid.UUID, psp *uuid.UUID, now time.Time) (map[uuid.UUID]billing.PSPFreshness, []gen.ListPSPFreshnessRow, error) {
	rows, err := q.ListPSPFreshness(ctx, gen.ListPSPFreshnessParams{MerchantID: mid, PspID: psp})
	if err != nil {
		return nil, nil, fmt.Errorf("known-through: %w", err)
	}
	awaiting, err := q.ListPSPAwaiting(ctx, gen.ListPSPAwaitingParams{MerchantID: mid, Now: now})
	if err != nil {
		return nil, nil, fmt.Errorf("known-through: awaiting: %w", err)
	}
	unreadImports := map[uuid.UUID]int64{}
	if len(rows) > 0 {
		pspIDs := make([]uuid.UUID, len(rows))
		for i, row := range rows {
			pspIDs[i] = row.PspID
		}
		progress, err := q.ProviderReadProgress(ctx, gen.ProviderReadProgressParams{MerchantID: mid, PspIds: pspIDs})
		if err != nil {
			return nil, nil, fmt.Errorf("known-through: read progress: %w", err)
		}
		for _, pr := range progress {
			unreadImports[pr.PspID] = pr.Waiting
		}
	}
	out := make(map[uuid.UUID]billing.PSPFreshness, len(rows))
	for _, row := range rows {
		f := pspFreshnessOf(row, unreadImports[row.PspID], now)
		f.Awaiting = []billing.PSPAwaiting{}
		for _, a := range awaiting {
			if a.PspID == row.PspID {
				mrr, err := moneyutil.FormatMoney(a.Mrr, a.Currency)
				if err != nil {
					return nil, nil, err
				}
				f.Awaiting = append(f.Awaiting, billing.PSPAwaiting{Currency: catalog.Currency(a.Currency), Subscriptions: a.Subscriptions, MRR: mrr})
			}
		}
		out[row.PspID] = f
	}
	return out, rows, nil
}

// KnownThroughs is every PSP's known-through at now, in the merchant's PSP
// order, superseded PSPs without data aside, together with all PSP rows.
func KnownThroughs(ctx context.Context, q *gen.Queries, mid uuid.UUID, now time.Time) ([]billing.PSPKnownThrough, []gen.ListPSPFreshnessRow, error) {
	fresh, rows, err := PSPFreshness(ctx, q, mid, nil, now)
	if err != nil {
		return nil, nil, err
	}
	list := []billing.PSPKnownThrough{}
	for _, row := range rows {
		f := fresh[row.PspID]
		if row.SupersededAt != nil && !f.HasData {
			continue
		}
		list = append(list, billing.PSPKnownThrough{PSPID: billing.PSPID(row.PspID), Key: row.Key, Rail: billing.Rail(row.Rail), PSPFreshness: f})
	}
	return list, rows, nil
}

// quietPSPStaleAfter is how long an active PSP with live subscriptions may go
// without any successful read, pull, or webhook before it is flagged stale.
const quietPSPStaleAfter = 24 * time.Hour

// PSPFreshnessOf is a PSP's known-through at now from its evidence.
func PSPFreshnessOf(row gen.ListPSPFreshnessRow, now time.Time) billing.PSPFreshness {
	return pspFreshnessOf(row, 0, now)
}

func pspFreshnessOf(row gen.ListPSPFreshnessRow, awaitingRead int64, now time.Time) billing.PSPFreshness {
	f := billing.PSPFreshness{LastReadAt: latestReadAt(row), FailingSince: row.FailingSince, StaleSince: row.StaleSince, HasData: row.HasData, Awaiting: []billing.PSPAwaiting{}}
	if row.HistoryKnownFrom != nil {
		at := row.HistoryKnownFrom.UTC()
		f.HistoryKnownFrom = &at
	}
	if len(row.CatchUp) > 0 {
		var c billing.PSPCatchUp
		if json.Unmarshal(row.CatchUp, &c) == nil {
			f.CatchUp = &c
		}
	}
	if row.StaleSince == nil && row.FailingSince == nil {
		if awaitingRead > 0 {
			f.KnownThrough, f.Source = latestEvidence(row)
			f.Cause = billing.PSPCatchingUp
			f.Severity = billing.PSPSeverityInfo
			return f
		}
		ev, src := latestEvidence(row)
		f.Current = true
		if ev != nil {
			at := now.UTC()
			f.KnownThrough, f.Source = &at, billing.KnownThroughNow
		} else {
			f.KnownThrough, f.Source = nil, billing.KnownThroughNone
		}
		if row.WebhooksSilent {
			f.Cause, f.Severity = billing.PSPWebhooksSilent, billing.PSPSeverityWarning
			return f
		}
		if row.SupersededAt == nil && row.LiveSubscriptions && ev != nil && now.Sub(*ev) > quietPSPStaleAfter {
			f.KnownThrough, f.Source = ev, src
			f.Cause, f.Severity = billing.PSPNoRecentUpdates, billing.PSPSeverityWarning
		}
		return f
	}
	f.KnownThrough, f.Source = latestEvidence(row)
	f.Cause = staleCause(row)
	f.Severity = staleSeverity(row, f.Cause, now)
	return f
}

// latestReadAt is the latest successful provider read timestamp recorded for
// the PSP across incremental reads, pulls, and completed catch-ups. It never
// fabricates a timestamp when none was recorded.
func latestReadAt(row gen.ListPSPFreshnessRow) *time.Time {
	var at *time.Time
	for _, candidate := range []*time.Time{row.ReadAt, row.LastPullAt, row.CaughtUpAt} {
		if candidate != nil && (at == nil || candidate.After(*at)) {
			v := candidate.UTC()
			at = &v
		}
	}
	return at
}

// latestEvidence is the latest instant something told us of the PSP.
func latestEvidence(row gen.ListPSPFreshnessRow) (*time.Time, billing.PSPKnownThroughSource) {
	var at *time.Time
	source := billing.KnownThroughNone
	for _, e := range []struct {
		at     *time.Time
		source billing.PSPKnownThroughSource
	}{{row.LastWebhookAt, billing.KnownThroughWebhook},
		{row.LastPullAt, billing.KnownThroughRead}, {row.ReadAt, billing.KnownThroughRead}} {
		if e.at != nil && (at == nil || e.at.After(*at)) {
			v := e.at.UTC()
			at, source = &v, e.source
		}
	}
	return at, source
}

// staleCause is why a stale PSP is, from its evidence.
func staleCause(row gen.ListPSPFreshnessRow) billing.PSPStaleCause {
	failure := ""
	if row.Failure != nil {
		failure = *row.Failure
	}
	switch PSPFailure(failure) {
	case PSPCredentialsRefused:
		return billing.PSPCredentialsRefused
	case PSPUnreachable:
		return billing.PSPUnreachable
	case PSPNotConfigured:
		return billing.PSPNotConfigured
	}
	return billing.PSPCatchingUp
}

// staleSeverity follows impact: critical when the provider refuses the
// credentials; a warning once a PSP with live subscriptions has been
// unreadable past its rail's renewal deadline; information otherwise (a gap
// inside the deadline, a catch-up).
func staleSeverity(row gen.ListPSPFreshnessRow, cause billing.PSPStaleCause, now time.Time) billing.PSPStaleSeverity {
	switch cause {
	case billing.PSPCredentialsRefused:
		return billing.PSPSeverityCritical
	case billing.PSPNotConfigured, billing.PSPUnreachable:
		if row.LiveSubscriptions && row.StaleSince != nil && now.Sub(*row.StaleSince) >= RenewalDeadline(row.Rail) {
			return billing.PSPSeverityWarning
		}
	}
	return billing.PSPSeverityInfo
}

// notifyPSPStale queues the stale episode's psp.stale event and alert once,
// when its severity first reaches warning or critical. In the caller's
// transaction.
func notifyPSPStale(ctx context.Context, txdb *db.DB, mid, psp uuid.UUID, now time.Time, readErr error) error {
	q := txdb.Gen(ctx)
	_, rows, err := PSPFreshness(ctx, q, mid, &psp, now)
	if err != nil || len(rows) != 1 {
		return err
	}
	row := rows[0]
	f := PSPFreshnessOf(row, now)
	if row.StaleSince == nil || f.Severity == billing.PSPSeverityInfo {
		return nil
	}
	detail := pspFailureDetail(readErr)
	if row.NotifiedAt != nil {
		if f.Cause == billing.PSPCredentialsRefused && detail != "" {
			return raisePSPStaleIncident(ctx, q, mid, row, f, detail)
		}
		return nil
	}
	if n, err := q.MarkPSPStaleNotified(ctx, gen.MarkPSPStaleNotifiedParams{MerchantID: mid, PspID: psp, StaleSince: *row.StaleSince, NotifiedAt: now.UTC()}); err != nil || n == 0 {
		return err
	}
	return queuePSPNoticeWithDetail(ctx, txdb, mid, row, f, billing.HostEventPSPStale, now, detail)
}

// queuePSPNotice writes the crossing's host event and raises the PSP's
// psp.stale incident, or resolves it once the PSP is caught up.
func queuePSPNotice(ctx context.Context, txdb *db.DB, mid uuid.UUID, row gen.ListPSPFreshnessRow, f billing.PSPFreshness, kind billing.HostEventType, at time.Time) error {
	return queuePSPNoticeWithDetail(ctx, txdb, mid, row, f, kind, at, "")
}

func queuePSPNoticeWithDetail(ctx context.Context, txdb *db.DB, mid uuid.UUID, row gen.ListPSPFreshnessRow, f billing.PSPFreshness, kind billing.HostEventType, at time.Time, detail string) error {
	event := pspStaleEvent(row, f)
	data, err := json.Marshal(event)
	if err != nil {
		return err
	}
	q := txdb.Gen(ctx)
	if err := hostevents.Record(ctx, q, hostevents.Fact{MerchantID: mid, EventType: string(kind), SubjectType: "psp", SubjectID: row.PspID,
		OccurredAt: at.UTC(), Data: data, DedupeKey: string(kind) + ":" + row.PspID.String() + ":" + event.StaleSince.Format(time.RFC3339Nano)}); err != nil {
		return err
	}
	if kind == billing.HostEventPSPRecovered {
		_, err := incidents.Resolve(ctx, q, mid, incidents.PSPStale, &row.PspID, "")
		return err
	}
	return raisePSPStaleIncident(ctx, q, mid, row, f, detail)
}

func pspStaleEvent(row gen.ListPSPFreshnessRow, f billing.PSPFreshness) billing.PSPHostEvent {
	event := billing.PSPHostEvent{PSPID: billing.PSPID(row.PspID), Key: row.Key, Rail: billing.Rail(row.Rail), Cause: f.Cause, Severity: f.Severity,
		KnownThrough: f.KnownThrough, CatchUp: f.CatchUp}
	if row.StaleSince != nil {
		event.StaleSince = row.StaleSince.UTC()
	}
	return event
}

func pspStaleIncidentEvidence(event billing.PSPHostEvent, detail string) ([]byte, error) {
	if detail == "" {
		return json.Marshal(event)
	}
	return json.Marshal(struct {
		billing.PSPHostEvent
		Error string `json:"error"`
	}{
		PSPHostEvent: event,
		Error:        detail,
	})
}

func raisePSPStaleIncident(ctx context.Context, q *gen.Queries, mid uuid.UUID, row gen.ListPSPFreshnessRow, f billing.PSPFreshness, detail string) error {
	evidence, err := pspStaleIncidentEvidence(pspStaleEvent(row, f), detail)
	if err != nil {
		return err
	}
	severity := incidents.High
	if f.Severity == billing.PSPSeverityCritical {
		severity = incidents.Critical
	}
	_, err = incidents.Raise(ctx, q, incidents.Incident{Merchant: mid, Type: incidents.PSPStale, PSP: &row.PspID, Severity: severity,
		Action: pspStaleAction(row, f, detail), Evidence: evidence})
	return err
}

const maxPSPFailureDetailRunes = 240

// pspFailureDetail extracts a concise, single-line diagnostic reason from a
// provider read error for operator incidents, skipping bare sentinel errors.
func pspFailureDetail(err error) string {
	if err == nil || err == ErrPSPNotArmed || err == ErrProviderUnread {
		return ""
	}
	cleaned := strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return ' '
		}
		return r
	}, err.Error())
	msg := strings.Join(strings.Fields(cleaned), " ")
	if msg == "" {
		return ""
	}
	if utf8.RuneCountInString(msg) > maxPSPFailureDetailRunes {
		runes := []rune(msg)
		msg = strings.TrimRight(string(runes[:maxPSPFailureDetailRunes-3]), " ") + "..."
	}
	return msg
}

// pspStaleAction tells what is known of a PSP, since when, why, and the fix.
func pspStaleAction(row gen.ListPSPFreshnessRow, f billing.PSPFreshness, detail string) string {
	name := fmt.Sprintf("%s (%s)", row.Key, row.Rail)
	through := "nothing yet"
	if f.KnownThrough != nil {
		through = f.KnownThrough.UTC().Format(time.RFC3339)
	}
	fix := "its gap is being read."
	switch f.Cause {
	case billing.PSPCredentialsRefused:
		if detail != "" {
			fix = fmt.Sprintf("the provider refuses its credentials (%s). Check its credentials and allowlisted outbound IPs in Settings › Payment providers.", detail)
		} else {
			fix = "the provider refuses its credentials. Check its credentials and allowlisted outbound IPs in Settings › Payment providers."
		}
	case billing.PSPNotConfigured:
		fix = "it has no credentials to read with. Add them in Settings › Payment providers."
	case billing.PSPUnreachable:
		if detail != "" {
			fix = fmt.Sprintf("the provider returned an error or is not answering (%s). Catch-up is automatic once it answers again.", detail)
		} else {
			fix = "the provider is not answering. Catch-up is automatic once it does."
		}
	case billing.PSPNoRecentUpdates:
		fix = "no reads, pulls, or webhooks have succeeded in over 24 hours. Check its credentials and webhook delivery."
	}
	return fmt.Sprintf("OpenRails' record of %s is complete through %s: %s Its subscriptions keep their last known state and access; nothing is inferred from the gap, and it is read as soon as it can be.",
		name, through, fix)
}
