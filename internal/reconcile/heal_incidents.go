package reconcile

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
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
	"github.com/open-rails/openrails/internal/modules/invoices/observed"
	"github.com/open-rails/openrails/internal/reconcile/recommend"
)

const healIncidentsPage = 200

// HealStaleIncidents runs the bounded, idempotent self-healing passes for
// pre-existing stale incidents across merchants:
//   - pull.charge.after_cancel rows that no longer qualify (dirty legacy
//     canceled_at < started_at, >180d refund window, already refunded, or
//     subscription no longer terminally canceled) resolve cleanly, while
//     qualifying rows missing enriched evidence or plain-English action copy
//     are updated in place.
//   - pull.bill.unresolved rows whose subscription already holds no live
//     provider schedule (paused or held RemoteGone cancel) resolve cleanly.
func HealStaleIncidents(ctx context.Context, d *db.DB, now time.Time) error {
	return errors.Join(
		HealChargeAfterCancelIncidents(ctx, d, now),
		HealUnresolvedBillIncidents(ctx, d),
	)
}

// HealChargeAfterCancelIncidents re-evaluates open pull.charge.after_cancel
// incidents across merchants, resolving those that no longer qualify and
// enriching qualifying incidents missing full evidence or plain-English copy.
func HealChargeAfterCancelIncidents(ctx context.Context, d *db.DB, now time.Time) error {
	now = now.UTC()
	var errs []error
	after := uuid.Nil
	for {
		page, err := d.GenDirectory().ListOpenChargeAfterCancelIncidents(ctx, gen.ListOpenChargeAfterCancelIncidentsParams{
			AfterID:  after,
			RowLimit: healIncidentsPage,
		})
		if err != nil {
			return errors.Join(append(errs, fmt.Errorf("list open charge-after-cancel incidents: %w", err))...)
		}
		if len(page) == 0 {
			return errors.Join(errs...)
		}
		byMerchant := map[uuid.UUID][]gen.BillingIncident{}
		var order []uuid.UUID
		for _, row := range page {
			if row.MerchantID == nil {
				continue
			}
			mid := *row.MerchantID
			if _, seen := byMerchant[mid]; !seen {
				order = append(order, mid)
			}
			byMerchant[mid] = append(byMerchant[mid], row)
		}
		for _, mid := range order {
			rows := byMerchant[mid]
			err := d.RunInMerchantConn(merchant.WithID(ctx, billing.MerchantID(mid)), func(ctx context.Context) error {
				return healMerchantChargeAfterCancel(ctx, d.Gen(ctx), mid, rows, now)
			})
			if err != nil {
				errs = append(errs, fmt.Errorf("merchant %s heal pull.charge.after_cancel: %w", mid, err))
			}
		}
		if len(page) < healIncidentsPage {
			return errors.Join(errs...)
		}
		after = page[len(page)-1].ID
	}
}

func healMerchantChargeAfterCancel(ctx context.Context, q *gen.Queries, mid uuid.UUID, rows []gen.BillingIncident, now time.Time) error {
	var errs []error
	for _, inc := range rows {
		if err := healOneChargeAfterCancel(ctx, q, mid, inc, now); err != nil {
			errs = append(errs, fmt.Errorf("incident %s: %w", inc.ID, err))
		}
	}
	return errors.Join(errs...)
}

