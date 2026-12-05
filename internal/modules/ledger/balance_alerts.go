package ledger

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"time"

	"github.com/open-rails/openrails/catalog"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/billingfact"
	"github.com/open-rails/openrails/internal/currency"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/hostevents"
	"github.com/open-rails/openrails/internal/jobargs"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/modules/merchantconfig"
	"github.com/open-rails/openrails/internal/shared/apperr"
	"github.com/open-rails/openrails/internal/shared/moneyutil"
	"github.com/open-rails/openrails/internal/shared/uuidutil"
)

// lowBalanceLine is the amount a balance is low at or under: the customer's
// own, else the merchant's, else none (0).
type lowBalanceLine struct {
	amount int64
	source billing.LowBalanceLineSource
}

// resolveLowBalanceLine chooses the customer's amount when a currency is set.
func resolveLowBalanceLine(cfg models.BalanceNoticeConfiguration, own map[string]int64, currency string) lowBalanceLine {
	if amount, ok := own[currency]; ok {
		return lowBalanceLine{amount: amount, source: billing.LowBalanceLineCustomer}
	}
	if amount, ok := cfg.LowAmounts[currency]; ok {
		return lowBalanceLine{amount: amount, source: billing.LowBalanceLineMerchant}
	}
	return lowBalanceLine{source: billing.LowBalanceLineNone}
}

func customerLowBalanceAmounts(ctx context.Context, q *gen.Queries, merchantID, customer uuid.UUID) (map[string]int64, error) {
	raw, err := q.GetCustomerLowBalanceAmounts(ctx, gen.GetCustomerLowBalanceAmountsParams{MerchantID: merchantID, CustomerID: customer})
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var amounts map[string]int64
	err = models.FromJSONB(raw, &amounts, "low_balance_amounts")
	return amounts, err
}

// effectiveLine is the line a balance is judged at.
func effectiveLine(ctx context.Context, d *db.DB, q *gen.Queries, merchantID, customer uuid.UUID, currency string) (lowBalanceLine, error) {
	cfg, err := balanceNotices(ctx, d)
	if err != nil {
		return lowBalanceLine{}, err
	}
	own, err := customerLowBalanceAmounts(ctx, q, merchantID, customer)
	if err != nil {
		return lowBalanceLine{}, err
	}
	return resolveLowBalanceLine(cfg, own, currency), nil
}

func (l lowBalanceLine) effective(reg currency.Registry, code string) billing.EffectiveLowBalanceLine {
	return billing.EffectiveLowBalanceLine{Currency: catalog.Currency(code), Amount: moneyutil.FormatWireIn(reg, l.amount, code), Source: l.source}
}

// balanceNotices is the merchant's default lines; a deployment with no
// merchant configuration bound has none.
func balanceNotices(ctx context.Context, d *db.DB) (models.BalanceNoticeConfiguration, error) {
	cfg, _, err := merchantconfig.NewStore(d).Get(ctx)
	if err != nil && !errors.Is(err, merchantconfig.ErrNoSettings) {
		return models.BalanceNoticeConfiguration{}, err
	}
	return cfg.BalanceNotices, nil
}

// balanceView is one balance and its projected changes at asOf.
type balanceView struct {
	asOf        time.Time
	arrears     bool
	accrualRate int64
	owed        int64
	// floor is the available balance at which capacity is zero; spendFloor
	// the one at which what the customer may spend before any overdraft is.
	floor, spendFloor int64
	// available is the balance less pending usage and accrual.
	available int64
	grants    []walletGrant
}

// capacityFloors are the floors of a balance: capacity is zero at floor
// (prepaid, what it owes less the overdraft; arrears, as far below zero as its
// credit line still reaches), and what it may spend before any overdraft at
// spendFloor (prepaid, what it owes; arrears, the floor).
func capacityFloors(arrears bool, creditLimit, owed, overdraft int64) (floor, spendFloor int64) {
	if arrears {
		floor = -max(satSub(creditLimit, owed), 0)
		return floor, floor
	}
	return satSub(owed, overdraft), owed
}

