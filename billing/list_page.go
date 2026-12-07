package billing

import "encoding/json"

// DefaultPageLimit and MaxPageLimit bound PageRequest.Limit.
const (
	DefaultPageLimit = 50
	MaxPageLimit     = 500
)

// PageRequest asks for one page of a list: at most Limit items after Cursor.
// A zero Limit is DefaultPageLimit; an empty Cursor is the first page.
type PageRequest struct {
	Limit  int    `form:"limit"`
	Cursor string `form:"cursor"`
}

// ListPage is one page of a list, in the list's own invoice. HasMore reports
// whether another page follows; Next is the opaque cursor of the following
// page ("" marks the last page).
//
// On the wire it is {"data": [...], "has_more": bool, "next_cursor": string|null}:
// the one list envelope. data is never null.
type ListPage[T any] struct {
	Items   []T
	HasMore bool
	Next    string
}

type listPageJSON[T any] struct {
	Data       []T     `json:"data"`
	HasMore    bool    `json:"has_more"`
	NextCursor *string `json:"next_cursor"`
}

func (p ListPage[T]) MarshalJSON() ([]byte, error) {
	out := listPageJSON[T]{Data: p.Items, HasMore: p.HasMore || p.Next != ""}
	if out.Data == nil {
		out.Data = []T{}
	}
	if p.Next != "" {
		out.NextCursor = &p.Next
	}
	return json.Marshal(out)
}

func (p *ListPage[T]) UnmarshalJSON(raw []byte) error {
	var in listPageJSON[T]
	if err := json.Unmarshal(raw, &in); err != nil {
		return err
	}
	p.Items, p.HasMore, p.Next = in.Data, in.HasMore, ""
	if in.NextCursor != nil && *in.NextCursor != "" {
		p.Next = *in.NextCursor
		p.HasMore = true
	}
	return nil
}
