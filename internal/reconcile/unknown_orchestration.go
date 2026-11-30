package reconcile

import (
	"context"
	"encoding/json"
	"fmt"
	"github.com/jackc/pgx/v5"
	"github.com/open-rails/openrails/internal/logx"
	"github.com/open-rails/openrails/internal/modules/invoices/observed"
	"log/slog"
	"slices"
	"sort"
	"time"

	"github.com/google/uuid"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/modules/money"
	"github.com/open-rails/openrails/internal/modules/payments"
	"github.com/open-rails/openrails/internal/modules/payments/rails"
	"github.com/open-rails/openrails/internal/modules/subscriptions"
	"github.com/open-rails/openrails/internal/shared/opsmetric"
)

// UnknownReconcileOptions bounds one reconcile pass over the `unknown` cohort.
type UnknownReconcileOptions struct {
	MaxPerRail    int           // cap subscriptions pulled per rail per run (0 -> 500)
	DunningWindow time.Duration // a failed renewal within this of the period end is recoverable (0 -> each row's own window)
	LookbackCap   time.Duration // never pull a window wider than this (0 -> 3y)
	WindowSlack   time.Duration // pull from (oldest period end - slack) (0 -> 48h)
	// Breaker refuses to read absence from an implausibly small roster. Zero
	// value = defaults.
	Breaker RosterBreaker
	// SkipRails are rails another plane verifies (the NMI Verifier).
	SkipRails []string
}

func (o UnknownReconcileOptions) withDefaults() UnknownReconcileOptions {
	if o.MaxPerRail <= 0 {
		o.MaxPerRail = 500
	}
	if o.LookbackCap <= 0 {
		o.LookbackCap = 3 * 365 * 24 * time.Hour
	}
	if o.WindowSlack <= 0 {
		o.WindowSlack = 48 * time.Hour
	}
	return o
}

// UnknownReconcileResult summarizes one pass.
type UnknownReconcileResult struct {
	Renewed       int
	Adopted       int // remote period end adopted without a charge
	PastDue       int
	Canceled      int
	StillUnknown  int
	Probed        int                 // per-subscription probe fallbacks attempted
	Held          int                 // cancellations a pass-level guard withheld
	Backfilled    int                 // payments imported
	RailCustomers int                 // psp_customers materialized from a remote customer id
	RailErrors    map[Provider]string // rails that could not be pulled (their subs stay unknown; caller backs off)
	// Unarmed are the rows of PSPs that cannot arm: held, logged once, no
	// failure; they stay unknown until the PSP's configuration changes.
	Unarmed int
}

// reconcilableRails returns the rails with PSPs in stable order; each rail
// name is its reconcile Provider.
func reconcilableRails() []string {
	var out []string
	for _, d := range rails.All() {
		if d.HasPSPs {
			out = append(out, string(d.Rail))
		}
	}
	return out
}

// ReconcileUnknownCohort resolves the `unknown` subscription cohort against
// provider truth, each row with the PSP that owns it: one windowed bulk fetch
// per PSP, probing a single subscription only when the bulk snapshot cannot
// decide it. Per PSP it pulls [oldest period end - slack, now] (clamped to
// LookbackCap), runs each row through Decide and ApplyDecision under one
// cancel gate, and backfills missing charges idempotently. A PSP that cannot
// arm or fetch is recorded in RailErrors and its rows stay unknown: the River
// caller backs off. Must run merchant-scoped.
func ReconcileUnknownCohort(ctx context.Context, database *db.DB, lc *subscriptions.SubscriptionLifecycleService, builder MerchantFetcherBuilder, merchantID billing.MerchantID, now time.Time, opts UnknownReconcileOptions) (UnknownReconcileResult, error) {
	opts = opts.withDefaults()
	res := UnknownReconcileResult{RailErrors: map[Provider]string{}}
	q := database.Gen(ctx)
	for _, rail := range reconcilableRails() {
		if slices.Contains(opts.SkipRails, rail) {
			continue
		}
		railArg := rail
		rows, err := q.ListUnknownSubscriptions(ctx, gen.ListUnknownSubscriptionsParams{
			MerchantID: merchantID.UUID(), Rail: &railArg,
			MaxRows: int32(opts.MaxPerRail), // #nosec G115 -- withDefaults() clamps to 500 when <=0; only caller is the internal River worker, no HTTP path sets this
		})
		if err != nil {
			return res, fmt.Errorf("reconcile unknown: list %s cohort: %w", rail, err)
		}
		var order []uuid.UUID
		byPSP := map[uuid.UUID][]gen.ListUnknownSubscriptionsRow{}
		for _, r := range rows {
			if _, seen := byPSP[r.PspID]; !seen {
				order = append(order, r.PspID)
			}
			byPSP[r.PspID] = append(byPSP[r.PspID], r)
		}
		for _, psp := range order {
			if err := reconcileUnknownPSP(ctx, database, lc, builder, merchantID, Provider(rail), psp, byPSP[psp], now, opts, &res); err != nil {
				return res, err
			}
		}
	}
	return res, nil
}

