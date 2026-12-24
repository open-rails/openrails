package incidents

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/riverqueue/river"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/merchant"
)

// NoticeAudience is who incidents are told to: a merchant's operators, or with
// no merchant the deployment's, through their inbox at endpoint (its name and
// configuration). No inbox tells no one.
type NoticeAudience interface {
	Operators(ctx context.Context, merchant *billing.MerchantID) (inbox Inbox, endpoint string, operators []string, err error)
}

// Inbox applies notice changes: the operators' inbox's producer channel (a
// notify.Publisher behind notificationinbox). An error wrapping ErrRefused is
// the inbox's refusal of a change itself, which no retry fixes.
type Inbox interface {
	Send(ctx context.Context, changes []Notice) error
}

// ErrRefused is an inbox's refusal of a notice change itself.
var ErrRefused = errors.New("incident notice refused by the inbox")

// ErrNoNoticeRoute means an actionable critical notice has no publisher or recipients.
var ErrNoNoticeRoute = errors.New("critical incident notice has no publisher or recipients")

// CriticalDeliveryError describes a failed publication of a current critical notice.
type CriticalDeliveryError struct {
	Type     string
	Audience string
	ReadAt   time.Time
	Err      error
}

func (e *CriticalDeliveryError) Error() string { return e.Err.Error() }
func (e *CriticalDeliveryError) Unwrap() error { return e.Err }

// Notice is one change to one operator's notice of an incident: its content
// published, or withdrawn. Sequence orders a notice's changes.
type Notice struct {
	Recipient string
	ID        string
	Sequence  int64
	Withdrawn bool
	Kind      string
	Data      json.RawMessage
	CreatedAt time.Time
	Severity  string
}

// NoticeKindOf is the kind of an incident notice in the inbox.
const NoticeKindOf = "openrails.incident"

// notice is an incident's notice as it stands: published, or withdrawn;
// previous is its episode before's, withdrawn with a publication. endpoint
// and recipients are who holds it open, as last delivered; past is an
// episode the incident has left, whose delivery records none.
type notice struct {
	id         string
	previous   string
	group      *gen.BillingIncidentNoticeGroup
	withdrawn  bool
	past       bool
	endpoint   *string
	recipients []string
	readAt     time.Time
	severity   string
	createdAt  time.Time
	data       map[string]any
}

func (n notice) supersededGroup(args NoticeArgs) bool {
	return n.group != nil && n.group.Cycle != args.GroupCycle
}

