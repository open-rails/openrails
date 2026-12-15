package checkout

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
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/modules/invoices"
	solanamodule "github.com/open-rails/openrails/internal/modules/solana"
	solanatokens "github.com/open-rails/openrails/internal/modules/solana/tokens"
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
func (s *Collector) payInvoiceSolana(ctx context.Context, in InvoicePayInput) (InvoiceCharge, error) {
	return s.paySolana(ctx, in, invoicePayable(in.Invoice))
}

func (s *Collector) paySolana(ctx context.Context, in InvoicePayInput, target payable) (InvoiceCharge, error) {
	mid, err := merchant.Require(ctx)
	if err != nil {
		return InvoiceCharge{}, err
	}
	token := strings.ToUpper(strings.TrimSpace(in.Solana.TokenSymbol))
	attemptID := CollectionID(mid.UUID(), target.id, in.Key)
	prior, err := s.deps.db.Gen(ctx).GetCollection(ctx, gen.GetCollectionParams{MerchantID: mid.UUID(), ID: attemptID})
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
	options = FilterInvoiceOptions(options, OptionFilter{
		Discounted:    target.discountAmount > 0,
		Shipping:      target.shippingAmount > 0,
		Taxed:         target.taxAmount > 0,
		Credited:      target.creditedAmount > 0,
		ZeroRecurring: target.total == 0 && target.recurring,
	}, in.Prices)
	option, err := SolanaOption(options, in.Solana.PSPID)
	if err != nil {
		return InvoiceCharge{}, err
	}
	if target.recurring {
		if len(in.Prices) != 1 || target.discountAmount > 0 || target.shippingAmount > 0 || target.creditedAmount > 0 {
			return InvoiceCharge{}, invoices.ErrOptionMissing
		}
		return InvoiceCharge{}, s.startSolanaSubscribe(ctx, target, attemptID, option.PSPID, token, in.Prices[0], uuid.Nil)
	}
	return InvoiceCharge{}, s.startSolana(ctx, target, attemptID, option.PSPID, token, uuid.Nil)
}

