package reconcile

import (
	"context"
	"encoding/json"
	"fmt"
	"github.com/jackc/pgx/v5"
	"github.com/open-rails/openrails/internal/logx"
	"github.com/open-rails/openrails/internal/modules/invoices/observed"
	"log/slog"
	"sort"
	"time"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/modules/money"
	"github.com/open-rails/openrails/internal/modules/payments"
	"github.com/open-rails/openrails/internal/modules/subscriptions"
)

// backfillSubscriptionPayments imports a subscription's provider-observed
// successful charges we are missing, idempotent by transaction id (ON CONFLICT
// DO NOTHING). Declines are attempts, not payments; refunds and chargebacks
// are never charge rows. Bounded to lookbackCap. Returns the count inserted.
func backfillSubscriptionPayments(ctx context.Context, database *db.DB, sub *models.Subscription, txns []RemoteTransaction, now time.Time, lookbackCap time.Duration) (int, error) {
	inserted := 0
	sink := declaredHistoryOf(ctx)
	refundGroups := map[string][]RemoteTransaction{}
	if sink != nil && sub.Rail == models.RailNMI {
		for _, t := range txns {
			if t.Success && t.Type == TransactionTypeRefund && t.OriginalTransactionID != "" && t.SubscriptionID == sub.RailSubscriptionID {
				refundGroups[t.OriginalTransactionID] = append(refundGroups[t.OriginalTransactionID], t)
			}
		}
	}
	// Oldest first: schedule receipts settle cycles in the order they ran.
	order := make([]int, len(txns))
	for i := range order {
		order[i] = i
	}
	sort.SliceStable(order, func(a, b int) bool {
		x, y := txns[order[a]], txns[order[b]]
		if !x.OccurredAt.Equal(y.OccurredAt) {
			return x.OccurredAt.Before(y.OccurredAt)
		}
		return x.TransactionID < y.TransactionID
	})
	for _, i := range order {
		t := &txns[i]
		if t.TransactionID == "" || t.OccurredAt.Before(now.Add(-lookbackCap)) {
			continue
		}
		if sink != nil && sub.Rail == models.RailNMI && t.Success && t.Type == TransactionTypeRefund && t.OriginalTransactionID != "" {
			continue
		}
		if t.StripeBill == nil && !chargeAttempt(t.Type) {
			if t.Type == TransactionTypeRefund || t.Type == TransactionTypeChargeback {
				recordUnlinkedReversalFinding(ctx, database.Log, database.Gen(ctx), sub, *t)
			}
			continue
		}
		// A Stripe decline is attempt history; its open invoice is the bill.
		if t.StripeBill == nil && t.Type == TransactionTypeDecline && sub.Rail == models.RailStripe {
			continue
		}
		var result observed.Result
		var receiptOutcomes map[string]DeclaredOutcome
		tracked := false
		if sink != nil {
			_, tracked = sink.outcomes[declaredReceiptKey(t.SubscriptionID, t.TransactionID)]
		}
		refunds := refundGroups[t.TransactionID]
		verify := sink != nil && sub.Rail == models.RailNMI && t.Success && (tracked || len(refunds) > 0)
		err := database.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
			d := database.NewWithPgxTx(tx)
			current, err := subscriptions.NewSubscriptionRepo(d).GetByIDForUpdate(ctx, sub.ID)
			if err != nil {
				return err
			}
			if t.StripeBill != nil {
				bill, _, err := subscriptions.StripeBillObservation(ctx, d, current, *t.StripeBill)
				if err != nil {
					return err
				}
				result, err = subscriptions.RecordStripeBill(ctx, d, current, *t.StripeBill, now)
				if err == nil {
					t.ObservedBill = &bill
				}
				return err
			}
			currency := money.NormalizeCurrency(t.Currency)
			if currency == "" {
				return fmt.Errorf("provider receipt %s has no billed currency", t.TransactionID)
			}
			amount, err := t.nativeIn(currency)
			if err != nil {
				return err
			}
			var next time.Time
			if t.NextBillingAt != nil {
				next = *t.NextBillingAt
			}
			receipt := observed.ScheduleReceipt{TransactionID: t.TransactionID, Amount: amount, Currency: currency, OccurredAt: t.OccurredAt, NextBillingAt: next, Approved: t.Success}
			history, err := observed.HistoricalBill(ctx, d, current, receipt)
			if err != nil {
				return err
			}
			if history.Skip {
				if verify {
					receiptOutcomes, err = recordDeclaredRefunds(ctx, d, current, *t, refunds, now)
				}
				return err
			}
			var bill observed.Bill
			if history.Bill != nil {
				recording, _ := ctx.Value(recordingDeclaredHistoryKey{}).(bool)
				if sink != nil && !recording {
					sink.add(current, *t)
					for _, r := range refunds {
						sink.add(current, r)
					}
					return nil
				}
				bill = *history.Bill
			} else if bill, err = observed.ScheduleBill(ctx, d, current, receipt); err != nil {
				return err
			}
			if t.Success {
				bill.Payment = &models.Payment{CustomerID: sub.CustomerID, SubscriptionID: &sub.ID, PspID: &sub.PspID, Rail: sub.Rail,
					TransactionID: t.TransactionID, Amount: amount, ListAmount: amount, Currency: currency, Status: payments.PaymentStatusSucceededValue,
					MoneyMovement: models.MoneyMovementRail, PurchasedAt: t.OccurredAt, CreatedAt: now, Metadata: subscriptions.WithPaidPeriod(t.PaymentMetadata, bill.PeriodStart)}
				// The sale names its vault: the customer's one card in it is
				// the card charged.
				if t.CustomerRef != "" {
					cards, err := d.Gen(ctx).ListCustomerCardsByRailCustomerRef(ctx, gen.ListCustomerCardsByRailCustomerRefParams{
						MerchantID: sub.MerchantID, PspID: sub.PspID, CustomerID: sub.CustomerID, RailCustomerRef: t.CustomerRef})
					if err != nil {
						return err
					}
					if len(cards) == 1 {
						bill.Payment.PaymentMethodID = &cards[0]
					}
				}
				bill.Settled, bill.SettlementSource = true, "cash"
			}
			if result, err = observed.Record(ctx, d, bill, now); err != nil {
				return err
			}
			if verify {
				receiptOutcomes, err = recordDeclaredRefunds(ctx, d, current, *t, refunds, now)
				if err != nil {
					return err
				}
			}
			// Settled history renews nothing: only a cycle bill is renewal evidence.
			if history.Bill == nil {
				t.ObservedBill = &bill
			}
			if result.Payment != nil {
				n, err := d.Gen(ctx).ResolveChargeAttribution(ctx, gen.ResolveChargeAttributionParams{MerchantID: sub.MerchantID, PspID: sub.PspID,
					TransactionID: t.TransactionID, PaymentID: result.Payment.ID, SubscriptionID: &sub.ID, Now: now})
				if err != nil || n == 0 {
					return err
				}
				// The charge is recorded: no "declared charge without a payment" stands.
				_, err = d.Gen(ctx).ResolveStandingFinding(ctx, gen.ResolveStandingFindingParams{MerchantID: sub.MerchantID,
					FindingType: FindingTransactionUnverified, SubjectKey: unverifiedTransactionSubject(t.TransactionID)})
				return err
			}
			return err
		})
		if err != nil {
			unresolved := &UnresolvedReceiptError{TransactionID: t.TransactionID, Err: err}
			if findingErr := recordUnresolvedReceipt(ctx, database.Gen(ctx), sub, unresolved); findingErr != nil {
				return inserted, fmt.Errorf("retain unresolved provider bill: %w", findingErr)
			}
			return inserted, unresolved
		}
		if receiptOutcomes != nil {
			code := DeclaredAlreadyPresent
			if result.PaymentCreated {
				code = DeclaredImported
			}
			receiptOutcomes[declaredReceiptKey(t.SubscriptionID, t.TransactionID)] = DeclaredOutcome{Code: code}
			for key, outcome := range receiptOutcomes {
				sink.outcomes[key] = outcome
			}
		}
		if result.PaymentCreated {
			inserted++
		}
	}
	return inserted, nil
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

