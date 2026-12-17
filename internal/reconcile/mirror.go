package reconcile

import (
	"context"
	"encoding/json"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/shared/moneyutil"
	"github.com/open-rails/openrails/internal/subscriptionlog"
)

// ProviderScheduleStatus is the normalized status stored in
// billing.provider_schedules.
type ProviderScheduleStatus string

const (
	ProviderScheduleActive   ProviderScheduleStatus = "active"
	ProviderSchedulePastDue  ProviderScheduleStatus = "past_due"
	ProviderSchedulePaused   ProviderScheduleStatus = "paused"
	ProviderScheduleCanceled ProviderScheduleStatus = "canceled"
	ProviderScheduleAbsent   ProviderScheduleStatus = "absent"
)

// ProviderObservationSource names how a billing.provider_schedules observation
// arrived.
type ProviderObservationSource string

const (
	ObservationSourceRoster  ProviderObservationSource = "roster"
	ObservationSourceProbe   ProviderObservationSource = "probe"
	ObservationSourceWebhook ProviderObservationSource = "webhook"
	ObservationSourceHistory ProviderObservationSource = "history"
	ObservationSourceAction  ProviderObservationSource = "action"
)

var mirrorCurrencyRe = regexp.MustCompile(`^[A-Z0-9]{3,12}$`)

// IsMirrorableRail reports whether rail may hold external recurring schedules
// mirrored in billing.provider_schedules (excludes engine-only rails such as
// Solana).
func IsMirrorableRail(rail models.Rail) bool {
	switch models.Rail(strings.ToLower(strings.TrimSpace(string(rail)))) {
	case models.RailNMI, models.RailStripe, models.RailCCBill:
		return true
	default:
		return false
	}
}

// IsMirrorableSubscription reports whether sub represents a non-engine
// provider-backed recurring schedule eligible for billing.provider_schedules.
func IsMirrorableSubscription(sub *models.Subscription) bool {
	if sub == nil {
		return false
	}
	if sub.CollectionPolicy == models.CollectionPolicyEngine {
		return false
	}
	if strings.TrimSpace(sub.RailSubscriptionID) == "" {
		return false
	}
	return IsMirrorableRail(sub.Rail)
}

// MirrorProviderSchedule upserts one verbatim external schedule observation
// into billing.provider_schedules. Engine-only rails and observations without
// a decidable status (such as incomplete Stripe checkouts) are skipped.
func MirrorProviderSchedule(
	ctx context.Context,
	q *gen.Queries,
	merchantID, pspID uuid.UUID,
	provider Provider,
	rs RemoteSubscription,
	observedAt time.Time,
	source ProviderObservationSource,
	rosterSeenAt *time.Time,
) error {
	_, err := mirrorProviderSchedule(ctx, q, merchantID, pspID, provider, rs, observedAt, source, rosterSeenAt)
	return err
}

// MirrorActionSchedule mirrors a provider action's read-back and returns the
// new observation's ID so the action can record it in its subscription fact.
func MirrorActionSchedule(ctx context.Context, q *gen.Queries, merchantID, pspID uuid.UUID, provider Provider, rs RemoteSubscription, observedAt time.Time) (uuid.UUID, error) {
	return mirrorProviderSchedule(ctx, q, merchantID, pspID, provider, rs, observedAt, ObservationSourceAction, nil)
}

func mirrorProviderSchedule(
	ctx context.Context,
	q *gen.Queries,
	merchantID, pspID uuid.UUID,
	provider Provider,
	rs RemoteSubscription,
	observedAt time.Time,
	source ProviderObservationSource,
	rosterSeenAt *time.Time,
) (uuid.UUID, error) {
	if q == nil || merchantID == uuid.Nil || pspID == uuid.Nil {
		return uuid.Nil, nil
	}
	params, obsStartedAt, ok := buildProviderScheduleMirror(merchantID, pspID, provider, rs, observedAt, source, rosterSeenAt)
	if !ok {
		return uuid.Nil, nil
	}
	if err := q.UpsertProviderSchedule(ctx, params); err != nil {
		return uuid.Nil, err
	}
	exhaustive := source == ObservationSourceRoster && rosterSeenAt != nil
	return subscriptionlog.AppendScheduleObservation(ctx, q, scheduleObservationFromUpsert(params, obsStartedAt, exhaustive))
}

