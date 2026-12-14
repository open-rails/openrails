package incidentactions

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/api"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/destructive"
	"github.com/open-rails/openrails/internal/incidents"
	"github.com/open-rails/openrails/internal/intents"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/modules/invoices/observed"
	"github.com/open-rails/openrails/internal/modules/mrrhistory"
	"github.com/open-rails/openrails/internal/modules/subscriptions"
	"github.com/open-rails/openrails/internal/reconcile"
	"github.com/open-rails/openrails/internal/shared/moneyutil"
	"github.com/open-rails/openrails/internal/subscriptionderive"
	"github.com/open-rails/openrails/internal/subscriptionlog"
)

// adoptOrRevive implements the Match-PSP operator action across the 4 drift
// classes that offer it:
//   - drift.still_billing_canceled: revives a locally ended subscription back
//     to active after verifying its PSP schedule is live, recomputes access
//     via RecomputeCustomerAccess, and restates MRR.
//   - drift.unlinked_schedule: adopts a live unlinked provider schedule into
//     billing.subscriptions when customer and price mappings are resolved, and
//     recomputes access.
//   - drift.provider_ended: ends the local subscription (end_reason =
//     'provider_ended') after verifying the PSP schedule is no longer billing,
//     recomputes access, and restates MRR.
//   - drift.terms_mismatch: accepts the live PSP schedule's recurring terms as
//     a new accepted terms version and restates MRR.
func (s *Service) adoptOrRevive(ctx context.Context, row gen.BillingIncident, item gen.BillingIncidentItem, params map[string]any, reason string) (itemWork, error) {
	switch row.Type {
	case incidents.DriftStillBillingCanceled:
		return s.adoptReviveStillBilling(ctx, row, item, params)
	case incidents.DriftUnlinkedSchedule:
		return s.adoptUnlinkedSchedule(ctx, row, item, params)
	case incidents.DriftProviderEnded:
		return s.adoptProviderEnded(ctx, row, item, params)
	case incidents.DriftTermsMismatch:
		return s.adoptTermsMismatch(ctx, row, item, params)
	default:
		return nil, api.Coded(billing.CodeIncidentNotActionable, "adopt_or_revive is not supported for "+row.Type)
	}
}

func (s *Service) probeScheduleForAction(ctx context.Context, mid billing.MerchantID, pspID, localSubID uuid.UUID, railSubID string) (*reconcile.RemoteSubscription, reconcile.Provider, error) {
	remote, provider, err := s.rt.PullClients().ProbeSchedule(ctx, mid, pspID, localSubID, railSubID)
	switch {
	case errors.Is(err, reconcile.ErrUnreadable):
		return nil, provider, paramErrorf("its PSP cannot be read back: verify schedule %s at the provider first", railSubID)
	case errors.Is(err, reconcile.ErrNoStatus):
		return nil, provider, paramErrorf("its provider states no status for schedule %s: verify it there first", railSubID)
	case err != nil:
		return nil, provider, fmt.Errorf("re-read schedule %s at its provider: %w", railSubID, err)
	}
	return remote, provider, nil
}

func remoteScheduleLive(r *reconcile.RemoteSubscription) bool {
	if r == nil || r.Paused {
		return false
	}
	return r.Status == reconcile.SubscriptionStatusActive || r.Status == reconcile.SubscriptionStatusPastDue
}

func resolveItemPSP(row gen.BillingIncident, params map[string]any) (uuid.UUID, error) {
	if id, ok, err := paramOptionalTypedID(params, "psp_id", billing.ParsePSPID); err != nil {
		return uuid.Nil, err
	} else if ok {
		return id.UUID(), nil
	}
	if row.PspID != nil && *row.PspID != uuid.Nil {
		return *row.PspID, nil
	}
	return uuid.Nil, paramErrorf("recommendation param \"psp_id\" is required")
}

func resolveItemRailSubID(item gen.BillingIncidentItem, params map[string]any) (string, error) {
	if id := paramString(params, "rail_subscription_id"); id != "" {
		return id, nil
	}
	if key := strings.TrimSpace(item.Key); key != "" && !strings.Contains(key, ":") {
		return key, nil
	}
	return "", paramErrorf("recommendation param \"rail_subscription_id\" is required")
}

// adoptReviveStillBilling handles adopt_or_revive on drift.still_billing_canceled.
func (s *Service) adoptReviveStillBilling(ctx context.Context, _ gen.BillingIncident, item gen.BillingIncidentItem, params map[string]any) (itemWork, error) {
	mid, err := merchant.Require(ctx)
	if err != nil {
		return nil, err
	}
	subID, err := itemSubscription(item, params)
	if err != nil {
		return nil, err
	}
	sub, err := s.rt.SubscriptionRepo.GetByID(ctx, subID)
	if err != nil {
		return nil, paramErrorf("subscription %s not found", billing.SubscriptionID(subID))
	}
	if sub.Status.Live() {
		return nil, factsMovedf("subscription %s is already live", billing.SubscriptionID(subID))
	}
	if strings.TrimSpace(sub.RailSubscriptionID) == "" {
		return nil, paramErrorf("subscription %s names no provider schedule", billing.SubscriptionID(subID))
	}
	if err := stopPending(ctx, s.rt.DB.Gen(ctx), sub); err != nil {
		return nil, err
	}
	remote, _, err := s.probeScheduleForAction(ctx, mid, sub.PspID, sub.ID, sub.RailSubscriptionID)
	if err != nil {
		return nil, err
	}
	if !remoteScheduleLive(remote) {
		return nil, factsMovedf("the provider no longer bills schedule %s", sub.RailSubscriptionID)
	}

	var chargeAt time.Time
	var invoiceID *uuid.UUID
	if end := reconcile.CanceledEndBoundary(sub); end != nil {
		latest, lerr := s.rt.DB.Gen(ctx).GetLatestDriftStillBillingCharge(ctx, gen.GetLatestDriftStillBillingChargeParams{
			MerchantID:     mid.UUID(),
			SubscriptionID: sub.ID,
			AfterAt:        end.UTC(),
			Since:          s.now().UTC().Add(-reconcile.StillBillingActiveWindow),
		})
		if lerr == nil {
			chargeAt = latest.OccurredAt
			invoiceID = latest.InvoiceID
		} else if !errors.Is(lerr, pgx.ErrNoRows) {
			return nil, fmt.Errorf("read latest charge of %s: %w", billing.SubscriptionID(subID), lerr)
		}
	}

	return func(workCtx context.Context) (actionDone, error) {
		lc := subscriptions.NewSubscriptionLifecycleService(s.rt.DB, nil, nil, nil, nil, s.rt.Clock)
		lc.SetConfig(s.rt.Config)
		revived, err := reconcile.ReviveDriftSubscription(workCtx, s.rt.DB, lc, sub.ID, chargeAt, invoiceID, remote, s.now())
		if err != nil {
			return actionDone{}, fmt.Errorf("revive subscription %s: %w", billing.SubscriptionID(subID), err)
		}
		if !revived {
			return actionDone{}, factsMovedf("subscription %s is already live", billing.SubscriptionID(subID))
		}
		return actionDone{execution: map[string]any{
			"subscription_id":   billing.SubscriptionID(sub.ID).String(),
			"action":            "revived",
			"status":            string(models.StatusActive),
			"access_recomputed": true,
		}}, nil
	}, nil
}