// startSolana quotes the payable in the selected token. replaces identifies
// an earlier collection whose quote expired.
func (s *Collector) startSolana(ctx context.Context, target payable, attemptID, psp uuid.UUID, token string, replaces uuid.UUID) error {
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
func (s *Collector) openSolana(ctx context.Context, target payable, attemptID, psp uuid.UUID, state map[string]any, validUntil time.Time, replaces uuid.UUID) error {
	mid, err := merchant.Require(ctx)
	if err != nil {
		return err
	}
	reference, err := solanamodule.GenerateReference()
	if err != nil {
		return err
	}
	return s.deps.db.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		d := s.deps.db.NewWithPgxTx(tx)
		if target.session != nil {
			return s.openCheckoutSolana(ctx, d, mid.UUID(), target, attemptID, psp, reference, state, validUntil, replaces)
		}
		raw, err := json.Marshal(state)
		if err != nil {
			return err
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
		now := s.now()
		if replaces == uuid.Nil {
			if err := s.releaseLapsedCCBill(ctx, s.deps.db.NewWithPgxTx(tx), &current, now); err != nil {
				return err
			}
		}
		due := max(current.Total-current.CreditedAmount, 0)
		if current.AmountPaid != nil {
			due = max(current.Total-*current.AmountPaid-current.CreditedAmount, 0)
		}
		awaiting := current.PaymentStatus == string(billing.PaymentIntentRequiresAction)
		switch {
		case current.CollectionOwner != string(billing.InvoiceCollectionEngine):
			return invoices.ErrNotPayable
		case current.Status != string(billing.InvoiceOpen):
			return invoices.ErrNotPayable
		case due != target.total || current.Currency != target.currency:
			return invoices.ErrNotPayable
		case replaces == uuid.Nil && (current.PaymentStatus == string(billing.PaymentIntentProcessing) || awaiting):
			return invoices.ErrInProgress
		case replaces != uuid.Nil && (!awaiting || current.CollectionID == nil || *current.CollectionID != replaces):
			return invoices.ErrInProgress
		}
		if err := s.deps.invoices.StillBuyable(ctx, q, invoice, now); err != nil {
			return err
		}
		// The expired quote leaves first: an invoice has one live collection.
		if replaces != uuid.Nil {
			if _, err := q.CloseCollection(ctx, gen.CloseCollectionParams{MerchantID: mid.UUID(), ID: replaces, Status: models.OperationExpired, Reason: &requoted, Now: now}); err != nil {
				return err
			}
		}
		if err := q.CreateCollection(ctx, gen.CreateCollectionParams{ID: attemptID, MerchantID: mid.UUID(), CustomerID: invoice.CustomerID, InvoiceID: &invoice.ID,
			Rail: string(models.RailSolana), CollectionType: models.CollectionSolanaPay, Reference: &reference, Amount: target.total, Currency: current.Currency,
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

func (s *Collector) openCheckoutSolana(ctx context.Context, d *db.DB, merchantID uuid.UUID, target payable, attemptID, psp uuid.UUID, reference string, state map[string]any, validUntil time.Time, replaces uuid.UUID) error {
	q := d.Gen(ctx)
	now := s.now()
	var p gen.CreateCollectionParams
	if replaces == uuid.Nil {
		var err error
		p, err = s.lockPayable(ctx, d, merchantID, target, attemptID)
		if err != nil {
			return err
		}
	} else {
		if _, err := q.LockCustomerForSpend(ctx, gen.LockCustomerForSpendParams{MerchantID: merchantID, ID: target.customer}); err != nil {
			return err
		}
		current, err := q.LockCheckoutSession(ctx, gen.LockCheckoutSessionParams{MerchantID: merchantID, ID: target.id})
		if err != nil {
			return err
		}
		if current.Status != string(billing.CheckoutSessionOpen) || !current.ExpiresAt.After(now) {
			return ErrNotPayable
		}
		if current.CollectionID == nil || *current.CollectionID != replaces || current.PaymentStatus != string(billing.PaymentIntentRequiresAction) {
			return invoices.ErrInProgress
		}
		prior, err := q.GetCollection(ctx, gen.GetCollectionParams{MerchantID: merchantID, ID: replaces})
		if err != nil {
			return err
		}
		if prior.Status != models.OperationRequiresAction && prior.Status != models.OperationExpired {
			return invoices.ErrInProgress
		}
		if err := s.deps.invoices.CheckoutStillBuyable(ctx, q, current, target.session.Lines, now); err != nil {
			return err
		}
		if _, err := q.CloseCollection(ctx, gen.CloseCollectionParams{
			MerchantID: merchantID, ID: replaces, Status: models.OperationExpired, Reason: &requoted, Now: now,
		}); err != nil {
			return err
		}
		if current.CreditedAmount > 0 {
			draw := railStateText(prior.RailState, "credit_draw_attempt")
			if draw == "" {
				draw = replaces.String()
			}
			state["credit_draw_attempt"] = draw
		}
		p = gen.CreateCollectionParams{
			MerchantID: merchantID, CustomerID: target.customer, CheckoutSessionID: &current.ID,
			Amount: prior.Amount, Currency: prior.Currency, Now: now,
		}
	}
	raw, err := json.Marshal(state)
	if err != nil {
		return err
	}
	p.ID, p.Rail, p.CollectionType, p.PspID, p.RailState = attemptID, string(models.RailSolana), models.CollectionSolanaPay, psp, raw
	p.Reference, p.ExpiresAt = &reference, solanaSettleDeadline(validUntil)
	if err := openCollection(ctx, q, p, target); err != nil {
		return err
	}
	return s.setPayablePending(ctx, d, merchantID, target, attemptID, billing.PaymentIntentRequiresAction, now)
}

// quoteSolana prices total in token: what the wallet sends and to whom, until
// quote_expires_at. A mint with a transfer hook is refused: OpenRails builds
// the transfer and resolves no hook accounts.
func (s *Collector) quoteSolana(ctx context.Context, total int64, currency, token string) (map[string]any, time.Time, error) {
	if s.deps.solanaTransactions == nil {
		return nil, time.Time{}, fmt.Errorf("%w: solana is unavailable", ErrCollectionValidation)
	}
	rail, err := solanamodule.RequireSolanaRailConfig(ctx, s.deps.rails)
	if err != nil {
		return nil, time.Time{}, fmt.Errorf("%w: %w", ErrCollectionValidation, err)
	}
	if token == "" {
		return nil, time.Time{}, fmt.Errorf("%w: token_symbol is required", ErrCollectionValidation)
	}
	if rail.Solana == nil {
		return nil, time.Time{}, fmt.Errorf("%w: solana rail is not configured", ErrCollectionValidation)
	}
	cfg, ok := solanatokens.Accepted(string(rail.Solana.Environment))[token]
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
		info, err := solanamodule.RequireMintInfo(ctx, s.deps.solanaMintInfo, cfg.Mint)
		if err != nil {
			return nil, time.Time{}, fmt.Errorf("%w: %v", ErrCollectionValidation, err)
		}
		if !info.Hook.IsZero() {
			return nil, time.Time{}, fmt.Errorf("%w: %s has a transfer hook", ErrCollectionValidation, token)
		}
	}
	decimals, err := solanamodule.RequireMintDecimals(ctx, s.deps.solanaMints, cfg.Mint)
	if err != nil {
		return nil, time.Time{}, fmt.Errorf("%w: %v", ErrCollectionValidation, err)
	}
	quotedAt := s.now()
	quote, err := solanamodule.CalculateTokenQuote(ctx, s.logger(), token, cfg.Mint, decimals, moneyutil.Micros(total), currency, s.deps.fx, s.deps.tokenPrices, quotedAt)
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
func (s *Collector) invoiceSolanaAction(invoice *invoices.Invoice, attempt gen.BillingPaymentCollection) *billing.NextAction {
	return s.solanaAction(invoicePayable(invoice), attempt)
}

func (s *Collector) solanaAction(target payable, attempt gen.BillingPaymentCollection) *billing.NextAction {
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
func (s *Collector) InvoiceSolanaLabel(ctx context.Context, invoiceID uuid.UUID) (string, error) {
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
func (s *Collector) BuildInvoiceSolanaTransaction(ctx context.Context, invoiceID uuid.UUID, account string) (*solanamodule.PayTransactionResponse, error) {
	load := func() (payable, gen.BillingPaymentCollection, error) {
		invoice, attempt, err := s.solanaCollection(ctx, invoiceID)
		if err != nil {
			return payable{}, attempt, err
		}
		return invoicePayable(invoice), attempt, nil
	}
	return s.buildPayableSolanaTransaction(ctx, account, load)
}

// CheckoutSolanaLabel reads the checkout's frozen items for the wallet.
func (s *Collector) CheckoutSolanaLabel(ctx context.Context, id billing.CheckoutSessionID) (string, error) {
	target, _, err := s.checkoutSolanaCollection(ctx, id)
	return target.items, err
}

// BuildCheckoutSolanaTransaction gives a wallet its transaction or a
// replacement quote if the original reference has no transfer.
func (s *Collector) BuildCheckoutSolanaTransaction(ctx context.Context, id billing.CheckoutSessionID, account string) (*solanamodule.PayTransactionResponse, error) {
	return s.buildPayableSolanaTransaction(ctx, account, func() (payable, gen.BillingPaymentCollection, error) {
		return s.checkoutSolanaCollection(ctx, id)
	})
}

func (s *Collector) checkoutSolanaCollection(ctx context.Context, id billing.CheckoutSessionID) (payable, gen.BillingPaymentCollection, error) {
	session, err := s.sessions.Get(ctx, id, uuid.Nil)
	if errors.Is(err, ErrNotFound) {
		err = ErrCollectionNotFound
	}
	if err != nil {
		return payable{}, gen.BillingPaymentCollection{}, err
	}
	if session.Status == string(billing.CheckoutSessionComplete) {
		return payable{}, gen.BillingPaymentCollection{}, ErrCollectionAlreadyCompleted
	}
	if session.Status != string(billing.CheckoutSessionOpen) || session.PaymentStatus != string(billing.PaymentIntentRequiresAction) {
		return payable{}, gen.BillingPaymentCollection{}, ErrNotPayable
	}
	attempt, err := s.checkoutAttempt(ctx, session)
	if err != nil {
		return payable{}, gen.BillingPaymentCollection{}, err
	}
	if attempt == nil || attempt.Rail != string(models.RailSolana) {
		return payable{}, gen.BillingPaymentCollection{}, ErrCollectionNotSolana
	}
	return checkoutPayable(session), *attempt, nil
}

func (s *Collector) buildPayableSolanaTransaction(ctx context.Context, account string, load func() (payable, gen.BillingPaymentCollection, error)) (*solanamodule.PayTransactionResponse, error) {
	target, attempt, err := load()
	if err != nil {
		return nil, err
	}
	state, err := collectionRailState(&attempt)
	if err != nil {
		return nil, err
	}
	if quote, ok := solanaQuoteExpiresAt(state); ok && s.now().After(quote) && solanaSubscribes(state) {
		if err := s.reofferSolanaSubscribe(ctx, target, &attempt, state); err != nil {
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
			height, err := s.deps.solanaTransactions.FinalizedBlockHeight(ctx)
			if err != nil {
				return nil, err
			}
			if height <= uint64(max(*w.BuiltValidHeight, 0)) {
				return &solanamodule.PayTransactionResponse{TransactionBase64: w.Built,
					Message: solanamodule.PaymentInstructions(attempt.Amount, attempt.Currency, railStateText(attempt.RailState, "token_symbol"))}, nil
			}
		}
		if attempt.Reference != nil {
			landed, err := s.deps.solanaTransactions.ReferenceHasOurTransfer(ctx, *attempt.Reference, railStateText(attempt.RailState, "recipient"), railStateText(attempt.RailState, "token_mint"), attempt.ID)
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
		next := CollectionID(mid.UUID(), target.id, "requote:"+attempt.ID.String())
		if err := s.startSolana(ctx, target, next, attempt.PspID, railStateText(attempt.RailState, "token_symbol"), attempt.ID); err != nil && !errors.Is(err, invoices.ErrInProgress) {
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
func (s *Collector) solanaCollection(ctx context.Context, invoiceID uuid.UUID) (*invoices.Invoice, gen.BillingPaymentCollection, error) {
	if s.deps.invoices == nil {
		return nil, gen.BillingPaymentCollection{}, errors.New("invoices are unavailable")
	}
	mid, err := merchant.Require(ctx)
	if err != nil {
		return nil, gen.BillingPaymentCollection{}, err
	}
	invoice, err := s.deps.invoices.Get(ctx, invoiceID)
	if db.IsNotFound(err) || errors.Is(err, invoices.ErrNotFound) {
		return nil, gen.BillingPaymentCollection{}, ErrCollectionNotFound
	}
	if err != nil {
		return nil, gen.BillingPaymentCollection{}, err
	}
	if invoice.Status == string(billing.InvoicePaid) {
		return nil, gen.BillingPaymentCollection{}, ErrCollectionAlreadyCompleted
	}
	if !invoice.AwaitsCustomer() || invoice.CollectionID == nil {
		return nil, gen.BillingPaymentCollection{}, invoices.ErrNotPayable
	}
	attempt, err := s.deps.db.Gen(ctx).GetCollection(ctx, gen.GetCollectionParams{MerchantID: mid.UUID(), ID: *invoice.CollectionID})
	if err != nil {
		return nil, gen.BillingPaymentCollection{}, err
	}
	if attempt.Rail != string(models.RailSolana) {
		return nil, gen.BillingPaymentCollection{}, ErrCollectionNotSolana
	}
	return invoice, attempt, nil
}

// solanaInvoiceLive reports whether a transfer on session still pays its
// invoice: the invoice takes payment and session is its current collection.
func solanaInvoiceLive(ctx context.Context, d *db.DB, session *gen.BillingPaymentCollection) (bool, error) {
	mid, err := merchant.Require(ctx)
	if err != nil {
		return false, err
	}
	invoice, err := d.Gen(ctx).GetInvoice(ctx, gen.GetInvoiceParams{MerchantID: mid.UUID(), ID: *session.InvoiceID})
	if err != nil {
		return false, err
	}
	return invoice.Status == string(billing.InvoiceOpen) && invoice.CollectionID != nil && *invoice.CollectionID == session.ID, nil
}

// creditSolanaPayable records a verified transfer in the receipt transaction,
// its payment keeping the transfer's evidence.
func (s *Collector) creditSolanaPayable(ctx context.Context, d *db.DB, attempt *gen.BillingPaymentCollection, t solanamodule.ObservedTransfer, evidence map[string]any) (uuid.UUID, invoices.Outcome, error) {
	landed := s.now()
	if t.LandedAt != nil {
		landed = *t.LandedAt
	}
	payment := uuidutil.NewV7()
	charge := invoices.Charge{PaymentID: payment, OperationID: attempt.ID, PSPID: attempt.PspID, Rail: string(models.RailSolana),
		TransactionID: t.Signature, Amount: attempt.Amount, Currency: attempt.Currency, PurchasedAt: landed, Metadata: evidence}
	ctx = db.WithPSPID(ctx, attempt.PspID)
	if attempt.CheckoutSessionID != nil {
		outcome, err := s.sessions.Settle(ctx, d, *attempt.CheckoutSessionID, &charge)
		return payment, outcome, err
	}
	// A bill whose every line the customer owns by then closes holding it.
	outcome, err := s.deps.invoices.Paid(ctx, d, *attempt.InvoiceID, charge)
	return payment, outcome, err
}

// pollSolanaInvoiceNow asks the poller to read the collection's reference at
// once: the customer says the wallet sent the transfer. An unwatched one has
// nothing to read.
func (s *Collector) pollSolanaInvoiceNow(ctx context.Context, attempt gen.BillingPaymentCollection) error {
	now := s.now()
	if !attempt.NextAttemptAt.After(now) {
		return nil
	}
	return solanamodule.WakeWatch(ctx, s.deps.db.Gen(ctx), attempt.MerchantID, attempt.ID, now)
}

// railStateText is one text field of a collection's stored rail state.
func railStateText(raw []byte, key string) string {
	var state map[string]any
	if json.Unmarshal(raw, &state) != nil {
		return ""
	}
	return getStringField(state, key)
}
