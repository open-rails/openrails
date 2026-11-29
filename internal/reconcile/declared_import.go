package reconcile

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/catalog"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/modules/invoices/observed"
	"github.com/open-rails/openrails/internal/modules/payments/rails"
	"github.com/open-rails/openrails/internal/modules/subscriptions"
	"github.com/open-rails/openrails/internal/shared/moneyutil"
	"github.com/open-rails/openrails/internal/shared/uuidutil"
)

// The DeclaredBilling import lands a host-declared snapshot of its legacy
// billing book through the same decider pipeline the pull, probe and webhook
// planes use. The host asserts facts; Decide classifies the ambiguous cohort
// at the declared AsOf horizon, so a book classifies identically whenever the
// import runs. Explicit cancel evidence (user_canceled / chargeback /
// provider_terminated) is settled history, written directly with faithful
// cancel_type and dates. Rows without it seed as `unknown` and Decide resolves
// them: alive with a future boundary adopts, declines within the window go
// past_due with grace, roster-dead cancels, evidence-starved stays parked.

// DeclaredCancelKind is the host's explicit cancel evidence vocabulary.
type DeclaredCancelKind string

const (
	DeclaredCancelNone               DeclaredCancelKind = ""
	DeclaredCancelUser               DeclaredCancelKind = "user_canceled"
	DeclaredCancelChargeback         DeclaredCancelKind = "chargeback"
	DeclaredCancelProviderTerminated DeclaredCancelKind = "provider_terminated"
)

// DeclaredSubscriptionFact is one subscription's host-declared facts.
type DeclaredSubscriptionFact struct {
	AcceptedSchedule   *billing.DeclaredProviderSchedule
	CollectionPolicy   models.CollectionPolicy
	SourceID           string // host's stable id (result reporting)
	Customer           uuid.UUID
	PriceID            uuid.UUID
	Rail               string
	RailSubscriptionID string // required (idempotency key with Rail); hosts synthesize a stable one for rail-less legacy rows
	// PspID is the PSP that owns the declared row. Required: the import must
	// state which of the merchant's accounts the legacy book came from.
	PspID              uuid.UUID
	StartedAt          time.Time
	PaidThrough        *time.Time // last paid-through evidence (legacy expiration)
	CancelKind         DeclaredCancelKind
	CancelAt           time.Time // required when CancelKind != none
	CancelScheduleLive bool      // provider-side recurring schedule NOT confirmed dead at AsOf: its end is a claim a read settles
	DunningLive        bool      // legacy dunning schedule still live at AsOf
	DunningRetries     int       // legacy retry count → retry_attempts (forensics)
	DunningLastRetryAt *time.Time
	PaymentMethodID    *uuid.UUID
	// PaymentMethodUnresolved: the fact names an instrument that is neither in
	// the book nor stored locally. The row is blocked rather than imported
	// without its card — an orphan must be visible.
	PaymentMethodUnresolved bool
	Evidence                []byte // verbatim legacy payload → gateway_response at seed
}

// DeclaredOutcome is one fact's import outcome.
type DeclaredOutcome struct {
	Code   string // imported | already_present | blocked
	Reason string
	// SubscriptionID is the row an imported fact created.
	SubscriptionID uuid.UUID
	// ServiceEndedAt is when an imported ended fact's paid service ended,
	// where its MRR ends (DeclaredSubscriptionFact.ServiceEnd).
	ServiceEndedAt *time.Time
}

const (
	DeclaredImported       = "imported"
	DeclaredAlreadyPresent = "already_present"
	DeclaredBlocked        = "blocked"
)

// FactsAuthority is whose facts a book's subscriptions keep
// (subscriptions.facts_authority).
type FactsAuthority string

const (
	// HostFacts: a host's legacy book. It converges its own rows and skips
	// the provider's.
	HostFacts FactsAuthority = "host"
	// ProviderFacts: the provider's records (a PSP import). It lands new rows
	// only; a held row's differences are proposals.
	ProviderFacts FactsAuthority = "provider"
)

// Reasons a book skips a row it found held.
const (
	SkippedProviderAuthority = "provider_authority"
	SkippedHeld              = "held"
)

// declaredImportLookback effectively unbounds the payment backfill: a legacy
// book's charges are all in recoverable scope by declaration.
const declaredImportLookback = 200 * 365 * 24 * time.Hour

// DeclaredCoverage is the importer's absence claim plus its typed
// confirmation. SubscriptionsExhaustive says "this call is the merchant's
// entire book": every local subscription not in the batch is canceled, so a
// batching importer that forgets to clear it cancels everything it did not
// send. A count tells the two apart where a boolean cannot.
type DeclaredCoverage struct {
	SubscriptionsExhaustive bool
	// ExpectedSubscriptions is required when SubscriptionsExhaustive. It must
	// equal the number of facts in the call.
	ExpectedSubscriptions *int
}

func (c DeclaredCoverage) validate(got int) error {
	if !c.SubscriptionsExhaustive {
		return nil
	}
	if got == 0 {
		return fmt.Errorf("declared import: refusing an EXHAUSTIVE book with zero subscriptions — that is an absence proof that would cancel every local subscription for this merchant. Send the book, or declare it non-exhaustive")
	}
	if c.ExpectedSubscriptions == nil {
		return fmt.Errorf("declared import: an EXHAUSTIVE book must declare expected_subscriptions (it cancels every local subscription it omits). This call carries %d", got)
	}
	if *c.ExpectedSubscriptions != got {
		return fmt.Errorf("declared import: refusing an EXHAUSTIVE book — expected_subscriptions says %d but the call carries %d. A partial batch declared exhaustive cancels every subscription it omits", *c.ExpectedSubscriptions, got)
	}
	return nil
}

