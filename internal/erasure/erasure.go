// Package erasure erases a customer's personal data and keeps its billing.
//
// An erasure is a destructive command, destructive.EraseContact, admitted to
// the merchant's erasure scope (destructive.AdmitErasure): it names who
// asked. None of it can be undone: imports refuse an erased contact and
// claims are undated. So nothing goes before it runs: within the scope's
// budget at once, otherwise once its hold is cleared and the queue drains
// (Drain). It then takes the kept contact, the merchant's key for the
// customer, notification facts, message log, checkouts' attribution and
// usage's invoker and metadata together, records
// customer.erased on the merchant's event log for hosts that keep the
// customer's data, and withdraws the notices its facts made at the
// customer's publishing destination (billingfact.EraseCustomer).
package erasure

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jonboulle/clockwork"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/billingfact"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/destructive"
	"github.com/open-rails/openrails/internal/hostevents"
	"github.com/open-rails/openrails/internal/identity"
	"github.com/open-rails/openrails/internal/incidents"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/shared/timeutil"
	"github.com/open-rails/openrails/internal/usageerasure"
)

// ErrDirectory is a customer directory that did not answer an erasure. Its
// admission is refused, to be asked again; a started erasure waits.
var ErrDirectory = errors.New("erasure: the customer directory did not answer")

// DirectoryLate is how long a started erasure waits for the customer
// directory before it is an item of the merchant's erasures.held incident.
const DirectoryLate = 24 * time.Hour

// Eraser erases merchants' customers in DB, admitted by Admissions.
// Recipients is where the built-in notifier reaches a customer
// (identity.Notifier: Deps.Contacts, then the kept contact): the email it
// holds finds, with the kept one, the import records that name it.
type Eraser struct {
	DB               *db.DB
	Admissions       *destructive.Admissions
	Recipients       identity.Notifier
	Clock            clockwork.Clock
	OnCustomerErased func(ctx context.Context, merchantID billing.MerchantID, customerID billing.CustomerID) error
}

// Customer erases the customer's personal data and keeps its billing. A
// customer the merchant has no record of has nothing to erase. Its email is
// read when it is admitted, while the host still holds the person, and the
// unmatched import records naming it are kept with the erasure; a directory
// that does not answer refuses it (ErrDirectory). A retry by the same actor
// answers its erasure still pending, so it spends the budget once.
func (e Eraser) Customer(ctx context.Context, mid billing.MerchantID, customer uuid.UUID) error {
	ctx = merchant.WithID(ctx, mid)
	q := e.DB.Gen(ctx)
	_, err := q.GetCustomer(ctx, gen.GetCustomerParams{MerchantID: mid.UUID(), ID: customer})
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		return nil
	case err != nil:
		return err
	}
	emails, err := e.emails(ctx, mid, customer)
	if err != nil {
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
		command.ImportRecords, err = q.ListErasureImportRecords(ctx, gen.ListErasureImportRecordsParams{MerchantID: mid.UUID(), CustomerID: customer, Emails: emails})
		if err == nil {
			action, err = e.Admissions.AdmitErasure(ctx, command)
		}
	}
	if err != nil {
		return err
	}
	if action.State == destructive.StateStarted || action.State == destructive.StateUncertain {
		return e.run(ctx, action, customer, emails)
	}
	return nil
}