// MirrorProviderSnapshot mirrors every external schedule in snap into
// billing.provider_schedules. When source is ObservationSourceRoster and
// snap.Coverage.SubscriptionsExhaustive is true, it checks breaker against
// max(localLive, existingMirroredLive) before marking omitted live schedules
// absent. Pass localLive < 0 to load the PSP's live linked subscription count
// from Postgres automatically.
func MirrorProviderSnapshot(
	ctx context.Context,
	d *db.DB,
	merchantID, pspID uuid.UUID,
	snap *RemoteSnapshot,
	observedAt time.Time,
	source ProviderObservationSource,
	localLive int,
	breaker RosterBreaker,
) (absentCount int64, breakerTripped bool, err error) {
	if d == nil || snap == nil || merchantID == uuid.Nil || pspID == uuid.Nil {
		return 0, false, nil
	}
	if !IsMirrorableRail(models.Rail(snap.Provider)) {
		return 0, false, nil
	}
	if observedAt.IsZero() {
		observedAt = snap.FetchedAt
	}
	observedAt = observedAt.UTC()

	exhaustive := source == ObservationSourceRoster && snap.Coverage.SubscriptionsExhaustive
	type mirrorScheduleEntry struct {
		params       gen.UpsertProviderScheduleParams
		obsStartedAt *time.Time
	}
	entries := make([]mirrorScheduleEntry, 0, len(snap.Subscriptions))
	remoteLive := 0
	for _, rs := range snap.Subscriptions {
		p, obsStartedAt, ok := buildProviderScheduleMirror(merchantID, pspID, snap.Provider, rs, observedAt, source, nil)
		if !ok {
			continue
		}
		if isLiveMirrorStatus(ProviderScheduleStatus(p.Status)) {
			remoteLive++
		}
		entries = append(entries, mirrorScheduleEntry{params: p, obsStartedAt: obsStartedAt})
	}
	if len(entries) == 0 && !exhaustive {
		return 0, false, nil
	}

	err = d.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		q := d.NewWithPgxTx(tx).Gen(ctx)
		sweepAbsent := false
		if exhaustive {
			baseline, bErr := rosterBaselineLive(ctx, q, merchantID, pspID, localLive)
			if bErr != nil {
				return bErr
			}
			if tripped, _ := breaker.Implausible(snap.Provider, remoteLive, baseline); tripped {
				breakerTripped = true
			} else {
				sweepAbsent = true
			}
		}
		for i := range entries {
			if sweepAbsent {
				ts := observedAt
				entries[i].params.LastRosterSeenAt = &ts
			}
			if uErr := q.UpsertProviderSchedule(ctx, entries[i].params); uErr != nil {
				return uErr
			}
			if oErr := subscriptionlog.RecordScheduleObservation(ctx, q, scheduleObservationFromUpsert(entries[i].params, entries[i].obsStartedAt, sweepAbsent)); oErr != nil {
				return oErr
			}
		}
		if sweepAbsent {
			missing, lErr := listMissingProviderSchedules(ctx, q, merchantID, pspID, observedAt)
			if lErr != nil {
				return lErr
			}
			n, mErr := q.MarkMissingProviderSchedulesAbsent(ctx, gen.MarkMissingProviderSchedulesAbsentParams{
				MerchantID:    merchantID,
				PspID:         pspID,
				PassStartedAt: observedAt,
			})
			if mErr != nil {
				return mErr
			}
			for _, ref := range missing {
				if oErr := subscriptionlog.RecordScheduleObservation(ctx, q, subscriptionlog.ScheduleObservationParams{
					MerchantID:         merchantID,
					PspID:              pspID,
					Rail:               ref.rail,
					RailSubscriptionID: ref.railSubscriptionID,
					Status:             string(ProviderScheduleAbsent),
					ObservedAt:         observedAt,
					ObservationSource:  string(ObservationSourceRoster),
					ExhaustiveRoster:   true,
				}); oErr != nil {
					return oErr
				}
			}
			absentCount = n
		}
		return nil
	})
	return absentCount, breakerTripped, err
}