// adoptUnlinkedSchedule handles adopt_or_revive on drift.unlinked_schedule.
func (s *Service) adoptUnlinkedSchedule(ctx context.Context, row gen.BillingIncident, item gen.BillingIncidentItem, params map[string]any) (itemWork, error) {
	mid, err := merchant.Require(ctx)
	if err != nil {
		return nil, err
	}
	pspID, err := resolveItemPSP(row, params)
	if err != nil {
		return nil, err
	}
	railSubID, err := resolveItemRailSubID(item, params)
	if err != nil {
		return nil, err
	}
	remote, provider, err := s.probeScheduleForAction(ctx, mid, pspID, uuid.Nil, railSubID)
	if err != nil {
		return nil, err
	}
	if !remoteScheduleLive(remote) {
		return nil, factsMovedf("the provider no longer bills schedule %s", railSubID)
	}
	q := s.rt.DB.Gen(ctx)
	existing, err := q.GetSubscriptionByPSPSubID(ctx, gen.GetSubscriptionByPSPSubIDParams{
		MerchantID: mid.UUID(), PspID: pspID, Rail: string(provider), RailSubscriptionID: railSubID,
	})
	if err == nil {
		return nil, factsMovedf("schedule %s is already linked to subscription %s", railSubID, billing.SubscriptionID(existing.ID))
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return nil, fmt.Errorf("check existing subscription for schedule %s: %w", railSubID, err)
	}

	customerID, err := s.resolveUnlinkedCustomer(ctx, mid.UUID(), pspID, string(provider), params, remote)
	if err != nil {
		return nil, err
	}
	priceID, productID, err := s.resolveUnlinkedPrice(ctx, mid.UUID(), pspID, string(provider), params, remote)
	if err != nil {
		return nil, err
	}
	localStatus, ok := reconcile.LocalMaterializeStatus(remote.Status)
	if !ok {
		return nil, api.Coded(billing.CodeIncidentNotActionable, fmt.Sprintf("provider schedule %s has non-materializable status %q", railSubID, remote.Status))
	}
	if localStatus == models.StatusPastDue && remote.NextBillingAt == nil {
		return nil, api.Coded(billing.CodeIncidentNotActionable, fmt.Sprintf("provider schedule %s is past_due without a next_billing_at date", railSubID))
	}

	startedAt := s.now().UTC()
	startStated := false
	if remote.StartedAt != nil {
		startedAt = remote.StartedAt.UTC()
		startStated = true
	} else if !remote.CreatedAt.IsZero() {
		startedAt = remote.CreatedAt.UTC()
		startStated = true
	}
	var periodStarts *time.Time
	if remote.LastBilledAt != nil && (remote.NextBillingAt == nil || remote.LastBilledAt.Before(*remote.NextBillingAt)) {
		t := remote.LastBilledAt.UTC()
		periodStarts = &t
	}
	mat := &reconcile.MaterializeSubscriptionAction{
		Provider:           provider,
		PspID:              pspID,
		Rail:               string(provider),
		RailSubscriptionID: railSubID,
		CustomerID:         customerID,
		PriceID:            priceID,
		ProductID:          productID,
		Status:             localStatus,
		PeriodStartsAt:     periodStarts,
		PeriodEndsAt:       remote.NextBillingAt,
		StartedAt:          startedAt,
		StartStated:        startStated,
		CustomerEmail:      strings.TrimSpace(remote.Email),
		IdentityVia:        "operator_adopt",
	}

	return func(workCtx context.Context) (actionDone, error) {
		now := s.now().UTC()
		writer := &reconcile.PGLocalWriter{DB: s.rt.DB, Now: s.now}
		res, err := writer.MaterializeSubscription(workCtx, *mat)
		if err != nil {
			return actionDone{}, fmt.Errorf("adopt schedule %s: %w", railSubID, err)
		}
		if res.SubscriptionID == uuid.Nil {
			return actionDone{}, fmt.Errorf("adopt schedule %s: subscription could not be materialized or resolved", railSubID)
		}
		if err := s.rt.DB.MerchantTx(workCtx, func(ctx context.Context, tx pgx.Tx) error {
			txdb := s.rt.DB.NewWithPgxTx(tx)
			tq := txdb.Gen(ctx)
			if _, err := tq.LockCustomerForSpend(ctx, gen.LockCustomerForSpendParams{MerchantID: mid.UUID(), ID: customerID}); err != nil {
				return err
			}
			if err := reconcile.MirrorProviderSchedule(ctx, tq, mid.UUID(), pspID, provider, *remote, now, reconcile.ObservationSourceProbe, nil); err != nil {
				return err
			}
			if err := mrrhistory.RebuildSubscriptionsMRR(ctx, tq, mid.UUID(), []uuid.UUID{res.SubscriptionID}, now); err != nil {
				return err
			}
			return incidents.Applied(ctx, tq, mid.UUID())
		}); err != nil {
			return actionDone{}, fmt.Errorf("finalize adopted schedule %s: %w", railSubID, err)
		}
		return actionDone{execution: map[string]any{
			"subscription_id":   billing.SubscriptionID(res.SubscriptionID).String(),
			"action":            "adopted",
			"created":           res.Created,
			"access_recomputed": true,
		}}, nil
	}, nil
}

