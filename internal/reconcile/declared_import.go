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
	"github.com/open-rails/openrails/internal/findings"
	"github.com/open-rails/openrails/internal/lifecycle"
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
// import runs. A declared end is settled history, written directly with its
// recorded reason (unknown when the source did not record one) and dates (no
// cancel date when the source did not record one). Rows without one seed as
// `unverified` and Decide resolves them: a payment of the paid cycle adopts,
// declines within the window go past_due with grace, roster-dead cancels,
// evidence-starved stays parked. A paid-through no payment covers is the
// source's claim: the row stays unverified until its provider's read settles
// it. A provider-run row whose price the source did not know lands unverified
// with no price, adding no MRR, and waits for its price (RecoverUnknowns); a
// start or end it did not record stays NULL, bounded by the evidence the book
// holds (first_seen_at, last_seen_at).

// DeclaredSubscriptionFact is one subscription's host-declared facts.
type DeclaredSubscriptionFact struct {
	AcceptedSchedule *billing.DeclaredProviderSchedule
	CollectionPolicy models.CollectionPolicy
	SourceID         string // host's stable id (result reporting)
	Customer         uuid.UUID
	// PriceID is uuid.Nil when the source did not know the price: ProductID
	// then names what the subscription grants.
	PriceID            uuid.UUID
	ProductID          uuid.UUID
	Rail               string
	RailSubscriptionID string // required (idempotency key with Rail); hosts synthesize a stable one for rail-less legacy rows
	// PspID is the PSP that owns the declared row. Required: the import must
	// state which of the merchant's accounts the legacy book came from.
	PspID uuid.UUID
	// StartedAt is zero when the source did not record the start: it lands
	// NULL, and FirstSeenAt, the earliest evidence the book holds that it had
	// begun, bounds it.
	StartedAt   time.Time
	FirstSeenAt time.Time
	PaidThrough *time.Time // the source's paid-through: a claim unless a declared payment covers it
	// End is the source's end of the subscription, nil while it is live. A
	// zero End.At is an end the source did not date: it lands NULL, and
	// LastSeenAt, the latest evidence the book holds that it was live,
	// bounds it.
	End                *billing.DeclaredEnd
	LastSeenAt         time.Time
	DunningLive        bool // legacy dunning schedule still live at AsOf
	DunningRetries     int  // legacy retry count → retry_attempts (forensics)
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
	// ServiceEndedAt is when an imported ended fact's access ended, where its
	// MRR ends.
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

// DeclaredCoverage is the importer's claim to cover the whole book plus its
// typed confirmation. SubscriptionsExhaustive says "this call is the
// merchant's entire book", which a count must confirm, so a batching
// importer that forgets to clear it is refused. A subscription the batch
// omits is not visited: no absence cancels anything.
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
		return fmt.Errorf("declared import: refusing an EXHAUSTIVE book with zero subscriptions: it claims the merchant has none. Send the book, or declare it non-exhaustive")
	}
	if c.ExpectedSubscriptions == nil {
		return fmt.Errorf("declared import: an EXHAUSTIVE book must declare expected_subscriptions to confirm it is the whole book. This call carries %d", got)
	}
	if *c.ExpectedSubscriptions != got {
		return fmt.Errorf("declared import: refusing an EXHAUSTIVE book: expected_subscriptions says %d but the call carries %d, so it is not the whole book", *c.ExpectedSubscriptions, got)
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
		switch {
		case f.End == nil && f.DunningLive:
			entry.Status = SubscriptionStatusPastDue
		case f.End == nil:
			entry.Status = SubscriptionStatusActive
		case f.End.Reason == billing.EndPaymentFailed:
			entry.Status = SubscriptionStatusExpired
		default:
			entry.Status = SubscriptionStatusCanceled
		}
		if f.End != nil {
			entry.RawStatus = declaredEndStatus + string(f.End.Reason)
		}
		snap.Subscriptions = append(snap.Subscriptions, entry)
	}

	priceCache := map[uuid.UUID]gen.BillingPrice{}
	reads, err := readDeclared(ctx, q, merchantID, facts)
	if err != nil {
		return out, fmt.Errorf("declared import: read the book's names: %w", err)
	}

	// New ended rows nothing else in the book touches land together.
	ended := &endedLane{named: map[providerKey]int{}, charged: map[string]bool{}}
	for i := range facts {
		ended.named[providerKeyOf(&facts[i])]++
	}
	for _, t := range txns {
		ended.charged[t.SubscriptionID] = true
	}
	landFact := func(i int, lane bool) error {
		f := &facts[i]
		block := func(reason string) { out[f.SourceID] = DeclaredOutcome{Code: DeclaredBlocked, Reason: reason} }
		if f.SourceID == "" {
			return fmt.Errorf("declared import: fact %d has no SourceID", i)
		}
		if _, dup := out[f.SourceID]; dup {
			block("duplicate SourceID in batch")
			return nil
		}
		// The rail decides: every NMI schedule is dunned by OpenRails. Engine
		// history uses canonical archive restore, never this import.
		f.CollectionPolicy = models.ProviderCollectionPolicy(f.Rail)
		if f.RailSubscriptionID == "" || f.Rail == "" {
			block("rail and rail_subscription_id are required (synthesize a stable id for rail-less legacy rows)")
			return nil
		}
		switch {
		case f.Customer == uuid.Nil:
			block("customer is required")
			return nil
		case f.PriceID == uuid.Nil && f.ProductID == uuid.Nil:
			block("price is required, or the product it grants when the source does not know its price")
			return nil
		case f.PriceID != uuid.Nil && f.ProductID != uuid.Nil:
			block("set price or product, not both: a price names its product")
			return nil
		case f.PaymentMethodUnresolved:
			block("payment_method names an instrument that is not declared in this book or stored for this customer")
			return nil
		}

		priced := f.PriceID != uuid.Nil
		var price gen.BillingPrice
		if !priced {
			switch {
			case !models.ProviderRunRail(models.Rail(f.Rail)):
				block("only a provider-run subscription (nmi, ccbill, stripe) may omit its price: OpenRails collects the others at it")
				return nil
			case f.AcceptedSchedule != nil:
				block("accepted_schedule states a price's terms: name the price")
				return nil
			}
			product, err := reads.product(f.ProductID)
			if errors.Is(err, pgx.ErrNoRows) {
				block("product not found")
				return nil
			} else if err != nil {
				return fmt.Errorf("declared import: load product %s: %w", f.ProductID, err)
			}
			// No price: access follows the paid period its source records.
			price = gen.BillingPrice{MerchantID: merchantID, ProductID: product.ID, ProviderAccessDefault: true}
		}
		cached, ok := priceCache[f.PriceID]
		if priced && ok {
			price = cached
		}
		if priced && !ok {
			scopeMerchantID, scopeErr := merchant.Require(ctx)
			if scopeErr != nil {
				return scopeErr
			}
			p, err := q.GetPriceByID(ctx, gen.GetPriceByIDParams{MerchantID: scopeMerchantID.UUID(), ID: f.PriceID})
			if err != nil {
				if errors.Is(err, pgx.ErrNoRows) {
					block("price not found")
					return nil
				}
				return fmt.Errorf("declared import: load price %s: %w", f.PriceID, err)
			}
			price = p
			priceCache[f.PriceID] = p
		}
		if f.StartedAt.IsZero() {
			f.FirstSeenAt = earliestEvidence(f, txns, asOf)
		}
		if reason := invalidEnd(f.End, f.StartedAt, asOf); reason != "" {
			block(reason)
			return nil
		}
		if f.endUnknown() {
			// An end its source did not date stays unknown, bounded by the
			// latest evidence the book holds that it was live.
			f.LastSeenAt = lastEvidence(f, txns)
		}
		// A provider-run subscription bills a provider price of its own PSP.
		if priced && models.ProviderRunRail(models.Rail(f.Rail)) {
			if !price.ProviderOwned {
				block("a provider-run subscription names a provider price; this price is OpenRails' own")
				return nil
			}
			if reads.bound(price.ID, f.PspID) != 1 {
				block("the provider price is not the subscription PSP's")
				return nil
			}
		}

		// A live provider schedule freezes its accepted terms as enrollment
		// does: declared, else proven by the book's own paid cycle. Unproven
		// terms leave the schedule unresolved, never invented.
		unprovenSchedule, derived := "", false
		if priced && (f.Rail == string(models.RailNMI) || f.Rail == string(models.RailCCBill)) && f.End == nil && f.AcceptedSchedule == nil {
			f.AcceptedSchedule, unprovenSchedule = derivedSchedule(f, price, txns)
			derived = true
		}
		if schedule := f.AcceptedSchedule; schedule != nil {
			if schedule.SourceReference == "" || schedule.Amount <= 0 || schedule.FirstDueAt.IsZero() || (schedule.IntervalHours <= 0 || schedule.IntervalHours%24 != 0 || schedule.IntervalMonths != 0) && (schedule.IntervalMonths <= 0 || schedule.IntervalMonths > 1200 || schedule.IntervalHours != 0) || schedule.Quantity != nil && *schedule.Quantity <= 0 || moneyutil.RequireFiatCurrency(string(schedule.Currency)) != nil {
				block("accepted_schedule requires verified reference, amount, currency, cadence and first renewal boundary")
				return nil
			}
			if currency := moneyutil.NormalizeCurrency(string(schedule.Currency)); currency != price.Currency {
				block(fmt.Sprintf("accepted_schedule is in %s; its price is in %s", currency, price.Currency))
				return nil
			}
			if schedule.Quantity != nil && schedule.Amount%int64(*schedule.Quantity) != 0 {
				block("accepted_schedule's amount is no whole amount per seat of its quantity")
				return nil
			}
		}

		// The paid period ends at the paid-through. Its start is recorded only
		// when it is the subscription's first period (its own start, a cycle
		// of a known price before the paid-through, or later); any other start
		// is unknown, never derived: access runs from the record to the end.
		var periodStart, periodEnd *time.Time
		if f.PaidThrough != nil && !f.PaidThrough.IsZero() {
			end := f.PaidThrough.UTC()
			if !f.StartedAt.IsZero() && end.After(f.StartedAt) {
				cycleStart, known := end, false
				switch {
				case price.BillingIntervalMonths != nil && *price.BillingIntervalMonths > 0:
					cycleStart, known = end.AddDate(0, -int(*price.BillingIntervalMonths), 0), true
				case price.BillingIntervalHours != nil && *price.BillingIntervalHours > 0:
					cycleStart, known = end.Add(-time.Duration(*price.BillingIntervalHours)*time.Hour), true
				}
				if start := f.StartedAt.UTC(); known && !cycleStart.After(start) {
					periodStart = &start
				}
			}
			periodEnd = &end
		}

		// An end on a rail that deletes remotely is the source's claim, a read
		// settling it before anything is sent: while its schedule may still
		// bill; for no recorded reason or a failed payment, which a later
		// charge on that schedule refutes (the read recovers the reason too);
		// and for a runway past as_of, which the provider's payments must
		// cover. A member's own cancel stands. An undated end waits for its
		// provider to date it instead.
		claimed := f.End != nil && !f.endUnknown() && rails.RemoteDeleteOnTerminalCancel(models.Rail(f.Rail)) &&
			(f.End.ScheduleLive || f.End.Reason == billing.EndUnknown || f.End.Reason == billing.EndPaymentFailed || f.End.At.After(asOf))
		held := claimed && f.End.ScheduleLive
		// A paid-through no declared payment covers is the source's claim.
		paidClaim := authority == HostFacts && f.End == nil && !f.DunningLive && f.PaidThrough != nil && !f.PaidThrough.IsZero() &&
			!paidCycleCovered(f, price, txns)
		existing, err := reads.subscription(ctx, f)
		exists := err == nil
		wasCanceled := exists && existing.Status == string(models.StatusCanceled)
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return fmt.Errorf("declared import: lookup %s/%s: %w", f.Rail, f.RailSubscriptionID, err)
		}

		var subID uuid.UUID
		outcome := DeclaredAlreadyPresent
		if exists && existing.CustomerID != f.Customer {
			// The rail key belongs to someone else locally — never silently
			// adopt or converge another customer's row.
			block("rail subscription id already belongs to a different customer")
			return nil
		}
		// A held row is the provider's diff to correct, and a provider row
		// no host book rewrites: either is skipped untouched.
		if skip := heldSkip(exists, authority, existing.FactsAuthority); skip != "" {
			out[f.SourceID] = DeclaredOutcome{Code: DeclaredAlreadyPresent, Reason: skip}
			if history != nil {
				history.skip(f.RailSubscriptionID, skip)
			}
			return nil
		}
		if exists {
			if existing.CollectionPolicy != string(f.CollectionPolicy) {
				block("existing agreement has a different immutable collection policy")
				return nil
			}
			subID = existing.ID
			// A later book may know what an earlier one did not.
			if reason, err := fillDeclaredUnknowns(ctx, database, existing, f, priced, asOf); err != nil {
				return fmt.Errorf("declared import: fill in %s: %w", f.SourceID, err)
			} else if reason != "" {
				block(reason)
				return nil
			}
			if existing.PriceID == nil && !priced {
				// It waits for its price: nothing else of it is decided.
				out[f.SourceID] = DeclaredOutcome{Code: DeclaredAlreadyPresent, SubscriptionID: subID}
				return nil
			}
			// A schedule already accepted (declared, enrolled or read from the
			// provider's record) stands: the book does not derive another.
			if derived {
				accepted, err := q.ListProviderSchedules(ctx, gen.ListProviderSchedulesParams{MerchantID: merchantID, SubscriptionID: subID, ProviderReference: f.RailSubscriptionID})
				if err != nil {
					return fmt.Errorf("declared import: load accepted schedules of %s: %w", f.SourceID, err)
				}
				if len(accepted) > 0 {
					f.AcceptedSchedule, unprovenSchedule = nil, ""
				}
			}
		} else if lane && ended.takes(f, held, unprovenSchedule) {
			ended.add(endedFact{i: i, f: f, price: price, periodStart: periodStart, periodEnd: periodEnd, claimed: claimed, priced: priced})
			// Its source id is taken: a later fact naming it is a duplicate.
			out[f.SourceID] = DeclaredOutcome{Code: DeclaredImported}
			return nil
		} else {
			// A savepoint keeps a refused insert (a twin live row holding the
			// customer's slot) from poisoning the book transaction.
			err = database.RunInTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
				var err error
				txq := db.NewWithPgxTx(logger, tx).Gen(ctx)
				switch {
				case f.End != nil:
					subID, err = insertDeclaredCanceled(ctx, txq, merchantID, f, price, periodStart, periodEnd, authority, asOf)
				case !priced:
					if subID, err = insertDeclaredUnpriced(ctx, txq, merchantID, f, price, periodStart, periodEnd, authority, asOf); err == nil {
						// Its provider renews it while its price is unknown:
						// access is held across a renewal as for any row.
						var locked *models.Subscription
						txdb := db.NewWithPgxTx(logger, tx)
						if locked, err = subscriptions.NewSubscriptionRepo(txdb).GetByIDForUpdate(ctx, subID); err == nil {
							err = lc.EnsureRenewalGrace(ctx, txdb, locked)
						}
					}
				default:
					subID, err = materializeDeclaredUnknown(ctx, txq, merchantID, f, periodStart, periodEnd, authority)
				}
				if err != nil || !held {
					return err
				}
				// A claimed end holds the customer's product until a read
				// settles it: taken with the insert, a product the
				// customer already holds blocks the row, not the book.
				return txq.MarkProviderStopPending(ctx, gen.MarkProviderStopPendingParams{ID: subID, MerchantID: merchantID, At: asOf})
			})
			if pgErr := (*pgconn.PgError)(nil); errors.As(err, &pgErr) && pgErr.Code == "23505" {
				block("lifecycle conflict: " + pgErr.ConstraintName)
				return nil
			}
			if err != nil {
				block(err.Error())
				return nil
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
				return fmt.Errorf("declared import: stamp evidence for %s: %w", f.SourceID, err)
			}
		}

		// Vault linkage (dunning rebills need subscription→payment_method).
		if f.PaymentMethodID != nil && *f.PaymentMethodID != uuid.Nil {
			if err := q.LinkImportedSubscriptionPaymentMethod(ctx, gen.LinkImportedSubscriptionPaymentMethodParams{
				ID: subID, MerchantID: merchantID, PaymentMethodID: *f.PaymentMethodID,
			}); err != nil {
				return fmt.Errorf("declared import: link payment method for %s: %w", f.SourceID, err)
			}
		}

		sub, err := repo.GetByID(ctx, subID)
		if err != nil {
			return fmt.Errorf("declared import: load %s: %w", subID, err)
		}
		if outcome == DeclaredImported {
			book.create(sub)
		}
		if schedule := f.AcceptedSchedule; schedule != nil {
			bill, err := scheduleBill(ctx, q, sub, price, string(schedule.Currency), schedule.Amount, schedule.Quantity, schedule.IntervalHours)
			if err != nil {
				return fmt.Errorf("declared import: %w", err)
			}
			if err := observed.DeclareSchedule(ctx, database, schedule.SourceReference, bill, schedule.FirstDueAt, schedule.IntervalHours, schedule.IntervalMonths, asOf); err != nil {
				return fmt.Errorf("declared import accepted schedule %s: %w", f.SourceID, err)
			}
		}
		if unprovenSchedule != "" {
			if err := recordUnresolvedSchedule(ctx, database.Gen(ctx), sub, unprovenSchedule, nil); err != nil {
				return fmt.Errorf("declared import: retain unresolved schedule %s: %w", f.SourceID, err)
			}
		}
		if outcome == DeclaredImported && f.HasUnknowns() {
			if err := recordImportUnknowns(ctx, database.Gen(ctx), sub, f, txns); err != nil {
				return fmt.Errorf("declared import: record what %s does not know: %w", f.SourceID, err)
			}
		}
		if (f.End != nil || !priced) && outcome == DeclaredImported {
			// Fresh row from settled history, or one waiting for its price:
			// written faithfully above; no decider pass, but money truth
			// still lands (a receipt no bill holds without the price is a
			// finding).
			if err := retainingUnresolved(ctx, database, sub, subscriptionTxns(txns, f.RailSubscriptionID), func(kept []RemoteTransaction) error {
				return database.RunInTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
					_, err := backfillSubscriptionPayments(ctx, database.NewWithPgxTx(tx), sub, kept, asOf, declaredImportLookback)
					return err
				})
			}); err != nil {
				return fmt.Errorf("declared import: backfill %s: %w", f.SourceID, err)
			}
			// Declared ended while the provider-side schedule may still bill,
			// or for no recorded reason: the source's claim, the marker of a
			// live schedule taken at the insert, in the book's one transaction.
			if claimed {
				if err := claims.Record(ctx, sub, string(f.End.Reason), f.End.At); err != nil {
					return fmt.Errorf("declared import: record the end claim of %s: %w", f.SourceID, err)
				}
			}
			if paidClaim {
				if err := claimPaidThrough(ctx, database, f, subID, asOf); err != nil {
					return fmt.Errorf("declared import: record the paid-through claim of %s: %w", f.SourceID, err)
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
				if paidClaim {
					// The book's own date is no provider boundary.
					factSnap.Subscriptions = withoutBoundary(snap.Subscriptions, f.RailSubscriptionID)
				}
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
					return nil
				}
				return fmt.Errorf("declared import: converge %s: %w", f.SourceID, err)
			}
			// A row an earlier book held live lands the end this book
			// records, as a first import lands it.
			if f.End != nil && exists && !wasCanceled {
				if err := redateDeclaredEnd(ctx, database, lc, f, subID, asOf); err != nil {
					return fmt.Errorf("declared import: land the end of %s: %w", f.SourceID, err)
				}
			}
			// A row the book ends while its schedule may still bill is the
			// source's claim too.
			if claimed && !wasCanceled {
				if err := claimDeclaredEnd(ctx, database, claims, f, subID, held, asOf); err != nil {
					return fmt.Errorf("declared import: record the end claim of %s: %w", f.SourceID, err)
				}
			}
			if paidClaim {
				if err := claimPaidThrough(ctx, database, f, subID, asOf); err != nil {
					return fmt.Errorf("declared import: record the paid-through claim of %s: %w", f.SourceID, err)
				}
			}
		}
		out[f.SourceID] = DeclaredOutcome{Code: outcome, SubscriptionID: subID}
		if outcome == DeclaredImported && f.End != nil && !f.endUnknown() {
			end := f.End.At.UTC()
			o := out[f.SourceID]
			o.ServiceEndedAt = &end
			out[f.SourceID] = o
		}
		return nil
	}
	for i := range facts {
		if err := landFact(i, true); err != nil {
			return out, err
		}
	}
	retry, err := ended.land(ctx, logger, database, merchantID, authority, asOf, txns, book, claims, out)
	if err != nil {
		return out, err
	}
	for _, i := range retry {
		delete(out, facts[i].SourceID)
		if err := landFact(i, false); err != nil {
			return out, err
		}
	}
	if book.needsAdmission() {
		return out, ErrDeclaredAdmission
	}
	return out, book.end(ctx, database)
}

