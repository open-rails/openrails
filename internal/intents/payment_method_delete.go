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
	NMIDeleteVaultUnqualified     = "native vault contains unqualified billing entries; whole-vault deletion refused"
)

// NMIPaymentMethodDeletePayload freezes the owned target and deletion scope.
// Recovery re-reads the card its admission ended before verifying this exact target.
type NMIPaymentMethodDeletePayload struct {
	BillingEntryOnly bool      `json:"billing_entry_only"`
	UserID           string    `json:"user_id"`
	PaymentMethodID  uuid.UUID `json:"payment_method_id"`
	RailCustomerRef  string    `json:"rail_customer_ref,omitempty"`
	RailMethodRef    string    `json:"rail_method_ref,omitempty"`
	VaultEnvironment string    `json:"vault_environment,omitempty"`
	ErasedBy         string    `json:"erased_by,omitempty"`
	ErasureReason    string    `json:"erasure_reason,omitempty"`
}

func decodeNMIVaultDeletePayload(intent gen.BillingAction) (NMIPaymentMethodDeletePayload, error) {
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

// cardRemoval is the durable operation erasing a card from one kind of vault
// (custodians.Custodian.DeleteOperation): refuse turns away, before anything is
// admitted, a removal it cannot make; admit records the operation, ends the
// card, and fences erasure_operation_id in one transaction.
type cardRemoval interface {
	refuse(ctx context.Context, pm *models.PaymentMethod) error
	admit(ctx context.Context, store *Store, req payments.EraseRequest) (gen.BillingAction, error)
}

// PaymentMethodDeleteThrough adapts the write-through Runner to the producer surface
// payments.PaymentMethodDeleteExecutor (payments cannot import intents —
// import cycle via subscriptions — so the adapter lives here).
type PaymentMethodDeleteThrough struct {
	Runner *Runner
}

// Erase is the single batch-first producer for all card erasure operations
// (owner/staff DELETE, retention sweep, merchant purge).
func (t *PaymentMethodDeleteThrough) Erase(ctx context.Context, reqs []payments.EraseRequest) []payments.EraseResult {
	out := make([]payments.EraseResult, len(reqs))
	for i, req := range reqs {
		out[i] = t.eraseOne(ctx, req)
	}
	return out
}

func (t *PaymentMethodDeleteThrough) eraseOne(ctx context.Context, req payments.EraseRequest) payments.EraseResult {
	var res payments.EraseResult
	if req.PaymentMethod != nil {
		res.PaymentMethodID = req.PaymentMethod.ID
	}
	if t == nil || t.Runner == nil {
		res.Err = errors.New("vault delete intent runner not wired")
		return res
	}
	pm := req.PaymentMethod
	if pm == nil {
		res.Err = payments.ErrPaymentMethodDeleteUnsafe
		return res
	}
	if pm.ErasedAt != nil {
		res.Outcome = payments.PaymentMethodDeleteOutcome{Done: true}
		return res
	}
	if req.By == "" {
		if origin, _ := paymentMethodDeleteAuthority(ctx, pm.CustomerID); origin == OriginUser {
			req.By = payments.ErasureByCustomer
		} else {
			req.By = payments.ErasureByStaff
		}
	}
	if req.Reason == "" {
		switch req.By {
		case payments.ErasureByCustomer, payments.ErasureByStaff:
			req.Reason = payments.ErasureReasonOwnerRequest
		case payments.ErasureByPurge:
			req.Reason = payments.ErasureReasonMerchantPurge
		default:
			req.Reason = payments.ErasureReasonExpired
		}
	}

	prior, found, err := t.existingDelete(ctx, pm)
	if err != nil {
		res.Err = err
		return res
	}
	if found && prior.Status == StatusSucceeded {
		res.OperationID = prior.ID
		res.Outcome = methodDeleteOutcome(prior)
		return res
	}
	// A removal set aside or expired is admitted again, which revives it.
	found = found && !revivable(prior)
	// The card's custodian names the operation that erases it.
	custodian, ok := custodians.Of(pm.Custodian)
	if !ok {
		res.Err = payments.ErrPaymentMethodCustodianUnsupported
		return res
	}
	removal, ok := t.Runner.Registry.Lookup(custodian.DeleteOperation()).(cardRemoval)
	if !ok || t.Runner.Store == nil {
		res.Err = fmt.Errorf("card removal from a %s vault is not wired", pm.Custodian)
		return res
	}
	if !found {
		if err := removal.refuse(ctx, pm); err != nil {
			res.Err = err
			return res
		}
	}
	// Staff/host removals are admitted as a destructive command; customer
	// removals are admitted with their operation record in t.record; autonomous
	// retention and purge removals skip both self-service and staff-actor gates.
	if req.By == payments.ErasureByStaff {
		ctx, err = t.admitStaffDeletion(ctx, pm)
		if err != nil {
			res.Err = err
			return res
		}
	}
	row := prior
	if !found {
		row, err = t.record(ctx, req, func(ctx context.Context, store *Store) (gen.BillingAction, error) {
			return removal.admit(ctx, store, req)
		})
		if err != nil {
			res.Err = err
			return res
		}
	}
	res.OperationID = row.ID
	if req.Inline {
		row, err = t.executeInline(ctx, row)
		res.Outcome = methodDeleteOutcome(row)
		res.Err = err
		return res
	}
	res.Outcome = methodDeleteOutcome(row)
	return res
}

func (t *PaymentMethodDeleteThrough) ExecutePaymentMethodDelete(ctx context.Context, pm *models.PaymentMethod) (payments.PaymentMethodDeleteOutcome, error) {
	results := t.Erase(ctx, []payments.EraseRequest{{
		PaymentMethod: pm,
		Reason:        payments.ErasureReasonOwnerRequest,
		Inline:        true,
	}})
	return results[0].Outcome, results[0].Err
}

// record writes a removal's operation through enqueue. A customer's own is
// first admitted against the destructive-action breaker in the same
// transaction, so the operation it writes is what counts it.
func (t *PaymentMethodDeleteThrough) record(ctx context.Context, req payments.EraseRequest, enqueue func(context.Context, *Store) (gen.BillingAction, error)) (gen.BillingAction, error) {
	store := t.Runner.Store
	if store == nil {
		return gen.BillingAction{}, errors.New("payment method removal store is unavailable")
	}
	if req.By != payments.ErasureByCustomer {
		return enqueue(ctx, store)
	}
	if t.Runner.Admissions == nil {
		return gen.BillingAction{}, errors.New("destructive-action breaker is not configured")
	}
	actor, err := destructive.ActorFromContext(ctx)
	if err != nil {
		return gen.BillingAction{}, err
	}
	mid, err := merchant.Require(ctx)
	if err != nil {
		return gen.BillingAction{}, err
	}
	pm := req.PaymentMethod
	var row gen.BillingAction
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
		return gen.BillingAction{}, held
	}
	return row, err
}

