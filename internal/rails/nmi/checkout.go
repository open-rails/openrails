package nmi

import (
	"context"
	"errors"
	"log/slog"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/open-rails/openrails/internal/config"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/decline"
	nmiint "github.com/open-rails/openrails/internal/integrations/nmi"
	"github.com/open-rails/openrails/internal/logx"
	"github.com/open-rails/openrails/internal/rails"
	"github.com/open-rails/openrails/internal/shared/moneyutil"
)

const customerIssuerReadTimeout = 2 * time.Second

var (
	_ rails.WriteReadinessChecker     = (*Rail)(nil)
	_ rails.CardCheckoutAdapter       = (*Rail)(nil)
	_ rails.SubscriptionChangeAdapter = (*Rail)(nil)
)

func (r *Rail) receiptClient(ctx context.Context, target rails.PSPTarget) (*nmiint.NMIClient, error) {
	if target.MerchantID.UUID() == uuid.Nil || target.ID == uuid.Nil {
		return nil, errors.New("receipt requires its accepted provider account")
	}
	id := target.ID
	client, ok, err := r.armer().ResolveNMIClient(ctx, target.MerchantID.UUID(), &id)
	if err != nil {
		return nil, err
	}
	if !ok || client == nil {
		return nil, errors.New("accepted provider account cannot be armed")
	}
	owner, account := client.AccountIdentity()
	if owner != target.MerchantID.UUID() || account != target.ID {
		return nil, errors.New("NMI reader is armed for another provider account")
	}
	return client, nil
}

// CheckArmed verifies whether the NMI PSP can be armed. Returns (false, nil)
// when no account is declared; preserves *psphold.Held on err.
func (r *Rail) CheckArmed(ctx context.Context, target rails.PSPTarget) (bool, error) {
	var pspID *uuid.UUID
	if target.ID != uuid.Nil {
		id := target.ID
		pspID = &id
	}
	client, ok, err := r.armer().ResolveNMIClient(ctx, target.MerchantID.UUID(), pspID)
	if err != nil {
		return false, err
	}
	return ok && client != nil, nil
}

// CheckWritable verifies that target is armed and not read-only.
func (r *Rail) CheckWritable(ctx context.Context, target rails.PSPTarget) error {
	client, err := r.nmiClientForTarget(ctx, target)
	if err != nil {
		return err
	}
	if client.ReadOnly {
		return nmiint.ErrProviderReadOnly
	}
	return nil
}

// ProxyTarget arms the NMI gateway destination, security key, and verified
// posture handle for a neutral custodian proxy.
func (r *Rail) ProxyTarget(ctx context.Context, target rails.PSPTarget) (rails.ProxyGatewayTarget, error) {
	svc := r.merchants()
	if svc == nil {
		return rails.ProxyGatewayTarget{}, errors.New("merchant configuration is not wired")
	}
	scope, err := r.resolveScope(ctx, target)
	if err != nil {
		return rails.ProxyGatewayTarget{}, err
	}
	factory := r.armer().factory()
	settings, err := factory.Settings(ctx, svc.Secrets(), target.MerchantID, scope)
	if err != nil {
		return rails.ProxyGatewayTarget{}, err
	}
	posture, err := factory.ProxyPosture(target.MerchantID, scope, settings)
	if err != nil {
		return rails.ProxyGatewayTarget{}, err
	}
	return rails.ProxyGatewayTarget{
		Rail:        models.RailNMI,
		Destination: posture.DirectPostURL,
		Secret:      posture.SecurityKey,
		Gateway:     posture,
	}, nil
}

