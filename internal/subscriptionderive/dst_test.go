package subscriptionderive

import (
	"encoding/binary"
	"encoding/json"
	"fmt"
	"math/rand/v2"
	"os"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/decline"
	"github.com/open-rails/openrails/internal/modules/collection"
)

const (
	dstDefaultSubSeeds = 250
	dstDefaultSubSteps = 80
)

type dstSubConfig struct {
	seeds []uint64
	steps int
}

func loadDSTSubConfig(t *testing.T) dstSubConfig {
	t.Helper()
	steps := dstDefaultSubSteps
	if raw := strings.TrimSpace(os.Getenv("OPENRAILS_DST_STEPS")); raw != "" {
		v, err := strconv.Atoi(raw)
		if err != nil || v <= 0 {
			t.Fatalf("invalid OPENRAILS_DST_STEPS=%q: %v", raw, err)
		}
		steps = v
	}
	if raw := strings.TrimSpace(os.Getenv("OPENRAILS_DST_SEED")); raw != "" {
		seed, err := strconv.ParseUint(raw, 0, 64)
		if err != nil {
			t.Fatalf("invalid OPENRAILS_DST_SEED=%q: %v", raw, err)
		}
		return dstSubConfig{seeds: []uint64{seed}, steps: steps}
	}
	count := dstDefaultSubSeeds
	if raw := strings.TrimSpace(os.Getenv("OPENRAILS_DST_SEEDS")); raw != "" {
		v, err := strconv.Atoi(raw)
		if err != nil || v <= 0 {
			t.Fatalf("invalid OPENRAILS_DST_SEEDS=%q: %v", raw, err)
		}
		count = v
	}
	seeds := make([]uint64, count)
	for i := range count {
		seeds[i] = uint64(i + 1)
	}
	return dstSubConfig{seeds: seeds, steps: steps}
}

type dstSubWorld struct {
	seed    uint64
	rng     *rand.Rand
	clock   time.Time
	in      Input
	catalog []PriceCadence
	history []string
	seq     int
	maxStep int

	// Tracks price-less imported subs initialized with ProviderAccessDefaultSnapshot=true
	// that never received an explicit false override or price assignment.
	pricelessDefaultMustStayTrue bool
	// Ensures Invariant 4 probes immediately the first time a sub is provider-confirmed active.
	probedImportKillOnce bool
}

func (w *dstSubWorld) seqSteps() int { return w.maxStep }

func newDSTSubWorld(seed uint64, maxStep int) *dstSubWorld {
	rng := rand.New(rand.NewPCG(seed, seed^0x9e3779b97f4a7c15))
	baseTime := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC).
		Add(time.Duration(rng.IntN(180*24)) * time.Hour)

	w := &dstSubWorld{
		seed:    seed,
		rng:     rng,
		clock:   baseTime,
		maxStep: maxStep,
	}

	// Build a 3-price catalog with distinct cadences (weekly, 30-day, calendar month).
	p1 := w.nextUUID()
	prod1 := w.nextUUID()
	p2 := w.nextUUID()
	prod2 := w.nextUUID()
	p3 := w.nextUUID()
	prod3 := w.nextUUID()
	hrs720 := 720
	w.catalog = []PriceCadence{
		{PriceID: p1, ProductID: prod1, CycleHours: 7 * 24, ProviderAccessDefault: true},
		{PriceID: p2, ProductID: prod2, CycleHours: 30 * 24, AccessDurationHours: &hrs720},
		{PriceID: p3, ProductID: prod3, CycleMonths: 1, ProviderAccessDefault: true},
	}
	cadenceMap := make(map[uuid.UUID]PriceCadence, len(w.catalog))
	for _, pc := range w.catalog {
		cadenceMap[pc.PriceID] = pc
	}

	// Stratify across all collection policies and rails.
	type policyRail struct {
		policy models.CollectionPolicy
		rail   models.Rail
	}
	profiles := []policyRail{
		{models.CollectionPolicyEngine, models.RailNMI},
		{models.CollectionPolicyEngine, models.RailStripe},
		{models.CollectionPolicyNMISchedule, models.RailNMI},
		{models.CollectionPolicyProvider, models.RailCCBill},
		{models.CollectionPolicyProvider, models.RailStripe},
	}
	pr := profiles[int(seed%uint64(len(profiles)))]

	railSubID := ""
	if pr.policy != models.CollectionPolicyEngine {
		railSubID = fmt.Sprintf("%s_sub_%d", pr.rail, seed)
	}

	activePrice := w.catalog[rng.IntN(len(w.catalog))]
	isImport := pr.policy != models.CollectionPolicyEngine && rng.IntN(2) == 0
	isPricelessImport := isImport && rng.IntN(2) == 0

	initCadence := activePrice
	if isPricelessImport {
		wantDefault := rng.IntN(2) == 0
		initCadence = PriceCadence{
			PriceID:               uuid.Nil,
			ProductID:             activePrice.ProductID,
			CycleHours:            activePrice.CycleHours,
			CycleMonths:           activePrice.CycleMonths,
			ProviderAccessDefault: wantDefault,
		}
		if !wantDefault && rng.IntN(2) == 0 {
			h := 720
			initCadence.AccessDurationHours = &h
		}
		w.pricelessDefaultMustStayTrue = wantDefault
	}

	w.in = Input{
		SubscriptionID:     w.nextUUID(),
		MerchantID:         w.nextUUID(),
		CustomerID:         w.nextUUID(),
		PspID:              w.nextUUID(),
		Rail:               pr.rail,
		CollectionPolicy:   pr.policy,
		RailSubscriptionID: railSubID,
		CreatedAt:          baseTime,
		Now:                baseTime,
		Policy:             collection.DefaultPolicy,
		PriceCadence:       initCadence,
		PriceCadences:      cadenceMap,
	}

	// Step 0: initialize either with FactOpeningAgreement or FactImportDeclared.
	if isImport {
		w.initLegacyImport(pr.policy, pr.rail, railSubID, initCadence, isPricelessImport)
	} else {
		w.initOpeningAgreement(pr.policy, pr.rail, railSubID, initCadence)
	}

	return w
}

func (w *dstSubWorld) nextUUID() uuid.UUID {
	var u uuid.UUID
	binary.BigEndian.PutUint64(u[0:8], w.rng.Uint64())
	binary.BigEndian.PutUint64(u[8:16], w.rng.Uint64())
	u[6] = (u[6] & 0x0f) | 0x40
	u[8] = (u[8] & 0x3f) | 0x80
	return u
}

func (w *dstSubWorld) logStep(step int, msg string) {
	w.history = append(w.history, fmt.Sprintf("step=%02d now=%s %s", step, w.clock.UTC().Format(time.RFC3339), msg))
}

func (w *dstSubWorld) initOpeningAgreement(policy models.CollectionPolicy, rail models.Rail, railSubID string, pc PriceCadence) {
	var qty *int
	if w.rng.IntN(3) != 0 {
		q := 1 + w.rng.IntN(10)
		qty = &q
	}
	var pmID *uuid.UUID
	awaitingMethod := false
	if policy == models.CollectionPolicyEngine && w.rng.IntN(5) == 0 {
		awaitingMethod = true
	} else {
		id := w.nextUUID()
		pmID = &id
	}
	var anchor *time.Time
	if policy == models.CollectionPolicyEngine && pc.CycleMonths > 0 && w.rng.IntN(2) == 0 {
		t := w.clock
		anchor = &t
	}
	pStart := w.clock
	pEnd := w.advanceCycle(pStart, pc)
	var periodStartPtr, periodEndPtr *time.Time
	if policy == models.CollectionPolicyEngine || w.rng.IntN(2) == 0 {
		periodStartPtr = &pStart
		periodEndPtr = &pEnd
	}
	w.in.Facts = append(w.in.Facts, Fact{
		ID:          w.nextUUID(),
		Type:        FactOpeningAgreement,
		EffectiveAt: w.clock,
		ObservedAt:  w.clock,
		Source:      "checkout",
		Opening: &OpeningAgreementPayload{
			CollectionPolicy:              policy,
			Rail:                          rail,
			RailSubscriptionID:            railSubID,
			PriceID:                       pc.PriceID,
			ProductID:                     pc.ProductID,
			Quantity:                      qty,
			PeriodStart:                   periodStartPtr,
			PeriodEnd:                     periodEndPtr,
			CalendarAnchorAt:              anchor,
			AccessDurationHoursSnapshot:   cloneIntPtr(pc.AccessDurationHours),
			ProviderAccessDefaultSnapshot: pc.ProviderAccessDefault,
			PaymentMethodID:               pmID,
			AwaitingMethod:                awaitingMethod,
		},
	})
	if w.rng.IntN(3) != 0 {
		w.addPaidCycle(w.clock, pEnd, "initial")
	}
	w.logStep(0, fmt.Sprintf("init opening policy=%s rail=%s awaiting=%t", policy, rail, awaitingMethod))
}

