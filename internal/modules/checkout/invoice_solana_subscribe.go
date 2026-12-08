package checkout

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
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/modules/invoices"
	solanamodule "github.com/open-rails/openrails/internal/modules/solana"
	"github.com/open-rails/openrails/internal/modules/solana/recurring"
	"github.com/open-rails/openrails/internal/modules/solana/solanasubs"
	solanatokens "github.com/open-rails/openrails/internal/modules/solana/tokens"
	"github.com/open-rails/openrails/internal/modules/subscriptions"
	"github.com/open-rails/openrails/internal/shared/apperr"
	"github.com/open-rails/openrails/internal/shared/moneyutil"
	"github.com/open-rails/openrails/internal/shared/uuidutil"
)

// A Solana subscription is bought on an invoice of its one recurring line.
// Paying opens an attempt holding the price's plan terms and a reference; the
// wallet asks /v1/invoices/{id}/solana-pay for the subscribe transaction (the
// delegated approval and the first period's pull, merchant co-signed). Its
// landed first payment, found by the poller or named by confirm's signature,
// enrolls the subscription and completes the invoice in one transaction.

// solanaSubscribeFlow marks a Solana attempt that subscribes.
const solanaSubscribeFlow = "subscribe"

func solanaSubscribes(attempt *models.Collection) bool {
	return getStringField(attempt.RailState, "flow") == solanaSubscribeFlow
}

// startSolanaSubscribe opens an attempt for one recurring line at its exact
// taxed recurring total. The on-chain Plan PDA is resolved or lazily minted
// when the subscriber wallet requests the subscribe transaction.
func (s *Collector) startSolanaSubscribe(ctx context.Context, target payable, attemptID, psp uuid.UUID, token string, price *models.Price, replaces uuid.UUID) error {
	ctx = db.WithPSPID(ctx, psp)
	if err := s.requireProviderWrites(ctx); err != nil {
		return err
	}
	if err := s.solanaSignerAvailable(ctx); err != nil {
		return err
	}
	if !s.deps.solanaRecurringArmed() {
		return fmt.Errorf("%w: %v", ErrCollectionValidation, recurring.ErrNoCranker)
	}
	if _, err := s.deps.solanaPlanService.Publisher(ctx); err != nil {
		return fmt.Errorf("%w: %v", ErrCollectionValidation, err)
	}
	var quantity *int32
	var lines int
	if target.session != nil {
		lines = len(target.session.Lines)
		if lines == 1 {
			quantity = target.session.Lines[0].Quantity
		}
	} else {
		lines = len(target.invoice.Lines)
		if lines == 1 {
			quantity = target.invoice.Lines[0].Quantity
		}
	}
	if lines != 1 || (quantity != nil && *quantity != 1) || price == nil || target.total <= 0 || target.total != price.Amount+target.taxAmount ||
		target.discountAmount > 0 || target.shippingAmount > 0 || target.creditedAmount > 0 {
		return fmt.Errorf("%w: a Solana subscription is one seat of its plan", ErrCollectionValidation)
	}
	if !price.IsRecurring() || price.BillingIntervalHours == nil || *price.BillingIntervalHours <= 0 || *price.BillingIntervalHours > 8760 {
		return fmt.Errorf("%w: price has no valid Solana recurring interval", ErrCollectionValidation)
	}
	if !strings.EqualFold(price.Currency, "USD") {
		return fmt.Errorf("%w: recurring Solana subscriptions bill in USD", ErrCollectionValidation)
	}
	token = strings.ToUpper(strings.TrimSpace(token))
	if token == "" {
		token = solanatokens.USDC
	}
	if !recurring.IsRecurringStablecoinSymbol(token) {
		return fmt.Errorf("%w: token %s is not eligible for recurring Solana subscriptions", ErrCollectionValidation, token)
	}
	rail, err := solanamodule.RequireSolanaRailConfig(ctx, s.deps.rails)
	if err != nil {
		return fmt.Errorf("%w: %w", ErrCollectionValidation, err)
	}
	if rail.Solana == nil {
		return fmt.Errorf("%w: solana rail is not configured", ErrCollectionValidation)
	}
	treasury := strings.TrimSpace(rail.AccountID)
	if treasury == "" {
		return fmt.Errorf("%w: the Solana PSP has no treasury", ErrCollectionValidation)
	}
	cfg, ok := rail.Solana.Tokens[token]
	if !ok || strings.TrimSpace(cfg.Mint) == "" {
		return fmt.Errorf("%w: unsupported token %s", ErrCollectionValidation, token)
	}
	decimals, err := solanamodule.RequireMintDecimals(ctx, s.deps.solanaMints, cfg.Mint)
	if err != nil {
		return fmt.Errorf("%w: %v", ErrCollectionValidation, err)
	}
	amountBaseUnits, err := solanamodule.FiatMicrosToBaseUnitsAtPeg(moneyutil.Micros(target.total), token, decimals)
	if err != nil {
		return fmt.Errorf("%w: %v", ErrCollectionValidation, err)
	}
	periodHours := uint64(*price.BillingIntervalHours)
	validUntil := s.now().Add(defaultCollectionTTL)
	state := map[string]any{
		"flow":              solanaSubscribeFlow,
		"token_symbol":      token,
		"token_mint":        cfg.Mint,
		"token_decimals":    strconv.Itoa(decimals),
		"token_amount":      strconv.FormatUint(amountBaseUnits, 10),
		"quote_expires_at":  validUntil.Format(time.RFC3339),
		"mint_symbol":       token,
		"amount_base_units": strconv.FormatUint(amountBaseUnits, 10),
		"period_hours":      strconv.FormatUint(periodHours, 10),
		"treasury":          treasury,
	}
	return s.openSolana(ctx, target, attemptID, psp, state, validUntil, replaces)
}