// runningCharges are the customer's running charges in bal's currency.
func runningCharges(ctx context.Context, q *gen.Queries, bal *models.MoneyBalance) ([]gen.BillingRunningCharge, error) {
	return q.ListRunningChargesByCustomer(ctx, gen.ListRunningChargesByCustomerParams{
		MerchantID: bal.MerchantID, CustomerID: bal.CustomerID, Currency: bal.Currency,
	})
}

// viewBalance reads what projecting bal needs, given the customer's running
// charges in its currency.
func (s *Service) viewBalance(ctx context.Context, q *gen.Queries, bal *models.MoneyBalance, charges []gen.BillingRunningCharge) (balanceView, error) {
	v := balanceView{asOf: bal.AsOf, available: bal.Available()}
	var err error
	lines := runningLines(charges)
	v.accrualRate = lines.ratePerHour
	if v.owed, err = amountDue(ctx, q, bal.MerchantID, bal.CustomerID, bal.Currency); err != nil {
		return v, err
	}
	// An account no settings write chose a mode for is prepaid unless usage
	// terms extend it credit, as admission reads it.
	settings, err := q.GetReceivable(ctx, gen.GetReceivableParams{MerchantID: bal.MerchantID, CustomerID: bal.CustomerID, Currency: bal.Currency})
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return v, err
	}
	capacity, err := s.usageAdmissionCapacity(ctx, q, billing.CustomerID(bal.CustomerID), bal.Currency, AdmissionCapacity{BillingMode: billingMode(settings), CreditLimit: ownCreditLimit(settings), OutstandingOwed: v.owed})
	if err != nil {
		return v, err
	}
	var limit int64
	v.arrears, limit = capacity.BillingMode == BillingModeArrears, capacity.CreditLimit
	v.floor, v.spendFloor = capacityFloors(v.arrears, limit, v.owed, lines.overdraft)
	rows, err := q.ListSpendableWalletGrants(ctx, gen.ListSpendableWalletGrantsParams{
		MerchantID: bal.MerchantID, CustomerID: bal.CustomerID, Currency: bal.Currency, AsOf: bal.AsOf,
	})
	if err != nil {
		return v, err
	}
	v.grants = make([]walletGrant, len(rows))
	for i, row := range rows {
		v.grants[i] = walletGrant{remaining: row.Available, endsAt: row.ExpiresAt}
	}
	return v, nil
}

// balanceProjection is what a balance does next.
type balanceProjection struct {
	// depletesAt is when capacity reaches zero at the running charges' rate
	// and the grants' lapses, exact; nil when neither moves it there.
	depletesAt *time.Time
	depleted   bool
	// line is the low line; 0 is none. lowAt is the exact instant the
	// balance reaches it, nil when nothing exact moves it there.
	line  int64
	lowAt *time.Time
	low   bool
}

// exactAt is the first instant the balance is at or under target as the
// running charges and the grants' lapses move it; nil when they never do.
func (v balanceView) exactAt(target int64) *time.Time {
	at := firstInstantAtOrUnder(v.asOf, v.available, v.grants, v.accrualRate, target)
	if v.accrualRate == 0 && at.Equal(v.asOf.Add(balanceHorizon)) {
		return nil
	}
	return &at
}

func (v balanceView) project(line lowBalanceLine) balanceProjection {
	var p balanceProjection
	p.depletesAt = v.exactAt(v.floor)
	p.depleted = p.depletesAt != nil && !p.depletesAt.After(v.asOf)
	if p.line = line.amount; p.line > 0 {
		p.lowAt = v.exactAt(satAdd(v.spendFloor, p.line))
		p.low = p.lowAt != nil && !p.lowAt.After(v.asOf)
	}
	return p
}

// ApplyBalanceAction evaluates the spendable balance after the transaction's
// writes and records eligible alerts together with those writes. An account
// with usage awaiting posting has pending usage in the event store, which no
// commit reads: its check runs once the transaction has committed
// (CheckUsageBalances).
func (s *Service) ApplyBalanceAction(ctx context.Context, q *gen.Queries, change db.BalanceChange) error {
	ctx = merchant.WithID(ctx, billing.MerchantID(change.MerchantID))
	// What is owed is stored: its alert is judged in the transaction.
	if err := s.tellDueAlert(ctx, q, change); err != nil {
		return err
	}
	later := UsageBalancesArgs{MerchantID: change.MerchantID, Expired: change.Expired, Accounts: []UsageAccount{{Customer: change.CustomerID, Currency: change.Currency}}}
	switch _, err := q.GetUsagePosting(ctx, gen.GetUsagePostingParams{MerchantID: change.MerchantID, CustomerID: change.CustomerID, Currency: change.Currency}); {
	case err == nil:
		return checkAfterCommit(ctx, q, later)
	case !errors.Is(err, pgx.ErrNoRows):
		return err
	}
	return s.applyBalanceAction(ctx, q, change)
}

