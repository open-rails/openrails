package incidentactions

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/api"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/incidents"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/modules/mrrhistory"
	"github.com/open-rails/openrails/internal/modules/subscriptions"
	"github.com/open-rails/openrails/internal/reconcile"
	"github.com/open-rails/openrails/internal/servicelog"
	"github.com/open-rails/openrails/internal/subscriptionderive"
	"github.com/open-rails/openrails/internal/subscriptionlog"
)

// recheckWrongAccount re-reads sub at its provider before acting on a
// drift.wrong_account item. A repeated wrong-account answer confirms the
// incident facts still hold; a readable live schedule refuses with
// incident_facts_moved so the operator refreshes instead of ending/deleting it.
func (s *Service) recheckWrongAccount(ctx context.Context, mid billing.MerchantID, sub *models.Subscription) (*reconcile.RemoteSubscription, error) {
	if strings.TrimSpace(sub.RailSubscriptionID) == "" || s.rt.PullClients == nil {
		return nil, nil
	}
	remote, _, err := s.rt.PullClients().ProbeSchedule(ctx, mid, sub.PspID, sub.ID, sub.RailSubscriptionID)
	switch {
	case reconcile.IsWrongAccount(err):
		return nil, nil
	case errors.Is(err, reconcile.ErrUnreadable):
		return nil, nil
	case err != nil:
		return nil, fmt.Errorf("re-read schedule %s at its provider: %w", sub.RailSubscriptionID, err)
	case remoteScheduleLive(remote):
		return nil, factsMovedf("provider schedule %s is now readable and live on this account; refresh to sync it instead", sub.RailSubscriptionID)
	default:
		return remote, nil
	}
}

