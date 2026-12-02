package payment

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"time"

	solanago "github.com/gagliardetto/solana-go"
	"github.com/google/uuid"
	"github.com/jonboulle/clockwork"
	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/controls"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/integrations/fx"
	solana "github.com/open-rails/openrails/internal/integrations/solana"
	"github.com/open-rails/openrails/internal/integrations/vault"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/modules/abuse"
	"github.com/open-rails/openrails/internal/modules/catalog"
	"github.com/open-rails/openrails/internal/modules/checkout"
	"github.com/open-rails/openrails/internal/modules/invoices"
	"github.com/open-rails/openrails/internal/modules/paymentmethods"
	solanamodule "github.com/open-rails/openrails/internal/modules/solana"
	"github.com/open-rails/openrails/internal/modules/solana/recurring"
	"github.com/open-rails/openrails/internal/railresolve"
	"github.com/open-rails/openrails/internal/shared/apperr"
	"github.com/open-rails/openrails/internal/shared/timeutil"
)

const (
	defaultCollectionAttemptTTL = 15 * time.Minute
)

// IdempotencyLease is how long a silent purchase request keeps its claim.
// The owner renews it every quarter lease while it works, so only a dead
// owner's claim lapses, never a slow provider call's (xs-007 row 39).
// IdempotencyTTL is how long a completed request replays its response.
const (
	IdempotencyLease = 30 * time.Second
	IdempotencyTTL   = 24 * time.Hour
)

type CollectionAttemptService struct {
	db                   *db.DB
	repo                 *CollectionAttemptRepo
	priceService         *catalog.PriceService
	productService       *catalog.ProductService
	paymentMethodService *paymentmethods.PaymentMethodService
	// purchaseService resolves a wire selector (a PSP key or a bare rail kind)
	// to the armed account. Required: every session lands on a real PSP
	// (collection_attempts.psp_id is NOT NULL).
	purchaseService          *PurchaseService
	solanaPayService         *solanamodule.SolanaPayService
	solanaTransactionService *solanamodule.SolanaTransactionService
	fxProvider               *fx.Rates
	priceProvider            solanamodule.TokenPriceProvider
	// solanaMints reads SPL mint decimals from the chain (#817). Late-bound —
	// it needs the per-merchant RPC resolver. nil = solana quotes fail closed.
	solanaMints solanamodule.MintDecimalsSource
	// solanaMintInfo reads a mint's transfer hook at quote time.
	solanaMintInfo solanamodule.MintInfoSource
	config         *billing.Config
	rails          railresolve.Source
	clock          clockwork.Clock
	// cardFailures is the durable card-testing ledger (SEC-30).
	cardFailures *abuse.FailureLedger

	// Recurring Solana (#261/#262), injected via SetSolanaRecurring at the
	// composition root. nil -> solana+subscription purchase returns 503.
	solanaPrepareSubscribe *recurring.PrepareSubscribeService
	solanaEnroll           *recurring.EnrollService

	// pspDisarmed reports a PSP whose credentials failed posture verification.
	pspDisarmed func(uuid.UUID) bool

	// invoices settles the invoices collection attempts pay (#1168).
	invoices  *invoices.Service
	checkouts *checkout.Service

	// checkoutOrigin is the payment page's origin, "" without one: its
	// pages are return URLs too.
	checkoutOrigin func() string
	// returnOrigins are the origins a merchant's return URLs may name.
	returnOrigins func(context.Context, billing.MerchantID) ([]string, error)
	Log           *slog.Logger
}

// SetCheckoutOrigin wires the payment page's origin, set once it is served.
func (s *CollectionAttemptService) SetCheckoutOrigin(origin func() string) {
	s.checkoutOrigin = origin
}

// SetReturnOrigins wires the origins a merchant's return URLs may name.
func (s *CollectionAttemptService) SetReturnOrigins(origins func(context.Context, billing.MerchantID) ([]string, error)) {
	s.returnOrigins = origins
}

// SetPSPPosture wires the verdict purchase consults before offering a PSP.
func (s *CollectionAttemptService) SetPSPPosture(disarmed func(uuid.UUID) bool) {
	s.pspDisarmed = disarmed
}