// applyBalanceAction is ApplyBalanceAction's check, pending usage read
// through the store when the account has any.
func (s *Service) applyBalanceAction(ctx context.Context, q *gen.Queries, change db.BalanceChange) error {
	svc := s.WithDatabase(s.db.InTx(q))
	bal, err := svc.deriveBalance(ctx, q, change.MerchantID, change.CustomerID, change.Currency)
	if err != nil {
		return err
	}
	charges, err := runningCharges(ctx, q, bal)
	if err != nil {
		return err
	}
	view, err := svc.viewBalance(ctx, q, bal, charges)
	if err != nil {
		return err
	}
	next, err := q.NextBalanceCreditExpiry(ctx, gen.NextBalanceCreditExpiryParams{
		MerchantID: change.MerchantID, CustomerID: change.CustomerID, Currency: change.Currency,
	})
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return err
	}
	if view.arrears && len(charges) == 0 && next == nil && !change.Expired {
		return nil
	}
	line, err := effectiveLine(ctx, svc.db, q, change.MerchantID, change.CustomerID, change.Currency)
	if err != nil {
		return err
	}
	p := view.project(line)
	// While a lapse awaits its expiry the balance still counts the lapsed
	// grant: the expiry transaction owns any crossing it causes, and no alert
	// re-arms on that count.
	settled := next == nil || next.After(bal.AsOf)
	if !settled {
		p.low = p.line > 0 && view.available <= satAdd(view.spendFloor, p.line)
		p.depleted = view.available <= view.floor
	}
	reg, err := merchantconfig.NewStore(svc.db).Registry(ctx)
	if err != nil {
		return err
	}
	event := billing.BalanceHostEvent{
		CustomerID: billing.CustomerID(change.CustomerID), Currency: catalog.Currency(change.Currency),
		AvailableAmount: moneyutil.FormatWireIn(reg, bal.Available(), change.Currency), OwedAmount: moneyutil.FormatWireIn(reg, view.owed, change.Currency), AccrualRatePerHour: moneyutil.FormatWireIn(reg, view.accrualRate, change.Currency),
		LowBalanceAmount: moneyutil.FormatWireIn(reg, p.line, change.Currency), AsOf: bal.AsOf, DepletesAt: p.depletesAt,
	}
	if err := tellBalanceAlerts(ctx, q, change, p, event, settled); err != nil {
		return err
	}
	// Accrual and expiry can move a balance without another request.
	if view.accrualRate > 0 {
		consider := func(at *time.Time) {
			if at != nil && at.After(bal.AsOf) && (next == nil || at.Before(*next)) {
				next = at
			}
		}
		consider(p.lowAt)
		consider(p.depletesAt)
	}
	if next == nil {
		return nil
	}
	args := jobargs.BalanceDeadlineArgs{MerchantID: change.MerchantID, CustomerID: change.CustomerID, Currency: change.Currency, At: next.UTC()}
	_, err = db.InsertRiverJobWith(ctx, q, args, nil)
	if errors.Is(err, db.ErrNoRiverProducer) {
		return nil
	}
	return err
}

// CheckBalanceDeadline settles due grants under the customer lock before checking
// the balance. An expiry and a threshold crossing can share a deadline.
func (s *Service) CheckBalanceDeadline(ctx context.Context, txDB *db.DB, customer billing.CustomerID, currency string) error {
	mid, err := merchant.Require(ctx)
	if err != nil {
		return err
	}
	q := txDB.Gen(ctx)
	if err := s.ExpireWalletGrantsInTx(ctx, txDB, customer, currency, s.now()); err != nil {
		return err
	}
	return db.MarkBalanceChanged(ctx, q, mid.UUID(), customer.UUID(), currency)
}

