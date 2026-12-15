package disputes

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/disputerules"
	"github.com/open-rails/openrails/internal/incidents"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/modules/mrrhistory"
	"github.com/open-rails/openrails/internal/modules/payments"
	"github.com/open-rails/openrails/internal/modules/subscriptions"
	"github.com/open-rails/openrails/internal/reconcile"
	"github.com/open-rails/openrails/internal/shared/moneyutil"
)

// StripeDispute is a Stripe dispute object, as a webhook or a pull reads it.
type StripeDispute struct {
	BalanceTransactions  []StripeBalanceMovement `json:"balance_transactions"`
	ID                   string                  `json:"id"`
	Charge               string                  `json:"charge"`
	PaymentIntent        string                  `json:"payment_intent"`
	Amount               int64                   `json:"amount"`
	Currency             string                  `json:"currency"`
	Status               string                  `json:"status"`
	Reason               string                  `json:"reason"`
	Created              int64                   `json:"created"`
	PaymentMethodDetails struct {
		Card struct {
			Brand             string `json:"brand"`
			CaseType          string `json:"case_type"`
			NetworkReasonCode string `json:"network_reason_code"`
		} `json:"card"`
	} `json:"payment_method_details"`
}

// Kind is what the dispute is, by its status and case type.
func (d StripeDispute) Kind() billing.DisputeKind {
	return disputerules.StripeKind(d.Status, d.PaymentMethodDetails.Card.CaseType)
}

// Report is what the dispute reports of its case on psp; payment is the
// disputed charge, nil when OpenRails has none.
func (d StripeDispute) Report(psp uuid.UUID, payment *gen.BillingPayment, at time.Time) (Report, error) {
	id := strings.TrimSpace(d.ID)
	if id == "" || d.Amount <= 0 {
		return Report{}, errors.New("stripe dispute missing id or amount")
	}
	currency := strings.ToUpper(strings.TrimSpace(d.Currency))
	amount, err := moneyutil.RailMinorToNative(currency, moneyutil.Cents(d.Amount))
	if err != nil {
		return Report{}, fmt.Errorf("stripe dispute %s amount: %w", id, err)
	}
	card := d.PaymentMethodDetails.Card
	r := Report{PSPID: psp, Rail: models.RailStripe, ProviderRef: id, Payment: payment, Kind: d.Kind(),
		Status: disputerules.StripeStatus(d.Status), ReasonCode: card.NetworkReasonCode, ProviderReason: d.Reason,
		Amount: amount, Currency: currency, At: at}
	if r.Kind == billing.DisputeChargeback && r.Status == billing.DisputeWon {
		r.SyncStatus = models.SyncStatusUnverified
		for _, movement := range d.BalanceTransactions {
			if movement.Amount > 0 && movement.Category == "dispute_reversal" {
				r.SyncStatus = models.SyncStatusVerified
				break
			}
		}
	}
	if card.Brand != "" {
		r.Network = disputerules.Network(card.Brand)
	}
	if d.Created > 0 {
		r.DisputedAt = time.Unix(d.Created, 0).UTC()
	}
	return r, nil
}

// StripeCharge is the charge a Stripe object names, by its charge or its
// PaymentIntent; nil when OpenRails has no record of either.
func StripeCharge(ctx context.Context, d *db.DB, charge, intent string) (*gen.BillingPayment, error) {
	svc := payments.NewPaymentService(d)
	for _, ref := range []string{strings.TrimSpace(charge), strings.TrimSpace(intent)} {
		if ref == "" {
			continue
		}
		payment, err := svc.GetByPSPTransactionID(ctx, models.RailStripe, ref)
		if err == nil {
			if payments.IsCharge(payment) {
				return payment, nil
			}
			continue
		}
		if !db.IsNotFound(err) {
			return nil, fmt.Errorf("lookup stripe charge %s: %w", ref, err)
		}
	}
	return nil, nil
}

