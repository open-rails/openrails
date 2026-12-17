package ledger

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/catalog"
	"github.com/open-rails/openrails/internal/admissionstate"
	unit "github.com/open-rails/openrails/internal/currency"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/logx"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/modules/allowances"
	"github.com/open-rails/openrails/internal/modules/merchantconfig"
	"github.com/open-rails/openrails/internal/shared/moneyutil"
)

// CustomerMoney is a customer's money: its wallet in every currency it holds
// money, settings or debt in, with what it owes there.
type CustomerMoney struct {
	Wallets []billing.CreditBalance
}

// CustomersMoney reads the named customers' money: their wallets, receivables
// and credit allowances in one read each, then each wallet's pending usage and
// accrual, and the run-out of each that a running charge draws. Credit
// allowances apply the same read rule as GetWallet and views: current-window
// owed credit is counted and every ended allowance grant's leftover beyond the
// usage it still pays is excluded, however many windows ago it ended.
func (s *Service) CustomersMoney(ctx context.Context, customers []uuid.UUID) (map[uuid.UUID]*CustomerMoney, error) {
	if s == nil || s.db == nil {
		return nil, fmt.Errorf("money service not initialized")
	}
	mid, err := merchant.Require(ctx)
	if err != nil {
		return nil, err
	}
	out := make(map[uuid.UUID]*CustomerMoney, len(customers))
	for _, id := range customers {
		out[id] = &CustomerMoney{Wallets: []billing.CreditBalance{}}
	}
	if len(customers) == 0 {
		return out, nil
	}
	// One snapshot: a posting between the balance and the pending usage would
	// count its usage in neither.
	err = s.db.ReadSnapshot(ctx, func(ctx context.Context, tx pgx.Tx) error {
		s, q := s.WithDatabase(s.db.NewWithPgxTx(tx)), gen.New(tx)
		type key struct {
			customer uuid.UUID
			currency string
		}
		rows := int32(len(customers) * (len(catalog.Currencies()) + unit.MaxUnits)) // #nosec G115 -- customers is at most one page (MaxPageLimit), times the registry and a merchant's units
		currencies, err := q.ListCustomersBalanceCurrencies(ctx, gen.ListCustomersBalanceCurrenciesParams{MerchantID: mid.UUID(), CustomerIds: customers, RowLimit: rows})
		if err != nil {
			return err
		}
		wallets, err := q.ListCustomersWallets(ctx, gen.ListCustomersWalletsParams{MerchantID: mid.UUID(), CustomerIds: customers, RowLimit: rows})
		if err != nil {
			return err
		}
		held, overdrafts, hasWallet := map[key]int64{}, map[key]int64{}, map[key]bool{}
		for _, w := range wallets {
			k := key{w.CustomerID, w.Currency}
			held[k], overdrafts[k], hasWallet[k] = w.Balance, w.Overdraft, true
		}
		usageRows, err := q.ListCustomersUsageAccounts(ctx, gen.ListCustomersUsageAccountsParams{MerchantID: mid.UUID(), CustomerIds: customers})
		if err != nil {
			return err
		}
		hasUsageAccount := map[key]bool{}
		for _, u := range usageRows {
			hasUsageAccount[key{u.CustomerID, u.Currency}] = true
		}
		receivables, err := q.ListCustomersReceivables(ctx, gen.ListCustomersReceivablesParams{MerchantID: mid.UUID(), CustomerIds: customers, RowLimit: rows})
		if err != nil {
			return err
		}
		receivableByKey := map[key]gen.BillingReceivable{}
		for _, row := range receivables {
			receivableByKey[key{row.CustomerID, row.Currency}] = row
		}
		now := s.now()
		defs, err := allowances.Definitions(ctx, q, mid.UUID())
		if err != nil {
			return err
		}
		defsByUnit := map[string][]allowances.Definition{}
		var creditUnits []string
		for _, d := range defs {
			if !d.Credit() {
				continue
			}
			if _, ok := defsByUnit[d.Currency]; !ok {
				creditUnits = append(creditUnits, d.Currency)
			}
			defsByUnit[d.Currency] = append(defsByUnit[d.Currency], d)
		}
		slices.Sort(creditUnits)
		creditHeld := map[key]int64{}
		if len(creditUnits) > 0 {
			seen := make(map[key]bool, len(currencies))
			for _, c := range currencies {
				seen[key{c.CustomerID, c.Currency}] = true
			}
			allowanceNow := now.UTC().Truncate(time.Microsecond)
			added := false
			for _, u := range creditUnits {
				wc, err := s.allowanceCreditDefs(ctx, q, mid.UUID(), defsByUnit[u], customers, u, allowanceNow)
				if err != nil {
					return err
				}
				for _, cid := range customers {
					if h := wc[cid].held(); h != 0 {
						k := key{cid, u}
						creditHeld[k] = h
						if h > 0 && !seen[k] {
							seen[k] = true
							currencies = append(currencies, gen.ListCustomersBalanceCurrenciesRow{CustomerID: cid, Currency: u})
							added = true
						}
					}
				}
			}
			if added {
				slices.SortFunc(currencies, func(a, b gen.ListCustomersBalanceCurrenciesRow) int {
					return cmp.Or(bytes.Compare(a.CustomerID[:], b.CustomerID[:]), strings.Compare(a.Currency, b.Currency))
				})
			}
		}
		for _, c := range currencies {
			k := key{c.CustomerID, c.Currency}
			bal := &models.MoneyBalance{MerchantID: mid.UUID(), CustomerID: k.customer, Currency: k.currency, Balance: held[k], Overdraft: overdrafts[k], AsOf: now}
			if hasWallet[k] || hasUsageAccount[k] {
				row, err := ReadUnposted(ctx, q, s, mid.UUID(), k.customer, k.currency, now, nil)
				if err != nil {
					return err
				}
				bal.Pending, bal.Accrued = row.Pending, row.Accrued
			}
			var receivable *billing.Receivable
			if !IsMerchantUnit(k.currency) {
				row, ok := receivableByKey[k]
				if !ok {
					row = gen.BillingReceivable{MerchantID: mid.UUID(), CustomerID: k.customer, Currency: k.currency}
				}
				mode, err := s.usageAdmissionBillingMode(ctx, row)
				if err != nil {
					return err
				}
				due, err := moneyutil.FormatMoney(row.AmountDue, k.currency)
				if err != nil {
					return err
				}
				receivable = &billing.Receivable{BillingMode: billing.BillingMode(mode), AmountDue: due}
			}
			w, err := s.PublicWallet(ctx, bal, receivable, creditHeld[k])
			if err != nil {
				return err
			}
			m := out[k.customer]
			m.Wallets = append(m.Wallets, *w)
		}
		return nil
	})
	return out, err
}

