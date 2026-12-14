package nmi

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"strconv"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jonboulle/clockwork"
	"github.com/open-rails/openrails/internal/controls"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/decline"
	"github.com/open-rails/openrails/internal/failpoint"
	nmiint "github.com/open-rails/openrails/internal/integrations/nmi"
	"github.com/open-rails/openrails/internal/intents"
	"github.com/open-rails/openrails/internal/modules/collection"
	"github.com/open-rails/openrails/internal/modules/payments"
	"github.com/open-rails/openrails/internal/modules/payments/charge"
	"github.com/open-rails/openrails/internal/modules/subscriptions"
	"github.com/open-rails/openrails/internal/shared/timeutil"
	"github.com/open-rails/openrails/internal/subscriptionlog"
)

const confirmationAnswer = "confirmation_answer"

var errConfirmationChanged = errors.New("same-card confirmation is no longer applicable")

type NMIRecurringConfirmationHandler struct {
	DB       *db.DB
	Resolver NMIClientResolver
	Clock    clockwork.Clock
}

func NewNMIRecurringConfirmationHandler(d *db.DB, resolver NMIClientResolver, clock clockwork.Clock) *NMIRecurringConfirmationHandler {
	return &NMIRecurringConfirmationHandler{d, resolver, timeutil.FirstClock(clock)}
}
func (h *NMIRecurringConfirmationHandler) Type() string { return intents.TypeNMIRecurringConfirmation }
func (h *NMIRecurringConfirmationHandler) Backoff(n int32) time.Duration {
	return intents.DefaultBackoff.Delay(n)
}
func (h *NMIRecurringConfirmationHandler) PrunePolicy() (bool, bool)    { return true, true }
func (h *NMIRecurringConfirmationHandler) CommitsTerminalOutcome() bool { return true }
func (h *NMIRecurringConfirmationHandler) CheckRelevance(context.Context, gen.BillingAction) (intents.Relevance, error) {
	// A submitted verification still needs its answer after a local card change.
	return intents.StillRelevant(), nil
}

func (h *NMIRecurringConfirmationHandler) client(ctx context.Context, in gen.BillingAction) (*nmiint.NMIClient, error) {
	client, ok, err := resolveIntentClient(ctx, h.Resolver, in)
	if err != nil {
		return nil, err
	}
	if !ok || client == nil {
		return nil, errors.New("NMI account is unavailable")
	}
	mid, psp := client.AccountIdentity()
	if mid != in.MerchantID || in.PspID == nil || psp != *in.PspID {
		return nil, errors.New("confirmation account does not match operation")
	}
	return client, nil
}

func (h *NMIRecurringConfirmationHandler) Execute(ctx context.Context, in gen.BillingAction) intents.Outcome {
	ctx = intents.PinIntentAddress(ctx, in)
	p, err := intents.DecodeConfirmation(in)
	if err != nil {
		return intents.Parked(err.Error())
	}
	if intents.EvidenceString(in, intents.ConfirmationSubmittedKey) != "" {
		return h.Verify(ctx, in)
	}
	if blocked, reason := intents.GateExecution(ctx, controls.View{DB: h.DB}, in.MerchantID, intents.ActingOrigin(in)); blocked {
		return intents.Parked(reason)
	}
	client, err := h.client(ctx, in)
	if err != nil {
		return intents.ParkedOn(err.Error(), err)
	}
	if client.ReadOnly {
		return intents.Parked("NMI client is read-only")
	}
	first := false
	var refused *intents.Outcome
	err = h.DB.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		d := h.DB.NewWithPgxTx(tx)
		sub, err := subscriptions.NewSubscriptionRepo(d).GetByIDForUpdate(ctx, p.SubscriptionID)
		if err != nil {
			return err
		}
		stored, err := intents.NewStore(d).Get(ctx, in.ID)
		if err != nil {
			return err
		}
		// A previous executor may have fenced after this runner read the row.
		if intents.EvidenceString(stored, intents.ConfirmationSubmittedKey) != "" {
			return nil
		}
		if err := intents.NewStore(h.DB).RequireClaim(ctx, in.ID); err != nil {
			return err
		}
		current, eligible, err := intents.ConfirmationSnapshot(ctx, d, sub)
		if err != nil {
			return err
		}
		if !eligible || !reflect.DeepEqual(current, p.ConfirmationTerms) {
			out := intents.TerminalWithEvidence(errConfirmationChanged.Error(), map[string]any{"not_executed": true})
			refused = &out
			return intents.NewStore(d).MarkFailedTerminal(ctx, in, out.Reason, out.Evidence)
		}
		if err := subscriptions.RefuseOwnedRebillTerms(ctx, d, sub); err != nil {
			return err
		}
		first, err = intents.NewStore(d).RecordProgressIfAbsent(ctx, in.ID, intents.ConfirmationSubmittedKey, h.Clock.Now().Format(time.RFC3339Nano))
		return err
	})
	if err != nil {
		return intents.Parked(err.Error())
	}
	if refused != nil {
		return *refused
	}
	if !first {
		return h.Verify(ctx, in)
	}
	if err := intents.NewStore(h.DB).RequireClaim(ctx, in.ID); err != nil {
		return intents.Ambiguous(err.Error())
	}
	ref, err := client.VerifyStoredCredential(ctx, p.Instrument.RailCustomerRef, p.Instrument.RailMethodRef, p.OrderReference, true)
	answer := nmiint.VerificationEvidence{TransactionID: ref, ResponseCode: 100}
	if err != nil {
		var refusal *nmiint.CustomerVaultError
		if !errors.As(err, &refusal) || refusal.ResponseCode < 200 || refusal.ResponseCode >= 300 {
			return intents.Ambiguous("confirmation sent; awaiting provider verification")
		}
		answer = nmiint.VerificationEvidence{TransactionID: refusal.TransactionID, ResponseCode: refusal.ResponseCode}
	}
	return h.retainAndComplete(ctx, in, answer)
}

