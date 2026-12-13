package reconcile

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/incidents"
	"github.com/open-rails/openrails/internal/lifecycle"
	"github.com/open-rails/openrails/internal/modules/collection"
	"github.com/open-rails/openrails/internal/modules/entitlements"
	"github.com/open-rails/openrails/internal/modules/mrrhistory"
	"github.com/open-rails/openrails/internal/modules/subscriptions"
	"github.com/open-rails/openrails/internal/shared/calendarutil"
	"github.com/open-rails/openrails/internal/shared/moneyutil"
)

// DriftClass classifies a discrepancy produced by diffing
// billing.provider_schedules (read-only PSP truth mirror) against
// billing.subscriptions (local merchant intent).
type DriftClass string

const (
	DriftClassProviderEnded            DriftClass = "provider_ended"
	DriftClassDuplicateBilling         DriftClass = "duplicate_billing"
	DriftClassStillBillingCanceledSolo DriftClass = "still_billing_canceled_solo"
	DriftClassUnlinkedProviderSchedule DriftClass = "unlinked_provider_schedule"
	DriftClassTermsMismatch            DriftClass = "terms_mismatch"
)

const (
	// StillBillingActiveWindow bounds how recently a canceled non-terminal
	// subscription must have received a confirmed provider rail charge after
	// ended_at to be treated as an actively billing schedule.
	StillBillingActiveWindow = 60 * 24 * time.Hour

	// StillBillingRefundWindow bounds the historical provider charge lookback
	// window (180d, e.g. NMI's refund cutoff) used for blast-radius impact and
	// peer detection queries.
	StillBillingRefundWindow = 180 * 24 * time.Hour

	// IncidentRefundWindow bounds how far back an incident cancel_and_refund
	// action may refund a charge (owner decision 2026-12-09: incident refunds
	// only ever refund the single most recent refundable charge within the most
	// recent month, never further back, to limit liability).
	IncidentRefundWindow = 31 * 24 * time.Hour

	// stillBillingFallbackCycle is the fallback period length when neither
	// provider next-billing date, invoice period, provider terms, price cadence,
	// nor access duration snapshot states a cycle.
	stillBillingFallbackCycle = 30 * 24 * time.Hour

	// defaultDriftScanLimit bounds per-merchant SQL drift queries.
	defaultDriftScanLimit = 5000
)

// ProviderScheduleSnapshot carries the verbatim PSP truth mirror fields from
// billing.provider_schedules attached to drift findings and evidence.
type ProviderScheduleSnapshot struct {
	PSPID              uuid.UUID
	Rail               string
	RailSubscriptionID string
	Status             string
	RawStatus          string
	Amount             *int64
	RawAmount          string
	Currency           string
	IntervalDays       *int32
	IntervalMonths     *int32
	NextBillingAt      *time.Time
	ObservedAt         *time.Time
	ObservationSource  string
}

// EvidenceMap renders the mirrored provider schedule fields for incident
// evidence (money in int64 native units per CLAUDE.md).
func (p ProviderScheduleSnapshot) EvidenceMap() map[string]any {
	if p.Status == "" {
		return nil
	}
	ev := map[string]any{
		"psp_id":               billing.PSPID(p.PSPID).String(),
		"rail":                 p.Rail,
		"rail_subscription_id": p.RailSubscriptionID,
		"status":               p.Status,
	}
	if p.RawStatus != "" {
		ev["raw_status"] = p.RawStatus
	}
	if p.Amount != nil {
		ev["amount"] = *p.Amount
	}
	if p.RawAmount != "" {
		ev["raw_amount"] = p.RawAmount
	}
	if p.Currency != "" {
		ev["currency"] = p.Currency
	}
	if p.IntervalDays != nil {
		ev["interval_days"] = *p.IntervalDays
	}
	if p.IntervalMonths != nil {
		ev["interval_months"] = *p.IntervalMonths
	}
	if p.NextBillingAt != nil {
		ev["next_billing_at"] = p.NextBillingAt.UTC().Format(time.RFC3339)
	}
	if p.ObservedAt != nil {
		ev["observed_at"] = p.ObservedAt.UTC().Format(time.RFC3339)
	}
	if p.ObservationSource != "" {
		ev["observation_source"] = p.ObservationSource
	}
	return ev
}

// LocalSubscriptionSnapshot carries the local merchant intent fields from
// billing.subscriptions attached side-by-side with provider_schedule in drift
// evidence (money in int64 native units per CLAUDE.md).
type LocalSubscriptionSnapshot struct {
	SubscriptionID billing.SubscriptionID
	Status         string
	DunningState   string
	EndReason      string
	EndedAt        *time.Time
	Amount         *int64
	Currency       string
}

// EvidenceMap renders the local subscription intent snapshot for incident
// evidence.
func (l LocalSubscriptionSnapshot) EvidenceMap() map[string]any {
	if l.SubscriptionID.IsZero() {
		return nil
	}
	ev := map[string]any{
		"subscription_id": l.SubscriptionID.String(),
		"status":          l.Status,
	}
	if l.DunningState != "" {
		ev["dunning_state"] = l.DunningState
	}
	if l.EndReason != "" {
		ev["end_reason"] = l.EndReason
	}
	if l.EndedAt != nil {
		ev["ended_at"] = l.EndedAt.UTC().Format(time.RFC3339)
	}
	if l.Amount != nil && *l.Amount > 0 {
		ev["amount"] = *l.Amount
	}
	if l.Currency != "" {
		ev["currency"] = l.Currency
	}
	return ev
}

// BlastRadiusCharge is one concrete provider charge contributing to a drift
// item's financial blast radius.
type BlastRadiusCharge struct {
	PaymentID        billing.PaymentID
	TransactionID    string
	OccurredAt       time.Time
	Amount           int64
	Returned         int64
	RefundableAmount int64
	Currency         string
	Refundable       bool
	Targeted         bool
}

// BlastRadius summarizes the financial impact and refundable charges of a
// drifting or duplicate provider schedule.
type BlastRadius struct {
	Currency                string
	MonthsBilled            int
	TotalBilled             int64
	RecommendedRefundAmount int64
	ChargeCount             int
	RefundableCount         int
	Totals                  map[string]int64
	RefundableTotals        map[string]int64
	Charges                 []BlastRadiusCharge
	LatestTargeted          *BlastRadiusCharge
}