// ImportDeclaredSubscriptions lands one merchant's declared facts. Must run on
// a merchant-scoped connection. asOf is the evidence horizon: Decide evaluates
// at it, and lc's clock should be pinned to it so lifecycle writes are
// deterministic. Idempotent: an existing (rail, rail_subscription_id) row is
// never lifecycle-touched by the direct lane and only moved forward by the
// decider lane; charges land ON CONFLICT DO NOTHING. Charges that are settled
// history go to history, when given, for RecordDeclaredHistory.
func ImportDeclaredSubscriptions(
	ctx context.Context, logger *slog.Logger,
	database *db.DB,
	lc *subscriptions.SubscriptionLifecycleService,
	claims *EndClaims,
	merchantID uuid.UUID,
	facts []DeclaredSubscriptionFact,
	txns []RemoteTransaction,
	coverage DeclaredCoverage,
	asOf time.Time,
	history *DeclaredHistory,
	authority FactsAuthority,
	book *DeclaredBook,
) (map[string]DeclaredOutcome, error) {
	if authority != HostFacts && authority != ProviderFacts {
		return nil, fmt.Errorf("declared import: unknown facts authority %q", authority)
	}
	if history != nil {
		ctx = context.WithValue(ctx, declaredHistoryKey{}, history)
	}
	if database == nil || lc == nil || book == nil || claims == nil {
		return nil, fmt.Errorf("declared import: db, lifecycle, end claims and book are required")
	}
	// Its cancels and provider stops are the book's admitted effects.
	book.begin()
	ctx = withDeclaredBook(ctx, book)
	if asOf.IsZero() {
		return nil, fmt.Errorf("declared import: AsOf horizon is required")
	}
	if err := coverage.validate(len(facts)); err != nil {
		return nil, err
	}
	// Every declared row is a provider row and must name its account.
	// billingimport resolves it first; this guard keeps a direct caller from
	// reaching the DB constraint with a bare FK error.
	imported := map[uuid.UUID]bool{}
	for i := range facts {
		if facts[i].PspID == uuid.Nil {
			return nil, fmt.Errorf("declared import: subscription %q names no PSP; a declared provider row must state the account it came from", facts[i].SourceID)
		}
		// The book is what we know of its PSPs as of asOf.
		if psp := facts[i].PspID; !imported[psp] {
			imported[psp] = true
			if err := RecordPSPImported(ctx, database, merchantID, psp, asOf); err != nil {
				return nil, fmt.Errorf("declared import: record what PSP %s brought: %w", psp, err)
			}
		}
	}
	out := make(map[string]DeclaredOutcome, len(facts))
	q := database.Gen(ctx)
	repo := subscriptions.NewSubscriptionRepo(database)

	// One declared snapshot for the whole batch: every fact gets a roster entry
	// (cancel facts as dead entries), all declared charges ride Transactions.
	snap := &RemoteSnapshot{
		Provider:     ProviderDeclared,
		FetchedAt:    asOf,
		Transactions: txns,
		Coverage:     SnapshotCoverage{SubscriptionsExhaustive: coverage.SubscriptionsExhaustive},
	}
	for i := range facts {
		f := &facts[i]
		entry := RemoteSubscription{
			RailSubscriptionID: f.RailSubscriptionID,
			NextBillingAt:      f.PaidThrough,
		}
		switch f.CancelKind {
		case DeclaredCancelNone:
			if f.DunningLive {
				entry.Status = SubscriptionStatusPastDue
			} else {
				entry.Status = SubscriptionStatusActive
			}
		case DeclaredCancelProviderTerminated:
			entry.Status = SubscriptionStatusExpired
		default:
			entry.Status = SubscriptionStatusCanceled
		}
		snap.Subscriptions = append(snap.Subscriptions, entry)
	}

	priceCache := map[uuid.UUID]gen.BillingPrice{}

	for i := range facts {
		f := &facts[i]
		block := func(reason string) { out[f.SourceID] = DeclaredOutcome{Code: DeclaredBlocked, Reason: reason} }
		if f.SourceID == "" {
			return out, fmt.Errorf("declared import: fact %d has no SourceID", i)
		}
		if _, dup := out[f.SourceID]; dup {
			block("duplicate SourceID in batch")
			continue
		}
		// The rail decides: every NMI schedule is dunned by OpenRails. Engine
		// history uses canonical archive restore, never this import.
		f.CollectionPolicy = models.ProviderCollectionPolicy(f.Rail)
		if f.RailSubscriptionID == "" || f.Rail == "" {
			block("rail and rail_subscription_id are required (synthesize a stable id for rail-less legacy rows)")
			continue
		}
		if f.Customer == uuid.Nil || f.PriceID == uuid.Nil || f.StartedAt.IsZero() {
			block("customer, price and started_at are required")
			continue
		}
		if f.CancelKind != DeclaredCancelNone && f.CancelAt.IsZero() {
			block("cancel evidence requires its timestamp")
			continue
		}
		if f.PaymentMethodUnresolved {
			block("payment_method names an instrument that is not declared in this book or stored for this customer")
			continue
		}

		price, ok := priceCache[f.PriceID]
		if !ok {
			scopeMerchantID, scopeErr := merchant.Require(ctx)
			if scopeErr != nil {
				return nil, scopeErr
			}
			p, err := q.GetPriceByID(ctx, gen.GetPriceByIDParams{MerchantID: scopeMerchantID.UUID(), ID: f.PriceID})
			if err != nil {
				if errors.Is(err, pgx.ErrNoRows) {
					block("price not found")
					continue
				}
				return out, fmt.Errorf("declared import: load price %s: %w", f.PriceID, err)
			}
			price = p
			priceCache[f.PriceID] = p
		}
		// A provider-run subscription bills a provider price of its own PSP.
		if f.Rail == string(models.RailNMI) || f.Rail == string(models.RailStripe) || f.Rail == string(models.RailCCBill) {
			if !price.ProviderOwned {
				block("a provider-run subscription names a provider price; this price is OpenRails' own")
				continue
			}
			bound, err := q.ListPricePSPBindings(ctx, gen.ListPricePSPBindingsParams{MerchantID: price.MerchantID, PriceIds: []uuid.UUID{price.ID}, PspID: &f.PspID})
			if err != nil {
				return out, fmt.Errorf("declared import: load price %s binding: %w", f.PriceID, err)
			}
			if len(bound) != 1 {
				block("the provider price is not the subscription PSP's")
				continue
			}
		}

		// A live provider schedule freezes its accepted terms as enrollment
		// does: declared, else proven by the book's own paid cycle. Unproven
		// terms leave the schedule unresolved, never invented.
		unprovenSchedule, derived := "", false
		if (f.Rail == string(models.RailNMI) || f.Rail == string(models.RailCCBill)) && f.CancelKind == DeclaredCancelNone && f.AcceptedSchedule == nil {
			f.AcceptedSchedule, unprovenSchedule = derivedSchedule(f, price, txns)
			derived = true
		}
		if schedule := f.AcceptedSchedule; schedule != nil {
			if schedule.SourceReference == "" || schedule.Amount <= 0 || schedule.FirstDueAt.IsZero() || (schedule.IntervalHours <= 0 || schedule.IntervalHours%24 != 0 || schedule.IntervalMonths != 0) && (schedule.IntervalMonths <= 0 || schedule.IntervalMonths > 1200 || schedule.IntervalHours != 0) || schedule.Quantity != nil && *schedule.Quantity <= 0 || moneyutil.RequireFiatCurrency(string(schedule.Currency)) != nil {
				block("accepted_schedule requires verified reference, amount, currency, cadence and first renewal boundary")
				continue
			}
			if currency := moneyutil.NormalizeCurrency(string(schedule.Currency)); currency != price.Currency {
				block(fmt.Sprintf("accepted_schedule is in %s; its price is in %s", currency, price.Currency))
				continue
			}
		}

		// Period pair from facts + catalog: the paid period is one billing cycle
		// wide, its start clamped to signup. This derivation lives HERE (next to
		// the catalog), not in each host's importer.
		var periodStart, periodEnd *time.Time
		if f.PaidThrough != nil && !f.PaidThrough.IsZero() {
			end := f.PaidThrough.UTC()
			start := f.StartedAt.UTC()
			if price.BillingIntervalHours != nil && *price.BillingIntervalHours > 0 {
				if s := end.Add(-time.Duration(*price.BillingIntervalHours) * time.Hour); s.After(start) {
					start = s
				}
			}
			if end.After(start) {
				periodStart, periodEnd = &start, &end
			}
		}

		// A canceled row whose provider schedule may still be live is the
		// source's claim on a rail that deletes remotely: read before
		// anything is sent.
		claimed := f.CancelKind != DeclaredCancelNone && f.CancelScheduleLive && rails.RemoteDeleteOnTerminalCancel(models.Rail(f.Rail))
		existing, err := q.GetSubscriptionByPSPSubID(ctx, gen.GetSubscriptionByPSPSubIDParams{MerchantID: merchantID, PspID: f.PspID,
			Rail:               f.Rail,
			RailSubscriptionID: f.RailSubscriptionID,
		})
		exists := err == nil
		wasCanceled := exists && existing.Status == string(models.StatusCanceled)
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return out, fmt.Errorf("declared import: lookup %s/%s: %w", f.Rail, f.RailSubscriptionID, err)
		}

		var subID uuid.UUID
		outcome := DeclaredAlreadyPresent
		if exists && existing.CustomerID != f.Customer {
			// The rail key belongs to someone else locally — never silently
			// adopt or converge another customer's row.
			block("rail subscription id already belongs to a different customer")
			continue
		}
		// A held row is the provider's diff to correct, and a provider row
		// no host book rewrites: either is skipped untouched.
		if skip := heldSkip(exists, authority, existing.FactsAuthority); skip != "" {
			out[f.SourceID] = DeclaredOutcome{Code: DeclaredAlreadyPresent, Reason: skip}
			if history != nil {
				history.skip(f.RailSubscriptionID, skip)
			}
			continue
		}
		if exists {
			if existing.CollectionPolicy != string(f.CollectionPolicy) {
				block("existing agreement has a different immutable collection policy")
				continue
			}
			subID = existing.ID
			// A schedule already accepted (declared, enrolled or read from the
			// provider's record) stands: the book does not derive another.
			if derived {
				accepted, err := q.ListProviderSchedules(ctx, gen.ListProviderSchedulesParams{MerchantID: merchantID, SubscriptionID: subID, ProviderReference: f.RailSubscriptionID})
				if err != nil {
					return out, fmt.Errorf("declared import: load accepted schedules of %s: %w", f.SourceID, err)
				}
				if len(accepted) > 0 {
					f.AcceptedSchedule, unprovenSchedule = nil, ""
				}
			}
		} else {
			// A savepoint keeps a refused insert (a twin live row holding the
			// customer's slot) from poisoning the book transaction.
			err = database.RunInTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
				var err error
				txq := db.NewWithPgxTx(logger, tx).Gen(ctx)
				if f.CancelKind != DeclaredCancelNone {
					if subID, err = insertDeclaredCanceled(ctx, txq, merchantID, f, price, periodStart, periodEnd, authority); err != nil || !claimed {
						return err
					}
					// A claimed end holds the customer's product until a read
					// settles it: taken with the insert, a product the
					// customer already holds blocks the row, not the book.
					return txq.MarkProviderStopPending(ctx, gen.MarkProviderStopPendingParams{ID: subID, MerchantID: merchantID, At: asOf})
				} else {
					subID, err = materializeDeclaredUnknown(ctx, txq, merchantID, f, periodStart, periodEnd, authority)
				}
				return err
			})
			if pgErr := (*pgconn.PgError)(nil); errors.As(err, &pgErr) && pgErr.Code == "23505" {
				block("lifecycle conflict: " + pgErr.ConstraintName)
				continue
			}
			if err != nil {
				block(err.Error())
				continue
			}
			outcome = DeclaredImported
		}

		// Seed-time forensics: verbatim legacy payload + dunning history land on
		// the new row only — existing rows' gateway_response/retry evidence is
		// engine-owned.
		if outcome == DeclaredImported && (len(f.Evidence) > 0 || f.DunningRetries > 0 || f.DunningLastRetryAt != nil) {
			if err := q.StampImportedSubscriptionEvidence(ctx, gen.StampImportedSubscriptionEvidenceParams{
				ID: subID, MerchantID: merchantID, GatewayResponse: nilIfEmptyBytes(f.Evidence),
				RetryAttempts: int64(f.DunningRetries), LastRetryAt: f.DunningLastRetryAt,
			}); err != nil {
				return out, fmt.Errorf("declared import: stamp evidence for %s: %w", f.SourceID, err)
			}
		}

		// Vault linkage (dunning rebills need subscription→payment_method).
		if f.PaymentMethodID != nil && *f.PaymentMethodID != uuid.Nil {
			if err := q.LinkImportedSubscriptionPaymentMethod(ctx, gen.LinkImportedSubscriptionPaymentMethodParams{
				ID: subID, MerchantID: merchantID, PaymentMethodID: *f.PaymentMethodID,
			}); err != nil {
				return out, fmt.Errorf("declared import: link payment method for %s: %w", f.SourceID, err)
			}
		}

		sub, err := repo.GetByID(ctx, subID)
		if err != nil {
			return out, fmt.Errorf("declared import: load %s: %w", subID, err)
		}
		if outcome == DeclaredImported {
			book.create(sub)
		}
		if schedule := f.AcceptedSchedule; schedule != nil {
			bill, err := scheduleBill(ctx, q, sub, price, string(schedule.Currency), schedule.Amount, schedule.Quantity, schedule.IntervalHours)
			if err != nil {
				return out, fmt.Errorf("declared import: %w", err)
			}
			if err := observed.DeclareSchedule(ctx, database, schedule.SourceReference, bill, schedule.FirstDueAt, schedule.IntervalHours, schedule.IntervalMonths, asOf); err != nil {
				return out, fmt.Errorf("declared import accepted schedule %s: %w", f.SourceID, err)
			}
		}
		if unprovenSchedule != "" {
			if err := recordUnresolvedSchedule(ctx, database.Gen(ctx), sub, unprovenSchedule, nil); err != nil {
				return out, fmt.Errorf("declared import: retain unresolved schedule %s: %w", f.SourceID, err)
			}
		}
		if f.CancelKind != DeclaredCancelNone && outcome == DeclaredImported {
			// Fresh row from settled history: written faithfully above; no decider
			// pass, but money truth still lands.
			if err := retainingUnresolved(ctx, database, sub, subscriptionTxns(txns, f.RailSubscriptionID), func(kept []RemoteTransaction) error {
				return database.RunInTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
					_, err := backfillSubscriptionPayments(ctx, database.NewWithPgxTx(tx), sub, kept, asOf, declaredImportLookback)
					return err
				})
			}); err != nil {
				return out, fmt.Errorf("declared import: backfill %s: %w", f.SourceID, err)
			}
			// Declared canceled but the provider-side schedule was not
			// confirmed dead at AsOf: the source's claim, with the marker
			// taken at the insert, in the book's one transaction.
			if claimed {
				if err := claims.Record(ctx, sub, string(f.CancelKind), f.ServiceEnd()); err != nil {
					return out, fmt.Errorf("declared import: record the end claim of %s: %w", f.SourceID, err)
				}
			}
		} else {
			// Fresh ambiguous rows and every pre-existing row (incremental
			// re-import) converge against the declared snapshot at AsOf. A row
			// canceled between dumps carries a roster-dead entry, so the
			// decider lands the terminal transition (cancel_type 'provider' at
			// AsOf; faithful cancel types apply to first import only);
			// already-terminal rows take no transition but still backfill
			// charges. No first-pull floor: the declaration is the
			// observation, so AsOf is the floor.
			// A lifecycle conflict is an expected per-source block: a nested
			// transaction (savepoint) keeps its constraint error from poisoning
			// the book transaction. Any other error rolls back the whole book.
			err := retainingUnresolved(ctx, database, sub, snap.Transactions, func(kept []RemoteTransaction) error {
				factSnap := *snap
				factSnap.Transactions = kept
				mark := book.mark()
				err := database.RunInTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
					txdb := db.NewWithPgxTx(logger, tx)
					_, err := convergeSubscriptionFromSnapshotLookback(ctx, logger, txdb, lc, sub, &factSnap, asOf, 0, declaredImportLookback, time.Time{})
					if err != nil || outcome != DeclaredImported {
						return err
					}
					// A retained unverified row may need no lifecycle transition.
					// Give it the same explicit renewal-hold grace as native runtime
					// subscriptions without extending its immutable paid grants.
					locked, err := subscriptions.NewSubscriptionRepo(txdb).GetByIDForUpdate(ctx, sub.ID)
					if err != nil {
						return err
					}
					return lc.EnsureRenewalGrace(ctx, txdb, locked)
				})
				if err != nil {
					book.reset(mark)
				}
				return err
			})
			if err != nil {
				var pgErr *pgconn.PgError
				if errors.As(err, &pgErr) && pgErr.Code == "23505" {
					// Another live row already owns the customer's lifecycle slot
					// (e.g. subscriptions_customer_id_product_id_key: a twin on
					// a different rail). The row stays parked as seeded — block
					// loudly instead of failing the whole batch.
					block("lifecycle conflict: " + pgErr.ConstraintName)
					continue
				}
				return out, fmt.Errorf("declared import: converge %s: %w", f.SourceID, err)
			}
			// A row the book ends while its schedule may still bill is the
			// source's claim too.
			if claimed && !wasCanceled {
				if err := claimDeclaredEnd(ctx, database, claims, f, subID, asOf); err != nil {
					return out, fmt.Errorf("declared import: record the end claim of %s: %w", f.SourceID, err)
				}
			}
		}
		out[f.SourceID] = DeclaredOutcome{Code: outcome}
		if outcome == DeclaredImported {
			o := DeclaredOutcome{Code: outcome, SubscriptionID: subID}
			if f.CancelKind != DeclaredCancelNone {
				end := f.ServiceEnd()
				o.ServiceEndedAt = &end
			}
			out[f.SourceID] = o
		}
	}
	if book.needsAdmission() {
		return out, ErrDeclaredAdmission
	}
	return out, book.end(ctx, database)
}

