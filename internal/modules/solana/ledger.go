package solana

import (
	"context"
	"errors"
	"fmt"
	"github.com/open-rails/openrails/internal/modules/alerting"
	"math"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	solanarpc "github.com/open-rails/openrails/internal/integrations/solana"
	"github.com/open-rails/openrails/internal/merchant"
)

// ReferenceKind says what a landed transaction on a reference means.
type ReferenceKind string

const (
	ReferencePurchase  ReferenceKind = "purchase"
	ReferenceSubscribe ReferenceKind = "subscribe"
)

// watchWindow keeps a settled purchase reference watched, so a second or late
// transfer to it is recorded rather than lost.
const watchWindow = 7 * 24 * time.Hour

// Reference statuses.
const (
	ReferencePending   = "pending"
	ReferenceConfirmed = "confirmed"
	ReferenceExpired   = "expired"
)

type Disposition string

const (
	Credited  Disposition = "credited"
	Review    Disposition = "review"
	Duplicate Disposition = "duplicate"
	Ignored   Disposition = "ignored"
)

// Review reasons. Overpaid accompanies a credit; the rest mean the money was
// not credited and needs a refund or an operator decision.
const (
	ReasonOverpaid      = "overpaid"
	ReasonUnderpaid     = "underpaid"
	ReasonAlreadyPaid   = "already_paid"
	ReasonLate          = "late"
	ReasonSessionClosed = "session_closed"
	ReasonWrongAsset    = "wrong_asset"
	ReasonUnreadable    = "unreadable"
	ReasonSettleFailed  = "settle_failed"
	// ReasonClaimedElsewhere accompanies a duplicate: the same transfer
	// already settled another reference.
	ReasonClaimedElsewhere = "claimed_elsewhere"
)

var (
	// ErrSignatureClaimed: the transfer is already credited or reviewed on
	// another reference. One on-chain transfer settles at most one purchase.
	ErrSignatureClaimed = errors.New("solana: transfer already recorded on another reference")
	ErrUnknownReference = errors.New("solana: unknown pay reference")
)

// ObservedTransfer is one landed transaction as read from the chain.
type ObservedTransfer struct {
	Signature string
	// Amount is the expected asset the recipient received; Other reports value
	// received in anything else.
	Amount   uint64
	Other    bool
	Payer    string
	LandedAt *time.Time
	// Foreign: the transaction does not belong to the reference, or failed
	// on-chain. Unreadable: it landed but cannot be read.
	Foreign    bool
	Unreadable bool
}

// Receipt is the durable record of one signature on one reference.
type Receipt struct {
	Reference      string
	Signature      string
	SessionID      uuid.UUID
	Disposition    Disposition
	ReviewReason   string
	Recipient      string
	TokenMint      string
	ExpectedAmount uint64
	ReceivedAmount uint64
	Payer          string
	LandedAt       *time.Time
	PaymentID      *uuid.UUID
}

// Decide classifies a transfer on a purchase reference. Callers resolve the
// same signature seen before (idempotency) first.
func Decide(ref gen.BillingSolanaPayReference, sessionOpen bool, expected uint64, t ObservedTransfer, now time.Time) (Disposition, string) {
	landed := now
	if t.LandedAt != nil {
		landed = *t.LandedAt
	}
	switch {
	case t.Foreign:
		return Ignored, ""
	case t.Unreadable:
		return Review, ReasonUnreadable
	case t.Amount == 0 && t.Other:
		return Review, ReasonWrongAsset
	case t.Amount == 0:
		return Ignored, ""
	case expected == 0:
		return Review, ReasonSettleFailed
	case ref.Status == ReferenceConfirmed:
		return Review, ReasonAlreadyPaid
	case landed.After(ref.ExpiresAt):
		return Review, ReasonLate
	case !sessionOpen:
		return Review, ReasonSessionClosed
	case t.Amount < expected:
		return Review, ReasonUnderpaid
	case t.Amount > expected:
		return Credited, ReasonOverpaid
	}
	return Credited, ""
}