// LowBalanceLines are the effective low-balance lines of a customer's
// balances in currencies. It reads through s's own
// connection.
func (s *Service) LowBalanceLines(ctx context.Context, customer billing.CustomerID, currencies []string) ([]billing.EffectiveLowBalanceLine, error) {
	if s == nil || s.db == nil {
		return nil, fmt.Errorf("money service not initialized")
	}
	mid, err := merchant.Require(ctx)
	if err != nil {
		return nil, err
	}
	cfg, err := balanceNotices(ctx, s.db)
	if err != nil {
		return nil, err
	}
	reg, err := merchantconfig.NewStore(s.db).Registry(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]billing.EffectiveLowBalanceLine, 0, len(currencies))
	err = s.db.RunInMerchantConn(ctx, func(ctx context.Context) error {
		amounts, err := customerLowBalanceAmounts(ctx, s.db.Gen(ctx), mid.UUID(), customer.UUID())
		if err != nil {
			return err
		}
		for _, currency := range currencies {
			out = append(out, resolveLowBalanceLine(cfg, amounts, currency).effective(reg, currency))
		}
		return nil
	})
	return out, err
}

// SetLowBalanceLinesTx updates a customer's alert settings under the caller's
// customer lock. A nil amount inherits the merchant's. Only changed currencies
// re-arm a low notice.
func SetLowBalanceLinesTx(ctx context.Context, q *gen.Queries, merchantID, customer uuid.UUID, reg currency.Registry, lines []billing.LowBalanceLine) error {
	if len(lines) == 0 {
		return nil
	}
	amounts, err := customerLowBalanceAmounts(ctx, q, merchantID, customer)
	if err != nil {
		return err
	}
	var changed []string
	for _, line := range lines {
		code := string(line.Currency)
		current, exists := amounts[code]
		if line.Amount == nil {
			if !exists {
				continue
			}
			delete(amounts, code)
		} else {
			parsed, err := moneyutil.ParseWireIn(reg, code, *line.Amount)
			if err != nil {
				return err
			}
			if exists && current == parsed {
				continue
			}
			if amounts == nil {
				amounts = make(map[string]int64)
			}
			amounts[code] = parsed
		}
		changed = append(changed, code)
	}
	if len(changed) == 0 {
		return nil
	}
	if len(amounts) == 0 {
		amounts = nil
	}
	raw, err := models.ToJSONB(amounts)
	if err != nil {
		return err
	}
	if err := q.SetCustomerLowBalanceAmounts(ctx, gen.SetCustomerLowBalanceAmountsParams{
		MerchantID: merchantID, CustomerID: customer, LowBalanceAmounts: raw,
	}); err != nil {
		return err
	}
	if err := q.RearmLowBalanceAlerts(ctx, gen.RearmLowBalanceAlertsParams{MerchantID: merchantID, CustomerID: customer, Currencies: changed}); err != nil {
		return err
	}
	for _, currency := range changed {
		if err := db.MarkBalanceChanged(ctx, q, merchantID, customer, currency); err != nil {
			return err
		}
	}
	return nil
}