func (w *dstSubWorld) initLegacyImport(policy models.CollectionPolicy, rail models.Rail, railSubID string, pc PriceCadence, priceless bool) {
	start := w.clock.Add(-time.Duration(1+w.rng.IntN(90)) * 24 * time.Hour)
	// Random past or future period end relative to start (always valid: end > start).
	var pStart, pEnd *time.Time
	if w.rng.IntN(4) != 0 {
		ps := start
		pe := start.Add(time.Duration(7+w.rng.IntN(120)) * 24 * time.Hour)
		pStart = &ps
		pEnd = &pe
	}

	status := models.StatusActive
	var cape bool
	var canceledAt, endedAt *time.Time
	var endReason *models.EndReason
	switch w.rng.IntN(4) {
	case 0, 1:
		status = models.StatusActive
	case 2:
		status = models.StatusActive
		cape = true
		c := start.Add(time.Duration(1+w.rng.IntN(10)) * 24 * time.Hour)
		if c.After(w.clock) {
			c = w.clock
		}
		canceledAt = &c
		r := models.EndReasonUser
		endReason = &r
		if pEnd == nil {
			pe := w.clock.Add(15 * 24 * time.Hour)
			pEnd = &pe
		}
	case 3:
		status = models.StatusEnded
		e := start.Add(time.Duration(1+w.rng.IntN(30)) * 24 * time.Hour)
		if e.After(w.clock) {
			e = w.clock
		}
		if w.rng.IntN(3) != 0 {
			endedAt = &e
		}
		if w.rng.IntN(2) == 0 {
			canceledAt = &e
		}
		reasons := []models.EndReason{models.EndReasonUser, models.EndReasonUnknown, models.EndReasonDunningExhausted}
		r := reasons[w.rng.IntN(len(reasons))]
		endReason = &r
	}

	var defaultPtr *bool
	var durPtr *int
	// Half of priceless imports omit snapshot fields in FactImportDeclared to
	// exercise snapshot preservation from PriceCadence.
	if !priceless || w.rng.IntN(2) == 0 {
		if w.rng.IntN(2) == 0 {
			v := pc.ProviderAccessDefault
			defaultPtr = &v
		}
		if !pc.ProviderAccessDefault {
			durPtr = cloneIntPtr(pc.AccessDurationHours)
		}
	}

	w.in.Facts = append(w.in.Facts, Fact{
		ID:          w.nextUUID(),
		Type:        FactImportDeclared,
		EffectiveAt: w.clock,
		ObservedAt:  w.clock,
		Source:      "import",
		ImportDecl: &ImportDeclaredPayload{
			CollectionPolicy:              policy,
			Rail:                          rail,
			RailSubscriptionID:            railSubID,
			PriceID:                       pc.PriceID,
			ProductID:                     pc.ProductID,
			AccessDurationHoursSnapshot:   durPtr,
			ProviderAccessDefaultSnapshot: defaultPtr,
			Status:                        status,
			StartedAt:                     &start,
			PeriodStart:                   pStart,
			PeriodEnd:                     pEnd,
			CanceledAt:                    canceledAt,
			EndedAt:                       endedAt,
			EndReason:                     endReason,
			CancelAtPeriodEnd:             cape,
		},
	})
	if w.rng.IntN(2) == 0 {
		firstActive := w.clock
		var firstActivePtr *time.Time
		if status == models.StatusActive {
			firstActivePtr = &firstActive
		}
		w.in.ImportBooks = append(w.in.ImportBooks, ImportBookFact{
			ID:                w.nextUUID(),
			DeclaredAt:        w.clock,
			FirstActiveAsOf:   firstActivePtr,
			BookAccessEnd:     cloneTimePtr(pEnd),
			Status:            status,
			StartedAt:         &start,
			PeriodStartsAt:    cloneTimePtr(pStart),
			PeriodEndsAt:      cloneTimePtr(pEnd),
			CanceledAt:        cloneTimePtr(canceledAt),
			EndedAt:           cloneTimePtr(endedAt),
			EndReason:         cloneEndReasonPtr(endReason),
			CancelAtPeriodEnd: cape,
		})
	}
	w.logStep(0, fmt.Sprintf("init import policy=%s rail=%s priceless=%t defaultSnap=%t status=%s cape=%t",
		policy, rail, priceless, pc.ProviderAccessDefault, status, cape))
}

func (w *dstSubWorld) advanceCycle(from time.Time, pc PriceCadence) time.Time {
	if pc.CycleMonths > 0 {
		return from.UTC().AddDate(0, pc.CycleMonths, 0)
	}
	if pc.CycleHours > 0 {
		return from.UTC().Add(time.Duration(pc.CycleHours) * time.Hour)
	}
	return from.UTC().Add(30 * 24 * time.Hour)
}

func (w *dstSubWorld) currentCadence() PriceCadence {
	if pc, ok := w.in.PriceCadences[w.in.PriceCadence.PriceID]; ok {
		return pc
	}
	if w.in.PriceCadence.CycleHours > 0 || w.in.PriceCadence.CycleMonths > 0 {
		return w.in.PriceCadence
	}
	return w.catalog[0]
}

func (w *dstSubWorld) addPaidCycle(at, end time.Time, billKind string) {
	invID := w.nextUUID()
	payID := w.nextUUID()
	w.seq++
	pc := w.currentCadence()
	if !end.After(at) {
		end = w.advanceCycle(at, pc)
	}
	keepCanceled := w.in.CollectionPolicy == models.CollectionPolicyEngine && w.rng.IntN(6) == 0
	reversed := w.rng.IntN(12) == 0
	var prepaid int64
	amount := int64(1999)
	if w.rng.IntN(8) == 0 {
		prepaid = amount
		amount = 0
	}
	if w.rng.IntN(3) != 0 {
		w.in.Invoices = append(w.in.Invoices, InvoiceFact{
			ID:                 invID,
			EffectiveAt:        at,
			Status:             "paid",
			Origin:             "subscription",
			BillKind:           billKind,
			PeriodStartsAt:     tPtr(at),
			PeriodEndsAt:       tPtr(end),
			DueAt:              tPtr(at),
			PaidAt:             tPtr(at),
			AmountCents:        amount,
			PrepaidCreditCents: prepaid,
			Currency:           "USD",
			Reversed:           reversed,
			KeepCanceled:       keepCanceled,
			PriceID:            pc.PriceID,
			ProductID:          pc.ProductID,
		})
	}
	if amount > 0 || w.rng.IntN(2) == 0 {
		var invRef *uuid.UUID
		if len(w.in.Invoices) > 0 && w.in.Invoices[len(w.in.Invoices)-1].ID == invID {
			invRef = &invID
		}
		var ps, pe *time.Time
		if w.rng.IntN(2) == 0 {
			ps = tPtr(at)
			pe = tPtr(end)
		}
		w.in.Payments = append(w.in.Payments, PaymentFact{
			ID:             payID,
			TransactionID:  fmt.Sprintf("tx_%d_%d", w.seed, w.seq),
			InvoiceID:      invRef,
			OccurredAt:     at,
			AmountCents:    max(amount, int64(100)),
			Currency:       "USD",
			Succeeded:      true,
			Reversed:       reversed,
			PeriodStartsAt: ps,
			PeriodEndsAt:   pe,
			KeepCanceled:   keepCanceled,
			Source:         "provider",
		})
	}
}

