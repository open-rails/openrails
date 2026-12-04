// Package erasure erases a customer's personal data and keeps its billing.
//
// An erasure is a destructive command, destructive.EraseContact, admitted to
// the merchant's erasure scope (destructive.AdmitErasure): it names who
// asked. None of it can be undone: imports refuse an erased contact and
// claims are undated. So nothing goes before it runs: within the scope's
// budget at once, otherwise once its hold is cleared and the queue drains
// (Drain). It then takes the kept contact, notification facts, message log,
// checkouts' attribution and usage's invoker and metadata together, records
// customer.erased on the merchant's event log for hosts that keep the
// customer's data, and withdraws the notices its facts made at the
// customer's publishing destination (billingfact.EraseCustomer).
package erasure

import (
	"context"
	"errors"
	"fmt"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/billingfact"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/destructive"
	"github.com/open-rails/openrails/internal/hostevents"
	"github.com/open-rails/openrails/internal/identity"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/usageerasure"
)

// Eraser erases merchants' customers in DB, admitted by Admissions. Contacts
// is the host's directory: the email it holds for a customer finds the
// import records that name it, with the kept one. Nil reads only the kept.
type Eraser struct {
	DB         *db.DB
	Admissions *destructive.Admissions
	Contacts   identity.Directory
}

// Customer erases the customer's personal data and keeps its billing. A
// customer the merchant has no record of has nothing to erase. A retry by the
// same actor answers its erasure still pending, so it spends the budget once.
func (e Eraser) Customer(ctx context.Context, mid billing.MerchantID, customer uuid.UUID) error {
	ctx = merchant.WithID(ctx, mid)
	_, err := e.DB.Gen(ctx).GetCustomer(ctx, gen.GetCustomerParams{MerchantID: mid.UUID(), ID: customer})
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
	action, found, err := e.Admissions.FindPending(ctx, command.MerchantID, command.Target, command.Actor, command.Digest)
	if err == nil && !found {
		action, err = e.Admissions.AdmitErasure(ctx, command)
	}
	if err != nil {
		return err
	}
	if action.State == destructive.StateStarted || action.State == destructive.StateUncertain {
		return e.run(ctx, action)
	}
	return nil
}

// run runs a started erasure and records its outcome with it. A directory
// that does not answer leaves it to run again.
func (e Eraser) run(ctx context.Context, action destructive.Action) error {
	d, a := e.DB, e.Admissions
	customer, err := uuid.Parse(action.Target)
	if err != nil {
		return fmt.Errorf("erasure: an erasure names no customer: %w", err)
	}
	mid := billing.MerchantID(action.MerchantID)
	ctx = merchant.WithID(ctx, mid)
	emails, err := e.emails(ctx, mid, customer)
	if err != nil {
		return err
	}
	var eraseNow bool
	err = d.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		q := gen.New(tx)
		// Its imported records are found by its email too, before that goes.
		if err := q.EraseCustomerImportRecordContacts(ctx, gen.EraseCustomerImportRecordContactsParams{MerchantID: action.MerchantID, CustomerID: customer, Emails: emails}); err != nil {
			return err
		}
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
		inline, err := eraseUsage(ctx, q, action.MerchantID, customer)
		if err != nil {
			return err
		}
		eraseNow = inline
		if err := a.FinishTx(ctx, tx, action.MerchantID, action.ID, destructive.OutcomeSucceeded, ""); err != nil {
			return err
		}
		at, err := q.TransactionStartedAt(ctx)
		if err != nil {
			return err
		}
		erased := hostevents.Fact{MerchantID: action.MerchantID, EventType: string(billing.HostEventCustomerErased), SubjectType: "customer",
			SubjectID: customer, OccurredAt: at, DedupeKey: "customer.erased:" + action.ID.String()}
		if err := hostevents.Record(ctx, q, erased); err != nil {
			return err
		}
		return billingfact.EraseCustomer(ctx, q, action.MerchantID, customer, hostevents.ID(erased.DedupeKey))
	})
	if err != nil || !eraseNow {
		return err
	}
	return usageerasure.Erase(ctx, d.EventStore(), customer)
}

// emails are the addresses the host's directory holds for customer, read
// outside the erasure's transaction.
func (e Eraser) emails(ctx context.Context, mid billing.MerchantID, customer uuid.UUID) ([]string, error) {
	if e.Contacts == nil {
		return nil, nil
	}
	found, err := e.Contacts.Contacts(ctx, mid, []uuid.UUID{customer})
	if err != nil {
		return nil, fmt.Errorf("erasure: the customer's contact: %w", err)
	}
	if email := found[customer].Email; email != "" {
		return []string{email}, nil
	}
	return nil, nil
}

// Drain runs the merchant's waiting erasures as far as its erasure scope's
// budget allows while the scope is unheld. Waiting reports any left for a
// later pass.
func (e Eraser) Drain(ctx context.Context, mid billing.MerchantID) (waiting bool, err error) {
	for {
		actions, waiting, err := e.Admissions.StartErasures(ctx, mid.UUID(), 100)
		if err != nil {
			return false, err
		}
		for _, action := range actions {
			if err := e.run(ctx, action); err != nil {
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
// once the erasure committed (inline).
func eraseUsage(ctx context.Context, q *gen.Queries, mid, customer uuid.UUID) (inline bool, err error) {
	if db.EventStoreOf(q) == nil {
		return false, nil
	}
	_, err = db.InsertRiverJobWith(ctx, q, usageerasure.Args{MerchantID: mid, CustomerID: customer}, nil)
	if errors.Is(err, db.ErrNoRiverProducer) {
		return true, nil
	}
	return false, err
}
