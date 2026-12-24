package incidents

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/rivertype"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/hostevents"
	customernotice "github.com/open-rails/openrails/internal/notice"
	"github.com/open-rails/openrails/internal/shared/apperr"
)

// NoticeKind is the job that tells an incident's audience of it.
const NoticeKind = "openrails.incident_notice"

// NoticeArgs is one transition of one incident: it opened or grew graver
// needing a person (state open), or closed. The job tells its audience the
// incident as it then stands, so jobs may run in any order. Audience names a
// change of who a merchant's notices go to: its job, a redelivery, tells the
// open notice to the operators who do not hold it.
type NoticeArgs struct {
	MerchantID *uuid.UUID `json:"merchant_id,omitempty"`
	IncidentID uuid.UUID  `json:"incident_id"`
	Episode    int32      `json:"episode"`
	Severity   string     `json:"severity"`
	State      string     `json:"state"`
	GroupCycle int64      `json:"group_cycle,omitempty"`
	Audience   string     `json:"audience,omitempty"`
}

func (NoticeArgs) Kind() string { return NoticeKind }

// InsertOpts makes one job per transition, completed ones included; one
// redelivery per change waits, and each replica loading the change may
// queue another once it ran.
func (a NoticeArgs) InsertOpts() river.InsertOpts {
	if a.Audience != "" {
		return river.InsertOpts{Queue: "billing", UniqueOpts: river.UniqueOpts{ByArgs: true, ByState: []rivertype.JobState{
			rivertype.JobStateAvailable, rivertype.JobStatePending,
			rivertype.JobStateRetryable, rivertype.JobStateRunning, rivertype.JobStateScheduled}}}
	}
	return river.InsertOpts{Queue: "billing", UniqueOpts: river.UniqueOpts{ByArgs: true, ByState: []rivertype.JobState{
		rivertype.JobStateAvailable, rivertype.JobStateCompleted, rivertype.JobStatePending,
		rivertype.JobStateRetryable, rivertype.JobStateRunning, rivertype.JobStateScheduled}}}
}

// Redeliver queues a redelivery of each of the merchant's open notices after
// who they go to changed (audience names the change): each is told to the
// operators who do not hold it and withdrawn from those who left. A process
// that binds no River queues none.
func Redeliver(ctx context.Context, d *db.DB, merchant billing.MerchantID, audience string) error {
	mid := merchant.UUID()
	err := d.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		q := gen.New(tx)
		rows, err := q.ListToldIncidents(ctx, mid)
		if err != nil {
			return err
		}
		groups := map[uuid.UUID]bool{}
		for _, row := range rows {
			t, _ := Lookup(row.Type)
			if t.Audience == AudienceOps {
				continue
			}
			args := NoticeArgs{MerchantID: &mid, IncidentID: row.ID, Episode: row.Episode, Severity: row.Severity, State: StateOpen, Audience: audience}
			if t.Grouped {
				if row.GroupID == nil || groups[*row.GroupID] {
					continue
				}
				groups[*row.GroupID] = true
				args.GroupCycle = *row.GroupCycle
			}
			if _, err := db.InsertRiverJobWith(ctx, q, args, nil); err != nil {
				return err
			}
		}
		return nil
	})
	if errors.Is(err, db.ErrNoRiverProducer) {
		return nil
	}
	return err
}