func (w *dstSubWorld) step(stepIdx int, prev DerivedSubscription) {
	roll := w.rng.IntN(100)
	switch {
	case roll < 18:
		// Advance clock: minutes, hours, days, or multi-month jump.
		var delta time.Duration
		switch w.rng.IntN(4) {
		case 0:
			delta = time.Duration(1+w.rng.IntN(59)) * time.Minute
		case 1:
			delta = time.Duration(1+w.rng.IntN(72)) * time.Hour
		case 2:
			delta = time.Duration(1+w.rng.IntN(25)) * 24 * time.Hour
		case 3:
			delta = time.Duration(30+w.rng.IntN(75)) * 24 * time.Hour
		}
		w.clock = w.clock.Add(delta)
		w.in.Now = w.clock
		w.logStep(stepIdx, fmt.Sprintf("clock +%s", delta))

	case roll < 32:
		// Paid cycle receipt (renewal or out-of-order delayed receipt).
		at := w.clock
		if w.rng.IntN(5) == 0 {
			at = w.clock.Add(-time.Duration(1+w.rng.IntN(72)) * time.Hour)
		}
		pc := w.currentCadence()
		end := w.advanceCycle(at, pc)
		w.addPaidCycle(at, end, "renewal")
		w.logStep(stepIdx, fmt.Sprintf("paid_cycle at=%s end=%s", at.Format(time.RFC3339), end.Format(time.RFC3339)))

	case roll < 46:
		// Declined cycle attempt (single or multi-cycle lead decline).
		at := w.clock
		if prev.CurrentPeriodEndsAt != nil && w.rng.IntN(3) == 0 {
			at = prev.CurrentPeriodEndsAt.Add(time.Duration(1+w.rng.IntN(24)) * time.Hour)
			if at.After(w.clock) {
				at = w.clock
			}
		}
		codes := []string{"200", "202", "225", "251", "300", "400"}
		code := codes[w.rng.IntN(len(codes))]
		var actOverride decline.Action
		switch w.rng.IntN(4) {
		case 0:
			actOverride = ""
		case 1:
			actOverride = decline.Retry
		case 2:
			actOverride = decline.FixPaymentMethod
		case 3:
			actOverride = decline.NonRecoverable
		}
		var ps, pe *time.Time
		if prev.CurrentPeriodEndsAt != nil && w.rng.IntN(2) == 0 {
			s := *prev.CurrentPeriodEndsAt
			e := w.advanceCycle(s, w.currentCadence())
			ps = &s
			pe = &e
		}
		w.seq++
		w.in.Attempts = append(w.in.Attempts, AttemptFact{
			ID:               w.nextUUID(),
			AttemptedAt:      at,
			Kind:             "charge",
			Outcome:          "declined",
			Rail:             string(w.in.Rail),
			TransactionID:    fmt.Sprintf("dec_%d_%d", w.seed, w.seq),
			FailureCode:      code,
			ActionOverride:   actOverride,
			ProviderSchedule: w.in.CollectionPolicy != models.CollectionPolicyEngine && w.rng.IntN(2) == 0,
			Unrecorded:       w.rng.IntN(10) == 0,
			PeriodStartsAt:   ps,
			PeriodEndsAt:     pe,
		})
		w.logStep(stepIdx, fmt.Sprintf("decline code=%s action=%s at=%s", code, actOverride, at.Format(time.RFC3339)))

	case roll < 62:
		// Provider schedule observation (active, paused, canceled, expired, absent, past_due, rolled-forward next_billing_at).
		if w.in.CollectionPolicy == models.CollectionPolicyEngine {
			// Engine subs instead do a renewal reanchor or clock step.
			if w.rng.IntN(2) == 0 && prev.Status.Live() {
				reanchorAt := w.clock.Add(time.Duration(7+w.rng.IntN(30)) * 24 * time.Hour)
				w.in.Facts = append(w.in.Facts, Fact{
					ID:          w.nextUUID(),
					Type:        FactRenewalReanchored,
					EffectiveAt: w.clock,
					ObservedAt:  w.clock,
					Source:      "admin",
					RenewalReanchored: &RenewalReanchoredPayload{
						At:             reanchorAt,
						CalendarAnchor: w.rng.IntN(2) == 0,
					},
				})
				w.logStep(stepIdx, fmt.Sprintf("renewal_reanchored at=%s", reanchorAt.Format(time.RFC3339)))
			} else {
				w.clock = w.clock.Add(24 * time.Hour)
				w.in.Now = w.clock
				w.logStep(stepIdx, "clock +24h")
			}
			return
		}
		statuses := []ObservationStatus{
			ObsStatusActive, ObsStatusActive, ObsStatusActive,
			ObsStatusTrialing, ObsStatusPastDue,
			ObsStatusCanceled, ObsStatusExpired, ObsStatusAbsent,
		}
		st := statuses[w.rng.IntN(len(statuses))]
		obsAt := w.clock
		if w.rng.IntN(4) == 0 {
			// Stale / out-of-order observation.
			obsAt = w.clock.Add(-time.Duration(1+w.rng.IntN(96)) * time.Hour)
		}
		paused := st == ObsStatusActive && w.in.Rail == models.RailNMI && w.rng.IntN(4) == 0
		sources := []string{"probe", "roster", "webhook", "nmi_query", "history"}
		src := sources[w.rng.IntN(len(sources))]
		var nextBill *time.Time
		if st == ObsStatusActive || st == ObsStatusTrialing || (st == ObsStatusCanceled && w.rng.IntN(2) == 0) {
			// Sometimes rolled forward by 1-2 cycles even on declines.
			days := 7 + w.rng.IntN(60)
			nb := obsAt.Add(time.Duration(days) * 24 * time.Hour)
			nextBill = &nb
		}
		var periodStart *time.Time
		if nextBill != nil && w.rng.IntN(2) == 0 {
			ps := nextBill.Add(-30 * 24 * time.Hour)
			periodStart = &ps
		}
		var canceledAt *time.Time
		var endReason models.EndReason
		if st == ObsStatusCanceled || st == ObsStatusExpired {
			c := obsAt
			if w.rng.IntN(2) == 0 {
				c = obsAt.Add(-time.Duration(w.rng.IntN(48)) * time.Hour)
			}
			canceledAt = &c
			if w.rng.IntN(3) == 0 {
				endReason = models.EndReasonUser
			}
		}
		hasTxnCov := w.rng.IntN(2) == 0
		var txnSince *time.Time
		if hasTxnCov && w.rng.IntN(2) == 0 {
			s := obsAt.Add(-45 * 24 * time.Hour)
			txnSince = &s
		}
		w.in.Observations = append(w.in.Observations, ObservationFact{
			ID:                     w.nextUUID(),
			ObservedAt:             obsAt,
			Status:                 st,
			Paused:                 paused,
			NextBillingAt:          nextBill,
			PeriodStartsAt:         periodStart,
			CanceledAt:             canceledAt,
			EndReason:              endReason,
			KeepsPaidTime:          w.in.Rail == models.RailCCBill && w.rng.IntN(2) == 0,
			IntervalDays:           30,
			Source:                 src,
			ExhaustiveRoster:       st == ObsStatusAbsent && src == "roster",
			HasTransactionCoverage: hasTxnCov,
			TransactionWindowSince: txnSince,
			RailSubscriptionID:     w.in.RailSubscriptionID,
		})
		if src == "probe" || src == "roster" {
			w.in.Facts = append(w.in.Facts, Fact{
				ID:          w.nextUUID(),
				Type:        FactProviderReadSettled,
				EffectiveAt: obsAt,
				ObservedAt:  w.clock,
				Source:      "provider",
				ProviderRead: &ProviderReadPayload{
					ReadAt:                 obsAt,
					HasTransactionCoverage: hasTxnCov,
					TransactionWindowSince: txnSince,
				},
			})
		}
		w.logStep(stepIdx, fmt.Sprintf("obs status=%s paused=%t src=%s at=%s", st, paused, src, obsAt.Format(time.RFC3339)))

	case roll < 74:
		// Cancel (CAPE or immediate), uncancel/resume, reinstate, or dispute.
		switch w.rng.IntN(5) {
		case 0:
			// Cancel at period end.
			reasons := []models.EndReason{models.EndReasonUser, models.EndReasonMerchant}
			r := reasons[w.rng.IntN(len(reasons))]
			w.in.Facts = append(w.in.Facts, Fact{
				ID:          w.nextUUID(),
				Type:        FactCancelRequested,
				EffectiveAt: w.clock,
				ObservedAt:  w.clock,
				Source:      "api",
				Cancel: &CancelRequestPayload{
					Reason:    r,
					Immediate: false,
				},
			})
			w.logStep(stepIdx, fmt.Sprintf("cancel_cape reason=%s", r))
		case 1:
			// Immediate cancel.
			reasons := []models.EndReason{models.EndReasonUser, models.EndReasonMerchant, models.EndReasonRefund}
			r := reasons[w.rng.IntN(len(reasons))]
			w.in.Facts = append(w.in.Facts, Fact{
				ID:          w.nextUUID(),
				Type:        FactCancelRequested,
				EffectiveAt: w.clock,
				ObservedAt:  w.clock,
				Source:      "api",
				Cancel: &CancelRequestPayload{
					Reason:    r,
					Immediate: true,
				},
			})
			w.logStep(stepIdx, fmt.Sprintf("cancel_immediate reason=%s", r))
		case 2:
			// Uncancel / resume.
			w.in.Facts = append(w.in.Facts, Fact{
				ID:          w.nextUUID(),
				Type:        FactResumeRequested,
				EffectiveAt: w.clock,
				ObservedAt:  w.clock,
				Source:      "api",
			})
			w.logStep(stepIdx, "resume_requested")
		case 3:
			// Reinstate with fresh valid period.
			ps := w.clock
			pe := w.advanceCycle(ps, w.currentCadence())
			w.in.Facts = append(w.in.Facts, Fact{
				ID:          w.nextUUID(),
				Type:        FactReinstateRequested,
				EffectiveAt: w.clock,
				ObservedAt:  w.clock,
				Source:      "admin",
				Reinstate: &ReinstatePayload{
					PeriodStart: ps,
					PeriodEnd:   pe,
				},
			})
			w.logStep(stepIdx, fmt.Sprintf("reinstate end=%s", pe.Format(time.RFC3339)))
		case 4:
			// Dispute / chargeback or notice disputed.
			if w.rng.IntN(2) == 0 {
				statuses := []string{"opened", "lost", "chargeback"}
				st := statuses[w.rng.IntN(len(statuses))]
				var payRef *uuid.UUID
				if len(w.in.Payments) > 0 {
					id := w.in.Payments[len(w.in.Payments)-1].ID
					payRef = &id
				}
				w.in.Disputes = append(w.in.Disputes, DisputeFact{
					ID:         w.nextUUID(),
					PaymentID:  payRef,
					OccurredAt: w.clock,
					Status:     st,
				})
				w.logStep(stepIdx, fmt.Sprintf("dispute status=%s", st))
			} else {
				w.in.Facts = append(w.in.Facts, Fact{
					ID:          w.nextUUID(),
					Type:        FactNoticeDisputed,
					EffectiveAt: w.clock,
					ObservedAt:  w.clock,
					Source:      "webhook",
					NoticeDisputed: &NoticeDisputedPayload{
						EndReason: models.EndReasonUser,
						Reason:    "disputed_cancel",
					},
				})
				w.logStep(stepIdx, "notice_disputed")
			}
		}

	case roll < 83:
		// Card update, card advice, pass-over, skip/resume dunning controls.
		switch w.rng.IntN(5) {
		case 0:
			pmID := w.nextUUID()
			w.in.Facts = append(w.in.Facts, Fact{
				ID:          w.nextUUID(),
				Type:        FactPaymentMethodUpdated,
				EffectiveAt: w.clock,
				ObservedAt:  w.clock,
				Source:      "api",
				PaymentMethod: &PaymentMethodPayload{
					PaymentMethodID: &pmID,
					Replaced:        true,
				},
			})
			w.logStep(stepIdx, "pm_replaced")
		case 1:
			w.in.Facts = append(w.in.Facts, Fact{
				ID:          w.nextUUID(),
				Type:        FactCardAdviceObserved,
				EffectiveAt: w.clock,
				ObservedAt:  w.clock,
				Source:      "updater",
				CardAdvice: &CardAdvicePayload{
					Reason: billing.DeclineExpiredCard,
				},
			})
			w.logStep(stepIdx, "card_advice expired_card")
		case 2:
			if w.in.CollectionPolicy == models.CollectionPolicyNMISchedule && prev.UnpaidCycleDue != nil {
				fromDue := *prev.UnpaidCycleDue
				nextBill := fromDue.Add(30 * 24 * time.Hour)
				w.in.Facts = append(w.in.Facts, Fact{
					ID:          w.nextUUID(),
					Type:        FactNMIPassOver,
					EffectiveAt: w.clock,
					ObservedAt:  w.clock,
					Source:      "provider",
					PassOver: &NMIPassOverPayload{
						FromDue:       fromDue,
						NextBillingAt: nextBill,
					},
				})
				w.logStep(stepIdx, "nmi_pass_over")
			} else {
				w.in.Facts = append(w.in.Facts, Fact{
					ID:          w.nextUUID(),
					Type:        FactRecurringAgreementRestored,
					EffectiveAt: w.clock,
					ObservedAt:  w.clock,
					Source:      "api",
				})
				w.logStep(stepIdx, "recurring_agreement_restored")
			}
		case 3:
			if prev.UnpaidCycleDue != nil {
				due := *prev.UnpaidCycleDue
				w.in.Facts = append(w.in.Facts, Fact{
					ID:          w.nextUUID(),
					Type:        FactCollectionResumed,
					EffectiveAt: w.clock,
					ObservedAt:  w.clock,
					Source:      "system",
					CollectionResumed: &CollectionResumedPayload{
						PeriodStart: due,
						Due:         due,
						ResumedAt:   tPtr(w.clock),
					},
				})
				w.logStep(stepIdx, "collection_resumed")
			} else {
				w.in.Facts = append(w.in.Facts, Fact{
					ID:          w.nextUUID(),
					Type:        FactPaymentMethodUpdated,
					EffectiveAt: w.clock,
					ObservedAt:  w.clock,
					Source:      "api",
					PaymentMethod: &PaymentMethodPayload{
						Clear: true,
					},
				})
				w.logStep(stepIdx, "pm_cleared")
			}
		case 4:
			if prev.UnpaidCycleDue != nil {
				due := *prev.UnpaidCycleDue
				w.in.Facts = append(w.in.Facts, Fact{
					ID:          w.nextUUID(),
					Type:        FactRenewalSkipped,
					EffectiveAt: w.clock,
					ObservedAt:  w.clock,
					Source:      "system",
					RenewalSkipped: &RenewalSkippedPayload{
						PeriodStart: due,
					},
				})
				w.logStep(stepIdx, "renewal_skipped")
			} else {
				w.in.Facts = append(w.in.Facts, Fact{
					ID:          w.nextUUID(),
					Type:        FactTerminalHoldRecorded,
					EffectiveAt: w.clock,
					ObservedAt:  w.clock,
					Source:      "system",
					Hold: &TerminalHoldPayload{
						Reason:    "manual_review",
						Certainty: collection.CertaintyDunningExhausted,
					},
				})
				w.logStep(stepIdx, "terminal_hold_recorded")
			}
		}

	case roll < 91:
		// Plan upgrade/downgrade & seat quantity changes (never mutating price-less import subs away from PriceID=nil if testing snapshot preservation).
		if w.pricelessDefaultMustStayTrue && w.rng.IntN(2) == 0 {
			// Re-import declaration without snapshot fields on a price-less sub.
			w.in.Facts = append(w.in.Facts, Fact{
				ID:          w.nextUUID(),
				Type:        FactImportDeclared,
				EffectiveAt: w.clock,
				ObservedAt:  w.clock,
				Source:      "import",
				ImportDecl: &ImportDeclaredPayload{
					CollectionPolicy:   w.in.CollectionPolicy,
					Rail:               w.in.Rail,
					RailSubscriptionID: w.in.RailSubscriptionID,
					ProductID:          w.in.PriceCadence.ProductID,
					Status:             models.StatusActive,
				},
			})
			w.logStep(stepIdx, "reimport_priceless_omitted_snapshot")
			return
		}
		target := w.catalog[w.rng.IntN(len(w.catalog))]
		qty := 1 + w.rng.IntN(20)
		switch w.rng.IntN(3) {
		case 0:
			w.pricelessDefaultMustStayTrue = false
			var pStart, pEnd *time.Time
			if w.rng.IntN(2) == 0 {
				s := w.clock
				e := w.advanceCycle(s, target)
				pStart = &s
				pEnd = &e
			}
			w.in.Facts = append(w.in.Facts, Fact{
				ID:          w.nextUUID(),
				Type:        FactPlanChanged,
				EffectiveAt: w.clock,
				ObservedAt:  w.clock,
				Source:      "api",
				PlanChange: &PlanChangePayload{
					PriceID:                       target.PriceID,
					ProductID:                     target.ProductID,
					Quantity:                      &qty,
					AccessDurationHoursSnapshot:   cloneIntPtr(target.AccessDurationHours),
					ProviderAccessDefaultSnapshot: target.ProviderAccessDefault,
					PeriodStart:                   pStart,
					PeriodEnd:                     pEnd,
				},
			})
			w.logStep(stepIdx, fmt.Sprintf("plan_changed qty=%d", qty))
		case 1:
			eff := w.clock.Add(14 * 24 * time.Hour)
			w.in.Facts = append(w.in.Facts, Fact{
				ID:          w.nextUUID(),
				Type:        FactScheduledChangeSet,
				EffectiveAt: w.clock,
				ObservedAt:  w.clock,
				Source:      "api",
				ScheduledChange: &ScheduledChangePayload{
					PriceID:                       target.PriceID,
					ProductID:                     target.ProductID,
					Quantity:                      &qty,
					EffectiveAt:                   eff,
					CreatedAt:                     w.clock,
					Source:                        billing.ScheduledChangeChange,
					AccessDurationHoursSnapshot:   cloneIntPtr(target.AccessDurationHours),
					ProviderAccessDefaultSnapshot: target.ProviderAccessDefault,
				},
			})
			w.logStep(stepIdx, fmt.Sprintf("scheduled_change_set qty=%d", qty))
		case 2:
			if prev.Pending != nil && w.rng.IntN(2) == 0 {
				w.pricelessDefaultMustStayTrue = false
				w.in.Facts = append(w.in.Facts, Fact{
					ID:          w.nextUUID(),
					Type:        FactScheduledChangeApplied,
					EffectiveAt: w.clock,
					ObservedAt:  w.clock,
					Source:      "system",
				})
				w.logStep(stepIdx, "scheduled_change_applied")
			} else {
				w.in.Facts = append(w.in.Facts, Fact{
					ID:          w.nextUUID(),
					Type:        FactScheduledChangeCanceled,
					EffectiveAt: w.clock,
					ObservedAt:  w.clock,
					Source:      "api",
				})
				w.logStep(stepIdx, "scheduled_change_canceled")
			}
		}

	default:
		// Action completion or merchant control toggle.
		if len(prev.DesiredIntents) > 0 && w.rng.IntN(2) == 0 {
			intent := prev.DesiredIntents[w.rng.IntN(len(prev.DesiredIntents))]
			statuses := []string{"pending", "in_flight", "succeeded", "failed_retryable", "discarded"}
			st := statuses[w.rng.IntN(len(statuses))]
			var compAt *time.Time
			if st == "succeeded" {
				t := w.clock
				compAt = &t
			}
			w.in.Actions = append(w.in.Actions, ActionFact{
				ID:                 w.nextUUID(),
				Kind:               intent.Kind,
				IdempotencyKey:     intent.IdempotencyKey,
				Status:             st,
				RailSubscriptionID: intent.RailSubscriptionID,
				CreatedAt:          w.clock,
				CompletedAt:        compAt,
				Pause:              intent.Pause,
			})
			w.logStep(stepIdx, fmt.Sprintf("action kind=%s status=%s", intent.Kind, st))
		} else {
			switch w.rng.IntN(5) {
			case 0:
				w.in.Controls.PSPStale = !w.in.Controls.PSPStale
				w.logStep(stepIdx, fmt.Sprintf("controls psp_stale=%t", w.in.Controls.PSPStale))
			case 1:
				if w.in.Controls.EvidenceFloor.IsZero() {
					w.in.Controls.EvidenceFloor = w.clock.Add(-48 * time.Hour)
				} else {
					w.in.Controls.EvidenceFloor = time.Time{}
				}
				w.logStep(stepIdx, fmt.Sprintf("controls evidence_floor=%s", w.in.Controls.EvidenceFloor.Format(time.RFC3339)))
			case 2:
				cur := w.clock.Add(-60 * 24 * time.Hour)
				w.in.Controls.HistoryCursor = &cur
				w.logStep(stepIdx, "controls history_cursor")
			case 3:
				if prev.CollectionPolicy == models.CollectionPolicyNMISchedule && prev.Rail == models.RailNMI && stepIdx > 25 {
					pmID := w.nextUUID()
					open := w.rng.IntN(2) == 0
					w.in.Facts = append(w.in.Facts, Fact{
						ID:          w.nextUUID(),
						Type:        FactTakeoverCompleted,
						EffectiveAt: w.clock,
						ObservedAt:  w.clock,
						Source:      "system",
						Takeover: &TakeoverPayload{
							OldRailSubscriptionID: w.in.RailSubscriptionID,
							NewCollectionPolicy:   models.CollectionPolicyEngine,
							PaymentMethodID:       &pmID,
							Open:                  open,
						},
					})
					w.logStep(stepIdx, fmt.Sprintf("takeover open=%t", open))
				} else {
					w.in.Controls.DeferredDeleteCoolingOff = time.Duration(w.rng.IntN(48)) * time.Hour
					w.logStep(stepIdx, "controls cooling_off")
				}
			case 4:
				if prev.CollectionPolicy != models.CollectionPolicyEngine {
					w.in.Facts = append(w.in.Facts, Fact{
						ID:          w.nextUUID(),
						Type:        FactProviderTermsObserved,
						EffectiveAt: w.clock,
						ObservedAt:  w.clock,
						Source:      "probe",
						Terms: &ProviderTermsPayload{
							Source:   "probe",
							PriceID:  prev.PriceID,
							Amount:   1999,
							Currency: "USD",
							Hours:    30 * 24,
							AnchorAt: w.clock,
							DueAt:    w.clock.Add(30 * 24 * time.Hour),
						},
					})
					w.logStep(stepIdx, "provider_terms_observed")
				} else {
					w.in.Controls.PSPStale = !w.in.Controls.PSPStale
					w.logStep(stepIdx, fmt.Sprintf("controls psp_stale=%t", w.in.Controls.PSPStale))
				}
			}
		}
	}
}