// RecordPulledDisputes records every case a pull read on psp, whatever its
// kind, and books confirmed Stripe balance transactions.
func (s *Service) RecordPulledDisputes(ctx context.Context, psp uuid.UUID, provider reconcile.Provider, cases []json.RawMessage, policy reconcile.DisputePullPolicy) error {
	if s == nil || provider != reconcile.ProviderStripe {
		return nil
	}
	ctx = db.WithPSPID(ctx, psp)
	var errs []error
	for _, raw := range cases {
		var d StripeDispute
		if err := json.Unmarshal(raw, &d); err != nil {
			errs = append(errs, fmt.Errorf("parse pulled stripe dispute: %w", err))
			continue
		}
		if err := s.recordStripeRead(ctx, psp, d, policy); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

const unverifiedDisputeBatchLimit = 200

// VerifyUnverifiedDisputes re-pulls dirty (sync_status = 'unverified')
// disputes on psp from the PSP and transitions each to verified on a confirmed
// read, or unconfirmed when the provider reports the record missing or the
// read fails.
func (s *Service) VerifyUnverifiedDisputes(ctx context.Context, psp uuid.UUID, provider reconcile.Provider, reader reconcile.DisputeByIDReader, snap *reconcile.RemoteSnapshot, policy reconcile.DisputePullPolicy) error {
	if s == nil || s.DB == nil {
		return nil
	}
	mid, err := merchant.Require(ctx)
	if err != nil {
		return err
	}
	rows, err := ListUnverifiedDisputes(ctx, s.DB.Gen(ctx), mid.UUID(), psp, unverifiedDisputeBatchLimit)
	if err != nil {
		return fmt.Errorf("list unverified disputes: %w", err)
	}
	var dirty []gen.BillingDispute
	for _, row := range rows {
		if models.NormalizeSyncStatus(row.SyncStatus) == models.SyncStatusUnverified {
			dirty = append(dirty, row)
		}
	}
	if len(dirty) == 0 {
		return nil
	}
	now := s.now().UTC()
	ctx = db.WithPSPID(ctx, psp)
	markUnconfirmed := func(id uuid.UUID) error {
		return s.DB.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
			_, err := MarkDisputeUnconfirmed(ctx, s.DB.NewWithPgxTx(tx).Gen(ctx), mid.UUID(), id, now)
			return err
		})
	}
	markVerified := func(id uuid.UUID) error {
		return s.DB.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
			_, err := MarkDisputeVerified(ctx, s.DB.NewWithPgxTx(tx).Gen(ctx), mid.UUID(), id, now)
			return err
		})
	}

	switch provider {
	case reconcile.ProviderStripe:
		if reader == nil {
			return nil
		}
		var errs []error
		for _, row := range dirty {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			kind := billing.DisputeKind(row.Kind)
			raw, found, err := reader.ReadDisputeByID(ctx, kind, row.ProviderRef)
			if err != nil {
				if ctx.Err() != nil || reconcile.IsCredentialsRefused(err) {
					return err
				}
				if mErr := markUnconfirmed(row.ID); mErr != nil {
					errs = append(errs, mErr)
				}
				errs = append(errs, fmt.Errorf("read stripe dispute %s: %w", row.ProviderRef, err))
				continue
			}
			if !found {
				if mErr := markUnconfirmed(row.ID); mErr != nil {
					errs = append(errs, mErr)
				}
				continue
			}
			if kind == billing.DisputeFraudWarning {
				if err := s.verifyStripeFraudWarning(ctx, psp, raw); err != nil {
					if mErr := markUnconfirmed(row.ID); mErr != nil {
						errs = append(errs, mErr)
					}
					errs = append(errs, fmt.Errorf("verify stripe fraud warning %s: %w", row.ProviderRef, err))
				}
				continue
			}
			var d StripeDispute
			if err := json.Unmarshal(raw, &d); err != nil {
				if mErr := markUnconfirmed(row.ID); mErr != nil {
					errs = append(errs, mErr)
				}
				errs = append(errs, fmt.Errorf("parse stripe dispute %s: %w", row.ProviderRef, err))
				continue
			}
			if err := s.recordStripeRead(ctx, psp, d, policy); err != nil {
				errs = append(errs, err)
			}
		}
		return errors.Join(errs...)

	case reconcile.ProviderCCBill:
		if snap == nil {
			return nil
		}
		confirmed := make(map[string]bool)
		for _, txn := range snap.Transactions {
			if txn.Type != reconcile.TransactionTypeChargeback {
				continue
			}
			if ref := strings.TrimSpace(txn.TransactionID); ref != "" {
				confirmed[ref] = true
			}
			if sub := strings.TrimSpace(txn.SubscriptionID); sub != "" {
				confirmed[sub] = true
			}
		}
		if len(confirmed) == 0 {
			return nil
		}
		var errs []error
		for _, row := range dirty {
			if !confirmed[strings.TrimSpace(row.ProviderRef)] {
				continue
			}
			if err := markVerified(row.ID); err != nil {
				errs = append(errs, err)
			}
		}
		return errors.Join(errs...)

	default:
		return nil
	}
}

