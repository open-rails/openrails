package paymentmethods

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/open-rails/openrails/billing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jonboulle/clockwork"
	identity "github.com/open-rails/openrails/internal/billingidentity"
	"github.com/open-rails/openrails/internal/cardguard"
	"github.com/open-rails/openrails/internal/config"
	"github.com/open-rails/openrails/internal/controls"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/decline"
	"github.com/open-rails/openrails/internal/integrations/nmi"
	"github.com/open-rails/openrails/internal/logx"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/merchants"
	"github.com/open-rails/openrails/internal/modules/attempts"
	"github.com/open-rails/openrails/internal/modules/payments/charge"
	"github.com/open-rails/openrails/internal/modules/payments/rails"
	"github.com/open-rails/openrails/internal/railresolve"
	"github.com/open-rails/openrails/internal/shared/cardholdername"
	"github.com/open-rails/openrails/internal/shared/timeutil"
	"github.com/open-rails/openrails/internal/shared/uuidutil"
)

type RailPaymentMethodService struct {
	BasisTheoryTransport http.RoundTripper
	PaymentMethodService paymentMethodStore
	SubscriptionService  subscriptionReader
	MerchantSecrets      merchants.MerchantSecretReader
	// NMIClients is the runtime's single PSP-scoped NMI factory; nil builds
	// one from Config.
	NMIClients      *railresolve.NMIFactory
	ProviderSecrets *merchants.Service
	Config          *billing.Config
	DB              *db.DB
	// DeleteIntents routes DeletePaymentMethod through the durable nmi_vault_delete
	// provider intent (#674 tail); wired at runtime assembly.
	DeleteIntents PaymentMethodDeleteExecutor
	clock         clockwork.Clock

	// CardVaults routes a card the server received through the durable
	// nmi_card_vault provider intent (#1129); wired at runtime assembly.
	CardVaults CardVaultExecutor
	Log        *slog.Logger
}

type subscriptionReader interface {
	GetPaginatedByUserID(ctx context.Context, userID string, page, pageSize int) ([]models.Subscription, int, error)
}

type paymentMethodStore interface {
	Create(ctx context.Context, method *models.PaymentMethod) error
	CreateStored(ctx context.Context, method *models.PaymentMethod, storing charge.Mandate, at time.Time) error
	Update(ctx context.Context, method *models.PaymentMethod) error
	Delete(ctx context.Context, id uuid.UUID) error
	GetByUserID(ctx context.Context, userID string) ([]*models.PaymentMethod, error)
}

// now returns the current time from the service's clock, or time.Now() if no clock is set.
func (s *RailPaymentMethodService) now() time.Time {
	if s.clock != nil {
		return s.clock.Now()
	}
	return time.Now()
}

func (s *RailPaymentMethodService) SetMerchantSecretStore(store merchants.MerchantSecretReader) {
	if s == nil {
		return
	}
	s.MerchantSecrets = store
}

func (s *RailPaymentMethodService) SetPSPSecretResolver(resolver *merchants.Service) {
	if s == nil {
		return
	}
	s.ProviderSecrets = resolver
}

func (s *RailPaymentMethodService) SetClock(c clockwork.Clock) {
	s.clock = timeutil.FirstClock(c)
}

func (s *RailPaymentMethodService) Clock() clockwork.Clock {
	return s.clock
}

type CreatePaymentMethodRequest struct {
	PaymentToken string
	// PSPID is the PSP the card is saved with.
	PSPID      uuid.UUID
	NameOnCard string
	FirstName  string
	LastName   string
	Address1   string
	City       string
	State      string
	Zip        string
	Country    string
	Phone      string
	Email      string
	Company    string
	Address2   string
	Metadata   map[string]any
	// AttemptTarget and AttemptOwner place the card's verification in its
	// purchase (#1110): the price being bought, or attempts.CardSave.
	AttemptTarget string
	AttemptOwner  attempts.Owner
	// ClientNetwork is the keyed hash of the network the customer entered
	// the card from, which its verification records.
	ClientNetwork string

	// Card is the card itself, for a PSP whose card_entry is server (#1129);
	// never beside PaymentToken. It is wiped before CreatePaymentMethod returns.
	Card *cardguard.Card
}

// PaymentMethodError carries additional context for payment method creation failures, including localization codes.
type PaymentMethodError struct {
	Err            error
	LocalizationID string
	Message        string
	// Rail is the provider vocabulary LocalizationID belongs to ("" = nmi).
	Rail string
	// Reason is the decline reason classified with the refusal's full
	// evidence (AVS/CVV); empty means classify LocalizationID.
	Reason billing.DeclineReason
}

// CardRefused reports whether the provider refused the card: a verification
// decline or a refused vault entry. A request refused before any provider call,
// a request NMI rejected as such, or a transport failure, is not a refusal of
// the card.
func CardRefused(err error) bool {
	var pmErr *PaymentMethodError
	if errors.As(err, &pmErr) {
		return true
	}
	var v5 *nmi.V5Error
	return errors.As(err, &v5) && !v5.RequestRejected()
}

