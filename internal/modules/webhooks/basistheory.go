package webhooks

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/open-rails/openrails/internal/config"
	"github.com/open-rails/openrails/internal/controls"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/findings"
	"github.com/open-rails/openrails/internal/integrations/basistheory"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/modules/paymentmethods"
	"github.com/open-rails/openrails/internal/modules/subscriptions"
	"github.com/open-rails/openrails/internal/railresolve"
)

// BasisTheoryWebhookHandler folds Basis Theory custody events into instrument
// state. HTTP ingestion verifies the signature (RSA-PSS vs the CDN key), so
// Verify trusts the ingestion-set flag. The event source is the custodian, not
// a rail. A token the vault reports gone removes its cards: nothing is
// canceled and nothing rail-side is deleted.
type BasisTheoryWebhookHandler struct {
	Log *slog.Logger
}

func (BasisTheoryWebhookHandler) Rail() string { return string(models.EventSourceBasisTheory) }

func (h BasisTheoryWebhookHandler) Verify(msg *WebhookMessage) error {
	if msg == nil {
		return fmt.Errorf("nil webhook message")
	}
	if !webhookSignatureVerified(msg) {
		return fmt.Errorf("basistheory webhook signature was not verified at ingestion")
	}
	return nil
}

func (h BasisTheoryWebhookHandler) Normalize(msg *WebhookMessage) (WebhookEvent, error) {
	if msg == nil {
		return WebhookEvent{}, fmt.Errorf("nil webhook message")
	}
	var evt basistheory.Event
	if err := json.Unmarshal(msg.Payload, &evt); err != nil {
		return WebhookEvent{}, fmt.Errorf("parse basistheory webhook: %w", err)
	}
	out := WebhookEvent{
		Rail:    string(models.EventSourceBasisTheory),
		Type:    mapBasisTheoryEventType(evt.Type),
		RawType: evt.Type,
		RailRef: evt.ID,
		Raw:     msg.Payload,
	}
	if evt.DeliveredAt != nil {
		out.OccurredAt = evt.DeliveredAt.UTC()
	}
	return out, nil
}

func mapBasisTheoryEventType(t string) WebhookEventType {
	switch t {
	case basistheory.EventTokenUpdated, basistheory.EventNetworkTokenUpdated,
		basistheory.EventTokenDeleted, basistheory.EventTokenExpired,
		basistheory.EventNetworkTokenDeleted:
		return WebhookEventCustomerUpdated
	default:
		return WebhookEventUnknown
	}
}

func (h BasisTheoryWebhookHandler) Apply(ctx context.Context, d *WebhookDispatcher, msg *WebhookMessage) error {
	if err := h.Verify(msg); err != nil {
		return MarkWebhookErrorNonRetryable(err)
	}
	var evt basistheory.Event
	if err := json.Unmarshal(msg.Payload, &evt); err != nil {
		return MarkWebhookErrorNonRetryable(fmt.Errorf("parse basistheory webhook payload: %w", err))
	}
	if strings.TrimSpace(evt.ID) == "" {
		return MarkWebhookErrorNonRetryable(fmt.Errorf("basistheory webhook has no event id"))
	}
	svc := &basisTheoryWebhookService{d: d, accountID: msg.CustodianAccountID, Log: h.Log}
	return d.DeduplicationService.ProcessWebhook(ctx, evt.ID, evt.Type, models.EventSourceBasisTheory, func(ctx context.Context) error {
		return svc.apply(ctx, evt)
	})
}

type basisTheoryWebhookService struct {
	d         *WebhookDispatcher
	accountID string
	Log       *slog.Logger
}