// insertDeclaredCanceled writes a declared end directly: settled history
// keeps the reason and dates its source recorded, and no more (the decider
// would stamp them at AsOf).
func insertDeclaredCanceled(
	ctx context.Context,
	q *gen.Queries,
	merchantID uuid.UUID,
	f *DeclaredSubscriptionFact,
	price gen.BillingPrice,
	periodStart, periodEnd *time.Time,
	authority FactsAuthority,
	asOf time.Time,
) (uuid.UUID, error) {
	row := declaredCanceledRow(merchantID, f, price, periodStart, periodEnd, authority, asOf)
	if _, err := q.CreateSubscription(ctx, row); err != nil {
		// A race with a concurrent writer trips the (merchant, rail, sub-id)
		// unique index — a loud blocked row, never silent corruption.
		return uuid.Nil, fmt.Errorf("insert canceled subscription: %w", err)
	}
	return row.ID, nil
}

// declaredCanceledRow is the row a declared end writes, its id new.
func declaredCanceledRow(merchantID uuid.UUID, f *DeclaredSubscriptionFact, price gen.BillingPrice, periodStart, periodEnd *time.Time, authority FactsAuthority, asOf time.Time) gen.CreateSubscriptionParams {
	cancelType := string(declaredCancelType(f.End.Reason))
	endedAt, lastSeen := f.end()
	priceID := declaredPriceID(f)
	var canceledAt *time.Time
	if f.End.CanceledAt != nil {
		at := f.End.CanceledAt.UTC()
		canceledAt = &at
	}
	updatedAt := asOf
	if endedAt != nil && endedAt.Before(updatedAt) {
		updatedAt = *endedAt
	}
	started, firstSeen := f.start()
	feedback := "imported: declared " + string(f.End.Reason)
	return gen.CreateSubscriptionParams{
		CollectionPolicy:            string(f.CollectionPolicy),
		ID:                          uuidutil.NewV7(),
		MerchantID:                  merchantID,
		CustomerID:                  f.Customer,
		ProductID:                   price.ProductID,
		PriceID:                     priceID,
		AccessDurationHoursSnapshot: price.AccessDurationHours, ProviderAccessDefaultSnapshot: price.ProviderAccessDefault,
		Status:                string(models.StatusCanceled),
		StartedAt:             started,
		FirstSeenAt:           firstSeen,
		EndedAt:               endedAt,
		LastSeenAt:            lastSeen,
		CurrentPeriodStartsAt: periodStart,
		CurrentPeriodEndsAt:   periodEnd,
		Rail:                  f.Rail,
		RailSubscriptionID:    f.RailSubscriptionID,
		CancelFeedback:        &feedback,
		CancelType:            &cancelType,
		CanceledAt:            canceledAt,
		CreatedAt:             f.createdAt(asOf),
		UpdatedAt:             updatedAt,
		PspID:                 f.PspID,
		FactsAuthority:        string(authority),
	}
}