// ServiceEnd is when an ended fact's paid service ended: its paid-through
// end, whether it was canceled for that end or recorded canceled after it
// lapsed; an immediate end (a chargeback or a provider's termination) at its
// cancel when that came first; without a paid-through end, its cancel.
func (f *DeclaredSubscriptionFact) ServiceEnd() time.Time {
	cancel := f.CancelAt.UTC()
	if f.PaidThrough == nil || f.PaidThrough.IsZero() {
		return cancel
	}
	end := f.PaidThrough.UTC()
	if f.CancelKind != DeclaredCancelUser && cancel.Before(end) {
		return cancel
	}
	return end
}

// insertDeclaredCanceled writes an explicitly-canceled fact directly: settled
// history keeps its faithful cancel_type and dates (the decider would stamp
// 'expired' at AsOf, losing user/chargeback semantics).
func insertDeclaredCanceled(
	ctx context.Context,
	q *gen.Queries,
	merchantID uuid.UUID,
	f *DeclaredSubscriptionFact,
	price gen.BillingPrice,
	periodStart, periodEnd *time.Time,
	authority FactsAuthority,
) (uuid.UUID, error) {

	var cancelType string
	switch f.CancelKind {
	case DeclaredCancelUser:
		cancelType = string(models.CancelTypeUser)
	case DeclaredCancelChargeback:
		cancelType = string(models.CancelTypeChargeback)
	case DeclaredCancelProviderTerminated:
		// Only a PSP import read the provider; a host's book saying it ended
		// is a failed rebill, an expired end its provider read refines.
		cancelType = string(models.CancelTypeExpired)
		if authority == ProviderFacts {
			cancelType = string(models.CancelTypeProvider)
		}
	default:
		return uuid.Nil, fmt.Errorf("unsupported cancel kind %q", f.CancelKind)
	}

	canceledAt := f.CancelAt.UTC()
	// Cancel-with-runway keeps the paid-through end; otherwise access ended at the cancel.
	endedAt := canceledAt
	if f.PaidThrough != nil && f.PaidThrough.After(canceledAt) {
		endedAt = f.PaidThrough.UTC()
	}
	feedback := "imported: declared " + string(f.CancelKind)

	id := uuidutil.NewV7()
	priceID := f.PriceID
	if _, err := q.CreateSubscription(ctx, gen.CreateSubscriptionParams{
		CollectionPolicy:            string(f.CollectionPolicy),
		ID:                          id,
		MerchantID:                  merchantID,
		CustomerID:                  f.Customer,
		ProductID:                   price.ProductID,
		PriceID:                     &priceID,
		AccessDurationHoursSnapshot: price.AccessDurationHours, ProviderAccessDefaultSnapshot: price.ProviderAccessDefault,
		Status:                string(models.StatusCanceled),
		StartedAt:             f.StartedAt.UTC(),
		EndedAt:               &endedAt,
		CurrentPeriodStartsAt: periodStart,
		CurrentPeriodEndsAt:   periodEnd,
		Rail:                  f.Rail,
		RailSubscriptionID:    f.RailSubscriptionID,
		CancelFeedback:        &feedback,
		CancelType:            &cancelType,
		CanceledAt:            &canceledAt,
		CreatedAt:             f.StartedAt.UTC(),
		UpdatedAt:             canceledAt,
		PspID:                 f.PspID,
		FactsAuthority:        string(authority),
	}); err != nil {
		// A race with a concurrent writer trips the (merchant, rail, sub-id)
		// unique index — a loud blocked row, never silent corruption.
		return uuid.Nil, fmt.Errorf("insert canceled subscription: %w", err)
	}
	return id, nil
}