// EvidenceMap renders the upfront blast radius document for incident evidence.
func (b BlastRadius) EvidenceMap() map[string]any {
	refundable := make([]map[string]any, 0, len(b.Charges))
	for _, c := range b.Charges {
		refundable = append(refundable, map[string]any{
			"payment_id":        c.PaymentID.String(),
			"transaction_id":    c.TransactionID,
			"occurred_at":       c.OccurredAt.UTC().Format(time.RFC3339),
			"amount":            c.Amount,
			"refunded_amount":   c.Returned,
			"refundable_amount": c.RefundableAmount,
			"currency":          c.Currency,
			"refundable":        c.Targeted,
		})
	}
	ev := map[string]any{
		"months_billed":             b.MonthsBilled,
		"total_billed":              b.TotalBilled,
		"recommended_refund_amount": b.RecommendedRefundAmount,
		"refundable_charges":        refundable,
	}
	if b.Currency != "" {
		ev["currency"] = b.Currency
	}
	return ev
}

// TargetedPaymentIDs returns the payment ids of charges marked Targeted
// (eligible and selected for refund).
func (b BlastRadius) TargetedPaymentIDs() []billing.PaymentID {
	out := make([]billing.PaymentID, 0, b.RefundableCount)
	for _, c := range b.Charges {
		if c.Targeted {
			out = append(out, c.PaymentID)
		}
	}
	return out
}

// BlastRadiusInput is a charge row supplied to BuildBlastRadius.
type BlastRadiusInput struct {
	ID            uuid.UUID
	Amount        int64
	Returned      int64
	Currency      string
	OccurredAt    time.Time
	Rail          string
	TransactionID string
}

// BuildBlastRadius computes the financial blast radius over charges (expected
// newest-first when latestOnly is true). When refundCutoff is non-zero, charges
// occurring before refundCutoff still count toward TotalBilled, MonthsBilled,
// ChargeCount, Totals, and appear in Charges, but are never marked Refundable
// or Targeted. When latestOnly is true, at most the single most recent
// refundable charge is marked Targeted; otherwise every refundable charge is
// targeted.
func BuildBlastRadius(charges []BlastRadiusInput, ccbillOneCharge bool, latestOnly bool, refundCutoff time.Time) BlastRadius {
	out := BlastRadius{
		ChargeCount:      len(charges),
		Totals:           map[string]int64{},
		RefundableTotals: map[string]int64{},
		Charges:          make([]BlastRadiusCharge, 0, len(charges)),
	}
	months := map[string]struct{}{}
	for i := range charges {
		c := charges[i]
		left := max(c.Amount-c.Returned, 0)
		withinWindow := refundCutoff.IsZero() || !c.OccurredAt.Before(refundCutoff)
		canRefund := left > 0 && withinWindow && (c.Rail != string(models.RailCCBill) || (ccbillOneCharge && c.Returned == 0))
		targeted := canRefund && (!latestOnly || out.LatestTargeted == nil)
		item := BlastRadiusCharge{
			PaymentID:        billing.PaymentID(c.ID),
			TransactionID:    c.TransactionID,
			OccurredAt:       c.OccurredAt.UTC(),
			Amount:           c.Amount,
			Returned:         c.Returned,
			RefundableAmount: left,
			Currency:         c.Currency,
			Refundable:       canRefund,
			Targeted:         targeted,
		}
		out.Charges = append(out.Charges, item)
		out.Totals[c.Currency] += c.Amount
		if out.Currency == "" && c.Currency != "" {
			out.Currency = c.Currency
		}
		if c.Currency == out.Currency {
			out.TotalBilled += c.Amount
		}
		if c.OccurredAt.Year() > 1 {
			months[c.OccurredAt.UTC().Format("2006-01")] = struct{}{}
		}
		if targeted {
			if out.LatestTargeted == nil {
				cp := item
				out.LatestTargeted = &cp
			}
			out.RefundableTotals[c.Currency] += left
			out.RefundableCount++
			if c.Currency == out.Currency {
				out.RecommendedRefundAmount += left
			}
		}
	}
	out.MonthsBilled = len(months)
	return out
}

// LoadBlastRadius queries confirmed positive rail charges for subscriptionID
// within since and strictly after optional afterAt, computing its upfront blast
// radius (including CCBill single-charge DataLink refundability).
func LoadBlastRadius(
	ctx context.Context,
	q *gen.Queries,
	merchantID, subscriptionID uuid.UUID,
	rail, railSubscriptionID string,
	since time.Time,
	afterAt *time.Time,
	latestOnly bool,
	refundCutoff time.Time,
) (BlastRadius, error) {
	rows, err := q.ListDriftRefundableCharges(ctx, gen.ListDriftRefundableChargesParams{
		MerchantID:     merchantID,
		SubscriptionID: subscriptionID,
		Since:          since.UTC(),
		AfterAt:        afterAt,
	})
	if err != nil {
		return BlastRadius{}, fmt.Errorf("load blast radius charges %s: %w", subscriptionID, err)
	}
	ccbillOne := false
	if rail == string(models.RailCCBill) && strings.TrimSpace(railSubscriptionID) != "" {
		n, err := q.CountSubscriptionCharges(ctx, gen.CountSubscriptionChargesParams{
			MerchantID:     merchantID,
			SubscriptionID: subscriptionID,
		})
		if err != nil {
			return BlastRadius{}, fmt.Errorf("count ccbill charges %s: %w", subscriptionID, err)
		}
		ccbillOne = n == 1
	}
	inputs := make([]BlastRadiusInput, len(rows))
	for i, r := range rows {
		inputs[i] = BlastRadiusInput{
			ID:            r.ID,
			Amount:        r.Amount,
			Returned:      r.Returned,
			Currency:      r.Currency,
			OccurredAt:    r.OccurredAt.UTC(),
			Rail:          models.DerefStr(r.Rail),
			TransactionID: r.TransactionID,
		}
	}
	return BuildBlastRadius(inputs, ccbillOne, latestOnly, refundCutoff), nil
}

