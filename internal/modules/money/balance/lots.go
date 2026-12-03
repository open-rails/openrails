package balance

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/open-rails/openrails/billing"
	unit "github.com/open-rails/openrails/internal/currency"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
)

// FundingSource is where a lot's units came from.
type FundingSource string

const (
	// Purchase was paid by a one-off invoice line or a charge's change.
	Purchase FundingSource = "purchase"
	// Recurring was paid by a cycle of a recurring price.
	Recurring FundingSource = "recurring"
	// Grant and Promotion were given by the merchant.
	Grant     FundingSource = "grant"
	Promotion FundingSource = "promotion"
	// Import came from another system and may declare what was paid.
	Import FundingSource = "import"
)

// Paid reports whether lots of the source were bought.
func (f FundingSource) Paid() bool { return f == Purchase || f == Recurring }

// Valid reports whether f is a funding source.
func (f FundingSource) Valid() bool {
	switch f {
	case Purchase, Recurring, Grant, Promotion, Import:
		return true
	}
	return false
}

// UsageReversal is the source of a lot of usage given back: it is worth its
// units at face.
const UsageReversal = "usage_reversal"

// Issue is a new lot.
type Issue struct {
	Customer uuid.UUID
	Unit     string
	Units    int64
	Funding  FundingSource
	// PaidAmount and PaidCurrency are what was paid for the lot; both nil
	// for a gift.
	PaidAmount   *int64
	PaidCurrency *string
	// Source and SourceID are the funding's label and once-only key ("" for
	// none); Invoker is who funded it.
	Source, SourceID, Invoker     string
	Product, InvoiceLine, Payment *uuid.UUID
	Description                   *string
	// StartsAt zero is now; ExpiresAt nil never lapses.
	StartsAt  time.Time
	ExpiresAt *time.Time
}

func (in Issue) validate() error {
	switch {
	case in.Customer == uuid.Nil || in.Units <= 0 || in.Unit == "":
		return fmt.Errorf("balance: a lot needs its customer, unit and positive units")
	case !in.Funding.Valid():
		return fmt.Errorf("balance: unknown funding source %q", in.Funding)
	case (in.PaidAmount == nil) != (in.PaidCurrency == nil):
		return fmt.Errorf("balance: a paid amount needs its currency")
	case in.PaidAmount != nil && *in.PaidAmount <= 0:
		return fmt.Errorf("balance: the paid amount must be positive")
	case in.Funding != Import && in.Funding.Paid() != (in.PaidAmount != nil):
		return fmt.Errorf("balance: a %s lot is paid only when it was bought", in.Funding)
	case in.Source == "" || in.Invoker == "":
		return fmt.Errorf("balance: a lot needs its source and invoker")
	}
	return nil
}

// UnitScale is the decimal scale a lot of code is written at: the registry's
// for a currency; for a merchant's own unit its lots' scale, or, for its
// first lot, its declaration in the merchant's file or Vault now, read past
// any replica's cache, under UnitsLock: a settings change that would remove
// or rescale it either commits first, and this reads its result, or sees the
// lot. A path that may make a unit's first lot calls it before it locks any
// customer, so the units lock always comes first.
func (b *Book) UnitScale(ctx context.Context, code string) (int, error) {
	if !unit.IsUnitCode(code) {
		u, ok := unit.Lookup(code)
		if !ok {
			return 0, fmt.Errorf("balance: unknown currency %s", code)
		}
		return u.Decimals, nil
	}
	scale, found, err := b.lotScale(ctx, code)
	if err != nil || found {
		return scale, err
	}
	if err := b.q.LockCatalogKey(ctx, UnitsLock(b.merchant)); err != nil {
		return 0, err
	}
	if scale, found, err := b.lotScale(ctx, code); err != nil || found {
		return scale, err
	}
	config := db.MerchantConfigOf(b.q)
	if config == nil {
		return 0, fmt.Errorf("%w: %s (no merchant configuration is bound)", ErrUndeclaredUnit, code)
	}
	declared, err := config.StoredCurrencies(ctx, billing.MerchantID(b.merchant))
	if err != nil {
		return 0, fmt.Errorf("balance: read the merchant's units: %w", err)
	}
	i := slices.IndexFunc(declared, func(u billing.MerchantCurrency) bool { return strings.EqualFold(string(u.Code), code) })
	if i < 0 || declared[i].Scale < 0 || declared[i].Scale > unit.MaxUnitScale {
		return 0, fmt.Errorf("%w: %s", ErrUndeclaredUnit, code)
	}
	return declared[i].Scale, nil
}

