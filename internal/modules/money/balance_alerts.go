package money

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/open-rails/openrails/catalog"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/balancedeadline"
	"github.com/open-rails/openrails/internal/billingfact"
	identity "github.com/open-rails/openrails/internal/billingidentity"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/hostevents"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/modules/merchantconfig"
	"github.com/open-rails/openrails/internal/shared/apperr"
	"github.com/open-rails/openrails/internal/shared/uuidutil"
)

// lowBalanceLine is the amount a balance is low at or under: the customer's
// own, else the merchant's, else none (0).
type lowBalanceLine struct {
	amount int64
	source billing.LowBalanceLineSource
}

// resolveLowBalanceLine resolves the line: the customer's own (own, nil with
// none), else the merchant's.
func resolveLowBalanceLine(cfg models.BalanceNoticeConfiguration, own *gen.BillingCustomerLowBalanceLine, currency string) lowBalanceLine {
	if own != nil {
		return lowBalanceLine{amount: own.Amount, source: billing.LowBalanceLineCustomer}
	}
	if amount, ok := cfg.LowAmounts[currency]; ok {
		return lowBalanceLine{amount: amount, source: billing.LowBalanceLineMerchant}
	}
	return lowBalanceLine{source: billing.LowBalanceLineNone}
}

// customerLine is the customer's own line in a currency; nil with none.
func customerLine(ctx context.Context, q *gen.Queries, merchantID, customer uuid.UUID, currency string) (*gen.BillingCustomerLowBalanceLine, error) {
	row, err := q.GetCustomerLowBalanceLine(ctx, gen.GetCustomerLowBalanceLineParams{MerchantID: merchantID, CustomerID: customer, Currency: currency})
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &row, nil
}

// effectiveLine is the line a balance is judged at.
func effectiveLine(ctx context.Context, d *db.DB, q *gen.Queries, merchantID, customer uuid.UUID, currency string) (lowBalanceLine, error) {
	cfg, err := balanceNotices(ctx, d)
	if err != nil {
		return lowBalanceLine{}, err
	}
	own, err := customerLine(ctx, q, merchantID, customer, currency)
	if err != nil {
		return lowBalanceLine{}, err
	}
	return resolveLowBalanceLine(cfg, own, currency), nil
}

func (l lowBalanceLine) effective(currency string) billing.EffectiveLowBalanceLine {
	return billing.EffectiveLowBalanceLine{Currency: catalog.Currency(currency), Amount: l.amount, Source: l.source}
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
	asOf time.Time
	// settings is the customer's money settings row; nil with none.
	settings    *gen.BillingMoneySetting
	arrears     bool
	accrualRate int64
	owed        int64
	// floor is the available balance at which capacity is zero; spendFloor
	// the one at which what the customer may spend before any overdraft is.
	floor, spendFloor int64
	// available is the balance less pending usage and accrual.
	available int64
	lots      []creditLot
}

// capacityFloors are the floors of a balance: capacity is zero at floor
// (prepaid, what it owes less the overdraft; arrears, as far below zero as its
// credit line still reaches), and what it may spend before any overdraft at
// spendFloor (prepaid, what it owes; arrears, the floor).
func capacityFloors(settings *gen.BillingMoneySetting, owed, overdraft int64) (floor, spendFloor int64, arrears bool) {
	if settings != nil && settings.BillingMode == BillingModeArrears && settings.CollectionRevokedAt == nil {
		floor = -max(satSub(settings.CreditLimitAmount, owed), 0)
		return floor, floor, true
	}
	return satSub(owed, overdraft), owed, false
}

// runningCharges are the customer's running charges in bal's currency.
func runningCharges(ctx context.Context, q *gen.Queries, bal *models.MoneyBalance) ([]gen.BillingRunningCharge, error) {
	return q.ListRunningChargesByCustomer(ctx, gen.ListRunningChargesByCustomerParams{
		MerchantID: bal.MerchantID, CustomerID: bal.CustomerID, Currency: bal.Currency,
	})
}

// viewBalance reads what projecting bal needs, given the customer's running
// charges in its currency.
func (s *MoneyService) viewBalance(ctx context.Context, q *gen.Queries, bal *models.MoneyBalance, charges []gen.BillingRunningCharge) (balanceView, error) {
	v := balanceView{asOf: bal.AsOf, available: bal.Available()}
	var err error
	lines := runningLines(charges)
	v.accrualRate = lines.ratePerHour
	if v.owed, err = s.moneyLedger(q, bal.MerchantID).OutstandingOwed(ctx, bal.CustomerID, bal.Currency); err != nil {
		return v, err
	}
	settings, err := q.GetMoneyAccountSettings(ctx, gen.GetMoneyAccountSettingsParams{MerchantID: bal.MerchantID, CustomerID: bal.CustomerID, Currency: bal.Currency})
	switch {
	case err == nil:
		capacity, err := s.usageAdmissionCapacity(ctx, q, identity.CustomerID(bal.CustomerID), bal.Currency, AdmissionCapacity{BillingMode: settings.BillingMode, CreditLimit: settings.CreditLimitAmount, OutstandingOwed: v.owed})
		if err != nil {
			return v, err
		}
		settings.BillingMode, settings.CreditLimitAmount = capacity.BillingMode, capacity.CreditLimit
		v.settings = &settings
	case !errors.Is(err, pgx.ErrNoRows):
		return v, err
	}
	v.floor, v.spendFloor, v.arrears = capacityFloors(v.settings, v.owed, lines.overdraft)
	rows, err := q.ListSpendableCreditLots(ctx, gen.ListSpendableCreditLotsParams{
		MerchantID: bal.MerchantID, CustomerID: bal.CustomerID, Currency: bal.Currency, AsOf: bal.AsOf,
	})
	if err != nil {
		return v, err
	}
	v.lots = make([]creditLot, len(rows))
	for i, row := range rows {
		v.lots[i] = creditLot{remaining: row.Available, endsAt: row.ExpiresAt}
	}
	return v, nil
}

