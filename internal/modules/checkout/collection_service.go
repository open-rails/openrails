package checkout

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	solanago "github.com/gagliardetto/solana-go"
	"github.com/google/uuid"
	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/catalog"
	"github.com/open-rails/openrails/internal/controls"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/integrations/vault"
	"github.com/open-rails/openrails/internal/merchant"
	solanamodule "github.com/open-rails/openrails/internal/modules/solana"
	"github.com/open-rails/openrails/internal/modules/solana/recurring"
	"github.com/open-rails/openrails/internal/rails"
	"github.com/open-rails/openrails/internal/shared/apperr"
)

const (
	defaultCollectionTTL = 15 * time.Minute
)

// IdempotencyLease is how long a silent purchase request keeps its claim.
// The owner renews it every quarter lease while it works, so only a dead
// owner's claim lapses, never a slow provider call's (xs-007 row 39).
// IdempotencyTTL is how long a completed request replays its response.
const (
	IdempotencyLease = 30 * time.Second
	IdempotencyTTL   = 24 * time.Hour
)

func (s *Collector) requireArmed(ctx context.Context, target railTarget) error {
	mid, err := merchant.Require(ctx)
	if err != nil {
		return err
	}
	var reg *rails.Registry
	if s != nil && s.deps != nil {
		reg = s.deps.railsRegistry
	}
	checker, ok := rails.As[rails.WriteReadinessChecker](reg, models.Rail(target.Rail))
	if !ok || target.Scope == nil {
		if target.Rail == string(models.RailStripe) {
			return errors.New("Stripe card sales are not configured")
		}
		return fmt.Errorf("NMI provider '%s' is not configured", target.PSP)
	}
	pspTarget := pspTargetFromScope(mid, *target.Scope)
	armed, err := checker.CheckArmed(ctx, pspTarget)
	if err != nil {
		if target.Rail == string(models.RailStripe) {
			return fmt.Errorf("Stripe provider '%s' is not configured", target.PSP)
		}
		return fmt.Errorf("NMI provider '%s' is not configured: %w", target.PSP, err)
	}
	if !armed {
		if target.Rail == string(models.RailStripe) {
			return fmt.Errorf("Stripe provider '%s' is not configured", target.PSP)
		}
		return fmt.Errorf("NMI provider '%s' is not configured", target.PSP)
	}
	return nil
}

func (s *Collector) requireProviderWrites(ctx context.Context) error {
	if s == nil || s.deps == nil {
		return ErrProviderWritesDisabled
	}
	mid, err := merchant.Require(ctx)
	if err != nil {
		return err
	}
	return refuseWhileReadOnly(ctx, s.deps.db, mid.UUID())
}

// ErrProviderWritesDisabled refuses a payment while the merchant's provider
// writes are off. Customers see it, so it never carries staff's reason.
var ErrProviderWritesDisabled = apperr.New(http.StatusServiceUnavailable, billing.CodeProviderWritesDisabled, "the merchant is not taking payments right now")

// refuseWhileReadOnly is ErrProviderWritesDisabled while merchantID's writes
// are readonly; the posture's reason and fix go to the log, not the customer.
func refuseWhileReadOnly(ctx context.Context, d *db.DB, merchantID uuid.UUID) error {
	posture := (controls.View{DB: d}).Posture(ctx, merchantID)
	if !posture.ReadOnly() {
		return nil
	}
	if d.Log != nil {
		d.Log.WarnContext(ctx, "payment refused: provider writes are off", "merchant_id", merchantID.String(), "reason", posture.Reason)
	}
	return ErrProviderWritesDisabled
}

