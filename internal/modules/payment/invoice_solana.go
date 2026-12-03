package payment

import (
	"context"
	"encoding/json"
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
	"github.com/open-rails/openrails/internal/integrations/solana"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/modules/checkout"
	"github.com/open-rails/openrails/internal/modules/invoices"
	solanamodule "github.com/open-rails/openrails/internal/modules/solana"
	"github.com/open-rails/openrails/internal/shared/moneyutil"
	"github.com/open-rails/openrails/internal/shared/uuidutil"
)

// An invoice paid from a Solana wallet: a Solana Pay transaction request. Paying
// opens a collection holding a quote in the token chosen and a reference; the
// invoice awaits the wallet (requires_action, next_action solana_pay). The
// wallet asks /v1/invoices/{id}/solana-pay for the transaction, OpenRails builds
// it for the collection (a fresh quote and collection once the quote expired), and
// the poller credits the transfer that lands on the reference: the invoice
// completes in that transaction.

// requoted closes a Solana collection whose quote a fresh one replaced.
var requoted = "a fresh quote replaced it"

// InvoiceSolana pays from a Solana wallet in TokenSymbol, through the Solana PSP
// named (zero: the only one that takes the invoice).
type InvoiceSolana struct {
	PSPID       uuid.UUID
	TokenSymbol string
}

// payInvoiceSolana opens the key's Solana collection on the invoice; a key
// already used answers where its collection stands.
func (s *CollectionService) payInvoiceSolana(ctx context.Context, in InvoicePayInput) (InvoiceCharge, error) {
	return s.paySolana(ctx, in, invoicePayable(in.Invoice))
}

func (s *CollectionService) paySolana(ctx context.Context, in InvoicePayInput, target payable) (InvoiceCharge, error) {
	mid, err := merchant.Require(ctx)
	if err != nil {
		return InvoiceCharge{}, err
	}
	token := strings.ToUpper(strings.TrimSpace(in.Solana.TokenSymbol))
	attemptID := CollectionID(mid.UUID(), target.id, in.Key)
	prior, err := s.db.Gen(ctx).GetCollection(ctx, gen.GetCollectionParams{MerchantID: mid.UUID(), ID: attemptID})
	switch {
	case err == nil:
		if prior.Rail != string(models.RailSolana) || !target.owns(prior) || !strings.EqualFold(railStateText(prior.RailState, "token_symbol"), token) ||
			(target.session != nil && in.Solana.PSPID != uuid.Nil && in.Solana.PSPID != pspOf(prior)) {
			return InvoiceCharge{}, fmt.Errorf("%w: %w", ErrCollectionConflict, billing.ErrIdempotencyKeyReused)
		}
		return InvoiceCharge{}, nil
	case !db.IsNotFound(err):
		return InvoiceCharge{}, err
	}
	options, err := s.InvoiceOptions(ctx, in.Prices, in.Products)
	if err != nil {
		return InvoiceCharge{}, err
	}
	option, err := SolanaOption(options, in.Solana.PSPID)
	if err != nil {
		return InvoiceCharge{}, err
	}
	if target.recurring {
		if len(in.Prices) != 1 {
			return InvoiceCharge{}, invoices.ErrOptionMissing
		}
		return InvoiceCharge{}, s.startSolanaSubscribe(ctx, target, attemptID, option.PSPID, token, in.Prices[0], uuid.Nil)
	}
	return InvoiceCharge{}, s.startSolana(ctx, target, attemptID, option.PSPID, token, uuid.Nil)
}

// startSolana quotes the payable in the selected token. replaces identifies
// an earlier collection whose quote expired.
func (s *CollectionService) startSolana(ctx context.Context, target payable, attemptID, psp uuid.UUID, token string, replaces uuid.UUID) error {
	if err := s.requireProviderWrites(ctx); err != nil {
		return err
	}
	state, quoteExpires, err := s.quoteSolana(ctx, target.total, target.currency, token)
	if err != nil {
		return err
	}
	return s.openSolana(ctx, target, attemptID, psp, state, quoteExpires, replaces)
}