// RetryNotice requeues a retained failure for an incident the operator can
// manage. The existing job keeps its identity, episode and audience.
func RetryNotice(ctx context.Context, d *db.DB, id uuid.UUID, mid *uuid.UUID, jobID int64) error {
	return d.RunInTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		q := d.NewWithPgxTx(tx).Gen(ctx)
		notFound := apperr.New(http.StatusNotFound, billing.CodeResourceNotFound, "incident notice job not found")
		if err := q.LockIncidents(ctx, gen.LockIncidentsParams{Ids: []uuid.UUID{id}, MerchantID: mid}); err != nil {
			return err
		}
		row, err := q.GetIncident(ctx, gen.GetIncidentParams{ID: id, MerchantID: mid})
		if errors.Is(err, pgx.ErrNoRows) {
			return notFound
		}
		if err != nil {
			return err
		}
		if err := q.LockNotice(ctx, noticeLockKey(row, row.Episode)); err != nil {
			return err
		}
		jobs, err := db.ListRiverJobsWith(ctx, q, river.NewJobListParams().Kinds(NoticeKind).IDs(jobID).First(1))
		if err != nil {
			return err
		}
		if len(jobs.Jobs) == 0 {
			return notFound
		}
		job := jobs.Jobs[0]
		var args NoticeArgs
		if err := json.Unmarshal(job.EncodedArgs, &args); err != nil {
			return err
		}
		if args.IncidentID != id || models.DerefUUID(args.MerchantID) != models.DerefUUID(mid) {
			return notFound
		}
		n, err := read(ctx, q, row, args.Episode, "")
		if err != nil {
			return err
		}
		opening := args.State == StateOpen && args.Severity == string(Critical)
		if n.withdrawn || n.severity != string(Critical) || n.supersededGroup(args) || n.group == nil && !opening {
			return apperr.Conflictf("the job does not publish a current critical incident notice")
		}
		switch job.State {
		case rivertype.JobStateScheduled, rivertype.JobStateRetryable, rivertype.JobStateCancelled, rivertype.JobStateDiscarded:
			_, err := db.RetryRiverJobWith(ctx, q, jobID)
			if errors.Is(err, rivertype.ErrNotFound) {
				return notFound
			}
			return err
		}
		return nil
	})
}

// told reports an incident its audience is told of: open, needing a person.
func told(f gen.BillingIncident) bool {
	return f.ID != uuid.Nil && f.State == StateOpen && f.NeedsPerson
}

// changed tells of an incident's transition from before (zero when new) to
// after, in the transaction that made it: a holding incident that closed
// releases what it held; the notice job is queued, and a merchant's incident
// of AudienceMerchant records its incident.* host event. Opening, or growing
// graver, while it needs a person publishes; closing withdraws.
func changed(ctx context.Context, q *gen.Queries, before, after gen.BillingIncident) error {
	if before.State == StateOpen && after.State != StateOpen {
		if t, _ := Lookup(after.Type); t.Hold != "" {
			if err := release(ctx, q, after.ID); err != nil {
				return err
			}
		}
	}
	was, is := told(before), told(after)
	var event billing.HostEventType
	switch {
	case is && (!was || before.Episode != after.Episode):
		event = billing.HostEventIncidentOpened
	case is && Severity(after.Severity).Graver(Severity(before.Severity)):
		event = billing.HostEventIncidentUpdated
	case was && !is:
		event = billing.HostEventIncidentResolved
	default:
		return nil
	}
	args := NoticeArgs{MerchantID: after.MerchantID, IncidentID: after.ID, Episode: after.Episode, Severity: after.Severity, State: after.State}
	if t, _ := Lookup(after.Type); t.Grouped {
		cycle, err := changeNoticeGroup(ctx, q, after)
		if err != nil {
			return err
		}
		args.GroupCycle = cycle
		if !is && after.State == StateOpen {
			args.State = StateResolved
		}
	}
	// A process that binds no River (an operator command) tells no one; the
	// next episode's notice withdraws this one's.
	if _, err := db.InsertRiverJobWith(ctx, q, args, nil); err != nil && !errors.Is(err, db.ErrNoRiverProducer) {
		return fmt.Errorf("queue the notice of incident %s: %w", after.ID, err)
	}
	if after.MerchantID == nil || IsOps(after.Type) {
		return nil
	}
	data, err := json.Marshal(HostEvent(after))
	if err != nil {
		return err
	}
	key := fmt.Sprintf("%s:%s:%d", event, after.ID, after.Episode)
	if event == billing.HostEventIncidentUpdated {
		key += ":" + after.Severity
	}
	return hostevents.Record(ctx, q, hostevents.Fact{MerchantID: *after.MerchantID, EventType: string(event), SubjectType: "incident",
		SubjectID: after.ID, OccurredAt: after.UpdatedAt, Data: data, DedupeKey: key})
}