// priceEligibleForSolanaRecurring reports whether a price's terms can be
// billed as a Solana recurring subscription (USD fixed recurring within the
// delegation program's 1-year period bound, sold via Solana).
func priceEligibleForSolanaRecurring(price *models.Price, product *models.Product) bool {
	if price == nil || !price.IsRecurring() || price.ProviderOwned {
		return false
	}
	if !price.SellsVia(catalog.SellViaSolana) {
		return false
	}
	if price.Amount <= 0 || price.CustomerAmount != nil || price.Quantity != nil {
		return false
	}
	if !strings.EqualFold(price.Currency, "USD") {
		return false
	}
	if price.BillingIntervalHours == nil || *price.BillingIntervalHours <= 0 || *price.BillingIntervalHours > 8760 {
		return false
	}
	if product != nil && product.CreditGrant != nil && !rails.SupportsRecurringCreditGrant(models.RailSolana) {
		return false
	}
	return true
}

type solanaPlanTerms struct {
	planID     uint64
	mintSymbol string
	amount     uint64
	period     uint64
	createdAt  int64
	owner      string
	treasury   string
}

// solanaSignerAvailable refuses (503) while the merchant's Solana
// configuration is unavailable.
func (s *Collector) solanaSignerAvailable(ctx context.Context) error {
	if _, err := solanamodule.RequireSolanaRailConfig(ctx, s.deps.rails); err != nil && errors.Is(err, vault.ErrUnavailable) {
		return err
	}
	return nil
}

// getAPIBaseURL returns the API base URL for building Solana Pay URLs.
// Uses config.PublicURL which should be set to the full base URL where billing routes are mounted.
//
// Standalone: "https://api.mysite.com" → routes at /v1/*
// Embedded:   "https://api.mysite.com/billing" → routes at /billing/v1/*
//
// The invoice payment flow uses this origin for its Solana Pay URL.
func (s *Collector) getAPIBaseURL() string {
	if s == nil || s.deps == nil || s.deps.config == nil {
		return ""
	}
	apiURL := strings.TrimSpace(s.deps.config.PublicURL)
	if apiURL == "" {
		return ""
	}
	// Ensure it doesn't end with a slash (we add the version path later)
	return strings.TrimSuffix(apiURL, "/")
}

func getStringField(fields map[string]any, key string) string {
	if fields == nil {
		return ""
	}
	raw, ok := fields[key]
	if !ok || raw == nil {
		return ""
	}
	switch val := raw.(type) {
	case string:
		return strings.TrimSpace(val)
	default:
		return ""
	}
}

func getUint64Field(fields map[string]any, key string) uint64 {
	if fields == nil {
		return 0
	}
	raw, ok := fields[key]
	if !ok || raw == nil {
		return 0
	}
	switch val := raw.(type) {
	case uint64:
		return val
	case uint32:
		return uint64(val)
	case uint:
		return uint64(val)
	case int64:
		if val < 0 {
			return 0
		}
		return uint64(val)
	case int:
		if val < 0 {
			return 0
		}
		return uint64(val)
	case string:
		if parsed, err := strconv.ParseUint(strings.TrimSpace(val), 10, 64); err == nil {
			return parsed
		}
	}
	return 0
}

func setSolanaQuoteState(railState map[string]any, tokenAmount uint64, tokenPriceUSD, fxRate float64, fxCurrency string, quotedAt, quoteExpiresAt time.Time) error {
	if railState == nil {
		return fmt.Errorf("%w: rail_state unavailable", ErrCollectionValidation)
	}
	if tokenAmount == 0 {
		return fmt.Errorf("%w: token_amount must be greater than 0", ErrCollectionValidation)
	}
	if quotedAt.IsZero() {
		return fmt.Errorf("%w: quote timestamp missing", ErrCollectionValidation)
	}
	if quoteExpiresAt.IsZero() {
		return fmt.Errorf("%w: quote expiry missing", ErrCollectionValidation)
	}

	// MONEY-3: the token AMOUNT is written as a decimal string. A JSONB
	// round-trip decodes numbers as float64, so a base-unit count past 2^53
	// would come back wrong. The two RATES below are rates, not amounts.
	railState["token_amount"] = strconv.FormatUint(tokenAmount, 10)
	railState["token_price_usd"] = tokenPriceUSD
	railState["fx_rate"] = fxRate
	railState["fx_currency"] = strings.TrimSpace(fxCurrency)
	railState["quoted_at"] = quotedAt.UTC().Format(time.RFC3339)
	railState["quote_expires_at"] = quoteExpiresAt.UTC().Format(time.RFC3339)

	return nil
}

