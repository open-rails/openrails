package pull

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"time"

	safecast "github.com/ccoveille/go-safecast/v2"
	"github.com/gagliardetto/solana-go/rpc"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/decline"
	"github.com/open-rails/openrails/internal/failpoint"
	"github.com/open-rails/openrails/internal/incidents"
	solanaint "github.com/open-rails/openrails/internal/integrations/solana"
	"github.com/open-rails/openrails/internal/logx"
	"github.com/open-rails/openrails/internal/modules/catalog"
	"github.com/open-rails/openrails/internal/modules/invoices"
	"github.com/open-rails/openrails/internal/modules/invoices/observed"
	"github.com/open-rails/openrails/internal/modules/merchantconfig"
	"github.com/open-rails/openrails/internal/modules/payments"
	"github.com/open-rails/openrails/internal/modules/solana/recurring"
	"github.com/open-rails/openrails/internal/modules/solana/solanasubs"
	solanatokens "github.com/open-rails/openrails/internal/modules/solana/tokens"
	"github.com/open-rails/openrails/internal/modules/subscriptions"
	"github.com/open-rails/openrails/internal/modules/tax"
	"github.com/open-rails/openrails/internal/shared/exthttp"
	"github.com/open-rails/openrails/internal/shared/uuidutil"
	"github.com/open-rails/openrails/internal/subscriptionlog"
)

// resolvedPlan is the per-subscription billing terms crankOne acts on: the
// on-chain pull amount + period + ghost-plan fingerprint, plus the fiat
// amount/currency recorded on renewal.
type resolvedPlan struct {
	priceID, productID    uuid.UUID
	description           string
	accessDurationHours   *int
	providerAccessDefault bool
	quantity              *int
	amountBaseUnits       uint64
	periodHours           uint64
	fingerprint           int64
	subtotal              int64
	fiatAmount            int64
	currency              string
	// retryAttempts is the case's charged declines so far, on the renewal
	// invoice.
	retryAttempts int
	// The subscription a failed pull is an attempt of.
	customerID, pspID uuid.UUID
	policy            models.CollectionPolicy
	periodEnd         *time.Time
}

// pendingChangeRecheck is how long a refused pull waits for the subscription's
// pending plan change to settle or be released.
const pendingChangeRecheck = 5 * time.Minute

// crankKind classifies a completed (error-free) crankOne for the intent ledger.
type crankKind int

const (
	crankSucceeded       crankKind = iota // pulled + renewed + advanced
	crankUnqualifiedPaid                  // paid on-chain without a qualified accepted receipt
	crankCanceled                         // delegate revoked → membership canceled (no dunning)
	crankDunned                           // recoverable decline → FailMembership + rescheduled
	crankGhostExpired                     // ghost plan: never pulled
	crankNotDue                           // not yet: the chain's clock is short of the period end, or a plan change is pending
	crankRetry                            // reverted for an operational reason: pull again, never dun
)

// crankOutcome is crankOne's classified result. signature is set on success
// (and, via the presubmit hook, durably recorded before submission).
type crankOutcome struct {
	kind      crankKind
	signature string
	reason    string
	evidence  map[string]any
	// retryAt is when a crankNotDue pull is tried again.
	retryAt time.Time
}

// crankOne runs the pull state machine for one subscription. presubmit
// durably records the signed tx signature before submission. memoLocalID (the
// pull intent id; Nil = unstamped) is stamped on the pull tx as its SPL Memo,
// so a chain reader can resolve the tx to the intent with no local send
// record. An error means the pull is unresolved (operational failure, or a
// landed pull whose local finalize failed; the recorded signature tells them
// apart); nil means the period resolved (see crankKind).
// retryNoted is the reason each pull last warned it retries for.
var retryNoted logx.States

// retryLevelFor logs a pull's retry once per reason: a warning when it
// changes, debug while it repeats.
func retryLevelFor(key uuid.UUID) func(string) slog.Level {
	return func(why string) slog.Level {
		if retryNoted.Changed(key, why) {
			return slog.LevelWarn
		}
		return slog.LevelDebug
	}
}