// insertDeclaredUnpriced writes a live row whose price its source did not
// know: unverified, on its declared product, with access through the paid
// period its source records. It adds no MRR and no decider pass runs on it
// until its price is known.
func insertDeclaredUnpriced(
	ctx context.Context,
	q *gen.Queries,
	merchantID uuid.UUID,
	f *DeclaredSubscriptionFact,
	price gen.BillingPrice,
	periodStart, periodEnd *time.Time,
	authority FactsAuthority,
	asOf time.Time,
) (uuid.UUID, error) {
	id := uuidutil.NewV7()
	started, firstSeen := f.start()
	if _, err := q.CreateSubscription(ctx, gen.CreateSubscriptionParams{
		CollectionPolicy:              string(f.CollectionPolicy),
		ID:                            id,
		MerchantID:                    merchantID,
		CustomerID:                    f.Customer,
		ProductID:                     price.ProductID,
		ProviderAccessDefaultSnapshot: price.ProviderAccessDefault,
		Status:                        string(models.StatusUnverified),
		StartedAt:                     started,
		FirstSeenAt:                   firstSeen,
		CurrentPeriodStartsAt:         periodStart,
		CurrentPeriodEndsAt:           periodEnd,
		Rail:                          f.Rail,
		RailSubscriptionID:            f.RailSubscriptionID,
		CreatedAt:                     f.createdAt(asOf),
		UpdatedAt:                     asOf,
		PspID:                         f.PspID,
		FactsAuthority:                string(authority),
	}); err != nil {
		return uuid.Nil, fmt.Errorf("insert unpriced subscription: %w", err)
	}
	return id, nil
}

