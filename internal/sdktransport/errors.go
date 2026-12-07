package sdktransport

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/open-rails/openrails/billing"
)

// maxErrorMessageBytes bounds the excerpt taken from an unrecognized (non-
// envelope) error body before it becomes a StatusError message.
const maxErrorMessageBytes = 512

// StatusErrorFromBody decodes the one canonical error envelope, with the
// request id and Retry-After header names. Foreign proxy responses retain a
// bounded diagnostic excerpt but never gain a machine code.
func StatusErrorFromBody(status int, header http.Header, raw []byte) *billing.StatusError {
	var envelope struct {
		Error *billing.ErrorDetails `json:"error"`
	}
	out := &billing.StatusError{
		Status:       status,
		ErrorDetails: billing.ErrorDetails{Message: ExcerptErrorBody(raw)},
		RetryAfter:   header.Get("Retry-After"),
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	if err := decoder.Decode(&envelope); err == nil && envelope.Error != nil {
		var extra any
		if decoder.Decode(&extra) == io.EOF {
			out.ErrorDetails = *envelope.Error
		}
	}
	if out.Code == "" {
		// A host's own router answers a path or method it routes nowhere in
		// its own words (an embedded mount): the miss is still the registry's.
		switch status {
		case http.StatusNotFound:
			out.Code = billing.CodeRouteNotFound
		case http.StatusMethodNotAllowed:
			out.Code = billing.CodeMethodNotAllowed
		}
		if info, ok := billing.LookupErrorCode(out.Code); ok {
			out.Type = info.Type
		}
	}
	if out.RequestID == "" {
		out.RequestID = header.Get("X-Request-ID")
	}
	return out
}

// ExcerptErrorBody turns an opaque error body into a safe, single-line excerpt:
// it strips control characters (collapsing runs of whitespace), trims, and
// truncates to maxErrorMessageBytes with an ellipsis.
func ExcerptErrorBody(raw []byte) string {
	if len(raw) == 0 {
		return ""
	}
	var b strings.Builder
	b.Grow(len(raw))
	prevSpace := false
	for _, r := range string(raw) {
		if r == '\uFFFD' {
			continue
		}
		if r == '\n' || r == '\r' || r == '\t' || unicode.IsControl(r) || unicode.IsSpace(r) {
			if !prevSpace {
				b.WriteByte(' ')
				prevSpace = true
			}
			continue
		}
		b.WriteRune(r)
		prevSpace = false
	}
	msg := strings.TrimSpace(b.String())
	if len(msg) > maxErrorMessageBytes {
		cut := maxErrorMessageBytes
		for cut > 0 && !utf8.RuneStart(msg[cut]) {
			cut--
		}
		msg = strings.TrimSpace(msg[:cut]) + "…"
	}
	return msg
}