func (h *Handler) crankOne(ctx context.Context, row *models.SolanaSubscription, plan resolvedPlan, memoLocalID uuid.UUID, presubmit func(signature string, terminal solanaint.ChainTerminal) error) (out crankOutcome, err error) {
	merchantID := billing.MerchantID(row.MerchantID)
	// A pull retried for one reason warns once; a resolved one forgets it.
	retryKey := memoLocalID
	if retryKey == uuid.Nil {
		retryKey = row.SubscriptionID
	}
	retryLevel := retryLevelFor(retryKey)
	defer func() {
		if err == nil && out.kind != crankNotDue {
			retryNoted.Clear(retryKey)
		}
	}()

	amountBaseUnits := plan.amountBaseUnits
	periodHours := plan.periodHours
	if periodHours == 0 || periodHours > 24*366 {
		return crankOutcome{}, errors.New("invalid accepted Solana period duration")
	}
	fingerprint := plan.fingerprint

	// Ghost-plan guard: the plan was deleted + recreated at the same PDA. The
	// on-chain pull would fail PlanTermsMismatch; this episode ends unpulled.
	if fingerprint != 0 && row.PlanCreatedAtFingerprint != 0 && fingerprint != row.PlanCreatedAtFingerprint {
		h.Log.WarnContext(ctx, "Solana cranker: plan created_at fingerprint mismatch (ghost plan); not pulled", "subscription_pda", row.SubscriptionPDA)
		return crankOutcome{kind: crankGhostExpired, reason: "plan fingerprint mismatch (ghost plan); not pulled"}, nil
	}

	if presubmit == nil {
		return crankOutcome{}, errors.New("Solana pull requires its durable submission fence")
	}
	var submitted string
	sig, crankErr := h.Cranker.CrankWithPresubmit(ctx, merchantID, row, amountBaseUnits, memoLocalID, func(signature string, terminal solanaint.ChainTerminal) error {
		err := presubmit(signature, terminal)
		if err == nil {
			submitted = signature
		}
		return err
	})
	if crankErr != nil {
		// ClassifyCrankError maps the on-chain error onto the billing
		// decline-code vocabulary and an action. Devnet codes: Custom:400 =
		// period already paid (idempotent); token OwnerMismatch (Custom:4) =
		// delegate revoked (terminal); token InsufficientFunds (Custom:1) =
		// recoverable; RPC/gas = operational.
		cf := recurring.ClassifyCrankError(crankErr)
		if cf.Category == recurring.Operational {
			// RPC/network, the cranker wallet out of SOL gas, or a dropped
			// transaction: retry next run, NEVER dun — a shared outage would
			// wrongly past-due a merchant's whole book. Leave next_pull_at
			// unchanged so it stays due.
			h.Log.With(logx.Err(crankErr), "subscription_pda", row.SubscriptionPDA, "decline_code", string(cf.Code), "onchain_code", cf.OnChainCode).
				Log(ctx, retryLevel("operational"), "Solana cranker: operational pull failure; retry next run (no dunning)")
			return crankOutcome{}, crankErr
		}
		failed, verdict := checkSolanaSignature(ctx, h.Chain, submitted)
		if verdict != sigVerdictNotLanded {
			return crankOutcome{}, fmt.Errorf("refused pull has no qualified nonexecution receipt: %w", crankErr)
		}
		out, err := h.judgeRevert(ctx, row, plan, memoLocalID, failed, retryLevel)
		if err == nil && out.kind == crankRetry {
			return crankOutcome{}, errors.New(out.reason)
		}
		return out, err
	}

	return crankOutcome{kind: crankSucceeded, signature: sig}, nil
}

