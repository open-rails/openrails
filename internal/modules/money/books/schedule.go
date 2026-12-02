package books

import (
	"context"
	"fmt"
		"time"

	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/modules/money/revenue"
)

// The general ledger's operations, the first part of each posting's
// coordinate.
const (
	OpCash        Operation = "cash"
	OpApplication Operation = "application"
	OpRecognition Operation = "recognition"
	OpTermination Operation = "termination"
	// OpReinstatement takes back revenue an early end forfeited once that end
	// is undone or moved later.
	OpReinstatement Operation = "reinstatement"
)

// Method is how a revenue schedule recognises.
type Method string

const (
	// Ratable recognises by elapsed service.
	Ratable Method = "ratable"
	// PointInTime recognises everything at the application.
	PointInTime Method = "point_in_time"
)

// Service is the service a line sells (revenue.Service).
type Service = revenue.Service

func share(f, num, den int64) int64 { return revenue.Share(f, num, den) }

func spread(amount int64, weights []int64) []int64 { return revenue.Spread(amount, weights) }

// MonthStart is where the accounting month that holds t ends (revenue.MonthStart).
func MonthStart(t time.Time, loc *time.Location) time.Time { return revenue.MonthStart(t, loc) }

// schedule is a revenue schedule's terms and progress.
type schedule struct {
	service    Service
	funded     int64
	recognized int64
	through    time.Time
	ended      *time.Time
	// reinstatements counts forfeits taken back: the generation of the
	// termination and reinstatement coordinates.
	reinstatements int
	// forfeited is what of recognized an early end forfeited and no undone
	// end took back: all an undone end reinstates.
	forfeited int64
}

// recognition is one posting a schedule owes: amount from deferred revenue,
// at the instant its coordinate names (in its generation, for a termination
// or reinstatement), dated when it takes effect.
type recognition struct {
	op     Operation
	at     time.Time
	gen    int
	dated  time.Time
	amount int64
}

func scheduleOf(row gen.BillingRevenueSchedule) schedule {
	s := schedule{service: Service{Starts: row.ServiceStartsAt, Ends: row.ServiceEndsAt}, funded: row.Funded,
		recognized: row.RecognizedNet, through: row.RecognizedThroughAt, ended: row.EndedAt, reinstatements: int(row.Reinstatements), forfeited: row.Forfeited}
	if row.ServiceMonths != nil {
		s.service.Months = int(*row.ServiceMonths)
	}
	return s
}

// end is where recognition stops: the service's end, or its early end.
func (s *schedule) end() time.Time {
	if s.ended != nil && s.ended.Before(s.service.Ends) {
		return *s.ended
	}
	return s.service.Ends
}

func (s *schedule) earn(steps []recognition, op Operation, at, dated time.Time, target int64) []recognition {
	if amount := target - s.recognized; amount > 0 {
		steps = append(steps, recognition{op: op, at: at, gen: s.reinstatements, dated: dated, amount: amount})
		s.recognized = target
	}
	return steps
}

// catchUp recognises at the application what the service earned by then, in
// one posting dated then: recognition starts at payment. A service already
// over is recognised whole, its early end forfeiting the rest.
func (s *schedule) catchUp(at time.Time, loc *time.Location) ([]recognition, *time.Time) {
	end := s.end()
	var steps []recognition
	if upto := minTime(at, end); upto.After(s.through) || !at.Before(end) {
		steps = s.earn(steps, OpRecognition, at, at, s.service.Earned(s.funded, upto))
		s.through = maxTime(s.through, upto)
	}
	if at.Before(end) {
		return steps, s.nextDue(loc)
	}
	if s.ended != nil {
		steps = s.forfeit(steps, at, at)
	}
	return steps, nil
}

// forfeit recognises what an early end leaves unearned, at its end.
func (s *schedule) forfeit(steps []recognition, at, dated time.Time) []recognition {
	before := s.recognized
	steps = s.earn(steps, OpTermination, at, dated, s.funded)
	s.forfeited += s.recognized - before
	return steps
}

