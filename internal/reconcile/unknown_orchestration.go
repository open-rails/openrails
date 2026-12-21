package reconcile

import (
	"context"
	cryptorand "crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jonboulle/clockwork"
	"github.com/open-rails/openrails/internal/blocks"
	"github.com/open-rails/openrails/internal/decline"
	"github.com/open-rails/openrails/internal/logx"
	"github.com/open-rails/openrails/internal/modules/invoices/observed"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/incidents"
	"github.com/open-rails/openrails/internal/modules/ledger"
	"github.com/open-rails/openrails/internal/modules/payments"
	"github.com/open-rails/openrails/internal/modules/subscriptions"
	"github.com/open-rails/openrails/internal/retention"
)

const (
	deadlockMaxAttempts = 3
	deadlockBaseDelay   = 25 * time.Millisecond
)

// deadlockSleep waits between PostgreSQL deadlock retries; overridden in tests.
var deadlockSleep = func(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

// isDeadlockErr reports whether err is a PostgreSQL deadlock (SQLSTATE 40P01).
func isDeadlockErr(err error) bool {
	var pgErr *pgconn.PgError
	return errors.As(err, &pgErr) && pgErr.Code == "40P01"
}

// RetryOnDeadlock retries fn up to deadlockMaxAttempts times on PostgreSQL
// deadlocks (SQLSTATE 40P01) with bounded jittered backoff when d is not
// already bound to a caller transaction.
func RetryOnDeadlock(ctx context.Context, d *db.DB, fn func() error) error {
	if d != nil && d.Tx() != nil {
		return fn()
	}
	var err error
	for attempt := range deadlockMaxAttempts {
		err = fn()
		if err == nil || !isDeadlockErr(err) || attempt+1 >= deadlockMaxAttempts {
			return err
		}
		base := deadlockBaseDelay << attempt
		var jitter time.Duration
		if n, rerr := cryptorand.Int(cryptorand.Reader, big.NewInt(int64(base))); rerr == nil {
			jitter = time.Duration(n.Int64())
		}
		if sleepErr := deadlockSleep(ctx, base+jitter); sleepErr != nil {
			return sleepErr
		}
	}
	return err
}

// BackfillSubscriptionPayments imports a subscription's provider-observed
// payments within lookbackCap (idempotent by transaction id) and records the
// provider schedule's charges as payment attempts (recordScheduleAttempts).
// Declines are attempts, not payments; refunds and chargebacks are never
// charge rows. Returns the count inserted.
func BackfillSubscriptionPayments(ctx context.Context, database *db.DB, sub *models.Subscription, txns []RemoteTransaction, now time.Time, lookbackCap time.Duration) (int, error) {
	return backfillSubscriptionPayments(ctx, database, sub, txns, now, lookbackCap)
}

func backfillSubscriptionPayments(ctx context.Context, database *db.DB, sub *models.Subscription, txns []RemoteTransaction, now time.Time, lookbackCap time.Duration) (int, error) {
	traits := TraitsFor(Provider(sub.Rail))
	inserted := 0
	chargeInserted := 0
	var recorded, clearedReversals []string
	var unresolvedErrs []error

	// Oldest first: schedule receipts settle cycles in the order they ran.
	// Charge attempts precede reversals at the same timestamp so inline refunds
	// always find their settled charge.
	for _, i := range sortBackfillOrder(txns) {
		t := &txns[i]
		if t.TransactionID == "" || t.OccurredAt.Before(now.Add(-lookbackCap)) {
			continue
		}
		if t.ProviderBill == nil && !chargeAttempt(t.Type) {
			if t.Type == TransactionTypeRefund || t.Type == TransactionTypeChargeback {
				n, err := backfillOneReversal(ctx, database, sub, *t, traits, now, &clearedReversals)
				inserted += n
				if err != nil {
					return inserted, err
				}
			}
			continue
		}
		// Stripe decline attempts require their invoice. Schedule declines
		// older than attempt retention have nothing to place.
		if t.ProviderBill == nil && !t.Success &&
			(traits.DeclinesRequireProviderBill || t.OccurredAt.Before(now.Add(-retention.PaymentAttempts))) {
			continue
		}
		origTxn := *t
		result, done, err := backfillOneCharge(ctx, database, sub, t, now)
		if err != nil {
			*t = origTxn
			if ctx.Err() != nil || isDeadlockErr(err) {
				return inserted, err
			}
			unresolved := &UnresolvedReceiptError{TransactionID: t.TransactionID, Err: err}
			if findingErr := recordUnresolvedReceipt(ctx, database.Gen(ctx), sub, unresolved); findingErr != nil {
				return inserted, fmt.Errorf("retain unresolved provider bill: %w", findingErr)
			}
			unresolvedErrs = append(unresolvedErrs, unresolved)
			continue
		}
		if done {
			recorded = append(recorded, receiptSubject(t.TransactionID))
		}
		if result.PaymentCreated {
			inserted++
			chargeInserted++
		}
	}
	if chargeInserted > 0 && traits.LinksBackfillReversals {
		relinked, err := relinkPendingSubscriptionReversals(ctx, database, sub, now, &clearedReversals)
		if err != nil {
			return inserted, err
		}
		inserted += relinked
	}
	if err := clearBackfillIncidents(ctx, database, sub.MerchantID, recorded, clearedReversals); err != nil {
		return inserted, fmt.Errorf("clear recorded receipts' unresolved bills: %w", err)
	}
	if len(unresolvedErrs) > 0 {
		return inserted, errors.Join(unresolvedErrs...)
	}
	return inserted, nil
}

func clearBackfillIncidents(ctx context.Context, database *db.DB, merchantID uuid.UUID, recorded, clearedReversals []string) error {
	if len(recorded) > 0 {
		if _, err := incidents.Clear(ctx, database.Gen(ctx), merchantID, FindingBillUnresolved, recorded...); err != nil {
			return err
		}
	}
	if len(clearedReversals) > 0 {
		if _, err := incidents.Clear(ctx, database.Gen(ctx), merchantID, string(FindingReversalUnlinked), clearedReversals...); err != nil {
			return err
		}
	}
	return nil
}

func backfillOneReversal(
	ctx context.Context,
	database *db.DB,
	sub *models.Subscription,
	t RemoteTransaction,
	traits ProviderTraits,
	now time.Time,
	clearedReversals *[]string,
) (int, error) {
	if !t.Success {
		return 0, nil
	}
	reason := "unsupported_rail"
	if traits.LinksBackfillReversals {
		var created, linked bool
		err := RetryOnDeadlock(ctx, database, func() error {
			var rerr error
			created, linked, reason, rerr = recordBackfillReversal(ctx, database, sub, t, now)
			return rerr
		})
		if err != nil {
			return 0, err
		}
		if linked {
			*clearedReversals = append(*clearedReversals, reversalSubject(sub.Rail, t.TransactionID))
			clearParkedReversalOrphan(ctx, database, sub, t.TransactionID)
			if created {
				return 1, nil
			}
			return 0, nil
		}
		if reason == "original_sale_not_found" {
			retryLinked, retryCreated, err := parkUnlinkedReversalOrphan(ctx, database, sub, t, now)
			if err != nil {
				return 0, fmt.Errorf("park unlinked reversal orphan %s: %w", t.TransactionID, err)
			}
			if retryLinked {
				*clearedReversals = append(*clearedReversals, reversalSubject(sub.Rail, t.TransactionID))
				if retryCreated {
					return 1, nil
				}
				return 0, nil
			}
		}
	}
	if err := recordUnlinkedReversalFinding(ctx, database.Gen(ctx), sub, t, reason); err != nil {
		return 0, fmt.Errorf("record unlinked reversal finding %s: %w", t.TransactionID, err)
	}
	return 0, nil
}

func backfillOneCharge(ctx context.Context, database *db.DB, sub *models.Subscription, t *RemoteTransaction, now time.Time) (observed.Result, bool, error) {
	var result observed.Result
	done := false
	origTxn := *t
	err := RetryOnDeadlock(ctx, database, func() error {
		*t = origTxn
		result = observed.Result{}
		done = false
		return database.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
			var txErr error
			result, done, txErr = backfillOneChargeInTx(ctx, database.NewWithPgxTx(tx), sub, t, now)
			return txErr
		})
	})
	return result, done, err
}

