package basistheory

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/open-rails/openrails/internal/controls"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/incidents"
	btint "github.com/open-rails/openrails/internal/integrations/basistheory"
	"github.com/open-rails/openrails/internal/logx"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/modules/payments"
	"github.com/open-rails/openrails/internal/modules/webhooks"
	"github.com/open-rails/openrails/internal/rails"
)

// applyWebhook folds Basis Theory custody events into instrument state. HTTP
// ingestion verifies the signature (RSA-PSS vs the CDN key), so Apply trusts
// the ingestion-set flag. A token the vault reports gone removes its cards:
// nothing is canceled and nothing rail-side is deleted.
func (c *Custodian) applyWebhook(ctx context.Context, d *webhooks.WebhookDispatcher, msg rails.WebhookDispatchMessage) error {
	if !webhooks.DispatchSignatureVerified(msg) {
		return webhooks.MarkWebhookErrorNonRetryable(fmt.Errorf("basistheory webhook signature was not verified at ingestion"))
	}
	var evt btint.Event
	if err := json.Unmarshal(msg.Payload, &evt); err != nil {
		return webhooks.MarkWebhookErrorNonRetryable(fmt.Errorf("parse basistheory webhook payload: %w", err))
	}
	if strings.TrimSpace(evt.ID) == "" {
		return webhooks.MarkWebhookErrorNonRetryable(fmt.Errorf("basistheory webhook has no event id"))
	}
	// Basis Theory's RSA-PSS signature covers the body without a timestamp
	// header, so a captured delivery verifies forever; its event id is
	// deduplicated only while webhook_events keeps it. One dated before that
	// is a replay, applied never, and a person is told.
	now := d.Now()
	if evt.DeliveredAt != nil && !evt.DeliveredAt.IsZero() && evt.DeliveredAt.Before(now.Add(-webhooks.WebhookEventRetention)) {
		at := evt.DeliveredAt.UTC()
		logx.Or(d.Log).WarnContext(ctx, "basistheory webhook refused as a replay", "event_id", evt.ID, "event_type", evt.Type, "dated_at", at)
		if d.DB != nil {
			if err := incidents.RecordWebhookReplay(ctx, d.DB, now, incidents.WebhookReplay{Provider: string(models.EventSourceBasisTheory), EventID: evt.ID, EventType: evt.Type, DatedAt: at}); err != nil {
				return fmt.Errorf("record refused basistheory replay %s: %w", evt.ID, err)
			}
		}
		return webhooks.MarkWebhookErrorNonRetryable(fmt.Errorf("basistheory webhook %s is dated %s, before its replay record would be kept: refused as a replay", evt.ID, at.Format(time.RFC3339)))
	}
	svc := &webhookService{d: d, accountID: msg.CustodianAccountID, log: d.Log}
	return d.DeduplicationService.ProcessWebhook(ctx, evt.ID, evt.Type, models.EventSourceBasisTheory, func(ctx context.Context) error {
		return svc.apply(ctx, evt)
	})
}

type webhookService struct {
	d         *webhooks.WebhookDispatcher
	accountID string
	log       *slog.Logger
}

// btClient arms the merchant's BT client from the resolved custodian, never a
// PSP: one custodian may back several, and a token event is about the
// instrument, not a gateway.
func (s *webhookService) btClient(ctx context.Context) (*btint.Client, error) {
	if s.d.RailConfigs == nil {
		return nil, fmt.Errorf("basistheory webhook rejected: custodian resolution is not configured")
	}
	cc, err := s.d.RailConfigs.CustodianConfig(ctx, models.CustodianBasisTheory, s.accountID)
	if err != nil {
		return nil, err
	}
	if cc == nil || cc.Custodian != models.CustodianBasisTheory {
		return nil, fmt.Errorf("custodian tenant %s is not declared as basis_theory", s.accountID)
	}
	mid, err := merchant.Require(ctx)
	if err != nil {
		return nil, err
	}
	return Client(ctx, controls.View{DB: s.d.DB}, mid, btint.Config{
		APIKey:        cc.APIKey,
		BaseURL:       cc.APIBaseURL,
		WebhookKeyURL: cc.WebhookKeyURL,
	})
}

func custodianScopeIDs(ctx context.Context) (uuid.UUID, uuid.UUID, error) {
	mid, err := merchant.Require(ctx)
	if err != nil {
		return uuid.Nil, uuid.Nil, err
	}
	cid, err := db.RequireCustodianID(ctx)
	return mid.UUID(), cid, err
}

func (s *webhookService) apply(ctx context.Context, evt btint.Event) error {
	switch evt.Type {
	case btint.EventTokenDeleted, btint.EventTokenExpired:
		return s.cardsGone(ctx, evt)
	case btint.EventTokenUpdated:
		return s.refreshInstrumentFromToken(ctx, evt)
	case btint.EventTokenPropertyExpired:
		// Expected post-purchase: the intent/token CVC retention lapse.
		return nil
	case btint.EventTokenIntentConverted:
		return s.reconcileIntentConversion(ctx, evt)
	case btint.EventNetworkTokenUpdated:
		return s.foldNetworkTokenStatus(ctx, evt, "")
	case btint.EventNetworkTokenDeleted:
		return s.foldNetworkTokenStatus(ctx, evt, btint.NetworkTokenDeleted)
	default:
		s.log.DebugContext(ctx, "basistheory webhook: unhandled event type")
		return nil
	}
}