// BalanceAllowances are the customer's built-in balance allowance in each
// currency it holds a wallet, a receivable or a usage account in, as
// admission sees it: capacity is the balance plus the credit line usage
// billing gives (none when prepaid), used what is spent for sure (what it
// owes, a unit's overdraft, pending usage and running charges' accrual),
// and held what live streams' holds claim in the admission store (none while
// it is out of reach).
func (s *Service) BalanceAllowances(ctx context.Context, q *gen.Queries, customer uuid.UUID) ([]billing.CustomerAllowance, error) {
	mid, err := merchant.Require(ctx)
	if err != nil {
		return nil, err
	}
	perCustomer := int32(len(catalog.Currencies()) + unit.MaxUnits) // #nosec G115 -- the registry and a merchant's units
	// A line per wallet (its credits) and per receivable (a real currency's
	// credit line), in currency order.
	wallets, err := q.ListCustomersWallets(ctx, gen.ListCustomersWalletsParams{MerchantID: mid.UUID(), CustomerIds: []uuid.UUID{customer}, RowLimit: perCustomer})
	if err != nil {
		return nil, err
	}
	receivables, err := q.ListCustomersReceivables(ctx, gen.ListCustomersReceivablesParams{MerchantID: mid.UUID(), CustomerIds: []uuid.UUID{customer}, RowLimit: perCustomer})
	if err != nil {
		return nil, err
	}
	reads := s.newLineReads(mid.UUID(), []uuid.UUID{customer})
	accounts, err := reads.usageAccounts(ctx, q)
	if err != nil {
		return nil, err
	}
	currencies := make([]string, 0, len(wallets)+len(receivables)+len(accounts[customer]))
	for _, w := range wallets {
		currencies = append(currencies, w.Currency)
	}
	for _, r := range receivables {
		currencies = append(currencies, r.Currency)
	}
	for _, c := range accounts[customer] {
		currencies = append(currencies, c)
	}
	defs, err := reads.allowanceDefs(ctx, q)
	if err != nil {
		return nil, err
	}
	for _, d := range defs {
		if !d.Credit() || slices.Contains(currencies, d.Currency) {
			continue
		}
		h, err := reads.allowanceCredit(ctx, s, q, customer, d.Currency)
		if err != nil {
			return nil, err
		}
		if h > 0 {
			currencies = append(currencies, d.Currency)
		}
	}
	if len(currencies) == 0 {
		return []billing.CustomerAllowance{}, nil
	}
	slices.Sort(currencies)
	currencies = slices.Compact(currencies)
	reg, err := merchantconfig.NewStore(s.db).Registry(ctx)
	if err != nil {
		return nil, err
	}
	now := s.now()
	held := s.balanceHeld(ctx, mid.UUID(), customer)
	out := []billing.CustomerAllowance{}
	for _, code := range currencies {
		row, err := q.GetAdmissionCapacity(ctx, gen.GetAdmissionCapacityParams{MerchantID: mid.UUID(), CustomerID: customer, Currency: code})
		if errors.Is(err, pgx.ErrNoRows) {
			row = gen.GetAdmissionCapacityRow{BillingMode: BillingModePrepaid}
		} else if err != nil {
			return nil, err
		}
		accrued, err := Accrued(ctx, q, mid.UUID(), code, []uuid.UUID{customer}, now)
		if err != nil {
			return nil, err
		}
		pending, err := s.PendingUsage(ctx, q, mid.UUID(), customer, code)
		if err != nil {
			return nil, err
		}
		capacity, err := s.admissionCapacity(ctx, q, reads, billing.CustomerID(customer), code, admissionCapacityFromRow(row, pending, accrued[customer]))
		if err != nil {
			return nil, err
		}
		capVal := capacity.Balance
		if capacity.BillingMode == BillingModeArrears && capacity.CreditLimit > 0 {
			capVal += capacity.CreditLimit
		}
		usedVal := satAdd(satAdd(capacity.OutstandingOwed, capacity.Overdraft), capacity.Unposted())
		heldVal := held[code]
		remVal := satAdd(satAdd(capVal, -usedVal), -heldVal)
		w := moneyutil.Wire{Reg: reg}
		line := billing.CustomerAllowance{
			CustomerID: billing.CustomerID(customer), Allowance: catalog.BalanceAllowance, Unit: code,
			Capacity:  w.Amount(capVal, code),
			Used:      w.Amount(usedVal, code),
			Held:      w.Amount(heldVal, code),
			Remaining: w.Amount(remVal, code),
		}
		if w.Err != nil {
			return nil, w.Err
		}
		out = append(out, line)
	}
	return out, nil
}

