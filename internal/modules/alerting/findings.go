// A finding's episode alerts once, with a digest of the records its cause
// affects; the alert sweep (alertjob.SettleDue) queues it.
package alerting

import (
	"fmt"
	"strings"

	"github.com/google/uuid"

	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/findings"
)

// findingAlert is the alert of row's episode, naming the first of the records
// its cause affects.
func (s *Service) findingAlert(row gen.BillingReconciliationFinding, digest findingDigest) Alert {
	return Alert{
		Severity:      Severity(row.Severity),
		Title:         findingTitle(row, digest),
		Summary:       findingSummary(row, digest),
		DashboardLink: s.findingLink(row.ID),
		FiredAt:       row.OpenedAt,
	}
}

func findingTitle(row gen.BillingReconciliationFinding, digest findingDigest) string {
	label := findings.LabelOf(row.FindingType)
	if digest.total > 1 {
		if spec, ok := findings.Lookup(row.FindingType); ok && spec.Cause == findings.CauseSubject {
			return fmt.Sprintf("%s: %d new", label, digest.total)
		}
		return fmt.Sprintf("%s: %d affected", label, digest.total)
	}
	return label
}

func findingSummary(row gen.BillingReconciliationFinding, digest findingDigest) string {
	var b strings.Builder
	b.WriteString(findings.LabelOf(row.FindingType))
	if row.RecommendedAction != nil && *row.RecommendedAction != "" {
		b.WriteString(". ")
		b.WriteString(*row.RecommendedAction)
	}
	if len(digest.first) > 0 {
		fmt.Fprintf(&b, "\nAffected (%d): %s", digest.total, strings.Join(digest.first, ", "))
		if more := digest.total - int64(len(digest.first)); more > 0 {
			fmt.Fprintf(&b, " and %d more", more)
		}
	}
	fmt.Fprintf(&b, "\nFinding type: %s", row.FindingType)
	return b.String()
}

// findingLink links to the finding on the console's issues page.
func (s *Service) findingLink(id uuid.UUID) string {
	return s.opsLink("finding=" + id.String())
}

func (s *Service) opsLink(query string) string {
	path := "/ops?" + query
	if s.dashboardBaseURL == "" {
		return path
	}
	return s.dashboardBaseURL + path
}