func recordUnresolvedReceipt(ctx context.Context, q *gen.Queries, sub *models.Subscription, e *UnresolvedReceiptError) error {
	evidence, _ := json.Marshal(map[string]any{"transaction_id": e.TransactionID, "subscription_id": billing.SubscriptionID(sub.ID).String(), "error": e.Err.Error()})
	action := "Resolve the accepted provider bill or cycle evidence, then replay this observation. No collection or entitlement was inferred."
	_, err := q.UpsertReconciliationFinding(ctx, gen.UpsertReconciliationFindingParams{MerchantID: sub.MerchantID,
		PspID: &sub.PspID, FindingType: "pull.bill.unresolved", Source: pullSource(), SubjectKey: "receipt:" + e.TransactionID,
		Severity: "high", Status: "requires_review", RecommendedAction: &action, Evidence: evidence})
	return err
}

// chargeAttempt reports whether a mirrored transaction is a charge attempt
// (a sale, or its decline) — the only kinds a payment row records.
func chargeAttempt(t TransactionType) bool {
	return t == "" || t == TransactionTypeSale || t == TransactionTypeDecline
}

// recordUnlinkedReversalFinding surfaces a refund or chargeback the mirror
// could not attach to its original sale. Best-effort, like every finding.
func recordUnlinkedReversalFinding(ctx context.Context, logger *slog.Logger, q *gen.Queries, sub *models.Subscription, t RemoteTransaction) {
	action := fmt.Sprintf("a %s of %s (transaction %s) was reported for subscription %s without its original sale; record it against the sale it reverses", t.Type, t.formatAmount(), t.TransactionID, billing.SubscriptionID(sub.ID).String())
	if _, err := q.UpsertReconciliationFinding(ctx, gen.UpsertReconciliationFindingParams{
		MerchantID:        sub.MerchantID,
		FindingType:       string(FindingReversalUnlinked),
		SubjectKey:        string(sub.Rail) + ":" + t.TransactionID,
		Severity:          string(SeverityHigh),
		Status:            string(FindingStatusRequiresReview),
		RecommendedAction: &action,
		Source:            verificationSource(),
	}); err != nil {
		logger.ErrorContext(ctx, "reconcile backfill: could not persist the unlinked reversal finding", logx.Err(err), "transaction_id", t.TransactionID)
	}
}