// SweepAbsentProviderSchedules marks live mirrored schedules for (merchantID,
// pspID) that were not seen during a completed exhaustive streaming roster pass
// at passStartedAt as absent, guarded by breaker.
func SweepAbsentProviderSchedules(
	ctx context.Context,
	d *db.DB,
	merchantID, pspID uuid.UUID,
	provider Provider,
	passStartedAt time.Time,
	remoteLive int,
	breaker RosterBreaker,
) (absentCount int64, breakerTripped bool, err error) {
	if d == nil || merchantID == uuid.Nil || pspID == uuid.Nil || !IsMirrorableRail(models.Rail(provider)) {
		return 0, false, nil
	}
	passStartedAt = passStartedAt.UTC()
	err = d.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		q := d.NewWithPgxTx(tx).Gen(ctx)
		baseline, bErr := rosterBaselineLive(ctx, q, merchantID, pspID, -1)
		if bErr != nil {
			return bErr
		}
		if tripped, _ := breaker.Implausible(provider, remoteLive, baseline); tripped {
			breakerTripped = true
			return nil
		}
		missing, lErr := listMissingProviderSchedules(ctx, q, merchantID, pspID, passStartedAt)
		if lErr != nil {
			return lErr
		}
		n, mErr := q.MarkMissingProviderSchedulesAbsent(ctx, gen.MarkMissingProviderSchedulesAbsentParams{
			MerchantID:    merchantID,
			PspID:         pspID,
			PassStartedAt: passStartedAt,
		})
		if mErr != nil {
			return mErr
		}
		for _, ref := range missing {
			if oErr := subscriptionlog.RecordScheduleObservation(ctx, q, subscriptionlog.ScheduleObservationParams{
				MerchantID:         merchantID,
				PspID:              pspID,
				Rail:               ref.rail,
				RailSubscriptionID: ref.railSubscriptionID,
				Status:             string(ProviderScheduleAbsent),
				ObservedAt:         passStartedAt,
				ObservationSource:  string(ObservationSourceRoster),
				ExhaustiveRoster:   true,
			}); oErr != nil {
				return oErr
			}
		}
		absentCount = n
		return nil
	})
	return absentCount, breakerTripped, err
}

// MarkProviderScheduleCanceled records a confirmed provider cancellation (from
// provider_cancel completion or a confirmed deletion tombstone).
func MarkProviderScheduleCanceled(
	ctx context.Context,
	q *gen.Queries,
	merchantID, pspID uuid.UUID,
	rail models.Rail,
	railSubscriptionID string,
	rawStatus string,
	canceledAt *time.Time,
	endReason *models.EndReason,
	observedAt time.Time,
	source ProviderObservationSource,
) error {
	if q == nil || merchantID == uuid.Nil || pspID == uuid.Nil || !IsMirrorableRail(rail) {
		return nil
	}
	id := strings.TrimSpace(railSubscriptionID)
	if id == "" {
		return nil
	}
	params := gen.MarkProviderScheduleCanceledParams{
		MerchantID:         merchantID,
		PspID:              pspID,
		Rail:               strings.ToLower(strings.TrimSpace(string(rail))),
		RailSubscriptionID: id,
		RawStatus:          nullTrimmed(rawStatus),
		CanceledAt:         utcTimePtr(canceledAt),
		ObservedAt:         observedAt.UTC(),
		ObservationSource:  string(source),
	}
	if endReason != nil {
		params.EndReason = validEndReason(string(*endReason))
	}
	if err := q.MarkProviderScheduleCanceled(ctx, params); err != nil {
		return err
	}
	return subscriptionlog.RecordScheduleObservation(ctx, q, subscriptionlog.ScheduleObservationParams{
		MerchantID:         params.MerchantID,
		PspID:              params.PspID,
		Rail:               params.Rail,
		RailSubscriptionID: params.RailSubscriptionID,
		Status:             string(ProviderScheduleCanceled),
		RawStatus:          params.RawStatus,
		CanceledAt:         params.CanceledAt,
		EndReason:          params.EndReason,
		ObservedAt:         params.ObservedAt,
		ObservationSource:  params.ObservationSource,
		ExhaustiveRoster:   false,
	})
}

