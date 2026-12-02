// Package alertjob is the operator alert job and the sweep that claims a
// finding's episode and queues its alert. Raisers never notify: a finding's
// alert is due when its episode opens (the store schedules it), and the sweep
// sends it once after the digest window. alerting delivers the job.
package alertjob

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/rivertype"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/findings"
	"github.com/open-rails/openrails/internal/merchant"
)

// DeliveryKind is the operator alert job.
const DeliveryKind = "openrails.operator_alert"

// ChannelType is a delivery sink kind.
type ChannelType string

const (
	ChannelEmail   ChannelType = "email"
	ChannelWebhook ChannelType = "webhook"
)

// ChannelRef identifies a notification destination. A webhook ref names
// one of the merchant document's alert webhooks; email carries no reference.
type ChannelRef struct {
	Type      ChannelType `json:"type"`
	WebhookID *uuid.UUID  `json:"webhook_id,omitempty"`
}

// DeliveryArgs is one operator alert: its fanout to the configured channels
// (Channel nil), or its delivery to one. Its source is a destructive-action
// hold, a PSP's stale episode or a finding's episode. It stores channel references,
// never webhook URLs or credentials.
type DeliveryArgs struct {
	MerchantID uuid.UUID     `json:"merchant_id"`
	Hold       *HoldAlert    `json:"hold,omitempty"`
	Finding    *FindingAlert `json:"finding,omitempty"`
	PSP        *PSPAlert     `json:"psp,omitempty"`
	Channel    *ChannelRef   `json:"channel,omitempty"`
}

// HoldAlert is a destructive-action incident.
type HoldAlert struct {
	ID          uuid.UUID `json:"id"`
	Scope       string    `json:"scope"`
	OpenedAt    time.Time `json:"opened_at"`
	ActorIssuer string    `json:"actor_issuer,omitempty"`
	ActorID     string    `json:"actor_id,omitempty"`
	Credential  string    `json:"credential,omitempty"`
}

// PSPAlert is a PSP's stale episode crossing into warning or critical, or its
// recovery with what the catch-up found: once per crossing.
type PSPAlert struct {
	ID           uuid.UUID  `json:"id"`
	Key          string     `json:"key"`
	Rail         string     `json:"rail"`
	Cause        string     `json:"cause"`
	Severity     string     `json:"severity"`
	StaleSince   time.Time  `json:"stale_since"`
	KnownThrough *time.Time `json:"known_through,omitempty"`
	Recovered    bool       `json:"recovered,omitempty"`
	Renewed      int64      `json:"renewed,omitempty"`
	Failed       int64      `json:"failed,omitempty"`
	Canceled     int64      `json:"canceled,omitempty"`
	Unconfirmed  int64      `json:"unconfirmed,omitempty"`
}

// FindingAlert is one episode of a finding, at the severity it alerted at,
// to the channel its type names (findings.Alert).
type FindingAlert struct {
	ID       uuid.UUID `json:"id"`
	Episode  int32     `json:"episode"`
	Severity string    `json:"severity"`
	Channel  string    `json:"channel"`
}

func (DeliveryArgs) Kind() string { return DeliveryKind }

// InsertOpts retries each delivery on its own for about two days (54
// retries: 1⁴+…+7⁴ seconds, then hourly); then its channel is a finding and
// the delivery waits for it. Arguments deduplicate, completed jobs included,
// so a delivered alert is never sent again.
func (DeliveryArgs) InsertOpts() river.InsertOpts {
	return river.InsertOpts{Queue: "billing", MaxAttempts: 55, UniqueOpts: river.UniqueOpts{ByArgs: true, ByState: []rivertype.JobState{
		rivertype.JobStateAvailable, rivertype.JobStateCompleted, rivertype.JobStatePending,
		rivertype.JobStateRetryable, rivertype.JobStateRunning, rivertype.JobStateScheduled}}}
}

// Valid reports whether a names its merchant and exactly one source.
func (a DeliveryArgs) Valid() bool {
	sources := 0
	for _, set := range []bool{a.Hold != nil, a.Finding != nil, a.PSP != nil} {
		if set {
			sources++
		}
	}
	switch {
	case a.MerchantID == uuid.Nil || sources != 1:
		return false
	case a.Hold != nil:
		return a.Hold.ID != uuid.Nil
	case a.PSP != nil:
		return a.PSP.ID != uuid.Nil
	default:
		return a.Finding.ID != uuid.Nil
	}
}

// SettleDue decides one finding's alert pending for window at now
// (findings.DecideAlert) in one transaction: it claims the episode and queues
// its alert, settles it silently, or reschedules it. A finding settled
// meanwhile, or held by another sweep, is left.
func SettleDue(ctx context.Context, database *db.DB, merchantID, findingID uuid.UUID, window time.Duration, now time.Time) error {
	ctx = merchant.WithID(ctx, billing.MerchantID(merchantID))
	err := database.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		q := database.NewWithPgxTx(tx).Gen(ctx)
		f, err := q.LockDueFindingAlert(ctx, gen.LockDueFindingAlertParams{MerchantID: merchantID, ID: findingID, WindowSeconds: window.Seconds()})
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		group := ""
		if spec, ok := findings.Lookup(f.FindingType); ok && spec.Cause == findings.CauseSubject {
			if group, err = q.GetFindingGroupAlertSeverity(ctx, gen.GetFindingGroupAlertSeverityParams{MerchantID: merchantID, FindingType: f.FindingType, PspID: f.PspID, ID: f.ID}); err != nil {
				return err
			}
		}
		d := findings.DecideAlert(f, group, now)
		if err := q.SettleFindingAlert(ctx, gen.SettleFindingAlertParams{PendingAt: d.PendingAt, Claim: d.Claim, Sent: d.Send, Now: now,
			CarryAck: d.CarryAck, MerchantID: merchantID, ID: findingID}); err != nil {
			return err
		}
		if !d.Send {
			return nil
		}
		_, err = database.InsertRiverJobTx(ctx, tx, DeliveryArgs{MerchantID: merchantID,
			Finding: &FindingAlert{ID: findingID, Episode: f.Episode, Severity: f.Severity, Channel: string(d.Channel)}}, nil)
		return err
	})
	if err != nil {
		return fmt.Errorf("settle finding %s alert: %w", findingID, err)
	}
	return nil
}
