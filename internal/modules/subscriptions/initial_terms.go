package subscriptions

import (
	"errors"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/modules/tax"
	"github.com/open-rails/openrails/internal/shared/calendarutil"
	"github.com/open-rails/openrails/internal/shared/moneyutil"
)

const (
	ItemMutationAdd    = "add"
	ItemMutationUpdate = "update"
)

// SubscriptionItemMutation freezes an immediate mid-cycle subscription item
// add or update (seat increase or add-on upgrade) on an active engine
// subscription.
type SubscriptionItemMutation struct {
	Action             string                  `json:"action"` // add | update
	ItemID             uuid.UUID               `json:"item_id"`
	IsPrimary          bool                    `json:"is_primary,omitempty"`
	FromPriceID        *uuid.UUID              `json:"from_price_id,omitempty"`
	FromProductID      *uuid.UUID              `json:"from_product_id,omitempty"`
	FromQuantity       *int                    `json:"from_quantity,omitempty"`
	TierGroup          *string                 `json:"tier_group,omitempty"`
	Subtotal           int64                   `json:"subtotal,string"`
	TaxAmount          int64                   `json:"tax_amount,omitempty,string"`
	TaxInclusiveAmount int64                   `json:"tax_inclusive_amount,omitempty,string"`
	TaxProvider        billing.TaxProvider     `json:"tax_provider,omitempty"`
	TaxProviderKey     *string                 `json:"tax_provider_key,omitempty"`
	TaxBehavior        *billing.TaxBehavior    `json:"tax_behavior,omitempty"`
	TaxValuation       *billing.TaxValuation   `json:"tax_valuation,omitempty"`
	TaxCalculationID   *string                 `json:"tax_calculation_id,omitempty"`
	TaxAddress         *billing.TaxAddress     `json:"tax_address,omitempty"`
	TaxExempt          billing.TaxExempt       `json:"tax_exempt,omitempty"`
	CustomerTaxID      *billing.TaxID          `json:"customer_tax_id,omitempty"`
	TaxLines           []tax.CalculatedTaxLine `json:"tax_lines,omitempty"`
	Reason             string                  `json:"reason,omitempty"`
}