// judgeRevert applies what a finalized pull's revert proves. An operational
// refusal is pulled again (crankRetry); one before the chain's period end, or
// while a plan change is pending, waits (crankNotDue); a period already paid
// without a qualified receipt becomes unknown; a subscription canceled on
// chain ends; a subscriber's decline is dunned. crankOne judges a revert it
// reads final at once; Execute and Verify judge one that became final later.
func (h *Handler) judgeRevert(ctx context.Context, row *models.SolanaSubscription, plan resolvedPlan, memoLocalID uuid.UUID, failed *rpc.GetTransactionResult, retryLevel func(string) slog.Level) (crankOutcome, error) {
	raw, err := json.Marshal(failed.Meta.Err)
	if err != nil {
		return crankOutcome{}, fmt.Errorf("decode qualified pull failure: %w", err)
	}
	crankErr := fmt.Errorf("on-chain pull reverted: %s", raw)
	cf := recurring.ClassifyCrankError(crankErr)
	var chainAt *time.Time
	if failed.BlockTime != nil {
		at := failed.BlockTime.Time().UTC()
		chainAt = &at
	}
	llog := h.Log.With(logx.Err(crankErr), "subscription_pda", row.SubscriptionPDA, "decline_code", string(cf.Code), "onchain_code", cf.OnChainCode)
	switch cf.Category {
	case recurring.Operational:
		llog.Log(ctx, retryLevel("operational"), "Solana cranker: operational pull failure; retry next run (no dunning)")
		return crankOutcome{kind: crankRetry, reason: crankErr.Error()}, nil
	case recurring.AlreadyPaid:
		if chainAt != nil && chainAt.Before(row.NextPullAt) {
			// The chain's clock had not reached the period end: the paid
			// period is the one recorded. Pull again once it has.
			lag := row.NextPullAt.Sub(*chainAt)
			llog.Log(ctx, retryLevel("before period end"), "Solana cranker: pull reached the chain before its period end; retrying", "chain_lag", lag.String())
			return crankOutcome{kind: crankNotDue, reason: fmt.Sprintf("the chain's clock was %s short of the period end", lag),
				retryAt: h.now().Add(lag + solanasubs.PullMargin)}, nil
		}
		// A refused duplicate pull proves no money moved in this attempt.
		// It proves neither who paid the other transaction nor its accepted
		// agreement. Preserve uncertainty, expose it, and never invent cash
		// or move the paid period from the current catalog/clock.
		reason := "period already paid on-chain without a qualified accepted receipt; review the original episode"
		llog.WarnContext(ctx, reason)
		sub, err := subscriptions.NewSubscriptionRepo(h.DB).GetByID(ctx, row.SubscriptionID)
		if err != nil {
			return crankOutcome{}, err
		}
		if err := h.Lifecycle.ApplyLocalUnknown(ctx, h.DB, sub); err != nil {
			return crankOutcome{}, err
		}
		if err := incidents.RecordLedgerRepair(ctx, h.DB, h.now(), incidents.LedgerRepair{Provider: string(models.RailSolana),
			Operation: "solana_pull_receipt_required", IdempotencyKey: memoLocalID.String(), SubscriptionID: &row.SubscriptionID,
			Err: errors.New(reason), Metadata: map[string]any{"subscription_pda": row.SubscriptionPDA, "episode_at": row.NextPullAt}}); err != nil {
			return crankOutcome{}, err
		}
		return crankOutcome{kind: crankUnqualifiedPaid, reason: reason, evidence: map[string]any{"needs_qualification": true, "not_executed": true, "decline_code": string(cf.Code)}}, nil

	case recurring.Terminal:
		// The subscriber canceled in their wallet (cancel_subscription, or
		// the token delegate revoked): the paid period has ended, so cancel
		// and stop, never dun.
		// A plan change cancels the old subscription on chain too. While
		// one awaits its chain outcome this refusal is no cancellation.
		changing, err := solanasubs.PendingChanges(ctx, h.DB, row.SubscriptionID)
		if err != nil {
			return crankOutcome{}, fmt.Errorf("solana crank: read pending plan changes: %w", err)
		}
		if len(changing) > 0 {
			llog.Log(ctx, retryLevel("plan change pending"), "Solana cranker: pull refused while a plan change is pending; waiting for its chain outcome")
			return crankOutcome{kind: crankNotDue, reason: "a plan change of this subscription awaits its chain outcome",
				retryAt: h.now().Add(pendingChangeRecheck)}, nil
		}
		llog.WarnContext(ctx, "Solana cranker: terminal pull failure (canceled on-chain); canceling subscription (no dunning)")
		if err := h.recordPullAttempt(ctx, row, plan, memoLocalID, string(cf.Code), crankErr.Error()); err != nil {
			return crankOutcome{}, err
		}
		subID := row.SubscriptionID
		proc := models.RailSolana
		reason := fmt.Sprintf("%s (%s)", crankErr.Error(), cf.Code)
		if err := h.Lifecycle.CancelMembership(ctx, &subscriptions.CancelMembershipParams{
			Rail:           &proc,
			SubscriptionID: &subID,
			EndReason:      models.EndReasonUser,
			Reason:         &reason,
			RevokeAccess:   true,
		}); err != nil {
			return crankOutcome{}, fmt.Errorf("solana crank: cancel membership: %w", err)
		}
		return crankOutcome{
			kind:     crankCanceled,
			reason:   reason,
			evidence: map[string]any{"decline_code": string(cf.Code)},
		}, nil
	default:
		// Recoverable subscriber decline (insufficient USDC, etc.) ->
		// dunning, on the membership's retry schedule.
		llog.WarnContext(ctx, "Solana cranker: recoverable pull failure; routing to dunning")
		reason := crankErr.Error()
		code := string(cf.Code)
		subID := row.SubscriptionID
		if err := h.recordPullAttempt(ctx, row, plan, memoLocalID, code, reason); err != nil {
			return crankOutcome{}, err
		}
		if plan.periodEnd == nil {
			return crankOutcome{}, errors.New("Solana decline has no accepted paid boundary")
		}
		cycleHours, err := safecast.Convert[int](plan.periodHours)
		if err != nil {
			return crankOutcome{}, fmt.Errorf("solana crank: period hours out of range: %w", err)
		}
		start := plan.periodEnd.UTC()
		accepted := &subscriptions.RenewalTerms{Rail: models.RailSolana, PSPID: row.PspID, SubscriptionID: row.SubscriptionID,
			CustomerID: plan.customerID, FromPriceID: plan.priceID, FromProductID: plan.productID, PriceID: plan.priceID,
			ProductID: plan.productID, ProductName: plan.description, Amount: plan.fiatAmount, Currency: plan.currency,
			Quantity: plan.quantity, AccessDurationHours: plan.accessDurationHours, ProviderAccessDefault: plan.providerAccessDefault, PeriodStart: start, PeriodEnd: start.Add(time.Duration(cycleHours) * time.Hour)}
		// The declined period's renewal invoice carries the dunning case;
		// a later pull of it settles that invoice. Compute external tax
		// outside any Postgres transaction when opening a fresh renewal.
		subtotal := plan.subtotal
		if subtotal <= 0 {
			subtotal = plan.fiatAmount
		}
		renewal := invoices.Renewal{SubscriptionID: subID, CustomerID: plan.customerID,
			PriceID: plan.priceID, ProductID: plan.productID, Description: plan.description, Quantity: plan.quantity,
			Subtotal: subtotal, Amount: plan.fiatAmount, Currency: plan.currency,
			PeriodStart: accepted.PeriodStart, PeriodEnd: accepted.PeriodEnd, BillingIntervalHours: &cycleHours, AccessDurationHours: plan.accessDurationHours}
		if _, existingErr := h.DB.Gen(ctx).GetRenewalInvoice(ctx, gen.GetRenewalInvoiceParams{
			MerchantID:     row.MerchantID,
			SubscriptionID: subID,
			PeriodStartsAt: accepted.PeriodStart.UTC(),
		}); errors.Is(existingErr, pgx.ErrNoRows) {
			taxCalc, taxErr := h.resolveSettledPullTax(ctx, row.MerchantID, subID, plan.customerID, plan.priceID, plan.productID, plan.description, subtotal, plan.fiatAmount, plan.currency, plan.quantity, accepted.PeriodStart)
			if taxErr != nil {
				return crankOutcome{}, fmt.Errorf("solana crank: calculate renewal tax: %w", taxErr)
			}
			applyPullTaxToRenewal(&renewal, taxCalc)
			if renewal.TaxAmount == 0 && renewal.Subtotal != renewal.Amount {
				renewal.Subtotal = renewal.Amount
			}
		} else if existingErr != nil {
			return crankOutcome{}, fmt.Errorf("solana crank: lookup renewal invoice: %w", existingErr)
		}
		if err := h.DB.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
			_, err := invoices.OpenRenewal(ctx, h.DB.NewWithPgxTx(tx).Gen(ctx), row.MerchantID, renewal, h.now())
			return err
		}); err != nil {
			return crankOutcome{}, fmt.Errorf("solana crank: open the renewal invoice: %w", err)
		}
		if err := h.Lifecycle.FailMembership(ctx, &subscriptions.FailMembershipParams{
			Prepared:        accepted,
			Rail:            models.RailSolana,
			SubscriptionID:  &subID,
			FailureReason:   &reason,
			FailureCode:     &code,
			FailureID:       memoLocalID,
			AttemptRecorded: true,
		}); err != nil {
			return crankOutcome{}, fmt.Errorf("solana crank: fail membership: %w", err)
		}
		// The next pull is the case's next retry on the renewal invoice,
		// which FailMembership set from the merchant's current policy. None
		// means that failure ended it, or it waits past due for a person.
		if err := solanasubs.SchedulePull(ctx, h.DB, subID); err != nil {
			return crankOutcome{}, err
		}
		return crankOutcome{
			kind:     crankDunned,
			reason:   reason,
			evidence: map[string]any{"decline_code": code},
		}, nil
	}
}

