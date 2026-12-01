package billingimport

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jonboulle/clockwork"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/destructive"
	"github.com/open-rails/openrails/internal/failpoint"
	"github.com/open-rails/openrails/internal/findings"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/modules/grants"
	"github.com/open-rails/openrails/internal/modules/mandates"
	"github.com/open-rails/openrails/internal/modules/money/books"
	"github.com/open-rails/openrails/internal/modules/parking"
	"github.com/open-rails/openrails/internal/modules/paymentmethods"
	"github.com/open-rails/openrails/internal/modules/payments"
	"github.com/open-rails/openrails/internal/modules/payments/charge"
	"github.com/open-rails/openrails/internal/modules/payments/rails"
	"github.com/open-rails/openrails/internal/modules/subscriptions"
	"github.com/open-rails/openrails/internal/reconcile"
	"github.com/open-rails/openrails/internal/shared/apperr"
	"github.com/open-rails/openrails/internal/shared/moneyutil"
	"github.com/open-rails/openrails/internal/shared/timeutil"
	"github.com/open-rails/openrails/internal/shared/uuidutil"
)

// The declared-facts vocabulary is the shared Client wire (billing.DeclaredBilling);
// these aliases keep the engine-side names.
type (
	DeclaredCustomer      = billing.DeclaredCustomer
	PSPRef                = billing.PSPRef
	DeclaredPaymentMethod = billing.DeclaredPaymentMethod
	DeclaredPSPCustomer   = billing.DeclaredPSPCustomer
	PaymentMethodRef      = billing.PaymentMethodRef
	DeclaredEnd           = billing.DeclaredEnd
	DunningEvidence       = billing.DunningEvidence
	DeclaredTransaction   = billing.DeclaredTransaction
	DeclaredSubscription  = billing.DeclaredSubscription
	DeclaredAdminGrant    = billing.DeclaredAdminGrant
	DeclaredBilling       = billing.DeclaredBilling
	Result                = billing.BillingImportResult
)

// Options borrows the runtime database; Import never opens or closes
// resources. MerchantID is already resolved: imports never interpret a public
// name.
type Options struct {
	DB         *db.DB
	MerchantID billing.MerchantID
	Book       DeclaredBilling
	// Clock is the runtime clock the post-import derivation evaluates at.
	Clock clockwork.Clock
	// Authority is whose facts the book's subscriptions keep: a host's book
	// (zero, the HTTP import) skips rows provider evidence owns; only a PSP
	// import passes reconcile.ProviderFacts, whose book skips every row
	// OpenRails already holds.
	Authority reconcile.FactsAuthority
	// Admissions admits the book's cancels and provider stops as Actor's
	// commands; a nil Actor is ctx's admitted actor.
	Admissions *destructive.Admissions
	Actor      *destructive.Actor
}