func (e *PaymentMethodError) Error() string {
	if e.Message != "" {
		return e.Message
	}
	if e.Err != nil {
		return e.Err.Error()
	}
	return "payment method error"
}

func (e *PaymentMethodError) Unwrap() error {
	return e.Err
}

func NewRailPaymentMethodService(pm *PaymentMethodService, sub subscriptionReader, dbx *db.DB, cfg *billing.Config, clocks ...clockwork.Clock) *RailPaymentMethodService {
	return &RailPaymentMethodService{
		PaymentMethodService: pm,
		SubscriptionService:  sub,
		Config:               cfg,
		DB:                   dbx,
		clock:                timeutil.FirstClock(clocks...),
		Log:                  dbx.Log,
	}
}

// CreatePaymentMethod creates a NMI customer vault and stores a local PaymentMethod.
// req.Provider names the PSP (account key, e.g. "mobius") or a bare rail — the
// vault is created IN that PSP's account, and the row's rail comes from the
// resolved scope.
func (s *RailPaymentMethodService) CreatePaymentMethod(ctx context.Context, userID string, req *CreatePaymentMethodRequest) (*models.PaymentMethod, error) {
	defer req.Card.Zero()
	startedAt := time.Now()
	var providerDuration time.Duration
	var databaseDuration time.Duration
	outcome := "failed"
	defer func() {
		s.Log.InfoContext(ctx, "Payment method create timing", "operation", "payment_method_create", "psp_id", req.PSPID.String(), "provider_duration_ms", providerDuration.Milliseconds(), "database_duration_ms", databaseDuration.Milliseconds(), "total_duration_ms", time.Since(startedAt).Milliseconds(), "outcome", outcome)
	}()

	if req.PSPID == uuid.Nil {
		return nil, ErrPSPRequired
	}
	mid, err := merchant.Require(ctx)
	if err != nil {
		return nil, err
	}
	if (controls.View{DB: s.DB}).Posture(ctx, mid.UUID()).ReadOnly() {
		return nil, nmi.ErrProviderReadOnly
	}
	client, scope, err := s.resolveNMIClientForPSP(ctx, req.PSPID)
	if err != nil {
		if errors.Is(err, ErrPaymentMethodsUnsupportedOnRail) || errors.Is(err, ErrPSPUnavailable) {
			return nil, err
		}
		return nil, fmt.Errorf("PSP %s is not configured: %w", req.PSPID, err)
	}
	rail := scope.Rail
	pspID := &scope.ID

	if req.Card != nil {
		if strings.TrimSpace(req.PaymentToken) != "" {
			return nil, ErrCardWithToken
		}
		if cardEntry(*scope) != config.CardEntryServer {
			return nil, ErrCardEntryNotEnabled
		}
	}

	firstName, lastName := nmiNameParts(req.FirstName, req.LastName, req.NameOnCard)
	canonicalName := cardholdername.Canonical(req.NameOnCard, req.FirstName, req.LastName)
	metadata := req.Metadata
	if canonicalName != "" {
		if metadata == nil {
			metadata = map[string]any{}
		}
		metadata["name_on_card"] = canonicalName
	}
	// NMI sandbox accounts refuse any customer email that is not the account
	// owner's own address (403 E_ACCESS_DENIED), which fails vault creation
	// outright. The email is not needed to vault a card, so a non-live PSP
	// omits it rather than block every sandbox purchase.
	vaultEmail := req.Email
	if !config.LiveEnvironment(scope.Rail, scope.Environment) {
		vaultEmail = ""
	}
	vaultData := nmi.CreateCustomerVaultData{
		PaymentToken: req.PaymentToken,
		FirstName:    firstName,
		LastName:     lastName,
		Address1:     req.Address1,
		City:         req.City,
		State:        req.State,
		Zip:          req.Zip,
		Country:      req.Country,
		Phone:        req.Phone,
		Email:        vaultEmail,
		Company:      req.Company,
		Address2:     req.Address2,
	}

	methodID := uuidutil.NewV7()
	providerStartedAt := time.Now()
	var nmiResponse *nmi.CreateCustomerVaultResponse
	if req.Card != nil {
		nmiResponse, err = s.vaultCard(ctx, client, userID, methodID, rail, *pspID, vaultData, req)
	} else {
		nmiResponse, err = client.CreateCustomerVault(ctx, vaultData)
	}
	providerDuration = time.Since(providerStartedAt)
	if err != nil {
		fields := []any{"user_id", userID}
		var v5 *nmi.V5Error
		if errors.As(err, &v5) {
			fields = append(fields, "nmi_error_code", v5.Code)
			fields = append(fields, "nmi_error_message", v5.Message)
		}
		s.Log.With(fields...).ErrorContext(ctx, "Failed to create vault in NMI", logx.Err(err))
		var refusal *PaymentMethodError
		if errors.As(err, &refusal) {
			return nil, err
		}
		if v5 != nil {
			answer := decline.Evidence{Rail: "nmi", Code: v5.Code}
			s.recordVerification(ctx, userID, pspID, req, attempts.Attempt{Answer: answer, Step: "vault"})
			if v5.CardRefused() {
				return nil, &PaymentMethodError{Err: err, Message: "the payment provider refused the card", Rail: "nmi", Reason: billing.DeclineGeneric}
			}
		}
		var nmiErr *nmi.CustomerVaultError
		if errors.As(err, &nmiErr) {
			return nil, &PaymentMethodError{
				Err:            err,
				LocalizationID: nmiErr.LocalizationID,
				Message:        fmt.Sprintf("failed to create payment method: %s", err.Error()),
			}
		}
		return nil, fmt.Errorf("failed to create payment method: %w", err)
	}

	// A saved card is kept for reuse: its storing verification establishes
	// the card_on_file agreement. A refused or unproven verification leaves
	// nothing saved; a retry verifies a new vault entry. A subscription that
	// later moves onto the card verifies its own recurring agreement.
	agreementRef, err := client.VerifyStoredCredential(ctx, nmiResponse.CustomerVaultID, nmiResponse.BillingID, "pmv-"+methodID.String(), false)
	if err != nil {
		_ = client.DeleteCustomerVault(ctx, nmi.DeleteCustomerVaultData{CustomerVaultID: nmiResponse.CustomerVaultID})
		if errors.Is(err, nmi.ErrDuplicateTransaction) {
			return nil, ErrPaymentDuplicateRefused
		}
		var nmiErr *nmi.CustomerVaultError
		if errors.As(err, &nmiErr) {
			code := strings.TrimSpace(nmiErr.LocalizationID)
			if code == "" && nmiErr.ResponseCode != 0 {
				code = fmt.Sprintf("nmi_response_%d", nmiErr.ResponseCode)
			}
			answer := decline.Evidence{Rail: "nmi", Code: code, AVS: nmiErr.AVSResponse, CVV: nmiErr.CVVResponse, Text: nmiErr.ResponseText}
			if !nmi.RequiresVerification(err) {
				s.recordVerification(ctx, userID, pspID, req, attempts.Attempt{Answer: answer, TransactionID: nmiErr.TransactionID, Step: "verify"})
			}
			return nil, &PaymentMethodError{Err: err, LocalizationID: code, Message: fmt.Sprintf("card verification failed: %s", err.Error()), Rail: "nmi", Reason: decline.ClassifyEvidence(answer).Reason}
		}
		return nil, fmt.Errorf("card verification did not complete; add the card again: %w", err)
	}

	pm := &models.PaymentMethod{
		Custodian:  models.CustodianPSP,
		ID:         methodID,
		CustomerID: identity.CustomerIDFromString(userID).UUID(),
		Rail:       models.Rail(rail),
		// #682 minting policy (deliberate): ONE NMI vault customer PER CARD —
		// the vault id is an instrument-scoped handle, never a person. NMI has
		// no person-level identity in our model (see rails registry
		// HasRemoteCustomer=false); the person is the local customer_id UUID.
		// Both handles are identity only. Collection ownership belongs to the
		// subscription and is not inferred from the presence of a billing ID.
		RailCustomerRef: nmiResponse.CustomerVaultID,
		RailMethodRef:   nmiResponse.BillingID,

		CreatedAt: s.now(),
		UpdatedAt: s.now(),
		Card:      vaultedCard(nmiResponse.Card, req.Card),
		Metadata:  metadata,
		PspID:     pspID,
	}

	databaseStartedAt := time.Now()
	if err := s.PaymentMethodService.CreateStored(ctx, pm, charge.Mandate{Kind: charge.AgreementCardOnFile, InitialTransactionID: agreementRef}, s.now()); err != nil {
		databaseDuration = time.Since(databaseStartedAt)
		s.Log.ErrorContext(ctx, "Failed to store payment method locally", logx.Err(err), "user_id", userID, "vault_id", nmiResponse.CustomerVaultID)
		// Best-effort direct remote cleanup — deliberately NOT intent-routed
		// (#674 tail): the vault was created milliseconds ago and is referenced
		// nowhere; losing this delete leaves only an inert orphan entry at NMI.
		_ = client.DeleteCustomerVault(ctx, nmi.DeleteCustomerVaultData{CustomerVaultID: nmiResponse.CustomerVaultID})
		return nil, fmt.Errorf("failed to store payment method locally: %w", err)
	}
	databaseDuration = time.Since(databaseStartedAt)
	s.recordVerification(ctx, userID, pspID, req, attempts.Attempt{Approved: true, TransactionID: agreementRef, PaymentMethodID: &methodID, Step: "verify",
		Answer: decline.Evidence{CardBIN: nmi.BINOf(nmiResponse.Card.CardNumber), CardBrand: pm.Card.Brand, CardLast4: pm.Card.Last4}, TokenType: charge.TokenTypePSPToken})

	outcome = "success"
	s.Log.InfoContext(ctx, "Successfully created payment method", "user_id", userID, "vault_id", pm.RailCustomerRef)
	return pm, nil
}