func (s *Service) resolveUnlinkedCustomer(ctx context.Context, merchantID, pspID uuid.UUID, _ string, params map[string]any, remote *reconcile.RemoteSubscription) (uuid.UUID, error) {
	if raw := paramString(params, "customer_id"); raw != "" {
		if cid, err := billing.ParseCustomerID(raw); err == nil && !cid.IsZero() {
			return cid.UUID(), nil
		}
		if id, err := uuid.Parse(raw); err == nil && id != uuid.Nil {
			return id, nil
		}
		return uuid.Nil, paramErrorf("recommendation param \"customer_id\" is not a valid customer id: %s", raw)
	}
	if remote != nil && strings.TrimSpace(remote.CustomerID) != "" {
		rawID, err := s.rt.DB.Gen(ctx).GetPSPCustomerByRef(ctx, gen.GetPSPCustomerByRefParams{
			MerchantID: merchantID, PspID: pspID, RemoteCustomerRef: strings.TrimSpace(remote.CustomerID),
		})
		if err == nil {
			if cid, perr := uuid.Parse(rawID); perr == nil && cid != uuid.Nil {
				return cid, nil
			}
		} else if !errors.Is(err, pgx.ErrNoRows) {
			return uuid.Nil, fmt.Errorf("resolve customer ref %s: %w", remote.CustomerID, err)
		}
	}
	return uuid.Nil, api.Coded(billing.CodeIncidentNotActionable, "customer mapping is not yet resolved for this unlinked schedule; link the provider customer first")
}

func (s *Service) resolveUnlinkedPrice(ctx context.Context, merchantID, pspID uuid.UUID, rail string, params map[string]any, remote *reconcile.RemoteSubscription) (uuid.UUID, uuid.UUID, error) {
	q := s.rt.DB.Gen(ctx)
	if id, ok, err := paramOptionalTypedID(params, "price_id", billing.ParsePriceID); err != nil {
		return uuid.Nil, uuid.Nil, err
	} else if ok {
		pr, err := s.rt.PriceService.GetByPublicID(ctx, id)
		if err != nil {
			return uuid.Nil, uuid.Nil, paramErrorf("price %s not found", id)
		}
		return pr.ID, pr.ProductID, nil
	}
	if remote != nil && strings.TrimSpace(remote.PlanID) != "" {
		planID := strings.TrimSpace(remote.PlanID)
		switch rail {
		case string(models.RailNMI):
			pr, err := q.GetPriceByNMIPlan(ctx, gen.GetPriceByNMIPlanParams{
				MerchantID: merchantID, PspID: pspID, Rail: rail, PlanID: planID,
			})
			if err == nil {
				return pr.ID, pr.ProductID, nil
			}
			if !errors.Is(err, pgx.ErrNoRows) {
				return uuid.Nil, uuid.Nil, fmt.Errorf("resolve nmi plan %s: %w", planID, err)
			}
		case string(models.RailStripe):
			row, err := q.GetPriceWithProductByStripePriceID(ctx, gen.GetPriceWithProductByStripePriceIDParams{
				MerchantID: merchantID, PspID: pspID, StripePriceID: planID,
			})
			if err == nil {
				return row.BillingPrice.ID, row.BillingPrice.ProductID, nil
			}
			if !errors.Is(err, pgx.ErrNoRows) {
				return uuid.Nil, uuid.Nil, fmt.Errorf("resolve stripe price %s: %w", planID, err)
			}
		case string(models.RailCCBill):
			rows, err := q.GetPriceWithProductByCCBillPriceID(ctx, gen.GetPriceWithProductByCCBillPriceIDParams{
				MerchantID: merchantID, PspID: pspID, ObjectKind: "flex", CcbillPriceID: planID,
			})
			if err == nil && len(rows) == 1 {
				return rows[0].BillingPrice.ID, rows[0].BillingPrice.ProductID, nil
			}
			if err != nil && !errors.Is(err, pgx.ErrNoRows) {
				return uuid.Nil, uuid.Nil, fmt.Errorf("resolve ccbill plan %s: %w", planID, err)
			}
		}
	}
	return uuid.Nil, uuid.Nil, api.Coded(billing.CodeIncidentNotActionable, "price mapping is not yet resolved for this unlinked schedule; map the provider plan/price in the catalog first")
}

