package intents

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/modules/payments"
	"github.com/open-rails/openrails/internal/modules/payments/charge"
	"github.com/open-rails/openrails/internal/modules/subscriptions"
)

var ErrNMIDeleteTargetChanged = errors.New("NMI delete target binding changed; historical target requires explicit resolution")

// NMIDeletePayload is the stored payload for an NMI provider_cancel intent. The
// captured provider subscription reference is authoritative. The live binding
// must still match before any new provider request; there is no current-row fallback.
type NMIDeletePayload struct {
	UserID             string `json:"user_id"`
	RailSubscriptionID string `json:"rail_subscription_id"`
	// Chargeback names the dispute (dsp_…) a provider's notice charged back
	// the schedule's charge in: its stop runs whatever the merchant's arming.
	Chargeback string `json:"chargeback,omitempty"`
	// DisputeID names the dispute (dsp_…) that staged this cancel while payment
	// protection was held by controls.
	DisputeID string `json:"dispute_id,omitempty"`
}

// NMIDeleteIdempotencyKey names one exact provider target. Re-canceling that
// target reuses its operation; a replacement binding gets a different command.
func NMIDeleteIdempotencyKey(subscriptionID, pspID uuid.UUID, reference string) string {
	digest := sha256.Sum256([]byte(reference))
	return fmt.Sprintf("nmi_delete_subscription:%s:%s:%x", subscriptionID, pspID, digest)
}

// AcceptedNMIDeleteTarget decodes and validates an NMI provider_cancel payload.
// SubscriptionID may be nil for an operator-approved stop of an unlinked
// provider schedule (drift.unlinked_schedule).
func AcceptedNMIDeleteTarget(in gen.BillingAction) (NMIDeletePayload, error) {
	var target NMIDeletePayload
	if in.PspID == nil || *in.PspID == uuid.Nil {
		return target, fmt.Errorf("NMI delete has no accepted provider address")
	}
	if err := json.Unmarshal(in.Payload, &target); err != nil {
		return target, fmt.Errorf("decode accepted NMI delete target: %w", err)
	}
	if strings.TrimSpace(target.RailSubscriptionID) == "" {
		return target, fmt.Errorf("NMI delete has no accepted remote subscription target")
	}
	return target, nil
}

func acceptedNMIDeleteTarget(in gen.BillingAction) (NMIDeletePayload, error) {
	return AcceptedNMIDeleteTarget(in)
}

// TypeNMISchedulePause pauses or resumes an NMI schedule.
const TypeNMISchedulePause = "nmi_schedule_pause"

// NMISchedulePausePayload is the stored payload: the schedule, and whether
// it is to be paused (false: resumed).
type NMISchedulePausePayload struct {
	RailSubscriptionID string `json:"rail_subscription_id"`
	Paused             bool   `json:"paused"`
}

// NMISchedulePauseIdempotencyKey: one pause per failure, one resume per card.
func NMISchedulePauseIdempotencyKey(subscriptionID uuid.UUID, paused bool, anchor string) string {
	action := "resume"
	if paused {
		action = "pause"
	}
	return fmt.Sprintf("%s:%s:%s:%s", TypeNMISchedulePause, subscriptionID, action, anchor)
}

// NMISchedulePauseReason returns the operator-facing origin reason for an
// nmi_schedule_pause action.
func NMISchedulePauseReason(paused bool) string {
	if paused {
		return "Payment method requires update — pause NMI schedule during dunning"
	}
	return "Payment method updated — resume NMI schedule"
}

