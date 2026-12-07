package nmi

import (
	"encoding/xml"
	"strings"
)

// unmarshalNMIXML decodes an NMI Query API XML payload strictly while
// supporting HTML named entities (such as &uuml;, &auml;, &szlig;, &ecirc;,
// &rsquo;, &nbsp;) and escaping bare unescaped ampersands (such as "AT&T")
// that live NMI responses emit in customer fields without an HTML DTD.
// Strict mode stays enabled so stray closing tags or truncated elements always
// fail loudly with *xml.SyntaxError instead of silently dropping records.
func unmarshalNMIXML(raw string, out any) error {
	dec := xml.NewDecoder(strings.NewReader(escapeBareAmpersands(raw)))
	dec.Strict = true
	dec.Entity = xml.HTMLEntity
	return dec.Decode(out)
}

func escapeBareAmpersands(raw string) string {
	if !strings.ContainsRune(raw, '&') {
		return raw
	}
	var b strings.Builder
	last := 0
	for i := 0; i < len(raw); i++ {
		if raw[i] != '&' || isXMLEntityRef(raw[i:]) {
			continue
		}
		if b.Len() == 0 {
			b.Grow(len(raw) + 16)
		}
		b.WriteString(raw[last:i])
		b.WriteString("&amp;")
		last = i + 1
	}
	if b.Len() == 0 {
		return raw
	}
	b.WriteString(raw[last:])
	return b.String()
}

// isXMLEntityRef reports whether s (starting at '&') begins with a valid named
// (&[A-Za-z][A-Za-z0-9]*;), decimal (&#[0-9]+;), or hex (&#x[0-9a-fA-F]+;)
// character/entity reference.
func isXMLEntityRef(s string) bool {
	if len(s) < 3 || s[0] != '&' {
		return false
	}
	semi := strings.IndexByte(s[1:min(len(s), 34)], ';')
	if semi <= 0 {
		return false
	}
	ref := s[1 : 1+semi]
	if ref[0] == '#' {
		if len(ref) < 2 {
			return false
		}
		if ref[1] == 'x' || ref[1] == 'X' {
			if len(ref) < 3 {
				return false
			}
			for i := 2; i < len(ref); i++ {
				c := ref[i]
				if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F')) {
					return false
				}
			}
			return true
		}
		for i := 1; i < len(ref); i++ {
			if ref[i] < '0' || ref[i] > '9' {
				return false
			}
		}
		return true
	}
	if !((ref[0] >= 'A' && ref[0] <= 'Z') || (ref[0] >= 'a' && ref[0] <= 'z')) {
		return false
	}
	for i := 1; i < len(ref); i++ {
		c := ref[i]
		if !((c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9')) {
			return false
		}
	}
	return true
}