var (
	// ErrCardEntryNotEnabled refuses a card sent to a PSP whose card_entry is
	// browser: the firewall's answer to a card number, whatever field held it.
	ErrCardEntryNotEnabled = errors.New("card must be tokenized by the payment provider before calling OpenRails")
	// ErrCardWithToken refuses a request naming both a card and a token.
	ErrCardWithToken = errors.New("provide either card or payment_token, not both")
	// ErrCardNotSaved: the gateway holds no vault for the card and it cannot be
	// sent again; the customer enters it again.
	ErrCardNotSaved = errors.New("the card was not saved; enter it again")
)

// CardVaultRequest is one card to vault in a PSP's gateway account.
type CardVaultRequest struct {
	UserID          string
	PaymentMethodID uuid.UUID
	PspID           uuid.UUID
	Rail            string
	Billing         nmi.CreateCustomerVaultData
	Card            *cardguard.Card
}

// CardVaultOutcome mirrors the durable intent's state after its inline run.
// VaultID set = vaulted. Unknown = the gateway did not answer and does not
// show the vault yet. Otherwise nothing was vaulted: Refused with the
// gateway's response code, or the card must be entered again.
type CardVaultOutcome struct {
	VaultID, BillingID string
	Unknown            bool
	Refused            bool
	ResponseCode       int
	Reason             string
}