// adoptProviderEnded handles adopt_or_revive on drift.provider_ended.
func (s *Service) adoptProviderEnded(ctx context.Context, _ gen.BillingIncident, item gen.BillingIncidentItem, params map[string]any) (itemWork, error) {
	mid, err := merchant.Require(ctx)
	if err != nil {
		return nil, err
	}
	subID, err := itemSubscription(item, params)
	if err != nil {
		return nil, err
	}
	sub, err := s.rt.SubscriptionRepo.GetByID(ctx, subID)
	if err != nil {
		return nil, paramErrorf("subscription %s not found", billing.SubscriptionID(subID))
	}
	if !sub.Status.Live() {
		return nil, factsMovedf("subscription %s has already ended locally", billing.SubscriptionID(subID))
	}
	var endedAt time.Time
	if strings.TrimSpace(sub.RailSubscriptionID) != "" {
		remote, _, err := s.probeScheduleForAction(ctx, mid, sub.PspID, sub.ID, sub.RailSubscriptionID)
		if err != nil {
			return nil, err
		}
		if remoteScheduleLive(remote) {
			return nil, factsMovedf("the provider schedule %s is live again", sub.RailSubscriptionID)
		}
		if remote != nil && remote.CanceledAt != nil {
			endedAt = remote.CanceledAt.UTC()
		}
	}
	if endedAt.IsZero() {
		endedAt = s.now().UTC()
	}

	return func(workCtx context.Context) (actionDone, error) {
		now := s.now().UTC()
		lc := subscriptions.NewSubscriptionLifecycleService(s.rt.DB, nil, nil, nil, nil, s.rt.Clock)
		lc.SetConfig(s.rt.Config)
		if err := s.rt.DB.MerchantTx(workCtx, func(ctx context.Context, tx pgx.Tx) error {
			txdb := s.rt.DB.NewWithPgxTx(tx)
			tq := txdb.Gen(ctx)
			repo := subscriptions.NewSubscriptionRepo(txdb)
			if _, err := tq.LockCustomerForSpend(ctx, gen.LockCustomerForSpendParams{MerchantID: mid.UUID(), ID: sub.CustomerID}); err != nil && !errors.Is(err, pgx.ErrNoRows) {
				return err
			}
			cur, err := repo.GetByIDForUpdate(ctx, subID)
			if err != nil {
				return err
			}
			if !cur.Status.Live() {
				return factsMovedf("subscription %s has already ended locally", billing.SubscriptionID(subID))
			}
			factAt, err := nextIncidentFactTime(ctx, tq, cur.MerchantID, cur.ID, now)
			if err != nil {
				return err
			}
			providerEnded := string(models.EndReasonProviderEnded)
			imm := false
			by := subscriptionlog.By(ctx, "cancel")
			if err := subscriptionlog.AppendFact(ctx, tq, subscriptionlog.FactParams{
				MerchantID:     cur.MerchantID,
				SubscriptionID: cur.ID,
				FactType:       subscriptionlog.FactCancelRequested,
				EffectiveAt:    factAt,
				ObservedAt:     now,
				DedupeKey:      "adopt_provider_ended:" + cur.ID.String() + ":" + now.Format(time.RFC3339Nano),
				Source:         "provider",
				Actor:          by.Actor,
				Executor:       by.Executor,
				OperationID:    by.OperationID,
				EndReason:      &providerEnded,
				Immediate:      &imm,
				Payload: map[string]any{
					"reason":      providerEnded,
					"immediate":   imm,
					"canceled_at": endedAt.UTC(),
				},
			}); err != nil {
				return fmt.Errorf("end subscription %s: %w", billing.SubscriptionID(subID), err)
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
				return fmt.Errorf("end subscription %s: %w", billing.SubscriptionID(subID), err)
			}
			if err := mrrhistory.RebuildSubscriptionsMRR(ctx, tq, cur.MerchantID, []uuid.UUID{cur.ID}, now); err != nil {
				return err
			}
			return incidents.Applied(ctx, tq, cur.MerchantID)
		}); err != nil {
			return actionDone{}, err
		}
		return actionDone{execution: map[string]any{
			"subscription_id":   billing.SubscriptionID(subID).String(),
			"action":            "ended_locally",
			"status":            string(models.StatusEnded),
			"access_recomputed": true,
		}}, nil
	}, nil
}

// adoptTermsMismatch handles adopt_or_revive on drift.terms_mismatch.
func (s *Service) adoptTermsMismatch(ctx context.Context, row gen.BillingIncident, item gen.BillingIncidentItem, params map[string]any) (itemWork, error) {
	mid, err := merchant.Require(ctx)
	if err != nil {
		return nil, err
	}
	subID, err := itemSubscription(item, params)
	if err != nil {
		return nil, err
	}
	sub, err := s.rt.SubscriptionRepo.GetByID(ctx, subID)
	if err != nil {
		return nil, paramErrorf("subscription %s not found", billing.SubscriptionID(subID))
	}
	if !sub.Status.Live() {
		return nil, factsMovedf("subscription %s is no longer live", billing.SubscriptionID(subID))
	}
	if strings.TrimSpace(sub.RailSubscriptionID) == "" {
		return nil, paramErrorf("subscription %s names no provider schedule", billing.SubscriptionID(subID))
	}
	remote, _, err := s.probeScheduleForAction(ctx, mid, sub.PspID, sub.ID, sub.RailSubscriptionID)
	if err != nil {
		return nil, err
	}
	if remote == nil || (!remoteScheduleLive(remote) && !remote.Paused) {
		return nil, factsMovedf("the provider no longer bills schedule %s", sub.RailSubscriptionID)
	}
	terms, err := s.remoteObservedTerms(ctx, mid.UUID(), sub, remote)
	if err != nil {
		return nil, err
	}

	return func(workCtx context.Context) (actionDone, error) {
		now := s.now().UTC()
		source := fmt.Sprintf("incident:%s:%d:%s", row.ID, row.Episode, item.Key)
		if err := s.rt.DB.MerchantTx(workCtx, func(ctx context.Context, tx pgx.Tx) error {
			txdb := s.rt.DB.NewWithPgxTx(tx)
			tq := txdb.Gen(ctx)
			if err := reconcile.MirrorProviderSchedule(ctx, tq, mid.UUID(), sub.PspID, reconcile.Provider(sub.Rail), *remote, now, reconcile.ObservationSourceProbe, nil); err != nil {
				return err
			}
			if err := observed.AcceptTerms(ctx, txdb, source, terms, now); err != nil {
				return err
			}
			if err := mrrhistory.RebuildSubscriptionsMRR(ctx, tq, mid.UUID(), []uuid.UUID{sub.ID}, now); err != nil {
				return err
			}
			return incidents.Applied(ctx, tq, mid.UUID())
		}); err != nil {
			return actionDone{}, err
		}
		return actionDone{execution: map[string]any{
			"subscription_id": billing.SubscriptionID(subID).String(),
			"action":          "terms_adopted",
			"amount":          strconv.FormatInt(terms.Amount, 10),
			"currency":        terms.Currency,
		}}, nil
	}, nil
}

