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
		return intents.CheckUnlinkedCancelRelevance(ctx, h.DB, intent, models.RailStripe, unlinkedStripeCancelTarget)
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
		return intents.DisputeCancelRelevance(
			ctx, h.DB, intent, payload.DisputeID,
			fmt.Sprintf("subscription no longer canceled (status=%s)", sub.Status),
			func() (intents.Relevance, error) { return awaitEarlierStripeWrite(ctx, h.DB, intent, h.Clock) },
		)
	}
	return awaitEarlierStripeWrite(ctx, h.DB, intent, h.Clock)
}

type stripeCancelTarget struct {
	key        string
	psid       string
	sub        *models.Subscription
	lastRecord StripeLivenessRecord
}

func (h *StripeCancelAdapter) cancelSpec() intents.CancelSpec[*stripeCancelTarget] {
	var spec intents.CancelSpec[*stripeCancelTarget]
	spec = intents.CancelSpec[*stripeCancelTarget]{
		DB:                   h.DB,
		Clock:                h.Clock,
		ProbeVerifyErrPrefix: "stripe read failed: ",
		StillActiveMsg:       "subscription still billing at Stripe; cancel verified not applied",
		Prepare: func(ctx context.Context, intent gen.BillingAction) (*stripeCancelTarget, *intents.Outcome) {
			_, key, err := RequireStripeSecretKey(ctx, h.Rails)
			if err != nil {
				out := intents.ParkedBeforeEffect("stripe not configured: " + err.Error())
				return nil, &out
			}
			t := &stripeCancelTarget{key: key}
			if intent.SubscriptionID == nil {
				t.psid, err = unlinkedStripeCancelTarget(intent)
				if err != nil {
					out := intents.ParkedBeforeEffect(err.Error())
					return nil, &out
				}
			} else {
				t.sub, err = h.loadSubscription(ctx, intent)
				if err != nil {
					out := intents.Retryable("load subscription: " + err.Error())
					return nil, &out
				}
				t.psid = strings.TrimSpace(t.sub.RailSubscriptionID)
			}
			if t.psid == "" {
				out := intents.Succeeded(map[string]any{"no_rail_subscription_id": true})
				return nil, &out
			}
			return t, nil
		},
		PrepareVerify: func(ctx context.Context, intent gen.BillingAction) (*stripeCancelTarget, *intents.Outcome) {
			_, key, err := RequireStripeSecretKey(ctx, h.Rails)
			if err != nil {
				out := intents.Ambiguous("stripe not configured; cannot verify: " + err.Error())
				return nil, &out
			}
			t := &stripeCancelTarget{key: key}
			if intent.SubscriptionID == nil {
				t.psid, err = unlinkedStripeCancelTarget(intent)
				if err != nil {
					out := intents.Ambiguous("decode target: " + err.Error())
					return nil, &out
				}
			} else {
				t.sub, err = h.loadSubscription(ctx, intent)
				if err != nil {
					out := intents.Ambiguous("load subscription: " + err.Error())
					return nil, &out
				}
				t.psid = strings.TrimSpace(t.sub.RailSubscriptionID)
			}
			if t.psid == "" {
				out := intents.Succeeded(map[string]any{"no_rail_subscription_id": true})
				return nil, &out
			}
			return t, nil
		},
		Probe: func(ctx context.Context, _ gen.BillingAction, t *stripeCancelTarget, viaVerifier bool) (bool, map[string]any, error) {
			rec, err := h.probe(ctx, t.key, t.psid)
			if err != nil {
				return false, nil, err
			}
			t.lastRecord = rec
			if stripeBillingStopped(rec) {
				return true, stripeCancelEvidence(t.psid, rec, viaVerifier), nil
			}
			return false, nil, nil
		},
		ClassifyProbeErr: func(intent gen.BillingAction, err error) intents.Outcome {
			if errors.Is(err, stripeapi.ErrKeyRefused) {
				if intent.Attempts >= stripeCancelDenialMaxAttempts {
					return intents.Terminal("stripe read before cancel refused credentials after bounded retries: " + err.Error())
				}
				return intents.Retryable("stripe read before cancel refused credentials: " + err.Error())
			}
			return intents.Retryable("stripe read before cancel failed: " + err.Error())
		},
		BeforeWrite: func(ctx context.Context, intent gen.BillingAction, t *stripeCancelTarget) *intents.Outcome {
			method, _, _ := stripeCancelRequest(intent, t.sub, t.lastRecord)
			if method == http.MethodDelete && h.DB != nil && intents.WaitsOnArmingForImmediateDelete(intent) {
				c, cerr := (controls.View{DB: h.DB}).Get(ctx, intent.MerchantID)
				if cerr != nil {
					out := intents.ParkedBeforeEffect("merchant controls unreadable; refusing immediate Stripe delete: " + cerr.Error())
					return &out
				}
				if !c.DestructiveArmed {
					out := intents.BeforeEffect(intents.Blocked(holds.Control(
						intent.MerchantID,
						incidents.ControlDisarmed,
						holds.DisarmedPrefix+intent.MerchantID.String()+": immediate Stripe subscription delete waits on destructive arming",
					)))
					return &out
				}
			}
			if method == http.MethodDelete && t.sub != nil && t.sub.CancelAtPeriodEnd {
				finalized, err := h.finalizePeriodEndCancelBeforeDelete(ctx, t.sub, timeutil.FirstClock(h.Clock).Now().UTC())
				if err != nil {
					out := intents.Retryable("make the cancel final before Stripe ends it: " + err.Error())
					return &out
				}
				if !finalized {
					out := intents.Retryable("the subscription is no longer canceled; Stripe is not told to end it")
					return &out
				}
			}
			return nil
		},
		Write: func(ctx context.Context, intent gen.BillingAction, t *stripeCancelTarget) (map[string]any, *intents.Outcome) {
			method, form, op := stripeCancelRequest(intent, t.sub, t.lastRecord)
			status, code, msg, err := h.write(ctx, t.key, method, t.psid, form, intent.IdempotencyKey+":"+op)
			out := h.classifyCancelWrite(ctx, intent, t.key, t.psid, op, status, code, msg, err)
			return nil, &out
		},
		Finalize: func(ctx context.Context, intent gen.BillingAction, t *stripeCancelTarget, evidence map[string]any) intents.Outcome {
			return h.stopped(ctx, intent, t.psid, evidence)
		},
	}
	return spec
}

