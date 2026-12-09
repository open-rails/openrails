package ccbill

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"net/url"
	"slices"
	"strings"

	"github.com/open-rails/openrails/internal/config"
	"github.com/open-rails/openrails/internal/rails"
)

// GenerateFlexFormURLParams are the inputs of a FlexForm subscription URL.
// Empty customer name and address fields are omitted from it: CCBill's page
// asks for them.
type GenerateFlexFormURLParams struct {
	Username      string `json:"username"`
	Email         string `json:"email"`
	CustomerFName string `json:"customer_fname"`
	CustomerLName string `json:"customer_lname"`
	Address1      string `json:"address1"`
	City          string `json:"city"`
	State         string `json:"state"`
	ZipCode       string `json:"zipcode"`
	Country       string `json:"country"`
	FlexID        string `json:"flex_id"`
	ReservationID string `json:"reservation_id"`
	// Currency is the ISO-4217 alpha-3 currency of the price sold (e.g. "eur").
	// Required: it decides the `currencyCode` CCBill bills in.
	Currency string `json:"currency"`
}

// FlexFormResponse contains the pay URL for CCBill.
type FlexFormResponse struct {
	RedirectURL string `json:"redirect_url"`
}

type CCBillClient struct {
	config          *config.CCBillConfig
	subaccount      string
	salt            string
	flexFormBaseURL string
	// ReadOnly signs no FlexForm: a signed link lets CCBill charge the
	// customer, so none is made while the merchant writes nothing.
	ReadOnly bool
}

// ErrReadOnly refuses a FlexForm link of a merchant whose provider writes are
// readonly.
var ErrReadOnly = rails.Sentinel("ccbill: no FlexForm link is signed while the merchant's provider writes are readonly", rails.ErrProviderReadOnly)

func requireConfig(cfg *config.CCBillConfig) *config.CCBillConfig {
	if cfg == nil {
		panic("ccbill config is required")
	}
	return cfg
}

const (
	sandboxFlexFormBase = "https://sandbox-api.ccbill.com/wap-frontflex/flexforms"
	prodFlexFormBase    = "https://api.ccbill.com/wap-frontflex/flexforms"
	defaultLanguage     = "English"
)

// ErrMissingSalt refuses a FlexForm client without its signing salt.
var ErrMissingSalt = rails.Sentinel("ccbill salt is required to sign FlexForm links", rails.ErrMissingSalt)

// NewClient creates a CCBill FlexForm client for cfg's default subaccount;
// a sandbox PSP (cfg.Sandbox) uses sandbox-api.ccbill.com over api.ccbill.com.
func NewClient(cfg *config.CCBillConfig) (*CCBillClient, error) {
	return NewClientForSubaccount(cfg, "")
}

// NewClientForSubaccount creates a CCBill FlexForm client bound to subacc
// (or cfg.DefaultSubaccount when empty) and its corresponding per-subaccount salt.
func NewClientForSubaccount(cfg *config.CCBillConfig, subacc string) (*CCBillClient, error) {
	cfg = requireConfig(cfg)
	subacc = strings.TrimSpace(subacc)
	if subacc == "" {
		subacc = strings.TrimSpace(cfg.DefaultSubaccount)
	}
	if subacc == "" && len(cfg.Subaccounts) == 1 {
		subacc = strings.TrimSpace(cfg.Subaccounts[0])
	}
	if subacc == "" {
		return nil, fmt.Errorf("ccbill subaccount is required to sign FlexForm links")
	}
	if len(cfg.Subaccounts) > 0 && !slices.Contains(cfg.Subaccounts, subacc) {
		return nil, fmt.Errorf("ccbill subaccount %q is not configured for account %s", subacc, cfg.ClientAccNum)
	}
	salt := cfg.SaltFor(subacc)
	if salt == "" {
		return nil, ErrMissingSalt
	}

	baseURL := prodFlexFormBase
	if cfg.Sandbox {
		baseURL = sandboxFlexFormBase
	}

	return &CCBillClient{
		config:          cfg,
		subaccount:      subacc,
		salt:            salt,
		flexFormBaseURL: strings.TrimRight(baseURL, "/"),
	}, nil
}

// Subaccount returns the CCBill subaccount this FlexForm client signs for.
func (c *CCBillClient) Subaccount() string {
	return c.subaccount
}

