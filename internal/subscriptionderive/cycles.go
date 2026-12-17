package subscriptionderive

import (
	"slices"
	"time"

	"github.com/google/uuid"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/modules/collection"
	"github.com/open-rails/openrails/internal/shared/calendarutil"
)

type billingCycle struct {
	hours  int
	months int
}

func (c billingCycle) known() bool { return c.hours > 0 || c.months > 0 }

func (c billingCycle) add(t time.Time, n int) time.Time {
	t = t.UTC()
	if c.months > 0 {
		return calendarutil.AddMonths(t, n*c.months)
	}
	return t.Add(time.Duration(n*c.hours) * time.Hour)
}

func (c billingCycle) addAnchored(anchor *time.Time, t time.Time, n int) time.Time {
	t = t.UTC()
	if c.months > 0 && anchor != nil && !anchor.IsZero() && n != 0 {
		au := anchor.UTC()
		delta := (t.Year()-au.Year())*12 + int(t.Month()-au.Month())
		if delta >= 0 && delta%c.months == 0 && calendarutil.AddMonths(au, delta).Equal(t) {
			return calendarutil.AddMonths(au, delta+n*c.months)
		}
	}
	return c.add(t, n)
}

func (c billingCycle) hoursAt(start time.Time) int {
	if c.months > 0 {
		if !start.IsZero() {
			return collection.CycleHoursBetween(start.UTC(), calendarutil.AddMonths(start.UTC(), c.months))
		}
		return c.months * 30 * 24
	}
	return c.hours
}

// canonicalInput holds cloned, canonically sorted input slices so Derive never
// mutates Input and never depends on arrival order or Fact.ObservedAt.
type canonicalInput struct {
	in           Input
	now          time.Time
	policy       collection.Policy
	facts        []Fact
	observations []ObservationFact
	invoices     []InvoiceFact
	payments     []PaymentFact
	attempts     []AttemptFact
	disputes     []DisputeFact
	importBooks  []ImportBookFact
	actions      []ActionFact
}

func canonicalizeInput(in Input) canonicalInput {
	policy := in.Policy
	if len(policy.Tiers) == 0 {
		policy = collection.DefaultPolicy
	}
	ci := canonicalInput{
		in:           in,
		now:          in.Now.UTC(),
		policy:       policy,
		facts:        slices.Clone(in.Facts),
		observations: slices.Clone(in.Observations),
		invoices:     slices.Clone(in.Invoices),
		payments:     slices.Clone(in.Payments),
		attempts:     slices.Clone(in.Attempts),
		disputes:     slices.Clone(in.Disputes),
		importBooks:  slices.Clone(in.ImportBooks),
		actions:      slices.Clone(in.Actions),
	}

	// Sort Facts strictly by (EffectiveAt, CausalPriority, ID) — never ObservedAt.
	slices.SortFunc(ci.facts, func(a, b Fact) int {
		if c := compareTime(a.EffectiveAt, b.EffectiveAt); c != 0 {
			return c
		}
		if pa, pb := factCausalPriority(a.Type), factCausalPriority(b.Type); pa != pb {
			return pa - pb
		}
		return compareUUID(a.ID, b.ID)
	})

	slices.SortFunc(ci.observations, func(a, b ObservationFact) int {
		if c := compareTime(a.ObservedAt, b.ObservedAt); c != 0 {
			return c
		}
		if c := compareUUID(a.ID, b.ID); c != 0 {
			return c
		}
		if pa, pb := obsStatusPriority(a.Status), obsStatusPriority(b.Status); pa != pb {
			return pa - pb
		}
		if a.Source != b.Source {
			if a.Source < b.Source {
				return -1
			}
			return 1
		}
		return 0
	})

	slices.SortFunc(ci.invoices, func(a, b InvoiceFact) int {
		if c := compareTime(invoiceEffectiveAt(a), invoiceEffectiveAt(b)); c != 0 {
			return c
		}
		return compareUUID(a.ID, b.ID)
	})

	slices.SortFunc(ci.payments, func(a, b PaymentFact) int {
		if c := compareTime(a.OccurredAt, b.OccurredAt); c != 0 {
			return c
		}
		if a.TransactionID != b.TransactionID {
			if a.TransactionID < b.TransactionID {
				return -1
			}
			return 1
		}
		return compareUUID(a.ID, b.ID)
	})

	slices.SortFunc(ci.attempts, func(a, b AttemptFact) int {
		if c := compareTime(a.AttemptedAt, b.AttemptedAt); c != 0 {
			return c
		}
		return compareUUID(a.ID, b.ID)
	})

	slices.SortFunc(ci.disputes, func(a, b DisputeFact) int {
		if c := compareTime(a.OccurredAt, b.OccurredAt); c != 0 {
			return c
		}
		return compareUUID(a.ID, b.ID)
	})

	slices.SortFunc(ci.importBooks, func(a, b ImportBookFact) int {
		if c := compareTime(a.DeclaredAt, b.DeclaredAt); c != 0 {
			return c
		}
		return compareUUID(a.ID, b.ID)
	})

	slices.SortFunc(ci.actions, func(a, b ActionFact) int {
		if c := compareTime(a.CreatedAt, b.CreatedAt); c != 0 {
			return c
		}
		if a.IdempotencyKey != b.IdempotencyKey {
			if a.IdempotencyKey < b.IdempotencyKey {
				return -1
			}
			return 1
		}
		return compareUUID(a.ID, b.ID)
	})

	ci.facts = dedupeByNonNilID(ci.facts, func(v Fact) uuid.UUID { return v.ID })
	// Fact.ObservedAt is diagnostic only and never influences derivation.
	for i := range ci.facts {
		ci.facts[i].ObservedAt = time.Time{}
	}
	ci.observations = dedupeByNonNilID(ci.observations, func(v ObservationFact) uuid.UUID { return v.ID })
	ci.observations = collapseUnchangedObservations(ci.observations, ci.facts)
	ci.invoices = dedupeByNonNilID(ci.invoices, func(v InvoiceFact) uuid.UUID { return v.ID })
	ci.payments = dedupeByNonNilID(ci.payments, func(v PaymentFact) uuid.UUID { return v.ID })
	ci.attempts = dedupeByNonNilID(ci.attempts, func(v AttemptFact) uuid.UUID { return v.ID })
	ci.disputes = dedupeByNonNilID(ci.disputes, func(v DisputeFact) uuid.UUID { return v.ID })
	ci.importBooks = dedupeByNonNilID(ci.importBooks, func(v ImportBookFact) uuid.UUID { return v.ID })
	ci.actions = dedupeByNonNilID(ci.actions, func(v ActionFact) uuid.UUID { return v.ID })

	return ci
}

// collapseUnchangedObservations deduplicates consecutive live, unpaused poll
// observations whose schedule state is unchanged (and that do not straddle a
// FactNoticeDisputed boundary) as well as identical-timestamp duplicates.
// Distinct paused observations keep their IDs because a card swap can cite one.
func collapseUnchangedObservations(obs []ObservationFact, facts []Fact) []ObservationFact {
	if len(obs) <= 1 {
		return obs
	}
	var latestDisputedAt time.Time
	for i := range facts {
		if facts[i].Type == FactNoticeDisputed && facts[i].EffectiveAt.UTC().After(latestDisputedAt) {
			latestDisputedAt = facts[i].EffectiveAt.UTC()
		}
	}

	out := make([]ObservationFact, 0, len(obs))
	for _, cur := range obs {
		if len(out) > 0 {
			prev := out[len(out)-1]
			if obsSemanticEq(prev, cur) {
				if prev.ObservedAt.Equal(cur.ObservedAt) && (!cur.Paused || prev.ID == cur.ID) {
					continue
				}
				liveSteady := (prev.Status == ObsStatusActive || prev.Status == ObsStatusTrialing) && !prev.Paused
				crossesDispute := !latestDisputedAt.IsZero() &&
					isLiveProviderRead(cur.Source) &&
					prev.ObservedAt.UTC().Before(latestDisputedAt) &&
					!cur.ObservedAt.UTC().Before(latestDisputedAt)
				if liveSteady && !crossesDispute {
					continue
				}
			}
		}
		out = append(out, cur)
	}
	return out
}