// CardVaultExecutor posts the nmi_card_vault intent and executes it in the
// request that carries the card. Implemented by intents.CardVaultThrough.
type CardVaultExecutor interface {
	ExecuteCardVault(ctx context.Context, req CardVaultRequest) (CardVaultOutcome, error)
}

func cardEntry(scope merchants.PSPScope) string {
	entry, err := config.CardEntry(scope.Rail, scope.Settings, scope.CustodianID != nil)
	if err != nil {
		return config.CardEntryBrowser
	}
	return entry
}

// CardEntryForPSP is where a PSP takes new cards: config.CardEntryServer only
// when its declaration says so.
func (s *RailPaymentMethodService) CardEntryForPSP(ctx context.Context, pspID uuid.UUID) (string, error) {
	mid, err := merchant.Require(ctx)
	if err != nil {
		return "", err
	}
	if s == nil || pspID == uuid.Nil {
		return config.CardEntryBrowser, nil
	}
	scope, ok, err := s.pspScope(ctx, mid, pspID)
	if err != nil {
		return "", err
	}
	if !ok {
		return "", pgx.ErrNoRows
	}
	return cardEntry(scope), nil
}

// pspScope resolves one PSP of the merchant's configuration by id.
func (s *RailPaymentMethodService) pspScope(ctx context.Context, mid billing.MerchantID, pspID uuid.UUID) (merchants.PSPScope, bool, error) {
	if s.ProviderSecrets == nil {
		return merchants.PSPScope{}, false, errors.New("PSP lookup unavailable")
	}
	return s.ProviderSecrets.PSPScopeByID(ctx, mid, pspID)
}

// ResolveClientForPSP arms the NMI client of one declared PSP.
func (s *RailPaymentMethodService) ResolveClientForPSP(ctx context.Context, rail string, pspID uuid.UUID) (*nmi.NMIClient, error) {
	client, _, err := s.resolveNMIClient(ctx, rail, &pspID)
	return client, err
}

// vaultCard vaults a card the server received through its durable intent and
// reads the vault for the billing entry the gateway recorded.
func (s *RailPaymentMethodService) vaultCard(ctx context.Context, client *nmi.NMIClient, userID string, methodID uuid.UUID, rail string, pspID uuid.UUID, billing nmi.CreateCustomerVaultData, req *CreatePaymentMethodRequest) (*nmi.CreateCustomerVaultResponse, error) {
	card := req.Card
	if s.CardVaults == nil {
		return nil, errors.New("card vault intent executor not wired")
	}
	out, err := s.CardVaults.ExecuteCardVault(ctx, CardVaultRequest{UserID: userID, PaymentMethodID: methodID, PspID: pspID, Rail: rail, Billing: billing, Card: card})
	if err != nil {
		return nil, fmt.Errorf("post card vault intent: %w", err)
	}
	switch {
	case out.VaultID != "":
		resp := &nmi.CreateCustomerVaultResponse{CustomerVaultID: out.VaultID, Card: nmi.V5BillingCardData{CardType: card.Brand()}}
		if customer, found, err := client.GetCustomer(ctx, out.VaultID); err == nil && found {
			if entry := customer.PrimaryBilling(); entry != nil {
				resp.BillingID, resp.Card = strings.TrimSpace(entry.ID), entry.PaymentDetails
			}
		}
		return resp, nil
	case out.Refused:
		code := decline.NMILocalizationID(out.ResponseCode)
		if code == "" {
			code = fmt.Sprintf("nmi_response_%d", out.ResponseCode)
		}
		answer := decline.Evidence{Rail: "nmi", Code: code, CardBrand: card.Brand(), CardLast4: card.LastFour()}
		s.recordVerification(ctx, userID, &pspID, req, attempts.Attempt{Answer: answer, Step: "vault"})
		return nil, &PaymentMethodError{Err: errors.New("the gateway refused the card"), LocalizationID: code, Message: "failed to create payment method: the gateway refused the card", Rail: "nmi", Reason: decline.ClassifyEvidence(answer).Reason}
	case out.Unknown:
		return nil, &nmi.TransportAmbiguousError{Err: errors.New("card vault outcome unknown")}
	}
	return nil, ErrCardNotSaved
}

