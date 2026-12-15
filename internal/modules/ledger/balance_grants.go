package ledger

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/catalog"
	unit "github.com/open-rails/openrails/internal/currency"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/hostevents"
)

// FundingSource is where a grant's amount came from.
type FundingSource string

const (
	// Purchase was paid by a one-off invoice line.
	Purchase FundingSource = "purchase"
	// Recurring was paid by a cycle of a recurring price.
	Recurring FundingSource = "recurring"
	// Grant and Promotion were given by the merchant.
	Grant     FundingSource = "grant"
	Promotion FundingSource = "promotion"
	// Import came from another system and may declare what was paid.
	Import FundingSource = "import"
)

// Paid reports whether grants of the source were paid for.
func (f FundingSource) Paid() bool { return f == Purchase || f == Recurring }

// Valid reports whether f is a funding source.
func (f FundingSource) Valid() bool {
	switch f {
	case Purchase, Recurring, Grant, Promotion, Import:
		return true
	}
	return false
}

// UsageReversal is the source of a grant of usage given back: in a currency
// it is worth what the grant its credit first came from was (its source_id
// names it), at face when no draw explains it.
const UsageReversal = "usage_reversal"

// The default priorities: a free grant is spent before a paid one.
const (
	FreePriority = 1
	PaidPriority = 2
	// MaxPriority is the last a grant may take.
	MaxPriority = 255
)

// Issue is a new grant.
type Issue struct {
	Customer uuid.UUID
	Currency string
	// Amount is the face value in Currency.
	Amount  int64
	Funding FundingSource
	// Priority orders spending, lowest first; nil is FreePriority for a free
	// grant, PaidPriority for a paid one.
	Priority *int
	// PaidAmount and PaidCurrency are what was paid for the grant; 0 and nil
	// for a free one.
	PaidAmount   int64
	PaidCurrency *string
	// Source and SourceID are the funding's label and once-only key ("" for
	// none); Invoker is who funded it.
	Source, SourceID, Invoker     string
	Product, InvoiceLine, Payment *uuid.UUID
	Description                   *string
	// EffectiveAt zero is now; ExpiresAt nil never lapses.
	EffectiveAt time.Time
	ExpiresAt   *time.Time
}

// priority is the grant's spending priority.
func (in Issue) priority() int {
	switch {
	case in.Priority != nil:
		return *in.Priority
	case in.PaidAmount > 0:
		return PaidPriority
	}
	return FreePriority
}

