package nmi

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jonboulle/clockwork"

	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	nmiint "github.com/open-rails/openrails/internal/integrations/nmi"
	"github.com/open-rails/openrails/internal/intents"
	"github.com/open-rails/openrails/internal/modules/subscriptions"
	"github.com/open-rails/openrails/internal/reconcile"
	"github.com/open-rails/openrails/internal/shared/timeutil"
	"github.com/open-rails/openrails/internal/subscriptionlog"
)

// NMICancelAdapter implements verify-then-execute deletion of an NMI
// recurring subscription behind ProviderCancelHandler:
//
//   - relevance: applies only while the subscription is canceled with its
//     DeletionScheduledAt marker set; a resume or a finalized delete
//     supersedes the intent.
//   - execute: query NMI first; absent is success, present -> delete. Any
//     error after the delete was sent is ambiguous (the verifier re-reads).
//   - the kill switch and read-only clients park the intent, never fail it.
//   - success clears the DeletionScheduledAt marker (the cancellation becomes
//     final).
type NMICancelAdapter struct {
	DB *db.DB
	// Resolver arms the intent merchant's NMI client from the armed rail
	// state at drain time.
	Resolver NMIClientResolver
	Clock    clockwork.Clock
}

func NewNMICancelAdapter(d *db.DB, resolver NMIClientResolver, clock clockwork.Clock) *NMICancelAdapter {
	return &NMICancelAdapter{DB: d, Resolver: resolver, Clock: clock}
}

var _ intents.ProviderCancelAdapter = (*NMICancelAdapter)(nil)

func (*NMICancelAdapter) Rail() string { return string(models.RailNMI) }

func (h *NMICancelAdapter) now() time.Time { return timeutil.FirstClock(h.Clock).Now() }

// CheckRelevance: the deferred delete applies while the subscription is still
// canceled with a pending deferred delete. This execution-time re-check is the
// authoritative resume guard: a missed advisory supersede cannot cause an
// erroneous delete.
func (h *NMICancelAdapter) CheckRelevance(ctx context.Context, intent gen.BillingAction) (intents.Relevance, error) {
	if intent.SubscriptionID == nil {
		return intents.CheckUnlinkedCancelRelevance(ctx, h.DB, intent, models.RailNMI, func(in gen.BillingAction) (string, error) {
			t, err := intents.AcceptedNMIDeleteTarget(in)
			return t.RailSubscriptionID, err
		})
	}
	sub, err := h.loadSubscription(ctx, intent)
	if err != nil {
		if db.IsNotFound(err) {
			return intents.SupersededBy("subscription row no longer exists"), nil
		}
		return intents.Relevance{}, err
	}
	target, _ := intents.AcceptedNMIDeleteTarget(intent)
	if intent.Origin == string(intents.OriginSystem) && intent.DestructiveActionID == nil && target.DisputeID == "" && target.Chargeback == "" {
		bookOnly, err := subscriptionlog.BookOnlyNMIEnd(ctx, h.DB, sub, h.now())
		if err != nil {
			return intents.Relevance{}, err
		}
		if bookOnly {
			return intents.SupersededBy("the imported end does not authorize a provider stop"), nil
		}
	}
	if (sub.Status != models.StatusEnded && !sub.CancelAtPeriodEnd) || sub.DeletionScheduledAt == nil {
		return intents.DisputeCancelRelevance(
			ctx, h.DB, intent, target.DisputeID,
			fmt.Sprintf("subscription no longer awaiting deferred delete (status=%s, cancel_at_period_end=%t, marker_set=%t) — resumed or already finalized", sub.Status, sub.CancelAtPeriodEnd, sub.DeletionScheduledAt != nil),
			nil,
		)
	}
	return intents.StillRelevant(), nil
}

type nmiCancelTarget struct {
	client *nmiint.NMIClient
	psid   string
	target intents.NMIDeletePayload
}