func (s *RailPaymentMethodService) resolveNMIClient(ctx context.Context, provider string, pspID ...*uuid.UUID) (*nmi.NMIClient, *uuid.UUID, error) {
	queryMerchant, queryScopeErr := merchant.Require(ctx)
	if queryScopeErr != nil {
		return nil, nil, queryScopeErr
	}

	provider = strings.TrimSpace(strings.ToLower(provider))
	if provider == "" {
		return nil, nil, errors.New("rail is required")
	}

	if len(pspID) > 0 && pspID[0] != nil && *pspID[0] != uuid.Nil {
		if s == nil {
			return nil, nil, errors.New("PSP lookup unavailable")
		}
		scope, ok, err := s.pspScope(ctx, queryMerchant, *pspID[0])
		if err != nil {
			return nil, nil, err
		}
		if !ok {
			return nil, nil, errors.New("stamped provider account is unavailable for this merchant")
		}
		if !rails.SameRail(models.Rail(scope.Rail), models.Rail(provider)) {
			return nil, nil, fmt.Errorf("PSP %s belongs to rail %s, not %s", scope.ID, scope.Rail, provider)
		}
		client, err := s.resolveNMIClientForScope(ctx, scope)
		return client, &scope.ID, err
	}

	var scopeResolver *merchants.Service
	if s != nil {
		scopeResolver = s.ProviderSecrets
	}
	if rails.IsNMI(models.Rail(provider)) && s != nil && s.MerchantSecrets != nil && scopeResolver != nil {
		tid, err := merchant.Require(ctx)
		if err != nil {
			return nil, nil, err
		}
		scope, ok, err := scopeResolver.ActivePSPScope(ctx, tid, string(models.RailNMI))
		if err != nil {
			return nil, nil, fmt.Errorf("resolve merchant NMI account: %w", err)
		}
		if !ok {
			return nil, nil, errors.New("missing scoped merchant NMI PSP")
		}
		client, err := s.resolveNMIClientForScope(ctx, scope)
		if err != nil {
			return nil, nil, err
		}
		return client, &scope.ID, nil
	}

	return nil, nil, errors.New("missing client")
}

var (
	// ErrPSPRequired: a card is saved with a named PSP.
	ErrPSPRequired = errors.New("psp_id is required")
	// ErrPSPUnavailable: the PSP is unknown or archived; new cards are not
	// saved with it.
	ErrPSPUnavailable = errors.New("the PSP does not take new cards")
)

// resolveNMIClientForPSP arms the client of the live PSP a new card is saved
// with.
func (s *RailPaymentMethodService) resolveNMIClientForPSP(ctx context.Context, pspID uuid.UUID) (*nmi.NMIClient, *merchants.PSPScope, error) {
	if s == nil {
		return nil, nil, errors.New("PSP lookup unavailable")
	}
	mid, err := merchant.Require(ctx)
	if err != nil {
		return nil, nil, err
	}
	scope, ok, err := s.pspScope(ctx, mid, pspID)
	if err != nil {
		return nil, nil, err
	}
	if !ok || scope.Archived {
		return nil, nil, ErrPSPUnavailable
	}
	if !rails.SupportsPaymentMethodCRUD(models.Rail(scope.Rail)) {
		return nil, nil, RailPaymentMethodsUnsupported(scope.Rail)
	}
	client, err := s.resolveNMIClientForScope(ctx, scope)
	if err != nil {
		return nil, nil, err
	}
	return client, &scope, nil
}

func (s *RailPaymentMethodService) resolveNMIClientForScope(ctx context.Context, scope merchants.PSPScope) (*nmi.NMIClient, error) {
	if s == nil || s.MerchantSecrets == nil {
		return nil, errors.New("missing scoped merchant NMI secret for PSP")
	}
	mid, err := merchant.Require(ctx)
	if err != nil {
		return nil, err
	}
	factory := s.NMIClients
	if factory == nil {
		factory = &railresolve.NMIFactory{Postures: controls.View{DB: s.DB}, Log: s.Log}
	}
	return factory.Client(ctx, s.MerchantSecrets, mid, scope)
}

func nmiNameParts(firstName, lastName, nameOnCard string) (string, string) {
	return cardholdername.Parts(nameOnCard, firstName, lastName)
}

// vaultedCard is the saved card's display facts: the card itself when the
// server received it, else what the gateway reports for the vault entry.
// VaultedCard is a vault entry's card as NMI reports it.
func VaultedCard(reported nmi.V5BillingCardData) models.Card { return vaultedCard(reported, nil) }

func vaultedCard(reported nmi.V5BillingCardData, entered *cardguard.Card) models.Card {
	brand := firstNonEmpty(strings.TrimSpace(reported.CardType), nmi.CardBrandFromMaskedPAN(reported.CardNumber))
	card := models.ParseCard(brand, reported.CardNumber, reported.CardExp)
	if entered != nil {
		month, year := entered.ExpiryMonthYear()
		card = models.Card{Brand: firstNonEmpty(entered.Brand(), card.Brand), Last4: entered.LastFour(), ExpMonth: month, ExpYear: year}
	}
	return card
}