// run runs a started erasure of customer and records its outcome with it:
// its import records by its admission's ids and by emails and the kept email
// now.
func (e Eraser) run(ctx context.Context, action destructive.Action, customer uuid.UUID, emails []string) error {
	d, a := e.DB, e.Admissions
	ctx = merchant.WithID(ctx, billing.MerchantID(action.MerchantID))
	var (
		eraseNow    bool
		customerKey string
	)
	err := d.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		q := gen.New(tx)
		// Capture the customer's key before EraseCustomerContact clears it so
		// raw usage telemetry and rating failures attributed by key are scrubbed too.
		if custRow, err := q.GetCustomer(ctx, gen.GetCustomerParams{MerchantID: action.MerchantID, ID: customer}); err == nil && custRow.Key != nil {
			customerKey = *custRow.Key
		} else if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
		// Its imported records are found by its email too, before that goes.
		if err := q.EraseCustomerImportRecordContacts(ctx, gen.EraseCustomerImportRecordContactsParams{MerchantID: action.MerchantID, CustomerID: customer,
			Emails: emails, RecordIds: action.ImportRecords}); err != nil {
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
		if err := q.EraseCustomerUsageCorrections(ctx, gen.EraseCustomerUsageCorrectionsParams{MerchantID: action.MerchantID, CustomerID: customer}); err != nil {
			return err
		}
		if err := q.EraseCustomerUsageRatingFailures(ctx, gen.EraseCustomerUsageRatingFailuresParams{MerchantID: action.MerchantID, CustomerID: customer, CustomerKey: customerKey}); err != nil {
			return err
		}
		if err := q.DeleteCustomerSessionsForCustomer(ctx, gen.DeleteCustomerSessionsForCustomerParams{MerchantID: action.MerchantID, CustomerID: customer}); err != nil {
			return err
		}
		if err := q.SetCustomerDefaultAddress(ctx, gen.SetCustomerDefaultAddressParams{MerchantID: action.MerchantID, CustomerID: customer, AddressID: nil}); err != nil {
			return err
		}
		if err := q.DeleteCustomerAddressesForCustomer(ctx, gen.DeleteCustomerAddressesForCustomerParams{MerchantID: action.MerchantID, CustomerID: customer}); err != nil {
			return err
		}
		if err := q.DeleteCustomerDiscountsForCustomer(ctx, gen.DeleteCustomerDiscountsForCustomerParams{MerchantID: action.MerchantID, CustomerID: customer}); err != nil {
			return err
		}
		inline, err := eraseUsage(ctx, q, action.MerchantID, customer, customerKey)
		if err != nil {
			return err
		}
		eraseNow = inline
		if err := a.FinishTx(ctx, tx, action.MerchantID, action.ID, destructive.OutcomeSucceeded, ""); err != nil {
			return err
		}
		if _, err := incidents.ClearSubject(ctx, q, action.MerchantID, incidents.ErasuresHeld, "", action.ID.String()); err != nil {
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
	if err != nil {
		return err
	}
	if e.OnCustomerErased != nil {
		if err := e.OnCustomerErased(ctx, billing.MerchantID(action.MerchantID), billing.CustomerID(customer)); err != nil {
			return err
		}
	}
	if !eraseNow {
		return nil
	}
	return usageerasure.EraseWithKey(ctx, d.EventStore(), customer, customerKey)
}

// emails are the addresses the notifier's lookup holds for customer, read
// outside any transaction of the erasure's (ErrDirectory when it does not
// answer).
func (e Eraser) emails(ctx context.Context, mid billing.MerchantID, customer uuid.UUID) ([]string, error) {
	found, err := e.Recipients.Recipients(ctx, mid, []uuid.UUID{customer})
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrDirectory, err)
	}
	if email := found[customer].Email; email != "" {
		return []string{email}, nil
	}
	return nil, nil
}

// Drain runs the merchant's waiting erasures as far as its erasure scope's
// budget allows while the scope is unheld, and those a crash or the
// directory left started. One that fails holds back none of the rest. Held
// reports any the directory did not answer, which wait to be tried again
// (an item of erasures.held once DirectoryLate); waiting any left for a
// later pass.
func (e Eraser) Drain(ctx context.Context, mid billing.MerchantID) (waiting, held bool, err error) {
	for {
		actions, waiting, err := e.Admissions.StartErasures(ctx, mid.UUID(), 100)
		if err != nil {
			return false, false, err
		}
		var errs []error
		for _, action := range actions {
			wait, err := e.drained(ctx, action)
			held = held || wait
			if err != nil {
				errs = append(errs, err)
			}
		}
		// A failure is handed back started; the next pass tries it again.
		if held || len(errs) > 0 || !waiting || len(actions) == 0 {
			return waiting, held, errors.Join(errs...)
		}
	}
}

// drained runs a started erasure the drain hands back, reading its
// customer's email first. held: the directory did not answer it.
func (e Eraser) drained(ctx context.Context, action destructive.Action) (held bool, err error) {
	customer, err := uuid.Parse(action.Target)
	if err != nil {
		return false, fmt.Errorf("erasure: an erasure names no customer: %w", err)
	}
	mid := billing.MerchantID(action.MerchantID)
	ctx = merchant.WithID(ctx, mid)
	emails, err := e.emails(ctx, mid, customer)
	if !errors.Is(err, ErrDirectory) {
		if err != nil {
			return false, err
		}
		return false, e.run(ctx, action, customer, emails)
	}
	now := timeutil.FirstClock(e.Clock).Now()
	if action.StartedAt == nil || now.Sub(*action.StartedAt) < DirectoryLate {
		return true, nil
	}
	return true, incidents.RecordErasureHeld(ctx, e.DB, now, incidents.ErasureHeld{ErasureID: action.ID, CustomerID: customer, StartedAt: *action.StartedAt})
}

// eraseUsage queues the erasure of the customer's usage from the event
// store with the rest: its events keep their quantities and money, and lose
// who invoked them and what they carried. Without a River producer it runs
// once the erasure committed (inline).
func eraseUsage(ctx context.Context, q *gen.Queries, mid, customer uuid.UUID, customerKey string) (inline bool, err error) {
	if db.EventStoreOf(q) == nil {
		return false, nil
	}
	_, err = db.InsertRiverJobWith(ctx, q, usageerasure.Args{MerchantID: mid, CustomerID: customer, CustomerKey: customerKey}, nil)
	if errors.Is(err, db.ErrNoRiverProducer) {
		return true, nil
	}
	return false, err
}