func obsSemanticEq(a, b ObservationFact) bool {
	return a.Status == b.Status &&
		a.Paused == b.Paused &&
		equalTimePtr(a.NextBillingAt, b.NextBillingAt) &&
		equalTimePtr(a.PeriodStartsAt, b.PeriodStartsAt) &&
		equalTimePtr(a.StartedAt, b.StartedAt) &&
		equalTimePtr(a.CanceledAt, b.CanceledAt) &&
		a.EndReason == b.EndReason &&
		a.KeepsPaidTime == b.KeepsPaidTime &&
		a.IntervalDays == b.IntervalDays &&
		a.IntervalMonths == b.IntervalMonths &&
		a.Amount == b.Amount &&
		a.Currency == b.Currency &&
		a.Source == b.Source &&
		a.ExhaustiveRoster == b.ExhaustiveRoster &&
		a.HasTransactionCoverage == b.HasTransactionCoverage &&
		equalTimePtr(a.TransactionWindowSince, b.TransactionWindowSince) &&
		a.RailSubscriptionID == b.RailSubscriptionID
}

// dedupeByNonNilID removes duplicate entries carrying the same non-nil UUID
// after canonical sorting, preserving all uuid.Nil entries.
func dedupeByNonNilID[T any](items []T, idOf func(T) uuid.UUID) []T {
	if len(items) <= 1 {
		return items
	}
	var seen map[uuid.UUID]struct{}
	out := items[:0]
	for _, item := range items {
		id := idOf(item)
		if id != uuid.Nil {
			if seen == nil {
				seen = make(map[uuid.UUID]struct{}, len(items))
			}
			if _, dup := seen[id]; dup {
				continue
			}
			seen[id] = struct{}{}
		}
		out = append(out, item)
	}
	return out
}

func factCausalPriority(t FactType) int {
	switch t {
	case FactOpeningAgreement:
		return 10
	case FactImportDeclared:
		return 11
	case FactScheduleBound:
		return 15
	case FactTakeoverCompleted:
		return 16
	case FactProviderReadSettled:
		return 20
	case FactProviderTermsObserved:
		return 21
	case FactPlanChanged:
		return 30
	case FactScheduledChangeSet:
		return 31
	case FactScheduledChangeApplied:
		return 32
	case FactScheduledChangeCanceled:
		return 33
	case FactRenewalReanchored:
		return 35
	case FactNMIPassOver:
		return 36
	case FactRenewalSkipped:
		return 37
	case FactCollectionResumed:
		return 38
	case FactRenewalMissed:
		return 39
	case FactCardAdviceObserved:
		return 40
	case FactPaymentMethodUpdated:
		return 41
	case FactRecurringAgreementRestored:
		return 42
	case FactCancelRequested:
		return 50
	case FactNoticeDisputed:
		return 51
	case FactResumeRequested:
		return 55
	case FactReinstateRequested:
		return 60
	case FactTerminalHoldRecorded:
		return 70
	case FactPruned:
		return 80
	default:
		return 90
	}
}

func obsStatusPriority(s ObservationStatus) int {
	switch s {
	case ObsStatusActive:
		return 10
	case ObsStatusTrialing:
		return 11
	case ObsStatusPastDue:
		return 20
	case ObsStatusCanceled:
		return 30
	case ObsStatusExpired:
		return 31
	case ObsStatusAbsent:
		return 32
	default:
		return 40
	}
}

func invoiceEffectiveAt(inv InvoiceFact) time.Time {
	if !inv.EffectiveAt.IsZero() {
		return inv.EffectiveAt.UTC()
	}
	if inv.PaidAt != nil && !inv.PaidAt.IsZero() {
		return inv.PaidAt.UTC()
	}
	if inv.PeriodStartsAt != nil && !inv.PeriodStartsAt.IsZero() {
		return inv.PeriodStartsAt.UTC()
	}
	if inv.DueAt != nil && !inv.DueAt.IsZero() {
		return inv.DueAt.UTC()
	}
	return time.Time{}
}

func compareTime(a, b time.Time) int {
	au, bu := a.UTC(), b.UTC()
	if au.Before(bu) {
		return -1
	}
	if au.After(bu) {
		return 1
	}
	return 0
}

func compareUUID(a, b uuid.UUID) int {
	for i := range a {
		if a[i] < b[i] {
			return -1
		}
		if a[i] > b[i] {
			return 1
		}
	}
	return 0
}

type stage1State struct {
	collectionPolicy              models.CollectionPolicy
	rail                          models.Rail
	railSubscriptionID            string
	pspID                         uuid.UUID
	priceID                       uuid.UUID
	productID                     uuid.UUID
	quantity                      *int
	paymentMethodID               *uuid.UUID
	calendarAnchorAt              *time.Time
	accessDurationHoursSnapshot   *int
	providerAccessDefaultSnapshot bool
	pending                       *models.ScheduledChange
	providerTerms                 *models.ProviderTerms
	termsAnchorAt                 *time.Time
	termsDueAt                    *time.Time
	awaitingMethodOpening         bool
	cycle                         billingCycle
	providerReadAt                *time.Time
	settledProviderReadAt         *time.Time
	startedAt                     *time.Time
	statedStartedAt               *time.Time
	deletedAt                     *time.Time

	takeoverActive      bool
	takeoverCompleted   bool
	takeoverCompletedAt *time.Time
	oldRailSubIDs       map[string]bool

	activeObs                  []ObservationFact
	latestObs                  *ObservationFact
	latestLiveObs              *ObservationFact
	activeAdvice               billing.DeclineReason
	activeAdviceAt             time.Time
	hasOpeningPeriodEnd        bool
	providerReadHasTxnCoverage bool
	providerReadTxnWindowSince *time.Time
	hasImport                  bool
	importStatus               models.SubscriptionStatus
	importPeriodEnd            *time.Time
	importCancelAt             *time.Time
	importEndedAt              *time.Time
	importReason               *models.EndReason
	importCAPE                 bool
	bookCutover                time.Time
	bookAccessEnd              *time.Time

	paymentMethodCleared bool
	quantityCleared      bool
	pendingClearDecision string
}

type pendingMeta struct {
	productID             uuid.UUID
	calendarAnchorAt      *time.Time
	accessDurationHours   *int
	providerAccessDefault bool
}