// HoldNMISchedule queues, in the caller's transaction, the pause (or the
// resume) of sub's NMI schedule; a pending opposite is superseded. anchor
// names the failure or card that wants it.
func (s *ProviderCancelScheduler) HoldNMISchedule(ctx context.Context, sub *models.Subscription, paused bool, anchor string, now time.Time) error {
	if s == nil || s.db == nil {
		return fmt.Errorf("intent ledger unavailable for an NMI schedule pause")
	}
	if sub == nil || sub.Rail != models.RailNMI || sub.CollectionPolicy != models.CollectionPolicyNMISchedule || strings.TrimSpace(sub.RailSubscriptionID) == "" {
		return nil
	}
	scope, err := merchant.Require(ctx)
	if err != nil {
		return err
	}
	q := s.db.Gen(ctx)
	ps, psErr := q.GetProviderSchedule(ctx, gen.GetProviderScheduleParams{
		MerchantID:         scope.UUID(),
		PspID:              sub.PspID,
		Rail:               string(models.RailNMI),
		RailSubscriptionID: sub.RailSubscriptionID,
	})
	if psErr != nil && !errors.Is(psErr, pgx.ErrNoRows) {
		return psErr
	}
	if psErr == nil {
		switch ps.Status {
		case "canceled", "absent":
			_, err := s.store.SupersedeBySubject(ctx, TypeNMISchedulePause, sub.ID, "provider schedule is already "+ps.Status)
			return err
		case "paused":
			// Only skip a redundant pause when cached state is already paused;
			// never skip a resume (paused=false) on cached "active" because NMI
			// Account Updater can pause schedules out-of-band.
			if paused {
				underway, uerr := q.SubscriptionSchedulePauseUnderway(ctx, gen.SubscriptionSchedulePauseUnderwayParams{
					MerchantID:     scope.UUID(),
					SubscriptionID: sub.ID,
					BeforeID:       uuid.Max,
				})
				if uerr != nil {
					return uerr
				}
				if !underway {
					_, err := s.store.SupersedeBySubject(ctx, TypeNMISchedulePause, sub.ID, "provider schedule is already "+ps.Status)
					return err
				}
			}
		}
	}
	if _, err := s.store.SupersedeBySubject(ctx, TypeNMISchedulePause, sub.ID, "a later pause or resume of the schedule"); err != nil {
		return err
	}
	var custID *uuid.UUID
	if sub.CustomerID != uuid.Nil {
		id := sub.CustomerID
		custID = &id
	}
	_, err = s.store.Enqueue(ctx, EnqueueParams{
		MerchantID:      scope.UUID(),
		Provider:        string(models.RailNMI),
		IntentType:      TypeNMISchedulePause,
		SubscriptionID:  &sub.ID,
		CustomerID:      custID,
		PaymentMethodID: sub.PaymentMethodID,
		PspID:           sub.PspID,
		Payload:         NMISchedulePausePayload{RailSubscriptionID: sub.RailSubscriptionID, Paused: paused},
		IdempotencyKey:  NMISchedulePauseIdempotencyKey(sub.ID, paused, anchor),
		NextAttemptAt:   now.UTC(),
		Origin:          s.origin,
		OriginReason:    NMISchedulePauseReason(paused),
	})
	return err
}

// TypeNMICardVault vaults a card on NMI for a stored payment method.
const TypeNMICardVault = "nmi_card_vault"

func NMICardVaultIdempotencyKey(paymentMethodID uuid.UUID) string {
	return TypeNMICardVault + ":" + paymentMethodID.String()
}

// CardVaultID and CardBillingID name the vault and the billing entry a
// card-entry operation creates. They derive from the operation, so the gateway
// can be asked about them without the card. Digits only, as the gateway's own
// ids are.
func CardVaultID(operation uuid.UUID) string   { return derivedGatewayID("vault", operation) }
func CardBillingID(operation uuid.UUID) string { return derivedGatewayID("billing", operation) }

func derivedGatewayID(kind string, operation uuid.UUID) string {
	sum := sha256.Sum256([]byte("openrails:nmi-card:" + kind + ":" + operation.String()))
	return strconv.FormatUint(100_000_000_000_000_000+binary.BigEndian.Uint64(sum[:8])%900_000_000_000_000_000, 10)
}

// NMICard holds masked card metadata stored in NMI card-vault payloads.
type NMICard struct {
	LastFour   string `json:"last_four"`
	CardType   string `json:"card_type"`
	ExpiryDate string `json:"expiry_date"`
}

// Complete reports whether last four and expiry identify a masked card.
func (c NMICard) Complete() bool {
	return c.LastFour != "" && c.ExpiryDate != ""
}

// Model returns the card as a stored method's display facts.
func (c NMICard) Model() models.Card { return models.ParseCard(c.CardType, c.LastFour, c.ExpiryDate) }

// NMICardVaultPayload is all the intent keeps of the card: which one it was.
type NMICardVaultPayload struct {
	UserID          string    `json:"user_id"`
	PaymentMethodID uuid.UUID `json:"payment_method_id"`
	Card            NMICard   `json:"card"`
}

// NMIVaultDiscardPayload names the vault a declined card left at NMI.
type NMIVaultDiscardPayload struct {
	VaultID string `json:"vault_id"`
}