// ProviderEndedDrift describes a locally live non-engine subscription whose
// billing.provider_schedules mirror reports canceled, absent, or paused.
type ProviderEndedDrift struct {
	SubscriptionID      uuid.UUID
	CustomerID          uuid.UUID
	ProductID           uuid.UUID
	ProductKey          string
	PSPID               uuid.UUID
	Rail                string
	CollectionPolicy    string
	RailSubscriptionID  string
	LocalStatus         string
	DunningState        string
	CancelAtPeriodEnd   bool
	CurrentPeriodEndsAt *time.Time
	HasActiveAccess     bool
	ProviderStatus      ProviderScheduleStatus
	ProviderRawStatus   string
	ProviderCanceledAt  *time.Time
	ProviderEndReason   string
	ProviderNextBillAt  *time.Time
	ProviderObservedAt  time.Time
	ObservationSource   string
}

// AutoConvergeable reports whether this provider-ended drift can auto-end the
// local subscription (confirmed provider cancellation post-EvidenceFloor).
// Paused schedules, unconfirmed absences, already-scheduled period-end
// cancellations, and pre-floor observations never auto-end locally.
func (d ProviderEndedDrift) AutoConvergeable(evidenceFloor time.Time) bool {
	if d.ProviderStatus != ProviderScheduleCanceled || d.CancelAtPeriodEnd {
		return false
	}
	if !evidenceFloor.IsZero() && d.ProviderObservedAt.Before(evidenceFloor) {
		return false
	}
	return true
}

// DiffProviderEnded lists locally live non-engine subscriptions whose mirrored
// provider_schedules row is canceled, absent, or paused, excluding already-
// scheduled period-end cancellations whose provider schedule is canceled.
func DiffProviderEnded(
	ctx context.Context,
	q *gen.Queries,
	merchantID uuid.UUID,
	pspID, customerID *uuid.UUID,
	now time.Time,
	limit int32,
) ([]ProviderEndedDrift, error) {
	if limit <= 0 {
		limit = defaultDriftScanLimit
	}
	rows, err := q.ListDriftProviderEnded(ctx, gen.ListDriftProviderEndedParams{
		Now:        now.UTC(),
		MerchantID: merchantID,
		PspID:      pspID,
		CustomerID: customerID,
		RowLimit:   limit,
	})
	if err != nil {
		return nil, fmt.Errorf("diff provider ended: %w", err)
	}
	out := make([]ProviderEndedDrift, 0, len(rows))
	for _, r := range rows {
		status := ProviderScheduleStatus(r.ProviderStatus)
		if r.CancelAtPeriodEnd && status == ProviderScheduleCanceled {
			continue
		}
		out = append(out, ProviderEndedDrift{
			SubscriptionID:      r.ID,
			CustomerID:          r.CustomerID,
			ProductID:           r.ProductID,
			ProductKey:          r.ProductKey,
			PSPID:               r.PspID,
			Rail:                r.Rail,
			CollectionPolicy:    r.CollectionPolicy,
			RailSubscriptionID:  models.DerefStr(r.RailSubscriptionID),
			LocalStatus:         r.LocalStatus,
			DunningState:        models.DerefStr(r.DunningState),
			CancelAtPeriodEnd:   r.CancelAtPeriodEnd,
			CurrentPeriodEndsAt: r.CurrentPeriodEndsAt,
			HasActiveAccess:     r.HasActiveAccess,
			ProviderStatus:      status,
			ProviderRawStatus:   models.DerefStr(r.ProviderRawStatus),
			ProviderCanceledAt:  r.ProviderCanceledAt,
			ProviderEndReason:   models.DerefStr(r.ProviderEndReason),
			ProviderNextBillAt:  r.ProviderNextBillingAt,
			ProviderObservedAt:  r.ProviderObservedAt.UTC(),
			ObservationSource:   r.ObservationSource,
		})
	}
	return out, nil
}

// ConvergeProviderEnded auto-converges confirmed post-EvidenceFloor
// provider_schedules.status = 'canceled' subscriptions locally to ended via
// ApplyDecision (never blocked by writes=readonly or destructive_armed; guarded
// by EvidenceFloor and StaleRecord). Non-auto-convergeable rows (paused,
// absent, pre-floor, or held by StaleRecord) are returned in remaining.
func ConvergeProviderEnded(
	ctx context.Context,
	database *db.DB,
	lc *subscriptions.SubscriptionLifecycleService,
	merchantID uuid.UUID,
	pspID, customerID *uuid.UUID,
	now time.Time,
	limit int32,
) (converged int, remaining []ProviderEndedDrift, err error) {
	if database == nil || lc == nil {
		return 0, nil, errors.New("converge provider ended: db and lifecycle are required")
	}
	now = now.UTC()
	rows, err := DiffProviderEnded(ctx, database.Gen(ctx), merchantID, pspID, customerID, now, limit)
	if err != nil {
		return 0, nil, err
	}
	if len(rows) == 0 {
		return 0, nil, nil
	}
	floor := EvidenceFloorFor(ctx, database, merchantID)
	repo := subscriptions.NewSubscriptionRepo(database)
	for _, d := range rows {
		if !d.AutoConvergeable(floor) {
			remaining = append(remaining, d)
			continue
		}
		sub, gerr := repo.GetByID(ctx, d.SubscriptionID)
		if gerr != nil {
			if db.IsNotFound(gerr) {
				continue
			}
			return converged, remaining, fmt.Errorf("load subscription %s for provider-ended converge: %w", d.SubscriptionID, gerr)
		}
		if !sub.Status.Live() {
			continue
		}
		endedAt, eerr := providerEndedAt(ctx, database.Gen(ctx), sub, d, now)
		if eerr != nil {
			return converged, remaining, fmt.Errorf("resolve provider-ended timestamp for %s: %w", d.SubscriptionID, eerr)
		}
		dec := Decision{
			Kind:               TransitionCancel,
			RemoteGone:         true,
			Certainty:          collection.CertaintyProviderConfirmedDead,
			EvidenceAt:         endedAt,
			ReadAt:             d.ProviderObservedAt,
			DecidedStatus:      string(sub.Status),
			DecidedPeriodEnd:   sub.CurrentPeriodEndsAt,
			Reason:             "provider_schedule_canceled",
			ProviderReason:     lifecycle.EndReason(d.ProviderEndReason),
			ProviderCanceledAt: d.ProviderCanceledAt,
		}
		if stoppedRebillingOnly(Provider(d.Rail), &RemoteSubscription{Status: SubscriptionStatusCanceled, RawStatus: d.ProviderRawStatus}) {
			dec.KeepsPaidTime = true
			dec.PaidThrough = d.ProviderNextBillAt
			dec.Reason = "provider_stopped_rebilling"
		}
		applied, aerr := ApplyDecision(ctx, database, lc, sub, dec, now)
		if aerr != nil {
			return converged, remaining, fmt.Errorf("converge provider-ended subscription %s: %w", d.SubscriptionID, aerr)
		}
		if applied && (sub.Status == models.StatusEnded || sub.CancelAtPeriodEnd) {
			converged++
		} else {
			remaining = append(remaining, d)
		}
	}
	return converged, remaining, nil
}