func (s *webhookService) cardsGone(ctx context.Context, evt btint.Event) error {
	mid, cid, err := custodianScopeIDs(ctx)
	if err != nil {
		return err
	}
	var data btint.TokenEventData
	if err := json.Unmarshal(evt.Data, &data); err != nil || strings.TrimSpace(data.Token.ID) == "" {
		return webhooks.MarkWebhookErrorNonRetryable(fmt.Errorf("basistheory %s event carries no token id", evt.Type))
	}
	if err := s.d.MarkCustodianCardsGone(ctx, mid, cid, data.Token.ID, evt.Type, s.d.Now()); err != nil {
		return fmt.Errorf("basistheory %s: %w", evt.Type, err)
	}
	return nil
}

func (s *webhookService) refreshInstrumentFromToken(ctx context.Context, evt btint.Event) error {
	mid, cid, err := custodianScopeIDs(ctx)
	if err != nil {
		return err
	}
	var data btint.TokenEventData
	if err := json.Unmarshal(evt.Data, &data); err != nil || strings.TrimSpace(data.Token.ID) == "" {
		return webhooks.MarkWebhookErrorNonRetryable(fmt.Errorf("basistheory token.updated event carries no token id"))
	}
	client, err := s.btClient(ctx)
	if err != nil {
		return err
	}
	token, err := client.GetToken(ctx, data.Token.ID)
	if err != nil {
		if btint.IsNotFound(err) {
			// Updated-then-deleted race; the delete event removes the card.
			return nil
		}
		return fmt.Errorf("basistheory token.updated: fetch token: %w", err)
	}
	card := payments.Card{Card: btCard(token.Card), Fingerprint: token.Fingerprint}
	if err := s.d.RefreshCustodianCardMethods(ctx, mid, cid, token.ID, card, s.d.Now()); err != nil {
		return fmt.Errorf("basistheory token.updated: %w", err)
	}
	return nil
}

func (s *webhookService) reconcileIntentConversion(ctx context.Context, evt btint.Event) error {
	var data btint.TokenIntentConvertedData
	if err := json.Unmarshal(evt.Data, &data); err != nil || strings.TrimSpace(data.Token.ID) == "" {
		return nil // conversion events without a token id carry nothing to reconcile
	}
	mid, cid, err := custodianScopeIDs(ctx)
	if err != nil {
		return err
	}
	exists, err := s.d.HasCustodianMethod(ctx, mid, cid, data.Token.ID)
	if err != nil {
		return fmt.Errorf("basistheory token-intent.converted: lookup instrument: %w", err)
	}
	if exists {
		return nil
	}
	s.log.WarnContext(ctx, "basistheory webhook: converted token has no instrument row (purchase crash window); repair via purchase replay or manual re-link")
	return nil
}

func (s *webhookService) foldNetworkTokenStatus(ctx context.Context, evt btint.Event, forcedStatus string) error {
	mid, cid, err := custodianScopeIDs(ctx)
	if err != nil {
		return err
	}
	var data btint.NetworkTokenEventData
	if err := json.Unmarshal(evt.Data, &data); err != nil || strings.TrimSpace(data.NetworkToken.ID) == "" {
		return webhooks.MarkWebhookErrorNonRetryable(fmt.Errorf("basistheory %s event carries no network token id", evt.Type))
	}
	status := forcedStatus
	if status == "" {
		status = strings.TrimSpace(data.NetworkToken.Status)
		if status == "" {
			client, err := s.btClient(ctx)
			if err != nil {
				return err
			}
			nt, err := client.GetNetworkToken(ctx, data.NetworkToken.ID)
			if err != nil {
				return fmt.Errorf("basistheory %s: fetch network token: %w", evt.Type, err)
			}
			status = nt.Status
		}
	}
	if status == "" {
		return webhooks.MarkWebhookErrorNonRetryable(fmt.Errorf("basistheory %s: no status resolvable for network token %s", evt.Type, data.NetworkToken.ID))
	}
	if err := s.d.FoldCustodianNetworkTokenStatus(ctx, mid, cid, data.NetworkToken.ID, status, s.d.Now()); err != nil {
		return fmt.Errorf("basistheory %s: fold network token status: %w", evt.Type, err)
	}
	return nil
}

func btCard(c *btint.CardDetails) models.Card {
	if c == nil {
		return models.Card{}
	}
	card := models.ParseCard(c.Brand, c.Last4, "")
	if c.ExpirationMonth >= 1 && c.ExpirationMonth <= 12 && c.ExpirationYear >= 2000 {
		card.ExpMonth, card.ExpYear = c.ExpirationMonth, c.ExpirationYear
	}
	return card
}

func btCardPtr(c *btint.CardDetails) *models.Card {
	if c == nil {
		return nil
	}
	card := btCard(c)
	return &card
}
