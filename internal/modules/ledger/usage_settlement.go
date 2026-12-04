package ledger

import (
	"github.com/google/uuid"

	"github.com/open-rails/openrails/internal/eventstore"
)

// UsageSettlement collects an intake's events, settled and refused, and the
// balances its failed items took from. Intake has the store take them before
// it commits. id is the attempt's own, minted when it starts.
type UsageSettlement struct {
	id      uuid.UUID
	store   *eventstore.Store
	events  []eventstore.UsageEvent
	changed []UsageAccount
	// stored are the sync's events an earlier attempt already stored, as
	// their copies hold them.
	stored map[uuid.UUID]eventstore.UsageEvent
}

// NewUsageSettlement starts one attempt of an intake into store.
func NewUsageSettlement(store *eventstore.Store) *UsageSettlement {
	return &UsageSettlement{id: uuid.Must(uuid.NewV7()), store: store}
}

// Changed are the balances the settled usage took from.
func (u *UsageSettlement) Changed() []UsageAccount { return u.changed }

// Events are the settled and refused events, in the order they settled.
func (u *UsageSettlement) Events() []eventstore.UsageEvent { return u.events }

// SetStored records the sync's events an earlier attempt already stored:
// intake reckons a failed item's grace without them, and charges what their
// copy says.
func (u *UsageSettlement) SetStored(stored map[uuid.UUID]eventstore.UsageEvent) { u.stored = stored }

// Stored are the sync's events an earlier attempt already stored.
func (u *UsageSettlement) Stored() map[uuid.UUID]eventstore.UsageEvent { return u.stored }

// Refuse records an item the sync refused: the store keeps it, with its
// code, and counts it nowhere.
func (u *UsageSettlement) Refuse(e eventstore.UsageEvent) {
	e.Outcome = eventstore.UsageRefused
	u.events = append(u.events, e)
}