// finalizePull is the renewal repair for a finalized on-chain pull: renew the
// membership window (payment row, period advance, notifications; idempotent
// on the tx signature) and schedule the next period's pull. Shared by the
// inline success path and the recorded-signature verify leg.
func (h *Handler) finalizePull(ctx context.Context, agreement *Agreement, receipt *recurring.PullReceipt, execution *observed.Execution) error {
	row := &agreement.Row
	ctx = db.WithPSPID(ctx, row.PspID)
	hours, err := safecast.Convert[int](agreement.PeriodHours)
	if err != nil {
		return err
	}
	payment := &gen.BillingPayment{CustomerID: agreement.CustomerID, SubscriptionID: &row.SubscriptionID, PspID: &row.PspID,
		Rail: new(string(models.RailSolana)), TransactionID: receipt.Signature, Amount: agreement.Amount,
		Currency: agreement.Currency, OccurredAt: receipt.PeriodStart,
	}
	subtotal := agreement.subtotal()
	seats := int64(subscriptions.SeatCount(agreement.Quantity))
	unit := subtotal / seats
	bill := &observed.Bill{Execution: execution, PSPID: row.PspID, CustomerID: agreement.CustomerID, SubscriptionID: &row.SubscriptionID,
		Owner: observed.OwnerEngine, Kind: "renewal", SourceKind: solanasubs.PullType, SourceKey: execution.IntentID.String(), ProviderReference: row.SubscriptionPDA,
		Currency: agreement.Currency, Total: agreement.Amount, PeriodStart: receipt.PeriodStart, PeriodEnd: receipt.PeriodEnd, DueAt: agreement.EpisodeAt,
		Payment: payment, Settled: true, SettlementSource: "cash",
		Lines: []observed.Line{{PriceID: &agreement.PriceID, ProductID: &agreement.ProductID, Description: agreement.Description,
			UnitAmount: unit, Amount: subtotal, Quantity: agreement.Quantity, BillingIntervalHours: &hours, AccessDurationHours: agreement.AccessDurationHours, ProviderAccessDefault: agreement.ProviderAccessDefault}},
	}
	// A period a declined pull dunned settles on its renewal invoice, keyed by
	// the due the agreement froze, not the instant the pull landed.
	if open, err := h.DB.Gen(ctx).LockSubscriptionCase(ctx, gen.LockSubscriptionCaseParams{MerchantID: row.MerchantID, SubscriptionID: row.SubscriptionID, DueAt: agreement.PreviousPeriodEnd.UTC()}); err == nil {
		bill.ExistingInvoiceID = &open.ID
	} else if !errors.Is(err, pgx.ErrNoRows) {
		return err
	}
	// Compute external tax (exclusive or inclusive per the merchant's tax
	// behavior) outside any Postgres transaction so invoice_tax_lines and
	// tax_commit capture the renewal's exact tax while keeping bill.Total equal
	// to the settled on-chain pull amount. Permanent non-retryable tax errors on
	// an already-settled on-chain pull fall back to zero tax so the subscriber's
	// paid renewal never deadlocks.
	if bill.ExistingInvoiceID == nil {
		taxCalc, err := h.resolveSettledPullTax(ctx, row.MerchantID, row.SubscriptionID, agreement.CustomerID, agreement.PriceID, agreement.ProductID, agreement.Description, subtotal, agreement.Amount, agreement.Currency, agreement.Quantity, receipt.PeriodStart)
		if err != nil {
			return fmt.Errorf("solana crank: calculate renewal tax: %w", err)
		}
		applyPullTaxToBill(bill, taxCalc)
		if bill.TaxAmount == 0 && len(bill.Lines) > 0 && bill.Lines[0].Amount != bill.Total {
			bill.Lines[0].Amount = bill.Total
			bill.Lines[0].UnitAmount = bill.Total / seats
		}
	}
	if err := h.Lifecycle.RenewMembership(ctx, &subscriptions.RenewMembershipParams{Rail: models.RailSolana, RailSubscriptionID: row.SubscriptionPDA,
		ProviderBill: bill, TransactionID: receipt.Signature, Amount: agreement.Amount, AmountProvided: true, Currency: agreement.Currency,
		CurrentPeriodStartsAt: &receipt.PeriodStart, CurrentPeriodEndsAt: &receipt.PeriodEnd, PurchasedAt: &receipt.PeriodStart}); err != nil {
		return fmt.Errorf("solana crank: settle verified pull: %w", err)
	}
	return solanasubs.SchedulePull(ctx, h.DB, row.SubscriptionID)
}