// pullSource names a provider read as a pull.* finding's raiser.
func pullSource() *string {
	s := string(billing.ProposalSourcePull)
	return &s
}

// verificationSource names the by-id planes as a pull.* finding's raiser.
func verificationSource() *string {
	s := string(billing.ProposalSourceVerification)
	return &s
}

// evidenceStaleAction is the operator prose for a floored cancel.
func evidenceStaleAction(reason string) string {
	return "the evidence for this terminal cancel (" + reason + ") predates this deployment's first pull of the merchant, or carries no date at all, " +
		"so nothing we observed corroborates it — it arrived with the imported book. The subscription is parked as `unknown` with its access intact. " +
		"Verify it against the provider (a per-subscription probe re-decides it on evidence THIS deployment observed) before canceling anything"
}

// recordEvidenceStaleFinding persists the operator-facing record of a cancel
// the staleness floor withheld. Best-effort: the floor already acted in
// memory, and a failed write must never turn a safe outcome into an error that
// retries into an unsafe one.
func recordEvidenceStaleFinding(ctx context.Context, logger *slog.Logger, q *gen.Queries, merchantID billing.MerchantID, provider Provider, subscriptionID, reason string) {
	action := evidenceStaleAction(reason)
	if _, err := q.UpsertReconciliationFinding(ctx, gen.UpsertReconciliationFindingParams{
		MerchantID:        merchantID.UUID(),
		FindingType:       string(FindingEvidenceStale),
		SubjectKey:        evidenceStaleSubjectKey(provider, subscriptionID),
		Severity:          string(SeverityHigh),
		Status:            string(FindingStatusRequiresReview),
		RecommendedAction: &action,
		Source:            verificationSource(),
	}); err != nil {
		logger.ErrorContext(ctx, "reconcile: could not persist the evidence-staleness finding (the floor still held; the row is parked `unknown`)", logx.Err(err), "merchant_id", merchantID.String(), "rail", string(provider), "subscription_id", subscriptionID)
	}
}

// evidenceStaleSubjectKey is the stable identity of a floored cancel: one row
// per (provider, subscription), so re-runs update rather than pile up.
func evidenceStaleSubjectKey(provider Provider, subscriptionID string) string {
	return string(provider) + ":subscription:" + subscriptionID
}

// recordGuardFinding persists the operator-facing record of a pass-level guard
// that withheld cancellations. Best-effort: the guard already acted in memory,
// and a failed write must never turn a safe outcome into an error that retries
// into an unsafe one.
func recordGuardFinding(ctx context.Context, logger *slog.Logger, q *gen.Queries, merchantID billing.MerchantID, provider Provider, subject, reason string) {
	if _, err := q.UpsertReconciliationFinding(ctx, gen.UpsertReconciliationFindingParams{
		MerchantID:        merchantID.UUID(),
		FindingType:       string(FindingCancellationCapped),
		SubjectKey:        string(provider) + ":unknown_cohort:" + subject,
		Severity:          string(SeverityCritical),
		Status:            string(FindingStatusRequiresReview),
		RecommendedAction: &reason,
		Source:            verificationSource(),
	}); err != nil {
		logger.ErrorContext(ctx, "reconcile unknown: could not persist the guard finding (the guard still held; investigate the roster)", logx.Err(err), "merchant_id", merchantID.String(), "rail", string(provider), "guard", subject)
	}
}
