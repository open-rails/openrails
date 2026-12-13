package disputes

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/controls"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/destructive"
	"github.com/open-rails/openrails/internal/incidents"
	"github.com/open-rails/openrails/internal/intents"
	"github.com/open-rails/openrails/internal/jobargs"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/modules/entitlements"
	"github.com/open-rails/openrails/internal/modules/merchantconfig"
	"github.com/open-rails/openrails/internal/modules/payments"
	"github.com/open-rails/openrails/internal/modules/subscriptions"
)

// ProtectionWaiting is the disputes subject of payment protection held by a
// gate: told once, it resolves when all waiting steps finish.
const ProtectionWaiting = "responses"

// waitError leaves a protection step pending until the condition holding it changes.
type waitError struct{ Reason string }

func (e *waitError) Error() string { return "payment protection is waiting: " + e.Reason }

// gates describe which protection steps require merchant destructive arming.
// Every step requires full write posture and shared destructive admission.
type gates struct {
	destructive bool
	pulled      bool
}

// ApplyProtection applies chargeback protection or the fraud-warning policy
// to the case. A held step raises the merchant's waiting finding and ends the
// job.
func (s *Service) ApplyProtection(ctx context.Context, args jobargs.DisputeResponseArgs) error {
	mid, err := merchant.Require(ctx)
	if err != nil {
		return err
	}
	c, err := s.DB.Gen(ctx).GetDispute(ctx, gen.GetDisputeParams{MerchantID: mid.UUID(), ID: args.ID})
	if err != nil {
		return fmt.Errorf("load dispute: %w", err)
	}
	if c.Kind == string(billing.DisputeFraudWarning) {
		err = s.applyFraudWarningPolicy(ctx, c)
	} else {
		err = s.protectChargeback(ctx, c)
	}
	var wait *waitError
	if errors.As(err, &wait) {
		if serr := s.stageHeldProtection(ctx, c); serr != nil {
			return serr
		}
		return s.raiseWaiting(ctx, wait.Reason)
	}
	if err != nil {
		return err
	}
	return s.resolveWaiting(ctx)
}

// stageHeldProtection stages concrete provider_cancel (and under non-limited
// posture, fraud-warning refund) actions into billing.actions while payment
// protection is held by controls, without mutating subscriptions or payments
// under ReadOnly / Limited / BookArmed=false.
func (s *Service) stageHeldProtection(ctx context.Context, dispute gen.BillingDispute) error {
	if dispute.PaymentID == nil {
		return nil
	}
	payment, err := payments.NewPaymentService(s.DB, s.Clock).GetByID(ctx, *dispute.PaymentID)
	if err != nil {
		if db.IsNotFound(err) {
			return nil
		}
		return fmt.Errorf("load payment for held dispute protection: %w", err)
	}
	now := s.now()
	limited := (controls.View{DB: s.DB}).Posture(ctx, dispute.MerchantID).Limited()
	if dispute.Kind == string(billing.DisputeFraudWarning) {
		if !limited && dispute.EndedAt == nil && dispute.Response != nil && billing.DisputeResponse(*dispute.Response) == billing.DisputeResponsePending {
			refunds, rerr := merchantconfig.FraudWarningRefunds(ctx, s.DB)
			if rerr != nil {
				return fmt.Errorf("read fraud warning refund setting: %w", rerr)
			}
			if refunds {
				disputed, derr := s.DB.Gen(ctx).PaymentDisputeDecides(ctx, gen.PaymentDisputeDecidesParams{MerchantID: dispute.MerchantID, PaymentID: *dispute.PaymentID})
				if derr != nil {
					return fmt.Errorf("check payment dispute status: %w", derr)
				}
				if !disputed {
					if txErr := s.DB.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
						_, qerr := intents.QueueFraudWarningRefund(ctx, s.DB.NewWithPgxTx(tx), payment, s.Clock)
						return qerr
					}); txErr != nil {
						return fmt.Errorf("stage fraud warning refund: %w", txErr)
					}
				}
			}
		}
		cause := fmt.Sprintf("FRAUD WARNING %s: %s", dispute.ProviderRef, models.DerefStr(dispute.ProviderReason))
		return s.stageProviderCancels(ctx, dispute, payment, cause, "", now)
	}
	if dispute.Kind == string(billing.DisputeChargeback) && dispute.Status != string(billing.DisputeWon) {
		cause := fmt.Sprintf("CHARGEBACK %s on the card", billing.DisputeID(dispute.ID))
		cb := ""
		if dispute.ObservedVia != "pull" {
			cb = billing.DisputeID(dispute.ID).String()
		}
		return s.stageProviderCancels(ctx, dispute, payment, cause, cb, now)
	}
	return nil
}

