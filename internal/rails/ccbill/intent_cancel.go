package ccbill

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jonboulle/clockwork"

	"github.com/open-rails/openrails/internal/controls"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	ccbillint "github.com/open-rails/openrails/internal/integrations/ccbill"
	"github.com/open-rails/openrails/internal/intents"
	"github.com/open-rails/openrails/internal/modules/subscriptions"
	"github.com/open-rails/openrails/internal/providerposture"
	"github.com/open-rails/openrails/internal/railresolve"
	"github.com/open-rails/openrails/internal/reconcile"
	"github.com/open-rails/openrails/internal/shared/timeutil"
	"github.com/open-rails/openrails/internal/subscriptionlog"
)

// Only explicit HTTP/authentication refusals permit bounded clean retries.
// Provider code -7 remains ambiguous and goes through cancellation verification.
const ccbillDenialMaxAttempts = 3

func ccbillDenialExhausted(attempts int32) bool { return attempts >= ccbillDenialMaxAttempts }

// CCBillCancelAdapter implements verify-then-execute cancellation of a CCBill
// subscription through the DataLink SMS choke point behind
// ProviderCancelHandler:
//
//   - relevance: applies while the local subscription is still canceled; a
//     reactivation (CCBill UserReactivation, admin repair) supersedes it.
//   - execute: viewSubscriptionStatus first; already not-rebilling is success.
//     Rebilling -> cancelSubscription. Any definite reject or transport failure
//     after the send is ambiguous: the verifier re-reads.
//   - mode: the runner's origin x mode gate parks first; the client's ReadOnly
//     transport gate is the backstop (parked, never failed).
type CCBillCancelAdapter struct {
	DB *db.DB
	// Rails arms the intent merchant's DataLink client from the armed rail
	// state at drain time.
	Rails railresolve.Source
	// DataLinkBaseURL overrides the DataLink endpoint (test seam).
	DataLinkBaseURL string
	// Pacing shares DataLink lockout/slot state across replicas.
	Pacing ccbillint.Pacing
	Clock  clockwork.Clock
	Log    *slog.Logger
}

func NewCCBillCancelAdapter(d *db.DB, rails railresolve.Source, clock clockwork.Clock, dataLinkBaseURL string, pacing ccbillint.Pacing) *CCBillCancelAdapter {
	var log *slog.Logger
	if d != nil {
		log = d.Log
	}
	return &CCBillCancelAdapter{DB: d, Rails: rails, DataLinkBaseURL: dataLinkBaseURL, Pacing: pacing, Clock: clock, Log: log}
}

var _ intents.ProviderCancelAdapter = (*CCBillCancelAdapter)(nil)

func (*CCBillCancelAdapter) Rail() string { return string(models.RailCCBill) }

// CheckRelevance: the remote cancel applies while the subscription is still
// locally canceled. Re-checked at execution time so a reactivation between
// enqueue and drain can never cancel a live subscription remotely.
func (h *CCBillCancelAdapter) CheckRelevance(ctx context.Context, intent gen.BillingAction) (intents.Relevance, error) {
	if intent.SubscriptionID == nil {
		return intents.CheckUnlinkedCancelRelevance(ctx, h.DB, intent, models.RailCCBill, unlinkedCCBillCancelTarget)
	}
	sub, err := h.loadSubscription(ctx, intent)
	if err != nil {
		if db.IsNotFound(err) {
			return intents.SupersededBy("subscription row no longer exists"), nil
		}
		return intents.Relevance{}, err
	}
	if sub.Status != models.StatusEnded && !sub.CancelAtPeriodEnd {
		var payload intents.CCBillCancelPayload
		_ = json.Unmarshal(intent.Payload, &payload)
		return intents.DisputeCancelRelevance(
			ctx, h.DB, intent, payload.DisputeID,
			fmt.Sprintf("subscription no longer canceled (status=%s) — reactivated", sub.Status),
			nil,
		)
	}
	return intents.StillRelevant(), nil
}

type ccbillCancelTarget struct {
	client          *ccbillint.DataLinkClient
	psid            string
	preferredSubacc string
	resolvedSubacc  string
}