func backfillOneChargeInTx(ctx context.Context, d *db.DB, sub *models.Subscription, t *RemoteTransaction, now time.Time) (observed.Result, bool, error) {
	if sub.MerchantID != uuid.Nil && sub.CustomerID != uuid.Nil {
		if _, err := d.Gen(ctx).LockCustomerForSpend(ctx, gen.LockCustomerForSpendParams{MerchantID: sub.MerchantID, ID: sub.CustomerID}); err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return observed.Result{}, false, err
		}
	}
	current, err := subscriptions.NewSubscriptionRepo(d).GetByIDForUpdate(ctx, sub.ID)
	if err != nil {
		return observed.Result{}, false, err
	}
	if t.ProviderBill != nil {
		result, err := backfillProviderBillInTx(ctx, d, current, t, now)
		if err != nil {
			return observed.Result{}, false, err
		}
		return result, true, recordBackfillAttemptIfRetained(ctx, d.Gen(ctx), current, t, now)
	}
	currency := ledger.NormalizeCurrency(t.Currency)
	if currency == "" {
		return observed.Result{}, false, fmt.Errorf("provider receipt %s has no billed currency", t.TransactionID)
	}
	amount, err := t.nativeIn(currency)
	if err != nil {
		return observed.Result{}, false, err
	}
	var next time.Time
	if t.NextBillingAt != nil {
		next = *t.NextBillingAt
	}
	receipt := observed.ScheduleReceipt{
		TransactionID: t.TransactionID, Amount: amount, Currency: currency,
		OccurredAt: t.OccurredAt, NextBillingAt: next, Approved: t.Success, HistoryOnly: t.HistoryOnly,
		ScheduleProven: current.Rail == models.RailNMI && t.ScheduleProven && t.SubscriptionID != "" && t.SubscriptionID == current.RailSubscriptionID,
	}
	history, err := observed.HistoricalBill(ctx, d, current, receipt)
	if err != nil {
		return observed.Result{}, false, err
	}
	if history.Skip {
		if err := backfillSkippedHistoryInTx(ctx, d, current, t, amount, currency, now); err != nil {
			return observed.Result{}, false, err
		}
		return observed.Result{}, false, recordBackfillAttemptIfRetained(ctx, d.Gen(ctx), current, t, now)
	}
	bill, cyclePaid, err := resolveBackfillScheduleBill(ctx, d, current, receipt, history.Bill, t)
	if err != nil {
		return observed.Result{}, false, err
	}
	if cyclePaid {
		return observed.Result{}, true, recordBackfillAttemptIfRetained(ctx, d.Gen(ctx), current, t, now)
	}
	if t.Success {
		if err := attachBackfillPayment(ctx, d, sub, t, &bill, amount, currency, now); err != nil {
			return observed.Result{}, false, err
		}
	}
	bill.AttachCustomerPayment = receipt.ScheduleProven
	result, err := observed.Record(ctx, d, bill, now)
	if err != nil {
		return observed.Result{}, false, err
	}
	if err := recordBackfillScheduleResult(ctx, d, current, t, bill, result, bill.SourceKind == observed.SourceHistory, amount, currency, now); err != nil {
		return observed.Result{}, false, err
	}
	return result, true, recordBackfillAttemptIfRetained(ctx, d.Gen(ctx), current, t, now)
}