func (s *Service) stageProviderCancels(ctx context.Context, dispute gen.BillingDispute, payment *gen.BillingPayment, cause, chargeback string, now time.Time) error {
	if payment == nil {
		return nil
	}
	stops := intents.NewProviderCancelScheduler(s.DB, intents.OriginProvider, cause).ForDispute(dispute.ID)
	if chargeback != "" {
		stops = stops.ForChargeback(chargeback)
	}
	own, err := ChargeSubscriptions(ctx, s.DB, payment)
	if err != nil {
		return fmt.Errorf("list charge subscriptions for held cancel staging: %w", err)
	}
	for _, id := range own {
		sub, serr := subscriptions.NewSubscriptionRepo(s.DB).GetByID(ctx, id)
		if serr != nil {
			if db.IsNotFound(serr) {
				continue
			}
			return fmt.Errorf("load subscription %s for held cancel staging: %w", id, serr)
		}
		if dispute.Kind == string(billing.DisputeChargeback) && (sub.Rail != models.RailNMI || sub.CollectionPolicy != models.CollectionPolicyNMISchedule) {
			continue
		}
		if _, ok := intents.ProviderCancelType(sub); ok {
			absent, aerr := s.providerScheduleStopped(ctx, sub)
			if aerr != nil {
				return fmt.Errorf("check provider schedule for subscription %s: %w", sub.ID, aerr)
			}
			if absent {
				continue
			}
			if sub.Rail == models.RailNMI {
				queued, qerr := intents.NMIDeleteQueued(ctx, s.DB, sub)
				if qerr != nil {
					return fmt.Errorf("check NMI delete for subscription %s: %w", sub.ID, qerr)
				}
				if queued {
					continue
				}
			}
			if err := stops.StageProviderCancel(ctx, sub, now); err != nil {
				return fmt.Errorf("stage provider cancel for subscription %s: %w", sub.ID, err)
			}
		}
	}
	others, err := providerBilledOnCard(ctx, s.DB, payment)
	if err != nil {
		return fmt.Errorf("list card subscriptions for held cancel staging: %w", err)
	}
	// Other subscriptions on the card are merchant-canceled at period end
	// (revoke=false), so Stripe cancels for them are reversible.
	otherStops := intents.NewProviderCancelScheduler(s.DB, intents.OriginSystem, cause).ForDispute(dispute.ID).Reversible(true)
	for _, id := range others {
		sub, serr := subscriptions.NewSubscriptionRepo(s.DB).GetByID(ctx, id)
		if serr != nil {
			if db.IsNotFound(serr) {
				continue
			}
			return fmt.Errorf("load card subscription %s for held cancel staging: %w", id, serr)
		}
		if _, ok := intents.ProviderCancelType(sub); ok {
			absent, aerr := s.providerScheduleStopped(ctx, sub)
			if aerr != nil {
				return fmt.Errorf("check provider schedule for card subscription %s: %w", sub.ID, aerr)
			}
			if absent {
				continue
			}
			if err := otherStops.StageProviderCancel(ctx, sub, now); err != nil {
				return fmt.Errorf("stage provider cancel for card subscription %s: %w", sub.ID, err)
			}
		}
	}
	return nil
}

func (s *Service) providerScheduleStopped(ctx context.Context, sub *models.Subscription) (bool, error) {
	if sub == nil || sub.PspID == uuid.Nil || sub.RailSubscriptionID == "" {
		return false, nil
	}
	ps, err := s.DB.Gen(ctx).GetProviderSchedule(ctx, gen.GetProviderScheduleParams{
		MerchantID:         sub.MerchantID,
		PspID:              sub.PspID,
		Rail:               string(sub.Rail),
		RailSubscriptionID: sub.RailSubscriptionID,
	})
	if err != nil {
		if db.IsNotFound(err) {
			return false, nil
		}
		return false, err
	}
	return ps.Status == "absent" || ps.Status == "canceled", nil
}