func (in Issue) validate() error {
	_, registered := unit.Lookup(in.Currency)
	switch {
	case in.Customer == uuid.Nil || in.Amount <= 0 || in.Currency == "":
		return fmt.Errorf("balance: a grant needs its customer, currency and positive amount")
	case !registered && !unit.IsUnitCode(in.Currency):
		return fmt.Errorf("balance: %q is neither a registered currency nor a merchant unit", in.Currency)
	case !in.Funding.Valid():
		return fmt.Errorf("balance: unknown funding source %q", in.Funding)
	case in.PaidAmount < 0:
		return fmt.Errorf("balance: the paid amount is never negative")
	case (in.PaidAmount > 0) != (in.PaidCurrency != nil):
		return fmt.Errorf("balance: a paid amount needs its currency, and a free grant has none")
	case in.Priority != nil && (*in.Priority < 0 || *in.Priority > MaxPriority):
		return fmt.Errorf("balance: a priority is 0 to %d", MaxPriority)
	case in.Funding != Import && in.Funding.Paid() != (in.PaidAmount > 0):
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
	return b.declaredScale(ctx, code)
}

// UnitScaleOf is the decimal scale code is counted at, read without the units
// lock: the registry's for a currency, else the merchant's unit's grants'
// scale once it has one, else the merchant's declaration. A quote reads it;
// the grant it promises takes the lock when it is issued.
func UnitScaleOf(ctx context.Context, q *gen.Queries, merchant uuid.UUID, code string) (int, error) {
	if !unit.IsUnitCode(code) {
		u, ok := unit.Lookup(code)
		if !ok {
			return 0, fmt.Errorf("balance: unknown currency %s", code)
		}
		return u.Decimals, nil
	}
	b := NewBook(q, merchant, nil)
	if scale, found, err := b.grantScale(ctx, code); err != nil || found {
		return scale, err
	}
	return b.declaredScale(ctx, code)
}

// declaredScale is the scale the merchant's configuration declares for code.
func (b *Book) declaredScale(ctx context.Context, code string) (int, error) {
	config := db.MerchantConfigOf(b.q)
	if config == nil {
		return 0, fmt.Errorf("%w: %s (no merchant configuration is bound)", ErrUndeclaredUnit, code)
	}
	declared, err := config.StoredCurrencies(ctx, billing.MerchantID(b.merchant))
	if err != nil {
		return 0, fmt.Errorf("balance: read the merchant's units: %w", err)
	}
	i := slices.IndexFunc(declared, func(u billing.PricingUnit) bool { return strings.EqualFold(string(u.Code), code) })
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

// Issue appends a grant with its deposit, under the customer's lock. A
// grant in a unit effective now first settles what it can of the wallet's
// overdraft.
func (b *Book) Issue(ctx context.Context, in Issue) (gen.BillingCreditGrant, error) {
	if err := in.validate(); err != nil {
		return gen.BillingCreditGrant{}, err
	}
	scale, err := b.UnitScale(ctx, in.Currency)
	if err != nil {
		return gen.BillingCreditGrant{}, err
	}
	if err := b.LockCustomer(ctx, in.Customer); err != nil {
		return gen.BillingCreditGrant{}, err
	}
	effective := in.EffectiveAt
	if effective.IsZero() {
		effective = b.now()
	}
	var sourceID *string
	if in.SourceID != "" {
		sourceID = &in.SourceID
	}
	if in.Description != nil && *in.Description == "" {
		in.Description = nil
	}
	grant, err := b.q.InsertWalletGrant(ctx, gen.InsertWalletGrantParams{
		MerchantID: b.merchant, CustomerID: in.Customer, Currency: in.Currency, UnitScale: int16(scale), Amount: in.Amount, // #nosec G115 -- a scale is at most 18
		Priority: int16(in.priority()), FundingSource: string(in.Funding), PaidAmount: in.PaidAmount, PaidCurrency: in.PaidCurrency, // #nosec G115 -- validated 0 to 255
		Source: in.Source, SourceID: sourceID, Invoker: in.Invoker, ProductID: in.Product, InvoiceLineID: in.InvoiceLine,
		PaymentID: in.Payment, Description: in.Description, EffectiveAt: effective, ExpiresAt: in.ExpiresAt,
	})
	if err != nil {
		return grant, fmt.Errorf("balance: record the grant: %w", err)
	}
	if _, _, err := b.Post(ctx, Transaction{Customer: grant.CustomerID, Currency: grant.Currency, Type: Deposit, Grant: grant.ID, Amount: grant.Amount,
		Coord: Coord{Operation: OpDeposit, Source: "grant", SourceID: grant.ID.String()}, Invoker: &grant.Invoker}); err != nil {
		return grant, fmt.Errorf("balance: deposit grant %s: %w", grant.ID, err)
	}
	if err := b.recordCreditGrantEvent(ctx, billing.HostEventCreditGrantCreated, grant, grant.Amount, b.now(), "credit_grant.created:"+grant.ID.String()); err != nil {
		return grant, err
	}
	// It pays first for usage the unit's earlier grants could not, revenue
	// as it is spent.
	if unit.IsUnitCode(grant.Currency) && !effective.After(b.now()) {
		settled, err := b.SettleOverdraft(ctx, grant.CustomerID, grant.Currency, grant.ID.String())
		if err != nil {
			return grant, err
		}
		if settled > 0 {
			if grant, err = b.Grant(ctx, grant.ID); err != nil {
				return grant, fmt.Errorf("balance: reload grant %s: %w", grant.ID, err)
			}
		}
	}
	return grant, nil
}

// SettleOverdraft pays what a unit's usage overdrew from the customer's
// grants live now, in spending order: one overdraft_settle spend per grant
// drawn, at sourceID (the new grant, or the posting that overdrew). An
// overdraft never stands beside live credit, which admission would hold back
// until it lapsed. It answers what it settled.
func (b *Book) SettleOverdraft(ctx context.Context, customer uuid.UUID, currency, sourceID string) (int64, error) {
	if !unit.IsUnitCode(currency) {
		return 0, nil
	}
	if err := b.LockCustomer(ctx, customer); err != nil {
		return 0, err
	}
	w, err := b.q.GetWallet(ctx, gen.GetWalletParams{MerchantID: b.merchant, CustomerID: customer, Currency: currency})
	if errors.Is(err, pgx.ErrNoRows) {
		return 0, nil
	}
	if err != nil {
		return 0, fmt.Errorf("balance: read the overdraft: %w", err)
	}
	if w.Overdraft == 0 {
		return 0, nil
	}
	grants, err := b.q.LockSpendableWalletGrants(ctx, gen.LockSpendableWalletGrantsParams{MerchantID: b.merchant, CustomerID: customer, Currency: currency, AsOf: b.now()})
	if err != nil {
		return 0, fmt.Errorf("balance: list grants: %w", err)
	}
	left := w.Overdraft
	for _, g := range grants {
		take := min(g.Available, left)
		if take <= 0 {
			continue
		}
		if _, _, err := b.Post(ctx, Transaction{Customer: customer, Currency: currency, Type: Spend, Grant: g.ID, Amount: -take,
			Coord: Coord{Operation: OpOverdraftSettle, Source: "overdraft", SourceID: sourceID}}); err != nil {
			return 0, fmt.Errorf("balance: settle the overdraft from grant %s: %w", g.ID, err)
		}
		if left -= take; left == 0 {
			break
		}
	}
	settled := w.Overdraft - left
	if settled == 0 {
		return 0, nil
	}
	if _, err := b.q.ReduceWalletOverdraft(ctx, gen.ReduceWalletOverdraftParams{MerchantID: b.merchant, CustomerID: customer, Currency: currency, Amount: settled}); err != nil {
		return 0, fmt.Errorf("balance: settle the overdraft: %w", err)
	}
	return settled, nil
}

// Grant reads a grant.
func (b *Book) Grant(ctx context.Context, id uuid.UUID) (gen.BillingCreditGrant, error) {
	return b.q.GetWalletGrantByID(ctx, gen.GetWalletGrantByIDParams{MerchantID: b.merchant, ID: id})
}

const DuplicateRefundReturnSource = "duplicate_refund_return"
const DuplicateRefundReturnKeyPrefix = "dupr-return:"

// RestoreDuplicateRefund issues a failed refund slice on the terms of the original free grant.
func (b *Book) RestoreDuplicateRefund(ctx context.Context, from gen.BillingCreditGrant, amount int64, sourceID string) error {
	priority := int(from.Priority)
	_, err := b.Issue(ctx, Issue{
		Customer: from.CustomerID, Currency: from.Currency, Amount: amount,
		Funding: FundingSource(from.FundingSource), Priority: &priority,
		Source: DuplicateRefundReturnSource, SourceID: sourceID, Invoker: "openrails",
		Description: from.Description, ExpiresAt: from.ExpiresAt,
	})
	return err
}

// GiveBack returns to the customer, as a new grant lapsing at expiresAt
// (nil: never), credit a price fall gives back: a positive spend at the
// posting's source under the grant's own source_id, apart from the posting's
// draws. sourceID is the grant's once-only key: the posting's id, the grant
// the credit came from and the grant it first came from, after colons
// (usage given back of usage given back names its origin), or the posting's
// id alone for what no draw explains. A replay finds the grant already given.
func (b *Book) GiveBack(ctx context.Context, customer uuid.UUID, currency string, amount int64, coord Coord, sourceID string, expiresAt *time.Time,
	invoice *uuid.UUID) (gen.BillingCreditGrant, error) {
	return b.giveBack(ctx, customer, currency, amount, coord, sourceID, b.now(), expiresAt, false, invoice, nil)
}

// GiveBackLapsed records credit a fall takes of a grant that has lapsed: a
// grant of usage given back over the lapsed grant's own window, given and
// expired at once, so no later fall takes the same credit again and its
// money is breakage as the lapsed grant's was.
func (b *Book) GiveBackLapsed(ctx context.Context, customer uuid.UUID, currency string, amount int64, coord Coord, sourceID string, effective, expired time.Time,
	invoice *uuid.UUID) (gen.BillingCreditGrant, error) {
	return b.giveBack(ctx, customer, currency, amount, coord, sourceID, effective, &expired, true, invoice, nil)
}

// Draw names the spends that drew credit into something that may give it
// back: those at Coord or, with Invoice set, those at Coord's operation and
// source naming Invoice.
type Draw struct {
	Coord   Coord
	Invoice uuid.UUID
}

// GiveBackDrawn returns amount from the end of the credit still held from
// draw. Earlier returns took from its end, leaving the first held in spending
// order. Each part lapses with the grant it came from. Compose inside a
// transaction.
func (b *Book) GiveBackDrawn(ctx context.Context, customer uuid.UUID, currency string, draw Draw, held, amount int64, coord Coord, invoice *uuid.UUID) error {
	if amount <= 0 {
		return nil
	}
	if amount > held {
		return fmt.Errorf("balance: cannot give back %d of %d held", amount, held)
	}
	var spends []gen.BillingCreditTransaction
	var err error
	if draw.Invoice == uuid.Nil {
		spends, err = b.atKey(ctx, customer, currency, Spend, draw.Coord)
	} else {
		spends, err = b.q.ListInvoiceWalletDraws(ctx, gen.ListInvoiceWalletDrawsParams{MerchantID: b.merchant, CustomerID: customer, Currency: currency,
			InvoiceID: draw.Invoice, Operation: string(draw.Coord.Operation), Source: draw.Coord.Source})
	}
	if err != nil {
		return fmt.Errorf("balance: read spends to give back: %w", err)
	}

	start := held - amount
	parts := make(map[uuid.UUID]int64)
	var grants []uuid.UUID
	var drawn int64
	for _, spend := range spends {
		end := drawn + min(-spend.Amount, held-drawn)
		if part := end - max(start, drawn); part > 0 {
			if parts[spend.GrantID] == 0 {
				grants = append(grants, spend.GrantID)
			}
			parts[spend.GrantID] += part
		}
		drawn = end
		if drawn == held {
			break
		}
	}
	if drawn < held {
		return fmt.Errorf("balance: %d held exceeds the %d drawn", held, drawn)
	}

	for _, id := range grants {
		grant, err := b.Grant(ctx, id)
		if err != nil {
			return fmt.Errorf("balance: read drawn grant %s: %w", id, err)
		}
		grantID := grant.ID.String()
		origin := grantID
		if grant.Source == UsageReversal && grant.SourceID != nil {
			if i := strings.LastIndexByte(*grant.SourceID, ':'); i >= 0 && i+1 < len(*grant.SourceID) {
				origin = (*grant.SourceID)[i+1:]
			}
		}
		// Revenue reads the origin after the second colon.
		key := coord.SourceID + "/" + grantID + ":" + origin
		effective := b.now()
		lapsed := grant.ExpiresAt != nil && !grant.ExpiresAt.After(effective)
		if lapsed {
			effective = grant.EffectiveAt
		}
		_, err = b.giveBack(ctx, customer, currency, parts[id], coord, key, effective, grant.ExpiresAt, lapsed, invoice, &grant)
		if err != nil {
			return err
		}
	}
	return nil
}

func (b *Book) giveBack(ctx context.Context, customer uuid.UUID, currency string, amount int64, coord Coord, sourceID string, effective time.Time, expiresAt *time.Time,
	lapsed bool, invoice *uuid.UUID, from *gen.BillingCreditGrant) (gen.BillingCreditGrant, error) {
	coord.SourceID = sourceID + "/given_back"
	if err := coord.Validate(); err != nil {
		return gen.BillingCreditGrant{}, err
	}
	scale, err := b.UnitScale(ctx, currency)
	if err != nil {
		return gen.BillingCreditGrant{}, err
	}
	if err := b.LockCustomer(ctx, customer); err != nil {
		return gen.BillingCreditGrant{}, err
	}
	key := sourceID
	grant, err := b.q.GetWalletGrantBySourceID(ctx, gen.GetWalletGrantBySourceIDParams{MerchantID: b.merchant, CustomerID: customer, SourceID: key})
	if err == nil {
		return grant, nil
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return grant, err
	}
	in := gen.InsertWalletGrantParams{
		MerchantID: b.merchant, CustomerID: customer, Currency: currency, UnitScale: int16(scale), Amount: amount, // #nosec G115 -- a scale is at most 18
		Priority: FreePriority, FundingSource: string(Grant), Source: UsageReversal, SourceID: &key, Invoker: "openrails", EffectiveAt: effective, ExpiresAt: expiresAt,
	}
	movement := Spend
	if from != nil {
		movement = Deposit
		in.Priority, in.FundingSource = from.Priority, from.FundingSource
		in.ProductID, in.Description = from.ProductID, from.Description
		if from.PaidAmount > 0 {
			in.PaidAmount = MulDiv(from.PaidAmount, amount, from.Amount)
			if FundingSource(from.FundingSource).Paid() {
				// A fractional unit of paid basis still belongs to a paid grant.
				// The report values this slice from its original grant.
				in.PaidAmount = max(in.PaidAmount, 1)
			}
			if in.PaidAmount > 0 {
				in.PaidCurrency = from.PaidCurrency
			}
		}
	}
	grant, err = b.q.InsertWalletGrant(ctx, in)
	if err != nil {
		return grant, fmt.Errorf("balance: record the usage given back: %w", err)
	}
	if _, _, err := b.Post(ctx, Transaction{Customer: customer, Currency: currency, Type: movement, Grant: grant.ID, Amount: amount, Coord: coord, Invoice: invoice}); err != nil {
		return grant, err
	}
	if err := b.recordCreditGrantEvent(ctx, billing.HostEventCreditGrantCreated, grant, amount, b.now(), "credit_grant.created:"+grant.ID.String()); err != nil {
		return grant, err
	}
	if lapsed {
		if _, applied, err := b.Post(ctx, Transaction{Customer: customer, Currency: currency, Type: Expire, Grant: grant.ID, Amount: -amount,
			Coord: Coord{Operation: OpCreditExpire, Source: "credit_expiry", SourceID: grant.ID.String()}}); err != nil {
			return grant, fmt.Errorf("balance: expire grant %s: %w", grant.ID, err)
		} else if applied {
			if err := b.recordCreditGrantEvent(ctx, billing.HostEventCreditGrantExpired, grant, amount, b.now(), "credit_grant.expired:"+grant.ID.String()); err != nil {
				return grant, err
			}
		}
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

// Spend consumes amount from the customer's live grants in spending order
// (priority, then the soonest expiry, none last, then the oldest), locked in
// that order: one spend per grant drawn, each at the caller's key. It is the
// one spending path; every read that projects spending uses the same order.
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
	spendable := grants
	if b.excludeRecurring {
		spendable = grants[:0]
		for _, grant := range grants {
			if grant.FundingSource == string(Recurring) || grant.Source == "allowance" {
				continue
			}
			spendable = append(spendable, grant)
		}
	}
	for _, grant := range spendable {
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
	for _, grant := range spendable {
		if left == 0 {
			break
		}
		take := min(grant.Available, left)
		if take <= 0 {
			continue
		}
		id, inv, res := grant.ID, invoker, resource
		_, grantApplied, err := b.Post(ctx, Transaction{Customer: customer, Currency: currency, Type: Spend, Grant: id, Amount: -take,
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
		if _, idle, err := b.issueAndExpire(ctx, customer, currency, b.now()); err != nil || idle {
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
// until it lapsed; the usage since waits for its period's end. A credit
// allowance's grant lapses AllowanceFoldDelay after its window ends, so usage
// admitted in the window and synced late still draws it. The credit
// allowances in currency first issue the windows the customer's usage was
// stamped in (IssueCredit), so each window's usage posts against its grant.
func (b *Book) ExpireLapsedBy(ctx context.Context, customer uuid.UUID, currency string, by time.Time) (int64, error) {
	expired, _, err := b.issueAndExpire(ctx, customer, currency, by)
	return expired, err
}

// issueAndExpire is ExpireLapsedBy, reporting an account the issuer found
// idle: its lapsed grants expire with nothing posted, and the transaction
// posts none of its usage.
func (b *Book) issueAndExpire(ctx context.Context, customer uuid.UUID, currency string, by time.Time) (expired int64, idle bool, err error) {
	if idle, err = b.issueCredit(ctx, customer, currency, false); err != nil {
		return 0, false, err
	}
	expired, err = b.expireLapsedBy(ctx, customer, currency, by, !idle)
	return expired, idle, err
}

// IssueCredit issues what the customer's credit allowances in currency owe it
// now (Service.IssueAllowanceCredit through the usage ledger bound to the
// transaction): the windows its usage was stamped in, and with current the
// window now falls in, as the customer's own read or a spend does.
func (b *Book) IssueCredit(ctx context.Context, customer uuid.UUID, currency string, current bool) error {
	_, err := b.issueCredit(ctx, customer, currency, current)
	return err
}

func (b *Book) issueCredit(ctx context.Context, customer uuid.UUID, currency string, current bool) (idle bool, err error) {
	l := db.UsageLedgerOf(b.q)
	if l == nil {
		return false, nil
	}
	return l.IssueAllowanceCredit(ctx, b.q, b.merchant, customer, currency, b.now(), current)
}

// settleBefore posts the customer's usage before at: each grant that lapsed
// by then once what came before its lapse posted, then the rest. Without
// post (an idle account) the lapsed grants expire with nothing posted.
func (b *Book) settleBefore(ctx context.Context, customer uuid.UUID, currency string, at time.Time, post bool) error {
	if _, err := b.expireLapsedBy(ctx, customer, currency, at, post); err != nil {
		return err
	}
	if !post || !at.Before(b.now()) {
		return nil
	}
	_, err := b.settleUsage(ctx, customer, currency, at, at)
	return err
}

// expireLapsedBy is ExpireLapsedBy without issuing credit: a credit
// allowance's grant that expired by by lapses once AllowanceFoldDelay has
// passed since. Without post nothing posts first.
func (b *Book) expireLapsedBy(ctx context.Context, customer uuid.UUID, currency string, by time.Time, post bool) (int64, error) {
	if err := b.LockCustomer(ctx, customer); err != nil {
		return 0, err
	}
	lapsed, err := b.q.ListLapsedWalletGrants(ctx, gen.ListLapsedWalletGrantsParams{MerchantID: b.merchant, CustomerID: customer, Currency: currency, AsOf: by,
		AllowanceAsOf: earlier(by, b.now().Add(-AllowanceFoldDelay))})
	if err != nil {
		return 0, fmt.Errorf("balance: list lapsed grants: %w", err)
	}
	if len(lapsed) == 0 {
		return 0, nil
	}
	var expired int64
	for _, grant := range lapsed {
		if post {
			if _, err := b.settleUsage(ctx, customer, currency, grant.ExpiresAt, grant.ExpiresAt); err != nil {
				return expired, fmt.Errorf("balance: settle running charges at grant %s: %w", grant.ID, err)
			}
		}
		// What settled at an earlier grant's lapse may have drawn this one.
		current, err := b.Grant(ctx, grant.ID)
		if err != nil {
			return expired, fmt.Errorf("balance: reload grant %s: %w", grant.ID, err)
		}
		if current.Remaining <= 0 {
			continue
		}
		if err := b.expireGrant(ctx, current); err != nil {
			return expired, err
		}
		expired += current.Remaining
	}
	return expired, nil
}

func (b *Book) expireGrant(ctx context.Context, grant gen.BillingCreditGrant) error {
	_, applied, err := b.Post(ctx, Transaction{Customer: grant.CustomerID, Currency: grant.Currency, Type: Expire, Grant: grant.ID, Amount: -grant.Remaining,
		Coord: Coord{Operation: OpCreditExpire, Source: "credit_expiry", SourceID: grant.ID.String()}})
	if err != nil {
		return fmt.Errorf("balance: expire grant %s: %w", grant.ID, err)
	}
	if applied {
		return b.recordCreditGrantEvent(ctx, billing.HostEventCreditGrantExpired, grant, grant.Remaining, b.now(), "credit_grant.expired:"+grant.ID.String())
	}
	return nil
}

// RefundGrant withdraws up to amount from a grant when a refund or chargeback
// of the purchase that bought it settles, after the usage before now posts:
// never more than the grant still holds. What was spent stays spent; no other
// grant is drawn and nothing is owed. payment names the reversal. A replay at
// coord withdraws nothing more (Post). The caller owns the transaction and
// the reversal's receipt.
func (b *Book) RefundGrant(ctx context.Context, id uuid.UUID, amount int64, coord Coord, payment *uuid.UUID) error {
	if amount <= 0 {
		return nil
	}
	grant, err := b.Grant(ctx, id)
	if err != nil {
		return fmt.Errorf("balance: read grant %s: %w", id, err)
	}
	if err := b.LockCustomer(ctx, grant.CustomerID); err != nil {
		return err
	}
	if _, err := b.SettleRunningCharges(ctx, grant.CustomerID, grant.Currency, b.now()); err != nil {
		return err
	}
	// The posting may have drawn or lapsed it.
	if grant, err = b.Grant(ctx, id); err != nil {
		return fmt.Errorf("balance: reload grant %s: %w", id, err)
	}
	take := min(amount, grant.Remaining)
	if take <= 0 {
		return nil
	}
	return b.DebitRefundGrant(ctx, grant, take, coord, payment)
}

// DebitRefundGrant posts an exact refund debit after the caller settled usage and locked the customer.
func (b *Book) DebitRefundGrant(ctx context.Context, grant gen.BillingCreditGrant, amount int64, coord Coord, payment *uuid.UUID) error {
	_, applied, err := b.Post(ctx, Transaction{Customer: grant.CustomerID, Currency: grant.Currency, Type: Refund, Grant: grant.ID, Amount: -amount, Coord: coord, Payment: payment})
	if err != nil {
		return err
	}
	if applied {
		return b.recordCreditGrantEvent(ctx, billing.HostEventCreditGrantRevoked, grant, amount, b.now(), "credit_grant.revoked:"+grant.ID.String()+":"+coord.String())
	}
	return nil
}

func (b *Book) recordCreditGrantEvent(ctx context.Context, kind billing.HostEventType, grant gen.BillingCreditGrant, amount int64, at time.Time, dedupeKey string) error {
	eff := grant.EffectiveAt
	payload := hostevents.CreditGrant{
		CreditGrantID: billing.CreditGrantID(grant.ID),
		CustomerID:    billing.CustomerID(grant.CustomerID),
		Currency:      catalog.Currency(grant.Currency),
		Amount:        amount,
		FundingSource: billing.CreditFundingSource(grant.FundingSource),
		ProductID:     (*billing.ProductID)(grant.ProductID),
		PaymentID:     (*billing.PaymentID)(grant.PaymentID),
		EffectiveAt:   &eff,
		ExpiresAt:     grant.ExpiresAt,
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	cur := grant.Currency
	if err := hostevents.Record(ctx, b.q, hostevents.Fact{
		MerchantID:  grant.MerchantID,
		EventType:   string(kind),
		SubjectType: "credit_grant",
		SubjectID:   grant.ID,
		Amount:      &amount,
		Currency:    &cur,
		OccurredAt:  at.UTC(),
		Data:        raw,
		DedupeKey:   dedupeKey,
	}); err != nil {
		return fmt.Errorf("balance: %s %s: %w", kind, grant.ID, err)
	}
	return nil
}

// atKey lists the customer's movements of typ at coord, one per grant drawn.
func (b *Book) atKey(ctx context.Context, customer uuid.UUID, currency string, typ Type, coord Coord) ([]gen.BillingCreditTransaction, error) {
	rows, err := b.q.ListWalletTransactionsAtKey(ctx, gen.ListWalletTransactionsAtKeyParams{MerchantID: b.merchant, CustomerID: customer, Currency: currency,
		Type: string(typ), Operation: string(coord.Operation), Source: coord.Source, SourceID: coord.SourceID})
	if err != nil {
		return nil, fmt.Errorf("balance: read movements at %s/%s/%s: %w", coord.Operation, coord.Source, coord.SourceID, err)
	}
	return rows, nil
}
