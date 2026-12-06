package reconcile

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/intents"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/modules/entitlements"
	"github.com/open-rails/openrails/internal/modules/subscriptions"
)

// StagedApplyAdapter implements intents.ReconcileApplyAdapter for all three
// local reconcile_apply kinds: apply_decision, adopt_payment_method, and
// bound_subscription_access.
type StagedApplyAdapter struct {
	DB        *db.DB
	Lifecycle *subscriptions.SubscriptionLifecycleService
}

var _ intents.ReconcileApplyAdapter = (*StagedApplyAdapter)(nil)

// stagedCancelPassBypass marks a context executing a single approved/unheld
// reconcile_apply action so cancelHeld does not re-check the merchant-wide
// destructive switch (the action runner already enforced ReadOnly / Limited /
// DestructiveArmed / per-action destructive confirmation before calling Execute).
type stagedApplyBypassKey struct{}

func withStagedApplyBypass(ctx context.Context) context.Context {
	return context.WithValue(ctx, stagedApplyBypassKey{}, true)
}

func isStagedApplyBypass(ctx context.Context) bool {
	v, _ := ctx.Value(stagedApplyBypassKey{}).(bool)
	return v
}

// CheckReconcileRelevance re-reads the locked target row and verifies the
// divergence still exists and the row has not moved; returns Applicable=false
// (superseded) if already converged or changed.
func (a *StagedApplyAdapter) CheckReconcileRelevance(ctx context.Context, p intents.ReconcileApplyPayload, now time.Time) (intents.Relevance, error) {
	if a.DB == nil {
		return intents.Relevance{}, errors.New("reconcile_apply: db is not wired")
	}
	switch p.Kind {
	case intents.ReconcileKindApplyDecision:
		return a.checkDecisionRelevance(ctx, p, now)
	case intents.ReconcileKindAdoptPaymentMethod:
		return a.checkAdoptMethodRelevance(ctx, p)
	case intents.ReconcileKindBoundSubscriptionAccess:
		return a.checkBoundAccessRelevance(ctx, p, now)
	default:
		return intents.SupersededBy("unknown reconcile_apply kind " + p.Kind), nil
	}
}

func (a *StagedApplyAdapter) checkDecisionRelevance(ctx context.Context, p intents.ReconcileApplyPayload, now time.Time) (intents.Relevance, error) {
	if p.SubscriptionID == nil || *p.SubscriptionID == uuid.Nil {
		return intents.SupersededBy("reconcile_apply decision has no subscription_id"), nil
	}
	var dec Decision
	if err := json.Unmarshal(p.Decision, &dec); err != nil {
		return intents.SupersededBy("reconcile_apply decision payload invalid"), nil
	}
	var rel intents.Relevance
	err := a.DB.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		txdb := a.DB.NewWithPgxTx(tx)
		sub, err := subscriptions.NewSubscriptionRepo(txdb).GetByIDForUpdate(ctx, *p.SubscriptionID)
		if err != nil {
			if db.IsNotFound(err) {
				rel = intents.SupersededBy("subscription no longer exists")
				return nil
			}
			return err
		}
		if dec.stale(sub) {
			rel = intents.SupersededBy("subscription already moved since decision")
			return nil
		}
		if p.ExpectedStatus != "" && string(sub.Status) != p.ExpectedStatus {
			rel = intents.SupersededBy("subscription status already changed to " + string(sub.Status))
			return nil
		}
		if p.ExpectedRowVersion != nil && sub.RowVersion != *p.ExpectedRowVersion {
			rel = intents.SupersededBy("subscription row version changed")
			return nil
		}
		if dec.Kind == TransitionCancel && sub.Status == models.StatusCanceled {
			rel = intents.SupersededBy("subscription already canceled")
			return nil
		}
		if dec.Kind == TransitionCancel {
			hold, herr := subscriptions.StaleRecord(ctx, txdb.Gen(ctx), sub, now)
			if herr != nil {
				return herr
			}
			if hold.Reason != "" {
				rel = intents.WaitUntil("waiting for provider read: "+hold.Reason, now.Add(intents.ParkRetryInterval))
				return nil
			}
		}
		rel = intents.StillRelevant()
		return nil
	})
	return rel, err
}

