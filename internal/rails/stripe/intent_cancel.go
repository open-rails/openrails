package stripe

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jonboulle/clockwork"

	"github.com/open-rails/openrails/internal/controls"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/holds"
	"github.com/open-rails/openrails/internal/incidents"
	"github.com/open-rails/openrails/internal/integrations/stripeapi"
	"github.com/open-rails/openrails/internal/intents"
	"github.com/open-rails/openrails/internal/modules/subscriptions"
	"github.com/open-rails/openrails/internal/providerposture"
	"github.com/open-rails/openrails/internal/railresolve"
	"github.com/open-rails/openrails/internal/reconcile"
	"github.com/open-rails/openrails/internal/shared/timeutil"
	"github.com/open-rails/openrails/internal/subscriptionlog"
)

// stripeCancelDenialMaxAttempts bounds retries of explicit auth refusals.
const stripeCancelDenialMaxAttempts = 3

// stripeSubClient holds the shared Stripe subscription read/write helpers used
// by both StripeCancelAdapter and StripeResumeHandler.
type stripeSubClient struct {
	DB      *db.DB
	Rails   railresolve.Source
	Clients *stripeapi.Factory
	Clock   clockwork.Clock
}

// StripeCancelAdapter verifies, then cancels, behind ProviderCancelHandler:
//
//   - relevance: applies while the local subscription is still canceled; a
//     won dispute that restores it supersedes the intent.
//   - execute: read first. Gone, canceled, or an active subscription already
//     set to cancel at period end is success. A paid-up subscription is set to
//     cancel at period end (reversible, and it never bills again); one whose
//     cancel was final, or delinquent at Stripe, is ended now, which also
//     stops retries of its open invoice. Before it is ended its cancel is made
//     final, so no resume is answered for a subscription Stripe ended.
//   - an uncertain write is resolved by the verifier's read, never resent blind.
type StripeCancelAdapter struct {
	stripeSubClient
}

func NewStripeCancelAdapter(d *db.DB, rails railresolve.Source, clients *stripeapi.Factory, clock clockwork.Clock) *StripeCancelAdapter {
	return &StripeCancelAdapter{stripeSubClient{DB: d, Rails: rails, Clients: clients, Clock: clock}}
}

var _ intents.ProviderCancelAdapter = (*StripeCancelAdapter)(nil)

func (*StripeCancelAdapter) Rail() string { return string(models.RailStripe) }

func (h *StripeCancelAdapter) CheckRelevance(ctx context.Context, intent gen.BillingAction) (intents.Relevance, error) {
	if intent.SubscriptionID == nil {
		psid, err := unlinkedStripeCancelTarget(intent)
		if err != nil {
			return intents.SupersededBy(err.Error()), nil
		}
		if h.DB != nil && intent.PspID != nil {
			sub, err := h.DB.Gen(ctx).GetSubscriptionByPSPSubID(ctx, gen.GetSubscriptionByPSPSubIDParams{
				MerchantID: intent.MerchantID, PspID: *intent.PspID, Rail: string(models.RailStripe), RailSubscriptionID: psid,
			})
			if err == nil && models.SubscriptionStatus(sub.Status).Live() {
				return intents.SupersededBy("unlinked schedule was adopted as a live local subscription"), nil
			}
			if err != nil && !db.IsNotFound(err) {
				return intents.Relevance{}, err
			}
		}
		return intents.StillRelevant(), nil
	}
	sub, err := h.loadSubscription(ctx, intent)
	if err != nil {
		if db.IsNotFound(err) {
			return intents.SupersededBy("subscription row no longer exists"), nil
		}
		return intents.Relevance{}, err
	}
	if sub.Status != models.StatusEnded && !sub.CancelAtPeriodEnd {
		var payload intents.StripeCancelPayload
		_ = json.Unmarshal(intent.Payload, &payload)
		if h.DB != nil && payload.DisputeID != "" {
			active, reason, derr := intents.DisputeCancelActive(ctx, h.DB.Gen(ctx), intent.MerchantID, payload.DisputeID)
			if derr != nil {
				return intents.Relevance{}, derr
			}
			if active {
				return awaitEarlierStripeWrite(ctx, h.DB, intent, h.Clock)
			}
			if reason != "" {
				return intents.SupersededBy(reason), nil
			}
		}
		return intents.SupersededBy(fmt.Sprintf("subscription no longer canceled (status=%s)", sub.Status)), nil
	}
	return awaitEarlierStripeWrite(ctx, h.DB, intent, h.Clock)
}