func (h *CCBillCancelAdapter) cancelSpec() intents.CancelSpec[*ccbillCancelTarget] {
	var spec intents.CancelSpec[*ccbillCancelTarget]
	spec = intents.CancelSpec[*ccbillCancelTarget]{
		DB:             h.DB,
		Clock:          h.Clock,
		StillActiveMsg: "subscription still rebilling at provider; cancel verified not executed",
		Prepare: func(ctx context.Context, intent gen.BillingAction) (*ccbillCancelTarget, *intents.Outcome) {
			client, err := dataLinkForMerchant(ctx, h.Log, controls.View{DB: h.DB}.Posture(ctx, intent.MerchantID).ReadOnly(), h.Rails, h.DataLinkBaseURL, h.Pacing)
			if err != nil {
				out := intents.ParkedBeforeEffect("ccbill rail not armable (fail closed): " + err.Error())
				return nil, &out
			}
			if client.ReadOnly {
				out := intents.ParkedBeforeEffect("ccbill datalink client is read-only (readonly write posture)")
				return nil, &out
			}
			t := &ccbillCancelTarget{client: client}
			if intent.SubscriptionID == nil {
				t.psid, err = unlinkedCCBillCancelTarget(intent)
				if err != nil {
					out := intents.ParkedBeforeEffect(err.Error())
					return nil, &out
				}
			} else {
				sub, err := h.loadSubscription(ctx, intent)
				if err != nil {
					out := intents.Retryable("load subscription: " + err.Error())
					return nil, &out
				}
				t.psid = strings.TrimSpace(sub.RailSubscriptionID)
				t.preferredSubacc = sub.CCBillSubacc()
			}
			if t.psid == "" {
				out := intents.Succeeded(map[string]any{"no_rail_subscription_id": true})
				return nil, &out
			}
			return t, nil
		},
		PrepareVerify: func(ctx context.Context, intent gen.BillingAction) (*ccbillCancelTarget, *intents.Outcome) {
			client, cerr := dataLinkForMerchant(ctx, h.Log, true, h.Rails, h.DataLinkBaseURL, h.Pacing)
			if cerr != nil {
				out := intents.Ambiguous("ccbill rail not armable; cannot verify: " + cerr.Error())
				return nil, &out
			}
			t := &ccbillCancelTarget{client: client}
			if intent.SubscriptionID == nil {
				var err error
				t.psid, err = unlinkedCCBillCancelTarget(intent)
				if err != nil {
					out := intents.Ambiguous("decode target: " + err.Error())
					return nil, &out
				}
			} else {
				sub, err := h.loadSubscription(ctx, intent)
				if err != nil {
					out := intents.Ambiguous("load subscription: " + err.Error())
					return nil, &out
				}
				t.psid = strings.TrimSpace(sub.RailSubscriptionID)
				t.preferredSubacc = sub.CCBillSubacc()
			}
			if t.psid == "" {
				out := intents.Succeeded(map[string]any{"no_rail_subscription_id": true})
				return nil, &out
			}
			return t, nil
		},
		Probe: func(ctx context.Context, intent gen.BillingAction, t *ccbillCancelTarget, viaVerifier bool) (bool, map[string]any, error) {
			rebilling, status, resolvedSubacc, err := h.rebilling(ctx, t.client, intent, t.psid, t.preferredSubacc)
			if err != nil {
				return false, nil, err
			}
			t.resolvedSubacc = resolvedSubacc
			if !rebilling {
				return true, verifiedEvidence(t.psid, status, viaVerifier), nil
			}
			return false, nil, nil
		},
		ClassifyProbeErr: func(intent gen.BillingAction, err error) intents.Outcome {
			if errors.Is(err, ccbillint.ErrDataLinkAuth) {
				if ccbillDenialExhausted(intent.Attempts) {
					return intents.Terminal("provider read before cancel authentication/access rejected after bounded retries: " + err.Error())
				}
				return intents.Retryable("provider read before cancel authentication/access rejected (bounded retry): " + err.Error())
			}
			return intents.Retryable("provider read before cancel failed: " + err.Error())
		},
		Write: func(ctx context.Context, intent gen.BillingAction, t *ccbillCancelTarget) (map[string]any, *intents.Outcome) {
			res, err := t.client.CancelSubscriptionForSubaccount(ctx, t.psid, t.resolvedSubacc)
			if err != nil {
				out := h.classifyCancelError(ctx, t.client, intent, t.psid, t.resolvedSubacc, err)
				return nil, &out
			}
			return map[string]any{"canceled": true, "results": res.Results, "rail_subscription_id": t.psid}, nil
		},
		Finalize: func(ctx context.Context, intent gen.BillingAction, t *ccbillCancelTarget, evidence map[string]any) intents.Outcome {
			return h.stopped(ctx, intent, t.psid, evidence)
		},
	}
	return spec
}

func (h *CCBillCancelAdapter) Execute(ctx context.Context, intent gen.BillingAction) intents.Outcome {
	return intents.VerifyThenExecuteCancel(ctx, intent, h.cancelSpec())
}

func (h *CCBillCancelAdapter) classifyCancelError(ctx context.Context, client *ccbillint.DataLinkClient, intent gen.BillingAction, psid, preferredSubacc string, err error) intents.Outcome {
	switch {
	case errors.Is(err, ccbillint.ErrProviderReadOnly):
		return intents.ParkedBeforeEffect("ccbill provider writes blocked (readonly write posture)")
	case errors.Is(err, providerposture.ErrDisarmed):
		// Refused before the wire: nothing executed, nothing to verify.
		return intents.UnprovenBeforeEffect(intent, "ccbill cancel held by sandbox posture gate: "+err.Error())
	case errors.Is(err, ccbillint.ErrDataLinkAuth):
		// An explicit HTTP/authentication rejection did not execute the action.
		if ccbillDenialExhausted(intent.Attempts) {
			return intents.Terminal("cancelSubscription authentication/access rejected: provider refused after bounded retries — not permitted / auth — needs operator attention")
		}
		return intents.Retryable("cancelSubscription authentication/access rejected: provider refused (auth/IP, or not permitted); bounded retry")
	case errors.Is(err, ccbillint.ErrCancelRejected):
		return intents.SettleCancelRefusal(
			ctx, intent, h.cancelSpec(), &ccbillCancelTarget{client: client, psid: psid, preferredSubacc: preferredSubacc},
			func(error) string { return "cancelSubscription rejected; status check failed: " + err.Error() },
			"cancelSubscription refused by CCBill: "+err.Error(),
		)
	default:
		// Indeterminate (-7) or transport ambiguity — the verifier's read
		// resolves either way.
		return intents.Ambiguous("cancelSubscription failed: " + err.Error())
	}
}

