package reconcile

import (
	"context"
	"encoding/json"
	"fmt"
	"strconv"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/accesslog"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/findings"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/paymentlog"
	"github.com/open-rails/openrails/internal/shared/uuidutil"
	"github.com/open-rails/openrails/internal/subscriptionlog"
)

// DestructiveRunKindPrune is this run kind's key in billing.maintenance_runs.
const DestructiveRunKindPrune = "prune"

// PruneParams bounds an `openrails prune` pass.
type PruneParams struct {
	Since time.Time
	Until time.Time
	// Apply=false is dry-run: discover + count, write nothing.
	Apply bool
	// ExpectedRows is the operator's typed confirmation — how many rows they
	// believe the pass will remove. REQUIRED with Apply: a bare boolean
	// authorises a number the operator never saw. A mismatch refuses before
	// anything is written.
	ExpectedRows *int
	// Actor is who asked for it; recorded on the run.
	Actor string
}

// PruneResult tallies one PSP's prune pass.
type PruneResult struct {
	// RunID identifies the maintenance record for an applied prune.
	RunID uuid.UUID
	// DeletedAt is the deleted_at of every row an applied prune hid, which
	// its run's affected records.
	DeletedAt              time.Time
	Subscriptions          int // soft-deleted (Apply) or would-delete (dry-run)
	SubscriptionsSkipped   int // excess but it granted access
	Payments               int
	PaymentsSkipped        int // excess but with protected dependents
	InvoiceAttempts        int // dependents soft-deleted with their subscription
	ProductAccess          int
	SubscriptionIDs        []uuid.UUID
	SkippedSubscriptionIDs []uuid.UUID
	PaymentIDs             []uuid.UUID
	SkippedPaymentIDs      []uuid.UUID
	SubscriptionSkipReason string
	PaymentSkipReason      string
}

// ErrPruneEmptyRemoteSet: a snapshot claimed prunable coverage but listed
// nothing, while local account-bound rows exist. An empty remote set is
// indistinguishable from a credential pointed at the wrong gateway account or a
// provider incident, so it never means "everything here is excess".
type ErrPruneEmptyRemoteSet struct {
	Domain    string
	LocalRows int
	AccountID string
	Provider  Provider
}

func (e *ErrPruneEmptyRemoteSet) Error() string {
	return fmt.Sprintf(
		"refusing to prune %s for %s account %s: the snapshot claimed complete coverage but listed ZERO %s while %d local rows are attributed to that account. "+
			"An empty remote set is indistinguishable from a misdeclared account_id, a credential rotated onto a sibling sub-account, or a provider incident — it never means 'prune everything'. "+
			"Re-run the pull and confirm the roster before pruning",
		e.Domain, e.Provider, e.AccountID, e.Domain, e.LocalRows)
}

// ErrPruneCountMismatch: the typed --expect-rows count disagrees with what
// the pass discovered. Nothing is written.
type ErrPruneCountMismatch struct {
	Expected int
	Found    int
}

func (e *ErrPruneCountMismatch) Error() string {
	return fmt.Sprintf("refusing to prune: --expect-rows says %d, this pass found %d. Re-run without --expect-rows to review the plan, then confirm the number it reports",
		e.Expected, e.Found)
}

