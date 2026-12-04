package intents

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/open-rails/openrails/internal/billingauth"
	"github.com/open-rails/openrails/internal/custodians"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/destructive"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/modules/payments"
)

const (
	NMIDeleteOriginalVaultMissing = "NMI did not find the card before removal; the original vault could not be confirmed"
	NMIDeleteCredentialUnproven   = "NMI did not find the card, but the removal credential could not be confirmed"
	NMIDeleteCredentialRejected   = "NMI rejected the credential for the accepted card removal"
)

// NMIPaymentMethodDeletePayload freezes the owned target and deletion scope.
// Recovery re-reads the card its admission ended before verifying this exact target.
type NMIPaymentMethodDeletePayload struct {
	BillingEntryOnly bool      `json:"billing_entry_only"`
	UserID           string    `json:"user_id"`
	PaymentMethodID  uuid.UUID `json:"payment_method_id"`
	RailCustomerRef  string    `json:"rail_customer_ref,omitempty"`
	RailMethodRef    string    `json:"rail_method_ref,omitempty"`
}

func decodeNMIVaultDeletePayload(intent gen.BillingProviderIntent) (NMIPaymentMethodDeletePayload, error) {
	var p NMIPaymentMethodDeletePayload
	if len(intent.Payload) == 0 {
		return p, errors.New("nmi vault delete intent has no payload")
	}
	if err := json.Unmarshal(intent.Payload, &p); err != nil {
		return p, fmt.Errorf("decode nmi vault delete payload: %w", err)
	}
	if p.PaymentMethodID == uuid.Nil || p.BillingEntryOnly && p.RailMethodRef == "" {
		return p, errors.New("nmi vault delete payload is incomplete")
	}
	return p, nil
}

// cardRemoval is the request-only operation erasing a card from one kind of
// vault (custodians.Custodian.DeleteOperation): refuse turns away, before
// anything is admitted, a removal it cannot make; admit records the operation
// and ends the card in one transaction.
type cardRemoval interface {
	refuse(ctx context.Context, pm *models.PaymentMethod) error
	admit(ctx context.Context, store *Store, pm *models.PaymentMethod) (gen.BillingProviderIntent, error)
}

// PaymentMethodDeleteThrough adapts the write-through Runner to the producer surface
// payments.PaymentMethodDeleteExecutor (paymentmethods cannot import intents —
// import cycle via subscriptions — so the adapter lives here).
type PaymentMethodDeleteThrough struct {
	Runner *Runner
}

func (t *PaymentMethodDeleteThrough) ExecutePaymentMethodDelete(ctx context.Context, pm *models.PaymentMethod) (payments.PaymentMethodDeleteOutcome, error) {
	if t == nil || t.Runner == nil {
		return payments.PaymentMethodDeleteOutcome{}, errors.New("vault delete intent runner not wired")
	}
	if pm == nil {
		return payments.PaymentMethodDeleteOutcome{}, payments.ErrPaymentMethodDeleteUnsafe
	}
	prior, found, err := t.existingDelete(ctx, pm)
	if err != nil {
		return payments.PaymentMethodDeleteOutcome{}, err
	}
	if found && prior.Status == StatusSucceeded {
		return methodDeleteOutcome(prior), nil
	}
	// A removal set aside or expired is admitted again, which revives it.
	found = found && !revivable(prior)
	// The card's custodian names the operation that erases it.
	custodian, ok := custodians.Of(pm.Custodian)
	if !ok {
		return payments.PaymentMethodDeleteOutcome{}, payments.ErrPaymentMethodCustodianUnsupported
	}
	removal, ok := t.Runner.Registry.Lookup(custodian.DeleteOperation()).(cardRemoval)
	if !ok || t.Runner.Store == nil {
		return payments.PaymentMethodDeleteOutcome{}, fmt.Errorf("card removal from a %s vault is not wired", pm.Custodian)
	}
	if !found {
		if err := removal.refuse(ctx, pm); err != nil {
			return payments.PaymentMethodDeleteOutcome{}, err
		}
	}
	// A staff or host removal is admitted as a command here; a customer's own
	// is admitted with its operation's record (t.record).
	ctx, err = t.admitStaffDeletion(ctx, pm)
	if err != nil {
		return payments.PaymentMethodDeleteOutcome{}, err
	}
	row := prior
	if !found {
		row, err = t.record(ctx, pm, func(ctx context.Context, store *Store) (gen.BillingProviderIntent, error) {
			return removal.admit(ctx, store, pm)
		})
		if err != nil {
			return payments.PaymentMethodDeleteOutcome{}, err
		}
	}
	row, err = t.executeManual(ctx, row)
	return methodDeleteOutcome(row), err
}

