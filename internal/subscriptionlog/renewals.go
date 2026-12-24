package subscriptionlog

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"github.com/google/uuid"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/catalog"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/hostevents"
	"github.com/open-rails/openrails/internal/incidents"
	"github.com/open-rails/openrails/internal/jobargs"
	"github.com/open-rails/openrails/internal/modules/ledger"
	"github.com/open-rails/openrails/internal/shared/moneyutil"
)

// raiseRenewalAfterRefund raises renewal.after_refund when the write advances
// s's paid period on a charge (its latest on a renewal bill ending past the
// old paid-through), a plan change starting early included, whose previous
// charge was fully refunded at or before it.
func raiseRenewalAfterRefund(ctx context.Context, q *gen.Queries, old, s *gen.BillingSubscription, decision string) error {
	if !periodAdvanced(old, s, decision) {
		return nil
	}
	payment, err := q.GetRenewalAfterRefund(ctx, gen.GetRenewalAfterRefundParams{
		MerchantID:           s.MerchantID,
		SubscriptionID:       s.ID,
		PreviousPeriodEndsAt: *old.CurrentPeriodEndsAt,
	})
	if db.IsNotFound(err) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("check the renewal's previous charge for a full refund: %w", err)
	}
	key := billing.PaymentID(payment.ID).String()
	evidence, _ := json.Marshal(map[string]any{
		"subscription_id":     billing.SubscriptionID(s.ID).String(),
		"customer_id":         billing.CustomerID(s.CustomerID).String(),
		"payment_id":          key,
		"amount":              payment.Amount,
		"currency":            payment.Currency,
		"refunded_payment_id": billing.PaymentID(payment.RefundedPaymentID).String(),
	})
	_, err = incidents.Raise(ctx, q, incidents.Incident{
		Merchant: s.MerchantID, PSP: payment.PspID, Type: incidents.RenewalAfterRefund, Subject: key, Evidence: evidence,
	})
	return err
}

// voidEndedRenewals voids a canceled or deleted subscription's open renewal
// invoices the engine collects, each told to the host once (invoice.voided).
// Each write of a subscription's status or deletion calls it in its
// transaction; a live subscription's invoices are left alone.
func voidEndedRenewals(ctx context.Context, q *gen.Queries, s gen.BillingSubscription, at time.Time) error {
	if s.Status != "ended" && !s.CancelAtPeriodEnd && s.DeletedAt == nil {
		return nil
	}
	voided, err := q.VoidEndedRenewalInvoices(ctx, gen.VoidEndedRenewalInvoicesParams{MerchantID: s.MerchantID, SubscriptionID: s.ID, Now: at})
	if err != nil {
		return fmt.Errorf("renewals: void subscription %s's renewals: %w", s.ID, err)
	}
	for _, v := range voided {
		if err := recordVoidedRenewal(ctx, q, s.MerchantID, v); err != nil {
			return err
		}
	}
	return nil
}

// VoidPassedOverRenewals voids old renewal bills and records each for the host.
func VoidPassedOverRenewals(ctx context.Context, q *gen.Queries, arg gen.VoidPassedOverRenewalsParams) error {
	voided, err := q.VoidPassedOverRenewals(ctx, arg)
	if err != nil {
		return fmt.Errorf("renewals: void subscription %s's passed-over renewals: %w", arg.SubscriptionID, err)
	}
	for _, v := range voided {
		if err := recordVoidedRenewal(ctx, q, arg.MerchantID, gen.VoidEndedRenewalInvoicesRow(v)); err != nil {
			return err
		}
	}
	return nil
}