// PrunePSPExcess fetches the bound account's current snapshot and prunes local
// mirror rows attributed to that PSP that are absent from it. It is
// account-bound and fails closed (a row whose PSP this pass did not pull is out
// of scope, never "maybe ours"):
//
//   - Eligible rows are soft-deleted and linked to the maintenance run.
//   - An empty remote set refuses, in the SQL and here, rather than matching
//     everything.
//   - Pending payments and chargebacks the snapshot cannot list are excluded.
//   - Applying requires a typed expected row count that must match.
//   - A subscription that granted access is skipped (removing it would
//     orphan its access; convergence revokes instead), as is a payment with
//     protected dependents (access, credit lot, refund, invoice attempt).
//
// Dry-run writes nothing. Must run merchant-scoped.
func PrunePSPExcess(ctx context.Context, database *db.DB, fetcher RailFetcher, provider Provider, binding PSPBinding, params PruneParams) (PruneResult, error) {
	var res PruneResult
	merchantID, err := merchant.Require(ctx)
	if err != nil {
		return res, err
	}
	mid := merchantID.UUID()

	snap, err := fetcher.Fetch(ctx, FetchParams{Since: params.Since, Until: params.Until, PspID: binding.ID.String()})
	if err != nil {
		return res, fmt.Errorf("fetch snapshot: %w", err)
	}
	if snap == nil {
		return res, fmt.Errorf("provider %s returned a nil snapshot", provider)
	}

	presentSubs := make([]string, 0, len(snap.Subscriptions))
	for i := range snap.Subscriptions {
		if id := snap.Subscriptions[i].RailSubscriptionID; id != "" {
			presentSubs = append(presentSubs, id)
		}
	}
	presentTxns := make([]string, 0, len(snap.Transactions))
	for i := range snap.Transactions {
		if id := snap.Transactions[i].TransactionID; id != "" {
			presentTxns = append(presentTxns, id)
		}
	}

	q := database.Gen(ctx)

	var since, until *time.Time
	if !params.Since.IsZero() {
		s := params.Since
		since = &s
	}
	if !params.Until.IsZero() {
		u := params.Until
		until = &u
	}

	// --- discovery (writes nothing) ---
	var excessSubs, excessPays []uuid.UUID

	// Subscriptions: head state — a roster lists every live sub.
	if snap.Coverage.CanPruneSubscriptions() {
		if len(presentSubs) == 0 {
			candidates, cerr := q.ListPSPSubscriptionCandidates(ctx, gen.ListPSPSubscriptionCandidatesParams{MerchantID: mid, PspID: binding.ID})
			if cerr != nil {
				return res, fmt.Errorf("list subscription prune candidates: %w", cerr)
			}
			if len(candidates) > 0 {
				return res, &ErrPruneEmptyRemoteSet{Domain: "subscriptions", LocalRows: len(candidates), AccountID: binding.AccountID, Provider: provider}
			}
		} else if excessSubs, err = q.ListExcessSubscriptionsForPSP(ctx, gen.ListExcessSubscriptionsForPSPParams{
			MerchantID: mid, PspID: binding.ID, PresentIds: presentSubs,
		}); err != nil {
			return res, fmt.Errorf("list excess subscriptions: %w", err)
		}
	} else {
		skipped, serr := q.ListPSPSubscriptionCandidates(ctx, gen.ListPSPSubscriptionCandidatesParams{MerchantID: mid, PspID: binding.ID})
		if serr != nil {
			return res, fmt.Errorf("list subscription prune skips: %w", serr)
		}
		res.SubscriptionsSkipped = len(skipped)
		res.SkippedSubscriptionIDs = append(res.SkippedSubscriptionIDs, skipped...)
		res.SubscriptionSkipReason = "snapshot_not_complete"
	}

	// Payments: windowed — a snapshot only proves absence inside its window.
	if canPruneTransactionWindow(snap.Coverage, params.Since, params.Until) {
		if len(presentTxns) == 0 {
			candidates, cerr := q.ListPSPPaymentCandidates(ctx, gen.ListPSPPaymentCandidatesParams{MerchantID: mid, PspID: binding.ID, Since: since, Until: until})
			if cerr != nil {
				return res, fmt.Errorf("list payment prune candidates: %w", cerr)
			}
			if len(candidates) > 0 {
				return res, &ErrPruneEmptyRemoteSet{Domain: "payments", LocalRows: len(candidates), AccountID: binding.AccountID, Provider: provider}
			}
		} else if excessPays, err = q.ListExcessPaymentsForPSP(ctx, gen.ListExcessPaymentsForPSPParams{
			MerchantID: mid, PspID: binding.ID, PresentTxns: presentTxns, Since: since, Until: until,
			CoversChargebacks: fetcher.Capabilities().Chargebacks,
		}); err != nil {
			return res, fmt.Errorf("list excess payments: %w", err)
		}
	} else {
		skipped, serr := q.ListPSPPaymentCandidates(ctx, gen.ListPSPPaymentCandidatesParams{MerchantID: mid, PspID: binding.ID, Since: since, Until: until})
		if serr != nil {
			return res, fmt.Errorf("list payment prune skips: %w", serr)
		}
		res.PaymentsSkipped = len(skipped)
		res.SkippedPaymentIDs = append(res.SkippedPaymentIDs, skipped...)
		res.PaymentSkipReason = "snapshot_not_complete"
	}

	// Partition excess into eligible vs entangled BEFORE any write, so the
	// operator's typed count is checked against the number actually at risk.
	var eligibleSubs []uuid.UUID
	for _, subID := range excessSubs {
		entangled, gerr := q.SubscriptionHasGrant(ctx, gen.SubscriptionHasGrantParams{MerchantID: mid, SubscriptionID: subID})
		if gerr != nil {
			return res, fmt.Errorf("subscription grant check %s: %w", subID, gerr)
		}
		if entangled {
			res.SubscriptionsSkipped++
			res.SkippedSubscriptionIDs = append(res.SkippedSubscriptionIDs, subID)
			continue
		}
		eligibleSubs = append(eligibleSubs, subID)
	}
	var eligiblePays []uuid.UUID
	for _, payID := range excessPays {
		protected, perr := q.PaymentHasProtectedDependents(ctx, gen.PaymentHasProtectedDependentsParams{MerchantID: mid, PaymentID: payID})
		if perr != nil {
			return res, fmt.Errorf("payment dependent check %s: %w", payID, perr)
		}
		if protected != nil && *protected {
			res.PaymentsSkipped++
			res.SkippedPaymentIDs = append(res.SkippedPaymentIDs, payID)
			continue
		}
		eligiblePays = append(eligiblePays, payID)
	}

	res.Subscriptions, res.SubscriptionIDs = len(eligibleSubs), eligibleSubs
	res.Payments, res.PaymentIDs = len(eligiblePays), eligiblePays

	if !params.Apply {
		return res, nil
	}

	// --- typed confirmation ---
	found := len(eligibleSubs) + len(eligiblePays)
	if params.ExpectedRows == nil {
		return res, fmt.Errorf("refusing to prune: applying requires --expect-rows. This pass found %d rows to prune; review the dry-run plan, then re-run with --expect-rows %d", found, found)
	}
	if *params.ExpectedRows != found {
		return res, &ErrPruneCountMismatch{Expected: *params.ExpectedRows, Found: found}
	}
	if found == 0 {
		return res, nil
	}

	// Open the maintenance record before writing.
	runID := uuidutil.NewV7()
	coverage, err := json.Marshal(snap.Coverage)
	if err != nil {
		return res, fmt.Errorf("marshal coverage proof: %w", err)
	}
	actor := params.Actor
	if actor == "" {
		actor = "unknown"
	}
	pspID := binding.ID
	expected := int64(found)
	note := fmt.Sprintf("openrails prune %s account %s", provider, binding.AccountID)
	if _, err := q.CreateDestructiveRun(ctx, gen.CreateDestructiveRunParams{
		ID: runID, MerchantID: mid, PspID: &pspID, Kind: DestructiveRunKindPrune,
		Actor: actor, Coverage: coverage, ExpectedRows: &expected, Note: &note,
	}); err != nil {
		return res, fmt.Errorf("open destructive run: %w", err)
	}
	res.RunID = runID

	now := time.Now().UTC().Truncate(time.Microsecond)
	res.DeletedAt = now
	for _, subID := range eligibleSubs {
		// Soft-delete the dependent mirror rows then the subscription
		// atomically, all at the run's one instant.
		if err := database.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
			tq := gen.New(tx)
			cs, e := tq.PruneSoftDeleteInvoiceAttemptsBySubscription(ctx, gen.PruneSoftDeleteInvoiceAttemptsBySubscriptionParams{MerchantID: mid, SubscriptionID: subID, Now: now})
			if e != nil {
				return e
			}
			ent, e := tq.PruneSoftDeleteAccessBySubscription(ctx, gen.PruneSoftDeleteAccessBySubscriptionParams{MerchantID: mid, SubscriptionID: subID, Now: now})
			if e != nil {
				return e
			}
			if e := accesslog.Changed(ctx, tq, mid, ent); e != nil {
				return e
			}
			if _, e := subscriptionlog.Write(ctx, tq, mid, []uuid.UUID{subID}, subscriptionlog.By(ctx, ""), func(q *gen.Queries) ([]gen.BillingSubscription, error) {
				return q.PruneSoftDeleteSubscriptionByID(ctx, gen.PruneSoftDeleteSubscriptionByIDParams{MerchantID: mid, ID: subID, Now: now})
			}); e != nil {
				return e
			}
			if e := prunedRecognisingSubscription(ctx, tq, mid, subID, runID); e != nil {
				return e
			}
			res.InvoiceAttempts += int(cs)
			res.ProductAccess += len(ent)
			return nil
		}); err != nil {
			return res, finishRunFailed(ctx, q, mid, runID, res, fmt.Errorf("prune excess subscription %s: %w", subID, err))
		}
	}
	for _, payID := range eligiblePays {
		payment, e := q.GetPaymentByID(ctx, gen.GetPaymentByIDParams{MerchantID: mid, ID: payID})
		if e == nil {
			_, e = q.PruneSoftDeletePaymentByID(ctx, gen.PruneSoftDeletePaymentByIDParams{MerchantID: mid, ID: payID, Now: now})
		}
		if e == nil {
			e = paymentlog.ChangedFrom(ctx, q, mid, payID, func(p *gen.BillingPayment) { *p = payment })
		}
		if e == nil {
			e = prunedBookedPayment(ctx, q, payment, runID)
		}
		if e != nil {
			return res, finishRunFailed(ctx, q, mid, runID, res, fmt.Errorf("prune excess payment %s: %w", payID, e))
		}
	}

	if _, err := q.FinishDestructiveRun(ctx, gen.FinishDestructiveRunParams{
		MerchantID: mid, ID: runID, Status: "completed", Now: time.Now().UTC(), Affected: affectedJSON(res),
	}); err != nil {
		return res, fmt.Errorf("close destructive run %s: %w", runID, err)
	}
	return res, nil
}

