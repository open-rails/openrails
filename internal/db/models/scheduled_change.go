package models

import (
	"time"

	"github.com/google/uuid"

	"github.com/open-rails/openrails/billing"
)

// ScheduledChange is one subscription's change waiting for its renewal: its
// own (its pending_ columns, Source change) or a price migration's move
// computed from its rule (Source migration). It applies at the first renewal
// on or after EffectiveAt while the subscription still bills FromPriceID.
type ScheduledChange struct {
	FromPriceID      uuid.UUID
	PriceID          uuid.UUID
	PublicPriceID    billing.PriceID
	Quantity         *int
	EffectiveAt      time.Time
	Source           billing.ScheduledChangeSource
	PriceMigrationID *uuid.UUID
	CreatedAt        time.Time
}

// IsDue reports whether the renewal of the period starting at periodStart
// applies it: a period already due when it was made keeps its old terms.
func (c *ScheduledChange) IsDue(periodStart time.Time) bool {
	return c != nil && !c.EffectiveAt.After(periodStart)
}

// Same reports whether c and o are one change, or both none: a pending
// change is named by when it was scheduled.
func (c *ScheduledChange) Same(o *ScheduledChange) bool {
	return c == o || c != nil && o != nil && c.CreatedAt.Equal(o.CreatedAt)
}

// View is the change on the wire.
func (c *ScheduledChange) View() *billing.ScheduledChange {
	if c == nil {
		return nil
	}
	out := &billing.ScheduledChange{
		PriceID: c.PublicPriceID, Quantity: c.Quantity, EffectiveAt: c.EffectiveAt,
		Source: c.Source, CreatedAt: c.CreatedAt,
	}
	if c.PriceMigrationID != nil {
		id := billing.PriceMigrationID(*c.PriceMigrationID)
		out.PriceMigrationID = &id
	}
	return out
}
