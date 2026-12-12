package reconcile

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"maps"
	"time"

	"github.com/google/uuid"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/incidents"
	"github.com/open-rails/openrails/internal/logx"
	"github.com/open-rails/openrails/internal/reconcile/recommend"
)

// confirmRosterAbsences re-judges each subscription the NMI roster omitted
// against its schedule's own record, since the roster omits a deleted
// schedule and one NMI never held under this key alike. A deletion tombstone
// keeps the finding; a live record drops it; E_NOT_FOUND is no evidence it
// ended and becomes the provider-absent finding. A failed read defers the
// subscription to the next pass, as does a fetcher that cannot re-read it: an
// unconfirmed absence never ends a subscription.
func confirmRosterAbsences(ctx context.Context, logger *slog.Logger, provider Provider, fetcher RailFetcher, findings []Finding) []Finding {
	return confirmRosterAbsencesMirror(ctx, logger, nil, uuid.Nil, uuid.Nil, provider, fetcher, findings, time.Time{})
}

func confirmRosterAbsencesMirror(ctx context.Context, logger *slog.Logger, database *db.DB, merchantID, pspID uuid.UUID, provider Provider, fetcher RailFetcher, findings []Finding, now time.Time) []Finding {
	if !TraitsFor(provider).AbsenceMeansCanceled {
		return findings
	}
	confirmer, _ := UnwrapFetcher(fetcher).(RosterAbsenceConfirmer)
	out, unconfirmed := make([]Finding, 0, len(findings)), 0
	for _, f := range findings {
		id, _ := f.RemoteEvidence["rail_subscription_id"].(string)
		if f.Type != FindingLocalActiveRemoteDead || f.RemoteEvidence["absent_from_recurring_report"] != true {
			out = append(out, f)
			continue
		}
		if confirmer == nil {
			unconfirmed++
			continue
		}
		found, deleted, err := confirmer.ConfirmRosterAbsence(ctx, id)
		switch {
		case err != nil:
			logger.WarnContext(ctx, "reconcile: schedule re-read failed; its absence from the roster waits for the next pass", logx.Err(err), "rail_subscription_id", id)
		case deleted:
			if database != nil && merchantID != uuid.Nil && pspID != uuid.Nil {
				if mErr := MarkProviderScheduleCanceled(ctx, database.Gen(ctx), merchantID, pspID, models.Rail(provider), id, "deleted", nil, nil, now, ObservationSourceProbe); mErr != nil {
					logger.WarnContext(ctx, "reconcile: mirroring confirmed schedule tombstone failed", logx.Err(mErr), "rail_subscription_id", id)
				}
			}
			f.RemoteEvidence = maps.Clone(f.RemoteEvidence)
			f.RemoteEvidence["deleted"] = true
			out = append(out, f)
		case !found:
			if database != nil && merchantID != uuid.Nil && pspID != uuid.Nil {
				if mErr := MarkProviderScheduleAbsent(ctx, database.Gen(ctx), merchantID, pspID, models.Rail(provider), id, now, ObservationSourceProbe); mErr != nil {
					logger.WarnContext(ctx, "reconcile: mirroring absent schedule probe failed", logx.Err(mErr), "rail_subscription_id", id)
				}
			}
			out = append(out, Finding{Provider: provider, Type: FindingProviderRecordAbsent, SubjectKey: "subscription:" + f.SubjectKey,
				Severity: SeverityHigh, Status: FindingStatusRequiresReview, LocalEvidence: f.LocalEvidence,
				RemoteEvidence:    map[string]any{"rail_subscription_id": id, "found": false},
				RecommendedAction: providerAbsentAction(string(provider), id)})
		}
	}
	if unconfirmed > 0 {
		logger.WarnContext(ctx, "reconcile: the fetcher cannot re-read schedules the roster omits; their absence waits", "provider", string(provider), "subscriptions", unconfirmed)
	}
	return out
}

// FindingProviderRecordAbsent is a subscription whose provider answers that
// it holds no such record under the PSP's credentials: no evidence of its
// state, so nothing is decided from the read.
const FindingProviderRecordAbsent = incidents.DriftProviderEnded

// recordProviderRecordAbsent tells the merchant its provider does not know
// the subscription under this PSP's credentials.
func recordProviderRecordAbsent(ctx context.Context, q *gen.Queries, sub *models.Subscription) error {
	dunningState := ""
	if sub.DunningState != nil {
		dunningState = string(*sub.DunningState)
	}
	ev := map[string]any{
		"drift_class":          string(DriftClassProviderEnded),
		"subscription_id":      billing.SubscriptionID(sub.ID).String(),
		"psp_id":               billing.PSPID(sub.PspID).String(),
		"rail":                 string(sub.Rail),
		"rail_subscription_id": sub.RailSubscriptionID,
		"reason":               "provider_record_absent",
		"local_subscription": LocalSubscriptionSnapshot{
			SubscriptionID: billing.SubscriptionID(sub.ID),
			Status:         string(sub.Status),
			DunningState:   dunningState,
		}.EvidenceMap(),
	}
	recommend.Single(recommend.ActionAdoptOrRevive, recommend.AdoptOrReviveParams(
		billing.SubscriptionID(sub.ID), billing.PSPID(sub.PspID), sub.RailSubscriptionID,
	)).Apply(ev)
	evidence, err := json.Marshal(ev)
	if err != nil {
		return err
	}
	_, err = incidents.Raise(ctx, q, incidents.Incident{Merchant: sub.MerchantID, PSP: &sub.PspID,
		Type: FindingProviderRecordAbsent, Subject: "subscription:" + sub.ID.String(), Action: providerAbsentAction(string(sub.Rail), sub.RailSubscriptionID), Evidence: evidence})
	return err
}

func providerAbsentAction(rail, id string) string {
	return fmt.Sprintf("the provider answers that it holds no %s subscription %s under this PSP's credentials. That is no evidence it ended: the id may be another account's, or the key may reach another gateway. Nothing is decided from the read; check the PSP's credentials and the subscription's id.", rail, id)
}