// GenerateFlexFormURL builds a signed FlexForm subscription pay URL.
func (c *CCBillClient) GenerateFlexFormURL(params *GenerateFlexFormURLParams) (*FlexFormResponse, error) {
	if c.ReadOnly {
		return nil, ErrReadOnly
	}
	if err := validateFlexFormIdentity(params.Username, params.Email, params.FlexID); err != nil {
		return nil, err
	}
	currencyCode, err := CurrencyCode(params.Currency)
	if err != nil {
		return nil, err
	}

	q := c.baseFlexFormQuery(params.Username, params.Email, currencyCode)
	setOptional(q, "customer_fname", params.CustomerFName)
	setOptional(q, "customer_lname", params.CustomerLName)
	setOptional(q, "address1", params.Address1)
	setOptional(q, "city", params.City)
	setOptional(q, "state", params.State)
	setOptional(q, "zipcode", params.ZipCode)
	setOptional(q, "country", params.Country)
	if reservationID := strings.TrimSpace(params.ReservationID); reservationID != "" {
		q.Set("reservationId", reservationID)
	}

	return c.flexFormResponse(params.FlexID, q), nil
}

func setOptional(query url.Values, key, value string) {
	if value = strings.TrimSpace(value); value != "" {
		query.Set(key, value)
	}
}

func (c *CCBillClient) computeSignature(query url.Values) string {
	hash := sha256.Sum256([]byte(c.createSignatureInput(query)))
	return hex.EncodeToString(hash[:])
}

// createSignatureInput is the outbound FlexForm signature input only: it binds
// just the username and goes to the browser, so it can never authenticate an
// inbound callback. Callbacks authenticate by source IP plus the armed
// clientAccnum/clientSubacc match.
func (c *CCBillClient) createSignatureInput(params url.Values) string {
	return params.Get("username") + c.salt
}

// GenerateUpgradeFlexFormURLParams contains parameters for generating CCBill upgrade FlexForm URLs
type GenerateUpgradeFlexFormURLParams struct {
	// Customer identity
	Username string `json:"username"`
	Email    string `json:"email"`

	// The new pricing tier to upgrade to
	FlexID string `json:"flex_id"`
	// Currency is the ISO-4217 alpha-3 currency of the target price.
	Currency string `json:"currency"`

	// The existing CCBill subscription ID to upgrade
	OriginalSubscriptionID string `json:"original_subscription_id"`
}

// GenerateUpgradeFlexFormURL builds a FlexForm URL that moves an existing
// subscription to another tier (up or down).
func (c *CCBillClient) GenerateUpgradeFlexFormURL(params *GenerateUpgradeFlexFormURLParams) (*FlexFormResponse, error) {
	if c.ReadOnly {
		return nil, ErrReadOnly
	}
	if err := validateFlexFormIdentity(params.Username, params.Email, params.FlexID); err != nil {
		return nil, err
	}
	if params.OriginalSubscriptionID == "" {
		return nil, fmt.Errorf("original_subscription_id is required")
	}
	currencyCode, err := CurrencyCode(params.Currency)
	if err != nil {
		return nil, err
	}

	q := c.baseFlexFormQuery(params.Username, params.Email, currencyCode)
	q.Set("originalSubscriptionId", params.OriginalSubscriptionID)

	return c.flexFormResponse(params.FlexID, q), nil
}

func validateFlexFormIdentity(username, email, flexID string) error {
	if username == "" || email == "" {
		return fmt.Errorf("username and email are required")
	}
	if flexID == "" {
		return fmt.Errorf("flex_id is required")
	}
	return nil
}

// baseFlexFormQuery takes the ISO-4217 NUMERIC currencyCode from CurrencyCode —
// never a literal, so the billed currency is always the price's currency.
// The FlexForm is the flex_id in the path; formName is legacy signup.cgi only.
func (c *CCBillClient) baseFlexFormQuery(username, email, currencyCode string) url.Values {
	q := url.Values{
		"clientAccnum": {c.config.ClientAccNum},
		"clientSubacc": {c.subaccount},
		"language":     {defaultLanguage},
		"currencyCode": {currencyCode},
		"email":        {email},
		"username":     {username},
	}
	q.Set("signature", c.computeSignature(url.Values{"username": {username}}))
	return q
}

func (c *CCBillClient) flexFormResponse(flexID string, query url.Values) *FlexFormResponse {
	return &FlexFormResponse{RedirectURL: fmt.Sprintf("%s/%s?%s", c.flexFormBaseURL, flexID, query.Encode())}
}

// TransactionID is a CCBill transaction id in its one spelling, the number:
// webhooks pad it with a leading zero (0912…), DataLink lists it as an
// integer (912…). Every CCBill transaction id OpenRails keeps is so spelled.
// SaleSubscriptionKey is the payment metadata naming the CCBill subscription
// a FlexForm sale opened: a sale held for refund has no subscription of its
// own, and its refund targets that one. SaleSubaccountKey names its subaccount.
const (
	SaleSubscriptionKey = "rail_subscription_id"
	SaleSubaccountKey   = "client_subacc"
)

func TransactionID(id string) string {
	id = strings.TrimSpace(id)
	if n := strings.TrimLeft(id, "0"); n != "" {
		return n
	}
	return id
}