// providerEndedAt computes the real historical end instant when
// ConvergeProviderEnded ends a subscription whose provider schedule is already
// canceled or absent: prefer sub.CurrentPeriodEndsAt (if in the past), else
// last settled payment occurred_at + billing_interval (if in the past), else
// sub.terms_due_at (if in the past), falling back to d.ProviderObservedAt only
// when no earlier payment or period boundary exists.
func providerEndedAt(ctx context.Context, q *gen.Queries, sub *models.Subscription, d ProviderEndedDrift, now time.Time) (time.Time, error) {
	ref := d.ProviderObservedAt.UTC()
	if !now.IsZero() && now.UTC().Before(ref) {
		ref = now.UTC()
	}
	return resolveSubscriptionHistoricalEndedAt(ctx, q, sub, nil, ref)
}

// resolveSubscriptionHistoricalEndedAt resolves the historical end instant for
// a discovery-ended subscription (provider_ended or unpaid_cutoff) so ending a
// stale subscription months after its last paid period never stamps an
// artificial MRR cliff at discovery time ref.
func resolveSubscriptionHistoricalEndedAt(ctx context.Context, q *gen.Queries, sub *models.Subscription, txns []RemoteTransaction, ref time.Time) (time.Time, error) {
	ref = ref.UTC()
	clampStart := func(at time.Time) time.Time {
		if sub != nil && sub.StartedAt != nil {
			start := sub.StartedAt.UTC()
			if at.Before(start) {
				if start.Before(ref) {
					return start
				}
				return ref
			}
		}
		return at
	}
	if sub.CurrentPeriodEndsAt != nil && sub.CurrentPeriodEndsAt.UTC().Before(ref) {
		return clampStart(sub.CurrentPeriodEndsAt.UTC()), nil
	}
	var lastChargeAt *time.Time
	if at := latestCharge(txns); at != nil && !at.IsZero() {
		u := at.UTC()
		lastChargeAt = &u
	}
	pay, err := q.GetLatestChargeBySubscriptionID(ctx, gen.GetLatestChargeBySubscriptionIDParams{
		MerchantID:     sub.MerchantID,
		SubscriptionID: &sub.ID,
	})
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return time.Time{}, err
	}
	if err == nil {
		at := pay.OccurredAt.UTC()
		if lastChargeAt == nil || at.After(*lastChargeAt) {
			lastChargeAt = &at
		}
	}
	var paidBillEnd *time.Time
	bill, berr := q.GetLatestPaidBill(ctx, gen.GetLatestPaidBillParams{
		MerchantID:     sub.MerchantID,
		SubscriptionID: sub.ID,
	})
	if berr != nil && !errors.Is(berr, pgx.ErrNoRows) {
		return time.Time{}, berr
	}
	if berr == nil {
		at := bill.PeriodEndsAt.UTC()
		paidBillEnd = &at
	}
	if lastChargeAt != nil {
		intervalMonths, intervalHours, ierr := subscriptionBillingInterval(ctx, q, sub)
		if ierr != nil {
			return time.Time{}, ierr
		}
		paidEnd := addBillingInterval(*lastChargeAt, intervalMonths, intervalHours)
		if paidBillEnd != nil && paidBillEnd.After(paidEnd) {
			paidEnd = *paidBillEnd
		}
		if paidEnd.Before(ref) {
			return clampStart(paidEnd), nil
		}
		if sub.CanceledAt != nil && sub.CanceledAt.UTC().Before(ref) {
			return clampStart(sub.CanceledAt.UTC()), nil
		}
		return ref, nil
	}
	if paidBillEnd != nil {
		if paidBillEnd.Before(ref) {
			return clampStart(*paidBillEnd), nil
		}
		if sub.CanceledAt != nil && sub.CanceledAt.UTC().Before(ref) {
			return clampStart(sub.CanceledAt.UTC()), nil
		}
		return ref, nil
	}
	if sub.CanceledAt != nil && sub.CanceledAt.UTC().Before(ref) {
		return clampStart(sub.CanceledAt.UTC()), nil
	}
	var termsDueAt *time.Time
	if sub.ProviderTerms != nil {
		row, rerr := q.GetSubscriptionByID(ctx, gen.GetSubscriptionByIDParams{
			MerchantID: sub.MerchantID,
			ID:         sub.ID,
		})
		if rerr != nil && !errors.Is(rerr, pgx.ErrNoRows) {
			return time.Time{}, rerr
		}
		if rerr == nil && row.TermsDueAt != nil {
			at := row.TermsDueAt.UTC()
			termsDueAt = &at
		}
	}
	return clampStart(resolveHistoricalEndedAt(ref, nil, nil, 0, 0, termsDueAt)), nil
}

// resolveDecisionHistoricalEndedAt backdates d.EvidenceAt on discovery-ended
// cancels (provider_ended / unpaid_cutoff / externally paused NMI) after Decide
// has passed the staleness gate, so ApplyDecision stamps the last paid period
// end rather than discovery time.
func resolveDecisionHistoricalEndedAt(ctx context.Context, database *db.DB, sub *models.Subscription, d *Decision, now time.Time) error {
	if d == nil || d.Kind != TransitionCancel {
		return nil
	}
	pausedExpired := d.Certainty == collection.CertaintyProviderPaused && !d.KeepsPaidTime
	if !((d.RemoteGone && !d.KeepsPaidTime) || d.Certainty == collection.CertaintyResumeCutoff || pausedExpired) {
		return nil
	}
	ref := d.EvidenceAt
	if ref.IsZero() {
		ref = now
	}
	ref = ref.UTC()
	endedAt, err := resolveSubscriptionHistoricalEndedAt(ctx, database.Gen(ctx), sub, d.Backfill, ref)
	if err != nil {
		return err
	}
	if pausedExpired {
		clamp := func(at time.Time) time.Time {
			if sub != nil && sub.StartedAt != nil {
				start := sub.StartedAt.UTC()
				if at.Before(start) {
					if start.Before(ref) {
						return start
					}
					return ref
				}
			}
			return at
		}
		if d.PaidThrough != nil && !d.PaidThrough.After(ref) {
			pt := d.PaidThrough.UTC()
			if endedAt.Equal(ref) || (sub.CurrentPeriodEndsAt != nil && endedAt.Equal(sub.CurrentPeriodEndsAt.UTC()) && pt.After(endedAt)) {
				endedAt = clamp(pt)
			}
		} else if d.PaidThrough == nil && endedAt.Equal(ref) {
			if sub != nil && sub.StartedAt != nil && sub.StartedAt.Before(ref) {
				endedAt = sub.StartedAt.UTC()
			} else if d.StatedStart != nil && d.StatedStart.Before(ref) {
				endedAt = d.StatedStart.UTC()
			}
		}
	}
	d.EvidenceAt = endedAt
	return nil
}

