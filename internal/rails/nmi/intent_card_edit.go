package nmi

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jonboulle/clockwork"

	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	nmiint "github.com/open-rails/openrails/internal/integrations/nmi"
	"github.com/open-rails/openrails/internal/intents"
	"github.com/open-rails/openrails/internal/modules/subscriptions"
)

type CardEditHandler struct {
	DB        *db.DB
	Resolver  NMIClientResolver
	Lifecycle *subscriptions.SubscriptionLifecycleService
	Clock     clockwork.Clock
}

func (*CardEditHandler) Type() string                 { return intents.TypeNMICardEdit }
func (*CardEditHandler) CommitsTerminalOutcome() bool { return true }
func (*CardEditHandler) PruneTerminalPayload() bool   { return true }
func (*CardEditHandler) Backoff(attempts int32) time.Duration {
	return intents.DefaultBackoff.Delay(attempts)
}

func (h *CardEditHandler) CheckRelevance(ctx context.Context, in gen.BillingAction) (intents.Relevance, error) {
	var p intents.NMICardEditPayload
	if err := json.Unmarshal(in.Payload, &p); err != nil {
		return intents.StillRelevant(), nil
	}
	method, err := h.DB.Gen(ctx).GetPaymentMethodByID(ctx, gen.GetPaymentMethodByIDParams{MerchantID: in.MerchantID, ID: *in.PaymentMethodID})
	if db.IsNotFound(err) || err == nil && !p.Matches(method, *in.CustomerID, *in.PspID) {
		return intents.SupersededBy(intents.ErrCardEditTargetChanged.Error()), nil
	}
	return intents.StillRelevant(), err
}

func (h *CardEditHandler) Execute(ctx context.Context, in gen.BillingAction) intents.Outcome {
	var p intents.NMICardEditPayload
	if err := json.Unmarshal(in.Payload, &p); err != nil {
		return h.refuse(ctx, in, "invalid accepted card edit")
	}
	client, armed, err := h.Resolver.ResolveNMIClient(ctx, in.MerchantID, in.PspID)
	if err != nil || !armed {
		return intents.ParkedOn("NMI card edit credentials are unavailable", err)
	}
	update := cardVaultUpdate(p.Vault, p.BillingID, p.Edit)
	customer, found, err := client.GetCustomer(ctx, p.Vault)
	if err != nil {
		if classifyNMIWriteError(err, nmiWriteCredentialsRejected) == nmiWriteCredentialsRejected {
			return nmiAuthDenialOutcome(in, "NMI card edit read", err)
		}
		return intents.Retryable("NMI card could not be read before the edit")
	}
	if !found {
		return h.refuse(ctx, in, "NMI card is no longer in its vault")
	}
	// A matching read can settle a lost reply only if the edit had a
	// change to make. Complete an already-matching edit without sending it.
	if cardVaultEditObserved(customer, update) {
		return h.complete(ctx, in, p)
	}
	store := intents.NewStore(h.DB)
	if err := store.RequireClaim(ctx, in.ID); err != nil {
		return intents.Retryable(err.Error())
	}
	started, err := store.RecordProgressIfAbsent(ctx, in.ID, intents.NMICardEditSent, true)
	if err != nil || !started {
		return intents.Ambiguous("NMI card edit submission needs verification")
	}
	if err := client.UpdateCustomerVault(ctx, update); err != nil {
		refuse := func(error) intents.Outcome { return h.refuse(ctx, in, "NMI refused the card edit") }
		return ClassifyWriteOutcome(in, err, nmiWriteOutcomeConfig{
			Policy: nmiDestructiveWriteErrors | nmiWriteNotFound | nmiWriteRefused,
			Action: "NMI card edit",
			OnCredentialsRejected: func(werr error) intents.Outcome {
				if err := store.TakeBackProgress(ctx, in, intents.NMICardEditSent); err != nil {
					return intents.Ambiguous("NMI card edit refusal could not be recorded")
				}
				return nmiAuthDenialOutcome(in, "NMI card edit", werr)
			},
			OnReadOnly:      refuse,
			OnDisarmed:      refuse,
			OnNotDispatched: refuse,
			OnNotFound:      refuse,
			OnRefused:       refuse,
			OnDefault: func(error) intents.Outcome {
				return intents.Ambiguous("NMI did not confirm the card edit")
			},
		})
	}
	return h.complete(ctx, in, p)
}

