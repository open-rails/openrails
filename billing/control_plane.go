package billing

import (
	"errors"
	"time"

	"github.com/open-rails/openrails/catalog"
)

// Control-plane vocabulary: the operations the standalone server (package
// server) offers a hosted product (merchant provisioning, the merchant
// directory, fleet aggregates and retirement).

// MerchantGroupPersona and CustomerGroupPersona are the AuthKit group personas
// of merchant and customer permission groups. A customer's group ID is the
// customer's user ID.
const (
	MerchantGroupPersona = "merchant"
	CustomerGroupPersona = "customer"
)

var (
	// ErrPermissionRequired: the caller lacks the permission on the merchant.
	ErrPermissionRequired = errors.New("merchant permission required")
	// ErrMerchantUnresolved: no merchant answers to the reference.
	ErrMerchantUnresolved = errors.New("merchant identity unresolved")
	// ErrMerchantNotFound: no merchant has the id.
	ErrMerchantNotFound = errors.New("merchants: merchant not found")
	// ErrInvalidMerchantName: the name breaks the merchant name rule.
	ErrInvalidMerchantName = errors.New("merchants: invalid merchant name")
	// ErrRenamesDisabled: the server's naming policy forbids renames.
	ErrRenamesDisabled = errors.New("merchants: merchant renames are disabled")
	// ErrInvalidMerchantSlug wraps the slug validation detail.
	ErrInvalidMerchantSlug = errors.New("control plane provision: invalid slug")
	// ErrMerchantNameTaken: another live merchant holds the name.
	ErrMerchantNameTaken = errors.New("merchants: merchant name is taken")
	// ErrMerchantSlugReserved: a user claimed a reserved name or one outside
	// the creation pattern.
	ErrMerchantSlugReserved = errors.New("controlplane: merchant slug is reserved")
	// ErrMerchantCreationRefused is the admission gate's refusal; the
	// standard gate's reasons below wrap it.
	ErrMerchantCreationRefused               = errors.New("controlplane: merchant creation refused")
	ErrMerchantCreationEmailUnverified       = errors.New("merchant creation requires a verified email")
	ErrMerchantCreationPaymentMethodRequired = errors.New("merchant creation beyond the free allowance requires a payment method on file")
	// ErrMerchantGroupDeletionPending: a merchant is deleted but its
	// permission group is not yet; CompletePendingGroupDeletions retries it.
	ErrMerchantGroupDeletionPending = errors.New("merchants: deleted merchant's permission group deletion pending")
)

// ProvisionMerchantParams provisions a merchant by name.
type ProvisionMerchantParams struct {
	// Slug is the merchant name to claim.
	Slug string
	// Environment is the book environment: live (default) or test.
	Environment MerchantEnvironment
	// DisplayName, when set, names the books created by the claim. An operator
	// (no OwnerUserID) can name existing books, and the original owner can
	// finish an interrupted claim by retrying the same request.
	DisplayName string
	// OwnerUserID becomes the new merchant group's owner, only when this call
	// creates the merchant; an existing merchant's roles are never touched. A
	// user claim answers to the declared creation policy.
	OwnerUserID string
}

// ProvisionMerchantResult reports what ProvisionMerchant ensured.
type ProvisionMerchantResult struct {
	MerchantID MerchantID
	// Environment is the provisioned book's environment (live or test).
	Environment MerchantEnvironment
	// PairedMerchantID is the paired twin book's ID when paired.
	PairedMerchantID *MerchantID
	// GroupID is the merchant permission group's AuthKit ID; empty for an
	// existing merchant without one.
	GroupID string
	// Created reports whether this call claimed the name.
	Created bool
}

// MerchantStatus is a merchant's directory state.
type MerchantStatus string

const (
	MerchantActive MerchantStatus = "active"
	// MerchantDeleted is soft-deleted: off the default lists, its
	// credentials resolve nothing, its records kept.
	MerchantDeleted MerchantStatus = "deleted"
)