func (h *NMICancelAdapter) cancelSpec() intents.CancelSpec[nmiCancelTarget] {
	return intents.CancelSpec[nmiCancelTarget]{
		DB:             h.DB,
		Clock:          h.Clock,
		StillActiveMsg: "subscription still present at provider; delete verified not executed",
		Prepare: func(ctx context.Context, intent gen.BillingAction) (nmiCancelTarget, *intents.Outcome) {
			target, err := intents.AcceptedNMIDeleteTarget(intent)
			if err != nil {
				out := intents.ParkedBeforeEffect(err.Error())
				return nmiCancelTarget{}, &out
			}
			client, early := armNMIIntentClient(ctx, h.Resolver, intent)
			if early != nil {
				return nmiCancelTarget{}, early
			}
			psid := strings.TrimSpace(target.RailSubscriptionID)
			if intent.SubscriptionID != nil {
				sub, err := h.loadSubscription(ctx, intent)
				if err != nil {
					if errors.Is(err, intents.ErrNMIDeleteTargetChanged) {
						out := intents.ParkedBeforeEffect(err.Error())
						return nmiCancelTarget{}, &out
					}
					out := intents.Retryable("load subscription: " + err.Error())
					return nmiCancelTarget{}, &out
				}
				if (sub.Status != models.StatusEnded && !sub.CancelAtPeriodEnd) || sub.DeletionScheduledAt == nil {
					active, _, derr := intents.DisputeCancelActive(ctx, h.DB.Gen(ctx), intent.MerchantID, target.DisputeID)
					if derr != nil {
						out := intents.Retryable("check dispute cancel relevance: " + derr.Error())
						return nmiCancelTarget{}, &out
					}
					if !active {
						out := intents.ParkedBeforeEffect("subscription is no longer awaiting this deletion")
						return nmiCancelTarget{}, &out
					}
				}
				psid = strings.TrimSpace(sub.RailSubscriptionID)
			}
			return nmiCancelTarget{client: client, psid: psid, target: target}, nil
		},
		PrepareVerify: func(ctx context.Context, intent gen.BillingAction) (nmiCancelTarget, *intents.Outcome) {
			target, err := intents.AcceptedNMIDeleteTarget(intent)
			if err != nil {
				out := intents.Ambiguous("decode target: " + err.Error())
				return nmiCancelTarget{}, &out
			}
			psid := strings.TrimSpace(target.RailSubscriptionID)
			if intent.SubscriptionID != nil {
				sub, err := h.loadSubscription(ctx, intent)
				if err != nil {
					out := intents.Ambiguous("load subscription: " + err.Error())
					return nmiCancelTarget{}, &out
				}
				psid = strings.TrimSpace(sub.RailSubscriptionID)
			}
			client, early := armNMIIntentClientForVerify(ctx, h.Resolver, intent, "; cannot verify")
			if early != nil {
				return nmiCancelTarget{}, early
			}
			return nmiCancelTarget{client: client, psid: psid, target: target}, nil
		},
		Probe: func(ctx context.Context, _ gen.BillingAction, t nmiCancelTarget, _ bool) (bool, map[string]any, error) {
			present, err := h.subscriptionPresent(ctx, t.client, t.psid)
			if err != nil {
				return false, nil, err
			}
			if !present {
				return true, map[string]any{"verified_absent": true, "rail_subscription_id": t.psid}, nil
			}
			return false, nil, nil
		},
		ClassifyProbeErr: func(intent gen.BillingAction, err error) intents.Outcome {
			return classifyNMIReadError(intent, "provider read before delete", err)
		},
		BeforeWrite: func(ctx context.Context, intent gen.BillingAction, t nmiCancelTarget) *intents.Outcome {
			if intent.SubscriptionID == nil {
				return nil
			}
			// Readback may have waited while the local binding or undo state changed.
			// Revalidate before the destructive request under the subscription lock.
			if err := h.DB.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
				current, err := subscriptions.NewSubscriptionRepo(h.DB.NewWithPgxTx(tx)).GetByIDForUpdate(ctx, *intent.SubscriptionID)
				if err != nil {
					return err
				}
				if current.MerchantID != intent.MerchantID || current.PspID != *intent.PspID || current.RailSubscriptionID != t.psid {
					return intents.ErrNMIDeleteTargetChanged
				}
				if (current.Status != models.StatusEnded && !current.CancelAtPeriodEnd) || current.DeletionScheduledAt == nil {
					active, _, derr := intents.DisputeCancelActive(ctx, gen.New(tx), intent.MerchantID, t.target.DisputeID)
					if derr != nil {
						return derr
					}
					if !active {
						return errors.New("subscription is no longer awaiting this deletion")
					}
				}
				return nil
			}); err != nil {
				out := intents.ParkedBeforeEffect(err.Error())
				return &out
			}
			return nil
		},
		Write: func(ctx context.Context, intent gen.BillingAction, t nmiCancelTarget) (map[string]any, *intents.Outcome) {
			if err := t.client.DeleteRecurringSubscription(ctx, t.psid); err != nil {
				out := h.deleteWriteOutcome(ctx, t.client, intent, t.psid, err)
				return nil, &out
			}
			return map[string]any{"deleted": true, "rail_subscription_id": t.psid}, nil
		},
		Finalize: func(ctx context.Context, intent gen.BillingAction, _ nmiCancelTarget, evidence map[string]any) intents.Outcome {
			if err := h.finalize(ctx, intent); err != nil {
				prefix := "deleted at provider"
				if _, ok := evidence["verified_absent"]; ok {
					prefix = "verified absent at provider"
				}
				return intents.Ambiguous(prefix + ", but local finalize failed: " + err.Error())
			}
			return intents.Succeeded(evidence)
		},
	}
}