func (h *StripeCancelAdapter) Execute(ctx context.Context, intent gen.BillingAction) intents.Outcome {
	_, key, err := RequireStripeSecretKey(ctx, h.Rails)
	if err != nil {
		return intents.ParkedBeforeEffect("stripe not configured: " + err.Error())
	}
	var sub *models.Subscription
	var psid string
	if intent.SubscriptionID == nil {
		psid, err = unlinkedStripeCancelTarget(intent)
		if err != nil {
			return intents.ParkedBeforeEffect(err.Error())
		}
	} else {
		sub, err = h.loadSubscription(ctx, intent)
		if err != nil {
			return intents.Retryable("load subscription: " + err.Error())
		}
		psid = strings.TrimSpace(sub.RailSubscriptionID)
	}
	if psid == "" {
		return intents.Succeeded(map[string]any{"no_rail_subscription_id": true})
	}
	rec, err := h.probe(ctx, key, psid)
	if err != nil {
		if errors.Is(err, stripeapi.ErrKeyRefused) {
			if intent.Attempts >= stripeCancelDenialMaxAttempts {
				return intents.Terminal("stripe read before cancel refused credentials after bounded retries: " + err.Error())
			}
			return intents.Retryable("stripe read before cancel refused credentials: " + err.Error())
		}
		return intents.Retryable("stripe read before cancel failed: " + err.Error())
	}
	if stripeBillingStopped(rec) {
		return h.stopped(ctx, intent, psid, stripeCancelEvidence(psid, rec, false))
	}

	var payload intents.StripeCancelPayload
	_ = json.Unmarshal(intent.Payload, &payload)

	method, form, op := http.MethodDelete, url.Values(nil), "end"
	if sub != nil {
		chargeback := sub.EndReason != nil && *sub.EndReason == models.EndReasonChargeback
		if (sub.CancelAtPeriodEnd || chargeback || payload.Reversible) && (rec.Status == "active" || rec.Status == "trialing") {
			method, form, op = http.MethodPost, url.Values{"cancel_at_period_end": {"true"}}, "cancel_at_period_end"
		}
	}
	if method == http.MethodDelete && h.DB != nil && intents.WaitsOnArmingForImmediateDelete(intent) {
		c, cerr := (controls.View{DB: h.DB}).Get(ctx, intent.MerchantID)
		if cerr != nil {
			return intents.ParkedBeforeEffect("merchant controls unreadable; refusing immediate Stripe delete: " + cerr.Error())
		}
		if !c.DestructiveArmed {
			return intents.BeforeEffect(intents.Blocked(holds.Control(
				intent.MerchantID,
				incidents.ControlDisarmed,
				holds.DisarmedPrefix+intent.MerchantID.String()+": immediate Stripe subscription delete waits on destructive arming",
			)))
		}
	}
	if method == http.MethodDelete && sub != nil && sub.CancelAtPeriodEnd {
		finalized, err := h.finalizePeriodEndCancelBeforeDelete(ctx, sub, timeutil.FirstClock(h.Clock).Now().UTC())
		if err != nil {
			return intents.Retryable("make the cancel final before Stripe ends it: " + err.Error())
		}
		if !finalized {
			return intents.Retryable("the subscription is no longer canceled; Stripe is not told to end it")
		}
	}
	ctx, err = intents.StartProtectedEffect(ctx, h.DB, intent, h.Clock)
	if err != nil {
		return intents.ParkedBeforeEffect(err.Error())
	}
	status, code, msg, err := h.write(ctx, key, method, psid, form, intent.IdempotencyKey+":"+op)
	return h.classifyCancelWrite(ctx, intent, key, psid, op, status, code, msg, err)
}

