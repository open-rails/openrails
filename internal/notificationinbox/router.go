package notificationinbox

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/open-rails/helpers/notify"
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/rivertype"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/config"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/incidents"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/notice"
)

// ErrHeld is a publication a destination that keeps its notices' state
// holds while the merchant's writes are readonly (notice.Delivery.ReadOnly).
var ErrHeld = errors.New("customer notice held")

// WaitState is recorded as a waiting customer notice job's River output so
// circuit recovery and endpoint reconfiguration wake only the jobs waiting on
// the affected endpoint(s).
type WaitState struct {
	Endpoint string `json:"endpoint,omitempty"`
}

// EndpointError is one of a merchant's destinations not taking a notice:
// Endpoint and Digest name it (config.NotificationChannel). Called: the
// notice's own call failed, and it lets another notice call next; else it
// did not call, the endpoint's next call not being due. Wait is how long
// until the notice may call it. Misconfigured (ErrMisconfigured) needs a
// person's fix; Late: the endpoint has failed for CircuitLate. Detail is what
// a person may read of the failure (FailureDetail).
type EndpointError struct {
	Endpoint, Digest string
	Called           bool
	Wait             time.Duration
	Misconfigured    bool
	Late             bool
	Detail           string
	Err              error
}

func (e *EndpointError) Error() string {
	return fmt.Sprintf("notice destination %s: %v", e.Endpoint, e.Err)
}

func (e *EndpointError) Unwrap() error { return e.Err }

// errNotDue is why a waiting notice did not call its endpoint.
var errNotDue = errors.New("its next call is not due")

// A failing endpoint's circuit: its next call waits FirstRetry, doubling with
// each failure in a row to RetryCap; a call holds it ProbeLease; the notice
// that called last lets another call first, for ProbeYield; and it is late
// once it has failed for CircuitLate.
const (
	FirstRetry  = time.Minute
	RetryCap    = time.Hour
	ProbeLease  = 2 * time.Minute
	ProbeYield  = time.Minute
	CircuitLate = 24 * time.Hour
)

// Publisher is merchant's one notify.Publisher. Each change goes to the
// destination its recipient's issuer picks (Channel): a document endpoint
// or the host's channel, else direct, which takes every customer no other
// does. A destination that keeps its notices' state holds a publication
// while the merchant's writes are readonly (ErrHeld). A destination that
// fails has one circuit (billing.notice_circuits): one notice at a time calls
// it when its next call is due, the one whose call failed letting another go
// next, so a notice only it fails holds back no other; the rest wait
// (EndpointError). A call it takes, or a refusal it answers, closes the
// circuit at its configuration, clears its notices.endpoint item and wakes
// the notices that waited. The issuer is the job's (notice.Delivery), else
// the customer's row; a notice job's withdrawals, one customer's, go in one
// call.
func (c *Channels) Publisher(d *db.DB, merchant billing.MerchantID, direct notify.Publisher) notify.Publisher {
	return router{channels: c, db: d, merchant: merchant, direct: direct}
}

type router struct {
	channels *Channels
	db       *db.DB
	merchant billing.MerchantID
	direct   notify.Publisher
}

func (r router) Publish(ctx context.Context, batch []notify.Publication, tx ...pgx.Tx) error {
	for _, p := range batch {
		err := r.to(ctx, p.RecipientID, true, func(ctx context.Context, to notify.Publisher) error {
			return to.Publish(ctx, []notify.Publication{p}, tx...)
		})
		if err != nil {
			return err
		}
	}
	return nil
}

func (r router) Withdraw(ctx context.Context, batch []notify.Withdrawal, tx ...pgx.Tx) error {
	if _, known := notice.DeliveryOf(ctx); known && len(batch) > 0 {
		// A notice job's batch is one customer's: one call to its destination.
		return r.to(ctx, batch[0].RecipientID, false, func(ctx context.Context, to notify.Publisher) error {
			return to.Withdraw(ctx, batch, tx...)
		})
	}
	for _, w := range batch {
		err := r.to(ctx, w.RecipientID, false, func(ctx context.Context, to notify.Publisher) error {
			return to.Withdraw(ctx, []notify.Withdrawal{w}, tx...)
		})
		if err != nil {
			return err
		}
	}
	return nil
}