func subscriptionBillingInterval(ctx context.Context, q *gen.Queries, sub *models.Subscription) (months, hours int, err error) {
	if t := sub.ProviderTerms; t != nil {
		if t.Months > 0 {
			return t.Months, 0, nil
		}
		if t.Hours > 0 {
			return 0, t.Hours, nil
		}
	}
	if sub.PriceID != uuid.Nil {
		pr, perr := q.GetPriceByID(ctx, gen.GetPriceByIDParams{MerchantID: sub.MerchantID, ID: sub.PriceID})
		if perr != nil && !errors.Is(perr, pgx.ErrNoRows) {
			return 0, 0, fmt.Errorf("load price %s for provider-ended interval: %w", sub.PriceID, perr)
		}
		if perr == nil {
			if pr.BillingIntervalMonths != nil && *pr.BillingIntervalMonths > 0 {
				return int(*pr.BillingIntervalMonths), 0, nil
			}
			if pr.BillingIntervalHours != nil && *pr.BillingIntervalHours > 0 {
				return 0, int(*pr.BillingIntervalHours), nil
			}
		}
	}
	if sub.AccessDurationHoursSnapshot != nil && *sub.AccessDurationHoursSnapshot > 0 {
		return 0, *sub.AccessDurationHoursSnapshot, nil
	}
	return 0, 0, nil
}

func resolveHistoricalEndedAt(
	ref time.Time,
	currentPeriodEndsAt *time.Time,
	lastChargeAt *time.Time,
	intervalMonths, intervalHours int,
	termsDueAt *time.Time,
) time.Time {
	ref = ref.UTC()
	if currentPeriodEndsAt != nil {
		end := currentPeriodEndsAt.UTC()
		if end.Before(ref) {
			return end
		}
	}
	if lastChargeAt != nil && !lastChargeAt.IsZero() {
		paidEnd := addBillingInterval(lastChargeAt.UTC(), intervalMonths, intervalHours)
		if paidEnd.Before(ref) {
			return paidEnd
		}
		return ref
	}
	if termsDueAt != nil && termsDueAt.UTC().Before(ref) {
		return termsDueAt.UTC()
	}
	return ref
}

func addBillingInterval(start time.Time, months, hours int) time.Time {
	switch {
	case months > 0:
		return calendarutil.AddMonths(start, months)
	case hours > 0:
		return start.Add(time.Duration(hours) * time.Hour)
	default:
		return start.Add(stillBillingFallbackCycle)
	}
}

// UnlinkedScheduleDrift describes a live mirrored provider schedule with no
// matching local subscription.
type UnlinkedScheduleDrift struct {
	PSPID              uuid.UUID
	Rail               string
	RailSubscriptionID string
	Status             ProviderScheduleStatus
	RawStatus          string
	RemoteCustomerRef  string
	RemotePlanID       string
	RemoteItemCount    *int32
	Amount             *int64
	RawAmount          string
	Currency           string
	IntervalDays       *int32
	IntervalMonths     *int32
	NextBillingAt      *time.Time
	StartedAt          *time.Time
	ObservedAt         time.Time
	ObservationSource  string
}

// DiffUnlinkedProviderSchedules lists live mirrored provider schedules
// (active/past_due) that have no matching local subscription.
func DiffUnlinkedProviderSchedules(
	ctx context.Context,
	q *gen.Queries,
	merchantID uuid.UUID,
	pspID *uuid.UUID,
	limit int32,
) ([]UnlinkedScheduleDrift, error) {
	if limit <= 0 {
		limit = defaultDriftScanLimit
	}
	rows, err := q.ListDriftUnlinkedProviderSchedules(ctx, gen.ListDriftUnlinkedProviderSchedulesParams{
		MerchantID: merchantID,
		PspID:      pspID,
		RowLimit:   limit,
	})
	if err != nil {
		return nil, fmt.Errorf("diff unlinked provider schedules: %w", err)
	}
	out := make([]UnlinkedScheduleDrift, 0, len(rows))
	for _, r := range rows {
		out = append(out, UnlinkedScheduleDrift{
			PSPID:              r.PspID,
			Rail:               r.Rail,
			RailSubscriptionID: r.RailSubscriptionID,
			Status:             ProviderScheduleStatus(r.Status),
			RawStatus:          models.DerefStr(r.RawStatus),
			RemoteCustomerRef:  models.DerefStr(r.RemoteCustomerRef),
			RemotePlanID:       models.DerefStr(r.RemotePlanID),
			RemoteItemCount:    r.RemoteItemCount,
			Amount:             r.Amount,
			RawAmount:          models.DerefStr(r.RawAmount),
			Currency:           models.DerefStr(r.Currency),
			IntervalDays:       r.IntervalDays,
			IntervalMonths:     r.IntervalMonths,
			NextBillingAt:      r.NextBillingAt,
			StartedAt:          r.StartedAt,
			ObservedAt:         r.ObservedAt.UTC(),
			ObservationSource:  r.ObservationSource,
		})
	}
	return out, nil
}

// TermsMismatchDrift describes a live subscription whose mirrored provider
// schedule is paused or disagrees on recurring amount, currency, or cadence.
type TermsMismatchDrift struct {
	SubscriptionID     uuid.UUID
	CustomerID         uuid.UUID
	ProductID          uuid.UUID
	ProductKey         string
	PSPID              uuid.UUID
	Rail               string
	RailSubscriptionID string
	LocalStatus        string
	LocalAmount        *int64
	LocalCurrency      string
	LocalCadenceHours  *int32
	LocalCadenceMonths *int32
	Provider           ProviderScheduleSnapshot
	Paused             bool
	AmountMismatch     bool
	CurrencyMismatch   bool
	CadenceMismatch    bool
}