// reconcileUnknownPSP resolves one PSP's unknown rows with its own clients.
func reconcileUnknownPSP(ctx context.Context, database *db.DB, lc *subscriptions.SubscriptionLifecycleService, builder MerchantFetcherBuilder, merchantID billing.MerchantID, provider Provider, psp uuid.UUID, rows []gen.ListUnknownSubscriptionsRow, now time.Time, opts UnknownReconcileOptions, res *UnknownReconcileResult) error {
	q := database.Gen(ctx)
	rail := string(provider)
	armed, armedRail, arming := builder.ArmPSP(ctx, merchantID, psp)
	fetcher, prober := armed.Fetchers[provider], armed.Probers[provider]
	if arming == PSPUnarmed {
		res.Unarmed += len(rows)
		res.StillUnknown += len(rows)
		return nil
	}
	if arming != PSPArmed || armedRail != provider || (fetcher == nil && prober == nil) {
		res.RailErrors[provider] = fmt.Sprintf("PSP %s not armed", psp)
		res.StillUnknown += len(rows)
		return nil
	}
	// Nothing this cohort holds that predates the deployment's first pull may
	// cancel anybody: an unknown row on an imported book carries inherited
	// history by definition.
	floor := EvidenceFloorFor(ctx, database, merchantID.UUID())

	// One windowed bulk pull covering every unknown row of this PSP; a paced
	// one (a live CCBill account) takes a request an hour, so its rows are
	// probed one by one instead.
	var snap *RemoteSnapshot
	if fetcher != nil && !Paced(fetcher) {
		since := now
		for _, r := range rows {
			if r.CurrentPeriodEndsAt != nil && r.CurrentPeriodEndsAt.Before(since) {
				since = *r.CurrentPeriodEndsAt
			}
		}
		since = since.Add(-opts.WindowSlack)
		if floor := now.Add(-opts.LookbackCap); since.Before(floor) {
			since = floor
		}
		var err error
		snap, err = fetcher.Fetch(ctx, FetchParams{
			Since: since, Until: now, ObservedAt: now,
			SkipSolanaPlanDiscovery: true, // the cohort compares only known subscription ids
		})
		if err != nil {
			// Provider unreachable: rows stay unknown, caller backs off.
			res.RailErrors[provider] = err.Error()
			res.StillUnknown += len(rows)
			return nil
		}
	}

	// An unknown row absent from an exhaustive snapshot cancels with
	// RemoteGone and creates no provider intent, so the intents volume
	// breaker never sees it: the roster breaker and the cancel gate do.
	localLive, err := q.CountLiveLinkedSubscriptionsForPSP(ctx, gen.CountLiveLinkedSubscriptionsForPSPParams{MerchantID: merchantID.UUID(), PspID: psp})
	if err != nil {
		return fmt.Errorf("reconcile unknown: count live book of PSP %s: %w", psp, err)
	}
	if snap != nil {
		remoteLive := len(snap.Subscriptions)
		tripped, reason := opts.Breaker.Implausible(provider, remoteLive, int(localLive))
		opsmetric.Emit(ctx, database.Log, opsmetric.MetricRosterRatio, []any{"provider", rail, "merchant_id", merchantID.String(), "rail", rail, "psp_id", psp.String(), "remote_live", remoteLive, "local_live", localLive, "ratio", ratioOf(remoteLive, int(localLive)), "tripped", tripped})
		if tripped {
			// The roster is not believable, so it proves nothing about absence.
			// Strip the proof rather than abort: the rows stay `unknown`,
			// entitlements stay intact, and a per-sub probe can still resolve
			// them individually on real evidence.
			snap.Coverage.SubscriptionsExhaustive = false
			database.Log.ErrorContext(ctx, "reconcile unknown: roster ratio breaker tripped; absence will not be read as cancellation", "merchant_id", merchantID.String(), "rail", rail, "psp_id", psp.String(), "remote_live", remoteLive, "local_live", localLive)
			recordGuardFinding(ctx, database.Log, q, merchantID, provider, "roster_ratio", reason)
		}
	}

	// Decide the WHOLE cohort before applying any of it, so the cancel gate
	// sees the pass as a whole rather than one row at a time.
	type pendingDecision struct {
		id       uuid.UUID
		decision Decision
	}
	decisions := make([]pendingDecision, 0, len(rows))
	cancels := 0
	policy := policyFor(models.ProviderCollectionPolicy(rail), merchantDunningPolicy(ctx, database))
	for _, r := range rows {
		window := opts.DunningWindow
		if window <= 0 {
			window = windowOf(policy, r.CurrentPeriodStartsAt, r.CurrentPeriodEndsAt)
		}
		state := SubscriptionState{
			Status:             string(models.StatusUnverified),
			Rail:               rail,
			RailSubscriptionID: models.DerefStr(r.RailSubscriptionID),
			PeriodStart:        r.CurrentPeriodStartsAt,
			PeriodEnd:          r.CurrentPeriodEndsAt,
		}
		decision := Decide(state, EvidenceBundle{Snapshot: snap, EvidenceFloor: floor}, now, window)
		// NMI's bulk transaction report names no schedule, so the bulk
		// snapshot can adopt a boundary but never prove its renewal charge,
		// and its roster omits a deleted schedule and one NMI never held
		// alike: a non-terminal NMI answer, and an omission, are settled by
		// the per-subscription probe, which reads the schedule by id.
		absent := provider == ProviderNMI && decision.Reason == reasonAbsentFromRoster
		if absent && (prober == nil || r.RailSubscriptionID == nil) {
			res.StillUnknown++
			continue
		}
		needsProbe := decision.Kind == TransitionNone || absent || (provider == ProviderNMI && decision.Kind == TransitionAdoptPeriodEnd)
		if needsProbe && prober != nil && r.RailSubscriptionID != nil {
			// The bulk window couldn't decide this row: one targeted probe,
			// fed to the same decider. A probe failure keeps the row
			// unknown (retried next pass).
			res.Probed++
			psnap, perr := prober.ProbeSubscription(ctx, ProbeSubject{
				LocalID: r.ID, RailSubscriptionID: models.DerefStr(r.RailSubscriptionID), PeriodStart: r.CurrentPeriodStartsAt, PeriodEnd: r.CurrentPeriodEndsAt, ObservedAt: now,
			})
			if perr != nil {
				database.Log.WarnContext(ctx, "reconcile unknown: per-subscription probe failed; staying unknown", logx.Err(perr), "subscription_id", r.ID, "rail", rail)
				res.StillUnknown++
				continue
			}
			decision = Decide(state, EvidenceBundle{Snapshot: psnap, EvidenceFloor: floor}, now, window)
		}
		if decision.Kind == TransitionCancel {
			cancels++
		}
		if decision.EvidenceFloored {
			recordEvidenceStaleFinding(ctx, database.Log, q, merchantID, provider, r.ID.String(), decision.Reason)
		}
		decisions = append(decisions, pendingDecision{id: r.ID, decision: decision})
	}

	ctx = GateCancelPass(ctx, database, merchantID, provider, psp, cancels)
	opsmetric.Emit(ctx, database.Log, opsmetric.MetricCancellationsPerPass, []any{"provider", rail, "merchant_id", merchantID.String(), "rail", rail, "psp_id", psp.String(), "planned_cancellations", cancels, "local_live", localLive, "allowed", CancelBudget{}.Limit(int(localLive)), "capped", CancelsHeld(ctx), "path", "unknown_cohort"})
	for _, d := range decisions {
		if err := applyUnknownDecision(ctx, database, lc, d.id, d.decision, now, opts.LookbackCap, res); err != nil {
			return err
		}
	}
	return nil
}