func (w *dstSubWorld) failf(t *testing.T, step int, format string, args ...any) {
	t.Helper()
	var b strings.Builder
	fmt.Fprintf(&b, "DST FAILURE: OPENRAILS_DST_SEED=%d policy=%s rail=%s step=%d\n",
		w.seed, w.in.CollectionPolicy, w.in.Rail, step)
	fmt.Fprintf(&b, "Invariant violation: "+format+"\n", args...)
	b.WriteString("History:\n")
	for _, h := range w.history {
		b.WriteString("  " + h + "\n")
	}
	t.Fatal(b.String())
}

func cloneInput(in Input) Input {
	cp := in
	cp.Facts = slices.Clone(in.Facts)
	cp.Observations = slices.Clone(in.Observations)
	cp.Invoices = slices.Clone(in.Invoices)
	cp.Payments = slices.Clone(in.Payments)
	cp.Attempts = slices.Clone(in.Attempts)
	cp.Disputes = slices.Clone(in.Disputes)
	cp.ImportBooks = slices.Clone(in.ImportBooks)
	cp.Actions = slices.Clone(in.Actions)
	cp.Controls.HistoryCursor = cloneTimePtr(in.Controls.HistoryCursor)
	return cp
}

func shuffleSlice[T any](rng *rand.Rand, s []T) {
	for i := len(s) - 1; i > 0; i-- {
		j := rng.IntN(i + 1)
		s[i], s[j] = s[j], s[i]
	}
}