func (s *Service) verifyStripeFraudWarning(ctx context.Context, psp uuid.UUID, raw json.RawMessage) error {
	var warning struct {
		ID            string `json:"id"`
		Charge        string `json:"charge"`
		PaymentIntent string `json:"payment_intent"`
		FraudType     string `json:"fraud_type"`
		Actionable    bool   `json:"actionable"`
		Created       int64  `json:"created"`
	}
	if err := json.Unmarshal(raw, &warning); err != nil {
		return err
	}
	payment, err := StripeCharge(ctx, s.DB, warning.Charge, warning.PaymentIntent)
	if err != nil {
		return err
	}
	if payment == nil {
		return errors.New("disputed charge not found locally")
	}
	var reportedAt time.Time
	if warning.Created > 0 {
		reportedAt = time.Unix(warning.Created, 0).UTC()
	}
	_, _, err = s.RecordFraudWarning(ctx, s.DB, FraudWarning{
		PSPID:       psp,
		Rail:        models.RailStripe,
		ProviderRef: warning.ID,
		Payment:     payment,
		FraudType:   warning.FraudType,
		Actionable:  warning.Actionable,
		ReportedAt:  reportedAt,
	})
	return err
}

// RefundAbsorbed reports whether a case took the provider refund ref of
// payment as its own.
func (s *Service) RefundAbsorbed(ctx context.Context, d *db.DB, payment uuid.UUID, ref string) (bool, error) {
	mid, err := merchant.Require(ctx)
	if err != nil {
		return false, err
	}
	return d.Gen(ctx).DisputeRefundAbsorbed(ctx, gen.DisputeRefundAbsorbedParams{MerchantID: mid.UUID(), PaymentID: payment, RefundRef: ref})
}

// AbsorbRefund makes refund the RDR refund of a prevented case that has none
// booked: the case links it and records its provider id, once.
func (s *Service) AbsorbRefund(ctx context.Context, d *db.DB, c Case, refund *gen.BillingPayment) error {
	n, err := d.Gen(ctx).AbsorbDisputeRefund(ctx, gen.AbsorbDisputeRefundParams{MerchantID: c.MerchantID, ID: c.BillingDispute.ID,
		RefundRef: refund.TransactionID, ReversalPaymentID: &refund.ID})
	if err != nil {
		return fmt.Errorf("absorb refund %s into dispute %s: %w", refund.TransactionID, c.ProviderRef, err)
	}
	if n != 1 {
		return fmt.Errorf("dispute %s absorbed another refund", c.ProviderRef)
	}
	return nil
}

// AbsorbByPrevention takes a provider refund ref of payment, made at at for
// amount in currency, as the RDR refund a prevented case booked already;
// absorbed is false when no case's refund it is.
func (s *Service) AbsorbByPrevention(ctx context.Context, d *db.DB, payment uuid.UUID, ref string, amount int64, currency string, at time.Time) (absorbed bool, err error) {
	mid, err := merchant.Require(ctx)
	if err != nil {
		return false, err
	}
	err = d.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		q := d.NewWithPgxTx(tx).Gen(ctx)
		prevention, err := q.GetAbsorbingPrevention(ctx, gen.GetAbsorbingPreventionParams{MerchantID: mid.UUID(), PaymentID: payment,
			Amount: amount, Currency: currency, RefundedAt: at})
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		n, err := q.AbsorbDisputeRefund(ctx, gen.AbsorbDisputeRefundParams{MerchantID: mid.UUID(), ID: prevention.ID, RefundRef: ref})
		absorbed = n == 1
		return err
	})
	return absorbed, err
}

// StripeBalanceMovement is the principal on a dispute balance transaction.
// Stripe reports its fees separately from Amount.
type StripeBalanceMovement struct {
	ID       string `json:"id"`
	Amount   int64  `json:"amount"`
	Currency string `json:"currency"`
	Created  int64  `json:"created"`
	Category string `json:"reporting_category"`
}

