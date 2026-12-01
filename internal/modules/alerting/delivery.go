package alerting

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"

	"github.com/jackc/pgx/v5"

	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/findings"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/modules/alerting/alertjob"
)

// The operator alert job is alertjob's, below the modules that raise findings.
const DeliveryKind = alertjob.DeliveryKind

// ErrUndeliverable means the operator must repair or remove the channel.
var ErrUndeliverable = errors.New("operator alert cannot be delivered")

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
		current, err := s.episode(ctx, *a.Finding)
		if err != nil || len(current) == 0 {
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

// Deliver attempts a's delivery to its channel. Permanent failures raise a
// finding; other failures stay retryable. A repeated webhook delivery carries
// the same idempotency key; email is at-least-once across a lost ACK. An ended
// episode or a removed or disabled destination is sent nothing.
func (s *Service) Deliver(ctx context.Context, a DeliveryArgs) error {
	if a.Channel == nil {
		return errors.New("operator alert delivery names no channel")
	}
	var alert Alert
	var key string
	switch {
	case a.Hold != nil:
		h := a.Hold
		alert = Alert{Title: "Destructive actions tripped their breaker", Severity: SeverityCritical,
			Summary:       fmt.Sprintf("The %s destructive-action breaker tripped (%s). New destructive actions are refused and irreversible provider writes held until its window rolls back under quota or an authorized operator resets it.", h.Scope, h.ID),
			DashboardLink: s.opsLink("destructive_hold=" + h.ID.String()), FiredAt: h.OpenedAt}
		key = "destructive-hold:" + h.ID.String()
	case a.PSP != nil:
		alert = s.pspAlert(*a.PSP)
		key = "psp:" + a.PSP.ID.String() + ":" + strconv.FormatInt(a.PSP.StaleSince.UnixMicro(), 10) + ":" + strconv.FormatBool(a.PSP.Recovered)
	case a.Finding != nil:
		current, err := s.episode(ctx, *a.Finding)
		if err != nil || len(current) == 0 {
			return err
		}
		digest, err := s.digest(ctx, current)
		if err != nil {
			return err
		}
		row := current[0]
		row.Severity = a.Finding.Severity
		alert = s.findingAlert(row, digest)
		key = "finding:" + a.Finding.ID.String() + ":" + strconv.FormatInt(int64(a.Finding.Episode), 10) + ":" + a.Finding.Severity
	default:
		return errors.New("operator alert names no source")
	}
	return s.deliverOnce(ctx, *a.Channel, alert, key)
}

// episode reads the current senders: the lead's episode, and batch members
// whose current episode was claimed, still needs a person and is neither
// acknowledged nor snoozed.
func (s *Service) episode(ctx context.Context, f FindingAlert) ([]gen.BillingReconciliationFinding, error) {
	mid, err := merchant.Require(ctx)
	if err != nil {
		return nil, err
	}
	var current []gen.BillingReconciliationFinding
	err = s.db.RunInMerchantConn(ctx, func(ctx context.Context) error {
		q := s.db.Gen(ctx)
		row, err := q.GetReconciliationFinding(ctx, f.ID)
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
		if err == nil && row.Status == findings.StatusRequiresReview && row.Episode == f.Episode &&
			!findings.Acknowledged(row) && !findings.Snoozed(row, s.now()) {
			current = append(current, row)
		}
		if len(f.Batch) > 0 {
			batch, err := q.ListCurrentFindingAlertBatch(ctx, gen.ListCurrentFindingAlertBatchParams{MerchantID: mid.UUID(), Ids: f.Batch, Now: s.now()})
			if err != nil {
				return err
			}
			current = append(current, batch...)
		}
		return nil
	})
	return current, err
}

// digestSize is how many affected records an alert names.
const digestSize = 10

// digest counts the current senders of a per-record batch, or the records
// affected by a finding's cause.
func (s *Service) digest(ctx context.Context, current []gen.BillingReconciliationFinding) (findingDigest, error) {
	var out findingDigest
	row := current[0]
	if spec, ok := findings.Lookup(row.FindingType); ok && spec.Cause == findings.CauseSubject {
		out.total = int64(len(current))
		for _, f := range current {
			if len(out.first) == digestSize {
				break
			}
			out.first = append(out.first, f.CauseKey)
		}
		return out, nil
	}
	err := s.db.RunInMerchantConn(ctx, func(ctx context.Context) error {
		subjects, err := s.db.Gen(ctx).ListFindingSubjects(ctx, gen.ListFindingSubjectsParams{MerchantID: row.MerchantID, FindingID: row.ID, RowLimit: digestSize})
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
func (s *Service) deliverOnce(ctx context.Context, channel ChannelRef, alert Alert, key string) error {
	var deliveryErr error
	subject := string(channel.Type)
	action := "Wire an email sender or remove the alert address."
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
			deliveryErr = fmt.Errorf("%w: email sender is not configured", ErrUndeliverable)
			break
		}
		html, plain := renderEmail(alert)
		if err := s.deliverer.email.SendEmail(ctx, recipient, alertTitle(alert), html, plain); err != nil {
			return errors.New("operator alert email delivery failed")
		}
	case channel.Type == ChannelWebhook && channel.WebhookID != nil:
		subject += ":" + channel.WebhookID.String()
		action = "Fix or remove the alert webhook."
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
			deliveryErr = fmt.Errorf("%w: destination refused", ErrUndeliverable)
			break
		}
		status, err := s.deliverer.post(ctx, hook.url, body, key+":"+hook.ID.String())
		if err != nil {
			return errors.New("operator alert webhook delivery failed")
		}
		if status < 200 || status >= 300 {
			return fmt.Errorf("operator alert webhook returned status %d", status)
		}
	default:
		return errors.New("invalid operator alert channel")
	}
	mid, err := merchant.Require(ctx)
	if err != nil {
		return err
	}
	err = s.db.RunInMerchantConn(ctx, func(ctx context.Context) error {
		q := s.db.Gen(ctx)
		if deliveryErr != nil {
			_, err := findings.Raise(ctx, q, findings.Observation{MerchantID: mid.UUID(), FindingType: "life.alerts.undeliverable",
				SubjectKey: subject, RecommendedAction: &action})
			return err
		}
		_, err := findings.Clear(ctx, q, mid.UUID(), "life.alerts.undeliverable", subject)
		return err
	})
	if err != nil {
		return err
	}
	return deliveryErr
}