// reofferSolanaSubscribe refreshes a quote once its previous wallet can no longer use it.
func (s *Collector) reofferSolanaSubscribe(ctx context.Context, target payable, expired *models.Collection) error {
	if getStringField(expired.RailState, "subscriber_wallet") != "" && expired.ExpiresAt != nil && !s.now().After(*expired.ExpiresAt) {
		return fmt.Errorf("%w: a subscription payment for this invoice may be in flight; try again shortly", ErrCollectionConflict)
	}
	var priceID uuid.UUID
	if target.session != nil && len(target.session.Lines) == 1 {
		priceID = target.session.Lines[0].PriceID
	} else if target.invoice != nil && len(target.invoice.Lines) == 1 && target.invoice.Lines[0].PriceID != nil {
		priceID = *target.invoice.Lines[0].PriceID
	}
	if priceID == uuid.Nil {
		return invoices.ErrNotPayable
	}
	price, err := s.deps.prices.GetByID(ctx, priceID)
	if err != nil {
		return err
	}
	mid, err := merchant.Require(ctx)
	if err != nil {
		return err
	}
	next := CollectionID(mid.UUID(), target.id, "requote:"+expired.ID.String())
	err = s.startSolanaSubscribe(ctx, target, next, expired.PspID, getStringField(expired.RailState, "token_symbol"), price, expired.ID)
	if errors.Is(err, invoices.ErrInProgress) {
		return nil
	}
	return err
}