func recordBackfillAttemptIfRetained(ctx context.Context, q *gen.Queries, current *models.Subscription, t *RemoteTransaction, now time.Time) error {
	if t.OccurredAt.Before(now.Add(-retention.PaymentAttempts)) ||
		t.HistoricalRenewalPayment == nil && !t.HistoricalRenewalDecline && (t.Success || t.PlacedInvoice == nil) {
		return nil
	}
	return recordScheduleAttempts(ctx, q, current, []RemoteTransaction{*t})
}

func backfillProviderBillInTx(ctx context.Context, d *db.DB, current *models.Subscription, t *RemoteTransaction, now time.Time) (observed.Result, error) {
	bill, _, err := t.ProviderBill.Observe(ctx, d, current)
	if err != nil {
		return observed.Result{}, err
	}
	result, err := t.ProviderBill.Record(ctx, d, current, now)
	if err != nil {
		return observed.Result{}, err
	}
	t.ObservedBill = &bill
	if !t.Success {
		t.CycleAlreadyPaid = result.Invoice.Status != "open"
		if t.Type == TransactionTypeDecline && bill.Kind == "renewal" {
			t.PlacedInvoice = &result.Invoice.ID
		}
	}
	if t.Success && result.Payment != nil && !result.Payment.OccurredAt.Before(now.Add(-retention.PaymentAttempts)) {
		if bill.Kind == "renewal" || bill.Kind == "" {
			t.HistoricalRenewalInvoice = &result.Invoice.ID
			t.HistoricalRenewalPayment = &result.Payment.ID
		} else if err := recordBackfillInitialAttempt(ctx, d.Gen(ctx), current, *t, result.Payment.Amount, result.Payment.Currency, result.Payment.OccurredAt, &result.Invoice.ID, &result.Payment.ID, result.Payment.PaymentMethodID); err != nil {
			return observed.Result{}, err
		}
	}
	return result, nil
}

func backfillSkippedHistoryInTx(ctx context.Context, d *db.DB, current *models.Subscription, t *RemoteTransaction, amount int64, currency string, now time.Time) error {
	if t.Success && !t.OccurredAt.Before(now.Add(-retention.PaymentAttempts)) {
		rail := string(current.Rail)
		existing, err := d.Gen(ctx).GetPaymentByPSPTransactionID(ctx, gen.GetPaymentByPSPTransactionIDParams{
			MerchantID: current.MerchantID, PspID: &current.PspID, Channel: string(models.ChannelRail), Rail: &rail, TransactionID: t.TransactionID,
		})
		if err != nil && !db.IsNotFound(err) {
			return err
		}
		if err == nil {
			var billKind string
			if existing.InvoiceID != nil {
				inv, invErr := d.Gen(ctx).GetInvoice(ctx, gen.GetInvoiceParams{MerchantID: current.MerchantID, ID: *existing.InvoiceID})
				if invErr != nil && !db.IsNotFound(invErr) {
					return invErr
				}
				if invErr == nil && inv.SubscriptionBillKind != nil {
					billKind = *inv.SubscriptionBillKind
				}
			}
			day := existing.OccurredAt.UTC().Truncate(24 * time.Hour)
			isRenewal := billKind == "renewal" || (billKind == "" && current.StartedAt != nil && day.After(current.StartedAt.UTC().Truncate(24*time.Hour)))
			if isRenewal && !isBackfillInitialBill(observed.Bill{Kind: observed.KindUnknown}, *t) {
				t.HistoricalRenewalInvoice = existing.InvoiceID
				t.HistoricalRenewalPayment = &existing.ID
			} else if err := recordBackfillInitialAttempt(ctx, d.Gen(ctx), current, *t, existing.Amount, existing.Currency, existing.OccurredAt, existing.InvoiceID, &existing.ID, existing.PaymentMethodID); err != nil {
				return err
			}
		}
	}
	if !t.Success && current.StartedAt != nil {
		day := t.OccurredAt.UTC().Truncate(24 * time.Hour)
		startedDay := current.StartedAt.UTC().Truncate(24 * time.Hour)
		switch {
		case day.After(startedDay):
			t.HistoricalRenewalDecline = true
		case day.Equal(startedDay):
			return recordBackfillInitialAttempt(ctx, d.Gen(ctx), current, *t, amount, currency, t.OccurredAt, nil, nil, nil)
		}
	}
	return nil
}

func resolveBackfillScheduleBill(ctx context.Context, d *db.DB, current *models.Subscription, receipt observed.ScheduleReceipt, historyBill *observed.Bill, t *RemoteTransaction) (observed.Bill, bool, error) {
	if historyBill != nil {
		return *historyBill, false, nil
	}
	bill, err := observed.ScheduleBill(ctx, d, current, receipt)
	if !errors.Is(err, observed.ErrCyclePaid) {
		return bill, false, err
	}
	var cpErr *observed.CyclePaidError
	if errors.As(err, &cpErr) && !cpErr.Due.IsZero() {
		paidInvID, paidBill, found, perr := observed.PaidCycleBill(ctx, d, current, cpErr.Due)
		if perr != nil {
			return observed.Bill{}, false, perr
		}
		if found {
			paidBill.Settled = false
			t.ObservedBill = &paidBill
			t.PlacedInvoice = &paidInvID
			t.CycleAlreadyPaid = true
		}
	}
	return observed.Bill{}, true, nil
}

