package delinquency

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jonboulle/clockwork"

	"github.com/open-rails/openrails/billing"
	identity "github.com/open-rails/openrails/internal/billingidentity"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/failures"
	"github.com/open-rails/openrails/internal/logx"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/modules/invoices/usage"
	"github.com/open-rails/openrails/internal/modules/merchantconfig"
)

// A change to a usage invoice announces, in its transaction, the transition
// it made: paying, voiding or writing one off clears a customer at once.
func init() { usage.Changed = changed }

// counted reports whether a usage invoice counts toward delinquency: unpaid,
// and open or in collection.
func counted(o gen.BillingInvoice) bool {
	return o.Origin == "usage" && o.DueAt != nil && o.AmountPaid != nil && *o.AmountPaid < o.Total &&
		o.Status == string(billing.InvoiceOpen)
}

// changed announces what a change to one usage invoice did to its customer's
// delinquency at now. A policy that cannot be read never fails the change, a
// money fact: a clearance, which needs no policy, is still told to the host;
// any other announcement is skipped, and the pass tells the onset once the
// policy reads again.
func changed(ctx context.Context, d *db.DB, before, after gen.BillingInvoice, now time.Time) error {
	if _, err := merchant.Require(ctx); err != nil {
		return err
	}
	s, err := settings(ctx, d)
	if err == nil {
		err = announceInvoiceChange(ctx, d, s, before, after, now)
	}
	if !errors.Is(err, errPolicyUnavailable) {
		return err
	}
	if d.Log != nil {
		d.Log.WarnContext(ctx, "Delinquency: the policy cannot be read; only a clearance is told", logx.Err(err),
			"merchant_id", after.MerchantID, "customer_id", after.CustomerID, "invoice_id", after.ID)
	}
	return announceClearance(ctx, d, before, after, now)
}

// overdueAt reports whether a usage invoice counts toward delinquency at at.
func overdueAt(o gen.BillingInvoice, at time.Time) bool {
	return counted(o) && o.DueAt.Before(at)
}

// withChange is a as it stood before the change from before to after.
func withChange(a account, before, after gen.BillingInvoice) account {
	b := a
	b.open = nil
	for _, o := range a.open {
		if o.ID != after.ID {
			b.open = append(b.open, o)
		}
	}
	if counted(before) {
		b.open = append(b.open, Invoice{ID: before.ID, DueAt: before.DueAt.UTC(), Due: before.Total - *before.AmountPaid,
			Open: before.Status == string(billing.InvoiceOpen) && before.PaymentStatus != string(billing.PaymentIntentProcessing), CreatedAt: before.CreatedAt.UTC()})
	}
	return b
}

// clears reports whether a change left a customer owing nothing overdue at at
// where it owed something before: current whatever its policy.
func clears(before, after []Invoice, at time.Time) bool {
	return Compute(Policy{}, before, at).State != StateCurrent && Compute(Policy{}, after, at).State == StateCurrent
}

// announceClearance tells the host, with no policy, that a change settling an
// overdue invoice left its customer owing nothing overdue. Whether it left
// grace or delinquent is unknown, so the customer is not told.
func announceClearance(ctx context.Context, d *db.DB, before, after gen.BillingInvoice, now time.Time) error {
	if !overdueAt(before, now) || overdueAt(after, now) {
		return nil
	}
	q := d.Gen(ctx)
	if _, err := q.LockCustomerForSpend(ctx, gen.LockCustomerForSpendParams{MerchantID: after.MerchantID, ID: after.CustomerID}); err != nil {
		return fmt.Errorf("lock delinquency customer: %w", err)
	}
	a, err := loadInvoices(ctx, q, after.MerchantID, Key{after.CustomerID, after.Currency}, now)
	if err != nil {
		return err
	}
	if !clears(withChange(a, before, after).open, a.open, now) {
		return nil
	}
	return record(ctx, q, after.MerchantID, transition{Key: a.Key, cause: after.ID, at: now, to: a.at(now), unread: true})
}