// start is the fact's start, or nil with its bound when the source recorded
// none.
func (f *DeclaredSubscriptionFact) start() (*time.Time, *time.Time) {
	if f.StartedAt.IsZero() {
		seen := f.FirstSeenAt.UTC()
		return nil, &seen
	}
	at := f.StartedAt.UTC()
	return &at, nil
}

// HasUnknowns is a fact its source left incomplete: no price, no start or an
// undated end, which the provider's record may fill in.
func (f *DeclaredSubscriptionFact) HasUnknowns() bool {
	return f.PriceID == uuid.Nil || f.StartedAt.IsZero() || f.endUnknown()
}

// endUnknown is an end its source recorded without its date.
func (f *DeclaredSubscriptionFact) endUnknown() bool {
	return f.End != nil && f.End.At.IsZero()
}

// end is the fact's end, or nil with its bound when the source did not date
// it.
func (f *DeclaredSubscriptionFact) end() (*time.Time, *time.Time) {
	if f.endUnknown() {
		seen := f.LastSeenAt.UTC()
		return nil, &seen
	}
	at := f.End.At.UTC()
	return &at, nil
}

// knownFrom is when the fact is known to exist from: its start, else its
// bound.
func (f *DeclaredSubscriptionFact) knownFrom() time.Time {
	if f.StartedAt.IsZero() {
		return f.FirstSeenAt.UTC()
	}
	return f.StartedAt.UTC()
}

