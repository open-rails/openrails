package disputes

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/disputerules"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/modules/payments"
	"github.com/open-rails/openrails/internal/reconcile"
	"github.com/open-rails/openrails/internal/shared/moneyutil"
)

// StripeDispute is a Stripe dispute object, as a webhook or a pull reads it.
type StripeDispute struct {
	ID                   string `json:"id"`
	Charge               string `json:"charge"`
	PaymentIntent        string `json:"payment_intent"`
	Amount               int64  `json:"amount"`
	Currency             string `json:"currency"`
	Status               string `json:"status"`
	Reason               string `json:"reason"`
	Created              int64  `json:"created"`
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
			return payment, nil
		}
		if !db.IsNotFound(err) {
			return nil, fmt.Errorf("lookup stripe charge %s: %w", ref, err)
		}
	}
	return nil, nil
}

// RecordPulledDisputes records every case a pull read on psp, whatever its
// kind, as its webhook would have: a chargeback's reversal stays the pull's
// to apply.
func (s *Service) RecordPulledDisputes(ctx context.Context, psp uuid.UUID, provider reconcile.Provider, cases []json.RawMessage) error {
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
		payment, err := StripeCharge(ctx, s.DB, d.Charge, d.PaymentIntent)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		report, err := d.Report(psp, payment, s.now())
		if err != nil {
			errs = append(errs, err)
			continue
		}
		report.Pulled = true
		report.SyncStatus = models.SyncStatusVerified
		if _, err := s.Record(ctx, s.DB, report); err != nil {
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
func (s *Service) VerifyUnverifiedDisputes(ctx context.Context, psp uuid.UUID, provider reconcile.Provider, reader reconcile.DisputeByIDReader, snap *reconcile.RemoteSnapshot) error {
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
			payment, err := StripeCharge(ctx, s.DB, d.Charge, d.PaymentIntent)
			if err != nil {
				errs = append(errs, err)
				continue
			}
			report, err := d.Report(psp, payment, now)
			if err != nil {
				if mErr := markUnconfirmed(row.ID); mErr != nil {
					errs = append(errs, mErr)
				}
				errs = append(errs, err)
				continue
			}
			report.Pulled = true
			report.SyncStatus = models.SyncStatusVerified
			if _, err := s.Record(ctx, s.DB, report); err != nil {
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