func healOneChargeAfterCancel(ctx context.Context, q *gen.Queries, mid uuid.UUID, inc gen.BillingIncident, now time.Time) error {
	ev := decodeEvidenceMap(inc.Evidence)
	paymentID, ok := extractChargeAfterCancelPaymentID(inc.Subject, ev)
	if !ok {
		return nil
	}
	pay, err := q.GetPaymentByID(ctx, gen.GetPaymentByIDParams{MerchantID: mid, ID: paymentID})
	if errors.Is(err, pgx.ErrNoRows) {
		return closeStaleIncident(ctx, q, mid, inc.ID, "payment no longer exists")
	}
	if err != nil {
		return fmt.Errorf("load payment %s: %w", paymentID, err)
	}
	if pay.Amount <= 0 || pay.ReversalKind != nil || pay.RefundedPaymentID != nil {
		return closeStaleIncident(ctx, q, mid, inc.ID, "payment is not a positive charge")
	}
	refunds, err := q.ListRefundRowsForTotal(ctx, gen.ListRefundRowsForTotalParams{MerchantID: mid, RefundedPaymentID: &pay.ID})
	if err != nil {
		return fmt.Errorf("sum refunds for payment %s: %w", pay.ID, err)
	}
	var refunded int64
	for _, r := range refunds {
		if models.DerefStr(r.Status) == "succeeded" {
			refunded += -r.Amount
		}
	}
	if refunded >= pay.Amount {
		return closeStaleIncident(ctx, q, mid, inc.ID, "charge already refunded")
	}
	if !incidents.WithinRefundWindow(pay.OccurredAt, now) {
		return closeStaleIncident(ctx, q, mid, inc.ID, "charge outside 180-day refund window")
	}
	subID, ok := extractChargeAfterCancelSubscriptionID(pay.SubscriptionID, ev)
	if !ok {
		return nil
	}
	sub, err := q.GetSubscriptionByID(ctx, gen.GetSubscriptionByIDParams{MerchantID: mid, ID: subID})
	if errors.Is(err, pgx.ErrNoRows) {
		return closeStaleIncident(ctx, q, mid, inc.ID, "subscription no longer exists")
	}
	if err != nil {
		return fmt.Errorf("load subscription %s: %w", subID, err)
	}
	canceled, qualifies := qualifiesChargeAfterCancel(sub, pay.OccurredAt, now)
	if !qualifies {
		return closeStaleIncident(ctx, q, mid, inc.ID, "charge no longer qualifies as after cancellation")
	}
	if !chargeAfterCancelNeedsEnrich(ev, inc.Action, sub) {
		return nil
	}
	enriched, action, err := buildChargeAfterCancelEnrichment(ev, sub, pay, canceled)
	if err != nil {
		return fmt.Errorf("marshal enriched evidence: %w", err)
	}
	_, err = incidents.Raise(ctx, q, incidents.Incident{
		Merchant: mid,
		PSP:      inc.PspID,
		Type:     incidents.PullChargeAfterCancel,
		Subject:  inc.Subject,
		Severity: incidents.Severity(inc.Severity),
		Action:   action,
		Evidence: enriched,
	})
	return err
}

func qualifiesChargeAfterCancel(sub gen.BillingSubscription, chargedAt, now time.Time) (*time.Time, bool) {
	if !incidents.WithinRefundWindow(chargedAt, now) {
		return nil, false
	}
	canceledStatus := sub.Status == string(models.StatusEnded)
	if !canceledStatus && !sub.CancelAtPeriodEnd {
		return nil, false
	}
	ct := models.CancelType(models.DerefStr(sub.CancelType))
	if !ct.Terminal() && ct != models.CancelTypeUpgrade {
		return nil, false
	}
	canceled := incidents.EffectiveCancelAt(canceledStatus, sub.StartedAt, sub.CanceledAt, sub.EndedAt)
	if canceled == nil || !chargedAt.After(*canceled) {
		return nil, false
	}
	return canceled, true
}

func chargeAfterCancelNeedsEnrich(ev map[string]any, action *string, sub gen.BillingSubscription) bool {
	if action == nil || strings.TrimSpace(*action) == "" {
		return true
	}
	for _, key := range []string{"customer_id", "amount", "currency", "charged_at"} {
		if evidenceString(ev, key) == "" {
			return true
		}
	}
	if incidents.ValidCanceledAt(sub.StartedAt, sub.CanceledAt) == nil && evidenceString(ev, "canceled_at") != "" {
		return true
	}
	offers, ok := recommend.FromEvidence(ev)
	if !ok {
		return true
	}
	params, ok := offers.Params(recommend.ActionRefundCharge)
	if !ok {
		return true
	}
	if id, _ := params["refund_payment_id"].(string); strings.TrimSpace(id) == "" {
		return true
	}
	return false
}

