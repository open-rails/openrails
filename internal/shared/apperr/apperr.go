// Package apperr is the service-layer error model: a refusal carries the HTTP
// status and stable wire code a handler answers with, so classification never
// reads a human message. It is the server-side twin of billing.StatusError
// and classifies exactly like the StatusError a Client receives for it.
//
// It also provides Tally for aggregating a loop's per-row failures into one
// bounded error: a count per distinct cause and one example id each, however
// many rows fail. Per-row outcomes belong in findings or records, not in the
// error a job returns.
package apperr

import (
	"errors"
	"fmt"
	"net/http"
	"strings"

	"github.com/open-rails/openrails/billing"
)

// Error is a typed refusal. Status and Code are frozen contract; Message is
// diagnostic and free to change; Param names the offending field when known;
// Metadata carries what the code documents (revision_mismatch: revision).
type Error struct {
	Status   int
	Code     billing.ErrorCode
	Message  string
	Param    string
	Metadata map[string]any
}

// New declares a refusal sentinel. Wrap it with %w to add call-site detail.
func New(status int, code billing.ErrorCode, message string) *Error {
	return &Error{Status: status, Code: code, Message: message}
}

// Invalidf is an ad-hoc request-validation refusal (400, invalid_param).
func Invalidf(format string, args ...any) *Error {
	return &Error{Status: http.StatusBadRequest, Code: billing.CodeInvalidParam, Message: fmt.Sprintf(format, args...)}
}

// Conflictf is an ad-hoc state-conflict refusal (409, resource_conflict).
func Conflictf(format string, args ...any) *Error {
	return &Error{Status: http.StatusConflict, Code: billing.CodeResourceConflict, Message: fmt.Sprintf(format, args...)}
}

// ItemParam names field of the i-th item of a batch: items[i].field.
func ItemParam(i int, field string) string { return fmt.Sprintf("items[%d].%s", i, field) }

// StripSingleItemParam removes the "items[0]." prefix from an *Error's Param
// when a single-resource endpoint delegates validation to its batch sibling.
func StripSingleItemParam(err error) error {
	var e *Error
	if errors.As(err, &e) && strings.HasPrefix(e.Param, "items[0].") {
		return e.WithParam(strings.TrimPrefix(e.Param, "items[0]."))
	}
	return err
}

// WithParam returns a copy naming the offending request field.
func (e *Error) WithParam(param string) *Error {
	out := *e
	out.Param = param
	return &out
}

// WithMetadata returns a copy carrying the code's documented metadata.
func (e *Error) WithMetadata(metadata map[string]any) *Error {
	out := *e
	out.Metadata = metadata
	return &out
}

func (e *Error) Error() string {
	if e.Message != "" {
		return e.Message
	}
	return string(e.Code)
}

// ErrorCode is the wire error code.
func (e *Error) ErrorCode() billing.ErrorCode { return e.Code }

// Is matches another refusal with the same status and code, and every root
// openrails class sentinel (ErrInvalid, ErrNotFound, ErrConflict, ...) the
// equivalent StatusError matches.
func (e *Error) Is(target error) bool {
	if other, ok := target.(*Error); ok {
		return other.Status == e.Status && other.Code == e.Code
	}
	return (&billing.StatusError{Status: e.Status, ErrorDetails: billing.ErrorDetails{Code: e.Code}}).Is(target)
}
