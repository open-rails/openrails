package nmi

import (
	"context"
	"errors"
	"strings"

	nmiint "github.com/open-rails/openrails/internal/integrations/nmi"
	"github.com/open-rails/openrails/internal/modules/payments/charge"
)

// StoredCredentialFor derives NMI's credential-on-file fields from a charge's flow.
func StoredCredentialFor(c charge.Context) (*nmiint.StoredCredential, error) {
	return nmiint.StoredCredentialFor(c)
}

// IsHardDecline classifies parsed gateway response codes.
func IsHardDecline(code int) bool {
	return nmiint.IsHardDecline(code)
}

// FailureCode extracts the verbatim rail failure code from a parsed NMI decline.
func FailureCode(err *nmiint.CustomerVaultError) string {
	return nmiint.FailureCode(err)
}

// DirectCharger charges stored NMI instruments through the charge.Charger seam.
// Declines that the gateway parsed cleanly come back as Result{Declined:true};
// transient gateway conditions (communication errors, duplicate detection) and
// transport-ambiguous failures return an error for the caller's retry/verify
// machinery.
type DirectCharger struct {
	Client *nmiint.NMIClient
}

// NewDirectCharger constructs a DirectCharger over client.
func NewDirectCharger(client *nmiint.NMIClient) *DirectCharger {
	return &DirectCharger{Client: client}
}

var _ charge.Charger = (*DirectCharger)(nil)

func (c *DirectCharger) Charge(ctx context.Context, req charge.Request) (charge.Result, error) {
	if c == nil || c.Client == nil {
		return charge.Result{}, errors.New("nmi direct charger not initialized")
	}
	railCustomerRef := strings.TrimSpace(req.Instrument.CustomerRef)
	if railCustomerRef == "" {
		return charge.Result{}, errors.New("nmi instrument missing customer vault id")
	}
	if req.AmountMinor <= 0 {
		return charge.Result{}, errors.New("charge amount must be positive")
	}
	storedCredential, err := StoredCredentialFor(req.Context)
	if err != nil {
		return charge.Result{}, errors.Join(charge.ErrNotDispatched, err)
	}

	sale, err := c.Client.RunSale(ctx, nmiint.SaleParams{
		CustomerVaultID:  railCustomerRef,
		BillingID:        strings.TrimSpace(req.Instrument.MethodRef),
		Amount:           req.AmountMinor,
		Currency:         req.Currency,
		OrderDescription: req.Description,
		OrderID:          req.OrderRef,
		StoredCredential: storedCredential,
	})
	if err != nil {
		if errors.Is(err, nmiint.ErrNotDispatched) {
			return charge.Result{}, errors.Join(charge.ErrNotDispatched, err)
		}
		var pmErr *nmiint.CustomerVaultError
		if !nmiint.RequiresVerification(err) && errors.As(err, &pmErr) && IsHardDecline(pmErr.ResponseCode) {
			code := FailureCode(pmErr)
			message := pmErr.Error()
			return charge.Result{
				TransactionID:  pmErr.TransactionID,
				TokenType:      charge.TokenTypePSPToken,
				Declined:       true,
				FailureCode:    &code,
				FailureMessage: &message,
			}, nil
		}
		return charge.Result{}, err
	}

	res := charge.Result{
		TransactionID: strings.TrimSpace(sale.TransactionID),
		TokenType:     charge.TokenTypePSPToken,
	}
	if req.Context.Storing() {
		res.CapturedRef = res.TransactionID
	}
	return res, nil
}