// PayLedger owns the solana_pay_* rows. Bind it to a transaction to make its
// writes part of a settlement.
type PayLedger struct{ db *db.DB }

func NewPayLedger(d *db.DB) *PayLedger { return &PayLedger{db: d} }

// Register gives a collection attempt its reference. A second call for the same
// attempt returns the existing row; a different reference is refused.
func (l *PayLedger) Register(ctx context.Context, kind ReferenceKind, sessionID uuid.UUID, reference string, quoteExpiresAt, now time.Time) (gen.BillingSolanaPayReference, error) {
	mid, err := merchant.Require(ctx)
	if err != nil {
		return gen.BillingSolanaPayReference{}, err
	}
	// A transfer is credited at the quoted amount until the late window
	// closes; later money is recorded for review, never credited.
	settle := quoteExpiresAt.Add(solanarpc.LateSettlementWindow)
	watch := settle
	if kind == ReferencePurchase {
		watch = settle.Add(watchWindow)
	}
	row, err := l.db.Gen(ctx).RegisterSolanaPayReference(ctx, gen.RegisterSolanaPayReferenceParams{
		MerchantID: mid.UUID(), Reference: reference, CollectionAttemptID: sessionID, Kind: string(kind),
		ExpiresAt: settle, WatchEndsAt: watch, Now: now,
	})
	if err != nil {
		return row, err
	}
	if row.Reference != reference {
		return row, fmt.Errorf("collection attempt %s already has Solana Pay reference %s", sessionID, row.Reference)
	}
	// The poller sleeps until its next due reference: a new one wakes it.
	return row, db.Notify(ctx, l.db.Gen(ctx), wakeChannel, "")
}

func (l *PayLedger) Get(ctx context.Context, reference string) (gen.BillingSolanaPayReference, error) {
	mid, err := merchant.Require(ctx)
	if err != nil {
		return gen.BillingSolanaPayReference{}, err
	}
	return l.db.Gen(ctx).GetSolanaPayReference(ctx, gen.GetSolanaPayReferenceParams{MerchantID: mid.UUID(), Reference: reference})
}

// Lock takes the reference row for the rest of the caller's transaction:
// every settlement of one reference is serialized behind it.
func (l *PayLedger) Lock(ctx context.Context, reference string) (gen.BillingSolanaPayReference, error) {
	mid, err := merchant.Require(ctx)
	if err != nil {
		return gen.BillingSolanaPayReference{}, err
	}
	row, err := l.db.Gen(ctx).LockSolanaPayReference(ctx, gen.LockSolanaPayReferenceParams{MerchantID: mid.UUID(), Reference: reference})
	if db.IsNotFound(err) {
		return row, ErrUnknownReference
	}
	return row, err
}

