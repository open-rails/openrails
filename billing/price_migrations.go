package billing

import (
	"time"

	"github.com/google/uuid"
)

// PriceMigrationID names one price migration (pmig_).
type PriceMigrationID uuid.UUID

const priceMigrationIDPrefix = "pmig_"

func ParsePriceMigrationID(s string) (PriceMigrationID, error) {
	u, err := parsePrefixedID("price migration", priceMigrationIDPrefix, s)
	return PriceMigrationID(u), err
}

func (id PriceMigrationID) UUID() uuid.UUID { return uuid.UUID(id) }
func (id PriceMigrationID) IsZero() bool    { return uuid.UUID(id) == uuid.Nil }
func (id PriceMigrationID) String() string {
	return formatPrefixedID(priceMigrationIDPrefix, uuid.UUID(id))
}
func (id PriceMigrationID) MarshalText() ([]byte, error) { return []byte(id.String()), nil }
func (id *PriceMigrationID) UnmarshalText(text []byte) error {
	parsed, err := ParsePriceMigrationID(string(text))
	*id = parsed
	return err
}

// ScheduledChangeSource is what scheduled a subscription's change.
type ScheduledChangeSource string

const (
	// ScheduledChangeChange is a customer's or staff's tier or seat change
	// waiting for the renewal.
	ScheduledChangeChange ScheduledChangeSource = "change"
	// ScheduledChangeMigration is a price migration's move, computed from its
	// rule.
	ScheduledChangeMigration ScheduledChangeSource = "migration"
)

// ScheduledChange is the one change waiting for a subscription's renewal: a
// price, a seat count, or both. It applies at the first renewal on or after
// EffectiveAt and charges nothing before then. A change back to the
// subscription's current price and seats removes it. A customer's or staff's
// own change comes first: a price migration moves the subscription once none
// is pending.
type ScheduledChange struct {
	// PriceID is the price billed from then on; a seat change keeps the
	// subscription's.
	PriceID PriceID `json:"price_id"`
	// Quantity is the seats from then on; null keeps the subscription's.
	Quantity    *int                  `json:"quantity"`
	EffectiveAt time.Time             `json:"effective_at"`
	Source      ScheduledChangeSource `json:"source"`
	// PriceMigrationID is set when Source is migration.
	PriceMigrationID *PriceMigrationID `json:"price_migration_id"`
	CreatedAt        time.Time         `json:"created_at"`
	// Price and Product describe PriceID; the customer's own routes fill them.
	Price   *Price          `json:"price,omitempty"`
	Product *ProductSummary `json:"product,omitempty"`
}

// PriceMigration is a rule moving the subscribers of one price, or of every
// version of a price key but the target, to another price. Each subscription
// created by CreatedAt moves at its first renewal on or after EffectiveAt,
// and on or after NoticeEndsAt when set; nothing is prorated or charged
// early. Its counts are computed when read.
type PriceMigration struct {
	ID PriceMigrationID `json:"id"`
	// FromPriceID is the price whose subscribers move; or ProductKey and
	// PriceKey: every version of that price but ToPriceID that existed at
	// CreatedAt.
	FromPriceID *PriceID  `json:"from_price_id"`
	ProductKey  *string   `json:"product_key"`
	PriceKey    *string   `json:"price_key"`
	ToPriceID   PriceID   `json:"to_price_id"`
	EffectiveAt time.Time `json:"effective_at"`
	// NoticeEndsAt is set when the move raises what a source's subscribers
	// pay per unit of time and short notice was not acknowledged: the end of
	// the merchant's notice window from CreatedAt, before which no one moves.
	NoticeEndsAt            *time.Time `json:"notice_ends_at"`
	AcknowledgedShortNotice bool       `json:"acknowledged_short_notice"`
	// Matched is the moves counted below. Scheduled wait for their renewal
	// (or for a change of the subscription's own); Pushed are carried by a
	// Stripe schedule switching at period end; Blocked cannot be made from
	// OpenRails; Applied were made; Canceled stopped with the migration.
	Matched    int        `json:"matched"`
	Scheduled  int        `json:"scheduled"`
	Pushed     int        `json:"pushed"`
	Applied    int        `json:"applied"`
	Canceled   int        `json:"canceled"`
	Blocked    int        `json:"blocked"`
	CreatedAt  time.Time  `json:"created_at"`
	CanceledAt *time.Time `json:"canceled_at"`
	// Warnings, on the answer that created it, are what it could not do: a
	// source still on sale. Empty otherwise.
	Warnings []string `json:"warnings"`
}

// CreatePriceMigrationParams names the subscribers to move and where.
type CreatePriceMigrationParams struct {
	// FromPriceID moves one price's subscribers.
	FromPriceID PriceID `json:"from_price_id,omitzero"`
	// ProductKey and PriceKey instead move every version of that price but
	// ToPriceID.
	ProductKey string `json:"product_key,omitempty"`
	PriceKey   string `json:"price_key,omitempty"`
	// ToPriceID, a recurring price, is required to create. A preview by key
	// may omit it: it then counts the key's subscribers before the version
	// they move to exists.
	ToPriceID PriceID `json:"to_price_id,omitzero"`
	// EffectiveAt omitted moves each subscription at its next renewal.
	EffectiveAt time.Time `json:"effective_at,omitzero"`
	// AcknowledgeShortNotice moves subscribers whose cost per unit of time
	// (amount × the seats a renewal bills, over the cadence) rises without
	// waiting for the merchant's notice window from now.
	AcknowledgeShortNotice bool `json:"acknowledge_short_notice,omitempty"`
	// ArchiveSource archives FromPriceID (or the key's current version, when
	// ToPriceID is another price) so it stops selling; default true.
	ArchiveSource *bool `json:"archive_source,omitempty"`
}

// PriceMigrationRailCounts is one rail's subscribers: Auto move at renewal
// (or by a push), RequiresAction are blocked.
type PriceMigrationRailCounts struct {
	Auto           int `json:"auto"`
	RequiresAction int `json:"requires_action"`
}

// PriceMigrationPreview is what creating the migration would do, with
// nothing written, for every subscriber.
type PriceMigrationPreview struct {
	ToPriceID    *PriceID                             `json:"to_price_id"`
	EffectiveAt  time.Time                            `json:"effective_at"`
	NoticeEndsAt *time.Time                           `json:"notice_ends_at"`
	Matched      int                                  `json:"matched"`
	Scheduled    int                                  `json:"scheduled"`
	Blocked      int                                  `json:"blocked"`
	ByRail       map[string]*PriceMigrationRailCounts `json:"by_rail"`
}

// PriceMigrationCancel reports a canceled migration: Canceled moves stopped.
// A pushed Stripe schedule carrying its move's key is released by OpenRails;
// any other pushed Stripe subscription is in RailReleaseRequired: release its
// schedule in Stripe, or the price still changes at period end.
type PriceMigrationCancel struct {
	PriceMigration      PriceMigration   `json:"price_migration"`
	Canceled            int              `json:"canceled"`
	RailReleaseRequired []SubscriptionID `json:"rail_release_required"`
}

// PriceMigrationListParams filters the merchant's migrations, newest first.
type PriceMigrationListParams struct {
	PageRequest
	// IDs instead reads 1 to MaxBatchItems named migrations in one page.
	IDs []PriceMigrationID `form:"ids,comma"`
	// ProductKey and PriceKey keep the migrations of that price key.
	ProductKey string `form:"product_key"`
	PriceKey   string `form:"price_key"`
}
