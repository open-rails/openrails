package alerting

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/destructive"
	"github.com/open-rails/openrails/internal/findings"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/modules/alerting/alertjob"
)

// The operator alert job is alertjob's, below the modules that raise findings.
const DeliveryKind = alertjob.DeliveryKind

// ErrUndeliverable means the channel cannot deliver until the operator wires
// or fixes it.
var ErrUndeliverable = errors.New("operator alert cannot be delivered")

// undeliverableType is the finding of channels alerts cannot reach.
const undeliverableType = "life.alerts.undeliverable"

type (
	DeliveryArgs = alertjob.DeliveryArgs
	HoldAlert    = alertjob.HoldAlert
	FindingAlert = alertjob.FindingAlert
	PSPAlert     = alertjob.PSPAlert
)

// Channels snapshots the destinations of a's alert: the alert email, and the
// enabled alert webhooks. A finding's type names its channel (the email and
// the webhooks, or the webhooks); one whose episode ended or was
// acknowledged has none. Call outside a transaction: configuration may use
// Vault.
func (s *Service) Channels(ctx context.Context, a DeliveryArgs) ([]ChannelRef, error) {
	if s == nil || s.store == nil || s.store.config == nil {
		return nil, errors.New("operator alert service is not configured")
	}
	email, hooks := true, true
	if a.Finding != nil {
		_, current, err := s.episode(ctx, *a.Finding)
		if err != nil || !current {
			return nil, err
		}
		email = a.Finding.Channel == string(findings.AlertEmail)
	}
	out := []ChannelRef{}
	if email {
		recipient, err := s.alertEmail(ctx)
		if err != nil {
			return nil, err
		}
		if recipient != "" {
			out = append(out, ChannelRef{Type: ChannelEmail})
		}
	}
	if hooks {
		list, err := s.store.listWebhooks(ctx, nil)
		if err != nil {
			return nil, err
		}
		for _, h := range list {
			if h.Enabled {
				id := h.ID
				out = append(out, ChannelRef{Type: ChannelWebhook, WebhookID: &id})
			}
		}
	}
	return out, nil
}

// Deliver attempts a's delivery to its channel. Only success completes its
// job, and clears the channel's undeliverable record; a channel that cannot
// deliver answers ErrUndeliverable, other failures stay retryable. A
// repeated webhook delivery carries the same idempotency key; email is
// at-least-once across a lost ACK. A finding whose episode ended, or a
// destination removed or disabled, is sent nothing.
func (s *Service) Deliver(ctx context.Context, a DeliveryArgs) error {
	if a.Channel == nil {
		return errors.New("operator alert delivery names no channel")
	}
	var alert Alert
	var key string
	actor := destructive.Actor{Issuer: "openrails:automation", ID: "operator_alert"}
	switch {
	case a.Hold != nil:
		h := a.Hold
		if h.ActorIssuer != "" && h.ActorID != "" {
			actor = destructive.Actor{Issuer: h.ActorIssuer, ID: h.ActorID, Credential: h.Credential}
		}
		alert = Alert{Title: "External writes tripped their breaker", Severity: SeverityCritical,
			Summary:       fmt.Sprintf("The %s breaker tripped (%s). The affected external activity waits until there is room in its quota or an authorized operator clears the hold.", h.Scope, h.ID),
			DashboardLink: s.opsLink("destructive_hold=" + h.ID.String()), FiredAt: h.OpenedAt}
		if h.Scope == string(destructive.ScopeErasure) {
			alert.Title = "Contact erasures reached their limit"
			alert.Summary = fmt.Sprintf("Contact erasures wait for an authorized operator to clear hold %s.", h.ID)
		}
		key = "destructive-hold:" + h.ID.String()
	case a.PSP != nil:
		alert = s.pspAlert(*a.PSP)
		key = "psp:" + a.PSP.ID.String() + ":" + strconv.FormatInt(a.PSP.StaleSince.UnixMicro(), 10) + ":" + strconv.FormatBool(a.PSP.Recovered)
	case a.Finding != nil:
		row, current, err := s.episode(ctx, *a.Finding)
		if err != nil || !current {
			return err
		}
		digest, err := s.digest(ctx, row)
		if err != nil {
			return err
		}
		// The alert states the severity its episode was claimed at.
		row.Severity = a.Finding.Severity
		alert = s.findingAlert(row, digest)
		key = "finding:" + row.ID.String() + ":" + strconv.FormatInt(int64(a.Finding.Episode), 10) + ":" + a.Finding.Severity
	default:
		return errors.New("operator alert names no source")
	}
	return s.deliverOnce(ctx, *a.Channel, alert, actor, key)
}

