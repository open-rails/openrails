package reconcile

import (
	"context"
	"log/slog"
	"maps"

	"github.com/open-rails/openrails/internal/logx"
)

// confirmRosterAbsences re-judges each subscription the NMI roster omitted
// against its schedule's own record, since the roster omits a deleted
// schedule and one NMI never held under this key alike. A deletion tombstone
// keeps the finding; a live record drops it; E_NOT_FOUND is no evidence it
// ended and becomes the provider-absent finding. A failed read defers the
// subscription to the next pass.
func confirmRosterAbsences(ctx context.Context, logger *slog.Logger, provider Provider, fetcher RailFetcher, findings []Finding) []Finding {
	if provider != ProviderNMI {
		return findings
	}
	if k, ok := fetcher.(keyedFetcher); ok {
		fetcher = k.RailFetcher
	}
	reader, _ := fetcher.(*NMIFetcher)
	out := make([]Finding, 0, len(findings))
	for _, f := range findings {
		id, _ := f.RemoteEvidence["rail_subscription_id"].(string)
		if f.Type != FindingLocalActiveRemoteDead || f.RemoteEvidence["absent_from_recurring_report"] != true {
			out = append(out, f)
			continue
		}
		if reader == nil || reader.Client == nil {
			continue
		}
		live, err := reader.Client.GetRecurringLiveness(ctx, id)
		switch {
		case err != nil:
			logger.WarnContext(ctx, "reconcile: schedule re-read failed; its absence from the roster waits for the next pass", logx.Err(err), "rail_subscription_id", id)
		case live.Deleted:
			f.RemoteEvidence = maps.Clone(f.RemoteEvidence)
			f.RemoteEvidence["deleted"] = true
			out = append(out, f)
		case !live.Found:
			out = append(out, Finding{Provider: provider, Type: FindingProviderRecordAbsent, SubjectKey: "subscription:" + f.SubjectKey,
				Severity: SeverityHigh, Status: FindingStatusRequiresReview, LocalEvidence: f.LocalEvidence,
				RemoteEvidence:    map[string]any{"rail_subscription_id": id, "found": false},
				RecommendedAction: providerAbsentAction(string(provider), id)})
		}
	}
	return out
}
