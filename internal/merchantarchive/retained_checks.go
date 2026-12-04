package merchantarchive

import (
	"context"
	"maps"
	"slices"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/intents"
	"github.com/open-rails/openrails/internal/modules/solana/pull"
	"github.com/open-rails/openrails/internal/modules/solana/solanasubs"
	"github.com/open-rails/openrails/internal/modules/subscriptions"
)

// retainedChecks read each operation of their type as the engine reads it
// once it ended: a Solana pull's key, agreement and chain receipt; a rebill's
// or an NMI schedule confirmation's terms and outcome; a card removal's
// decision; a refund's accepted terms. One that never ran to its outcome,
// expired or was set aside keeps only its request. The sale, membership and
// collection checks are validateReferences'.
var retainedChecks = map[string]func(gen.BillingProviderIntent) error{
	solanasubs.PullType:                  pull.ValidateRetained,
	subscriptions.TypeManualRebill:       intents.ValidateManualRebillTerminal,
	intents.TypeNMIRecurringConfirmation: confirmation,
	intents.TypeNMIPaymentMethodDelete:   removal,
	intents.TypeHyperSwitchMethodDelete:  removal,
	intents.TypePlatformMethodDelete:     removal,
	intents.TypeNMIRefund:                refundTerms,
	intents.TypeStripeRefund:             refundTerms,
	intents.TypeCCBillRefund:             refundTerms,
}

func removal(op gen.BillingProviderIntent) error {
	if op.Status != intents.StatusSucceeded {
		return intents.DecodeMethodDeleteRequest(op)
	}
	_, _, err := intents.DeletedMethod(op)
	return err
}

func confirmation(op gen.BillingProviderIntent) error {
	if op.Status != intents.StatusSucceeded && op.Status != intents.StatusFailedTerminal {
		return intents.DecodeNMIRecurringConfirmation(op)
	}
	return intents.ValidateNMIRecurringConfirmationTerminal(op)
}

func refundTerms(op gen.BillingProviderIntent) error {
	_, err := intents.DecodeRefundPayload(op)
	return err
}

// validateRetainedOperations refuses an operation its engine would not read as
// it stands: code is unsupported_state for an export, invalid_artifact for a
// restore.
func validateRetainedOperations(ctx context.Context, tx pgx.Tx, mid billing.MerchantID, code string) error {
	q := gen.New(tx)
	types := slices.Sorted(maps.Keys(retainedChecks))
	var after *uuid.UUID
	for {
		rows, err := q.ListRetainedOperationsForArchive(ctx, gen.ListRetainedOperationsForArchiveParams{MerchantID: mid.UUID(), IntentTypes: types, AfterID: after, PageSize: 256})
		if err != nil {
			return err
		}
		if len(rows) == 0 {
			return nil
		}
		for _, op := range rows {
			if err := retainedChecks[op.IntentType](op); err != nil {
				return &Error{Code: code, Table: "provider_intents", Count: 1, Err: err}
			}
		}
		next := rows[len(rows)-1].ID
		after = &next
	}
}