// stopped releases the slot the canceled subscription held while CCBill could
// still rebill it.
func (h *CCBillCancelAdapter) stopped(ctx context.Context, intent gen.BillingAction, psid string, evidence map[string]any) intents.Outcome {
	now := timeutil.FirstClock(h.Clock).Now()
	if h.DB != nil && intent.PspID != nil && *intent.PspID != uuid.Nil && psid != "" {
		rawStatus, _ := evidence["raw_status"].(string)
		if strings.TrimSpace(rawStatus) == "" {
			rawStatus = "canceled"
		}
		if err := reconcile.MarkProviderScheduleCanceled(ctx, h.DB.Gen(ctx), intent.MerchantID, *intent.PspID, models.RailCCBill, psid, rawStatus, &now, nil, now, reconcile.ObservationSourceAction); err != nil {
			return intents.Ambiguous("ccbill rebilling stopped, but mirroring provider schedule failed: " + err.Error())
		}
	}
	if err := intents.ReleaseProviderStop(ctx, h.DB, intent, psid, now); err != nil {
		return intents.Ambiguous("ccbill rebilling stopped, but local release failed: " + err.Error())
	}
	return intents.Succeeded(evidence)
}

// Verify resolves an ambiguous cancel by reading: not-rebilling means the
// cancel (whenever it happened) is done; still-rebilling means it definitely
// has not happened and the executor may retry.
func (h *CCBillCancelAdapter) Verify(ctx context.Context, intent gen.BillingAction) intents.Outcome {
	return intents.VerifyCancel(ctx, intent, h.cancelSpec())
}

// rebilling reads the provider state, trying configured subaccounts on -4 and
// persisting any newly discovered subaccount in subscriptions.rail_state.
// An unrecognized status value is an error: undecidable, never guessed.
func (h *CCBillCancelAdapter) rebilling(ctx context.Context, client *ccbillint.DataLinkClient, intent gen.BillingAction, psid, preferredSubacc string) (bool, ccbillint.SubscriptionStatusResult, string, error) {
	status, resolvedSubacc, err := client.ViewSubscriptionStatusWithSubaccount(ctx, psid, preferredSubacc)
	if err != nil {
		return false, status, "", err
	}
	if resolvedSubacc != "" && resolvedSubacc != preferredSubacc && h.DB != nil && intent.SubscriptionID != nil {
		_, _ = subscriptionlog.SetCCBillSubacc(ctx, h.DB.Gen(ctx), gen.SetSubscriptionCCBillSubaccParams{
			MerchantID: intent.MerchantID,
			ID:         *intent.SubscriptionID,
			Subacc:     resolvedSubacc,
			Now:        timeutil.FirstClock(h.Clock).Now(),
		})
	}
	rebilling, err := status.Rebilling()
	if err != nil {
		return false, status, resolvedSubacc, err
	}
	return rebilling, status, resolvedSubacc, nil
}

func verifiedEvidence(psid string, status ccbillint.SubscriptionStatusResult, viaVerifier bool) map[string]any {
	ev := map[string]any{
		"verified_not_rebilling": true,
		"raw_status":             status.RawStatus,
		"rail_subscription_id":   psid,
	}
	if viaVerifier {
		ev["via_verifier"] = true
	}
	if exp, ok := status.ExpiresAt(); ok {
		// CCBill's own final paid-through instant, recorded verbatim as evidence;
		// never written onto the local row here.
		ev["provider_expires_at"] = exp.Format(time.RFC3339)
	}
	return ev
}

func unlinkedCCBillCancelTarget(intent gen.BillingAction) (string, error) {
	var payload intents.CCBillCancelPayload
	if err := json.Unmarshal(intent.Payload, &payload); err != nil {
		return "", fmt.Errorf("decode ccbill cancel payload: %w", err)
	}
	psid := strings.TrimSpace(payload.RailSubscriptionID)
	if psid == "" {
		return "", fmt.Errorf("ccbill cancel intent has no rail_subscription_id")
	}
	return psid, nil
}

func (h *CCBillCancelAdapter) loadSubscription(ctx context.Context, intent gen.BillingAction) (*models.Subscription, error) {
	if intent.SubscriptionID == nil {
		return nil, fmt.Errorf("intent has no subscription_id")
	}
	return subscriptions.NewSubscriptionRepo(h.DB).GetByID(ctx, *intent.SubscriptionID)
}