func (b *Book) lotScale(ctx context.Context, code string) (int, bool, error) {
	scale, err := b.q.GetLotUnitScale(ctx, gen.GetLotUnitScaleParams{MerchantID: b.merchant, Unit: code})
	if errors.Is(err, pgx.ErrNoRows) {
		return 0, false, nil
	}
	return int(scale), err == nil, err
}

// Issue appends a lot with its deposit, under the customer's lock.
func (b *Book) Issue(ctx context.Context, in Issue) (gen.BillingCreditLot, error) {
	if err := in.validate(); err != nil {
		return gen.BillingCreditLot{}, err
	}
	scale, err := b.UnitScale(ctx, in.Unit)
	if err != nil {
		return gen.BillingCreditLot{}, err
	}
	if err := b.LockCustomer(ctx, in.Customer); err != nil {
		return gen.BillingCreditLot{}, err
	}
	starts := in.StartsAt
	if starts.IsZero() {
		starts = b.now()
	}
	var sourceID *string
	if in.SourceID != "" {
		sourceID = &in.SourceID
	}
	if in.Description != nil && *in.Description == "" {
		in.Description = nil
	}
	lot, err := b.q.InsertCreditGrant(ctx, gen.InsertCreditGrantParams{
		MerchantID: b.merchant, CustomerID: in.Customer, Unit: in.Unit, UnitScale: int16(scale), Units: in.Units, // #nosec G115 -- a scale is at most 18
		FundingSource: string(in.Funding), PaidAmount: in.PaidAmount, PaidCurrency: in.PaidCurrency,
		Source: in.Source, SourceID: sourceID, Invoker: in.Invoker, ProductID: in.Product, InvoiceLineID: in.InvoiceLine,
		PaymentID: in.Payment, Description: in.Description, StartsAt: starts, ExpiresAt: in.ExpiresAt,
	})
	if err != nil {
		return lot, fmt.Errorf("balance: record the lot: %w", err)
	}
	id := lot.ID
	if _, _, err := b.Post(ctx, Transaction{Customer: lot.CustomerID, Currency: lot.Unit, Type: Deposit, Lot: &id, Amount: lot.Units,
		Coord: Coord{Operation: OpDeposit, Source: "grant", SourceID: lot.ID.String()}, Invoker: &lot.Invoker}); err != nil {
		return lot, fmt.Errorf("balance: deposit lot %s: %w", lot.ID, err)
	}
	return lot, nil
}

// Lot reads a lot.
func (b *Book) Lot(ctx context.Context, id uuid.UUID) (gen.BillingCreditLot, error) {
	return b.q.GetCreditLot(ctx, gen.GetCreditLotParams{MerchantID: b.merchant, ID: id})
}

// GiveBack returns to the customer, as a new lot worth its units at face that
// never lapses, what a usage period posted beyond its price: a positive spend
// at the posting's source under its own source_id, apart from the posting's
// draws, which may draw the lot it makes. sourceID is the posting's own id,
// the lot's once-only key: a replay finds the lot already given.
func (b *Book) GiveBack(ctx context.Context, customer uuid.UUID, currency string, amount int64, coord Coord, sourceID string) (gen.BillingCreditLot, error) {
	coord.SourceID += "/given_back"
	if err := coord.Validate(); err != nil {
		return gen.BillingCreditLot{}, err
	}
	scale, err := b.UnitScale(ctx, currency)
	if err != nil {
		return gen.BillingCreditLot{}, err
	}
	if err := b.LockCustomer(ctx, customer); err != nil {
		return gen.BillingCreditLot{}, err
	}
	key := sourceID
	lot, err := b.q.GetCreditGrantBySourceID(ctx, gen.GetCreditGrantBySourceIDParams{MerchantID: b.merchant, CustomerID: customer, SourceID: key})
	if err == nil {
		return lot, nil
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return lot, err
	}
	lot, err = b.q.InsertCreditGrant(ctx, gen.InsertCreditGrantParams{
		MerchantID: b.merchant, CustomerID: customer, Unit: currency, UnitScale: int16(scale), Units: amount, // #nosec G115 -- a scale is at most 18
		FundingSource: string(Grant), Source: UsageReversal, SourceID: &key, Invoker: "openrails", StartsAt: b.now(),
	})
	if err != nil {
		return lot, fmt.Errorf("balance: record the usage given back: %w", err)
	}
	id := lot.ID
	if _, _, err := b.Post(ctx, Transaction{Customer: customer, Currency: currency, Type: Spend, Lot: &id, Amount: amount, Coord: coord}); err != nil {
		return lot, err
	}
	return lot, nil
}

// Line is an invoice line a spend of credit pays, priced in the lot's unit:
// its movements name its invoice.
type Line struct {
	Invoice     uuid.UUID
	InvoiceLine uuid.UUID
	Product     *uuid.UUID
}

