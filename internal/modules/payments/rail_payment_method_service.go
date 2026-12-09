package payments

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
	"github.com/jonboulle/clockwork"
	"github.com/open-rails/openrails/internal/cardguard"
	"github.com/open-rails/openrails/internal/config"
	"github.com/open-rails/openrails/internal/controls"
	"github.com/open-rails/openrails/internal/custodians"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/decline"
	"github.com/open-rails/openrails/internal/logx"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/merchants"
	"github.com/open-rails/openrails/internal/modules/payments/charge"
	"github.com/open-rails/openrails/internal/rails"
	"github.com/open-rails/openrails/internal/shared/apperr"
	"github.com/open-rails/openrails/internal/shared/cardholdername"
	"github.com/open-rails/openrails/internal/shared/timeutil"
	"github.com/open-rails/openrails/internal/shared/uuidutil"
)

type RailPaymentMethodService struct {
	CustodianTransports custodians.Transports
	MerchantSecrets     merchants.MerchantSecretReader
	// Rails dispatches rail-specific card vault operations.
	Rails           *rails.Registry
	ProviderSecrets *merchants.Service
	DB              *db.DB
	// DeleteIntents routes DeletePaymentMethod through the durable method_delete
	// provider intent; wired at runtime assembly.
	DeleteIntents PaymentMethodDeleteExecutor
	clock         clockwork.Clock

	// CardVaults routes a card the server received through the durable
	// nmi_card_vault provider intent; wired at runtime assembly.
	CardVaults CardVaultExecutor
	// DirectCard is true when deployment pci_compliance is saq_d; DirectCardFn,
	// when set, reads live deployment configuration.
	DirectCard   bool
	DirectCardFn func() bool
	Log          *slog.Logger
}

func (s *RailPaymentMethodService) directCardEnabled() bool {
	if s == nil {
		return false
	}
	if s.DirectCardFn != nil {
		return s.DirectCardFn()
	}
	return s.DirectCard
}

// now returns the current time from the service's clock, or time.Now() if no clock is set.
func (s *RailPaymentMethodService) now() time.Time { return timeutil.FirstClock(s.clock).Now() }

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

func (s *RailPaymentMethodService) Clock() clockwork.Clock {
	return s.clock
}