func buildChargeAfterCancelEnrichment(ev map[string]any, sub gen.BillingSubscription, pay gen.BillingPayment, canceled *time.Time) ([]byte, string, error) {
	cancelType := models.DerefStr(sub.CancelType)
	offers := recommend.RefundChargeOffer(billing.PaymentID(pay.ID), 0, billing.RefundChargedAfterCancel)
	if existing, ok := recommend.FromEvidence(ev); ok {
		if params, has := existing.Params(recommend.ActionRefundCharge); has {
			if id, _ := params["refund_payment_id"].(string); strings.TrimSpace(id) != "" {
				offers = existing
			}
		}
	}
	blast := BuildBlastRadius([]BlastRadiusInput{{
		ID:            pay.ID,
		Amount:        pay.Amount,
		Currency:      pay.Currency,
		OccurredAt:    pay.OccurredAt.UTC(),
		Rail:          models.DerefStr(pay.Rail),
		TransactionID: pay.TransactionID,
	}}, models.DerefStr(pay.Rail) == string(models.RailCCBill), false, time.Time{})
	out := map[string]any{
		"customer_id":     billing.CustomerID(pay.CustomerID).String(),
		"subscription_id": billing.SubscriptionID(sub.ID).String(),
		"payment_id":      billing.PaymentID(pay.ID).String(),
		"amount":          strconv.FormatInt(pay.Amount, 10),
		"currency":        pay.Currency,
		"charged_at":      pay.OccurredAt.UTC().Format(time.RFC3339),
		"cancel_type":     cancelType,
		"blast_radius":    blast.EvidenceMap(),
	}
	offers.Apply(out)
	if pay.InvoiceID != nil {
		out["invoice_id"] = billing.InvoiceID(*pay.InvoiceID).String()
	}
	if validCanceled := incidents.ValidCanceledAt(sub.StartedAt, sub.CanceledAt); validCanceled != nil {
		out["canceled_at"] = validCanceled.UTC().Format(time.RFC3339)
	}
	if sub.EndedAt != nil {
		out["ended_at"] = sub.EndedAt.UTC().Format(time.RFC3339)
	}
	if sub.RailSubscriptionID != nil && *sub.RailSubscriptionID != "" {
		out["rail_subscription_id"] = *sub.RailSubscriptionID
	}
	if pay.TransactionID != "" {
		out["transaction_id"] = pay.TransactionID
	}
	scheduleActive := evidenceBool(ev, "schedule_active")
	if scheduleActive == nil && sub.DeletionScheduledAt != nil {
		active := true
		scheduleActive = &active
	}
	if scheduleActive != nil {
		out["schedule_active"] = *scheduleActive
	}
	b, err := json.Marshal(out)
	if err != nil {
		return nil, "", err
	}
	action := incidents.ChargeAfterCancelAction(pay.Amount, pay.Currency, pay.OccurredAt, canceled, cancelType, scheduleActive)
	return b, action, nil
}

// HealUnresolvedBillIncidents resolves open pull.bill.unresolved incidents
// whose error reports an unproven schedule version when their subscription
// holds no live provider schedule (paused or held RemoteGone cancel).
func HealUnresolvedBillIncidents(ctx context.Context, d *db.DB) error {
	var errs []error
	after := uuid.Nil
	for {
		page, err := d.GenDirectory().ListOpenUnprovenBillIncidents(ctx, gen.ListOpenUnprovenBillIncidentsParams{
			ErrorText: observed.ReasonScheduleVersionUnproven,
			AfterID:   after,
			RowLimit:  healIncidentsPage,
		})
		if err != nil {
			return errors.Join(append(errs, fmt.Errorf("list open unproven bill incidents: %w", err))...)
		}
		if len(page) == 0 {
			return errors.Join(errs...)
		}
		byMerchant := map[uuid.UUID][]gen.ListOpenUnprovenBillIncidentsRow{}
		var order []uuid.UUID
		for _, row := range page {
			if _, seen := byMerchant[row.MerchantID]; !seen {
				order = append(order, row.MerchantID)
			}
			byMerchant[row.MerchantID] = append(byMerchant[row.MerchantID], row)
		}
		for _, mid := range order {
			rows := byMerchant[mid]
			err := d.RunInMerchantConn(merchant.WithID(ctx, billing.MerchantID(mid)), func(ctx context.Context) error {
				return healMerchantUnresolvedBills(ctx, d.Gen(ctx), mid, rows)
			})
			if err != nil {
				errs = append(errs, fmt.Errorf("merchant %s heal pull.bill.unresolved: %w", mid, err))
			}
		}
		if len(page) < healIncidentsPage {
			return errors.Join(errs...)
		}
		after = page[len(page)-1].ID
	}
}

