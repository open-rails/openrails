package billing

import (
	"time"

	"github.com/open-rails/openrails/catalog"
)

// CommitKind distinguishes prepaid credit commitments from postpaid minimum
// spend commitments (MARCs).
type CommitKind string

const (
	CommitKindPrepaid  CommitKind = "prepaid"
	CommitKindPostpaid CommitKind = "postpaid"
)

// CommitStatus is the lifecycle state of a commit.
type CommitStatus string

const (
	CommitStatusScheduled CommitStatus = "scheduled"
	CommitStatusActive    CommitStatus = "active"
	CommitStatusCompleted CommitStatus = "completed"
	CommitStatusCanceled  CommitStatus = "canceled"
)

// CommitGrantOn controls when a prepaid commit mints its installment credit
// grant: on invoice payment settlement (paid, default) or immediately when the
// installment invoice is finalized (invoiced).
type CommitGrantOn string

const (
	CommitGrantOnPaid     CommitGrantOn = "paid"
	CommitGrantOnInvoiced CommitGrantOn = "invoiced"
)

// CommitInstallmentStatus is the lifecycle state of one commit installment.
type CommitInstallmentStatus string

const (
	CommitInstallmentScheduled CommitInstallmentStatus = "scheduled"
	CommitInstallmentInvoiced  CommitInstallmentStatus = "invoiced"
	CommitInstallmentGranted   CommitInstallmentStatus = "granted"
	CommitInstallmentCompleted CommitInstallmentStatus = "completed"
	CommitInstallmentCanceled  CommitInstallmentStatus = "canceled"
)

// CreateCommitParams creates a prepaid or postpaid commit with either an
// explicit installment schedule or an even split across InstallmentCount
// tranches (default 1).
type CreateCommitParams struct {
	CustomerID           CustomerID                      `json:"customer_id"`
	Kind                 CommitKind                      `json:"kind"`
	Currency             catalog.Currency                `json:"currency"`
	CreditCurrency       *catalog.Currency               `json:"credit_currency,omitempty"`
	TotalAmount          catalog.Decimal                 `json:"total_amount"`
	CreditAmount         *catalog.Decimal                `json:"credit_amount,omitempty"`
	GrantOn              CommitGrantOn                   `json:"grant_on,omitempty"`
	GrantPriority        *int                            `json:"grant_priority,omitempty"`
	RolloverCap          *catalog.Decimal                `json:"rollover_cap,omitempty"`
	RolloverDurationDays *int                            `json:"rollover_duration_days,omitempty"`
	ApplicableProductIDs []ProductID                     `json:"applicable_product_ids,omitempty"`
	ApplicableMeterKeys  []string                        `json:"applicable_meter_keys,omitempty"`
	ApplicableOrigins    []InvoiceOrigin                 `json:"applicable_origins,omitempty"`
	CollectionMethod     InvoiceCollectionMethod         `json:"collection_method,omitempty"`
	NetTermsDays         *int                            `json:"net_terms_days,omitempty"`
	StartsAt             time.Time                       `json:"starts_at"`
	EndsAt               time.Time                       `json:"ends_at"`
	InstallmentCount     int                             `json:"installment_count,omitempty"`
	Installments         []CreateCommitInstallmentParams `json:"installments,omitempty"`
	Memo                 *string                         `json:"memo,omitempty"`
}

// CreateCommitInstallmentParams specifies one explicit tranche in a commit's
// installment schedule.
type CreateCommitInstallmentParams struct {
	PeriodStartsAt       time.Time        `json:"period_starts_at"`
	PeriodEndsAt         time.Time        `json:"period_ends_at"`
	DueAt                *time.Time       `json:"due_at,omitempty"`
	InvoiceAmount        catalog.Decimal  `json:"invoice_amount"`
	CreditAmount         *catalog.Decimal `json:"credit_amount,omitempty"`
	GrantExpiresAt       *time.Time       `json:"grant_expires_at,omitempty"`
	RolloverCap          *catalog.Decimal `json:"rollover_cap,omitempty"`
	RolloverDurationDays *int             `json:"rollover_duration_days,omitempty"`
}