// CustodianTransport returns the optional test HTTP transport for custodian kind.
func (s *RailPaymentMethodService) CustodianTransport(kind string) http.RoundTripper {
	if s == nil {
		return nil
	}
	return s.CustodianTransports.TransportFor(kind)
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
	// BillingDetails are kept with the card and shown back.
	BillingDetails *billing.BillingDetails
	// AttemptTarget and AttemptOwner place the card's verification in its
	// purchase: the price being bought, or CardSave.
	AttemptTarget string
	AttemptOwner  CollectionOwner
	// ClientNetwork is the keyed hash of the network the customer entered
	// the card from, which its verification records.
	ClientNetwork string

	// Card is the card itself, accepted only when deployment pci_compliance is
	// saq_d on a supported non-custodial PSP; never beside PaymentToken. It is
	// wiped before CreatePaymentMethod returns.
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
	return errors.Is(err, rails.ErrCardRefused)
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

func NewRailPaymentMethodService(dbx *db.DB, clocks ...clockwork.Clock) *RailPaymentMethodService {
	return &RailPaymentMethodService{
		DB:    dbx,
		clock: timeutil.FirstClock(clocks...),
		Log:   dbx.Log,
	}
}

// CreatePaymentMethod creates a NMI customer vault and stores a local PaymentMethod.
// req.Provider names the PSP (account key, e.g. "primary") or a bare rail — the
// vault is created IN that PSP's account, and the row's rail comes from the
// resolved scope.
func (s *RailPaymentMethodService) CreatePaymentMethod(ctx context.Context, userID string, req *CreatePaymentMethodRequest) (*models.PaymentMethod, error) {
	defer req.Card.Zero()
	startedAt := time.Now() //openrails:clock elapsed duration
	var providerDuration time.Duration
	var databaseDuration time.Duration
	outcome := "failed"
	defer func() {
		s.Log.InfoContext(ctx, "Payment method create timing", "operation", "payment_method_create", "psp_id", req.PSPID.String(), "provider_duration_ms", providerDuration.Milliseconds(), "database_duration_ms", databaseDuration.Milliseconds(), "total_duration_ms", time.Since(startedAt).Milliseconds(), "outcome", outcome)
	}()

	if req.Card != nil {
		defer req.Card.Zero()
		if !s.directCardEnabled() {
			return nil, ErrDirectCardNotEnabled
		}
		if strings.TrimSpace(req.PaymentToken) != "" {
			return nil, ErrCardWithToken
		}
	}
	if req.PSPID == uuid.Nil {
		return nil, ErrPSPRequired
	}
	mid, err := merchant.Require(ctx)
	if err != nil {
		return nil, err
	}
	if (controls.View{DB: s.DB}).Posture(ctx, mid.UUID()).ReadOnly() {
		return nil, rails.ErrProviderReadOnly
	}
	vault, scope, err := s.resolveCardVaultForPSP(ctx, req.PSPID)
	if err != nil {
		if errors.Is(err, ErrPaymentMethodsUnsupportedOnRail) || errors.Is(err, ErrPSPUnavailable) {
			return nil, err
		}
		return nil, fmt.Errorf("PSP %s is not configured: %w", req.PSPID, err)
	}
	rail := scope.Rail
	pspID := &scope.ID
	target := rails.PSPTarget{
		MerchantID:  mid,
		ID:          scope.ID,
		Key:         scope.Key,
		Rail:        models.Rail(scope.Rail),
		Environment: scope.Environment,
		AccountID:   scope.AccountID,
		Declared:    scope.Declared,
		Settings:    scope.Settings,
	}
	// A PSP that cannot write refuses the card before it is sent.
	if checker, ok := rails.As[rails.WriteReadinessChecker](s.Rails, target.Rail); !ok {
		return nil, fmt.Errorf("PSP %s is not configured: its rail reports no write readiness", req.PSPID)
	} else if err := checker.CheckWritable(ctx, target); errors.Is(err, rails.ErrProviderReadOnly) {
		return nil, rails.ErrProviderReadOnly
	} else if err != nil {
		return nil, fmt.Errorf("PSP %s is not configured: %w", req.PSPID, err)
	}

	if req.Card != nil {
		if !rails.SupportsServerCardEntry(models.Rail(scope.Rail)) || scope.CustodianID != nil {
			return nil, apperr.Invalidf("direct card pass-through is not supported on this PSP").WithParam("card")
		}
	}

	firstName, lastName := nmiNameParts(req.FirstName, req.LastName, req.NameOnCard)
	canonicalName := cardholdername.Canonical(req.NameOnCard, req.FirstName, req.LastName)
	details := models.MergeBillingDetails(req.BillingDetails, nil)
	if canonicalName != "" {
		details = models.MergeBillingDetails(details, &billing.BillingDetails{Name: &canonicalName})
	}
	// Sandbox accounts on card-vault gateways can refuse any customer email that
	// is not the account owner's own address, which fails vault creation
	// outright. The email is not needed to vault a card, so a non-live PSP
	// omits it rather than block every sandbox purchase.
	vaultEmail := req.Email
	if !config.LiveEnvironment(scope.Rail, scope.Environment) {
		vaultEmail = ""
	}
	vaultData := rails.CardVaultBilling{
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
	providerStartedAt := time.Now() //openrails:clock elapsed duration
	var vaulted rails.VaultedCardResult
	if req.Card != nil {
		vaulted, err = s.vaultCard(ctx, vault, target, userID, methodID, rail, *pspID, vaultData, req)
	} else {
		vaulted, err = vault.CreateVaultedCard(ctx, target, vaultData)
	}
	providerDuration = time.Since(providerStartedAt)
	if err != nil {
		fields := []any{"user_id", userID}
		var cardRefusal *rails.CardRefusal
		hasRefusal := errors.As(err, &cardRefusal)
		if hasRefusal && cardRefusal.VaultAPI {
			fields = append(fields, "nmi_error_code", cardRefusal.Code)
			fields = append(fields, "nmi_error_message", cardRefusal.Message)
		}
		s.Log.With(fields...).ErrorContext(ctx, "Failed to create vault in provider", logx.Err(err))
		var refusal *PaymentMethodError
		if errors.As(err, &refusal) {
			return nil, err
		}
		if hasRefusal && cardRefusal.VaultAPI {
			answer := decline.Evidence{Rail: cardRefusal.Rail, Code: cardRefusal.Code}
			s.recordVerification(ctx, userID, pspID, req, Attempt{Answer: answer, Step: "vault"})
			if cardRefusal.CardRefused {
				return nil, &PaymentMethodError{Err: err, Message: "the payment provider refused the card", Rail: cardRefusal.Rail, Reason: billing.DeclineGeneric}
			}
		} else if hasRefusal {
			return nil, &PaymentMethodError{
				Err:            err,
				LocalizationID: cardRefusal.Code,
				Message:        fmt.Sprintf("failed to create payment method: %s", err.Error()),
			}
		}
		return nil, fmt.Errorf("failed to create payment method: %w", err)
	}

	// A saved card is kept for reuse: its storing verification establishes
	// the card_on_file agreement. A refused or unproven verification leaves
	// nothing saved; a retry verifies a new vault entry. A subscription that
	// later moves onto the card verifies its own recurring agreement.
	agreementRef, err := vault.VerifyStoredCredential(ctx, target, vaulted.CustomerRef, vaulted.MethodRef, "pmv-"+methodID.String(), false)
	if err != nil {
		_ = vault.DeleteEphemeralVault(ctx, target, vaulted.CustomerRef)
		if errors.Is(err, rails.ErrDuplicateTransaction) {
			return nil, ErrPaymentDuplicateRefused
		}
		var cardRefusal *rails.CardRefusal
		if errors.As(err, &cardRefusal) {
			code := strings.TrimSpace(cardRefusal.Code)
			if code == "" && cardRefusal.ResponseCode != 0 {
				code = fmt.Sprintf("nmi_response_%d", cardRefusal.ResponseCode)
			}
			answer := decline.Evidence{Rail: cardRefusal.Rail, Code: code, AVS: cardRefusal.AVS, CVV: cardRefusal.CVV, Text: cardRefusal.ResponseText}
			if !rails.RequiresVerification(err) {
				s.recordVerification(ctx, userID, pspID, req, Attempt{Answer: answer, TransactionID: cardRefusal.TransactionID, Step: "verify"})
			}
			return nil, &PaymentMethodError{Err: err, LocalizationID: code, Message: fmt.Sprintf("card verification failed: %s", err.Error()), Rail: cardRefusal.Rail, Reason: decline.ClassifyEvidence(answer).Reason}
		}
		return nil, fmt.Errorf("card verification did not complete; add the card again: %w", err)
	}

	customer, _ := billing.ParseCustomerID(userID)
	pm := &models.PaymentMethod{
		ID:         methodID,
		CustomerID: customer.UUID(),
		Rail:       models.Rail(rail),
		// Minting policy (deliberate): ONE vault customer PER CARD on rails
		// with HasRemoteCustomer=false — the vault id is an instrument-scoped
		// handle, never a person. The person is the local customer_id UUID.
		// Both handles are identity only. Collection ownership belongs to the
		// subscription and is not inferred from the presence of a billing ID.
		RailCustomerRef: vaulted.CustomerRef,
		RailMethodRef:   vaulted.MethodRef,

		CreatedAt:      s.now(),
		UpdatedAt:      s.now(),
		Card:           mergeEnteredCard(vaulted.Card, req.Card),
		BillingDetails: details,
		PspID:          pspID,
	}

	databaseStartedAt := time.Now() //openrails:clock elapsed duration
	if err := NewPaymentMethodRepo(s.DB).CreateStored(ctx, pm, charge.Mandate{Kind: charge.AgreementCardOnFile, InitialTransactionID: agreementRef}, s.now()); err != nil {
		databaseDuration = time.Since(databaseStartedAt)
		s.Log.ErrorContext(ctx, "Failed to store payment method locally", logx.Err(err), "user_id", userID, "vault_id", vaulted.CustomerRef)
		// Best-effort direct remote cleanup — deliberately NOT intent-routed:
		// the vault was created milliseconds ago and is referenced
		// nowhere; losing this delete leaves only an inert orphan entry.
		_ = vault.DeleteEphemeralVault(ctx, target, vaulted.CustomerRef)
		return nil, fmt.Errorf("failed to store payment method locally: %w", err)
	}
	databaseDuration = time.Since(databaseStartedAt)
	s.recordVerification(ctx, userID, pspID, req, Attempt{Approved: true, TransactionID: agreementRef, PaymentMethodID: &methodID, Step: "verify",
		Answer: decline.Evidence{CardBIN: vaulted.CardBIN, CardBrand: pm.Card.Brand, CardLast4: pm.Card.Last4}, TokenType: charge.TokenTypePSPToken})

	outcome = "success"
	s.Log.InfoContext(ctx, "Successfully created payment method", "user_id", userID, "vault_id", pm.RailCustomerRef)
	return pm, nil
}

var (
	// ErrDirectCardNotEnabled refuses raw card data when deployment
	// pci_compliance is not saq_d.
	ErrDirectCardNotEnabled = errors.New("direct card pass-through requires pci_compliance: saq_d")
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
	Billing         rails.CardVaultBilling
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

// pspScope resolves one PSP of the merchant's configuration by id.
func (s *RailPaymentMethodService) pspScope(ctx context.Context, mid billing.MerchantID, pspID uuid.UUID) (merchants.PSPScope, bool, error) {
	if s.ProviderSecrets == nil {
		return merchants.PSPScope{}, false, errors.New("PSP lookup unavailable")
	}
	return s.ProviderSecrets.PSPScopeByID(ctx, mid, pspID)
}

// vaultCard vaults a card the server received through its durable intent and
// reads the vault for the billing entry the gateway recorded.
func (s *RailPaymentMethodService) vaultCard(ctx context.Context, vault rails.CardVaultAdapter, target rails.PSPTarget, userID string, methodID uuid.UUID, rail string, pspID uuid.UUID, billingData rails.CardVaultBilling, req *CreatePaymentMethodRequest) (rails.VaultedCardResult, error) {
	card := req.Card
	if s.CardVaults == nil {
		return rails.VaultedCardResult{}, errors.New("card vault intent executor not wired")
	}
	out, err := s.CardVaults.ExecuteCardVault(ctx, CardVaultRequest{UserID: userID, PaymentMethodID: methodID, PspID: pspID, Rail: rail, Billing: billingData, Card: card})
	if err != nil {
		return rails.VaultedCardResult{}, fmt.Errorf("post card vault intent: %w", err)
	}
	switch {
	case out.VaultID != "":
		resp := rails.VaultedCardResult{CustomerRef: out.VaultID, Card: models.Card{Brand: card.Brand()}}
		if read, found, err := vault.ReadVaultedCard(ctx, target, out.VaultID); err == nil && found {
			resp.MethodRef = read.MethodRef
			resp.Card = read.Card
			resp.CardBIN = read.CardBIN
		}
		return resp, nil
	case out.Refused:
		code := decline.NMILocalizationID(out.ResponseCode)
		if code == "" {
			code = fmt.Sprintf("nmi_response_%d", out.ResponseCode)
		}
		answer := decline.Evidence{Rail: rail, Code: code, CardBrand: card.Brand(), CardLast4: card.LastFour()}
		s.recordVerification(ctx, userID, &pspID, req, Attempt{Answer: answer, Step: "vault"})
		return rails.VaultedCardResult{}, &PaymentMethodError{Err: errors.New("the gateway refused the card"), LocalizationID: code, Message: "failed to create payment method: the gateway refused the card", Rail: rail, Reason: decline.ClassifyEvidence(answer).Reason}
	case out.Unknown:
		return rails.VaultedCardResult{}, fmt.Errorf("card vault outcome unknown: %w", rails.ErrTransportAmbiguous)
	}
	return rails.VaultedCardResult{}, ErrCardNotSaved
}

var (
	// ErrPSPRequired: a card is saved with a named PSP.
	ErrPSPRequired = errors.New("psp_id is required")
	// ErrPSPUnavailable: the PSP is unknown or archived; new cards are not
	// saved with it.
	ErrPSPUnavailable = errors.New("the PSP does not take new cards")
)

// resolveCardVaultForPSP resolves the live PSP and its CardVaultAdapter for
// saving a new card.
func (s *RailPaymentMethodService) resolveCardVaultForPSP(ctx context.Context, pspID uuid.UUID) (rails.CardVaultAdapter, *merchants.PSPScope, error) {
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
	vault, ok := rails.As[rails.CardVaultAdapter](s.Rails, models.Rail(scope.Rail))
	if !ok {
		return nil, nil, errors.New("card vault adapter is not configured")
	}
	return vault, &scope, nil
}

func nmiNameParts(firstName, lastName, nameOnCard string) (string, string) {
	return cardholdername.Parts(nameOnCard, firstName, lastName)
}

func mergeEnteredCard(reported models.Card, entered *cardguard.Card) models.Card {
	if entered != nil {
		month, year := entered.ExpiryMonthYear()
		return models.Card{Brand: firstNonEmpty(entered.Brand(), reported.Brand), Last4: entered.LastFour(), ExpMonth: month, ExpYear: year}
	}
	return reported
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
// payments). Neither Done nor Terminal means an explicit retry is needed.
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

// PaymentMethodDeleteExecutor records and executes card erasures for the
// card's custodian. Implemented by intents.PaymentMethodDeleteThrough.
type PaymentMethodDeleteExecutor interface {
	ExecutePaymentMethodDelete(ctx context.Context, pm *models.PaymentMethod) (PaymentMethodDeleteOutcome, error)
	Erase(ctx context.Context, reqs []EraseRequest) []EraseResult
}

// Erase is the batch-first entrypoint for all card erasures (owner/staff
// DELETE, retention sweep, merchant purge).
func (s *RailPaymentMethodService) Erase(ctx context.Context, reqs []EraseRequest) []EraseResult {
	if s == nil || s.DeleteIntents == nil {
		out := make([]EraseResult, len(reqs))
		err := errors.New("card erasure executor not wired")
		for i, req := range reqs {
			var id uuid.UUID
			if req.PaymentMethod != nil {
				id = req.PaymentMethod.ID
			}
			out[i] = EraseResult{PaymentMethodID: id, Err: err}
		}
		return out
	}
	return s.DeleteIntents.Erase(ctx, reqs)
}

// DeletePaymentMethod executes a synchronous card erasure for an owner or staff
// request. Unconfirmed or parked erasures are finished by the durable worker.
func (s *RailPaymentMethodService) DeletePaymentMethod(ctx context.Context, pm *models.PaymentMethod) error {
	if pm == nil {
		return errors.New("payment method is required")
	}
	custodian, ok := custodians.Of(pm.Custodian)
	if !ok {
		return ErrPaymentMethodCustodianUnsupported
	}
	if custodian.DeleteOperation() == "" {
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

func (s *RailPaymentMethodService) countLiveSubscriptionsUsingPaymentMethod(ctx context.Context, pm *models.PaymentMethod) (int, error) {
	mid, err := merchant.Require(ctx)
	if err != nil {
		return 0, err
	}
	rows, err := s.DB.Gen(ctx).ListSubscriptionsPaidByMethods(ctx, gen.ListSubscriptionsPaidByMethodsParams{MerchantID: mid.UUID(), PaymentMethodIds: []uuid.UUID{pm.ID}})
	if err != nil {
		return 0, err
	}
	liveCount := 0
	for _, row := range rows {
		sub, err := models.SubscriptionFromGen(row.BillingSubscription)
		if err != nil {
			return 0, err
		}
		if !sub.CancelAtPeriodEnd && sub.Status.Live() {
			liveCount++
		}
	}
	return liveCount, nil
}

// recordVerification records the new card's verification answer. The
// answer already reached the buyer; a failed write is logged, never returned.
func (s *RailPaymentMethodService) recordVerification(ctx context.Context, userID string, pspID *uuid.UUID, req *CreatePaymentMethodRequest, a Attempt) {
	merchantID, ok := merchant.FromContext(ctx)
	if s.DB == nil || pspID == nil || !ok {
		return
	}
	customer, _ := billing.ParseCustomerID(userID)
	a.MerchantID, a.CustomerID, a.PSPID, a.Rail = merchantID.UUID(), customer.UUID(), *pspID, string(models.RailNMI)
	a.Kind, a.Owner, a.NewCard, a.At, a.Target = AttemptKindVerify, req.AttemptOwner, true, s.now(), req.AttemptTarget
	a.ClientNetwork = req.ClientNetwork
	if a.Target == "" {
		a.Target = CardSave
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
	if err := RecordAttempt(ctx, s.DB.Gen(ctx), a); err != nil {
		s.Log.ErrorContext(ctx, "record card verification attempt", logx.Err(err), "user_id", userID)
	}
}
