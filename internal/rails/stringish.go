package rails

import (
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
)

// Stringish handles inconsistent rail webhook payload encoding where
// identifiers or codes might be transmitted as JSON strings or bare numbers.
type Stringish string

// UnmarshalJSON normalizes string, number, boolean, or null payloads into Stringish.
func (s *Stringish) UnmarshalJSON(data []byte) error {
	if len(data) == 0 {
		return nil
	}
	if string(data) == "null" {
		*s = ""
		return nil
	}
	if data[0] == '"' {
		var str string
		if err := json.Unmarshal(data, &str); err != nil {
			return err
		}
		*s = Stringish(str)
		return nil
	}
	// UseNumber keeps a bare JSON number as its literal digits: decoding into
	// `any` yields float64, which mangles an id past 2^53 and would route a
	// webhook to the wrong subscription. Amounts never round-trip through float.
	dec := json.NewDecoder(strings.NewReader(string(data)))
	dec.UseNumber()
	var raw any
	if err := dec.Decode(&raw); err != nil {
		return err
	}
	switch v := raw.(type) {
	case json.Number:
		*s = Stringish(trimTrailingZeroFraction(v.String()))
	case bool:
		*s = Stringish(strconv.FormatBool(v))
	default:
		*s = Stringish(fmt.Sprint(v))
	}
	return nil
}

// trimTrailingZeroFraction normalizes "12.0" to "12" so a number-encoded
// identifier compares equal however the rail wrote it. Purely textual — the
// digits are never reinterpreted through a float.
func trimTrailingZeroFraction(text string) string {
	dot := strings.IndexByte(text, '.')
	if dot < 0 || strings.ContainsAny(text, "eE") {
		return text
	}
	if strings.Trim(text[dot+1:], "0") != "" {
		return text
	}
	return text[:dot]
}

// String returns the raw string value.
func (s Stringish) String() string {
	return string(s)
}

// Trimmed returns the value without surrounding whitespace.
func (s Stringish) Trimmed() string {
	return strings.TrimSpace(string(s))
}

// IsEmpty reports whether the value is blank after trimming.
func (s Stringish) IsEmpty() bool {
	return strings.TrimSpace(string(s)) == ""
}
