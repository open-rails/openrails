package pull

import (
	"encoding/json"
	"errors"

	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/intents"
	"github.com/open-rails/openrails/internal/modules/invoices/observed"
	"github.com/open-rails/openrails/internal/modules/solana/solanasubs"
)

// ValidateRetained checks a pull as an archive carries it: its key names its
// episode, a frozen agreement still owns that episode, and a recorded
// execution is this operation's signed transaction. A settled pull holds all
// three and the chain receipt of the signature it settled.
func ValidateRetained(op gen.BillingProviderIntent) error {
	p, err := decodePayload(op)
	if err != nil {
		return err
	}
	if op.IdempotencyKey != solanasubs.PullKey(*op.SubscriptionID, p.NextPullAt) {
		return errors.New("solana pull key names another episode")
	}
	if p.Agreement != nil {
		if err := p.Agreement.validate(op, p); err != nil {
			return err
		}
	}
	var evidence struct {
		TransactionID string              `json:"transaction_id"`
		Execution     *observed.Execution `json:"execution"`
		Receipt       *struct {
			Signature string `json:"signature"`
			Mint      string `json:"mint"`
			Treasury  string `json:"treasury"`
		} `json:"solana_receipt"`
	}
	if len(op.ResultEvidence) > 0 {
		if err := json.Unmarshal(op.ResultEvidence, &evidence); err != nil {
			return err
		}
	}
	if e := evidence.Execution; e != nil && (e.IntentID != op.ID || e.Signature == "" || e.Signature != evidence.TransactionID) {
		return errors.New("solana pull execution names another transaction")
	}
	if op.Status != intents.StatusSucceeded {
		return nil
	}
	r := evidence.Receipt
	if p.Agreement == nil || evidence.Execution == nil || r == nil || r.Signature != evidence.TransactionID || r.Mint != p.Agreement.Row.Mint || r.Treasury != p.Agreement.Row.Treasury {
		return errors.New("settled solana pull lacks its agreement, execution or receipt")
	}
	return nil
}