func firstNonEmpty(values ...string) string {
	for _, value := range values {
		if value != "" {
			return value
		}
	}
	return ""
}

// ErrPaymentDuplicateRefused: the provider refused the card verification
// unprocessed as a duplicate of an identical recent request; nothing was
// saved and the same request succeeds after its window.
var ErrPaymentDuplicateRefused = errors.New("the payment provider refused the card verification as a duplicate of an identical recent request; try again in a few minutes")

// ErrPaymentMethodDeleteProcessing means this request could not confirm removal.
// The ledger preserves the target and uncertainty for an explicit manual retry;
// no background worker completes it.
var (
	ErrPaymentMethodDeleteProcessing     = errors.New("payment method removal was not confirmed; retry explicitly")
	ErrPaymentMethodInUse                = errors.New("payment method is used by a live subscription")
	ErrPaymentMethodVaultUnqualified     = errors.New("the card's NMI vault holds other billing entries or does not name this card; OpenRails will not delete it")
	ErrPaymentMethodDeleteUnsafe         = errors.New("payment method cannot be deleted safely")
	ErrPaymentMethodProviderUnavailable  = errors.New("payment method provider is unavailable")
	ErrPaymentMethodCustodianUnsupported = errors.New("this custodian-held payment method operation is not supported")
)

// PaymentMethodDeleteProcessingError gives callers the accepted removal status.
type PaymentMethodDeleteProcessingError struct {
	Reference    uuid.UUID
	NeedsSupport bool
}

func (*PaymentMethodDeleteProcessingError) Error() string {
	return ErrPaymentMethodDeleteProcessing.Error()
}

func (*PaymentMethodDeleteProcessingError) Unwrap() error { return ErrPaymentMethodDeleteProcessing }

// PaymentMethodDeleteFailedError means the durable delete reached a terminal
// provider outcome. Reason is for operator logs; HTTP callers must return a
// stable, non-leaky message instead of exposing it to the customer.
type PaymentMethodDeleteFailedError struct {
	Reason string
}

func (e *PaymentMethodDeleteFailedError) Error() string {
	if e == nil || strings.TrimSpace(e.Reason) == "" {
		return "payment method deletion failed permanently"
	}
	return "payment method deletion failed permanently: " + e.Reason
}

// PaymentMethodDeleteOutcome mirrors the durable intent's post-execution state without
// importing the intents package (import cycle: intents → subscriptions →
// paymentmethods). Neither Done nor Terminal means an explicit retry is needed.
type PaymentMethodDeleteOutcome struct {
	// Done: the remote delete is confirmed and the card is no longer usable or listed.
	Done bool
	// InUse: the delete was superseded because a live subscription uses it.
	InUse bool
	// Terminal: the delete failed permanently; Reason says why.
	Terminal   bool
	Reason     string
	Processing *PaymentMethodDeleteProcessingError
}

// PaymentMethodDeleteExecutor records and executes a manual removal for the
// card's custodian. Implemented by intents.PaymentMethodDeleteThrough.
type PaymentMethodDeleteExecutor interface {
	ExecutePaymentMethodDelete(ctx context.Context, pm *models.PaymentMethod) (PaymentMethodDeleteOutcome, error)
}

// DeletePaymentMethod is an explicit synchronous request. The operation ledger
// retains locks and uncertain evidence for a manual retry; no worker retries it.
func (s *RailPaymentMethodService) DeletePaymentMethod(ctx context.Context, pm *models.PaymentMethod) error {
	if pm == nil {
		return errors.New("payment method is required")
	}
	if Discarded(pm) {
		return nil
	}
	if pm.Custodian != models.CustodianPSP && pm.Custodian != models.CustodianHyperSwitch && !models.BasisTheoryCustody(pm.Custodian) {
		return ErrPaymentMethodCustodianUnsupported
	}
	if pm.Custodian == models.CustodianPSP && !rails.SupportsPaymentMethodCRUD(models.Rail(strings.ToLower(string(pm.Rail)))) {
		return RailPaymentMethodsUnsupported(string(pm.Rail))
	}
	live, err := s.countLiveSubscriptionsUsingPaymentMethod(ctx, pm)
	if err != nil {
		return err
	}
	if live > 0 {
		return ErrPaymentMethodInUse
	}
	// Exact account/vault checks follow the completed-request fast path, so a
	// retry of an already-finished deletion needs no available provider client.
	if s.DeleteIntents == nil {
		return errors.New("manual card deletion executor not wired")
	}
	out, err := s.DeleteIntents.ExecutePaymentMethodDelete(ctx, pm)
	if err != nil {
		return fmt.Errorf("remove payment method: %w", err)
	}
	switch {
	case out.Done:
		s.Log.InfoContext(ctx, "Successfully deleted payment method", "vault_id", pm.RailCustomerRef)
		return nil
	case out.InUse:
		return ErrPaymentMethodInUse
	case out.Terminal:
		return &PaymentMethodDeleteFailedError{Reason: out.Reason}
	case out.Processing != nil:
		return out.Processing
	default:
		return ErrPaymentMethodDeleteProcessing
	}
}