// tellDueAlert tells the host, and the customer, once per crossing that what
// the customer owes in a registry currency reached its amount-due line: its
// own (receivables.due_alert_amount), else the merchant's
// (balance_notices.due_amounts), else none; 0 is none. The alert re-arms once
// what is owed is back under the line, or the line changes. The state is
// read unlocked and moved only from what was read, so each crossing is told
// once.
func (s *Service) tellDueAlert(ctx context.Context, q *gen.Queries, change db.BalanceChange) error {
	if IsMerchantUnit(change.Currency) {
		return nil
	}
	for range balanceAlertAttempts {
		row, err := q.GetReceivableDueAlert(ctx, gen.GetReceivableDueAlertParams{MerchantID: change.MerchantID, CustomerID: change.CustomerID, Currency: change.Currency})
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		line := int64(0)
		if row.DueAlertAmount != nil {
			line = *row.DueAlertAmount
		} else {
			cfg, err := balanceNotices(ctx, s.db.InTx(q))
			if err != nil {
				return err
			}
			line = cfg.DueAmounts[change.Currency]
		}
		high := line > 0 && row.AmountDue >= line
		if high == (row.DueAlertedAt != nil) {
			return nil
		}
		moved, err := q.SetReceivableDueAlerted(ctx, gen.SetReceivableDueAlertedParams{MerchantID: change.MerchantID, CustomerID: change.CustomerID, Currency: change.Currency,
			Told: high, ReadDueAlertedAt: row.DueAlertedAt})
		if err != nil {
			return err
		}
		if moved == 0 {
			continue
		}
		if !high {
			return nil
		}
		asOf := s.now()
		dueDec := moneyutil.FormatWire(row.AmountDue, change.Currency)
		lineDec := moneyutil.FormatWire(line, change.Currency)
		event := billing.ReceivableHostEvent{CustomerID: billing.CustomerID(change.CustomerID), Currency: catalog.Currency(change.Currency),
			AmountDue: dueDec, AlertAmount: lineDec, AsOf: asOf}
		raw, err := json.Marshal(event)
		if err != nil {
			return err
		}
		id := uuidutil.NewV7()
		currency := change.Currency
		if err := hostevents.Record(ctx, q, hostevents.Fact{
			MerchantID: change.MerchantID, EventType: string(billing.HostEventReceivableHigh), SubjectType: "customer", SubjectID: change.CustomerID,
			Currency: &currency, OccurredAt: asOf, Data: raw, DedupeKey: fmt.Sprintf("%s:%s", billing.HostEventReceivableHigh, id),
		}); err != nil {
			return err
		}
		data, err := json.Marshal(billing.NotificationData{Currency: event.Currency, AmountDue: &dueDec, AmountDueLine: &lineDec})
		if err != nil {
			return err
		}
		_, err = billingfact.Record(ctx, q, billingfact.Fact{ID: id, MerchantID: change.MerchantID, CustomerID: change.CustomerID,
			EventType: string(models.NotificationReceivableHigh), Data: data, CreatedAt: asOf})
		return err
	}
	return fmt.Errorf("receivable alert: customer %s's %s alert kept changing under %d checks", change.CustomerID, change.Currency, balanceAlertAttempts)
}

// FollowDefaultDueLines follows a change, recorded at changedAt by the
// database clock that stamps the alerts, of the merchant's default amount-due
// lines from before to after: in each changed currency, the receivables that
// inherit it and owe something or were told before the change re-arm and are
// checked again, so one at or over the new line is told once.
func (s *Service) FollowDefaultDueLines(ctx context.Context, before, after map[string]int64, changedAt time.Time) error {
	mid, err := merchant.Require(ctx)
	if err != nil {
		return err
	}
	changed := map[string]bool{}
	for currency, was := range before {
		if is, ok := after[currency]; !ok || is != was {
			changed[currency] = true
		}
	}
	for currency := range after {
		if _, ok := before[currency]; !ok {
			changed[currency] = true
		}
	}
	for _, currency := range slices.Sorted(maps.Keys(changed)) {
		for cursor := uuid.Nil; ; {
			var page []uuid.UUID
			err := s.db.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
				q := gen.New(tx)
				var err error
				page, err = q.ListInheritedDueLineReceivables(ctx, gen.ListInheritedDueLineReceivablesParams{MerchantID: mid.UUID(), Currency: currency,
					AfterCustomerID: cursor, ChangedAt: changedAt, RowLimit: lowLinePage})
				if err != nil || len(page) == 0 {
					return err
				}
				if err := q.LockBalanceCustomers(ctx, gen.LockBalanceCustomersParams{MerchantID: mid.UUID(), CustomerIds: page}); err != nil {
					return err
				}
				if err := q.RearmDueAlerts(ctx, gen.RearmDueAlertsParams{MerchantID: mid.UUID(), Currency: currency, CustomerIds: page, ChangedAt: changedAt}); err != nil {
					return err
				}
				for _, customer := range page {
					if err := db.MarkBalanceChanged(ctx, q, mid.UUID(), customer, currency); err != nil {
						return err
					}
				}
				return nil
			})
			if err != nil {
				return fmt.Errorf("follow the default amount-due line in %s: %w", currency, err)
			}
			if len(page) < lowLinePage {
				break
			}
			cursor = page[len(page)-1]
		}
	}
	return nil
}