// applyFraudWarningPolicy follows the merchant setting for a fraud warning.
// Refunding, ending funded access and blocking the card are protective steps.
// Canceling other provider-billed subscriptions on the card requires arming.
func (s *Service) applyFraudWarningPolicy(ctx context.Context, warning gen.BillingDispute) error {
	mid, err := merchant.Require(ctx)
	if err != nil {
		return err
	}
	if !waitingWarning(warning) {
		return nil
	}
	id := warning.ID
	payment, err := payments.NewPaymentService(s.DB, s.Clock).GetByID(ctx, *warning.PaymentID)
	if err != nil {
		return fmt.Errorf("load the reported charge: %w", err)
	}
	cause := fmt.Sprintf("FRAUD WARNING %s: %s", warning.ProviderRef, models.DerefStr(warning.ProviderReason))
	if warning.EndedAt == nil {
		if billing.DisputeResponse(*warning.Response) == billing.DisputeResponsePending {
			refunds, err := merchantconfig.FraudWarningRefunds(ctx, s.DB)
			if err != nil {
				return err
			}
			if !refunds {
				_, err := s.DB.Gen(ctx).DecideFraudWarning(ctx, gen.DecideFraudWarningParams{MerchantID: mid.UUID(), ID: id, Response: string(billing.DisputeResponseRecorded), Now: s.now()})
				return err
			}
		}
		step := s.command(mid.UUID(), destructive.Refund, billing.PaymentID(payment.ID).String(), "fraud_warning:"+id.String())
		err := s.admitted(ctx, step, gates{}, func(ctx context.Context, d *db.DB) error {
			q := d.Gen(ctx)
			locked, err := q.LockDispute(ctx, gen.LockDisputeParams{MerchantID: mid.UUID(), ID: id})
			if err != nil {
				return fmt.Errorf("lock fraud warning: %w", err)
			}
			if !waitingWarning(locked) || !*locked.Actionable || locked.EndedAt != nil {
				return nil
			}
			if billing.DisputeResponse(*locked.Response) == billing.DisputeResponsePending {
				disputed, err := q.PaymentDisputeDecides(ctx, gen.PaymentDisputeDecidesParams{MerchantID: mid.UUID(), PaymentID: *locked.PaymentID})
				if err != nil {
					return fmt.Errorf("check the charge's disputes: %w", err)
				}
				decision := gen.DecideFraudWarningParams{MerchantID: mid.UUID(), ID: id, Response: string(billing.DisputeResponseDisputed), Now: s.now()}
				if !disputed {
					reservation, err := intents.QueueFraudWarningRefund(ctx, d, payment, s.Clock)
					if err != nil {
						return err
					}
					decision.Response = string(billing.DisputeResponseNothingToRefund)
					if reservation != nil {
						decision.Response, decision.ReversalPaymentID = string(billing.DisputeResponseRefunded), reservation
					}
				}
				if _, err := q.DecideFraudWarning(ctx, decision); err != nil {
					return fmt.Errorf("decide fraud warning: %w", err)
				}
				if disputed {
					return nil
				}
			}
			own, err := ChargeSubscriptions(ctx, d, payment)
			if err != nil {
				return err
			}
			for _, sub := range own {
				if err := endSubscription(ctx, d, s.Lifecycle, sub, models.EndReasonMerchant, true, cause, intents.NewProviderCancelScheduler(d, intents.OriginProvider, cause)); err != nil {
					return err
				}
			}
			if payment.SubscriptionID == nil {
				if err := entitlements.NewEntitlementService(d, s.Clock).EndActiveByPayment(ctx, payment.ID, models.AccessRevokeFraud); err != nil {
					return fmt.Errorf("end the charge's access: %w", err)
				}
			}
			if err := s.BlockCard(ctx, d, payment, nil); err != nil {
				return err
			}
			if err := q.MarkFraudWarningEnded(ctx, gen.MarkFraudWarningEndedParams{MerchantID: mid.UUID(), ID: id, EndedAt: s.now()}); err != nil {
				return err
			}
			return s.finishProtectionIfAlone(ctx, d, payment, func() error {
				return q.MarkDisputeResponded(ctx, gen.MarkDisputeRespondedParams{MerchantID: mid.UUID(), ID: id, RespondedAt: s.now()})
			})
		})
		if err != nil {
			return err
		}
		if warning, err = s.DB.Gen(ctx).GetDispute(ctx, gen.GetDisputeParams{MerchantID: mid.UUID(), ID: id}); err != nil || !waitingWarning(warning) {
			return err
		}
	}
	step := s.command(mid.UUID(), destructive.CancelSubscription, billing.PaymentID(payment.ID).String(), "fraud_warning:"+id.String()+":cancel")
	return s.admitted(ctx, step, gates{destructive: true}, func(ctx context.Context, d *db.DB) error {
		return s.cancelOthers(ctx, d, payment, cause, func() error {
			return d.Gen(ctx).MarkDisputeResponded(ctx, gen.MarkDisputeRespondedParams{MerchantID: mid.UUID(), ID: id, RespondedAt: s.now()})
		})
	})
}

