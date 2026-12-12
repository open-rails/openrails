package reconcile

import (
	"context"
	"encoding/json"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/open-rails/openrails/internal/cardguard"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/logx"
	"github.com/open-rails/openrails/internal/shared/moneyutil"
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

var (
	mirrorCurrencyRe = regexp.MustCompile(`^[A-Z0-9]{3,12}$`)
	// sensitivePayloadKeys are stripped recursively from provider raw_payload
	// before persisting to billing.provider_schedules.
	sensitivePayloadKeys = []string{
		"email", "customer_email", "first_name", "last_name", "full_name",
		"customer_name", "billing_name", "address", "billing_address",
		"shipping_address", "phone", "ip", "ip_address", "card_number",
		"ccnumber", "pan", "cvv", "cvv2", "cvc", "account_number",
		"security_key", "api_key", "secret_key", "client_secret", "password",
		"passwd", "private_key", "authorization", "access_token",
		"refresh_token", "token",
	}
)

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
	if q == nil || merchantID == uuid.Nil || pspID == uuid.Nil {
		return nil
	}
	params, ok := buildProviderScheduleParams(merchantID, pspID, provider, rs, observedAt, source, rosterSeenAt)
	if !ok {
		return nil
	}
	return q.UpsertProviderSchedule(ctx, params)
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
	paramsList := make([]gen.UpsertProviderScheduleParams, 0, len(snap.Subscriptions))
	remoteLive := 0
	for _, rs := range snap.Subscriptions {
		p, ok := buildProviderScheduleParams(merchantID, pspID, snap.Provider, rs, observedAt, source, nil)
		if !ok {
			continue
		}
		if isLiveMirrorStatus(ProviderScheduleStatus(p.Status)) {
			remoteLive++
		}
		paramsList = append(paramsList, p)
	}
	if len(paramsList) == 0 && !exhaustive {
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
		for i := range paramsList {
			if sweepAbsent {
				ts := observedAt
				paramsList[i].LastRosterSeenAt = &ts
			}
			if uErr := q.UpsertProviderSchedule(ctx, paramsList[i]); uErr != nil {
				return uErr
			}
		}
		if sweepAbsent {
			n, mErr := q.MarkMissingProviderSchedulesAbsent(ctx, gen.MarkMissingProviderSchedulesAbsentParams{
				MerchantID:    merchantID,
				PspID:         pspID,
				PassStartedAt: observedAt,
			})
			if mErr != nil {
				return mErr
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
		n, mErr := q.MarkMissingProviderSchedulesAbsent(ctx, gen.MarkMissingProviderSchedulesAbsentParams{
			MerchantID:    merchantID,
			PspID:         pspID,
			PassStartedAt: passStartedAt,
		})
		if mErr != nil {
			return mErr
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
	return q.MarkProviderScheduleCanceled(ctx, params)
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
	return q.MarkProviderScheduleAbsent(ctx, gen.MarkProviderScheduleAbsentParams{
		MerchantID:         merchantID,
		PspID:              pspID,
		Rail:               strings.ToLower(strings.TrimSpace(string(rail))),
		RailSubscriptionID: id,
		ObservedAt:         observedAt.UTC(),
		ObservationSource:  string(source),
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
	rail := models.Rail(strings.ToLower(strings.TrimSpace(string(provider))))
	if !IsMirrorableRail(rail) {
		return gen.UpsertProviderScheduleParams{}, false
	}
	id := strings.TrimSpace(rs.RailSubscriptionID)
	if id == "" {
		return gen.UpsertProviderScheduleParams{}, false
	}

	// Extract any extra verbatim fields carried in rs.Raw (such as Stripe
	// pause_collection or recurring interval, or NMI v5 probe plan cadence)
	// without mutating rs for the existing decider.
	enriched := enrichFromRaw(rail, rs, observedAt.UTC())

	status, ok := mirrorScheduleStatus(rail, enriched)
	if !ok {
		return gen.UpsertProviderScheduleParams{}, false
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
		RawPayload:         sanitizeScheduleRawPayload(rs.Raw),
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
		if enriched.AmountCents > 0 || (enriched.hasExplicitZeroAmount && enriched.AmountCents == 0) {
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

	return params, true
}

type enrichedRemoteSubscription struct {
	RemoteSubscription
	hasExplicitZeroAmount bool
}

func enrichFromRaw(rail models.Rail, rs RemoteSubscription, observedAt time.Time) enrichedRemoteSubscription {
	out := enrichedRemoteSubscription{RemoteSubscription: rs}
	// NMI Recurring v5 start_date is the first scheduled recurring billing date,
	// not subscription signup: never store a future start_date as started_at.
	if rail == models.RailNMI && out.StartedAt != nil && !observedAt.IsZero() && out.StartedAt.After(observedAt) {
		out.StartedAt = nil
	}
	if len(rs.Raw) == 0 {
		return out
	}
	switch rail {
	case models.RailStripe:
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
					out.hasExplicitZeroAmount = true
				} else if *item.Price.UnitAmount > 0 {
					out.AmountCents = *item.Price.UnitAmount
				}
			}
			if out.IntervalDays == 0 && out.IntervalMonths == 0 && item.Price.Recurring != nil {
				count := item.Price.Recurring.IntervalCount
				if count <= 0 {
					count = 1
				}
				switch strings.ToLower(strings.TrimSpace(item.Price.Recurring.Interval)) {
				case "day":
					out.IntervalDays = count
				case "week":
					out.IntervalDays = count * 7
				case "month":
					out.IntervalMonths = count
				case "year":
					out.IntervalMonths = count * 12
				}
			}
			if periodStart == 0 {
				periodStart = item.CurrentPeriodStart
			}
		}
		if out.PeriodStart == nil && periodStart > 0 {
			t := time.Unix(periodStart, 0).UTC()
			out.PeriodStart = &t
		}
	case models.RailNMI:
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
		if out.StartedAt == nil && strings.TrimSpace(wrap.Subscription.StartDate) != "" {
			for _, layout := range []string{time.RFC3339, "2006-01-02T15:04:05", "2006-01-02"} {
				if ts, err := time.ParseInLocation(layout, strings.TrimSpace(wrap.Subscription.StartDate), time.UTC); err == nil {
					t := ts.UTC()
					if observedAt.IsZero() || !t.After(observedAt) {
						out.StartedAt = &t
					}
					break
				}
			}
		}
	}
	return out
}

func mirrorScheduleStatus(rail models.Rail, rs enrichedRemoteSubscription) (ProviderScheduleStatus, bool) {
	rawStatus := strings.ToLower(strings.TrimSpace(rs.RawStatus))
	if rail == models.RailStripe {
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
			return "", false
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
	case SubscriptionStatusUnknown:
		if rail == models.RailNMI && rawStatus == "" {
			return ProviderScheduleActive, true
		}
		return "", false
	default:
		return "", false
	}
}

func sanitizeScheduleRawPayload(raw json.RawMessage) []byte {
	if len(raw) == 0 {
		return nil
	}
	var obj map[string]any
	if json.Unmarshal(raw, &obj) != nil || obj == nil {
		return nil
	}
	scrubMap(obj)
	out, err := json.Marshal(obj)
	if err != nil {
		return nil
	}
	return out
}

func scrubMap(m map[string]any) {
	for k, v := range m {
		if slices.Contains(sensitivePayloadKeys, strings.ToLower(strings.TrimSpace(k))) {
			delete(m, k)
			continue
		}
		m[k] = scrubValue(v)
	}
}

func scrubValue(v any) any {
	switch val := v.(type) {
	case map[string]any:
		scrubMap(val)
		return val
	case []any:
		for i := range val {
			val[i] = scrubValue(val[i])
		}
		return val
	case string:
		if cardguard.ContainsPAN(val) || logx.ContainsSecretKey(val) {
			return "[redacted]"
		}
		return val
	default:
		return v
	}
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
