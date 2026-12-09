package solana

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/incidents"
	"github.com/open-rails/openrails/internal/merchant"
)

// ReferenceKind says what a landed transaction on a reference means.
type ReferenceKind string

const (
	ReferencePurchase  ReferenceKind = "purchase"
	ReferenceSubscribe ReferenceKind = "subscribe"
)

// watchWindow keeps a purchase's reference watched past its credit deadline,
// so a second or late transfer to it is recorded rather than lost.
const watchWindow = 7 * 24 * time.Hour

// subscribeFinality keeps a subscribe's reference watched past its deadline
// until a subscription landed at the deadline is final: finalized reads list
// it only then.
const subscribeFinality = 2 * time.Minute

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
	// already settled another collection.
	ReasonClaimedElsewhere = "claimed_elsewhere"
)

// ErrSignatureClaimed: the transfer already settled another collection. One
// on-chain transfer settles at most one purchase.
var ErrSignatureClaimed = errors.New("solana: transfer already settled another collection")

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

// Receipt is what OpenRails did with one transfer on a reference. A credit is
// its payment; money not credited is a record of the merchant's
// consistency.ledger.unbooked finding (RaiseReview); an ignored transfer is
// not recorded.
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

// Watch is a Solana Pay collection's watch of its reference, kept on the
// collection: its credit deadline (expires_at), next read (next_attempt_at),
// the transaction that settled it (transaction_id), and in rail_state how
// long it is watched and how far its history is read.
type Watch struct {
	ID, MerchantID uuid.UUID
	Reference      string
	Kind           ReferenceKind
	// ExpiresAt is the credit deadline: a transfer landing later is late.
	ExpiresAt time.Time
	// EndsAt ends the watch; zero once it ended.
	EndsAt    time.Time
	Signature string
	SeenUntil string
	ScanStack []string
	ScanBelow string
	// Built is the transaction offered to the wallet, landable through
	// block height BuiltValidHeight.
	Built            string
	BuiltValidHeight *int64
	CreatedAt        time.Time
}

// Paid reports a collection a transaction settled.
func (w Watch) Paid() bool { return w.Signature != "" }

// Pending reports a collection still waiting for its transfer at now.
func (w Watch) Pending(now time.Time) bool { return !w.Paid() && !now.After(w.ExpiresAt) }

// WatchOf reads a Solana Pay collection's watch.
func WatchOf(row gen.BillingPaymentCollection) (Watch, error) {
	w := Watch{ID: row.ID, MerchantID: row.MerchantID, Kind: ReferencePurchase, CreatedAt: row.CreatedAt}
	if row.CollectionType != models.CollectionSolanaPay || row.Reference == nil || row.ExpiresAt == nil {
		return w, fmt.Errorf("solana: collection %s is not a Solana Pay collection", row.ID)
	}
	w.Reference, w.ExpiresAt = *row.Reference, *row.ExpiresAt
	if row.TransactionID != nil {
		w.Signature = *row.TransactionID
	}
	var state struct {
		Flow             string   `json:"flow"`
		WatchEndsAt      string   `json:"watch_ends_at"`
		SeenUntil        string   `json:"seen_until"`
		ScanStack        []string `json:"scan_stack"`
		ScanBelow        string   `json:"scan_below"`
		Built            string   `json:"built_transaction"`
		BuiltValidHeight string   `json:"built_valid_height"`
	}
	if len(row.RailState) > 0 {
		if err := json.Unmarshal(row.RailState, &state); err != nil {
			return w, fmt.Errorf("solana: collection %s state: %w", row.ID, err)
		}
	}
	if state.Flow == string(ReferenceSubscribe) {
		w.Kind = ReferenceSubscribe
	}
	if state.WatchEndsAt != "" {
		ends, err := time.Parse(time.RFC3339Nano, state.WatchEndsAt)
		if err != nil {
			return w, fmt.Errorf("solana: collection %s watch end: %w", row.ID, err)
		}
		w.EndsAt = ends
	}
	w.SeenUntil, w.ScanStack, w.ScanBelow, w.Built = state.SeenUntil, state.ScanStack, state.ScanBelow, state.Built
	if state.BuiltValidHeight != "" {
		h, err := strconv.ParseInt(state.BuiltValidHeight, 10, 64)
		if err != nil {
			return w, fmt.Errorf("solana: collection %s built height: %w", row.ID, err)
		}
		w.BuiltValidHeight = &h
	}
	return w, nil
}

