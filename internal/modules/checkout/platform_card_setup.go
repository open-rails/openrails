package checkout

import (
	"context"
	"errors"
	"strings"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/custodians"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/modules/payments"
	"github.com/open-rails/openrails/internal/modules/payments/charge"
	"github.com/open-rails/openrails/internal/rails"
	"github.com/open-rails/openrails/internal/shared/apperr"
	"github.com/open-rails/openrails/internal/shared/uuidutil"
)

// SaveTokenVaultCard verifies a collected card without taking money and saves
// it for this customer via the custodian's TokenCaptureAdapter. It neither
// selects a default nor changes any subscription.
func (s *Collector) SaveTokenVaultCard(ctx context.Context, req billing.CreatePaymentMethodParams, user *CustomerIdentity) (SavedCard, error) {
	token := strings.TrimSpace(req.Token)
	collectedID, err := uuid.Parse(token)
	if err != nil || collectedID == uuid.Nil || req.Card != nil || req.PSPID.IsZero() {
		return SavedCard{}, ErrCollectionValidation
	}
	token = collectedID.String()
	mid, err := merchant.Require(ctx)
	if err != nil {
		return SavedCard{}, err
	}
	customer, err := customerIDFromUser(user.ID)
	if err != nil {
		return SavedCard{}, err
	}
	custody := db.CustodianIDFromContext(ctx)
	if s == nil || s.deps == nil || s.deps.db == nil || custody == uuid.Nil {
		return SavedCard{}, ErrCardCaptureUnavailable
	}
	d := s.deps.db
	// One collection has one identity, including when another customer submits
	// the same handle. Returning an existing card still checks its owner.
	id := uuidutil.DerivedV7(uuidutil.TimeOf(collectedID), uuid.NameSpaceURL, "openrails:platform-card-setup:"+mid.String()+":"+custody.String()+":"+token)
	existing, err := d.Gen(ctx).GetPaymentMethodByID(ctx, gen.GetPaymentMethodByIDParams{MerchantID: mid.UUID(), ID: id})
	if err == nil {
		return platformSetupResult(existing, customer)
	}
	if !db.IsNotFound(err) {
		return SavedCard{}, err
	}
	if err := refuseWhileReadOnly(ctx, d, mid.UUID()); err != nil {
		return SavedCard{}, err
	}
	cfg, creds, capture, err := s.tokenCapture(ctx, req.PSPID.UUID())
	if err != nil {
		return SavedCard{}, err
	}
	desc, ok := custodians.DescriptorOf(cfg.Custody.Custodian)
	if !ok || desc.CaptureMode != custodians.CaptureTokenIntent {
		return SavedCard{}, ErrCollectionValidation
	}

	// The token's fixed ID recovers a conversion even after the vault's
	// idempotency window or the collection intent expires. Its private metadata
	// records the setup that was verified, never caller-supplied authorization facts.
	saved, err := capture.InspectStoredToken(ctx, creds, id.String())
	if errors.Is(err, custodians.ErrTokenNotFound) {
		if _, readErr := capture.InspectTokenIntent(ctx, creds, token); readErr != nil {
			switch {
			case errors.Is(readErr, custodians.ErrTokenIntentNotFound):
				return SavedCard{}, ErrPaymentMethodStale
			case errors.Is(readErr, custodians.ErrTokenOwnershipMismatch):
				return SavedCard{}, apperr.Invalidf("payment.token was not collected in this merchant's vault").WithParam("payment.token")
			default:
				return SavedCard{}, readErr
			}
		}
		rawCharger, hasRaw := rails.As[rails.RawCardCharger](s.deps.railsRegistry, models.Rail(cfg.Scope.Rail))
		if !hasRaw {
			return SavedCard{}, errors.New("rail does not support raw-card verification")
		}
		src := custodians.ProxyChargeSource{TokenIntentID: token}
		transport, transportErr := s.detokenizingTransport(ctx, cfg, creds, src, false)
		if transportErr != nil {
			return SavedCard{}, transportErr
		}
		reference, verifyErr := rawCharger.VerifyRawCard(ctx, s.pspTargetForCustodial(cfg), transport, src, "pms-"+id.String(), false)
		if verifyErr != nil {
			var refusal *rails.CardRefusal
			if errors.As(verifyErr, &refusal) && !rails.RequiresVerification(verifyErr) {
				return SavedCard{}, &payments.PaymentMethodError{Err: verifyErr, Message: "card verification failed", Rail: cfg.Scope.Rail, LocalizationID: refusal.Code}
			}
			return SavedCard{}, verifyErr
		}
		saved, err = capture.ConvertTokenIntent(ctx, creds, custodians.ConvertTokenIntentRequest{
			TokenIntentID:  token,
			ID:             id.String(),
			IdempotencyKey: "pmsetup:" + id.String(),
			Metadata: map[string]string{
				"customer_id": customer.String(), "psp_id": req.PSPID.String(), "account_id": cfg.Scope.AccountID, "verification_id": reference,
			},
		})
	}
	if errors.Is(err, custodians.ErrTokenOwnershipMismatch) {
		return SavedCard{}, ErrCollectionConflict
	}
	if err != nil {
		return SavedCard{}, err
	}
	if saved.ID != id.String() || saved.Metadata["customer_id"] != customer.String() || saved.Metadata["psp_id"] != req.PSPID.String() || saved.Metadata["account_id"] != cfg.Scope.AccountID || saved.Metadata["verification_id"] == "" {
		return SavedCard{}, ErrCollectionConflict
	}
	if saved.Card == nil || saved.Card.Last4 == "" || saved.Card.ExpMonth < 1 || saved.Card.ExpMonth > 12 || saved.Card.ExpYear < 2000 {
		return SavedCard{}, errors.New("platform vault returned incomplete card details")
	}
	now := s.now()
	method := &models.PaymentMethod{
		ID: id, Status: payments.CardStatusActive, CustomerID: customer, Rail: models.Rail(cfg.Scope.Rail),
		Custodian: cfg.Custody.Custodian, CustodianID: custody,
		RailMethodRef: saved.ID, Fingerprint: saved.Fingerprint, ChargeVia: chargeViaPANProxy,
		CreatedAt: now, UpdatedAt: now,
		Card: *saved.Card, BillingDetails: models.NormalizeBillingDetails(req.BillingDetails),
	}
	result := SavedCard{Method: method}
	err = d.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		td := d.NewWithPgxTx(tx)
		q := td.Gen(ctx)
		if err := db.EnsureCustomerRow(ctx, td.Qx(ctx), mid.UUID(), customer); err != nil {
			return err
		}
		if _, err := q.LockCustomerForSpend(ctx, gen.LockCustomerForSpendParams{MerchantID: mid.UUID(), ID: customer}); err != nil {
			return err
		}
		handle := payments.CustodianHandle{Custodian: custody, Method: saved.ID}
		if err := payments.LockCustodianHandles(ctx, q, mid.UUID(), handle); err != nil {
			return err
		}
		if err := payments.RequireCustodianHandleAvailable(ctx, q, mid.UUID(), handle); err != nil {
			return err
		}
		existing, err := q.GetPaymentMethodByID(ctx, gen.GetPaymentMethodByIDParams{MerchantID: mid.UUID(), ID: id})
		if err == nil {
			result, err = platformSetupResult(existing, customer)
			return err
		}
		if !db.IsNotFound(err) {
			return err
		}
		if err := payments.NewPaymentMethodRepo(td).Create(ctx, method); err != nil {
			return err
		}
		_, err = payments.CreateMandate(ctx, q, payments.MandateAgreement{
			MerchantID: mid.UUID(), CustomerID: customer, PaymentMethodID: id, PSPID: req.PSPID.UUID(),
			Rail: cfg.Scope.Rail, Kind: charge.AgreementCardOnFile,
			Lineage: &charge.Mandate{InitialTransactionID: saved.Metadata["verification_id"]}, AcceptedAt: now,
		})
		return err
	})
	if err != nil {
		return SavedCard{}, err
	}
	return result, nil
}

func platformSetupResult(row gen.BillingPaymentMethod, customer uuid.UUID) (SavedCard, error) {
	if row.CustomerID != customer {
		return SavedCard{}, ErrCollectionConflict
	}
	if !payments.Chargeable(row) {
		return SavedCard{}, ErrPaymentMethodStale
	}
	method, err := models.PaymentMethodFromGen(row)
	return SavedCard{Method: method}, err
}