func recordVoidedRenewal(ctx context.Context, q *gen.Queries, merchantID uuid.UUID, v gen.VoidEndedRenewalInvoicesRow) error {
	if v.CreditedAmount > 0 && moneyutil.RequireFiatCurrency(v.Currency) == nil {
		key := "void_renewal:" + v.ID.String()
		book := ledger.NewBook(q, merchantID, func() time.Time { return *v.VoidedAt })
		draw := ledger.Draw{Coord: ledger.Coord{Operation: ledger.OpInvoice, Source: "renewal_credit"}, Invoice: v.ID}
		if err := book.GiveBackDrawn(ctx, v.CustomerID, v.Currency, draw, v.CreditedAmount, v.CreditedAmount, ledger.Coord{
			Operation: ledger.OpCreditRelease,
			Source:    "void_renewal",
			SourceID:  key,
		}, &v.ID); err != nil {
			return fmt.Errorf("renewals: restore voided renewal %s credited balance: %w", v.ID, err)
		}
	}
	data, err := json.Marshal(hostevents.Invoice{InvoiceID: billing.InvoiceID(v.ID), CustomerID: billing.CustomerID(v.CustomerID),
		Status: billing.InvoiceVoid, PaymentStatus: billing.PaymentIntentRequiresPaymentMethod, Amount: v.Total, Currency: catalog.Currency(v.Currency), Number: v.Number})
	if err != nil {
		return err
	}
	if err := hostevents.Record(ctx, q, hostevents.Fact{MerchantID: merchantID, EventType: string(billing.HostEventInvoiceVoided), SubjectType: "invoice",
		SubjectID: v.ID, Amount: &v.Total, Currency: &v.Currency, OccurredAt: *v.VoidedAt, Data: data, DedupeKey: "invoice.voided:" + v.ID.String()}); err != nil {
		return fmt.Errorf("renewals: invoice.voided %s: %w", v.ID, err)
	}
	// Tax committed before the void is reversed; a commit still in flight
	// queues its own reversal when it lands on the void (tax.RecordCommitResult).
	if v.TaxProvider == string(billing.TaxProviderExternal) && v.ExternalTaxTransactionID != nil {
		if err := jobargs.QueueTaxReverse(ctx, q, jobargs.TaxReverseArgs{MerchantID: merchantID, InvoiceID: v.ID, InvoiceVoid: true}); err != nil {
			return err
		}
	}
	return nil
}

// repointRenewals moves a subscription's open engine renewal invoices on the
// PSP old was on to the one s is on, in the write's transaction. One whose
// collection is live stays: its attempt finishes where it runs. A moved invoice
// keeps its last_payment_error: the decline happened on the old PSP.
func repointRenewals(ctx context.Context, q *gen.Queries, old, s gen.BillingSubscription) error {
	if old.PspID == s.PspID {
		return nil
	}
	if err := q.RepointRenewalInvoices(ctx, gen.RepointRenewalInvoicesParams{MerchantID: s.MerchantID, SubscriptionID: s.ID, FromPspID: old.PspID, ToPspID: s.PspID}); err != nil {
		return fmt.Errorf("renewals: move subscription %s's renewals to PSP %s: %w", s.ID, s.PspID, err)
	}
	return nil
}

// SupersedeUnsubmittedManualRebill supersedes any unsubmitted parked system
// manual_rebill action for subscriptionID (optionally restricted to invoiceID
// and excluding excludeActionID) when the target invoice settles or the
// subscription leaves dunning/advances past the missed period. In-flight or
// already-submitted actions are left untouched for their own completion path.
func SupersedeUnsubmittedManualRebill(ctx context.Context, q *gen.Queries, merchantID, subscriptionID uuid.UUID, invoiceID *uuid.UUID, excludeActionID uuid.UUID, reason string, now time.Time) error {
	for {
		active, err := q.GetUnresolvedManualRebill(ctx, gen.GetUnresolvedManualRebillParams{
			MerchantID:     merchantID,
			SubscriptionID: subscriptionID,
		})
		if db.IsNotFound(err) {
			return nil
		}
		if err != nil {
			return err
		}
		if excludeActionID != uuid.Nil && active.ID == excludeActionID {
			return nil
		}
		if invoiceID != nil && *invoiceID != uuid.Nil && !actionTargetsInvoice(active, *invoiceID) {
			return nil
		}
		n, err := q.SupersedeUnsubmittedSystemAction(ctx, gen.SupersedeUnsubmittedSystemActionParams{
			MerchantID: merchantID,
			ID:         active.ID,
			Reason:     reason,
		})
		if err != nil {
			return err
		}
		if n == 0 {
			return nil
		}
	}
}

func actionTargetsInvoice(a gen.BillingAction, invoiceID uuid.UUID) bool {
	if a.InvoiceID != nil && *a.InvoiceID == invoiceID {
		return true
	}
	if len(a.Payload) == 0 {
		return false
	}
	var p struct {
		InvoiceID *uuid.UUID `json:"invoice_id"`
	}
	if err := json.Unmarshal(a.Payload, &p); err != nil {
		return false
	}
	return p.InvoiceID != nil && *p.InvoiceID == invoiceID
}
