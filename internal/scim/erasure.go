package scim

import (
	"context"
	"errors"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/destructive"
	"github.com/open-rails/openrails/internal/eventlog"
	"github.com/open-rails/openrails/internal/logx"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/usageerasure"
)

// An erasure (DELETE /Users/{id}, alone or in a Bulk) is a destructive
// command, destructive.EraseContact, admitted to the merchant's erasure scope
// (destructive.AdmitErasure): it names the token or application that asked.
// The contact's values go at once either way: the directory can push them
// again, so that part is reversible. What cannot be undone, the customer's
// notification facts and message log, runs at once within the scope's
// budget, and otherwise waits for the queue (DrainErasures). SCIM answers 204
// and then 404 for the User, which the directory can provision again. An
// erasure that finds the drains busy answers 503, to be retried.

var errNoAdmissions = errorf(http.StatusServiceUnavailable, "", "erasure is not available")

const erasurePrefix = "scim-erase:"

// erasureCommand erases row's User as it was provisioned: a later
// provisioning of the same User is another erasure. A contact never
// provisioned has no episode to key it by: each call names a new erasure,
// which admitErasure answers with the one still pending.
func erasureCommand(ctx context.Context, row gen.BillingCustomer) (destructive.Command, error) {
	var episode int64
	if row.ContactProvisionedAt != nil {
		episode = row.ContactProvisionedAt.UnixNano()
	}
	user, at := row.ID.String(), strconv.FormatInt(episode, 10)
	key := erasurePrefix + user + ":" + at
	if row.ContactProvisionedAt == nil {
		id, err := uuid.NewV7()
		if err != nil {
			return destructive.Command{}, err
		}
		key += ":" + id.String()
	}
	return destructive.CommandFromContext(ctx, destructive.EraseContact, user, key, struct{ User, Provisioned string }{user, at})
}

// erasureTarget is the User and provisioning an erasure command names.
func erasureTarget(action destructive.Action) (uuid.UUID, time.Time, bool) {
	parts := strings.Split(strings.TrimPrefix(action.Key, erasurePrefix), ":")
	if !strings.HasPrefix(action.Key, erasurePrefix) || len(parts) < 2 {
		return uuid.Nil, time.Time{}, false
	}
	user, err := uuid.Parse(parts[0])
	nanos, perr := strconv.ParseInt(parts[1], 10, 64)
	if err != nil || perr != nil {
		return uuid.Nil, time.Time{}, false
	}
	return user, time.Unix(0, nanos).UTC(), true
}

// deleteUser erases the User's contact, notifications and message log, and
// keeps the customer's billing, at once or once its erasure's turn comes.
func (s *Server) deleteUser(ctx context.Context, mid billing.MerchantID, id string) *Error {
	if s.Admissions == nil {
		return errNoAdmissions
	}
	row, e := s.getUser(ctx, mid, id)
	if e != nil {
		return e
	}
	return s.erasureError(ctx, EraseCustomer(ctx, s.DB, s.Admissions, mid, row.ID))
}

// EraseCustomer erases the customer's personal data and keeps its billing.
// A customer the merchant has no record of has nothing to erase.
func EraseCustomer(ctx context.Context, d *db.DB, a *destructive.Admissions, mid billing.MerchantID, customer uuid.UUID) error {
	ctx = merchant.WithID(ctx, mid)
	q := d.Gen(ctx)
	row, err := q.GetCustomerContactForUpdate(ctx, gen.GetCustomerContactForUpdateParams{MerchantID: mid.UUID(), CustomerID: customer})
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		return nil
	case err != nil:
		return err
	}
	command, err := erasureCommand(ctx, row)
	if err != nil {
		return err
	}
	action, err := admitErasure(ctx, a, command)
	if err == nil {
		switch action.State {
		case destructive.StateStarted, destructive.StateUncertain:
			err = RunErasure(ctx, d, a, action)
		case destructive.StateReserved:
			err = withdraw(ctx, d, action)
		}
	}
	return err
}

// admitErasure answers a retry with the customer's erasure still pending
// under the same terms and actor, so it spends the budget once; otherwise it
// admits command.
func admitErasure(ctx context.Context, a *destructive.Admissions, command destructive.Command) (destructive.Action, error) {
	pending, found, err := a.FindPending(ctx, command.MerchantID, command.Target, command.Actor, command.Digest)
	if err != nil || found {
		return pending, err
	}
	return a.AdmitErasure(ctx, command)
}