// Discarded reports a card CleanupPaymentMethodBestEffort removed: its
// tombstone names no operation.
func Discarded(pm *models.PaymentMethod) bool {
	return pm != nil && pm.ParkReason == "removed:"+pm.ID.String()
}

// CleanupPaymentMethodBestEffort is the DIRECT delete for reactive decline-cleanup
// (purchase removing a vault it just created for a now-declined attempt).
// Deliberately NOT intent-routed (#674 tail): the vault is referenced nowhere,
// a lost delete leaves only an inert orphan entry at NMI (no billing state can
// act on it), and card-testing decline floods must not spam the intent ledger
// or burn the #679 destructive-volume budget. Durable user-initiated deletes
// go through DeletePaymentMethod.
func (s *RailPaymentMethodService) CleanupPaymentMethodBestEffort(ctx context.Context, pm *models.PaymentMethod) error {
	shared, client, err := s.deletePaymentMethodGuards(ctx, pm)
	if err != nil {
		return err
	}
	return s.deletePaymentMethodDirect(ctx, client, pm, shared)
}

// deletePaymentMethodGuards runs the shared pre-delete checks: no live subscription
// may use the method, the rail must resolve to a configured client (fail fast
// instead of parking a user-facing request), and a shared vault without a
// billing id is refused outright.
func (s *RailPaymentMethodService) deletePaymentMethodGuards(ctx context.Context, pm *models.PaymentMethod) (shared bool, client *nmi.NMIClient, err error) {
	if pm == nil {
		return false, nil, errors.New("payment method is required")
	}

	if pm.Custodian != models.CustodianPSP {
		return false, nil, ErrPaymentMethodCustodianUnsupported
	}

	rail := strings.ToLower(string(pm.Rail))
	if rail == "" {
		return false, nil, errors.New("payment method rail is required")
	}
	if !rails.SupportsPaymentMethodCRUD(models.Rail(rail)) {
		return false, nil, RailPaymentMethodsUnsupported(rail)
	}

	liveCount, err := s.countLiveSubscriptionsUsingPaymentMethod(ctx, pm)
	if err != nil {
		s.Log.ErrorContext(ctx, "Failed to check subscriptions for payment method", logx.Err(err), "vault_id", pm.RailCustomerRef, "user_id", pm.CustomerID.String())
		return false, nil, fmt.Errorf("failed to check payment method usage: %w", err)
	}
	if liveCount > 0 {
		return false, nil, fmt.Errorf("%w: %d subscription(s) not canceled", ErrPaymentMethodInUse, liveCount)
	}

	// #682 shared-vault handling: deleting the remote vault customer destroys
	// EVERY billing entry in it. Our minting policy is one vault per card, so
	// sharing only happens when an importer materialized a multi-card vault as
	// several payment-method rows — in that case delete ONLY this row's billing
	// entry (the vault survives for the sibling cards; NMI refuses to empty a
	// vault, so the LAST row's delete is the whole-vault delete).
	if s.DB != nil && strings.TrimSpace(pm.RailCustomerRef) != "" {
		n, err := NewPaymentMethodRepo(s.DB).CountSharingCustomerRef(ctx, rail, pm.HoldingPSP(), pm.RailCustomerRef, pm.ID)
		if err != nil {
			return false, nil, fmt.Errorf("failed to check payment method sharing: %w", err)
		}
		shared = n > 0
	}
	if shared && strings.TrimSpace(pm.RailMethodRef) == "" {
		// Cannot identify WHICH entry is this card — refuse rather than
		// destroy the siblings (an importer that shares vaults must record
		// per-row billing ids, see #682's shared-vault contract).
		return shared, nil, fmt.Errorf("%w: shared NMI customer %s has no billing id for this method", ErrPaymentMethodDeleteUnsafe, pm.RailCustomerRef)
	}

	client, _, err = s.resolveNMIClient(ctx, rail, pm.PspID)
	if err != nil {
		return shared, nil, fmt.Errorf("%w: rail %q: %w", ErrPaymentMethodProviderUnavailable, rail, err)
	}
	return shared, client, nil
}

