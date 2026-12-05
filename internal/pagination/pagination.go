// Package pagination is the keyset-pagination helper behind billing.ListPage.
// A list handler reads Request.Page, decodes the cursor with Decode, fetches
// Fetch(limit) rows ordered by that position, and answers Cut(rows, limit,
// position).
package pagination

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"time"

	"github.com/google/uuid"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/shared/apperr"
)

// ErrInvalidCursor is a cursor this list did not issue (400 invalid_cursor).
var ErrInvalidCursor = apperr.New(http.StatusBadRequest, billing.CodeInvalidCursor, "the cursor is not one this list issued").WithParam("cursor")

// ErrInvalidLimit is a limit outside its list's Size (400 invalid_query).
var ErrInvalidLimit = apperr.New(http.StatusBadRequest, billing.CodeInvalidQuery, "limit is invalid").WithParam("limit")

// Size is a list's page sizes: Default when a request names no limit, at
// most Max.
type Size struct{ Default, Max int }

// Standard is the Size of every list that states none of its own.
var Standard = Size{Default: billing.DefaultPageLimit, Max: billing.MaxPageLimit}

// Limit is Standard.Limit.
func Limit(page billing.PageRequest) (int, error) { return Standard.Limit(page) }

// Fetch is Standard.Fetch.
func Fetch(limit int) int32 { return Standard.Fetch(limit) }

// Limit is the page size a request asks for: s.Default when it names none,
// ErrInvalidLimit outside 1..s.Max.
func (s Size) Limit(page billing.PageRequest) (int, error) {
	switch {
	case page.Limit == 0:
		return s.Default, nil
	case page.Limit < 1 || page.Limit > s.Max:
		return 0, ErrInvalidLimit
	}
	return page.Limit, nil
}

// Fetch is the row count a keyset query asks for: one more than the page, so
// Cut can tell whether another page follows without a count query. A limit
// outside 1..s.Max (Limit refuses it) asks for a full page.
func (s Size) Fetch(limit int) int32 {
	if limit < 1 || limit > s.Max {
		limit = s.Max
	}
	return int32(limit) + 1 // #nosec G115 -- bounded to 1..s.Max above
}

// Encode makes an opaque cursor from a keyset position: the ordering key of
// the last row of a page. Clients pass it back verbatim.
func Encode(position any) string {
	raw, err := json.Marshal(position)
	if err != nil {
		panic("pagination: unencodable cursor position: " + err.Error())
	}
	return base64.RawURLEncoding.EncodeToString(raw)
}

// Decode reads a cursor made by Encode into position and reports whether the
// request carried one. An empty cursor is the first page; anything else that
// is not a cursor is ErrInvalidCursor.
func Decode(cursor string, position any) (bool, error) {
	if cursor == "" {
		return false, nil
	}
	raw, err := base64.RawURLEncoding.DecodeString(cursor)
	if err != nil {
		return false, ErrInvalidCursor
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(position); err != nil {
		return false, ErrInvalidCursor
	}
	return true, nil
}

// Cut turns the rows of a query for Fetch(limit) rows into the page: the
// first limit rows, and the cursor of the next page when a further row came
// back. position is the ordering key of a row.
func Cut[T any](rows []T, limit int, position func(T) any) billing.ListPage[T] {
	if len(rows) <= limit {
		return billing.ListPage[T]{Items: rows}
	}
	return billing.ListPage[T]{Items: rows[:limit], HasMore: true, Next: Encode(position(rows[limit-1]))}
}

// Map converts a page's items, keeping its cursor.
func Map[T, U any](page billing.ListPage[T], convert func(T) U) billing.ListPage[U] {
	out := billing.ListPage[U]{Items: make([]U, len(page.Items)), HasMore: page.HasMore || page.Next != "", Next: page.Next}
	for i, item := range page.Items {
		out.Items[i] = convert(item)
	}
	return out
}

// MapErr is Map with a conversion that can fail: the first failure is
// returned.
func MapErr[T, U any](page billing.ListPage[T], convert func(T) (U, error)) (billing.ListPage[U], error) {
	out := billing.ListPage[U]{Items: make([]U, len(page.Items)), HasMore: page.HasMore || page.Next != "", Next: page.Next}
	for i, item := range page.Items {
		var err error
		if out.Items[i], err = convert(item); err != nil {
			return billing.ListPage[U]{}, err
		}
	}
	return out, nil
}

// TimeID is the usual keyset position: a list ordered by (time, id). Its
// query is
//
//	WHERE (sqlc.narg(after_at)::timestamptz IS NULL
//	       OR (created_at, id) < (sqlc.narg(after_at), sqlc.narg(after_id)))
//	ORDER BY created_at DESC, id DESC
//	LIMIT @fetch
//
// with After's values as the two nullable arguments.
type TimeID struct {
	At time.Time `json:"t"`
	ID uuid.UUID `json:"i"`
}

// After reads a TimeID cursor as a keyset query's nullable arguments: both
// nil on the first page.
func After(cursor string) (at *time.Time, id *uuid.UUID, err error) {
	var position TimeID
	present, err := Decode(cursor, &position)
	if err != nil || !present {
		return nil, nil, err
	}
	if position.At.IsZero() || position.ID == uuid.Nil {
		return nil, nil, ErrInvalidCursor
	}
	return &position.At, &position.ID, nil
}

// SortedTimeID is a TimeID in one of a list's several invoices; its cursor
// names the invoice, so a cursor of another invoice is refused.
type SortedTimeID struct {
	Sort string    `json:"s"`
	At   time.Time `json:"t"`
	ID   uuid.UUID `json:"i"`
}

// AfterSorted reads a SortedTimeID cursor of order sort as a keyset query's
// nullable arguments: both nil on the first page.
func AfterSorted(cursor, sort string) (at *time.Time, id *uuid.UUID, err error) {
	var position SortedTimeID
	present, err := Decode(cursor, &position)
	if err != nil || !present {
		return nil, nil, err
	}
	if position.Sort != sort || position.At.IsZero() || position.ID == uuid.Nil {
		return nil, nil, ErrInvalidCursor
	}
	return &position.At, &position.ID, nil
}

// IDs is a list's named ids as a list reads them: at most
// billing.MaxBatchItems, none empty, without repeats; nil when none is
// named. A refusal is 400 invalid_query on param.
func IDs[T interface {
	comparable
	IsZero() bool
}](param string, ids []T) ([]T, error) {
	if len(ids) == 0 {
		return nil, nil
	}
	if len(ids) > billing.MaxBatchItems {
		return nil, apperr.New(http.StatusBadRequest, billing.CodeInvalidQuery, fmt.Sprintf("%s names at most %d ids", param, billing.MaxBatchItems)).WithParam(param)
	}
	out := make([]T, 0, len(ids))
	seen := make(map[T]bool, len(ids))
	for _, id := range ids {
		if id.IsZero() {
			return nil, apperr.New(http.StatusBadRequest, billing.CodeInvalidQuery, param+" holds an empty id").WithParam(param)
		}
		if !seen[id] {
			seen[id] = true
			out = append(out, id)
		}
	}
	return out, nil
}