// MarkProviderScheduleAbsent records a direct probe E_NOT_FOUND, Stripe 404
// resource_missing, or CCBill results="-3" (no record found) without
// downgrading a confirmed provider cancellation.
func MarkProviderScheduleAbsent(
	ctx context.Context,
	q *gen.Queries,
	merchantID, pspID uuid.UUID,
	rail models.Rail,
	railSubscriptionID string,
	observedAt time.Time,
	source ProviderObservationSource,
) error {
	if q == nil || merchantID == uuid.Nil || pspID == uuid.Nil || !IsMirrorableRail(rail) {
		return nil
	}
	id := strings.TrimSpace(railSubscriptionID)
	if id == "" {
		return nil
	}
	params := gen.MarkProviderScheduleAbsentParams{
		MerchantID:         merchantID,
		PspID:              pspID,
		Rail:               strings.ToLower(strings.TrimSpace(string(rail))),
		RailSubscriptionID: id,
		ObservedAt:         observedAt.UTC(),
		ObservationSource:  string(source),
	}
	if err := q.MarkProviderScheduleAbsent(ctx, params); err != nil {
		return err
	}
	return subscriptionlog.RecordScheduleObservation(ctx, q, subscriptionlog.ScheduleObservationParams{
		MerchantID:         params.MerchantID,
		PspID:              params.PspID,
		Rail:               params.Rail,
		RailSubscriptionID: params.RailSubscriptionID,
		Status:             string(ProviderScheduleAbsent),
		ObservedAt:         params.ObservedAt,
		ObservationSource:  params.ObservationSource,
		ExhaustiveRoster:   false,
	})
}

// MirrorSubscriptionRead mirrors a single PSPRead result for a local
// subscription into billing.provider_schedules, skipping engine-owned
// subscriptions and failed reads.
func MirrorSubscriptionRead(
	ctx context.Context,
	d *db.DB,
	sub *models.Subscription,
	read *PSPRead,
	observedAt time.Time,
	source ProviderObservationSource,
) error {
	if d == nil || read == nil || read.Err != nil || !IsMirrorableSubscription(sub) || sub.PspID == uuid.Nil {
		return nil
	}
	q := d.Gen(ctx)
	if read.Unheld {
		return MarkProviderScheduleAbsent(ctx, q, sub.MerchantID, sub.PspID, sub.Rail, sub.RailSubscriptionID, observedAt, source)
	}
	if read.Terms != nil {
		return MirrorProviderSchedule(ctx, q, sub.MerchantID, sub.PspID, Provider(sub.Rail), *read.Terms, observedAt, source, nil)
	}
	if read.Snapshot == nil {
		return nil
	}
	if len(read.Snapshot.Subscriptions) > 0 {
		for _, rs := range read.Snapshot.Subscriptions {
			if err := MirrorProviderSchedule(ctx, q, sub.MerchantID, sub.PspID, read.Snapshot.Provider, rs, observedAt, source, nil); err != nil {
				return err
			}
		}
		return nil
	}
	if read.Snapshot.Coverage.SubscriptionsExhaustive {
		switch sub.Rail {
		case models.RailNMI:
			// NMI exhaustive single-schedule snapshot with empty Subscriptions
			// and Unheld=false represents a confirmed deletion tombstone.
			return MarkProviderScheduleCanceled(ctx, q, sub.MerchantID, sub.PspID, sub.Rail, sub.RailSubscriptionID, "deleted", nil, nil, observedAt, source)
		case models.RailStripe, models.RailCCBill:
			// Stripe 404 resource_missing and CCBill results="-3" (no record
			// found) yield an empty exhaustive snapshot.
			return MarkProviderScheduleAbsent(ctx, q, sub.MerchantID, sub.PspID, sub.Rail, sub.RailSubscriptionID, observedAt, source)
		}
	}
	return nil
}

func rosterBaselineLive(ctx context.Context, q *gen.Queries, merchantID, pspID uuid.UUID, localLive int) (int, error) {
	mirroredLive, err := q.CountLiveProviderSchedulesByPSP(ctx, gen.CountLiveProviderSchedulesByPSPParams{
		MerchantID: merchantID,
		PspID:      pspID,
	})
	if err != nil {
		return 0, err
	}
	if localLive < 0 {
		n, err := q.CountLiveProviderLinkedSubscriptionsByPSP(ctx, gen.CountLiveProviderLinkedSubscriptionsByPSPParams{
			MerchantID: merchantID,
			PspID:      pspID,
		})
		if err != nil {
			return 0, err
		}
		localLive = int(n)
	}
	return max(localLive, int(mirroredLive)), nil
}

