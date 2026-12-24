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
	"slices"
	"strings"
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
)

// ErrDirectory is a customer directory that did not answer an erasure. Its
// admission is refused, to be asked again; a started erasure waits.
var ErrDirectory = errors.New("erasure: the customer directory did not answer")

// DirectoryLate is how long a started erasure waits for the customer
// directory before it is an item of the merchant's erasures.held incident.
const DirectoryLate = 24 * time.Hour

// Eraser erases merchants' customers in DB, admitted by Admissions.
// Contacts is the customer directory (Deps.UserInfo over the kept copy): the
// email it holds finds, with the kept one, the import records that name it.
type Eraser struct {
	DB         *db.DB
	Admissions *destructive.Admissions
	Contacts   identity.Directory
	Clock      clockwork.Clock
}

// Customer erases the customer's personal data and keeps its billing. A
// customer the merchant has no record of needs verified email evidence.
// Admission keeps IDs of unmatched imports naming a supplied, directory or
// kept email. A directory that does not answer refuses it (ErrDirectory).
func (e Eraser) Customer(ctx context.Context, mid billing.MerchantID, customer uuid.UUID, verifiedEmails []string) (*billing.CustomerErasureResult, error) {
	result := &billing.CustomerErasureResult{CustomerID: billing.CustomerID(customer), State: billing.CustomerErasureCommitted}
	ctx = merchant.WithID(ctx, mid)
	q := e.DB.Gen(ctx)
	supplied := mergeEmails(nil, verifiedEmails)
	_, err := q.GetCustomer(ctx, gen.GetCustomerParams{MerchantID: mid.UUID(), ID: customer})
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		if len(supplied) == 0 {
			return result, nil
		}
	case err != nil:
		return nil, err
	}
	directoryEmails, err := e.emails(ctx, mid, customer)
	if err != nil {
		return nil, err
	}
	emails := mergeEmails(supplied, directoryEmails)
	// Admission reuses an erasure that covers the request.
	key, err := uuid.NewV7()
	if err != nil {
		return nil, err
	}
	target := customer.String()
	command, err := destructive.CommandFromContext(ctx, destructive.EraseContact, target, "erase:"+target+":"+key.String(), struct{ Customer string }{target})
	if err != nil {
		return nil, err
	}
	command.ImportRecords, err = q.ListErasureImportRecords(ctx, gen.ListErasureImportRecordsParams{MerchantID: mid.UUID(), CustomerID: customer, Emails: emails})
	if err != nil {
		return nil, err
	}
	action, err := e.Admissions.AdmitErasure(ctx, command, len(supplied) > 0)
	if err != nil {
		return nil, err
	}
	result.ErasureID = action.ID.String()
	switch action.State {
	case destructive.StateReserved:
		result.State = billing.CustomerErasureHeld
	case destructive.StateStarted, destructive.StateUncertain:
		if err := e.run(ctx, action, customer, emails); err != nil {
			return nil, err
		}
	}
	return result, nil
}