// Import lands a host-declared billing book. Explicitly canceled facts are
// written directly; the ambiguous cohort is seeded `unknown` and resolved by
// the decider against the declared snapshot at AsOf. Charges land idempotently
// by (rail, transaction_id). One merchant-scoped transaction: infrastructure
// failures roll back the whole book; per-source business refusals stay
// ordinary outcomes for the other rows. A book that cancels or stops a
// provider schedule is admitted as its actor's destructive commands and lands
// again under them (reconcile.DeclaredBook); a denied admission is a
// destructive.HeldError.
func Import(ctx context.Context, logger *slog.Logger, opts Options) (Result, error) {
	res := Result{Reasons: map[string]string{}}
	if ctx == nil {
		ctx = context.Background()
	}
	if opts.Book.AsOf.IsZero() {
		return res, apperr.Invalidf("import billing: Book.AsOf (evidence horizon) is required")
	}
	if err := rejectDeclaredPANs(opts.Book); err != nil {
		return res, err
	}
	// A transaction's kind is the source's to state, never assumed.
	for _, t := range opts.Book.Transactions {
		if strings.TrimSpace(t.Type) == "" {
			return res, apperr.Invalidf("transaction %s names no type (sale, refund, chargeback or decline)", t.TransactionID).WithParam("transactions")
		}
	}
	asOf := opts.Book.AsOf.UTC()
	authority := opts.Authority
	if authority == "" {
		authority = reconcile.HostFacts
	}

	database := opts.DB
	if database == nil {
		return res, fmt.Errorf("billing import requires the runtime database")
	}

	merchantID := opts.MerchantID
	if err := database.RequireMerchantID(ctx, merchantID); err != nil {
		return res, err
	}
	ctx = merchant.WithID(ctx, merchantID)

	book, err := respellHeld(ctx, database.Gen(ctx), merchantID.UUID(), opts.Book)
	if err != nil {
		return res, err
	}
	opts.Book = book
	railOf, err := receiptRails(book)
	if err != nil {
		return res, err
	}
	// The book's cancels and provider stops are its admitted effects.
	effects := reconcile.NewDeclaredBook(opts.Admissions, opts.Actor, asOf)
	release, err := reconcile.LockDeclaredBooks(ctx, database, merchantID)
	if err != nil {
		return res, err
	}
	defer release()
	var history *reconcile.DeclaredHistory
	var plans []plannedPurchase
	var historical []historicalPayment
	land := func(ctx context.Context, tx pgx.Tx) error {
		txdb := database.NewWithPgxTx(tx)
		qx := txdb.Qx(ctx)
		q := txdb.Gen(ctx)

		// Lifecycle clock pinned at AsOf so re-runs are deterministic. An
		// import sends no provider write: an end its lifecycle would stop at
		// the provider is the source's claim, read before anything is decided.
		lc := subscriptions.NewSubscriptionLifecycleService(txdb, nil, nil, nil, nil, nil, clockwork.NewFakeClockAt(asOf))
		claims := reconcile.NewEndClaims(txdb, asOf)
		lc.SetProviderCancelScheduler(claims)

		// Every provider-bound row carries a PSP: its own ref, else the book
		// default.
		psps, err := newPSPResolver(ctx, q, merchantID.UUID(), opts.Book.DefaultPSP)
		if err != nil {
			return err
		}

		// Customers first (subscriptions FK them).
		seen := map[uuid.UUID]struct{}{}
		if history.HasReceipts() {
			var customers []string
			for _, c := range opts.Book.Customers {
				if !c.Customer.IsZero() {
					seen[c.Customer.UUID()] = struct{}{}
				}
			}
			for _, s := range opts.Book.Subscriptions {
				if !s.Customer.IsZero() {
					seen[s.Customer.UUID()] = struct{}{}
				}
			}
			for id := range seen {
				customers = append(customers, id.String())
			}
			sort.Strings(customers)
			for _, id := range customers {
				customer := uuid.MustParse(id)
				if err := db.EnsureCustomerRow(ctx, qx, merchantID.UUID(), customer); err != nil {
					return err
				}
				if _, err := q.LockCustomerForSpend(ctx, gen.LockCustomerForSpendParams{MerchantID: merchantID.UUID(), ID: customer}); err != nil {
					return err
				}
			}
		}
		for _, c := range opts.Book.Customers {
			if c.Customer.IsZero() {
				continue
			}
			if _, ok := seen[c.Customer.UUID()]; ok {
				continue
			}
			if err := db.EnsureCustomerRow(ctx, qx, merchantID.UUID(), c.Customer.UUID()); err != nil {
				return fmt.Errorf("ensure customer %s: %w", c.Customer, err)
			}
			seen[c.Customer.UUID()] = struct{}{}
		}
		for _, s := range opts.Book.Subscriptions {
			if s.Customer.IsZero() {
				continue
			}
			if _, ok := seen[s.Customer.UUID()]; ok {
				continue
			}
			if err := db.EnsureCustomerRow(ctx, qx, merchantID.UUID(), s.Customer.UUID()); err != nil {
				return fmt.Errorf("ensure customer %s: %w", s.Customer, err)
			}
			seen[s.Customer.UUID()] = struct{}{}
		}

		// Purchases are checked and attributed with the book; each records in
		// its own transaction once the book commits.
		plans, err = planPurchases(ctx, q, merchantID.UUID(), psps, opts.Book.Purchases, asOf, &res)
		if err != nil {
			return err
		}

		historical, err = planHistoricalPayments(psps, opts.Book.HistoricalPayments, asOf, &res)
		if err != nil {
			return err
		}

		// Payment methods: idempotent by the PSP-scoped instrument identity. An
		// existing instrument is reusable only by the same customer and rail; the
		// assertion lives in this transaction so hosts do not need a racy precheck.
		pmIDs := map[string]uuid.UUID{}
		// declaredAgreements: a card's declared recurring agreement (the storing
		// transaction of its NMI schedules), which their mandates cite.
		declaredAgreements := map[uuid.UUID]string{}
		landed := map[landedVault]bool{}
		pmKey := paymentMethodKey
		for _, pm := range opts.Book.PaymentMethods {
			if pm.Rail == "" || pm.RailCustomerRef == "" || pm.Customer.IsZero() {
				return apperr.Invalidf("declared payment method requires rail, rail_customer_ref and customer")
			}
			if pm.RecurringTransactionID != "" && (!strings.EqualFold(string(pm.Rail), "nmi") || strings.TrimSpace(pm.RecurringTransactionID) != pm.RecurringTransactionID) {
				return apperr.Invalidf("recurring_transaction_id requires NMI and an unpadded transaction reference")
			}
			pmPSP, err := psps.resolve(pm.PSP, string(pm.Rail), fmt.Sprintf("payment method %s/%s", pm.Rail, pm.RailCustomerRef))
			if err != nil {
				return err
			}
			if strings.EqualFold(strings.TrimSpace(string(pm.Rail)), "nmi") {
				if _, err := q.LockCustomerForSpend(ctx, gen.LockCustomerForSpendParams{MerchantID: merchantID.UUID(), ID: pm.Customer.UUID()}); err != nil {
					return err
				}
				if err := paymentmethods.LockNativeVault(ctx, q, merchantID.UUID(), pmPSP, pm.RailCustomerRef); err != nil {
					return err
				}
				if err := paymentmethods.RequireNativeVaultAvailable(ctx, q, merchantID.UUID(), pmPSP, pm.RailCustomerRef, pm.RailMethodRef); err != nil {
					return err
				}
			}
			existing, err := q.GetPaymentMethodByPSPRefs(ctx, gen.GetPaymentMethodByPSPRefsParams{
				MerchantID: merchantID.UUID(), PspID: pmPSP, RailCustomerRef: pm.RailCustomerRef, RailMethodRef: pm.RailMethodRef,
			})
			id, owner, existingRail := existing.ID, existing.CustomerID, existing.Rail
			if errors.Is(err, pgx.ErrNoRows) {
				id = uuidutil.NewV7()
				// A card the source did not date is dated when OpenRails
				// recorded it, never by the book's as_of.
				created := pm.CreatedAt.UTC()
				if created.IsZero() {
					created = timeutil.FirstClock(opts.Clock).Now().UTC()
				}
				brand, last4, month, year := models.CardFromDetails(pm.Card).Columns()
				if _, err := q.CreatePaymentMethod(ctx, gen.CreatePaymentMethodParams{
					ID:              id,
					MerchantID:      merchantID.UUID(),
					CustomerID:      pm.Customer.UUID(),
					Rail:            string(pm.Rail),
					RailCustomerRef: pm.RailCustomerRef,
					RailMethodRef:   pm.RailMethodRef,
					PspID:           &pmPSP,
					Custodian:       models.CustodianPSP,
					CardBrand:       brand,
					CardLast4:       last4,
					CardExpMonth:    month,
					CardExpYear:     year,
					CreatedAt:       created,
					UpdatedAt:       created,
				}); err != nil {
					return fmt.Errorf("create payment method %s/%s: %w", pm.Rail, pm.RailCustomerRef, err)
				}
				// A vault landing links its provider customer: the
				// subscriptions parked waiting for it converge again.
				landed[landedVault{pmPSP, pm.RailCustomerRef}] = true
			} else if err != nil {
				return fmt.Errorf("lookup payment method %s/%s: %w", pm.Rail, pm.RailCustomerRef, err)
			} else if owner != pm.Customer.UUID() {
				return apperr.Conflictf("payment method %s/%s already belongs to customer %s, not %s", pm.Rail, pm.RailCustomerRef, owner, pm.Customer)
			} else if !strings.EqualFold(existingRail, string(pm.Rail)) {
				return apperr.Conflictf("payment method %s/%s is stored on rail %q, not %q", pm.Rail, pm.RailCustomerRef, existingRail, pm.Rail)
			}
			if pm.RecurringTransactionID != "" {
				declaredAgreements[id] = pm.RecurringTransactionID
			}
			pmIDs[pmKey(pmPSP, string(pm.Rail), pm.RailCustomerRef, pm.RailMethodRef)] = id
		}

		// Wake in one lock order.
		for _, v := range slices.SortedFunc(maps.Keys(landed), func(a, b landedVault) int {
			return cmp.Or(bytes.Compare(a.psp[:], b.psp[:]), strings.Compare(a.vault, b.vault))
		}) {
			if _, err := parking.Wake(ctx, txdb, v.psp, billing.ParkCustomerUnlinked, v.vault); err != nil {
				return err
			}
		}
		if err := claimPSPCustomers(ctx, txdb, merchantID.UUID(), psps, opts.Book.PSPCustomers, asOf, &res); err != nil {
			return err
		}

		// Transactions → the declared snapshot's charge events. An NMI or
		// CCBill charge must name the provider's own transaction: a synthetic
		// id is evidence, never a payment. An approved one without an amount
		// is read from the provider after the import, as is a transaction ref
		// (one known only by its id and customer).
		txns := make([]reconcile.RemoteTransaction, 0, len(opts.Book.Transactions))
		var unverified, attributed []DeclaredTransaction
		invoiceSnapshots := map[string][]byte{}
		for _, t := range opts.Book.Transactions {
			typ := reconcile.TransactionType(t.Type)
			if rail := railOf[t.RailSubscriptionID]; rail == string(models.RailNMI) || rail == string(models.RailCCBill) {
				charge := typ == reconcile.TransactionTypeSale || typ == reconcile.TransactionTypeDecline
				approved := typ == reconcile.TransactionTypeSale && t.Success
				switch {
				case charge && !providerTransactionID(rail, t.TransactionID):
					if approved {
						unverified = append(unverified, t)
					}
					continue
				case approved && t.Amount == 0:
					attributed = append(attributed, t)
					continue
				}
			}
			minor, err := moneyutil.NativeToRailMinorExact(string(t.Currency), t.Amount)
			if err != nil {
				return apperr.Invalidf("transaction %s amount: %v", t.TransactionID, err).WithParam("transactions")
			}
			invoice, err := declaredStripeBill(opts.Book, t, invoiceSnapshots)
			if err != nil {
				return apperr.Invalidf("transaction %s invoice: %v", t.TransactionID, err).WithParam("transactions")
			}
			txns = append(txns, reconcile.RemoteTransaction{
				StripeBill:            invoice,
				TransactionID:         t.TransactionID,
				OriginalTransactionID: t.OriginalTransactionID,
				SubscriptionID:        t.RailSubscriptionID,
				Type:                  typ,
				Success:               t.Success,
				AmountCents:           int64(minor),
				Currency:              string(t.Currency),
				OccurredAt:            t.OccurredAt.UTC(),
				NextBillingAt:         t.NextBillingAt,
			})
		}

		// The first approved sale the book states of each NMI schedule: its
		// customer-initiated recurring signup when it falls on the recorded
		// start's day, else a candidate NMI confirms.
		firstScheduleSale := map[string]reconcile.RemoteTransaction{}
		stated := map[string]bool{}
		for _, t := range txns {
			if t.Success && t.Type == reconcile.TransactionTypeSale {
				stated[t.TransactionID] = true
			}
		}
		for _, t := range txns {
			if t.SubscriptionID == "" || !t.Success || t.Type != reconcile.TransactionTypeSale || t.TransactionID == "" {
				continue
			}
			if prior, seen := firstScheduleSale[t.SubscriptionID]; !seen || t.OccurredAt.Before(prior.OccurredAt) {
				firstScheduleSale[t.SubscriptionID] = t
			}
		}

		facts := make([]reconcile.DeclaredSubscriptionFact, 0, len(opts.Book.Subscriptions))
		mandateAnchors, anchorCandidates := map[string]string{}, map[string]string{}
		named, err := readSubscriptionNames(ctx, q, merchantID.UUID(), psps, opts.Book.Subscriptions, func(psp uuid.UUID, m *PaymentMethodRef) bool {
			_, ok := pmIDs[pmKey(psp, string(m.Rail), m.RailCustomerRef, m.RailMethodRef)]
			return ok
		})
		if err != nil {
			return err
		}
		for _, s := range opts.Book.Subscriptions {
			subPSP, err := psps.resolve(s.PSP, string(s.Rail), fmt.Sprintf("subscription %s", s.SourceID))
			if err != nil {
				return err
			}
			// A price the source did not know stays unknown: the fact names
			// the product it grants.
			var priceID uuid.UUID
			if !s.Price.IsZero() {
				var ok bool
				if priceID, ok = named.prices[s.Price.String()]; !ok {
					return fmt.Errorf("resolve subscription %s price: %w", s.SourceID, pgx.ErrNoRows)
				}
			}
			f := reconcile.DeclaredSubscriptionFact{
				AcceptedSchedule:   s.AcceptedSchedule,
				SourceID:           s.SourceID,
				Customer:           s.Customer.UUID(),
				PriceID:            priceID,
				ProductID:          s.Product.UUID(),
				Rail:               string(s.Rail),
				RailSubscriptionID: s.RailSubscriptionID,
				PspID:              subPSP,
				StartedAt:          s.StartedAt.UTC(),
				PaidThrough:        s.PaidThrough,
				End:                s.End,
				Evidence:           s.Evidence,
			}
			if s.Dunning != nil {
				f.DunningLive = s.Dunning.ScheduleLive
				f.DunningRetries = s.Dunning.Retries
				f.DunningLastRetryAt = s.Dunning.LastRetryAt
			}
			if s.PaymentMethod != nil {
				key := pmKey(subPSP, string(s.PaymentMethod.Rail), s.PaymentMethod.RailCustomerRef, s.PaymentMethod.RailMethodRef)
				id, ok := pmIDs[key]
				if !ok {
					// Ref to an instrument that already exists locally (e.g. a
					// prior import created it) — resolve from the DB once.
					if row, found := named.methods[key]; found {
						if row.CustomerID != s.Customer.UUID() {
							return apperr.Conflictf("resolve payment method ref %s: instrument belongs to customer %s, not %s", s.SourceID, row.CustomerID, s.Customer)
						}
						id, ok = row.ID, true
						pmIDs[key] = row.ID
					}
				}
				if ok {
					f.PaymentMethodID = &id
				} else {
					f.PaymentMethodUnresolved = true
				}
			}
			anchor, candidate, err := dunNMISchedule(ctx, q, merchantID.UUID(), &f, named.subscriptions, declaredAgreements, stated, firstScheduleSale)
			if err != nil {
				return err
			}
			if anchor != "" {
				mandateAnchors[f.SourceID] = anchor
			}
			if candidate != "" {
				anchorCandidates[f.SourceID] = candidate
			}
			facts = append(facts, f)
		}

		outcomes, err := reconcile.ImportDeclaredSubscriptions(ctx, logger, txdb, lc, claims, merchantID.UUID(), facts, txns, reconcile.DeclaredCoverage{
			SubscriptionsExhaustive: opts.Book.SubscriptionsExhaustive,
			ExpectedSubscriptions:   opts.Book.ExpectedSubscriptions,
		}, asOf, history, authority, effects)
		if err != nil {
			return err
		}
		// A skipped row takes nothing from the book: no charges, no mandate.
		skipped := map[string]bool{}
		for _, f := range facts {
			if o := outcomes[f.SourceID]; o.Code == reconcile.DeclaredAlreadyPresent && o.Reason != "" {
				skipped[f.RailSubscriptionID] = true
			}
		}
		unskipped := func(ts []DeclaredTransaction) []DeclaredTransaction {
			return slices.DeleteFunc(ts, func(t DeclaredTransaction) bool { return skipped[t.RailSubscriptionID] })
		}
		now := timeutil.FirstClock(opts.Clock).Now().UTC()
		if err := attributeCharges(ctx, q, merchantID.UUID(), facts, unskipped(unverified)); err != nil {
			return err
		}
		reads := newAttributionReads(merchantID.UUID(), now)
		if err := reads.attributed(ctx, q, facts, unskipped(attributed)); err != nil {
			return err
		}
		if err := declareTransactionRefs(ctx, q, psps, opts.Book.TransactionRefs, reads, &res); err != nil {
			return err
		}
		var dunned []reconcile.DeclaredSubscriptionFact
		var schedules []subKey
		for _, f := range facts {
			o := outcomes[f.SourceID]
			if skipped[f.RailSubscriptionID] || o.Code != reconcile.DeclaredImported && o.Code != reconcile.DeclaredAlreadyPresent {
				continue
			}
			if mandateAnchors[f.SourceID] == "" && !nmiScheduleOf(f) {
				continue
			}
			dunned = append(dunned, f)
			schedules = append(schedules, subKey{f.PspID, f.Rail, f.RailSubscriptionID})
		}
		dunnedRows, err := subscriptionsByRef(ctx, q, merchantID.UUID(), schedules)
		if err != nil {
			return err
		}
		for _, f := range dunned {
			sub, ok := dunnedRows[subKey{f.PspID, f.Rail, f.RailSubscriptionID}]
			if !ok {
				return fmt.Errorf("load imported schedule %s: %w", f.SourceID, pgx.ErrNoRows)
			}
			// A stated anchor is cited now; any other agreement waits for
			// NMI to confirm the charge it names.
			mandate, err := importRecurringMandate(ctx, q, merchantID.UUID(), f, sub, mandateAnchors[f.SourceID])
			if err != nil {
				return err
			}
			if candidate := anchorCandidates[f.SourceID]; candidate != "" && mandate != nil {
				if err := reads.candidate(ctx, q, f, sub, *mandate, candidate); err != nil {
					return err
				}
			}
		}
		// One job reads from their providers what the subscriptions it
		// landed did not know; CCBill's status read states why one ended.
		var unknown []uuid.UUID
		for _, f := range facts {
			unknownReason := f.Rail == string(models.RailCCBill) && f.End != nil && f.End.Reason == billing.EndUnknown
			if o := outcomes[f.SourceID]; o.SubscriptionID != uuid.Nil && (f.HasUnknowns() || unknownReason) {
				unknown = append(unknown, o.SubscriptionID)
			}
		}
		if len(unknown) > 0 {
			args := reconcile.ImportRecoveryArgs{MerchantID: merchantID.UUID(), Subscriptions: unknown}
			jobOpts := args.InsertOpts()
			if _, err := database.InsertRiverJobTx(ctx, tx, args, &jobOpts); err != nil {
				return fmt.Errorf("queue the import recovery read: %w", err)
			}
		}
		// Every NMI schedule it declared is read from NMI in batches: what
		// the book did not know, and its history.
		var nmiSchedules []uuid.UUID
		for _, f := range facts {
			if o := outcomes[f.SourceID]; o.SubscriptionID != uuid.Nil && strings.EqualFold(f.Rail, string(models.RailNMI)) && f.RailSubscriptionID != "" && !reconcile.InferredSchedule(f.RailSubscriptionID) {
				nmiSchedules = append(nmiSchedules, o.SubscriptionID)
			}
		}
		if err := reconcile.QueuePSPReads(ctx, txdb, merchantID.UUID(), reconcile.PSPReadImport, nmiSchedules, now); err != nil {
			return fmt.Errorf("queue the NMI reads: %w", err)
		}
		if declared := reads.declared(); len(declared) > 0 {
			// One job reads the attributions this import declared.
			args := reconcile.ChargeAttributionArgs{MerchantID: merchantID.UUID(), Declared: declared}
			jobOpts := args.InsertOpts()
			if _, err := database.InsertRiverJobTx(ctx, tx, args, &jobOpts); err != nil {
				return fmt.Errorf("queue the charge attribution read: %w", err)
			}
		}
		var created, ended []uuid.UUID
		var ends []time.Time
		for src, o := range outcomes {
			switch o.Code {
			case reconcile.DeclaredImported:
				res.Imported = append(res.Imported, src)
				created = append(created, o.SubscriptionID)
				if o.ServiceEndedAt != nil {
					ended, ends = append(ended, o.SubscriptionID), append(ends, *o.ServiceEndedAt)
				}
			case reconcile.DeclaredAlreadyPresent:
				res.Skipped = append(res.Skipped, src)
				if o.Reason != "" {
					res.Reasons[src] = o.Reason
				}
			default:
				res.Blocked = append(res.Blocked, src)
				res.Reasons[src] = o.Reason
			}
		}
		if err := importAdminGrants(ctx, q, merchantID.UUID(), opts.Book.AdminGrants, asOf, &res); err != nil {
			return err
		}
		// Access commits with the memberships it derives from: a converge
		// running between the two would otherwise see a member without a
		// grant and record the import's own effect as a repair.
		if err := deriveImportedAccess(ctx, q, merchantID, opts.Book, opts.Clock, asOf); err != nil {
			return fmt.Errorf("derive imported access: %w", err)
		}
		// The outcomes the book reported decide its renewals' outcomes.
		reported, terms := declaredReported(opts.Book, facts, outcomes, skipped)
		logged, err := reportedAttempts(psps, opts.Book.ReportedAttempts, opts.Book.AsOf)
		if err != nil {
			return err
		}
		// A customer the book names only in its attempts is its customer too.
		if len(logged) > 0 {
			customers := make([]uuid.UUID, 0, len(logged))
			for _, c := range logged {
				customers = append(customers, c.CustomerID)
			}
			slices.SortFunc(customers, func(a, b uuid.UUID) int { return bytes.Compare(a[:], b[:]) })
			if err := q.EnsureCustomerRows(ctx, gen.EnsureCustomerRowsParams{MerchantID: merchantID.UUID(), Ids: slices.Compact(customers)}); err != nil {
				return fmt.Errorf("ensure reported attempts' customers: %w", err)
			}
		}
		if res.ReportedAttempts, err = reconcile.PlaceReportedCharges(ctx, txdb, merchantID.UUID(), append(reported, logged...), terms, now); err != nil {
			return err
		}
		// What the book landed adds MRR from its start, at its own dates:
		// nothing is booked at the import. After the charges it reported: a
		// return after one that paid is a reactivation.
		if len(created) > 0 {
			slices.SortFunc(created, func(a, b uuid.UUID) int { return bytes.Compare(a[:], b[:]) })
			if err := q.RecordMRRHistory(ctx, gen.RecordMRRHistoryParams{MerchantID: merchantID.UUID(), SubscriptionIds: created,
				EndedSubscriptionIds: ended, EndedAts: ends, AsOf: asOf}); err != nil {
				return fmt.Errorf("record imported MRR history: %w", err)
			}
		}
		sort.Strings(res.Imported)
		sort.Strings(res.Skipped)
		sort.Strings(res.Blocked)
		return nil
	}
	// A landing that wants destructive effects rolls back; they are admitted
	// and the book lands again under its admission.
	for admitted := false; ; {
		res = Result{Reasons: map[string]string{}}
		plans, historical = nil, nil
		history = reconcile.NewDeclaredHistory()
		if err := validateReceiptSources(opts.Book, railOf, history); err != nil {
			return res, err
		}
		// A valid batch's currencies are opened before any of it posts; a
		// refused one opens nothing.
		var currencies []string
		for _, t := range opts.Book.Transactions {
			currencies = append(currencies, string(t.Currency))
		}
		books.Prepare(ctx, database.DataPool(), logger, merchantID.UUID(), currencies...)
		err = database.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
			if err := land(ctx, tx); err != nil {
				return err
			}
			return failpoint.Hit(ctx, failpoint.Site{Point: failpoint.BeforeComplete, Kind: FailpointKind})
		})
		if errors.Is(err, reconcile.ErrDeclaredAdmission) && !admitted {
			admitted = true
			if err := effects.Admit(ctx, database, merchantID); err != nil {
				return Result{}, errors.Join(err, effects.Abandon(ctx))
			}
			continue
		}
		if err != nil {
			return res, errors.Join(err, effects.Abandon(ctx))
		}
		break
	}
	if err := failpoint.Hit(ctx, failpoint.Site{Point: failpoint.Committed, Kind: FailpointKind}); err != nil {
		return res, err
	}
	// Settled history and purchases each take a short transaction of their
	// own, so the merchant's invoice numbering is never held for the batch.
	if err := reconcile.RecordDeclaredHistory(ctx, database, history, asOf); err != nil {
		return res, err
	}
	if err := recordPurchases(ctx, database, merchantID.UUID(), plans, asOf, &res); err != nil {
		return res, err
	}
	if err := queueSaleRecovery(ctx, database, merchantID.UUID(), plans); err != nil {
		return res, err
	}
	if err := recordHistoricalPayments(ctx, database, merchantID.UUID(), historical, asOf, &res); err != nil {
		return res, err
	}

	for _, t := range opts.Book.Transactions {
		if t.SourceID == "" {
			continue
		}
		o := history.Outcome(t.RailSubscriptionID, t.TransactionID)
		switch o.Code {
		case reconcile.DeclaredImported:
			res.Imported = append(res.Imported, t.SourceID)
		case reconcile.DeclaredAlreadyPresent:
			res.Skipped = append(res.Skipped, t.SourceID)
			if o.Reason != "" {
				res.Reasons[t.SourceID] = o.Reason
			}
		default:
			res.Blocked = append(res.Blocked, t.SourceID)
			res.Reasons[t.SourceID] = o.Reason
		}
	}
	sort.Strings(res.Imported)
	sort.Strings(res.Skipped)
	sort.Strings(res.Blocked)
	return res, nil
}

