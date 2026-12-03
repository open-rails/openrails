package critical_test

import (
	"testing"
	"time"
)

func eventually(t testing.TB, cond func() bool, waitFor, tick time.Duration, msgAndArgs ...any) {}
