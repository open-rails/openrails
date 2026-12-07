package allowances

import (
	"strconv"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/catalog"
)

// calendar is a customer whose phase is zero in every period these tests
// place (minutes to weeks, a month and a quarter), so its windows are the
// calendar's.
var calendar = func() uuid.UUID {
	for i := 0; ; i++ {
		if c := uuid.NewSHA1(uuid.NameSpaceOID, []byte(strconv.Itoa(i))); PhaseOf(c)%50400 == 0 {
			return c
		}
	}
}()

// The phase is SHA-256's first 8 bytes over the id's bytes: these values
// are the contract, computed outside Go.
func TestPhaseVectors(t *testing.T) {
	for id, want := range map[string]Phase{
		"00000000-0000-0000-0000-000000000001": 0x7c3ccd10bb7ec37b,
		"0193a5b2-7c4e-7d1a-9f3b-2c5d6e7f8a90": 0xab6672fa4feba774,
		"ffffffff-ffff-ffff-ffff-ffffffffffff": 0x5ac6a5945f165009,
	} {
		require.Equal(t, want, PhaseOf(uuid.MustParse(id)), id)
	}

	customer := uuid.MustParse("0193a5b2-7c4e-7d1a-9f3b-2c5d6e7f8a90")
	now := time.Date(2026, 12, 3, 14, 37, 21, 0, time.UTC)
	at := func(s string) time.Time { return must(time.Parse(time.RFC3339, s)) }
	for interval, want := range map[string][2]string{
		"1 minute": {"2026-12-03T14:37:04Z", "2026-12-03T14:38:04Z"},
		"1 hour":   {"2026-12-03T14:04:00Z", "2026-12-03T15:04:00Z"},
		"5 hours":  {"2026-12-03T12:04:00Z", "2026-12-03T17:04:00Z"},
		"1 day":    {"2026-12-03T04:00:00Z", "2026-12-04T04:00:00Z"},
		"1 week":   {"2026-11-29T04:00:00Z", "2026-12-06T04:00:00Z"},
		"2 weeks":  {"2026-11-29T04:00:00Z", "2026-12-13T04:00:00Z"},
		"30 days":  {"2026-11-23T04:00:00Z", "2026-12-23T04:00:00Z"},
		"1 month":  {"2026-11-07T04:00:00Z", "2026-12-07T04:00:00Z"},
		"3 months": {"2026-09-07T04:00:00Z", "2026-12-07T04:00:00Z"},
		"1 year":   {"2025-12-07T04:00:00Z", "2026-12-07T04:00:00Z"},
	} {
		p := must(catalog.UsagePeriod{Interval: interval}.Normalized())
		w := must(Locate(p, Anchors{Customer: customer}, now))
		require.True(t, w.StartsAt.Equal(at(want[0])) && w.EndsAt.Equal(at(want[1])), "%s: %s to %s", interval, w.StartsAt, w.EndsAt)
	}
}

// Every customer's windows tile its period, the same after any gap; months
// start by the 28th; customers' resets spread over the period.
func TestPhaseWindows(t *testing.T) {
	now := time.Date(2026, 12, 3, 14, 37, 21, 0, time.UTC)
	week := must(catalog.UsagePeriod{Interval: "1 week"}.Normalized())
	month := must(catalog.UsagePeriod{Interval: "1 month"}.Normalized())
	weekly := map[time.Duration]bool{}
	for i := range 2000 {
		customer := uuid.NewSHA1(uuid.NameSpaceURL, []byte(strconv.Itoa(i)))
		a := Anchors{Customer: customer}
		for _, p := range []catalog.UsagePeriod{week, month, must(catalog.UsagePeriod{Interval: "1 minute"}.Normalized()), must(catalog.UsagePeriod{Interval: "5 hours"}.Normalized())} {
			w := must(Locate(p, a, now))
			require.True(t, !now.Before(w.StartsAt) && now.Before(*w.EndsAt), "%s holds now", p.Interval)
			next := must(Locate(p, a, *w.EndsAt))
			require.True(t, next.StartsAt.Equal(*w.EndsAt), "%s: windows abut", p.Interval)
			// Ten years idle: the same schedule, never stored.
			later := must(Locate(p, a, now.AddDate(10, 0, 0)))
			if p.Months() > 0 {
				require.Equal(t, w.StartsAt.Day(), later.StartsAt.Day())
				require.LessOrEqual(t, w.StartsAt.Day(), 28)
				require.Zero(t, w.StartsAt.Minute())
			} else {
				require.Zero(t, later.StartsAt.Sub(w.StartsAt)%(*w.EndsAt).Sub(w.StartsAt), p.Interval)
			}
		}
		w := must(Locate(week, a, now))
		require.Zero(t, w.StartsAt.Sub(weekOrigin)%time.Hour)
		weekly[w.StartsAt.Sub(weekOrigin)%(7*24*time.Hour)] = true
	}
	require.Greater(t, len(weekly), 150, "weekly resets spread over the week's 168 hours")

	_, err := Locate(week, Anchors{}, now)
	require.ErrorContains(t, err, "no customer")
}

func must[T any](v T, err error) T {
	if err != nil {
		panic(err)
	}
	return v
}