// SetSolanaRecurring wires the recurring-Solana subscribe (prepare) + enroll
// (confirm) services. Done via a setter so the constructor signature (called by
// embedded hosts) stays stable.
func (s *CollectionAttemptService) SetSolanaRecurring(prepare *recurring.PrepareSubscribeService, enroll *recurring.EnrollService) {
	s.solanaPrepareSubscribe = prepare
	s.solanaEnroll = enroll
}

func NewCollectionAttemptService(
	db *db.DB,
	priceService *catalog.PriceService,
	productService *catalog.ProductService,
	paymentMethodService *paymentmethods.PaymentMethodService,
	purchaseService *PurchaseService,
	solanaPayService *solanamodule.SolanaPayService,
	solanaTransactionService *solanamodule.SolanaTransactionService,
	fxProvider *fx.Rates,
	priceProvider solanamodule.TokenPriceProvider,
	cfg *billing.Config,
	rails railresolve.Source,
	clocks ...clockwork.Clock,
) *CollectionAttemptService {
	return &CollectionAttemptService{
		db:                       db,
		repo:                     NewCollectionAttemptRepo(db),
		priceService:             priceService,
		productService:           productService,
		paymentMethodService:     paymentMethodService,
		purchaseService:          purchaseService,
		solanaPayService:         solanaPayService,
		solanaTransactionService: solanaTransactionService,
		fxProvider:               fxProvider,
		priceProvider:            priceProvider,
		config:                   cfg,
		rails:                    rails,
		clock:                    timeutil.FirstClock(clocks...),
		Log:                      db.Log,
	}
}

// SetSolanaMintInfo arms the quote-time mint reader.
func (s *CollectionAttemptService) SetSolanaMintInfo(chain solanamodule.MintInfoSource) {
	s.solanaMintInfo = chain
}

// SetSolanaMintDecimals arms the on-chain mint-decimals resolver (#817).
func (s *CollectionAttemptService) SetSolanaMintDecimals(mints solanamodule.MintDecimalsSource) {
	s.solanaMints = mints
}

func (s *CollectionAttemptService) now() time.Time {
	if s.clock != nil {
		return s.clock.Now()
	}
	return time.Now()
}

func (s *CollectionAttemptService) SetClock(c clockwork.Clock) {
	s.clock = timeutil.FirstClock(c)
}

func (s *CollectionAttemptService) Clock() clockwork.Clock {
	return s.clock
}