func attachBackfillPayment(ctx context.Context, d *db.DB, sub *models.Subscription, t *RemoteTransaction, bill *observed.Bill, amount int64, currency string, now time.Time) error {
	meta, err := models.ToJSONB(t.PaymentMetadata)
	if err != nil {
		return err
	}
	bill.Payment = &gen.BillingPayment{
		CustomerID: sub.CustomerID, SubscriptionID: &sub.ID, PspID: &sub.PspID, Rail: payments.RailPtr(sub.Rail),
		TransactionID: t.TransactionID, Amount: amount, Currency: currency, OccurredAt: t.OccurredAt, CreatedAt: now, Metadata: meta,
	}
	stampPaymentCard(bill.Payment, t.Answer)
	if t.CustomerRef != "" {
		cards, err := d.Gen(ctx).ListCustomerCardsByRailCustomerRef(ctx, gen.ListCustomerCardsByRailCustomerRefParams{
			MerchantID: sub.MerchantID, PspID: sub.PspID, CustomerID: sub.CustomerID, RailCustomerRef: t.CustomerRef,
		})
		if err != nil {
			return err
		}
		if len(cards) == 1 {
			bill.Payment.PaymentMethodID = &cards[0]
			if err := fillPaymentCardFromMethod(ctx, d.Gen(ctx), sub.MerchantID, bill.Payment); err != nil {
				return err
			}
		}
	}
	bill.Settled, bill.SettlementSource = true, "cash"
	return nil
}

func recordBackfillScheduleResult(
	ctx context.Context,
	d *db.DB,
	current *models.Subscription,
	t *RemoteTransaction,
	bill observed.Bill,
	result observed.Result,
	fromHistoryBill bool,
	amount int64,
	currency string,
	now time.Time,
) error {
	withinAttemptRetention := !t.OccurredAt.Before(now.Add(-retention.PaymentAttempts))
	var payID, pmID *uuid.UUID
	if result.Payment != nil {
		payID, pmID = &result.Payment.ID, result.Payment.PaymentMethodID
	}
	if fromHistoryBill {
		if !t.Success || !withinAttemptRetention {
			return nil
		}
		if bill.Kind == "renewal" {
			t.HistoricalRenewalInvoice = &result.Invoice.ID
			t.HistoricalRenewalPayment = payID
			return nil
		}
		return recordBackfillInitialAttempt(ctx, d.Gen(ctx), current, *t, amount, currency, t.OccurredAt, &result.Invoice.ID, payID, pmID)
	}
	t.ObservedBill = &bill
	if bill.SourceKind == observed.SourceCycle {
		t.PlacedInvoice = &result.Invoice.ID
		if t.Success {
			t.HistoricalRenewalPayment = payID
		} else if result.Invoice.Status != "open" {
			t.CycleAlreadyPaid = true
		}
	} else if t.Success && withinAttemptRetention && (bill.Kind == "renewal" || bill.Kind == "") {
		t.HistoricalRenewalInvoice = &result.Invoice.ID
		t.HistoricalRenewalPayment = payID
	}
	if withinAttemptRetention && (isBackfillInitialBill(bill, *t) || (t.Success && bill.Kind != "" && bill.Kind != "renewal")) {
		return recordBackfillInitialAttempt(ctx, d.Gen(ctx), current, *t, amount, currency, t.OccurredAt, &result.Invoice.ID, payID, pmID)
	}
	return nil
}

// UnresolvedReceiptError is a provider receipt no accepted bill can hold. It
// stays a durable finding; no collection or entitlement is inferred from it.
type UnresolvedReceiptError struct {
	TransactionID string
	Err           error
}

func (e *UnresolvedReceiptError) Error() string {
	return fmt.Sprintf("provider bill receipt %s unresolved: %v", e.TransactionID, e.Err)
}

func (e *UnresolvedReceiptError) Unwrap() error { return e.Err }

// FindingBillUnresolved is a provider receipt no accepted bill holds yet,
// recorded as receiptSubject; recording the receipt clears it.
const FindingBillUnresolved = "pull.bill.unresolved"

func receiptSubject(transactionID string) string { return "receipt:" + transactionID }

func recordUnresolvedReceipt(ctx context.Context, q *gen.Queries, sub *models.Subscription, e *UnresolvedReceiptError) error {
	evidence, _ := json.Marshal(map[string]any{"transaction_id": e.TransactionID, "subscription_id": billing.SubscriptionID(sub.ID).String(), "error": e.Err.Error()})
	_, err := incidents.Raise(ctx, q, incidents.Incident{Merchant: sub.MerchantID, PSP: &sub.PspID, Type: FindingBillUnresolved,
		Subject: receiptSubject(e.TransactionID), Evidence: evidence,
		Action: "Resolve the accepted provider bill or cycle evidence, then replay this observation. No collection or entitlement was inferred."})
	return err
}

// chargeAttempt reports whether a mirrored transaction is a charge attempt
// (a sale, or its decline) — the only kinds a payment row records.
func chargeAttempt(t TransactionType) bool {
	return t == "" || t == TransactionTypeSale || t == TransactionTypeDecline
}

// unlinkedReversalEvidence is the structured diagnostic payload stored on
// pull.reversal.unlinked incidents; it also carries the fields needed to
// relink an out-of-order reversal automatically once its original sale lands.
type unlinkedReversalEvidence struct {
	Rail                  string `json:"rail"`
	PSPID                 string `json:"psp_id,omitempty"`
	SubscriptionID        string `json:"subscription_id"`
	CustomerID            string `json:"customer_id"`
	RailSubscriptionID    string `json:"rail_subscription_id,omitempty"`
	TransactionID         string `json:"transaction_id"`
	OriginalTransactionID string `json:"original_transaction_id,omitempty"`
	ReversalType          string `json:"reversal_type"`
	OccurredAt            string `json:"occurred_at,omitempty"`
	Currency              string `json:"currency,omitempty"`
	AccountingCurrency    string `json:"accounting_currency,omitempty"`
	Amount                string `json:"amount,omitempty"`
	AmountCents           int64  `json:"amount_cents,omitempty"`
	AmountRaw             string `json:"amount_raw,omitempty"`
	OrderID               string `json:"order_id,omitempty"`
	CustomerRef           string `json:"customer_ref,omitempty"`
	Reason                string `json:"reason,omitempty"`
}