// openSolana records a wallet collection with its frozen quote and reference.
func (s *CollectionService) openSolana(ctx context.Context, target payable, attemptID, psp uuid.UUID, state map[string]any, validUntil time.Time, replaces uuid.UUID) error {
	mid, err := merchant.Require(ctx)
	if err != nil {
		return err
	}
	reference, err := solana.GenerateReference()
	if err != nil {
		return err
	}
	raw, err := json.Marshal(state)
	if err != nil {
		return err
	}
	return s.db.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		d := s.db.NewWithPgxTx(tx)
		if target.session != nil {
			return s.openCheckoutSolana(ctx, d, mid.UUID(), target, attemptID, psp, reference, raw, validUntil, replaces)
		}
		invoice := target.invoice
		q := d.Gen(ctx)
		if _, err := q.LockCustomerForSpend(ctx, gen.LockCustomerForSpendParams{MerchantID: mid.UUID(), ID: invoice.CustomerID}); err != nil {
			return err
		}
		current, err := q.LockInvoice(ctx, gen.LockInvoiceParams{MerchantID: mid.UUID(), ID: invoice.ID})
		if err != nil {
			return err
		}
		now := s.now().UTC().Truncate(time.Microsecond)
		if replaces == uuid.Nil {
			if err := s.releaseLapsedCCBill(ctx, s.db.NewWithPgxTx(tx), &current, now); err != nil {
				return err
			}
		}
		awaiting := current.PaymentStatus == string(billing.PaymentIntentRequiresAction)
		switch {
		case current.CollectionOwner != string(billing.InvoiceCollectionEngine):
			return invoices.ErrNotPayable
		case current.Status != string(billing.InvoiceOpen):
			return invoices.ErrNotPayable
		case replaces == uuid.Nil && (current.PaymentStatus == string(billing.PaymentIntentProcessing) || awaiting):
			return invoices.ErrInProgress
		case replaces != uuid.Nil && (!awaiting || current.OperationID == nil || *current.OperationID != replaces):
			return invoices.ErrInProgress
		}
		if err := s.invoices.StillBuyable(ctx, q, invoice, now); err != nil {
			return err
		}
		// The expired quote leaves first: an invoice has one live collection.
		if replaces != uuid.Nil {
			if _, err := q.CloseCollection(ctx, gen.CloseCollectionParams{MerchantID: mid.UUID(), ID: replaces, Status: models.OperationExpired, Reason: &requoted, Now: now}); err != nil {
				return err
			}
		}
		if err := q.CreateCollection(ctx, gen.CreateCollectionParams{ID: attemptID, MerchantID: mid.UUID(), CustomerID: invoice.CustomerID, InvoiceID: &invoice.ID,
			Rail: string(models.RailSolana), IntentType: models.CollectionSolanaPay, Reference: &reference, Amount: current.Total, Currency: current.Currency,
			ExpiresAt: solanaSettleDeadline(validUntil), RailState: raw, PspID: psp, Now: now}); err != nil {
			return err
		}
		if n, err := q.StartInvoiceCollection(ctx, gen.StartInvoiceCollectionParams{MerchantID: mid.UUID(), ID: invoice.ID, OperationID: attemptID, PspID: psp, Now: now}); err != nil || n != 1 {
			return errors.Join(err, invoices.ErrNotPayable)
		}
		n, err := q.SetInvoicePending(ctx, gen.SetInvoicePendingParams{MerchantID: mid.UUID(), ID: invoice.ID, OperationID: attemptID, PaymentStatus: string(billing.PaymentIntentRequiresAction), Now: now})
		if err == nil && n != 1 {
			err = invoices.ErrNotPayable
		}
		return err
	})
}

