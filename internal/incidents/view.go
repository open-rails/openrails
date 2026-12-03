package incidents

import (
	"context"
	"encoding/json"
	"time"

	"github.com/google/uuid"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/reconcile/recommend"
)

// Views are rows as the API answers them, with what their items say now
// (TallyIncidentItems); a snooze shows until now passes it.
func Views(ctx context.Context, q *gen.Queries, rows []gen.BillingIncident, now time.Time) ([]billing.Incident, error) {
	ids := make([]uuid.UUID, 0, len(rows))
	for _, r := range rows {
		ids = append(ids, r.ID)
	}
	tallies := map[uuid.UUID]gen.TallyIncidentItemsRow{}
	if len(ids) > 0 {
		rows, err := q.TallyIncidentItems(ctx, ids)
		if err != nil {
			return nil, err
		}
		for _, t := range rows {
			tallies[t.IncidentID] = t
		}
	}
	out := make([]billing.Incident, 0, len(rows))
	for _, r := range rows {
		v := View(r, tallies[r.ID], now)
		// An open hold counts what waits on it now.
		if t, _ := Lookup(r.Type); t.Hold != "" && r.State == StateOpen {
			w, err := Held(ctx, q, r.ID)
			if err != nil {
				return nil, err
			}
			v.Evidence["operations"], v.Evidence["by_type"], v.Evidence["reads"] = w.Operations, w.ByType, w.Reads
		}
		out = append(out, v)
	}
	return out, nil
}

// View is row as the API answers it.
func View(row gen.BillingIncident, tally gen.TallyIncidentItemsRow, now time.Time) billing.Incident {
	t, _ := Lookup(row.Type)
	v := billing.Incident{ID: billing.IncidentID(row.ID), Deployment: row.MerchantID == nil, Type: row.Type, Label: Label(row.Type), Fix: t.Fix,
		Provider: row.Rail, Subject: row.Subject, Severity: row.Severity, State: billing.IncidentState(row.State),
		NeedsPerson: row.State == StateOpen && row.NeedsPerson, ItemKey: tally.LastKey, OpenItems: tally.OpenItems, ItemsDropped: row.ItemsDropped,
		Episode: row.Episode, OpenedAt: row.OpenedAt, LastSeenAt: row.LastSeenAt, AcknowledgedAt: row.AcknowledgedAt, AcknowledgedBy: row.AcknowledgedBy,
		Action: row.Action, Evidence: map[string]any{}, ResolvedAt: row.ResolvedAt, ResolvedBy: row.ResolvedBy, Reason: row.Reason, ExpiresAt: row.ExpiresAt,
		CreatedAt: row.CreatedAt, UpdatedAt: row.UpdatedAt}
	if t.Hold != "" {
		hold := string(t.Hold)
		v.Hold = &hold
	}
	if row.SnoozedUntil != nil && row.SnoozedUntil.After(now) {
		v.SnoozedUntil = row.SnoozedUntil
	}
	if row.PspID != nil {
		psp := billing.PSPID(*row.PspID)
		v.PSPID = &psp
	}
	if len(row.Evidence) > 0 {
		_ = json.Unmarshal(row.Evidence, &v.Evidence)
	}
	if parsed, ok := recommend.FromEvidence(v.Evidence); ok {
		out := recommendation(parsed)
		v.Recommendation = &out
	}
	if row.Source != nil {
		source := billing.ProposalSource(*row.Source)
		v.Source = &source
	}
	if len(row.Change) > 0 {
		var change billing.ProposalChange
		if json.Unmarshal(row.Change, &change) == nil {
			v.Change = &change
		}
	}
	if row.ImportID != nil {
		imp := billing.PSPImportID(*row.ImportID)
		v.Import = &imp
	}
	if row.ApprovalRunID != nil {
		run := billing.RunID(*row.ApprovalRunID)
		v.ApprovalRunID = &run
	}
	return v
}

func recommendation(r recommend.Recommendation) billing.IncidentRecommendation {
	out := billing.IncidentRecommendation{Action: r.Action, Params: r.Params}
	for _, alt := range r.Alternatives {
		out.Alternatives = append(out.Alternatives, recommendation(alt))
	}
	return out
}

// ItemView is an item as the API answers it.
func ItemView(row gen.BillingIncidentItem) billing.IncidentItem {
	v := billing.IncidentItem{Key: row.Key, Body: map[string]any{}, FirstSeenAt: row.CreatedAt, LastSeenAt: row.LastSeenAt, ClearedAt: row.ClearedAt,
		DismissedAt: row.DismissedAt, DismissedBy: row.DismissedBy}
	if len(row.Body) > 0 {
		_ = json.Unmarshal(row.Body, &v.Body)
	}
	return v
}
