package nmi

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/disputerules"
	"github.com/open-rails/openrails/internal/incidents"
	"github.com/open-rails/openrails/internal/jobargs"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/modules/disputes"
	"github.com/open-rails/openrails/internal/modules/payments"
	"github.com/open-rails/openrails/internal/modules/webhooks"
	"github.com/open-rails/openrails/internal/rails"
)

// AttachChargeback books the chargeback's amount against the identified charge,
// up to what the charge has left after its refunds, and ends what it bought.
func (r *Rail) AttachChargeback(ctx context.Context, dispatcher any, disputeID uuid.UUID, paymentID uuid.UUID, actor, reason string) error {
	d, ok := dispatcher.(*webhooks.WebhookDispatcher)
	if !ok || d == nil {
		return fmt.Errorf("nmi webhook dispatcher is required")
	}
	actor, reason = strings.TrimSpace(actor), strings.TrimSpace(reason)
	if actor == "" || actor == "unknown" || reason == "" {
		return errors.New("actor and reason are required")
	}
	mid, err := merchant.Require(ctx)
	if err != nil {
		return err
	}
	q := d.DB.Gen(ctx)
	dispute, err := q.GetDispute(ctx, gen.GetDisputeParams{MerchantID: mid.UUID(), ID: disputeID})
	if err != nil {
		return fmt.Errorf("load dispute: %w", err)
	}
	if dispute.Kind != string(billing.DisputeChargeback) || dispute.Rail != string(models.RailNMI) {
		return errors.New("dispute must be an NMI chargeback")
	}
	// A rerun for the same charge resumes an attach whose effects did not all
	// land; they are idempotent.
	resume := dispute.PaymentID != nil
	if resume && *dispute.PaymentID != paymentID {
		return errors.New("dispute is already attached")
	}
	payment, err := d.PaymentService.GetByID(ctx, paymentID)
	if err != nil {
		return fmt.Errorf("load payment: %w", err)
	}
	if payment.PspID == nil || *payment.PspID != dispute.PspID || payments.RailOf(payment) != models.RailNMI ||
		payment.Amount <= 0 || !payments.IsCharge(payment) {
		return errors.New("payment must be an NMI charge on the dispute's PSP")
	}
	// A resumed attach reads the record its first run cleared.
	key := unmatchedChargebackKey(dispute.ProviderRef, dispute.PspID)
	finding, err := q.GetIncidentItemOfType(ctx, gen.GetIncidentItemOfTypeParams{
		MerchantID: mid.UUID(), Type: incidents.LedgerUnbooked, Key: key,
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return errors.New("no unmatched chargeback finding records this entry")
	}
	if err != nil {
		return fmt.Errorf("load unmatched chargeback finding: %w", err)
	}
	var evidence struct {
		Metadata struct {
			Amount string `json:"amount"`
		} `json:"metadata"`
	}
	if err := json.Unmarshal(finding.Body, &evidence); err != nil {
		return fmt.Errorf("read unmatched chargeback evidence: %w", err)
	}
	amount, ok := nmiChargebackAmount(evidence.Metadata.Amount, payment.Currency)
	if !ok {
		return fmt.Errorf("chargeback of %s is not an amount in %s", evidence.Metadata.Amount, payment.Currency)
	}
	// A full chargeback keeps the batch's handling of a refunded charge.
	if !resume && amount != payment.Amount {
		kept, err := q.SumReversalsKeptBesideChargeback(ctx, gen.SumReversalsKeptBesideChargebackParams{MerchantID: mid.UUID(), PaymentID: payment.ID})
		if err != nil {
			return fmt.Errorf("check chargeback against charge: %w", err)
		}
		if amount+kept > payment.Amount {
			return fmt.Errorf("chargeback of %s exceeds what charge %s has left after its refunds", evidence.Metadata.Amount, billing.PaymentID(payment.ID).String())
		}
	}
	service := r.newWebhookService(d)
	match, err := service.nmiChargebackMatchFromPayment(ctx, payment, amount)
	if err != nil {
		return err
	}
	network := billing.CardNetwork(dispute.Network)
	if network == billing.NetworkUnknown {
		network = disputerules.Network(models.DerefStr(payment.CardBrand))
	}
	classified := disputerules.Classify(network, models.DerefStr(dispute.ReasonCode), models.DerefStr(dispute.ProviderReason))
	ctx = db.WithPSPID(ctx, dispute.PspID)
	if !resume {
		if err := d.DB.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
			txDB := d.DB.NewWithPgxTx(tx)
			q := txDB.Gen(ctx)
			if _, err := q.LockDispute(ctx, gen.LockDisputeParams{MerchantID: mid.UUID(), ID: disputeID}); err != nil {
				return fmt.Errorf("lock dispute: %w", err)
			}
			var err error
			dispute, err = q.AttachDisputePayment(ctx, gen.AttachDisputePaymentParams{
				MerchantID: mid.UUID(), ID: disputeID, PaymentID: paymentID, CustomerID: payment.CustomerID,
				Amount: amount, Currency: payment.Currency, Network: string(network), Reason: string(classified),
			})
			if errors.Is(err, pgx.ErrNoRows) {
				return errors.New("dispute is already attached")
			}
			if err != nil {
				return fmt.Errorf("attach dispute payment: %w", err)
			}
			if err := jobargs.QueueDisputeProtection(ctx, txDB, mid.UUID(), disputeID); err != nil {
				return err
			}
			return jobargs.QueueDisputeMonitor(ctx, txDB, mid.UUID(), dispute.PspID)
		}); err != nil {
			return err
		}
	}
	entry := NMIChargebackEntry{ID: rails.Stringish(dispute.ProviderRef), Reason: dispute.Reason}
	if dispute.ReasonCode != nil {
		entry.ReasonCode = *dispute.ReasonCode
	}
	if dispute.ProviderReason != nil {
		entry.Reason = *dispute.ProviderReason
	}
	var effects nmiChargebackEffects
	if err := service.applyNMIChargeback(ctx, string(models.RailNMI), entry, match, &disputes.Case{BillingDispute: dispute}, map[string]any{}, map[uuid.UUID]struct{}{}, &effects); err != nil {
		return err
	}
	if err := errors.Join(effects.ledgerAlertErr, effects.terminationErr); err != nil {
		return fmt.Errorf("apply attached NMI chargeback: %w", err)
	}
	// The chargeback's item clears as the operator's; its incident resolves
	// with its last item.
	if _, err = incidents.ClearByPerson(ctx, q, mid.UUID(), incidents.LedgerUnbooked, key, actor, reason); err != nil {
		return fmt.Errorf("clear unmatched chargeback record: %w", err)
	}
	return nil
}
