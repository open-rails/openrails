package payments

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/open-rails/openrails/internal/custodians"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/modules/payments/charge"
	"github.com/open-rails/openrails/internal/shared/moneyutil"
)

// TypeCardSale is the one-time card sale on every rail that charges a card
// directly (NMI vault or token sale, a custodian proxy's sale, Stripe engine
// PaymentIntent).
const TypeCardSale = "card_sale"

// saleRails are the rails whose one-time sale charges a saved PSP card.
var saleRails = map[string]bool{"nmi": true, "stripe": true}

// NMISalePayload is an invoice's accepted card sale: its money, instrument
// and binding. Paying settles the invoice's own frozen lines.
type NMISalePayload struct {
	RecoveryProbe bool `json:"recovery_probe,omitempty"`
	// FailoverRoutes are the remaining PSPs accepted for this purchase.
	FailoverRoutes []SaleFailoverRoute `json:"failover_routes,omitempty"`

	// InvoiceCaptchaSubjects preserves the initiating request's captcha subjects
	// (no address: a keyed hash of it) for worker completion.
	InvoiceCaptchaSubjects []string `json:"order_captcha_subjects,omitempty"`

	RequestFingerprint string           `json:"request_fingerprint"`
	Provider           string           `json:"provider"`
	PSP                string           `json:"psp"`
	Amount             int64            `json:"amount,string"`
	Currency           string           `json:"currency"`
	Description        string           `json:"description"`
	UserID             string           `json:"user_id"`
	E2ERunID           string           `json:"e2e_run_id,omitempty"`
	PaymentMethodID    uuid.UUID        `json:"payment_method_id"`
	Instrument         FrozenInstrument `json:"instrument"`
	PaymentID          uuid.UUID        `json:"payment_id"`
	AcceptedAt         time.Time        `json:"accepted_at"`
	// InvoiceID or CheckoutSessionID is what the sale pays: the operation is
	// its collection.
	InvoiceID         uuid.UUID `json:"order_id,omitzero"`
	CheckoutSessionID uuid.UUID `json:"checkout_session_id,omitzero"`
	// Recurring: the invoice has a recurring line, so the charge stores the
	// card for a recurring agreement.
	Recurring bool `json:"recurring,omitempty"`
	// ReuseConsent permits presenting a saved platform card to open a new
	// recurring agreement. Its one-time reference does not authorize renewals.
	ReuseConsent *charge.Mandate `json:"reuse_consent,omitempty"`
	// NewCard: the sale saved its card from the buyer's token or direct card,
	// so a decline removes any vault it created. On an invoice it is a card
	// just entered: the charge saves it and is its storing transaction (Token
	// or DirectCard on NMI, Instrument's pm_ on Stripe), and PaymentMethodID
	// names the method its success creates.
	NewCard bool `json:"new_card,omitempty"`
	// DirectCard: an NMI new-card sale whose card rides only in the request
	// context (never persisted); mutually exclusive with Token.
	DirectCard bool `json:"direct_card,omitempty"`
	// Token is an invoice's NMI Collect.js token, or the Basis Theory token
	// intent that collected a custodian-held card; Billing the vault's
	// details.
	Token   string          `json:"token,omitempty"`
	Billing *NewCardBilling `json:"billing,omitempty"`
	// Card is a new card as Stripe or the Basis Theory collection reported
	// it; Fingerprint is a new Stripe card's.
	Card        *models.Card `json:"card,omitempty"`
	Fingerprint string       `json:"fingerprint,omitempty"`
	// ClientNetwork is the keyed hash of the network the customer paid
	// from, which its attempt records; empty when unknown.
	ClientNetwork string `json:"client_network,omitempty"`
	// Reuse: the customer keeps the invoice's new card for one-click buys.
	// PurchaseScoped: a new card kept for this purchase only (one-time lines,
	// no Reuse): no stored-credential agreement, and nothing is saved.
	Reuse          bool `json:"reuse,omitempty"`
	PurchaseScoped bool `json:"purchase_scoped,omitempty"`
	// KeepDefault: the customer keeps their default card; the card pays the
	// subscriptions this sale buys as their own.
	KeepDefault bool `json:"keep_default,omitempty"`
	// CustodianBinding freezes the custodian policy binding for custodians that
	// require one (e.g. HyperSwitch's account/profile/deployment binding).
	CustodianBinding custodians.FrozenBinding `json:"custodian_binding,omitempty"`
}

