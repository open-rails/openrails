// Package fulfil defines the line-kind fulfilment handler contract, minimal
// invoice/charge views, and runtime handler registry. It is a leaf package so
// owning modules (entitlements, ledger, commits, subscriptions) implement
// handlers without importing internal/modules/invoices.
package fulfil

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jonboulle/clockwork"

	"github.com/open-rails/openrails/internal/catalogrules/syntax"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
)

// LineSource constants identify commit-generated invoice lines.
const (
	LineSourceInstallment = "commit_installment"
	LineSourceTrueup      = "commit_trueup"
)

// Kind classifies how a paid invoice line is fulfilled.
type Kind int

const (
	KindAccess Kind = iota
	KindInstallment
	KindTrueup
	KindRecurring
	KindCredit
)

func (k Kind) String() string {
	switch k {
	case KindAccess:
		return "access"
	case KindInstallment:
		return "installment"
	case KindTrueup:
		return "trueup"
	case KindRecurring:
		return "recurring"
	case KindCredit:
		return "credit"
	default:
		return fmt.Sprintf("kind(%d)", int(k))
	}
}

// Mandate is the card-agreement lineage a charge leaves on a card.
type Mandate struct {
	ID                   uuid.UUID
	Kind                 string
	InitialTransactionID string
	NetworkTransactionID string
	TransactionLinkID    string
}

// Enrolled is a provider's subscription as its first payment opened it.
type Enrolled struct {
	RailSubscriptionID     string
	PeriodStart, PeriodEnd time.Time
	// PriceID is the provider price the provider bills, when it is not the
	// line's own (a CCBill FlexForm standing in for a price of ours).
	PriceID *uuid.UUID
}

// Charge is the minimal view of a settled payment that fulfilment handlers read.
type Charge struct {
	PaymentID       uuid.UUID
	PSPID           uuid.UUID
	Rail            string
	Amount          int64
	Currency        string
	PaymentMethodID uuid.UUID
	Lineage         Mandate
	Enrolled        *Enrolled
}

// Invoice is the minimal view of an invoice that fulfilment handlers read.
type Invoice struct {
	Row       *gen.BillingInvoice
	LineCount int
}

// ServicePeriod is the service window a fulfilled line sells, returned for
// servicelog.Record.
type ServicePeriod struct {
	Starts, Ends time.Time
	Months       int
}

// Request carries one paid line and its settlement context to a Handler.
type Request struct {
	Invoice Invoice
	Line    gen.BillingInvoiceLine
	Charge  *Charge
	OwnCard bool
	Now     time.Time
	Clock   clockwork.Clock
}

// Result holds optional settlement metadata returned by a Handler.
type Result struct {
	Service *ServicePeriod
}

// Handler fulfils one paid invoice line inside the settlement transaction.
type Handler interface {
	Fulfil(ctx context.Context, d *db.DB, req Request) (Result, error)
}

// HandlerFunc adapts a function to Handler.
type HandlerFunc func(ctx context.Context, d *db.DB, req Request) (Result, error)

func (f HandlerFunc) Fulfil(ctx context.Context, d *db.DB, req Request) (Result, error) {
	return f(ctx, d, req)
}

// RenewalHandler runs entitlement side-effects for a settled renewal invoice
// inside its settlement transaction.
type RenewalHandler interface {
	FulfilRenewal(ctx context.Context, d *db.DB, invoice gen.BillingInvoice, now time.Time) error
}

// RenewalHandlerFunc adapts a function to RenewalHandler.
type RenewalHandlerFunc func(ctx context.Context, d *db.DB, invoice gen.BillingInvoice, now time.Time) error

func (f RenewalHandlerFunc) FulfilRenewal(ctx context.Context, d *db.DB, invoice gen.BillingInvoice, now time.Time) error {
	return f(ctx, d, invoice, now)
}

// Registry dispatches paid lines and renewals to handlers registered at
// runtime build. A missing handler fails the transaction.
type Registry struct {
	handlers map[Kind]Handler
	renewal  RenewalHandler
}

// NewRegistry returns an empty fulfilment handler registry.
func NewRegistry() *Registry {
	return &Registry{handlers: make(map[Kind]Handler)}
}

// Register installs the handler for a line kind.
func (r *Registry) Register(kind Kind, h Handler) {
	if r.handlers == nil {
		r.handlers = make(map[Kind]Handler)
	}
	r.handlers[kind] = h
}

// RegisterRenewal installs the handler for settled renewal invoices.
func (r *Registry) RegisterRenewal(h RenewalHandler) {
	r.renewal = h
}

// Fulfil invokes the handler registered for kind, failing if none is registered.
func (r *Registry) Fulfil(ctx context.Context, d *db.DB, kind Kind, req Request) (Result, error) {
	if r == nil {
		return Result{}, fmt.Errorf("no fulfilment handler registered for %s", kind)
	}
	h := r.handlers[kind]
	if h == nil {
		return Result{}, fmt.Errorf("no fulfilment handler registered for %s", kind)
	}
	return h.Fulfil(ctx, d, req)
}

// FulfilRenewal invokes the registered renewal handler, failing if none is registered.
func (r *Registry) FulfilRenewal(ctx context.Context, d *db.DB, invoice gen.BillingInvoice, now time.Time) error {
	if r == nil || r.renewal == nil {
		return errors.New("no renewal fulfilment handler registered")
	}
	return r.renewal.FulfilRenewal(ctx, d, invoice, now)
}

// Seats is a line's quantity as a count; a line without seats bills one unit.
func Seats(quantity *int32) int {
	if quantity == nil {
		return 1
	}
	return int(*quantity)
}

// AccessDuration is one line's stacked pass duration (hours * quantity), false
// when non-positive or past what time.Duration holds.
func AccessDuration(hours, quantity int) (time.Duration, bool) {
	if hours <= 0 || quantity <= 0 || hours > syntax.MaxDurationHours/quantity {
		return 0, false
	}
	return time.Duration(int64(hours)*int64(quantity)) * time.Hour, true
}