// FailpointKind names the import at its failpoints.
const FailpointKind = "billing_import"

// deriveImportedAccess derives, for exactly the book's customers, the grants
// an operator convergence would: an imported member is entitled without a
// merchant-wide pass.
func deriveImportedAccess(ctx context.Context, q *gen.Queries, merchantID billing.MerchantID, book DeclaredBilling, clock clockwork.Clock, asOf time.Time) error {
	customers := map[uuid.UUID]struct{}{}
	for _, c := range book.Customers {
		customers[c.Customer.UUID()] = struct{}{}
	}
	for _, s := range book.Subscriptions {
		customers[s.Customer.UUID()] = struct{}{}
	}
	for _, g := range book.AdminGrants {
		customers[g.Customer.UUID()] = struct{}{}
	}
	delete(customers, uuid.Nil)
	ids := make([]uuid.UUID, 0, len(customers))
	for id := range customers {
		ids = append(ids, id)
	}
	if len(ids) == 0 {
		return nil
	}
	now := timeutil.FirstClock(clock).Now().UTC()
	// Customer by customer, in id order: one read finds what each lacks.
	subs, err := q.ListUngrantedSubscriptionsOfCustomers(ctx, gen.ListUngrantedSubscriptionsOfCustomersParams{
		MerchantID: merchantID.UUID(), CustomerIds: ids, ScanSince: now.Add(-3 * 365 * 24 * time.Hour), HeldAt: asOf.UTC()})
	if err != nil {
		return err
	}
	ledger := grants.New(q, merchantID.UUID())
	// A period whose start no source recorded is held from the book's
	// horizon.
	ledger.SetClock(func() time.Time { return asOf.UTC() })
	for _, sub := range subs {
		if err := ledger.DeriveSubscriptionGrant(ctx, gen.ListUngrantedSubscriptionsRow(sub)); err != nil {
			return fmt.Errorf("customer %s subscription %s: %w", sub.CustomerID, sub.ID, err)
		}
	}
	return nil
}

