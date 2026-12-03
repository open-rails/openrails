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

// IsDue reports whether the renewal happening at now applies it: the
// subscription's first renewal on or after EffectiveAt.
func (c *ScheduledChange) IsDue(now time.Time) bool {
	return c != nil && !c.EffectiveAt.After(now)
}

// Same reports whether c and o are one change, or both none.
func (c *ScheduledChange) Same(o *ScheduledChange) bool {
	if c == nil || o == nil {
		return c == o
	}
	return c.FromPriceID == o.FromPriceID && c.PriceID == o.PriceID && c.EffectiveAt.Equal(o.EffectiveAt) && c.CreatedAt.Equal(o.CreatedAt) &&
		(c.Quantity == nil) == (o.Quantity == nil) && (c.Quantity == nil || *c.Quantity == *o.Quantity)
}

// View is the change on the wire.
func (c *ScheduledChange) View() *billing.ScheduledChange {
	if c == nil {
		return nil
	}
	out := &billing.ScheduledChange{
		PriceID: c.PublicPriceID, Quantity: c.Quantity, EffectiveAt: c.EffectiveAt.UTC(),
		Source: c.Source, CreatedAt: c.CreatedAt.UTC(),
	}
	if c.PriceMigrationID != nil {
		id := billing.PriceMigrationID(*c.PriceMigrationID)
		out.PriceMigrationID = &id
	}
	return out
}
