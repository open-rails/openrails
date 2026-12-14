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
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/modules/entitlements"
	"github.com/open-rails/openrails/internal/modules/mrrhistory"
	"github.com/open-rails/openrails/internal/modules/subscriptions"
	"github.com/open-rails/openrails/internal/shared/moneyutil"
	"github.com/open-rails/openrails/internal/subscriptionderive"
	"github.com/open-rails/openrails/internal/subscriptionlog"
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
	policy entitlements.DunningAccessPolicy,
	limit int32,
) ([]ProviderEndedDrift, error) {
	if limit <= 0 {
		limit = defaultDriftScanLimit
	}
	rows, err := q.ListDriftProviderEnded(ctx, gen.ListDriftProviderEndedParams{
		Now:                  now.UTC(),
		MerchantID:           merchantID,
		PspID:                pspID,
		CustomerID:           customerID,
		SuspendDuringDunning: policy.SuspendDuringDunning,
		SuspendWhenHeld:      policy.SuspendWhenHeld,
		RowLimit:             limit,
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
			DunningState:        r.DunningState,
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
// ReprojectAndSync (never blocked by writes=readonly or destructive_armed;
// guarded by EvidenceFloor and PSP staleness). Non-auto-convergeable rows
// (paused, absent, pre-floor, or held by PSP staleness) are returned in
// remaining.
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
	mctx := merchant.WithID(ctx, billing.MerchantID(merchantID))
	policy, err := entitlements.LoadDunningAccessPolicy(mctx, database)
	if err != nil {
		return 0, nil, err
	}
	rows, err := DiffProviderEnded(ctx, database.Gen(ctx), merchantID, pspID, customerID, now, policy, limit)
	if err != nil {
		return 0, nil, err
	}
	if len(rows) == 0 {
		return 0, nil, nil
	}
	floor := EvidenceFloorFor(ctx, database, merchantID)
	for _, d := range rows {
		if !d.AutoConvergeable(floor) {
			remaining = append(remaining, d)
			continue
		}
		out, aerr := lc.ReprojectAndSync(mctx, database, d.SubscriptionID, now, subscriptions.ReprojectOptions{
			CheckAccess: true,
		})
		if errors.Is(aerr, subscriptions.ErrSubscriptionNotFound) {
			continue
		}
		if aerr != nil {
			return converged, remaining, fmt.Errorf("converge provider-ended subscription %s: %w", d.SubscriptionID, aerr)
		}
		if out.After != nil && (out.After.Status == models.StatusEnded || out.After.CancelAtPeriodEnd) {
			converged++
		} else {
			remaining = append(remaining, d)
		}
	}
	return converged, remaining, nil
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
		if cur.CurrentPeriodEndsAt != nil && cur.CurrentPeriodEndsAt.UTC().After(periodEnd) {
			periodEnd = cur.CurrentPeriodEndsAt.UTC()
		}
		by := subscriptionlog.By(ctx, "reinstate")
		factAt, err := nextReinstateFactTime(ctx, q, cur.MerchantID, cur.ID, now)
		if err != nil {
			return fmt.Errorf("reinstate fact time %s: %w", cur.ID, err)
		}
		if err := subscriptionlog.AppendFact(ctx, q, subscriptionlog.FactParams{
			MerchantID:     cur.MerchantID,
			SubscriptionID: cur.ID,
			FactType:       subscriptionlog.FactReinstateRequested,
			EffectiveAt:    factAt,
			ObservedAt:     now,
			DedupeKey:      "revive_still_billing:" + cur.ID.String() + ":" + periodStart.UTC().Format(time.RFC3339Nano) + ":" + periodEnd.UTC().Format(time.RFC3339Nano),
			Source:         subscriptionlog.NormalizeFactSource(by.Origin, "system"),
			Actor:          by.Actor,
			Executor:       by.Executor,
			OperationID:    by.OperationID,
			Payload: map[string]any{
				"period_start": periodStart.UTC(),
				"period_end":   periodEnd.UTC(),
			},
		}); err != nil {
			return fmt.Errorf("append reinstate fact %s: %w", cur.ID, err)
		}
		reprojectNow := now
		if factAt.After(reprojectNow) {
			reprojectNow = factAt
		}
		if _, err := lc.ReprojectAndSync(ctx, txdb, cur.ID, reprojectNow, subscriptions.ReprojectOptions{
			Attribution: &by,
		}); err != nil {
			return fmt.Errorf("reproject reinstated subscription %s: %w", cur.ID, err)
		}
		if err := mrrhistory.RebuildSubscriptionsMRR(ctx, q, cur.MerchantID, []uuid.UUID{cur.ID}, now); err != nil {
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
		if cur.CurrentPeriodEndsAt != nil && cur.CurrentPeriodEndsAt.UTC().After(periodEnd) {
			periodEnd = cur.CurrentPeriodEndsAt.UTC()
		}
		if remote != nil && strings.TrimSpace(cur.RailSubscriptionID) != "" {
			if err := MirrorProviderSchedule(ctx, q, cur.MerchantID, cur.PspID, Provider(cur.Rail), *remote, now, ObservationSourceProbe, nil); err != nil {
				return fmt.Errorf("mirror revived schedule %s: %w", cur.ID, err)
			}
		}
		by := subscriptionlog.By(ctx, "reinstate")
		factAt, err := nextReinstateFactTime(ctx, q, cur.MerchantID, cur.ID, now)
		if err != nil {
			return fmt.Errorf("reinstate fact time %s: %w", cur.ID, err)
		}
		if err := subscriptionlog.AppendFact(ctx, q, subscriptionlog.FactParams{
			MerchantID:     cur.MerchantID,
			SubscriptionID: cur.ID,
			FactType:       subscriptionlog.FactReinstateRequested,
			EffectiveAt:    factAt,
			ObservedAt:     now,
			DedupeKey:      "revive_drift:" + cur.ID.String() + ":" + periodStart.UTC().Format(time.RFC3339Nano) + ":" + periodEnd.UTC().Format(time.RFC3339Nano),
			Source:         subscriptionlog.NormalizeFactSource(by.Origin, "admin"),
			Actor:          by.Actor,
			Executor:       by.Executor,
			OperationID:    by.OperationID,
			Payload: map[string]any{
				"period_start": periodStart.UTC(),
				"period_end":   periodEnd.UTC(),
			},
		}); err != nil {
			return fmt.Errorf("append reinstate fact %s: %w", cur.ID, err)
		}
		reprojectNow := now
		if factAt.After(reprojectNow) {
			reprojectNow = factAt
		}
		if _, err := lc.ReprojectAndSync(ctx, txdb, cur.ID, reprojectNow, subscriptions.ReprojectOptions{
			Attribution:    &by,
			ProviderRead:   &subscriptionderive.ProviderReadPayload{ReadAt: now},
			IgnorePSPStale: true,
		}); err != nil {
			return fmt.Errorf("reproject revived subscription %s: %w", cur.ID, err)
		}
		if err := mrrhistory.RebuildSubscriptionsMRR(ctx, q, cur.MerchantID, []uuid.UUID{cur.ID}, now); err != nil {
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

func nextReinstateFactTime(ctx context.Context, q *gen.Queries, merchantID, subID uuid.UUID, at time.Time) (time.Time, error) {
	eff := at.UTC().Truncate(time.Microsecond)
	rows, err := q.ListSubscriptionFactsBySubscriptionIDs(ctx, gen.ListSubscriptionFactsBySubscriptionIDsParams{
		MerchantID:      merchantID,
		SubscriptionIds: []uuid.UUID{subID},
	})
	if err != nil {
		return time.Time{}, err
	}
	for i := range rows {
		if rows[i].FactType == subscriptionlog.FactProviderTermsObserved {
			continue
		}
		existingAt := rows[i].EffectiveAt.UTC().Truncate(time.Microsecond)
		if !existingAt.Before(eff) {
			eff = existingAt.Add(time.Microsecond)
		}
	}
	return eff, nil
}