// advance recognises every month boundary reached by now, each dated the last
// instant before it, and at the end the rest; an early end forfeits what its
// service did not earn, and an end undone takes back what it forfeited. It
// returns when the schedule is next due, nil once done.
func (s *schedule) advance(ctx context.Context, loc *time.Location, now time.Time) ([]recognition, *time.Time, error) {
	return s.progress(ctx, loc, now, true)
}

// progress is advance; without forfeit an early end recognises what its
// service earned and leaves the rest deferred, for a reversal to take first.
func (s *schedule) progress(ctx context.Context, loc *time.Location, now time.Time, forfeit bool) ([]recognition, *time.Time, error) {
	end := s.end()
	var steps []recognition
	// An end undone takes back what it forfeited, never more: revenue a
	// reversal took is no forfeit.
	if back := min(s.recognized-s.service.Earned(s.funded, s.through), s.forfeited); back > 0 && (s.ended == nil || s.ended.After(s.through)) {
		s.reinstatements++
		steps = append(steps, recognition{op: OpReinstatement, at: s.through, gen: s.reinstatements, dated: now, amount: back})
		s.recognized -= back
		s.forfeited -= back
	}
	for {
		if err := ctx.Err(); err != nil {
			return nil, nil, err
		}
		b := MonthStart(s.through, loc)
		if !b.After(s.through) {
			return nil, nil, fmt.Errorf("books: no month boundary after %s in %s", s.through.UTC().Format(time.RFC3339Nano), loc)
		}
		if !b.Before(end) {
			break
		}
		if b.After(now) {
			return steps, &b, nil
		}
		steps = s.earn(steps, OpRecognition, b, b.Add(-time.Microsecond), s.service.Earned(s.funded, b))
		s.through = b
	}
	if end.After(now) {
		return steps, &end, nil
	}
	dated := end.Add(-time.Microsecond)
	steps = s.earn(steps, OpRecognition, end, dated, s.service.Earned(s.funded, end))
	if s.ended != nil && forfeit {
		steps = s.forfeit(steps, end, dated)
	}
	s.through = maxTime(s.through, end)
	return steps, nil, nil
}

// nextDue is the next boundary, or the end; nil once recognition is done. A
// schedule whose recognition reached its end owes the rest there: an early end
// that has not yet forfeited it.
func (s *schedule) nextDue(loc *time.Location) *time.Time {
	end := s.end()
	if !s.through.Before(end) {
		if s.recognized < s.funded {
			return &end
		}
		return nil
	}
	b := MonthStart(s.through, loc)
	if b.Before(end) {
		return &b
	}
	return &end
}

func minTime(a, b time.Time) time.Time {
	if a.Before(b) {
		return a
	}
	return b
}

func maxTime(a, b time.Time) time.Time {
	if a.After(b) {
		return a
	}
	return b
}

// Runoff is one recognition a live schedule will post: its amount (negative
// for a forfeit taken back) and the instant it will be dated.
type Runoff struct {
	Dated  time.Time
	Amount int64
}

// RunoffOf is what a live schedule will recognise through until if nothing
// reverses it, posting by posting as the recognition job will post them: each
// month boundary in loc, its end and an early end's forfeit.
func RunoffOf(ctx context.Context, row gen.BillingRevenueSchedule, loc *time.Location, until time.Time) ([]Runoff, error) {
	s := scheduleOf(row)
	steps, _, err := s.progress(ctx, loc, until, true)
	if err != nil {
		return nil, err
	}
	out := make([]Runoff, 0, len(steps))
	for _, st := range steps {
		amount := st.amount
		if st.op == OpReinstatement {
			amount = -amount
		}
		out = append(out, Runoff{Dated: st.dated, Amount: amount})
	}
	return out, nil
}