// lowLinePage bounds the accounts one transaction re-arms.
const lowLinePage = 200

// FollowDefaultLowLines follows a change, recorded at changedAt by the
// database clock that stamps the alerts, of the merchant's
// default low lines from before to after: in each changed currency, the
// accounts with no line of their own that were told before the change, or
// whose stored balance is at or under the higher line or has usage or running
// charges not yet posted, re-arm and are checked again,
// so one under the new line is told once. An alert told after the change is
// not re-armed: a retried or later follow-up tells no one twice.
func (s *Service) FollowDefaultLowLines(ctx context.Context, before, after map[string]int64, changedAt time.Time) error {
	mid, err := merchant.Require(ctx)
	if err != nil {
		return err
	}
	lines := map[string]int64{}
	for currency, was := range before {
		if is, ok := after[currency]; !ok || is != was {
			lines[currency] = max(was, is)
		}
	}
	for currency, is := range after {
		if _, ok := before[currency]; !ok {
			lines[currency] = is
		}
	}
	for _, currency := range slices.Sorted(maps.Keys(lines)) {
		for cursor := uuid.Nil; ; {
			var page []uuid.UUID
			err := s.db.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
				q := gen.New(tx)
				var err error
				page, err = q.ListInheritedLowLineAccounts(ctx, gen.ListInheritedLowLineAccountsParams{MerchantID: mid.UUID(), Currency: currency,
					Line: lines[currency], ChangedAt: changedAt, AfterCustomerID: cursor, RowLimit: lowLinePage})
				if err != nil || len(page) == 0 {
					return err
				}
				if err := q.LockBalanceCustomers(ctx, gen.LockBalanceCustomersParams{MerchantID: mid.UUID(), CustomerIds: page}); err != nil {
					return err
				}
				if err := q.RearmLowBalanceAlertsBefore(ctx, gen.RearmLowBalanceAlertsBeforeParams{MerchantID: mid.UUID(), Currency: currency, CustomerIds: page, ChangedAt: changedAt}); err != nil {
					return err
				}
				for _, customer := range page {
					if err := db.MarkBalanceChanged(ctx, q, mid.UUID(), customer, currency); err != nil {
						return err
					}
				}
				return nil
			})
			if err != nil {
				return fmt.Errorf("follow the default low line in %s: %w", currency, err)
			}
			if len(page) < lowLinePage {
				break
			}
			cursor = page[len(page)-1]
		}
	}
	return nil
}

// ValidateLowBalanceLine refuses a malformed or negative amount; param prefixes
// the refused field's name.
func ValidateLowBalanceLine(reg currency.Registry, line billing.LowBalanceLine, param string) error {
	if line.Amount != nil {
		v, err := moneyutil.ParseWireIn(reg, string(line.Currency), *line.Amount)
		if err != nil {
			return apperr.Invalidf("%samount: %v", param, err).WithParam(param + "amount")
		}
		if v < 0 {
			return apperr.Invalidf("amount must be nonnegative").WithParam(param + "amount")
		}
	}
	return nil
}

// balanceAlerts is the account's alert state, unlocked: when each alert was
// told in its current crossing, nil while armed. found is false without an
// account, which has no balance to alert on.
func balanceAlerts(ctx context.Context, q *gen.Queries, change db.BalanceChange) (gen.GetBalanceAlertsRow, bool, error) {
	state, err := q.GetBalanceAlerts(ctx, gen.GetBalanceAlertsParams{MerchantID: change.MerchantID, CustomerID: change.CustomerID, Currency: change.Currency})
	if errors.Is(err, pgx.ErrNoRows) {
		return state, false, nil
	}
	return state, err == nil, err
}

