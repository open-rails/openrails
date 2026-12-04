package merchantarchive

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/google/uuid"

	"github.com/open-rails/openrails/internal/cardguard"
	"github.com/open-rails/openrails/internal/db/models"
)

// The content screen. SAQ A keeps card data out of OpenRails and an archive
// is one more door into its tables, so every text value an archive carries is
// screened, in both directions: a card number (cardguard.ContainsPAN) or a
// secret (a PEM block, a Stripe secret key) refuses the export, and refuses
// the restore as invalid_artifact. Text is a text column's value, a text[]
// element and every string of a JSON value, its keys included; a new table or
// column is screened as it is archived. Numbers, uuids, instants and bytea are
// not text. What an engine writes that may look card-like is exempt by name,
// and only in its own shape: identifiers, digestKeys, numericKeys, plan_id,
// checkout_url and phone below. Application metadata (opaque) is copied
// verbatim.

// row is one archived row: its table's archived columns' values, NULL as nil,
// and each JSON column's parsed value.
type row struct {
	table  *tablePlan
	values []*string
	json   []any
}

func (r row) value(name string) *string {
	if i := r.table.column(name); i >= 0 {
		return r.values[i]
	}
	return nil
}

func (r row) text(name string) string {
	if v := r.value(name); v != nil {
		return *v
	}
	return ""
}

type textKind int

const (
	notText textKind = iota
	plainText
	textArray
	jsonText
)

// kindOf is how the screen reads a column of PostgreSQL type typ.
func kindOf(typ string) textKind {
	base, array := strings.CutSuffix(typ, "[]")
	text := base == "text" || base == "citext" || strings.HasPrefix(base, "character")
	switch {
	case array && (text || base == "jsonb" || base == "json"):
		return textArray
	case base == "jsonb" || base == "json":
		return jsonText
	case text:
		return plainText
	}
	return notText
}

// opaque are JSON values an application writes and reads back unchanged.
var opaque = map[string]bool{"payments.metadata": true}

// identifiers are text columns that may hold an identifier the card scan
// would misread; what is left of a value without it is screened.
var identifiers = map[string]func(r row, v string) string{
	"price_psp_bindings.plan_id":       func(r row, v string) string { return withoutSolanaPlan(r.text("rail"), v) },
	"provider_intents.idempotency_key": func(_ row, v string) string { return withoutKeyDigest(v) },
	"balance_transactions.source_id":   func(_ row, v string) string { return withoutKeyDigest(v) },
}

// digestKeys hold a SHA-256 in lowercase hex; numericKeys a number written as
// a decimal string: an amount, a count, a height.
var (
	digestKeys  = keySet("request_fingerprint accepted_token_hash payload_sha256 renewal_terms_sha256")
	numericKeys = keySet("amount recurring_amount credit amount_minor refunded_amount_minor amount_paid charged_amount min_amount max_amount " +
		"unit_amount maximum_amount flat_amount token_amount amount_base_units plan_created_at built_valid_height interval_hours period_hours")
)

// rowChecks hold a row of their table to what its writers write, in both
// directions.
var rowChecks = map[string]func(row) error{
	"payment_methods":  checkCapture,
	"provider_intents": checkOperation,
}

// screenedColumns are the columns the screen names, for CheckSchemaSnapshot.
func screenedColumns() []string {
	names := slices.Collect(maps.Keys(identifiers))
	names = append(names, slices.Collect(maps.Keys(opaque))...)
	names = append(names, "payment_methods.capture", "provider_intents.payload", "provider_intents.result_evidence")
	slices.Sort(names)
	return names
}

func keySet(names string) map[string]bool {
	set := map[string]bool{}
	for _, n := range strings.Fields(names) {
		set[n] = true
	}
	return set
}

// safeText reports whether s holds neither a card number nor a secret.
func safeText(s string) bool { return !secretText(s) && !cardguard.ContainsPAN(s) }