// SubmitCardSale submits one direct NMI sale (token, raw card, or saved vault card).
func (r *Rail) SubmitCardSale(ctx context.Context, target rails.PSPTarget, params rails.CardSaleParams) (rails.CardSaleResult, error) {
	defer params.Card.Zero()
	scope, err := r.resolveScope(ctx, target)
	if err != nil {
		return rails.CardSaleResult{}, err
	}
	client, err := r.armer().NMIClient(ctx, target.MerchantID, scope)
	if err != nil {
		return rails.CardSaleResult{}, err
	}
	sc, err := StoredCredentialFor(params.ChargeContext)
	if err != nil {
		return rails.CardSaleResult{}, err
	}
	saleParams := nmiint.SaleParams{
		PaymentToken:     strings.TrimSpace(params.PaymentToken),
		Card:             params.Card,
		CustomerVaultID:  strings.TrimSpace(params.CustomerRef),
		BillingID:        strings.TrimSpace(params.MethodRef),
		Amount:           params.AmountMinor,
		Currency:         params.Currency,
		OrderDescription: params.OrderDescription,
		OrderID:          params.OrderRef,
		StoredCredential: sc,
	}
	if params.SaveCard {
		var billing rails.CardVaultBilling
		if params.Billing != nil {
			billing = *params.Billing
		}
		vault := nmiVaultDataFromBilling(billing, config.LiveEnvironment(scope.Rail, scope.Environment))
		saleParams.SaveCard = &vault
	}
	sale, err := client.RunSale(ctx, saleParams)
	if err != nil {
		return rails.CardSaleResult{}, err
	}
	out := rails.CardSaleResult{
		TransactionID:        strings.TrimSpace(sale.TransactionID),
		NetworkTransactionID: strings.TrimSpace(sale.NetworkTransactionID),
		CustomerVaultID:      strings.TrimSpace(sale.CustomerVaultID),
	}
	return out, nil
}

// ReadCardSaleReceipt reads back qualified sale evidence on target.
func (r *Rail) ReadCardSaleReceipt(ctx context.Context, target rails.PSPTarget, query rails.CollectionReceiptQuery) (rails.SaleEvidence, bool, error) {
	client, err := r.receiptClient(ctx, target)
	if err != nil {
		return rails.SaleEvidence{}, false, err
	}
	if query.EngineRecurring && !query.Proxied {
		return client.ReadRecurringSaleEvidence(ctx, query.OrderReference, query.Reference, query.CustomerRef, query.MethodRef)
	}
	return client.ReadSaleEvidence(ctx, query.OrderReference, query.Reference)
}

// ReadOrderAttempts reads visible NMI transactions under one accepted attempt.
func (r *Rail) ReadOrderAttempts(ctx context.Context, target rails.PSPTarget, orderRef, description string, amountMinor moneyutil.Cents, currency, customerRef, methodRef string, proxied bool) (rails.OrderAttempts, error) {
	client, err := r.receiptClient(ctx, target)
	if err != nil {
		return rails.OrderAttempts{}, err
	}
	var out rails.OrderAttempts
	if description == "" && amountMinor == 0 && !proxied && customerRef == "" && methodRef == "" {
		out, err = client.ReadOrderAttempts(ctx, orderRef)
	} else {
		accepted := nmiint.SaleParams{
			OrderID:          orderRef,
			OrderDescription: description,
			Amount:           amountMinor,
			Currency:         currency,
		}
		if proxied {
			out, err = client.ReadCustodianOrderAttempts(ctx, accepted)
		} else {
			accepted.CustomerVaultID, accepted.BillingID = customerRef, methodRef
			out, err = client.ReadRecurringOrderAttempts(ctx, accepted)
		}
	}
	if err == nil && out.Declined {
		out.DeclineIsSaleRefusal = nmiint.IsSaleRefusalCode(out.DeclineCode)
	}
	return out, err
}

// ReadVaultTransactions reads every transaction on customerRef since since.
func (r *Rail) ReadVaultTransactions(ctx context.Context, target rails.PSPTarget, customerRef string, since time.Time) ([]rails.VaultTransaction, error) {
	if strings.TrimSpace(customerRef) == "" {
		return nil, errors.New("operation has no NMI vault to read")
	}
	client, err := r.receiptClient(ctx, target)
	if err != nil {
		return nil, err
	}
	return client.ReadVaultTransactions(ctx, customerRef, since)
}