func (h *StripeCancelAdapter) classifyCancelWrite(ctx context.Context, intent gen.BillingAction, key, psid, op string, status int, code, msg string, err error) intents.Outcome {
	switch {
	case errors.Is(err, stripeapi.ErrProviderReadOnly):
		return intents.ParkedBeforeEffect("stripe provider writes blocked (readonly write posture)")
	case errors.Is(err, providerposture.ErrDisarmed):
		return intents.UnprovenBeforeEffect(intent, "stripe cancel held by sandbox posture gate: "+err.Error())
	case err != nil:
		return intents.Ambiguous("stripe cancel outcome unknown: " + err.Error())
	case status < 300:
		return h.stopped(ctx, intent, psid, map[string]any{"rail_subscription_id": psid, "action": op})
	case status == http.StatusNotFound && code == "resource_missing":
		// Stripe has no such subscription: it ended, so it is not recorded
		// as a period-end cancel. Any other 404 (a misrouted write) falls to
		// permanent 4xx below and re-probes before failing terminally.
		return h.stopped(ctx, intent, psid, map[string]any{"rail_subscription_id": psid, "action": op, "found": false})
	case status == http.StatusTooManyRequests:
		return intents.Retryable("stripe rate limited: " + msg)
	case status == http.StatusUnauthorized || status == http.StatusForbidden:
		if intent.Attempts >= stripeCancelDenialMaxAttempts {
			return intents.Terminal(fmt.Sprintf("stripe refused the cancel after bounded retries (%d): %s", status, msg))
		}
		return intents.Retryable(fmt.Sprintf("stripe refused the cancel (%d): %s", status, msg))
	case status >= 400 && status < 500 && status != http.StatusRequestTimeout && status != http.StatusConflict:
		// A deterministic 4xx refusal (400/404/422) may reflect a concurrent
		// cancel; re-read once to settle if stopped. If the re-read itself
		// fails, stay Ambiguous so the verifier resolves it; only fail
		// terminally once confirmed still billing. HTTP 409 Conflict
		// (idempotency_key_in_use) stays Ambiguous via default.
		rec, perr := h.probe(ctx, key, psid)
		if perr != nil {
			return intents.Ambiguous(fmt.Sprintf("stripe cancel answered %d; status check failed: %v", status, perr))
		}
		if stripeBillingStopped(rec) {
			return h.stopped(ctx, intent, psid, stripeCancelEvidence(psid, rec, false))
		}
		return intents.Terminal(fmt.Sprintf("stripe refused the cancel (%d): %s", status, msg))
	default:
		// A 5xx, 408, or 409 may have applied; the verifier's read decides.
		return intents.Ambiguous(fmt.Sprintf("stripe cancel answered %d: %s", status, msg))
	}
}

// Verify reads: billing stopped is success; still billing means the cancel
// definitely did not apply and may be retried.
func (h *StripeCancelAdapter) Verify(ctx context.Context, intent gen.BillingAction) intents.Outcome {
	_, key, err := RequireStripeSecretKey(ctx, h.Rails)
	if err != nil {
		return intents.Ambiguous("stripe not configured; cannot verify: " + err.Error())
	}
	var psid string
	if intent.SubscriptionID == nil {
		psid, err = unlinkedStripeCancelTarget(intent)
		if err != nil {
			return intents.Ambiguous("decode target: " + err.Error())
		}
	} else {
		sub, err := h.loadSubscription(ctx, intent)
		if err != nil {
			return intents.Ambiguous("load subscription: " + err.Error())
		}
		psid = strings.TrimSpace(sub.RailSubscriptionID)
	}
	if psid == "" {
		return intents.Succeeded(map[string]any{"no_rail_subscription_id": true})
	}
	rec, err := h.probe(ctx, key, psid)
	if err != nil {
		return intents.Ambiguous("stripe read failed: " + err.Error())
	}
	if stripeBillingStopped(rec) {
		return h.stopped(ctx, intent, psid, stripeCancelEvidence(psid, rec, true))
	}
	return intents.Retryable("subscription still billing at Stripe; cancel verified not applied")
}