func (s *CollectionAttemptService) requireProviderWrites(ctx context.Context) error {
	if s == nil {
		return ErrProviderWritesDisabled
	}
	mid, err := merchant.Require(ctx)
	if err != nil {
		return err
	}
	return refuseWhileReadOnly(ctx, s.db, mid.UUID())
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

// priceHasSolanaRecurring reports whether a price carries a published Solana
// recurring plan config (the keys PlanService.ToRailConfig writes).
func priceHasSolanaRecurring(price *models.Price) bool {
	if price == nil {
		return false
	}
	cfg := price.PSPLinkForRail(models.RailSolana)
	if cfg == nil {
		return false
	}
	return strings.TrimSpace(cfg["plan_id"]) != "" &&
		strings.TrimSpace(cfg["amount_base_units"]) != "" &&
		strings.TrimSpace(cfg["period_hours"]) != "" &&
		strings.TrimSpace(cfg["mint_symbol"]) != ""
}

type solanaPlanTerms struct {
	planID     uint64
	mintSymbol string
	amount     uint64
	period     uint64
	createdAt  int64
	// owner is the plan's owner, the cranker that published it; treasury is
	// the destination it was published with.
	owner    string
	treasury string
}

func parseSolanaPlanTerms(cfg map[string]string) (solanaPlanTerms, error) {
	var t solanaPlanTerms
	if cfg == nil {
		return t, fmt.Errorf("%w: price has no solana plan config", ErrCollectionAttemptValidation)
	}
	var err error
	if t.planID, err = strconv.ParseUint(cfg["plan_id"], 10, 64); err != nil {
		return t, fmt.Errorf("%w: invalid solana plan_id", ErrCollectionAttemptValidation)
	}
	if t.amount, err = strconv.ParseUint(cfg["amount_base_units"], 10, 64); err != nil || t.amount == 0 {
		return t, fmt.Errorf("%w: invalid solana amount_base_units", ErrCollectionAttemptValidation)
	}
	if t.period, err = strconv.ParseUint(cfg["period_hours"], 10, 64); err != nil || t.period == 0 {
		return t, fmt.Errorf("%w: invalid solana period_hours", ErrCollectionAttemptValidation)
	}
	t.createdAt, _ = strconv.ParseInt(cfg["created_at"], 10, 64)
	t.mintSymbol = strings.TrimSpace(cfg["mint_symbol"])
	t.owner = strings.TrimSpace(cfg["merchant_address"])
	t.treasury = strings.TrimSpace(cfg["treasury"])
	if t.owner == "" {
		return t, fmt.Errorf("%w: the price's Solana plan names no owner", ErrCollectionAttemptValidation)
	}
	return t, nil
}

// solanaPlanOwned refuses a plan no listed cranker owns: its renewals could
// not be pulled, so it is not sold.
func (s *CollectionAttemptService) solanaPlanOwned(ctx context.Context, terms solanaPlanTerms) error {
	if s.solanaPrepareSubscribe == nil {
		return fmt.Errorf("%w: %v", ErrCollectionAttemptValidation, recurring.ErrNoCranker)
	}
	err := s.solanaPrepareSubscribe.Holds(ctx, terms.owner)
	var changed *recurring.CrankerKeyChangedError
	switch {
	case errors.Is(err, recurring.ErrUnheldPlan):
		return fmt.Errorf("%w: the price's Solana plan is owned by %s, which no listed cranker holds; it is not sold", ErrCollectionAttemptValidation, terms.owner)
	case errors.As(err, &changed):
		return fmt.Errorf("%w: the price's Solana plan is not sold: %v", ErrCollectionAttemptValidation, changed)
	}
	return err
}

// solanaSignerAvailable refuses (503) while the merchant's Solana
// configuration is unavailable.
func (s *CollectionAttemptService) solanaSignerAvailable(ctx context.Context) error {
	if _, err := solanamodule.RequireSolanaRailConfig(ctx, s.rails); err != nil && errors.Is(err, vault.ErrUnavailable) {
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
func (s *CollectionAttemptService) getAPIBaseURL() string {
	if s.config == nil {
		return ""
	}
	apiURL := strings.TrimSpace(s.config.PublicURL)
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
		return fmt.Errorf("%w: rail_state unavailable", ErrCollectionAttemptValidation)
	}
	if tokenAmount == 0 {
		return fmt.Errorf("%w: token_amount must be greater than 0", ErrCollectionAttemptValidation)
	}
	if quotedAt.IsZero() {
		return fmt.Errorf("%w: quote timestamp missing", ErrCollectionAttemptValidation)
	}
	if quoteExpiresAt.IsZero() {
		return fmt.Errorf("%w: quote expiry missing", ErrCollectionAttemptValidation)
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

// BuildSolanaPayTransaction builds a Solana transaction for the given collection attempt and wallet account.
// This implements the POST endpoint of the Solana Pay Transaction Request spec.
func (s *CollectionAttemptService) BuildSolanaPayTransaction(ctx context.Context, sessionID uuid.UUID, account string) (*solanamodule.PayTransactionResponse, error) {
	if err := s.requireProviderWrites(ctx); err != nil {
		return nil, err
	}
	if s.repo == nil {
		return nil, ErrCollectionAttemptNotFound
	}
	if s.solanaTransactionService == nil {
		return nil, fmt.Errorf("%w: solana transaction service unavailable", ErrCollectionAttemptValidation)
	}
	account = strings.TrimSpace(account)
	if account == "" {
		return nil, fmt.Errorf("%w: account is required", ErrCollectionAttemptValidation)
	}
	if _, err := solanago.PublicKeyFromBase58(account); err != nil {
		return nil, fmt.Errorf("%w: account must be a Solana public key", ErrCollectionAttemptValidation)
	}

	session, err := s.repo.GetByID(ctx, sessionID)
	if err != nil {
		if db.IsNotFound(err) {
			return nil, ErrCollectionAttemptNotFound
		}
		return nil, err
	}
	// Validate it's a Solana session
	if session.Rail != models.RailSolana {
		return nil, ErrCollectionAttemptNotSolana
	}

	// Check if expired: a one-off quote is offered only until it expires,
	// though its reference keeps crediting a transfer already sent.
	if session.ExpiresAt != nil && s.now().After(*session.ExpiresAt) {
		return nil, ErrCollectionAttemptExpired
	}
	if quote, ok := solanaQuoteExpiresAt(session); ok && s.now().After(quote) {
		return nil, ErrCollectionAttemptExpired
	}

	// Check if already completed
	if session.Status == models.CollectionAttemptStatusSucceeded ||
		session.Status == models.CollectionAttemptStatusCanceled {
		return nil, ErrCollectionAttemptAlreadyCompleted
	}

	// A subscribe builds the atomic [init?, subscribe, first pull] transaction
	// for the POSTed account, with the reference injected and put under the
	// poller's watch.
	if solanaSubscribes(session) {
		ctx = db.WithPSPID(ctx, session.PspID)
		resp, err := s.buildSolanaSubscribeTransaction(ctx, session, account)
		if err != nil {
			return nil, err
		}
		if _, err := s.registerSolanaReference(ctx, solanamodule.ReferenceSubscribe, session); err != nil {
			return nil, err
		}
		return resp, nil
	}

	// Get token symbol from rail state
	tokenSymbol := getStringField(session.RailState, "token_symbol")
	if tokenSymbol == "" {
		return nil, fmt.Errorf("%w: token_symbol missing from session", ErrCollectionAttemptValidation)
	}

	if session.RailState == nil {
		session.RailState = map[string]any{}
	}
	if existingPayer := strings.TrimSpace(getStringField(session.RailState, "payer")); existingPayer != "" && existingPayer != account {
		return nil, fmt.Errorf("%w: solana collection attempt is already bound to a different payer", ErrCollectionAttemptConflict)
	}

	// Generate and persist the payment binding before returning a transaction to the wallet.
	if session.Reference == nil || *session.Reference == "" {
		reference, err := solana.GenerateReference()
		if err != nil {
			return nil, fmt.Errorf("failed to generate reference: %w", err)
		}
		session.Reference = &reference
	}
	session.RailState["payer"] = account
	if err := s.repo.BindSolanaTransactionRequest(ctx, session, account, s.now()); err != nil {
		return nil, fmt.Errorf("%w: %v", ErrCollectionAttemptConflict, err)
	}
	buildReq, err := solanaBuildRequestFromSession(session, account, tokenSymbol)
	if err != nil {
		return nil, err
	}
	ref, err := s.registerSolanaReference(ctx, solanamodule.ReferencePurchase, session)
	if err != nil {
		return nil, err
	}
	tx, err := s.offerSolanaTransaction(ctx, ref, buildReq)
	if err != nil {
		return nil, err
	}
	return &solanamodule.PayTransactionResponse{
		TransactionBase64: tx,
		Message:           solanamodule.PaymentInstructions(buildReq.Amount, buildReq.Currency, tokenSymbol),
	}, nil
}

// offerSolanaTransaction returns the one transaction a collection attempt may
// be paid with. While its blockhash can still land, every request gets the
// same transaction back, so a wallet cannot be handed a second payable one.
// A new one is built only once the chain can no longer include the previous
// one and nothing has landed on the reference.
func (s *CollectionAttemptService) offerSolanaTransaction(ctx context.Context, ref gen.BillingSolanaPayReference, req *solanamodule.PaymentTransactionBuildRequest) (string, error) {
	if ref.Status != solanamodule.ReferencePending {
		return "", ErrCollectionAttemptAlreadyCompleted
	}
	if ref.BuiltTransaction != nil {
		height, err := s.solanaTransactionService.BlockHeight(ctx)
		if err != nil {
			return "", err
		}
		if height <= uint64(max(*ref.BuiltValidHeight, 0)) {
			return *ref.BuiltTransaction, nil
		}
		landed, err := s.solanaTransactionService.ReferenceHasOurTransfer(ctx, ref.Reference, req.Recipient, req.TokenMint, req.SessionID)
		if errors.Is(err, solanamodule.ErrReferenceUndetermined) {
			return "", fmt.Errorf("%w: a transfer for this checkout may be in flight; try again shortly", ErrCollectionAttemptConflict)
		}
		if err != nil {
			return "", err
		}
		if landed {
			return "", fmt.Errorf("%w: a transfer for this checkout has already landed and is being confirmed", ErrCollectionAttemptConflict)
		}
	}
	built, err := s.solanaTransactionService.BuildPaymentTransactionFromQuote(ctx, req)
	if err != nil {
		return "", err
	}
	ledger := solanamodule.NewPayLedger(s.db)
	stored, err := ledger.StoreBuilt(ctx, ref.Reference, built.TransactionBase64, built.LastValidBlockHeight, ref.BuiltValidHeight, s.now())
	if err != nil {
		return "", err
	}
	if stored {
		return built.TransactionBase64, nil
	}
	current, err := ledger.Get(ctx, ref.Reference)
	if err != nil {
		return "", err
	}
	if current.Status != solanamodule.ReferencePending || current.BuiltTransaction == nil {
		return "", ErrCollectionAttemptAlreadyCompleted
	}
	return *current.BuiltTransaction, nil
}

// registerSolanaReference puts the session's bound reference under watch.
func (s *CollectionAttemptService) registerSolanaReference(ctx context.Context, kind solanamodule.ReferenceKind, session *models.CollectionAttempt) (gen.BillingSolanaPayReference, error) {
	if s.solanaPayService == nil || session.Reference == nil {
		return gen.BillingSolanaPayReference{}, fmt.Errorf("%w: solana pay service unavailable", ErrCollectionAttemptValidation)
	}
	expires := s.now().Add(defaultCollectionAttemptTTL)
	if quote, ok := solanaQuoteExpiresAt(session); ok {
		expires = quote
	} else if session.ExpiresAt != nil {
		expires = *session.ExpiresAt
	}
	ref, err := s.solanaPayService.RegisterReference(ctx, kind, session.ID, *session.Reference, expires)
	if err != nil {
		return ref, fmt.Errorf("%w: register solana pay reference: %v", ErrCollectionAttemptConflict, err)
	}
	return ref, nil
}

func solanaBuildRequestFromSession(session *models.CollectionAttempt, account, tokenSymbol string) (*solanamodule.PaymentTransactionBuildRequest, error) {
	if session == nil {
		return nil, fmt.Errorf("%w: session is required", ErrCollectionAttemptValidation)
	}
	tokenAmount := getUint64Field(session.RailState, "token_amount")
	if tokenAmount == 0 {
		return nil, fmt.Errorf("%w: token_amount missing from session", ErrCollectionAttemptValidation)
	}
	tokenMint := getStringField(session.RailState, "token_mint")
	if tokenMint == "" {
		return nil, fmt.Errorf("%w: token_mint missing from session", ErrCollectionAttemptValidation)
	}
	if !strings.EqualFold(tokenSymbol, "SOL") && solanamodule.IsNativeSOLMint(tokenMint) {
		return nil, fmt.Errorf("%w: non-SOL token cannot use native SOL mint", ErrCollectionAttemptValidation)
	}
	recipient := getStringField(session.RailState, "recipient")
	if recipient == "" {
		return nil, fmt.Errorf("%w: recipient missing from session", ErrCollectionAttemptValidation)
	}

	return &solanamodule.PaymentTransactionBuildRequest{
		UserID:      session.CustomerID.String(),
		TokenSymbol: tokenSymbol,
		UserWallet:  account,
		Reference:   session.Reference,
		TokenAmount: tokenAmount,
		TokenMint:   tokenMint,
		Recipient:   recipient,
		Amount:      *session.Amount,
		Currency:    *session.Currency,
		SessionID:   session.ID, // #713 memo local-id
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
func (s *CollectionAttemptService) buildSolanaSubscribeTransaction(ctx context.Context, session *models.CollectionAttempt, account string) (*solanamodule.PayTransactionResponse, error) {
	if s.solanaPrepareSubscribe == nil || s.solanaEnroll == nil {
		return nil, fmt.Errorf("%w: solana recurring billing is not configured", ErrCollectionAttemptValidation)
	}
	if session.RailState == nil {
		session.RailState = map[string]any{}
	}
	// The subscribe Solana Pay session is bound to the first wallet that POSTs its
	// account (it becomes the subscriber + fee payer). A second, different wallet is
	// rejected so the QR can't be hijacked mid-flow.
	if existingPayer := strings.TrimSpace(getStringField(session.RailState, "payer")); existingPayer != "" && existingPayer != account {
		return nil, fmt.Errorf("%w: solana collection attempt is already bound to a different payer", ErrCollectionAttemptConflict)
	}
	if session.Reference == nil || strings.TrimSpace(*session.Reference) == "" {
		reference, err := solana.GenerateReference()
		if err != nil {
			return nil, fmt.Errorf("failed to generate reference: %w", err)
		}
		session.Reference = &reference
	}
	reference := strings.TrimSpace(*session.Reference)
	session.RailState["payer"] = account
	session.RailState["subscriber_wallet"] = account
	if err := s.repo.BindSolanaTransactionRequest(ctx, session, account, s.now()); err != nil {
		return nil, fmt.Errorf("%w: %v", ErrCollectionAttemptConflict, err)
	}

	terms := solanaPlanTerms{
		planID:     getUint64Field(session.RailState, "plan_id"),
		mintSymbol: getStringField(session.RailState, "mint_symbol"),
		amount:     getUint64Field(session.RailState, "amount_base_units"),
		period:     getUint64Field(session.RailState, "period_hours"),
	}
	if v := strings.TrimSpace(getStringField(session.RailState, "plan_created_at")); v != "" {
		terms.createdAt, _ = strconv.ParseInt(v, 10, 64)
	}

	tid, err := merchant.Require(ctx)
	if err != nil {
		return nil, err
	}

	res, err := s.solanaPrepareSubscribe.Prepare(ctx, recurring.PrepareSubscribeInput{
		MerchantID:       tid,
		SubscriberWallet: account,
		PlanID:           terms.planID,
		MintSymbol:       terms.mintSymbol,
		AmountBaseUnits:  terms.amount,
		PeriodHours:      terms.period,
		PlanCreatedAt:    terms.createdAt,
		Owner:            getStringField(session.RailState, "plan_owner"),
		Treasury:         getStringField(session.RailState, "treasury"),
		Reference:        reference,
	})
	if errors.Is(err, solana.ErrCosignerPays) {
		return nil, fmt.Errorf("%w: %v", ErrCollectionAttemptValidation, err)
	}
	if err != nil {
		return nil, err
	}
	if len(res.Transactions) == 0 {
		return nil, fmt.Errorf("%w: no subscribe transaction produced", ErrCollectionAttemptConflict)
	}

	// Record the PDA for the poller's confirm. The bundle is one-step (init
	// folded in for a first-time subscriber), so one signature settles it.
	if err := s.repo.SaveSolanaSubscriptionPDA(ctx, session.ID, reference, account, res.SubscriptionPDA, s.now()); err != nil {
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
func (s *CollectionAttemptService) ConfirmSolanaSubscribeSession(ctx context.Context, attemptID uuid.UUID, signature string) error {
	attempt, err := s.repo.GetByID(ctx, attemptID)
	if err != nil {
		return ErrCollectionAttemptNotFound
	}
	if attempt.Status == models.CollectionAttemptStatusSucceeded {
		return nil
	}
	if !solanaSubscribes(attempt) {
		return fmt.Errorf("%w: attempt %s subscribes to nothing", ErrCollectionAttemptValidation, attemptID)
	}
	if strings.TrimSpace(signature) == "" {
		return fmt.Errorf("%w: signature is required", ErrCollectionAttemptValidation)
	}
	return s.enrollSolanaInvoice(ctx, attempt, signature)
}

// solanaSettleDeadline: a Solana one-off attempt stays open while its
// reference still credits a transfer, so it never reads expired while it can
// still be paid.
func solanaSettleDeadline(quoteExpiresAt time.Time) time.Time {
	return quoteExpiresAt.Add(solana.LateSettlementWindow)
}

// solanaQuoteExpiresAt is when the attempt's Solana quote stops being offered.
func solanaQuoteExpiresAt(session *models.CollectionAttempt) (time.Time, bool) {
	raw := getStringField(session.RailState, "quote_expires_at")
	if raw == "" {
		return time.Time{}, false
	}
	at, err := time.Parse(time.RFC3339, raw)
	return at, err == nil
}