func (h *NMIRecurringConfirmationHandler) Verify(ctx context.Context, in gen.BillingAction) intents.Outcome {
	ctx = intents.PinIntentAddress(ctx, in)
	current, err := intents.NewStore(h.DB).Get(ctx, in.ID)
	if err != nil {
		return intents.Ambiguous(err.Error())
	}
	p, err := intents.DecodeConfirmation(current)
	if err != nil {
		return intents.Ambiguous(err.Error())
	}
	var evidence struct {
		Answer *nmiint.VerificationEvidence `json:"confirmation_answer"`
	}
	if err := json.Unmarshal(current.ResultEvidence, &evidence); err != nil && len(current.ResultEvidence) > 0 {
		return intents.Ambiguous(err.Error())
	}
	if evidence.Answer != nil {
		return h.complete(ctx, current, p, *evidence.Answer)
	}
	if intents.EvidenceString(current, intents.ConfirmationSubmittedKey) == "" {
		return intents.Retryable("confirmation awaits gated execution")
	}
	client, err := h.client(ctx, current)
	if err != nil {
		return intents.Ambiguous(err.Error())
	}
	answer, err := client.ReadVerificationEvidence(ctx, p.OrderReference, p.Instrument.RailCustomerRef)
	if err != nil {
		return intents.Ambiguous(err.Error())
	}
	if answer.ResponseCode == 0 {
		return intents.Ambiguous("submitted confirmation has no conclusive result; no automatic resend")
	}
	return h.retainAndComplete(ctx, current, answer)
}

func (h *NMIRecurringConfirmationHandler) retainAndComplete(ctx context.Context, in gen.BillingAction, answer nmiint.VerificationEvidence) intents.Outcome {
	ctx, cancel := intents.LedgerWriteContext(ctx)
	defer cancel()
	if _, err := intents.NewStore(h.DB).RecordProgressIfAbsent(ctx, in.ID, confirmationAnswer, answer); err != nil {
		return intents.Ambiguous("retain confirmation result: " + err.Error())
	}
	// Reload the first retained answer, including when a previous executor won.
	return h.Verify(ctx, in)
}