func stripeCancelRequest(intent gen.BillingAction, sub *models.Subscription, rec StripeLivenessRecord) (method string, form url.Values, op string) {
	var payload intents.StripeCancelPayload
	_ = json.Unmarshal(intent.Payload, &payload)
	if sub != nil {
		chargeback := sub.EndReason != nil && *sub.EndReason == models.EndReasonChargeback
		if (sub.CancelAtPeriodEnd || chargeback || payload.Reversible) && (rec.Status == "active" || rec.Status == "trialing") {
			return http.MethodPost, url.Values{"cancel_at_period_end": {"true"}}, "cancel_at_period_end"
		}
	}
	return http.MethodDelete, nil, "end"
}

func (h *StripeCancelAdapter) Execute(ctx context.Context, intent gen.BillingAction) intents.Outcome {
	return intents.VerifyThenExecuteCancel(ctx, intent, h.cancelSpec())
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
		return intents.SettleCancelRefusal(
			ctx, intent, h.cancelSpec(), &stripeCancelTarget{key: key, psid: psid},
			func(perr error) string {
				return fmt.Sprintf("stripe cancel answered %d; status check failed: %v", status, perr)
			},
			fmt.Sprintf("stripe refused the cancel (%d): %s", status, msg),
		)
	default:
		// A 5xx, 408, or 409 may have applied; the verifier's read decides.
		return intents.Ambiguous(fmt.Sprintf("stripe cancel answered %d: %s", status, msg))
	}
}

// Verify reads: billing stopped is success; still billing means the cancel
// definitely did not apply and may be retried.
func (h *StripeCancelAdapter) Verify(ctx context.Context, intent gen.BillingAction) intents.Outcome {
	return intents.VerifyCancel(ctx, intent, h.cancelSpec())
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
