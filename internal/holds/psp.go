package holds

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
	"github.com/open-rails/openrails/internal/incidents"
)

// PSPRecheck is how long parked work sleeps before it looks again; a change of
// the PSP's configuration wakes it first.
const PSPRecheck = 24 * time.Hour

// PSPHeld is a declared PSP whose credentials are missing.
type PSPHeld struct {
	MerchantID uuid.UUID
	PSPID      uuid.UUID
	// Key is the merchant's name for the PSP.
	Key  string
	Rail string
	// Detail names what is missing (a secret's name).
	Detail string
}

func (h *PSPHeld) Error() string {
	s := fmt.Sprintf("psp %s (%s) held: credentials missing", h.Key, h.Rail)
	if h.Detail != "" {
		s += ": " + h.Detail
	}
	return s
}

// ErrPSPHeld matches every *PSPHeld.
var ErrPSPHeld = errors.New("psp held")

func (h *PSPHeld) Is(target error) bool { return target == ErrPSPHeld }

// AsPSPHeld is the *PSPHeld err carries.
func AsPSPHeld(err error) (*PSPHeld, bool) {
	var h *PSPHeld
	ok := errors.As(err, &h)
	return h, ok
}

// PSPMissing is a declared PSP whose secret is missing.
func PSPMissing(merchantID, pspID uuid.UUID, key, rail, secret string) *PSPHeld {
	return &PSPHeld{MerchantID: merchantID, PSPID: pspID, Key: key, Rail: rail, Detail: secret}
}

// pspHeld is each merchant's PSP this process last noted held: a PSP id is
// unique only within its merchant.
var pspHeld sync.Map

type heldKey struct{ merchant, psp uuid.UUID }

// NotePSPHeld records h and logs it once per PSP, again when its detail changes.
func NotePSPHeld(ctx context.Context, log *slog.Logger, h *PSPHeld) {
	if h == nil {
		return
	}
	prev, ok := pspHeld.Swap(heldKey{h.MerchantID, h.PSPID}, *h)
	if ok && prev.(PSPHeld).Detail == h.Detail {
		return
	}
	log.WarnContext(ctx, "PSP held: credentials missing; what needs it waits until they are added", "merchant_id", h.MerchantID, "psp_id", h.PSPID, "psp", h.Key, "rail", h.Rail, "detail", h.Detail)
}

// NotedPSPHeld reports the merchant's psp this process holds.
func NotedPSPHeld(merchant, psp uuid.UUID) (*PSPHeld, bool) {
	v, ok := pspHeld.Load(heldKey{merchant, psp})
	if !ok {
		return nil, false
	}
	h := v.(PSPHeld)
	return &h, true
}

// ClearPSPHeld records the merchant's psp usable again, logging once when it
// was held.
func ClearPSPHeld(ctx context.Context, log *slog.Logger, merchant, psp uuid.UUID) {
	if prev, ok := pspHeld.LoadAndDelete(heldKey{merchant, psp}); ok {
		h := prev.(PSPHeld)
		log.InfoContext(ctx, "PSP no longer held", "merchant_id", h.MerchantID, "psp_id", h.PSPID, "psp", h.Key, "rail", h.Rail)
	}
}

// HeldPSPMerchants are the merchants with a PSP this process holds.
func HeldPSPMerchants() []uuid.UUID {
	var out []uuid.UUID
	pspHeld.Range(func(_, v any) bool {
		if id := v.(PSPHeld).MerchantID; !slices.Contains(out, id) {
			out = append(out, id)
		}
		return true
	})
	return out
}

// heldIncidentsPage is one page of open hold.psp_credentials incidents.
const heldIncidentsPage = 200

// OpenHeldPSPMerchants returns every merchant with a held PSP: those noted in
// this process (HeldPSPMerchants) plus, when q is non-nil, those with an open
// hold.psp_credentials incident in the database, so another replica or a
// restarted process reloads their configuration too.
func OpenHeldPSPMerchants(ctx context.Context, q *gen.Queries) ([]uuid.UUID, error) {
	if q == nil {
		return HeldPSPMerchants(), nil
	}
	return openHeldPSPMerchants(ctx, q.ListOpenHoldingIncidents)
}

func openHeldPSPMerchants(ctx context.Context, list func(context.Context, gen.ListOpenHoldingIncidentsParams) ([]gen.BillingIncident, error)) ([]uuid.UUID, error) {
	out := HeldPSPMerchants()
	after := uuid.Nil
	for {
		page, err := list(ctx, gen.ListOpenHoldingIncidentsParams{
			Types:    []string{incidents.HoldPSPCredentials},
			AfterID:  after,
			RowLimit: heldIncidentsPage,
		})
		if err != nil {
			return out, err
		}
		for _, inc := range page {
			if inc.MerchantID != nil && !slices.Contains(out, *inc.MerchantID) {
				out = append(out, *inc.MerchantID)
			}
		}
		if len(page) < heldIncidentsPage {
			return out, nil
		}
		after = page[len(page)-1].ID
	}
}

// ParkPSPHeld is the outcome of a job only held PSPs stop: each is noted, and
// the job sleeps PSPRecheck, a change of their configuration waking it.
func ParkPSPHeld(ctx context.Context, log *slog.Logger, psps ...*PSPHeld) error {
	for _, h := range psps {
		NotePSPHeld(ctx, log, h)
	}
	return river.JobSnooze(PSPRecheck)
}

// SleepPSPHeld is a held job's park: it sleeps PSPRecheck, unless another copy
// of it (its kind and args) carries the work, and then it ends, so one copy
// waits, not two. A newer copy WakePSPHeld queued after it began carries it
// (this one may have read the configuration before the change); so does an
// older copy already waiting, as when WakePSPHeld's copy lands after this one
// checked and parked. An older copy still running does not: of two parking at
// once, the older ends.
func SleepPSPHeld(ctx context.Context, job *rivertype.JobRow) error {
	client, err := river.ClientFromContextSafely[pgx.Tx](ctx)
	if err == nil && job != nil {
		params := river.NewJobListParams().Kinds(job.Kind).
			States(rivertype.JobStateAvailable, rivertype.JobStatePending, rivertype.JobStateRunning, rivertype.JobStateRetryable, rivertype.JobStateScheduled).
			Where("args = @args::jsonb AND (id > @id OR (id < @id AND state <> 'running'))", river.NamedArgs{"args": string(job.EncodedArgs), "id": job.ID}).First(1)
		if other, err := client.JobList(ctx, params); err == nil && len(other.Jobs) > 0 {
			return nil
		}
	}
	return river.JobSnooze(PSPRecheck)
}

// WakePSPHeld makes merchantID's parked jobs of kinds run now, in the
// transaction q runs in: one sleeping is made available, one running queued
// again beside it, since it may have read the configuration before the change.
func WakePSPHeld(ctx context.Context, q *gen.Queries, merchantID uuid.UUID, kinds ...string) error {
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