func derivedSubFullEq(a, b DerivedSubscription) bool {
	return derivedSubEq(a, b) &&
		slices.EqualFunc(a.DesiredIntents, b.DesiredIntents, desiredIntentEq)
}

func derivedSubEq(a, b DerivedSubscription) bool {
	return a.SubscriptionID == b.SubscriptionID &&
		a.MerchantID == b.MerchantID &&
		a.CustomerID == b.CustomerID &&
		a.PspID == b.PspID &&
		a.Rail == b.Rail &&
		a.CollectionPolicy == b.CollectionPolicy &&
		a.RailSubscriptionID == b.RailSubscriptionID &&
		a.PriceID == b.PriceID &&
		a.ProductID == b.ProductID &&
		reflect.DeepEqual(a.Quantity, b.Quantity) &&
		reflect.DeepEqual(a.PaymentMethodID, b.PaymentMethodID) &&
		equalTimePtr(a.CalendarAnchorAt, b.CalendarAnchorAt) &&
		reflect.DeepEqual(a.AccessDurationHoursSnapshot, b.AccessDurationHoursSnapshot) &&
		a.ProviderAccessDefaultSnapshot == b.ProviderAccessDefaultSnapshot &&
		reflect.DeepEqual(a.Pending, b.Pending) &&
		reflect.DeepEqual(a.ProviderTerms, b.ProviderTerms) &&
		a.Status == b.Status &&
		reflect.DeepEqual(a.DunningState, b.DunningState) &&
		a.CancelAtPeriodEnd == b.CancelAtPeriodEnd &&
		equalTimePtr(a.StartedAt, b.StartedAt) &&
		equalTimePtr(a.CurrentPeriodStartsAt, b.CurrentPeriodStartsAt) &&
		equalTimePtr(a.CurrentPeriodEndsAt, b.CurrentPeriodEndsAt) &&
		equalTimePtr(a.GraceCutoffAt, b.GraceCutoffAt) &&
		equalTimePtr(a.UnpaidCycleDue, b.UnpaidCycleDue) &&
		equalTimePtr(a.CanceledAt, b.CanceledAt) &&
		equalTimePtr(a.EndedAt, b.EndedAt) &&
		reflect.DeepEqual(a.EndReason, b.EndReason) &&
		a.CancelReason == b.CancelReason &&
		equalTimePtr(a.DeletionScheduledAt, b.DeletionScheduledAt) &&
		equalTimePtr(a.ProviderReadAt, b.ProviderReadAt) &&
		equalTimePtr(a.DeletedAt, b.DeletedAt) &&
		a.UnverifiedRisk == b.UnverifiedRisk &&
		a.BookOnlyEnd == b.BookOnlyEnd &&
		a.EvidenceFloored == b.EvidenceFloored &&
		reflect.DeepEqual(a.TerminalHold, b.TerminalHold) &&
		dunningCaseEq(a.Dunning, b.Dunning) &&
		slices.EqualFunc(a.PaidSpans, b.PaidSpans, paidSpanEq) &&
		slices.Equal(a.ChargeAfterCancelIDs, b.ChargeAfterCancelIDs)
}

