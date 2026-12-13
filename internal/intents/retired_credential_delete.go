package intents

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jonboulle/clockwork"

	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/destructive"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/modules/payments"
	"github.com/open-rails/openrails/internal/shared/timeutil"
)

const retiredCredentialDeleteKeyPrefix = "retired_credential_delete:"

// RetiredCredentialDeleteKey is the idempotency key of a retired credential's
// vault removal: one per billing.retired_credentials row.
func RetiredCredentialDeleteKey(id uuid.UUID) string {
	return retiredCredentialDeleteKeyPrefix + id.String()
}

// IsRetiredCredentialDelete reports whether in is a method_delete action
// targeting a billing.retired_credentials row rather than a live payment method.
func IsRetiredCredentialDelete(in gen.BillingAction) bool {
	return in.IntentType == TypeMethodDelete && strings.HasPrefix(in.IdempotencyKey, retiredCredentialDeleteKeyPrefix)
}

// RetiredCredentialDeletePayload freezes the vault target of a superseded
// credential from billing.retired_credentials. Field names rail_customer_ref,
// rail_method_ref, and billing_entry_only align with NativeVaultDeletionState.
type RetiredCredentialDeletePayload struct {
	RetiredCredentialID uuid.UUID  `json:"retired_credential_id"`
	Custodian           string     `json:"custodian"`
	CardVaultID         uuid.UUID  `json:"card_vault_id"`
	PspID               *uuid.UUID `json:"psp_id,omitempty"`
	PaymentMethodID     *uuid.UUID `json:"payment_method_id,omitempty"`
	RailCustomerRef     string     `json:"rail_customer_ref,omitempty"`
	RailMethodRef       string     `json:"rail_method_ref,omitempty"`
	VaultEnvironment    string     `json:"vault_environment,omitempty"`
	BillingEntryOnly    bool       `json:"billing_entry_only,omitempty"`
	ErasedBy            string     `json:"erased_by,omitempty"`
}

// DecodeRetiredCredentialDelete validates and decodes a retired-credential
// method_delete action.
func DecodeRetiredCredentialDelete(in gen.BillingAction) (RetiredCredentialDeletePayload, error) {
	var p RetiredCredentialDeletePayload
	if in.IntentType != TypeMethodDelete || len(in.Payload) == 0 {
		return p, payments.ErrPaymentMethodDeleteUnsafe
	}
	if err := json.Unmarshal(in.Payload, &p); err != nil {
		return p, fmt.Errorf("decode retired credential delete payload: %w", err)
	}
	if p.RetiredCredentialID == uuid.Nil ||
		in.IdempotencyKey != RetiredCredentialDeleteKey(p.RetiredCredentialID) ||
		p.Custodian == "" ||
		in.Rail != p.Custodian ||
		p.CardVaultID == uuid.Nil ||
		(strings.TrimSpace(p.RailCustomerRef) == "" && strings.TrimSpace(p.RailMethodRef) == "") {
		return p, payments.ErrPaymentMethodDeleteUnsafe
	}
	switch p.Custodian {
	case models.CustodianNMI:
		if in.PspID == nil || *in.PspID == uuid.Nil || p.PspID == nil || *p.PspID != *in.PspID || in.CardVaultID != nil {
			return p, payments.ErrPaymentMethodDeleteUnsafe
		}
		if p.BillingEntryOnly && strings.TrimSpace(p.RailMethodRef) == "" {
			return p, payments.ErrPaymentMethodDeleteUnsafe
		}
	case models.CustodianBasisTheory, models.CustodianPlatform, models.CustodianHyperSwitch:
		if in.CardVaultID == nil || *in.CardVaultID != p.CardVaultID || in.PspID != nil {
			return p, payments.ErrPaymentMethodDeleteUnsafe
		}
		if strings.TrimSpace(p.RailMethodRef) == "" {
			return p, payments.ErrPaymentMethodDeleteUnsafe
		}
	default:
		return p, payments.ErrPaymentMethodCustodianUnsupported
	}
	return p, nil
}

// ValidateArchivedRetiredCredentialDelete validates a succeeded retired-credential
// method_delete row during merchant archive export/restore checks.
func ValidateArchivedRetiredCredentialDelete(in gen.BillingAction) error {
	p, err := DecodeRetiredCredentialDelete(in)
	if err != nil {
		return err
	}
	var receipt struct {
		Erased              bool   `json:"erased"`
		RetiredCredentialID string `json:"retired_credential_id"`
	}
	if json.Unmarshal(in.ResultEvidence, &receipt) != nil || !receipt.Erased || receipt.RetiredCredentialID != p.RetiredCredentialID.String() {
		return errors.New("invalid terminal retired-credential deletion")
	}
	return nil
}

