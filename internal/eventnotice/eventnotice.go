// Package eventnotice tells a merchant's host that its event log has new
// facts: a POST signed per Standard Webhooks naming the log's position and no
// event data, after which the host reads on from its cursor. A transaction
// that appends host facts queues the merchant's one notice job while it holds
// the stream's lock (eventlog); the job reads the latest host position after commit,
// posts it, and completes under the same lock, so a fact committed while it
// posted is told by a follow-up, and a burst is told once.
package eventnotice

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/open-rails/helpers/notify/webhook"
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/riverdriver"
	"github.com/riverqueue/river/riverdriver/riverpgxv5"
	"github.com/riverqueue/river/rivertype"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/config"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/merchant"
)

// Kind posts one merchant's notice.
const Kind = "openrails.event_notice"

// Pace is the least time between a merchant's notices while facts keep
// arriving: a follow-up waits it out.
const Pace = time.Second

// Hold is how often a readonly merchant's held notice looks again; writes
// coming back wake it at once (blocks.Release).
const Hold = time.Minute

// ErrReadOnly holds a notice while its merchant's writes are readonly: a
// readonly book (a copy or restore not yet armed) shares its document's URL
// and tells no one. The job sends the head then current once writes are
// back.
var ErrReadOnly = errors.New("event notice: the merchant's writes are readonly")

// ErrInvalidConfig marks a permanent misconfiguration (invalid destination URL,
// unparseable signing secret, or invalid request URL) that retries cannot fix.
var ErrInvalidConfig = errors.New("event notice: invalid configuration")

// Args is a merchant's notice job.
type Args struct {
	MerchantID uuid.UUID `json:"merchant_id"`
}

func (Args) Kind() string { return Kind }

// InsertOpts keeps one job per merchant waiting or running. River counts a
// running job as a duplicate, so Deliver follows up on what committed while
// it ran.
func (Args) InsertOpts() river.InsertOpts {
	return river.InsertOpts{Queue: "billing", UniqueOpts: river.UniqueOpts{ByArgs: true, ByState: []rivertype.JobState{
		rivertype.JobStateAvailable, rivertype.JobStatePending, rivertype.JobStateRetryable,
		rivertype.JobStateRunning, rivertype.JobStateScheduled}}}
}

// Wanted reports whether merchant's facts queue a notice: unless its document
// is known to name no destination. A process with no configuration bound, or
// whose configuration cannot be read now, queues it for the job to resolve.
func Wanted(ctx context.Context, q *gen.Queries, merchant uuid.UUID) bool {
	cfg := db.MerchantConfigOf(q)
	if cfg == nil {
		return true
	}
	dest, err := cfg.MerchantEventNotices(ctx, billing.MerchantID(merchant))
	return err != nil || dest != nil
}

// Queue queues merchant's notice in the transaction q runs in, which must
// hold the merchant's stream locked: a job already waiting tells this fact
// too, and one running reads the stream again under that lock before it
// completes. A process with no River producer queues none; the next notice
// carries the position.
func Queue(ctx context.Context, q *gen.Queries, merchant uuid.UUID) error {
	_, err := db.InsertRiverJobWith(ctx, q, Args{MerchantID: merchant}, nil)
	if errors.Is(err, db.ErrNoRiverProducer) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("queue the event notice of %s: %w", merchant, err)
	}
	return nil
}

// ReadOnly reports whether a merchant's writes are readonly.
type ReadOnly func(ctx context.Context, q *gen.Queries, merchant uuid.UUID) (bool, error)

// RetryDelay spaces calls by attempt⁴ seconds, capped at an hour.
func RetryDelay(attempt int) time.Duration {
	attempt = min(attempt, 8)
	return min(time.Duration(attempt*attempt*attempt*attempt)*time.Second, time.Hour)
}

