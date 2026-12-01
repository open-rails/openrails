// Package psphold is a PSP OpenRails cannot use until its configuration
// changes: its credentials are missing, or its posture disarms it. That is a
// known state, not a failure. Work that needs such a PSP parks (Park) instead
// of erroring, the process logs once per PSP and state (Note), and a change
// of the PSP's configuration wakes what parked (Wake).
package psphold

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/rivertype"

	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
)

// State is why a PSP is held.
type State string

const (
	// CredentialsMissing: a declared PSP has no credentials to use.
	CredentialsMissing State = "credentials_missing"
	// Disarmed: its provider did not prove its posture.
	Disarmed State = "disarmed"
)

// Recheck is how long parked work sleeps before it looks again; a change of
// the PSP's configuration wakes it first.
const Recheck = 24 * time.Hour

// Held is a PSP held in State.
type Held struct {
	MerchantID uuid.UUID
	PSPID      uuid.UUID
	// Key is the merchant's name for the PSP.
	Key   string
	Rail  string
	State State
	// Detail names what is missing (a secret's name) or the verdict.
	Detail string
}

func (h *Held) Error() string {
	what := "credentials missing"
	if h.State == Disarmed {
		what = "disarmed"
	}
	s := fmt.Sprintf("psp %s (%s) held: %s", h.Key, h.Rail, what)
	if h.Detail != "" {
		s += ": " + h.Detail
	}
	return s
}

// ErrHeld matches every *Held.
var ErrHeld = errors.New("psp held")

func (h *Held) Is(target error) bool { return target == ErrHeld }

// As is the *Held err carries.
func As(err error) (*Held, bool) {
	var h *Held
	ok := errors.As(err, &h)
	return h, ok
}

// Missing is a declared PSP whose secret is missing.
func Missing(merchantID, pspID uuid.UUID, key, rail, secret string) *Held {
	return &Held{MerchantID: merchantID, PSPID: pspID, Key: key, Rail: rail, State: CredentialsMissing, Detail: secret}
}

// held is each merchant's PSP this process last noted held: a PSP id is
// unique only within its merchant.
var held sync.Map

type heldKey struct{ merchant, psp uuid.UUID }

// Note records h and logs it once per PSP and state, again when its state or
// detail changes.
func Note(ctx context.Context, log *slog.Logger, h *Held) {
	if h == nil {
		return
	}
	prev, ok := held.Swap(heldKey{h.MerchantID, h.PSPID}, *h)
	if ok && prev.(Held).State == h.State && prev.(Held).Detail == h.Detail {
		return
	}
	msg := "PSP held: credentials missing; what needs it waits until they are added"
	if h.State == Disarmed {
		msg = "PSP held: disarmed; what needs it waits until its credentials change"
	}
	log.WarnContext(ctx, msg, "merchant_id", h.MerchantID, "psp_id", h.PSPID, "psp", h.Key, "rail", h.Rail, "detail", h.Detail)
}

// Clear records the merchant's psp usable again, logging once when it was
// held.
func Clear(ctx context.Context, log *slog.Logger, merchant, psp uuid.UUID) {
	if prev, ok := held.LoadAndDelete(heldKey{merchant, psp}); ok {
		h := prev.(Held)
		log.InfoContext(ctx, "PSP no longer held", "merchant_id", h.MerchantID, "psp_id", h.PSPID, "psp", h.Key, "rail", h.Rail)
	}
}

// Merchants are the merchants with a PSP this process holds.
func Merchants() []uuid.UUID {
	var out []uuid.UUID
	held.Range(func(_, v any) bool {
		if id := v.(Held).MerchantID; !slices.Contains(out, id) {
			out = append(out, id)
		}
		return true
	})
	return out
}

// Park is the outcome of a job only held PSPs stop: each is noted, and the
// job sleeps Recheck, a change of their configuration waking it.
func Park(ctx context.Context, log *slog.Logger, holds ...*Held) error {
	for _, h := range holds {
		Note(ctx, log, h)
	}
	return river.JobSnooze(Recheck)
}

// Sleep is a held job's park: it sleeps Recheck, unless another copy of it
// (its kind and args) carries the work, and then it ends, so one copy waits,
// not two. A newer copy Wake queued after it began carries it (this one may
// have read the configuration before the change); so does an older copy
// already waiting, as when Wake's copy lands after this one checked and
// parked. An older copy still running does not: of two parking at once, the
// older ends.
func Sleep(ctx context.Context, job *rivertype.JobRow) error {
	client, err := river.ClientFromContextSafely[pgx.Tx](ctx)
	if err == nil && job != nil {
		params := river.NewJobListParams().Kinds(job.Kind).
			States(rivertype.JobStateAvailable, rivertype.JobStatePending, rivertype.JobStateRunning, rivertype.JobStateRetryable, rivertype.JobStateScheduled).
			Where("args = @args::jsonb AND (id > @id OR (id < @id AND state <> 'running'))", river.NamedArgs{"args": string(job.EncodedArgs), "id": job.ID}).First(1)
		if other, err := client.JobList(ctx, params); err == nil && len(other.Jobs) > 0 {
			return nil
		}
	}
	return river.JobSnooze(Recheck)
}

// Wake makes merchantID's parked jobs of kinds run now, in the transaction q
// runs in: one sleeping is made available, one running queued again beside
// it, since it may have read the configuration before the change.
func Wake(ctx context.Context, q *gen.Queries, merchantID uuid.UUID, kinds ...string) error {
	params := river.NewJobListParams().Kinds(kinds...).States(rivertype.JobStateScheduled, rivertype.JobStateRunning).
		Where("args->>'merchant_id' = @merchant_id", river.NamedArgs{"merchant_id": merchantID.String()})
	return db.WakeRiverJobsWith(ctx, q, params, func(job *rivertype.JobRow) error {
		_, err := db.InsertRiverJobWith(ctx, q, copied{kind: job.Kind, args: job.EncodedArgs},
			&river.InsertOpts{Queue: job.Queue, MaxAttempts: job.MaxAttempts, Priority: job.Priority})
		return err
	})
}

// copied is a job's args, queued again as they were.
type copied struct {
	kind string
	args json.RawMessage
}

func (c copied) Kind() string                 { return c.kind }
func (c copied) MarshalJSON() ([]byte, error) { return c.args, nil }
