// Package erasure erases a customer's personal data and keeps its billing.
//
// An erasure is a destructive command, destructive.EraseContact, admitted to
// the merchant's erasure scope (destructive.AdmitErasure): it names who
// asked. The kept contact goes at once either way: a later report can restore
// it, so that part is reversible. What cannot be undone, the customer's
// notification facts, message log, checkouts' attribution and usage's invoker
// and metadata, runs at once within the scope's budget, and otherwise waits
// for the queue (Drain).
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
	switch action.State {
	case destructive.StateStarted, destructive.StateUncertain:
		return run(ctx, d, a, action)
	case destructive.StateReserved:
		return d.Gen(ctx).EraseCustomerContact(ctx, contactOf(action, customer))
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
	return d.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		q := gen.New(tx)
		if err := q.EraseCustomerContact(ctx, contactOf(action, customer)); err != nil {
			return err
		}
		if err := db.MessageReceipts(q).DeleteSubject(ctx, tx, action.MerchantID, customer); err != nil {
			return err
		}
		if err := q.EraseCustomerCheckoutAttribution(ctx, gen.EraseCustomerCheckoutAttributionParams{MerchantID: action.MerchantID, CustomerID: customer}); err != nil {
			return err
		}
		if err := eraseUsage(ctx, q, action.MerchantID, customer); err != nil {
			return err
		}
		if err := a.FinishTx(ctx, tx, action.MerchantID, action.ID, destructive.OutcomeSucceeded, ""); err != nil {
			return err
		}
		return eventlog.EraseCustomer(ctx, q, action.MerchantID, customer)
	})
}

// contactOf clears the kept contact, dated by the erasure's arrival so an
// older report cannot restore it.
func contactOf(action destructive.Action, customer uuid.UUID) gen.EraseCustomerContactParams {
	return gen.EraseCustomerContactParams{MerchantID: action.MerchantID, CustomerID: customer, ErasedAt: action.AdmittedAt}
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
// who invoked them and what they carried. Without a River producer it runs
// at once.
func eraseUsage(ctx context.Context, q *gen.Queries, mid, customer uuid.UUID) error {
	store := db.EventStoreOf(q)
	if store == nil {
		return nil
	}
	_, err := db.InsertRiverJobWith(ctx, q, usageerasure.Args{MerchantID: mid, CustomerID: customer}, nil)
	if errors.Is(err, db.ErrNoRiverProducer) {
		return usageerasure.Erase(ctx, q, store, mid, customer)
	}
	return err
}