// announceInvoiceChange tells first what time began before the change (a
// pass may not have run since), then the change's own transition. d is bound
// to the change's transaction, in which the customer is locked, as every
// evaluation does.
func announceInvoiceChange(ctx context.Context, d *db.DB, s merchantconfig.Settings, before, after gen.BillingInvoice, now time.Time) error {
	q := d.Gen(ctx)
	if _, err := q.LockCustomerForSpend(ctx, gen.LockCustomerForSpendParams{MerchantID: after.MerchantID, ID: after.CustomerID}); err != nil {
		return fmt.Errorf("lock delinquency customer: %w", err)
	}
	a, err := load(ctx, q, after.MerchantID, s, Key{after.CustomerID, after.Currency}, now)
	if errors.Is(err, merchantconfig.ErrTierPending) {
		return nil // The pass announces it once its tier is known.
	}
	if err != nil {
		return err
	}
	b := withChange(a, before, after)
	if err := announceOnset(ctx, q, after.MerchantID, b, now); err != nil {
		return err
	}
	if err := announceChange(ctx, q, after.MerchantID, b, a, after.ID, now); err != nil {
		return err
	}
	return notifyOverdue(ctx, q, after.MerchantID, a, now)
}

// Service answers admission's question. Every method expects a
// merchant-scoped context.
type Service struct {
	db    *db.DB
	clock clockwork.Clock
}

// NewService builds the delinquency service over a merchant-scoped DB.
func NewService(database *db.DB, clock clockwork.Clock) *Service {
	return &Service{db: database, clock: clock}
}

func (s *Service) now() time.Time {
	if s == nil || s.clock == nil {
		return time.Now().UTC() //openrails:clock default when no clock is supplied
	}
	return s.clock.Now().UTC()
}

// IsDelinquent is the admission gate's question, computed from the
// customer's usage invoices now: one indexed read, and its policy only when
// something is overdue.
func (s *Service) IsDelinquent(ctx context.Context, customer identity.CustomerID, currency string) (bool, error) {
	if s == nil || s.db == nil || customer.IsZero() || currency == "" {
		return false, nil
	}
	mid, err := merchant.Require(ctx)
	if err != nil {
		return false, err
	}
	delinquent := false
	// Pinned: admission may come from a seam with no merchant connection yet.
	err = s.db.RunInMerchantConn(ctx, func(ctx context.Context) error {
		now := s.now()
		q := s.db.Gen(ctx)
		overdue, err := q.ListCustomerOverdueUsageInvoices(ctx, gen.ListCustomerOverdueUsageInvoicesParams{
			MerchantID: mid.UUID(), CustomerID: customer.UUID(), Currency: currency, At: now,
		})
		if err != nil || len(overdue) == 0 {
			return err
		}
		set, err := settings(ctx, s.db)
		if err != nil {
			return err
		}
		a, err := load(ctx, q, mid.UUID(), set, Key{customer.UUID(), currency}, now)
		if err != nil {
			return err
		}
		delinquent = a.at(now).State == StateDelinquent
		return nil
	})
	return delinquent, err
}

// Pass announces, for the merchant in ctx, what time began within the
// lookback: each customer whose invoice fell due or whose grace window ran
// out in it is read, in its own transaction, and its state's onset recorded
// once. A failed customer is taken again by the next pass and fails this one
// once the others are done.
func Pass(ctx context.Context, d *db.DB, now time.Time) error {
	mid, err := merchant.Require(ctx)
	if err != nil {
		return err
	}
	s, err := settings(ctx, d)
	if err != nil {
		return err
	}
	// An onset is a due date in the lookback, or one a grace earlier.
	var lo, hi []time.Time
	for _, g := range append([]time.Duration{0}, graces(s)...) {
		lo, hi = append(lo, now.Add(-Lookback-g)), append(hi, now.Add(-g))
	}
	candidates, err := d.Gen(ctx).ListDelinquencyCandidates(ctx, gen.ListDelinquencyCandidatesParams{MerchantID: mid.UUID(), Lo: lo, Hi: hi})
	if err != nil {
		return err
	}
	failed := failures.New("delinquency announcements")
	for _, c := range candidates {
		err := d.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
			q := d.NewWithPgxTx(tx).Gen(ctx)
			if _, err := q.LockCustomerForSpend(ctx, gen.LockCustomerForSpendParams{MerchantID: mid.UUID(), ID: c.CustomerID}); err != nil {
				return err
			}
			a, err := load(ctx, q, mid.UUID(), s, Key{c.CustomerID, c.Currency}, now)
			if errors.Is(err, merchantconfig.ErrTierPending) {
				return nil
			}
			if err != nil {
				return err
			}
			if err := announceOnset(ctx, q, mid.UUID(), a, now); err != nil {
				return err
			}
			return notifyOverdue(ctx, q, mid.UUID(), a, now)
		})
		failed.Add(fmt.Sprintf("%s/%s", c.CustomerID, c.Currency), err)
	}
	return failed.Err()
}

