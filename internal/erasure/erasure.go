// Package erasure erases a customer's personal data and keeps its billing.
//
// An erasure is a destructive command, destructive.EraseContact, admitted to
// the merchant's erasure scope (destructive.AdmitErasure): it names who
// asked. None of it can be undone: imports refuse an erased contact and
// claims are undated. So nothing goes before it runs: within the scope's
// budget at once, otherwise once its hold is cleared and the queue drains
// (Drain). It then takes the kept contact, notification facts, message log,
// checkouts' attribution and usage's invoker and metadata together.
package erasure

import (
	"context"
	"errors"
	"fmt"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/destructive"
	"github.com/open-rails/openrails/internal/eventlog"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/usageerasure"
)

// Customer erases the customer's personal data and keeps its billing. A
// customer the merchant has no record of has nothing to erase. A retry by the
// same actor answers its erasure still pending, so it spends the budget once.
func Customer(ctx context.Context, d *db.DB, a *destructive.Admissions, mid billing.MerchantID, customer uuid.UUID) error {
	ctx = merchant.WithID(ctx, mid)
	_, err := d.Gen(ctx).GetCustomer(ctx, gen.GetCustomerParams{MerchantID: mid.UUID(), ID: customer})
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		return nil
	case err != nil:
		return err
	}
	// Each call names a new erasure; a pending one answers it.
	key, err := uuid.NewV7()
	if err != nil {
		return err
	}
	target := customer.String()
	command, err := destructive.CommandFromContext(ctx, destructive.EraseContact, target, "erase:"+target+":"+key.String(), struct{ Customer string }{target})
	if err != nil {
		return err
	}
	action, found, err := a.FindPending(ctx, command.MerchantID, command.Target, command.Actor, command.Digest)
	if err == nil && !found {
		action, err = a.AdmitErasure(ctx, command)
	}
	if err != nil {
		return err
	}
	if action.State == destructive.StateStarted || action.State == destructive.StateUncertain {
		return run(ctx, d, a, action)
	}
	return nil
}

// run runs a started erasure and records its outcome with it.
func run(ctx context.Context, d *db.DB, a *destructive.Admissions, action destructive.Action) error {
	customer, err := uuid.Parse(action.Target)
	if err != nil {
		return fmt.Errorf("erasure: an erasure names no customer: %w", err)
	}
	ctx = merchant.WithID(ctx, billing.MerchantID(action.MerchantID))
	var eraseStoreInline bool
	if err := d.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		q := gen.New(tx)
		// Dated by its arrival, so an older report cannot restore it.
		if err := q.EraseCustomerContact(ctx, gen.EraseCustomerContactParams{MerchantID: action.MerchantID, CustomerID: customer, ErasedAt: action.AdmittedAt}); err != nil {
			return err
		}
		if err := q.EraseCustomerCheckoutAttribution(ctx, gen.EraseCustomerCheckoutAttributionParams{MerchantID: action.MerchantID, CustomerID: customer}); err != nil {
			return err
		}
		if err := q.EraseCustomerPaymentMethodBillingDetails(ctx, gen.EraseCustomerPaymentMethodBillingDetailsParams{MerchantID: action.MerchantID, CustomerID: customer}); err != nil {
			return err
		}
		if err := q.EraseCustomerInvoiceBillingContacts(ctx, gen.EraseCustomerInvoiceBillingContactsParams{MerchantID: action.MerchantID, CustomerID: customer}); err != nil {
			return err
		}
		if err := q.EraseCustomerImportRecordContacts(ctx, gen.EraseCustomerImportRecordContactsParams{MerchantID: action.MerchantID, CustomerID: customer}); err != nil {
			return err
		}
		inline, err := eraseUsage(ctx, q, action.MerchantID, customer)
		if err != nil {
			return err
		}
		eraseStoreInline = inline
		if err := a.FinishTx(ctx, tx, action.MerchantID, action.ID, destructive.OutcomeSucceeded, ""); err != nil {
			return err
		}
		return eventlog.EraseCustomer(ctx, q, action.MerchantID, customer)
	}); err != nil {
		return err
	}
	if eraseStoreInline {
		if store := d.EventStore(); store != nil {
			return store.EraseCustomer(ctx, billing.CustomerID(customer))
		}
	}
	return nil
}

// Drain runs the merchant's waiting erasures as far as its erasure scope's
// budget allows while the scope is unheld. Waiting reports any left for a
// later pass.
func Drain(ctx context.Context, d *db.DB, a *destructive.Admissions, mid billing.MerchantID) (waiting bool, err error) {
	for {
		actions, waiting, err := a.StartErasures(ctx, mid.UUID(), 100)
		if err != nil {
			return false, err
		}
		for _, action := range actions {
			if err := run(ctx, d, a, action); err != nil {
				return true, err
			}
		}
		if !waiting || len(actions) == 0 {
			return waiting, nil
		}
	}
}

// eraseUsage queues the erasure of the customer's usage from the event
// store with the rest: its events keep their quantities and money, and lose
// who invoked them and what they carried. Without a River producer it redacts
// pending deliveries in tx and reports inline=true so the caller erases the
// event store after commit.
func eraseUsage(ctx context.Context, q *gen.Queries, mid, customer uuid.UUID) (bool, error) {
	store := db.EventStoreOf(q)
	if store == nil {
		return false, nil
	}
	_, err := db.InsertRiverJobWith(ctx, q, usageerasure.Args{MerchantID: mid, CustomerID: customer}, nil)
	if errors.Is(err, db.ErrNoRiverProducer) {
		if err := usageerasure.ErasePending(ctx, q, mid, customer); err != nil {
			return false, err
		}
		return true, nil
	}
	return false, err
}