// BuildSolanaPayTransaction builds a Solana transaction for the given collection and wallet account.
// This implements the POST endpoint of the Solana Pay Transaction Request spec.
func (s *Collector) BuildSolanaPayTransaction(ctx context.Context, sessionID uuid.UUID, account string) (*solanamodule.PayTransactionResponse, error) {
	if err := s.requireProviderWrites(ctx); err != nil {
		return nil, err
	}
	if s.deps.db == nil {
		return nil, ErrCollectionNotFound
	}
	if s.deps.solanaTransactions == nil {
		return nil, fmt.Errorf("%w: solana transaction service unavailable", ErrCollectionValidation)
	}
	account = strings.TrimSpace(account)
	if account == "" {
		return nil, fmt.Errorf("%w: account is required", ErrCollectionValidation)
	}
	if _, err := solanago.PublicKeyFromBase58(account); err != nil {
		return nil, fmt.Errorf("%w: account must be a Solana public key", ErrCollectionValidation)
	}

	session, err := s.getCollectionByID(ctx, sessionID)
	if err != nil {
		if db.IsNotFound(err) {
			return nil, ErrCollectionNotFound
		}
		return nil, err
	}
	// Validate it's a Solana session
	if session.Rail != string(models.RailSolana) {
		return nil, ErrCollectionNotSolana
	}
	state, err := collectionRailState(session)
	if err != nil {
		return nil, err
	}

	// Check if expired: a one-off quote is offered only until it expires,
	// though its reference keeps crediting a transfer already sent.
	if session.ExpiresAt != nil && s.now().After(*session.ExpiresAt) {
		return nil, ErrCollectionExpired
	}
	if quote, ok := solanaQuoteExpiresAt(state); ok && s.now().After(quote) {
		return nil, ErrCollectionExpired
	}

	// Check if already completed
	if session.Status == models.OperationSucceeded {
		return nil, ErrCollectionAlreadyCompleted
	}

	// A subscribe builds the atomic [init?, subscribe, first pull] transaction
	// for the POSTed account, with the reference injected and put under the
	// poller's watch.
	if solanaSubscribes(state) {
		ctx = db.WithPSPID(ctx, session.PspID)
		resp, err := s.buildSolanaSubscribeTransaction(ctx, session, state, account)
		if err != nil {
			return nil, err
		}
		if err := s.watchSolanaReference(ctx, solanamodule.ReferenceSubscribe, session); err != nil {
			return nil, err
		}
		return resp, nil
	}

	// Get token symbol from rail state
	tokenSymbol := getStringField(state, "token_symbol")
	if tokenSymbol == "" {
		return nil, fmt.Errorf("%w: token_symbol missing from session", ErrCollectionValidation)
	}

	if state == nil {
		state = map[string]any{}
	}
	if existingPayer := strings.TrimSpace(getStringField(state, "payer")); existingPayer != "" && existingPayer != account {
		return nil, fmt.Errorf("%w: solana collection is already bound to a different payer", ErrCollectionConflict)
	}

	// Generate and persist the payment binding before returning a transaction to the wallet.
	if session.Reference == nil || *session.Reference == "" {
		reference, err := solanamodule.GenerateReference()
		if err != nil {
			return nil, fmt.Errorf("failed to generate reference: %w", err)
		}
		session.Reference = &reference
	}
	state["payer"] = account
	if err := s.bindSolanaTransactionRequest(ctx, session, map[string]any{"payer": account}, s.now()); err != nil {
		return nil, fmt.Errorf("%w: %v", ErrCollectionConflict, err)
	}
	buildReq, err := solanaBuildRequestFromSession(session, state, account, tokenSymbol)
	if err != nil {
		return nil, err
	}
	if err := s.watchSolanaReference(ctx, solanamodule.ReferencePurchase, session); err != nil {
		return nil, err
	}
	tx, err := s.offerSolanaTransaction(ctx, session.ID, buildReq)
	if err != nil {
		return nil, err
	}
	return &solanamodule.PayTransactionResponse{
		TransactionBase64: tx,
		Message:           solanamodule.PaymentInstructions(buildReq.Amount, buildReq.Currency, tokenSymbol),
	}, nil
}