// Deliver tells an incident's audience of it as it now stands: its notice
// published while it is open and needs a person, else withdrawn. A
// merchant's AudienceOps incident is told to the deployment's operators,
// never the merchant's. A grouped type has one notice per type and PSP while
// any is open. Each change
// carries the database's clock at the read, taken under the notice's lock,
// so the latest read wins whatever order jobs run in.
//
// A merchant's notice is withdrawn from everyone it was delivered to, also
// those since gone from its destination's operators, and once it is told to
// operators it records them. A redelivery (NoticeArgs.Audience) tells an open
// notice to operators who do not yet hold it.
func Deliver(ctx context.Context, d *db.DB, audience NoticeAudience, consoleURL string, args NoticeArgs) error {
	var scope *billing.MerchantID
	if args.MerchantID != nil {
		m := billing.MerchantID(*args.MerchantID)
		scope = &m
		ctx = merchant.WithID(ctx, m)
	}
	var n notice
	found := true
	var typ string
	err := d.RunInTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		q := d.NewWithPgxTx(tx).Gen(ctx)
		get := func() (gen.BillingIncident, error) {
			return q.GetIncident(ctx, gen.GetIncidentParams{ID: args.IncidentID, MerchantID: args.MerchantID})
		}
		row, err := get()
		if errors.Is(err, pgx.ErrNoRows) {
			found = false
			return nil
		}
		if err != nil {
			return err
		}
		// Read it again under its notice's lock: what was read before may
		// be older than a delivery that took the lock first.
		if err := q.LockNotice(ctx, noticeLockKey(row, args.Episode)); err != nil {
			return err
		}
		if row, err = get(); err != nil {
			return err
		}
		typ = row.Type
		n, err = read(ctx, q, row, args.Episode, consoleURL)
		return err
	})
	if err != nil || !found || n.supersededGroup(args) {
		return err
	}
	if IsOps(typ) {
		scope = nil
	}
	critical := !n.withdrawn && n.severity == string(Critical)
	failure := func(err error) error {
		if !critical || err == nil {
			return err
		}
		target := "merchant"
		if scope == nil {
			target = "deployment"
		}
		return &CriticalDeliveryError{Type: typ, Audience: target, ReadAt: n.readAt, Err: err}
	}
	inbox, endpoint, operators, err := audience.Operators(ctx, scope)
	if err != nil {
		return failure(err)
	}
	// gone hold it here but are no longer among the operators; at a
	// destination since replaced it cannot be withdrawn.
	here := scope != nil && inbox != nil && n.endpoint != nil && *n.endpoint == endpoint
	var gone []string
	if here {
		for _, r := range n.recipients {
			if !slices.Contains(operators, r) {
				gone = append(gone, r)
			}
		}
	}
	if args.Audience != "" && (n.withdrawn || len(gone) == 0 && (len(operators) == 0 || here && len(n.recipients) == len(operators))) {
		return nil // every operator holds it already
	}
	if inbox == nil || len(operators)+len(gone) == 0 {
		if critical {
			return failure(ErrNoNoticeRoute)
		}
		return nil
	}
	data, err := json.Marshal(n.data)
	if err != nil {
		return river.JobCancel(err)
	}
	changes := make([]Notice, 0, len(operators))
	sequence := n.readAt.UnixMicro()
	var retireThrough int64
	if n.group != nil {
		retireThrough = n.group.Cycle
		if !n.withdrawn {
			retireThrough--
		}
	}
	for i, op := range slices.Concat(operators, gone) {
		if n.group == nil || !n.withdrawn {
			c := Notice{Recipient: op, ID: n.id, Sequence: sequence, Withdrawn: n.withdrawn || i >= len(operators)}
			if !c.Withdrawn {
				c.Kind, c.Data, c.CreatedAt, c.Severity = NoticeKindOf, data, n.createdAt, n.severity
			}
			changes = append(changes, c)
		}
		if n.previous != "" {
			// The episode before may have closed where no job could tell.
			changes = append(changes, Notice{Recipient: op, ID: n.previous, Sequence: sequence, Withdrawn: true})
		}
		if n.group != nil {
			for cycle := n.group.WithdrawnThrough + 1; cycle <= retireThrough; cycle++ {
				changes = append(changes, Notice{Recipient: op, ID: groupedNoticeID(n.group.ID, cycle), Sequence: sequence, Withdrawn: true})
			}
		}
	}
	if err := inbox.Send(ctx, changes); err != nil {
		return failure(err)
	}
	q := d.Gen(ctx)
	if scope != nil && !n.past {
		var at *string
		var holders []string
		if !n.withdrawn && len(operators) > 0 {
			at, holders = &endpoint, operators
		}
		if n.group != nil {
			err = q.RecordIncidentGroupNoticeAudience(ctx, gen.RecordIncidentGroupNoticeAudienceParams{
				MerchantID: n.group.MerchantID, ID: n.group.ID, Endpoint: at, Recipients: holders,
			})
		} else {
			err = q.RecordIncidentNoticeAudience(ctx, gen.RecordIncidentNoticeAudienceParams{
				MerchantID: *args.MerchantID, ID: args.IncidentID, Endpoint: at, Recipients: holders,
			})
		}
		if err != nil {
			return err
		}
	}
	if n.group != nil && retireThrough > n.group.WithdrawnThrough {
		if err := q.RecordIncidentGroupWithdrawals(ctx, gen.RecordIncidentGroupWithdrawalsParams{
			MerchantID: n.group.MerchantID, ID: n.group.ID, Through: retireThrough,
		}); err != nil {
			return err
		}
	}
	if critical && len(operators) == 0 {
		return failure(ErrNoNoticeRoute)
	}
	return nil
}

func noticeLockKey(row gen.BillingIncident, episode int32) string {
	const prefix = "openrails.incident_notice:"
	if t, _ := Lookup(row.Type); t.Grouped {
		psp := "none"
		if row.PspID != nil {
			psp = row.PspID.String()
		}
		return prefix + row.MerchantID.String() + ":" + row.Type + ":" + psp
	}
	return prefix + NoticeID(row.ID, episode)
}