// resolveStage1 resolves ownership, plan spine, cadence, ProviderReadAt, and
// baseline StartedAt from canonically sorted facts and observations.
func resolveStage1(ci canonicalInput) stage1State {
	st := stage1State{
		collectionPolicy:              ci.in.CollectionPolicy,
		rail:                          ci.in.Rail,
		railSubscriptionID:            ci.in.RailSubscriptionID,
		pspID:                         ci.in.PspID,
		priceID:                       ci.in.PriceCadence.PriceID,
		productID:                     ci.in.PriceCadence.ProductID,
		accessDurationHoursSnapshot:   cloneIntPtr(ci.in.PriceCadence.AccessDurationHours),
		providerAccessDefaultSnapshot: ci.in.PriceCadence.ProviderAccessDefault,
		takeoverActive:                ci.in.Controls.TakeoverInFlight,
		oldRailSubIDs:                 make(map[string]bool),
		pendingClearDecision:          "canceled",
	}

	var pMeta *pendingMeta
	var latestOpeningAt time.Time

	for _, f := range ci.facts {
		applyStage1Fact(&st, &pMeta, &latestOpeningAt, f)
	}

	applyPaidScheduledChange(&st, &pMeta, ci.invoices)
	applyImportBooksStage1(&st, ci.importBooks, latestOpeningAt)

	rp := railPolicyFor(st.collectionPolicy, st.rail)

	// Non-engine calendar anchor is disallowed by DB invariant; hourly prices
	// never carry a calendar anchor.
	if !rp.isEngine() {
		st.calendarAnchorAt = nil
	} else if st.priceID != uuid.Nil && ci.in.PriceCadences != nil {
		if pc, ok := ci.in.PriceCadences[st.priceID]; ok && pc.CycleMonths == 0 && pc.CycleHours > 0 {
			st.calendarAnchorAt = nil
		}
	}
	if st.providerAccessDefaultSnapshot {
		st.accessDurationHoursSnapshot = nil
	}

	// Filter provider observations (suppressing old NMI schedule death during/after takeover).
	rp.filterObservations(&st, ci.observations)
	if len(st.activeObs) > 0 {
		last := st.activeObs[len(st.activeObs)-1]
		st.latestObs = &last
		for i := len(st.activeObs) - 1; i >= 0; i-- {
			o := st.activeObs[i]
			if (o.Status == ObsStatusActive || o.Status == ObsStatusTrialing) && !o.Paused {
				cp := o
				st.latestLiveObs = &cp
				break
			}
		}
	}

	// Resolve known billing cycle: active price cadence -> ProviderTerms -> Observation interval.
	st.cycle = resolveCycle(ci, st, rp)

	// Resolve StartedAt as min valid evidence <= Now (never future).
	st.statedStartedAt, st.startedAt = resolveStartedAt(ci, st, rp)

	return st
}

func applyStage1Fact(st *stage1State, pMeta **pendingMeta, latestOpeningAt *time.Time, f Fact) {
	switch f.Type {
	case FactOpeningAgreement:
		*latestOpeningAt = f.EffectiveAt.UTC()
		st.hasImport = false
		st.importStatus = ""
		st.importPeriodEnd = nil
		st.importCancelAt = nil
		st.importEndedAt = nil
		st.importReason = nil
		st.importCAPE = false
		if p := f.Opening; p != nil {
			if p.CollectionPolicy != "" {
				st.collectionPolicy = p.CollectionPolicy
			}
			if p.Rail != "" {
				st.rail = p.Rail
			}
			if p.RailSubscriptionID != "" {
				st.railSubscriptionID = p.RailSubscriptionID
			}
			if p.PriceID != uuid.Nil {
				st.priceID = p.PriceID
			}
			if p.ProductID != uuid.Nil {
				st.productID = p.ProductID
			}
			st.quantity = cloneIntPtr(p.Quantity)
			st.calendarAnchorAt = cloneTimePtr(p.CalendarAnchorAt)
			st.accessDurationHoursSnapshot = cloneIntPtr(p.AccessDurationHoursSnapshot)
			st.providerAccessDefaultSnapshot = p.ProviderAccessDefaultSnapshot
			st.awaitingMethodOpening = p.AwaitingMethod
			if p.PeriodEnd != nil && !p.PeriodEnd.IsZero() {
				st.hasOpeningPeriodEnd = true
			}
			if p.PaymentMethodID != nil {
				st.paymentMethodID = cloneUUIDPtr(p.PaymentMethodID)
				st.paymentMethodCleared = false
			}
		}
	case FactImportDeclared:
		if p := f.ImportDecl; p != nil {
			st.hasImport = true
			if p.CollectionPolicy != "" {
				st.collectionPolicy = p.CollectionPolicy
			}
			if p.Rail != "" {
				st.rail = p.Rail
			}
			if p.RailSubscriptionID != "" {
				st.railSubscriptionID = p.RailSubscriptionID
			}
			if p.PriceID != uuid.Nil {
				st.priceID = p.PriceID
			}
			if p.ProductID != uuid.Nil {
				st.productID = p.ProductID
			}
			if p.ProviderAccessDefaultSnapshot != nil {
				st.providerAccessDefaultSnapshot = *p.ProviderAccessDefaultSnapshot
				if *p.ProviderAccessDefaultSnapshot {
					st.accessDurationHoursSnapshot = nil
				} else {
					st.accessDurationHoursSnapshot = cloneIntPtr(p.AccessDurationHoursSnapshot)
				}
			} else if p.AccessDurationHoursSnapshot != nil {
				st.accessDurationHoursSnapshot = cloneIntPtr(p.AccessDurationHoursSnapshot)
				st.providerAccessDefaultSnapshot = false
			}
			if p.Status != "" {
				st.importStatus = p.Status
			}
			st.importPeriodEnd = cloneTimePtr(p.PeriodEnd)
			st.importCancelAt = cloneTimePtr(p.CanceledAt)
			st.importEndedAt = cloneTimePtr(p.EndedAt)
			st.importReason = cloneEndReasonPtr(p.EndReason)
			st.importCAPE = p.CancelAtPeriodEnd
		}
	case FactScheduleBound:
		if p := f.ScheduleBound; p != nil {
			if p.RailSubscriptionID != "" && !st.takeoverCompleted {
				st.railSubscriptionID = p.RailSubscriptionID
			}
			if p.PspID != uuid.Nil {
				st.pspID = p.PspID
			}
		}
	case FactTakeoverCompleted:
		applyTakeoverFact(st, f)
	case FactProviderReadSettled:
		applyProviderReadSettledFact(st, f)
	case FactProviderTermsObserved:
		if p := f.Terms; p != nil {
			st.providerTerms = &models.ProviderTerms{
				Source:   p.Source,
				PriceID:  p.PriceID,
				Amount:   p.Amount,
				Currency: p.Currency,
				Hours:    p.Hours,
				Months:   p.Months,
			}
			if st.priceID == uuid.Nil && p.PriceID != uuid.Nil {
				st.priceID = p.PriceID
			}
			if !p.AnchorAt.IsZero() {
				a := p.AnchorAt.UTC()
				st.termsAnchorAt = &a
			}
			if !p.DueAt.IsZero() {
				d := p.DueAt.UTC()
				if st.termsDueAt == nil || d.After(*st.termsDueAt) {
					st.termsDueAt = &d
				}
			}
		}
	case FactPlanChanged:
		if p := f.PlanChange; p != nil {
			if p.PriceID != uuid.Nil {
				st.priceID = p.PriceID
				st.quantityCleared = p.Quantity == nil
			}
			if p.ProductID != uuid.Nil {
				st.productID = p.ProductID
			}
			if p.Quantity != nil {
				st.quantity = cloneIntPtr(p.Quantity)
			}
			if p.CalendarAnchorAt != nil {
				st.calendarAnchorAt = cloneTimePtr(p.CalendarAnchorAt)
			}
			st.accessDurationHoursSnapshot = cloneIntPtr(p.AccessDurationHoursSnapshot)
			st.providerAccessDefaultSnapshot = p.ProviderAccessDefaultSnapshot
			if st.pending != nil && st.pending.FromPriceID != uuid.Nil && st.pending.FromPriceID != st.priceID {
				st.pending = nil
				*pMeta = nil
			}
		}
	case FactScheduledChangeSet:
		st.pendingClearDecision = "canceled"
		if p := f.ScheduledChange; p != nil {
			createdAt := p.CreatedAt
			if createdAt.IsZero() {
				createdAt = f.EffectiveAt
			}
			fromPrice := p.FromPriceID
			if fromPrice == uuid.Nil {
				fromPrice = st.priceID
			}
			st.pending = &models.ScheduledChange{
				FromPriceID:      fromPrice,
				PriceID:          p.PriceID,
				PublicPriceID:    p.PublicPriceID,
				Quantity:         cloneIntPtr(p.Quantity),
				EffectiveAt:      p.EffectiveAt.UTC(),
				Source:           p.Source,
				PriceMigrationID: cloneUUIDPtr(p.PriceMigrationID),
				CreatedAt:        createdAt.UTC(),
			}
			*pMeta = &pendingMeta{
				productID:             p.ProductID,
				calendarAnchorAt:      cloneTimePtr(p.CalendarAnchorAt),
				accessDurationHours:   cloneIntPtr(p.AccessDurationHoursSnapshot),
				providerAccessDefault: p.ProviderAccessDefaultSnapshot,
			}
		}
	case FactScheduledChangeCanceled:
		st.pendingClearDecision = "canceled"
		st.pending = nil
		*pMeta = nil
	case FactScheduledChangeApplied:
		st.pendingClearDecision = "applied"
		if f.ScheduledChange != nil && f.ScheduledChange.PriceID != uuid.Nil {
			st.quantityCleared = f.ScheduledChange.Quantity == nil
		}
		applyScheduledChangeAppliedFact(st, *pMeta, f.ScheduledChange)
		st.pending = nil
		*pMeta = nil
	case FactPaymentMethodUpdated:
		if p := f.PaymentMethod; p != nil {
			if p.PaymentMethodID != nil {
				st.paymentMethodID = cloneUUIDPtr(p.PaymentMethodID)
				st.paymentMethodCleared = false
				st.awaitingMethodOpening = false
			} else if p.Clear {
				st.paymentMethodID = nil
				st.paymentMethodCleared = true
			}
			if p.Replaced {
				st.activeAdvice = ""
				st.activeAdviceAt = time.Time{}
				st.awaitingMethodOpening = false
			}
		}
	case FactRecurringAgreementRestored:
		st.awaitingMethodOpening = false
	case FactCardAdviceObserved:
		if p := f.CardAdvice; p != nil {
			st.activeAdvice = p.Reason
			if p.Reason == "" {
				st.activeAdviceAt = time.Time{}
			} else {
				st.activeAdviceAt = f.EffectiveAt.UTC()
			}
		}
	case FactRenewalReanchored:
		if p := f.RenewalReanchored; p != nil && (p.CalendarAnchor || st.calendarAnchorAt != nil) && st.collectionPolicy == models.CollectionPolicyEngine {
			at := p.At
			if at.IsZero() {
				at = f.EffectiveAt
			}
			t := at.UTC()
			st.calendarAnchorAt = &t
		}
	case FactPruned:
		at := f.EffectiveAt.UTC()
		if f.Pruned != nil && !f.Pruned.DeletedAt.IsZero() {
			at = f.Pruned.DeletedAt.UTC()
		}
		st.deletedAt = &at
	}
}

