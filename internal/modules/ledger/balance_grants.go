package ledger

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

// FundingSource is where a grant's units came from.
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

// Paid reports whether grants of the source were bought.
func (f FundingSource) Paid() bool { return f == Purchase || f == Recurring }

// Valid reports whether f is a funding source.
func (f FundingSource) Valid() bool {
	switch f {
	case Purchase, Recurring, Grant, Promotion, Import:
		return true
	}
	return false
}

// UsageReversal is the source of a grant of usage given back: it is worth its
// units at face.
const UsageReversal = "usage_reversal"

// Issue is a new grant.
type Issue struct {
	Customer uuid.UUID
	Unit     string
	Units    int64
	Funding  FundingSource
	// PaidAmount and PaidCurrency are what was paid for the grant; both nil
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
		return fmt.Errorf("balance: a grant needs its customer, unit and positive units")
	case !in.Funding.Valid():
		return fmt.Errorf("balance: unknown funding source %q", in.Funding)
	case (in.PaidAmount == nil) != (in.PaidCurrency == nil):
		return fmt.Errorf("balance: a paid amount needs its currency")
	case in.PaidAmount != nil && *in.PaidAmount <= 0:
		return fmt.Errorf("balance: the paid amount must be positive")
	case in.Funding != Import && in.Funding.Paid() != (in.PaidAmount != nil):
		return fmt.Errorf("balance: a %s grant is paid only when it was bought", in.Funding)
	case in.Source == "" || in.Invoker == "":
		return fmt.Errorf("balance: a grant needs its source and invoker")
	}
	return nil
}