// offerSolanaTransaction returns the one transaction a collection may
// be paid with. While its blockhash can still land, every request gets the
// same transaction back, so a wallet cannot be handed a second payable one.
// A new one is built only once the finalized chain is past the previous
// one's last valid block and nothing has landed on the reference.
func (s *Collector) offerSolanaTransaction(ctx context.Context, collectionID uuid.UUID, req *solanamodule.PaymentTransactionBuildRequest) (string, error) {
	w, err := s.solanaWatch(ctx, collectionID)
	if err != nil {
		return "", err
	}
	if w.Paid() {
		return "", ErrCollectionAlreadyCompleted
	}
	if w.Built != "" {
		height, err := s.deps.solanaTransactions.FinalizedBlockHeight(ctx)
		if err != nil {
			return "", err
		}
		if height <= uint64(max(*w.BuiltValidHeight, 0)) {
			return w.Built, nil
		}
		landed, err := s.deps.solanaTransactions.ReferenceHasOurTransfer(ctx, w.Reference, req.Recipient, req.TokenMint, req.SessionID)
		if errors.Is(err, solanamodule.ErrReferenceUndetermined) {
			return "", fmt.Errorf("%w: a transfer for this checkout may be in flight; try again shortly", ErrCollectionConflict)
		}
		if err != nil {
			return "", err
		}
		if landed {
			return "", fmt.Errorf("%w: a transfer for this checkout has already landed and is being confirmed", ErrCollectionConflict)
		}
	}
	built, err := s.deps.solanaTransactions.BuildPaymentTransactionFromQuote(ctx, req)
	if err != nil {
		return "", err
	}
	stored, err := solanamodule.StoreBuilt(ctx, s.deps.db, collectionID, built.TransactionBase64, built.LastValidBlockHeight, w.BuiltValidHeight, s.now())
	if err != nil {
		return "", err
	}
	if stored {
		return built.TransactionBase64, nil
	}
	current, err := s.solanaWatch(ctx, collectionID)
	if err != nil {
		return "", err
	}
	if current.Paid() || current.Built == "" {
		return "", ErrCollectionAlreadyCompleted
	}
	return current.Built, nil
}

// solanaWatch is the Solana Pay collection's watch as it stands.
func (s *Collector) solanaWatch(ctx context.Context, collectionID uuid.UUID) (solanamodule.Watch, error) {
	mid, err := merchant.Require(ctx)
	if err != nil {
		return solanamodule.Watch{}, err
	}
	row, err := s.deps.db.Gen(ctx).GetCollection(ctx, gen.GetCollectionParams{MerchantID: mid.UUID(), ID: collectionID})
	if err != nil {
		return solanamodule.Watch{}, err
	}
	return solanamodule.WatchOf(row)
}

// watchSolanaReference puts the session's bound reference under watch from
// its credit deadline.
func (s *Collector) watchSolanaReference(ctx context.Context, kind solanamodule.ReferenceKind, session *gen.BillingPaymentCollection) error {
	if s.deps.db == nil || session.Reference == nil || session.ExpiresAt == nil {
		return fmt.Errorf("%w: solana pay service unavailable", ErrCollectionValidation)
	}
	if err := solanamodule.StartWatch(ctx, s.deps.db, kind, session.ID, strings.TrimSpace(*session.Reference), *session.ExpiresAt, s.now()); err != nil {
		return fmt.Errorf("%w: watch solana pay reference: %v", ErrCollectionConflict, err)
	}
	return nil
}

func (s *Collector) getCollectionByID(ctx context.Context, id uuid.UUID) (*gen.BillingPaymentCollection, error) {
	mid, err := merchant.Require(ctx)
	if err != nil {
		return nil, err
	}
	row, err := s.deps.db.Gen(ctx).GetCollection(ctx, gen.GetCollectionParams{MerchantID: mid.UUID(), ID: id})
	if err != nil {
		return nil, err
	}
	return &row, nil
}