func isLiveMirrorStatus(s ProviderScheduleStatus) bool {
	return s == ProviderScheduleActive || s == ProviderSchedulePastDue || s == ProviderSchedulePaused
}

func buildProviderScheduleParams(
	merchantID, pspID uuid.UUID,
	provider Provider,
	rs RemoteSubscription,
	observedAt time.Time,
	source ProviderObservationSource,
	rosterSeenAt *time.Time,
) (gen.UpsertProviderScheduleParams, bool) {
	params, _, ok := buildProviderScheduleMirror(merchantID, pspID, provider, rs, observedAt, source, rosterSeenAt)
	return params, ok
}

func buildProviderScheduleMirror(
	merchantID, pspID uuid.UUID,
	provider Provider,
	rs RemoteSubscription,
	observedAt time.Time,
	source ProviderObservationSource,
	rosterSeenAt *time.Time,
) (gen.UpsertProviderScheduleParams, *time.Time, bool) {
	rail := models.Rail(strings.ToLower(strings.TrimSpace(string(provider))))
	if !IsMirrorableRail(rail) {
		return gen.UpsertProviderScheduleParams{}, nil, false
	}
	id := strings.TrimSpace(rs.RailSubscriptionID)
	if id == "" {
		return gen.UpsertProviderScheduleParams{}, nil, false
	}

	// Extract any extra verbatim fields carried in rs.Raw (such as Stripe
	// pause_collection or recurring interval, or NMI v5 probe plan cadence)
	// without mutating rs for the existing decider.
	enriched := enrichFromRaw(rail, rs, observedAt.UTC())

	status, ok := mirrorScheduleStatus(rail, enriched)
	if !ok {
		return gen.UpsertProviderScheduleParams{}, nil, false
	}

	params := gen.UpsertProviderScheduleParams{
		MerchantID:         merchantID,
		PspID:              pspID,
		Rail:               string(rail),
		RailSubscriptionID: id,
		Status:             string(status),
		RawStatus:          nullTrimmed(enriched.RawStatus),
		RemoteCustomerRef:  nullTrimmed(enriched.CustomerID),
		RemotePlanID:       nullTrimmed(enriched.PlanID),
		PeriodStartsAt:     utcTimePtr(enriched.PeriodStart),
		NextBillingAt:      utcTimePtr(enriched.NextBillingAt),
		LastBilledAt:       utcTimePtr(enriched.LastBilledAt),
		StartedAt:          utcTimePtr(enriched.StartedAt),
		ObservedAt:         observedAt.UTC(),
		ObservationSource:  string(source),
		LastRosterSeenAt:   utcTimePtr(rosterSeenAt),
	}
	if enriched.Items > 0 {
		cnt := int32(enriched.Items) // #nosec G115 -- item count is small bounded int
		params.RemoteItemCount = &cnt
	}

	// Money: native units (micros) whenever currency is known; raw_amount for
	// currency-less rails (NMI).
	if rawAmt := strings.TrimSpace(enriched.Amount); rawAmt != "" {
		params.RawAmount = &rawAmt
	}
	if cur := normalizeMirrorCurrency(enriched.Currency); cur != "" {
		if enriched.AmountCents > 0 || (enriched.HasExplicitZeroAmount && enriched.AmountCents == 0) {
			if native, err := moneyutil.RailMinorToNative(cur, moneyutil.Cents(enriched.AmountCents)); err == nil && native >= 0 {
				params.Amount = &native
				params.Currency = &cur
			}
		} else {
			params.Currency = &cur
		}
	}

	// Cadence: exclusively days or months (1..1200).
	if enriched.IntervalDays > 0 && enriched.IntervalMonths == 0 {
		d := int32(enriched.IntervalDays) // #nosec G115 -- bounded positive day count
		params.IntervalDays = &d
	} else if enriched.IntervalMonths > 0 && enriched.IntervalMonths <= 1200 && enriched.IntervalDays == 0 {
		m := int32(enriched.IntervalMonths) // #nosec G115 -- bounded 1..1200
		params.IntervalMonths = &m
	}

	// Cancel metadata applies only to canceled rows.
	if status == ProviderScheduleCanceled {
		params.CanceledAt = utcTimePtr(enriched.CanceledAt)
		params.EndReason = validEndReason(enriched.EndReason)
	}

	return params, enriched.ObservationStartedAt, true
}