func (s *CollectionService) openCheckoutSolana(ctx context.Context, d *db.DB, merchantID uuid.UUID, target payable, attemptID, psp uuid.UUID, reference string, raw []byte, validUntil time.Time, replaces uuid.UUID) error {
	q := d.Gen(ctx)
	now := s.now().UTC().Truncate(time.Microsecond)
	if replaces != uuid.Nil {
		if _, err := q.LockCustomerForSpend(ctx, gen.LockCustomerForSpendParams{MerchantID: merchantID, ID: target.customer}); err != nil {
			return err
		}
		current, err := q.LockCheckoutSession(ctx, gen.LockCheckoutSessionParams{MerchantID: merchantID, ID: target.id})
		if err != nil {
			return err
		}
		if current.Status != string(billing.CheckoutSessionOpen) || !current.ExpiresAt.After(now) {
			return checkout.ErrNotPayable
		}
		if current.OperationID == nil || *current.OperationID != replaces || current.PaymentStatus != string(billing.PaymentIntentRequiresAction) {
			return invoices.ErrInProgress
		}
		if _, err := q.CloseCollection(ctx, gen.CloseCollectionParams{
			MerchantID: merchantID, ID: replaces, Status: models.OperationExpired, Reason: &requoted, Now: now,
		}); err != nil {
			return err
		}
		if _, err := q.SetCheckoutPaymentFailed(ctx, gen.SetCheckoutPaymentFailedParams{
			MerchantID: merchantID, ID: target.id, OperationID: replaces, Now: now,
		}); err != nil {
			return err
		}
	}
	p, err := s.lockPayable(ctx, d, merchantID, target, now)
	if err != nil {
		return err
	}
	p.ID, p.Rail, p.IntentType, p.PspID, p.RailState = attemptID, string(models.RailSolana), models.CollectionSolanaPay, psp, raw
	p.Reference, p.ExpiresAt = &reference, solanaSettleDeadline(validUntil)
	if err := openCollection(ctx, q, p, target); err != nil {
		return err
	}
	return s.setPayablePending(ctx, d, merchantID, target, attemptID, billing.PaymentIntentRequiresAction, now)
}

// quoteSolana prices total in token: what the wallet sends and to whom, until
// quote_expires_at. A mint with a transfer hook is refused: OpenRails builds
// the transfer and resolves no hook accounts.
func (s *CollectionService) quoteSolana(ctx context.Context, total int64, currency, token string) (map[string]any, time.Time, error) {
	if s.solanaTransactionService == nil || s.solanaPayService == nil {
		return nil, time.Time{}, fmt.Errorf("%w: solana is unavailable", ErrCollectionValidation)
	}
	rail, err := solanamodule.RequireSolanaRailConfig(ctx, s.rails)
	if err != nil {
		return nil, time.Time{}, fmt.Errorf("%w: %w", ErrCollectionValidation, err)
	}
	if token == "" {
		return nil, time.Time{}, fmt.Errorf("%w: token_symbol is required", ErrCollectionValidation)
	}
	if rail.Solana == nil {
		return nil, time.Time{}, fmt.Errorf("%w: solana rail is not configured", ErrCollectionValidation)
	}
	cfg, ok := rail.Solana.Tokens[token]
	if !ok {
		return nil, time.Time{}, fmt.Errorf("%w: unsupported token %s", ErrCollectionValidation, token)
	}
	if err := solanamodule.ValidateQuoteCurrency(currency, token, cfg.Mint); err != nil {
		return nil, time.Time{}, fmt.Errorf("%w: %v", ErrCollectionValidation, err)
	}
	if !strings.EqualFold(token, "SOL") {
		if solanamodule.IsNativeSOLMint(cfg.Mint) {
			return nil, time.Time{}, fmt.Errorf("%w: non-SOL token cannot use native SOL mint", ErrCollectionValidation)
		}
		info, err := solanamodule.RequireMintInfo(ctx, s.solanaMintInfo, cfg.Mint)
		if err != nil {
			return nil, time.Time{}, fmt.Errorf("%w: %v", ErrCollectionValidation, err)
		}
		if !info.Hook.IsZero() {
			return nil, time.Time{}, fmt.Errorf("%w: %s has a transfer hook", ErrCollectionValidation, token)
		}
	}
	decimals, err := solanamodule.RequireMintDecimals(ctx, s.solanaMints, cfg.Mint)
	if err != nil {
		return nil, time.Time{}, fmt.Errorf("%w: %v", ErrCollectionValidation, err)
	}
	quotedAt := s.now().UTC()
	quote, err := solanamodule.CalculateTokenQuote(ctx, s.Log, token, cfg.Mint, decimals, moneyutil.Micros(total), currency, s.fxProvider, s.priceProvider, quotedAt)
	if err != nil {
		return nil, time.Time{}, fmt.Errorf("%w: failed to calculate solana token quote: %v", ErrCollectionValidation, err)
	}
	// The PSP's treasury is the Solana Pay recipient: the payment lands there.
	recipient := strings.TrimSpace(rail.AccountID)
	if recipient == "" {
		return nil, time.Time{}, fmt.Errorf("%w: the Solana PSP has no treasury", ErrCollectionValidation)
	}
	expires := quotedAt.Add(defaultCollectionTTL)
	state := map[string]any{"token_symbol": token, "token_mint": cfg.Mint, "token_decimals": strconv.Itoa(decimals), "recipient": recipient}
	if err := setSolanaQuoteState(state, quote.Units, quote.TokenPriceUSD, quote.FXRate, quote.FXCurrency, quote.QuotedAt, expires); err != nil {
		return nil, time.Time{}, err
	}
	return state, expires, nil
}