// InitialMembershipTerms is the accepted local membership effect, persisted
// before provider submission. A schedule-only pending phase confers no new
// access; a free phase confers its declared access without recording money.
type InitialMembershipTerms struct {
	// Rail is the rail an invoice's agreement was paid on; Solana's wallet
	// authorization depends on it. A tier change or added seats leaves it
	// empty and keeps the saved-card requirements.
	Rail models.Rail `json:"rail,omitempty"`
	// RecurringIntervalHours freezes the ongoing cadence separately from an
	// initial prorated service period. Provider schedules require it.
	RecurringIntervalHours  *int       `json:"recurring_interval_hours,omitempty"`
	RecurringIntervalMonths *int       `json:"recurring_interval_months,omitempty"`
	CalendarAnchor          *time.Time `json:"calendar_anchor,omitempty"`
	CalendarAccessDefault   bool       `json:"calendar_access_default,omitempty"`

	CancelAfterInitial    bool                    `json:"cancel_after_initial,omitempty"`
	ProviderAccessDefault bool                    `json:"provider_access_default,omitempty"`
	AccessDurationHours   *int                    `json:"access_duration_hours"`
	CollectionPolicy      models.CollectionPolicy `json:"collection_policy"`
	SubscriptionID        uuid.UUID               `json:"subscription_id"`
	PaymentID             uuid.UUID               `json:"payment_id"`
	CustomerID            uuid.UUID               `json:"customer_id"`
	PSPID                 uuid.UUID               `json:"psp_id"`
	ProductID             uuid.UUID               `json:"product_id"`
	PriceID               uuid.UUID               `json:"price_id"`
	PaymentMethodID       uuid.UUID               `json:"payment_method_id"`
	// OwnCard: the membership keeps PaymentMethodID as its own card instead
	// of following its customer's default.
	OwnCard bool `json:"own_card,omitempty"`
	// AwaitingMethod preserves a paid invoice's membership when its card could
	// not be stored. It cannot renew until a recurring agreement is established.
	AwaitingMethod bool   `json:"awaiting_method,omitempty"`
	ProductName    string `json:"product_name"`
	// Quantity is the seats of a per-seat price, nil otherwise;
	// RecurringAmount is the unit price times Quantity.
	Quantity        *int      `json:"quantity,omitempty"`
	Amount          int64     `json:"amount,string"`
	CreditedAmount  int64     `json:"credited_amount,omitempty"`
	RecurringAmount int64     `json:"recurring_amount,string"`
	Currency        string    `json:"currency"`
	AcceptedAt      time.Time `json:"accepted_at"`
	PeriodStart     time.Time `json:"period_start"`
	PeriodEnd       time.Time `json:"period_end"`
	// Replaces is set on an engine tier upgrade: SubscriptionID is the existing
	// membership itself (a Successor names the one it would have created),
	// which mutates in place onto the new price, product, seats, and fresh
	// period [PeriodStart, PeriodEnd). Amount is the prorated charge (0 when
	// unused credit equals the new price) and RecurringAmount the new price
	// every renewal bills.
	Replaces *ReplacedMembership `json:"replaces,omitempty"`
	// Adds is set on a seat increase: SubscriptionID is the membership itself,
	// which keeps its period. Amount is the added seats' prorated charge for
	// [PeriodStart, PeriodEnd) and RecurringAmount every renewal's.
	Adds *AddedSeats `json:"adds,omitempty"`
	// ItemChange is set on an immediate mid-cycle subscription item add or
	// update on an active engine subscription.
	ItemChange *SubscriptionItemMutation `json:"item_change,omitempty"`
}

// AddedSeats freezes the membership a seat increase changes as the customer
// saw it: completion refuses if it moved since.
type AddedSeats struct {
	FromQuantity int `json:"from_quantity"`
}

// Changed is the existing membership this operation changes, if any.
func (t InitialMembershipTerms) Changed() (uuid.UUID, bool) {
	switch {
	case t.Replaces != nil:
		return t.Replaces.SubscriptionID, true
	case t.Adds != nil:
		return t.SubscriptionID, true
	case t.ItemChange != nil:
		return t.SubscriptionID, true
	}
	return uuid.Nil, false
}

// ReplacedMembership freezes the engine membership an upgrade supersedes as
// the customer saw it: completion refuses if it moved since.
type ReplacedMembership struct {
	SubscriptionID uuid.UUID `json:"subscription_id"`
	PriceID        uuid.UUID `json:"price_id"`
	PeriodEnd      time.Time `json:"period_end"`
	Credit         int64     `json:"credit,string"`
}

// Successor reports an engine upgrade recorded before upgrades kept their
// membership: it names the successor it would have created, and completes on
// the membership it replaces.
func (t InitialMembershipTerms) Successor() bool {
	return t.Replaces != nil && t.SubscriptionID != t.Replaces.SubscriptionID
}

// OperationKind tags the four distinct membership operations carried by
// InitialMembershipTerms.
type OperationKind string

const (
	OperationEnrollment OperationKind = "enrollment"
	OperationUpgrade    OperationKind = "upgrade"
	OperationSeatAdd    OperationKind = "seat_add"
	OperationItemChange OperationKind = "item_change"
)

// MembershipOperation is a validated, single-purpose membership operation
// parsed from InitialMembershipTerms.
type MembershipOperation interface {
	Kind() OperationKind
	Validate() error
}

// EnrollmentTerms is a new subscription enrollment (engine, provider, or Solana).
type EnrollmentTerms struct {
	Base InitialMembershipTerms
}

func (EnrollmentTerms) Kind() OperationKind { return OperationEnrollment }

