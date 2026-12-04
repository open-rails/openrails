package eventlog

import (
	"bytes"
	"encoding/json"
	"fmt"
	"regexp"
)

// Money fields a fact carries as integers are published as decimal strings,
// lossless for JavaScript readers, as the typed API does.
var moneyKeys = []string{"amount", "total", "overdue_amount", "amount_floor", "available_amount", "owed_amount",
	"accrual_rate_per_hour", "low_balance_amount", "old_amount", "new_amount", "amount_due", "amount_due_line", "alert_amount"}

// Id fields holding a bare UUID are published with their object's prefix.
var idPrefixes = map[string]string{
	"payment_id": "pay_", "product_id": "prod_", "subscription_id": "sub_", "invoice_id": "in_",
	"mandate_id": "mdt_", "price_migration_id": "pmig_", "from_product_id": "prod_", "to_product_id": "prod_",
}

var bareUUID = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)

// subjectPrefixes prefix an event's subject id by its type; other types are bare.
var subjectPrefixes = map[string]string{
	"payment": "pay_", "product": "prod_", "subscription": "sub_", "invoice": "in_", "checkout_session": "cs_",
	"mandate": "mdt_", "psp": "psp_", "incident": "inc_",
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

// PublicData is a payload as the log publishes it: money integers as strings,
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
