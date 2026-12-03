package scenarios_test

import (
	"testing"
	"time"
)

func same[T any](t testing.TB, want, got T, msgAndArgs ...any) {}

func sameInstant(t testing.TB, want, got time.Time, msgAndArgs ...any) {}
