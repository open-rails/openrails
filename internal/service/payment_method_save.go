package service

import (
	"context"
	"net/http"
	"strings"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/cardguard"
	"github.com/open-rails/openrails/internal/custodians"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/merchants"
	"github.com/open-rails/openrails/internal/modules/checkout"
	"github.com/open-rails/openrails/internal/modules/merchantconfig"
	"github.com/open-rails/openrails/internal/modules/payments"
	"github.com/open-rails/openrails/internal/shared/apperr"
)

// SavePaymentMethodInput holds the validated HTTP input for saving a customer
// payment method across custodial token-intent, custodial session, Stripe, or
// NMI rails.
type SavePaymentMethodInput struct {
	User           *checkout.CustomerIdentity
	Params         billing.CreatePaymentMethodParams
	IdempotencyKey string
	ClientNetwork  string
	AdmitCard      func(card *billing.Card, hasToken bool) error
}

// SavePaymentMethodResult carries whichever card-save representation the rail
// produced (SavedCard for custodial/Stripe flows, Method for direct NMI save).
type SavePaymentMethodResult struct {
	SavedCard *checkout.SavedCard
	Method    *models.PaymentMethod
}

// SavePaymentMethod resolves the target PSP once and dispatches the card save
// to the appropriate custody or rail implementation.
func (s *Service) SavePaymentMethod(ctx context.Context, in SavePaymentMethodInput) (*SavePaymentMethodResult, error) {
	if in.Params.PSPID.IsZero() {
		return nil, apperr.Invalidf("psp_id must name a PSP").WithParam("psp_id")
	}
	pspID := in.Params.PSPID.UUID()

	var resolvedRail string
	if mid, err := merchant.Require(ctx); err == nil {
		if registry := merchants.Of(s.rt.DB); registry != nil {
			psp, found, readErr := registry.PSPScopeByID(ctx, mid, pspID)
			if readErr != nil {
				return nil, apperr.New(http.StatusServiceUnavailable, billing.CodeServiceUnavailable, "card custody unavailable")
			}
			if found {
				resolvedRail = psp.Rail
			}
			var vault *merchants.CustodianScope
			var vaultDesc custodians.Descriptor
			if found && psp.CustodianID != nil {
				custodian, ok, err := registry.CustodianScopeByID(ctx, mid, *psp.CustodianID)
				if err != nil || !ok {
					return nil, apperr.New(http.StatusServiceUnavailable, billing.CodeServiceUnavailable, "card custody unavailable")
				}
				vault = &custodian
				vaultDesc, _ = custodians.DescriptorOf(custodian.Kind)
			}
			if vault != nil && in.Params.Card != nil {
				return nil, apperr.Invalidf("direct card pass-through is not supported on a custodial PSP").WithParam("card")
			}
			if vault != nil && !vault.Archived && vaultDesc.CaptureMode == custodians.CaptureTokenIntent {
				if !found || psp.Archived || !vaultDesc.SupportsRail(models.Rail(psp.Rail)) {
					return nil, apperr.Invalidf("card setup through a token vault requires an available card PSP").WithParam("psp_id")
				}
				if s.rt.Collector == nil {
					return nil, apperr.New(http.StatusServiceUnavailable, billing.CodeServiceUnavailable, "card capture unavailable")
				}
				if err := s.admitBillingDetails(ctx, &in.Params); err != nil {
					return nil, err
				}
				saved, err := s.rt.Collector.SaveTokenVaultCard(db.WithCustodianID(ctx, vault.ID), in.Params, in.User)
				return &SavePaymentMethodResult{SavedCard: &saved}, err
			}
			if vault != nil && vaultDesc.CaptureMode == custodians.CaptureSession {
				if !found || psp.Archived {
					return nil, apperr.Invalidf("card setup through a vault requires an available PSP").WithParam("psp_id")
				}
				if s.rt.Collector == nil {
					return nil, apperr.New(http.StatusServiceUnavailable, billing.CodeServiceUnavailable, "card capture unavailable")
				}
				saved, err := s.rt.Collector.SaveCustodianCard(ctx, in.Params, in.IdempotencyKey, in.User, storedBillingDetails(in.Params.BillingDetails))
				return &SavePaymentMethodResult{SavedCard: &saved}, err
			}
		} else if s.rt.DB != nil {
			if row, err := s.rt.DB.Gen(ctx).GetPSP(ctx, gen.GetPSPParams{MerchantID: mid.UUID(), ID: pspID}); err == nil {
				resolvedRail = row.Rail
			}
		}
	}

	if in.Params.Card != nil {
		if in.AdmitCard != nil {
			if err := in.AdmitCard(in.Params.Card, strings.TrimSpace(in.Params.Token) != ""); err != nil {
				return nil, err
			}
		}
	} else if strings.TrimSpace(in.Params.Token) == "" {
		return nil, apperr.Invalidf("token or card is required").WithParam("token")
	}

	if resolvedRail == string(models.RailStripe) {
		if in.Params.Card != nil {
			return nil, apperr.Invalidf("a Stripe card is entered in Stripe's fields").WithParam("card")
		}
		if s.rt.Rails == nil || s.rt.Collector == nil {
			return nil, apperr.New(http.StatusServiceUnavailable, billing.CodeServiceUnavailable, "Stripe card save unavailable")
		}
		saved, err := s.rt.Collector.SaveStripeCard(ctx, pspID, in.Params.Token, in.User, s.rt.Rails)
		return &SavePaymentMethodResult{SavedCard: &saved}, err
	}

	if err := s.admitBillingDetails(ctx, &in.Params); err != nil {
		return nil, err
	}
	details := extractBillingInput(in.Params.BillingDetails)
	if details.Email == "" && in.User.Email != nil {
		details.Email = strings.TrimSpace(*in.User.Email)
	}
	create := &payments.CreatePaymentMethodRequest{
		PaymentToken:   strings.TrimSpace(in.Params.Token),
		Card:           (*cardguard.Card)(in.Params.Card),
		PSPID:          pspID,
		NameOnCard:     details.Name,
		Address1:       details.Line1,
		Address2:       details.Line2,
		City:           details.City,
		State:          details.State,
		Zip:            details.PostalCode,
		Country:        details.Country,
		Phone:          details.Phone,
		Email:          details.Email,
		BillingDetails: storedBillingDetails(in.Params.BillingDetails),
		ClientNetwork:  in.ClientNetwork,
	}
	pm, err := s.rt.RailPaymentMethodService.CreatePaymentMethod(ctx, in.User.ID, create)
	if err != nil {
		return nil, err
	}
	return &SavePaymentMethodResult{Method: pm}, nil
}