// importAdminGrants records each comp as a free grant of its product,
// reconciling explicit changes at the evidence horizon.
func importAdminGrants(ctx context.Context, q *gen.Queries, merchantID uuid.UUID, declared []DeclaredAdminGrant, asOf time.Time, res *Result) error {
	if len(declared) == 0 {
		return nil
	}
	ledger := grants.New(q, merchantID)
	asOf = asOf.UTC().Truncate(time.Microsecond)
	declared = slices.Clone(declared)
	slices.SortFunc(declared, func(a, b DeclaredAdminGrant) int { return strings.Compare(a.SourceID, b.SourceID) })
	for i, g := range declared {
		if g.Customer.IsZero() || g.Product.IsZero() || strings.TrimSpace(g.SourceID) == "" || len(g.SourceID) > 255 {
			return apperr.Invalidf("declared admin grant requires customer, product and source_id")
		}
		if i > 0 && declared[i-1].SourceID == g.SourceID {
			return apperr.Invalidf("declared admin grant source_id must be unique in the book")
		}
		// No start: the source did not record one; it stays unknown.
		var start *time.Time
		if !g.StartsAt.IsZero() {
			value := g.StartsAt.UTC().Truncate(time.Microsecond)
			start = &value
		}
		var end *time.Time
		if !g.Removed && g.EndsAt != nil {
			value := g.EndsAt.UTC().Truncate(time.Microsecond)
			end = &value
			if start != nil && !end.After(*start) {
				return apperr.Invalidf("declared admin grant ends_at must be after starts_at")
			}
		}
		if err := db.EnsureCustomerRowQ(ctx, q, merchantID, g.Customer.UUID()); err != nil {
			return fmt.Errorf("ensure customer %s: %w", g.Customer, err)
		}
		changed, blockedReason, err := ledger.ReconcileImportedProduct(ctx, g.Customer.UUID(), g.Product.UUID(), g.SourceID, start, end, g.Removed, asOf)
		if err != nil {
			return fmt.Errorf("import admin grant %s: %w", g.SourceID, err)
		}
		if blockedReason != "" {
			res.Blocked = append(res.Blocked, g.SourceID)
			res.Reasons[g.SourceID] = blockedReason
		} else if changed {
			res.Imported = append(res.Imported, g.SourceID)
		} else {
			res.Skipped = append(res.Skipped, g.SourceID)
		}
	}
	return nil
}