// balanceHeld is what live streams hold of each of the customer's balances,
// read from the admission store; empty without one or while it is out of
// reach.
func (s *Service) balanceHeld(ctx context.Context, merchantID, customer uuid.UUID) map[string]int64 {
	out, err := s.walletHolds(ctx, merchantID, customer)
	if err != nil {
		if s.db.Log != nil {
			s.db.Log.WarnContext(ctx, "balance allowances: the admission store is out of reach; holds read as none", logx.Err(err))
		}
		return map[string]int64{}
	}
	return out
}

// walletHolds is what live streams hold of each of the customer's wallets,
// by currency: none without an admission store.
func (s *Service) walletHolds(ctx context.Context, merchantID, customer uuid.UUID) (map[string]int64, error) {
	out := map[string]int64{}
	if s.admission == nil {
		return out, nil
	}
	read, err := s.admission.Read(ctx, s.now(), []admissionstate.ReadRequest{{Merchant: merchantID, Customer: customer}})
	if err != nil {
		return nil, err
	}
	for k, v := range read[0].Held {
		if k.Allowance == catalog.BalanceAllowance {
			out[k.Unit] = v
		}
	}
	return out, nil
}

// WalletAvailable is what a customer's wallet in currency may spend now that
// a gate does not: its balance less its pending usage, its running charges'
// accrual and what live gates hold of it. A spend outside the gates (an
// invoice paid from the wallet) takes it; while the admission store is out
// of reach it fails rather than spend what a gate may hold.
func (s *Service) WalletAvailable(ctx context.Context, q *gen.Queries, merchantID, customer uuid.UUID, currency string, now time.Time) (int64, error) {
	row, found, err := s.balances(q, merchantID).Get(ctx, customer, currency)
	if err != nil || !found {
		return 0, err
	}
	unposted, err := ReadUnposted(ctx, q, s, merchantID, customer, currency, now, nil)
	if err != nil {
		return 0, err
	}
	held, err := s.walletHolds(ctx, merchantID, customer)
	if err != nil {
		return 0, fmt.Errorf("wallet holds: %w", err)
	}
	return satSub(satSub(satSub(row.Balance, row.Overdraft), unposted.Pending), satAdd(unposted.Accrued, held[currency])), nil
}