func applyTakeoverFact(st *stage1State, f Fact) {
	st.takeoverActive = true
	if p := f.Takeover; p != nil {
		if p.OldRailSubscriptionID != "" {
			st.oldRailSubIDs[p.OldRailSubscriptionID] = true
		}
		if st.railSubscriptionID != "" {
			st.oldRailSubIDs[st.railSubscriptionID] = true
		}
		if p.Open {
			return
		}
		st.takeoverCompleted = true
		at := f.EffectiveAt.UTC()
		st.takeoverCompletedAt = &at
		if p.NewCollectionPolicy != "" {
			st.collectionPolicy = p.NewCollectionPolicy
		} else {
			st.collectionPolicy = models.CollectionPolicyEngine
		}
		if st.rail == models.RailNMI || st.rail == models.RailStripe {
			st.railSubscriptionID = ""
		}
		if p.PaymentMethodID != nil {
			st.paymentMethodID = cloneUUIDPtr(p.PaymentMethodID)
			st.paymentMethodCleared = false
		}
		return
	}
	st.takeoverCompleted = true
	at := f.EffectiveAt.UTC()
	st.takeoverCompletedAt = &at
	if st.railSubscriptionID != "" {
		st.oldRailSubIDs[st.railSubscriptionID] = true
	}
	st.collectionPolicy = models.CollectionPolicyEngine
	if st.rail == models.RailNMI || st.rail == models.RailStripe {
		st.railSubscriptionID = ""
	}
}

func applyProviderReadSettledFact(st *stage1State, f Fact) {
	if f.ProviderRead != nil && f.ProviderRead.StartOnly {
		return
	}
	at := f.EffectiveAt.UTC()
	if f.ProviderRead != nil && !f.ProviderRead.ReadAt.IsZero() {
		at = f.ProviderRead.ReadAt.UTC()
	}
	if !at.IsZero() && (st.providerReadAt == nil || at.After(*st.providerReadAt)) {
		t := at
		st.providerReadAt = &t
	}
	if !at.IsZero() && (st.settledProviderReadAt == nil || at.After(*st.settledProviderReadAt)) {
		t := at
		st.settledProviderReadAt = &t
	}
	if f.ProviderRead != nil && f.ProviderRead.HasTransactionCoverage {
		if !st.providerReadHasTxnCoverage {
			st.providerReadHasTxnCoverage = true
			st.providerReadTxnWindowSince = cloneTimePtr(f.ProviderRead.TransactionWindowSince)
		} else if f.ProviderRead.TransactionWindowSince == nil {
			st.providerReadTxnWindowSince = nil
		} else if st.providerReadTxnWindowSince != nil && f.ProviderRead.TransactionWindowSince.UTC().Before(*st.providerReadTxnWindowSince) {
			st.providerReadTxnWindowSince = cloneTimePtr(f.ProviderRead.TransactionWindowSince)
		}
	}
}

func applyScheduledChangeAppliedFact(st *stage1State, pMeta *pendingMeta, p *ScheduledChangePayload) {
	if p != nil {
		if p.PriceID != uuid.Nil {
			st.priceID = p.PriceID
		}
		if p.ProductID != uuid.Nil {
			st.productID = p.ProductID
		} else if pMeta != nil && pMeta.productID != uuid.Nil {
			st.productID = pMeta.productID
		}
		if p.Quantity != nil {
			st.quantity = cloneIntPtr(p.Quantity)
		}
		if p.CalendarAnchorAt != nil {
			st.calendarAnchorAt = cloneTimePtr(p.CalendarAnchorAt)
		} else if pMeta != nil && pMeta.calendarAnchorAt != nil {
			st.calendarAnchorAt = cloneTimePtr(pMeta.calendarAnchorAt)
		}
		if p.AccessDurationHoursSnapshot != nil || p.ProviderAccessDefaultSnapshot {
			st.accessDurationHoursSnapshot = cloneIntPtr(p.AccessDurationHoursSnapshot)
			st.providerAccessDefaultSnapshot = p.ProviderAccessDefaultSnapshot
		} else if pMeta != nil {
			st.accessDurationHoursSnapshot = cloneIntPtr(pMeta.accessDurationHours)
			st.providerAccessDefaultSnapshot = pMeta.providerAccessDefault
		}
		return
	}
	if st.pending == nil {
		return
	}
	st.priceID = st.pending.PriceID
	if st.pending.Quantity != nil {
		st.quantity = cloneIntPtr(st.pending.Quantity)
	}
	if pMeta != nil {
		if pMeta.productID != uuid.Nil {
			st.productID = pMeta.productID
		}
		if pMeta.calendarAnchorAt != nil {
			st.calendarAnchorAt = cloneTimePtr(pMeta.calendarAnchorAt)
		}
		st.accessDurationHoursSnapshot = cloneIntPtr(pMeta.accessDurationHours)
		st.providerAccessDefaultSnapshot = pMeta.providerAccessDefault
	}
}