// Spend consumes amount from the customer's live lots, soonest expiry first,
// locked in that order: one spend per lot drawn, each at the caller's key.
// Nothing is applied unless the lots cover amount; compose inside a
// transaction.
func (b *Book) Spend(ctx context.Context, customer uuid.UUID, currency string, amount int64, invoker, resource string, coord Coord) (bool, error) {
	return b.SpendInto(ctx, customer, currency, amount, invoker, resource, coord, nil)
}

// SpendInto is Spend paying an invoice line priced in the lot's unit; nil is
// usage.
func (b *Book) SpendInto(ctx context.Context, customer uuid.UUID, currency string, amount int64, invoker, resource string, coord Coord, into *Line) (applied bool, err error) {
	if amount <= 0 {
		return false, fmt.Errorf("balance: spend amount must be positive, got %d", amount)
	}
	if err := b.LockCustomer(ctx, customer); err != nil {
		return false, err
	}
	// A spend committed at this key replays, whatever lots it drew.
	if prior, err := b.atKey(ctx, customer, currency, Spend, coord); err != nil || len(prior) > 0 {
		return false, err
	}
	lots, err := b.q.LockSpendableCreditLots(ctx, gen.LockSpendableCreditLotsParams{
		MerchantID: b.merchant, CustomerID: customer, Currency: currency, AsOf: b.now(), LiveAt: b.liveAt,
	})
	if err != nil {
		return false, fmt.Errorf("balance: list lots: %w", err)
	}
	var total int64
	for _, lot := range lots {
		total += lot.Available
	}
	if total < amount {
		return false, fmt.Errorf("%w (need %d, have %d %s)", ErrInsufficientCredits, amount, total, currency)
	}
	var invoice *uuid.UUID
	if into != nil && into.Invoice != uuid.Nil {
		invoice = &into.Invoice
	}
	left := amount
	for _, lot := range lots {
		if left == 0 {
			break
		}
		take := min(lot.Available, left)
		if take <= 0 {
			continue
		}
		id, inv, res := lot.ID, invoker, resource
		_, lotApplied, err := b.Post(ctx, Transaction{Customer: customer, Currency: currency, Type: Spend, Lot: &id, Amount: -take,
			Coord: coord, Invoker: &inv, Resource: &res, Invoice: invoice})
		if err != nil {
			return applied, fmt.Errorf("balance: spend from lot %s: %w", lot.ID, err)
		}
		// One movement per lot: any that inserted moved money now; all
		// replaying means the spend was committed at this key.
		applied = applied || lotApplied
		left -= take
	}
	return applied, nil
}

// SettleRunningCharges posts the customer's usage before an instant and what
// its running charges accrued through it, before a lot is expired, revoked
// or refunded at it: the lot funds what accrued while it lived. An instant
// not before now posts all the usage, after expiring the lots that lapsed by
// now, each once what came before its lapse posted.
func (b *Book) SettleRunningCharges(ctx context.Context, customer uuid.UUID, currency string, through time.Time) (bool, error) {
	if !through.Before(b.now()) {
		if _, err := b.ExpireLapsedBy(ctx, customer, currency, b.now()); err != nil {
			return false, err
		}
	}
	return b.settleUsage(ctx, customer, currency, through, through)
}

// settleUsage posts the customer's usage that occurred before cut and its
// running charges through through (none when zero), drawing the lots live
// just before cut; a cut not before now posts all the usage. The usage
// poster bound to the transaction posts them in one receipt.
func (b *Book) settleUsage(ctx context.Context, customer uuid.UUID, currency string, cut, through time.Time) (bool, error) {
	if !cut.Before(b.now()) {
		cut = time.Time{}
	}
	if usage := db.UsageLedgerOf(b.q); usage != nil {
		return usage.PostUsage(ctx, b.q, b.merchant, customer, currency, cut, through, b.now(), "credit")
	}
	_, err := b.q.GetUsagePosting(ctx, gen.GetUsagePostingParams{MerchantID: b.merchant, CustomerID: customer, Currency: currency})
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return false, fmt.Errorf("balance: customer %s has usage or running charges to post first, and no usage ledger is bound", customer)
}

// ExpireLapsed lapses what is left on every lot past its expiry, one expire
// per lot, and returns the total. Idempotent: an expired lot has none left.
// It takes the customer's lock.
func (b *Book) ExpireLapsed(ctx context.Context, customer uuid.UUID, currency string) (int64, error) {
	return b.ExpireLapsedBy(ctx, customer, currency, b.now())
}