// resolveSettledPullTax calculates renewal tax matching the already-frozen
// (subtotal, total) pull amounts: exclusive tax when total == subtotal + tax,
// inclusive/zero tax when total == subtotal, falling back to inclusive on total
// if a tax rate shifted after signing or was capped at the on-chain ceiling.
func (h *Handler) resolveSettledPullTax(ctx context.Context, merchantID, subscriptionID, customerID, priceID, productID uuid.UUID, description string, subtotal, total int64, currency string, quantity *int, calculatedAt time.Time) (*tax.Calculation, error) {
	expectedExclusive := total - subtotal
	calc, err := resolvePullTaxWithFallback(ctx, h.Log, subscriptionID, total, func() (*tax.Calculation, error) {
		return h.calculatePullTax(ctx, merchantID, subscriptionID, customerID, priceID, productID, description, subtotal, currency, quantity, calculatedAt, "")
	})
	if err != nil || calc == nil {
		return calc, err
	}
	if calc.TaxAmount == expectedExclusive {
		return calc, nil
	}
	// Either the pull was capped at the on-chain Plan ceiling or external tax
	// rates shifted between freeze and finalize: evaluate inclusive tax on the
	// settled total so bill accounting stays exact.
	return resolvePullTaxWithFallback(ctx, h.Log, subscriptionID, total, func() (*tax.Calculation, error) {
		return h.calculatePullTax(ctx, merchantID, subscriptionID, customerID, priceID, productID, description, total, currency, quantity, calculatedAt, billing.TaxBehaviorInclusive)
	})
}