// record writes a removal's operation through enqueue. A customer's own is
// first admitted against the destructive-action breaker in the same
// transaction, so the operation it writes is what counts it.
func (t *PaymentMethodDeleteThrough) record(ctx context.Context, pm *models.PaymentMethod, enqueue func(context.Context, *Store) (gen.BillingProviderIntent, error)) (gen.BillingProviderIntent, error) {
	store := t.Runner.Store
	if store == nil {
		return gen.BillingProviderIntent{}, errors.New("payment method removal store is unavailable")
	}
	if origin, _ := paymentMethodDeleteAuthority(ctx, pm.CustomerID); origin != OriginUser {
		return enqueue(ctx, store)
	}
	if t.Runner.Admissions == nil {
		return gen.BillingProviderIntent{}, errors.New("destructive-action breaker is not configured")
	}
	actor, err := destructive.ActorFromContext(ctx)
	if err != nil {
		return gen.BillingProviderIntent{}, err
	}
	mid, err := merchant.Require(ctx)
	if err != nil {
		return gen.BillingProviderIntent{}, err
	}
	var row gen.BillingProviderIntent
	var held *destructive.HeldError
	err = store.db.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		err := t.Runner.Admissions.AdmitTx(ctx, tx, destructive.Spend{MerchantID: mid.UUID(), Class: destructive.Actions, Units: 1, Actor: actor,
			Kind: string(destructive.DeletePaymentMethod), Target: pm.ID.String()})
		if errors.As(err, &held) {
			return nil
		}
		if err != nil {
			return err
		}
		if row, err = enqueue(ctx, store.withTxDB(store.db.NewWithPgxTx(tx))); err != nil {
			return err
		}
		return t.Runner.Admissions.StampAdmission(ctx, tx, mid.UUID(), row.ID)
	})
	if held != nil {
		return gen.BillingProviderIntent{}, held
	}
	return row, err
}

func methodDeleteOutcome(row gen.BillingProviderIntent) payments.PaymentMethodDeleteOutcome {
	out := payments.PaymentMethodDeleteOutcome{}
	if row.LastFailureReason != nil {
		out.Reason = *row.LastFailureReason
	}
	switch row.Status {
	case StatusSucceeded:
		out.Done = true
	case StatusSuperseded:
		out.InUse = true
	case StatusFailedTerminal, StatusExpired:
		out.Terminal = true
	default:
		// Any custodian's pending removal names its operation: the customer
		// retries it, support finds it.
		if row.ID != uuid.Nil {
			out.Processing = &payments.PaymentMethodDeleteProcessingError{Reference: row.ID, NeedsSupport: RemovalNeedsSupport(row)}
		}
	}
	return out
}

// RemovalNeedsSupport reports whether an NMI card removal waits for an
// operator: NMI cannot confirm it under the key that saw the card and no
// retry will, so only a receipt naming the card's vault finishes it.
func RemovalNeedsSupport(row gen.BillingProviderIntent) bool {
	if row.IntentType != TypeMethodDelete || row.Rail != string(models.RailNMI) || row.LastFailureReason == nil {
		return false
	}
	switch row.Status {
	case StatusPending, StatusFailedRetryable, StatusUnknownNeedsVerify:
	default:
		return false
	}
	switch *row.LastFailureReason {
	case NMIDeleteOriginalVaultMissing, NMIDeleteCredentialUnproven, NMIDeleteCredentialRejected:
		return true
	}
	return false
}

func (t *PaymentMethodDeleteThrough) admitStaffDeletion(ctx context.Context, pm *models.PaymentMethod) (context.Context, error) {
	if customer, ok := billingauth.IdentityFromContext(ctx); ok && customer.Subject == pm.CustomerID.String() {
		return ctx, nil
	}
	if _, err := destructive.ActorFromContext(ctx); err != nil {
		return ctx, err
	}
	if t.Runner.Admissions == nil {
		return ctx, errors.New("staff payment method admission is not wired")
	}
	store := t.Runner.Store
	if store == nil {
		return ctx, errors.New("payment method admission store is unavailable")
	}
	// The canonical admission below validates the old row's frozen ownership.
	// Retrying an existing deletion resumes that command without spending again.
	// A removal set aside or expired is admitted again before it is revived.
	if prior, err := store.GetByIdempotencyKey(ctx, MethodDeleteKey(pm.ID)); err == nil && !revivable(prior) {
		return ctx, nil
	} else if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return ctx, err
	}
	command, err := destructive.CommandFromContext(ctx, destructive.DeletePaymentMethod, pm.ID.String(), "method-delete:"+pm.ID.String(), struct {
		Customer, PSP, Custodian uuid.UUID
		CustomerRef, MethodRef   string
	}{pm.CustomerID, pm.HoldingPSP(), pm.CustodianID, pm.RailCustomerRef, pm.RailMethodRef})
	if err != nil {
		return ctx, err
	}
	ctx, _, err = destructive.AdmitCommand(ctx, t.Runner.Admissions, command)
	return ctx, err
}