func (a *StagedApplyAdapter) checkAdoptMethodRelevance(ctx context.Context, p intents.ReconcileApplyPayload) (intents.Relevance, error) {
	if p.PaymentMethodID == nil || *p.PaymentMethodID == uuid.Nil {
		return intents.SupersededBy("reconcile_apply adopt_payment_method has no payment_method_id"), nil
	}
	mid, err := merchant.Require(ctx)
	if err != nil {
		return intents.Relevance{}, err
	}
	var act AdoptPaymentMethodAction
	if err := json.Unmarshal(p.Adopt, &act); err != nil {
		return intents.SupersededBy("reconcile_apply adopt payload invalid"), nil
	}
	_, last4, month, year := act.Card.Columns()
	var rel intents.Relevance
	err = a.DB.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		q := gen.New(tx)
		pm, err := q.GetPaymentMethodForShare(ctx, gen.GetPaymentMethodForShareParams{
			MerchantID: mid.UUID(),
			ID:         act.PaymentMethodID,
		})
		if err != nil {
			if db.IsNotFound(err) {
				rel = intents.SupersededBy("payment method no longer exists")
				return nil
			}
			return err
		}
		if pm.Status != "active" {
			rel = intents.SupersededBy("payment method is no longer active (" + pm.Status + ")")
			return nil
		}
		if sameStrPtr(pm.CardLast4, last4) && sameInt16Ptr(pm.CardExpMonth, month) && sameInt16Ptr(pm.CardExpYear, year) {
			rel = intents.SupersededBy("payment method card metadata already converged")
			return nil
		}
		rel = intents.StillRelevant()
		return nil
	})
	return rel, err
}

func formatOptInt16(v *int16) string {
	if v == nil {
		return ""
	}
	return strconv.Itoa(int(*v))
}

func sameStrPtr(a, b *string) bool {
	if a == nil && b == nil {
		return true
	}
	return a != nil && b != nil && *a == *b
}

func sameInt16Ptr(a, b *int16) bool {
	if a == nil && b == nil {
		return true
	}
	return a != nil && b != nil && *a == *b
}

func (a *StagedApplyAdapter) checkBoundAccessRelevance(ctx context.Context, p intents.ReconcileApplyPayload, now time.Time) (intents.Relevance, error) {
	if p.SubscriptionID == nil || *p.SubscriptionID == uuid.Nil || p.CloseAt == nil {
		return intents.SupersededBy("reconcile_apply bound_subscription_access payload incomplete"), nil
	}
	var rel intents.Relevance
	err := a.DB.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		txdb := a.DB.NewWithPgxTx(tx)
		sub, err := subscriptions.NewSubscriptionRepo(txdb).GetByIDForUpdate(ctx, *p.SubscriptionID)
		if err != nil {
			if db.IsNotFound(err) {
				rel = intents.SupersededBy("subscription no longer exists")
				return nil
			}
			return err
		}
		if sub.Status != models.StatusCanceled {
			rel = intents.SupersededBy("subscription is live again (" + string(sub.Status) + ")")
			return nil
		}
		// Check whether live access still exists past CloseAt.
		dead, err := txdb.Gen(ctx).ListDeadSubsWithLiveAccess(ctx, gen.ListDeadSubsWithLiveAccessParams{
			MerchantID: sub.MerchantID,
			CustomerID: &sub.CustomerID,
			Now:        now,
			RowLimit:   100,
		})
		if err != nil {
			return err
		}
		stillDiverged := false
		for _, row := range dead {
			if row.ID == sub.ID {
				stillDiverged = true
				break
			}
		}
		if !stillDiverged {
			rel = intents.SupersededBy("subscription access already converged")
			return nil
		}
		rel = intents.StillRelevant()
		return nil
	})
	return rel, err
}