func groupedNoticeID(id uuid.UUID, cycle int64) string {
	return fmt.Sprintf("incidents:%s:%d", id, cycle)
}

// read is row's notice in episode, read under its lock with the clock that
// orders it: an episode that is over is withdrawn.
func read(ctx context.Context, q *gen.Queries, row gen.BillingIncident, episode int32, consoleURL string) (notice, error) {
	t, _ := Lookup(row.Type)
	at, err := q.NoticeClock(ctx)
	if err != nil {
		return notice{}, err
	}
	n := notice{id: NoticeID(row.ID, episode), readAt: at, severity: row.Severity, createdAt: row.OpenedAt}
	n.data = map[string]any{"incident_id": billing.IncidentID(row.ID).String(), "type": row.Type, "label": t.Label, "fix": t.Fix,
		"title": t.Label, "body": t.Fix,
		"subject": row.Subject, "severity": row.Severity, "deployment": row.MerchantID == nil,
		"link": incidentLink(consoleURL, "/"+billing.IncidentID(row.ID).String(), row.MerchantID), "actions": actions(row)}
	if row.PspID != nil {
		n.data["psp_id"] = billing.PSPID(*row.PspID).String()
	}
	if row.ItemsDropped > 0 {
		n.data["items_dropped"] = row.ItemsDropped
	}
	if !t.Grouped {
		n.past = row.Episode != episode
		n.withdrawn = !told(row) || n.past
		n.endpoint, n.recipients = row.NoticeEndpoint, row.NoticeRecipients
		if !n.withdrawn && episode > 1 {
			n.previous = NoticeID(row.ID, episode-1)
		}
		return n, nil
	}
	group, err := q.IncidentGroup(ctx, gen.IncidentGroupParams{Type: row.Type, MerchantID: row.MerchantID, PspID: row.PspID})
	if err != nil {
		return notice{}, err
	}
	cycle, err := q.GetIncidentNoticeGroup(ctx, gen.GetIncidentNoticeGroupParams{Type: row.Type, MerchantID: *row.MerchantID, PspID: row.PspID})
	if err != nil {
		return notice{}, err
	}
	n.group = &cycle
	n.endpoint, n.recipients = cycle.NoticeEndpoint, cycle.NoticeRecipients
	n.id = groupedNoticeID(cycle.ID, cycle.Cycle)
	n.createdAt = cycle.OpenedAt
	n.withdrawn = !cycle.Open
	n.severity = group.Severity
	n.data["severity"] = group.Severity
	n.data["open"] = group.Open
	n.data["link"] = incidentLink(consoleURL, "?"+url.Values{"type": {row.Type}}.Encode(), row.MerchantID)
	return n, nil
}

// incidentLink is the console page at path, naming a merchant's incident's
// merchant (#merchant=) so a console serving several opens it there.
func incidentLink(consoleURL, path string, merchant *uuid.UUID) string {
	base := strings.TrimRight(consoleURL, "/")
	if merchant == nil {
		return base + "/deployment/incidents" + path
	}
	return base + "/billing/ops/incidents" + path + "#merchant=" + billing.MerchantID(*merchant).String()
}

// actions are what a person may do now about row, each its route.
func actions(row gen.BillingIncident) []map[string]string {
	id := billing.IncidentID(row.ID).String()
	base := "/v1/incidents/"
	if row.MerchantID == nil {
		base = "/v1/deployment/incidents/"
	}
	route := func(name, verb string) map[string]string {
		return map[string]string{"name": name, "method": "POST", "path": base + id + "/" + verb}
	}
	t, _ := Lookup(row.Type)
	out := []map[string]string{route("acknowledge", "acknowledge"), route("snooze", "snooze"), route("dismiss", "dismiss")}
	if !t.Kept {
		out = append(out, route("resolve", "resolve"))
	}
	if row.MerchantID != nil {
		for _, a := range t.Actions {
			out = append(out, route(string(a), "actions/"+string(a)))
		}
	}
	return out
}

// NoticeID is the inbox id of id's notice in episode, for a type told one
// notice per incident.
func NoticeID(id uuid.UUID, episode int32) string { return fmt.Sprintf("incident:%s:%d", id, episode) }
