//go:build integration

package critical_test

import (
	"encoding/json"
	"fmt"
	"reflect"
	"strconv"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/rivertype"
	"github.com/stretchr/testify/require"
)

// usd is one US dollar in micros, the unit of every amount.
const usd = 1_000_000

// same asserts got equals want by meaning: every time.Time inside them, in
// structs, slices, maps and pointers, compares as an instant.
func same[T any](t testing.TB, want, got T, msgAndArgs ...any) {
	t.Helper()
	require.Equal(t, inUTC(reflect.ValueOf(&want).Elem()).Interface(), inUTC(reflect.ValueOf(&got).Elem()).Interface(), msgAndArgs...)
}

// sameInstant asserts got is the instant want, whatever its zone.
func sameInstant(t testing.TB, want, got time.Time, msgAndArgs ...any) {
	t.Helper()
	if !want.Equal(got) {
		require.Fail(t, fmt.Sprintf("not the same instant:\nwant: %s\ngot:  %s", want.UTC().Format(time.RFC3339Nano), got.UTC().Format(time.RFC3339Nano)), msgAndArgs...)
	}
}

// await checks cond on the caller's goroutine every tick until it holds or
// waitFor has passed, and reports whether it held. Unlike testify's
// Eventually and Never, no check runs on after the wait, past the test and
// its context.
func await(cond func() bool, waitFor, tick time.Duration) bool {
	for deadline := time.Now().Add(waitFor); ; time.Sleep(tick) {
		if cond() {
			return true
		}
		if time.Now().After(deadline) {
			return false
		}
	}
}

// eventually fails the test unless cond holds within waitFor, checked every
// tick on the test's goroutine.
func eventually(t testing.TB, cond func() bool, waitFor, tick time.Duration, msgAndArgs ...any) {
	t.Helper()
	if !await(cond, waitFor, tick) {
		require.Fail(t, fmt.Sprintf("condition unmet after %s", waitFor), msgAndArgs...)
	}
}

// releaseDue makes every job fleet's River clock has reached workable now:
// one scheduled, or waiting to retry, at or before riverNow(fleet). River's
// scheduler would promote it only on a tick of its own.
func releaseDue(t testing.TB, fleet *river.Client[pgx.Tx]) {
	t.Helper()
	jobs, err := fleet.JobList(t.Context(), river.NewJobListParams().States(rivertype.JobStateScheduled, rivertype.JobStateRetryable).First(500))
	require.NoError(t, err)
	now := riverNow(fleet)
	for _, job := range jobs.Jobs {
		if job.ScheduledAt.After(now) {
			continue
		}
		_, err := fleet.JobRetry(t.Context(), job.ID)
		require.NoError(t, err)
	}
}

// holds fails the test unless cond holds at every check, every tick for d,
// on the test's goroutine.
func holds(t testing.TB, cond func() bool, d, tick time.Duration, msgAndArgs ...any) {
	t.Helper()
	for deadline := time.Now().Add(d); ; time.Sleep(tick) {
		if !cond() {
			require.Fail(t, "condition broke within "+d.String(), msgAndArgs...)
		}
		if time.Now().After(deadline) {
			return
		}
	}
}

// sameMoney asserts an amount: want micros of currency, against got in
// micros or as the wire's decimal string.
func sameMoney[C ~string](t testing.TB, currency C, want int64, gotCurrency C, got any, msgAndArgs ...any) {
	t.Helper()
	require.Equal(t, currency, gotCurrency, msgAndArgs...)
	var amount int64
	switch v := got.(type) {
	case int64:
		amount = v
	case int:
		amount = int64(v)
	case *int64:
		require.NotNil(t, v, msgAndArgs...)
		amount = *v
	case string, json.Number:
		var err error
		amount, err = strconv.ParseInt(fmt.Sprint(v), 10, 64)
		require.NoError(t, err, msgAndArgs...)
	default:
		require.Failf(t, "not an amount", "%T %v", got, got)
	}
	require.Equal(t, want, amount, msgAndArgs...)
}

var timeType = reflect.TypeFor[time.Time]()

// inUTC is a copy of v with every time.Time it holds in UTC and without a
// monotonic reading, so values of equal instants are equal.
func inUTC(v reflect.Value) reflect.Value {
	if !mayHoldTime(v.Type(), map[reflect.Type]bool{}) {
		return v
	}
	switch v.Kind() {
	case reflect.Struct:
		if v.Type() == timeType {
			return reflect.ValueOf(v.Interface().(time.Time).UTC())
		}
		out := reflect.New(v.Type()).Elem()
		out.Set(v)
		for i := range v.NumField() {
			if out.Field(i).CanSet() {
				out.Field(i).Set(inUTC(v.Field(i)))
			}
		}
		return out
	case reflect.Pointer:
		if v.IsNil() {
			return v
		}
		out := reflect.New(v.Type().Elem())
		out.Elem().Set(inUTC(v.Elem()))
		return out
	case reflect.Slice, reflect.Array:
		if v.Kind() == reflect.Slice && v.IsNil() {
			return v
		}
		out := reflect.New(v.Type()).Elem()
		if v.Kind() == reflect.Slice {
			out = reflect.MakeSlice(v.Type(), v.Len(), v.Len())
		}
		for i := range v.Len() {
			out.Index(i).Set(inUTC(v.Index(i)))
		}
		return out
	case reflect.Map:
		if v.IsNil() {
			return v
		}
		out := reflect.MakeMapWithSize(v.Type(), v.Len())
		for it := v.MapRange(); it.Next(); {
			out.SetMapIndex(inUTC(it.Key()), inUTC(it.Value()))
		}
		return out
	case reflect.Interface:
		if v.IsNil() {
			return v
		}
		out := reflect.New(v.Type()).Elem()
		out.Set(inUTC(v.Elem()))
		return out
	}
	return v
}

// mayHoldTime reports whether a value of t can hold a time.Time: t holds
// one or an interface.
func mayHoldTime(t reflect.Type, seen map[reflect.Type]bool) bool {
	if t == timeType || t.Kind() == reflect.Interface {
		return true
	}
	if seen[t] {
		return false
	}
	seen[t] = true
	switch t.Kind() {
	case reflect.Pointer, reflect.Slice, reflect.Array:
		return mayHoldTime(t.Elem(), seen)
	case reflect.Map:
		return mayHoldTime(t.Key(), seen) || mayHoldTime(t.Elem(), seen)
	case reflect.Struct:
		for i := range t.NumField() {
			if t.Field(i).IsExported() && mayHoldTime(t.Field(i).Type, seen) {
				return true
			}
		}
	}
	return false
}