func secretText(s string) bool {
	return strings.Contains(s, "-----BEGIN ") || strings.Contains(s, "sk_live_") || strings.Contains(s, "sk_test_")
}

func refusedText(column string) error {
	return fmt.Errorf("a card number or a secret in %s", column)
}

// inspect screens one row of t and checks its table's rules. Its error names
// the column, never a value.
func (t *tablePlan) inspect(values []*string) error {
	r := row{table: t, values: values, json: make([]any, len(values))}
	for i, c := range t.Columns {
		v := values[i]
		if v == nil {
			continue
		}
		name := t.Name + "." + c.Name
		switch kindOf(c.Type) {
		case plainText:
			s := *v
			if without := identifiers[name]; without != nil {
				s = without(r, s)
			}
			if !safeText(s) {
				return refusedText(name)
			}
		case textArray:
			items, ok := arrayItems(*v)
			if !ok {
				return fmt.Errorf("%s is not a one-dimensional array", name)
			}
			for _, item := range items {
				if !safeText(item) {
					return refusedText(name)
				}
			}
		case jsonText:
			if opaque[name] {
				continue
			}
			parsed, err := parseJSON(*v)
			if err != nil {
				return fmt.Errorf("%s: %w", name, err)
			}
			if !r.screenJSON(parsed, "", nil) {
				return refusedText(name)
			}
			r.json[i] = parsed
		}
	}
	if check := rowChecks[t.Name]; check != nil {
		return check(r)
	}
	return nil
}

// screenJSON screens v, the value of key in parent: every object key, and
// every string but an exempt one.
func (r row) screenJSON(v any, key string, parent map[string]any) bool {
	switch x := v.(type) {
	case string:
		return r.screenJSONString(key, x, parent)
	case map[string]any:
		for k, item := range x {
			if !safeText(k) || !r.screenJSON(item, k, x) {
				return false
			}
		}
	case []any:
		for _, item := range x {
			if !r.screenJSON(item, key, parent) {
				return false
			}
		}
	}
	return true
}

func (r row) screenJSONString(key, v string, parent map[string]any) bool {
	switch {
	case digestKeys[key] && sha256Hex(v), numericKeys[key] && decimal(v):
		return true
	case key == "plan_id":
		rail, _ := parent["rail"].(string)
		if rail == "" {
			rail = r.text("rail")
		}
		v = withoutSolanaPlan(rail, v)
	case key == "checkout_url":
		v = withoutSignature(v)
	case key == "phone":
		// An E.164 number after a + is no card.
		return !secretText(v) && !cardguard.ContainsPhonePAN(v)
	}
	return safeText(v)
}

// withoutSolanaPlan is a plan id without a Solana plan's: the Subscriptions
// program's u64 in decimal, about one in 27 of which passes the card scan.
func withoutSolanaPlan(rail, v string) string {
	if n, err := strconv.ParseUint(v, 10, 64); rail == "solana" && err == nil && strconv.FormatUint(n, 10) == v {
		return ""
	}
	return v
}

// engineKey is a key the engine derives: a customer's payment key ends in the
// SHA-256 of the customer's own key, an invoice collection's retry in random
// bytes, both in lowercase hex.
var engineKey = regexp.MustCompile(`^([a-z_]+:customer:[0-9a-f-]{36}:)[0-9a-f]{64}$|^([a-z_]+:[0-9a-f-]{36}:retry:)[0-9a-f]{32}$`)

func withoutKeyDigest(v string) string {
	if m := engineKey.FindStringSubmatch(v); m != nil {
		return m[1] + m[2]
	}
	return v
}

// withoutSignature is a hosted page's link without its one signature: a
// CCBill FlexForm link is signed with a SHA-256 digest, whose hex can hold a
// Luhn-valid digit run.
func withoutSignature(s string) string {
	link, err := url.Parse(s)
	if err != nil {
		return s
	}
	query, err := url.ParseQuery(link.RawQuery)
	if err != nil || len(query["signature"]) != 1 || !sha256Hex(query.Get("signature")) {
		return s
	}
	query.Del("signature")
	link.RawQuery = query.Encode()
	return link.String()
}