// FindingNoRecurringAnchor is an imported NMI schedule OpenRails cannot dun:
// its card has no recurring stored-credential anchor.
const FindingNoRecurringAnchor = "life.import.no_recurring_anchor"

// dunNMISchedule finds the recurring anchor OpenRails dunning charges an
// imported NMI schedule's retries against (NMI never retries): one the book
// states, else the one the schedule's mandate already holds, else the
// schedule's first approved sale the book states when it falls on the
// recorded start's day (its recurring signup), else the card's recurring
// lineage on the schedule's account. A declared agreement the book states no
// sale of, or a first sale on no recorded start's day (the book may not reach
// back to the signup), is a candidate: the mandate cites it once NMI confirms
// it stored the card. Without an anchor an operator finding names the
// schedule OpenRails cannot retry.
func dunNMISchedule(ctx context.Context, q *gen.Queries, merchantID uuid.UUID, f *reconcile.DeclaredSubscriptionFact, held map[subKey]gen.BillingSubscription, declared map[uuid.UUID]string, stated map[string]bool, firstSale map[string]reconcile.RemoteTransaction) (anchor, candidate string, err error) {
	if !nmiScheduleOf(*f) {
		return "", "", nil
	}
	if f.PaymentMethodID != nil {
		if agreement := declared[*f.PaymentMethodID]; agreement != "" {
			if stated[agreement] {
				return agreement, "", nil
			}
			candidate = agreement
		}
		if sub, ok := held[subKey{f.PspID, f.Rail, f.RailSubscriptionID}]; ok && sub.PaymentMethodID != nil && *sub.PaymentMethodID == *f.PaymentMethodID {
			if lineage, err := mandates.ForSubscription(ctx, q, merchantID, f.Customer, sub.ID, *f.PaymentMethodID, f.PspID); err == nil {
				return lineage.InitialTransactionID, "", nil
			}
		}
		if sale, ok := firstSale[f.RailSubscriptionID]; ok && candidate == "" {
			if !f.StartedAt.IsZero() && sale.OccurredAt.UTC().Truncate(24*time.Hour).Equal(f.StartedAt.UTC().Truncate(24*time.Hour)) {
				return sale.TransactionID, "", nil
			}
			candidate = sale.TransactionID
		}
		lineage, err := mandates.Citable(ctx, q, merchantID, f.Customer, *f.PaymentMethodID, f.PspID, f.Rail, charge.AgreementRecurring)
		if err != nil {
			return "", "", fmt.Errorf("load recurring lineage for %s: %w", f.SourceID, err)
		}
		if lineage != nil {
			return lineage.InitialTransactionID, "", nil
		}
	}
	evidence, _ := json.Marshal(map[string]any{"source_id": f.SourceID, "rail_subscription_id": f.RailSubscriptionID})
	action := fmt.Sprintf("imported NMI schedule %s has no confirmed recurring card agreement (none the book states a sale of, and no approved sale of the schedule on its recorded start's day), so OpenRails cannot retry its declines. A charge the book names is cited once NMI confirms it stored the card; otherwise import the schedule's start and first approved sale, or the card's recurring agreement", f.RailSubscriptionID)
	_, err = findings.Raise(ctx, q, findings.Observation{
		MerchantID: merchantID, FindingType: FindingNoRecurringAnchor, SubjectKey: f.RailSubscriptionID,
		Status: "requires_review", RecommendedAction: &action, Evidence: evidence,
	})
	return "", candidate, err
}