// createdAt is the row's creation instant: its start, else when the import
// recorded it.
func (f *DeclaredSubscriptionFact) createdAt(asOf time.Time) time.Time {
	if f.StartedAt.IsZero() {
		return asOf.UTC()
	}
	return f.StartedAt.UTC()
}

// declaredPriceID is the fact's price, nil when its source did not know it.
func declaredPriceID(f *DeclaredSubscriptionFact) *uuid.UUID {
	if f.PriceID == uuid.Nil {
		return nil
	}
	id := f.PriceID
	return &id
}

// earliestEvidence is the earliest instant the book shows a subscription
// whose start it did not record had begun: a transaction of it, its cancel,
// its end, else the book's horizon. Its paid-through is the source's claim,
// and the cycle before it an inference: neither is evidence.
func earliestEvidence(f *DeclaredSubscriptionFact, txns []RemoteTransaction, asOf time.Time) time.Time {
	at := asOf.UTC()
	seen := func(t time.Time) {
		if !t.IsZero() && t.Before(at) {
			at = t.UTC()
		}
	}
	for _, t := range txns {
		if t.SubscriptionID == f.RailSubscriptionID {
			seen(t.OccurredAt)
		}
	}
	if f.End != nil {
		if f.End.CanceledAt != nil {
			seen(*f.End.CanceledAt)
		}
		seen(f.End.At)
	}
	return at
}