var scheduleEnrichers = map[models.Rail]ScheduleEnricher{
	models.RailStripe: stripeScheduleEnricher{},
	models.RailNMI:    nmiScheduleEnricher{},
}

// RegisterScheduleEnricher registers a rail's ScheduleEnricher implementation.
func RegisterScheduleEnricher(rail models.Rail, enricher ScheduleEnricher) {
	if enricher == nil {
		return
	}
	scheduleEnrichers[rail] = enricher
}

func enrichFromRaw(rail models.Rail, rs RemoteSubscription, observedAt time.Time) EnrichedSchedule {
	if e, ok := scheduleEnrichers[rail]; ok {
		return e.EnrichSchedule(rs, observedAt)
	}
	return EnrichedSchedule{
		RemoteSubscription:   rs,
		ObservationStartedAt: utcTimePtr(rs.StartedAt),
	}
}

func mirrorScheduleStatus(rail models.Rail, rs EnrichedSchedule) (ProviderScheduleStatus, bool) {
	if e, ok := scheduleEnrichers[rail]; ok {
		if status, handled := e.MirrorScheduleStatus(rs); handled {
			return status, status != ""
		}
	}
	if rs.Paused {
		return ProviderSchedulePaused, true
	}
	switch rs.Status {
	case SubscriptionStatusActive:
		return ProviderScheduleActive, true
	case SubscriptionStatusPastDue:
		return ProviderSchedulePastDue, true
	case SubscriptionStatusCanceled, SubscriptionStatusExpired:
		return ProviderScheduleCanceled, true
	default:
		return "", false
	}
}

type stripeScheduleEnricher struct{}

func (stripeScheduleEnricher) EnrichSchedule(rs RemoteSubscription, _ time.Time) EnrichedSchedule {
	out := EnrichedSchedule{
		RemoteSubscription:   rs,
		ObservationStartedAt: utcTimePtr(rs.StartedAt),
	}
	if len(rs.Raw) == 0 {
		return out
	}
	var env struct {
		Status             string          `json:"status"`
		Currency           string          `json:"currency"`
		CurrentPeriodStart int64           `json:"current_period_start"`
		PauseCollection    json.RawMessage `json:"pause_collection"`
		Items              struct {
			Data []struct {
				CurrentPeriodStart int64 `json:"current_period_start"`
				Price              struct {
					ID         string `json:"id"`
					UnitAmount *int64 `json:"unit_amount"`
					Currency   string `json:"currency"`
					Recurring  *struct {
						Interval      string `json:"interval"`
						IntervalCount int    `json:"interval_count"`
					} `json:"recurring"`
				} `json:"price"`
			} `json:"data"`
		} `json:"items"`
	}
	if json.Unmarshal(rs.Raw, &env) != nil {
		return out
	}
	if isJSONObjectBytes(env.PauseCollection) {
		out.Paused = true
	}
	if out.Items == 0 && len(env.Items.Data) > 0 {
		out.Items = len(env.Items.Data)
	}
	if out.Currency == "" && env.Currency != "" {
		out.Currency = strings.ToUpper(strings.TrimSpace(env.Currency))
	}
	periodStart := env.CurrentPeriodStart
	if len(env.Items.Data) > 0 {
		item := env.Items.Data[0]
		if out.PlanID == "" {
			out.PlanID = strings.TrimSpace(item.Price.ID)
		}
		if out.Currency == "" && item.Price.Currency != "" {
			out.Currency = strings.ToUpper(strings.TrimSpace(item.Price.Currency))
		}
		if out.AmountCents == 0 && item.Price.UnitAmount != nil {
			if *item.Price.UnitAmount == 0 {
				out.HasExplicitZeroAmount = true
			} else if *item.Price.UnitAmount > 0 {
				out.AmountCents = *item.Price.UnitAmount
			}
		}
		if out.IntervalDays == 0 && out.IntervalMonths == 0 && item.Price.Recurring != nil {
			applyStripeRecurringInterval(&out.RemoteSubscription, item.Price.Recurring.Interval, item.Price.Recurring.IntervalCount)
		}
		if periodStart == 0 {
			periodStart = item.CurrentPeriodStart
		}
	}
	if out.PeriodStart == nil && periodStart > 0 {
		t := time.Unix(periodStart, 0).UTC()
		out.PeriodStart = &t
	}
	return out
}