// UpgradeTerms is an in-place engine tier upgrade replacing an existing period.
type UpgradeTerms struct {
	Base     InitialMembershipTerms
	Replaces ReplacedMembership
}

func (UpgradeTerms) Kind() OperationKind { return OperationUpgrade }

// SeatAddTerms is a mid-cycle seat increase on an existing engine subscription.
type SeatAddTerms struct {
	Base InitialMembershipTerms
	Adds AddedSeats
}

func (SeatAddTerms) Kind() OperationKind { return OperationSeatAdd }

// ItemChangeTerms is an immediate mid-cycle subscription item add or update.
type ItemChangeTerms struct {
	Base       InitialMembershipTerms
	ItemChange SubscriptionItemMutation
}

func (ItemChangeTerms) Kind() OperationKind { return OperationItemChange }

// Membership is the subscription a completion creates or changes.
func (t InitialMembershipTerms) Membership() uuid.UUID {
	if id, ok := t.Changed(); ok {
		return id
	}
	return t.SubscriptionID
}

// ParseOperation classifies InitialMembershipTerms into one of the four
// mutually exclusive tagged operations (EnrollmentTerms, UpgradeTerms,
// SeatAddTerms, ItemChangeTerms).
func (t InitialMembershipTerms) ParseOperation() (MembershipOperation, error) {
	count := 0
	if t.Replaces != nil {
		count++
	}
	if t.Adds != nil {
		count++
	}
	if t.ItemChange != nil {
		count++
	}
	if count > 1 {
		return nil, errors.New("membership terms cannot combine multiple in-place change kinds")
	}
	switch {
	case t.Replaces != nil:
		return UpgradeTerms{Base: t, Replaces: *t.Replaces}, nil
	case t.Adds != nil:
		return SeatAddTerms{Base: t, Adds: *t.Adds}, nil
	case t.ItemChange != nil:
		return ItemChangeTerms{Base: t, ItemChange: *t.ItemChange}, nil
	default:
		return EnrollmentTerms{Base: t}, nil
	}
}

// Validate checks terms accepted now by dispatching to the tagged operation's validator.
func (t InitialMembershipTerms) Validate() error {
	op, err := t.ParseOperation()
	if err != nil {
		return err
	}
	return op.Validate()
}

// ValidateRecorded checks terms as an operation recorded them, allowing a
// previously-recorded Successor upgrade to complete on the membership it replaces.
func (t InitialMembershipTerms) ValidateRecorded() error {
	op, err := t.ParseOperation()
	if err != nil {
		return err
	}
	if u, ok := op.(UpgradeTerms); ok {
		return u.validate(true)
	}
	return op.Validate()
}