// applyUnknownDecision applies one decider transition + its payment backfill.
func applyUnknownDecision(ctx context.Context, database *db.DB, lc *subscriptions.SubscriptionLifecycleService, subID uuid.UUID, d Decision, now time.Time, lookbackCap time.Duration, res *UnknownReconcileResult) error {
	sub, err := subscriptions.NewSubscriptionRepo(database).GetByID(ctx, subID)
	if err != nil {
		return fmt.Errorf("reconcile unknown: load subscription %s: %w", subID, err)
	}

	// Backfill the provider's missing charges first, so a renewed sub's
	// confirming payment lands with the status flip, and materialize the
	// provider customer id.
	backfilled, railCustomer, err := applyDecisionSideEffects(ctx, database, sub, d, now, lookbackCap)
	if err != nil {
		return fmt.Errorf("reconcile unknown: %w", err)
	}
	res.Backfilled += backfilled
	if railCustomer {
		res.RailCustomers++
	}

	applied, err := ApplyDecision(ctx, database, lc, sub, d, now)
	if err != nil {
		return err
	}
	switch d.Kind {
	case TransitionCancel:
		if applied {
			res.Canceled++
		} else {
			res.Held++
			res.StillUnknown++
		}
	case TransitionRenew:
		res.Renewed++
	case TransitionAdoptPeriodEnd:
		res.Adopted++
	case TransitionPastDue:
		res.PastDue++
	default: // TransitionNone: no conclusive evidence — stays unknown
		res.StillUnknown++
	}
	return nil
}