// StageRetiredCredentialDelete enqueues a durable billing.actions method_delete
// row for a due billing.retired_credentials handle. staged is true only when a
// new (or revived) action was enqueued; already-live or operator-discarded rows
// are returned without duplication.
func StageRetiredCredentialDelete(
	ctx context.Context,
	d *db.DB,
	rc gen.BillingRetiredCredential,
	billingEntryOnly bool,
	by payments.ErasureOrigin,
	now time.Time,
) (gen.BillingAction, bool, error) {
	if d == nil {
		return gen.BillingAction{}, false, errors.New("intent ledger unavailable for retired credential deletion")
	}
	mid, err := merchant.Require(ctx)
	if err != nil {
		return gen.BillingAction{}, false, err
	}
	if mid.UUID() != rc.MerchantID {
		return gen.BillingAction{}, false, errors.New("retired credential merchant does not match context")
	}
	if by == "" {
		by = payments.ErasureByRetention
	}
	custRef := strings.TrimSpace(models.DerefStr(rc.RailCustomerRef))
	methodRef := strings.TrimSpace(models.DerefStr(rc.RailMethodRef))
	if custRef == "" && methodRef == "" {
		return gen.BillingAction{}, false, payments.ErrPaymentMethodDeleteUnsafe
	}
	var pspID, custodianID uuid.UUID
	switch rc.Custodian {
	case models.CustodianNMI:
		if rc.PspID == nil || *rc.PspID == uuid.Nil {
			return gen.BillingAction{}, false, payments.ErrPaymentMethodDeleteUnsafe
		}
		if billingEntryOnly && methodRef == "" {
			return gen.BillingAction{}, false, payments.ErrPaymentMethodDeleteUnsafe
		}
		pspID = *rc.PspID
	case models.CustodianBasisTheory, models.CustodianPlatform, models.CustodianHyperSwitch:
		if rc.CardVaultID == uuid.Nil || methodRef == "" {
			return gen.BillingAction{}, false, payments.ErrPaymentMethodDeleteUnsafe
		}
		custodianID = rc.CardVaultID
	default:
		return gen.BillingAction{}, false, payments.ErrPaymentMethodCustodianUnsupported
	}

	key := RetiredCredentialDeleteKey(rc.ID)
	store := NewStore(d)
	if existing, gerr := store.GetByIdempotencyKey(ctx, key); gerr == nil && !revivable(existing) {
		if existing.Status == StatusSucceeded {
			_, _ = d.Gen(ctx).MarkRetiredCredentialErased(ctx, gen.MarkRetiredCredentialErasedParams{
				MerchantID: rc.MerchantID,
				ID:         rc.ID,
				ErasedBy:   retiredErasedBy(string(by)),
				Now:        now.UTC(),
			})
		}
		return existing, false, nil
	} else if gerr != nil && !errors.Is(gerr, pgx.ErrNoRows) {
		return gen.BillingAction{}, false, gerr
	}

	actor := "openrails:automation|" + destructive.RetentionSource
	reason := "card retention retired credential erasure: " + rc.Reason
	if by == payments.ErasureByPurge {
		actor = "openrails:automation|merchant_purge"
		reason = "merchant purge retired credential erasure"
	}

	params := EnqueueParams{
		MerchantID:      rc.MerchantID,
		Provider:        rc.Custodian,
		IntentType:      TypeMethodDelete,
		PaymentMethodID: rc.PaymentMethodID,
		PspID:           pspID,
		CustodianID:     custodianID,
		IdempotencyKey:  key,
		NextAttemptAt:   now.UTC(),
		Origin:          OriginSystem,
		Actor:           actor,
		OriginReason:    reason,
		Payload: RetiredCredentialDeletePayload{
			RetiredCredentialID: rc.ID,
			Custodian:           rc.Custodian,
			CardVaultID:         rc.CardVaultID,
			PspID:               rc.PspID,
			PaymentMethodID:     rc.PaymentMethodID,
			RailCustomerRef:     custRef,
			RailMethodRef:       methodRef,
			VaultEnvironment:    strings.TrimSpace(models.DerefStr(rc.VaultEnvironment)),
			BillingEntryOnly:    billingEntryOnly,
			ErasedBy:            retiredErasedBy(string(by)),
		},
	}
	row, err := store.EnqueueRetiredCredentialDelete(ctx, d, params)
	if err != nil {
		return gen.BillingAction{}, false, err
	}
	return row, true, nil
}