func (s *Service) remoteObservedTerms(ctx context.Context, merchantID uuid.UUID, sub *models.Subscription, remote *reconcile.RemoteSubscription) (observed.Terms, error) {
	pr, err := s.rt.DB.Gen(ctx).GetPriceByID(ctx, gen.GetPriceByIDParams{MerchantID: merchantID, ID: sub.PriceID})
	if err != nil {
		return observed.Terms{}, fmt.Errorf("load price %s: %w", sub.PriceID, err)
	}
	currency := strings.ToUpper(strings.TrimSpace(remote.Currency))
	if currency == "" {
		currency = strings.ToUpper(strings.TrimSpace(models.DerefStr(pr.Currency)))
	}
	var amount int64
	if raw := strings.TrimSpace(remote.Amount); raw != "" && currency != "" {
		minor, err := moneyutil.DecimalToRailMinor(currency, raw)
		if err != nil {
			return observed.Terms{}, paramErrorf("provider schedule %s amount %q is invalid for %s", sub.RailSubscriptionID, raw, currency)
		}
		native, err := moneyutil.RailMinorToNative(currency, minor)
		if err != nil {
			return observed.Terms{}, paramErrorf("provider schedule %s amount %q cannot convert for %s", sub.RailSubscriptionID, raw, currency)
		}
		amount = native
	}
	if amount <= 0 {
		return observed.Terms{}, paramErrorf("provider schedule %s states no recurring amount to adopt", sub.RailSubscriptionID)
	}
	months := remote.IntervalMonths
	hours := remote.IntervalDays * 24
	if months <= 0 && hours <= 0 {
		if pr.BillingIntervalMonths != nil && *pr.BillingIntervalMonths > 0 {
			months = int(*pr.BillingIntervalMonths)
		} else if pr.BillingIntervalHours != nil && *pr.BillingIntervalHours > 0 {
			hours = int(*pr.BillingIntervalHours)
		}
	}
	if months <= 0 && hours <= 0 {
		return observed.Terms{}, paramErrorf("provider schedule %s states no recurring cadence to adopt", sub.RailSubscriptionID)
	}
	fromDue := s.now().UTC()
	if remote.NextBillingAt != nil {
		fromDue = remote.NextBillingAt.UTC()
	} else if sub.CurrentPeriodEndsAt != nil {
		fromDue = sub.CurrentPeriodEndsAt.UTC()
	}
	return observed.Terms{
		SubscriptionID: sub.ID,
		PriceID:        sub.PriceID,
		Amount:         amount,
		Currency:       currency,
		FromDue:        fromDue,
		Hours:          hours,
		Months:         months,
	}, nil
}

// cancelAndRefundSolo stops a solo still-billing locally ended subscription at
// its provider and refunds the targeted post-cancel charges in one approval.
func (s *Service) cancelAndRefundSolo(ctx context.Context, row gen.BillingIncident, item gen.BillingIncidentItem, params map[string]any, reason string) (itemWork, error) {
	mid, err := merchant.Require(ctx)
	if err != nil {
		return nil, err
	}
	subID, err := itemSubscription(item, params)
	if err != nil {
		return nil, err
	}
	sub, err := s.rt.SubscriptionRepo.GetByID(ctx, subID)
	if err != nil {
		return nil, paramErrorf("subscription %s not found", billing.SubscriptionID(subID))
	}
	if sub.Status.Live() {
		return nil, factsMovedf("subscription %s is live again", billing.SubscriptionID(subID))
	}
	if _, ok := intents.ProviderCancelType(sub); !ok {
		return nil, paramErrorf("no provider schedule bills subscription %s", billing.SubscriptionID(subID))
	}
	if s.rt.DestructiveAdmissions == nil {
		return nil, errors.New("destructive incident admission is not wired")
	}
	attempt := approvalAttempt(item)
	stop, stopWaiting, err := s.retryStop(ctx, row, item, incidents.ActionCancelAndRefund, mid, sub, attempt)
	if err != nil {
		return nil, err
	}
	plan := duplicatePlan{dupID: billing.SubscriptionID(sub.ID), dup: sub, attempt: attempt, stop: stop, stopPending: stopWaiting}
	if err := s.selectSoloRefunds(ctx, mid, sub, params, &plan); err != nil {
		return nil, err
	}
	if plan.stop == nil && !plan.stopPending && len(plan.refunds) == 0 && len(plan.atCCBill) == 0 {
		return nil, factsMovedf("schedule %s is no longer billing and no refundable post-cancel charges remain", sub.RailSubscriptionID)
	}
	return func(workCtx context.Context) (actionDone, error) {
		result := map[string]any{"subscription_id": billing.SubscriptionID(sub.ID).String()}
		req := billing.RefundPaymentParams{Full: true, Reason: reason, RefundReason: billing.RefundChargedAfterCancel}
		var commands []destructive.Command
		if plan.stop != nil {
			commands = append(commands, *plan.stop)
		}
		for _, id := range plan.refunds {
			key := incidentRefundKey(row.ID, id, plan.attempt)
			if found, err := s.rt.Refunds.RefundReplayed(workCtx, id, key); err != nil {
				return actionDone{execution: result}, err
			} else if found {
				continue
			}
			cmd, err := s.rt.Refunds.RefundCommand(workCtx, id, req, key)
			if err != nil {
				return actionDone{execution: result}, err
			}
			commands = append(commands, cmd)
		}
		if len(commands) > 0 {
			actions, err := s.rt.DestructiveAdmissions.AdmitBatch(workCtx, commands)
			if err != nil {
				return actionDone{execution: result}, err
			}
			workCtx = destructive.BindPreparedActions(workCtx, actions)
		}
		var queued []uuid.UUID
		if plan.stop != nil {
			intentID, err := s.stopProviderSchedule(workCtx, row, *plan.stop, sub, reason)
			if err != nil {
				return actionDone{execution: result}, fmt.Errorf("stop %s at its provider: %w", billing.SubscriptionID(sub.ID), err)
			}
			result["provider_cancel"] = "queued"
			if intentID != uuid.Nil {
				queued = append(queued, intentID)
			}
		}
		outcomes := make([]map[string]any, 0, len(plan.refunds)+len(plan.atCCBill))
		for id, why := range plan.atCCBill {
			outcomes = append(outcomes, map[string]any{"payment_id": billing.PaymentID(id).String(), "refund": "refused", "error": why})
		}
		for _, id := range plan.refunds {
			outcome := map[string]any{"payment_id": billing.PaymentID(id).String()}
			refund, settled, err := s.rt.Refunds.ExecuteRefund(workCtx, id, req, incidentRefundKey(row.ID, id, plan.attempt))
			var refused *api.APIError
			switch {
			case err != nil && (s.refusalOf(err) != nil || errors.As(err, &refused)):
				outcome["refund"], outcome["error"] = "refused", err.Error()
			case err != nil:
				outcomes = append(outcomes, outcome)
				result["refunds"] = outcomes
				return actionDone{execution: result, intents: queued}, fmt.Errorf("refund payment %s: %w", billing.PaymentID(id), err)
			case !settled:
				outcome["refund"] = "queued"
				queued = append(queued, s.queuedRefund(workCtx, row, id, plan.attempt, outcome)...)
			default:
				outcome["refund"] = "completed"
			}
			if refund != nil {
				outcome["amount"] = strconv.FormatInt(-refund.Amount, 10)
			}
			outcomes = append(outcomes, outcome)
		}
		result["refunds"] = outcomes
		return actionDone{execution: result, intents: queued}, nil
	}, nil
}

