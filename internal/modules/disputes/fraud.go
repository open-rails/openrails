package disputes

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/disputerules"
	"github.com/open-rails/openrails/internal/jobargs"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/modules/merchantconfig"
)

// FraudWarning is an issuer's fraud report (Visa TC40, Mastercard SAFE) a
// rail passed on.
type FraudWarning struct {
	PSPID       uuid.UUID
	Rail        models.Rail
	ProviderRef string
	Payment     *gen.BillingPayment
	// FraudType is the rail's fraud type, verbatim.
	FraudType  string
	Actionable bool
	ReportedAt time.Time
}

// RecordFraudWarning writes the warning once, a case of kind fraud_warning,
// in d's transaction; added is false for one already recorded. A warning
// stays actionable only while every report of it says so. A new warning
// queues its PSP's monitor. An actionable one is pending the fraud-warning
// policy when the merchant refunds warnings as they arrive; a merchant who
// later starts refunding leaves the warnings recorded before alone.
func (s *Service) RecordFraudWarning(ctx context.Context, d *db.DB, w FraudWarning) (gen.BillingDispute, bool, error) {
	mid, err := merchant.Require(ctx)
	if err != nil {
		return gen.BillingDispute{}, false, err
	}
	if w.Payment == nil || w.PSPID == uuid.Nil || strings.TrimSpace(w.ProviderRef) == "" {
		return gen.BillingDispute{}, false, errors.New("fraud warning: charge, PSP and provider reference are required")
	}
	ref := strings.TrimSpace(w.ProviderRef)
	response := billing.DisputeResponseRecorded
	if w.Actionable {
		refunds, err := merchantconfig.FraudWarningRefunds(ctx, d)
		if err != nil {
			return gen.BillingDispute{}, false, err
		}
		if refunds {
			response = billing.DisputeResponsePending
		}
	}
	checkedAt := s.now().UTC()
	var out gen.BillingDispute
	added := false
	err = d.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		txDB := d.NewWithPgxTx(tx)
		q := txDB.Gen(ctx)
		row, err := q.InsertFraudWarning(ctx, gen.InsertFraudWarningParams{
			MerchantID: mid.UUID(), PspID: w.PSPID, Rail: string(w.Rail), ProviderRef: ref,
			CustomerID: w.Payment.CustomerID, PaymentID: w.Payment.ID, Network: string(disputerules.Network(models.DerefStr(w.Payment.CardBrand))),
			ProviderReason: nonEmpty(w.FraudType), Amount: w.Payment.Amount, Currency: w.Payment.Currency,
			DisputedAt: orNow(w.ReportedAt, s.now()), Actionable: w.Actionable, Response: string(response),
			SyncCheckedAt: &checkedAt,
		})
		switch {
		case err == nil:
			out, added = row, true
			if err := recordDisputeEvent(ctx, q, billing.HostEventDisputeCreated, row, row.DisputedAt, "dispute.created:"+row.ID.String()); err != nil {
				return err
			}
			if err := jobargs.QueueDisputeMonitor(ctx, txDB, mid.UUID(), w.PSPID); err != nil {
				return err
			}
		case errors.Is(err, pgx.ErrNoRows):
			existing, err := q.GetDisputeForUpdate(ctx, gen.GetDisputeForUpdateParams{MerchantID: mid.UUID(), PspID: w.PSPID, ProviderRef: ref})
			if err != nil {
				return fmt.Errorf("lock fraud warning %s: %w", ref, err)
			}
			if existing.Kind != string(billing.DisputeFraudWarning) {
				return fmt.Errorf("fraud warning %s: the PSP reported a %s case under the same reference", ref, existing.Kind)
			}
			if out, err = q.NoteFraudWarningActionable(ctx, gen.NoteFraudWarningActionableParams{MerchantID: mid.UUID(), ID: existing.ID, Actionable: w.Actionable, SyncCheckedAt: &checkedAt}); err != nil {
				return fmt.Errorf("update fraud warning %s: %w", ref, err)
			}
			prevActionable := existing.Actionable != nil && *existing.Actionable
			nextActionable := out.Actionable != nil && *out.Actionable
			if prevActionable != nextActionable {
				if err := recordDisputeEvent(ctx, q, billing.HostEventDisputeUpdated, out, s.now(),
					"dispute.updated:"+out.ID.String()+":actionable:"+strconv.FormatBool(nextActionable)); err != nil {
					return err
				}
			}
		default:
			return fmt.Errorf("record fraud warning %s: %w", ref, err)
		}
		if !w.Actionable || !waitingWarning(out) {
			return nil
		}
		return jobargs.QueueDisputeProtection(ctx, txDB, mid.UUID(), out.ID)
	})
	return out, added, err
}

// waitingWarning reports whether a fraud warning still needs protection.
func waitingWarning(c gen.BillingDispute) bool {
	if c.Kind != string(billing.DisputeFraudWarning) || c.RespondedAt != nil || c.Response == nil {
		return false
	}
	switch billing.DisputeResponse(*c.Response) {
	case billing.DisputeResponsePending, billing.DisputeResponseRefunded, billing.DisputeResponseNothingToRefund:
		return true
	}
	return false
}