// invoiceSolanaAction is what the customer completes for a Solana collection: the
// Solana Pay transaction request their wallet opens, with the quote it pays.
func (s *CollectionService) invoiceSolanaAction(invoice *invoices.Invoice, attempt gen.BillingProviderIntent) *billing.NextAction {
	return s.solanaAction(invoicePayable(invoice), attempt)
}

func (s *CollectionService) solanaAction(target payable, attempt gen.BillingProviderIntent) *billing.NextAction {
	psp := billing.PSPID(pspOf(attempt))
	payload := map[string]string{
		"token_symbol":     railStateText(attempt.RailState, "token_symbol"),
		"token_mint":       railStateText(attempt.RailState, "token_mint"),
		"recipient":        railStateText(attempt.RailState, "recipient"),
		"quote_expires_at": railStateText(attempt.RailState, "quote_expires_at"),
	}
	if attempt.Reference != nil {
		payload["reference"] = *attempt.Reference
	}
	// A subscription pays its plan's amount every period_hours.
	if period := railStateText(attempt.RailState, "period_hours"); period != "" {
		payload["period_hours"] = period
		delete(payload, "recipient")
	}
	if units, err := strconv.ParseUint(railStateText(attempt.RailState, "token_amount"), 10, 64); err == nil {
		if decimals, err := strconv.Atoi(railStateText(attempt.RailState, "token_decimals")); err == nil {
			payload["token_amount"] = solanamodule.FormatBaseUnits(units, decimals)
		}
	}
	out := &billing.NextAction{Type: "solana_pay", PSPID: &psp, Transactions: []string{}, Payload: payload}
	if base := s.getAPIBaseURL(); base != "" {
		resource := "invoices"
		if target.session != nil {
			resource = "checkout-sessions"
		}
		link := "solana:" + base + "/v1/" + resource + "/" + target.publicID + "/solana-pay"
		out.URL = &link
	}
	return out
}

// InvoiceSolanaLabel is what a wallet shows before asking for the invoice's
// transaction: what the invoice buys.
func (s *CollectionService) InvoiceSolanaLabel(ctx context.Context, invoiceID uuid.UUID) (string, error) {
	invoice, attempt, err := s.solanaCollection(ctx, invoiceID)
	if err != nil {
		return "", err
	}
	if attempt.Status == models.OperationSucceeded {
		return "", ErrCollectionAlreadyCompleted
	}
	return invoice.Items(), nil
}

// BuildInvoiceSolanaTransaction answers a wallet's transaction request for the
// invoice: the one transaction of its Solana collection for account, after a
// fresh quote (a new collection) once its quote expired with nothing landed.
func (s *CollectionService) BuildInvoiceSolanaTransaction(ctx context.Context, invoiceID uuid.UUID, account string) (*solanamodule.PayTransactionResponse, error) {
	load := func() (payable, gen.BillingProviderIntent, error) {
		invoice, attempt, err := s.solanaCollection(ctx, invoiceID)
		if err != nil {
			return payable{}, attempt, err
		}
		return invoicePayable(invoice), attempt, nil
	}
	return s.buildPayableSolanaTransaction(ctx, account, load)
}

// CheckoutSolanaLabel reads the checkout's frozen items for the wallet.
func (s *CollectionService) CheckoutSolanaLabel(ctx context.Context, id billing.CheckoutSessionID) (string, error) {
	target, _, err := s.checkoutSolanaCollection(ctx, id)
	return target.items, err
}