func collectionRailState(row *gen.BillingPaymentCollection) (map[string]any, error) {
	var state map[string]any
	if err := models.FromJSONB(row.RailState, &state, "payment_collections.rail_state"); err != nil {
		return nil, err
	}
	return state, nil
}

func (s *Collector) saveSolanaSubscriptionPDA(ctx context.Context, id uuid.UUID, reference, wallet, pda string, now time.Time) error {
	mid, err := merchant.Require(ctx)
	if err != nil {
		return err
	}
	n, err := s.deps.db.Gen(ctx).SaveSolanaSubscriptionPDA(ctx, gen.SaveSolanaSubscriptionPDAParams{
		MerchantID: mid.UUID(), ID: id, Reference: reference, Wallet: wallet, SubscriptionPda: pda, UpdatedAt: now,
	})
	if err == nil && n != 1 {
		return ErrCollectionConflict
	}
	return err
}

// bindSolanaTransactionRequest binds the collection's reference and the wallet
// that asked for its transaction (bound: payer, and a subscribe's
// subscriber_wallet), leaving the rest of its state as it is.
func (s *Collector) bindSolanaTransactionRequest(ctx context.Context, session *gen.BillingPaymentCollection, bound map[string]any, now time.Time) error {
	mid, err := merchant.Require(ctx)
	if err != nil {
		return err
	}
	if session == nil {
		return errors.New("collection is nil")
	}
	if session.Reference == nil || strings.TrimSpace(*session.Reference) == "" {
		return errors.New("collection reference is required")
	}
	ref := strings.TrimSpace(*session.Reference)
	payer, _ := bound["payer"].(string)
	if strings.TrimSpace(payer) == "" {
		return errors.New("solana payer is required")
	}
	if now.IsZero() {
		now = time.Now() //openrails:clock updated_at default; expiry lookups pass the time
	}
	session.UpdatedAt = now
	state, err := models.ToJSONB(bound)
	if err != nil {
		return err
	}
	rows, err := s.deps.db.Gen(ctx).BindSolanaCollection(ctx, gen.BindSolanaCollectionParams{
		MerchantID: mid.UUID(),
		ID:         session.ID,
		Reference:  &ref,
		RailState:  state,
		UpdatedAt:  now,
		Payer:      strings.TrimSpace(payer),
	})
	if err != nil {
		return err
	}
	if rows < 1 {
		return fmt.Errorf("solana collection binding conflict")
	}
	return nil
}

func solanaBuildRequestFromSession(session *gen.BillingPaymentCollection, state map[string]any, account, tokenSymbol string) (*solanamodule.PaymentTransactionBuildRequest, error) {
	if session == nil {
		return nil, fmt.Errorf("%w: session is required", ErrCollectionValidation)
	}
	tokenAmount := getUint64Field(state, "token_amount")
	if tokenAmount == 0 {
		return nil, fmt.Errorf("%w: token_amount missing from session", ErrCollectionValidation)
	}
	tokenMint := getStringField(state, "token_mint")
	if tokenMint == "" {
		return nil, fmt.Errorf("%w: token_mint missing from session", ErrCollectionValidation)
	}
	if !strings.EqualFold(tokenSymbol, "SOL") && solanamodule.IsNativeSOLMint(tokenMint) {
		return nil, fmt.Errorf("%w: non-SOL token cannot use native SOL mint", ErrCollectionValidation)
	}
	recipient := getStringField(state, "recipient")
	if recipient == "" {
		return nil, fmt.Errorf("%w: recipient missing from session", ErrCollectionValidation)
	}

	return &solanamodule.PaymentTransactionBuildRequest{
		UserID:      session.CustomerID.String(),
		TokenSymbol: tokenSymbol,
		UserWallet:  account,
		Reference:   session.Reference,
		TokenAmount: tokenAmount,
		TokenMint:   tokenMint,
		Recipient:   recipient,
		Amount:      session.Amount,
		Currency:    session.Currency,
		SessionID:   session.ID, // memo local-id
	}, nil
}