func sha256Hex(s string) bool {
	if len(s) != 64 {
		return false
	}
	for i := range len(s) {
		if c := s[i]; (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}

// decimal reports a canonical decimal integer.
func decimal(s string) bool {
	if n, err := strconv.ParseInt(s, 10, 64); err == nil {
		return strconv.FormatInt(n, 10) == s
	}
	n, err := strconv.ParseUint(s, 10, 64)
	return err == nil && strconv.FormatUint(n, 10) == s
}

// checkCapture: a card capture moves only once it ended, and only its
// nonsecret binding, as the purchase service's own decoder reads one. An open
// capture holds the SDK authorization, sealed for this deployment alone.
func checkCapture(r row) error {
	raw := r.value("capture")
	if raw == nil {
		return nil
	}
	refused := errors.New("payment_methods.capture is an open card capture, or no capture")
	var capture models.CardCapture
	if json.Unmarshal([]byte(*raw), &capture) != nil {
		return refused
	}
	merchant, _ := uuid.Parse(r.text("merchant_id"))
	customer, _ := uuid.Parse(r.text("customer_id"))
	status := models.CardCaptureExpired
	if capture.PaymentMethodID != uuid.Nil {
		status = models.CardCaptureSucceeded
	}
	if _, err := models.DecodeCardCapture([]byte(*raw), merchant, customer, capture.PSPID, status, &capture.ExpiresAt); err != nil {
		return refused
	}
	return nil
}

// checkOperation holds a provider operation's payload and evidence to the
// keys its writers write (operationShapes).
func checkOperation(r row) error {
	typ := r.text("intent_type")
	for _, column := range []string{"payload", "result_evidence"} {
		i := r.table.column(column)
		if i < 0 || r.json[i] == nil {
			continue
		}
		s, ok := operationShapes[typ+"."+column]
		if !ok {
			s = operationShapes[column]
		}
		if err := s.check(r.json[i]); err != nil {
			return fmt.Errorf("provider_intents.%s: %w", column, err)
		}
	}
	return nil
}

// decodeCopyRow reads one line of PostgreSQL's COPY text format: n fields
// split by tabs, \N for NULL, each escape decoded as COPY FROM decodes it, so
// the screen reads what PostgreSQL stores. COPY TO never writes a trailing
// backslash or \., so neither is read.
func decodeCopyRow(line string, n int) ([]*string, error) {
	values := make([]*string, 0, n)
	var b strings.Builder
	for i := 0; ; i++ {
		b.Reset()
		start := i
		for i < len(line) && line[i] != '\t' {
			c := line[i]
			i++
			if c != '\\' {
				b.WriteByte(c)
				continue
			}
			if i >= len(line) {
				return nil, errors.New("COPY row ends in a backslash")
			}
			c = line[i]
			i++
			switch {
			case c == '.':
				return nil, errors.New("COPY row holds an end-of-data marker")
			case c >= '0' && c <= '7':
				v := c - '0'
				for k := 0; k < 2 && i < len(line) && line[i] >= '0' && line[i] <= '7'; k++ {
					v = v<<3 | (line[i] - '0')
					i++
				}
				b.WriteByte(v)
			case c == 'x' && i < len(line) && hexDigit(line[i]) >= 0:
				v := byte(hexDigit(line[i]))
				i++
				if i < len(line) && hexDigit(line[i]) >= 0 {
					v = v<<4 | byte(hexDigit(line[i]))
					i++
				}
				b.WriteByte(v)
			default:
				if e, ok := copyEscapes[c]; ok {
					c = e
				}
				b.WriteByte(c)
			}
		}
		if line[start:i] == `\N` {
			values = append(values, nil)
		} else {
			values = append(values, new(b.String()))
		}
		if i >= len(line) {
			break
		}
	}
	if len(values) != n {
		return nil, fmt.Errorf("COPY row has %d fields, not %d", len(values), n)
	}
	return values, nil
}

// copyEscapes are COPY's escapes for control characters; any other escaped
// character stands for itself.
var copyEscapes = map[byte]byte{'b': '\b', 'f': '\f', 'n': '\n', 'r': '\r', 't': '\t', 'v': '\v'}

func hexDigit(c byte) int {
	switch {
	case c >= '0' && c <= '9':
		return int(c - '0')
	case c >= 'a' && c <= 'f':
		return int(c-'a') + 10
	case c >= 'A' && c <= 'F':
		return int(c-'A') + 10
	}
	return -1
}

// encodeCopyField writes v in COPY text format.
func encodeCopyField(v *string) string {
	if v == nil {
		return `\N`
	}
	return copyEscaper.Replace(*v)
}

var copyEscaper = strings.NewReplacer(`\`, `\\`, "\t", `\t`, "\n", `\n`, "\r", `\r`)

// arrayItems reads a one-dimensional array literal as PostgreSQL writes one:
// its members, a NULL member left out. Dimensions, nesting and whitespace
// outside quotes are refused.
func arrayItems(v string) ([]string, bool) {
	if len(v) < 2 || v[0] != '{' || v[len(v)-1] != '}' {
		return nil, false
	}
	v = v[1 : len(v)-1]
	var items []string
	for v != "" {
		var item strings.Builder
		quoted := v[0] == '"'
		if quoted {
			v = v[1:]
		}
		closed := !quoted
		for v != "" {
			c := v[0]
			if c == '\\' {
				if len(v) < 2 {
					return nil, false
				}
				item.WriteByte(v[1])
				v = v[2:]
				continue
			}
			if quoted && c == '"' {
				v = v[1:]
				closed = true
				break
			}
			if !quoted && c == ',' {
				break
			}
			if !quoted && strings.IndexByte("{}\" \t\n\r\v\f", c) >= 0 {
				return nil, false
			}
			item.WriteByte(c)
			v = v[1:]
		}
		if !closed || !quoted && item.Len() == 0 {
			return nil, false
		}
		if quoted || !strings.EqualFold(item.String(), "NULL") {
			items = append(items, item.String())
		}
		if v == "" {
			return items, true
		}
		if v[0] != ',' || len(v) == 1 {
			return nil, false
		}
		v = v[1:]
	}
	return items, true
}

// parseJSON reads one JSON value, numbers as json.Number. A duplicate key is
// refused: PostgreSQL would keep only the last, and the screen reads both.
func parseJSON(raw string) (any, error) {
	d := json.NewDecoder(strings.NewReader(raw))
	d.UseNumber()
	v, err := readJSON(d, 0)
	if err != nil {
		return nil, errors.New("invalid JSON")
	}
	if _, err := d.Token(); err != io.EOF {
		return nil, errors.New("trailing JSON")
	}
	return v, nil
}

func readJSON(d *json.Decoder, depth int) (any, error) {
	if depth > 64 {
		return nil, errors.New("JSON too deep")
	}
	t, err := d.Token()
	if err != nil {
		return nil, err
	}
	delim, ok := t.(json.Delim)
	if !ok {
		return t, nil
	}
	switch delim {
	case '{':
		m := map[string]any{}
		for d.More() {
			k, err := d.Token()
			if err != nil {
				return nil, err
			}
			key, ok := k.(string)
			if !ok {
				return nil, errors.New("invalid key")
			}
			if _, dup := m[key]; dup {
				return nil, errors.New("duplicate key")
			}
			v, err := readJSON(d, depth+1)
			if err != nil {
				return nil, err
			}
			m[key] = v
		}
		_, err = d.Token()
		return m, err
	case '[':
		a := []any{}
		for d.More() {
			v, err := readJSON(d, depth+1)
			if err != nil {
				return nil, err
			}
			a = append(a, v)
		}
		_, err = d.Token()
		return a, err
	}
	return nil, errors.New("invalid delimiter")
}