// DiffTermsMismatch compares live non-engine subscriptions against their
// billing.provider_schedules mirror, evaluating exact currency-scaled amounts
// (including NMI currency-less raw_amount) and cadences.
func DiffTermsMismatch(
	ctx context.Context,
	q *gen.Queries,
	merchantID uuid.UUID,
	pspID, customerID *uuid.UUID,
	limit int32,
) ([]TermsMismatchDrift, error) {
	if limit <= 0 {
		limit = defaultDriftScanLimit
	}
	rows, err := q.ListDriftTermsMismatch(ctx, gen.ListDriftTermsMismatchParams{
		MerchantID: merchantID,
		PspID:      pspID,
		CustomerID: customerID,
		RowLimit:   limit,
	})
	if err != nil {
		return nil, fmt.Errorf("diff terms mismatch: %w", err)
	}
	out := make([]TermsMismatchDrift, 0, len(rows))
	for _, r := range rows {
		d, ok := evaluateTermsMismatchRow(r)
		if ok {
			out = append(out, d)
		}
	}
	return out, nil
}

func evaluateTermsMismatchRow(r gen.ListDriftTermsMismatchRow) (TermsMismatchDrift, bool) {
	localAmount := r.TermsAmount
	if localAmount == nil {
		localAmount = r.PriceAmount
	}
	localCurrency := strings.ToUpper(strings.TrimSpace(models.DerefStr(r.TermsCurrency)))
	if localCurrency == "" {
		localCurrency = strings.ToUpper(strings.TrimSpace(models.DerefStr(r.PriceCurrency)))
	}
	localHours := r.TermsCadenceHours
	if localHours == nil {
		localHours = r.PriceCadenceHours
	}
	localMonths := r.TermsCadenceMonths
	if localMonths == nil {
		localMonths = r.PriceCadenceMonths
	}

	paused := r.ProviderStatus == string(ProviderSchedulePaused)
	providerCurrency := strings.ToUpper(strings.TrimSpace(models.DerefStr(r.ProviderCurrency)))
	currencyMismatch := providerCurrency != "" && localCurrency != "" && providerCurrency != localCurrency

	amountMismatch := false
	switch {
	case r.ProviderAmount != nil && localAmount != nil:
		amountMismatch = *r.ProviderAmount != *localAmount
	case r.ProviderAmount == nil && r.ProviderRawAmount != nil && localAmount != nil && localCurrency != "":
		remoteMinor, err := moneyutil.DecimalToRailMinor(localCurrency, strings.TrimSpace(*r.ProviderRawAmount))
		localMinor, lerr := moneyutil.NativeToRailMinorExact(localCurrency, *localAmount)
		if lerr == nil && (err != nil || (remoteMinor > 0 && remoteMinor != localMinor)) {
			amountMismatch = true
		}
	}

	cadenceMismatch := false
	if r.ProviderIntervalMonths != nil && localMonths != nil && *r.ProviderIntervalMonths != *localMonths {
		cadenceMismatch = true
	}
	if r.ProviderIntervalDays != nil && localHours != nil && (*r.ProviderIntervalDays)*24 != *localHours {
		cadenceMismatch = true
	}

	if !paused && !amountMismatch && !currencyMismatch && !cadenceMismatch {
		return TermsMismatchDrift{}, false
	}

	obs := r.ProviderObservedAt.UTC()
	return TermsMismatchDrift{
		SubscriptionID:     r.ID,
		CustomerID:         r.CustomerID,
		ProductID:          r.ProductID,
		ProductKey:         r.ProductKey,
		PSPID:              r.PspID,
		Rail:               r.Rail,
		RailSubscriptionID: models.DerefStr(r.RailSubscriptionID),
		LocalStatus:        r.LocalStatus,
		LocalAmount:        localAmount,
		LocalCurrency:      localCurrency,
		LocalCadenceHours:  localHours,
		LocalCadenceMonths: localMonths,
		Provider: ProviderScheduleSnapshot{
			PSPID:              r.PspID,
			Rail:               r.Rail,
			RailSubscriptionID: models.DerefStr(r.RailSubscriptionID),
			Status:             r.ProviderStatus,
			RawStatus:          models.DerefStr(r.ProviderRawStatus),
			Amount:             r.ProviderAmount,
			RawAmount:          models.DerefStr(r.ProviderRawAmount),
			Currency:           providerCurrency,
			IntervalDays:       r.ProviderIntervalDays,
			IntervalMonths:     r.ProviderIntervalMonths,
			NextBillingAt:      r.ProviderNextBillingAt,
			ObservedAt:         &obs,
		},
		Paused:           paused,
		AmountMismatch:   amountMismatch,
		CurrencyMismatch: currencyMismatch,
		CadenceMismatch:  cadenceMismatch,
	}, true
}

// ActiveSubMissingAccessDrift describes an active non-engine local
// subscription backed by an active mirrored provider schedule whose customer
// currently holds zero live product_access for the subscription's product.
type ActiveSubMissingAccessDrift struct {
	SubscriptionID      uuid.UUID
	CustomerID          uuid.UUID
	ProductID           uuid.UUID
	ProductKey          string
	PSPID               uuid.UUID
	Rail                string
	RailSubscriptionID  string
	LocalStatus         string
	CurrentPeriodEndsAt *time.Time
	Provider            ProviderScheduleSnapshot
}