func healMerchantUnresolvedBills(ctx context.Context, q *gen.Queries, mid uuid.UUID, rows []gen.ListOpenUnprovenBillIncidentsRow) error {
	var errs []error
	noLiveCache := make(map[uuid.UUID]bool, len(rows))
	for _, inc := range rows {
		ev := decodeEvidenceMap(inc.Evidence)
		subID, ok := parseTypedOrUUID(evidenceString(ev, "subscription_id"), func(s string) (uuid.UUID, error) {
			id, err := billing.ParseSubscriptionID(s)
			return id.UUID(), err
		})
		if !ok {
			continue
		}
		noLive, cached := noLiveCache[subID]
		if !cached {
			var err error
			noLive, err = q.HasNoLiveProviderSchedule(ctx, gen.HasNoLiveProviderScheduleParams{
				MerchantID:     mid,
				SubscriptionID: subID,
				PausedReason:   observed.ReasonSchedulePaused,
			})
			if err != nil {
				errs = append(errs, fmt.Errorf("check live schedule %s: %w", subID, err))
				continue
			}
			noLiveCache[subID] = noLive
		}
		if !noLive {
			continue
		}
		if err := closeStaleIncident(ctx, q, mid, inc.ID, "subscription has no live provider schedule"); err != nil {
			errs = append(errs, fmt.Errorf("resolve incident %s: %w", inc.ID, err))
		}
	}
	return errors.Join(errs...)
}

func closeStaleIncident(ctx context.Context, q *gen.Queries, mid, id uuid.UUID, reason string) error {
	_, err := incidents.Close(ctx, q, mid, id, incidents.StateResolved, "", reason)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	return err
}

func decodeEvidenceMap(raw []byte) map[string]any {
	if len(raw) == 0 {
		return nil
	}
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil {
		return nil
	}
	return m
}

func evidenceSources(ev map[string]any) []map[string]any {
	if len(ev) == 0 {
		return nil
	}
	sources := []map[string]any{ev}
	if local, ok := ev["local"].(map[string]any); ok {
		sources = append(sources, local)
	}
	if remote, ok := ev["remote"].(map[string]any); ok {
		sources = append(sources, remote)
	}
	return sources
}

func evidenceString(ev map[string]any, key string) string {
	for _, src := range evidenceSources(ev) {
		if v, ok := src[key].(string); ok && strings.TrimSpace(v) != "" {
			return strings.TrimSpace(v)
		}
	}
	return ""
}

func evidenceBool(ev map[string]any, key string) *bool {
	for _, src := range evidenceSources(ev) {
		if v, ok := src[key].(bool); ok {
			b := v
			return &b
		}
	}
	return nil
}

func parseTypedOrUUID(raw string, parseTyped func(string) (uuid.UUID, error)) (uuid.UUID, bool) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return uuid.Nil, false
	}
	if id, err := parseTyped(raw); err == nil && id != uuid.Nil {
		return id, true
	}
	if id, err := uuid.Parse(raw); err == nil && id != uuid.Nil {
		return id, true
	}
	return uuid.Nil, false
}

func extractChargeAfterCancelPaymentID(subject string, ev map[string]any) (uuid.UUID, bool) {
	if raw, ok := strings.CutPrefix(strings.TrimSpace(subject), "payment:"); ok {
		if id, ok := parseTypedOrUUID(raw, func(s string) (uuid.UUID, error) {
			id, err := billing.ParsePaymentID(s)
			return id.UUID(), err
		}); ok {
			return id, true
		}
	}
	return parseTypedOrUUID(evidenceString(ev, "payment_id"), func(s string) (uuid.UUID, error) {
		id, err := billing.ParsePaymentID(s)
		return id.UUID(), err
	})
}

func extractChargeAfterCancelSubscriptionID(paymentSubID *uuid.UUID, ev map[string]any) (uuid.UUID, bool) {
	if paymentSubID != nil && *paymentSubID != uuid.Nil {
		return *paymentSubID, true
	}
	return parseTypedOrUUID(evidenceString(ev, "subscription_id"), func(s string) (uuid.UUID, error) {
		id, err := billing.ParseSubscriptionID(s)
		return id.UUID(), err
	})
}