// buildSolanaSubscribeTransaction builds the RECURRING subscribe tx for a Solana
// Pay (transaction-request) subscribe session. The decision to be here is purely
// price-driven (mode==subscription, resolved from the price's recurring config) —
// there is no client-supplied one-off override. It binds the Solana Pay reference
// + payer to the POSTed account, calls PrepareSubscribeService for that wallet
// with the reference injected, and tracks the init→subscribe step on
// RailState so a first-timer's second POST (after init lands) returns the
// subscribe tx. The poller mirrors the confirmed subscribe via ConfirmEnrollment.
func (s *Collector) buildSolanaSubscribeTransaction(ctx context.Context, session *gen.BillingPaymentCollection, state map[string]any, account string) (*solanamodule.PayTransactionResponse, error) {
	if !s.deps.solanaRecurringArmed() {
		return nil, fmt.Errorf("%w: solana recurring billing is not configured", ErrCollectionValidation)
	}
	if state == nil {
		state = map[string]any{}
	}
	// The subscribe Solana Pay session is bound to the first wallet that POSTs its
	// account (it becomes the subscriber + fee payer). A second, different wallet is
	// rejected so the QR can't be hijacked mid-flow.
	if existingPayer := strings.TrimSpace(getStringField(state, "payer")); existingPayer != "" && existingPayer != account {
		return nil, fmt.Errorf("%w: solana collection is already bound to a different payer", ErrCollectionConflict)
	}
	// Refuse a wallet controlled by the deployment's own plan owners/crankers
	// BEFORE lazily minting any on-chain Plan PDA.
	accountKey, err := solanago.PublicKeyFromBase58(account)
	if err != nil {
		return nil, fmt.Errorf("%w: account must be a Solana public key", ErrCollectionValidation)
	}
	if s.deps.solanaPlanService != nil && s.deps.solanaPlanService.Owns(ctx, accountKey) == nil {
		return nil, fmt.Errorf("%w: %v", ErrCollectionValidation, solanamodule.ErrCosignerPays)
	}
	if session.Reference == nil || strings.TrimSpace(*session.Reference) == "" {
		reference, err := solanamodule.GenerateReference()
		if err != nil {
			return nil, fmt.Errorf("failed to generate reference: %w", err)
		}
		session.Reference = &reference
	}
	reference := strings.TrimSpace(*session.Reference)
	state["payer"] = account
	state["subscriber_wallet"] = account
	if err := s.bindSolanaTransactionRequest(ctx, session, map[string]any{"payer": account, "subscriber_wallet": account}, s.now()); err != nil {
		return nil, fmt.Errorf("%w: %v", ErrCollectionConflict, err)
	}

	tid, err := merchant.Require(ctx)
	if err != nil {
		return nil, err
	}

	terms := solanaPlanTerms{
		planID:     getUint64Field(state, "plan_id"),
		mintSymbol: getStringField(state, "mint_symbol"),
		amount:     getUint64Field(state, "amount_base_units"),
		period:     getUint64Field(state, "period_hours"),
		owner:      getStringField(state, "plan_owner"),
		treasury:   getStringField(state, "treasury"),
	}
	if v := strings.TrimSpace(getStringField(state, "plan_created_at")); v != "" {
		terms.createdAt, _ = strconv.ParseInt(v, 10, 64)
	}
	if strings.TrimSpace(getStringField(state, "plan_pda")) == "" || terms.owner == "" {
		decimals, _ := strconv.Atoi(getStringField(state, "token_decimals"))
		handle, rerr := s.deps.solanaPlanService.ResolvePlan(ctx, recurring.NewDBPlanStore(s.deps.db), recurring.ResolvePlanInput{
			MerchantID:       tid,
			PSPID:            session.PspID,
			SubscriberWallet: account,
			TokenSymbol:      terms.mintSymbol,
			AmountBaseUnits:  terms.amount,
			AmountDecimals:   decimals,
			PeriodHours:      terms.period,
			Treasury:         terms.treasury,
		})
		if rerr != nil {
			return nil, rerr
		}
		terms.planID = handle.PlanID
		terms.createdAt = handle.CreatedAt
		terms.owner = handle.MerchantAddress
		terms.treasury = handle.Treasury
		planBind := map[string]any{
			"payer":             account,
			"subscriber_wallet": account,
			"plan_pda":          handle.PlanPDA,
			"plan_id":           strconv.FormatUint(handle.PlanID, 10),
			"plan_created_at":   strconv.FormatInt(handle.CreatedAt, 10),
			"plan_owner":        handle.MerchantAddress,
			"treasury":          handle.Treasury,
		}
		for k, v := range planBind {
			state[k] = v
		}
		if err := s.bindSolanaTransactionRequest(ctx, session, planBind, s.now()); err != nil {
			return nil, fmt.Errorf("%w: %v", ErrCollectionConflict, err)
		}
	}

	res, err := s.deps.solanaPrepareSubscribe.Prepare(ctx, recurring.PrepareSubscribeInput{
		MerchantID:       tid,
		SubscriberWallet: account,
		PlanID:           terms.planID,
		MintSymbol:       terms.mintSymbol,
		AmountBaseUnits:  terms.amount,
		PeriodHours:      terms.period,
		PlanCreatedAt:    terms.createdAt,
		Owner:            terms.owner,
		Treasury:         terms.treasury,
		Reference:        reference,
	})
	if errors.Is(err, solanamodule.ErrCosignerPays) {
		return nil, fmt.Errorf("%w: %v", ErrCollectionValidation, err)
	}
	if err != nil {
		return nil, err
	}
	if len(res.Transactions) == 0 {
		return nil, fmt.Errorf("%w: no subscribe transaction produced", ErrCollectionConflict)
	}

	// Record the PDA for the poller's confirm. The bundle is one-step (init
	// folded in for a first-time subscriber), so one signature settles it.
	if err := s.saveSolanaSubscriptionPDA(ctx, session.ID, reference, account, res.SubscriptionPDA, s.now()); err != nil {
		return nil, err
	}

	return &solanamodule.PayTransactionResponse{
		TransactionBase64: res.Transactions[0],
		Message:           "Sign to start your subscription",
	}, nil
}