// BookStripeMovements applies the same evidence from a notice or provider read.
// A dispute's case status can advance without a balance movement.
func (s *Service) BookStripeMovements(ctx context.Context, rec Case, original *gen.BillingPayment, dispute StripeDispute) error {
	if len(dispute.BalanceTransactions) == 0 {
		return nil
	}
	caseID := rec.ProviderRef
	moves := slices.Clone(dispute.BalanceTransactions)
	slices.SortStableFunc(moves, func(a, b StripeBalanceMovement) int {
		if (a.Amount > 0) != (b.Amount > 0) {
			if a.Amount > 0 {
				return 1
			}
			return -1
		}
		return time.Unix(a.Created, 0).Compare(time.Unix(b.Created, 0))
	})
	placed := make(map[string]bool)
	booked := make(map[string]bool)
	conflicts := make(map[string]error)
	err := s.DB.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		d := s.DB.NewWithPgxTx(tx)
		q := d.Gen(ctx)
		if _, err := q.LockChargebackCustomers(ctx, gen.LockChargebackCustomersParams{MerchantID: rec.MerchantID, CustomerID: original.CustomerID, PaymentID: original.ID}); err != nil {
			return err
		}
		if _, err := q.LockPaymentSubscriptions(ctx, gen.LockPaymentSubscriptionsParams{MerchantID: rec.MerchantID, PaymentID: original.ID}); err != nil {
			return err
		}
		if _, err := q.LockPaymentForRefund(ctx, gen.LockPaymentForRefundParams{MerchantID: rec.MerchantID, PaymentID: original.ID}); err != nil {
			return err
		}
		current, err := q.GetDisputeForUpdate(ctx, gen.GetDisputeForUpdateParams{MerchantID: rec.MerchantID, PspID: rec.PspID, ProviderRef: caseID})
		if err != nil {
			return err
		}
		if models.DerefUUID(current.PaymentID) != original.ID {
			conflicts["case"] = fmt.Errorf("%w: Stripe case %s names another charge", payments.ErrMovementMismatch, caseID)
			return nil
		}
		svc := payments.NewPaymentService(d, s.Clock)
		rows, err := svc.ListReversals(ctx, original.ID)
		if err != nil {
			return err
		}
		debits := make(map[uuid.UUID]bool)
		credits := make(map[string]uuid.UUID)
		var unidentifiedDebit, unidentifiedCredit *gen.BillingPayment
		for i := range rows {
			row := &rows[i]
			booked[row.TransactionID] = true
			switch models.DerefStr(row.ReversalKind) {
			case payments.ReversalChargeback:
				if payments.MetadataOf(row)["stripe_dispute_id"] == caseID {
					debits[row.ID] = true
				} else if current.ReversalPaymentID != nil && *current.ReversalPaymentID == row.ID {
					unidentifiedDebit = row
				}
			case payments.ReversalDisputeReversal:
				if current.RecoveryPaymentID != nil && *current.RecoveryPaymentID == row.ID &&
					(row.ChargebackPaymentID == nil || row.TransactionID == "dispute_won:"+caseID) {
					unidentifiedCredit = row
				}
				if row.ChargebackPaymentID != nil {
					credits[row.TransactionID] = *row.ChargebackPaymentID
				}
			}
		}
		if unidentifiedDebit != nil {
			if proof, at, ok := provenStripeMovement(moves, unidentifiedDebit); ok {
				if err := svc.ConfirmStripeMovementIdentity(ctx, original, unidentifiedDebit, proof.ID, caseID, at, nil); err != nil {
					if !errors.Is(err, payments.ErrMovementMismatch) {
						return err
					}
					conflicts[proof.ID] = err
				} else {
					debits[unidentifiedDebit.ID] = true
					unidentifiedDebit = nil
				}
			}
		}
		if unidentifiedCredit != nil && len(debits) == 1 {
			if proof, at, ok := provenStripeMovement(moves, unidentifiedCredit); ok {
				for target := range debits {
					if err := svc.ConfirmStripeMovementIdentity(ctx, original, unidentifiedCredit, proof.ID, caseID, at, &target); err != nil {
						if !errors.Is(err, payments.ErrMovementMismatch) {
							return err
						}
						conflicts[proof.ID] = err
					} else {
						credits[proof.ID] = target
						unidentifiedCredit = nil
					}
				}
			}
		}
		var debit, recovery *uuid.UUID
		for _, m := range moves {
			amount, at, err := m.principal(original.Currency)
			if err != nil {
				conflicts[m.ID] = err
				continue
			}
			if unidentifiedDebit != nil || (amount > 0 && unidentifiedCredit != nil) {
				conflicts[m.ID] = fmt.Errorf("%w: the case already has a payment without verified movement lineage", payments.ErrMovementMismatch)
				continue
			}
			if amount < 0 {
				row, err := svc.RecordChargeback(ctx, original.ID, m.ID, -amount, m.Currency, at, map[string]any{"stripe_dispute_id": caseID})
				if errors.Is(err, payments.ErrMovementMismatch) {
					conflicts[m.ID] = err
					continue
				}
				if err != nil {
					return err
				}
				if payments.MetadataOf(row)["stripe_dispute_id"] != caseID {
					conflicts[m.ID] = fmt.Errorf("%w: Stripe withdrawal %s is already bound to another case", payments.ErrMovementMismatch, m.ID)
					continue
				}
				debits[row.ID] = true
				if debit == nil && current.ReversalPaymentID == nil {
					debit = &row.ID
				}
			} else {
				target := credits[m.ID]
				if len(debits) == 0 {
					// A valid credit can arrive before its withdrawal. The
					// delivery retries until the debit is available.
					if len(conflicts) == 0 {
						return errStripeDebitUnconfirmed
					}
					conflicts[m.ID] = errStripeDebitUnconfirmed
					continue
				}
				if target == uuid.Nil && len(debits) == 1 {
					for id := range debits {
						target = id
					}
				}
				if !debits[target] {
					conflicts[m.ID] = fmt.Errorf("%w: Stripe credit %s does not identify a single debit", payments.ErrMovementMismatch, m.ID)
					continue
				}
				row, err := svc.RecordDisputeReversal(ctx, original.ID, target, m.ID, amount, m.Currency, at)
				if errors.Is(err, payments.ErrMovementMismatch) {
					conflicts[m.ID] = err
					continue
				}
				if err != nil {
					return err
				}
				credits[m.ID] = target
				if recovery == nil && current.RecoveryPaymentID == nil {
					recovery = &row.ID
				}
			}
			placed[m.ID], booked[m.ID] = true, true
		}
		return s.Link(ctx, d, rec, debit, recovery)
	})
	if err != nil {
		return err
	}
	key := "stripe:dispute_reversal:" + caseID + ":"
	for id, conflict := range conflicts {
		itemKey := key + id
		if booked[id] {
			itemKey = key + "changed:" + id
		}
		if err := incidents.RecordLedgerRepair(ctx, s.DB, s.now(), incidents.LedgerRepair{
			Provider: "stripe", Operation: "dispute_reversal", IdempotencyKey: itemKey, TransactionID: id,
			CustomerID: original.CustomerID.String(), OriginalPaymentID: &original.ID, SubscriptionID: original.SubscriptionID,
			Err: conflict, Metadata: map[string]any{"dispute_id": caseID, "balance_transactions": dispute.BalanceTransactions},
		}); err != nil {
			return err
		}
	}
	for id := range placed {
		if conflicts[id] == nil {
			if err := incidents.ClearOn(ctx, s.DB, incidents.LedgerUnbooked, "", key+id); err != nil {
				return err
			}
		}
	}
	return nil
}