// calculatePullTax computes external tax for a Solana USDC recurring renewal
// outside any Postgres transaction using the merchant's configured tax behavior
// (or behaviorOverride when falling back to inclusive on a capped pull).
// Returns nil when the merchant has tax disabled (tax.mode = "none").
func (h *Handler) calculatePullTax(ctx context.Context, merchantID, subscriptionID, customerID, priceID, productID uuid.UUID, description string, amount int64, currency string, quantity *int, calculatedAt time.Time, behaviorOverride billing.TaxBehavior) (*tax.Calculation, error) {
	cfg, ok, err := merchantconfig.NewStore(h.DB).Get(ctx)
	if err != nil {
		return nil, fmt.Errorf("load merchant tax settings: %w", err)
	}
	if !ok || cfg.Tax.Mode == "" || cfg.Tax.Mode == billing.TaxModeNone {
		return nil, nil
	}
	q := h.DB.Gen(ctx)
	var (
		custAddr  *billing.TaxAddress
		custTaxID *billing.TaxID
		exempt    = billing.TaxExemptNone
	)
	if cust, err := q.GetCustomer(ctx, gen.GetCustomerParams{MerchantID: merchantID, ID: customerID}); err == nil {
		custAddr = tax.ParseStoredAddress(cust.TaxAddress)
		custTaxID = tax.TaxIDFromCustomer(cust.TaxIDType, cust.TaxIDValue)
		if e := billing.TaxExempt(cust.TaxExempt); e.Valid() {
			exempt = e
		}
	} else if !db.IsNotFound(err) {
		return nil, err
	}
	if custAddr == nil {
		if raw, err := q.GetSubscriptionLastInvoiceTaxAddress(ctx, gen.GetSubscriptionLastInvoiceTaxAddressParams{
			MerchantID:     merchantID,
			SubscriptionID: subscriptionID,
		}); err == nil && len(raw) > 0 {
			custAddr = tax.ParseStoredAddress(raw)
		} else if err != nil && !db.IsNotFound(err) {
			return nil, err
		}
	}
	var (
		productKey string
		taxCode    string
		publicID   billing.PriceID
	)
	if prod, err := q.GetProductByID(ctx, gen.GetProductByIDParams{MerchantID: merchantID, ID: productID}); err == nil {
		productKey = prod.Key
		if prod.TaxCode != nil {
			taxCode = *prod.TaxCode
		}
	} else if !db.IsNotFound(err) {
		return nil, err
	}
	if price, err := catalog.NewPriceService(h.DB).GetByID(ctx, priceID); err == nil {
		publicID = price.PublicID
	} else if !db.IsNotFound(err) {
		return nil, err
	}
	custName, custEmail := tax.LoadCustomerContact(ctx, q, merchantID, customerID)
	var extCalc billing.TaxCalculator
	if c, ok := h.DB.TaxCalculator().(billing.TaxCalculator); ok {
		extCalc = c
	}
	calc, err := tax.Calculate(ctx, q, h.Log, cfg.Tax, extCalc, tax.Input{
		MerchantID:           merchantID,
		CustomerID:           customerID,
		Currency:             currency,
		CalculatedAt:         calculatedAt,
		CustomerName:         custName,
		CustomerEmail:        custEmail,
		SettlementCurrency:   solanatokens.USDC,
		BehaviorOverride:     behaviorOverride,
		RequireInclusiveOnly: behaviorOverride == billing.TaxBehaviorInclusive,
		AllowMissingAddress:  true,
		Valuator:             tax.ValuatorFrom(h.DB.TaxValuator()),
		Address:              custAddr,
		CustomerTaxID:        custTaxID,
		TaxExempt:            exempt,
		Lines: []tax.LineInput{{
			Position:      0,
			ProductID:     productID,
			ProductKey:    productKey,
			PriceID:       publicID,
			TaxCode:       taxCode,
			Description:   description,
			Quantity:      subscriptions.SeatCount(quantity),
			TaxableAmount: amount,
		}},
	})
	if err != nil {
		return nil, err
	}
	if calc != nil && calc.TaxInclusiveAmount > amount {
		return nil, fmt.Errorf("%w: inclusive tax %d exceeds pull total %d", errPermanentPullTax, calc.TaxInclusiveAmount, amount)
	}
	return calc, nil
}

// errPermanentPullTax marks an unrecoverable tax calculation error (such as
// incoherent inclusive tax exceeding the settled pull total) that must not
// deadlock an already-settled on-chain renewal.
var errPermanentPullTax = errors.New("permanent pull tax calculation error")

func isPermanentPullTaxError(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, errPermanentPullTax) || exthttp.IsNonRetryable(err) {
		return true
	}
	return false
}