// UnitScale is the decimal scale a grant of code is written at: the registry's
// for a currency; for a merchant's own unit its grants' scale, or, for its
// first grant, its declaration in the merchant's file or Vault now, read past
// any replica's cache, under UnitsLock: a settings change that would remove
// or rescale it either commits first, and this reads its result, or sees the
// grant. A path that may make a unit's first grant calls it before it locks any
// customer, so the units lock always comes first.
func (b *Book) UnitScale(ctx context.Context, code string) (int, error) {
	if !unit.IsUnitCode(code) {
		u, ok := unit.Lookup(code)
		if !ok {
			return 0, fmt.Errorf("balance: unknown currency %s", code)
		}
		return u.Decimals, nil
	}
	scale, found, err := b.grantScale(ctx, code)
	if err != nil || found {
		return scale, err
	}
	if err := b.q.LockCatalogKey(ctx, UnitsLock(b.merchant)); err != nil {
		return 0, err
	}
	if scale, found, err := b.grantScale(ctx, code); err != nil || found {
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

func (b *Book) grantScale(ctx context.Context, code string) (int, bool, error) {
	scale, err := b.q.GetGrantUnitScale(ctx, gen.GetGrantUnitScaleParams{MerchantID: b.merchant, Unit: code})
	if errors.Is(err, pgx.ErrNoRows) {
		return 0, false, nil
	}
	return int(scale), err == nil, err
}

// Issue appends a grant with its deposit, under the customer's lock.
func (b *Book) Issue(ctx context.Context, in Issue) (gen.BillingWalletGrant, error) {
	if err := in.validate(); err != nil {
		return gen.BillingWalletGrant{}, err
	}
	scale, err := b.UnitScale(ctx, in.Unit)
	if err != nil {
		return gen.BillingWalletGrant{}, err
	}
	if err := b.LockCustomer(ctx, in.Customer); err != nil {
		return gen.BillingWalletGrant{}, err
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
	grant, err := b.q.InsertWalletGrant(ctx, gen.InsertWalletGrantParams{
		MerchantID: b.merchant, CustomerID: in.Customer, Unit: in.Unit, UnitScale: int16(scale), Units: in.Units, // #nosec G115 -- a scale is at most 18
		FundingSource: string(in.Funding), PaidAmount: in.PaidAmount, PaidCurrency: in.PaidCurrency,
		Source: in.Source, SourceID: sourceID, Invoker: in.Invoker, ProductID: in.Product, InvoiceLineID: in.InvoiceLine,
		PaymentID: in.Payment, Description: in.Description, StartsAt: starts, ExpiresAt: in.ExpiresAt,
	})
	if err != nil {
		return grant, fmt.Errorf("balance: record the grant: %w", err)
	}
	id := grant.ID
	if _, _, err := b.Post(ctx, Transaction{Customer: grant.CustomerID, Currency: grant.Unit, Type: Deposit, Grant: &id, Amount: grant.Units,
		Coord: Coord{Operation: OpDeposit, Source: "grant", SourceID: grant.ID.String()}, Invoker: &grant.Invoker}); err != nil {
		return grant, fmt.Errorf("balance: deposit grant %s: %w", grant.ID, err)
	}
	return grant, nil
}

// Grant reads a grant.
func (b *Book) Grant(ctx context.Context, id uuid.UUID) (gen.BillingWalletGrant, error) {
	return b.q.GetWalletGrantByID(ctx, gen.GetWalletGrantByIDParams{MerchantID: b.merchant, ID: id})
}

// GiveBack returns to the customer, as a new grant worth its units at face that
// never lapses, what a usage period posted beyond its price: a positive spend
// at the posting's source under its own source_id, apart from the posting's
// draws, which may draw the grant it makes. sourceID is the posting's own id,
// the grant's once-only key: a replay finds the grant already given.
func (b *Book) GiveBack(ctx context.Context, customer uuid.UUID, currency string, amount int64, coord Coord, sourceID string, invoice *uuid.UUID) (gen.BillingWalletGrant, error) {
	coord.SourceID += "/given_back"
	if err := coord.Validate(); err != nil {
		return gen.BillingWalletGrant{}, err
	}
	scale, err := b.UnitScale(ctx, currency)
	if err != nil {
		return gen.BillingWalletGrant{}, err
	}
	if err := b.LockCustomer(ctx, customer); err != nil {
		return gen.BillingWalletGrant{}, err
	}
	key := sourceID
	grant, err := b.q.GetWalletGrantBySourceID(ctx, gen.GetWalletGrantBySourceIDParams{MerchantID: b.merchant, CustomerID: customer, SourceID: key})
	if err == nil {
		return grant, nil
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return grant, err
	}
	grant, err = b.q.InsertWalletGrant(ctx, gen.InsertWalletGrantParams{
		MerchantID: b.merchant, CustomerID: customer, Unit: currency, UnitScale: int16(scale), Units: amount, // #nosec G115 -- a scale is at most 18
		FundingSource: string(Grant), Source: UsageReversal, SourceID: &key, Invoker: "openrails", StartsAt: b.now(),
	})
	if err != nil {
		return grant, fmt.Errorf("balance: record the usage given back: %w", err)
	}
	id := grant.ID
	if _, _, err := b.Post(ctx, Transaction{Customer: customer, Currency: currency, Type: Spend, Grant: &id, Amount: amount, Coord: coord, Invoice: invoice}); err != nil {
		return grant, err
	}
	return grant, nil
}

// Line is an invoice line a spend of credit pays, priced in the grant's unit:
// its movements name its invoice.
type SpendLine struct {
	Invoice     uuid.UUID
	InvoiceLine uuid.UUID
	Product     *uuid.UUID
}

// Spend consumes amount from the customer's live grants, soonest expiry first,
// locked in that order: one spend per grant drawn, each at the caller's key.
// Nothing is applied unless the grants cover amount; compose inside a
// transaction.
func (b *Book) Spend(ctx context.Context, customer uuid.UUID, currency string, amount int64, invoker, resource string, coord Coord) (bool, error) {
	return b.SpendInto(ctx, customer, currency, amount, invoker, resource, coord, nil)
}

// SpendInto is Spend paying an invoice line priced in the grant's unit; nil is
// usage.
func (b *Book) SpendInto(ctx context.Context, customer uuid.UUID, currency string, amount int64, invoker, resource string, coord Coord, into *SpendLine) (applied bool, err error) {
	if amount <= 0 {
		return false, fmt.Errorf("balance: spend amount must be positive, got %d", amount)
	}
	if err := b.LockCustomer(ctx, customer); err != nil {
		return false, err
	}
	// A spend committed at this key replays, whatever grants it drew.
	if prior, err := b.atKey(ctx, customer, currency, Spend, coord); err != nil || len(prior) > 0 {
		return false, err
	}
	grants, err := b.q.LockSpendableWalletGrants(ctx, gen.LockSpendableWalletGrantsParams{
		MerchantID: b.merchant, CustomerID: customer, Currency: currency, AsOf: b.now(), LiveAt: b.liveAt,
	})
	if err != nil {
		return false, fmt.Errorf("balance: list grants: %w", err)
	}
	var total int64
	for _, grant := range grants {
		total += grant.Available
	}
	if total < amount {
		return false, fmt.Errorf("%w (need %d, have %d %s)", ErrInsufficientCredits, amount, total, currency)
	}
	var invoice *uuid.UUID
	if into != nil && into.Invoice != uuid.Nil {
		invoice = &into.Invoice
	}
	left := amount
	for _, grant := range grants {
		if left == 0 {
			break
		}
		take := min(grant.Available, left)
		if take <= 0 {
			continue
		}
		id, inv, res := grant.ID, invoker, resource
		_, grantApplied, err := b.Post(ctx, Transaction{Customer: customer, Currency: currency, Type: Spend, Grant: &id, Amount: -take,
			Coord: coord, Invoker: &inv, Resource: &res, Invoice: invoice})
		if err != nil {
			return applied, fmt.Errorf("balance: spend from grant %s: %w", grant.ID, err)
		}
		// One movement per grant: any that inserted moved money now; all
		// replaying means the spend was committed at this key.
		applied = applied || grantApplied
		left -= take
	}
	return applied, nil
}

// SettleRunningCharges posts the customer's usage before an instant and what
// its running charges accrued through it, before a grant is expired, revoked
// or refunded at it: the grant funds what accrued while it lived. An instant
// not before now posts all the usage, after expiring the grants that lapsed by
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
// running charges through through (none when zero), drawing the grants live
// just before cut; a cut not before now posts all the usage. The usage
// poster bound to the transaction posts them into the period's usage invoice.
func (b *Book) settleUsage(ctx context.Context, customer uuid.UUID, currency string, cut, through time.Time) (bool, error) {
	if !cut.Before(b.now()) {
		cut = time.Time{}
	}
	if usage := db.UsageLedgerOf(b.q); usage != nil {
		return usage.PostUsage(ctx, b.q, b.merchant, customer, currency, cut, through, b.now(), false)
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

// ExpireLapsed lapses what is left on every grant past its expiry, one expire
// per grant, and returns the total. Idempotent: an expired grant has none left.
// It takes the customer's lock.
func (b *Book) ExpireLapsed(ctx context.Context, customer uuid.UUID, currency string) (int64, error) {
	return b.ExpireLapsedBy(ctx, customer, currency, b.now())
}

// ExpireLapsedBy is ExpireLapsed for the grants that lapsed by an instant. Each
// grant first funds the customer's usage and what its running charges accrued
// until it lapsed; the usage since waits for its period's end.
func (b *Book) ExpireLapsedBy(ctx context.Context, customer uuid.UUID, currency string, by time.Time) (int64, error) {
	if err := b.LockCustomer(ctx, customer); err != nil {
		return 0, err
	}
	lapsed, err := b.q.ListLapsedWalletGrants(ctx, gen.ListLapsedWalletGrantsParams{MerchantID: b.merchant, CustomerID: customer, Currency: currency, AsOf: by})
	if err != nil {
		return 0, fmt.Errorf("balance: list lapsed grants: %w", err)
	}
	if len(lapsed) == 0 {
		return 0, nil
	}
	var expired int64
	for _, grant := range lapsed {
		if _, err := b.settleUsage(ctx, customer, currency, grant.ExpiresAt, grant.ExpiresAt); err != nil {
			return expired, fmt.Errorf("balance: settle running charges at grant %s: %w", grant.ID, err)
		}
		// What settled at an earlier grant's lapse may have drawn this one.
		current, err := b.Grant(ctx, grant.ID)
		if err != nil {
			return expired, fmt.Errorf("balance: reload grant %s: %w", grant.ID, err)
		}
		if current.UnitsRemaining <= 0 {
			continue
		}
		id := grant.ID
		if _, _, err := b.Post(ctx, Transaction{Customer: customer, Currency: currency, Type: Expire, Grant: &id, Amount: -current.UnitsRemaining,
			Coord: Coord{Operation: OpCreditExpire, Source: "credit_expiry", SourceID: grant.ID.String()}}); err != nil {
			return expired, fmt.Errorf("balance: expire grant %s: %w", grant.ID, err)
		}
		expired += current.UnitsRemaining
	}
	return expired, nil
}

// AdjustDown withdraws up to amount from the customer's balance when a
// refund or chargeback settles (refund): the reversed purchase's own grant
// first, then every other live grant in spend order, never below zero. Credits
// are one balance, so a reversed purchase's shortfall comes out of grants
// bought otherwise. payment names the reversal. The caller owns the
// transaction and the reversal's receipt.
func (b *Book) AdjustDown(ctx context.Context, customer uuid.UUID, currency string, amount int64, preferred uuid.UUID, coord Coord, payment *uuid.UUID) ([]gen.BillingWalletTransaction, error) {
	if amount <= 0 {
		return nil, nil
	}
	now := b.now()
	if _, err := b.SettleRunningCharges(ctx, customer, currency, now); err != nil {
		return nil, err
	}
	// A withdrawal committed at this key replays, whatever grants it drew.
	if prior, err := b.atKey(ctx, customer, currency, Refund, coord); err != nil || len(prior) > 0 {
		return prior, err
	}
	live, err := b.q.LockSpendableWalletGrants(ctx, gen.LockSpendableWalletGrantsParams{MerchantID: b.merchant, CustomerID: customer, Currency: currency, AsOf: now})
	if err != nil || len(live) == 0 {
		return nil, err
	}
	if i := slices.IndexFunc(live, func(row gen.LockSpendableWalletGrantsRow) bool { return row.ID == preferred }); i > 0 {
		original := live[i]
		copy(live[1:i+1], live[:i])
		live[0] = original
	}
	var out []gen.BillingWalletTransaction
	for _, grant := range live {
		take := min(amount, grant.Available)
		if take <= 0 {
			continue
		}
		id := grant.ID
		tx, _, err := b.Post(ctx, Transaction{Customer: customer, Currency: currency, Type: Refund, Grant: &id, Amount: -take, Coord: coord, Payment: payment})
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

// atKey lists the customer's movements of typ at coord, one per grant drawn.
func (b *Book) atKey(ctx context.Context, customer uuid.UUID, currency string, typ Type, coord Coord) ([]gen.BillingWalletTransaction, error) {
	rows, err := b.q.ListWalletTransactionsAtKey(ctx, gen.ListWalletTransactionsAtKeyParams{MerchantID: b.merchant, CustomerID: customer, Currency: currency,
		Type: string(typ), Operation: string(coord.Operation), Source: coord.Source, SourceID: coord.SourceID})
	if err != nil {
		return nil, fmt.Errorf("balance: read movements at %s/%s/%s: %w", coord.Operation, coord.Source, coord.SourceID, err)
	}
	return rows, nil
}