// A prior case link can take a provider identity only when the read
// identifies one movement with that exact principal.
func provenStripeMovement(moves []StripeBalanceMovement, prior *gen.BillingPayment) (StripeBalanceMovement, time.Time, bool) {
	var proof StripeBalanceMovement
	var at time.Time
	for _, movement := range moves {
		amount, occurred, err := movement.principal(prior.Currency)
		if err != nil || amount != prior.Amount {
			continue
		}
		if proof.ID != "" && proof.ID != movement.ID {
			return StripeBalanceMovement{}, time.Time{}, false
		}
		proof, at = movement, occurred
	}
	return proof, at, proof.ID != ""
}

var errStripeDebitUnconfirmed = errors.New("Stripe issuer credit is waiting for the confirmed withdrawal")

func (m StripeBalanceMovement) principal(chargeCurrency string) (int64, time.Time, error) {
	currency := strings.ToUpper(strings.TrimSpace(m.Currency))
	expected := "dispute"
	if m.Amount > 0 {
		expected = "dispute_reversal"
	}
	if currency != chargeCurrency || m.Amount == 0 || m.Created <= 0 || strings.TrimSpace(m.ID) == "" || m.Category != expected {
		return 0, time.Time{}, fmt.Errorf("%w: Stripe balance transaction %q does not establish %s principal", payments.ErrMovementMismatch, m.ID, chargeCurrency)
	}
	amount, err := moneyutil.RailMinorToNative(currency, moneyutil.Cents(m.Amount))
	minor, roundTripErr := moneyutil.NativeToRailMinorExact(currency, amount)
	if err != nil || roundTripErr != nil || int64(minor) != m.Amount || amount == math.MinInt64 {
		return 0, time.Time{}, fmt.Errorf("%w: invalid Stripe balance transaction %q amount", payments.ErrMovementMismatch, m.ID)
	}
	return amount, time.Unix(m.Created, 0).UTC(), nil
}