// enrollSolanaInvoice enrolls the subscription the invoice's landed first payment
// opened and completes the invoice, in one transaction. A first payment landing
// late, for an invoice no longer taking it, or for a slot another membership
// took, is recorded for review.
func (s *Collector) enrollSolanaInvoice(ctx context.Context, attempt *models.Collection, signature string) error {
	if s.deps.solanaEnroll == nil || s.deps.invoices == nil || (attempt.InvoiceID == nil && attempt.CheckoutSessionID == nil) || attempt.Reference == nil {
		return fmt.Errorf("%w: solana recurring billing is not configured", ErrCollectionValidation)
	}
	mid, err := merchant.Require(ctx)
	if err != nil {
		return err
	}
	wallet := strings.TrimSpace(getStringField(attempt.RailState, "subscriber_wallet"))
	planPDA := strings.TrimSpace(getStringField(attempt.RailState, "plan_pda"))
	if wallet == "" || planPDA == "" {
		// No wallet asked for the transaction yet: nothing can have landed.
		return solanamodule.ErrSolanaSubscribePending
	}
	validUntil, _ := solanaQuoteExpiresAt(attempt)
	in := recurring.EnrollInput{
		MerchantID: mid, SubscriberWallet: wallet, Signature: strings.TrimSpace(signature), Reference: *attempt.Reference, ValidUntil: validUntil,
		PlanID: getUint64Field(attempt.RailState, "plan_id"), MintSymbol: getStringField(attempt.RailState, "mint_symbol"),
		AmountBaseUnits: getUint64Field(attempt.RailState, "amount_base_units"), PeriodHours: getUint64Field(attempt.RailState, "period_hours"),
		Owner: getStringField(attempt.RailState, "plan_owner"), Treasury: getStringField(attempt.RailState, "treasury"),
	}
	in.PlanCreatedAt, _ = strconv.ParseInt(getStringField(attempt.RailState, "plan_created_at"), 10, 64)
	review := solanamodule.LateSettlement{UserID: attempt.CustomerID.String(), SessionID: attempt.ID.String(), Currency: models.DerefStr(attempt.Currency),
		Token: in.MintSymbol, TokenAmount: in.AmountBaseUnits, ExpiresAt: validUntil}
	if attempt.Amount != nil {
		review.Amount = *attempt.Amount
	}
	ctx = db.WithPSPID(ctx, attempt.PspID)
	enrolled, err := s.deps.solanaEnroll.Verify(ctx, in)
	var late *recurring.LatePaymentError
	switch {
	case errors.Is(err, recurring.ErrPaymentNotLanded):
		return solanamodule.ErrSolanaSubscribePending
	case errors.As(err, &late):
		return errors.Join(err, solanamodule.RecordLateSettlement(ctx, s.deps.db, late.LandedAt, in.Reference, in.Signature, review))
	case err != nil:
		return err
	}
	err = s.deps.db.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		d := s.deps.db.NewWithPgxTx(tx)
		q := d.Gen(ctx)
		if _, err := q.LockCustomerForSpend(ctx, gen.LockCustomerForSpendParams{MerchantID: mid.UUID(), ID: attempt.CustomerID}); err != nil {
			return err
		}
		if attempt.CheckoutSessionID != nil {
			if _, err := checkoutTakesSolana(ctx, d, attempt); err != nil {
				return err
			}
			prior, err := q.GetCollection(ctx, gen.GetCollectionParams{MerchantID: mid.UUID(), ID: attempt.ID})
			if err != nil {
				return err
			}
			if prior.TransactionID != nil && *prior.TransactionID == enrolled.Signature && prior.PaymentID != nil {
				return nil
			}
		} else {
			invoice, err := q.LockInvoice(ctx, gen.LockInvoiceParams{MerchantID: mid.UUID(), ID: *attempt.InvoiceID})
			if err != nil {
				return err
			}
			if invoice.Status == string(billing.InvoicePaid) && invoice.CollectionID != nil && *invoice.CollectionID == attempt.ID {
				return nil
			}
			if live, err := solanaInvoiceLive(ctx, d, attempt); err != nil || !live {
				return errors.Join(err, errSolanaInvoiceClosed)
			}
		}
		// One landed payment settles one attempt, across merchants and PSPs.
		if err := d.RunInTx(ctx, func(ctx context.Context, _ pgx.Tx) error {
			return claimSolanaInvoice(ctx, d, attempt.ID, enrolled.Signature)
		}); err != nil {
			return err
		}
		sub := enrolled.Subscription
		payment := uuidutil.NewV7()
		charge := invoices.Charge{PaymentID: payment, OperationID: attempt.ID, PSPID: attempt.PspID, Rail: string(models.RailSolana),
			TransactionID: enrolled.Signature, Amount: *attempt.Amount, Currency: *attempt.Currency, PurchasedAt: enrolled.PeriodStart,
			// The enrollment's validation reads the subscription it opened.
			Metadata: map[string]any{"solana_subscription_pda": sub.SubscriptionPDA},
			Enrolled: &invoices.Enrolled{RailSubscriptionID: sub.SubscriptionPDA, PeriodStart: enrolled.PeriodStart, PeriodEnd: enrolled.PeriodEnd}}
		var outcome invoices.Outcome
		if attempt.CheckoutSessionID != nil {
			outcome, err = s.sessions.Settle(ctx, d, *attempt.CheckoutSessionID, &charge)
			if err == nil && outcome == invoices.OutcomeRefunded {
				return solanamodule.RecordOrphanedFirstPull(ctx, d, s.now(), enrolled.Signature, review)
			}
		} else {
			outcome, err = s.deps.invoices.Paid(ctx, d, *attempt.InvoiceID, charge)
			if err == nil && outcome == invoices.OutcomeRefunded {
				return solanamodule.RecordOrphanedFirstPull(ctx, d, s.now(), enrolled.Signature, review)
			}
		}
		if err != nil {
			return err
		}
		if outcome != invoices.OutcomePaid {
			return fmt.Errorf("collection %s did not settle its Solana subscription: %s", attempt.ID, outcome)
		}
		paid, err := q.GetPaymentByID(ctx, gen.GetPaymentByIDParams{MerchantID: mid.UUID(), ID: payment})
		if err != nil {
			return err
		}
		if paid.SubscriptionID == nil {
			return fmt.Errorf("collection %s names no subscription", attempt.ID)
		}
		return solanasubs.Enroll(ctx, d, *paid.SubscriptionID, sub.SubscriberWallet, sub.PlanPDA, sub.PlanCreatedAtFingerprint, s.now())
	})
	if subscriptions.IsMembershipSlotTaken(err) || errors.Is(err, errSolanaInvoiceClosed) {
		return errors.Join(err, solanamodule.RecordOrphanedFirstPull(ctx, s.deps.db, s.now(), enrolled.Signature, review))
	}
	return err
}

