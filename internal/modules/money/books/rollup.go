package books

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
)

// rollupBucket is ledger_daily's bucket width: every zone's offset is a whole
// number of quarter hours, so a reader groups buckets into any zone's days.
const rollupBucket = 15 * time.Minute

// totalKey is one ledger_type_totals row.
type totalKey struct {
	merchant       uuid.UUID
	book, currency string
	accountType    string
	psp, bank      uuid.UUID // uuid.Nil: none
}

// dailyKey is one ledger_daily row.
type dailyKey struct {
	total        totalKey
	bucket       time.Time
	transferType string
	product      uuid.UUID
}

type sums struct{ credits, debits int64 }

// signRule is a merchant-wide general-ledger account's sign rule, checked on
// its type total once the commit has written it.
type signRule struct{ debitsWithinCredits, creditsWithinDebits bool }

// rollups is a transaction's legs not yet in ledger_type_totals and
// ledger_daily, and the paid lots it issued: the ledger's commit stage
// (db.StageLedger).
type rollups struct {
	totals map[totalKey]*sums
	daily  map[dailyKey]*sums
	rules  map[totalKey]signRule
	lots   map[lotKey]bool
}

type lotKey struct{ merchant, lot uuid.UUID }

func newRollups() *rollups {
	return &rollups{totals: map[totalKey]*sums{}, daily: map[dailyKey]*sums{}, rules: map[totalKey]signRule{}, lots: map[lotKey]bool{}}
}

// add counts one transfer's two legs.
func (r *rollups) add(tr gen.BillingLedgerTransfer, debit, credit gen.LockLedgerTransferAccountsRow) {
	bucket := tr.EffectiveAt.UTC().Truncate(rollupBucket)
	var product uuid.UUID
	if tr.ProductID != nil {
		product = *tr.ProductID
	}
	for _, leg := range []struct {
		account gen.LockLedgerTransferAccountsRow
		sums    sums
	}{{debit, sums{debits: tr.Amount}}, {credit, sums{credits: tr.Amount}}} {
		a := leg.account
		k := totalKey{merchant: tr.MerchantID, book: tr.Book, currency: tr.Currency, accountType: a.AccountType, psp: orNil(a.PspID), bank: orNil(a.BankAccountID)}
		addSums(r.totals, k, leg.sums)
		addSums(r.daily, dailyKey{total: k, bucket: bucket, transferType: tr.TransferType, product: product}, leg.sums)
		if a.Book == string(General) && a.CustomerID == nil && (a.DebitsMustNotExceedCredits || a.CreditsMustNotExceedDebits) {
			r.rules[k] = signRule{a.DebitsMustNotExceedCredits, a.CreditsMustNotExceedDebits}
		}
	}
}

func addSums[K comparable](m map[K]*sums, k K, s sums) {
	if cur, ok := m[k]; ok {
		cur.credits += s.credits
		cur.debits += s.debits
		return
	}
	m[k] = &s
}

func orNil(id *uuid.UUID) uuid.UUID {
	if id == nil {
		return uuid.Nil
	}
	return *id
}

func nilIf(id uuid.UUID) *uuid.UUID {
	if id == uuid.Nil {
		return nil
	}
	return &id
}

// Pending implements db.CommitStage.
func (r *rollups) Pending() bool { return len(r.totals) > 0 || len(r.daily) > 0 || len(r.lots) > 0 }

// Merge implements db.CommitStage: a released savepoint's legs.
func (r *rollups) Merge(released db.CommitStage) {
	o := released.(*rollups)
	for k, s := range o.totals {
		addSums(r.totals, k, *s)
	}
	for k, s := range o.daily {
		addSums(r.daily, k, *s)
	}
	maps.Copy(r.rules, o.rules)
	maps.Copy(r.lots, o.lots)
	clear(o.totals)
	clear(o.daily)
	clear(o.lots)
}

// Settle implements db.CommitStage.
func (r *rollups) Settle(ctx context.Context, tx pgx.Tx) error { return r.settle(ctx, gen.New(tx)) }

// settle writes each merchant's rollups, merchants in id order: its type
// totals and then its buckets, each locked in key order, so two committing
// transactions never wait on each other's rollups in opposite orders. A
// merchant-wide general-ledger account's total this moved that crossed its
// sign rule raises SignBreachFindingType; it never refuses the commit.
func (r *rollups) settle(ctx context.Context, q *gen.Queries) error {
	for k := range r.lots {
		if err := checkBooked(ctx, q, k.merchant, k.lot); err != nil {
			return err
		}
	}
	merchants := map[uuid.UUID]bool{}
	for k := range r.totals {
		merchants[k.merchant] = true
	}
	for _, m := range slices.SortedFunc(maps.Keys(merchants), func(a, b uuid.UUID) int { return bytes.Compare(a[:], b[:]) }) {
		if err := r.settleMerchant(ctx, q, m); err != nil {
			return err
		}
	}
	clear(r.totals)
	clear(r.daily)
	clear(r.rules)
	clear(r.lots)
	return nil
}