// nmiScheduleOf reports a live imported NMI schedule OpenRails duns.
func nmiScheduleOf(f reconcile.DeclaredSubscriptionFact) bool {
	return strings.EqualFold(f.Rail, "nmi") && f.RailSubscriptionID != "" && f.End == nil
}

// importRecurringMandate gives an imported schedule the recurring mandate that
// cites its anchor, or cites nothing until NMI confirms one ("" anchor). No
// source recorded when the customer consented: that stays unknown. A
// reimport never replaces an accepted agreement. It returns the schedule's
// live mandate, nil when its card is not the book's.
func importRecurringMandate(ctx context.Context, q *gen.Queries, merchantID uuid.UUID, f reconcile.DeclaredSubscriptionFact, sub gen.BillingSubscription, anchor string) (*gen.BillingMandate, error) {
	if sub.PaymentMethodID == nil || f.PaymentMethodID == nil || *sub.PaymentMethodID != *f.PaymentMethodID {
		return nil, nil
	}
	var lineage *charge.Mandate
	if anchor != "" {
		lineage = &charge.Mandate{InitialTransactionID: anchor}
	}
	live, err := q.GetLiveRecurringMandateForShare(ctx, gen.GetLiveRecurringMandateForShareParams{MerchantID: merchantID, SubscriptionID: sub.ID})
	switch {
	case err == nil:
		switch {
		case live.InitialTransactionID == nil && lineage != nil:
			if err := mandates.SetLineage(ctx, q, merchantID, live.ID, *lineage); err != nil {
				return nil, err
			}
		case live.InitialTransactionID != nil && lineage != nil && *live.InitialTransactionID != anchor:
			return nil, apperr.Conflictf("schedule %s already has a different recurring agreement", f.SourceID)
		}
		return &live, nil
	case !errors.Is(err, pgx.ErrNoRows):
		return nil, err
	}
	m, err := mandates.Create(ctx, q, mandates.Agreement{MerchantID: merchantID, CustomerID: sub.CustomerID, PaymentMethodID: *sub.PaymentMethodID, PSPID: sub.PspID, Rail: sub.Rail,
		Kind: charge.AgreementRecurring, SubscriptionID: &sub.ID, Lineage: lineage})
	return &m, err
}

