package jobargs

import (
	"context"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/rivertype"

	"github.com/open-rails/openrails/internal/db"
)

const (
	KindSubscriptionConverge  = "openrails.subscription_converge"
	KindProviderObjectObserve = "openrails.provider_object_observe"

	// WakeDebounce delays the read so a burst of events about one object
	// coalesces into one provider read.
	WakeDebounce = 5 * time.Second
	// maxWakeChain bounds the follow-up chain. A follow-up waits for its
	// predecessor, so at most two jobs per object run at once.
	maxWakeChain = 4
)

// SubscriptionConvergeArgs identifies one dirty subscription. EventType and
// EventCreated are forensics outside uniqueness.
type SubscriptionConvergeArgs struct {
	PSPID                 uuid.UUID `json:"psp_id" river:"unique"`
	MerchantID            uuid.UUID `json:"merchant_id" river:"unique"`
	Rail                  string    `json:"rail" river:"unique"`
	SubscriptionReference string    `json:"subscription_reference" river:"unique"`
	// After is the converge job already running when this wake arrived.
	After        int64  `json:"after,omitempty" river:"unique"`
	EventType    string `json:"event_type,omitempty"`
	EventCreated int64  `json:"event_created,omitempty"`
}

func (SubscriptionConvergeArgs) Kind() string { return KindSubscriptionConverge }

func (a SubscriptionConvergeArgs) InsertOpts() river.InsertOpts {
	return river.InsertOpts{
		Queue:      a.queue(),
		Priority:   a.priority(),
		UniqueOpts: river.UniqueOpts{ByArgs: true, ByState: UniqueStates},
	}
}

func (a SubscriptionConvergeArgs) follow(id int64) WakeArgs { a.After = id; return a }
func (a SubscriptionConvergeArgs) ref() string              { return a.SubscriptionReference }
func (a SubscriptionConvergeArgs) queue() string            { return QueueConverge }
func (a SubscriptionConvergeArgs) priority() int {
	if a.EventType != "" {
		return 2
	}
	return 3
}

// ProviderObjectObserveArgs identifies one provider catalog object to read.
type ProviderObjectObserveArgs struct {
	MerchantID uuid.UUID `json:"merchant_id" river:"unique"`
	PSPID      uuid.UUID `json:"psp_id" river:"unique"`
	// ObjectKind is product or price.
	ObjectKind string `json:"kind" river:"unique"`
	Ref        string `json:"ref" river:"unique"`
	After      int64  `json:"after,omitempty" river:"unique"`
	EventType  string `json:"event_type,omitempty"`
}

func (ProviderObjectObserveArgs) Kind() string { return KindProviderObjectObserve }

func (a ProviderObjectObserveArgs) follow(id int64) WakeArgs { a.After = id; return a }
func (a ProviderObjectObserveArgs) ref() string              { return a.ObjectKind + " " + a.Ref }
func (ProviderObjectObserveArgs) queue() string              { return Queue }
func (ProviderObjectObserveArgs) priority() int              { return 2 }

// WakeArgs are a wake job's arguments.
type WakeArgs interface {
	river.JobArgs
	follow(after int64) WakeArgs
	ref() string
	queue() string
	priority() int
}

// WakeInserter is where a wake is inserted.
type WakeInserter interface {
	Insert(ctx context.Context, args river.JobArgs, opts *river.InsertOpts) (*rivertype.JobInsertResult, error)
	// Retry makes a scheduled job available now.
	Retry(ctx context.Context, id int64) error
	// Now returns the clock River's scheduler uses for ScheduledAt.
	Now() time.Time
}

// WakeClient inserts through the River client, each insert committing alone.
type WakeClient struct {
	River *river.Client[pgx.Tx]
	// Clock returns River's current time when injected in tests; nil uses real time.
	Clock func() time.Time
}

func (c WakeClient) Insert(ctx context.Context, args river.JobArgs, opts *river.InsertOpts) (*rivertype.JobInsertResult, error) {
	if c.River == nil {
		return nil, fmt.Errorf("wake job: river client unavailable")
	}
	return c.River.Insert(ctx, args, opts)
}

func (c WakeClient) Retry(ctx context.Context, id int64) error {
	_, err := c.River.JobRetry(ctx, id)
	return err
}

func (c WakeClient) Now() time.Time {
	if c.Clock != nil {
		return c.Clock()
	}
	return time.Now()
}

// WakeTx inserts in a transaction-scoped DB's transaction: the wake commits
// with the cause it follows.
type WakeTx struct{ DB *db.DB }

func (t WakeTx) Insert(ctx context.Context, args river.JobArgs, opts *river.InsertOpts) (*rivertype.JobInsertResult, error) {
	return t.DB.InsertRiverJob(ctx, args, opts)
}

func (t WakeTx) Retry(ctx context.Context, id int64) error { return t.DB.RetryRiverJob(ctx, id) }

func (t WakeTx) Now() time.Time { return t.DB.RiverNow() }

// EnqueueWake wakes args' object after debounce (WakeDebounce when zero). A job
// not running yet reads after this wake; one scheduled past the debounce (a
// snoozed one) is woken now; a running one gets a follow-up chained behind it.
func EnqueueWake(ctx context.Context, ins WakeInserter, args WakeArgs, debounce time.Duration) error {
	if debounce <= 0 {
		debounce = WakeDebounce
	}
	opts := &river.InsertOpts{
		Queue:       args.queue(),
		Priority:    args.priority(),
		ScheduledAt: ins.Now().Add(debounce),
		UniqueOpts:  river.UniqueOpts{ByArgs: true, ByState: UniqueStates},
	}
	for range maxWakeChain {
		res, err := ins.Insert(ctx, args, opts)
		if err != nil {
			return err
		}
		if !res.UniqueSkippedAsDuplicate || res.Job == nil {
			return nil
		}
		if res.Job.State == rivertype.JobStateScheduled && res.Job.ScheduledAt.After(opts.ScheduledAt) {
			return ins.Retry(ctx, res.Job.ID)
		}
		if res.Job.State != rivertype.JobStateRunning {
			return nil
		}
		args = args.follow(res.Job.ID)
	}
	return fmt.Errorf("wake job %s: follow-up chain for %s exceeds %d running jobs", args.Kind(), args.ref(), maxWakeChain)
}