// endWrongAccountSubscription handles end_subscription on drift.wrong_account:
// ends the local subscription as provider_ended, revokes stale access via
// RecomputeCustomerAccessAt, restates MRR, clears any queued read, and
// resolves the incident item atomically.
func (s *Service) endWrongAccountSubscription(ctx context.Context, _ gen.BillingIncident, item gen.BillingIncidentItem, params map[string]any) (itemWork, error) {
	mid, err := merchant.Require(ctx)
	if err != nil {
		return nil, err
	}
	subID, err := itemSubscription(item, params)
	if err != nil {
		return nil, err
	}
	sub, err := s.rt.SubscriptionRepo.GetByID(ctx, subID)
	if db.IsNotFound(err) {
		return nil, factsMovedf("subscription %s no longer exists", billing.SubscriptionID(subID))
	}
	if err != nil {
		return nil, err
	}
	if !sub.Status.Live() {
		return nil, factsMovedf("subscription %s has already ended locally", billing.SubscriptionID(subID))
	}
	remote, err := s.recheckWrongAccount(ctx, mid, sub)
	if err != nil {
		return nil, err
	}
	endedAt := s.now().UTC()
	if remote != nil && remote.CanceledAt != nil {
		endedAt = remote.CanceledAt.UTC()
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
			if db.IsNotFound(err) {
				return factsMovedf("subscription %s no longer exists", billing.SubscriptionID(subID))
			}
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
			imm := true
			by := subscriptionlog.By(ctx, "cancel")
			if err := subscriptionlog.AppendFact(ctx, tq, subscriptionlog.FactParams{
				MerchantID:     cur.MerchantID,
				SubscriptionID: cur.ID,
				FactType:       subscriptionlog.FactCancelRequested,
				EffectiveAt:    factAt,
				ObservedAt:     now,
				DedupeKey:      "wrong_account_end:" + cur.ID.String() + ":" + now.Format(time.RFC3339Nano),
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
			if err := tq.DeletePSPReads(ctx, gen.DeletePSPReadsParams{MerchantID: cur.MerchantID, Ids: []uuid.UUID{cur.ID}}); err != nil {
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
			"end_reason":        string(models.EndReasonProviderEnded),
			"access_recomputed": true,
		}}, nil
	}, nil
}

// softDeleteSubscription handles soft_delete_subscription on drift.wrong_account:
// soft-deletes a zero-payment subscription (deleted_at = now), revokes any
// stale access via RecomputeCustomerAccessAt, restates MRR, clears any queued
// read, and resolves the incident item atomically. Refuses cleanly if the
// subscription has any recorded payments so financial history is never lost.
func (s *Service) softDeleteSubscription(ctx context.Context, row gen.BillingIncident, item gen.BillingIncidentItem, params map[string]any, _ string) (itemWork, error) {
	if row.Type != incidents.DriftWrongAccount {
		return nil, api.Coded(billing.CodeIncidentNotActionable, "soft_delete_subscription is not supported for "+row.Type)
	}
	mid, err := merchant.Require(ctx)
	if err != nil {
		return nil, err
	}
	subID, err := itemSubscription(item, params)
	if err != nil {
		return nil, err
	}
	sub, err := s.rt.SubscriptionRepo.GetByID(ctx, subID)
	if db.IsNotFound(err) {
		return nil, factsMovedf("subscription %s no longer exists", billing.SubscriptionID(subID))
	}
	if err != nil {
		return nil, err
	}
	if err := refuseSoftDeleteWithPayments(ctx, s.rt.DB.Gen(ctx), mid.UUID(), sub.ID); err != nil {
		return nil, err
	}
	if _, err := s.recheckWrongAccount(ctx, mid, sub); err != nil {
		return nil, err
	}

	return func(workCtx context.Context) (actionDone, error) {
		now := s.now().UTC()
		if err := s.rt.DB.MerchantTx(workCtx, func(ctx context.Context, tx pgx.Tx) error {
			txdb := s.rt.DB.NewWithPgxTx(tx)
			tq := txdb.Gen(ctx)
			repo := subscriptions.NewSubscriptionRepo(txdb)
			cur, err := repo.GetByIDForUpdate(ctx, subID)
			if db.IsNotFound(err) {
				return factsMovedf("subscription %s no longer exists", billing.SubscriptionID(subID))
			}
			if err != nil {
				return err
			}
			if err := refuseSoftDeleteWithPayments(ctx, tq, cur.MerchantID, cur.ID); err != nil {
				return err
			}
			ent, err := tq.PruneSoftDeleteAccessBySubscription(ctx, gen.PruneSoftDeleteAccessBySubscriptionParams{
				MerchantID:     cur.MerchantID,
				SubscriptionID: cur.ID,
				Now:            now,
			})
			if err != nil {
				return fmt.Errorf("revoke stale access for subscription %s: %w", billing.SubscriptionID(cur.ID), err)
			}
			if err := servicelog.EndAccess(ctx, tq, cur.MerchantID, ent); err != nil {
				return fmt.Errorf("log access end for subscription %s: %w", billing.SubscriptionID(cur.ID), err)
			}
			updated, err := subscriptionlog.PruneSoftDelete(ctx, tq, subscriptionlog.By(ctx, "wrong_account_soft_delete"), gen.PruneSoftDeleteSubscriptionByIDParams{
				MerchantID: cur.MerchantID,
				ID:         cur.ID,
				Now:        now,
			})
			if err != nil {
				return fmt.Errorf("soft-delete subscription %s: %w", billing.SubscriptionID(cur.ID), err)
			}
			if len(updated) == 0 {
				return factsMovedf("subscription %s was already deleted", billing.SubscriptionID(cur.ID))
			}
			if err := mrrhistory.RebuildSubscriptionsMRR(ctx, tq, cur.MerchantID, []uuid.UUID{cur.ID}, now); err != nil {
				return err
			}
			if err := tq.DeletePSPReads(ctx, gen.DeletePSPReadsParams{MerchantID: cur.MerchantID, Ids: []uuid.UUID{cur.ID}}); err != nil {
				return err
			}
			if _, err := tq.ReadSubscriptionImportRecords(ctx, gen.ReadSubscriptionImportRecordsParams{
				MerchantID: cur.MerchantID,
				ID:         cur.ID,
				Status:     string(models.StatusEnded),
			}); err != nil {
				return err
			}
			return incidents.Applied(ctx, tq, cur.MerchantID)
		}); err != nil {
			return actionDone{}, err
		}
		return actionDone{execution: map[string]any{
			"subscription_id":   billing.SubscriptionID(subID).String(),
			"action":            "soft_deleted",
			"deleted_at":        now.Format(time.RFC3339),
			"access_recomputed": true,
		}}, nil
	}, nil
}

func refuseSoftDeleteWithPayments(ctx context.Context, q *gen.Queries, merchantID, subID uuid.UUID) error {
	pays, err := q.ListPaymentsPage(ctx, gen.ListPaymentsPageParams{
		MerchantID:     merchantID,
		SubscriptionID: &subID,
		RowLimit:       1,
	})
	if err != nil {
		return fmt.Errorf("check payments for subscription %s: %w", billing.SubscriptionID(subID), err)
	}
	if len(pays) > 0 {
		return api.Coded(billing.CodeIncidentNotActionable, fmt.Sprintf("subscription %s has recorded payments and cannot be soft-deleted; end it as provider_ended instead", billing.SubscriptionID(subID)))
	}
	return nil
}

func nextIncidentFactTime(ctx context.Context, q *gen.Queries, merchantID, subID uuid.UUID, at time.Time) (time.Time, error) {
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