// materializeDeclaredUnknown seeds the ambiguous lane through the pull path's
// own materialization: spec snapshots from the catalog, idempotent by
// (rail, rail_subscription_id), born `unknown` for the decider to resolve.
func materializeDeclaredUnknown(
	ctx context.Context,
	q *gen.Queries,
	merchantID uuid.UUID,
	f *DeclaredSubscriptionFact,
	periodStart, periodEnd *time.Time,
	authority FactsAuthority,
) (uuid.UUID, error) {
	started := f.StartedAt.UTC()
	rows, err := q.ReconcileMaterializeSubscription(ctx, gen.ReconcileMaterializeSubscriptionParams{
		CollectionPolicy:   string(f.CollectionPolicy),
		MerchantID:         merchantID,
		Status:             string(models.StatusUnverified),
		Rail:               f.Rail,
		RailSubscriptionID: f.RailSubscriptionID,
		PeriodStartsAt:     periodStart,
		PeriodEndsAt:       periodEnd,
		StartedAt:          &started,
		CustomerID:         f.Customer,
		PspID:              f.PspID,
		PriceID:            f.PriceID,
		Rails:              []string{f.Rail},
		FactsAuthority:     string(authority),
	})
	if err != nil {
		return uuid.Nil, fmt.Errorf("materialize subscription: %w", err)
	}
	if len(rows) == 0 {
		// Raced an insert between lookup and materialize; re-read.
		existing, err := q.GetSubscriptionByPSPSubID(ctx, gen.GetSubscriptionByPSPSubIDParams{MerchantID: merchantID, PspID: f.PspID,
			Rail:               f.Rail,
			RailSubscriptionID: f.RailSubscriptionID,
		})
		if err != nil {
			return uuid.Nil, fmt.Errorf("materialize raced but row not found: %w", err)
		}
		if existing.CollectionPolicy != string(f.CollectionPolicy) {
			return uuid.Nil, errors.New("raced agreement has a different immutable collection policy")
		}
		return existing.ID, nil
	}
	return rows[0].ID, nil
}