func (s *Service) selectSoloRefunds(ctx context.Context, mid billing.MerchantID, sub *models.Subscription, params map[string]any, plan *duplicatePlan) error {
	cutoff := s.now().UTC().Add(-reconcile.IncidentRefundWindow)
	if ids, ok, err := paramPaymentIDs(params); err != nil {
		return err
	} else if ok {
		var best *gen.BillingPayment
		var bestReturned int64
		for _, payID := range ids {
			pay, err := s.rt.PaymentService.GetByID(ctx, payID.UUID())
			if err != nil {
				return paramErrorf("refund payment %s not found", payID)
			}
			if sub != nil && (pay.SubscriptionID == nil || *pay.SubscriptionID != sub.ID) {
				return paramErrorf("refund payment %s does not belong to subscription %s", payID, billing.SubscriptionID(sub.ID))
			}
			if pay.Amount <= 0 || pay.ReversalKind != nil {
				return paramErrorf("refund payment %s is not a refundable charge", payID)
			}
			if pay.OccurredAt.Before(cutoff) {
				continue
			}
			returned, err := s.rt.PaymentService.GetRefundTotalByPaymentID(ctx, pay.ID)
			if err != nil {
				return fmt.Errorf("read refund total for %s: %w", payID, err)
			}
			if pay.Amount <= returned {
				continue
			}
			if best == nil || pay.OccurredAt.After(best.OccurredAt) ||
				(pay.OccurredAt.Equal(best.OccurredAt) && pay.ID.String() > best.ID.String()) {
				best = pay
				bestReturned = returned
			}
		}
		if best == nil {
			return nil
		}
		return s.addRefundableCharge(ctx, best.ID, best.Amount, bestReturned, models.DerefStr(best.Rail), plan)
	}
	if sub == nil {
		return nil
	}
	charges, err := s.rt.DB.Gen(ctx).ListDriftRefundableCharges(ctx, gen.ListDriftRefundableChargesParams{
		MerchantID:     mid.UUID(),
		SubscriptionID: sub.ID,
		Since:          cutoff,
		AfterAt:        reconcile.CanceledEndBoundary(sub),
	})
	if err != nil {
		return fmt.Errorf("read post-cancel charges of %s: %w", billing.SubscriptionID(sub.ID), err)
	}
	for _, c := range charges {
		if c.Amount <= c.Returned || c.OccurredAt.Before(cutoff) {
			continue
		}
		return s.addRefundableCharge(ctx, c.ID, c.Amount, c.Returned, models.DerefStr(c.Rail), plan)
	}
	return nil
}

func paramPaymentIDs(params map[string]any) ([]billing.PaymentID, bool, error) {
	raw, exists := params["payment_ids"]
	if !exists || raw == nil {
		return nil, false, nil
	}
	var list []string
	switch v := raw.(type) {
	case []string:
		list = v
	case []any:
		list = make([]string, 0, len(v))
		for _, elem := range v {
			str, ok := elem.(string)
			if !ok {
				return nil, false, paramErrorf("recommendation param \"payment_ids\" must contain payment id strings")
			}
			list = append(list, str)
		}
	default:
		return nil, false, paramErrorf("recommendation param \"payment_ids\" must be an array of payment ids")
	}
	out := make([]billing.PaymentID, 0, len(list))
	for _, s := range list {
		id, err := billing.ParsePaymentID(strings.TrimSpace(s))
		if err != nil || id.IsZero() {
			return nil, false, paramErrorf("recommendation param \"payment_ids\" contains invalid payment id: %s", s)
		}
		out = append(out, id)
	}
	return out, true, nil
}