// stopped releases the slot the canceled subscription held while Stripe could
// still bill it.
func (h *StripeCancelAdapter) stopped(ctx context.Context, intent gen.BillingAction, psid string, evidence map[string]any) intents.Outcome {
	now := timeutil.FirstClock(h.Clock).Now()
	if h.DB != nil && intent.PspID != nil && *intent.PspID != uuid.Nil && psid != "" {
		rawStatus := "canceled"
		if s, _ := evidence["stripe_status"].(string); strings.TrimSpace(s) != "" {
			rawStatus = strings.TrimSpace(s)
		}
		if action, _ := evidence["action"].(string); action == "cancel_at_period_end" && evidence["found"] != false {
			rawStatus = "cancel_at_period_end"
		} else if cape, _ := evidence["cancel_at_period_end"].(bool); cape && rawStatus != "canceled" && rawStatus != "incomplete_expired" {
			rawStatus = "cancel_at_period_end"
		}
		if err := reconcile.MarkProviderScheduleCanceled(ctx, h.DB.Gen(ctx), intent.MerchantID, *intent.PspID, models.RailStripe, psid, rawStatus, &now, nil, now, reconcile.ObservationSourceAction); err != nil {
			return intents.Ambiguous("stripe billing stopped, but mirroring provider schedule failed: " + err.Error())
		}
	}
	if err := intents.ReleaseProviderStop(ctx, h.DB, intent, psid, now); err != nil {
		return intents.Ambiguous("stripe billing stopped, but local release failed: " + err.Error())
	}
	return intents.Succeeded(evidence)
}

func (h *StripeCancelAdapter) finalizePeriodEndCancelBeforeDelete(ctx context.Context, sub *models.Subscription, now time.Time) (bool, error) {
	finalized := false
	err := h.DB.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		txdb := h.DB.NewWithPgxTx(tx)
		q := txdb.Gen(ctx)
		if sub.CustomerID != uuid.Nil {
			if _, err := q.LockCustomerForSpend(ctx, gen.LockCustomerForSpendParams{
				ID:         sub.CustomerID,
				MerchantID: sub.MerchantID,
			}); err != nil && !errors.Is(err, pgx.ErrNoRows) {
				return err
			}
		}
		cur, err := q.GetSubscriptionByIDForUpdate(ctx, gen.GetSubscriptionByIDForUpdateParams{
			MerchantID: sub.MerchantID,
			ID:         sub.ID,
		})
		if err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return nil
			}
			return err
		}
		if cur.Status != string(models.StatusEnded) && !cur.CancelAtPeriodEnd {
			return nil
		}
		finalized = true
		if cur.Status == string(models.StatusEnded) {
			return nil
		}
		endAt := now.UTC()
		if cur.EndedAt != nil && !cur.EndedAt.IsZero() {
			endAt = cur.EndedAt.UTC()
		} else if cur.CurrentPeriodEndsAt != nil && !cur.CurrentPeriodEndsAt.IsZero() {
			endAt = cur.CurrentPeriodEndsAt.UTC()
		}
		endReason := string(models.EndReasonProviderEnded)
		if cur.EndReason != nil && strings.TrimSpace(*cur.EndReason) != "" {
			endReason = strings.TrimSpace(*cur.EndReason)
		}
		factAt := now.UTC()
		if cur.CanceledAt != nil && cur.CanceledAt.UTC().After(factAt) {
			factAt = cur.CanceledAt.UTC().Add(time.Microsecond)
		}
		if facts, err := q.ListSubscriptionFactsBySubscriptionIDs(ctx, gen.ListSubscriptionFactsBySubscriptionIDsParams{
			MerchantID:      sub.MerchantID,
			SubscriptionIds: []uuid.UUID{sub.ID},
		}); err == nil {
			for i := range facts {
				if facts[i].FactType == subscriptionlog.FactProviderTermsObserved {
					continue
				}
				if !facts[i].EffectiveAt.UTC().Before(factAt) {
					factAt = facts[i].EffectiveAt.UTC().Add(time.Microsecond)
				}
			}
		}
		imm := false
		payload := map[string]any{
			"reason":    endReason,
			"immediate": imm,
			"ended_at":  endAt,
		}
		if cur.CanceledAt != nil && !cur.CanceledAt.IsZero() {
			payload["canceled_at"] = cur.CanceledAt.UTC()
		}
		if err := subscriptionlog.AppendFact(ctx, q, subscriptionlog.FactParams{
			MerchantID:     sub.MerchantID,
			SubscriptionID: sub.ID,
			FactType:       subscriptionlog.FactCancelRequested,
			EffectiveAt:    factAt,
			ObservedAt:     now.UTC(),
			DedupeKey:      fmt.Sprintf("stripe_provider_ended:%s:%d", sub.ID, cur.RowVersion),
			Source:         "provider",
			EndReason:      &endReason,
			Immediate:      &imm,
			Payload:        payload,
		}); err != nil {
			return err
		}
		reprojNow := now.UTC()
		if factAt.After(reprojNow) {
			reprojNow = factAt
		}
		_, err = subscriptionlog.ReprojectInTx(
			ctx,
			txdb,
			sub.MerchantID,
			[]uuid.UUID{sub.ID},
			reprojNow,
			subscriptionlog.WithSkipActions(),
			subscriptionlog.WithSkipVerification(),
		)
		return err
	})
	return finalized, err
}