// DiscardVault queues the removal of the vault a declined card left: a
// decline cleanup, on the breaker's allowance of its own. Nothing refers to
// the vault, so the operation is never superseded; a held one waits.
func DiscardVault(ctx context.Context, d *db.DB, merchantID, pspID uuid.UUID, vaultID string, now time.Time) error {
	vaultID = strings.TrimSpace(vaultID)
	if merchantID == uuid.Nil || pspID == uuid.Nil || vaultID == "" {
		return errors.New("a vault discard names its merchant, account and vault")
	}
	_, err := NewStore(d).Enqueue(ctx, EnqueueParams{MerchantID: merchantID, Provider: "nmi", IntentType: TypeNMIVaultDiscard, PspID: pspID,
		Payload: NMIVaultDiscardPayload{VaultID: vaultID}, IdempotencyKey: TypeNMIVaultDiscard + ":" + pspID.String() + ":" + vaultID, NextAttemptAt: now.UTC(),
		Origin: OriginSystem, OriginReason: "a declined card's vault"})
	return err
}

// TypeNMIPaymentSourceUpdate swaps an NMI schedule onto a new vault.
const TypeNMIPaymentSourceUpdate = "nmi_payment_source_update"

// NMIPaymentSourceUpdateIdempotencyKey is the logical identity of "the swap of
// this subscription onto this vault".
func NMIPaymentSourceUpdateIdempotencyKey(subscriptionID uuid.UUID, newRailCustomerRef string, priorSwaps int64) string {
	return fmt.Sprintf("%s:%s:%s:swap%d", TypeNMIPaymentSourceUpdate, subscriptionID, newRailCustomerRef, priorSwaps)
}

// NMIPaymentSourceUpdatePayload is the stored payload for an NMI schedule
// payment-source swap.
type NMIPaymentSourceUpdatePayload struct {
	UserID                string     `json:"user_id"`
	RailSubscriptionID    string     `json:"rail_subscription_id,omitempty"`
	NewPaymentMethodID    uuid.UUID  `json:"new_payment_method_id"`
	NewRailCustomerRef    string     `json:"new_vault_id"`
	NewPspID              uuid.UUID  `json:"new_psp_id"`
	OldPaymentMethodID    *uuid.UUID `json:"old_payment_method_id,omitempty"`
	OldRailCustomerRef    string     `json:"old_vault_id,omitempty"`
	Follow                bool       `json:"follow,omitempty"`
	VerifiedTransactionID string     `json:"verified_transaction_id,omitempty"`
}

// EvidenceCodePSPMismatch is result_evidence["code"] of a swap the executor
// refused because the subscription, the intent and the target method no longer
// name one provider account. Terminal, never retried, zero provider writes.
const EvidenceCodePSPMismatch = "psp_mismatch"

// EvidenceCodeProviderRefused marks a clean refusal from NMI.
const EvidenceCodeProviderRefused = "provider_refused"

// ErrPaymentSourceUpdateProcessing: the durable swap intent could not confirm
// the provider update inline (ambiguous outcome, parked provider).
var ErrPaymentSourceUpdateProcessing = errors.New("payment method update is processing; retry the same request to check the result")

// PaymentSourceUpdateOutcome mirrors the durable intent's post-execution state
// for the two swap call sites.
type PaymentSourceUpdateOutcome struct {
	Done     bool
	Terminal bool
	Reason   string
	Code     string
}

// PaymentSourceUpdateThrough posts the durable nmi_payment_source_update
// intent and executes it inline (write-through).
type PaymentSourceUpdateThrough struct {
	Runner *Runner
	DB     *db.DB
}