func (s *RailPaymentMethodService) countLiveSubscriptionsUsingPaymentMethod(ctx context.Context, pm *models.PaymentMethod) (int, error) {
	var subs []*models.Subscription
	if s.DB != nil {
		mid, err := merchant.Require(ctx)
		if err != nil {
			return 0, err
		}
		rows, err := s.DB.Gen(ctx).ListSubscriptionsPaidByMethods(ctx, gen.ListSubscriptionsPaidByMethodsParams{MerchantID: mid.UUID(), PaymentMethodIds: []uuid.UUID{pm.ID}})
		if err != nil {
			return 0, err
		}
		for _, row := range rows {
			sub, err := models.SubscriptionFromGen(row.BillingSubscription)
			if err != nil {
				return 0, err
			}
			subs = append(subs, sub)
		}
	} else {
		if s.SubscriptionService == nil {
			return 0, errors.New("subscription service is not configured")
		}
		fallback, _, err := s.SubscriptionService.GetPaginatedByUserID(ctx, pm.CustomerID.String(), 1, 1000)
		if err != nil {
			return 0, err
		}
		subs = make([]*models.Subscription, 0, len(fallback))
		for i := range fallback {
			// Its own card, or the card it charges (PaymentMethod).
			own := fallback[i].PaymentMethodID != nil && *fallback[i].PaymentMethodID == pm.ID
			if own || (fallback[i].PaymentMethod != nil && fallback[i].PaymentMethod.ID == pm.ID) {
				subs = append(subs, &fallback[i])
			}
		}
	}

	liveCount := 0
	for _, sub := range subs {
		if sub.Status.Live() || sub.Status == models.StatusPending {
			liveCount++
		}
	}
	return liveCount, nil
}

// deletePaymentMethodDirect performs the remote delete (billing-entry-scoped for
// shared vaults, whole-vault otherwise) followed by the local removal.
func (s *RailPaymentMethodService) deletePaymentMethodDirect(ctx context.Context, client *nmi.NMIClient, pm *models.PaymentMethod, shared bool) error {
	if shared {
		if err := client.DeleteCustomerBillingEntry(ctx, pm.RailCustomerRef, pm.RailMethodRef); err != nil {
			s.Log.ErrorContext(ctx, "Failed to delete vault billing entry from NMI", logx.Err(err), "vault_id", pm.RailCustomerRef, "billing_id", pm.RailMethodRef)
			return fmt.Errorf("failed to delete payment method entry: %w", err)
		}
		return s.PaymentMethodService.Delete(ctx, pm.ID)
	}

	if err := client.DeleteCustomerVault(ctx, nmi.DeleteCustomerVaultData{CustomerVaultID: pm.RailCustomerRef}); err != nil {
		s.Log.ErrorContext(ctx, "Failed to delete vault from NMI", logx.Err(err), "vault_id", pm.RailCustomerRef)
		return fmt.Errorf("failed to delete payment method: %w", err)
	}

	if err := s.PaymentMethodService.Delete(ctx, pm.ID); err != nil {
		s.Log.ErrorContext(ctx, "Failed to delete vault locally", logx.Err(err), "vault_id", pm.RailCustomerRef)
		return fmt.Errorf("failed to delete local vault record: %w", err)
	}

	s.Log.InfoContext(ctx, "Successfully deleted payment method", "vault_id", pm.RailCustomerRef)
	return nil
}

// ResolveClientForPaymentMethod resolves the per-merchant NMI client for the
// payment method's rail + declared PSP — the surface the
// nmi_vault_delete intent handler executes through.
func (s *RailPaymentMethodService) ResolveClientForPaymentMethod(ctx context.Context, pm *models.PaymentMethod) (*nmi.NMIClient, error) {
	if pm == nil || pm.Custodian != models.CustodianPSP {
		return nil, ErrPaymentMethodCustodianUnsupported
	}

	rail := strings.ToLower(string(pm.Rail))
	if rail == "" {
		return nil, errors.New("payment method rail is required")
	}
	client, _, err := s.resolveNMIClient(ctx, rail, pm.PspID)
	return client, err
}

// GetUserPaymentMethods lists all vaults for a user
func (s *RailPaymentMethodService) GetUserPaymentMethods(ctx context.Context, userID string) ([]*models.PaymentMethod, error) {
	return s.PaymentMethodService.GetByUserID(ctx, userID)
}

// recordVerification records the new card's verification answer (#1110). The
// answer already reached the buyer; a failed write is logged, never returned.
func (s *RailPaymentMethodService) recordVerification(ctx context.Context, userID string, pspID *uuid.UUID, req *CreatePaymentMethodRequest, a attempts.Attempt) {
	merchantID, ok := merchant.FromContext(ctx)
	if s.DB == nil || pspID == nil || !ok {
		return
	}
	a.MerchantID, a.CustomerID, a.PSPID, a.Rail = merchantID.UUID(), identity.CustomerIDFromString(userID).UUID(), *pspID, string(models.RailNMI)
	a.Kind, a.Owner, a.NewCard, a.At, a.Target = attempts.Verify, req.AttemptOwner, true, s.now(), req.AttemptTarget
	a.ClientNetwork = req.ClientNetwork
	if a.Target == "" {
		a.Target = attempts.CardSave
	}
	// A card the request carried labels its own attempt.
	if c := req.Card; c != nil {
		a.Answer.CardBIN = c.BIN()
		if a.Answer.CardBrand == "" {
			a.Answer.CardBrand = c.Brand()
		}
		if a.Answer.CardLast4 == "" {
			a.Answer.CardLast4 = c.LastFour()
		}
	}
	if err := attempts.Record(ctx, s.DB.Gen(ctx), a); err != nil {
		s.Log.ErrorContext(ctx, "record card verification attempt", logx.Err(err), "user_id", userID)
	}
}