// claimDeclaredEnd records the source's claim of a row the book ended, its
// slot held while its schedule may still bill.
func claimDeclaredEnd(ctx context.Context, database *db.DB, claims *EndClaims, f *DeclaredSubscriptionFact, subID uuid.UUID, asOf time.Time) error {
	sub, err := subscriptions.NewSubscriptionRepo(database).GetByID(ctx, subID)
	if err != nil || sub.Status != models.StatusCanceled {
		return err
	}
	if err := database.Gen(ctx).MarkProviderStopPending(ctx, gen.MarkProviderStopPendingParams{ID: sub.ID, MerchantID: sub.MerchantID, At: asOf}); err != nil {
		return err
	}
	return claims.Record(ctx, sub, string(f.CancelKind), f.ServiceEnd())
}

func nilIfEmptyBytes(b []byte) []byte {
	if len(b) == 0 {
		return nil
	}
	return b
}

// subscriptionTxns filters the batch transactions to one subscription.
// retainingUnresolved runs one subscription's import, setting aside each
// receipt no accepted bill can hold: it stays a durable finding and the rest
// of the book lands. A failed attempt rolls back before the next.
func retainingUnresolved(ctx context.Context, database *db.DB, sub *models.Subscription, txns []RemoteTransaction, run func([]RemoteTransaction) error) error {
	for {
		history := declaredHistoryOf(ctx)
		var saved *DeclaredHistory
		if history != nil && history.HasReceipts() {
			saved = history.clone()
		}
		err := run(txns)
		if err != nil && saved != nil {
			*history = *saved
		}
		var unresolved *UnresolvedReceiptError
		if !errors.As(err, &unresolved) {
			return err
		}
		kept := make([]RemoteTransaction, 0, len(txns))
		for _, t := range txns {
			if (t.TransactionID != unresolved.TransactionID && (sub.Rail != models.RailNMI || t.OriginalTransactionID != unresolved.TransactionID)) || !rails.SameSubscription(string(sub.Rail), t.SubscriptionID, sub.RailSubscriptionID) {
				kept = append(kept, t)
			}
		}
		if len(kept) == len(txns) {
			return err
		}
		if err := recordUnresolvedReceipt(ctx, database.Gen(ctx), sub, unresolved); err != nil {
			return err
		}
		if history != nil {
			for _, t := range txns {
				if rails.SameSubscription(string(sub.Rail), t.SubscriptionID, sub.RailSubscriptionID) && (t.TransactionID == unresolved.TransactionID || t.OriginalTransactionID == unresolved.TransactionID) {
					history.outcomes[declaredReceiptKey(t.SubscriptionID, t.TransactionID)] = DeclaredOutcome{Code: DeclaredBlocked, Reason: unresolved.Error()}
				}
			}
		}
		txns = kept
	}
}