// episode reads the finding f names; current while f's episode is open,
// needs a person and is neither acknowledged nor snoozed.
func (s *Service) episode(ctx context.Context, f FindingAlert) (gen.BillingOperatorFinding, bool, error) {
	var row gen.BillingOperatorFinding
	err := s.db.RunInMerchantConn(ctx, func(ctx context.Context) error {
		var err error
		row, err = s.db.Gen(ctx).GetReconciliationFinding(ctx, f.ID)
		return err
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return row, false, nil
	}
	if err != nil {
		return row, false, err
	}
	current := row.Status == findings.StatusRequiresReview && row.Episode == f.Episode &&
		!findings.Acknowledged(row) && !findings.Snoozed(row, s.now())
	return row, current, nil
}

// digestSize is how many affected records an alert names.
const digestSize = 10

// digest is how many records the finding's cause affects now and the first
// of them; for findings of one subject, the open findings of its group (type
// and PSP), the alerting one first, which alert once.
func (s *Service) digest(ctx context.Context, row gen.BillingOperatorFinding) (findingDigest, error) {
	var out findingDigest
	err := s.db.RunInMerchantConn(ctx, func(ctx context.Context) error {
		q := s.db.Gen(ctx)
		if spec, ok := findings.Lookup(row.FindingType); ok && spec.Cause == findings.CauseSubject {
			group, err := q.ListOpenFindingGroup(ctx, gen.ListOpenFindingGroupParams{MerchantID: row.MerchantID, FindingType: row.FindingType, PspID: row.PspID, ID: row.ID, RowLimit: digestSize})
			for _, g := range group {
				out.total, out.first = g.Total, append(out.first, g.CauseKey)
			}
			return err
		}
		subjects, err := q.ListFindingSubjects(ctx, gen.ListFindingSubjectsParams{MerchantID: row.MerchantID, FindingID: row.ID, RowLimit: digestSize})
		for _, subject := range subjects {
			out.first = append(out.first, subject.SubjectKey)
		}
		out.total = int64(row.SubjectCount)
		return err
	})
	return out, err
}

// findingDigest is what an alert counts and names.
type findingDigest struct {
	total int64
	first []string
}

// alertEmail is the merchant's alert address; empty when it has none.
func (s *Service) alertEmail(ctx context.Context) (string, error) {
	var recipient string
	err := s.db.RunInMerchantConn(ctx, func(ctx context.Context) error {
		settings, _, err := s.deliverer.cfgStore.Get(ctx)
		recipient = strings.TrimSpace(settings.AlertEmail)
		return err
	})
	return recipient, err
}

// deliverOnce makes one attempt to send alert to channel; key identifies the
// alert to a webhook across retries.
func (s *Service) deliverOnce(ctx context.Context, channel ChannelRef, alert Alert, actor destructive.Actor, key string) error {
	switch {
	case channel.Type == ChannelEmail:
		recipient, err := s.alertEmail(ctx)
		if err != nil {
			return err
		}
		if recipient == "" {
			break // The operator removed the destination.
		}
		if s.deliverer.email == nil || !s.deliverer.email.IsEnabled() {
			return fmt.Errorf("%w: email sender is not configured", ErrUndeliverable)
		}
		html, plain := renderEmail(alert)
		if err := s.admitDelivery(ctx, actor, "send_operator_email", key); err != nil {
			return err
		}
		if err := s.deliverer.email.SendEmail(ctx, recipient, alertTitle(alert), html, plain); err != nil {
			return errors.New("operator alert email delivery failed")
		}
	case channel.Type == ChannelWebhook && channel.WebhookID != nil:
		hook, err := s.store.getWebhook(ctx, *channel.WebhookID)
		if errors.Is(err, ErrWebhookNotFound) {
			break
		}
		if err != nil {
			return err
		}
		if !hook.Enabled {
			break
		}
		body, err := shapeWebhookBody(hook.Format, alert)
		if err != nil {
			return err
		}
		if err = s.outbound.ValidateURL(hook.url); err != nil {
			return fmt.Errorf("%w: destination refused", ErrUndeliverable)
		}
		deliveryKey := key + ":" + hook.ID.String()
		if err := s.admitDelivery(ctx, actor, "send_operator_webhook", deliveryKey); err != nil {
			return err
		}
		status, err := s.deliverer.post(ctx, hook.url, body, deliveryKey)
		if err != nil {
			return errors.New("operator alert webhook delivery failed")
		}
		if status < 200 || status >= 300 {
			return fmt.Errorf("operator alert webhook returned status %d", status)
		}
	default:
		return errors.New("invalid operator alert channel")
	}
	// Delivered, or its destination is gone: the channel is not undeliverable.
	mid, err := merchant.Require(ctx)
	if err != nil {
		return err
	}
	return s.db.RunInMerchantConn(ctx, func(ctx context.Context) error {
		_, err := findings.Clear(ctx, s.db.Gen(ctx), mid.UUID(), undeliverableType, channelSubject(channel))
		return err
	})
}

// admitDelivery counts an attempt because delivery can succeed before the sender returns an error.
func (s *Service) admitDelivery(ctx context.Context, actor destructive.Actor, kind, target string) error {
	if s.admissions == nil {
		return errors.New("operator notification breaker is not wired")
	}
	mid, err := merchant.Require(ctx)
	if err != nil {
		return err
	}
	id, err := uuid.NewV7()
	if err != nil {
		return err
	}
	return s.admissions.AdmitExternalWrite(ctx, destructive.Spend{
		MerchantID: mid.UUID(), Class: destructive.Email, Units: 1,
		Actor: actor,
		Kind:  kind, Target: target,
	}, "operator_notification:"+id.String(), nil)
}

// Undeliverable records that alerts cannot reach channel: it cannot deliver
// (ErrUndeliverable), or its retries ran out. One record per channel; its
// next delivery clears it. The deliveries wait for the channel meanwhile.
func (s *Service) Undeliverable(ctx context.Context, channel ChannelRef, cause error) error {
	mid, err := merchant.Require(ctx)
	if err != nil {
		return err
	}
	action := "Alerts to the alert email failed for two days: check the mail sender, or remove the alert address. They wait for it."
	switch {
	case channel.Type == ChannelEmail && errors.Is(cause, ErrUndeliverable):
		action = "No email sender is wired: wire one, or remove the alert address. Alerts to it wait."
	case channel.Type == ChannelWebhook && errors.Is(cause, ErrUndeliverable):
		action = "The alert webhook's URL is refused: fix it, or remove the webhook. Alerts to it wait."
	case channel.Type == ChannelWebhook:
		action = "Alerts to the alert webhook failed for two days: fix it, or remove it. They wait for it."
	}
	evidence, err := json.Marshal(map[string]string{"channel": channelSubject(channel), "error": cause.Error()})
	if err != nil {
		return err
	}
	return s.db.RunInMerchantConn(ctx, func(ctx context.Context) error {
		_, err := findings.Raise(ctx, s.db.Gen(ctx), findings.Observation{MerchantID: mid.UUID(), FindingType: undeliverableType,
			SubjectKey: channelSubject(channel), RecommendedAction: &action, Evidence: evidence})
		return err
	})
}

// channelSubject names a channel as its undeliverable record.
func channelSubject(channel ChannelRef) string {
	if channel.WebhookID != nil {
		return string(channel.Type) + ":" + channel.WebhookID.String()
	}
	return string(channel.Type)
}
