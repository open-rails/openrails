package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/catalog"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/intents"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/modules/checkout"
	"github.com/open-rails/openrails/internal/modules/invoices"
	"github.com/open-rails/openrails/internal/modules/payments"
	"github.com/open-rails/openrails/internal/shared/apperr"
	"github.com/open-rails/openrails/internal/shared/moneyutil"
)

// errNoCollection: the session or invoice exists, but no payment was
// made with the key.
var errNoCollection = apperr.New(http.StatusNotFound, billing.CodeResourceNotFound, "No payment was made with this idempotency key.").WithParam("idempotency_key")

// GetInvoiceCollection reads the collection one payment request made on the
// invoice, by its Idempotency-Key. A nil actor is the already-authorized
// merchant route; customer callers supply their original scoped actor. No
// provider, clock expiry or idempotency write runs.
func (s *Service) GetInvoiceCollection(ctx context.Context, actor *InvoiceActor, id billing.InvoiceID, key string) (*billing.PaymentIntent, error) {
	if id.IsZero() {
		return nil, invoices.ErrNotFound
	}
	key, err := RequireIdempotencyKeyQuery(key)
	if err != nil {
		return nil, err
	}
	ctx, release, err := s.pin(ctx)
	if err != nil {
		return nil, err
	}
	defer release()
	rt, err := s.invoiceRuntime()
	if err != nil {
		return nil, err
	}
	mid, err := merchant.Require(ctx)
	if err != nil {
		return nil, err
	}
	var invoice *invoices.Invoice
	if actor == nil {
		invoice, err = rt.Invoices.Get(ctx, id.UUID())
	} else {
		invoice, err = rt.Invoices.GetForCustomer(ctx, actor.Customer.UUID(), id.UUID())
	}
	if err != nil {
		return nil, err
	}
	attemptID := checkout.CollectionID(mid.UUID(), invoice.ID, "pay:"+key)
	op, err := rt.DB.Gen(ctx).GetCollection(ctx, gen.GetCollectionParams{MerchantID: mid.UUID(), ID: attemptID})
	if err == nil {
		if op.CustomerID != invoice.CustomerID || op.InvoiceID == nil || *op.InvoiceID != invoice.ID {
			return nil, invoices.ErrNotFound
		}
		return collectionReceipt(op)
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return nil, err
	}
	act, err := rt.DB.Gen(ctx).GetAction(ctx, gen.GetActionParams{MerchantID: mid.UUID(), ID: attemptID})
	if errors.Is(err, pgx.ErrNoRows) || (err == nil && act.CollectionBoundAt == nil) {
		return nil, errNoCollection
	}
	if err != nil {
		return nil, err
	}
	if act.CustomerID == nil || *act.CustomerID != invoice.CustomerID || act.InvoiceID == nil || *act.InvoiceID != invoice.ID {
		return nil, invoices.ErrNotFound
	}
	return actionCollectionReceipt(act)
}

// GetCheckoutSessionCollection reads the collection the original checkout
// payment key made, of a session of the merchant (and of actor's customer
// when set). It performs no provider read or write.
func (s *Service) GetCheckoutSessionCollection(ctx context.Context, actor *InvoiceActor, id billing.CheckoutSessionID, key string) (*billing.PaymentIntent, error) {
	if id.IsZero() {
		return nil, checkout.ErrNotFound
	}
	key, err := RequireIdempotencyKeyQuery(key)
	if err != nil {
		return nil, err
	}
	ctx, release, err := s.pin(ctx)
	if err != nil {
		return nil, err
	}
	defer release()
	customer := uuid.Nil
	if actor != nil {
		customer = actor.Customer.UUID()
	}
	session, err := s.rt.Checkouts.Get(ctx, id, customer)
	if err != nil {
		return nil, err
	}
	attemptID := checkout.CollectionID(session.MerchantID, session.ID, "pay:"+key)
	op, err := s.rt.DB.Gen(ctx).GetCollection(ctx, gen.GetCollectionParams{MerchantID: session.MerchantID, ID: attemptID})
	if err == nil {
		if session.CustomerID == nil || op.CustomerID != *session.CustomerID || op.CheckoutSessionID == nil || *op.CheckoutSessionID != session.ID {
			return nil, checkout.ErrNotFound
		}
		return collectionReceipt(op)
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return nil, err
	}
	act, err := s.rt.DB.Gen(ctx).GetAction(ctx, gen.GetActionParams{MerchantID: session.MerchantID, ID: attemptID})
	if errors.Is(err, pgx.ErrNoRows) || (err == nil && act.CollectionBoundAt == nil) {
		return nil, errNoCollection
	}
	if err != nil {
		return nil, err
	}
	if session.CustomerID == nil || act.CustomerID == nil || *act.CustomerID != *session.CustomerID || act.CheckoutSessionID == nil || *act.CheckoutSessionID != session.ID {
		return nil, checkout.ErrNotFound
	}
	return actionCollectionReceipt(act)
}