// Merchant is one merchant of the operator's directory.
type Merchant struct {
	ID               MerchantID          `json:"id"`
	Slug             string              `json:"slug"`
	Environment      MerchantEnvironment `json:"environment"`
	PairedMerchantID *MerchantID         `json:"paired_merchant_id"`
	DisplayName      *string             `json:"display_name"`
	Status           MerchantStatus      `json:"status"`
	// CustomerAccountMode is isolated (default) or shared.
	CustomerAccountMode CustomerAccountMode `json:"customer_account_mode,omitempty"`
	// RailsArmed is the distinct rails of its live PSPs, as declared.
	RailsArmed    []Rail     `json:"rails_armed"`
	LastPaymentAt *time.Time `json:"last_payment_at"`
	CreatedAt     time.Time  `json:"created_at"`
	UpdatedAt     time.Time  `json:"updated_at"`
	DeletedAt     *time.Time `json:"deleted_at"`
}

// MerchantListParams pages the operator's directory, newest first.
type MerchantListParams struct {
	PageRequest
	// Statuses filters by status; empty lists active merchants.
	Statuses []MerchantStatus
	// Query matches part of a merchant's current name.
	Query string
}

// MerchantRef is a merchant's directory identity.
type MerchantRef struct {
	ID               MerchantID          `json:"id"`
	Slug             string              `json:"slug"`
	Environment      MerchantEnvironment `json:"environment"`
	PairedMerchantID *MerchantID         `json:"paired_merchant_id"`
	DisplayName      string              `json:"display_name"`
}

// UserMerchant is a merchant a user may act on: the role they hold
// (owner, support or viewer; custom for an issuer's permissions that match
// no role) and its permissions.
type UserMerchant struct {
	ID               MerchantID          `json:"id"`
	Slug             string              `json:"slug"`
	Environment      MerchantEnvironment `json:"environment"`
	PairedMerchantID *MerchantID         `json:"paired_merchant_id"`
	DisplayName      string              `json:"display_name"`
	Role             string              `json:"role"`
	Permissions      []string            `json:"permissions"`
}

// FleetMerchantFunnel counts merchants by lifecycle stage: provisioned, armed
// (live PSP declared), first revenue, active in the window.
type FleetMerchantFunnel struct {
	Total         int64 `json:"total"`
	Armed         int64 `json:"armed"`
	FirstRevenue  int64 `json:"first_revenue"`
	ActiveRevenue int64 `json:"active_revenue"`
}

// FleetCurrencyRevenue is one currency's settled window volume, in the
// currency's native units as an exact decimal string.
type FleetCurrencyRevenue struct {
	Currency      catalog.Currency `json:"currency"`
	Payments      int64            `json:"payments"`
	SettledAmount catalog.Decimal  `json:"settled_amount"`
}

// FleetRailHealth is one rail's approved and declined charge attempts and
// chargebacks across the window.
type FleetRailHealth struct {
	Rail        Rail  `json:"rail"`
	Succeeded   int64 `json:"succeeded"`
	Failed      int64 `json:"failed"`
	Chargebacks int64 `json:"chargebacks"`
}

// FleetMRR is one currency's monthly-normalized recurring run rate.
type FleetMRR struct {
	Currency      catalog.Currency `json:"currency"`
	Subscriptions int64            `json:"subscriptions"`
	MonthlyAmount catalog.Decimal  `json:"monthly_amount"`
}

// FleetSnapshot is one operator snapshot of the hosted fleet.
type FleetSnapshot struct {
	WindowDays int                    `json:"window_days"`
	Merchants  FleetMerchantFunnel    `json:"merchants"`
	Revenue    []FleetCurrencyRevenue `json:"revenue"`
	Rails      []FleetRailHealth      `json:"rails"`
	MRR        []FleetMRR             `json:"mrr"`
}

// FleetWeeklyPoint is one week's fleet movement; quiet weeks are zero-filled.
type FleetWeeklyPoint struct {
	WeekStart             time.Time `json:"week_start"`
	NewMerchants          int64     `json:"new_merchants"`
	ActiveMerchants       int64     `json:"active_merchants"`
	CanceledSubscriptions int64     `json:"canceled_subscriptions"`
}

// FleetWeeklyVolume is one week's settled sale volume in one currency.
type FleetWeeklyVolume struct {
	WeekStart     time.Time        `json:"week_start"`
	Currency      catalog.Currency `json:"currency"`
	Payments      int64            `json:"payments"`
	SettledAmount catalog.Decimal  `json:"settled_amount"`
}