// lastEvidence is the latest instant the book shows a subscription whose
// end it did not date was live: a charge attempt of it or its cancel, else
// when it is known to exist from. Its paid-through is the source's claim, no
// evidence.
func lastEvidence(f *DeclaredSubscriptionFact, txns []RemoteTransaction) time.Time {
	at := f.knownFrom()
	seen := func(t time.Time) {
		if t.After(at) {
			at = t.UTC()
		}
	}
	for _, t := range txns {
		if t.SubscriptionID == f.RailSubscriptionID && chargeAttempt(t.Type) {
			seen(t.OccurredAt)
		}
	}
	if f.End.CanceledAt != nil {
		seen(*f.End.CanceledAt)
	}
	return at
}

// redateDeclaredEnd lands the end a book records on a row an earlier book
// held live, as a first import lands it: ended at end.at (an undated end
// unknown, bounded by the latest evidence), decided when the book says (nil
// when it does not), of its recorded reason. The decider ended it at the
// book's horizon; what it dated there moves: the cancel decision to the
// book's date (else undated, known by as_of), the MRR change to an end at or
// before as_of, and an undated end's history is written again as a first
// import's, adding no MRR and no churn until it is dated. Access beyond the
// recorded end ends with the book's admitted effects.
func redateDeclaredEnd(ctx context.Context, database *db.DB, lc *subscriptions.SubscriptionLifecycleService, f *DeclaredSubscriptionFact, subID uuid.UUID, asOf time.Time) error {
	sub, err := subscriptions.NewSubscriptionRepo(database).GetByIDForUpdate(ctx, subID)
	if err != nil || sub.Status != models.StatusCanceled {
		return err
	}
	var canceledAt *time.Time
	if f.End.CanceledAt != nil {
		at := f.End.CanceledAt.UTC()
		canceledAt = &at
	}
	end, lastSeen := f.end()
	kind := declaredCancelType(f.End.Reason)
	q := database.Gen(ctx)
	if _, err := q.RedateDeclaredEnd(ctx, gen.RedateDeclaredEndParams{MerchantID: sub.MerchantID, ID: sub.ID, EndedAt: end, LastSeenAt: lastSeen, CanceledAt: canceledAt,
		CancelType: string(kind), Now: asOf}); err != nil {
		return err
	}
	if err := q.RedateCancellation(ctx, gen.RedateCancellationParams{DecidedAt: canceledAt, AsOf: asOf.UTC(), MerchantID: sub.MerchantID, SubscriptionID: sub.ID}); err != nil {
		return err
	}
	switch {
	case end == nil && sub.PriceID != uuid.Nil:
		if err := q.RestateMRRHistory(ctx, gen.RestateMRRHistoryParams{MerchantID: sub.MerchantID, SubscriptionIds: []uuid.UUID{sub.ID}, AsOf: asOf.UTC()}); err != nil {
			return err
		}
	case end != nil && !end.After(asOf):
		if err := q.RedateEndMRR(ctx, gen.RedateEndMRRParams{EndedAt: *end, CancelType: string(kind), MerchantID: sub.MerchantID, SubscriptionID: sub.ID}); err != nil {
			return err
		}
	}
	// An undated end ended by the book's horizon.
	cut := asOf.UTC()
	if end != nil {
		cut = maxTime(*end, cut)
	}
	if sub.EndedAt != nil && !sub.EndedAt.After(cut) {
		return nil
	}
	return lc.EndSubscriptionAccessAsOf(ctx, database, sub, cut)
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
	started, firstSeen := f.start()
	rows, err := q.ReconcileMaterializeSubscription(ctx, gen.ReconcileMaterializeSubscriptionParams{
		CollectionPolicy:   string(f.CollectionPolicy),
		MerchantID:         merchantID,
		Status:             string(models.StatusUnverified),
		Rail:               f.Rail,
		RailSubscriptionID: f.RailSubscriptionID,
		PeriodStartsAt:     periodStart,
		PeriodEndsAt:       periodEnd,
		StartedAt:          started,
		FirstSeenAt:        firstSeen,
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
func claimDeclaredEnd(ctx context.Context, database *db.DB, claims *EndClaims, f *DeclaredSubscriptionFact, subID uuid.UUID, held bool, asOf time.Time) error {
	sub, err := subscriptions.NewSubscriptionRepo(database).GetByID(ctx, subID)
	if err != nil || sub.Status != models.StatusCanceled {
		return err
	}
	if held {
		if err := database.Gen(ctx).MarkProviderStopPending(ctx, gen.MarkProviderStopPendingParams{ID: sub.ID, MerchantID: sub.MerchantID, At: asOf}); err != nil {
			return err
		}
	}
	return claims.Record(ctx, sub, string(f.End.Reason), f.End.At)
}

// declaredEndStatus prefixes a declared roster entry's raw status with the
// end's recorded reason.
const declaredEndStatus = "declared:"

// invalidEnd is why a declared end cannot land, "" when it can. A cancel is
// dated only as its source dated it, never after the book's horizon or the
// end it caused.
func invalidEnd(e *billing.DeclaredEnd, started, asOf time.Time) string {
	if e == nil {
		return ""
	}
	switch e.Reason {
	case billing.EndUserCanceled, billing.EndChargeback, billing.EndPaymentFailed, billing.EndUnknown:
	default:
		return fmt.Sprintf("end.reason %q is none of user_canceled, chargeback, payment_failed or unknown", e.Reason)
	}
	switch {
	case e.At.IsZero() && e.ScheduleLive:
		return "end.at is required while the schedule may still bill: a held end names when access ends"
	case !e.At.IsZero() && e.At.Before(started):
		return "end.at is before started_at"
	case e.CanceledAt == nil:
		return ""
	case e.CanceledAt.After(asOf):
		return "end.canceled_at is after as_of: a cancel the book has not seen yet"
	case !e.At.IsZero() && e.CanceledAt.After(e.At):
		return "end.canceled_at is after end.at: a cancel recorded after the end did not cause it; declare the end without canceled_at"
	}
	return ""
}

// declaredCancelType is how a declared end's reason is stored. One its
// source did not state is unknown, from a host's book or a PSP import alike:
// a provider read or a later book refines it.
func declaredCancelType(reason billing.EndReason) models.CancelType {
	switch reason {
	case billing.EndUserCanceled:
		return models.CancelTypeUser
	case billing.EndChargeback:
		return models.CancelTypeChargeback
	case billing.EndPaymentFailed:
		return models.CancelTypeExpired
	}
	return models.CancelTypeUnknown
}

// declaredKind is the lifecycle kind of the end a declared snapshot records
// for railSubID, "" when it records none.
func declaredKind(snap *RemoteSnapshot, rail, railSubID string) lifecycle.CancelKind {
	if snap == nil || snap.Provider != ProviderDeclared {
		return ""
	}
	for _, s := range snap.Subscriptions {
		if !rails.SameSubscription(rail, s.RailSubscriptionID, railSubID) || !strings.HasPrefix(s.RawStatus, declaredEndStatus) {
			continue
		}
		return lifecycle.CancelKind(declaredCancelType(billing.EndReason(strings.TrimPrefix(s.RawStatus, declaredEndStatus))))
	}
	return ""
}

// paidCycleCovered reports whether a declared approved charge of the fact's
// subscription paid the cycle its paid-through ends.
func paidCycleCovered(f *DeclaredSubscriptionFact, price gen.BillingPrice, txns []RemoteTransaction) bool {
	end := f.PaidThrough.UTC()
	var start time.Time
	switch {
	case price.BillingIntervalMonths != nil && *price.BillingIntervalMonths > 0:
		start = end.AddDate(0, -int(*price.BillingIntervalMonths), 0)
	case price.BillingIntervalHours != nil && *price.BillingIntervalHours > 0:
		start = end.Add(-time.Duration(*price.BillingIntervalHours) * time.Hour)
	default:
		return false
	}
	start = start.Add(-24 * time.Hour)
	for _, t := range txns {
		if t.Success && chargeAttempt(t.Type) && t.SubscriptionID == f.RailSubscriptionID && !t.OccurredAt.Before(start) && t.OccurredAt.Before(end) {
			return true
		}
	}
	return false
}

// withoutBoundary is the roster with railSubID's next billing date removed.
func withoutBoundary(subs []RemoteSubscription, railSubID string) []RemoteSubscription {
	out := slices.Clone(subs)
	for i := range out {
		if out[i].RailSubscriptionID == railSubID {
			out[i].NextBillingAt = nil
		}
	}
	return out
}

// claimPaidThrough records the source's paid-through of a row the book left
// unverified on it.
func claimPaidThrough(ctx context.Context, database *db.DB, f *DeclaredSubscriptionFact, subID uuid.UUID, asOf time.Time) error {
	sub, err := subscriptions.NewSubscriptionRepo(database).GetByID(ctx, subID)
	if err != nil || sub.Status != models.StatusUnverified || sub.CurrentPeriodEndsAt == nil || !sub.CurrentPeriodEndsAt.Equal(f.PaidThrough.UTC()) {
		return err
	}
	return database.Gen(ctx).RecordPaidThroughClaim(ctx, gen.RecordPaidThroughClaimParams{MerchantID: sub.MerchantID, SubscriptionID: sub.ID,
		PaidThrough: f.PaidThrough.UTC(), ClaimedAt: asOf})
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
// imported book, as enrollment freezes them: the declared plan's cadence and
// a first due one cycle before the paid-through, anchored by the book's
// approved charge of the plan's amount on that day, or by one whose stated
// next billing date is the paid-through. A charge elsewhere in the cycle
// anchors nothing: the schedule's billing day is unknown. A reason is
// returned when the book does not prove them.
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
	firstDay, endDay := first.Truncate(24*time.Hour), end.Truncate(24*time.Hour)
	reason := "the book holds no approved charge for the paid cycle"
	for i := range txns {
		t := &txns[i]
		day := t.OccurredAt.UTC().Truncate(24 * time.Hour)
		if t.SubscriptionID != f.RailSubscriptionID || !t.Success || !chargeAttempt(t.Type) || t.StripeBill != nil ||
			day.Before(firstDay) || !day.Before(endDay) {
			continue
		}
		currency := moneyutil.NormalizeCurrency(t.Currency)
		amount, err := t.nativeIn(currency)
		switch {
		case err != nil || currency != price.Currency || amount != price.Amount:
			reason = "the paid cycle's charge differs from the declared price"
			continue
		case t.NextBillingAt != nil && !t.NextBillingAt.UTC().Truncate(24*time.Hour).Equal(endDay):
			reason = "the paid cycle's next billing date differs from the paid-through"
			continue
		case t.NextBillingAt == nil && !day.Equal(firstDay):
			reason = "the paid cycle's charge falls on no billing day the paid-through implies: its schedule's anchor is unknown"
			continue
		}
		return &billing.DeclaredProviderSchedule{SourceReference: "import:" + f.SourceID, Amount: amount, Currency: catalog.Currency(currency), IntervalHours: hours, FirstDueAt: first}, ""
	}
	return nil, reason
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
	_, err := findings.Raise(ctx, q, findings.Observation{MerchantID: sub.MerchantID,
		FindingType: FindingScheduleUnresolved, SubjectKey: "subscription:" + sub.ID.String(),
		Status: "requires_review", RecommendedAction: &action, Evidence: evidence})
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
			var paid []RemoteTransaction
			if err := retainingUnresolved(ctx, txdb, sub, h.txns[id], func(kept []RemoteTransaction) error {
				paid = kept
				// Collector/outcome rollback must match database rollback before retrying.
				return txdb.RunInTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
					_, err := backfillSubscriptionPayments(ctx, txdb.NewWithPgxTx(tx), sub, kept, now, declaredImportLookback)
					return err
				})
			}); err != nil {
				return err
			}
			// Its MRR history was written before its bills: one that paid
			// other than its price is written again at what it paid.
			if other, err := paidOtherThanPrice(ctx, txdb.Gen(ctx), sub, paid); err != nil || !other {
				return err
			}
			return txdb.Gen(ctx).RestateMRRHistory(ctx, gen.RestateMRRHistoryParams{MerchantID: sub.MerchantID, SubscriptionIds: []uuid.UUID{sub.ID}, AsOf: now})
		}); err != nil {
			return fmt.Errorf("declared import: record history of %s: %w", billing.SubscriptionID(id), err)
		}
	}
	return nil
}

// paidOtherThanPrice reports whether an approved charge of the subscription
// paid other than its price for its seats.
func paidOtherThanPrice(ctx context.Context, q *gen.Queries, sub *models.Subscription, txns []RemoteTransaction) (bool, error) {
	if sub.PriceID == uuid.Nil {
		return false, nil
	}
	price, err := q.GetPriceByID(ctx, gen.GetPriceByIDParams{MerchantID: sub.MerchantID, ID: sub.PriceID})
	if err != nil {
		return false, err
	}
	seats := int64(1)
	if sub.Quantity != nil && *sub.Quantity > 0 {
		seats = int64(*sub.Quantity)
	}
	for _, t := range txns {
		if !t.Success || !chargeAttempt(t.Type) || t.StripeBill != nil {
			continue
		}
		currency := moneyutil.NormalizeCurrency(t.Currency)
		if amount, err := t.nativeIn(currency); err != nil || currency != price.Currency || amount != price.Amount*seats {
			return true, nil
		}
	}
	return false, nil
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