// ConfirmSolanaSubscribeSession enrolls a payable's Solana subscription from a
// confirmed transaction the reference poller found carrying the attempt's
// reference. Anyone can put a public reference in a transaction, so the
// signature only names a candidate: enrollment verifies it is the attempt's
// first payment. A transaction not yet readable stays pending; one that is not
// the payment is refused and the poller moves on to the reference's other
// signatures. A settled attempt confirms again as a no-op.
func (s *Collector) ConfirmSolanaSubscribeSession(ctx context.Context, attemptID uuid.UUID, signature string) error {
	attempt, err := s.getCollectionByID(ctx, attemptID)
	if err != nil {
		return ErrCollectionNotFound
	}
	if attempt.Status == models.OperationSucceeded {
		return nil
	}
	state, err := collectionRailState(attempt)
	if err != nil {
		return err
	}
	if !solanaSubscribes(state) {
		return fmt.Errorf("%w: attempt %s subscribes to nothing", ErrCollectionValidation, attemptID)
	}
	if strings.TrimSpace(signature) == "" {
		return fmt.Errorf("%w: signature is required", ErrCollectionValidation)
	}
	return s.enrollSolanaInvoice(ctx, attempt, state, signature)
}

// solanaSettleDeadline: a Solana one-off attempt stays open while its
// reference still credits a transfer, so it never reads expired while it can
// still be paid.
func solanaSettleDeadline(quoteExpiresAt time.Time) time.Time {
	return quoteExpiresAt.Add(solanamodule.LateSettlementWindow)
}

// solanaQuoteExpiresAt is when the attempt's Solana quote stops being offered.
func solanaQuoteExpiresAt(state map[string]any) (time.Time, bool) {
	raw := getStringField(state, "quote_expires_at")
	if raw == "" {
		return time.Time{}, false
	}
	at, err := time.Parse(time.RFC3339, raw)
	return at, err == nil
}
