package app

import (
	"sync"
	"time"

	"github.com/jonboulle/clockwork"
	"github.com/riverqueue/river/rivertype"
)

// testRiverTime is River's clock beside a test clock: the test clock's
// reading plus the real time since it last moved, never before the wall
// clock. A wake scheduled on the test clock runs once the test clock passes
// it; retries and snoozes still pass in real time; River's rescuer and
// cleaner, which read the wall clock, never take a live job for a stale one.
type testRiverTime struct {
	clock clockwork.Clock

	mu     sync.Mutex
	read   time.Time // the test clock's last reading
	readAt time.Time // when it read so
}

func (t *testRiverTime) Now() time.Time {
	t.mu.Lock()
	defer t.mu.Unlock()
	wall := time.Now()
	if at := t.clock.Now(); t.readAt.IsZero() || !at.Equal(t.read) {
		t.read, t.readAt = at, wall
	}
	if now := t.read.Add(wall.Sub(t.readAt)); now.After(wall) {
		return now.UTC()
	}
	return wall.UTC()
}

func (t *testRiverTime) NowOrNil() *time.Time {
	now := t.Now()
	return &now
}

// riverTime is River's clock for a host's test clock; nil leaves River on the
// database's.
func riverTime(test clockwork.Clock) rivertype.TimeGenerator {
	if test == nil {
		return nil
	}
	return &testRiverTime{clock: test}
}