// backfillSubscriptionPayments imports a subscription's provider-observed
// successful charges we are missing, idempotent by transaction id (ON CONFLICT
// DO NOTHING). Declines are attempts, not payments; refunds and chargebacks
// are never charge rows. Bounded to lookbackCap. Returns the count inserted.
func backfillSubscriptionPayments(ctx context.Context, database *db.DB, sub *models.Subscription, txns []RemoteTransaction, now time.Time, lookbackCap time.Duration) (int, error) {
	inserted := 0
	sink := declaredHistoryOf(ctx)
	refundGroups := map[string][]RemoteTransaction{}
	if sink != nil && sub.Rail == models.RailNMI {
		for _, t := range txns {
			if t.Success && t.Type == TransactionTypeRefund && t.OriginalTransactionID != "" && t.SubscriptionID == sub.RailSubscriptionID {
				refundGroups[t.OriginalTransactionID] = append(refundGroups[t.OriginalTransactionID], t)
			}
		}
	}
	// Oldest first: schedule receipts settle cycles in the order they ran.
	order := make([]int, len(txns))
	for i := range order {
		order[i] = i
	}
	sort.SliceStable(order, func(a, b int) bool {
		x, y := txns[order[a]], txns[order[b]]
		if !x.OccurredAt.Equal(y.OccurredAt) {
			return x.OccurredAt.Before(y.OccurredAt)
		}
		return x.TransactionID < y.TransactionID
	})
	for _, i := range order {
		t := &txns[i]
		if t.TransactionID == "" || t.OccurredAt.Before(now.Add(-lookbackCap)) {
			continue
		}
		if sink != nil && sub.Rail == models.RailNMI && t.Success && t.Type == TransactionTypeRefund && t.OriginalTransactionID != "" {
			continue
		}
		if t.StripeBill == nil && !chargeAttempt(t.Type) {
			if t.Type == TransactionTypeRefund || t.Type == TransactionTypeChargeback {
				recordUnlinkedReversalFinding(ctx, database.Log, database.Gen(ctx), sub, *t)
			}
			continue
		}
		// A Stripe decline is attempt history; its open invoice is the bill.
		if t.StripeBill == nil && t.Type == TransactionTypeDecline && sub.Rail == models.RailStripe {
			continue
		}
		var result observed.Result
		var receiptOutcomes map[string]DeclaredOutcome
		tracked := false
		if sink != nil {
			_, tracked = sink.outcomes[declaredReceiptKey(t.SubscriptionID, t.TransactionID)]
		}
		refunds := refundGroups[t.TransactionID]
		verify := sink != nil && sub.Rail == models.RailNMI && t.Success && (tracked || len(refunds) > 0)
		err := database.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
			d := database.NewWithPgxTx(tx)
			current, err := subscriptions.NewSubscriptionRepo(d).GetByIDForUpdate(ctx, sub.ID)
			if err != nil {
				return err
			}
			if t.StripeBill != nil {
				bill, _, err := subscriptions.StripeBillObservation(ctx, d, current, *t.StripeBill)
				if err != nil {
					return err
				}
				result, err = subscriptions.RecordStripeBill(ctx, d, current, *t.StripeBill, now)
				if err == nil {
					t.ObservedBill = &bill
				}
				return err
			}
			currency := money.NormalizeCurrency(t.Currency)
			if currency == "" {
				return fmt.Errorf("provider receipt %s has no billed currency", t.TransactionID)
			}
			amount, err := t.nativeIn(currency)
			if err != nil {
				return err
			}
			var next time.Time
			if t.NextBillingAt != nil {
				next = *t.NextBillingAt
			}
			receipt := observed.ScheduleReceipt{TransactionID: t.TransactionID, Amount: amount, Currency: currency, OccurredAt: t.OccurredAt, NextBillingAt: next, Approved: t.Success}
			history, err := observed.HistoricalBill(ctx, d, current, receipt)
			if err != nil {
				return err
			}
			if history.Skip {
				if verify {
					receiptOutcomes, err = recordDeclaredRefunds(ctx, d, current, *t, refunds, now)
				}
				return err
			}
			var bill observed.Bill
			if history.Bill != nil {
				recording, _ := ctx.Value(recordingDeclaredHistoryKey{}).(bool)
				if sink != nil && !recording {
					sink.add(current, *t)
					for _, r := range refunds {
						sink.add(current, r)
					}
					return nil
				}
				bill = *history.Bill
			} else if bill, err = observed.ScheduleBill(ctx, d, current, receipt); err != nil {
				return err
			}
			if t.Success {
				bill.Payment = &models.Payment{CustomerID: sub.CustomerID, SubscriptionID: &sub.ID, PspID: &sub.PspID, Rail: sub.Rail,
					TransactionID: t.TransactionID, Amount: amount, ListAmount: amount, Currency: currency, Status: payments.PaymentStatusSucceededValue,
					MoneyMovement: models.MoneyMovementRail, PurchasedAt: t.OccurredAt, CreatedAt: now, Metadata: subscriptions.WithPaidPeriod(t.PaymentMetadata, bill.PeriodStart)}
				// The sale names its vault: the customer's one card in it is
				// the card charged.
				if t.CustomerRef != "" {
					cards, err := d.Gen(ctx).ListCustomerCardsByRailCustomerRef(ctx, gen.ListCustomerCardsByRailCustomerRefParams{
						MerchantID: sub.MerchantID, PspID: sub.PspID, CustomerID: sub.CustomerID, RailCustomerRef: t.CustomerRef})
					if err != nil {
						return err
					}
					if len(cards) == 1 {
						bill.Payment.PaymentMethodID = &cards[0]
					}
				}
				bill.Settled, bill.SettlementSource = true, "cash"
			}
			if result, err = observed.Record(ctx, d, bill, now); err != nil {
				return err
			}
			if verify {
				receiptOutcomes, err = recordDeclaredRefunds(ctx, d, current, *t, refunds, now)
				if err != nil {
					return err
				}
			}
			// Settled history renews nothing: only a cycle bill is renewal evidence.
			if history.Bill == nil {
				t.ObservedBill = &bill
			}
			if result.Payment != nil {
				n, err := d.Gen(ctx).ResolveChargeAttribution(ctx, gen.ResolveChargeAttributionParams{MerchantID: sub.MerchantID, PspID: sub.PspID,
					TransactionID: t.TransactionID, PaymentID: result.Payment.ID, SubscriptionID: &sub.ID, Now: now})
				if err != nil || n == 0 {
					return err
				}
				// The charge is recorded: no "declared charge without a payment" stands.
				_, err = d.Gen(ctx).ResolveStandingFinding(ctx, gen.ResolveStandingFindingParams{MerchantID: sub.MerchantID,
					FindingType: FindingTransactionUnverified, SubjectKey: unverifiedTransactionSubject(t.TransactionID)})
				return err
			}
			return err
		})
		if err != nil {
			unresolved := &UnresolvedReceiptError{TransactionID: t.TransactionID, Err: err}
			if findingErr := recordUnresolvedReceipt(ctx, database.Gen(ctx), sub, unresolved); findingErr != nil {
				return inserted, fmt.Errorf("retain unresolved provider bill: %w", findingErr)
			}
			return inserted, unresolved
		}
		if receiptOutcomes != nil {
			code := DeclaredAlreadyPresent
			if result.PaymentCreated {
				code = DeclaredImported
			}
			receiptOutcomes[declaredReceiptKey(t.SubscriptionID, t.TransactionID)] = DeclaredOutcome{Code: code}
			for key, outcome := range receiptOutcomes {
				sink.outcomes[key] = outcome
			}
		}
		if result.PaymentCreated {
			inserted++
		}
	}
	return inserted, nil
}