// BuildCheckoutSolanaTransaction gives a wallet its transaction or a
// replacement quote if the original reference has no transfer.
func (s *CollectionService) BuildCheckoutSolanaTransaction(ctx context.Context, id billing.CheckoutSessionID, account string) (*solanamodule.PayTransactionResponse, error) {
	return s.buildPayableSolanaTransaction(ctx, account, func() (payable, gen.BillingProviderIntent, error) {
		return s.checkoutSolanaCollection(ctx, id)
	})
}

func (s *CollectionService) checkoutSolanaCollection(ctx context.Context, id billing.CheckoutSessionID) (payable, gen.BillingProviderIntent, error) {
	session, err := s.checkouts.Get(ctx, id, uuid.Nil)
	if errors.Is(err, checkout.ErrNotFound) {
		err = ErrCollectionNotFound
	}
	if err != nil {
		return payable{}, gen.BillingProviderIntent{}, err
	}
	if session.Status == string(billing.CheckoutSessionComplete) {
		return payable{}, gen.BillingProviderIntent{}, ErrCollectionAlreadyCompleted
	}
	if session.Status != string(billing.CheckoutSessionOpen) || session.PaymentStatus != string(billing.PaymentIntentRequiresAction) {
		return payable{}, gen.BillingProviderIntent{}, checkout.ErrNotPayable
	}
	attempt, err := s.checkoutAttempt(ctx, session)
	if err != nil {
		return payable{}, gen.BillingProviderIntent{}, err
	}
	if attempt == nil || attempt.Rail != string(models.RailSolana) {
		return payable{}, gen.BillingProviderIntent{}, ErrCollectionNotSolana
	}
	return checkoutPayable(session), *attempt, nil
}

func (s *CollectionService) buildPayableSolanaTransaction(ctx context.Context, account string, load func() (payable, gen.BillingProviderIntent, error)) (*solanamodule.PayTransactionResponse, error) {
	target, attempt, err := load()
	if err != nil {
		return nil, err
	}
	session, err := models.CollectionFromGen(attempt)
	if err != nil {
		return nil, err
	}
	if quote, ok := solanaQuoteExpiresAt(session); ok && s.now().After(quote) && solanaSubscribes(session) {
		if err := s.reofferSolanaSubscribe(ctx, target, session); err != nil {
			return nil, err
		}
		if _, attempt, err = load(); err != nil {
			return nil, err
		}
	} else if ok && s.now().After(quote) {
		// The transaction offered stays the one offered until the chain can
		// provably no longer include it: a fresh quote while it can still land
		// would leave the wallet two payable transactions.
		if w, err := solanamodule.WatchOf(attempt); err == nil && w.Built != "" && !w.Paid() {
			height, err := s.solanaTransactionService.FinalizedBlockHeight(ctx)
			if err != nil {
				return nil, err
			}
			if height <= uint64(max(*w.BuiltValidHeight, 0)) {
				return &solanamodule.PayTransactionResponse{TransactionBase64: w.Built,
					Message: solanamodule.PaymentInstructions(models.DerefInt64(attempt.Amount), models.DerefStr(attempt.Currency), railStateText(attempt.RailState, "token_symbol"))}, nil
			}
		}
		if session.Reference != nil {
			landed, err := s.solanaTransactionService.ReferenceHasOurTransfer(ctx, *session.Reference, railStateText(attempt.RailState, "recipient"), railStateText(attempt.RailState, "token_mint"), session.ID)
			if errors.Is(err, solanamodule.ErrReferenceUndetermined) {
				return nil, fmt.Errorf("%w: a transfer for this invoice may be in flight; try again shortly", ErrCollectionConflict)
			}
			if err != nil {
				return nil, err
			}
			if landed {
				return nil, fmt.Errorf("%w: a transfer for this invoice has landed and is being confirmed", ErrCollectionConflict)
			}
		}
		mid, err := merchant.Require(ctx)
		if err != nil {
			return nil, err
		}
		next := CollectionID(mid.UUID(), target.id, "requote:"+session.ID.String())
		if err := s.startSolana(ctx, target, next, session.PspID, railStateText(attempt.RailState, "token_symbol"), session.ID); err != nil && !errors.Is(err, invoices.ErrInProgress) {
			return nil, err
		}
		if _, attempt, err = load(); err != nil {
			return nil, err
		}
	}
	return s.BuildSolanaPayTransaction(ctx, attempt.ID, account)
}

