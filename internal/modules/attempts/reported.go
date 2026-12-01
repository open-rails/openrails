package attempts

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/findings"
)

// FindingReportedCorrected is a charge attempt a host reported that its
// provider's record contradicts: another outcome, a time over a day apart, or
// another subscription. The provider's record stands.
const FindingReportedCorrected = "life.import.reported_attempt_corrected"

// reportedSlack is how far a reported time may sit from the provider's.
const reportedSlack = 24 * time.Hour

// Reported is an attempt as a host reported it.
type Reported struct {
	Approved bool
	At       time.Time
	// SubscriptionID is the renewal's subscription; nil for a checkout.
	SubscriptionID *uuid.UUID
}

// Answered is the provider's answer to the same transaction.
type Answered struct {
	Outcome        string
	At             time.Time
	SubscriptionID *uuid.UUID
}

// Contradiction is how the provider's answer contradicts the report, "" when
// it confirms it.
func Contradiction(r Reported, a Answered) string {
	switch {
	case r.Approved != (a.Outcome == string(billing.AttemptApproved)):
		return "the provider's record has another outcome"
	case r.At.Sub(a.At) > reportedSlack || a.At.Sub(r.At) > reportedSlack:
		return "the provider's record has another time"
	case a.SubscriptionID != nil && r.SubscriptionID != nil && *a.SubscriptionID != *r.SubscriptionID:
		return "the provider's record ties it to another subscription"
	}
	return ""
}

// RecordContradiction keeps a report the provider's record contradicted as a
// finding beside the provider's answer, which stands.
func RecordContradiction(ctx context.Context, q *gen.Queries, merchant, psp uuid.UUID, transaction string, r Reported, a Answered, why string) error {
	outcome := string(billing.AttemptDeclined)
	if r.Approved {
		outcome = string(billing.AttemptApproved)
	}
	provider := map[string]any{"outcome": a.Outcome, "at": a.At.UTC().Format(time.RFC3339)}
	if a.SubscriptionID != nil {
		provider["subscription_id"] = billing.SubscriptionID(*a.SubscriptionID).String()
	}
	reported := map[string]any{"outcome": outcome, "at": r.At.UTC().Format(time.RFC3339)}
	if r.SubscriptionID != nil {
		reported["subscription_id"] = billing.SubscriptionID(*r.SubscriptionID).String()
	}
	evidence, err := json.Marshal(map[string]any{"psp_id": billing.PSPID(psp).String(), "transaction_id": transaction, "reason": why,
		"reported": reported, "provider": provider})
	if err != nil {
		return err
	}
	action := fmt.Sprintf("The host reported transaction %s as %s; %s. The provider's record counts now; check the legacy record if the difference matters.", transaction, outcome, why)
	_, err = findings.Raise(ctx, q, findings.Observation{MerchantID: merchant,
		FindingType: FindingReportedCorrected, SubjectKey: "transaction:" + transaction, Status: "requires_review",
		RecommendedAction: &action, Evidence: evidence})
	return err
}

// settleReported replaces a host's report of the attempt's transaction with
// the provider's answer just recorded: the report leaves, with a cycle only it
// held, and a contradiction is a finding.
func settleReported(ctx context.Context, q *gen.Queries, row gen.InsertPaymentAttemptParams) error {
	if row.TransactionID == nil {
		return nil
	}
	r, err := q.TakeReportedAttempt(ctx, gen.TakeReportedAttemptParams{MerchantID: row.MerchantID, PspID: row.PspID, TransactionID: *row.TransactionID})
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	if r.CycleID != nil && (row.CycleID == nil || *row.CycleID != *r.CycleID) {
		if err := q.DeleteUnattemptedRebillCycle(ctx, gen.DeleteUnattemptedRebillCycleParams{MerchantID: row.MerchantID, ID: *r.CycleID}); err != nil {
			return err
		}
	}
	reported := Reported{Approved: r.Outcome == string(billing.AttemptApproved), At: r.ReportedAt, SubscriptionID: r.SubscriptionID}
	answered := Answered{Outcome: row.Outcome, At: row.AttemptedAt, SubscriptionID: row.SubscriptionID}
	if why := Contradiction(reported, answered); why != "" {
		return RecordContradiction(ctx, q, row.MerchantID, row.PspID, *row.TransactionID, reported, answered, why)
	}
	return nil
}