func (s *Service) admitBillingDetails(ctx context.Context, req *billing.CreatePaymentMethodParams) error {
	fields, err := merchantconfig.NewStore(s.rt.DB).BillingFields(ctx)
	if err != nil {
		return apperr.New(http.StatusServiceUnavailable, billing.CodeServiceUnavailable, "merchant configuration is unavailable")
	}
	details, err := merchantconfig.AdmitBillingDetails(fields, req.BillingDetails, "billing_details")
	if err != nil {
		return err
	}
	req.BillingDetails = details
	return nil
}

type billingDetailFields struct {
	Name, Email, Phone, Line1, Line2, City, State, PostalCode, Country string
}

func extractBillingInput(d *billing.BillingDetails) billingDetailFields {
	var in billingDetailFields
	if d == nil {
		return in
	}
	in.Name = trimOptStr(d.Name)
	in.Email = trimOptStr(d.Email)
	in.Phone = trimOptStr(d.Phone)
	if a := d.Address; a != nil {
		in.Line1 = trimOptStr(a.Line1)
		in.Line2 = trimOptStr(a.Line2)
		in.City = trimOptStr(a.City)
		in.State = trimOptStr(a.State)
		in.PostalCode = trimOptStr(a.PostalCode)
		in.Country = trimOptStr(a.Country)
	}
	return in
}

func storedBillingDetails(d *billing.BillingDetails) *billing.BillingDetails {
	in := extractBillingInput(d)
	text := func(v string) *string {
		if v == "" {
			return nil
		}
		return &v
	}
	return models.NormalizeBillingDetails(&billing.BillingDetails{
		Name:  text(in.Name),
		Email: text(in.Email),
		Phone: text(in.Phone),
		Address: &billing.BillingAddress{
			Line1:      text(in.Line1),
			Line2:      text(in.Line2),
			City:       text(in.City),
			State:      text(in.State),
			PostalCode: text(in.PostalCode),
			Country:    text(in.Country),
		},
	})
}

func trimOptStr(p *string) string {
	if p == nil {
		return ""
	}
	return strings.TrimSpace(*p)
}