func collectionReceipt(op gen.BillingPaymentCollection) (*billing.PaymentIntent, error) {
	amount, err := moneyutil.FormatMoney(op.Amount, op.Currency)
	if err != nil {
		return nil, err
	}
	out := &billing.PaymentIntent{ID: billing.PaymentIntentID(op.ID), CustomerID: billing.CustomerID(op.CustomerID),
		Status: collectionStatus(op), PSPID: billing.PSPID(op.PspID), Amount: amount, Currency: catalog.Currency(op.Currency)}
	if op.InvoiceID != nil {
		id := billing.InvoiceID(*op.InvoiceID)
		out.InvoiceID = &id
	}
	if op.CheckoutSessionID != nil {
		id := billing.CheckoutSessionID(*op.CheckoutSessionID)
		out.CheckoutSessionID = &id
	}
	if op.PaymentID != nil {
		id := billing.PaymentID(*op.PaymentID)
		out.PaymentID = &id
	}
	return out, nil
}

func actionCollectionReceipt(action gen.BillingAction) (*billing.PaymentIntent, error) {
	if action.CustomerID == nil || action.PspID == nil || action.Amount == nil || action.Currency == nil {
		return nil, fmt.Errorf("collection action %s missing bound terms", action.ID)
	}
	amount, err := moneyutil.FormatMoney(*action.Amount, *action.Currency)
	if err != nil {
		return nil, err
	}
	out := &billing.PaymentIntent{ID: billing.PaymentIntentID(action.ID), CustomerID: billing.CustomerID(*action.CustomerID),
		Status: actionCollectionStatus(action), PSPID: billing.PSPID(*action.PspID), Amount: amount, Currency: catalog.Currency(*action.Currency)}
	if action.InvoiceID != nil {
		id := billing.InvoiceID(*action.InvoiceID)
		out.InvoiceID = &id
	}
	if action.CheckoutSessionID != nil {
		id := billing.CheckoutSessionID(*action.CheckoutSessionID)
		out.CheckoutSessionID = &id
	}
	if action.PaymentID != nil {
		id := billing.PaymentID(*action.PaymentID)
		out.PaymentID = &id
	}
	// A card sale names the method it charged; a new card's is kept only once
	// it succeeded.
	if action.IntentType == payments.TypeCardSale && (action.Status == intents.StatusSucceeded || intents.EvidenceBool(action, "answer_booked")) {
		accepted, err := payments.DecodeNMISalePayload(action)
		if err != nil {
			return nil, err
		}
		if !accepted.PurchaseScoped && accepted.PaymentMethodID != uuid.Nil {
			value := billing.PaymentMethodID(accepted.PaymentMethodID)
			out.PaymentMethodID = &value
		}
	}
	return out, nil
}

// collectionStatus is an interactive collection's status as its payment stands.
func collectionStatus(op gen.BillingPaymentCollection) billing.PaymentIntentStatus {
	switch op.Status {
	case intents.StatusSucceeded:
		return billing.PaymentIntentSucceeded
	case intents.StatusFailedTerminal:
		return billing.PaymentIntentFailed
	case intents.StatusExpired:
		return billing.PaymentIntentExpired
	case models.OperationRequiresAction:
		return billing.PaymentIntentRequiresAction
	}
	return billing.PaymentIntentProcessing
}

// actionCollectionStatus is a direct charge action's status as its payment
// stands: a live run status is processing, unless its customer must authenticate.
func actionCollectionStatus(action gen.BillingAction) billing.PaymentIntentStatus {
	if intents.EvidenceBool(action, "answer_booked") {
		return billing.PaymentIntentSucceeded
	}
	switch action.Status {
	case intents.StatusSucceeded:
		return billing.PaymentIntentSucceeded
	case intents.StatusFailedTerminal:
		return billing.PaymentIntentFailed
	case intents.StatusExpired:
		return billing.PaymentIntentExpired
	case intents.StatusSuperseded, intents.StatusDiscarded:
		return billing.PaymentIntentCanceled
	}
	var evidence struct {
		AuthenticationRequired bool `json:"authentication_required"`
	}
	if json.Unmarshal(action.ResultEvidence, &evidence) == nil && evidence.AuthenticationRequired {
		return billing.PaymentIntentRequiresAction
	}
	return billing.PaymentIntentProcessing
}