// ErrCreditUnbooked is a transaction that would commit a paid lot with
// neither its price deferred nor the finding that its payment brought too
// little.
var ErrCreditUnbooked = errors.New("books: a paid credit lot commits with its price deferred")

// RequireBooked holds a paid lot issued in q's transaction to its deferral:
// the commit is refused (ErrCreditUnbooked) unless, by then, its credit_issue
// leg posted or UnappliedCreditFindingType names it. A lot bought before its
// payment is recorded is deferred later in the transaction (Lots.Fund).
func RequireBooked(ctx context.Context, q *gen.Queries, merchant, lot uuid.UUID) error {
	if r, ok := db.CommitWork(q, db.StageLedger, newRollups); ok {
		r.lots[lotKey{merchant, lot}] = true
		return nil
	}
	return checkBooked(ctx, q, merchant, lot)
}

func checkBooked(ctx context.Context, q *gen.Queries, merchant, lot uuid.UUID) error {
	booked, err := q.CreditLotBooked(ctx, gen.CreditLotBookedParams{MerchantID: merchant, CreditGrantID: lot})
	if err != nil {
		return fmt.Errorf("books: read lot %s's deferral: %w", lot, err)
	}
	if !booked {
		return fmt.Errorf("%w: lot %s", ErrCreditUnbooked, lot)
	}
	return nil
}

type totalRow struct {
	Book          string     `json:"book"`
	Currency      string     `json:"currency"`
	AccountType   string     `json:"account_type"`
	PspID         *uuid.UUID `json:"psp_id"`
	BankAccountID *uuid.UUID `json:"bank_account_id"`
	Credits       int64      `json:"credits"`
	Debits        int64      `json:"debits"`
}

type dailyRow struct {
	totalRow
	BucketAt     time.Time  `json:"bucket_at"`
	TransferType string     `json:"transfer_type"`
	ProductID    *uuid.UUID `json:"product_id"`
}

func (r *rollups) settleMerchant(ctx context.Context, q *gen.Queries, merchant uuid.UUID) error {
	var totals []totalRow
	for k, s := range r.totals {
		if k.merchant == merchant {
			totals = append(totals, totalRow{k.book, k.currency, k.accountType, nilIf(k.psp), nilIf(k.bank), s.credits, s.debits})
		}
	}
	var daily []dailyRow
	for k, s := range r.daily {
		t := k.total
		if t.merchant == merchant {
			daily = append(daily, dailyRow{totalRow{t.book, t.currency, t.accountType, nilIf(t.psp), nilIf(t.bank), s.credits, s.debits}, k.bucket, k.transferType, nilIf(k.product)})
		}
	}
	rawTotals, err := json.Marshal(totals)
	if err != nil {
		return err
	}
	moved, err := q.AddLedgerTypeTotals(ctx, gen.AddLedgerTypeTotalsParams{MerchantID: merchant, Totals: rawTotals})
	if err != nil {
		return fmt.Errorf("books: keep the type totals: %w", err)
	}
	slices.SortFunc(moved, func(a, b gen.AddLedgerTypeTotalsRow) int {
		return cmp.Or(strings.Compare(a.AccountType, b.AccountType), strings.Compare(a.Currency, b.Currency))
	})
	for _, t := range moved {
		rule, ok := r.rules[totalKey{merchant, t.Book, t.Currency, t.AccountType, orNil(t.PspID), orNil(t.BankAccountID)}]
		if ok && (rule.debitsWithinCredits && t.DebitsPosted > t.CreditsPosted || rule.creditsWithinDebits && t.CreditsPosted > t.DebitsPosted) {
			if err := raiseSignBreach(ctx, q, merchant, t.AccountType, t.Currency, nil, t.CreditsPosted, t.DebitsPosted); err != nil {
				return err
			}
		}
	}
	rawDaily, err := json.Marshal(daily)
	if err != nil {
		return err
	}
	if err := q.AddLedgerDaily(ctx, gen.AddLedgerDailyParams{MerchantID: merchant, Buckets: rawDaily}); err != nil {
		return fmt.Errorf("books: keep the daily rollup: %w", err)
	}
	return nil
}

// RebuildRollups writes a restored merchant's rollups from its transfers:
// the archive carries none.
func RebuildRollups(ctx context.Context, q *gen.Queries, merchant uuid.UUID) error {
	if err := q.RebuildLedgerTypeTotals(ctx, merchant); err != nil {
		return fmt.Errorf("books: rebuild the type totals: %w", err)
	}
	if err := q.RebuildLedgerDaily(ctx, merchant); err != nil {
		return fmt.Errorf("books: rebuild the daily rollup: %w", err)
	}
	return nil
}