// ExecuteReconcileApply executes the staged local reconciliation repair,
// re-checking locked row preconditions atomically inside MerchantTx to prevent
// TOCTOU divergence between CheckRelevance and execution.
func (a *StagedApplyAdapter) ExecuteReconcileApply(ctx context.Context, p intents.ReconcileApplyPayload, now time.Time) (bool, error) {
	if a.DB == nil {
		return false, errors.New("reconcile_apply: db is not wired")
	}
	switch p.Kind {
	case intents.ReconcileKindApplyDecision:
		if a.Lifecycle == nil {
			return false, errors.New("reconcile_apply: lifecycle is not wired")
		}
		if p.SubscriptionID == nil || *p.SubscriptionID == uuid.Nil {
			return false, nil
		}
		var dec Decision
		if err := json.Unmarshal(p.Decision, &dec); err != nil {
			return false, err
		}
		var applied bool
		err := a.DB.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
			txdb := a.DB.NewWithPgxTx(tx)
			sub, err := subscriptions.NewSubscriptionRepo(txdb).GetByIDForUpdate(ctx, *p.SubscriptionID)
			if err != nil {
				if db.IsNotFound(err) {
					return nil
				}
				return err
			}
			if p.ExpectedStatus != "" && string(sub.Status) != p.ExpectedStatus {
				return nil
			}
			if p.ExpectedRowVersion != nil && sub.RowVersion != *p.ExpectedRowVersion {
				return nil
			}
			if sub.ProviderReadAt != nil && !dec.ReadAt.IsZero() && sub.ProviderReadAt.After(dec.ReadAt) {
				return nil
			}
			applied, err = ApplyDecision(withStagedApplyBypass(ctx), txdb, a.Lifecycle, sub, dec, now)
			return err
		})
		return applied, err

	case intents.ReconcileKindAdoptPaymentMethod:
		mid, err := merchant.Require(ctx)
		if err != nil {
			return false, err
		}
		var act AdoptPaymentMethodAction
		if err := json.Unmarshal(p.Adopt, &act); err != nil {
			return false, err
		}
		_, last4, month, year := act.Card.Columns()
		var applied bool
		err = a.DB.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
			txdb := a.DB.NewWithPgxTx(tx)
			pm, err := txdb.Gen(ctx).GetPaymentMethodForShare(ctx, gen.GetPaymentMethodForShareParams{
				MerchantID: mid.UUID(),
				ID:         act.PaymentMethodID,
			})
			if err != nil {
				if db.IsNotFound(err) {
					return nil
				}
				return err
			}
			if pm.Status != "active" {
				return nil
			}
			if sameStrPtr(pm.CardLast4, last4) && sameInt16Ptr(pm.CardExpMonth, month) && sameInt16Ptr(pm.CardExpYear, year) {
				return nil
			}
			writer := &PGLocalWriter{DB: txdb, Now: func() time.Time { return now }}
			applied, err = writer.AdoptPaymentMethod(ctx, act)
			return err
		})
		return applied, err

	case intents.ReconcileKindBoundSubscriptionAccess:
		if p.SubscriptionID == nil || *p.SubscriptionID == uuid.Nil || p.CloseAt == nil {
			return false, nil
		}
		var applied bool
		err := a.DB.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
			txdb := a.DB.NewWithPgxTx(tx)
			sub, err := subscriptions.NewSubscriptionRepo(txdb).GetByIDForUpdate(ctx, *p.SubscriptionID)
			if err != nil {
				if db.IsNotFound(err) {
					return nil
				}
				return err
			}
			if sub.Status != models.StatusCanceled {
				return nil
			}
			if err := entitlements.NewEntitlementService(txdb).BoundSubscriptionAccess(ctx, *p.SubscriptionID, *p.CloseAt); err != nil {
				return err
			}
			applied = true
			return nil
		})
		return applied, err

	default:
		return false, fmt.Errorf("reconcile_apply: unknown kind %q", p.Kind)
	}
}

