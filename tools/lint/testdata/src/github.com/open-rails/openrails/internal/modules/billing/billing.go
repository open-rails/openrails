package billing

import (
	"time"

	"github.com/jonboulle/clockwork"
)

func decide() time.Time {
	return time.Now() // want `time.Now: billing decisions read the injected clock`
}

func boundary() time.Time {
	return time.Now().UTC() //openrails:clock the default when no clock is supplied
}

type service struct{ now func() time.Time }

func defaults() service {
	return service{now: time.Now} //openrails:clock the default when no clock is supplied
}

func reference() service {
	return service{now: time.Now} // want `time.Now: billing decisions`
}

func real() clockwork.Clock {
	return clockwork.NewRealClock() // want `clockwork.NewRealClock: billing decisions`
}

const due = "SELECT id FROM bills WHERE due_at < NOW()" // want `NOW\(\): billing decisions`

func stale() int {
	return 1 /* want "excepts nothing here" */ //openrails:clock nothing reads the clock here
}

func above() time.Time {
	/* want "excepts nothing here" */ //openrails:clock an exception covers only its own line
	return time.Now()                 // want `time.Now: billing decisions`
}