// protectChargeback blocks the charged-back card and stops the NMI schedule
// the charge paid for, then cancels the other subscriptions a provider bills
// on the card. The cancellations require arming; the first step requires it
// only for a case a pull found.
func (s *Service) protectChargeback(ctx context.Context, dispute gen.BillingDispute) error {
	mid, err := merchant.Require(ctx)
	if err != nil {
		return err
	}
	q := s.DB.Gen(ctx)
	id := dispute.ID
	if dispute.RespondedAt != nil {
		return nil
	}
	done := func(ctx context.Context, d *db.DB) error {
		return d.Gen(ctx).MarkDisputeResponded(ctx, gen.MarkDisputeRespondedParams{MerchantID: mid.UUID(), ID: id, RespondedAt: s.now()})
	}
	if dispute.Kind != string(billing.DisputeChargeback) || dispute.Status == string(billing.DisputeWon) {
		return done(ctx, s.DB)
	}
	if dispute.PaymentID == nil {
		return q.MarkUnmatchedDisputeResponded(ctx, gen.MarkUnmatchedDisputeRespondedParams{MerchantID: mid.UUID(), ID: id, RespondedAt: s.now()})
	}
	payment, err := payments.NewPaymentService(s.DB, s.Clock).GetByID(ctx, *dispute.PaymentID)
	if err != nil {
		return fmt.Errorf("load the disputed charge: %w", err)
	}
	g := gates{pulled: dispute.ObservedVia == "pull"}
	block := s.command(mid.UUID(), destructive.BlockPaymentMethod, billing.DisputeID(id).String(), "dispute:"+id.String()+":block")
	if err := s.admitted(ctx, block, g, func(ctx context.Context, d *db.DB) error {
		if err := s.BlockCard(ctx, d, payment, &dispute); err != nil {
			return err
		}
		if err := stopCharged(ctx, d, s.Lifecycle, payment, billing.DisputeID(id), !g.pulled); err != nil {
			return err
		}
		return s.finishProtectionIfAlone(ctx, d, payment, func() error { return done(ctx, d) })
	}); err != nil {
		return err
	}
	if dispute, err = q.GetDispute(ctx, gen.GetDisputeParams{MerchantID: mid.UUID(), ID: id}); err != nil || dispute.RespondedAt != nil {
		return err
	}
	g.destructive = true
	cause := fmt.Sprintf("CHARGEBACK %s on the card", billing.DisputeID(id))
	cancel := s.command(mid.UUID(), destructive.CancelSubscription, billing.DisputeID(id).String(), "dispute:"+id.String()+":cancel")
	return s.admitted(ctx, cancel, g, func(ctx context.Context, d *db.DB) error {
		return s.cancelOthers(ctx, d, payment, cause, func() error { return done(ctx, d) })
	})
}

// finishProtectionIfAlone completes protection when no other provider-billed
// subscription on the card needs cancellation.
func (s *Service) finishProtectionIfAlone(ctx context.Context, d *db.DB, payment *gen.BillingPayment, finish func() error) error {
	others, err := providerBilledOnCard(ctx, d, payment)
	if err != nil || len(others) > 0 {
		return err
	}
	return finish()
}

// cancelOthers stops the other provider-billed subscriptions on the charge's
// card from renewing. Their own payments stand, so each is a merchant cancel
// that keeps its paid period; cause names the case. A chargeback cancel would
// end their access now.
func (s *Service) cancelOthers(ctx context.Context, d *db.DB, payment *gen.BillingPayment, cause string, finish func() error) error {
	others, err := providerBilledOnCard(ctx, d, payment)
	if err != nil {
		return err
	}
	for _, sub := range others {
		if err := endSubscription(ctx, d, s.Lifecycle, sub, models.EndReasonMerchant, false, cause, intents.NewProviderCancelScheduler(d, intents.OriginProvider, cause)); err != nil {
			return err
		}
	}
	return finish()
}