type SaleFailoverRoute struct {
	PSPID uuid.UUID `json:"psp_id"`
	PSP   string    `json:"psp"`
	Rail  string    `json:"rail"`
}

// NewCardBilling is who a new NMI card bills, for its vault.
type NewCardBilling struct {
	FirstName string `json:"first_name,omitempty"`
	LastName  string `json:"last_name,omitempty"`
	Address1  string `json:"address1,omitempty"`
	Address2  string `json:"address2,omitempty"`
	City      string `json:"city,omitempty"`
	State     string `json:"state,omitempty"`
	Zip       string `json:"zip,omitempty"`
	Country   string `json:"country,omitempty"`
	Phone     string `json:"phone,omitempty"`
	Email     string `json:"email,omitempty"`
}

// Agreement is the stored-credential agreement the sale charges under: a
// recurring one for an invoice with a recurring line, none for a
// purchase-scoped card, else the card's card-on-file reuse.
func (p NMISalePayload) Agreement() charge.Agreement {
	switch {
	case p.Recurring:
		return charge.AgreementRecurring
	case p.PurchaseScoped:
		return charge.AgreementNone
	}
	return charge.AgreementCardOnFile
}

// SavesCard reports a new card the invoice's charge stores.
func (p NMISalePayload) SavesCard() bool {
	return p.NewCard && !p.PurchaseScoped
}

// ZeroVerify reports a $0 customer-present card verification that stores a
// recurring payment method for a first-cycle-free checkout.
func (p NMISalePayload) ZeroVerify() bool {
	return p.Amount == 0 && p.Recurring
}

func DecodeNMISalePayload(in gen.BillingAction) (NMISalePayload, error) {
	var p NMISalePayload
	if err := json.Unmarshal(in.Payload, &p); err != nil {
		return p, err
	}
	if err := moneyutil.RequireFiatCurrency(p.Currency); err != nil {
		return p, err
	}
	customer, err := uuid.Parse(p.UserID)
	return p, validateInvoiceSale(in, p, customer, err)
}

// boundTo reports a sale action that carries the payable context, customer and
// terms its payload froze (checkout_session_id lives on payment_collections).
func boundTo(in gen.BillingAction, p NMISalePayload, customer uuid.UUID) bool {
	same := func(column *uuid.UUID, frozen uuid.UUID) bool {
		return column == nil && frozen == uuid.Nil || column != nil && *column == frozen
	}
	return same(in.InvoiceID, p.InvoiceID) && same(in.CustomerID, customer) &&
		in.Amount != nil && *in.Amount == p.Amount && in.Currency != nil && *in.Currency == p.Currency
}