// derivedSchedule proves a live provider schedule's accepted terms from the
// imported book, as enrollment freezes them: the declared plan's cadence, a
// first due one cycle before the paid-through, and the book's approved charge
// of the plan's amount inside that cycle. A reason is returned when the book
// does not prove them.
func derivedSchedule(f *DeclaredSubscriptionFact, price gen.BillingPrice, txns []RemoteTransaction) (*billing.DeclaredProviderSchedule, string) {
	if f.PaidThrough == nil || f.PaidThrough.IsZero() {
		return nil, "the book states no paid-through boundary"
	}
	if price.BillingIntervalMonths != nil {
		return nil, "calendar billing requires accepted_schedule with interval_months and the provider's original first_due_at; an hourly estimate cannot prove it"
	}
	if price.BillingIntervalHours == nil || *price.BillingIntervalHours <= 0 || *price.BillingIntervalHours%24 != 0 {
		return nil, "the declared price has no whole-day billing cadence"
	}
	hours := int(*price.BillingIntervalHours)
	end := f.PaidThrough.UTC()
	first := end.Add(-time.Duration(hours) * time.Hour)
	var proof *RemoteTransaction
	for i := range txns {
		t := &txns[i]
		day := t.OccurredAt.UTC().Truncate(24 * time.Hour)
		if t.SubscriptionID != f.RailSubscriptionID || !t.Success || !chargeAttempt(t.Type) || t.StripeBill != nil ||
			day.Before(first.Truncate(24*time.Hour)) || !day.Before(end.Truncate(24*time.Hour)) {
			continue
		}
		if proof == nil || t.OccurredAt.After(proof.OccurredAt) {
			proof = t
		}
	}
	if proof == nil {
		return nil, "the book holds no approved charge for the paid cycle"
	}
	currency := moneyutil.NormalizeCurrency(proof.Currency)
	amount, err := proof.nativeIn(currency)
	if err != nil || currency != price.Currency || amount != price.Amount {
		return nil, "the paid cycle's charge differs from the declared price"
	}
	if proof.NextBillingAt != nil && !proof.NextBillingAt.UTC().Truncate(24*time.Hour).Equal(end.Truncate(24*time.Hour)) {
		return nil, "the paid cycle's next billing date differs from the paid-through"
	}
	return &billing.DeclaredProviderSchedule{SourceReference: "import:" + f.SourceID, Amount: amount, Currency: catalog.Currency(currency), IntervalHours: hours, FirstDueAt: first}, ""
}