// tellBalanceAlerts tells the host, and the customer, of each alert p finds
// open that its account has not told since it last re-armed: a crossing under
// the line is told once. An alert re-arms when the balance is back above its
// line (rearm: outside a pending lapse), or when its own line changes
// (RearmLowBalanceAlerts); depleted ignores the low line. Crossing both lines
// at once tells two host events and one depleted customer notice.
func tellBalanceAlerts(ctx context.Context, q *gen.Queries, change db.BalanceChange, p balanceProjection, event billing.BalanceHostEvent, rearm bool) error {
	// The state is read unlocked and moved only from what was read: a check
	// that finds it moved by another first decides again from what that
	// left, so each crossing is told once and no check holds an account it
	// does not change.
	for range balanceAlertAttempts {
		state, found, err := balanceAlerts(ctx, q, change)
		if err != nil || !found {
			return err
		}
		low, depleted := state.LowAlertedAt, state.DepletedAlertedAt
		type told struct {
			event billing.HostEventType
			id    uuid.UUID
		}
		var tells []told
		var notice models.NotificationEventType
		var noticeID uuid.UUID
		settle := func(open bool, at **time.Time, hostType billing.HostEventType, customerType models.NotificationEventType) {
			switch {
			case open && *at == nil:
				id, asOf := uuidutil.NewV7(), event.AsOf
				*at, notice, noticeID = &asOf, customerType, id
				tells = append(tells, told{hostType, id})
			case !open && *at != nil && rearm:
				*at = nil
			}
		}
		settle(p.low, &low, billing.HostEventBalanceLow, models.NotificationBalanceLow)
		settle(p.depleted, &depleted, billing.HostEventBalanceDepleted, models.NotificationBalanceDepleted)
		if (low == nil) == (state.LowAlertedAt == nil) && (depleted == nil) == (state.DepletedAlertedAt == nil) {
			return nil
		}
		moved, err := q.SetBalanceAlerts(ctx, gen.SetBalanceAlertsParams{MerchantID: change.MerchantID, CustomerID: change.CustomerID, Currency: change.Currency,
			LowAlertedAt: low, DepletedAlertedAt: depleted, ReadLowAlertedAt: state.LowAlertedAt, ReadDepletedAlertedAt: state.DepletedAlertedAt})
		if err != nil {
			return err
		}
		if moved == 0 {
			continue
		}
		for _, t := range tells {
			if err := enqueueBalanceEvent(ctx, q, change.MerchantID, t.event, event, t.id); err != nil {
				return err
			}
		}
		if notice == "" {
			return nil
		}
		reason := ""
		if notice == models.NotificationBalanceDepleted && change.Expired {
			reason = "expired"
		}
		return notifyBalance(ctx, q, change.MerchantID, notice, event, reason, noticeID)
	}
	return fmt.Errorf("balance alerts: customer %s's %s alerts kept changing under %d checks", change.CustomerID, change.Currency, balanceAlertAttempts)
}

// balanceAlertAttempts bounds how often a check decides again after other
// checks moved an account's alerts first; past it, the check fails and its
// job retries.
const balanceAlertAttempts = 5

// enqueueBalanceEvent writes one host event per alert told.
func enqueueBalanceEvent(ctx context.Context, q *gen.Queries, merchantID uuid.UUID, eventType billing.HostEventType, event billing.BalanceHostEvent, id uuid.UUID) error {
	data, err := json.Marshal(event)
	if err != nil {
		return err
	}
	currency := string(event.Currency)
	return hostevents.Record(ctx, q, hostevents.Fact{
		MerchantID: merchantID, EventType: string(eventType), SubjectType: "customer", SubjectID: event.CustomerID.UUID(),
		Currency: &currency, OccurredAt: event.AsOf, Data: data, DedupeKey: fmt.Sprintf("%s:%s", eventType, id),
	})
}

// notifyBalance records the customer notice and queues configured delivery.
func notifyBalance(ctx context.Context, q *gen.Queries, merchantID uuid.UUID, kind models.NotificationEventType, event billing.BalanceHostEvent, reason string, id uuid.UUID) error {
	available, owed, line := event.AvailableAmount, event.OwedAmount, event.LowBalanceAmount
	data, err := json.Marshal(billing.NotificationData{
		Currency: event.Currency, AvailableAmount: &available, OwedAmount: &owed, LowBalanceAmount: &line, Reason: reason,
	})
	if err != nil {
		return err
	}
	customer := event.CustomerID.UUID()
	_, err = billingfact.Record(ctx, q, billingfact.Fact{
		ID:         id,
		MerchantID: merchantID, CustomerID: customer, EventType: string(kind), Data: data, CreatedAt: event.AsOf,
	})
	return err
}