// UnresolvedReceiptError is a provider receipt no accepted bill can hold. It
// stays a durable finding; no collection or entitlement is inferred from it.
type UnresolvedReceiptError struct {
	TransactionID string
	Err           error
}

func (e *UnresolvedReceiptError) Error() string {
	return fmt.Sprintf("provider bill receipt %s unresolved: %v", e.TransactionID, e.Err)
}

func (e *UnresolvedReceiptError) Unwrap() error { return e.Err }

func recordUnresolvedReceipt(ctx context.Context, q *gen.Queries, sub *models.Subscription, e *UnresolvedReceiptError) error {
	evidence, _ := json.Marshal(map[string]any{"transaction_id": e.TransactionID, "subscription_id": billing.SubscriptionID(sub.ID).String(), "error": e.Err.Error()})
	action := "Resolve the accepted provider bill or cycle evidence, then replay this observation. No collection or entitlement was inferred."
	_, err := q.UpsertReconciliationFinding(ctx, gen.UpsertReconciliationFindingParams{MerchantID: sub.MerchantID,
		PspID: &sub.PspID, FindingType: "pull.bill.unresolved", Source: pullSource(), SubjectKey: "receipt:" + e.TransactionID,
		Severity: "high", Status: "requires_review", RecommendedAction: &action, Evidence: evidence})
	return err
}