func (h *CardEditHandler) Verify(ctx context.Context, in gen.BillingAction) intents.Outcome {
	var p intents.NMICardEditPayload
	if err := json.Unmarshal(in.Payload, &p); err != nil {
		return h.refuse(ctx, in, "invalid accepted card edit")
	}
	var evidence struct {
		Sent      bool `json:"card_edit_sent"`
		Confirmed bool `json:"card_edit_confirmed"`
	}
	if len(in.ResultEvidence) > 0 {
		if err := json.Unmarshal(in.ResultEvidence, &evidence); err != nil {
			return intents.Ambiguous("NMI card edit evidence could not be read")
		}
	}
	if evidence.Confirmed {
		return h.complete(ctx, in, p)
	}
	if !evidence.Sent {
		return intents.Retryable("NMI card edit was never sent")
	}
	client, armed, err := h.Resolver.ResolveNMIClient(ctx, in.MerchantID, in.PspID)
	if err != nil || !armed {
		return intents.Ambiguous("NMI card edit could not be read back")
	}
	customer, found, err := client.GetCustomer(ctx, p.Vault)
	if err == nil && found && cardVaultEditObserved(customer, cardVaultUpdate(p.Vault, p.BillingID, p.Edit)) {
		return h.complete(ctx, in, p)
	}
	// A different value cannot rule out a write still being processed at NMI.
	return intents.Ambiguous("NMI has not confirmed the accepted card edit")
}

func (h *CardEditHandler) refuse(ctx context.Context, in gen.BillingAction, reason string) intents.Outcome {
	ctx, cancel := intents.LedgerWriteContext(ctx)
	defer cancel()
	if err := intents.NewStore(h.DB).MarkFailedTerminal(ctx, in, reason, nil); err != nil {
		return intents.Ambiguous("NMI card edit refusal could not be recorded")
	}
	return intents.Terminal(reason)
}

func (h *CardEditHandler) complete(ctx context.Context, in gen.BillingAction, p intents.NMICardEditPayload) intents.Outcome {
	evidence := map[string]any{"card_edit_confirmed": true}
	ctx, cancel := intents.LedgerWriteContext(ctx)
	defer cancel()
	now := h.Clock.Now()
	err := h.DB.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		d := h.DB.NewWithPgxTx(tx)
		q := d.Gen(ctx)
		if _, err := q.LockCustomerForSpend(ctx, gen.LockCustomerForSpendParams{MerchantID: in.MerchantID, ID: *in.CustomerID}); err != nil {
			return err
		}
		method, err := q.GetPaymentMethodForUpdate(ctx, gen.GetPaymentMethodForUpdateParams{MerchantID: in.MerchantID, ID: *in.PaymentMethodID})
		if db.IsNotFound(err) || err == nil && !p.Matches(method, *in.CustomerID, *in.PspID) {
			return intents.ErrCardEditTargetChanged
		}
		if err != nil {
			return err
		}
		if _, err := intents.ClaimTokenForRow(ctx, in); err != nil {
			return err
		}
		if err := intents.NewStore(d).MarkSucceeded(ctx, in, now, evidence); err != nil {
			return err
		}
		return h.Lifecycle.ApplyPaymentMethodEdit(ctx, d, method, p.Edit, now)
	})
	if errors.Is(err, intents.ErrCardEditTargetChanged) {
		return h.refuse(ctx, in, err.Error())
	}
	if err != nil {
		return intents.AmbiguousWithEvidence("NMI confirmed the card edit; local completion is pending", evidence)
	}
	return intents.Succeeded(evidence)
}

func cardVaultEditObserved(customer nmiint.V5Customer, update nmiint.UpdateCustomerVaultData) bool {
	if customer.ID != update.CustomerVaultID {
		return false
	}
	for _, entry := range customer.Billing {
		if entry.ID != update.BillingID {
			continue
		}
		for _, pair := range [][2]string{
			{update.CardExp, entry.PaymentDetails.CardExp}, {update.FirstName, entry.FirstName}, {update.LastName, entry.LastName},
			{update.Email, entry.Email}, {update.Phone, entry.Phone}, {update.Address1, entry.Address1}, {update.Address2, entry.Address2},
			{update.City, entry.City}, {update.State, entry.State}, {update.Zip, entry.Zip}, {update.Country, entry.Country},
		} {
			if pair[0] != "" && pair[0] != pair[1] {
				return false
			}
		}
		return true
	}
	return false
}
