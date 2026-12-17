package intents

import (
	"errors"

	"github.com/google/uuid"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/modules/payments"
)

// ValidateNMISaleTerminal rechecks the complete accepted purchase and retained
// payment custody when an archive reloads a terminal result.
func ValidateNMISaleTerminal(in gen.BillingAction) error {
	if _, err := payments.DecodeNMISalePayload(in); err != nil {
		return err
	}
	if len(in.ResultEvidence) == 0 {
		return errors.New("sale terminal evidence is required")
	}
	evidence, err := ParseActionOutcome(in)
	if err != nil {
		return err
	}
	switch in.Status {
	case StatusSucceeded:
		if !evidence.HasReceipt || evidence.HasAnyRefusal() || evidence.PaymentID == uuid.Nil || evidence.TransactionID != evidence.Receipt.TransactionID() {
			return errors.New("sale terminal result contradicts its qualified payment")
		}
		if evidence.Receipt.FromAnswer() {
			if !evidence.AnswerBooked {
				return errors.New("sale answer has no completed booking")
			}
			switch evidence.AnswerChecked {
			case "confirmed", "missing", "disagrees":
			default:
				return errors.New("sale answer has no completed read-back")
			}
		}
	case StatusFailedTerminal:
		if evidence.HasReceipt || !evidence.HasAnyRefusal() || (evidence.NotExecuted && evidence.SaleSubmitted) {
			return errors.New("sale refusal is unqualified or contradicts retained payment")
		}
	default:
		return errors.New("sale archive requires a terminal payment decision")
	}
	return nil
}