func (t InitialMembershipTerms) validateCommon(allowZeroEngineWithoutPM bool) error {
	if t.RecurringIntervalHours != nil && *t.RecurringIntervalHours <= 0 ||
		t.CollectionPolicy != models.CollectionPolicyEngine && t.RecurringIntervalHours == nil {
		return errors.New("accepted provider enrollment requires its recurring cadence")
	}
	if t.Rail != models.RailSolana {
		if err := moneyutil.RequireFiatCurrency(t.Currency); err != nil {
			return err
		}
	}
	if t.CancelAfterInitial && t.CollectionPolicy != models.CollectionPolicyEngine {
		return errors.New("non-renewing invoice requires engine collection without a provider schedule")
	}
	if err := validateAccessChoice(t.AccessDurationHours, t.ProviderAccessDefault); err != nil {
		return err
	}
	if t.OwnCard && t.PaymentMethodID == uuid.Nil {
		return errors.New("an own card needs its payment method")
	}
	needsEnginePM := t.CollectionPolicy == models.CollectionPolicyEngine && !t.AwaitingMethod && t.Rail != models.RailSolana && !allowZeroEngineWithoutPM
	if !t.CollectionPolicy.Valid() || t.SubscriptionID == uuid.Nil || t.CustomerID == uuid.Nil || t.PSPID == uuid.Nil ||
		t.ProductID == uuid.Nil || t.PriceID == uuid.Nil || (needsEnginePM && t.PaymentMethodID == uuid.Nil) ||
		t.AcceptedAt.IsZero() || t.PeriodStart.IsZero() || !t.PeriodEnd.After(t.PeriodStart) || t.Amount < 0 || t.RecurringAmount < 0 {
		return errors.New("initial membership terms are incomplete")
	}
	for _, instant := range []time.Time{t.AcceptedAt, t.PeriodStart, t.PeriodEnd} {
		if !instant.Equal(instant.Truncate(time.Microsecond)) {
			return errors.New("initial membership instants must have PostgreSQL microsecond precision")
		}
	}
	if t.Quantity != nil && (*t.Quantity < 1 || t.CollectionPolicy != models.CollectionPolicyEngine) || t.RecurringAmount%int64(SeatCount(t.Quantity)) != 0 {
		return errors.New("initial membership quantity contradicts its recurring amount")
	}
	if t.Currency != strings.ToUpper(strings.TrimSpace(t.Currency)) || (t.Amount > 0) != (t.PaymentID != uuid.Nil) {
		return errors.New("initial membership phase contradicts its accepted payment")
	}
	if t.Rail != models.RailSolana {
		if _, err := moneyutil.NativeToRailMinorExact(t.Currency, t.Amount); err != nil {
			return err
		}
		if _, err := moneyutil.NativeToRailMinorExact(t.Currency, t.RecurringAmount); err != nil {
			return err
		}
	}
	return nil
}

func (t InitialMembershipTerms) validateCalendarCadence(forItemChange bool) error {
	if t.RecurringIntervalMonths == nil {
		if t.CalendarAnchor != nil || t.CalendarAccessDefault {
			return errors.New("calendar anchor requires a calendar cadence")
		}
		return nil
	}
	if forItemChange {
		if t.RecurringIntervalHours != nil || *t.RecurringIntervalMonths <= 0 || *t.RecurringIntervalMonths > 1200 {
			return errors.New("item change calendar cadence is invalid")
		}
		return nil
	}
	if t.RecurringIntervalHours != nil || t.CollectionPolicy != models.CollectionPolicyEngine || t.Rail == models.RailSolana || t.CalendarAnchor == nil || t.Adds != nil {
		return errors.New("calendar enrollment requires its original engine schedule")
	}
	end, err := calendarutil.NextBoundary(*t.CalendarAnchor, t.PeriodStart, *t.RecurringIntervalMonths)
	if err != nil || !end.Equal(t.PeriodEnd) {
		return errors.New("calendar enrollment contradicts its original anchor")
	}
	if t.CalendarAccessDefault && (t.AccessDurationHours == nil || *t.AccessDurationHours != int(t.PeriodEnd.Sub(t.PeriodStart)/time.Hour)) {
		return errors.New("calendar enrollment access does not match its accepted period")
	}
	return nil
}

// Validate checks a new subscription enrollment.
func (e EnrollmentTerms) Validate() error {
	t := e.Base
	if err := t.validateCalendarCadence(false); err != nil {
		return err
	}
	if t.Rail == models.RailSolana {
		if t.CollectionPolicy != models.CollectionPolicyEngine || t.PaymentMethodID != uuid.Nil || t.AwaitingMethod || t.RecurringIntervalHours == nil || t.RecurringAmount <= 0 {
			return errors.New("Solana enrollment requires its paid wallet authorization")
		}
		if err := moneyutil.ValidateCurrency(t.Currency); err != nil {
			return err
		}
	}
	if t.AwaitingMethod && (t.CollectionPolicy != models.CollectionPolicyEngine || t.PaymentMethodID != uuid.Nil) {
		return errors.New("awaiting method requires a paid engine invoice without a saved card")
	}
	return t.validateCommon(false)
}

// Validate checks an in-place engine tier upgrade.
func (u UpgradeTerms) Validate() error {
	return u.validate(false)
}