// ReadIssuerAnswer reads issuer decline evidence for one declined transaction.
func (r *Rail) ReadIssuerAnswer(ctx context.Context, target rails.PSPTarget, transactionID string, customerWaiting bool) decline.Evidence {
	if strings.TrimSpace(transactionID) == "" {
		return decline.Evidence{}
	}
	client, err := r.receiptClient(ctx, target)
	if err != nil {
		if r.deps.Log != nil {
			r.deps.Log.WarnContext(ctx, "NMI decline classified without the issuer's answer", "transaction_id", transactionID, logx.Err(err))
		}
		return decline.Evidence{}
	}
	return readNMIIssuerAnswer(ctx, r.deps.Log, client, transactionID, customerWaiting)
}

func readNMIIssuerAnswer(ctx context.Context, logger *slog.Logger, client *nmiint.NMIClient, transactionID string, customerWaiting bool) decline.Evidence {
	if strings.TrimSpace(transactionID) == "" {
		return decline.Evidence{}
	}
	if customerWaiting {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, customerIssuerReadTimeout)
		defer cancel()
	}
	issuer, err := client.IssuerAnswer(ctx, transactionID)
	if err != nil {
		if logger != nil {
			logger.WarnContext(ctx, "NMI decline classified without the issuer's answer", "transaction_id", transactionID, logx.Err(err))
		}
		return decline.Evidence{}
	}
	return issuer
}

// ReadEnrollmentReceipt reads qualified NMI schedule enrollment evidence.
func (r *Rail) ReadEnrollmentReceipt(ctx context.Context, target rails.PSPTarget, reference string, requireSingleBilling bool, customerRef, methodRef string) (rails.EnrollmentEvidence, bool, error) {
	client, err := r.receiptClient(ctx, target)
	if err != nil {
		return rails.EnrollmentEvidence{}, false, err
	}
	facts, found, err := client.ReadEnrollmentEvidence(ctx, reference)
	if err != nil || !found {
		return rails.EnrollmentEvidence{}, false, err
	}
	if requireSingleBilling {
		facts.VaultBillingID, err = client.ReadSingleCardVaultBilling(ctx, customerRef, methodRef)
		if err != nil {
			return rails.EnrollmentEvidence{}, false, err
		}
	}
	return facts.ToRails(), true, nil
}

// ScanRemoteSubscriptions scans NMI's v5 subscription roster for live schedules
// matching customerRef and planID.
func (r *Rail) ScanRemoteSubscriptions(ctx context.Context, target rails.PSPTarget, customerRef, planID string) ([]rails.RemoteSubscriptionMatch, error) {
	client, err := r.nmiClientForTarget(ctx, target)
	if err != nil {
		return nil, err
	}
	return scanRemoteSubscriptions(ctx, client, customerRef, planID)
}

func scanRemoteSubscriptions(ctx context.Context, client *nmiint.NMIClient, customerRef, planID string) ([]rails.RemoteSubscriptionMatch, error) {
	var out []rails.RemoteSubscriptionMatch
	if err := client.PageSubscriptions(nmiint.Bulk(ctx), func(page []nmiint.V5Subscription) error {
		for _, s := range page {
			if strings.TrimSpace(s.CustomerVaultID) != customerRef {
				continue
			}
			pid := ""
			if s.Plan != nil {
				pid = strings.TrimSpace(s.Plan.ID)
			}
			if planID != "" && pid != planID {
				continue
			}
			out = append(out, rails.RemoteSubscriptionMatch{
				ID:              strings.TrimSpace(s.ID),
				CustomerVaultID: strings.TrimSpace(s.CustomerVaultID),
				PlanID:          pid,
			})
		}
		return nil
	}); err != nil {
		return nil, err
	}
	return out, nil
}