// cancelLiveSchedule handles cancel_provider_schedule on drift.terms_mismatch:
// cancels the live local subscription and queues its provider_cancel without
// issuing any refund.
func (s *Service) cancelLiveSchedule(ctx context.Context, row gen.BillingIncident, item gen.BillingIncidentItem, params map[string]any, reason string) (itemWork, error) {
	mid, err := merchant.Require(ctx)
	if err != nil {
		return nil, err
	}
	subID, err := itemSubscription(item, params)
	if err != nil {
		return nil, err
	}
	sub, err := s.rt.SubscriptionRepo.GetByID(ctx, subID)
	if err != nil {
		return nil, paramErrorf("subscription %s not found", billing.SubscriptionID(subID))
	}
	if !sub.Status.Live() {
		return nil, factsMovedf("subscription %s has already ended", billing.SubscriptionID(subID))
	}
	if _, ok := intents.ProviderCancelType(sub); !ok {
		return nil, paramErrorf("no provider schedule bills subscription %s", billing.SubscriptionID(subID))
	}
	if err := stopPending(ctx, s.rt.DB.Gen(ctx), sub); err != nil {
		return nil, err
	}
	live, err := s.scheduleBills(ctx, mid, sub)
	if err != nil {
		return nil, err
	}
	if !live {
		return nil, factsMovedf("the provider no longer bills schedule %s", sub.RailSubscriptionID)
	}
	if s.rt.DestructiveAdmissions == nil {
		return nil, errors.New("destructive incident admission is not wired")
	}
	why := "incident " + billing.IncidentID(row.ID).String() + ": " + reason
	return func(workCtx context.Context) (actionDone, error) {
		cmd, err := subscriptions.CancellationCommand(workCtx, sub, why, true, false, false)
		if err != nil {
			return actionDone{}, err
		}
		actions, err := s.rt.DestructiveAdmissions.AdmitBatch(workCtx, []destructive.Command{cmd})
		if err != nil {
			return actionDone{}, err
		}
		workCtx = destructive.BindPreparedActions(workCtx, actions)
		if err := s.rt.AdminSubscriptionService.CancelDuplicate(workCtx, sub, why); err != nil {
			return actionDone{}, fmt.Errorf("cancel %s: %w", billing.SubscriptionID(subID), err)
		}
		result := map[string]any{
			"subscription_id": billing.SubscriptionID(subID).String(),
			"cancel":          "canceled",
			"provider_cancel": "queued",
		}
		return actionDone{execution: result, intents: s.queuedCancel(workCtx, billing.SubscriptionID(subID).String(), result)}, nil
	}, nil
}

// cancelUnlinkedSchedule handles cancel_provider_schedule on drift.unlinked_schedule.
func (s *Service) cancelUnlinkedSchedule(ctx context.Context, row gen.BillingIncident, item gen.BillingIncidentItem, params map[string]any, reason string) (itemWork, error) {
	mid, err := merchant.Require(ctx)
	if err != nil {
		return nil, err
	}
	pspID, err := resolveItemPSP(row, params)
	if err != nil {
		return nil, err
	}
	railSubID, err := resolveItemRailSubID(item, params)
	if err != nil {
		return nil, err
	}
	if err := unlinkedStopPending(ctx, s.rt.DB.Gen(ctx), mid.UUID(), pspID, railSubID); err != nil {
		return nil, err
	}
	remote, provider, err := s.probeScheduleForAction(ctx, mid, pspID, uuid.Nil, railSubID)
	if err != nil {
		return nil, err
	}
	if !remoteScheduleLive(remote) {
		return nil, factsMovedf("the provider no longer bills schedule %s", railSubID)
	}
	if s.rt.DestructiveAdmissions == nil {
		return nil, errors.New("destructive incident admission is not wired")
	}
	command, err := unlinkedProviderStop(ctx, row, item, incidents.ActionCancelProviderSchedule, mid, pspID, railSubID, approvalAttempt(item))
	if err != nil {
		return nil, err
	}
	return func(workCtx context.Context) (actionDone, error) {
		intentID, err := s.stopUnlinkedProviderSchedule(workCtx, row, command, pspID, models.Rail(provider), railSubID, reason)
		if err != nil {
			return actionDone{}, err
		}
		return actionDone{
			execution: map[string]any{"psp_id": billing.PSPID(pspID).String(), "rail_subscription_id": railSubID, "provider_cancel": "queued"},
			intents:   []uuid.UUID{intentID},
		}, nil
	}, nil
}