func (r router) to(ctx context.Context, recipient string, publication bool, call func(context.Context, notify.Publisher) error) error {
	d, known := notice.DeliveryOf(ctx)
	issuer := d.Issuer
	if !known {
		var err error
		if issuer, err = r.issuer(ctx, recipient); err != nil {
			return err
		}
	}
	ch, err := r.channels.Channel(ctx, r.merchant, issuer)
	switch {
	case errors.Is(err, ErrMisconfigured):
		if !known {
			return err
		}
		return r.failed(ctx, ch, d.EventID, err)
	case err != nil:
		return err
	case ch == nil || ch.Publisher == nil:
		if r.direct == nil {
			return nil
		}
		return call(ctx, r.direct)
	case publication && d.ReadOnly:
		return ErrHeld
	case !known:
		return call(ctx, ch.Publisher)
	}
	q := r.db.Gen(ctx)
	admit, err := q.AdmitNoticeCall(ctx, gen.AdmitNoticeCallParams{MerchantID: r.merchant.UUID(), Endpoint: ch.Endpoint,
		Digest: digestOf(ch), Probe: d.EventID, LeaseSeconds: ProbeLease.Seconds(), YieldSeconds: ProbeYield.Seconds()})
	if err != nil {
		return err
	}
	if !admit.Admitted {
		return &EndpointError{Endpoint: ch.Endpoint, Digest: ch.Digest, Wait: seconds(admit.WaitSeconds), Err: errNotDue}
	}
	err = call(ctx, ch.Publisher)
	if err != nil && !errors.Is(err, notify.ErrInvalid) && !errors.Is(err, notify.ErrConflict) {
		return r.failed(ctx, ch, d.EventID, err)
	}
	// It answered: a refusal is the notice's own fault, not the endpoint's.
	closed, closeErr := q.CloseNoticeCircuit(ctx, gen.CloseNoticeCircuitParams{MerchantID: r.merchant.UUID(), Endpoint: ch.Endpoint, Digest: digestOf(ch)})
	mctx := merchant.WithID(ctx, r.merchant)
	if closeErr == nil && closed > 0 {
		closeErr = wakeIn(mctx, r.db, ch.Endpoint)
	}
	if closeErr == nil {
		closeErr = incidents.ClearOn(mctx, r.db, incidents.NoticesEndpoint, "", ch.Endpoint)
	}
	return errors.Join(err, closeErr)
}

// failed opens, or keeps open, ch's circuit after the notice of eventID
// failed to call it; the notice waits past the next call, which another
// notice takes first.
func (r router) failed(ctx context.Context, ch *config.NotificationChannel, eventID string, err error) error {
	row, openErr := r.db.Gen(ctx).OpenNoticeCircuit(ctx, gen.OpenNoticeCircuitParams{MerchantID: r.merchant.UUID(), Endpoint: ch.Endpoint,
		Digest: digestOf(ch), Probe: eventID, FirstSeconds: FirstRetry.Seconds(), CapSeconds: RetryCap.Seconds(), LateSeconds: CircuitLate.Seconds()})
	if openErr != nil {
		return errors.Join(err, openErr)
	}
	return &EndpointError{Endpoint: ch.Endpoint, Digest: ch.Digest, Called: true, Wait: seconds(row.WaitSeconds) + ProbeYield, Late: row.Late,
		Misconfigured: errors.Is(err, ErrMisconfigured), Detail: FailureDetail(err), Err: err}
}

func seconds(s float64) time.Duration { return time.Duration(s * float64(time.Second)) }

// digestOf is ch's configuration as its circuit names it; the host's
// publisher has none.
func digestOf(ch *config.NotificationChannel) *string {
	if ch.Digest == "" {
		return nil
	}
	return &ch.Digest
}