func applyStripeRecurringInterval(rs *RemoteSubscription, interval string, count int) {
	if count <= 0 {
		count = 1
	}
	switch strings.ToLower(strings.TrimSpace(interval)) {
	case "day":
		rs.IntervalDays = count
	case "week":
		rs.IntervalDays = count * 7
	case "month":
		rs.IntervalMonths = count
	case "year":
		rs.IntervalMonths = count * 12
	}
}

func (stripeScheduleEnricher) MirrorScheduleStatus(rs EnrichedSchedule) (ProviderScheduleStatus, bool) {
	rawStatus := strings.ToLower(strings.TrimSpace(rs.RawStatus))
	if rs.Paused && (rawStatus == "" || rawStatus == "active" || rawStatus == "trialing" || rawStatus == "past_due" || rawStatus == "paused") {
		return ProviderSchedulePaused, true
	}
	switch rawStatus {
	case "active", "trialing":
		return ProviderScheduleActive, true
	case "past_due", "unpaid":
		return ProviderSchedulePastDue, true
	case "paused":
		return ProviderSchedulePaused, true
	case "canceled", "incomplete_expired":
		return ProviderScheduleCanceled, true
	case "incomplete":
		return "", true
	default:
		return "", false
	}
}

type nmiScheduleEnricher struct{}

func (nmiScheduleEnricher) EnrichSchedule(rs RemoteSubscription, observedAt time.Time) EnrichedSchedule {
	out := EnrichedSchedule{
		RemoteSubscription:   rs,
		ObservationStartedAt: utcTimePtr(rs.StartedAt),
	}
	// NMI Recurring v5 start_date is the first scheduled recurring billing date,
	// not subscription signup: never store a future start_date as started_at.
	if out.StartedAt != nil && !observedAt.IsZero() && out.StartedAt.After(observedAt) {
		out.StartedAt = nil
	}
	if len(rs.Raw) == 0 {
		return out
	}
	var wrap struct {
		Source       string `json:"source"`
		Subscription *struct {
			PausedSubscription any    `json:"paused_subscription"`
			StartDate          string `json:"start_date"`
			Plan               *struct {
				DayFrequency   string `json:"day_frequency"`
				MonthFrequency string `json:"month_frequency"`
			} `json:"plan"`
		} `json:"subscription"`
	}
	if json.Unmarshal(rs.Raw, &wrap) != nil || wrap.Subscription == nil {
		return out
	}
	if !out.Paused && wrap.Subscription.PausedSubscription != nil {
		text := strings.TrimSpace(toStringAny(wrap.Subscription.PausedSubscription))
		if text == "1" || strings.EqualFold(text, "true") {
			out.Paused = true
			if out.RawStatus == "" {
				out.RawStatus = "paused"
			}
		}
	}
	if out.IntervalDays == 0 && out.IntervalMonths == 0 && wrap.Subscription.Plan != nil {
		out.IntervalDays, _ = strconv.Atoi(strings.TrimSpace(wrap.Subscription.Plan.DayFrequency))
		out.IntervalMonths, _ = strconv.Atoi(strings.TrimSpace(wrap.Subscription.Plan.MonthFrequency))
	}
	if (out.StartedAt == nil || out.ObservationStartedAt == nil) && strings.TrimSpace(wrap.Subscription.StartDate) != "" {
		if t, ok := parseNMIStartDate(wrap.Subscription.StartDate); ok {
			if out.ObservationStartedAt == nil {
				obsStart := t
				out.ObservationStartedAt = &obsStart
			}
			if out.StartedAt == nil && (observedAt.IsZero() || !t.After(observedAt)) {
				out.StartedAt = &t
			}
		}
	}
	return out
}

func (nmiScheduleEnricher) MirrorScheduleStatus(rs EnrichedSchedule) (ProviderScheduleStatus, bool) {
	if !rs.Paused && rs.Status == SubscriptionStatusUnknown && strings.TrimSpace(rs.RawStatus) == "" {
		return ProviderScheduleActive, true
	}
	return "", false
}