func (h *NMICancelAdapter) deleteWriteOutcome(ctx context.Context, client *nmiint.NMIClient, intent gen.BillingAction, psid string, err error) intents.Outcome {
	return ClassifyWriteOutcome(intent, err, nmiWriteOutcomeConfig{
		Policy:         nmiDestructiveWriteErrors | nmiWriteRefused,
		Action:         "delete_subscription",
		DisarmedPrefix: "nmi delete held by posture gate: ",
		OnRefused: func(werr error) intents.Outcome {
			return intents.SettleCancelRefusal(
				ctx, intent, h.cancelSpec(), nmiCancelTarget{client: client, psid: psid},
				func(perr error) string { return "delete_subscription refused; status check failed: " + perr.Error() },
				"delete_subscription refused permanently by NMI: "+werr.Error(),
			)
		},
	})
}

func (h *NMICancelAdapter) Execute(ctx context.Context, intent gen.BillingAction) intents.Outcome {
	return intents.VerifyThenExecuteCancel(ctx, intent, h.cancelSpec())
}

// Verify resolves an ambiguous delete by reading the provider: absent means
// the delete (whenever it happened) is done; present means it definitely has
// not happened and the executor may retry.
func (h *NMICancelAdapter) Verify(ctx context.Context, intent gen.BillingAction) intents.Outcome {
	return intents.VerifyCancel(ctx, intent, h.cancelSpec())
}

func (h *NMICancelAdapter) loadSubscription(ctx context.Context, intent gen.BillingAction) (*models.Subscription, error) {
	target, err := intents.AcceptedNMIDeleteTarget(intent)
	if err != nil {
		return nil, err
	}
	if h.DB == nil {
		return nil, fmt.Errorf("subscription database unavailable")
	}
	sub, err := subscriptions.NewSubscriptionRepo(h.DB).GetByID(ctx, *intent.SubscriptionID)
	if err != nil {
		return nil, err
	}
	if sub.MerchantID != intent.MerchantID || sub.PspID != *intent.PspID || sub.RailSubscriptionID != target.RailSubscriptionID {
		return nil, intents.ErrNMIDeleteTargetChanged
	}
	return sub, nil
}

// finalize clears the DeletionScheduledAt read model: the cancellation is now
// destructive (no longer resumable). Idempotent — a cleared marker is left
// alone.
func (h *NMICancelAdapter) finalize(ctx context.Context, intent gen.BillingAction) error {
	target, err := intents.AcceptedNMIDeleteTarget(intent)
	if err != nil {
		return err
	}
	// A historical completion owns only the marker for its frozen provider target.
	// It must not clear a replacement account/reference on the same local row or
	// replay billing fields read before a concurrent renewal/card/quote change.
	now := h.now()
	if err := reconcile.MarkProviderScheduleCanceled(ctx, h.DB.Gen(ctx), intent.MerchantID, *intent.PspID, models.RailNMI, target.RailSubscriptionID, "deleted", &now, nil, now, reconcile.ObservationSourceAction); err != nil {
		return err
	}
	if intent.SubscriptionID != nil {
		if err := intents.ReleaseProviderStop(ctx, h.DB, intent, target.RailSubscriptionID, now); err != nil {
			return err
		}
	}
	return nil
}

// subscriptionPresent reads GET /v5/subscriptions/{id}. NMI drops deleted/
// canceled subscriptions entirely (the v5 GET answers 404), so "not found"
// means deleted. When a batched recurring report already confirmed the schedule
// live, avoid a per-operation v5 call; absence still reads v5 because the XML
// report omits both deleted and paused schedules.
func (h *NMICancelAdapter) subscriptionPresent(ctx context.Context, client *nmiint.NMIClient, railSubscriptionID string) (bool, error) {
	owner, account := client.AccountIdentity()
	if batch := nmiint.OrderBatchFrom(ctx, owner, account); batch != nil {
		if batch.SchedulePresent(railSubscriptionID) {
			return true, nil
		}
		if err := batch.ScheduleErr(railSubscriptionID); err != nil {
			return false, err
		}
	}
	_, found, err := client.GetSubscription(ctx, railSubscriptionID)
	if err != nil {
		return false, err
	}
	return found, nil
}