// recordUnlinkedReversalFinding surfaces a refund or chargeback the mirror
// could not attach to its original sale.
func recordUnlinkedReversalFinding(ctx context.Context, q *gen.Queries, sub *models.Subscription, t RemoteTransaction, reason string) error {
	action := fmt.Sprintf("a %s of %s (transaction %s) was reported for subscription %s without its original sale; record it against the sale it reverses", t.Type, t.formatAmount(), t.TransactionID, billing.SubscriptionID(sub.ID).String())
	if reason == "refund_reservation_pending" {
		action = fmt.Sprintf("a %s of %s (transaction %s) for subscription %s could not be recorded yet because a pending refund reservation holds its original sale; it will link once the reservation resolves", t.Type, t.formatAmount(), t.TransactionID, billing.SubscriptionID(sub.ID).String())
	}
	currency := ledger.NormalizeCurrency(t.Currency)
	ev := unlinkedReversalEvidence{
		Rail:                  string(sub.Rail),
		SubscriptionID:        billing.SubscriptionID(sub.ID).String(),
		CustomerID:            billing.CustomerID(sub.CustomerID).String(),
		RailSubscriptionID:    sub.RailSubscriptionID,
		TransactionID:         t.TransactionID,
		OriginalTransactionID: strings.TrimSpace(t.OriginalTransactionID),
		ReversalType:          string(t.Type),
		Currency:              currency,
		AccountingCurrency:    ledger.NormalizeCurrency(t.AccountingCurrency),
		AmountCents:           t.AmountCents,
		AmountRaw:             strings.TrimSpace(t.Amount),
		OrderID:               strings.TrimSpace(t.OrderID),
		CustomerRef:           strings.TrimSpace(t.CustomerRef),
		Reason:                reason,
	}
	if !t.OccurredAt.IsZero() {
		ev.OccurredAt = t.OccurredAt.UTC().Format(time.RFC3339Nano)
	}
	if currency != "" {
		if native, err := reversalAmountIn(t, currency); err == nil {
			ev.Amount = strconv.FormatInt(native, 10)
		}
	}
	var psp *uuid.UUID
	if sub.PspID != uuid.Nil {
		id := sub.PspID
		psp = &id
		ev.PSPID = billing.PSPID(id).String()
	}
	evidence, err := json.Marshal(ev)
	if err != nil {
		return err
	}
	_, err = incidents.Raise(ctx, q, incidents.Incident{
		Merchant: sub.MerchantID,
		PSP:      psp,
		Type:     string(FindingReversalUnlinked),
		Subject:  reversalSubject(sub.Rail, t.TransactionID),
		Action:   action,
		Evidence: evidence,
	})
	return err
}

// parkUnlinkedReversalOrphan keeps an out-of-order NMI reversal carrying its
// raw transaction under blocks.ChargeUnknown so that if its original sale lands
// on any other path (checkout, webhook, or another subscription), blocks.Charged
// triggers OrphanPlaceWorker to replay and link it automatically.
func parkUnlinkedReversalOrphan(ctx context.Context, database *db.DB, sub *models.Subscription, t RemoteTransaction, now time.Time) (linked, created bool, err error) {
	if sub == nil || sub.PspID == uuid.Nil || len(t.Raw) == 0 || strings.TrimSpace(t.TransactionID) == "" {
		return false, false, nil
	}
	origRef := strings.TrimSpace(t.OriginalTransactionID)
	if origRef == "" {
		origRef = strings.TrimSpace(t.TransactionID)
	}
	sanitized := scrubReversalRaw(t.Raw)
	o := blocks.Orphan{
		Cause:    blocks.ChargeUnknown(sub.PspID, origRef),
		Kind:     blocks.OrphanTransaction,
		Ref:      strings.TrimSpace(t.TransactionID),
		Rail:     string(sub.Rail),
		Passive:  true,
		Severity: string(incidents.Low),
		Facts:    map[string]any{"transaction": sanitized, "subscription_id": billing.SubscriptionID(sub.ID).String()},
	}
	keepErr := database.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		return blocks.Keep(ctx, database.NewWithPgxTx(tx).Gen(ctx), sub.MerchantID, o)
	})
	if errors.Is(keepErr, blocks.ErrCauseFixed) {
		// Original charge landed concurrently: retry linking immediately.
		c, l, _, rerr := recordBackfillReversal(ctx, database, sub, t, now)
		return l, c, rerr
	}
	return false, false, keepErr
}

func scrubReversalRaw(raw json.RawMessage) any {
	var obj map[string]any
	if err := json.Unmarshal(raw, &obj); err == nil && obj != nil {
		delete(obj, "email")
		delete(obj, "Email")
		return obj
	}
	return raw
}

func clearParkedReversalOrphan(ctx context.Context, database *db.DB, sub *models.Subscription, txnID string) {
	if sub == nil || sub.PspID == uuid.Nil || strings.TrimSpace(txnID) == "" {
		return
	}
	if err := database.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		_, err := blocks.ClearOrphan(ctx, database.NewWithPgxTx(tx).Gen(ctx), sub.MerchantID, sub.PspID, blocks.OrphanSubject(blocks.OrphanTransaction, strings.TrimSpace(txnID)), uuid.Nil)
		return err
	}); err != nil && database.Log != nil {
		database.Log.WarnContext(ctx, "reconcile backfill: could not clear parked reversal orphan", logx.Err(err), "transaction_id", txnID)
	}
}

