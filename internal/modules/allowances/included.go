package allowances

import (
	"math"
	"slices"
	"time"

	"github.com/open-rails/openrails/catalog"
	"github.com/open-rails/openrails/internal/eventstore"
)

// An allowance with overage charge includes its meter's usage: usage that
// fits every charge allowance on the meter that gives the customer an amount
// is free, and the meter's metered price rates the rest; one at 0 for it
// includes and bounds nothing. What is included is decided in time order, a
// quarter hour of the event store's usage history at a time: each quarter
// hour's priced usage is included up to the least any of the meter's charge
// allowances has left then, and spends each of them whole. A fold or a
// posting decides the quarter hours before its instant and keeps where each
// allowance stood (Mark); a read decides the rest the same way and keeps
// nothing. A charge allowance's balance, as views show it, is derived from
// its own usage lines as any balance is (Settle); the two agree but for
// usage its meter's price leaves unpriced.

// Charge reports an allowance with overage charge.
func (d Definition) Charge() bool { return d.Overage == catalog.OverageCharge }

// Mark is where a charge allowance's walk over its meter's usage stood at
// Through: the window then, what it held at the window's start under its
// terms, and what the window used before Through.
type Mark struct {
	Through time.Time
	Stored
	Used int64
}

// Bucket is one quarter hour's priced usage of a meter.
type Bucket struct {
	At    time.Time
	Units int64
}

// Charged is a charge allowance on a meter at the terms its levels give the
// customer, the anchors of its windows, and where its walk resumes: its
// mark, else its stored grant, else Floor, before which no usage counts.
type Charged struct {
	Def     Definition
	Anchors Anchors
	Mark    *Mark
	Grant   *Stored
	Floor   time.Time
}

// Inclusion is what a walk of a meter's buckets decided: what of each
// bucket's usage is included (by index; nothing for a bucket before From,
// which was decided before), and each allowance's mark at the walk's
// through, when it moved past From.
type Inclusion struct {
	From     time.Time
	Included []int64
	Marks    map[string]Mark
}

// Include walks a meter's buckets, sorted by time, over its charge
// allowances at now: it decides each bucket at or after decided (the latest
// mark of any allowance on the meter) and the walks' own marks, and marks
// each allowance at through when through is past them.
func Include(charged []Charged, buckets []Bucket, decided, through, now time.Time) (Inclusion, error) {
	now = now.UTC()
	out := Inclusion{From: decided, Included: make([]int64, len(buckets)), Marks: map[string]Mark{}}
	for _, c := range charged {
		if c.Mark != nil && c.Mark.Through.After(out.From) {
			out.From = c.Mark.Through
		}
	}
	walks := make([]*includer, 0, len(charged))
	for _, c := range charged {
		in, err := newIncluder(c, buckets, now)
		if err != nil {
			return out, err
		}
		walks = append(walks, in)
	}
	marking := !through.IsZero() && through.After(out.From)
	mark := func() error {
		for _, in := range walks {
			if in.start.After(through) {
				continue
			}
			m, err := in.markAt(through)
			if err != nil {
				return err
			}
			out.Marks[in.c.Def.Key] = m
		}
		marking = false
		return nil
	}
	for i, b := range buckets {
		if marking && !b.At.Before(through) {
			if err := mark(); err != nil {
				return out, err
			}
		}
		room, counted := int64(math.MaxInt64), false
		for _, in := range walks {
			if b.At.Before(in.start) {
				continue
			}
			if err := in.reach(b.At); err != nil {
				return out, err
			}
			room, counted = min(room, max(subSat(in.w.bal, in.w.used), 0)), true
		}
		if counted && !b.At.Before(out.From) {
			out.Included[i] = min(max(b.Units, 0), room)
		}
		for _, in := range walks {
			if !b.At.Before(in.start) {
				in.w.used = addSat(in.w.used, max(b.Units, 0))
			}
		}
	}
	if marking {
		if err := mark(); err != nil {
			return out, err
		}
	}
	return out, nil
}

// includer is one charge allowance's walk over its meter's buckets: start
// is the first instant it counts, terms the customer's now.
type includer struct {
	c     Charged
	w     walk
	start time.Time
	now   time.Time
	terms Terms
}

func newIncluder(c Charged, buckets []Bucket, now time.Time) (*includer, error) {
	d := c.Def
	// Windows lie where Settle places them: a moving one on its grid.
	anchors := onGrid(d.UsagePeriod, c.Anchors)
	in := &includer{c: c, now: now, terms: d.Terms(), w: walk{d: d, t: d.Terms(), anchors: anchors, bal: d.Amount}}
	switch {
	case c.Mark != nil:
		in.w.t, in.w.bal, in.w.win, in.w.used = c.Mark.Terms, c.Mark.Balance, c.Mark.Window, c.Mark.Used
		in.start = c.Mark.Through
	case c.Grant != nil:
		in.w.t, in.w.bal, in.w.win = c.Grant.Terms, c.Grant.Balance, c.Grant.Window
		in.start = c.Grant.Window.StartsAt.Truncate(eventstore.HistoryBucket)
	case Never(d.UsagePeriod):
		in.w.win, in.start = Window{StartsAt: Epoch, Open: true}, c.Floor
	case FirstUse(d.UsagePeriod):
		in.w.win, in.start = Window{StartsAt: c.Floor}, c.Floor
	default:
		// From the window of its first counted use, else the current one.
		at := now
		if i := slices.IndexFunc(buckets, func(b Bucket) bool { return !b.At.Before(c.Floor) && b.Units > 0 }); i >= 0 {
			at = minTime(buckets[i].At, now)
		}
		w, err := Locate(d.UsagePeriod, anchors, at)
		if err != nil {
			return nil, err
		}
		in.w.win, in.start = w, c.Floor
		if from := w.StartsAt.Truncate(eventstore.HistoryBucket); in.start.Before(from) {
			in.start = from
		}
	}
	in.current()
	return in, nil
}

// reach brings the walk to a bucket at at: the windows that ended by then
// refresh, and a first-use window opens at it when none is open.
func (in *includer) reach(at time.Time) error {
	if err := in.w.to(at); err != nil {
		return err
	}
	if !in.w.win.Open {
		in.w.win = span(at, in.w.d.width())
	}
	in.current()
	return nil
}

// current moves the window now falls in to the customer's terms, as Settle
// moves the current window: by the difference in amount, at most to what a
// reset leaves.
func (in *includer) current() {
	w := in.w.win
	if in.w.t == in.terms || !w.Open || in.now.Before(w.StartsAt) || w.EndsAt != nil && !in.now.Before(*w.EndsAt) {
		return
	}
	in.w.bal = min(addSat(in.w.bal, subSat(in.terms.Amount, in.w.t.Amount)), in.terms.Most())
	in.w.t = in.terms
}

// markAt is where the walk stands at through, the walk itself unmoved.
func (in *includer) markAt(through time.Time) (Mark, error) {
	cp := *in
	if err := cp.w.to(through); err != nil {
		return Mark{}, err
	}
	cp.current()
	return Mark{Through: through, Stored: Stored{Key: in.c.Def.Key, Balance: cp.w.bal, Terms: cp.w.t, Window: cp.w.win}, Used: cp.w.used}, nil
}