// chargeAttempt reports whether a mirrored transaction is a charge attempt
// (a sale, or its decline) — the only kinds a payment row records.
func chargeAttempt(t TransactionType) bool {
	return t == "" || t == TransactionTypeSale || t == TransactionTypeDecline
}

// recordUnlinkedReversalFinding surfaces a refund or chargeback the mirror
// could not attach to its original sale. Best-effort, like every finding.
func recordUnlinkedReversalFinding(ctx context.Context, logger *slog.Logger, q *gen.Queries, sub *models.Subscription, t RemoteTransaction) {
	action := fmt.Sprintf("a %s of %s (transaction %s) was reported for subscription %s without its original sale; record it against the sale it reverses", t.Type, t.formatAmount(), t.TransactionID, billing.SubscriptionID(sub.ID).String())
	if _, err := q.UpsertReconciliationFinding(ctx, gen.UpsertReconciliationFindingParams{
		MerchantID:        sub.MerchantID,
		FindingType:       string(FindingReversalUnlinked),
		SubjectKey:        string(sub.Rail) + ":" + t.TransactionID,
		Severity:          string(SeverityHigh),
		Status:            string(FindingStatusRequiresReview),
		RecommendedAction: &action,
		Source:            verificationSource(),
	}); err != nil {
		logger.ErrorContext(ctx, "reconcile backfill: could not persist the unlinked reversal finding", logx.Err(err), "transaction_id", t.TransactionID)
	}
}