// FleetSeries is the windowed weekly trend series of the hosted fleet.
type FleetSeries struct {
	Weeks  int                 `json:"weeks"`
	Points []FleetWeeklyPoint  `json:"points"`
	Volume []FleetWeeklyVolume `json:"volume"`
}

// UnusedMerchantCursor is the keyset position after an unused merchant.
type UnusedMerchantCursor struct {
	CreatedAt  time.Time
	MerchantID MerchantID
}

// UnusedMerchantListParams pages live, group-bound, unreserved merchants
// created before CreatedBefore that never used OpenRails (no customers,
// payments, subscriptions, PSPs or catalog), oldest first.
type UnusedMerchantListParams struct {
	CreatedBefore time.Time
	After         *UnusedMerchantCursor
	// Limit is the page size, 1..500.
	Limit int
}

// UnusedMerchant is a merchant that never used OpenRails.
type UnusedMerchant struct {
	MerchantID MerchantID
	Slug       string
	GroupID    string
	CreatedAt  time.Time
}

// UnusedMerchantPage is one keyset page; Next is nil at the end.
type UnusedMerchantPage struct {
	Merchants []UnusedMerchant
	Next      *UnusedMerchantCursor
}

// UnusedMerchantRefusal names why a merchant was not deleted as unused.
type UnusedMerchantRefusal string

const (
	UnusedMerchantRefusedNotLive       UnusedMerchantRefusal = "not_live"
	UnusedMerchantRefusedGroupMismatch UnusedMerchantRefusal = "group_mismatch"
	UnusedMerchantRefusedReserved      UnusedMerchantRefusal = "reserved"
	UnusedMerchantRefusedUsed          UnusedMerchantRefusal = "used"
)

// UnusedMerchantDeletion reports one deletion of an unused merchant: Deleted
// once its deletion is committed, Refusal otherwise.
type UnusedMerchantDeletion struct {
	Deleted bool
	Refusal UnusedMerchantRefusal
}

// MerchantPurgeInventory is what purging a merchant would destroy: row
// counts and the names of its configuration documents, never a copy of
// either. It restores nothing. PurgeMerchantParams types back its ID,
// TotalRows and ConfirmPhrase.
type MerchantPurgeInventory struct {
	ID         RunID          `json:"id"`
	MerchantID MerchantID     `json:"merchant_id"`
	Name       string         `json:"name"`
	RowCounts  map[string]int `json:"row_counts"`
	TotalRows  int            `json:"total_rows"`
	// Documents are the merchant's Vault configuration documents, which the
	// purge's cleanup job deletes.
	Documents []string `json:"documents"`
	// NotCaptured is what neither the inventory nor anything else brings back.
	NotCaptured   []string `json:"not_captured"`
	ConfirmPhrase string   `json:"confirm_phrase"`
}

// PurgeMerchantParams confirms a purge with the inventory the operator read.
type PurgeMerchantParams struct {
	InventoryID   RunID
	ExpectRows    int
	ConfirmPhrase string
	// Actor is who purges, recorded on the purge's maintenance run.
	Actor string
}

// MerchantPurge is a committed purge: its maintenance run, the rows it deleted
// and whether a job was queued to delete its Vault configuration.
type MerchantPurge struct {
	RunID         RunID `json:"run_id"`
	Rows          int   `json:"rows"`
	CleanupQueued bool  `json:"cleanup_queued"`
}

// A hosted product's user model, served on the server's Go API: the
// signed-in user's merchants and the merchant's name. The JSON names are the
// ones its own routes answer with.

// CreateMerchantParams creates a merchant the signed-in user owns.
type CreateMerchantParams struct {
	Name        string `json:"name"`
	DisplayName string `json:"display_name"`
}

// MerchantName is a merchant's name, as a rename leaves it.
type MerchantName struct {
	ID   MerchantID `json:"id"`
	Name string     `json:"name"`
}

// RenameMerchantParams renames the merchant; its former name resolves
// nothing.
type RenameMerchantParams struct {
	Name string `json:"name"`
}