// run runs a started erasure of customer and records its outcome with it:
// its import records by its admission's ids and by emails and the kept email
// now.
func (e Eraser) run(ctx context.Context, action destructive.Action, customer uuid.UUID, emails []string) error {
	d, a := e.DB, e.Admissions
	ctx = merchant.WithID(ctx, billing.MerchantID(action.MerchantID))
	var (
		eraseNow bool
		usage    UsageArgs
	)
	err := d.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		q := gen.New(tx)
		current, err := q.LockDestructiveAction(ctx, gen.LockDestructiveActionParams{MerchantID: action.MerchantID, ID: action.ID})
		if err != nil {
			return err
		}
		if current.State == string(destructive.StateSucceeded) {
			return nil
		}
		if _, err := q.LockUsageBackfillPreviewCreationForErasure(ctx, action.MerchantID); err != nil {
			return err
		}
		// Confirmation locks its backfill job before taking the customer lock.
		if err := q.LockPendingUsageBackfillOpenEvents(ctx, action.MerchantID); err != nil {
			return err
		}
		if err := q.EraseUsageBackfillPreviewRefusalDetails(ctx, action.MerchantID); err != nil {
			return err
		}
		var customerKey string
		// Lock before touching checkouts, as settlement does. Keep the key
		// for scrubbing usage telemetry and rating failures attributed by it.
		if key, err := q.LockCustomerKeyForErasure(ctx, gen.LockCustomerKeyForErasureParams{MerchantID: action.MerchantID, CustomerID: customer}); err == nil && key != nil {
			customerKey = *key
		} else if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
		// Its imported records are found by its email too, before that goes.
		if err := q.EraseCustomerImportRecordContacts(ctx, gen.EraseCustomerImportRecordContactsParams{MerchantID: action.MerchantID, CustomerID: customer,
			Emails: emails, RecordIds: action.ImportRecords, ErasedAt: action.AdmittedAt}); err != nil {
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
		if err := q.EraseCustomerUsageBackfillDiffs(ctx, gen.EraseCustomerUsageBackfillDiffsParams{MerchantID: action.MerchantID, CustomerID: customer}); err != nil {
			return err
		}
		if err := q.EraseCustomerUsageRatingFailures(ctx, gen.EraseCustomerUsageRatingFailuresParams{MerchantID: action.MerchantID, CustomerID: customer, CustomerKey: customerKey}); err != nil {
			return err
		}
		if err := q.DropErasedCustomerBackfillOpenEvents(ctx, gen.DropErasedCustomerBackfillOpenEventsParams{MerchantID: action.MerchantID, CustomerID: customer, CustomerKey: customerKey}); err != nil {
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
		at, err := q.TransactionStartedAt(ctx)
		if err != nil {
			return err
		}
		usage = UsageArgs{MerchantID: action.MerchantID, CustomerID: customer, CustomerKey: customerKey, Before: at}
		inline, err := queueUsageErasure(ctx, q, usage)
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
		erased := hostevents.Fact{MerchantID: action.MerchantID, EventType: string(billing.HostEventCustomerErased), SubjectType: "customer",
			SubjectID: customer, OccurredAt: at, DedupeKey: "customer.erased:" + action.ID.String()}
		if err := hostevents.Record(ctx, q, erased); err != nil {
			return err
		}
		if _, err := d.InsertRiverJobTx(ctx, tx, CleanupArgs{MerchantID: action.MerchantID, CustomerID: customer, ErasureID: action.ID}, nil); err != nil {
			return err
		}
		return billingfact.EraseCustomer(ctx, q, action.MerchantID, customer, hostevents.ID(erased.DedupeKey))
	})
	if err != nil {
		return err
	}
	if !eraseNow {
		return nil
	}
	return EraseUsage(ctx, d.EventStore(), usage)
}

// emails are the addresses the customer directory holds for customer, read
// outside any transaction of the erasure's (ErrDirectory when it does not
// answer).
func (e Eraser) emails(ctx context.Context, mid billing.MerchantID, customer uuid.UUID) ([]string, error) {
	if e.Contacts == nil {
		return nil, nil
	}
	found, err := e.Contacts.Contacts(ctx, mid, []uuid.UUID{customer})
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrDirectory, err)
	}
	if email := found[customer].Email; email != "" {
		return []string{email}, nil
	}
	return nil, nil
}

func mergeEmails(emails, additional []string) []string {
	for _, value := range additional {
		email := strings.ToLower(strings.TrimSpace(value))
		if email != "" && !slices.Contains(emails, email) {
			emails = append(emails, email)
		}
	}
	return emails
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

// queueUsageErasure queues the erasure of the customer's usage from the event
// store with the rest: its events keep their quantities and money, and lose
// who invoked them and what they carried. With a local store and no River
// producer it runs once the erasure committed (inline).
func queueUsageErasure(ctx context.Context, q *gen.Queries, args UsageArgs) (inline bool, err error) {
	store := db.EventStoreOf(q)
	if store == nil {
		recorded, err := q.EventStoreRecorded(ctx)
		if err != nil || !recorded {
			return false, err
		}
	}
	_, err = db.InsertRiverJobWith(ctx, q, args, nil)
	if store != nil && errors.Is(err, db.ErrNoRiverProducer) {
		return true, nil
	}
	return false, err
}