// btClient arms the merchant's BT client from the resolved custodian, never a
// PSP: one custodian may back several, and a token event is about the
// instrument, not a gateway.
func (s *basisTheoryWebhookService) btClient(ctx context.Context) (*basistheory.Client, error) {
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
	return railresolve.BasisTheoryClient(ctx, controls.View{DB: s.d.DB}, mid, basistheory.Config{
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

func (s *basisTheoryWebhookService) now() time.Time {
	if s.d.Clock != nil {
		return s.d.Clock.Now().UTC()
	}
	return time.Now().UTC() //openrails:clock default when no clock is supplied
}

func (s *basisTheoryWebhookService) gen(ctx context.Context) *gen.Queries {
	return s.d.DB.Gen(ctx)
}

func (s *basisTheoryWebhookService) apply(ctx context.Context, evt basistheory.Event) error {
	switch evt.Type {
	case basistheory.EventTokenDeleted, basistheory.EventTokenExpired:
		return s.cardsGone(ctx, evt)
	case basistheory.EventTokenUpdated:
		return s.refreshInstrumentFromToken(ctx, evt)
	case basistheory.EventTokenPropertyExpired:
		// Expected post-purchase: the intent/token CVC retention lapse.
		return nil
	case basistheory.EventTokenIntentConverted:
		return s.reconcileIntentConversion(ctx, evt)
	case basistheory.EventNetworkTokenUpdated:
		return s.foldNetworkTokenStatus(ctx, evt, "")
	case basistheory.EventNetworkTokenDeleted:
		return s.foldNetworkTokenStatus(ctx, evt, basistheory.NetworkTokenDeleted)
	default:
		s.Log.DebugContext(ctx, "basistheory webhook: unhandled event type")
		return nil
	}
}

// FindingCardGone: a card's vault reported it no longer holds the card.
const FindingCardGone = "card.vault.card_gone"

// cardsGone removes the cards a token the vault reports deleted or expired
// held: the vault no longer has the card, so nothing can charge it again.
// Each card's mandates end and the subscriptions it pays ask for another card;
// none is canceled, and a finding tells the merchant.
func (s *basisTheoryWebhookService) cardsGone(ctx context.Context, evt basistheory.Event) error {
	mid, cid, err := custodianScopeIDs(ctx)
	if err != nil {
		return err
	}
	var data basistheory.TokenEventData
	if err := json.Unmarshal(evt.Data, &data); err != nil || strings.TrimSpace(data.Token.ID) == "" {
		return MarkWebhookErrorNonRetryable(fmt.Errorf("basistheory %s event carries no token id", evt.Type))
	}
	methods, err := s.gen(ctx).ListPaymentMethodsByCustodianRef(ctx, gen.ListPaymentMethodsByCustodianRefParams{MerchantID: mid, CustodianID: cid, RailMethodRef: data.Token.ID})
	if err != nil {
		return fmt.Errorf("basistheory %s: find cards: %w", evt.Type, err)
	}
	life := s.d.SubscriptionLifecycleService
	if len(methods) > 0 && life == nil {
		return errors.New("card lifecycle: no lifecycle service wired")
	}
	action := "the card vault no longer holds this card; its customer is asked for another, and nothing was canceled"
	for _, id := range methods {
		err := s.d.DB.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
			d := s.d.DB.NewWithPgxTx(tx)
			applied, _, err := life.ApplyCardLifecycle(ctx, d, paymentmethods.CardEvent{MerchantID: mid, PaymentMethodID: id,
				Source: paymentmethods.SourceProviderRead, Advice: paymentmethods.AdviceGone, At: s.now()})
			if err != nil || applied.Change != paymentmethods.CardGone {
				return err
			}
			evidence, _ := json.Marshal(map[string]any{"payment_method_id": id, "custodian_id": cid, "event": evt.Type})
			_, err = findings.Raise(ctx, d.Gen(ctx), findings.Observation{MerchantID: mid, FindingType: FindingCardGone,
				SubjectKey: id.String(), Status: "requires_review", RecommendedAction: &action, Evidence: evidence})
			return err
		})
		if err != nil {
			return fmt.Errorf("basistheory %s: %w", evt.Type, err)
		}
	}
	return nil
}

// refreshInstrumentFromToken re-reads the token and applies the card it now
// holds to every method on it.
func (s *basisTheoryWebhookService) refreshInstrumentFromToken(ctx context.Context, evt basistheory.Event) error {
	mid, cid, err := custodianScopeIDs(ctx)
	if err != nil {
		return err
	}
	var data basistheory.TokenEventData
	if err := json.Unmarshal(evt.Data, &data); err != nil || strings.TrimSpace(data.Token.ID) == "" {
		return MarkWebhookErrorNonRetryable(fmt.Errorf("basistheory token.updated event carries no token id"))
	}
	client, err := s.btClient(ctx)
	if err != nil {
		return err
	}
	token, err := client.GetToken(ctx, data.Token.ID)
	if err != nil {
		if basistheory.IsNotFound(err) {
			// Updated-then-deleted race; the delete event removes the card.
			return nil
		}
		return fmt.Errorf("basistheory token.updated: fetch token: %w", err)
	}
	methods, err := s.gen(ctx).ListPaymentMethodsByCustodianRef(ctx, gen.ListPaymentMethodsByCustodianRefParams{MerchantID: mid, CustodianID: cid, RailMethodRef: token.ID})
	if err != nil {
		return fmt.Errorf("basistheory token.updated: find instruments: %w", err)
	}
	card := paymentmethods.Card{Card: btCard(token.Card), Fingerprint: token.Fingerprint}
	for _, id := range methods {
		if _, err := applyCardEvent(ctx, s.d.DB, s.d.SubscriptionLifecycleService, paymentmethods.CardEvent{MerchantID: mid, PaymentMethodID: id,
			Source: paymentmethods.SourceProviderRead, Card: card, At: s.now()}); err != nil {
			return fmt.Errorf("basistheory token.updated: %w", err)
		}
	}
	return nil
}

// reconcileIntentConversion catches the crash window between a BT conversion
// and the local instrument write: an existing row is a no-op, a missing one is
// surfaced loudly for repair.
func (s *basisTheoryWebhookService) reconcileIntentConversion(ctx context.Context, evt basistheory.Event) error {
	var data basistheory.TokenIntentConvertedData
	if err := json.Unmarshal(evt.Data, &data); err != nil || strings.TrimSpace(data.Token.ID) == "" {
		return nil // conversion events without a token id carry nothing to reconcile
	}
	mid, cid, err := custodianScopeIDs(ctx)
	if err != nil {
		return err
	}
	_, err = s.gen(ctx).GetPaymentMethodForCustodianToken(ctx, gen.GetPaymentMethodForCustodianTokenParams{
		MerchantID: mid, CustodianID: cid,
		RailMethodRef: data.Token.ID,
	})
	if err == nil {
		return nil
	}
	if !db.IsNotFound(err) {
		return fmt.Errorf("basistheory token-intent.converted: lookup instrument: %w", err)
	}
	s.Log.WarnContext(ctx, "basistheory webhook: converted token has no instrument row (purchase crash window); repair via purchase replay or manual re-link")
	return nil
}

// foldNetworkTokenStatus records a network token's status as a card version;
// the card itself is the Account Updater's.
func (s *basisTheoryWebhookService) foldNetworkTokenStatus(ctx context.Context, evt basistheory.Event, forcedStatus string) error {
	mid, cid, err := custodianScopeIDs(ctx)
	if err != nil {
		return err
	}
	var data basistheory.NetworkTokenEventData
	if err := json.Unmarshal(evt.Data, &data); err != nil || strings.TrimSpace(data.NetworkToken.ID) == "" {
		return MarkWebhookErrorNonRetryable(fmt.Errorf("basistheory %s event carries no network token id", evt.Type))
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
		return MarkWebhookErrorNonRetryable(fmt.Errorf("basistheory %s: no status resolvable for network token %s", evt.Type, data.NetworkToken.ID))
	}
	methods, err := s.gen(ctx).ListPaymentMethodsByNetworkToken(ctx, gen.ListPaymentMethodsByNetworkTokenParams{MerchantID: mid, CustodianID: cid,
		NetworkTokenID: data.NetworkToken.ID})
	if err != nil {
		return fmt.Errorf("basistheory %s: find instruments: %w", evt.Type, err)
	}
	for _, id := range methods {
		if _, err := applyCardEvent(ctx, s.d.DB, s.d.SubscriptionLifecycleService, paymentmethods.CardEvent{MerchantID: mid, PaymentMethodID: id,
			Source: paymentmethods.SourceNetworkToken, Card: paymentmethods.Card{NetworkTokenStatus: status}, At: s.now()}); err != nil {
			return fmt.Errorf("basistheory %s: fold network token status: %w", evt.Type, err)
		}
	}
	return nil
}

// applyCardEvent applies one card event in its own transaction and delivers
// the notices it queued once it commits.
func applyCardEvent(ctx context.Context, database *db.DB, life *subscriptions.SubscriptionLifecycleService, ev paymentmethods.CardEvent) (paymentmethods.CardLifecycle, error) {
	if life == nil {
		return paymentmethods.CardLifecycle{}, errors.New("card lifecycle: no lifecycle service wired")
	}
	var applied paymentmethods.CardLifecycle

	err := database.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		var err error
		applied, _, err = life.ApplyCardLifecycle(ctx, database.NewWithPgxTx(tx), ev)
		return err
	})
	if err != nil {
		return applied, err
	}
	return applied, nil
}

// btCard is a Basis Theory token's card as a stored method's display facts.
func btCard(c *basistheory.CardDetails) models.Card {
	if c == nil {
		return models.Card{}
	}
	card := models.ParseCard(c.Brand, c.Last4, "")
	if c.ExpirationMonth >= 1 && c.ExpirationMonth <= 12 && c.ExpirationYear >= 2000 {
		card.ExpMonth, card.ExpYear = c.ExpirationMonth, c.ExpirationYear
	}
	return card
}

// BasisTheoryWebhookKeyURL selects BT's CDN webhook public key for the
// custodian's money class.
func BasisTheoryWebhookKeyURL(class string) string {
	if class != config.ClassLive {
		return basistheory.TestWebhookKeyURL
	}
	return basistheory.ProdWebhookKeyURL
}