// ExecutePaymentSourceUpdate moves sub's NMI schedule onto newPM: it enqueues
// the durable swap and executes it inline.
func (t *PaymentSourceUpdateThrough) ExecutePaymentSourceUpdate(ctx context.Context, sub *models.Subscription, newPM *models.PaymentMethod, swap subscriptions.PaymentSourceSwap, origin Origin, originReason string) (PaymentSourceUpdateOutcome, error) {
	if t == nil || t.Runner == nil || t.DB == nil {
		return PaymentSourceUpdateOutcome{}, errors.New("payment-source update intent runner not wired")
	}
	if sub == nil || newPM == nil {
		return PaymentSourceUpdateOutcome{}, errors.New("subscription and payment method are required")
	}
	var params EnqueueParams
	err := t.DB.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		row, lerr := gen.New(tx).GetPaymentMethodForShare(ctx, gen.GetPaymentMethodForShareParams{MerchantID: sub.MerchantID, ID: newPM.ID})
		if lerr != nil {
			if errors.Is(lerr, pgx.ErrNoRows) {
				return fmt.Errorf("payment method %s: %w", newPM.ID, payments.ErrPaymentMethodNotFound)
			}
			return lerr
		}
		var err error
		params, err = t.swapParams(ctx, t.DB.NewWithPgxTx(tx), sub, row, swap, origin, originReason)
		return err
	})
	if err != nil {
		return PaymentSourceUpdateOutcome{}, err
	}
	row, err := t.Runner.EnqueueAndExecute(ctx, params)
	if err != nil {
		return PaymentSourceUpdateOutcome{}, swapInProgress(err)
	}
	return swapOutcome(row), nil
}

func swapInProgress(err error) error {
	if constraint, ok := db.UniqueViolation(err); ok && constraint == "actions_open_payment_source_update_key" {
		return subscriptions.ErrPaymentSourceSwapInProgress
	}
	return err
}

// EnqueueSwap records the swap of sub's schedule onto target, a card the
// caller holds locked, in the caller's transaction d.
func (t *PaymentSourceUpdateThrough) EnqueueSwap(ctx context.Context, d *db.DB, sub *models.Subscription, target gen.BillingPaymentMethod, swap subscriptions.PaymentSourceSwap) (uuid.UUID, error) {
	if t == nil || t.Runner == nil || d == nil {
		return uuid.Nil, errors.New("payment-source update intent runner not wired")
	}
	params, err := t.swapParams(ctx, d, sub, target, swap, OriginUser, "default payment method change")
	if err != nil {
		return uuid.Nil, err
	}
	store := NewStore(d)
	if gated := t.Runner.Store; gated != nil {
		store = gated.withTxDB(d)
	}
	params.Inline = swap.Inline
	row, err := store.Enqueue(ctx, params)
	return row.ID, swapInProgress(err)
}

// ExecuteSwap runs a committed swap inline; what does not settle is the
// executor's.
func (t *PaymentSourceUpdateThrough) ExecuteSwap(ctx context.Context, intentID uuid.UUID) (refused, failed bool, err error) {
	row, err := t.Runner.ExecuteFirstByID(ctx, intentID)
	terminal := row.Status == StatusFailedTerminal
	refused = terminal && EvidenceString(row, "code") == EvidenceCodeProviderRefused
	return refused, terminal && !refused, err
}