func paidSpanEq(a, b PaidSpan) bool {
	return equalTimePtr(a.Start, b.Start) &&
		a.End.Equal(b.End) &&
		a.Source == b.Source &&
		a.EvidenceAt.Equal(b.EvidenceAt) &&
		reflect.DeepEqual(a.PaymentID, b.PaymentID) &&
		reflect.DeepEqual(a.InvoiceID, b.InvoiceID) &&
		a.KeepCanceled == b.KeepCanceled &&
		a.FromPayment == b.FromPayment
}

func dunningCaseEq(a, b *DerivedDunningCase) bool {
	if a == nil || b == nil {
		return a == b
	}
	return a.Open == b.Open &&
		a.Due.Equal(b.Due) &&
		a.PeriodStart.Equal(b.PeriodStart) &&
		a.PeriodEnd.Equal(b.PeriodEnd) &&
		a.Method == b.Method &&
		a.Declines == b.Declines &&
		a.TransientDeclines == b.TransientDeclines &&
		equalTimePtr(a.DeclinedAt, b.DeclinedAt) &&
		equalTimePtr(a.AdvisedAt, b.AdvisedAt) &&
		equalTimePtr(a.NextAttemptAt, b.NextAttemptAt) &&
		a.Wait == b.Wait &&
		equalTimePtr(a.EndsAt, b.EndsAt) &&
		equalTimePtr(a.ResumedAt, b.ResumedAt) &&
		reflect.DeepEqual(a.State, b.State) &&
		a.TerminalOutcome == b.TerminalOutcome &&
		equalTimePtr(a.TerminalAt, b.TerminalAt) &&
		equalTimePtr(a.ConfirmedFailureAt, b.ConfirmedFailureAt) &&
		a.TerminalCertainty == b.TerminalCertainty &&
		a.IssuerDeferred == b.IssuerDeferred &&
		reflect.DeepEqual(a.TriggerAttemptID, b.TriggerAttemptID) &&
		attemptPtrEq(a.TriggerAttempt, b.TriggerAttempt) &&
		a.AdviceReason == b.AdviceReason &&
		reflect.DeepEqual(a.WakeFactID, b.WakeFactID) &&
		a.UnknownCycle == b.UnknownCycle &&
		a.RetryHandoffResolved == b.RetryHandoffResolved
}

func attemptPtrEq(a, b *AttemptFact) bool {
	if a == nil || b == nil {
		return a == b
	}
	return a.ID == b.ID &&
		reflect.DeepEqual(a.InvoiceID, b.InvoiceID) &&
		a.AttemptedAt.Equal(b.AttemptedAt) &&
		a.Kind == b.Kind &&
		a.Outcome == b.Outcome &&
		a.Rail == b.Rail &&
		a.TransactionID == b.TransactionID &&
		a.FailureCode == b.FailureCode &&
		a.FailureText == b.FailureText &&
		a.IssuerCode == b.IssuerCode &&
		a.IssuerText == b.IssuerText &&
		a.AVS == b.AVS &&
		a.CVV == b.CVV &&
		a.Advice == b.Advice &&
		a.NetworkAdvice == b.NetworkAdvice &&
		reflect.DeepEqual(a.Classified, b.Classified) &&
		a.ActionOverride == b.ActionOverride &&
		a.RetryAfter == b.RetryAfter &&
		a.AuthorizationRetryAt.Equal(b.AuthorizationRetryAt) &&
		a.CustomerAttempt == b.CustomerAttempt &&
		a.ProviderSchedule == b.ProviderSchedule &&
		a.Terminal == b.Terminal &&
		a.Unrecorded == b.Unrecorded &&
		equalTimePtr(a.PeriodStartsAt, b.PeriodStartsAt) &&
		equalTimePtr(a.PeriodEndsAt, b.PeriodEndsAt)
}

func desiredIntentEq(a, b DesiredIntent) bool {
	return a.Kind == b.Kind &&
		a.IdempotencyKey == b.IdempotencyKey &&
		equalTimePtr(a.DueAt, b.DueAt) &&
		a.Pause == b.Pause &&
		a.Reason == b.Reason &&
		a.RailSubscriptionID == b.RailSubscriptionID
}

func formatSubJSON(d DerivedSubscription) string {
	raw, err := json.Marshal(d)
	if err != nil {
		return fmt.Sprintf("<marshal error: %v>", err)
	}
	return string(raw)
}