// relinkPendingSubscriptionReversals retries any open pull.reversal.unlinked
// incidents belonging to sub after new charges land on sub, making reversal
// linking commutative across newest-to-oldest backfill windows.
func relinkPendingSubscriptionReversals(ctx context.Context, database *db.DB, sub *models.Subscription, now time.Time, clearedReversals *[]string) (int, error) {
	if sub == nil || sub.PspID == uuid.Nil {
		return 0, nil
	}
	q := database.Gen(ctx)
	findingType := string(FindingReversalUnlinked)
	subIDStr := billing.SubscriptionID(sub.ID).String()
	relinked := 0
	const pageLimit int32 = 100
	var afterRank *int32
	var afterAt *time.Time
	var afterID *uuid.UUID
	for {
		rows, err := q.ListIncidents(ctx, gen.ListIncidentsParams{
			MerchantID:     sub.MerchantID,
			Type:           &findingType,
			PspID:          &sub.PspID,
			IncludeSnoozed: true,
			Now:            now,
			AfterRank:      afterRank,
			AfterAt:        afterAt,
			AfterID:        afterID,
			RowLimit:       pageLimit,
		})
		if err != nil {
			return relinked, err
		}
		for _, row := range rows {
			if len(row.Evidence) == 0 {
				continue
			}
			var ev unlinkedReversalEvidence
			if err := json.Unmarshal(row.Evidence, &ev); err != nil {
				continue
			}
			if ev.SubscriptionID != subIDStr || strings.TrimSpace(ev.TransactionID) == "" {
				continue
			}
			revType := TransactionType(ev.ReversalType)
			if revType != TransactionTypeRefund && revType != TransactionTypeChargeback {
				continue
			}
			at, err := time.Parse(time.RFC3339Nano, ev.OccurredAt)
			if err != nil {
				continue
			}
			parked := RemoteTransaction{
				TransactionID:         ev.TransactionID,
				OriginalTransactionID: ev.OriginalTransactionID,
				SubscriptionID:        sub.RailSubscriptionID,
				OrderID:               ev.OrderID,
				CustomerRef:           ev.CustomerRef,
				Type:                  revType,
				Success:               true,
				AmountCents:           ev.AmountCents,
				Amount:                ev.AmountRaw,
				Currency:              ev.Currency,
				AccountingCurrency:    ev.AccountingCurrency,
				OccurredAt:            at.UTC(),
			}
			created, linked, _, err := recordBackfillReversal(ctx, database, sub, parked, now)
			if err != nil {
				return relinked, err
			}
			if linked {
				*clearedReversals = append(*clearedReversals, reversalSubject(sub.Rail, parked.TransactionID))
				clearParkedReversalOrphan(ctx, database, sub, parked.TransactionID)
				if created {
					relinked++
				}
			}
		}
		if len(rows) < int(pageLimit) {
			return relinked, nil
		}
		last := rows[len(rows)-1]
		rank := incidentSeverityRank(last.Severity)
		afterRank = &rank
		at := last.CreatedAt
		afterAt = &at
		id := last.ID
		afterID = &id
	}
}

func incidentSeverityRank(sev string) int32 {
	switch sev {
	case "critical":
		return 0
	case "high":
		return 1
	case "medium":
		return 2
	default:
		return 3
	}
}

var paymentCardLast4Shape = regexp.MustCompile(`^[0-9]{4}$`)

// stampPaymentCard copies the normalized card brand and last four digits from
// e onto p, matching payments.RecordAttempt's normalization without clearing
// fields already set on p.
func stampPaymentCard(p *gen.BillingPayment, e decline.Evidence) {
	if p == nil {
		return
	}
	if p.CardBrand == nil {
		if brand := strings.ToLower(strings.TrimSpace(e.CardBrand)); brand != "" {
			p.CardBrand = &brand
		}
	}
	if p.CardLast4 == nil {
		if last4 := strings.TrimSpace(e.CardLast4); paymentCardLast4Shape.MatchString(last4) {
			p.CardLast4 = &last4
		}
	}
}

// fillPaymentCardFromMethod fills any missing card brand or last four on p
// from its linked payment method, mirroring payments.RecordAttempt.
func fillPaymentCardFromMethod(ctx context.Context, q *gen.Queries, merchantID uuid.UUID, p *gen.BillingPayment) error {
	if p == nil || p.PaymentMethodID == nil || (p.CardBrand != nil && p.CardLast4 != nil) {
		return nil
	}
	pm, err := q.GetPaymentMethodByID(ctx, gen.GetPaymentMethodByIDParams{MerchantID: merchantID, ID: *p.PaymentMethodID})
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	if p.CardBrand == nil && pm.CardBrand != nil {
		if brand := strings.ToLower(strings.TrimSpace(*pm.CardBrand)); brand != "" {
			p.CardBrand = &brand
		}
	}
	if p.CardLast4 == nil && pm.CardLast4 != nil {
		if last4 := strings.TrimSpace(*pm.CardLast4); paymentCardLast4Shape.MatchString(last4) {
			p.CardLast4 = &last4
		}
	}
	return nil
}

func isBackfillInitialBill(bill observed.Bill, t RemoteTransaction) bool {
	if bill.Kind == "initial" {
		return true
	}
	if bill.Kind == observed.KindUnknown && t.PaymentMetadata != nil {
		if attr, ok := t.PaymentMetadata["nmi_attribution"].(string); ok && attr == "day0_standalone_sale" {
			return true
		}
	}
	return false
}