// cancelAndRefundUnlinked handles cancel_and_refund on drift.unlinked_schedule.
func (s *Service) cancelAndRefundUnlinked(ctx context.Context, row gen.BillingIncident, item gen.BillingIncidentItem, params map[string]any, reason string) (itemWork, error) {
	mid, err := merchant.Require(ctx)
	if err != nil {
		return nil, err
	}
	pspID, err := resolveItemPSP(row, params)
	if err != nil {
		return nil, err
	}
	railSubID, err := resolveItemRailSubID(item, params)
	if err != nil {
		return nil, err
	}
	if s.rt.DestructiveAdmissions == nil {
		return nil, errors.New("destructive incident admission is not wired")
	}
	attempt := approvalAttempt(item)
	var stopCmd *destructive.Command
	var provider reconcile.Provider
	var moved *factsMoved
	if err := unlinkedStopPending(ctx, s.rt.DB.Gen(ctx), mid.UUID(), pspID, railSubID); err == nil {
		remote, prov, perr := s.probeScheduleForAction(ctx, mid, pspID, uuid.Nil, railSubID)
		if perr != nil {
			return nil, perr
		}
		provider = prov
		if remoteScheduleLive(remote) {
			cmd, cerr := unlinkedProviderStop(ctx, row, item, incidents.ActionCancelAndRefund, mid, pspID, railSubID, attempt)
			if cerr != nil {
				return nil, cerr
			}
			stopCmd = &cmd
		}
	} else if !errors.As(err, &moved) {
		return nil, err
	}
	plan := duplicatePlan{attempt: attempt, stop: stopCmd}
	if err := s.selectSoloRefunds(ctx, mid, nil, params, &plan); err != nil {
		return nil, err
	}
	if plan.stop == nil && len(plan.refunds) == 0 && len(plan.atCCBill) == 0 {
		return nil, factsMovedf("schedule %s is no longer billing and no refundable charges remain", railSubID)
	}
	return func(workCtx context.Context) (actionDone, error) {
		result := map[string]any{"psp_id": billing.PSPID(pspID).String(), "rail_subscription_id": railSubID}
		req := billing.RefundPaymentParams{Full: true, Reason: reason, RefundReason: billing.RefundOther}
		var commands []destructive.Command
		if plan.stop != nil {
			commands = append(commands, *plan.stop)
		}
		for _, id := range plan.refunds {
			key := incidentRefundKey(row.ID, id, plan.attempt)
			if found, err := s.rt.Refunds.RefundReplayed(workCtx, id, key); err != nil {
				return actionDone{execution: result}, err
			} else if found {
				continue
			}
			cmd, err := s.rt.Refunds.RefundCommand(workCtx, id, req, key)
			if err != nil {
				return actionDone{execution: result}, err
			}
			commands = append(commands, cmd)
		}
		if len(commands) > 0 {
			actions, err := s.rt.DestructiveAdmissions.AdmitBatch(workCtx, commands)
			if err != nil {
				return actionDone{execution: result}, err
			}
			workCtx = destructive.BindPreparedActions(workCtx, actions)
		}
		var queued []uuid.UUID
		if plan.stop != nil {
			intentID, err := s.stopUnlinkedProviderSchedule(workCtx, row, *plan.stop, pspID, models.Rail(provider), railSubID, reason)
			if err != nil {
				return actionDone{execution: result}, err
			}
			result["provider_cancel"] = "queued"
			if intentID != uuid.Nil {
				queued = append(queued, intentID)
			}
		}
		outcomes := make([]map[string]any, 0, len(plan.refunds)+len(plan.atCCBill))
		for id, why := range plan.atCCBill {
			outcomes = append(outcomes, map[string]any{"payment_id": billing.PaymentID(id).String(), "refund": "refused", "error": why})
		}
		for _, id := range plan.refunds {
			outcome := map[string]any{"payment_id": billing.PaymentID(id).String()}
			refund, settled, err := s.rt.Refunds.ExecuteRefund(workCtx, id, req, incidentRefundKey(row.ID, id, plan.attempt))
			var refused *api.APIError
			switch {
			case err != nil && (s.refusalOf(err) != nil || errors.As(err, &refused)):
				outcome["refund"], outcome["error"] = "refused", err.Error()
			case err != nil:
				outcomes = append(outcomes, outcome)
				result["refunds"] = outcomes
				return actionDone{execution: result, intents: queued}, fmt.Errorf("refund payment %s: %w", billing.PaymentID(id), err)
			case !settled:
				outcome["refund"] = "queued"
				queued = append(queued, s.queuedRefund(workCtx, row, id, plan.attempt, outcome)...)
			default:
				outcome["refund"] = "completed"
			}
			if refund != nil {
				outcome["amount"] = strconv.FormatInt(-refund.Amount, 10)
			}
			outcomes = append(outcomes, outcome)
		}
		result["refunds"] = outcomes
		return actionDone{execution: result, intents: queued}, nil
	}, nil
}

func unlinkedStopPending(ctx context.Context, q *gen.Queries, merchantID, pspID uuid.UUID, railSubID string) error {
	id, err := q.PendingUnlinkedProviderStop(ctx, gen.PendingUnlinkedProviderStopParams{
		MerchantID: merchantID, PspID: pspID, RailSubscriptionID: railSubID,
	})
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		return nil
	case err != nil:
		return fmt.Errorf("read pending stops of schedule %s: %w", railSubID, err)
	}
	return factsMovedf("a stop of schedule %s is queued already (operation %s)", railSubID, billing.ProviderOperationID(id))
}

func unlinkedProviderStop(ctx context.Context, row gen.BillingIncident, item gen.BillingIncidentItem, action incidents.Action, mid billing.MerchantID, pspID uuid.UUID, railSubID, attempt string) (destructive.Command, error) {
	actor, err := destructive.ActorFromContext(ctx)
	if err != nil {
		return destructive.Command{}, err
	}
	target := billing.PSPID(pspID).String() + ":" + railSubID
	digest := destructive.Digest([]any{row.ID, item.Key, target})
	key := "incident:" + string(action) + ":" + digest
	if attempt != "" {
		key += ":after:" + attempt
	}
	return destructive.Command{MerchantID: mid.UUID(), Kind: destructive.CancelSubscription, Target: target, Units: 1, Actor: actor, Digest: digest, Key: key}, nil
}

func (s *Service) stopUnlinkedProviderSchedule(ctx context.Context, row gen.BillingIncident, command destructive.Command, pspID uuid.UUID, rail models.Rail, railSubID, reason string) (uuid.UUID, error) {
	var intent uuid.UUID
	err := destructive.RunLocal(ctx, s.rt.DB, s.rt.DestructiveAdmissions, command, func(ctx context.Context, _ pgx.Tx, txdb *db.DB) (bool, error) {
		key := intents.UnlinkedProviderCancelKey(ctx, pspID, rail, railSubID)
		if existing, err := txdb.Gen(ctx).GetActionByIdempotencyKey(ctx, gen.GetActionByIdempotencyKeyParams{MerchantID: command.MerchantID, IdempotencyKey: key}); err == nil {
			intent = existing.ID
			return false, nil
		} else if !errors.Is(err, pgx.ErrNoRows) {
			return false, err
		}
		if err := unlinkedStopPending(ctx, txdb.Gen(ctx), command.MerchantID, pspID, railSubID); err != nil {
			return false, err
		}
		why := "incident " + billing.IncidentID(row.ID).String() + ": " + reason
		id, err := intents.NewProviderCancelScheduler(txdb, intents.OriginAdmin, why).ScheduleUnlinkedProviderCancel(ctx, pspID, rail, railSubID, s.now())
		if err != nil {
			return false, err
		}
		intent = id
		return true, nil
	})
	if errors.Is(err, destructive.ErrConflict) {
		return uuid.Nil, api.Coded(billing.CodeResourceConflict, "another person approved this item's stop: read the incident again")
	}
	return intent, err
}