func (w *dstSubWorld) assertInvariants(t *testing.T, step int, got DerivedSubscription) {
	t.Helper()

	// Invariant 1: Valid shadow shape & all DB CHECK invariants.
	if err := ValidateDerivedInvariants(got); err != nil {
		w.failf(t, step, "ValidateDerivedInvariants failed: %v (status=%s start=%v end=%v endedAt=%v cancelAt=%v)",
			err, got.Status, got.CurrentPeriodStartsAt, got.CurrentPeriodEndsAt, got.EndedAt, got.CanceledAt)
	}
	if got.CurrentPeriodStartsAt != nil && got.CurrentPeriodEndsAt != nil {
		if !got.CurrentPeriodStartsAt.Before(*got.CurrentPeriodEndsAt) {
			w.failf(t, step, "inverted or zero-width period: start=%s end=%s",
				got.CurrentPeriodStartsAt.UTC(), got.CurrentPeriodEndsAt.UTC())
		}
	}
	if got.Status == models.StatusEnded {
		if (got.ProviderReadAt != nil || got.CollectionPolicy == models.CollectionPolicyEngine) && got.EndedAt == nil {
			w.failf(t, step, "ended subscription missing EndedAt (policy=%s providerReadAt=%v)",
				got.CollectionPolicy, got.ProviderReadAt)
		}
	} else {
		if got.EndedAt != nil {
			w.failf(t, step, "non-ended subscription (status=%s) has non-nil EndedAt=%s",
				got.Status, got.EndedAt.UTC())
		}
	}
	if got.Quantity != nil && *got.Quantity < 1 {
		w.failf(t, step, "invalid Quantity=%d (must be >= 1)", *got.Quantity)
	}
	for i, sp := range got.PaidSpans {
		if sp.Start != nil && !sp.Start.Before(sp.End) {
			w.failf(t, step, "PaidSpans[%d] inverted: start=%s end=%s source=%s",
				i, sp.Start.UTC(), sp.End.UTC(), sp.Source)
		}
	}

	// Invariant 2: Pure replay determinism (step 0, periodic, and final step).
	if step == 0 || step%20 == 0 || step == w.seqSteps() {
		got2 := Derive(w.in)
		if !derivedSubFullEq(got, got2) {
			w.failf(t, step, "non-deterministic Derive on identical input:\nrun1=%s\nrun2=%s",
				formatSubJSON(got), formatSubJSON(got2))
		}
	}

	// Periodic order-independence & ObservedAt-independence check.
	if step%25 == 0 || step == w.seqSteps() {
		perm := cloneInput(w.in)
		shuffleSlice(w.rng, perm.Facts)
		shuffleSlice(w.rng, perm.Observations)
		shuffleSlice(w.rng, perm.Invoices)
		shuffleSlice(w.rng, perm.Payments)
		shuffleSlice(w.rng, perm.Attempts)
		shuffleSlice(w.rng, perm.Disputes)
		shuffleSlice(w.rng, perm.ImportBooks)
		shuffleSlice(w.rng, perm.Actions)
		for i := range perm.Facts {
			perm.Facts[i].ObservedAt = perm.Facts[i].ObservedAt.Add(time.Duration(i+1) * time.Minute)
		}
		gotPerm := Derive(perm)
		if !derivedSubFullEq(got, gotPerm) {
			w.failf(t, step, "order/ObservedAt-dependent Derive:\norig=%s\nperm=%s",
				formatSubJSON(got), formatSubJSON(gotPerm))
		}
	}

	// Invariant 3: Idempotent duplicate observation, fact, payment, and attempt handling.
	if (step%20 == 0 || step == w.seqSteps()) && len(w.in.Observations) > 0 {
		dupIn := cloneInput(w.in)
		pick := dupIn.Observations[w.rng.IntN(len(dupIn.Observations))]
		dupIn.Observations = append(dupIn.Observations, pick)
		gotDup := Derive(dupIn)
		if !derivedSubFullEq(got, gotDup) {
			w.failf(t, step, "duplicate ObservationFact caused drift (obsID=%s status=%s):\norig=%s\ndup=%s",
				pick.ID, pick.Status, formatSubJSON(got), formatSubJSON(gotDup))
		}
	}
	if (step%20 == 0 || step == w.seqSteps()) && len(w.in.Facts) > 0 {
		dupIn := cloneInput(w.in)
		pick := dupIn.Facts[w.rng.IntN(len(dupIn.Facts))]
		pick.ObservedAt = pick.ObservedAt.Add(5 * time.Minute)
		dupIn.Facts = append(dupIn.Facts, pick)
		gotDup := Derive(dupIn)
		if !derivedSubFullEq(got, gotDup) {
			w.failf(t, step, "duplicate Fact caused drift (factID=%s type=%s):\norig=%s\ndup=%s",
				pick.ID, pick.Type, formatSubJSON(got), formatSubJSON(gotDup))
		}
	}
	if (step%25 == 0 || step == w.seqSteps()) && (len(w.in.Payments) > 0 || len(w.in.Attempts) > 0) {
		dupIn := cloneInput(w.in)
		if len(dupIn.Payments) > 0 {
			dupIn.Payments = append(dupIn.Payments, dupIn.Payments[w.rng.IntN(len(dupIn.Payments))])
		}
		if len(dupIn.Attempts) > 0 {
			dupIn.Attempts = append(dupIn.Attempts, dupIn.Attempts[w.rng.IntN(len(dupIn.Attempts))])
		}
		gotDup := Derive(dupIn)
		if !derivedSubFullEq(got, gotDup) {
			w.failf(t, step, "duplicate Payment/Attempt caused drift:\norig=%s\ndup=%s",
				formatSubJSON(got), formatSubJSON(gotDup))
		}
	}

	// Invariant 4: Import-cannot-kill-live-provider rule.
	// On a provider-confirmed active subscription, an older legacy import fact
	// (or older import book) must never flip the subscription to ended.
	if got.CollectionPolicy != models.CollectionPolicyEngine &&
		got.Status == models.StatusActive && !got.CancelAtPeriodEnd &&
		got.ProviderReadAt != nil && len(w.in.Observations) > 0 &&
		(!w.probedImportKillOnce || step%20 == 0 || step == w.seqSteps()) {
		latestLive := false
		var latestObsAt time.Time
		for _, o := range w.in.Observations {
			if o.ObservedAt.After(latestObsAt) {
				latestObsAt = o.ObservedAt
				latestLive = (o.Status == ObsStatusActive || o.Status == ObsStatusTrialing) && !o.Paused
			}
		}
		if latestLive {
			w.probedImportKillOnce = true
			olderAt := w.in.CreatedAt.Add(-365 * 24 * time.Hour)
			endedAt := olderAt
			r := models.EndReasonUnknown
			probeIn := cloneInput(w.in)
			probeIn.Facts = append(probeIn.Facts, Fact{
				ID:          w.nextUUID(),
				Type:        FactImportDeclared,
				EffectiveAt: olderAt,
				ObservedAt:  w.clock,
				Source:      "import",
				ImportDecl: &ImportDeclaredPayload{
					CollectionPolicy:   got.CollectionPolicy,
					Rail:               got.Rail,
					RailSubscriptionID: got.RailSubscriptionID,
					PriceID:            got.PriceID,
					ProductID:          got.ProductID,
					Status:             models.StatusEnded,
					StartedAt:          tPtr(olderAt.Add(-30 * 24 * time.Hour)),
					EndedAt:            &endedAt,
					EndReason:          &r,
				},
			})
			probeIn.ImportBooks = append(probeIn.ImportBooks, ImportBookFact{
				ID:         w.nextUUID(),
				DeclaredAt: olderAt,
				Status:     models.StatusEnded,
				EndedAt:    &endedAt,
				EndReason:  &r,
			})
			gotProbe := Derive(probeIn)
			if gotProbe.Status == models.StatusEnded {
				w.failf(t, step, "older legacy FactImportDeclared/ImportBookFact (effective=%s) killed provider-confirmed active subscription (status became %s, reason=%v)",
					olderAt.Format(time.RFC3339), gotProbe.Status, gotProbe.EndReason)
			}
		}
	}

	// Invariant 5: Snapshot preservation on price-less imported subscriptions.
	if w.pricelessDefaultMustStayTrue && got.PriceID == uuid.Nil {
		if !got.ProviderAccessDefaultSnapshot {
			w.failf(t, step, "ProviderAccessDefaultSnapshot silently wiped from true to false on price-less imported sub")
		}
		if got.AccessDurationHoursSnapshot != nil {
			w.failf(t, step, "AccessDurationHoursSnapshot became non-nil (%d) while ProviderAccessDefaultSnapshot=true",
				*got.AccessDurationHoursSnapshot)
		}
	}

	// Invariant 6: Non-contradictory intents.
	seenKeys := make(map[string]bool, len(got.DesiredIntents))
	var hasCancel, hasPause, hasResume, hasRebill, hasEngineCollect bool
	for _, intent := range got.DesiredIntents {
		if intent.IdempotencyKey == "" {
			w.failf(t, step, "empty IdempotencyKey on intent kind=%s", intent.Kind)
		}
		if seenKeys[intent.IdempotencyKey] {
			w.failf(t, step, "duplicate intent IdempotencyKey=%q kind=%s", intent.IdempotencyKey, intent.Kind)
		}
		seenKeys[intent.IdempotencyKey] = true

		// Never emit an intent already satisfied by a succeeded ActionFact.
		for _, act := range w.in.Actions {
			if act.Kind == intent.Kind && act.IdempotencyKey == intent.IdempotencyKey && act.Status == "succeeded" {
				w.failf(t, step, "re-emitted intent %s/%s already marked succeeded", intent.Kind, intent.IdempotencyKey)
			}
		}

		switch intent.Kind {
		case IntentProviderCancel:
			hasCancel = true
			if got.CollectionPolicy == models.CollectionPolicyEngine {
				w.failf(t, step, "engine subscription emitted IntentProviderCancel")
			}
		case IntentNMISchedulePause:
			if got.CollectionPolicy != models.CollectionPolicyNMISchedule {
				w.failf(t, step, "non-nmi_schedule (%s) emitted IntentNMISchedulePause", got.CollectionPolicy)
			}
			if intent.Pause {
				hasPause = true
			} else {
				hasResume = true
			}
		case IntentManualRebill:
			hasRebill = true
			if got.CollectionPolicy != models.CollectionPolicyNMISchedule {
				w.failf(t, step, "non-nmi_schedule (%s) emitted IntentManualRebill", got.CollectionPolicy)
			}
		case IntentSubscriptionCollection, IntentSolanaPull:
			hasEngineCollect = true
			if got.CollectionPolicy != models.CollectionPolicyEngine {
				w.failf(t, step, "non-engine (%s) emitted %s", got.CollectionPolicy, intent.Kind)
			}
		case IntentPSPReadProbe:
			if got.CollectionPolicy == models.CollectionPolicyEngine {
				w.failf(t, step, "engine subscription emitted IntentPSPReadProbe")
			}
		}
	}
	if hasPause && hasResume {
		w.failf(t, step, "contradictory intents: simultaneously emitted pause and resume for NMI schedule")
	}
	if hasCancel && (hasPause || hasResume || hasRebill || hasEngineCollect) {
		w.failf(t, step, "contradictory intents: simultaneously emitted provider_cancel alongside active collection/pause/resume (intents=%+v)", got.DesiredIntents)
	}
}

