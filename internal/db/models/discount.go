package models

import (
	"github.com/google/uuid"
	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/catalog"
	"github.com/open-rails/openrails/internal/shared/moneyutil"
)

// DiscountSnapshot is the native-unit stored representation of a discount
// frozen onto an invoice or renewal payload (invoices.discount_snapshot).
// Fixed amounts are stored in native currency units, never catalog.Decimal.
type DiscountSnapshot struct {
	DiscountID     uuid.UUID  `json:"discount_id"`
	DiscountCodeID *uuid.UUID `json:"discount_code_id,omitempty"`
	Code           *string    `json:"code,omitempty"`
	Name           string     `json:"name"`
	Kind           string     `json:"kind"`
	PercentBps     *int       `json:"percent_bps,omitempty"`
	Amount         *int64     `json:"amount,omitempty,string"`
	Currency       *string    `json:"currency,omitempty"`
	Duration       string     `json:"duration"`
	DurationCycles *int       `json:"duration_cycles,omitempty"`
}

// Wire converts the stored snapshot to its wire representation using money.
func (s *DiscountSnapshot) Wire(money *moneyutil.Wire) *billing.DiscountSnapshot {
	if s == nil {
		return nil
	}
	out := &billing.DiscountSnapshot{
		DiscountID:     billing.DiscountID(s.DiscountID),
		Code:           s.Code,
		Name:           s.Name,
		Kind:           billing.DiscountKind(s.Kind),
		PercentBps:     s.PercentBps,
		Duration:       billing.DiscountDuration(s.Duration),
		DurationCycles: s.DurationCycles,
	}
	if s.DiscountCodeID != nil {
		id := billing.DiscountCodeID(*s.DiscountCodeID)
		out.DiscountCodeID = &id
	}
	if s.Amount != nil && s.Currency != nil {
		amt := money.Amount(*s.Amount, *s.Currency)
		cur := catalog.Currency(*s.Currency)
		out.Amount = &amt
		out.Currency = &cur
	}
	return out
}
