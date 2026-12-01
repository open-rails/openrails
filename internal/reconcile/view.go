package reconcile

import (
	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/findings"
	"github.com/open-rails/openrails/internal/reconcile/recommend"
)

// View is the finding as the admin API and the proposals answer it: its
// parsed recommendation, and a pull.* finding's proposal.
func (rec FindingRecord) View() billing.Finding {
	class := billing.FindingClassIssue
	if spec, ok := findings.Lookup(string(rec.Type)); ok {
		class = billing.FindingClass(spec.Class)
	}
	v := billing.Finding{
		ID: billing.FindingID(rec.ID), Type: string(rec.Type), Label: findings.LabelOf(string(rec.Type)), Class: class,
		CauseKey: rec.CauseKey, SubjectKey: rec.SubjectKey, Severity: string(rec.Severity),
		Status: billing.FindingStatus(rec.Status), SubjectCount: rec.SubjectCount, Episode: rec.Episode, OpenedAt: rec.OpenedAt,
		NotifiedAt: rec.NotifiedAt, AcknowledgedAt: rec.AcknowledgedAt, AcknowledgedBy: optionalString(rec.AcknowledgedBy), SnoozedUntil: rec.SnoozedUntil,
		Evidence: rec.Evidence, LastSeenAt: rec.LastSeenAt, ResolvedAt: rec.ResolvedAt,
		Provider: optionalString(string(rec.Provider)), RecommendedAction: optionalString(rec.RecommendedAction), Resolution: optionalString(rec.Resolution),
		ResolvedBy: optionalString(rec.ResolvedBy), Notes: optionalString(rec.Notes), CreatedAt: rec.CreatedAt, UpdatedAt: rec.UpdatedAt,
	}
	if rec.PSPID != nil {
		psp := billing.PSPID(*rec.PSPID)
		v.PSPID = &psp
	}
	if v.Evidence == nil {
		v.Evidence = map[string]any{}
	}
	if parsed, ok := recommend.FromEvidence(rec.Evidence); ok {
		out := recommendationView(parsed)
		v.Recommendation = &out
	}
	if rec.Source != "" {
		source := billing.ProposalSource(rec.Source)
		v.Source = &source
	}
	if rec.Change != nil {
		change := rec.Change.FindingChange
		v.Change = &change
	}
	if rec.ImportID != nil {
		imp := billing.PSPImportID(*rec.ImportID)
		v.Import = &imp
	}
	if rec.ApprovalRunID != nil {
		run := billing.RunID(*rec.ApprovalRunID)
		v.ApprovalRunID = &run
	}
	return v
}

func recommendationView(r recommend.Recommendation) billing.FindingRecommendation {
	out := billing.FindingRecommendation{Action: r.Action, Params: r.Params}
	for _, alt := range r.Alternatives {
		out.Alternatives = append(out.Alternatives, recommendationView(alt))
	}
	return out
}

func optionalString(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}

// SubjectView is a finding's record as the admin API answers it.
func (s FindingSubject) View() billing.FindingSubject {
	v := billing.FindingSubject{SubjectKey: s.SubjectKey, Evidence: s.Evidence, FirstSeenAt: s.CreatedAt, LastSeenAt: s.LastSeenAt, ClearedAt: s.ClearedAt,
		DismissedAt: s.DismissedAt, DismissedBy: s.DismissedBy}
	if v.Evidence == nil {
		v.Evidence = map[string]any{}
	}
	return v
}