func applyPaidScheduledChange(st *stage1State, pMeta **pendingMeta, invoices []InvoiceFact) {
	if st.pending == nil {
		return
	}
	for _, inv := range invoices {
		if inv.Status != "paid" || inv.Reversed {
			continue
		}
		if inv.PriceID != uuid.Nil && inv.PriceID == st.pending.PriceID &&
			inv.PeriodStartsAt != nil && !inv.PeriodStartsAt.UTC().Before(st.pending.EffectiveAt) {
			st.priceID = st.pending.PriceID
			if inv.ProductID != uuid.Nil {
				st.productID = inv.ProductID
			} else if *pMeta != nil && (*pMeta).productID != uuid.Nil {
				st.productID = (*pMeta).productID
			}
			if inv.Quantity != nil {
				st.quantity = cloneIntPtr(inv.Quantity)
			} else if st.pending.Quantity != nil {
				st.quantity = cloneIntPtr(st.pending.Quantity)
			}
			st.pending = nil
			*pMeta = nil
			return
		}
	}
}

func applyImportBooksStage1(st *stage1State, importBooks []ImportBookFact, latestOpeningAt time.Time) {
	// The latest book fills gaps in the import baseline unless a later opening supersedes it.
	if n := len(importBooks); n > 0 && !importBooks[n-1].DeclaredAt.Before(latestOpeningAt) {
		ib := importBooks[n-1]
		st.hasImport = true
		if st.importStatus == "" {
			st.importStatus = ib.Status
		}
		if st.importPeriodEnd == nil {
			st.importPeriodEnd = cloneTimePtr(ib.PeriodEndsAt)
		}
		if st.importCancelAt == nil {
			st.importCancelAt = cloneTimePtr(ib.CanceledAt)
		}
		if st.importEndedAt == nil {
			st.importEndedAt = cloneTimePtr(ib.EndedAt)
		}
		if st.importReason == nil {
			st.importReason = cloneEndReasonPtr(ib.EndReason)
		}
		if !st.importCAPE {
			st.importCAPE = ib.CancelAtPeriodEnd
		}
	}

	// Use the first active book, or the latest declaration for ended imports.
	var earliestActive *ImportBookFact
	for i := range importBooks {
		book := &importBooks[i]
		if book.FirstActiveAsOf != nil && (earliestActive == nil || book.FirstActiveAsOf.Before(*earliestActive.FirstActiveAsOf)) {
			earliestActive = book
		}
	}
	if earliestActive != nil {
		st.bookCutover = earliestActive.FirstActiveAsOf.UTC()
		st.bookAccessEnd = cloneTimePtr(earliestActive.BookAccessEnd)
	} else if len(importBooks) > 0 {
		book := importBooks[len(importBooks)-1]
		st.bookCutover = book.DeclaredAt.UTC()
		st.bookAccessEnd = cloneTimePtr(book.BookAccessEnd)
	}
}

func resolveCycle(ci canonicalInput, st stage1State, rp railPolicy) billingCycle {
	// Accepted provider terms govern recurring cadence on provider-billed
	// schedules even when catalog price metadata still reflects an older or
	// introductory interval.
	if rp.preferProviderTermsCycle() && st.providerTerms != nil &&
		(st.providerTerms.PriceID == uuid.Nil || st.priceID == uuid.Nil || st.providerTerms.PriceID == st.priceID) {
		c := billingCycle{hours: st.providerTerms.Hours, months: st.providerTerms.Months}
		if c.known() {
			return c
		}
	}
	if ci.in.PriceCadences != nil && st.priceID != uuid.Nil {
		if pc, ok := ci.in.PriceCadences[st.priceID]; ok {
			c := billingCycle{hours: pc.CycleHours, months: pc.CycleMonths}
			if c.known() {
				return c
			}
		}
	}
	if ci.in.PriceCadence.PriceID == uuid.Nil || ci.in.PriceCadence.PriceID == st.priceID {
		c := billingCycle{hours: ci.in.PriceCadence.CycleHours, months: ci.in.PriceCadence.CycleMonths}
		if c.known() {
			return c
		}
	}
	if st.providerTerms != nil {
		c := billingCycle{hours: st.providerTerms.Hours, months: st.providerTerms.Months}
		if c.known() {
			return c
		}
	}
	for i := len(st.activeObs) - 1; i >= 0; i-- {
		o := st.activeObs[i]
		c := billingCycle{hours: o.IntervalDays * 24, months: o.IntervalMonths}
		if c.known() {
			return c
		}
	}
	return billingCycle{}
}

func cycleAnchorOf(st stage1State) *time.Time {
	return railPolicyFor(st.collectionPolicy, st.rail).cycleAnchor(st)
}

func resolveStartedAt(ci canonicalInput, st stage1State, rp railPolicy) (stated *time.Time, effective *time.Time) {
	now := ci.now
	var best *time.Time
	consider := func(t *time.Time) {
		if t == nil || t.IsZero() {
			return
		}
		u := t.UTC()
		if u.After(now) {
			return
		}
		if best == nil || u.Before(*best) {
			cp := u
			best = &cp
		}
	}

	unreadProviderImport := st.hasImport && st.providerReadAt == nil && !rp.isEngine()
	for _, f := range ci.facts {
		switch f.Type {
		case FactOpeningAgreement:
			if !f.EffectiveAt.IsZero() {
				t := f.EffectiveAt
				consider(&t)
			}
			if f.Opening != nil {
				consider(f.Opening.PeriodStart)
			}
		case FactImportDeclared:
			if f.ImportDecl != nil {
				consider(f.ImportDecl.StartedAt)
				consider(f.ImportDecl.PeriodStart)
			}
		case FactProviderReadSettled:
			if f.ProviderRead != nil {
				consider(f.ProviderRead.StartedAt)
			}
		case FactCancelRequested:
			if !unreadProviderImport && f.Source != "import" && (f.Cancel == nil || !f.Cancel.ReasonOnly) {
				t := f.EffectiveAt
				if f.Cancel != nil && f.Cancel.CanceledAt != nil && !f.Cancel.CanceledAt.IsZero() && f.Cancel.CanceledAt.UTC().Before(t) {
					t = f.Cancel.CanceledAt.UTC()
				}
				consider(&t)
			}
		}
	}
	for _, ib := range ci.importBooks {
		consider(ib.StartedAt)
		consider(ib.PeriodStartsAt)
	}
	for _, obs := range st.activeObs {
		consider(obs.StartedAt)
		consider(obs.PeriodStartsAt)
	}
	if !unreadProviderImport {
		for _, p := range ci.payments {
			if p.Succeeded {
				t := p.OccurredAt
				consider(&t)
				consider(p.PeriodStartsAt)
			}
		}
		for _, inv := range ci.invoices {
			if inv.Status == "paid" {
				consider(inv.PeriodStartsAt)
				consider(inv.PaidAt)
			}
		}
	}

	stated = cloneTimePtr(best)

	// Ensure engine subscriptions fall back to CreatedAt; provider-managed
	// subscriptions with ProviderReadAt != nil fall through to clampInvariants
	// so earlier derived period/cancel/end timestamps take precedence.
	if best == nil && rp.isEngine() {
		if !ci.in.CreatedAt.IsZero() {
			t := ci.in.CreatedAt
			consider(&t)
		}
		if best == nil && st.providerReadAt != nil {
			consider(st.providerReadAt)
		}
		if best == nil && !now.IsZero() {
			t := now
			best = &t
		}
	}
	return stated, best
}