// ValidateNativeDecline verifies that refusal matches a parsed NMI sale decline
// for the frozen amount and currency.
func (r *Rail) ValidateNativeDecline(refusal *rails.CardRefusal, amountMinor moneyutil.Cents, currency string) (*rails.CardRefusal, error) {
	if refusal == nil {
		return nil, errors.New("initial decline requires a provider rejection")
	}
	_, err := nmiint.ParseSaleResponse(refusal.RawResponse, amountMinor, currency)
	var parsed *nmiint.CustomerVaultError
	if !errors.As(err, &parsed) || nmiint.RequiresVerification(err) || parsed.ResponseCode != refusal.ResponseCode {
		return nil, errors.New("initial rejection is not a qualified provider decline")
	}
	return &rails.CardRefusal{
		Rail:          "nmi",
		ResponseCode:  parsed.ResponseCode,
		Code:          parsed.LocalizationID,
		Message:       parsed.Error(),
		RawResponse:   parsed.RawResponse,
		TransactionID: parsed.TransactionID,
		AVS:           parsed.AVSResponse,
		CVV:           parsed.CVVResponse,
		ResponseText:  parsed.ResponseText,
		HardDecline:   IsHardDecline(parsed.ResponseCode),
		SaleRefusal:   nmiint.IsSaleRefusalCode(parsed.ResponseCode),
	}, nil
}

// VaultGone reports whether refusal indicates a missing vault confirmed by
// readback of customerRef.
func (r *Rail) VaultGone(ctx context.Context, target rails.PSPTarget, refusal *rails.CardRefusal, customerRef string) bool {
	if refusal == nil {
		return false
	}
	client, err := r.receiptClient(ctx, target)
	if err != nil {
		return false
	}
	return client.VaultGone(ctx, &nmiint.CustomerVaultError{
		ResponseCode:   refusal.ResponseCode,
		LocalizationID: refusal.Code,
		Message:        refusal.Message,
		ResponseText:   refusal.ResponseText,
	}, customerRef)
}

// ReadTransactionCard returns the brand and last four digits reported by NMI
// for a declined transaction.
func (r *Rail) ReadTransactionCard(ctx context.Context, target rails.PSPTarget, transactionID string) (string, string, error) {
	client, err := r.receiptClient(ctx, target)
	if err != nil {
		return "", "", err
	}
	return client.TransactionCard(ctx, transactionID)
}

// VerifySingleCardVault confirms that customerRef holds a sole billing entry
// matching methodRef and returns its billing ID.
func (r *Rail) VerifySingleCardVault(ctx context.Context, target rails.PSPTarget, customerRef, methodRef string) (string, error) {
	client, err := r.receiptClient(ctx, target)
	if err != nil {
		return "", err
	}
	return client.ReadSingleCardVaultBilling(ctx, customerRef, methodRef)
}

// FindSuccessfulSaleByOrder looks up an approved NMI sale by order ID.
func (r *Rail) FindSuccessfulSaleByOrder(ctx context.Context, target rails.PSPTarget, orderID string) (string, bool, error) {
	client, err := r.receiptClient(ctx, target)
	if err != nil {
		return "", false, err
	}
	return client.FindSuccessfulSaleByOrderID(ctx, orderID)
}

// SubscriptionChangeAdapter (NMI legacy schedule methods + unsupported Stripe stubs)

