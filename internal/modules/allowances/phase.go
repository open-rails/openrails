package allowances

import (
	"crypto/sha256"
	"encoding/binary"
	"time"

	"github.com/google/uuid"
)

// A customer's fixed windows reset on its own schedule: each usage period's
// grid shifted by a phase derived from the customer's id alone. No record
// holds it, so a customer idle for months comes back to the same resets,
// and customers' resets spread over the period instead of meeting at one
// instant. Every window of a customer shares one Phase, so periods that
// divide one another reset together.

// Phase is a customer's reset phase: the first 8 bytes, big-endian, of
// SHA-256 over its id's 16 bytes. It is part of the contract: changing it
// moves every customer's resets.
type Phase uint64

// PhaseOf is customer's phase.
func PhaseOf(customer uuid.UUID) Phase {
	sum := sha256.Sum256(customer[:])
	return Phase(binary.BigEndian.Uint64(sum[:8]))
}

// phaseStep is what a window of seconds is phased in: an hour for a day or
// more, a minute for an hour or more, else a second.
func phaseStep(seconds int64) int64 {
	switch {
	case seconds >= 24*3600:
		return 3600
	case seconds >= 3600:
		return 60
	}
	return 1
}

// Offset is how far past the calendar's grid the phase starts a fixed
// window of seconds: a whole number of its steps, less than the window.
func (ph Phase) Offset(seconds int64) time.Duration {
	if seconds <= 0 {
		return 0
	}
	step := phaseStep(seconds)
	return time.Duration(int64(uint64(ph)%uint64(seconds/step))*step) * time.Second // #nosec G115 -- seconds/step is positive and the remainder is below it
}

// hoursIn28Days is the hours a monthly phase chooses from: every month has
// 28 days.
const hoursIn28Days = 28 * 24

// monthOrigin is where the phase starts its windows of months: in the
// months-long cycle from January 1970, its month, its day (1 to 28) and its
// hour.
func (ph Phase) monthOrigin(months int) time.Time {
	at := uint64(ph) % (uint64(months) * hoursIn28Days)                                                    // #nosec G115 -- months is a positive period length
	return time.Date(1970, time.Month(1+at/hoursIn28Days), 1+int(at/24%28), int(at%24), 0, 0, 0, time.UTC) // #nosec G115 -- each value is below its modulus
}