type stage2Result struct {
	spans                  []PaidSpan
	periodStart            *time.Time
	paidThrough            *time.Time
	unpaidCycleDue         *time.Time
	latestSettledPaymentAt time.Time
	reversedPaymentIDs     map[uuid.UUID]bool
}

// resolveStage2 builds the settled PaidSpan timeline (Paid-Through Law) and
// computes UnpaidCycleDue explicitly separate from PaidThrough.
//
// Ironclad invariant: NMI next_billing_at alone NEVER creates a PaidSpan.
func resolveStage2(ci canonicalInput, st stage1State, rp railPolicy) stage2Result {
	res := stage2Result{
		reversedPaymentIDs: make(map[uuid.UUID]bool),
	}

	for _, d := range ci.disputes {
		if d.PaymentID != nil && (d.Status == "lost" || d.Status == "chargeback") && d.WonAt == nil {
			res.reversedPaymentIDs[*d.PaymentID] = true
		}
	}

	var settledPayments []PaymentFact
	for _, p := range ci.payments {
		if p.Succeeded && !p.Reversed && !res.reversedPaymentIDs[p.ID] {
			settledPayments = append(settledPayments, p)
			if p.OccurredAt.UTC().After(res.latestSettledPaymentAt) {
				res.latestSettledPaymentAt = p.OccurredAt.UTC()
			}
		}
	}

	var failedAttempts []AttemptFact
	for _, a := range ci.attempts {
		if a.Kind == "verify" || a.Outcome == "approved" {
			continue
		}
		failedAttempts = append(failedAttempts, a)
	}

	addSpan := func(sp PaidSpan) {
		if sp.End.IsZero() {
			return
		}
		sp.End = sp.End.UTC()
		sp.EvidenceAt = sp.EvidenceAt.UTC()
		if sp.Start != nil {
			s := sp.Start.UTC()
			if !s.Before(sp.End) {
				sp.Start = nil
			} else {
				sp.Start = &s
			}
		}
		res.spans = append(res.spans, sp)
	}

	isUndatedImport := st.hasImport && st.importPeriodEnd == nil && !st.hasOpeningPeriodEnd

	// 1. Paid unreversed invoices (all policies; covers $0 and full prepaid credit).
	paidInvoiceIDs, paidInvoiceByID := addPaidInvoiceSpans(ci, st, rp, settledPayments, failedAttempts, isUndatedImport, &res.latestSettledPaymentAt, addSpan)

	// 2. Settled unreversed payments (all policies).
	addSettledPaymentSpans(st, rp, settledPayments, paidInvoiceByID, failedAttempts, isUndatedImport, addSpan)

	// 3. Common fact-sourced PaidSpans (all policies).
	addCommonFactSpans(ci.facts, addSpan)

	// 4. Policy- and rail-specific PaidSpans.
	rp.addPolicySpans(ci, st, stage2PolicyCtx{
		hasSettledPayment: len(settledPayments) > 0,
		hasPaidInvoice:    len(paidInvoiceIDs) > 0,
		hasDeclines:       len(failedAttempts) > 0,
		currentSpanCount:  len(res.spans),
	}, addSpan)

	// Canonical sort of PaidSpans.
	slices.SortFunc(res.spans, comparePaidSpan)

	// Select latest valid PaidSpan -> CurrentPeriodStartsAt, CurrentPeriodEndsAt.
	if _, latest := latestValidSpan(res.spans); latest != nil {
		e := latest.End
		res.paidThrough = &e
		res.periodStart = cloneTimePtr(latest.Start)
	}

	// Compute UnpaidCycleDue explicitly separate from PaidThrough.
	res.unpaidCycleDue = computeUnpaidCycleDue(ci, st, rp, res, failedAttempts)

	return res
}

func addPaidInvoiceSpans(
	ci canonicalInput,
	st stage1State,
	rp railPolicy,
	settledPayments []PaymentFact,
	failedAttempts []AttemptFact,
	isUndatedImport bool,
	latestSettledPaymentAt *time.Time,
	addSpan func(PaidSpan),
) (map[uuid.UUID]bool, map[uuid.UUID]InvoiceFact) {
	paidInvoiceCount := 0
	latestPaidInvoiceIdx := -1
	for i := range ci.invoices {
		if ci.invoices[i].Status == "paid" && !ci.invoices[i].Reversed {
			paidInvoiceCount++
			latestPaidInvoiceIdx = i
		}
	}
	paidInvoiceIDs := make(map[uuid.UUID]bool)
	paidInvoiceByID := make(map[uuid.UUID]InvoiceFact)
	for i, inv := range ci.invoices {
		if inv.Status != "paid" || inv.Reversed {
			continue
		}
		evAt := invoiceEffectiveAt(inv)
		if inv.PaidAt != nil && !inv.PaidAt.IsZero() {
			evAt = inv.PaidAt.UTC()
			if evAt.After(*latestSettledPaymentAt) {
				*latestSettledPaymentAt = evAt
			}
		}
		isLatestInv := i == latestPaidInvoiceIdx
		if isLatestInv && len(settledPayments) > 0 {
			lastPay := settledPayments[len(settledPayments)-1]
			if (lastPay.InvoiceID == nil || *lastPay.InvoiceID != inv.ID) && lastPay.OccurredAt.UTC().After(evAt) {
				isLatestInv = false
			}
		}
		isInitialInv := len(settledPayments) <= 1 && paidInvoiceCount <= 1
		if !isLatestInv {
			isInitialInv = inv.BillKind == "initial"
		}
		if inv.PeriodEndsAt != nil && !inv.PeriodEndsAt.IsZero() {
			end := inv.PeriodEndsAt.UTC()
			if inv.SourceKind == "provider_pre_schedule" {
				start := evAt
				if inv.PeriodStartsAt != nil && !inv.PeriodStartsAt.IsZero() {
					start = inv.PeriodStartsAt.UTC()
				}
				aligned := rp.alignPaidSpanEnd(st, start, end, isLatestInv, isInitialInv, isUndatedImport, failedAttempts)
				if !aligned.Equal(end) {
					end = aligned
					inv.PeriodEndsAt = &aligned
				}
			}
			id := inv.ID
			paidInvoiceIDs[id] = true
			paidInvoiceByID[id] = inv
			addSpan(PaidSpan{
				Start:        cloneTimePtr(inv.PeriodStartsAt),
				End:          end,
				Source:       "paid_invoice",
				EvidenceAt:   evAt,
				InvoiceID:    &id,
				KeepCanceled: inv.KeepCanceled,
				FromPayment:  true,
			})
		} else if !evAt.IsZero() && st.cycle.known() {
			s := evAt
			end := st.cycle.addAnchored(rp.cycleAnchor(st), s, 1)
			if inv.SourceKind == "provider_pre_schedule" {
				aligned := rp.alignPaidSpanEnd(st, s, end, isLatestInv, isInitialInv, isUndatedImport, failedAttempts)
				if !aligned.Equal(end) || st.collectionPolicy == models.CollectionPolicyNMISchedule {
					end = aligned
					inv.PeriodStartsAt = &s
					inv.PeriodEndsAt = &end
				}
			}
			id := inv.ID
			paidInvoiceIDs[id] = true
			paidInvoiceByID[id] = inv
			addSpan(PaidSpan{
				Start:        &s,
				End:          end,
				Source:       "paid_invoice_cycle",
				EvidenceAt:   evAt,
				InvoiceID:    &id,
				KeepCanceled: inv.KeepCanceled,
				FromPayment:  true,
			})
		}
	}
	return paidInvoiceIDs, paidInvoiceByID
}