// ExpireLapsedBy is ExpireLapsed for the lots that lapsed by an instant. Each
// lot first funds the customer's usage and what its running charges accrued
// until it lapsed; then the usage since posts from the lots left.
func (b *Book) ExpireLapsedBy(ctx context.Context, customer uuid.UUID, currency string, by time.Time) (int64, error) {
	if err := b.LockCustomer(ctx, customer); err != nil {
		return 0, err
	}
	lapsed, err := b.q.ListLapsedCreditLots(ctx, gen.ListLapsedCreditLotsParams{MerchantID: b.merchant, CustomerID: customer, Currency: currency, AsOf: by})
	if err != nil {
		return 0, fmt.Errorf("balance: list lapsed lots: %w", err)
	}
	if len(lapsed) == 0 {
		return 0, nil
	}
	var expired int64
	for _, lot := range lapsed {
		if _, err := b.settleUsage(ctx, customer, currency, lot.ExpiresAt, lot.ExpiresAt); err != nil {
			return expired, fmt.Errorf("balance: settle running charges at lot %s: %w", lot.ID, err)
		}
		// What settled at an earlier lot's lapse may have drawn this one.
		current, err := b.Lot(ctx, lot.ID)
		if err != nil {
			return expired, fmt.Errorf("balance: reload lot %s: %w", lot.ID, err)
		}
		if current.UnitsRemaining <= 0 {
			continue
		}
		id := lot.ID
		if _, _, err := b.Post(ctx, Transaction{Customer: customer, Currency: currency, Type: Expire, Lot: &id, Amount: -current.UnitsRemaining,
			Coord: Coord{Operation: OpCreditExpire, Source: "credit_expiry", SourceID: lot.ID.String()}}); err != nil {
			return expired, fmt.Errorf("balance: expire lot %s: %w", lot.ID, err)
		}
		expired += current.UnitsRemaining
	}
	if _, err := b.settleUsage(ctx, customer, currency, time.Time{}, time.Time{}); err != nil {
		return expired, fmt.Errorf("balance: post usage after the expiries: %w", err)
	}
	return expired, nil
}

// AdjustDown withdraws up to amount from the customer's balance when a
// refund or chargeback settles (refund): the reversed purchase's own lot
// first, then every other live lot in spend order, never below zero. Credits
// are one balance, so a reversed purchase's shortfall comes out of lots
// bought otherwise. payment names the reversal. The caller owns the
// transaction and the reversal's receipt.
func (b *Book) AdjustDown(ctx context.Context, customer uuid.UUID, currency string, amount int64, preferred uuid.UUID, coord Coord, payment *uuid.UUID) ([]gen.BillingBalanceTransaction, error) {
	if amount <= 0 {
		return nil, nil
	}
	now := b.now()
	if _, err := b.SettleRunningCharges(ctx, customer, currency, now); err != nil {
		return nil, err
	}
	// A withdrawal committed at this key replays, whatever lots it drew.
	if prior, err := b.atKey(ctx, customer, currency, Refund, coord); err != nil || len(prior) > 0 {
		return prior, err
	}
	live, err := b.q.LockSpendableCreditLots(ctx, gen.LockSpendableCreditLotsParams{MerchantID: b.merchant, CustomerID: customer, Currency: currency, AsOf: now})
	if err != nil || len(live) == 0 {
		return nil, err
	}
	if i := slices.IndexFunc(live, func(row gen.LockSpendableCreditLotsRow) bool { return row.ID == preferred }); i > 0 {
		original := live[i]
		copy(live[1:i+1], live[:i])
		live[0] = original
	}
	var out []gen.BillingBalanceTransaction
	for _, lot := range live {
		take := min(amount, lot.Available)
		if take <= 0 {
			continue
		}
		id := lot.ID
		tx, _, err := b.Post(ctx, Transaction{Customer: customer, Currency: currency, Type: Refund, Lot: &id, Amount: -take, Coord: coord, Payment: payment})
		if err != nil {
			return nil, err
		}
		out = append(out, tx)
		amount -= take
		if amount == 0 {
			break
		}
	}
	return out, nil
}

// atKey lists the customer's movements of typ at coord, one per lot drawn.
func (b *Book) atKey(ctx context.Context, customer uuid.UUID, currency string, typ Type, coord Coord) ([]gen.BillingBalanceTransaction, error) {
	rows, err := b.q.ListBalanceTransactionsAtKey(ctx, gen.ListBalanceTransactionsAtKeyParams{MerchantID: b.merchant, CustomerID: customer, Currency: currency,
		Type: string(typ), Operation: string(coord.Operation), Source: coord.Source, SourceID: coord.SourceID})
	if err != nil {
		return nil, fmt.Errorf("balance: read movements at %s/%s/%s: %w", coord.Operation, coord.Source, coord.SourceID, err)
	}
	return rows, nil
}