// pullSource names a provider read as a pull.* finding's raiser.
func pullSource() *string {
	s := string(billing.ProposalSourcePull)
	return &s
}

// verificationSource names the by-id planes as a pull.* finding's raiser.
func verificationSource() *string {
	s := string(billing.ProposalSourceVerification)
	return &s
}

// evidenceStaleAction is the operator prose for a floored cancel.
func evidenceStaleAction(reason string) string {
	return "the evidence for this terminal cancel (" + reason + ") predates this deployment's first pull of the merchant, or carries no date at all, " +
		"so nothing we observed corroborates it — it arrived with the imported book. The subscription is parked as `unknown` with its access intact. " +
		"Verify it against the provider (a per-subscription probe re-decides it on evidence THIS deployment observed) before canceling anything"
}

// recordEvidenceStaleFinding persists the operator-facing record of a cancel
// the staleness floor withheld. Best-effort: the floor already acted in
// memory, and a failed write must never turn a safe outcome into an error that
// retries into an unsafe one.
func recordEvidenceStaleFinding(ctx context.Context, logger *slog.Logger, q *gen.Queries, merchantID billing.MerchantID, provider Provider, subscriptionID, reason string) {
	action := evidenceStaleAction(reason)
	if _, err := q.UpsertReconciliationFinding(ctx, gen.UpsertReconciliationFindingParams{
		MerchantID:        merchantID.UUID(),
		FindingType:       string(FindingEvidenceStale),
		SubjectKey:        evidenceStaleSubjectKey(provider, subscriptionID),
		Severity:          string(SeverityHigh),
		Status:            string(FindingStatusRequiresReview),
		RecommendedAction: &action,
		Source:            verificationSource(),
	}); err != nil {
		logger.ErrorContext(ctx, "reconcile: could not persist the evidence-staleness finding (the floor still held; the row is parked `unknown`)", logx.Err(err), "merchant_id", merchantID.String(), "rail", string(provider), "subscription_id", subscriptionID)
	}
}

// evidenceStaleSubjectKey is the stable identity of a floored cancel: one row
// per (provider, subscription), so re-runs update rather than pile up.
func evidenceStaleSubjectKey(provider Provider, subscriptionID string) string {
	return string(provider) + ":subscription:" + subscriptionID
}

// recordGuardFinding persists the operator-facing record of a pass-level guard
// that withheld cancellations. Best-effort: the guard already acted in memory,
// and a failed write must never turn a safe outcome into an error that retries
// into an unsafe one.
func recordGuardFinding(ctx context.Context, logger *slog.Logger, q *gen.Queries, merchantID billing.MerchantID, provider Provider, subject, reason string) {
	if _, err := q.UpsertReconciliationFinding(ctx, gen.UpsertReconciliationFindingParams{
		MerchantID:        merchantID.UUID(),
		FindingType:       string(FindingCancellationCapped),
		SubjectKey:        string(provider) + ":unknown_cohort:" + subject,
		Severity:          string(SeverityCritical),
		Status:            string(FindingStatusRequiresReview),
		RecommendedAction: &reason,
		Source:            verificationSource(),
	}); err != nil {
		logger.ErrorContext(ctx, "reconcile unknown: could not persist the guard finding (the guard still held; investigate the roster)", logx.Err(err), "merchant_id", merchantID.String(), "rail", string(provider), "guard", subject)
	}
}