// CompleteRetiredCredentialDelete atomically commits the terminal succeeded
// outcome of a retired-credential method_delete action alongside marking the
// billing.retired_credentials row erased.
func CompleteRetiredCredentialDelete(
	ctx context.Context,
	d *db.DB,
	in gen.BillingAction,
	p RetiredCredentialDeletePayload,
	now time.Time,
	extra map[string]any,
) Outcome {
	var startErr error
	ctx, startErr = StartLocalCompletion(ctx, in)
	if startErr != nil {
		return ParkedBeforeEffect(startErr.Error())
	}
	ctx, cancel := LedgerWriteContext(ctx)
	defer cancel()

	evidence := map[string]any{
		"erased":                true,
		"retired_credential_id": p.RetiredCredentialID.String(),
	}
	for k, v := range extra {
		evidence[k] = v
	}
	raw, err := json.Marshal(evidence)
	if err != nil {
		return Ambiguous("marshal retired credential delete evidence: " + err.Error())
	}

	err = d.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		q := gen.New(tx)
		var current gen.BillingAction
		if in.PspID != nil {
			current, err = q.LockNativeMethodDelete(ctx, gen.LockNativeMethodDeleteParams{MerchantID: in.MerchantID, ID: in.ID})
		} else {
			current, err = q.LockCustodianMethodDelete(ctx, gen.LockCustodianMethodDeleteParams{MerchantID: in.MerchantID, ID: in.ID})
		}
		if err != nil {
			return err
		}
		if current.Status == StatusSucceeded {
			return nil
		}
		if current.Status != StatusInFlight && current.Status != StatusUnknownNeedsVerify {
			return ErrClaimLost
		}
		claimToken, err := ClaimTokenForRow(ctx, in)
		if err != nil {
			return err
		}
		if current.ClaimToken != claimToken {
			return ErrClaimLost
		}
		if _, err := q.MarkRetiredCredentialErased(ctx, gen.MarkRetiredCredentialErasedParams{
			MerchantID: in.MerchantID,
			ID:         p.RetiredCredentialID,
			ErasedBy:   retiredErasedBy(p.ErasedBy),
			Now:        now.UTC(),
		}); err != nil {
			return err
		}
		n, err := q.CompleteCustodianMethodDelete(ctx, gen.CompleteCustodianMethodDeleteParams{
			MerchantID: in.MerchantID,
			ID:         in.ID,
			ClaimToken: claimToken,
			Evidence:   raw,
			Now:        now.UTC(),
		})
		if err != nil {
			return err
		}
		if n != 1 {
			return ErrClaimLost
		}
		return FinishIntentActionTx(ctx, tx, in, destructive.OutcomeSucceeded)
	})
	if err != nil {
		return Ambiguous("retired credential deletion confirmed; atomic local completion pending: " + err.Error())
	}
	return Succeeded(evidence)
}

func retiredErasedBy(raw string) string {
	switch payments.ErasureOrigin(strings.TrimSpace(raw)) {
	case payments.ErasureByStaff, payments.ErasureByRetention, payments.ErasureByProvider, payments.ErasureByPurge:
		return strings.TrimSpace(raw)
	default:
		return string(payments.ErasureByRetention)
	}
}

// RetiredCredentialDeleteThrough implements payments.RetiredCredentialEraser by
// staging durable method_delete actions into billing.actions so retired
// credential erasures share outbox durability, destructive-action breaker
// accounting, and operator preview in GET /v1/pending-actions.
type RetiredCredentialDeleteThrough struct {
	DB    *db.DB
	Clock clockwork.Clock
	By    payments.ErasureOrigin
}

func (t *RetiredCredentialDeleteThrough) EraseRetiredCredential(ctx context.Context, rc gen.BillingRetiredCredential, billingEntryOnly bool) error {
	if t == nil || t.DB == nil {
		return errors.New("retired credential delete store not wired")
	}
	_, _, err := StageRetiredCredentialDelete(ctx, t.DB, rc, billingEntryOnly, t.By, timeutil.FirstClock(t.Clock).Now())
	return err
}
