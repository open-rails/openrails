package money

import (
	"github.com/open-rails/openrails/internal/eventstore"
)

// UsageSettlement collects a sync's events, settled and refused, and the
// balances its failed items took from. The sync has the store take them
// before it commits.
type UsageSettlement struct {
	store   *eventstore.Store
	events  []eventstore.UsageEvent
	changed []UsageAccount
}

// NewUsageSettlement starts a sync's usage intake into store.
func NewUsageSettlement(store *eventstore.Store) *UsageSettlement {
	return &UsageSettlement{store: store}
}

// Changed are the balances the settled usage took from.
func (u *UsageSettlement) Changed() []UsageAccount { return u.changed }

// Events are the settled and refused events, in the order they settled.
func (u *UsageSettlement) Events() []eventstore.UsageEvent { return u.events }

// Refuse records an item the sync refused: the store keeps it, with its
// code, and counts it nowhere.
func (u *UsageSettlement) Refuse(e eventstore.UsageEvent) {
	e.Outcome = eventstore.UsageRefused
	u.events = append(u.events, e)
}