// Reconfigured closes the circuits of ctx's merchant whose endpoint n, its
// configuration as loaded, no longer has at the configuration it failed
// with, and wakes the notices that waited on them, whatever configuration
// this process served before: they are tried at the new one. A process that
// binds no River producer leaves them open, to the probe.
func Reconfigured(ctx context.Context, d *db.DB, n *billing.NotificationsConfig) error {
	mid, err := merchant.Require(ctx)
	if err != nil {
		return err
	}
	rows, err := d.Gen(ctx).ListNoticeCircuits(ctx, mid.UUID())
	if err != nil || len(rows) == 0 {
		return err
	}
	current := digests(n)
	err = d.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		q := gen.New(tx)
		var woken []string
		for _, row := range rows {
			if row.Endpoint == HostEndpoint {
				continue
			}
			if digest, ok := current[row.Endpoint]; ok && row.Digest != nil && *row.Digest == digest {
				continue
			}
			deleted, err := q.DeleteNoticeCircuit(ctx, gen.DeleteNoticeCircuitParams{MerchantID: mid.UUID(), Endpoint: row.Endpoint, Digest: row.Digest})
			if err != nil {
				return err
			}
			if deleted > 0 {
				woken = append(woken, row.Endpoint)
			}
		}
		if len(woken) == 0 {
			return nil
		}
		return wake(ctx, q, mid.UUID(), woken...)
	})
	if errors.Is(err, db.ErrNoRiverProducer) {
		return nil
	}
	return err
}

// wakeIn wakes the scheduled notice jobs of ctx's merchant waiting on any of
// endpoints in a transaction of d's. Should it fail, they wake on their snooze
// schedule all the same.
func wakeIn(ctx context.Context, d *db.DB, endpoints ...string) error {
	targets := normalizeEndpoints(endpoints)
	if len(targets) == 0 {
		return nil
	}
	mid, err := merchant.Require(ctx)
	if err != nil {
		return err
	}
	return d.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		return wake(ctx, gen.New(tx), mid.UUID(), targets...)
	})
}

// wake makes merchant's scheduled notice jobs waiting on any of endpoints run
// now, in q's transaction, which a process binding no River producer refuses
// (db.ErrNoRiverProducer).
func wake(ctx context.Context, q *gen.Queries, merchant uuid.UUID, endpoints ...string) error {
	params, ok := wakeParams(merchant, endpoints...)
	if !ok {
		return nil
	}
	return db.WakeRiverJobsWith(ctx, q, params, func(*rivertype.JobRow) error { return nil })
}

// wakeParams builds the River listing filter for merchant's scheduled notice
// jobs waiting on any of endpoints. It returns false when merchant is nil or
// endpoints names none.
func wakeParams(merchant uuid.UUID, endpoints ...string) (*river.JobListParams, bool) {
	if merchant == uuid.Nil {
		return nil, false
	}
	targets := normalizeEndpoints(endpoints)
	if len(targets) == 0 {
		return nil, false
	}
	return river.NewJobListParams().Kinds(notice.JobKind).States(rivertype.JobStateScheduled).
		Where("args->>'merchant_id' = @merchant_id AND metadata->'output'->>'endpoint' = ANY(@endpoints::text[])",
			river.NamedArgs{"merchant_id": merchant.String(), "endpoints": targets}), true
}

func normalizeEndpoints(endpoints []string) []string {
	if len(endpoints) == 0 {
		return nil
	}
	out := make([]string, 0, len(endpoints))
	for _, ep := range endpoints {
		if ep == "" || slices.Contains(out, ep) {
			continue
		}
		out = append(out, ep)
	}
	return out
}

// issuer is the recipient customer's issuer; "" for the host's own users or
// a customer without a row.
func (r router) issuer(ctx context.Context, recipient string) (string, error) {
	id, err := uuid.Parse(recipient)
	if err != nil {
		return "", fmt.Errorf("%w: recipient %q", notify.ErrInvalid, recipient)
	}
	row, err := r.db.Gen(ctx).GetCustomer(ctx, gen.GetCustomerParams{MerchantID: r.merchant.UUID(), ID: id})
	if errors.Is(err, pgx.ErrNoRows) || err == nil && row.Issuer == nil {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	return *row.Issuer, nil
}