// prunedBookedPayment raises a finding for a pruned payment whose money the
// general ledger booked: its cash and any application stand until a person
// reverses them.
func prunedBookedPayment(ctx context.Context, q *gen.Queries, p gen.BillingPayment, runID uuid.UUID) error {
	booked, err := q.PaymentBookedCash(ctx, gen.PaymentBookedCashParams{MerchantID: p.MerchantID, CustomerID: p.CustomerID, Currency: p.Currency, PaymentID: p.ID.String()})
	if err != nil || !booked {
		return err
	}
	evidence, err := json.Marshal(map[string]any{"payment_id": billing.PaymentID(p.ID).String(), "run_id": runID.String(), "currency": p.Currency, "amount": strconv.FormatInt(p.Amount, 10)})
	if err != nil {
		return err
	}
	action := "The pruned payment's cash and its application remain in the general ledger. Review whether they need a reversal."
	_, err = findings.Raise(ctx, q, findings.Observation{MerchantID: p.MerchantID, FindingType: "books.payment.pruned",
		CauseKey: runID.String(), SubjectKey: "payment:" + p.ID.String(), Status: "requires_review", RecommendedAction: &action, Evidence: evidence})
	return err
}

// prunedRecognisingSubscription raises a finding for a pruned subscription
// whose revenue schedules keep recognising: a prune is no end of service.
func prunedRecognisingSubscription(ctx context.Context, q *gen.Queries, mid, subID, runID uuid.UUID) error {
	live, err := q.SubscriptionHasLiveSchedules(ctx, gen.SubscriptionHasLiveSchedulesParams{MerchantID: mid, SubscriptionID: subID})
	if err != nil || !live {
		return err
	}
	evidence, err := json.Marshal(map[string]any{"subscription_id": billing.SubscriptionID(subID).String(), "run_id": runID.String()})
	if err != nil {
		return err
	}
	action := "The pruned subscription's revenue schedules keep recognising. Review whether the service should end."
	_, err = findings.Raise(ctx, q, findings.Observation{MerchantID: mid, FindingType: "books.subscription.pruned",
		CauseKey: runID.String(), SubjectKey: "subscription:" + subID.String(), Status: "requires_review", RecommendedAction: &action, Evidence: evidence})
	return err
}