// Commit is a first-class prepaid credit or postpaid minimum spend commitment
// (MARC) with its ordered installment tranches.
type Commit struct {
	ID                   CommitID                `json:"id"`
	CustomerID           CustomerID              `json:"customer_id"`
	Kind                 CommitKind              `json:"kind"`
	Status               CommitStatus            `json:"status"`
	Currency             catalog.Currency        `json:"currency"`
	CreditCurrency       *catalog.Currency       `json:"credit_currency"`
	TotalAmount          catalog.Decimal         `json:"total_amount"`
	CreditAmount         *catalog.Decimal        `json:"credit_amount"`
	GrantOn              *CommitGrantOn          `json:"grant_on"`
	GrantPriority        *int                    `json:"grant_priority"`
	RolloverCap          *catalog.Decimal        `json:"rollover_cap"`
	RolloverDurationDays *int                    `json:"rollover_duration_days"`
	ApplicableProductIDs []ProductID             `json:"applicable_product_ids"`
	ApplicableMeterKeys  []string                `json:"applicable_meter_keys"`
	ApplicableOrigins    []InvoiceOrigin         `json:"applicable_origins"`
	CollectionMethod     InvoiceCollectionMethod `json:"collection_method"`
	NetTermsDays         int                     `json:"net_terms_days"`
	StartsAt             time.Time               `json:"starts_at"`
	EndsAt               time.Time               `json:"ends_at"`
	CanceledAt           *time.Time              `json:"canceled_at"`
	CancelReason         *string                 `json:"cancel_reason"`
	Memo                 *string                 `json:"memo"`
	Installments         []CommitInstallment     `json:"installments"`
	CreatedAt            time.Time               `json:"created_at"`
	UpdatedAt            time.Time               `json:"updated_at"`
}

// CommitInstallment is one scheduled or settled tranche of a commit.
type CommitInstallment struct {
	ID                   CommitInstallmentID     `json:"id"`
	CommitID             CommitID                `json:"commit_id"`
	Sequence             int                     `json:"sequence"`
	PeriodStartsAt       time.Time               `json:"period_starts_at"`
	PeriodEndsAt         time.Time               `json:"period_ends_at"`
	DueAt                time.Time               `json:"due_at"`
	InvoiceAmount        catalog.Decimal         `json:"invoice_amount"`
	CreditAmount         *catalog.Decimal        `json:"credit_amount"`
	GrantExpiresAt       *time.Time              `json:"grant_expires_at"`
	RolloverCap          *catalog.Decimal        `json:"rollover_cap"`
	RolloverDurationDays *int                    `json:"rollover_duration_days"`
	Status               CommitInstallmentStatus `json:"status"`
	InvoiceID            *InvoiceID              `json:"invoice_id"`
	CreditGrantID        *CreditGrantID          `json:"credit_grant_id"`
	RolloverGrantID      *CreditGrantID          `json:"rollover_grant_id"`
	QualifiedSpend       *catalog.Decimal        `json:"qualified_spend"`
	ShortfallAmount      *catalog.Decimal        `json:"shortfall_amount"`
	ProcessedAt          *time.Time              `json:"processed_at"`
	CreatedAt            time.Time               `json:"created_at"`
	UpdatedAt            time.Time               `json:"updated_at"`
}

// CommitListParams filters a merchant's commits, newest first.
type CommitListParams struct {
	CustomerID CustomerID   `form:"customer_id"`
	Kind       CommitKind   `form:"kind"`
	Status     CommitStatus `form:"status"`
	PageRequest
}

// CancelCommitParams cancels future scheduled installments of a commit while
// preserving already issued invoices and minted credit grants.
type CancelCommitParams struct {
	Reason *string `json:"reason,omitempty"`
}