func parseNMIStartDate(raw string) (time.Time, bool) {
	raw = strings.TrimSpace(raw)
	for _, layout := range []string{time.RFC3339, "2006-01-02T15:04:05", "2006-01-02", "20060102"} {
		if ts, err := time.ParseInLocation(layout, raw, time.UTC); err == nil {
			return ts.UTC(), true
		}
	}
	return time.Time{}, false
}

func isJSONObjectBytes(raw json.RawMessage) bool {
	trimmed := strings.TrimSpace(string(raw))
	return len(trimmed) >= 2 && trimmed[0] == '{' && trimmed[len(trimmed)-1] == '}'
}

func toStringAny(v any) string {
	switch x := v.(type) {
	case string:
		return x
	case bool:
		if x {
			return "true"
		}
		return "false"
	case float64:
		return strconv.FormatInt(int64(x), 10)
	default:
		return ""
	}
}

func nullTrimmed(s string) *string {
	s = strings.TrimSpace(s)
	if s == "" {
		return nil
	}
	return &s
}

func utcTimePtr(t *time.Time) *time.Time {
	if t == nil || t.IsZero() {
		return nil
	}
	u := t.UTC()
	return &u
}

func normalizeMirrorCurrency(s string) string {
	c := strings.ToUpper(strings.TrimSpace(s))
	if !mirrorCurrencyRe.MatchString(c) {
		return ""
	}
	return c
}

func validEndReason(s string) *string {
	k := strings.ToLower(strings.TrimSpace(s))
	switch models.EndReason(k) {
	case models.EndReasonUser,
		models.EndReasonMerchant,
		models.EndReasonDunningExhausted,
		models.EndReasonUnpaidCutoff,
		models.EndReasonProviderEnded,
		models.EndReasonChargeback,
		models.EndReasonRefund,
		models.EndReasonUpgrade,
		models.EndReasonAbandoned,
		models.EndReasonUnknown:
		return &k
	default:
		return nil
	}
}

func scheduleObservationFromUpsert(p gen.UpsertProviderScheduleParams, obsStartedAt *time.Time, exhaustiveRoster bool) subscriptionlog.ScheduleObservationParams {
	startedAt := p.StartedAt
	if obsStartedAt != nil && !obsStartedAt.IsZero() {
		startedAt = utcTimePtr(obsStartedAt)
	}
	return subscriptionlog.ScheduleObservationParams{
		MerchantID:         p.MerchantID,
		PspID:              p.PspID,
		Rail:               p.Rail,
		RailSubscriptionID: p.RailSubscriptionID,
		Status:             p.Status,
		RawStatus:          p.RawStatus,
		RemoteCustomerRef:  p.RemoteCustomerRef,
		RemotePlanID:       p.RemotePlanID,
		RemoteItemCount:    p.RemoteItemCount,
		Amount:             p.Amount,
		RawAmount:          p.RawAmount,
		Currency:           p.Currency,
		IntervalDays:       p.IntervalDays,
		IntervalMonths:     p.IntervalMonths,
		PeriodStartsAt:     p.PeriodStartsAt,
		NextBillingAt:      p.NextBillingAt,
		LastBilledAt:       p.LastBilledAt,
		StartedAt:          startedAt,
		CanceledAt:         p.CanceledAt,
		EndReason:          p.EndReason,
		ObservedAt:         p.ObservedAt,
		ObservationSource:  p.ObservationSource,
		ExhaustiveRoster:   exhaustiveRoster,
	}
}

type missingScheduleRef struct {
	rail               string
	railSubscriptionID string
}

func listMissingProviderSchedules(ctx context.Context, q *gen.Queries, merchantID, pspID uuid.UUID, passStartedAt time.Time) ([]missingScheduleRef, error) {
	rows, err := q.DBTX().Query(ctx, `
SELECT rail, rail_subscription_id
FROM billing.provider_schedules
WHERE merchant_id = $1::uuid
  AND psp_id = $2::uuid
  AND status IN ('active', 'past_due', 'paused')
  AND (last_roster_seen_at IS NULL OR last_roster_seen_at < $3::timestamptz)
  AND observed_at <= $3::timestamptz`,
		merchantID, pspID, passStartedAt.UTC())
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var refs []missingScheduleRef
	for rows.Next() {
		var r missingScheduleRef
		if err := rows.Scan(&r.rail, &r.railSubscriptionID); err != nil {
			return nil, err
		}
		refs = append(refs, r)
	}
	return refs, rows.Err()
}