func addSettledPaymentSpans(
	st stage1State,
	rp railPolicy,
	settledPayments []PaymentFact,
	paidInvoiceByID map[uuid.UUID]InvoiceFact,
	failedAttempts []AttemptFact,
	isUndatedImport bool,
	addSpan func(PaidSpan),
) {
	for idx, p := range settledPayments {
		pid := p.ID
		if p.InvoiceID != nil {
			if inv, ok := paidInvoiceByID[*p.InvoiceID]; ok && inv.PeriodEndsAt != nil && !inv.PeriodEndsAt.IsZero() {
				addSpan(PaidSpan{
					Start:        cloneTimePtr(inv.PeriodStartsAt),
					End:          inv.PeriodEndsAt.UTC(),
					Source:       "settled_payment_invoice",
					EvidenceAt:   p.OccurredAt.UTC(),
					PaymentID:    &pid,
					InvoiceID:    cloneUUIDPtr(p.InvoiceID),
					KeepCanceled: p.KeepCanceled || inv.KeepCanceled,
					FromPayment:  true,
				})
				continue
			}
		}
		if p.PeriodEndsAt != nil && !p.PeriodEndsAt.IsZero() {
			addSpan(PaidSpan{
				Start:        cloneTimePtr(p.PeriodStartsAt),
				End:          p.PeriodEndsAt.UTC(),
				Source:       "settled_payment",
				EvidenceAt:   p.OccurredAt.UTC(),
				PaymentID:    &pid,
				InvoiceID:    cloneUUIDPtr(p.InvoiceID),
				KeepCanceled: p.KeepCanceled,
				FromPayment:  true,
			})
			continue
		}
		if !st.cycle.known() {
			continue
		}
		s := p.OccurredAt.UTC()
		e := st.cycle.addAnchored(rp.cycleAnchor(st), s, 1)
		isLatest := idx == len(settledPayments)-1
		isInitial := len(settledPayments) <= 1
		e = rp.alignPaidSpanEnd(st, s, e, isLatest, isInitial, isUndatedImport, failedAttempts)

		addSpan(PaidSpan{
			Start:        &s,
			End:          e,
			Source:       "settled_payment_cycle",
			EvidenceAt:   s,
			PaymentID:    &pid,
			InvoiceID:    cloneUUIDPtr(p.InvoiceID),
			KeepCanceled: p.KeepCanceled,
			FromPayment:  true,
		})
	}
}

func addCommonFactSpans(facts []Fact, addSpan func(PaidSpan)) {
	for _, f := range facts {
		switch f.Type {
		case FactPlanChanged:
			if p := f.PlanChange; p != nil && p.PeriodEnd != nil && !p.PeriodEnd.IsZero() {
				addSpan(PaidSpan{
					Start:      cloneTimePtr(p.PeriodStart),
					End:        p.PeriodEnd.UTC(),
					Source:     "plan_changed",
					EvidenceAt: f.EffectiveAt.UTC(),
				})
			}
		case FactReinstateRequested:
			if p := f.Reinstate; p != nil && p.PeriodEnd.After(p.PeriodStart) {
				s := p.PeriodStart.UTC()
				addSpan(PaidSpan{
					Start:      &s,
					End:        p.PeriodEnd.UTC(),
					Source:     "reinstate_requested",
					EvidenceAt: f.EffectiveAt.UTC(),
				})
			}
		}
	}
}

func addUnreadImportSpans(ci canonicalInput, addSpan func(PaidSpan)) {
	var latestDecl *Fact
	for i := range ci.facts {
		if ci.facts[i].Type == FactImportDeclared && ci.facts[i].ImportDecl != nil {
			latestDecl = &ci.facts[i]
		}
	}
	if latestDecl != nil {
		if latestDecl.ImportDecl.PeriodEnd != nil && !latestDecl.ImportDecl.PeriodEnd.IsZero() {
			evAt := latestDecl.EffectiveAt.UTC()
			if latestDecl.ImportDecl.CanceledAt != nil && !latestDecl.ImportDecl.CanceledAt.IsZero() && latestDecl.ImportDecl.CanceledAt.UTC().Before(evAt) {
				evAt = latestDecl.ImportDecl.CanceledAt.UTC()
			}
			addSpan(PaidSpan{
				Start:      cloneTimePtr(latestDecl.ImportDecl.PeriodStart),
				End:        latestDecl.ImportDecl.PeriodEnd.UTC(),
				Source:     "import_provisional",
				EvidenceAt: evAt,
			})
		}
		return
	}
	for _, ib := range ci.importBooks {
		if ib.PeriodEndsAt != nil && !ib.PeriodEndsAt.IsZero() {
			addSpan(PaidSpan{
				Start:      cloneTimePtr(ib.PeriodStartsAt),
				End:        ib.PeriodEndsAt.UTC(),
				Source:     "import_book_provisional",
				EvidenceAt: ib.DeclaredAt.UTC(),
			})
		}
	}
}

// addOpeningAgreementBaselineSpans preserves a non-engine opening_agreement
// period span when no settled payments/invoices, declines, or contradicting
// provider schedule observations supersede it.
func addOpeningAgreementBaselineSpans(ci canonicalInput, st stage1State, hasSettled, hasDeclines bool, addSpan func(PaidSpan)) {
	if hasSettled || hasDeclines {
		return
	}
	for _, f := range ci.facts {
		if f.Type != FactOpeningAgreement || f.Opening == nil || f.Opening.PeriodEnd == nil || f.Opening.PeriodEnd.IsZero() {
			continue
		}
		end := f.Opening.PeriodEnd.UTC()
		if st.latestObs != nil {
			if st.latestObs.EndReason == models.EndReasonChargeback {
				continue
			}
			if st.rail == models.RailStripe && st.latestObs.Status == ObsStatusPastDue {
				continue
			}
			if (st.latestObs.Status == ObsStatusCanceled || st.latestObs.Status == ObsStatusExpired) &&
				st.latestObs.NextBillingAt != nil && end.After(st.latestObs.NextBillingAt.UTC().Add(DefaultAlignmentSlack)) {
				continue
			}
		}
		if st.latestLiveObs != nil && st.latestLiveObs.NextBillingAt != nil &&
			end.After(st.latestLiveObs.NextBillingAt.UTC().Add(DefaultAlignmentSlack)) {
			continue
		}
		start := cloneTimePtr(f.Opening.PeriodStart)
		if start == nil && st.cycle.known() {
			cand := st.cycle.add(end, -1)
			if st.statedStartedAt != nil && st.statedStartedAt.After(cand) && st.statedStartedAt.Before(end) {
				cand = *st.statedStartedAt
			}
			if !ci.now.IsZero() && cand.After(ci.now) {
				cand = ci.now
			}
			if cand.Before(end) {
				start = &cand
			}
		}
		addSpan(PaidSpan{
			Start:      start,
			End:        end,
			Source:     "opening_agreement",
			EvidenceAt: f.EffectiveAt.UTC(),
		})
	}
}