type landedVault struct {
	psp   uuid.UUID
	vault string
}

// claimPSPCustomers records each declared customer object at its PSP, insert
// if absent. A ref another customer holds refuses the book, as a payment
// method does; a customer already mapping another ref on the PSP keeps it,
// and the result's reason says so.
func claimPSPCustomers(ctx context.Context, txdb *db.DB, merchantID uuid.UUID, psps *pspResolver, declared []DeclaredPSPCustomer, asOf time.Time, res *Result) error {
	q := txdb.Gen(ctx)
	for _, pc := range declared {
		ref := pc.RemoteCustomerRef
		if pc.Customer.IsZero() || ref == "" || strings.TrimSpace(ref) != ref {
			return apperr.Invalidf("declared PSP customer requires customer and an unpadded remote_customer_ref").WithParam("psp_customers")
		}
		if !rails.HasRemoteCustomer(models.Rail(strings.ToLower(strings.TrimSpace(string(pc.Rail))))) {
			return apperr.Invalidf("declared PSP customer %s: rail %q has no customer object", ref, pc.Rail).WithParam("psp_customers")
		}
		pspID, err := psps.resolve(pc.PSP, string(pc.Rail), "PSP customer "+ref)
		if err != nil {
			return err
		}
		customer := pc.Customer.UUID()
		if err := db.EnsureCustomerRowQ(ctx, q, merchantID, customer); err != nil {
			return fmt.Errorf("ensure customer %s: %w", pc.Customer, err)
		}
		// A claim wakes the subscriptions parked waiting for this customer.
		claimed, err := payments.ClaimPSPCustomer(ctx, txdb, customer, pspID, ref, asOf)
		if err != nil {
			return fmt.Errorf("record PSP customer %s: %w", ref, err)
		}
		if claimed {
			continue
		}
		holder, err := q.GetPSPCustomerByRef(ctx, gen.GetPSPCustomerByRefParams{MerchantID: merchantID, PspID: pspID, RemoteCustomerRef: ref})
		switch {
		case err == nil && holder != customer.String():
			return apperr.Conflictf("PSP customer %s already belongs to customer %s, not %s", ref, holder, pc.Customer)
		case err == nil:
			continue
		case !errors.Is(err, pgx.ErrNoRows):
			return fmt.Errorf("read PSP customer %s: %w", ref, err)
		}
		kept, err := q.GetPSPCustomerRef(ctx, gen.GetPSPCustomerRefParams{MerchantID: merchantID, CustomerID: customer, PspID: pspID})
		if err != nil {
			return fmt.Errorf("read customer %s's PSP customer: %w", pc.Customer, err)
		}
		if pc.SourceID != "" {
			res.Reasons[pc.SourceID] = fmt.Sprintf("the customer already maps %s on this PSP; %s was not linked", kept, ref)
		}
	}
	return nil
}