// StageDecisionApply stages a held subscription reconcile.Decision as a local
// reconcile_apply action in billing.actions.
func StageDecisionApply(ctx context.Context, database *db.DB, sub *models.Subscription, d Decision, now time.Time) error {
	if database == nil || sub == nil {
		return nil
	}
	raw, err := json.Marshal(d)
	if err != nil {
		return fmt.Errorf("stage reconcile decision: %w", err)
	}
	subjectKey := "subscription:" + sub.ID.String()
	digest := intents.ReconcileStateDigest(
		string(sub.Status),
		strconv.FormatInt(sub.RowVersion, 10),
		strconv.Itoa(int(d.Kind)),
		d.Reason,
	)
	subID := sub.ID
	custID := sub.CustomerID
	rowVer := sub.RowVersion
	var pspID *uuid.UUID
	if sub.PspID != uuid.Nil {
		id := sub.PspID
		pspID = &id
	}
	reason := d.Reason
	if reason == "" {
		reason = "reconcile subscription transition"
	}
	_, err = intents.NewStore(database).Enqueue(ctx, intents.EnqueueParams{
		MerchantID:     sub.MerchantID,
		Provider:       intents.RailLocal,
		IntentType:     intents.TypeReconcileApply,
		SubscriptionID: &subID,
		CustomerID:     &custID,
		Payload: intents.ReconcileApplyPayload{
			Kind:               intents.ReconcileKindApplyDecision,
			SubjectKey:         subjectKey,
			StateDigest:        digest,
			Reason:             reason,
			SubscriptionID:     &subID,
			CustomerID:         &custID,
			PSPID:              pspID,
			ExpectedStatus:     string(sub.Status),
			ExpectedRowVersion: &rowVer,
			ExpectedPeriodEnd:  sub.CurrentPeriodEndsAt,
			Decision:           raw,
		},
		IdempotencyKey: intents.ReconcileApplyKey(intents.ReconcileKindApplyDecision, subjectKey, digest),
		NextAttemptAt:  now,
		Origin:         intents.OriginSystem,
		OriginReason:   reason,
	})
	return err
}

// stagePullOverwrite stages a held pull overwrite finding into billing.actions
// as a local reconcile_apply action.
func (e *Engine) stagePullOverwrite(ctx context.Context, f *Finding, now time.Time) error {
	if e == nil || e.Local == nil || e.Local.DB == nil || f == nil || f.Apply == nil {
		return nil
	}
	switch {
	case f.Apply.Decide != nil:
		sub, err := subscriptions.NewSubscriptionRepo(e.Local.DB).GetByID(ctx, f.Apply.Decide.SubscriptionID)
		if err != nil {
			if db.IsNotFound(err) {
				return nil
			}
			return err
		}
		return StageDecisionApply(ctx, e.Local.DB, sub, f.Apply.Decide.Decision, now)

	case f.Apply.AdoptPaymentMethod != nil:
		mid, err := merchant.Require(ctx)
		if err != nil {
			return err
		}
		act := *f.Apply.AdoptPaymentMethod
		raw, err := json.Marshal(act)
		if err != nil {
			return fmt.Errorf("stage adopt payment method: %w", err)
		}
		subjectKey := "payment_method:" + act.PaymentMethodID.String()
		_, last4, month, year := act.Card.Columns()
		digest := intents.ReconcileStateDigest(models.DerefStr(last4), formatOptInt16(month)+"/"+formatOptInt16(year))
		pmID := act.PaymentMethodID
		var custID *uuid.UUID
		if pm, err := e.Local.DB.Gen(ctx).GetPaymentMethodByID(ctx, gen.GetPaymentMethodByIDParams{MerchantID: mid.UUID(), ID: act.PaymentMethodID}); err == nil {
			id := pm.CustomerID
			custID = &id
		}
		reason := f.RecommendedAction
		if reason == "" {
			reason = "adopt provider payment method card details"
		}
		_, err = intents.NewStore(e.Local.DB).Enqueue(ctx, intents.EnqueueParams{
			MerchantID:      mid.UUID(),
			Provider:        intents.RailLocal,
			IntentType:      intents.TypeReconcileApply,
			PaymentMethodID: &pmID,
			CustomerID:      custID,
			Payload: intents.ReconcileApplyPayload{
				Kind:            intents.ReconcileKindAdoptPaymentMethod,
				SubjectKey:      subjectKey,
				StateDigest:     digest,
				Reason:          reason,
				PaymentMethodID: &pmID,
				CustomerID:      custID,
				Adopt:           raw,
			},
			IdempotencyKey: intents.ReconcileApplyKey(intents.ReconcileKindAdoptPaymentMethod, subjectKey, digest),
			NextAttemptAt:  now,
			Origin:         intents.OriginSystem,
			OriginReason:   reason,
		})
		return err
	}
	return nil
}