// DiffActiveSubMissingAccess lists active non-engine subscriptions backed by
// an active provider schedule whose customer has zero live product_access.
func DiffActiveSubMissingAccess(
	ctx context.Context,
	q *gen.Queries,
	merchantID uuid.UUID,
	customerID *uuid.UUID,
	now time.Time,
	limit int32,
) ([]ActiveSubMissingAccessDrift, error) {
	if limit <= 0 {
		limit = defaultDriftScanLimit
	}
	rows, err := q.ListDriftActiveSubMissingAccess(ctx, gen.ListDriftActiveSubMissingAccessParams{
		MerchantID: merchantID,
		Now:        now.UTC(),
		CustomerID: customerID,
		RowLimit:   limit,
	})
	if err != nil {
		return nil, fmt.Errorf("diff active sub missing access: %w", err)
	}
	out := make([]ActiveSubMissingAccessDrift, 0, len(rows))
	for _, r := range rows {
		obs := r.ProviderObservedAt.UTC()
		railSubID := models.DerefStr(r.RailSubscriptionID)
		out = append(out, ActiveSubMissingAccessDrift{
			SubscriptionID:      r.ID,
			CustomerID:          r.CustomerID,
			ProductID:           r.ProductID,
			ProductKey:          r.ProductKey,
			PSPID:               r.PspID,
			Rail:                r.Rail,
			RailSubscriptionID:  railSubID,
			LocalStatus:         r.LocalStatus,
			CurrentPeriodEndsAt: r.CurrentPeriodEndsAt,
			Provider: ProviderScheduleSnapshot{
				PSPID:              r.PspID,
				Rail:               r.Rail,
				RailSubscriptionID: railSubID,
				Status:             r.ProviderStatus,
				RawStatus:          models.DerefStr(r.ProviderRawStatus),
				Amount:             r.ProviderAmount,
				RawAmount:          models.DerefStr(r.ProviderRawAmount),
				Currency:           models.DerefStr(r.ProviderCurrency),
				IntervalDays:       r.ProviderIntervalDays,
				IntervalMonths:     r.ProviderIntervalMonths,
				NextBillingAt:      r.ProviderNextBillingAt,
				ObservedAt:         &obs,
				ObservationSource:  r.ProviderObservationSource,
			},
		})
	}
	return out, nil
}

// IsNonTerminalCanceled reports whether sub is locally ended with a
// non-terminal end_reason (payment lapse, 'unknown', or NULL) that can be
// refuted by confirmed subsequent provider charges or a live provider schedule
// mirror.
func IsNonTerminalCanceled(sub *models.Subscription) bool {
	if sub == nil || sub.Status != models.StatusEnded {
		return false
	}
	if sub.EndReason == nil {
		return true
	}
	return sub.EndReason.IsPaymentLapse() || *sub.EndReason == models.EndReasonUnknown
}

// CanceledEndBoundary returns the instant after which a confirmed provider
// charge refutes a non-terminal cancellation (ended_at, falling back to
// canceled_at).
func CanceledEndBoundary(sub *models.Subscription) *time.Time {
	if sub == nil {
		return nil
	}
	if sub.EndedAt != nil {
		return sub.EndedAt
	}
	return sub.CanceledAt
}

// ReviveStillBillingSubscription restores a non-terminal canceled subscription
// proven to still be billing at its provider back to active, recomputes derived
// customer access, restates MRR history, and optionally queues a provider read
// to synchronize exact schedule terms.
func ReviveStillBillingSubscription(
	ctx context.Context,
	database *db.DB,
	lc *subscriptions.SubscriptionLifecycleService,
	subID uuid.UUID,
	chargeAt time.Time,
	invoiceID *uuid.UUID,
	providerNextBilling *time.Time,
	now time.Time,
	queueRead bool,
) (bool, error) {
	if database == nil || lc == nil {
		return false, errors.New("revive still-billing subscription: db and lifecycle are required")
	}
	now = now.UTC()
	revived := false
	err := database.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		txdb := database.NewWithPgxTx(tx)
		q := txdb.Gen(ctx)
		repo := subscriptions.NewSubscriptionRepo(txdb)
		observed, err := repo.GetByID(ctx, subID)
		if err != nil {
			return fmt.Errorf("load subscription %s: %w", subID, err)
		}
		if _, err := q.LockCustomerForSpend(ctx, gen.LockCustomerForSpendParams{MerchantID: observed.MerchantID, ID: observed.CustomerID}); err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return fmt.Errorf("lock customer %s: %w", observed.CustomerID, err)
		}
		cur, err := repo.GetByIDForUpdate(ctx, subID)
		if err != nil {
			return fmt.Errorf("lock subscription %s: %w", subID, err)
		}
		if !IsNonTerminalCanceled(cur) {
			return nil
		}
		periodStart, periodEnd, err := stillBillingPeriod(ctx, q, cur, chargeAt, invoiceID, providerNextBilling)
		if err != nil {
			return err
		}
		effects, err := subscriptions.Transition(cur, lifecycle.Reinstate{PeriodStart: periodStart, PeriodEnd: periodEnd}, now)
		if err != nil {
			return fmt.Errorf("reinstate subscription %s: %w", cur.ID, err)
		}
		if _, err := lc.ApplyEffects(ctx, txdb, cur, effects, now, subscriptions.EffectOptions{}); err != nil {
			return fmt.Errorf("apply reinstate effects %s: %w", cur.ID, err)
		}
		if err := repo.UpdateAt(ctx, cur, now); err != nil {
			return fmt.Errorf("save reinstated subscription %s: %w", cur.ID, err)
		}
		if err := lc.EnsureRenewalGrace(ctx, txdb, cur); err != nil {
			return fmt.Errorf("recompute access for reinstated subscription %s: %w", cur.ID, err)
		}
		if err := mrrhistory.Restate(ctx, q, cur.MerchantID, []uuid.UUID{cur.ID}, now); err != nil {
			return fmt.Errorf("restate mrr for reinstated subscription %s: %w", cur.ID, err)
		}
		if queueRead && strings.TrimSpace(cur.RailSubscriptionID) != "" {
			if err := QueuePSPReads(ctx, txdb, cur.MerchantID, PSPReadRequested, []uuid.UUID{cur.ID}, now); err != nil && !errors.Is(err, db.ErrNoRiverProducer) {
				return fmt.Errorf("queue provider read for reinstated subscription %s: %w", cur.ID, err)
			}
		}
		if err := incidents.Applied(ctx, q, cur.MerchantID); err != nil {
			return fmt.Errorf("record revive approval: %w", err)
		}
		revived = true
		return nil
	})
	return revived, err
}

