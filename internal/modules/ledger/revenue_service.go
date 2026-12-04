package ledger

import (
	"time"

	"github.com/open-rails/openrails/internal/shared/calendarutil"
)

// Service is the service a line sells: [Starts, Ends), in Months calendar
// months when it is sold by the month (each an equal share), else by elapsed
// time. Starts equal to Ends is delivery at once.
type ServicePeriod struct {
	Starts, Ends time.Time
	Months       int
}

// Calendar is s, by the month only when it is exactly Months calendar months.
func (s ServicePeriod) Calendar() ServicePeriod {
	if s.Months > 1 && !s.Ends.Equal(calendarutil.AddMonths(s.Starts, s.Months)) {
		s.Months = 0
	}
	return s
}

// boundary is where the service's i-th month ends; Ends from the last.
func (s ServicePeriod) boundary(i int) time.Time {
	if i >= s.Months {
		return s.Ends
	}
	if b := calendarutil.AddMonths(s.Starts, i); b.Before(s.Ends) {
		return b
	}
	return s.Ends
}

// Earned is how much of net the service has earned by t: nothing before it
// starts, all of it from its end, the elapsed share between (rounded down),
// an equal share per month for a service sold by the calendar month.
func (s ServicePeriod) Earned(net int64, t time.Time) int64 {
	if !t.Before(s.Ends) {
		return net
	}
	if !t.After(s.Starts) {
		return 0
	}
	if s.Months <= 1 {
		return Share(net, t.Sub(s.Starts).Microseconds(), s.Ends.Sub(s.Starts).Microseconds())
	}
	k := 0
	for k+1 < s.Months && !s.boundary(k+1).After(t) {
		k++
	}
	from, to := s.boundary(k), s.boundary(k+1)
	month := to.Sub(from).Microseconds()
	return Share(net, int64(k)*month+t.Sub(from).Microseconds(), int64(s.Months)*month)
}

// MonthStart is the instant the next 1st begins in loc after t: where the
// accounting month that holds t ends. The 1st begins as PostgreSQL resolves
// its midnight (calendarutil.DayStart): at the transition where clocks spring
// forward over it, at the later one where it happens twice.
func MonthStart(t time.Time, loc *time.Location) time.Time {
	l := t.In(loc)
	if b := calendarutil.DayStart(l.Year(), l.Month(), 1, loc); b.After(t) {
		return b
	}
	return calendarutil.DayStart(l.Year(), l.Month()+1, 1, loc)
}