// resolvePullTaxWithFallback evaluates fn for a fixed-amount Solana pull and
// validates that any returned inclusive tax fits within amount. Permanent
// non-retryable tax errors degrade to zero tax with a warning log rather than
// deadlocking an already-settled renewal; transient retryable errors propagate
// so the intent worker retries cleanly.
func resolvePullTaxWithFallback(ctx context.Context, log *slog.Logger, subID uuid.UUID, amount int64, fn func() (*tax.Calculation, error)) (*tax.Calculation, error) {
	calc, err := fn()
	if err == nil && calc != nil && calc.TaxInclusiveAmount > amount {
		err = fmt.Errorf("%w: inclusive tax %d exceeds pull total %d", errPermanentPullTax, calc.TaxInclusiveAmount, amount)
	}
	if err != nil {
		if isPermanentPullTaxError(err) {
			if log != nil {
				log.WarnContext(ctx, "Solana cranker: permanent external tax error on recurring pull; settling with zero tax", "subscription_id", subID, "err", err)
			}
			return nil, nil
		}
		return nil, err
	}
	return calc, nil
}

func applyPullTaxToBill(bill *observed.Bill, calc *tax.Calculation) {
	if bill == nil || calc == nil {
		return
	}
	bill.TaxAmount = calc.TaxAmount
	bill.TaxInclusiveAmount = calc.TaxInclusiveAmount
	bill.TaxProvider = calc.Provider
	bill.TaxProviderKey = calc.ProviderKey
	bill.TaxBehavior = calc.Behavior
	bill.TaxValuation = calc.Valuation
	bill.TaxCalculationID = calc.CalculationID
	bill.TaxAddress = calc.Address
	bill.TaxExempt = calc.TaxExempt
	bill.CustomerTaxID = calc.CustomerTaxID
	bill.TaxLines = calc.Lines
	if len(bill.Lines) > 0 {
		bill.Lines[0].TaxAmount = calc.LineTaxAmounts[0]
		bill.Lines[0].TaxInclusiveAmount = calc.LineInclusiveTax[0]
	}
}

func applyPullTaxToRenewal(renewal *invoices.Renewal, calc *tax.Calculation) {
	if renewal == nil || calc == nil {
		return
	}
	renewal.TaxAmount = calc.TaxAmount
	renewal.TaxInclusiveAmount = calc.TaxInclusiveAmount
	renewal.TaxProvider = calc.Provider
	renewal.TaxProviderKey = calc.ProviderKey
	renewal.TaxBehavior = calc.Behavior
	renewal.TaxValuation = calc.Valuation
	renewal.TaxCalculationID = calc.CalculationID
	renewal.TaxAddress = calc.Address
	renewal.TaxExempt = calc.TaxExempt
	renewal.CustomerTaxID = calc.CustomerTaxID
	renewal.TaxLines = calc.Lines
}

// recordPullAttempt records a refused on-chain pull as its cycle's attempt:
// the cycle's rebill, or a dunning retry after an earlier failure. It is keyed
// on the pull's durable intent (one per subscription and pull slot), so a
// crank retried before the lifecycle applied the failure records nothing new.
// The failpoint after it lets tests crash there.
func (h *Handler) recordPullAttempt(ctx context.Context, row *models.SolanaSubscription, plan resolvedPlan, pullIntent uuid.UUID, code, text string) error {
	if plan.periodEnd == nil {
		return nil // no paid period: nothing came due
	}
	var intent *uuid.UUID
	if pullIntent != uuid.Nil {
		intent = &pullIntent
	}
	if err := payments.RecordAttempt(ctx, h.DB.Gen(ctx), payments.Attempt{
		MerchantID: row.MerchantID, CustomerID: plan.customerID, PSPID: plan.pspID, Rail: string(models.RailSolana),
		Kind: payments.RebillKind(false, plan.retryAttempts), Owner: payments.OwnerOf(plan.policy),
		Answer: decline.Evidence{Code: code, Text: text}, Amount: plan.fiatAmount, Currency: plan.currency, At: h.now(),
		SubscriptionID: &row.SubscriptionID, Renewal: &payments.RenewalAttempt{SubscriptionID: row.SubscriptionID, DueAt: *plan.periodEnd},
		ActionID: intent, Step: "pull",
	}); err != nil {
		return err
	}
	return failpoint.Hit(ctx, failpoint.Site{Point: failpoint.AfterAttempt, Kind: solanasubs.PullType, Operation: pullIntent, Subscription: row.SubscriptionID})
}