func (r *Rail) InspectSchedule(ctx context.Context, target rails.PSPTarget, subscriptionRef, currency string) (rails.ScheduleCheckResult, error) {
	client, err := r.nmiClientForTarget(ctx, target)
	if err != nil {
		return rails.ScheduleCheckResult{}, err
	}
	sub, found, err := client.GetSubscription(ctx, subscriptionRef)
	if err != nil || !found {
		return rails.ScheduleCheckResult{Found: false, ReadOnly: client.ReadOnly}, err
	}
	out := rails.ScheduleCheckResult{
		ID:              sub.ID,
		CustomerVaultID: sub.CustomerVaultID,
		NextBillingDate: sub.NextBillingDate,
		AmountRaw:       sub.Amount,
		Found:           true,
		ReadOnly:        client.ReadOnly,
		PlanPayments:    -1,
	}
	if sub.NamedPlan() && sub.Plan != nil {
		out.NamedPlanID = strings.TrimSpace(sub.Plan.ID)
	}
	if sub.Plan != nil {
		out.PlanPaymentsRaw = sub.Plan.PlanPayments
		if n, err := strconv.Atoi(strings.TrimSpace(sub.Plan.PlanPayments)); err == nil {
			out.PlanPayments = n
		}
	}
	if cents, err := nmiint.SubscriptionAmountMinor(sub, currency); err == nil {
		out.AmountMinor = cents
		out.AmountKnown = true
	}
	return out, nil
}

func (r *Rail) UpdateScheduleAmount(ctx context.Context, target rails.PSPTarget, subscriptionRef, currency string, amountMinor moneyutil.Cents, planPayments int) error {
	client, err := r.nmiClientForTarget(ctx, target)
	if err != nil {
		return err
	}
	wire, err := nmiint.WireAmount(amountMinor, currency)
	if err != nil {
		return err
	}
	_, err = client.UpdateRecurringSubscription(ctx, subscriptionRef, wire, planPayments)
	return err
}

func (r *Rail) UpdateSchedulePlan(ctx context.Context, target rails.PSPTarget, subscriptionRef, planID string) error {
	client, err := r.nmiClientForTarget(ctx, target)
	if err != nil {
		return err
	}
	return client.UpdateRecurringSubscriptionPlan(ctx, subscriptionRef, planID)
}

func (r *Rail) VerifyNamedPlan(ctx context.Context, target rails.PSPTarget, planID, currency string, amountMinor moneyutil.Cents, hours, months *int) (bool, error) {
	client, err := r.nmiClientForTarget(ctx, target)
	if err != nil {
		return false, err
	}
	plan, err := client.GetRecurringPlanDetailByID(ctx, planID, currency)
	if err != nil {
		return false, err
	}
	if !plan.Found || plan.AmountCents != int64(amountMinor) ||
		hours != nil && (plan.DayFrequency*24 != *hours || plan.MonthFrequency != 0) ||
		months != nil && (plan.MonthFrequency != *months || plan.DayFrequency != 0) ||
		(plan.Payments != nil && *plan.Payments != 0) {
		return false, nil
	}
	return true, nil
}

func (r *Rail) GetSubscriptionState(context.Context, rails.PSPTarget, string) (rails.StripeSubscriptionState, error) {
	return rails.StripeSubscriptionState{}, errors.New("nmi does not support Stripe subscription state")
}

func (r *Rail) ChangeSubscriptionPrice(context.Context, rails.PSPTarget, rails.StripePriceChangeParams) (rails.StripeSubscriptionState, error) {
	return rails.StripeSubscriptionState{}, errors.New("nmi does not support Stripe price changes")
}

func (r *Rail) CreateScheduleFromSubscription(context.Context, rails.PSPTarget, string, string) (rails.StripeScheduleState, error) {
	return rails.StripeScheduleState{}, errors.New("nmi does not support Stripe schedules")
}

func (r *Rail) GetScheduleState(context.Context, rails.PSPTarget, string) (rails.StripeScheduleState, error) {
	return rails.StripeScheduleState{}, errors.New("nmi does not support Stripe schedules")
}

func (r *Rail) SetSchedulePhases(context.Context, rails.PSPTarget, rails.StripeSchedulePhasesParams) (rails.StripeScheduleState, error) {
	return rails.StripeScheduleState{}, errors.New("nmi does not support Stripe schedules")
}

func (r *Rail) ListActiveSubscriptions(context.Context, rails.PSPTarget, string) ([]rails.StripeSubscriptionSummary, error) {
	return nil, errors.New("nmi does not support Stripe subscription summaries")
}
