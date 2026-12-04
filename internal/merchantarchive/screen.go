package merchantarchive

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"

	"github.com/open-rails/openrails/internal/cardguard"
	"github.com/open-rails/openrails/internal/custodians"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/intents"
	"github.com/open-rails/openrails/internal/logx"
	"github.com/open-rails/openrails/internal/modules/payments"
	"github.com/open-rails/openrails/internal/modules/subscriptions"
	"github.com/open-rails/openrails/internal/rails"
)

// The content screen. SAQ A keeps card data out of OpenRails and an archive
// is one more door into its tables, so every value an archive carries is
// read in both directions before PostgreSQL sees it. A value that is not its
// column type as PostgreSQL writes it refuses the row: PostgreSQL's refusal
// would quote it into the server log. A card number (cardguard.ContainsPAN)
// or a secret (secretText) in any text refuses the export, and the restore as
// invalid_artifact. Text is a text column's value, a text[] element and every
// string, key and number of a JSON value; a new table or column is screened
// as it is archived. What an engine writes that may look card-like is exempt
// only at its own column and path, and only in its own form: identifiers
// below, columnShapes and operationShapes (shapes.go). payments.metadata is
// application metadata, copied verbatim.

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

// jsonText is the string at path in the row's JSON column, or "".
func (r row) jsonText(column string, path ...string) string {
	i := r.table.column(column)
	if i < 0 {
		return ""
	}
	v := r.json[i]
	for _, k := range path {
		m, _ := v.(map[string]any)
		v = m[k]
	}
	s, _ := v.(string)
	return s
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
	switch typ {
	case "text":
		return plainText
	case "text[]":
		return textArray
	case "jsonb", "json":
		return jsonText
	}
	return notText
}

// valueTypes hold each archived column type to its spelling in PostgreSQL's
// own output, under the archive's session settings (scope). An archived
// column of any other type fails the schema check.
var valueTypes = map[string]func(string) bool{
	"text":                     validText,
	"text[]":                   func(v string) bool { _, ok := arrayItems(v); return ok && validText(v) },
	"jsonb":                    validJSON,
	"json":                     validJSON,
	"uuid":                     uuidPattern.MatchString,
	"uuid[]":                   validUUIDArray,
	"timestamp with time zone": validInstant,
	"bigint":                   validInt(64),
	"integer":                  validInt(32),
	"smallint":                 validInt(16),
	"numeric":                  numericPattern.MatchString,
	"boolean":                  func(v string) bool { return v == "t" || v == "f" },
	"bytea":                    byteaPattern.MatchString,
}

var (
	uuidPattern    = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)
	numericPattern = regexp.MustCompile(`^-?(0|[1-9][0-9]*)(\.[0-9]+)?$`)
	byteaPattern   = regexp.MustCompile(`^\\x([0-9a-f]{2})*$`)
	e164           = regexp.MustCompile(`^\+[1-9][0-9]{1,14}$`)
)

// pgInstant is a timestamptz as PostgreSQL writes one in UTC.
const pgInstant = "2006-01-02 15:04:05.999999-07"

func validText(v string) bool { return utf8.ValidString(v) && !strings.ContainsRune(v, 0) }

func validInstant(v string) bool {
	t, err := time.Parse(pgInstant, v)
	return err == nil && strings.HasSuffix(v, "+00") && t.Format(pgInstant) == v
}

func validInt(bits int) func(string) bool {
	return func(v string) bool {
		n, err := strconv.ParseInt(v, 10, bits)
		return err == nil && strconv.FormatInt(n, 10) == v
	}
}

func validUUIDArray(v string) bool {
	items, ok := arrayItems(v)
	return ok && !slices.ContainsFunc(items, func(s string) bool { return !uuidPattern.MatchString(s) })
}

// validJSON is JSON PostgreSQL takes: valid UTF-8, no \u0000 and no unpaired
// surrogate. parseJSON reads the rest.
func validJSON(v string) bool {
	if !validText(v) {
		return false
	}
	for i := 0; i < len(v); i++ {
		if v[i] != '\\' {
			continue
		}
		i++
		if i >= len(v) || v[i] != 'u' {
			continue
		}
		code, ok := unicodeEscape(v, i+1)
		switch {
		case !ok || code == 0 || code >= 0xDC00 && code <= 0xDFFF:
			return false
		case code >= 0xD800 && code <= 0xDBFF:
			low, ok := unicodeEscape(v, i+7)
			if !ok || v[i+5] != '\\' || v[i+6] != 'u' || low < 0xDC00 || low > 0xDFFF {
				return false
			}
			i += 6
		}
		i += 4
	}
	return true
}

