package money

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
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
	if v.owed, err = s.balances(q, bal.MerchantID).Owed(ctx, bal.CustomerID, bal.Currency); err != nil {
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
	event := billing.BalanceHostEvent{
		CustomerID: billing.CustomerID(change.CustomerID), Currency: catalog.Currency(change.Currency),
		AvailableAmount: bal.Available(), OwedAmount: view.owed, AccrualRatePerHour: view.accrualRate,
		LowBalanceAmount: p.line, AsOf: bal.AsOf, DepletesAt: p.depletesAt,
	}
	if err := tellBalanceAlerts(ctx, q, change, p, event); err != nil {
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
	return db.MarkBalanceChanged(ctx, q, mid.UUID(), customer.UUID(), currency)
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
		amounts, err := customerLowBalanceAmounts(ctx, s.db.Gen(ctx), mid.UUID(), customer.UUID())
		if err != nil {
			return err
		}
		for _, currency := range currencies {
			out = append(out, resolveLowBalanceLine(cfg, amounts, currency).effective(currency))
		}
		return nil
	})
	return out, err
}

// SetLowBalanceLinesTx updates a customer's alert settings under the caller's
// customer lock. A nil amount inherits the merchant's. Only changed currencies
// re-arm a low notice.
func SetLowBalanceLinesTx(ctx context.Context, q *gen.Queries, merchantID, customer uuid.UUID, lines []billing.LowBalanceLine) error {
	if len(lines) == 0 {
		return nil
	}
	amounts, err := customerLowBalanceAmounts(ctx, q, merchantID, customer)
	if err != nil {
		return err
	}
	var changed []string
	for _, line := range lines {
		currency := string(line.Currency)
		current, exists := amounts[currency]
		if line.Amount == nil {
			if !exists {
				continue
			}
			delete(amounts, currency)
		} else {
			if exists && current == *line.Amount {
				continue
			}
			if amounts == nil {
				amounts = make(map[string]int64)
			}
			amounts[currency] = *line.Amount
		}
		changed = append(changed, currency)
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
	for _, currency := range changed {
		if err := db.MarkBalanceChanged(ctx, q, merchantID, customer, currency); err != nil {
			return err
		}
	}
	return nil
}

// ValidateLowBalanceLine refuses a negative amount; param prefixes the
// refused field's name.
func ValidateLowBalanceLine(line billing.LowBalanceLine, param string) error {
	if line.Amount != nil && *line.Amount < 0 {
		return apperr.Invalidf("amount must be nonnegative").WithParam(param + "amount")
	}
	return nil
}

// tellBalanceAlerts tells the host, and the customer, of the balance alerts
// p finds open: an alert is open while the balance is at or under its line.
// Each is told once per generation, the balance's latest funding and the line
// it is judged at: a check while it stays open tells nothing again, and a
// funding re-arms both. Crossing both lines at once tells two host events and
// one depleted customer notice.
func tellBalanceAlerts(ctx context.Context, q *gen.Queries, change db.BalanceChange, p balanceProjection, event billing.BalanceHostEvent) error {
	if !p.low && !p.depleted {
		return nil
	}
	generation, err := q.LatestBalanceFunding(ctx, gen.LatestBalanceFundingParams{MerchantID: change.MerchantID, CustomerID: change.CustomerID, Currency: change.Currency})
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return err
	}
	var notice models.NotificationEventType
	var noticeID uuid.UUID
	tell := func(hostType billing.HostEventType, customerType models.NotificationEventType) error {
		key := fmt.Sprintf("%s:%s:%s:%s:%d", hostType, change.CustomerID, change.Currency, generation, p.line)
		told, err := q.NotificationFactExists(ctx, gen.NotificationFactExistsParams{MerchantID: change.MerchantID, ID: hostevents.ID(key)})
		if err != nil || told {
			return err
		}
		if err := enqueueBalanceEvent(ctx, q, change.MerchantID, hostType, event, key); err != nil {
			return err
		}
		at := time.Unix(0, 0)
		if generation != uuid.Nil {
			at = uuidutil.TimeOf(generation)
		}
		notice, noticeID = customerType, uuidutil.DerivedV7(at, uuidutil.DeterministicNamespace, uuidutil.Name("balance_alert", key))
		return nil
	}
	if p.low {
		if err := tell(billing.HostEventBalanceLow, models.NotificationBalanceLow); err != nil {
			return err
		}
	}
	if p.depleted {
		if err := tell(billing.HostEventBalanceDepleted, models.NotificationBalanceDepleted); err != nil {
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

// enqueueBalanceEvent writes one host event per alert, deduplicated by key.
func enqueueBalanceEvent(ctx context.Context, q *gen.Queries, merchantID uuid.UUID, eventType billing.HostEventType, event billing.BalanceHostEvent, key string) error {
	data, err := json.Marshal(event)
	if err != nil {
		return err
	}
	currency := string(event.Currency)
	return hostevents.Record(ctx, q, hostevents.Fact{
		MerchantID: merchantID, EventType: string(eventType), SubjectType: "customer", SubjectID: event.CustomerID.UUID(),
		Currency: &currency, OccurredAt: event.AsOf, Data: data, DedupeKey: key,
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