func alignNMIPaidSpanEnd(
	st stage1State,
	start, end time.Time,
	isLatest, isInitial, isUndatedImport bool,
	failedAttempts []AttemptFact,
) time.Time {
	if st.collectionPolicy != models.CollectionPolicyNMISchedule {
		return end
	}
	start = start.UTC()
	end = end.UTC()
	if !isLatest {
		if isInitial && st.termsDueAt != nil && !st.termsDueAt.IsZero() {
			due := st.termsDueAt.UTC()
			if due.After(start) && due.Before(end) {
				return due
			}
		}
		return end
	}
	if hasDeclineAfter(failedAttempts, start) {
		return end
	}

	var nextPtr *time.Time
	for i := range st.activeObs {
		obs := &st.activeObs[i]
		if (obs.Status == ObsStatusActive || obs.Status == ObsStatusTrialing) && !obs.Paused &&
			obs.NextBillingAt != nil && obs.NextBillingAt.UTC().After(obs.ObservedAt.UTC()) &&
			obs.NextBillingAt.UTC().After(start) {
			if !isInitial && !isUndatedImport && obs.ObservedAt.UTC().Before(start) {
				continue
			}
			t := obs.NextBillingAt.UTC()
			nextPtr = &t
			break
		}
	}
	if nextPtr == nil {
		nextPtr = liveScheduleNextBilling(st)
	}
	if nextPtr == nil && st.termsDueAt != nil && !st.termsDueAt.IsZero() && st.termsDueAt.UTC().After(start) {
		t := st.termsDueAt.UTC()
		nextPtr = &t
	}
	if nextPtr == nil {
		return end
	}
	next := nextPtr.UTC()
	if !next.After(start) {
		return end
	}
	if st.bookAccessEnd != nil && st.bookAccessEnd.Before(st.bookCutover) &&
		!end.After(st.bookCutover) && next.After(end) {
		return end
	}

	if isInitial {
		return next
	}
	if isUndatedImport && next.After(end) {
		return next
	}

	span := end.Sub(start)
	minEnd := start.Add(span / 2)
	maxEnd := end.Add(span / 2)
	if (!next.Before(minEnd) && !next.After(maxEnd)) || next.Equal(end.Truncate(24*time.Hour)) {
		return next
	}
	return end
}

func liveScheduleNextBilling(st stage1State) *time.Time {
	if st.latestLiveObs != nil && st.latestLiveObs.NextBillingAt != nil {
		return st.latestLiveObs.NextBillingAt
	}
	if st.termsDueAt != nil {
		if st.latestObs == nil || (st.latestObs.Status != ObsStatusCanceled && st.latestObs.Status != ObsStatusExpired && st.latestObs.Status != ObsStatusAbsent && !st.latestObs.Paused) {
			return st.termsDueAt
		}
	}
	return nil
}

func computeUnpaidCycleDue(ci canonicalInput, st stage1State, rp railPolicy, res stage2Result, failedAttempts []AttemptFact) *time.Time {
	// Check latest FactCollectionResumed after latestSettledPaymentAt.
	var resumedDue *time.Time
	for i := len(ci.facts) - 1; i >= 0; i-- {
		f := ci.facts[i]
		if f.Type == FactCollectionResumed && f.CollectionResumed != nil && !f.CollectionResumed.Due.IsZero() {
			due := f.CollectionResumed.Due.UTC()
			if res.latestSettledPaymentAt.IsZero() || res.latestSettledPaymentAt.Before(due) {
				resumedDue = &due
			}
			break
		}
	}

	if res.paidThrough != nil {
		paid := *res.paidThrough
		if resumedDue != nil && !resumedDue.Before(paid) {
			return resumedDue
		}
		if !paid.After(ci.now) {
			return &paid
		}
		// Check for explicit skip/miss or an early aligned decline inside AlignmentSlack.
		for _, f := range ci.facts {
			switch f.Type {
			case FactRenewalSkipped:
				if f.RenewalSkipped != nil && f.RenewalSkipped.PeriodStart.UTC().Equal(paid) {
					return &paid
				}
			case FactRenewalMissed:
				if f.RenewalMissed != nil && f.RenewalMissed.PeriodStart.UTC().Equal(paid) {
					return &paid
				}
			}
		}
		slack := AlignmentSlack(res.periodStart, res.paidThrough)
		cutoff := paid.Add(-slack)
		for _, a := range failedAttempts {
			at := a.AttemptedAt.UTC()
			if !res.latestSettledPaymentAt.IsZero() && !at.After(res.latestSettledPaymentAt) {
				continue
			}
			if !at.Before(cutoff) || (a.PeriodStartsAt != nil && withinOneDay(*a.PeriodStartsAt, paid)) {
				return &paid
			}
		}
		return nil
	}

	// Never paid (PaidThrough == nil).
	if resumedDue != nil {
		return resumedDue
	}
	if len(failedAttempts) > 0 {
		// Earliest failed attempt after latestSettledPaymentAt anchors the unpaid due.
		for _, a := range failedAttempts {
			if !res.latestSettledPaymentAt.IsZero() && !a.AttemptedAt.UTC().After(res.latestSettledPaymentAt) {
				continue
			}
			if a.PeriodStartsAt != nil && !a.PeriodStartsAt.IsZero() {
				d := a.PeriodStartsAt.UTC()
				return &d
			}
			if st.latestLiveObs != nil && st.latestLiveObs.StartedAt != nil && !st.latestLiveObs.StartedAt.UTC().After(ci.now) {
				d := st.latestLiveObs.StartedAt.UTC()
				return &d
			}
			if st.latestLiveObs != nil && st.latestLiveObs.NextBillingAt != nil && st.cycle.known() {
				cs := st.cycle.add(st.latestLiveObs.NextBillingAt.UTC(), -1)
				if !cs.After(ci.now) {
					return &cs
				}
			}
			d := a.AttemptedAt.UTC()
			return &d
		}
	}
	return rp.fallbackUnpaidCycleDue(ci, st)
}

func hasDeclineAfter(failedAttempts []AttemptFact, t time.Time) bool {
	for _, a := range failedAttempts {
		if a.AttemptedAt.UTC().After(t.UTC()) {
			return true
		}
	}
	return false
}

func hasFactType(facts []Fact, ft FactType) bool {
	for _, f := range facts {
		if f.Type == ft {
			return true
		}
	}
	return false
}

func comparePaidSpan(a, b PaidSpan) int {
	if c := compareTime(a.End, b.End); c != 0 {
		return c
	}
	// Prefer spans with a known Start over nil Start when Ends match.
	if (a.Start != nil) != (b.Start != nil) {
		if a.Start != nil {
			return 1
		}
		return -1
	}
	if a.Start != nil && b.Start != nil {
		if c := compareTime(*a.Start, *b.Start); c != 0 {
			return c
		}
	}
	if c := compareTime(a.EvidenceAt, b.EvidenceAt); c != 0 {
		return c
	}
	if a.Source != b.Source {
		if a.Source < b.Source {
			return -1
		}
		return 1
	}
	return 0
}

func latestValidSpan(spans []PaidSpan) (int, *PaidSpan) {
	if len(spans) == 0 {
		return -1, nil
	}
	bestIdx := -1
	for i := range spans {
		sp := spans[i]
		if sp.End.IsZero() {
			continue
		}
		if sp.Start != nil && !sp.Start.Before(sp.End) {
			continue
		}
		if bestIdx == -1 || comparePaidSpan(sp, spans[bestIdx]) > 0 {
			bestIdx = i
		}
	}
	if bestIdx == -1 {
		return -1, nil
	}
	cp := spans[bestIdx]
	return bestIdx, &cp
}

func withinOneDay(a, b time.Time) bool {
	diff := a.UTC().Truncate(24 * time.Hour).Sub(b.UTC().Truncate(24 * time.Hour))
	return diff >= -24*time.Hour && diff <= 24*time.Hour
}

func cloneTimePtr(t *time.Time) *time.Time {
	if t == nil {
		return nil
	}
	u := t.UTC()
	return &u
}

func cloneIntPtr(v *int) *int {
	if v == nil {
		return nil
	}
	cp := *v
	return &cp
}

func cloneUUIDPtr(id *uuid.UUID) *uuid.UUID {
	if id == nil {
		return nil
	}
	cp := *id
	return &cp
}

func cloneEndReasonPtr(r *models.EndReason) *models.EndReason {
	if r == nil {
		return nil
	}
	cp := *r
	return &cp
}