func (l *PayLedger) Receipt(ctx context.Context, reference, signature string) (*Receipt, error) {
	mid, err := merchant.Require(ctx)
	if err != nil {
		return nil, err
	}
	row, err := l.db.Gen(ctx).GetSolanaPayReceipt(ctx, gen.GetSolanaPayReceiptParams{MerchantID: mid.UUID(), Reference: reference, Signature: signature})
	if db.IsNotFound(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return receiptFromRow(row), nil
}

func (l *PayLedger) KnownSignatures(ctx context.Context, reference string) (map[string]bool, error) {
	mid, err := merchant.Require(ctx)
	if err != nil {
		return nil, err
	}
	sigs, err := l.db.Gen(ctx).ListSolanaPayReceiptSignatures(ctx, gen.ListSolanaPayReceiptSignaturesParams{MerchantID: mid.UUID(), Reference: reference})
	if err != nil {
		return nil, err
	}
	out := make(map[string]bool, len(sigs))
	for _, s := range sigs {
		out[s] = true
	}
	return out, nil
}

// Confirm moves pending|expired -> confirmed with the credited signature.
func (l *PayLedger) Confirm(ctx context.Context, reference, signature string, now time.Time) (bool, error) {
	mid, err := merchant.Require(ctx)
	if err != nil {
		return false, err
	}
	n, err := l.db.Gen(ctx).ConfirmSolanaPayReference(ctx, gen.ConfirmSolanaPayReferenceParams{MerchantID: mid.UUID(), Reference: reference, Signature: signature, Now: now})
	return n == 1, err
}

// Expire moves pending -> expired once nothing can be credited any more.
func (l *PayLedger) Expire(ctx context.Context, reference string, now time.Time) (bool, error) {
	mid, err := merchant.Require(ctx)
	if err != nil {
		return false, err
	}
	n, err := l.db.Gen(ctx).ExpireSolanaPayReference(ctx, gen.ExpireSolanaPayReferenceParams{MerchantID: mid.UUID(), Reference: reference, Now: now})
	return n == 1, err
}

// StoreBuilt records the transaction offered to the wallet, replacing only the
// build the caller saw (previous nil = none).
func (l *PayLedger) StoreBuilt(ctx context.Context, reference, tx string, validHeight uint64, previous *int64, now time.Time) (bool, error) {
	mid, err := merchant.Require(ctx)
	if err != nil {
		return false, err
	}
	height, err := toInt64(validHeight)
	if err != nil {
		return false, err
	}
	n, err := l.db.Gen(ctx).StoreSolanaPayBuiltTransaction(ctx, gen.StoreSolanaPayBuiltTransactionParams{
		MerchantID: mid.UUID(), Reference: reference, BuiltTransaction: tx, BuiltValidHeight: height, PreviousValidHeight: previous, Now: now,
	})
	return n == 1, err
}

// SaveScan stores how far the reference's signature history is processed.
func (l *PayLedger) SaveScan(ctx context.Context, reference string, seenUntil *string, stack []string, below *string) error {
	mid, err := merchant.Require(ctx)
	if err != nil {
		return err
	}
	if stack == nil {
		stack = []string{}
	}
	return l.db.Gen(ctx).SaveSolanaPayScan(ctx, gen.SaveSolanaPayScanParams{MerchantID: mid.UUID(), Reference: reference, SeenUntil: seenUntil, ScanStack: stack, ScanBelow: below})
}

// Resolve closes a review receipt once its money is refunded or otherwise
// settled by an operator. It reports whether an open review was closed.
func (l *PayLedger) Resolve(ctx context.Context, signature, resolution string, now time.Time) (bool, error) {
	mid, err := merchant.Require(ctx)
	if err != nil {
		return false, err
	}
	if strings.TrimSpace(resolution) == "" {
		return false, errors.New("solana pay review resolution is required")
	}
	n, err := l.db.Gen(ctx).ResolveSolanaPayReview(ctx, gen.ResolveSolanaPayReviewParams{MerchantID: mid.UUID(), Signature: signature, Resolution: strings.TrimSpace(resolution), Now: now})
	return n > 0, err
}

func (l *PayLedger) Schedule(ctx context.Context, reference string, at time.Time) error {
	mid, err := merchant.Require(ctx)
	if err != nil {
		return err
	}
	return l.db.Gen(ctx).ScheduleSolanaPayPoll(ctx, gen.ScheduleSolanaPayPollParams{MerchantID: mid.UUID(), Reference: reference, NextPollAt: at})
}

// Record writes a receipt. ErrSignatureClaimed when the signature is already
// credited or reviewed elsewhere; the caller's transaction must roll back.
func (l *PayLedger) Record(ctx context.Context, r Receipt, now time.Time) error {
	mid, err := merchant.Require(ctx)
	if err != nil {
		return err
	}
	expected, err := toInt64(r.ExpectedAmount)
	if err != nil {
		return err
	}
	received, err := toInt64(r.ReceivedAmount)
	if err != nil {
		return err
	}
	n, err := l.db.Gen(ctx).InsertSolanaPayReceipt(ctx, gen.InsertSolanaPayReceiptParams{
		MerchantID: mid.UUID(), Reference: r.Reference, Signature: r.Signature, CollectionAttemptID: r.SessionID,
		Disposition: string(r.Disposition), ReviewReason: optional(r.ReviewReason), Recipient: r.Recipient, TokenMint: r.TokenMint,
		ExpectedAmount: expected, ReceivedAmount: received, Payer: optional(r.Payer), LandedAt: r.LandedAt,
		PaymentID: r.PaymentID, Now: now,
	})
	if err != nil {
		return err
	}
	if n == 0 {
		return ErrSignatureClaimed
	}
	return nil
}

// RaiseReview surfaces money that needs a refund or an operator decision.
// Idempotent per signature.
func (l *PayLedger) RaiseReview(ctx context.Context, r Receipt, customerID string, now time.Time) error {
	if r.ReviewReason == "" {
		return nil
	}
	meta := map[string]any{
		"reference":             r.Reference,
		"collection_attempt_id": r.SessionID.String(),
		"review_reason":         r.ReviewReason,
		"recipient":             r.Recipient,
		"token_mint":            r.TokenMint,
		"expected_amount":       strconv.FormatUint(r.ExpectedAmount, 10),
		"received_amount":       strconv.FormatUint(r.ReceivedAmount, 10),
		"payer":                 r.Payer,
	}
	if r.LandedAt != nil {
		meta["landed_at"] = r.LandedAt.UTC().Format(time.RFC3339)
	}
	var action string
	if r.ReviewReason == ReasonClaimedElsewhere {
		action = fmt.Sprintf("Solana transfer %s already settled another payment reference, which credited it; this reference credited nothing. Do not refund it: that would refund a paid purchase. Check the other reference, then resolve this finding.", r.Signature)
	} else {
		action = fmt.Sprintf("Refund what this transfer is owed (for an overpayment, only the excess) or otherwise settle it, then record how with `openrails solana-pay resolve --merchant NAME --signature %s --resolution TEXT`.", r.Signature)
	}
	return alerting.RecordLedgerRepair(ctx, l.db, now, alerting.LedgerRepair{
		Provider:          string(models.RailSolana),
		Operation:         "solana_pay_" + r.ReviewReason,
		Action:            action,
		TransactionID:     r.Signature,
		CustomerID:        customerID,
		IdempotencyKey:    "solana-pay-review:" + r.Reference + ":" + r.Signature,
		OriginalPaymentID: r.PaymentID,
		Err:               fmt.Errorf("solana transfer %s: %s (expected %d, received %d)", r.Signature, r.ReviewReason, r.ExpectedAmount, r.ReceivedAmount),
		Metadata:          meta,
	})
}

// LateSettlement is a recurring first payment that landed past its quote's
// late window.
type LateSettlement struct {
	UserID, PriceID, SessionID string
	Amount                     int64 // fiat micros
	Currency, Token            string
	TokenAmount                uint64
	ExpiresAt                  time.Time
}

// RecordLateSettlement surfaces a payment that landed past its quote's late
// window: it grants nothing, and the operator refunds or grants by hand.
func RecordLateSettlement(ctx context.Context, database *db.DB, landedAt time.Time, reference, signature string, late LateSettlement) error {
	if err := alerting.RecordLedgerRepair(ctx, database, landedAt, alerting.LedgerRepair{
		Provider:       string(models.RailSolana),
		Operation:      "late_quote_settlement",
		Action:         fmt.Sprintf("Solana transfer %s landed %s after its quote expired, so it granted nothing. Refund it from the merchant wallet, or grant what it paid for by hand.", signature, landedAt.Sub(late.ExpiresAt).Round(time.Second)),
		TransactionID:  signature,
		CustomerID:     late.UserID,
		IdempotencyKey: "solana-late:" + signature,
		Err:            fmt.Errorf("transfer landed %s after its quote expired", landedAt.Sub(late.ExpiresAt).Round(time.Second)),
		Metadata: map[string]any{
			"reference":             reference,
			"collection_attempt_id": strings.TrimSpace(late.SessionID),
			"price_id":              late.PriceID,
			"quote_expired_at":      late.ExpiresAt.UTC().Format(time.RFC3339),
			"landed_at":             landedAt.UTC().Format(time.RFC3339),
			"token":                 late.Token,
			"token_amount":          strconv.FormatUint(late.TokenAmount, 10),
			"fiat_amount":           strconv.FormatInt(late.Amount, 10),
			"currency":              late.Currency,
		},
	}); err != nil {
		return fmt.Errorf("record late Solana settlement alert: %w", err)
	}
	return nil
}

// ClaimDue hands this replica the references due for a chain read, across
// merchants, leasing each until leaseUntil.
func ClaimDue(ctx context.Context, d *db.DB, now, leaseUntil time.Time, batch int32) ([]gen.BillingSolanaPayReference, error) {
	return d.GenDirectory().ClaimDueSolanaPayReferences(ctx, gen.ClaimDueSolanaPayReferencesParams{Now: now, LeaseUntil: leaseUntil, Batch: batch})
}

// DeleteSettled removes up to batch settled references past their watch window.
func DeleteSettled(ctx context.Context, d *db.DB, now time.Time, batch int32) (int64, error) {
	return d.GenDirectory().DeleteSettledSolanaPayReferences(ctx, gen.DeleteSettledSolanaPayReferencesParams{Now: now, Batch: batch})
}

func receiptFromRow(r gen.BillingSolanaPayReceipt) *Receipt {
	out := &Receipt{
		Reference: r.Reference, Signature: r.Signature, SessionID: r.CollectionAttemptID,
		Disposition: Disposition(r.Disposition), Recipient: r.Recipient, TokenMint: r.TokenMint,
		ExpectedAmount: uint64(max(r.ExpectedAmount, 0)), ReceivedAmount: uint64(max(r.ReceivedAmount, 0)),
		LandedAt: r.LandedAt, PaymentID: r.PaymentID,
	}
	if r.ReviewReason != nil {
		out.ReviewReason = *r.ReviewReason
	}
	if r.Payer != nil {
		out.Payer = *r.Payer
	}
	return out
}

func optional(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}

func toInt64(v uint64) (int64, error) {
	if v > math.MaxInt64 {
		return 0, fmt.Errorf("solana amount %d exceeds the ledger range", v)
	}
	return int64(v), nil
}

// RecordOrphanedFirstPull surfaces a recurring first pull that landed for a
// slot another subscription already holds: no membership is created for it,
// so the operator refunds it and closes the on-chain subscription. Idempotent
// per signature.
func RecordOrphanedFirstPull(ctx context.Context, database *db.DB, now time.Time, signature string, late LateSettlement) error {
	return alerting.RecordLedgerRepair(ctx, database, now, alerting.LedgerRepair{
		Provider:       string(models.RailSolana),
		Operation:      "solana_subscribe_slot_taken",
		Action:         fmt.Sprintf("Solana first pull %s landed for a product the customer already subscribes to, so OpenRails created no membership. Refund the pulled amount from the merchant wallet and close the new on-chain subscription.", signature),
		TransactionID:  signature,
		CustomerID:     late.UserID,
		IdempotencyKey: "solana-subscribe-slot-taken:" + signature,
		Err:            fmt.Errorf("first pull %s landed but the customer already holds this product's subscription; refund it", signature),
		Metadata: map[string]any{
			"collection_attempt_id": strings.TrimSpace(late.SessionID),
			"price_id":              late.PriceID,
			"token":                 late.Token,
			"token_amount":          strconv.FormatUint(late.TokenAmount, 10),
		},
	})
}