// confirmInvoiceSolana reads the chain for the invoice's Solana attempt now. A
// subscription's first payment named by signature enrolls at once; anything
// else is the poller's next read.
func (s *Collector) confirmInvoiceSolana(ctx context.Context, row gen.BillingPaymentCollection, signature string) error {
	attempt, err := models.CollectionFromGen(row)
	if err != nil {
		return err
	}
	if signature == "" || !solanaSubscribes(attempt) {
		return s.pollSolanaInvoiceNow(ctx, row)
	}
	err = s.enrollSolanaInvoice(ctx, attempt, signature)
	var late *recurring.LatePaymentError
	switch {
	case err == nil:
		return nil
	case errors.Is(err, solanamodule.ErrSolanaSubscribePending):
		return s.pollSolanaInvoiceNow(ctx, row)
	case errors.Is(err, recurring.ErrPaymentUnverified):
		return apperr.Invalidf("signature is not this invoice's payment").WithParam("signature")
	case errors.As(err, &late):
		return apperr.Conflictf("the payment landed after the invoice's offer expired; it is held for review")
	case errors.Is(err, errSolanaSettlementClaimed):
		return apperr.Conflictf("the transaction pays another invoice")
	case subscriptions.IsMembershipSlotTaken(err), errors.Is(err, errSolanaInvoiceClosed):
		return apperr.Conflictf("the invoice no longer takes this payment; it is held for review")
	}
	return err
}

// errSolanaInvoiceClosed: the invoice no longer takes the attempt's payment.
var errSolanaInvoiceClosed = errors.New("solana: the invoice no longer takes this payment")