// stripeBillingStopped: Stripe will not charge this subscription again.
func stripeBillingStopped(rec StripeLivenessRecord) bool {
	switch {
	case !rec.Found, rec.Status == "canceled", rec.Status == "incomplete_expired":
		return true
	case rec.Status == "active" || rec.Status == "trialing":
		return rec.CancelAtPeriodEnd
	default:
		return false
	}
}

func stripeCancelEvidence(psid string, rec StripeLivenessRecord, viaVerifier bool) map[string]any {
	ev := map[string]any{"rail_subscription_id": psid, "verified_billing_stopped": true, "stripe_status": rec.Status, "found": rec.Found}
	if rec.CancelAtPeriodEnd {
		ev["cancel_at_period_end"] = true
	}
	if viaVerifier {
		ev["via_verifier"] = true
	}
	return ev
}

func (c *stripeSubClient) probe(ctx context.Context, key, psid string) (StripeLivenessRecord, error) {
	p := &HTTPStripeLivenessProber{SecretKey: key, HTTPClient: c.Clients.ReadOnlyClient(30 * time.Second)}
	return p.ProbeSubscription(ctx, psid)
}

// write sends the cancel or resume and answers Stripe's status, error code and
// message.
func (c *stripeSubClient) write(ctx context.Context, key, method, psid string, form url.Values, idempotencyKey string) (int, string, string, error) {
	var body io.Reader
	if form != nil {
		body = strings.NewReader(form.Encode())
	}
	req, err := http.NewRequestWithContext(ctx, method, stripeapi.APIBase+"/v1/subscriptions/"+url.PathEscape(psid), body)
	if err != nil {
		return 0, "", "", err
	}
	req.Header.Set("Authorization", "Bearer "+key)
	if form != nil {
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	}
	stripeapi.SetIdempotencyKey(req, idempotencyKey)
	resp, err := c.Clients.Client(0).Do(req)
	if err != nil {
		return 0, "", "", err
	}
	defer resp.Body.Close()
	raw, err := stripeapi.ReadBody(resp.Body, 1<<20)
	if err != nil {
		return resp.StatusCode, "", "", err
	}
	var envelope struct {
		Error struct {
			Code string `json:"code"`
		} `json:"error"`
	}
	_ = json.Unmarshal(raw, &envelope)
	return resp.StatusCode, envelope.Error.Code, ParseStripeAPIError(raw), nil
}

func unlinkedStripeCancelTarget(intent gen.BillingAction) (string, error) {
	var payload intents.StripeCancelPayload
	if err := json.Unmarshal(intent.Payload, &payload); err != nil {
		return "", fmt.Errorf("decode stripe cancel payload: %w", err)
	}
	psid := strings.TrimSpace(payload.RailSubscriptionID)
	if psid == "" {
		return "", fmt.Errorf("stripe cancel intent has no rail_subscription_id")
	}
	return psid, nil
}

func (c *stripeSubClient) loadSubscription(ctx context.Context, intent gen.BillingAction) (*models.Subscription, error) {
	if intent.SubscriptionID == nil {
		return nil, fmt.Errorf("intent has no subscription_id")
	}
	return subscriptions.NewSubscriptionRepo(c.DB).GetByID(ctx, *intent.SubscriptionID)
}