// Deliver posts the latest host position. Completion and terminal delivery
// failure release the unique job under the stream lock so any follow-up
// commits with that transition. Ordinary failures retry at the current head.
func Deliver(ctx context.Context, database *db.DB, client *http.Client, readOnly ReadOnly, job *river.Job[Args]) error {
	mid := billing.MerchantID(job.Args.MerchantID)
	ctx = merchant.WithID(ctx, mid)
	dest, err := destination(ctx, database, mid)
	if err != nil {
		return err
	}
	var sent gen.GetEventNoticeHeadRow
	var deliveryErr error
	env := billing.MerchantEnvironmentLive
	if dest != nil {
		if err := config.ValidateEventNotices(dest); err != nil {
			deliveryErr = fmt.Errorf("%w: %w", ErrInvalidConfig, err)
		}
		if err := database.RunInMerchantConn(ctx, func(ctx context.Context) error {
			q := database.Gen(ctx)
			if deliveryErr == nil {
				held, err := readOnly(ctx, q, mid.UUID())
				if err != nil {
					return err
				}
				if held {
					return ErrReadOnly
				}
				if row, envErr := q.GetMerchantEnvironment(ctx, mid.UUID()); envErr == nil && row.Environment != "" {
					env = billing.MerchantEnvironment(row.Environment)
				}
			}
			var err error
			sent, err = head(ctx, q, mid)
			return err
		}); err != nil {
			return err
		}
		if deliveryErr == nil && sent.Position > 0 {
			deliveryErr = post(ctx, client, *dest, mid, env, sent.Epoch, sent.Position, time.Now())
		}
	}
	invalid := errors.Is(deliveryErr, ErrInvalidConfig)
	if deliveryErr != nil && !invalid && job.Attempt < job.MaxAttempts {
		return deliveryErr
	}
	finished := time.Now()
	err = database.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		q := database.NewWithPgxTx(tx).Gen(ctx)
		if err := q.LockEventLogStream(ctx, mid.UUID()); err != nil {
			return err
		}
		latest, err := head(ctx, q, mid)
		if err != nil {
			return err
		}
		current, err := destination(ctx, database, mid)
		if err != nil {
			return err
		}
		delay := Pace
		if deliveryErr == nil {
			if _, err := river.JobCompleteTx[*riverpgxv5.Driver](ctx, db.RiverTx(tx), job); err != nil {
				return err
			}
			// Completed rows expire sooner than failed rows. Record recovery on the failures.
			jobs := pgx.Identifier{river.ClientFromContext[pgx.Tx](ctx).Schema(), "river_job"}.Sanitize()
			if _, err := tx.Exec(ctx, fmt.Sprintf(`UPDATE %s
				SET metadata = metadata || '{"openrails_recovered":true}'::jsonb
				WHERE kind = $1 AND id < $2 AND state IN ('cancelled', 'discarded')
				  AND args @> jsonb_build_object('merchant_id', $3::text)
				  AND NOT (metadata ? 'openrails_recovered')`, jobs), Kind, job.ID, mid.UUID().String()); err != nil {
				return err
			}
		} else {
			delay = RetryDelay(job.Attempt)
			state := rivertype.JobStateDiscarded
			if invalid {
				state = rivertype.JobStateCancelled
			}
			// River's usual finalization runs after Work returns, outside the
			// stream lock. Release the unique job before any append can coalesce.
			errorData, err := json.Marshal(rivertype.AttemptError{
				At: *job.AttemptedAt, Attempt: job.Attempt, Error: deliveryErr.Error(),
			})
			if err != nil {
				return err
			}
			rc := river.ClientFromContext[pgx.Tx](ctx)
			rows, err := rc.Pilot().JobSetStateIfRunningMany(ctx, rc.Driver().UnwrapExecutor(db.RiverTx(tx)), &riverdriver.JobSetStateIfRunningManyParams{
				ID: []int64{job.ID}, Attempt: []*int{nil}, ErrData: [][]byte{errorData},
				FinalizedAt: []*time.Time{&finished}, MetadataDoMerge: []bool{false},
				ScheduledAt: []*time.Time{nil}, State: []rivertype.JobState{state}, Schema: rc.Schema(),
			})
			if err != nil {
				return err
			}
			if len(rows) == 0 {
				return rivertype.ErrNotFound
			}
		}
		if current == nil || latest.Position == 0 ||
			(dest != nil && *dest == *current && latest.Epoch == sent.Epoch && latest.Position <= sent.Position) {
			return nil
		}
		opts := job.Args.InsertOpts()
		opts.ScheduledAt = finished.Add(delay)
		_, err = database.InsertRiverJobTx(ctx, tx, job.Args, &opts)
		return err
	})
	if err != nil {
		return err
	}
	return deliveryErr
}

func destination(ctx context.Context, database *db.DB, mid billing.MerchantID) (*billing.EventNoticesConfig, error) {
	cfg := database.MerchantConfig()
	if cfg == nil {
		return nil, nil
	}
	return cfg.MerchantEventNotices(ctx, mid)
}

func head(ctx context.Context, q *gen.Queries, mid billing.MerchantID) (gen.GetEventNoticeHeadRow, error) {
	head, err := q.GetEventNoticeHead(ctx, mid.UUID())
	if errors.Is(err, pgx.ErrNoRows) {
		return gen.GetEventNoticeHeadRow{}, nil
	}
	return head, err
}

// messageID stays stable for a retry of the same position in the same epoch.
func messageID(mid billing.MerchantID, epoch uuid.UUID, position int64) string {
	return "msg_" + strings.ReplaceAll(mid.String(), "-", "") + "_" + strings.ReplaceAll(epoch.String(), "-", "") + "_" + strconv.FormatInt(position, 10)
}

// NewClient is the notices' HTTP client: a 15-second timeout, SSRF-guarded by
// config.EndpointPolicy (no proxy, post-DNS IP check), and no redirects.
func NewClient() *http.Client {
	c := config.EndpointPolicy.Client(15 * time.Second)
	c.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	return c
}

func post(ctx context.Context, client *http.Client, dest billing.EventNoticesConfig, mid billing.MerchantID, env billing.MerchantEnvironment, epoch uuid.UUID, position int64, now time.Time) error {
	secret, err := webhook.ParseSecret(dest.Secrets.SigningSecret)
	if err != nil {
		return fmt.Errorf("%w: %w", ErrInvalidConfig, err)
	}
	body, err := json.Marshal(billing.EventNotice{Type: billing.EventLogUpdated, Data: billing.EventNoticeData{MerchantID: mid, Environment: env, Position: position}})
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, dest.URL, bytes.NewReader(body))
	if err != nil {
		return fmt.Errorf("%w: %w", ErrInvalidConfig, err)
	}
	req.Header.Set("Content-Type", "application/json")
	webhook.Sign(req.Header, secret, messageID(mid, epoch, position), now, body)
	res, err := client.Do(req)
	if err != nil {
		return fmt.Errorf("event notice: %w", err)
	}
	defer res.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(res.Body, 64<<10))
	if res.StatusCode < 200 || res.StatusCode > 299 {
		return fmt.Errorf("event notice: the destination answered HTTP %d", res.StatusCode)
	}
	return nil
}