func unicodeEscape(v string, at int) (int, bool) {
	if at < 0 || at+4 > len(v) {
		return 0, false
	}
	n, err := strconv.ParseUint(v[at:at+4], 16, 16)
	return int(n), err == nil
}

// pgNumbers reports whether every number in v is spelled as PostgreSQL's
// jsonb writes one: digits, a sign and a fraction, never an exponent, so the
// screen reads the digits PostgreSQL would store.
func pgNumbers(v any) bool {
	switch x := v.(type) {
	case json.Number:
		return numericPattern.MatchString(x.String())
	case map[string]any:
		for _, item := range x {
			if !pgNumbers(item) {
				return false
			}
		}
	case []any:
		for _, item := range x {
			if !pgNumbers(item) {
				return false
			}
		}
	}
	return true
}

// opaque are JSON values an application writes and reads back unchanged.
var opaque = map[string]bool{"payments.metadata": true}

// identifiers are text columns that may hold an identifier the card scan
// would misread; what is left of a value without it is screened.
var identifiers = map[string]func(r row, v string) string{
	"price_psp_bindings.plan_id":        func(r row, v string) string { return withoutSolanaPlan(r.text("rail"), v) },
	"provider_intents.idempotency_key":  operationKey,
	"balance_transactions.source_id":    collectionKey,
	"payment_methods.rail_customer_ref": withoutVaultID,
	"payment_methods.rail_method_ref":   withoutVaultID,
}

func withoutVaultID(r row, v string) string {
	if derivedVaultID(r, v) {
		return ""
	}
	return v
}

// customerKeyKinds are the kind of customer payment key (payments.CustomerPaymentKey)
// each operation type is admitted under: a customer's subscription collection
// is admitted as a rebill.
var customerKeyKinds = map[string]string{
	intents.TypeInvoiceCollection:            intents.TypeInvoiceCollection,
	subscriptions.TypeManualRebill:           subscriptions.TypeManualRebill,
	subscriptions.TypeSubscriptionCollection: subscriptions.TypeManualRebill,
}

// operationKey is an operation's key without the digest of a customer payment
// key derived for this operation's type and its own customer, or the random
// tail of a retry of its own invoice's collection. Any other key is text.
func operationKey(r row, v string) string {
	typ := r.text("intent_type")
	switch typ {
	case intents.TypeRefund:
		// A refund's key ends in the digest of its caller's key, after the
		// payment it refunds (intents.RefundIdempotencyKey).
		payment, err := uuid.Parse(r.jsonText("payload", "original_payment_id"))
		prefix := "refund:" + payment.String() + ":"
		if err == nil && strings.HasPrefix(v, prefix) && sha256Hex(v[len(prefix):]) {
			return prefix
		}
	case intents.TypeProviderCancel:
		if r.text("rail") == string(models.RailNMI) {
			// A delete's key digests the schedule it deletes
			// (intents.NMIDeleteIdempotencyKey), perhaps for a destructive action.
			subscription, _ := uuid.Parse(r.text("subscription_id"))
			psp, _ := uuid.Parse(r.text("psp_id"))
			key := intents.NMIDeleteIdempotencyKey(subscription, psp, r.jsonText("payload", "rail_subscription_id"))
			if action, ok := strings.CutPrefix(v, key); ok && (action == "" || strings.HasPrefix(action, ":action:") && uuidPattern.MatchString(action[len(":action:"):])) {
				return key[:len(key)-64] + action
			}
		}
	}
	customer, _ := uuid.Parse(r.text("customer_id"))
	if customer == uuid.Nil {
		// A subscription's collection names its customer in its renewal.
		customer, _ = uuid.Parse(r.jsonText("payload", "renewal", "customer_id"))
	}
	if kind := customerKeyKinds[typ]; kind != "" && customer != uuid.Nil && payments.CustomerPaymentKeyValid(kind, customer, v) {
		return v[:len(v)-64]
	}
	invoice, _ := uuid.Parse(r.text("invoice_id"))
	if typ == intents.TypeInvoiceCollection && intents.InvoiceCollectionRetryKeyValid(invoice, v) {
		return v[:len(v)-32]
	}
	return v
}

// collectionKey is a balance transaction's source without the digest or the
// retry tail of its own invoice's collection key: the owed payment that
// collection settled.
func collectionKey(r row, v string) string {
	customer, _ := uuid.Parse(r.text("customer_id"))
	invoice, _ := uuid.Parse(r.text("invoice_id"))
	if r.text("source") != "invoice_charge" || r.text("operation") != "invoice_payment" || r.text("type") != "owed_payment" {
		return v
	}
	switch {
	case customer != uuid.Nil && payments.CustomerPaymentKeyValid(intents.TypeInvoiceCollection, customer, v):
		return v[:len(v)-64]
	case intents.InvoiceCollectionRetryKeyValid(invoice, v):
		return v[:len(v)-32]
	}
	return v
}

