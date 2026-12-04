package nmi

import (
	"context"
	"errors"
	"net/url"
	"strconv"
	"strings"

	"github.com/google/uuid"

	nmiint "github.com/open-rails/openrails/internal/integrations/nmi"
	"github.com/open-rails/openrails/internal/modules/payments/charge"
	"github.com/open-rails/openrails/internal/rails"
)

// ValidateRecurringAccount keeps NMI references on their source gateway account
// until cross-account reference handling is confirmed.
func ValidateRecurringAccount(source, destination uuid.UUID) error {
	return charge.ValidateRecurringAccount(source, destination)
}

var _ rails.RecurringCharger = (*DirectCharger)(nil)

// ChargeInitialRecurring executes the direct sale leg of an accepted engine
// enrollment. Its caller owns consent, the durable submission fence, qualified
// receipt custody and atomic membership completion. No remote schedule is made.
func (c *DirectCharger) ChargeInitialRecurring(ctx context.Context, req charge.Request) (charge.Result, *rails.RecurringRefusal, error) {
	if req.Context.Initiator != charge.InitiatorCustomer {
		return recurringNotDispatched(errors.New("native recurring enrollment requires customer initiation"))
	}
	return c.chargeRecurring(ctx, req)
}

// ChargeRecurringMIT charges one accepted engine period against its recurring
// anchor. It never invokes rebill_subscription and never retries a sale.
func (c *DirectCharger) ChargeRecurringMIT(ctx context.Context, req charge.Request) (charge.Result, *rails.RecurringRefusal, error) {
	if req.Context.Initiator != charge.InitiatorMerchant || req.Context.Cites == nil {
		return recurringNotDispatched(errors.New("native recurring renewal requires its mandate's merchant initiation"))
	}
	return c.chargeRecurring(ctx, req)
}

func recurringNotDispatched(err error) (charge.Result, *rails.RecurringRefusal, error) {
	return charge.Result{}, nil, errors.Join(charge.ErrNotDispatched, err)
}

func (c *DirectCharger) chargeRecurring(ctx context.Context, req charge.Request) (charge.Result, *rails.RecurringRefusal, error) {
	if c == nil || c.Client == nil {
		return recurringNotDispatched(errors.New("native recurring transport unavailable"))
	}
	if req.Instrument.Rail != "nmi" || req.Context.Agreement != charge.AgreementRecurring ||
		(req.Context.Cites != nil && strings.TrimSpace(req.Context.Cites.InitialTransactionID) != req.Context.Cites.InitialTransactionID) ||
		req.OrderRef == "" || len(req.OrderRef) > 50 || strings.TrimSpace(req.OrderRef) != req.OrderRef || req.AmountMinor <= 0 {
		return recurringNotDispatched(errors.New("native recurring sale requires exact accepted recurring terms"))
	}
	sc, err := StoredCredentialFor(req.Context)
	if err != nil {
		return recurringNotDispatched(err)
	}
	if _, err := nmiint.WireAmount(req.AmountMinor, req.Currency); err != nil {
		return recurringNotDispatched(err)
	}
	// Reads can fail before the financial request. Such failures prove this call
	// did not dispatch; after RunSale starts every unclassified error is unknown.
	if err := c.Client.PrepareRecurringSale(ctx, req.Instrument.CustomerRef, req.Instrument.MethodRef); err != nil {
		return recurringNotDispatched(err)
	}
	sale, err := c.Client.RunSale(ctx, nmiint.SaleParams{
		CustomerVaultID: req.Instrument.CustomerRef, BillingID: req.Instrument.MethodRef,
		Amount: req.AmountMinor, Currency: req.Currency, OrderID: req.OrderRef,
		OrderDescription: req.Description, StoredCredential: sc,
	})
	if errors.Is(err, nmiint.ErrNotDispatched) {
		return recurringNotDispatched(err)
	}
	if errors.Is(err, nmiint.ErrDuplicateTransaction) && req.Context.Initiator == charge.InitiatorCustomer {
		// A customer-present request refused unprocessed resolves as not
		// executed; the customer sees the refusal and may try again.
		return recurringNotDispatched(err)
	}
	// A merchant-initiated renewal refused as a duplicate stays unknown: the
	// matching card and amount charge may be this period's payment, so a new
	// order is never sent until a provider read settles it.
	if err != nil {
		var refusal *nmiint.CustomerVaultError
		if !errors.As(err, &refusal) || !IsHardDecline(refusal.ResponseCode) {
			return charge.Result{}, nil, err
		}
		fields, parseErr := url.ParseQuery(refusal.RawResponse)
		code, codeErr := strconv.Atoi(fields.Get("response_code"))
		if parseErr != nil || codeErr != nil || fields.Get("response") != "2" || code != refusal.ResponseCode || code < 200 || code >= 300 {
			return charge.Result{}, nil, err
		}
		// Expose only the structured refusal (code, transaction id, AVS/CVV
		// letters). Gateway free text and raw bodies are not durable financial
		// proof and must not escape through engine evidence.
		answer := url.Values{"response": {"2"}, "response_code": {strconv.Itoa(code)}}
		for _, key := range []string{"transactionid", "avsresponse", "cvvresponse"} {
			if value := strings.TrimSpace(fields.Get(key)); value != "" {
				answer.Set(key, value)
			}
		}
		clean := &nmiint.CustomerVaultError{
			Message: "The payment provider refused the charge", ResponseCode: refusal.ResponseCode,
			LocalizationID: refusal.LocalizationID, RawResponse: answer.Encode(),
			TransactionID: refusal.TransactionID, AVSResponse: refusal.AVSResponse, CVVResponse: refusal.CVVResponse,
		}
		failureCode, message := FailureCode(clean), clean.Message
		cardRefusal := &rails.RecurringRefusal{
			Rail:          "nmi",
			ResponseCode:  clean.ResponseCode,
			Code:          failureCode,
			Message:       clean.Message,
			RawResponse:   clean.RawResponse,
			TransactionID: clean.TransactionID,
			AVS:           clean.AVSResponse,
			CVV:           clean.CVVResponse,
			HardDecline:   true,
			SaleRefusal:   nmiint.IsSaleRefusalCode(clean.ResponseCode),
		}
		return charge.Result{TokenType: charge.TokenTypePSPToken, Declined: true, FailureCode: &failureCode, FailureMessage: &message}, cardRefusal, nil
	}
	if sale == nil || strings.TrimSpace(sale.TransactionID) == "" || strings.TrimSpace(sale.TransactionID) != sale.TransactionID {
		return charge.Result{}, nil, errors.New("native recurring sale has no exact transaction reference; verification required")
	}
	result := charge.Result{TransactionID: sale.TransactionID, TokenType: charge.TokenTypePSPToken}
	if req.Context.Storing() {
		result.CapturedRef = result.TransactionID
	}
	return result, nil, nil
}