// recordBackfillInitialAttempt records a provider-observed initial subscription
// charge attempt (approved or declined) as kind='initial', card_entry='new'
// without setting renewal_due_at, so initial signups populate checkout/AVS/CVV
// analytics and Payments -> All/Succeeded without polluting renewal cycles.
func recordBackfillInitialAttempt(ctx context.Context, q *gen.Queries, sub *models.Subscription, t RemoteTransaction, amount int64, currency string, at time.Time, invoiceID, paymentID, paymentMethodID *uuid.UUID) error {
	if sub == nil || t.TransactionID == "" || at.IsZero() {
		return nil
	}
	if amount < 0 {
		amount = 0
	}
	owner := payments.OwnerOf(sub.CollectionPolicy)
	if paymentMethodID == nil {
		var err error
		paymentMethodID, err = subscriptions.PaymentMethodOf(ctx, q, sub)
		if err != nil {
			return err
		}
	}
	return payments.RecordAttempt(ctx, q, payments.Attempt{
		MerchantID:       sub.MerchantID,
		CustomerID:       sub.CustomerID,
		PSPID:            sub.PspID,
		Rail:             string(sub.Rail),
		Kind:             payments.AttemptKindInitial,
		Owner:            owner,
		NewCard:          true,
		ProviderSchedule: owner == payments.OwnerNMISchedule || owner == payments.OwnerProvider,
		ObservedVia:      payments.ObservedFrom(ctx, "pull"),
		Approved:         t.Success,
		Answer:           t.Evidence(string(sub.Rail)),
		TransactionID:    t.TransactionID,
		Amount:           amount,
		Currency:         currency,
		At:               at,
		SubscriptionID:   &sub.ID,
		InvoiceID:        invoiceID,
		PaymentID:        paymentID,
		PaymentMethodID:  paymentMethodID,
	})
}

func reversalSubject(rail models.Rail, transactionID string) string {
	return string(rail) + ":" + transactionID
}

func reversalKindFor(t TransactionType) (string, bool) {
	switch t {
	case TransactionTypeRefund:
		return payments.ReversalRefund, true
	case TransactionTypeChargeback:
		return payments.ReversalChargeback, true
	default:
		return "", false
	}
}

func reversalAmountIn(t RemoteTransaction, currency string) (int64, error) {
	amount, err := t.nativeIn(currency)
	if err != nil {
		return 0, err
	}
	if amount < 0 {
		amount = -amount
	}
	if amount <= 0 {
		return 0, errors.New("reversal amount must be positive")
	}
	return amount, nil
}

func reversalKey(transactionID, originalTransactionID, reversalKind string) string {
	if transactionID == originalTransactionID {
		return reversalKind + ":" + transactionID
	}
	return transactionID
}

func eligibleReversalOriginal(p *gen.BillingPayment, sub *models.Subscription, currency string, occurredAt time.Time, requireSub bool) bool {
	if p == nil || !payments.IsCharge(p) || p.Amount <= 0 {
		return false
	}
	if p.PspID == nil || *p.PspID != sub.PspID || p.CustomerID != sub.CustomerID {
		return false
	}
	if requireSub && (p.SubscriptionID == nil || *p.SubscriptionID != sub.ID) {
		return false
	}
	if currency != "" && !strings.EqualFold(currency, p.Currency) {
		return false
	}
	if !occurredAt.IsZero() && occurredAt.Before(p.OccurredAt) {
		return false
	}
	return true
}

// recordBackfillReversal links an NMI refund or chargeback observed during
// history backfill to its settled original charge and records the reversal
// idempotently via PaymentService.RecordObservedRefund. Returns created=true
// when a new reversal row was inserted, and linked=true when the reversal was
// matched (or already recorded) so pull.reversal.unlinked is not emitted.
func recordBackfillReversal(ctx context.Context, database *db.DB, sub *models.Subscription, t RemoteTransaction, now time.Time) (created, linked bool, reason string, err error) {
	reversalKind, ok := reversalKindFor(t.Type)
	if !ok || !t.Success || t.TransactionID == "" || t.OccurredAt.IsZero() {
		return false, false, "incomplete_reversal", nil
	}
	svc := payments.NewPaymentService(database, clockwork.NewFakeClockAt(now))
	pspCtx := db.WithPSPID(ctx, sub.PspID)
	origTxnID := strings.TrimSpace(t.OriginalTransactionID)
	currency := ledger.NormalizeCurrency(t.Currency)

	if origTxnID != t.TransactionID {
		existing, err := svc.GetByPSPTransactionID(pspCtx, sub.Rail, t.TransactionID)
		if err == nil && !payments.IsCharge(existing) {
			if existing.ReversalKind != nil && *existing.ReversalKind == reversalKind && payments.PaymentStatusSucceeded(payments.StatusOf(existing)) {
				return false, true, "", nil
			}
			return false, false, "reversal_conflict", nil
		} else if err != nil && !db.IsNotFound(err) {
			return false, false, "", err
		}
	}

	original, err := findReversalOriginal(ctx, database, svc, pspCtx, sub, t, origTxnID, currency)
	if err != nil {
		return false, false, "", err
	}
	if original == nil {
		return false, false, "original_sale_not_found", nil
	}
	amount, err := reversalAmountIn(t, original.Currency)
	if err != nil || amount > original.Amount {
		return false, false, "invalid_reversal_amount", nil
	}
	key := reversalKey(t.TransactionID, original.TransactionID, reversalKind)
	if existing, existErr := svc.GetByPSPTransactionID(pspCtx, sub.Rail, key); existErr == nil {
		if existing.RefundedPaymentID != nil && *existing.RefundedPaymentID == original.ID &&
			existing.Amount == -amount && existing.ReversalKind != nil && *existing.ReversalKind == reversalKind &&
			payments.PaymentStatusSucceeded(payments.StatusOf(existing)) {
			return false, true, "", nil
		}
		return false, false, "reversal_conflict", nil
	} else if !db.IsNotFound(existErr) {
		return false, false, "", existErr
	}
	meta := map[string]any{"reconcile_refund_backfill": true, "provider": string(sub.Rail)}
	if _, err := svc.RecordObservedRefund(ctx, original.ID, key, amount, reversalKind, t.OccurredAt.UTC(), meta); err != nil {
		if errors.Is(err, payments.ErrRefundReservationPending) {
			return false, false, "refund_reservation_pending", nil
		}
		if errors.Is(err, payments.ErrRefundExceedsPayment) {
			return false, false, "refund_exceeds_payment", nil
		}
		if errors.Is(err, payments.ErrMovementMismatch) {
			return false, false, "invalid_reversal_amount", nil
		}
		return false, false, "", err
	}
	return true, true, "", nil
}