// screenedColumns are the text columns the screen names; readColumns every
// column it or a row check reads. CheckSchemaSnapshot holds both to the schema.
func screenedColumns() []string {
	names := slices.Collect(maps.Keys(identifiers))
	names = append(names, slices.Collect(maps.Keys(opaque))...)
	names = append(names, slices.Collect(maps.Keys(columnShapes))...)
	names = append(names, "provider_intents.payload", "provider_intents.result_evidence")
	slices.Sort(names)
	return names
}

var readColumns = []string{
	"price_psp_bindings.rail", "provider_intents.intent_type", "provider_intents.rail", "provider_intents.customer_id", "provider_intents.invoice_id",
	"provider_intents.subscription_id", "provider_intents.psp_id", "payment_methods.rail",
	"balance_transactions.customer_id", "balance_transactions.invoice_id", "balance_transactions.source", "balance_transactions.operation", "balance_transactions.type",
	"payment_methods.customer_id", "subscriptions.status", "subscriptions.rail", "subscriptions.collection_policy", "subscriptions.rail_subscription_id",
	"prices.public_id", "prices.key", "prices.revision",
	"subscriptions.terms_due_at", "subscriptions.terms_anchor_at", "subscriptions.terms_cadence_hours", "subscriptions.terms_cadence_months",
	"subscription_changes.from_due_at", "subscription_changes.from_anchor_at", "subscription_changes.from_cadence_hours", "subscription_changes.from_cadence_months",
}

// secretPrefixes are credentials' own prefixes, refused anywhere in text;
// logx.ContainsSecretKey reads the same shapes on a word boundary.
var secretPrefixes = []string{"sk_live_", "sk_test_", "rk_live_", "rk_test_", "whsec_"}

// safeText reports whether s holds neither a card number nor a secret.
func safeText(s string) bool { return !secretText(s) && !cardguard.ContainsPAN(s) }

func secretText(s string) bool {
	if strings.Contains(s, "-----BEGIN ") || logx.ContainsSecretKey(s) {
		return true
	}
	return slices.ContainsFunc(secretPrefixes, func(p string) bool { return strings.Contains(s, p) })
}

var errText = errors.New("a card number or a secret")

// inspect reads one row of t: every value as its type, then its text through
// the screen, then its table's row check. Its error names the column, never
// a value.
func (t *tablePlan) inspect(values []*string) error {
	r := row{table: t, values: values, json: make([]any, len(values))}
	for i, c := range t.Columns {
		if values[i] == nil {
			continue
		}
		valid := valueTypes[c.Type]
		if valid == nil || !valid(*values[i]) {
			return fmt.Errorf("%s.%s is no %s", t.Name, c.Name, c.Type)
		}
		if kindOf(c.Type) == jsonText {
			parsed, err := parseJSON(*values[i])
			if err == nil && !pgNumbers(parsed) {
				err = errors.New("a number PostgreSQL does not write so")
			}
			if err != nil {
				return fmt.Errorf("%s.%s: %w", t.Name, c.Name, err)
			}
			r.json[i] = parsed
		}
	}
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
				return fmt.Errorf("%s: %w", name, errText)
			}
		case textArray:
			items, _ := arrayItems(*v)
			if slices.ContainsFunc(items, func(s string) bool { return !safeText(s) }) {
				return fmt.Errorf("%s: %w", name, errText)
			}
		case jsonText:
			if opaque[name] {
				continue
			}
			if err := r.screenJSON(r.json[i], r.shapeOf(c.Name), nil); err != nil {
				return fmt.Errorf("%s: %w", name, err)
			}
		}
	}
	if check := rowChecks[t.Name]; check != nil {
		return check(r)
	}
	return nil
}

// shapeOf is the shape of the row's JSON column: a provider operation's by its
// type and rail (when a unified type's rails carry distinct shapes) or type,
// else its column's, else all text.
func (r row) shapeOf(column string) shape {
	if r.table.Name == "provider_intents" && (column == "payload" || column == "result_evidence") {
		typ := r.text("intent_type")
		rail := r.text("rail")
		if rail != "" {
			if s, ok := operationShapes[typ+"."+rail+"."+column]; ok {
				return s
			}
			if desc, ok := custodians.DescriptorOf(rail); ok && desc.CaptureMode != custodians.CaptureNone {
				if s, ok := operationShapes[typ+"."+string(desc.CaptureMode)+"."+column]; ok {
					return s
				}
			}
		}
		if s, ok := operationShapes[typ+"."+column]; ok {
			return s
		}
		return operationShapes[column]
	}
	return columnShapes[r.table.Name+"."+column]
}