// RecordStripeRead records the case and the confirmed money from a provider read.
func (s *Service) recordStripeRead(ctx context.Context, psp uuid.UUID, d StripeDispute, policy reconcile.DisputePullPolicy) error {
	payment, err := StripeCharge(ctx, s.DB, d.Charge, d.PaymentIntent)
	if err != nil {
		return err
	}
	report, err := d.Report(psp, payment, s.now())
	if err != nil {
		return err
	}
	report.Pulled = true
	if payment == nil && len(d.BalanceTransactions) > 0 {
		report.SyncStatus = models.SyncStatusUnverified
	} else if report.SyncStatus == "" {
		report.SyncStatus = models.SyncStatusVerified
	}
	rec, err := s.Record(ctx, s.DB, report)
	if err != nil {
		return err
	}
	if policy.BookMovements && payment != nil && report.Kind == billing.DisputeChargeback {
		err := s.BookStripeMovements(ctx, rec, payment, d)
		if err == nil && policy.RestoreAccess {
			err = s.RestoreStripeAccess(ctx, payment, rec)
		}
		if err != nil {
			_, markErr := s.DB.Gen(ctx).MarkDisputeUnverified(ctx, gen.MarkDisputeUnverifiedParams{
				MerchantID: rec.MerchantID, ID: rec.BillingDispute.ID, UpdatedAt: s.now(),
			})
			return errors.Join(err, markErr)
		}
	}
	return nil
}

// RestoreStripeAccess follows the same paid-through and cancellation rules
// for a verified pull and a webhook.
func (s *Service) RestoreStripeAccess(ctx context.Context, original *gen.BillingPayment, rec Case) error {
	if s.Lifecycle == nil || rec.Status != string(billing.DisputeWon) {
		return nil
	}
	disputeID := rec.ProviderRef
	subscriptionIDs, err := payments.PaymentSubscriptionIDs(ctx, s.DB, original.ID)
	if err != nil {
		return err
	}
	for _, subscriptionID := range subscriptionIDs {
		if err := s.reactivateStripeSubscriptionAfterWonDispute(ctx, subscriptionID); err != nil {
			return err
		}
	}
	if original.SubscriptionID == nil {
		s.Log.WarnContext(ctx, "Stripe dispute was won; nonrecurring access restoration requires manual review", "dispute_id", disputeID, "original_payment_id", original.ID)
	}
	return nil
}