func (h *NMIRecurringConfirmationHandler) complete(ctx context.Context, in gen.BillingAction, p intents.RecurringConfirmation, answer nmiint.VerificationEvidence) intents.Outcome {
	if err := hitFailpoint(ctx, in, failpoint.BeforeComplete); err != nil {
		return intents.Ambiguous(err.Error())
	}
	approved := answer.ResponseCode == 100 && answer.TransactionID != ""
	if !approved && (answer.ResponseCode < 200 || answer.ResponseCode >= 300) {
		return intents.Ambiguous("retained confirmation has no conclusive answer")
	}
	ctx, cancel := intents.LedgerWriteContext(ctx)
	defer cancel()
	out := intents.Succeeded(map[string]any{"transaction_id": answer.TransactionID, "response_code": answer.ResponseCode, confirmationAnswer: answer, intents.ConfirmationSubmittedKey: intents.EvidenceString(in, intents.ConfirmationSubmittedKey)})
	err := h.DB.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		d := h.DB.NewWithPgxTx(tx)
		if _, err := d.Gen(ctx).LockCustomerForSpend(ctx, gen.LockCustomerForSpendParams{MerchantID: in.MerchantID, ID: p.CustomerID}); err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
		repo := subscriptions.NewSubscriptionRepo(d)
		sub, err := repo.GetByIDForUpdate(ctx, p.SubscriptionID)
		if err != nil {
			return err
		}
		stored, err := intents.NewStore(d).Get(ctx, in.ID)
		if err != nil {
			return err
		}
		if stored.Status == intents.StatusSucceeded {
			return nil
		}
		if stored.Status == intents.StatusFailedTerminal {
			out = intents.TerminalWithEvidence("confirmation refused", out.Evidence)
			return nil
		}
		now := h.Clock.Now()
		if err := payments.RecordAttempt(ctx, d.Gen(ctx), payments.Attempt{
			MerchantID: in.MerchantID, CustomerID: p.CustomerID, PSPID: p.Instrument.PSPID, Rail: p.Rail,
			Kind: payments.AttemptKindVerify, Owner: payments.OwnerNMISchedule, Approved: approved,
			Answer: decline.Evidence{Code: strconv.Itoa(answer.ResponseCode)}, TransactionID: answer.TransactionID,
			SubscriptionID: &p.SubscriptionID, PaymentMethodID: &p.PaymentMethodID, ActionID: &in.ID,
			Step: "verify", At: now, TokenType: charge.TokenTypePSPToken,
		}); err != nil {
			return err
		}
		current, eligible, err := intents.ConfirmationSnapshot(ctx, d, sub)
		if err != nil {
			return err
		}
		if !approved || !eligible || !reflect.DeepEqual(current, p.ConfirmationTerms) {
			reason := "card verification declined"
			if approved {
				reason = errConfirmationChanged.Error()
			}
			out = intents.TerminalWithEvidence(reason, out.Evidence)
			return intents.NewStore(d).MarkFailedTerminal(ctx, in, reason, out.Evidence)
		}
		if err := subscriptions.RefuseOwnedRebillTerms(ctx, d, sub); err != nil {
			return err
		}
		_, err = payments.ReplaceMandate(ctx, d.Gen(ctx), payments.MandateAgreement{MerchantID: in.MerchantID, CustomerID: p.CustomerID, PaymentMethodID: p.PaymentMethodID, PSPID: p.Instrument.PSPID, Rail: p.Rail, Kind: charge.AgreementRecurring, SubscriptionID: &sub.ID, Lineage: &charge.Mandate{InitialTransactionID: answer.TransactionID}, AcceptedAt: p.AcceptedAt}, now)
		if err != nil {
			return err
		}
		beforeVersion := sub.RowVersion
		fromDunning := sub.LoadedDunningState()
		// The restored agreement ends the wait for a card: retried now.
		// Save the case before projection so subscriptionlog derives the new
		// dunning_state directly from billing.invoices.
		if c, ok, err := subscriptions.LockCase(ctx, d, sub); err != nil {
			return err
		} else if ok {
			if fromDunning == "" {
				fromDunning = collection.DeriveDunningState(sub.Status, sub.CollectionPolicy, c, true)
			}
			c.Wait, c.EndsAt, c.NextAttemptAt = collection.WaitNone, nil, &now
			if err := subscriptions.SaveCase(ctx, d, sub.MerchantID, c, now); err != nil {
				return err
			}
		}
		q := d.Gen(ctx)
		if err := subscriptionlog.AppendFact(ctx, q, subscriptionlog.FactParams{
			MerchantID:      in.MerchantID,
			SubscriptionID:  sub.ID,
			FactType:        subscriptionlog.FactPaymentMethodUpdated,
			EffectiveAt:     now.UTC(),
			ObservedAt:      now.UTC(),
			DedupeKey:       "recurring_confirmation_pm:" + in.ID.String(),
			Source:          "action",
			ActionID:        &in.ID,
			PaymentMethodID: &p.PaymentMethodID,
			Payload: map[string]any{
				"payment_method_id": p.PaymentMethodID,
				"replaced":          false,
			},
		}); err != nil {
			return err
		}
		if err := subscriptionlog.AppendFact(ctx, q, subscriptionlog.FactParams{
			MerchantID:      in.MerchantID,
			SubscriptionID:  sub.ID,
			FactType:        subscriptionlog.FactRecurringAgreementRestored,
			EffectiveAt:     now.UTC(),
			ObservedAt:      now.UTC(),
			DedupeKey:       "recurring_confirmation:" + in.ID.String(),
			Source:          "action",
			ActionID:        &in.ID,
			PaymentMethodID: &p.PaymentMethodID,
			Payload: map[string]any{
				"payment_method_id": p.PaymentMethodID,
				"transaction_id":    answer.TransactionID,
			},
		}); err != nil {
			return err
		}
		by := subscriptionlog.By(ctx, "recurring_agreement_restored")
		by.FromDunningState = string(fromDunning)
		if _, err := subscriptions.ReprojectEngine(ctx, d, sub, now, by); err != nil {
			return err
		}
		if sub.RowVersion == beforeVersion && sub.Status == models.StatusPastDue {
			var toDunning models.DunningState
			if sub.DunningState != nil {
				toDunning = *sub.DunningState
			}
			if fromDunning != toDunning {
				if err := subscriptions.RecordCasePhaseChange(ctx, d, sub, fromDunning, toDunning, now, by); err != nil {
					return err
				}
			}
		}
		return intents.NewStore(d).MarkSucceeded(ctx, in, now, out.Evidence)
	})
	if err != nil {
		return intents.Ambiguous("confirmation retained; local completion pending: " + err.Error())
	}
	return out
}