func (t *PaymentSourceUpdateThrough) swapParams(ctx context.Context, d *db.DB, sub *models.Subscription, row gen.BillingPaymentMethod, swap subscriptions.PaymentSourceSwap, origin Origin, originReason string) (EnqueueParams, error) {
	tid, err := merchant.Require(ctx)
	if err != nil {
		return EnqueueParams{}, err
	}
	target, err := models.PaymentMethodFromGen(row)
	if err != nil {
		return EnqueueParams{}, err
	}
	if err := requireMerchantID("merchant_id", tid); err != nil {
		return EnqueueParams{}, err
	}
	for _, check := range []struct {
		field string
		id    uuid.UUID
	}{
		{"subscription_id", sub.ID},
		{"subscription.psp_id", sub.PspID},
		{"payment_method_id", target.ID},
		{"payment_method.psp_id", target.HoldingPSP()},
	} {
		if err := requireUUID(check.field, check.id); err != nil {
			return EnqueueParams{}, err
		}
	}
	if err := subscriptions.ValidatePaymentMethodProviderAccount(ctx, d.Gen(ctx), target, sub); err != nil {
		return EnqueueParams{}, err
	}
	if err := subscriptions.ValidatePaymentMethodSourceCustody(target); err != nil {
		return EnqueueParams{}, err
	}
	newRailCustomerRef := strings.TrimSpace(target.RailCustomerRef)
	if newRailCustomerRef == "" {
		return EnqueueParams{}, errors.New("target payment method has no rail customer ref")
	}

	oldPMID := swap.Old
	if oldPMID == nil {
		if oldPMID, err = subscriptions.PaymentMethodOf(ctx, d.Gen(ctx), sub); err != nil {
			return EnqueueParams{}, err
		}
	}
	var oldRailCustomerRef string
	if oldPMID != nil {
		old, err := d.Gen(ctx).GetPaymentMethodByID(ctx, gen.GetPaymentMethodByIDParams{MerchantID: tid.UUID(), ID: *oldPMID})
		switch {
		case err == nil:
			oldRailCustomerRef = strings.TrimSpace(models.DerefStr(old.RailCustomerRef))
		case errors.Is(err, pgx.ErrNoRows):
		default:
			return EnqueueParams{}, fmt.Errorf("load current payment method: %w", err)
		}
	}

	if oldPMID != nil && *oldPMID != target.ID && oldRailCustomerRef == newRailCustomerRef {
		return EnqueueParams{}, subscriptions.ErrPaymentMethodSameVault
	}

	subID := sub.ID
	priorSwaps, err := d.Gen(ctx).CountActions(ctx, gen.CountActionsParams{
		MerchantID:     tid.UUID(),
		Status:         ptr(StatusSucceeded),
		IntentType:     ptr(TypeNMIPaymentSourceUpdate),
		SubscriptionID: &subID,
	})
	if err != nil {
		return EnqueueParams{}, fmt.Errorf("count prior payment-source updates: %w", err)
	}
	return EnqueueParams{
		MerchantID:     tid.UUID(),
		Provider:       strings.ToLower(string(sub.Rail)),
		IntentType:     TypeNMIPaymentSourceUpdate,
		SubscriptionID: &subID,
		PspID:          sub.PspID,
		Payload: NMIPaymentSourceUpdatePayload{
			UserID:                sub.CustomerID.String(),
			RailSubscriptionID:    sub.RailSubscriptionID,
			NewPaymentMethodID:    target.ID,
			NewRailCustomerRef:    newRailCustomerRef,
			NewPspID:              target.HoldingPSP(),
			OldPaymentMethodID:    oldPMID,
			OldRailCustomerRef:    oldRailCustomerRef,
			Follow:                swap.Follow,
			VerifiedTransactionID: swap.Verified,
		},
		IdempotencyKey: NMIPaymentSourceUpdateIdempotencyKey(sub.ID, newRailCustomerRef, priorSwaps),
		NextAttemptAt:  time.Now().UTC(), //openrails:clock queue eligibility is physical time
		Origin:         origin,
		OriginReason:   originReason,
	}, nil
}

func swapOutcome(row gen.BillingAction) PaymentSourceUpdateOutcome {
	out := PaymentSourceUpdateOutcome{}
	if row.LastFailureReason != nil {
		out.Reason = *row.LastFailureReason
	}
	switch row.Status {
	case StatusSucceeded:
		out.Done = true
	case StatusFailedTerminal, StatusSuperseded, StatusDiscarded, StatusExpired:
		out.Terminal = true
		out.Code = EvidenceString(row, "code")
	}
	return out
}

func ptr[T any](v T) *T { return &v }

// RecordRebillAttempt records an OpenRails rebill's answer for its cycle in
// the completion transaction.
func RecordRebillAttempt(ctx context.Context, d *db.DB, in gen.BillingAction, p subscriptions.ManualRebillPayload, sub *models.Subscription, a payments.Attempt, at time.Time) error {
	a.MerchantID, a.CustomerID, a.PSPID, a.Rail = in.MerchantID, p.Renewal.CustomerID, p.Instrument.PSPID, p.Rail
	a.Kind, a.Owner, a.At, a.Step = payments.RebillKind(p.Initiator == charge.InitiatorCustomer, p.FailureCount), payments.OwnerOf(sub.CollectionPolicy), at, "charge"
	a.Amount, a.Currency, a.PaymentMethodID, a.ActionID = p.Renewal.Amount, p.Renewal.Currency, &p.PaymentMethodID, &in.ID
	a.Renewal = &payments.RenewalAttempt{SubscriptionID: p.Renewal.SubscriptionID, DueAt: p.Renewal.PeriodStart}
	a.TokenType = payments.DefaultTokenType(p.Rail, p.Instrument.Custodian)
	a.Sent = p.Instrument.Mandate
	// Each try names the renewal invoice its case runs on.
	if c, ok, err := subscriptions.LockCase(ctx, d, sub); err != nil {
		return err
	} else if ok {
		a.InvoiceID = &c.InvoiceID
	}
	return payments.RecordAttempt(ctx, d.Gen(ctx), a)
}