func (s *Service) reactivateStripeSubscriptionAfterWonDispute(ctx context.Context, subscriptionID uuid.UUID) error {
	sub, err := subscriptions.NewSubscriptionRepo(s.DB, s.Clock).GetByID(ctx, subscriptionID)
	if err != nil {
		return fmt.Errorf("load stripe subscription for won dispute recovery: %w", err)
	}
	// Returning disputed funds restores accounting, not permission to restart an
	// engine-owned agreement. It has no native Stripe schedule to reactivate and
	// terminal customer/merchant/chargeback decisions must remain preserved.
	if sub.CollectionPolicy == models.CollectionPolicyEngine {
		return nil
	}
	if sub.Status != models.StatusEnded {
		return nil
	}
	// Only the cancellation this dispute caused is undone; a user, merchant or
	// other chargeback cancellation stays terminal.
	var reason *string
	if sub.EndReason != nil && *sub.EndReason == models.EndReasonChargeback {
		if reason, err = mrrhistory.CancelReason(ctx, s.DB.Gen(ctx), sub.MerchantID, sub.ID); err != nil {
			return fmt.Errorf("read the cancel decision of %s: %w", sub.ID, err)
		}
	}
	caseReason, found := strings.CutPrefix(models.DerefStr(reason), "STRIPE DISPUTE ")
	disputeID, _, named := strings.Cut(caseReason, ":")
	if !found || !named {
		return nil
	}
	cause, err := s.DB.Gen(ctx).GetDisputeForUpdate(ctx, gen.GetDisputeForUpdateParams{
		MerchantID: sub.MerchantID, PspID: sub.PspID, ProviderRef: disputeID,
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	if cause.PaymentID == nil || cause.Status != string(billing.DisputeWon) {
		return nil
	}
	q := s.DB.Gen(ctx)
	blocked, err := q.SubscriptionHasControllingStripeDispute(ctx, gen.SubscriptionHasControllingStripeDisputeParams{MerchantID: sub.MerchantID, SubscriptionID: sub.ID})
	if err != nil || blocked {
		return err
	}
	svc := payments.NewPaymentService(s.DB, s.Clock)
	original, err := svc.GetByID(ctx, *cause.PaymentID)
	if err != nil {
		return err
	}
	totals, err := svc.ChargeReversals(ctx, original.ID)
	if err != nil || totals.NetReversed >= original.Amount {
		return err
	}
	now := s.now()
	var paidThrough time.Time
	if sub.CurrentPeriodEndsAt != nil && sub.CurrentPeriodEndsAt.After(now) {
		paidThrough = sub.CurrentPeriodEndsAt.UTC()
	} else if original.InvoiceID != nil {
		mid, err := merchant.Require(ctx)
		if err != nil {
			return err
		}
		invoice, err := s.DB.Gen(ctx).GetInvoice(ctx, gen.GetInvoiceParams{MerchantID: mid.UUID(), ID: *original.InvoiceID})
		if err != nil {
			return fmt.Errorf("load won-dispute billing obligation: %w", err)
		}
		if invoice.CustomerID != original.CustomerID || invoice.SubscriptionID == nil || *invoice.SubscriptionID != sub.ID {
			return errors.New("won-dispute payment invoice belongs to another subscription")
		}
		if invoice.PeriodEndsAt != nil {
			paidThrough = invoice.PeriodEndsAt.UTC()
		}
	}
	if !paidThrough.After(now) {
		s.Log.WarnContext(ctx, "Stripe dispute was won but no future paid-through date exists; subscription restoration requires manual review", "subscription_id", sub.ID, "payment_id", original.ID)
		return nil
	}
	errRestorationMoved := errors.New("Stripe dispute restoration facts changed")
	_, err = s.Lifecycle.ReactivateMembership(ctx, &subscriptions.ReactivateMembershipParams{
		Rail:                      models.RailStripe,
		RailSubscriptionID:        sub.RailSubscriptionID,
		CurrentPeriodEndsAt:       &paidThrough,
		AllowTerminalReactivation: true,
		Guard: func(ctx context.Context, txDB *db.DB, locked *models.Subscription) error {
			if locked.Status != models.StatusEnded || locked.CollectionPolicy == models.CollectionPolicyEngine ||
				locked.EndReason == nil || *locked.EndReason != models.EndReasonChargeback {
				return errRestorationMoved
			}
			q := txDB.Gen(ctx)
			cancelReason, err := mrrhistory.CancelReason(ctx, q, locked.MerchantID, locked.ID)
			if err != nil {
				return err
			}
			if models.DerefStr(cancelReason) != models.DerefStr(reason) {
				return errRestorationMoved
			}
			blocked, err := q.SubscriptionHasControllingStripeDispute(ctx, gen.SubscriptionHasControllingStripeDisputeParams{MerchantID: locked.MerchantID, SubscriptionID: locked.ID})
			if err != nil {
				return err
			}
			if blocked {
				return errRestorationMoved
			}
			current, err := payments.NewPaymentService(txDB, s.Clock).ChargeReversals(ctx, original.ID)
			if err != nil {
				return err
			}
			if current.NetReversed >= original.Amount {
				return errRestorationMoved
			}
			return nil
		},
	})
	if errors.Is(err, errRestorationMoved) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("reactivate stripe subscription after won dispute: %w", err)
	}
	return nil
}
