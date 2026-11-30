// Package failures aggregates a loop's per-row failures into one bounded
// error: a count per distinct cause and one example id each, however many
// rows fail. Per-row outcomes belong in findings or records, not in the
// error a job returns.
package failures

import (
	"fmt"
	"regexp"
	"strings"
)

// shown is how many causes an error names; the rest are counted.
const shown = 5

// causeLimit bounds one cause's text.
const causeLimit = 300

// Tally counts failures by cause.
type Tally struct {
	noun   string
	total  int
	causes []*cause
	index  map[string]*cause
}

type cause struct {
	text    string
	n       int
	example string
	err     error
}

// New tallies failures of noun (plural: "subscriptions").
func New(noun string) *Tally { return &Tally{noun: noun} }

// Add records id failing with err; a nil err adds nothing. err should not
// name id: rows failing alike share one cause.
func (t *Tally) Add(id string, err error) {
	if err == nil {
		return
	}
	text := Cause(err)
	if t.index == nil {
		t.index = map[string]*cause{}
	}
	c := t.index[text]
	if c == nil {
		c = &cause{text: text, example: id, err: err}
		t.index[text] = c
		t.causes = append(t.causes, c)
	}
	c.n++
	t.total++
}

// Len is how many rows failed.
func (t *Tally) Len() int {
	if t == nil {
		return 0
	}
	return t.total
}

// Err is nil without failures, else one error naming each cause with its
// count and an example id. errors.Is and errors.As see each cause's first
// error.
func (t *Tally) Err() error {
	if t == nil || t.total == 0 {
		return nil
	}
	return &Error{noun: t.noun, total: t.total, causes: append([]*cause(nil), t.causes...)}
}

// Error is a tally's failures.
type Error struct {
	noun   string
	total  int
	causes []*cause
}

func (e *Error) Error() string {
	var b strings.Builder
	fmt.Fprintf(&b, "%d %s failed: ", e.total, e.noun)
	for i, c := range e.causes {
		if i == shown {
			fmt.Fprintf(&b, "; and %d more causes", len(e.causes)-shown)
			break
		}
		if i > 0 {
			b.WriteString("; ")
		}
		fmt.Fprintf(&b, "%d × %s (e.g. %s)", c.n, c.text, c.example)
	}
	return b.String()
}

// Unwrap is each cause's first error.
func (e *Error) Unwrap() []error {
	out := make([]error, len(e.causes))
	for i, c := range e.causes {
		out[i] = c.err
	}
	return out
}

var (
	space   = regexp.MustCompile(`\s+`)
	address = regexp.MustCompile(`0x[0-9a-f]{6,}`)
)

// Cause is err's text as one bounded line: whitespace collapsed, memory
// addresses masked, cut at causeLimit runes.
func Cause(err error) string {
	text := address.ReplaceAllString(space.ReplaceAllString(strings.TrimSpace(err.Error()), " "), "0x…")
	if r := []rune(text); len(r) > causeLimit {
		text = string(r[:causeLimit]) + "…"
	}
	return text
}
