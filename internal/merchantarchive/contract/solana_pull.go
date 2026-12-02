package contract

import (
	"encoding/json"
	"fmt"
	"math"
	"strconv"
	"time"

	solanago "github.com/gagliardetto/solana-go"
	"github.com/google/uuid"

	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/modules/invoices/observed"
)

// A Solana pull's records: the agreement it froze before signing, the
// execution its fence recorded, and the chain receipt it settled. Addresses
// and signatures are identifiers in canonical base58, not text.

func solanaAddress(v any) bool {
	s, ok := v.(string)
	if !ok {
		return false
	}
	k, err := solanago.PublicKeyFromBase58(s)
	return err == nil && k.String() == s
}

func solanaSignature(v any) bool {
	s, ok := v.(string)
	if !ok {
		return false
	}
	sig, err := solanago.SignatureFromBase58(s)
	return err == nil && sig.String() == s
}

// instantValue is an instant as Go encodes one: RFC 3339 with nanoseconds.
func instantValue(v any) bool {
	s, ok := v.(string)
	if !ok {
		return false
	}
	t, err := time.Parse(time.RFC3339Nano, s)
	return err == nil && t.Format(time.RFC3339Nano) == s
}

// unsignedText is a u64 in canonical decimal, as a string.
func unsignedText(v any) bool {
	s, ok := v.(string)
	if !ok {
		return false
	}
	n, err := strconv.ParseUint(s, 10, 64)
	return err == nil && strconv.FormatUint(n, 10) == s
}

// decimalsValue is a precision: an SPL mint's u8.
func decimalsValue(v any) bool {
	n, ok := v.(json.Number)
	if !ok {
		return false
	}
	_, err := strconv.ParseUint(n.String(), 10, 8)
	return err == nil
}

func solanaSubscriptionStatus(v any) bool {
	return v == models.SolanaSubscriptionActive || v == models.SolanaSubscriptionCanceled || v == models.SolanaSubscriptionExpired
}

// solanaExecution is a signed pull as its fence recorded it before
// submission (observed.Execution); only the block height is optional.
func solanaExecution(v any) bool {
	if !object(map[string]jsonRule{"intent_id": uuidValue, "attempt_id": uuidValue, "claim_attempt": integerValue, "signature": solanaSignature,
		"submitted_at": instantValue, "last_valid_block_height": unsignedValue})(v) {
		return false
	}
	e := v.(map[string]any)
	for _, k := range []string{"intent_id", "attempt_id", "claim_attempt", "signature", "submitted_at"} {
		if _, ok := e[k]; !ok {
			return false
		}
	}
	claim, err := e["claim_attempt"].(json.Number).Int64()
	return err == nil && claim > 0 && claim <= math.MaxInt32
}

// solanaPullAgreementJSON is pull.Agreement: the subscription row and terms
// a pull froze.
var solanaPullAgreementJSON = object(map[string]jsonRule{
	"plan_fingerprint": integerValue,
	"row": object(map[string]jsonRule{
		"id": uuidValue, "merchant_id": uuidValue, "subscription_id": uuidValue, "psp_id": uuidValue,
		"subscriber_wallet": solanaAddress, "authority_pda": solanaAddress, "subscription_pda": solanaAddress, "plan_pda": solanaAddress,
		"merchant_address": solanaAddress, "treasury": solanaAddress, "mint": solanaAddress,
		"plan_created_at_fingerprint": integerValue, "last_pulled_period_starts_at": instantValue, "last_signature": solanaSignature,
		"next_pull_at": instantValue, "status": solanaSubscriptionStatus, "created_at": instantValue, "updated_at": instantValue,
	}),
	"price_id": uuidValue, "product_id": uuidValue, "customer_id": uuidValue, "description": textValue,
	"amount": moneyStringValue, "currency": textValue, "native_decimals": decimalsValue,
	"token_amount": unsignedText, "token_decimals": decimalsValue, "period_hours": hoursText,
	"access_duration_hours": nullable(integerValue), "provider_access_default": booleanValue, "quantity": nullable(integerValue),
	"retry_attempts": integerValue, "episode_at": instantValue, "previous_period_end": nullable(instantValue),
})

var solanaPullPayloadJSON = object(map[string]jsonRule{"subscription_pda": solanaAddress, "row_id": uuidValue, "next_pull_at": instantValue, "agreement": solanaPullAgreementJSON})

// solanaPullEvidenceJSON is what a pull records: its fenced execution, the
// receipt it settled, or why it moved no money.
var solanaPullEvidenceJSON = nullable(object(map[string]jsonRule{
	"transaction_id": solanaSignature, "execution": solanaExecution, "verified_existing": booleanValue,
	"solana_receipt":          object(map[string]jsonRule{"signature": solanaSignature, "period_start": instantValue, "period_end": instantValue, "mint": solanaAddress, "treasury": solanaAddress}),
	"reverted_transaction_id": solanaSignature, "expired_transaction_id": solanaSignature,
	"not_executed": booleanValue, "needs_qualification": booleanValue, "decline_code": textValue,
}))

// validatePullAttempt: the attempt a settled pull recorded names itself, its
// operation and the signature it settled.
func validatePullAttempt(p Profile, values []*string) error {
	raw := value(p, values, "rail_state")
	if raw == nil {
		return nil
	}
	var state struct {
		OperationID uuid.UUID           `json:"operation_id"`
		Execution   *observed.Execution `json:"solana_execution"`
	}
	if json.Unmarshal([]byte(*raw), &state) != nil || state.Execution == nil {
		return nil // its shape is the JSON rule's
	}
	e := state.Execution
	is := func(name, expected string) bool { v := value(p, values, name); return v != nil && *v == expected }
	if !is("rail", string(models.RailSolana)) || !is("id", e.AttemptID.String()) || state.OperationID != e.IntentID || !is("status", "succeeded") || !is("transaction_id", e.Signature) {
		return fmt.Errorf("solana pull attempt contradicts its execution")
	}
	return nil
}