// Decide classifies a transfer on a purchase's reference. Callers resolve a
// transfer seen before (SettleSolanaTransfer) first.
func Decide(w Watch, sessionOpen bool, expected uint64, t ObservedTransfer, now time.Time) (Disposition, string) {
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
	case w.Paid():
		return Review, ReasonAlreadyPaid
	case landed.After(w.ExpiresAt):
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

// StartWatch puts the collection's reference under the poller's watch: a
// purchase's until a week past its credit deadline, a subscribe's until the
// one landed at the deadline is final. A watched collection keeps its watch.
func StartWatch(ctx context.Context, d *db.DB, kind ReferenceKind, collectionID uuid.UUID, reference string, deadline, now time.Time) error {
	mid, err := merchant.Require(ctx)
	if err != nil {
		return err
	}
	ends := deadline.Add(subscribeFinality)
	if kind == ReferencePurchase {
		ends = deadline.Add(watchWindow)
	}
	n, err := d.Gen(ctx).WatchSolanaPayCollection(ctx, gen.WatchSolanaPayCollectionParams{MerchantID: mid.UUID(), ID: collectionID,
		Reference: reference, WatchEndsAt: ends.UTC().Format(time.RFC3339Nano), Now: now})
	if err != nil || n == 0 {
		return err
	}
	// The poller sleeps until its next due watch: a new one wakes it.
	return db.Notify(ctx, d.Gen(ctx), wakeChannel, "")
}

// LockWatch takes the collection for the rest of the caller's transaction:
// every settlement of one reference is serialized behind it.
func LockWatch(ctx context.Context, d *db.DB, collectionID uuid.UUID) (Watch, gen.BillingPaymentCollection, error) {
	mid, err := merchant.Require(ctx)
	if err != nil {
		return Watch{}, gen.BillingPaymentCollection{}, err
	}
	row, err := d.Gen(ctx).LockSolanaPayCollection(ctx, gen.LockSolanaPayCollectionParams{MerchantID: mid.UUID(), ID: collectionID})
	if err != nil {
		return Watch{}, row, err
	}
	w, err := WatchOf(row)
	return w, row, err
}

// ScheduleWatch sets a watched collection's next read and releases its lease if
// expectedLease still matches its live lease_expires_at.
func ScheduleWatch(ctx context.Context, q *gen.Queries, merchantID, collectionID uuid.UUID, expectedLease, at time.Time) error {
	return q.ScheduleSolanaPayWatch(ctx, gen.ScheduleSolanaPayWatchParams{MerchantID: merchantID, ID: collectionID, ExpectedLease: expectedLease, NextAttemptAt: at})
}

// WakeWatch pulls a watched collection's next read forward to now without
// disturbing an active poller lease, waking the poller if it moved.
func WakeWatch(ctx context.Context, q *gen.Queries, merchantID, collectionID uuid.UUID, now time.Time) error {
	n, err := q.WakeSolanaPayWatch(ctx, gen.WakeSolanaPayWatchParams{MerchantID: merchantID, ID: collectionID, Now: now})
	if err != nil || n == 0 {
		return err
	}
	return db.Notify(ctx, q, wakeChannel, "")
}

// SaveScan stores how far the reference's signature history is read if
// expectedLease still matches the watch's live lease.
func SaveScan(ctx context.Context, d *db.DB, collectionID uuid.UUID, expectedLease time.Time, seenUntil string, stack []string, below string) error {
	mid, err := merchant.Require(ctx)
	if err != nil {
		return err
	}
	scan := map[string]any{}
	if seenUntil != "" {
		scan["seen_until"] = seenUntil
	}
	if len(stack) > 0 {
		scan["scan_stack"] = stack
	}
	if below != "" {
		scan["scan_below"] = below
	}
	raw, err := json.Marshal(scan)
	if err != nil {
		return err
	}
	return d.Gen(ctx).SaveSolanaPayScan(ctx, gen.SaveSolanaPayScanParams{MerchantID: mid.UUID(), ID: collectionID, ExpectedLease: expectedLease, Scan: raw})
}

// StoreBuilt records the transaction offered to the wallet, replacing only
// the build the caller saw (previous nil = none).
func StoreBuilt(ctx context.Context, d *db.DB, collectionID uuid.UUID, tx string, validHeight uint64, previous *int64, now time.Time) (bool, error) {
	mid, err := merchant.Require(ctx)
	if err != nil {
		return false, err
	}
	height, err := toInt64(validHeight)
	if err != nil {
		return false, err
	}
	n, err := d.Gen(ctx).StoreSolanaPayBuiltTransaction(ctx, gen.StoreSolanaPayBuiltTransactionParams{
		MerchantID: mid.UUID(), ID: collectionID, BuiltTransaction: tx, BuiltValidHeight: height, PreviousValidHeight: previous, Now: now,
	})
	return n == 1, err
}

// EndWatch stops reading the collection's reference if expectedLease still
// matches the watch's lease, reporting whether the watch was ended.
func EndWatch(ctx context.Context, q *gen.Queries, merchantID, collectionID uuid.UUID, expectedLease, now time.Time) (bool, error) {
	n, err := q.EndSolanaPayWatch(ctx, gen.EndSolanaPayWatchParams{MerchantID: merchantID, ID: collectionID, ExpectedLease: expectedLease, Now: now})
	return n == 1, err
}

// ClaimDue hands this replica the watches due at now, across merchants,
// leasing each for lease on the database clock.
func ClaimDue(ctx context.Context, d *db.DB, now time.Time, lease time.Duration, batch int32) ([]gen.BillingPaymentCollection, error) {
	return d.GenDirectory().ClaimDueSolanaPayWatches(ctx, gen.ClaimDueSolanaPayWatchesParams{Now: now, LeaseSeconds: lease.Seconds(), Batch: batch})
}

// TransferSubject is the finding record of a transfer not credited.
func TransferSubject(signature string) string { return "solana-pay:" + signature }

// TransferRecorded reports a transfer already judged not credited: an item
// of the merchant's ledger.unbooked incident, open or not.
func TransferRecorded(ctx context.Context, d *db.DB, signature string) (bool, error) {
	mid, err := merchant.Require(ctx)
	if err != nil {
		return false, err
	}
	return d.Gen(ctx).IncidentItemRecorded(ctx, gen.IncidentItemRecordedParams{MerchantID: mid.UUID(), Type: incidents.LedgerUnbooked, Key: TransferSubject(signature)})
}

// RaiseReview records money a transfer brought that was not credited (or an
// overpayment's excess) as an item of the merchant's ledger.unbooked
// incident, under the transfer: its item keeps the chain facts a refund
// needs. A person settles it and dismisses the item with how. Idempotent per transfer.
func RaiseReview(ctx context.Context, d *db.DB, r Receipt, customerID string, now time.Time) error {
	if r.ReviewReason == "" {
		return nil
	}
	meta := map[string]any{
		"reference":       r.Reference,
		"operation_id":    r.SessionID.String(),
		"review_reason":   r.ReviewReason,
		"recipient":       r.Recipient,
		"token_mint":      r.TokenMint,
		"expected_amount": strconv.FormatUint(r.ExpectedAmount, 10),
		"received_amount": strconv.FormatUint(r.ReceivedAmount, 10),
		"payer":           r.Payer,
	}
	if r.LandedAt != nil {
		meta["landed_at"] = r.LandedAt.UTC().Format(time.RFC3339)
	}
	var action string
	if r.ReviewReason == ReasonClaimedElsewhere {
		action = fmt.Sprintf("Solana transfer %s already settled another collection, which credited it; this one credited nothing. Do not refund it: that would refund a paid purchase. Check the other collection, then dismiss this record.", r.Signature)
	} else {
		action = fmt.Sprintf("Refund what Solana transfer %s is owed from the merchant wallet (for an overpayment, only the excess) or otherwise settle it, then dismiss this record with a note saying how.", r.Signature)
	}
	return incidents.RecordLedgerRepair(ctx, d, now, incidents.LedgerRepair{
		Provider:          string(models.RailSolana),
		Operation:         "solana_pay_" + r.ReviewReason,
		Action:            action,
		TransactionID:     r.Signature,
		CustomerID:        customerID,
		IdempotencyKey:    TransferSubject(r.Signature),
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
	if err := incidents.RecordLedgerRepair(ctx, database, landedAt, incidents.LedgerRepair{
		Provider:       string(models.RailSolana),
		Operation:      "late_quote_settlement",
		Action:         fmt.Sprintf("Solana transfer %s landed %s after its quote expired, so it granted nothing. Refund it from the merchant wallet, or grant what it paid for by hand.", signature, landedAt.Sub(late.ExpiresAt).Round(time.Second)),
		TransactionID:  signature,
		CustomerID:     late.UserID,
		IdempotencyKey: "solana-late:" + signature,
		Err:            fmt.Errorf("transfer landed %s after its quote expired", landedAt.Sub(late.ExpiresAt).Round(time.Second)),
		Metadata: map[string]any{
			"reference":        reference,
			"operation_id":     strings.TrimSpace(late.SessionID),
			"price_id":         late.PriceID,
			"quote_expired_at": late.ExpiresAt.UTC().Format(time.RFC3339),
			"landed_at":        landedAt.UTC().Format(time.RFC3339),
			"token":            late.Token,
			"token_amount":     strconv.FormatUint(late.TokenAmount, 10),
			"fiat_amount":      strconv.FormatInt(late.Amount, 10),
			"currency":         late.Currency,
		},
	}); err != nil {
		return fmt.Errorf("record late Solana settlement alert: %w", err)
	}
	return nil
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
	return incidents.RecordLedgerRepair(ctx, database, now, incidents.LedgerRepair{
		Provider:       string(models.RailSolana),
		Operation:      "solana_subscribe_slot_taken",
		Action:         fmt.Sprintf("Solana first pull %s landed for a product the customer already subscribes to, so OpenRails created no membership. Refund the pulled amount from the merchant wallet and close the new on-chain subscription.", signature),
		TransactionID:  signature,
		CustomerID:     late.UserID,
		IdempotencyKey: "solana-subscribe-slot-taken:" + signature,
		Err:            fmt.Errorf("first pull %s landed but the customer already holds this product's subscription; refund it", signature),
		Metadata: map[string]any{
			"operation_id": strings.TrimSpace(late.SessionID),
			"price_id":     late.PriceID,
			"token":        late.Token,
			"token_amount": strconv.FormatUint(late.TokenAmount, 10),
		},
	})
}
