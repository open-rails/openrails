package eventlog

import (
	"bytes"
	"encoding/json"
	"fmt"
	"regexp"
	"strconv"

	"github.com/open-rails/openrails/internal/currency"
	"github.com/open-rails/openrails/internal/shared/moneyutil"
)

// Money fields of a fact, stored as strings of native units of the fact's
// currency and read as major-unit decimals (WireData).
var moneyKeys = []string{"amount", "total", "total_amount", "subtotal", "tax_amount", "refund_amount", "credit_amount", "applied_to_invoice_amount", "out_of_band_amount",
	"invoice_amount", "qualified_spend", "shortfall_amount",
	"overdue_amount", "amount_floor", "available_amount", "owed_amount",
	"accrual_rate_per_hour", "low_balance_amount", "old_amount", "new_amount", "amount_due", "amount_due_line", "alert_amount"}

// Id fields holding a bare UUID are published with their object's prefix.
var idPrefixes = map[string]string{
	"payment_id": "pay_", "refunded_payment_id": "pay_", "refund_payment_id": "pay_", "refund_action_id": "pin_", "payment_attempt_id": "att_",
	"payment_method_id": "pm_", "product_id": "prod_", "subscription_id": "sub_", "invoice_id": "in_",
	"mandate_id": "mdt_", "dispute_id": "dsp_", "credit_grant_id": "wgr_", "credit_note_id": "cn_",
	"commit_id": "cmt_", "installment_id": "cmi_",
	"discount_id":        "dsc_",
	"price_migration_id": "pmig_", "from_product_id": "prod_", "to_product_id": "prod_",
}

var bareUUID = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)

// subjectPrefixes prefix an event's subject id by its type; other types are bare.
var subjectPrefixes = map[string]string{
	"payment": "pay_", "payment_attempt": "att_", "payment_method": "pm_",
	"product": "prod_", "subscription": "sub_", "invoice": "in_", "checkout_session": "cs_",
	"mandate": "mdt_", "dispute": "dsp_", "credit_grant": "wgr_", "credit_note": "cn_", "commit": "cmt_", "psp": "psp_", "incident": "inc_",
}

// SubjectID is the public id of an event's subject.
func SubjectID(subjectType, id string) string {
	return subjectPrefixes[subjectType] + id
}

// Payload decodes a fact's JSON object, numbers kept as written. Empty is {}.
func Payload(raw []byte) (map[string]any, error) {
	out := map[string]any{}
	if len(bytes.TrimSpace(raw)) == 0 {
		return out, nil
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	if err := dec.Decode(&out); err != nil {
		return nil, fmt.Errorf("event log: payload is not an object: %w", err)
	}
	if out == nil {
		out = map[string]any{}
	}
	return out, nil
}

// PublicData is a payload as the log stores it: money integers as strings,
// bare ids prefixed. Other fields are kept as they are.
func PublicData(payload map[string]any) ([]byte, error) {
	for _, k := range moneyKeys {
		if n, ok := payload[k].(json.Number); ok {
			payload[k] = n.String()
		}
	}
	for k, prefix := range idPrefixes {
		if s, ok := payload[k].(string); ok && bareUUID.MatchString(s) {
			payload[k] = prefix + s
		}
	}
	return json.Marshal(payload)
}

// WireData is a stored payload as the log's readers get it: each money field
// a major-unit decimal of the payload's currency, at its scale in reg.
func WireData(reg currency.Registry, raw []byte) ([]byte, error) {
	payload, err := Payload(raw)
	if err != nil {
		return nil, err
	}
	code, _ := payload["currency"].(string)
	converted := false
	for _, k := range moneyKeys {
		v, ok := payload[k]
		if !ok || v == nil {
			continue
		}
		native, err := strconv.ParseInt(fmt.Sprint(v), 10, 64)
		if err != nil {
			return nil, fmt.Errorf("event log: %s %v is not an amount", k, v)
		}
		if code == "" {
			return nil, fmt.Errorf("event log: %s without a currency", k)
		}
		if payload[k], err = moneyutil.FormatWire(reg, native, code); err != nil {
			return nil, fmt.Errorf("event log: %s: %w", k, err)
		}
		converted = true
	}
	if !converted {
		return raw, nil
	}
	return json.Marshal(payload)
}