// validateInvoiceSale checks an invoice sale: money, instrument and binding.
func validateInvoiceSale(in gen.BillingAction, p NMISalePayload, customer uuid.UUID, parseErr error) error {
	if parseErr != nil || customer == uuid.Nil || in.ID == uuid.Nil || in.MerchantID == uuid.Nil || in.IntentType != TypeCardSale || !saleRails[in.Rail] || in.PspID == nil || *in.PspID != p.Instrument.PSPID || invalidInvoiceCustodianAddress(in, p.Instrument) || in.PriceID != nil ||
		(p.InvoiceID == uuid.Nil) == (p.CheckoutSessionID == uuid.Nil) || !boundTo(in, p, customer) ||
		p.PaymentID == uuid.Nil || p.PaymentMethodID == uuid.Nil || p.Amount < 0 || (p.Amount == 0 && (!p.Recurring || p.CheckoutSessionID == uuid.Nil)) || p.Currency != strings.ToUpper(strings.TrimSpace(p.Currency)) || p.AcceptedAt.IsZero() || !p.AcceptedAt.Equal(p.AcceptedAt.Truncate(time.Microsecond)) {
		return errors.New("card sale contradicts its payable")
	}
	digest, err := hex.DecodeString(p.RequestFingerprint)
	if err != nil || len(digest) != 32 || p.RequestFingerprint != strings.ToLower(p.RequestFingerprint) {
		return errors.New("invoice sale has no canonical request binding")
	}
	if err := p.Instrument.Validate(); err != nil {
		return err
	}
	nmiNewCard := in.Rail != "stripe" && p.NewCard
	// A HyperSwitch-held card pays an invoice that opens a subscription, as its
	// recurring storing charge. A merchant Basis Theory card pays one-time lines as
	// its token intent presents it: a new card, or one the customer holds.
	if err := ValidateCustodianBinding(nil, p.Instrument.Custodian, p.CustodianBinding); err != nil {
		return errors.New("invoice sale custody contradicts its invoice")
	}
	desc, descOK := custodians.DescriptorOf(p.Instrument.Custodian)
	custody := false
	switch {
	case !descOK:
		custody = false
	case desc.Bound:
		custody = true
	case desc.CaptureMode == custodians.CaptureSession:
		custody = desc.SupportsRail(models.Rail(in.Rail)) && p.Recurring && !p.NewCard
	case desc.CaptureMode == custodians.CaptureTokenIntent:
		source := p.Token != ""
		if !p.NewCard && p.Token == "" {
			consent := p.Instrument.Mandate
			if p.Recurring {
				consent = p.ReuseConsent
			}
			// A saved neutral-vault card presented in-person during cascading
			// failover (FailoverGroupID set) may open a fresh CIT storing
			// transaction on backup PSP B without a pre-existing mandate there.
			source = (consent != nil && consent.Kind == charge.AgreementCardOnFile && consent.InitialTransactionID != "") || in.FailoverGroupID != nil
		}
		custody = desc.SupportsRail(models.Rail(in.Rail)) && source && p.Instrument.RailCustomerRef == "" && p.NewCard == (p.Instrument.RailMethodRef == "")
	}
	tokenVault := descOK && desc.CaptureMode == custodians.CaptureTokenIntent
	if p.DirectCard && (in.Rail != string(models.RailNMI) || !p.NewCard || p.Token != "" || !descOK || !desc.Bound || p.Instrument.RailCustomerRef != "") {
		return errors.New("direct card sale is only valid for a new non-custodial NMI card without a token")
	}
	if p.ReuseConsent != nil && (!p.Recurring || p.NewCard || p.Token != "" || !tokenVault || p.Instrument.Mandate != nil) {
		return errors.New("reuse consent is only for a saved platform card opening a recurring agreement")
	}
	if !custody {
		return errors.New("invoice sale custody contradicts its invoice")
	}
	wantToken := nmiNewCard && !p.DirectCard
	if p.Provider != in.Rail || !tokenVault && ((p.Instrument.RailCustomerRef == "") != nmiNewCard || (p.Token != "") != wantToken || in.Rail == "stripe" && p.Instrument.RailMethodRef == "") ||
		p.PurchaseScoped != (p.NewCard && !p.Recurring && !p.Reuse) || p.Reuse && !p.NewCard || p.NewCard && p.Instrument.Mandate != nil {
		return errors.New("invoice sale instrument contradicts its invoice")
	}
	_, err = moneyutil.NativeToRailMinorExact(p.Currency, p.Amount)
	return err
}

func NMISaleOrderReference(id uuid.UUID, runID string) string {
	if runID = strings.TrimSpace(runID); runID != "" {
		sum := sha256.Sum256([]byte(runID))
		return fmt.Sprintf("%s_e2e_%x", id, sum[:4])
	}
	return id.String()
}

// invalidInvoiceCustodianAddress: a sale of a token-intent custodian card is
// addressed to exactly its custodian, any other sale to none.
func invalidInvoiceCustodianAddress(in gen.BillingAction, instrument FrozenInstrument) bool {
	desc, ok := custodians.DescriptorOf(instrument.Custodian)
	if !ok || desc.CaptureMode != custodians.CaptureTokenIntent {
		return in.CardVaultID != nil
	}
	return in.CardVaultID == nil || *in.CardVaultID != instrument.CustodianID
}