// command is one protection step, keyed and digested on its subject and
// step alone, so a retry after the world changed admits the same command.
func (s *Service) command(mid uuid.UUID, kind destructive.Kind, target, key string) destructive.Command {
	return destructive.Command{MerchantID: mid, Kind: kind, Target: target, Key: key, Digest: destructive.Digest([]string{key}), Units: 1}
}

// admitted runs effect in one transaction with the command's outcome once
// its gates admit it; otherwise it returns a waitError. An effect that rolled
// back changed nothing and releases its unit.
func (s *Service) admitted(ctx context.Context, command destructive.Command, g gates, effect func(context.Context, *db.DB) error) error {
	if s.Admissions == nil || s.Postures == nil || s.Lifecycle == nil {
		return &waitError{Reason: "payment protection is not wired"}
	}
	// A protective step runs whatever the merchant's arming; a destructive
	// one, or one for a case a pull found, waits for it.
	if g.destructive || g.pulled {
		if v := destructive.New(s.DB).Check(ctx, command.MerchantID); !v.Allowed {
			if g.pulled {
				return &waitError{Reason: "a case a pull found waits for the merchant's destructive actions to be armed"}
			}
			return &waitError{Reason: "the merchant's destructive actions are not armed: canceling the customer's other subscriptions on the card waits for them"}
		}
	}
	posture, err := s.Postures.Read(ctx, command.MerchantID)
	if err != nil {
		return err
	}
	if posture.Limited() {
		return &waitError{Reason: posture.Reason}
	}
	action, err := s.Admissions.AdmitAutonomous(ctx, command, destructive.PaymentProtectionSource)
	var held *destructive.HeldError
	if errors.As(err, &held) {
		return &waitError{Reason: "held by incident " + billing.IncidentID(held.Trip.Incident).String()}
	}
	if err != nil {
		return fmt.Errorf("admit payment protection: %w", err)
	}
	if action.State != destructive.StateSucceeded {
		if action, err = s.Admissions.Start(ctx, command.MerchantID, action.ID); err != nil {
			if errors.As(err, &held) {
				return &waitError{Reason: "held by incident " + billing.IncidentID(held.Trip.Incident).String()}
			}
			return fmt.Errorf("start payment protection: %w", err)
		}
	}
	err = s.DB.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		if err := effect(ctx, s.DB.NewWithPgxTx(tx)); err != nil {
			return err
		}
		if action.State == destructive.StateSucceeded {
			return nil
		}
		return s.Admissions.FinishTx(ctx, tx, command.MerchantID, action.ID, destructive.OutcomeSucceeded, command.Target)
	})
	if err == nil || action.State == destructive.StateSucceeded {
		return err
	}
	finish, cancel := db.DetachedWriteContext(ctx, 10*time.Second)
	defer cancel()
	return errors.Join(err, s.Admissions.Finish(finish, command.MerchantID, action.ID, destructive.OutcomeNoEffect, ""))
}

// raiseWaiting records the merchant's held protection steps and alerts once.
func (s *Service) raiseWaiting(ctx context.Context, reason string) error {
	evidence, _ := json.Marshal(map[string]any{"reason": reason})
	err := incidents.RaiseOn(ctx, s.DB, incidents.Incident{Type: incidents.DisputesReview, Subject: ProtectionWaiting, Evidence: evidence,
		Action: "Payment protection is waiting: " + reason + ". Pending steps run when this condition changes."})
	if err != nil {
		return fmt.Errorf("record waiting payment protection: %w", err)
	}
	return nil
}

// resolveWaiting clears the finding once all held protection steps finish.
func (s *Service) resolveWaiting(ctx context.Context) error {
	mid, err := merchant.Require(ctx)
	if err != nil {
		return err
	}
	waiting, err := s.DB.Gen(ctx).MerchantHasWaitingDisputeResponses(ctx, mid.UUID())
	if err != nil || waiting {
		return err
	}
	_, err = incidents.Resolve(ctx, s.DB.Gen(ctx), mid.UUID(), incidents.DisputesReview, nil, ProtectionWaiting)
	return err
}