// solanaCollection is the invoice and its current collection, which
// must be on Solana.
func (s *CollectionService) solanaCollection(ctx context.Context, invoiceID uuid.UUID) (*invoices.Invoice, gen.BillingProviderIntent, error) {
	if s.invoices == nil {
		return nil, gen.BillingProviderIntent{}, errors.New("invoices are unavailable")
	}
	mid, err := merchant.Require(ctx)
	if err != nil {
		return nil, gen.BillingProviderIntent{}, err
	}
	invoice, err := s.invoices.Get(ctx, invoiceID)
	if db.IsNotFound(err) || errors.Is(err, invoices.ErrNotFound) {
		return nil, gen.BillingProviderIntent{}, ErrCollectionNotFound
	}
	if err != nil {
		return nil, gen.BillingProviderIntent{}, err
	}
	if invoice.Status == string(billing.InvoicePaid) {
		return nil, gen.BillingProviderIntent{}, ErrCollectionAlreadyCompleted
	}
	if !invoice.AwaitsCustomer() || invoice.OperationID == nil {
		return nil, gen.BillingProviderIntent{}, invoices.ErrNotPayable
	}
	attempt, err := s.db.Gen(ctx).GetCollection(ctx, gen.GetCollectionParams{MerchantID: mid.UUID(), ID: *invoice.OperationID})
	if err != nil {
		return nil, gen.BillingProviderIntent{}, err
	}
	if attempt.Rail != string(models.RailSolana) {
		return nil, gen.BillingProviderIntent{}, ErrCollectionNotSolana
	}
	return invoice, attempt, nil
}

// solanaInvoiceLive reports whether a transfer on session still pays its
// invoice: the invoice takes payment and session is its current collection.
func solanaInvoiceLive(ctx context.Context, d *db.DB, session *models.Collection) (bool, error) {
	mid, err := merchant.Require(ctx)
	if err != nil {
		return false, err
	}
	invoice, err := d.Gen(ctx).GetInvoice(ctx, gen.GetInvoiceParams{MerchantID: mid.UUID(), ID: *session.InvoiceID})
	if err != nil {
		return false, err
	}
	return invoice.Status == string(billing.InvoiceOpen) && invoice.OperationID != nil && *invoice.OperationID == session.ID, nil
}

// creditSolanaPayable records a verified transfer in the receipt transaction,
// its payment keeping the transfer's evidence.
func (s *CollectionService) creditSolanaPayable(ctx context.Context, d *db.DB, attempt *models.Collection, t solanamodule.ObservedTransfer, evidence map[string]any) (uuid.UUID, invoices.Outcome, error) {
	landed := s.now().UTC()
	if t.LandedAt != nil {
		landed = *t.LandedAt
	}
	payment := uuidutil.NewV7()
	charge := invoices.Charge{PaymentID: payment, OperationID: attempt.ID, PSPID: attempt.PspID, Rail: string(models.RailSolana),
		TransactionID: t.Signature, Amount: *attempt.Amount, Currency: *attempt.Currency, PurchasedAt: landed, Metadata: evidence}
	ctx = db.WithPSPID(ctx, attempt.PspID)
	if attempt.CheckoutSessionID != nil {
		outcome, err := s.checkouts.Settle(ctx, d, *attempt.CheckoutSessionID, &charge)
		return payment, outcome, err
	}
	// A bill whose every line the customer owns by then closes holding it.
	outcome, err := s.invoices.Paid(ctx, d, *attempt.InvoiceID, charge)
	return payment, outcome, err
}

// pollSolanaInvoiceNow asks the poller to read the collection's reference at
// once: the customer says the wallet sent the transfer. An unwatched one has
// nothing to read.
func (s *CollectionService) pollSolanaInvoiceNow(ctx context.Context, attempt gen.BillingProviderIntent) error {
	return solanamodule.ScheduleWatch(ctx, s.db.Gen(ctx), attempt.MerchantID, attempt.ID, s.now())
}

// railStateText is one text field of a collection's stored rail state.
func railStateText(raw []byte, key string) string {
	var state map[string]any
	if json.Unmarshal(raw, &state) != nil {
		return ""
	}
	return getStringField(state, key)
}