func affectedJSON(res PruneResult) []byte {
	affected := map[string]any{
		"subscriptions":    res.Subscriptions,
		"payments":         res.Payments,
		"invoice_attempts": res.InvoiceAttempts,
		"product_access":   res.ProductAccess,
	}
	if !res.DeletedAt.IsZero() {
		affected["deleted_at"] = res.DeletedAt
	}
	b, _ := json.Marshal(affected)
	return b
}

// finishRunFailed records the partial run and returns the original error.
func finishRunFailed(ctx context.Context, q *gen.Queries, merchantID, runID uuid.UUID, res PruneResult, cause error) error {
	if _, err := q.FinishDestructiveRun(ctx, gen.FinishDestructiveRunParams{
		MerchantID: merchantID, ID: runID, Status: "failed", Now: time.Now().UTC(), Affected: affectedJSON(res),
	}); err != nil {
		return fmt.Errorf("%w (and could not mark run %s failed: %v)", cause, runID, err)
	}
	return fmt.Errorf("%w (maintenance run %s)", cause, runID)
}

func canPruneTransactionWindow(coverage SnapshotCoverage, since, until time.Time) bool {
	if !coverage.CanPruneTransactions() {
		return false
	}
	return sameCoverageTime(coverage.TransactionWindowSince, since) &&
		sameCoverageTime(coverage.TransactionWindowUntil, until)
}

func sameCoverageTime(got *time.Time, want time.Time) bool {
	if got == nil || want.IsZero() {
		return false
	}
	return got.UTC().Equal(want.UTC())
}