func methodDeleteOutcome(row gen.BillingAction) payments.PaymentMethodDeleteOutcome {
	out := payments.PaymentMethodDeleteOutcome{}
	if row.LastFailureReason != nil {
		out.Reason = *row.LastFailureReason
	}
	switch row.Status {
	case StatusSucceeded:
		out.Done = true
	case StatusSuperseded:
		out.InUse = true
	case StatusFailedTerminal, StatusExpired, StatusDiscarded:
		out.Terminal = true
	default:
		// Any custodian's pending removal names its operation: the worker
		// finishes it automatically, the customer may retry it, and support finds it.
		if row.ID != uuid.Nil {
			out.Processing = &payments.PaymentMethodDeleteProcessingError{Reference: row.ID, NeedsSupport: RemovalNeedsSupport(row)}
		}
	}
	return out
}

// RemovalNeedsSupport reports whether an NMI card removal waits for an
// operator: NMI cannot confirm it under the key that saw the card and no
// retry will, so only a receipt naming the card's vault finishes it.
func RemovalNeedsSupport(row gen.BillingAction) bool {
	if row.IntentType != TypeMethodDelete || row.Rail != string(models.RailNMI) || row.LastFailureReason == nil {
		return false
	}
	switch row.Status {
	case StatusPending, StatusFailedRetryable, StatusUnknownNeedsVerify:
	default:
		return false
	}
	switch *row.LastFailureReason {
	case NMIDeleteOriginalVaultMissing, NMIDeleteCredentialUnproven, NMIDeleteCredentialRejected, NMIDeleteVaultUnqualified:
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