// resolvePlan loads the on-chain pull amount + period + fingerprint and the fiat
// amount/currency for the subscription's price.
func (h *Handler) resolvePlan(ctx context.Context, row *models.SolanaSubscription) (resolvedPlan, error) {
	subRepo := subscriptions.NewSubscriptionRepo(h.DB)
	sub, err := subRepo.GetByID(ctx, row.SubscriptionID)
	if err != nil {
		return resolvedPlan{}, fmt.Errorf("solana crank: load subscription: %w", err)
	}

	// A due scheduled change applies before the pull plan resolves: OpenRails
	// itself picks the amount withdrawn on-chain.
	if err := h.DB.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		d := h.DB.NewWithPgxTx(tx)
		repo := subscriptions.NewSubscriptionRepo(d)
		locked, err := repo.GetByIDForUpdate(ctx, sub.ID)
		if err != nil {
			return err
		}
		change := locked.Pending
		if !change.IsDue(h.now()) || change.FromPriceID != locked.PriceID {
			return nil
		}
		price, err := catalog.NewPriceService(d).GetByID(ctx, change.PriceID)
		if err != nil {
			return err
		}
		now := h.now()
		if err := subscriptions.ApplyChange(ctx, d, locked, now); err != nil {
			return err
		}
		q := d.Gen(ctx)
		by := subscriptionlog.By(ctx, "")
		factAt := now.UTC()
		if facts, ferr := q.ListSubscriptionFactsBySubscriptionIDs(ctx, gen.ListSubscriptionFactsBySubscriptionIDsParams{
			MerchantID:      locked.MerchantID,
			SubscriptionIds: []uuid.UUID{locked.ID},
		}); ferr == nil {
			for i := range facts {
				if facts[i].FactType == subscriptionlog.FactProviderTermsObserved {
					continue
				}
				if !facts[i].EffectiveAt.UTC().Before(factAt) {
					factAt = facts[i].EffectiveAt.UTC().Add(time.Microsecond)
				}
			}
		}
		priceID := price.ID
		productID := price.ProductID
		if err := subscriptionlog.AppendFact(ctx, q, subscriptionlog.FactParams{
			MerchantID:     locked.MerchantID,
			SubscriptionID: locked.ID,
			FactType:       subscriptionlog.FactPlanChanged,
			EffectiveAt:    factAt,
			ObservedAt:     now.UTC(),
			DedupeKey:      "solana_scheduled_change:" + locked.ID.String() + ":" + uuidutil.NewV7().String(),
			Source:         "system",
			PriceID:        &priceID,
			ProductID:      &productID,
			Payload: map[string]any{
				"price_id":                         price.ID,
				"product_id":                       price.ProductID,
				"quantity":                         subscriptions.CloneQuantity(locked.Quantity),
				"calendar_anchor_at":               locked.CalendarAnchorAt,
				"access_duration_hours_snapshot":   locked.AccessDurationHoursSnapshot,
				"provider_access_default_snapshot": locked.ProviderAccessDefaultSnapshot,
			},
		}); err != nil {
			return err
		}
		reprojNow := now.UTC()
		if factAt.After(reprojNow) {
			reprojNow = factAt
		}
		if _, err := subscriptions.ReprojectEngine(ctx, d, locked, reprojNow, by); err != nil {
			return err
		}
		sub = locked
		return nil
	}); err != nil {
		return resolvedPlan{}, fmt.Errorf("solana crank: apply the scheduled change: %w", err)
	}

	price, err := catalog.NewPriceService(h.DB).GetByID(ctx, sub.PriceID)
	if err != nil {
		return resolvedPlan{}, fmt.Errorf("solana crank: load price: %w", err)
	}
	c, _, err := subscriptions.CaseFor(ctx, h.DB, sub)
	if err != nil {
		return resolvedPlan{}, fmt.Errorf("solana crank: read the dunning case: %w", err)
	}
	retryAttempts := c.Declines
	if row.AmountBaseUnits == 0 {
		return resolvedPlan{}, fmt.Errorf("solana crank: invalid amount_base_units for plan %s", row.PlanPDA)
	}
	if row.PeriodHours == 0 {
		return resolvedPlan{}, fmt.Errorf("solana crank: invalid period_hours for plan %s", row.PlanPDA)
	}
	product, err := catalog.NewProductService(h.DB).GetByID(ctx, price.ProductID)
	if err != nil {
		return resolvedPlan{}, err
	}
	return resolvedPlan{
		priceID: price.ID, productID: price.ProductID, description: product.DisplayName,
		accessDurationHours: sub.AccessDurationHoursSnapshot, providerAccessDefault: sub.ProviderAccessDefaultSnapshot, quantity: subscriptions.CloneQuantity(sub.Quantity),
		amountBaseUnits: row.AmountBaseUnits,
		periodHours:     row.PeriodHours,
		fingerprint:     row.PlanCreatedAt,
		subtotal:        price.Amount,
		fiatAmount:      price.Amount,
		currency:        price.Currency,
		retryAttempts:   retryAttempts,
		customerID:      sub.CustomerID,
		pspID:           sub.PspID,
		policy:          sub.CollectionPolicy,
		periodEnd:       sub.CurrentPeriodEndsAt,
	}, nil
}