func (u UpgradeTerms) validate(allowSuccessor bool) error {
	t, r := u.Base, u.Replaces
	if !allowSuccessor && t.SubscriptionID != r.SubscriptionID {
		return errors.New("engine upgrade terms must keep the membership they upgrade")
	}
	if t.Rail == models.RailSolana {
		return errors.New("Solana enrollment requires its paid wallet authorization")
	}
	if t.AwaitingMethod {
		return errors.New("awaiting method requires a paid engine invoice without a saved card")
	}
	if err := t.validateCalendarCadence(false); err != nil {
		return err
	}
	if err := t.validateCommon(false); err != nil {
		return err
	}
	total := t.Amount + t.CreditedAmount
	if t.CollectionPolicy != models.CollectionPolicyEngine || r.SubscriptionID == uuid.Nil ||
		(t.Successor() && total <= 0) ||
		r.PriceID == uuid.Nil || r.PriceID == t.PriceID ||
		!r.PeriodEnd.After(t.AcceptedAt) || !r.PeriodEnd.Equal(r.PeriodEnd.Truncate(time.Microsecond)) ||
		t.Amount < 0 || t.CreditedAmount < 0 || r.Credit < 0 || total+r.Credit != t.RecurringAmount {
		return errors.New("engine upgrade terms contradict the membership they replace")
	}
	return nil
}

// Validate checks a mid-cycle seat increase on an engine subscription.
func (s SeatAddTerms) Validate() error {
	t, a := s.Base, s.Adds
	if t.Rail == models.RailSolana {
		return errors.New("Solana enrollment requires its paid wallet authorization")
	}
	if t.AwaitingMethod {
		return errors.New("awaiting method requires a paid engine invoice without a saved card")
	}
	if err := t.validateCalendarCadence(false); err != nil {
		return err
	}
	if err := t.validateCommon(false); err != nil {
		return err
	}
	if t.Quantity == nil {
		return errors.New("seat increase terms name no seats")
	}
	added, err := Seats(t.UnitAmount(), *t.Quantity-a.FromQuantity)
	total := t.Amount + t.CreditedAmount
	if t.CollectionPolicy != models.CollectionPolicyEngine || t.CancelAfterInitial ||
		a.FromQuantity < 1 || a.FromQuantity >= *t.Quantity || err != nil ||
		t.Amount < 0 || t.CreditedAmount < 0 || total <= 0 || total > added {
		return errors.New("seat increase terms contradict the membership they change")
	}
	return nil
}

// Validate checks an immediate mid-cycle subscription item add or update.
func (c ItemChangeTerms) Validate() error {
	t, m := c.Base, c.ItemChange
	if t.Rail == models.RailSolana {
		return errors.New("Solana enrollment requires its paid wallet authorization")
	}
	if t.AwaitingMethod {
		return errors.New("awaiting method requires a paid engine invoice without a saved card")
	}
	if err := t.validateCalendarCadence(true); err != nil {
		return err
	}
	if err := t.validateCommon(t.Amount == 0); err != nil {
		return err
	}
	if t.CollectionPolicy != models.CollectionPolicyEngine || t.CancelAfterInitial || m.ItemID == uuid.Nil ||
		(m.Action != ItemMutationAdd && m.Action != ItemMutationUpdate) ||
		m.Subtotal < 0 || m.TaxAmount < 0 || m.TaxInclusiveAmount < 0 || t.Amount != m.Subtotal+m.TaxAmount {
		return errors.New("subscription item change terms are invalid")
	}
	if m.Action == ItemMutationUpdate && (m.FromPriceID == nil || *m.FromPriceID == uuid.Nil || m.FromProductID == nil || *m.FromProductID == uuid.Nil) {
		return errors.New("subscription item update terms require prior item price and product")
	}
	return nil
}

// UnitAmount is the price of one seat.
func (t InitialMembershipTerms) UnitAmount() int64 {
	return t.RecurringAmount / int64(SeatCount(t.Quantity))
}