func stillBillingPeriod(
	ctx context.Context,
	q *gen.Queries,
	sub *models.Subscription,
	chargeAt time.Time,
	invoiceID *uuid.UUID,
	providerNextBilling *time.Time,
) (time.Time, time.Time, error) {
	start := chargeAt.UTC()
	if providerNextBilling != nil && providerNextBilling.After(start) {
		return start, providerNextBilling.UTC(), nil
	}
	if invoiceID != nil && *invoiceID != uuid.Nil {
		inv, err := q.GetInvoice(ctx, gen.GetInvoiceParams{MerchantID: sub.MerchantID, ID: *invoiceID})
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return time.Time{}, time.Time{}, fmt.Errorf("load invoice %s for revival: %w", *invoiceID, err)
		}
		if err == nil && inv.PeriodEndsAt != nil && inv.PeriodEndsAt.After(start) {
			end := inv.PeriodEndsAt.UTC()
			if inv.PeriodStartsAt != nil && inv.PeriodStartsAt.Before(end) {
				start = inv.PeriodStartsAt.UTC()
			}
			return start, end, nil
		}
	}
	if t := sub.ProviderTerms; t != nil {
		if t.Months > 0 {
			return start, start.AddDate(0, t.Months, 0), nil
		}
		if t.Hours > 0 {
			return start, start.Add(time.Duration(t.Hours) * time.Hour), nil
		}
	}
	if sub.PriceID != uuid.Nil {
		pr, err := q.GetPriceByID(ctx, gen.GetPriceByIDParams{MerchantID: sub.MerchantID, ID: sub.PriceID})
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return time.Time{}, time.Time{}, fmt.Errorf("load price %s for revival: %w", sub.PriceID, err)
		}
		if err == nil {
			if pr.BillingIntervalMonths != nil && *pr.BillingIntervalMonths > 0 {
				return start, start.AddDate(0, int(*pr.BillingIntervalMonths), 0), nil
			}
			if pr.BillingIntervalHours != nil && *pr.BillingIntervalHours > 0 {
				return start, start.Add(time.Duration(*pr.BillingIntervalHours) * time.Hour), nil
			}
		}
	}
	if sub.AccessDurationHoursSnapshot != nil && *sub.AccessDurationHoursSnapshot > 0 {
		return start, start.Add(time.Duration(*sub.AccessDurationHoursSnapshot) * time.Hour), nil
	}
	return start, start.Add(stillBillingFallbackCycle), nil
}

// ReviveDriftSubscription executes an operator-approved Match-PSP revival
// (adopt_or_revive) for a locally ended subscription whose provider schedule
// was just verified live at its PSP. Unlike ReviveStillBillingSubscription,
// this reinstates any locally ended subscription (including user/merchant
// cancels), updates billing.provider_schedules from remote, recomputes derived
// customer access via RecomputeCustomerAccessAt, restates MRR, and records
// incident approval atomically in the same transaction.
func ReviveDriftSubscription(
	ctx context.Context,
	database *db.DB,
	lc *subscriptions.SubscriptionLifecycleService,
	subID uuid.UUID,
	chargeAt time.Time,
	invoiceID *uuid.UUID,
	remote *RemoteSubscription,
	now time.Time,
) (bool, error) {
	if database == nil || lc == nil {
		return false, errors.New("revive drift subscription: db and lifecycle are required")
	}
	now = now.UTC()
	var providerNextBilling *time.Time
	if remote != nil && remote.NextBillingAt != nil {
		t := remote.NextBillingAt.UTC()
		providerNextBilling = &t
	}
	revived := false
	err := database.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		txdb := database.NewWithPgxTx(tx)
		q := txdb.Gen(ctx)
		repo := subscriptions.NewSubscriptionRepo(txdb)
		observed, err := repo.GetByID(ctx, subID)
		if err != nil {
			return fmt.Errorf("load subscription %s: %w", subID, err)
		}
		if _, err := q.LockCustomerForSpend(ctx, gen.LockCustomerForSpendParams{MerchantID: observed.MerchantID, ID: observed.CustomerID}); err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return fmt.Errorf("lock customer %s: %w", observed.CustomerID, err)
		}
		cur, err := repo.GetByIDForUpdate(ctx, subID)
		if err != nil {
			return fmt.Errorf("lock subscription %s: %w", subID, err)
		}
		if cur.Status.Live() {
			return nil
		}
		anchor := chargeAt
		if anchor.IsZero() && remote != nil && remote.LastBilledAt != nil {
			anchor = remote.LastBilledAt.UTC()
		}
		if anchor.IsZero() {
			anchor = now
		}
		periodStart, periodEnd, err := stillBillingPeriod(ctx, q, cur, anchor, invoiceID, providerNextBilling)
		if err != nil {
			return err
		}
		effects, err := subscriptions.Transition(cur, lifecycle.Reinstate{PeriodStart: periodStart, PeriodEnd: periodEnd}, now)
		if err != nil {
			return fmt.Errorf("reinstate subscription %s: %w", cur.ID, err)
		}
		if _, err := lc.ApplyEffects(ctx, txdb, cur, effects, now, subscriptions.EffectOptions{}); err != nil {
			return fmt.Errorf("apply reinstate effects %s: %w", cur.ID, err)
		}
		cur.ProviderReadAt = &now
		if err := repo.UpdateAt(ctx, cur, now); err != nil {
			return fmt.Errorf("save reinstated subscription %s: %w", cur.ID, err)
		}
		if remote != nil && strings.TrimSpace(cur.RailSubscriptionID) != "" {
			if err := MirrorProviderSchedule(ctx, q, cur.MerchantID, cur.PspID, Provider(cur.Rail), *remote, now, ObservationSourceProbe, nil); err != nil {
				return fmt.Errorf("mirror revived schedule %s: %w", cur.ID, err)
			}
		}
		if err := entitlements.NewEntitlementService(txdb).RecomputeCustomerAccessAt(ctx, cur.CustomerID, now); err != nil {
			return fmt.Errorf("recompute access for revived subscription %s: %w", cur.ID, err)
		}
		if err := mrrhistory.Restate(ctx, q, cur.MerchantID, []uuid.UUID{cur.ID}, now); err != nil {
			return fmt.Errorf("restate mrr for revived subscription %s: %w", cur.ID, err)
		}
		if strings.TrimSpace(cur.RailSubscriptionID) != "" {
			if err := QueuePSPReads(ctx, txdb, cur.MerchantID, PSPReadRequested, []uuid.UUID{cur.ID}, now); err != nil && !errors.Is(err, db.ErrNoRiverProducer) {
				return fmt.Errorf("queue provider read for revived subscription %s: %w", cur.ID, err)
			}
		}
		if err := incidents.Applied(ctx, q, cur.MerchantID); err != nil {
			return fmt.Errorf("record revive approval: %w", err)
		}
		revived = true
		return nil
	})
	return revived, err
}
