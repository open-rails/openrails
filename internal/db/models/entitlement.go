package models

// AccessSourceType is where a product access window came from.
type AccessSourceType string

const (
	AccessSourcePurchase     AccessSourceType = "purchase"
	AccessSourceSubscription AccessSourceType = "subscription"
	AccessSourceGrace        AccessSourceType = "grace"
	// AccessSourceGrant is a free product grant: a comp, staff access, an
	// import or a migration.
	AccessSourceGrant AccessSourceType = "grant"
	// AccessSourceBookHistory is a closed historical access window declared by
	// a legacy book import.
	AccessSourceBookHistory AccessSourceType = "book_history"
)

// GrantReason says why a product was granted free.
type GrantReason string

const (
	GrantReasonComp      GrantReason = "comp"
	GrantReasonStaff     GrantReason = "staff"
	GrantReasonImport    GrantReason = "import"
	GrantReasonMigration GrantReason = "migration"
)

// AccessRevokeReason says why a product access window was revoked.
type AccessRevokeReason string

const (
	AccessRevokeAdmin      AccessRevokeReason = "admin"
	AccessRevokeDowngrade  AccessRevokeReason = "downgrade"
	AccessRevokeChargeback AccessRevokeReason = "chargeback"
	AccessRevokeRefund     AccessRevokeReason = "refund"
	AccessRevokeFraud      AccessRevokeReason = "fraud"
	AccessRevokeDunning    AccessRevokeReason = "dunning_failed"
	AccessRevokeSuperseded AccessRevokeReason = "superseded"
)