// changeNoticeGroup records the group's zero-to-open transition where the
// incident changes, while serializing decisions about the same group.
func changeNoticeGroup(ctx context.Context, q *gen.Queries, row gen.BillingIncident) (int64, error) {
	if err := q.LockNotice(ctx, noticeLockKey(row, row.Episode)); err != nil {
		return 0, err
	}
	group, err := q.GetIncidentNoticeGroup(ctx, gen.GetIncidentNoticeGroupParams{
		MerchantID: *row.MerchantID, Type: row.Type, PspID: row.PspID,
	})
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return 0, err
	}
	current, err := q.IncidentGroup(ctx, gen.IncidentGroupParams{MerchantID: row.MerchantID, Type: row.Type, PspID: row.PspID})
	if err != nil {
		return 0, err
	}
	open := current.Open > 0
	if group.Cycle > 0 && group.Open == open {
		return group.Cycle, nil
	}
	if group.Cycle == 0 || open {
		group.Cycle++
		group.OpenedAt = row.UpdatedAt
	}
	err = q.SetIncidentNoticeGroup(ctx, gen.SetIncidentNoticeGroupParams{
		MerchantID: *row.MerchantID, Type: row.Type, PspID: row.PspID,
		Cycle: group.Cycle, OpenedAt: group.OpenedAt, Open: open,
	})
	return group.Cycle, err
}

// resetNoticeEndpoints closes the merchant's notice circuits and wakes its
// waiting customer notices when its notices.endpoint incident is closed
// directly (resolved or dismissed). Auto-resolving the incident because an
// individual endpoint or held-notice item cleared must not disturb unrelated
// endpoints' open circuits or waiting jobs.
func resetNoticeEndpoints(ctx context.Context, q *gen.Queries, before, after gen.BillingIncident) error {
	if before.State != StateOpen || after.State == StateOpen || after.Type != NoticesEndpoint || after.MerchantID == nil {
		return nil
	}
	if _, err := q.CloseMerchantNoticeCircuits(ctx, *after.MerchantID); err != nil {
		return err
	}
	return WakeCustomerNotices(ctx, q, *after.MerchantID)
}

// HostEvent is f as its incident.* event states it.
func HostEvent(f gen.BillingIncident) billing.IncidentHostEvent {
	e := billing.IncidentHostEvent{IncidentID: billing.IncidentID(f.ID), Type: f.Type, Subject: f.Subject, Severity: f.Severity,
		Status: billing.IncidentStatus(f.State), Episode: f.Episode}
	if f.PspID != nil {
		psp := billing.PSPID(*f.PspID)
		e.PSPID = &psp
	}
	return e
}

// WakeCustomerNotices makes the merchant's waiting customer notice jobs run
// now: a destination that took none may take them again. A process with no
// River producer leaves them to their snooze.
func WakeCustomerNotices(ctx context.Context, q *gen.Queries, merchant uuid.UUID) error {
	params := river.NewJobListParams().Kinds(customernotice.JobKind).States(rivertype.JobStateScheduled).
		Where("args->>'merchant_id' = @merchant_id", river.NamedArgs{"merchant_id": merchant.String()})
	err := db.WakeRiverJobsWith(ctx, q, params, func(*rivertype.JobRow) error { return nil })
	if err != nil && !errors.Is(err, db.ErrNoRiverProducer) {
		return fmt.Errorf("wake the customer notices of %s: %w", merchant, err)
	}
	return nil
}