// CustomerChange announces the transitions change makes to a customer's
// delinquency by moving its policy (its billing policy or trust level), in
// the caller's transaction (d bound to it, the customer locked).
func CustomerChange(ctx context.Context, d *db.DB, customer uuid.UUID, now time.Time, change func() error) error {
	mid, err := merchant.Require(ctx)
	if err != nil {
		return err
	}
	s, err := settings(ctx, d)
	if err != nil {
		return err
	}
	q := d.Gen(ctx)
	before, err := loadAll(ctx, q, mid.UUID(), s, []uuid.UUID{customer}, now)
	if err != nil {
		return err
	}
	if err := change(); err != nil {
		return err
	}
	after, err := loadAll(ctx, q, mid.UUID(), s, []uuid.UUID{customer}, now)
	if err != nil {
		return err
	}
	return announcePolicyChange(ctx, q, mid.UUID(), before, after, now)
}

// MerchantPolicyChange announces the transitions a change to the merchant's
// settings made at now: each customer owing an overdue usage invoice, held
// to previous and then to current.
func MerchantPolicyChange(ctx context.Context, d *db.DB, previous, current merchantconfig.Settings, now time.Time) error {
	mid, err := merchant.Require(ctx)
	if err != nil {
		return err
	}
	return d.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		q := d.NewWithPgxTx(tx).Gen(ctx)
		load := func(s merchantconfig.Settings) ([]*account, error) {
			return loadAllWithTier(ctx, q, mid.UUID(), s, nil, now, func(in gen.ListCustomerPolicyInputsRow) (string, error) {
				key := merchantconfig.TierAccount{CustomerID: in.CustomerID, Currency: in.Currency}
				inputs, err := merchantconfig.PaymentTierInputs(ctx, q, mid.UUID(), []merchantconfig.TierAccount{key})
				if err != nil {
					return "", err
				}
				payment := inputs[key]
				return s.TrustTier(in.Currency, in.AssignedTier, payment.NetPaidAmount, payment.FirstPaidAt, now), nil
			})
		}
		before, err := load(previous)
		if err != nil {
			return err
		}
		after, err := load(current)
		if err != nil {
			return err
		}
		return announcePolicyChange(ctx, q, mid.UUID(), before, after, now)
	})
}

// announcePolicyChange records each account's transition from before to
// after, the same invoices under another policy: caused by its oldest
// overdue invoice.
func announcePolicyChange(ctx context.Context, q *gen.Queries, merchantID uuid.UUID, before, after []*account, now time.Time) error {
	was := make(map[Key]account, len(before))
	for _, a := range before {
		was[a.Key] = *a
	}
	for _, a := range after {
		b, ok := was[a.Key]
		if !ok {
			continue
		}
		if err := announceOnset(ctx, q, merchantID, b, now); err != nil {
			return err
		}
		cause := a.at(now).Cause
		if cause == uuid.Nil {
			cause = b.at(now).Cause
		}
		if err := announceChange(ctx, q, merchantID, b, *a, cause, now); err != nil {
			return err
		}
	}
	return nil
}