// FindingScheduleUnresolved is an imported live provider schedule whose
// accepted terms neither the book nor the provider's own recurring record
// proves.
const FindingScheduleUnresolved = "life.import.schedule_unresolved"

// recordUnresolvedSchedule keeps the finding open with why; provider is the
// provider's record that disagrees, when one was read.
func recordUnresolvedSchedule(ctx context.Context, q *gen.Queries, sub *models.Subscription, reason string, provider *providerRecord) error {
	fields := map[string]any{"subscription_id": billing.SubscriptionID(sub.ID).String(), "psp_id": billing.PSPID(sub.PspID).String(), "reason": reason}
	if provider != nil {
		fields["provider"] = provider
	}
	evidence, _ := json.Marshal(fields)
	action := "Declare this provider schedule's accepted terms (accepted_schedule) and import it again; until then its receipts stay unresolved and no renewal is inferred. A provider pull accepts the provider's own recurring record when it matches the subscription's price."
	_, err := q.UpsertReconciliationFinding(ctx, gen.UpsertReconciliationFindingParams{MerchantID: sub.MerchantID,
		FindingType: FindingScheduleUnresolved, SubjectKey: "subscription:" + sub.ID.String(),
		Severity: "high", Status: "requires_review", RecommendedAction: &action, Evidence: evidence})
	return err
}

// scheduleBill is the accepted recurring bill of a provider schedule on the
// subscription's price. Its line names what was bought, as an accepted
// purchase line does.
func scheduleBill(ctx context.Context, q *gen.Queries, sub *models.Subscription, price gen.BillingPrice, currency string, amount int64, quantity *int, intervalHours int) (observed.Bill, error) {
	seats := 1
	if quantity != nil {
		seats = *quantity
	}
	var interval *int
	if intervalHours > 0 {
		interval = &intervalHours
	}
	description := "Subscription"
	if product, err := q.GetProductByID(ctx, gen.GetProductByIDParams{MerchantID: sub.MerchantID, ID: price.ProductID}); err == nil && strings.TrimSpace(product.DisplayName) != "" {
		description = product.DisplayName
	} else if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return observed.Bill{}, fmt.Errorf("load product %s: %w", price.ProductID, err)
	}
	return observed.Bill{PSPID: sub.PspID, CustomerID: sub.CustomerID, SubscriptionID: &sub.ID,
		Owner: string(sub.CollectionPolicy), ProviderReference: sub.RailSubscriptionID, Currency: moneyutil.NormalizeCurrency(currency), Total: amount,
		Lines: []observed.Line{{PriceID: &price.ID, ProductID: &price.ProductID, Description: description,
			Quantity: quantity, UnitAmount: amount / int64(seats), Amount: amount,
			BillingIntervalHours: interval, AccessDurationHours: models.DerefIntPtr(price.AccessDurationHours), ProviderAccessDefault: price.ProviderAccessDefault}}}, nil
}