func TestDSTSubscriptionDerive(t *testing.T) {
	cfg := loadDSTSubConfig(t)
	for _, seed := range cfg.seeds {
		w := newDSTSubWorld(seed, cfg.steps)
		func() {
			defer func() {
				if r := recover(); r != nil {
					w.failf(t, len(w.history)-1, "PANIC: %v", r)
				}
			}()

			got := Derive(w.in)
			w.assertInvariants(t, 0, got)

			for step := 1; step <= cfg.steps; step++ {
				w.step(step, got)
				got = Derive(w.in)
				w.assertInvariants(t, step, got)

				// Verify exact parity between Derive and DeriveWithExplanation
				// every 20 steps and on the final step.
				if step%20 == 0 || step == cfg.steps {
					expGot, exp := DeriveWithExplanation(w.in)
					if !derivedSubFullEq(got, expGot) {
						w.failf(t, step, "DeriveWithExplanation diverged from Derive:\nfull=%s\nexplain=%s",
							formatSubJSON(got), formatSubJSON(expGot))
					}
					if exp.Node != "desired_outbox" {
						w.failf(t, step, "unexpected explanation root node %q", exp.Node)
					}
				}
			}
		}()
	}
}

// TestDSTShadowBuildInputPricelessSnapshot verifies that across randomized
// price-less imported subscriptions, shadowBuildInput + Derive never wipes
// ProviderAccessDefaultSnapshot from true to false.
func TestDSTShadowBuildInputPricelessSnapshot(t *testing.T) {
	cfg := loadDSTSubConfig(t)
	for _, seed := range cfg.seeds {
		rng := rand.New(rand.NewPCG(seed^0x517cc1b727220a95, seed^0x9e3779b97f4a7c15))
		now := time.Date(2026, 7, 1, 12, 0, 0, 0, time.UTC).Add(time.Duration(rng.IntN(1000)) * time.Hour)
		started := now.Add(-time.Duration(1+rng.IntN(90)) * 24 * time.Hour)
		subID := uuid.NewSHA1(uuid.NameSpaceOID, []byte(fmt.Sprintf("sub-%d", seed)))
		merchantID := uuid.NewSHA1(uuid.NameSpaceOID, []byte(fmt.Sprintf("m-%d", seed)))
		custID := uuid.NewSHA1(uuid.NameSpaceOID, []byte(fmt.Sprintf("c-%d", seed)))
		pspID := uuid.NewSHA1(uuid.NameSpaceOID, []byte(fmt.Sprintf("p-%d", seed)))
		prodID := uuid.NewSHA1(uuid.NameSpaceOID, []byte(fmt.Sprintf("prod-%d", seed)))
		railSubID := fmt.Sprintf("ccbill-noprice-%d", seed)

		importPayload, err := json.Marshal(map[string]any{
			"collection_policy":    "provider",
			"rail":                 "ccbill",
			"rail_subscription_id": railSubID,
			"product_id":           prodID.String(),
			"status":               "active",
			"started_at":           started,
		})
		if err != nil {
			t.Fatalf("seed=%d marshal import payload: %v", seed, err)
		}

		sub := gen.BillingSubscription{
			ID:                            subID,
			MerchantID:                    merchantID,
			CustomerID:                    custID,
			PspID:                         pspID,
			Rail:                          string(models.RailCCBill),
			CollectionPolicy:              string(models.CollectionPolicyProvider),
			RailSubscriptionID:            &railSubID,
			PriceID:                       nil,
			ProductID:                     prodID,
			AccessDurationHoursSnapshot:   nil,
			ProviderAccessDefaultSnapshot: true,
			Status:                        string(models.StatusActive),
			StartedAt:                     &started,
			CreatedAt:                     started,
			UpdatedAt:                     started,
		}
		factRows := []gen.ListSubscriptionFactsBySubscriptionIDsRow{
			{
				ID:             uuid.NewSHA1(uuid.NameSpaceOID, []byte(fmt.Sprintf("f-%d", seed))),
				SubscriptionID: subID,
				FactType:       string(FactImportDeclared),
				EffectiveAt:    started,
				ObservedAt:     started,
				Source:         "import",
				ProductID:      &prodID,
				Payload:        importPayload,
			},
		}

		in := shadowBuildInput(sub, now, collection.DefaultPolicy, MerchantControls{}, shadowPSPFreshness{}, map[uuid.UUID]PriceCadence{}, factRows, nil, nil, nil, nil, nil, nil, nil)
		got := Derive(in)
		if err := ValidateDerivedInvariants(got); err != nil {
			t.Fatalf("OPENRAILS_DST_SEED=%d shadowBuildInput invariant error: %v", seed, err)
		}
		if !got.ProviderAccessDefaultSnapshot || got.AccessDurationHoursSnapshot != nil {
			t.Fatalf("OPENRAILS_DST_SEED=%d price-less import wiped ProviderAccessDefaultSnapshot=%t AccessDurationHoursSnapshot=%v",
				seed, got.ProviderAccessDefaultSnapshot, got.AccessDurationHoursSnapshot)
		}
	}
}