// balanceProjection is what a balance does next.
type balanceProjection struct {
	// depletesAt is when capacity reaches zero at the running charges' rate
	// and the lots' lapses, exact; nil when neither moves it there.
	depletesAt *time.Time
	depleted   bool
	// line is the low line; 0 is none. lowAt is the exact instant the
	// balance reaches it, nil when nothing exact moves it there.
	line  int64
	lowAt *time.Time
	low   bool
}

// exactAt is the first instant the balance is at or under target as the
// running charges and the lots' lapses move it; nil when they never do.
func (v balanceView) exactAt(target int64) *time.Time {
	at := firstInstantAtOrUnder(v.asOf, v.available, v.lots, v.accrualRate, target)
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

// ApplyBalanceAction evaluates the spendable balance after the transaction's writes
// and records eligible alerts together with those writes.
func (s *MoneyService) ApplyBalanceAction(ctx context.Context, q *gen.Queries, change db.BalanceChange) error {
	ctx = merchant.WithID(ctx, billing.MerchantID(change.MerchantID))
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
	if next != nil && !next.After(bal.AsOf) {
		// Let the expiry transaction own any crossing caused by the lapse.
		p.low = p.line > 0 && view.available <= satAdd(view.spendFloor, p.line)
		p.depleted = view.available <= view.floor
	}
	lowKey := "balance.low:" + change.Currency
	depletedKey := "balance.depleted:" + change.Currency
	var rearm []string
	if change.RearmLow || change.Funded && !p.low {
		rearm = append(rearm, lowKey)
	}
	if change.Funded && !p.depleted {
		rearm = append(rearm, depletedKey)
	}
	if len(rearm) > 0 {
		if err := q.CloseBalanceAlerts(ctx, gen.CloseBalanceAlertsParams{
			MerchantID: change.MerchantID, CustomerID: change.CustomerID, IssueKeys: rearm,
		}); err != nil {
			return err
		}
	}
	event := billing.BalanceHostEvent{
		CustomerID: billing.CustomerID(change.CustomerID), Currency: catalog.Currency(change.Currency),
		AvailableAmount: bal.Available(), OwedAmount: view.owed, AccrualRatePerHour: view.accrualRate,
		LowBalanceAmount: p.line, AsOf: bal.AsOf, DepletesAt: p.depletesAt,
	}
	var notice models.NotificationEventType
	var noticeID uuid.UUID
	open := func(key string, hostType billing.HostEventType, customerType models.NotificationEventType) error {
		id := uuidutil.NewV7()
		n, err := q.OpenBalanceAlert(ctx, gen.OpenBalanceAlertParams{
			MerchantID: change.MerchantID, CustomerID: change.CustomerID, IssueKey: key, SourceEvent: id,
		})
		if err != nil || n == 0 {
			return err
		}
		if err := enqueueBalanceEvent(ctx, q, change.MerchantID, hostType, event, id); err != nil {
			return err
		}
		notice, noticeID = customerType, id
		return nil
	}
	if p.low {
		if err := open(lowKey, billing.HostEventBalanceLow, models.NotificationBalanceLow); err != nil {
			return err
		}
	}
	if p.depleted {
		if err := open(depletedKey, billing.HostEventBalanceDepleted, models.NotificationBalanceDepleted); err != nil {
			return err
		}
	}
	if notice != "" {
		reason := ""
		if notice == models.NotificationBalanceDepleted && change.Expired {
			reason = "expired"
		}
		if err := notifyBalance(ctx, q, change.MerchantID, notice, event, reason, noticeID); err != nil {
			return err
		}
	}
	// Accrual and expiry can move a balance without another request.
	if view.accrualRate > 0 {
		openKeys, err := q.ListOpenBalanceAlerts(ctx, gen.ListOpenBalanceAlertsParams{
			MerchantID: change.MerchantID, CustomerID: change.CustomerID, IssueKeys: []string{lowKey, depletedKey},
		})
		if err != nil {
			return err
		}
		consider := func(key string, at *time.Time) {
			if at != nil && at.After(bal.AsOf) && (next == nil || at.Before(*next)) && !slices.Contains(openKeys, key) {
				next = at
			}
		}
		consider(lowKey, p.lowAt)
		consider(depletedKey, p.depletesAt)
	}
	if next == nil {
		return nil
	}
	args := balancedeadline.Args{MerchantID: change.MerchantID, CustomerID: change.CustomerID, Currency: change.Currency, At: next.UTC()}
	_, err = db.InsertRiverJobWith(ctx, q, args, nil)
	if errors.Is(err, db.ErrNoRiverProducer) {
		return nil
	}
	return err
}

// CheckBalanceDeadline settles due lots under the customer lock before checking
// the balance. An expiry and a threshold crossing can share a deadline.
func (s *MoneyService) CheckBalanceDeadline(ctx context.Context, txDB *db.DB, customer identity.CustomerID, currency string) error {
	mid, err := merchant.Require(ctx)
	if err != nil {
		return err
	}
	q := txDB.Gen(ctx)
	if err := s.ExpireCreditLotsInTx(ctx, txDB, customer, currency, s.now()); err != nil {
		return err
	}
	return db.MarkBalanceChanged(ctx, q, mid.UUID(), customer.UUID(), currency, false, false)
}

// LowBalanceLines are the effective low-balance lines of a customer's
// balances in currencies. It reads through s's own
// connection.
func (s *MoneyService) LowBalanceLines(ctx context.Context, customer identity.CustomerID, currencies []string) ([]billing.EffectiveLowBalanceLine, error) {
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
	out := make([]billing.EffectiveLowBalanceLine, 0, len(currencies))
	err = s.db.RunInMerchantConn(ctx, func(ctx context.Context) error {
		rows, err := s.db.Gen(ctx).ListCustomerLowBalanceLines(ctx, gen.ListCustomerLowBalanceLinesParams{
			MerchantID: mid.UUID(), CustomerIds: []uuid.UUID{customer.UUID()}, RowLimit: int32(len(catalog.Currencies())), // #nosec G115 -- the currency registry
		})
		if err != nil {
			return err
		}
		byCurrency := make(map[string]*gen.BillingCustomerLowBalanceLine, len(rows))
		for i := range rows {
			byCurrency[rows[i].Currency] = &rows[i]
		}
		for _, currency := range currencies {
			out = append(out, resolveLowBalanceLine(cfg, byCurrency[currency], currency).effective(currency))
		}
		return nil
	})
	return out, err
}

// SetLowBalanceLineTx writes a customer's own low-balance line in a currency
// (a nil amount inherits the merchant's) in the caller's transaction, under
// the customer lock. It decides no billing mode. A changed line re-arms the
// low notice in this transaction; the same line
// again writes nothing.
func SetLowBalanceLineTx(ctx context.Context, q *gen.Queries, merchantID, customer uuid.UUID, line billing.LowBalanceLine, now time.Time) error {
	current, err := customerLine(ctx, q, merchantID, customer, string(line.Currency))
	if err != nil {
		return err
	}
	var curAmount *int64
	if current != nil {
		curAmount = &current.Amount
	}
	if equalPtr(curAmount, line.Amount) {
		return nil
	}
	if line.Amount == nil {
		err = q.DeleteCustomerLowBalanceLine(ctx, gen.DeleteCustomerLowBalanceLineParams{MerchantID: merchantID, CustomerID: customer, Currency: string(line.Currency)})
	} else {
		err = q.UpsertCustomerLowBalanceLine(ctx, gen.UpsertCustomerLowBalanceLineParams{
			MerchantID: merchantID, CustomerID: customer, Currency: string(line.Currency), Amount: *line.Amount, Now: now,
		})
	}
	if err != nil {
		return err
	}
	return db.MarkBalanceChanged(ctx, q, merchantID, customer, string(line.Currency), false, true)
}

func equalPtr[T comparable](a, b *T) bool {
	return (a == nil) == (b == nil) && (a == nil || *a == *b)
}

// ValidateLowBalanceLine refuses a negative amount; param prefixes the
// refused field's name.
func ValidateLowBalanceLine(line billing.LowBalanceLine, param string) error {
	if line.Amount != nil && *line.Amount < 0 {
		return apperr.Invalidf("amount must be nonnegative").WithParam(param + "amount")
	}
	return nil
}

// enqueueBalanceEvent writes one host event per alert episode.
func enqueueBalanceEvent(ctx context.Context, q *gen.Queries, merchantID uuid.UUID, eventType billing.HostEventType, event billing.BalanceHostEvent, id uuid.UUID) error {
	data, err := json.Marshal(event)
	if err != nil {
		return err
	}
	currency := string(event.Currency)
	_, err = hostevents.Record(ctx, q, gen.RecordHostOutboxParams{
		MerchantID: merchantID, EventType: string(eventType), SubjectType: "customer", SubjectID: event.CustomerID.UUID(),
		Currency: &currency, OccurredAt: event.AsOf, Data: data,
		DedupeKey: fmt.Sprintf("%s:%s", eventType, id),
	})
	return err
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