func subscriptionTxns(txns []RemoteTransaction, railSubID string) []RemoteTransaction {
	var out []RemoteTransaction
	for i := range txns {
		if txns[i].SubscriptionID == railSubID {
			out = append(out, txns[i])
		}
	}
	return out
}

// DeclaredHistory collects the book's charges that are settled history (see
// observed.HistoricalBill) while the book's transaction runs, so the import
// records them afterwards, one short transaction per subscription, rather
// than holding the merchant's invoice numbering for the whole batch.
type DeclaredHistory struct {
	subs     map[uuid.UUID]*models.Subscription
	txns     map[uuid.UUID][]RemoteTransaction
	order    []uuid.UUID
	seen     map[string]bool
	outcomes map[string]DeclaredOutcome
}

// NewDeclaredHistory returns an empty collector.
func NewDeclaredHistory() *DeclaredHistory {
	return &DeclaredHistory{subs: map[uuid.UUID]*models.Subscription{}, txns: map[uuid.UUID][]RemoteTransaction{}, seen: map[string]bool{}, outcomes: map[string]DeclaredOutcome{}}
}

// Len is the number of collected receipts.
func (h *DeclaredHistory) Len() int { return len(h.seen) }

func (h *DeclaredHistory) add(sub *models.Subscription, t RemoteTransaction) {
	key := sub.ID.String() + "\x1f" + t.TransactionID
	if h.seen[key] {
		return
	}
	h.seen[key] = true
	if _, ok := h.subs[sub.ID]; !ok {
		h.order = append(h.order, sub.ID)
	}
	h.subs[sub.ID] = sub
	t.ObservedBill = nil
	h.txns[sub.ID] = append(h.txns[sub.ID], t)
}

type declaredHistoryKey struct{}

func declaredHistoryOf(ctx context.Context) *DeclaredHistory {
	h, _ := ctx.Value(declaredHistoryKey{}).(*DeclaredHistory)
	return h
}

// RecordDeclaredHistory records the collected history after the book commits:
// one transaction per subscription. A receipt no bill can hold stays a
// finding and the rest land.
func RecordDeclaredHistory(ctx context.Context, database *db.DB, h *DeclaredHistory, now time.Time) error {
	if h == nil {
		return nil
	}
	ctx = context.WithValue(ctx, declaredHistoryKey{}, h)
	ctx = context.WithValue(ctx, recordingDeclaredHistoryKey{}, true)
	for _, id := range h.order {
		if err := database.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
			txdb := database.NewWithPgxTx(tx)
			sub, err := subscriptions.NewSubscriptionRepo(txdb).GetByID(ctx, id)
			if err != nil {
				return err
			}
			if _, err := txdb.Gen(ctx).LockCustomerForSpend(ctx, gen.LockCustomerForSpendParams{MerchantID: sub.MerchantID, ID: sub.CustomerID}); err != nil {
				return err
			}
			return retainingUnresolved(ctx, txdb, sub, h.txns[id], func(kept []RemoteTransaction) error {
				// Collector/outcome rollback must match database rollback before retrying.
				return txdb.RunInTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
					_, err := backfillSubscriptionPayments(ctx, txdb.NewWithPgxTx(tx), sub, kept, now, declaredImportLookback)
					return err
				})
			})
		}); err != nil {
			return fmt.Errorf("declared import: record history of %s: %w", billing.SubscriptionID(id), err)
		}
	}
	return nil
}

// heldSkip is why a book skips an existing row, "" when it may converge it.
func heldSkip(exists bool, book FactsAuthority, row string) string {
	switch {
	case !exists:
		return ""
	case book == ProviderFacts:
		return SkippedHeld
	case row == string(ProviderFacts):
		return SkippedProviderAuthority
	}
	return ""
}

// skip answers the receipts of a skipped subscription as skipped too.
func (h *DeclaredHistory) skip(subscription, reason string) {
	prefix := subscription + "\x1f"
	for key := range h.outcomes {
		if strings.HasPrefix(key, prefix) {
			h.outcomes[key] = DeclaredOutcome{Code: DeclaredAlreadyPresent, Reason: reason}
		}
	}
}

// Track requests an outcome for an NMI receipt even when its subscription is blocked.
func (h *DeclaredHistory) Track(subscription, transaction string) {
	h.outcomes[declaredReceiptKey(subscription, transaction)] = DeclaredOutcome{Code: DeclaredBlocked, Reason: "the subscription receipt was not recorded; resolve its import evidence and retry"}
}

func (h *DeclaredHistory) Outcome(subscription, transaction string) DeclaredOutcome {
	return h.outcomes[declaredReceiptKey(subscription, transaction)]
}

func declaredReceiptKey(subscription, transaction string) string {
	return subscription + "\x1f" + transaction
}

type recordingDeclaredHistoryKey struct{}

func (h *DeclaredHistory) clone() *DeclaredHistory {
	c := *h
	c.subs, c.seen, c.outcomes = maps.Clone(h.subs), maps.Clone(h.seen), maps.Clone(h.outcomes)
	c.order = slices.Clone(h.order)
	c.txns = make(map[uuid.UUID][]RemoteTransaction, len(h.txns))
	for id, txns := range h.txns {
		c.txns[id] = slices.Clone(txns)
	}
	return &c
}

func (h *DeclaredHistory) HasReceipts() bool { return len(h.outcomes) > 0 }