// screenJSON screens v, the value of a key in parent, against s: every key,
// string and number, each leaf in its kind's own form.
func (r row) screenJSON(v any, s shape, parent map[string]any) error {
	switch x := v.(type) {
	case map[string]any:
		if s.fields == nil {
			if s.strict {
				return errors.New("an object where a value belongs")
			}
			s = open("")
		}
		for k, item := range x {
			if !safeText(k) {
				return errText
			}
			child, ok := s.fields[k]
			if !ok {
				child, ok = s.fields["*"]
			}
			if !ok && s.strict {
				return fmt.Errorf("%s is no key of its writers", quoteKey(k))
			}
			if err := r.screenJSON(item, child, x); err != nil {
				return fmt.Errorf("%s: %w", quoteKey(k), err)
			}
		}
	case []any:
		if s.fields == nil && s.kind != screened {
			return errors.New("an array where a value belongs")
		}
		for _, item := range x {
			if err := r.screenJSON(item, s, parent); err != nil {
				return err
			}
		}
	case string:
		if !r.safeLeaf(s.kind, x, false, parent) {
			return errText
		}
	case json.Number:
		if !r.safeLeaf(s.kind, x.String(), true, parent) {
			return errText
		}
	}
	return nil
}

func quoteKey(k string) string {
	if len(k) > 64 {
		return "an unknown key"
	}
	return strconv.Quote(k)
}

// safeLeaf screens a leaf of kind k: an exempt kind passes only in its own
// form, and anything else is text.
func (r row) safeLeaf(k leafKind, v string, number bool, parent map[string]any) bool {
	switch k {
	case amount:
		if decimal(v) {
			return true
		}
	case digest:
		if !number && sha256Hex(v) {
			return true
		}
	case plan:
		// A row's rail is bound to its PSP's by foreign key. A history entry
		// has none: its link's rail is held to the PSP it names after COPY
		// (validateHistoryPlans).
		rail := r.text("rail")
		if r.table.column("rail") < 0 {
			rail, _ = parent["rail"].(string)
		}
		if withoutSolanaPlan(rail, v) == "" {
			return true
		}
	case vault:
		if !number && derivedVaultID(r, v) {
			return true
		}
	case link:
		if !number {
			v = withoutSignature(v)
		}
	case phone:
		// An E.164 number after a + is no card, unless only a card has its
		// shape (cardguard.ContainsPhonePAN).
		if !number && e164.MatchString(v) {
			return !cardguard.ContainsPhonePAN(v)
		}
	}
	return safeText(v)
}

// derivedVaultPattern is the shape of the NMI vault and billing ids a server
// card entry derives (intents.CardVaultID): 18 digits, about 3.9% of which
// pass the card scan.
var derivedVaultPattern = regexp.MustCompile(`^[1-9][0-9]{17}$`)

// derivedVaultID reports a derived NMI gateway id in a row of an NMI rail.
func derivedVaultID(r row, v string) bool {
	return rails.IsNMI(models.Rail(r.text("rail"))) && derivedVaultPattern.MatchString(v)
}

// withoutSolanaPlan is a plan id without a Solana plan's: the Subscriptions
// program's u64 in decimal, about one in 27 of which passes the card scan.
func withoutSolanaPlan(rail, v string) string {
	if n, err := strconv.ParseUint(v, 10, 64); rail == "solana" && err == nil && strconv.FormatUint(n, 10) == v {
		return ""
	}
	return v
}

// signatureParam is a CCBill FlexForm link's signature: a SHA-256 digest,
// whose hex can hold a Luhn-valid digit run.
var signatureParam = regexp.MustCompile(`[?&]signature=[0-9a-f]{64}(?:[&#]|$)`)

// withoutSignature is a hosted page's link with its one signature cut out,
// the rest as written.
func withoutSignature(s string) string {
	m := signatureParam.FindStringIndex(s)
	if m == nil || strings.Count(s, "signature=") != 1 {
		return s
	}
	start := m[0] + 1
	return s[:start] + s[start+len("signature=")+64:]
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
			case c == 'x' && i < len(line) && isHexDigit(line[i]):
				v := hexValue(line[i])
				i++
				if i < len(line) && isHexDigit(line[i]) {
					v = v<<4 | hexValue(line[i])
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

func isHexDigit(c byte) bool {
	return c >= '0' && c <= '9' || c >= 'a' && c <= 'f' || c >= 'A' && c <= 'F'
}

// hexValue is the value of c, a hexadecimal digit.
func hexValue(c byte) byte {
	switch {
	case c <= '9':
		return c - '0'
	case c >= 'a':
		return c - 'a' + 10
	}
	return c - 'A' + 10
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