func sortBackfillOrder(txns []RemoteTransaction) []int {
	order := make([]int, len(txns))
	for i := range order {
		order[i] = i
	}
	sort.SliceStable(order, func(a, b int) bool {
		x, y := txns[order[a]], txns[order[b]]
		if !x.OccurredAt.Equal(y.OccurredAt) {
			return x.OccurredAt.Before(y.OccurredAt)
		}
		if chargeAttempt(x.Type) != chargeAttempt(y.Type) {
			return chargeAttempt(x.Type)
		}
		return x.TransactionID < y.TransactionID
	})
	return order
}

func findReversalOriginal(ctx context.Context, database *db.DB, svc *payments.PaymentService, pspCtx context.Context, sub *models.Subscription, t RemoteTransaction, origTxnID, currency string) (*gen.BillingPayment, error) {
	if origTxnID != "" {
		cand, err := svc.GetByPSPTransactionID(pspCtx, sub.Rail, origTxnID)
		if db.IsNotFound(err) {
			return nil, nil
		}
		if err != nil {
			return nil, err
		}
		if eligibleReversalOriginal(cand, sub, currency, t.OccurredAt, false) {
			return cand, nil
		}
		return nil, nil
	}

	// Inline reversal without OriginalTransactionID: the charge shares the transaction id.
	if cand, err := svc.GetByPSPTransactionID(pspCtx, sub.Rail, t.TransactionID); err == nil {
		if eligibleReversalOriginal(cand, sub, currency, t.OccurredAt, false) {
			return cand, nil
		}
	} else if !db.IsNotFound(err) {
		return nil, err
	}

	// Fallback: unique eligible unreversed charge on the subscription (else standalone on the customer's PSP).
	chargeKind := "charge"
	rows, err := database.Gen(ctx).ListPaymentsPage(ctx, gen.ListPaymentsPageParams{
		MerchantID:     sub.MerchantID,
		CustomerID:     &sub.CustomerID,
		SubscriptionID: &sub.ID,
		Rail:           payments.RailPtr(sub.Rail),
		Kind:           &chargeKind,
		RowLimit:       100,
	})
	if err != nil {
		return nil, err
	}
	if match := pickUniqueReversalCandidate(rows, sub, t, currency, true); match != nil {
		return match, nil
	}
	if len(rows) > 0 {
		return nil, nil
	}
	custRows, err := database.Gen(ctx).ListPaymentsPage(ctx, gen.ListPaymentsPageParams{
		MerchantID: sub.MerchantID,
		CustomerID: &sub.CustomerID,
		Rail:       payments.RailPtr(sub.Rail),
		Kind:       &chargeKind,
		RowLimit:   100,
	})
	if err != nil {
		return nil, err
	}
	standalone := make([]gen.BillingPayment, 0, len(custRows))
	for i := range custRows {
		if custRows[i].SubscriptionID == nil {
			standalone = append(standalone, custRows[i])
		}
	}
	return pickUniqueReversalCandidate(standalone, sub, t, currency, false), nil
}

func pickUniqueReversalCandidate(rows []gen.BillingPayment, sub *models.Subscription, t RemoteTransaction, currency string, requireSub bool) *gen.BillingPayment {
	var exact, eligible []gen.BillingPayment
	for i := range rows {
		c := rows[i]
		if !eligibleReversalOriginal(&c, sub, currency, t.OccurredAt, requireSub) {
			continue
		}
		amount, err := reversalAmountIn(t, c.Currency)
		if err != nil || amount > c.Amount {
			continue
		}
		eligible = append(eligible, c)
		if c.Amount == amount {
			exact = append(exact, c)
		}
	}
	if len(exact) == 1 {
		return &exact[0]
	}
	if len(eligible) == 1 {
		return &eligible[0]
	}
	return nil
}

// evidenceStaleAction is the operator prose for a floored cancel.
func evidenceStaleAction(reason string) string {
	return "the evidence for this terminal cancel (" + reason + ") predates this deployment's first pull of the merchant, or carries no date at all, " +
		"so nothing we observed corroborates it — it arrived with the imported book. The subscription is parked as `unknown` with its access intact. " +
		"Verify it against the provider (a per-subscription probe re-decides it on evidence THIS deployment observed) before canceling anything"
}

// recordEvidenceStaleFinding persists the operator-facing record of a cancel
// the staleness floor withheld.
func recordEvidenceStaleFinding(ctx context.Context, q *gen.Queries, merchantID billing.MerchantID, provider Provider, subscriptionID, reason string) error {
	action := evidenceStaleAction(reason)
	_, err := incidents.Raise(ctx, q, incidents.Incident{Merchant: merchantID.UUID(), Type: string(FindingEvidenceStale),
		Subject: evidenceStaleSubjectKey(provider, subscriptionID), Action: action})
	if err != nil {
		return fmt.Errorf("persist evidence-staleness finding for %s: %w", subscriptionID, err)
	}
	return nil
}

// evidenceStaleSubjectKey is the stable identity of a floored cancel: one row
// per (provider, subscription), so re-runs update rather than pile up.
func evidenceStaleSubjectKey(provider Provider, subscriptionID string) string {
	return string(provider) + ":subscription:" + subscriptionID
}