// withdraw does a waiting erasure's reversible part at once: the User leaves
// the directory and its contact's values go.
func withdraw(ctx context.Context, d *db.DB, action destructive.Action) error {
	user, episode, ok := erasureTarget(action)
	if !ok {
		return errors.New("scim: an erasure names no User")
	}
	return d.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		q := gen.New(tx)
		row, err := q.GetCustomerContactForUpdate(ctx, gen.GetCustomerContactForUpdateParams{MerchantID: action.MerchantID, CustomerID: user})
		switch {
		case errors.Is(err, pgx.ErrNoRows):
			return nil
		case err != nil:
			return err
		}
		return clearContact(ctx, q, row, episode, action.AdmittedAt)
	})
}

// clearContact empties the contact of the User provisioned at episode, dated
// by the erasure's arrival so an older report cannot restore it. A User
// provisioned again since is a newer report and keeps its contact.
func clearContact(ctx context.Context, q *gen.Queries, row gen.BillingCustomer, episode, at time.Time) error {
	if row.ContactUpdatedAt == nil || (row.ContactProvisionedAt != nil && !row.ContactProvisionedAt.Equal(episode)) {
		return nil
	}
	_, err := q.UpdateCustomerContact(ctx, gen.UpdateCustomerContactParams{
		MerchantID: row.MerchantID, CustomerID: row.ID, DirectoryUpdatedAt: latest(at, row.ContactDirectoryUpdatedAt),
	})
	return err
}

// RunErasure runs a started erasure and records its outcome with it: the
// contact as withdraw clears it, and the customer's notification facts in the
// event log, message log and checkouts' attribution, which a later
// provisioning does not take back.
func RunErasure(ctx context.Context, d *db.DB, a *destructive.Admissions, action destructive.Action) error {
	user, episode, ok := erasureTarget(action)
	if !ok {
		return errors.New("scim: an erasure names no User")
	}
	ctx = merchant.WithID(ctx, billing.MerchantID(action.MerchantID))
	return d.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		q := gen.New(tx)
		row, err := q.GetCustomerContactForUpdate(ctx, gen.GetCustomerContactForUpdateParams{MerchantID: action.MerchantID, CustomerID: user})
		switch {
		case errors.Is(err, pgx.ErrNoRows):
		case err != nil:
			return err
		default:
			if err := clearContact(ctx, q, row, episode, action.AdmittedAt); err != nil {
				return err
			}
		}
		if err := db.MessageReceipts(q).DeleteSubject(ctx, tx, action.MerchantID, user); err != nil {
			return err
		}
		if err := q.EraseCustomerCheckoutAttribution(ctx, gen.EraseCustomerCheckoutAttributionParams{MerchantID: action.MerchantID, CustomerID: user}); err != nil {
			return err
		}
		if err := eraseUsage(ctx, q, action.MerchantID, user); err != nil {
			return err
		}
		if err := a.FinishTx(ctx, tx, action.MerchantID, action.ID, destructive.OutcomeSucceeded, ""); err != nil {
			return err
		}
		return eventlog.EraseCustomer(ctx, q, action.MerchantID, user)
	})
}

// DrainErasures runs the merchant's waiting erasures as far as its erasure
// scope's budget allows while the scope is unheld. Waiting reports any left
// for a later pass.
func DrainErasures(ctx context.Context, d *db.DB, a *destructive.Admissions, mid billing.MerchantID) (bool, error) {
	for {
		actions, waiting, err := a.StartErasures(ctx, mid.UUID(), 100)
		if err != nil {
			return false, err
		}
		for _, action := range actions {
			if err := RunErasure(ctx, d, a, action); err != nil {
				return true, err
			}
		}
		if !waiting || len(actions) == 0 {
			return waiting, nil
		}
	}
}

// erasureError is the SCIM error an erasure answers.
func (s *Server) erasureError(ctx context.Context, err error) *Error {
	var refused *Error
	switch {
	case err == nil:
		return nil
	case errors.As(err, &refused):
		return refused
	case errors.Is(err, destructive.ErrDrainsBusy):
		return errorf(http.StatusServiceUnavailable, "", "the erasure drains are busy; retry later")
	}
	s.Log.ErrorContext(ctx, "scim: erasure failed", logx.Err(err))
	return errInternal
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
