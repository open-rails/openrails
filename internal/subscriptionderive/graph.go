package subscriptionderive

import (
	"fmt"
	"maps"
	"reflect"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"

	"github.com/open-rails/openrails/internal/causalgraph"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/modules/collection"
)

type identityInput struct {
	SubscriptionID     uuid.UUID
	MerchantID         uuid.UUID
	CustomerID         uuid.UUID
	PspID              uuid.UUID
	Rail               models.Rail
	CollectionPolicy   models.CollectionPolicy
	RailSubscriptionID string
	CreatedAt          time.Time
}

type controlsInput struct {
	TerminalCancelsArmed     bool
	TerminalBlockedReason    string
	TerminalHoldControl      string
	PSPStale                 bool
	TakeoverInFlight         bool
	DeferredDeleteCoolingOff time.Duration
}

type priceCatalogInput struct {
	PriceCadence  PriceCadence
	PriceCadences map[uuid.UUID]PriceCadence
}

type canonicalSlices struct {
	facts        []Fact
	observations []ObservationFact
	invoices     []InvoiceFact
	payments     []PaymentFact
	attempts     []AttemptFact
	disputes     []DisputeFact
	actions      []ActionFact
}

type desiredOutbox struct {
	intents             []DesiredIntent
	notifications       []DesiredNotification
	deletionScheduledAt *time.Time
}

type subscriptionDAG struct {
	graph *causalgraph.Graph

	inIdentity      *causalgraph.InputNode[identityInput]
	inFacts         *causalgraph.InputNode[[]Fact]
	inObservations  *causalgraph.InputNode[[]ObservationFact]
	inInvoices      *causalgraph.InputNode[[]InvoiceFact]
	inPayments      *causalgraph.InputNode[[]PaymentFact]
	inAttempts      *causalgraph.InputNode[[]AttemptFact]
	inDisputes      *causalgraph.InputNode[[]DisputeFact]
	inImportBook    *causalgraph.InputNode[[]ImportBookFact]
	inActions       *causalgraph.InputNode[[]ActionFact]
	inPolicy        *causalgraph.InputNode[collection.Policy]
	inEvidenceFloor *causalgraph.InputNode[time.Time]
	inHistoryCursor *causalgraph.InputNode[*time.Time]
	inControls      *causalgraph.InputNode[controlsInput]
	inPriceCatalog  *causalgraph.InputNode[priceCatalogInput]
	inNow           *causalgraph.InputNode[time.Time]

	nodeCanonical     *causalgraph.DerivedNode[canonicalSlices]
	nodePlanSpine     *causalgraph.DerivedNode[stage1State]
	nodeCycleLedger   *causalgraph.DerivedNode[stage2Result]
	nodeDunningCase   *causalgraph.DerivedNode[*DerivedDunningCase]
	nodeSubState      *causalgraph.DerivedNode[DerivedSubscription]
	nodeDesiredOutbox *causalgraph.DerivedNode[desiredOutbox]
}

var (
	subscriptionGraphOnce sync.Once
	subscriptionGraphInst *subscriptionDAG
)

func getSubscriptionDAG() *subscriptionDAG {
	subscriptionGraphOnce.Do(func() {
		subscriptionGraphInst = buildSubscriptionDAG()
	})
	return subscriptionGraphInst
}

// SubscriptionGraph returns the compiled singleton billing causal graph.
func SubscriptionGraph() *causalgraph.Graph {
	return getSubscriptionDAG().graph
}

// GraphMermaid returns the Mermaid flowchart TD diagram of the compiled
// subscription derivation causal graph.
func GraphMermaid() string {
	return SubscriptionGraph().Mermaid()
}

func buildSubscriptionDAG() *subscriptionDAG {
	g := causalgraph.NewGraph()
	d := &subscriptionDAG{graph: g}

	// Leaf Input Nodes
	d.inIdentity = causalgraph.AddInput[identityInput](g, "identity", identityInputEq, func(v identityInput) string {
		return fmt.Sprintf("sub=%s rail=%s policy=%s rail_sub=%s", v.SubscriptionID, v.Rail, v.CollectionPolicy, v.RailSubscriptionID)
	})
	d.inFacts = causalgraph.AddInput[[]Fact](g, "facts", nil, func(v []Fact) string {
		return fmt.Sprintf("count=%d", len(v))
	})
	d.inObservations = causalgraph.AddInput[[]ObservationFact](g, "schedule_observations", obsSliceExactEq, func(v []ObservationFact) string {
		if len(v) == 0 {
			return "count=0"
		}
		last := v[len(v)-1]
		return fmt.Sprintf("count=%d latest=%s next=%s paused=%t", len(v), last.Status, fmtDatePtr(last.NextBillingAt), last.Paused)
	})
	d.inInvoices = causalgraph.AddInput[[]InvoiceFact](g, "invoices", nil, func(v []InvoiceFact) string {
		return fmt.Sprintf("count=%d", len(v))
	})
	d.inPayments = causalgraph.AddInput[[]PaymentFact](g, "payments", nil, func(v []PaymentFact) string {
		settled := 0
		for _, p := range v {
			if p.Succeeded && !p.Reversed {
				settled++
			}
		}
		return fmt.Sprintf("count=%d settled=%d", len(v), settled)
	})
	d.inAttempts = causalgraph.AddInput[[]AttemptFact](g, "attempts", nil, func(v []AttemptFact) string {
		declined := 0
		for _, a := range v {
			if a.Kind != "verify" && a.Outcome != "approved" {
				declined++
			}
		}
		return fmt.Sprintf("count=%d declined=%d", len(v), declined)
	})
	d.inDisputes = causalgraph.AddInput[[]DisputeFact](g, "disputes", nil, func(v []DisputeFact) string {
		return fmt.Sprintf("count=%d", len(v))
	})
	d.inImportBook = causalgraph.AddInput[[]ImportBookFact](g, "import_book", nil, func(v []ImportBookFact) string {
		return fmt.Sprintf("count=%d", len(v))
	})
	d.inActions = causalgraph.AddInput[[]ActionFact](g, "actions", nil, func(v []ActionFact) string {
		return fmt.Sprintf("count=%d", len(v))
	})
	d.inPolicy = causalgraph.AddInput[collection.Policy](g, "policy", nil, func(v collection.Policy) string {
		tiers := len(v.Tiers)
		if tiers == 0 {
			tiers = len(collection.DefaultPolicy.Tiers)
		}
		return fmt.Sprintf("tiers=%d", tiers)
	})
	d.inEvidenceFloor = causalgraph.AddInput[time.Time](g, "evidence_floor", equalTime, func(v time.Time) string {
		return fmtDate(v)
	})
	d.inHistoryCursor = causalgraph.AddInput[*time.Time](g, "history_cursor", equalTimePtr, func(v *time.Time) string {
		return fmtDatePtr(v)
	})
	d.inControls = causalgraph.AddInput[controlsInput](g, "controls", nil, func(v controlsInput) string {
		return fmt.Sprintf("armed=%t psp_stale=%t takeover=%t", v.TerminalCancelsArmed, v.PSPStale, v.TakeoverInFlight)
	})
	d.inPriceCatalog = causalgraph.AddInput[priceCatalogInput](g, "price_catalog", nil, func(v priceCatalogInput) string {
		return fmt.Sprintf("price=%s cycle=%dh/%dm extra=%d", v.PriceCadence.PriceID, v.PriceCadence.CycleHours, v.PriceCadence.CycleMonths, len(v.PriceCadences))
	})
	d.inNow = causalgraph.AddInput[time.Time](g, "now", equalTime, func(v time.Time) string {
		if v.IsZero() {
			return "<zero>"
		}
		return v.UTC().Format(time.RFC3339)
	})

	// Stage 0: canonical_inputs
	d.nodeCanonical = causalgraph.AddDerived(
		g,
		"canonical_inputs",
		[]causalgraph.NodeRef{
			d.inFacts,
			d.inObservations,
			d.inInvoices,
			d.inPayments,
			d.inAttempts,
			d.inDisputes,
			d.inActions,
		},
		canonicalSlicesEq,
		func(v canonicalSlices) string {
			return fmt.Sprintf("facts=%d obs=%d invoices=%d payments=%d attempts=%d disputes=%d actions=%d",
				len(v.facts), len(v.observations), len(v.invoices), len(v.payments), len(v.attempts), len(v.disputes), len(v.actions))
		},
		func(ctx *causalgraph.ReadCtx) canonicalSlices {
			ci := canonicalizeInput(Input{
				Facts:        causalgraph.Read(ctx, d.inFacts),
				Observations: causalgraph.Read(ctx, d.inObservations),
				Invoices:     causalgraph.Read(ctx, d.inInvoices),
				Payments:     causalgraph.Read(ctx, d.inPayments),
				Attempts:     causalgraph.Read(ctx, d.inAttempts),
				Disputes:     causalgraph.Read(ctx, d.inDisputes),
				Actions:      causalgraph.Read(ctx, d.inActions),
			})
			// Fact.ObservedAt is diagnostic only; normalize so shifts cut off immediately.
			for i := range ci.facts {
				ci.facts[i].ObservedAt = time.Time{}
			}
			obs := collapseUnchangedObservations(ci.observations, ci.facts)
			return canonicalSlices{
				facts:        ci.facts,
				observations: obs,
				invoices:     ci.invoices,
				payments:     ci.payments,
				attempts:     ci.attempts,
				disputes:     ci.disputes,
				actions:      ci.actions,
			}
		},
	)

	// Stage 1: plan_spine
	d.nodePlanSpine = causalgraph.AddDerived(
		g,
		"plan_spine",
		[]causalgraph.NodeRef{
			d.inIdentity,
			d.nodeCanonical,
			d.inImportBook,
			d.inControls,
			d.inPriceCatalog,
			d.inNow,
		},
		stage1Eq,
		func(v stage1State) string {
			return fmt.Sprintf("policy=%s rail=%s cycle=%dh/%dm started=%s provider_read=%s",
				v.collectionPolicy, v.rail, v.cycle.hours, v.cycle.months, fmtDatePtr(v.startedAt), fmtDatePtr(v.providerReadAt))
		},
		func(ctx *causalgraph.ReadCtx) stage1State {
			id := causalgraph.Read(ctx, d.inIdentity)
			can := causalgraph.Read(ctx, d.nodeCanonical)
			importBooks := canonicalImportBooks(causalgraph.Read(ctx, d.inImportBook))
			ctrl := causalgraph.Read(ctx, d.inControls)
			catalog := causalgraph.Read(ctx, d.inPriceCatalog)
			now := causalgraph.Read(ctx, d.inNow).UTC()

			ci := canonicalInput{
				in: Input{
					SubscriptionID:     id.SubscriptionID,
					MerchantID:         id.MerchantID,
					CustomerID:         id.CustomerID,
					PspID:              id.PspID,
					Rail:               id.Rail,
					CollectionPolicy:   id.CollectionPolicy,
					RailSubscriptionID: id.RailSubscriptionID,
					CreatedAt:          id.CreatedAt,
					Now:                now,
					PriceCadence:       catalog.PriceCadence,
					PriceCadences:      catalog.PriceCadences,
					Controls: MerchantControls{
						TakeoverInFlight: ctrl.TakeoverInFlight,
					},
				},
				now:          now,
				facts:        can.facts,
				observations: can.observations,
				invoices:     can.invoices,
				payments:     can.payments,
				importBooks:  importBooks,
			}
			return resolveStage1(ci)
		},
	)

	// Stage 2: cycle_ledger
	d.nodeCycleLedger = causalgraph.AddDerived(
		g,
		"cycle_ledger",
		[]causalgraph.NodeRef{
			d.inIdentity,
			d.nodePlanSpine,
			d.nodeCanonical,
			d.inImportBook,
			d.inHistoryCursor,
			d.inNow,
		},
		stage2Eq,
		func(v stage2Result) string {
			return fmt.Sprintf("paid_through=%s start=%s spans=%d unpaid_due=%s",
				fmtDatePtr(v.paidThrough), fmtDatePtr(v.periodStart), len(v.spans), fmtDatePtr(v.unpaidCycleDue))
		},
		func(ctx *causalgraph.ReadCtx) stage2Result {
			id := causalgraph.Read(ctx, d.inIdentity)
			st := causalgraph.Read(ctx, d.nodePlanSpine)
			can := causalgraph.Read(ctx, d.nodeCanonical)
			importBooks := canonicalImportBooks(causalgraph.Read(ctx, d.inImportBook))
			historyCursor := causalgraph.Read(ctx, d.inHistoryCursor)
			now := causalgraph.Read(ctx, d.inNow).UTC()

			ci := canonicalInput{
				in: Input{
					SubscriptionID:     id.SubscriptionID,
					MerchantID:         id.MerchantID,
					CustomerID:         id.CustomerID,
					PspID:              id.PspID,
					Rail:               id.Rail,
					CollectionPolicy:   id.CollectionPolicy,
					RailSubscriptionID: id.RailSubscriptionID,
					CreatedAt:          id.CreatedAt,
					Now:                now,
					Controls: MerchantControls{
						HistoryCursor: cloneTimePtr(historyCursor),
					},
				},
				now:          now,
				facts:        can.facts,
				observations: can.observations,
				invoices:     can.invoices,
				payments:     can.payments,
				attempts:     can.attempts,
				disputes:     can.disputes,
				importBooks:  importBooks,
			}
			return resolveStage2(ci, st)
		},
	)

	// Stage 3: dunning_case
	d.nodeDunningCase = causalgraph.AddDerived(
		g,
		"dunning_case",
		[]causalgraph.NodeRef{
			d.inIdentity,
			d.nodePlanSpine,
			d.nodeCycleLedger,
			d.nodeCanonical,
			d.inPolicy,
			d.inEvidenceFloor,
			d.inHistoryCursor,
			d.inNow,
		},
		dunningCaseEq,
		func(v *DerivedDunningCase) string {
			if v == nil {
				return "state=<none> declines=0"
			}
			state := "<none>"
			if v.State != nil {
				state = string(*v.State)
			}
			return fmt.Sprintf("state=%s declines=%d next=%s", state, v.Declines, fmtDatePtr(v.NextAttemptAt))
		},
		func(ctx *causalgraph.ReadCtx) *DerivedDunningCase {
			id := causalgraph.Read(ctx, d.inIdentity)
			st := causalgraph.Read(ctx, d.nodePlanSpine)
			s2 := causalgraph.Read(ctx, d.nodeCycleLedger)
			can := causalgraph.Read(ctx, d.nodeCanonical)
			policy := causalgraph.Read(ctx, d.inPolicy)
			evidenceFloor := causalgraph.Read(ctx, d.inEvidenceFloor)
			if len(policy.Tiers) == 0 {
				policy = collection.DefaultPolicy
			}
			historyCursor := causalgraph.Read(ctx, d.inHistoryCursor)
			now := causalgraph.Read(ctx, d.inNow).UTC()

			ci := canonicalInput{
				in: Input{
					SubscriptionID:     id.SubscriptionID,
					MerchantID:         id.MerchantID,
					CustomerID:         id.CustomerID,
					PspID:              id.PspID,
					Rail:               id.Rail,
					CollectionPolicy:   id.CollectionPolicy,
					RailSubscriptionID: id.RailSubscriptionID,
					CreatedAt:          id.CreatedAt,
					Now:                now,
					Policy:             policy,
					Controls: MerchantControls{
						EvidenceFloor: evidenceFloor,
						HistoryCursor: cloneTimePtr(historyCursor),
					},
				},
				now:          now,
				policy:       policy,
				facts:        can.facts,
				observations: can.observations,
				invoices:     can.invoices,
				attempts:     can.attempts,
				actions:      can.actions,
			}
			return resolveStage3(ci, st, s2)
		},
	)

	// Stage 4: subscription_state
	d.nodeSubState = causalgraph.AddDerived(
		g,
		"subscription_state",
		[]causalgraph.NodeRef{
			d.inIdentity,
			d.nodePlanSpine,
			d.nodeCycleLedger,
			d.nodeDunningCase,
			d.nodeCanonical,
			d.inEvidenceFloor,
			d.inControls,
			d.inNow,
		},
		derivedSubEq,
		func(v DerivedSubscription) string {
			reason := "<none>"
			if v.EndReason != nil {
				reason = string(*v.EndReason)
			}
			return fmt.Sprintf("status=%s end_reason=%s unverified=%t", v.Status, reason, v.UnverifiedRisk)
		},
		func(ctx *causalgraph.ReadCtx) DerivedSubscription {
			id := causalgraph.Read(ctx, d.inIdentity)
			st := causalgraph.Read(ctx, d.nodePlanSpine)
			s2 := causalgraph.Read(ctx, d.nodeCycleLedger)
			dunning := causalgraph.Read(ctx, d.nodeDunningCase)
			can := causalgraph.Read(ctx, d.nodeCanonical)
			evidenceFloor := causalgraph.Read(ctx, d.inEvidenceFloor)
			ctrl := causalgraph.Read(ctx, d.inControls)
			now := causalgraph.Read(ctx, d.inNow).UTC()

			ci := canonicalInput{
				in: Input{
					SubscriptionID:     id.SubscriptionID,
					MerchantID:         id.MerchantID,
					CustomerID:         id.CustomerID,
					PspID:              id.PspID,
					Rail:               id.Rail,
					CollectionPolicy:   id.CollectionPolicy,
					RailSubscriptionID: id.RailSubscriptionID,
					CreatedAt:          id.CreatedAt,
					Now:                now,
					Controls: MerchantControls{
						TerminalCancelsArmed:     ctrl.TerminalCancelsArmed,
						TerminalBlockedReason:    ctrl.TerminalBlockedReason,
						TerminalHoldControl:      ctrl.TerminalHoldControl,
						PSPStale:                 ctrl.PSPStale,
						EvidenceFloor:            evidenceFloor,
						TakeoverInFlight:         ctrl.TakeoverInFlight,
						DeferredDeleteCoolingOff: ctrl.DeferredDeleteCoolingOff,
					},
				},
				now:      now,
				facts:    can.facts,
				invoices: can.invoices,
				disputes: can.disputes,
			}
			return resolveStage4(ci, st, s2, dunning)
		},
	)

	// Stage 5: desired_outbox
	d.nodeDesiredOutbox = causalgraph.AddDerived(
		g,
		"desired_outbox",
		[]causalgraph.NodeRef{
			d.inIdentity,
			d.nodePlanSpine,
			d.nodeCycleLedger,
			d.nodeDunningCase,
			d.nodeSubState,
			d.nodeCanonical,
			d.inNow,
		},
		desiredOutboxEq,
		func(v desiredOutbox) string {
			intentKinds := make([]string, len(v.intents))
			for i, in := range v.intents {
				intentKinds[i] = string(in.Kind)
			}
			noticeTypes := make([]string, len(v.notifications))
			for i, n := range v.notifications {
				noticeTypes[i] = string(n.EventType)
			}
			return fmt.Sprintf("intents=[%s] notifications=[%s]", strings.Join(intentKinds, ","), strings.Join(noticeTypes, ","))
		},
		func(ctx *causalgraph.ReadCtx) desiredOutbox {
			id := causalgraph.Read(ctx, d.inIdentity)
			st := causalgraph.Read(ctx, d.nodePlanSpine)
			s2 := causalgraph.Read(ctx, d.nodeCycleLedger)
			_ = causalgraph.Read(ctx, d.nodeDunningCase)
			sub := causalgraph.Read(ctx, d.nodeSubState)
			can := causalgraph.Read(ctx, d.nodeCanonical)
			now := causalgraph.Read(ctx, d.inNow).UTC()

			ci := canonicalInput{
				in: Input{
					SubscriptionID:     id.SubscriptionID,
					MerchantID:         id.MerchantID,
					CustomerID:         id.CustomerID,
					PspID:              id.PspID,
					Rail:               id.Rail,
					CollectionPolicy:   id.CollectionPolicy,
					RailSubscriptionID: id.RailSubscriptionID,
					CreatedAt:          id.CreatedAt,
					Now:                now,
				},
				now:     now,
				facts:   can.facts,
				actions: can.actions,
			}
			intents, notifications := resolveStage5(ci, st, s2, sub)

			// Check reconcileDeletionScheduledAt on a shallow copy without mutating cached sub.
			probe := sub
			probe.DesiredIntents = intents
			reconcileDeletionScheduledAt(ci, st, &probe)

			return desiredOutbox{
				intents:             intents,
				notifications:       notifications,
				deletionScheduledAt: cloneTimePtr(probe.DeletionScheduledAt),
			}
		},
	)

	if err := g.Compile(); err != nil {
		panic(fmt.Sprintf("subscriptionderive: failed to compile causal graph: %v", err))
	}
	return d
}

// SubscriptionSession wraps a live causalgraph.Session for incremental
// subscription derivation with early-cutoff memoization.
type SubscriptionSession struct {
	dag  *subscriptionDAG
	sess *causalgraph.Session
}

// NewSession initializes an incremental derivation session from in.
func NewSession(in Input) *SubscriptionSession {
	dag := getSubscriptionDAG()
	s := &SubscriptionSession{
		dag:  dag,
		sess: dag.graph.NewSession(),
	}
	causalgraph.Set(s.sess, dag.inIdentity, identityInput{
		SubscriptionID:     in.SubscriptionID,
		MerchantID:         in.MerchantID,
		CustomerID:         in.CustomerID,
		PspID:              in.PspID,
		Rail:               in.Rail,
		CollectionPolicy:   in.CollectionPolicy,
		RailSubscriptionID: in.RailSubscriptionID,
		CreatedAt:          in.CreatedAt,
	})
	causalgraph.Set(s.sess, dag.inFacts, slices.Clone(in.Facts))
	causalgraph.Set(s.sess, dag.inObservations, slices.Clone(in.Observations))
	causalgraph.Set(s.sess, dag.inInvoices, slices.Clone(in.Invoices))
	causalgraph.Set(s.sess, dag.inPayments, slices.Clone(in.Payments))
	causalgraph.Set(s.sess, dag.inAttempts, slices.Clone(in.Attempts))
	causalgraph.Set(s.sess, dag.inDisputes, slices.Clone(in.Disputes))
	causalgraph.Set(s.sess, dag.inImportBook, slices.Clone(in.ImportBooks))
	causalgraph.Set(s.sess, dag.inActions, slices.Clone(in.Actions))
	causalgraph.Set(s.sess, dag.inPolicy, in.Policy)
	causalgraph.Set(s.sess, dag.inEvidenceFloor, in.Controls.EvidenceFloor)
	causalgraph.Set(s.sess, dag.inHistoryCursor, cloneTimePtr(in.Controls.HistoryCursor))
	causalgraph.Set(s.sess, dag.inControls, controlsInput{
		TerminalCancelsArmed:     in.Controls.TerminalCancelsArmed,
		TerminalBlockedReason:    in.Controls.TerminalBlockedReason,
		TerminalHoldControl:      in.Controls.TerminalHoldControl,
		PSPStale:                 in.Controls.PSPStale,
		TakeoverInFlight:         in.Controls.TakeoverInFlight,
		DeferredDeleteCoolingOff: in.Controls.DeferredDeleteCoolingOff,
	})
	causalgraph.Set(s.sess, dag.inPriceCatalog, priceCatalogInput{
		PriceCadence:  in.PriceCadence,
		PriceCadences: maps.Clone(in.PriceCadences),
	})
	causalgraph.Set(s.sess, dag.inNow, in.Now.UTC())
	return s
}

func (s *SubscriptionSession) UpdateFacts(facts []Fact) {
	causalgraph.Set(s.sess, s.dag.inFacts, slices.Clone(facts))
}

func (s *SubscriptionSession) UpdateObservations(obs []ObservationFact) {
	causalgraph.Set(s.sess, s.dag.inObservations, slices.Clone(obs))
}

func (s *SubscriptionSession) UpdateInvoices(invoices []InvoiceFact) {
	causalgraph.Set(s.sess, s.dag.inInvoices, slices.Clone(invoices))
}

func (s *SubscriptionSession) UpdatePayments(payments []PaymentFact) {
	causalgraph.Set(s.sess, s.dag.inPayments, slices.Clone(payments))
}

func (s *SubscriptionSession) UpdateAttempts(attempts []AttemptFact) {
	causalgraph.Set(s.sess, s.dag.inAttempts, slices.Clone(attempts))
}

func (s *SubscriptionSession) UpdateDisputes(disputes []DisputeFact) {
	causalgraph.Set(s.sess, s.dag.inDisputes, slices.Clone(disputes))
}

func (s *SubscriptionSession) UpdateImportBooks(books []ImportBookFact) {
	causalgraph.Set(s.sess, s.dag.inImportBook, slices.Clone(books))
}

func (s *SubscriptionSession) UpdateActions(actions []ActionFact) {
	causalgraph.Set(s.sess, s.dag.inActions, slices.Clone(actions))
}

func (s *SubscriptionSession) UpdatePolicy(policy collection.Policy) {
	causalgraph.Set(s.sess, s.dag.inPolicy, policy)
}

func (s *SubscriptionSession) UpdateEvidenceFloor(floor time.Time) {
	causalgraph.Set(s.sess, s.dag.inEvidenceFloor, floor)
}

func (s *SubscriptionSession) UpdateHistoryCursor(cursor *time.Time) {
	causalgraph.Set(s.sess, s.dag.inHistoryCursor, cloneTimePtr(cursor))
}

func (s *SubscriptionSession) UpdateControls(ctrl MerchantControls) {
	causalgraph.Set(s.sess, s.dag.inControls, controlsInput{
		TerminalCancelsArmed:     ctrl.TerminalCancelsArmed,
		TerminalBlockedReason:    ctrl.TerminalBlockedReason,
		TerminalHoldControl:      ctrl.TerminalHoldControl,
		PSPStale:                 ctrl.PSPStale,
		TakeoverInFlight:         ctrl.TakeoverInFlight,
		DeferredDeleteCoolingOff: ctrl.DeferredDeleteCoolingOff,
	})
	causalgraph.Set(s.sess, s.dag.inEvidenceFloor, ctrl.EvidenceFloor)
	causalgraph.Set(s.sess, s.dag.inHistoryCursor, cloneTimePtr(ctrl.HistoryCursor))
}

func (s *SubscriptionSession) UpdateNow(now time.Time) {
	causalgraph.Set(s.sess, s.dag.inNow, now.UTC())
}

// Result evaluates the compiled causal graph and returns the derived subscription.
func (s *SubscriptionSession) Result() DerivedSubscription {
	outbox := causalgraph.Get(s.sess, s.dag.nodeDesiredOutbox)
	sub := causalgraph.Get(s.sess, s.dag.nodeSubState)

	res := sub
	res.PaidSpans = slices.Clone(sub.PaidSpans)
	res.ChargeAfterCancelIDs = slices.Clone(sub.ChargeAfterCancelIDs)
	res.DesiredIntents = slices.Clone(outbox.intents)
	res.DesiredNotifications = slices.Clone(outbox.notifications)
	res.DeletionScheduledAt = cloneTimePtr(outbox.deletionScheduledAt)
	return res
}

// Explain returns the full causal proof tree rooted at desired_outbox.
func (s *SubscriptionSession) Explain() causalgraph.Explanation {
	return s.sess.Explain(s.dag.nodeDesiredOutbox)
}

// EvalCounts returns the evaluation counters for the six derived graph stages.
func (s *SubscriptionSession) EvalCounts() map[string]int {
	return map[string]int{
		"canonical_inputs":   s.sess.EvalCount(s.dag.nodeCanonical),
		"plan_spine":         s.sess.EvalCount(s.dag.nodePlanSpine),
		"cycle_ledger":       s.sess.EvalCount(s.dag.nodeCycleLedger),
		"dunning_case":       s.sess.EvalCount(s.dag.nodeDunningCase),
		"subscription_state": s.sess.EvalCount(s.dag.nodeSubState),
		"desired_outbox":     s.sess.EvalCount(s.dag.nodeDesiredOutbox),
	}
}

// DeriveWithExplanation evaluates the billing causal graph for in and returns
// both the derived subscription snapshot and its causal proof tree.
func DeriveWithExplanation(in Input) (DerivedSubscription, causalgraph.Explanation) {
	sess := NewSession(in)
	out := sess.Result()
	return out, sess.Explain()
}

func canonicalImportBooks(books []ImportBookFact) []ImportBookFact {
	if len(books) == 0 {
		return nil
	}
	return canonicalizeInput(Input{ImportBooks: books}).importBooks
}

// collapseUnchangedObservations deduplicates consecutive live, unpaused poll
// observations whose schedule state is unchanged (and that do not straddle a
// FactNoticeDisputed boundary) as well as identical-timestamp duplicates.
// Because input observations are canonically sorted first, this is strictly
// order-independent and enables early cutoff on unchanged provider polls.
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
				if prev.ObservedAt.Equal(cur.ObservedAt) {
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

func obsExactEq(a, b ObservationFact) bool {
	return a.ID == b.ID && a.ObservedAt.Equal(b.ObservedAt) && obsSemanticEq(a, b)
}

func obsSliceExactEq(a, b []ObservationFact) bool {
	return slices.EqualFunc(a, b, obsExactEq)
}

func identityInputEq(a, b identityInput) bool {
	return a.SubscriptionID == b.SubscriptionID &&
		a.MerchantID == b.MerchantID &&
		a.CustomerID == b.CustomerID &&
		a.PspID == b.PspID &&
		a.Rail == b.Rail &&
		a.CollectionPolicy == b.CollectionPolicy &&
		a.RailSubscriptionID == b.RailSubscriptionID &&
		a.CreatedAt.Equal(b.CreatedAt)
}

func canonicalSlicesEq(a, b canonicalSlices) bool {
	return reflect.DeepEqual(a.facts, b.facts) &&
		obsSliceExactEq(a.observations, b.observations) &&
		reflect.DeepEqual(a.invoices, b.invoices) &&
		reflect.DeepEqual(a.payments, b.payments) &&
		reflect.DeepEqual(a.attempts, b.attempts) &&
		reflect.DeepEqual(a.disputes, b.disputes) &&
		reflect.DeepEqual(a.actions, b.actions)
}

func stage1Eq(a, b stage1State) bool {
	return a.collectionPolicy == b.collectionPolicy &&
		a.rail == b.rail &&
		a.railSubscriptionID == b.railSubscriptionID &&
		a.pspID == b.pspID &&
		a.priceID == b.priceID &&
		a.productID == b.productID &&
		reflect.DeepEqual(a.quantity, b.quantity) &&
		reflect.DeepEqual(a.paymentMethodID, b.paymentMethodID) &&
		equalTimePtr(a.calendarAnchorAt, b.calendarAnchorAt) &&
		reflect.DeepEqual(a.accessDurationHoursSnapshot, b.accessDurationHoursSnapshot) &&
		a.providerAccessDefaultSnapshot == b.providerAccessDefaultSnapshot &&
		reflect.DeepEqual(a.pending, b.pending) &&
		reflect.DeepEqual(a.providerTerms, b.providerTerms) &&
		equalTimePtr(a.termsAnchorAt, b.termsAnchorAt) &&
		equalTimePtr(a.termsDueAt, b.termsDueAt) &&
		a.awaitingMethodOpening == b.awaitingMethodOpening &&
		a.cycle == b.cycle &&
		equalTimePtr(a.providerReadAt, b.providerReadAt) &&
		equalTimePtr(a.settledProviderReadAt, b.settledProviderReadAt) &&
		equalTimePtr(a.startedAt, b.startedAt) &&
		equalTimePtr(a.statedStartedAt, b.statedStartedAt) &&
		equalTimePtr(a.deletedAt, b.deletedAt) &&
		a.takeoverActive == b.takeoverActive &&
		a.takeoverCompleted == b.takeoverCompleted &&
		equalTimePtr(a.takeoverCompletedAt, b.takeoverCompletedAt) &&
		maps.Equal(a.oldRailSubIDs, b.oldRailSubIDs) &&
		obsSliceExactEq(a.activeObs, b.activeObs) &&
		obsPtrExactEq(a.latestObs, b.latestObs) &&
		obsPtrExactEq(a.latestLiveObs, b.latestLiveObs) &&
		a.activeAdvice == b.activeAdvice &&
		a.activeAdviceAt.Equal(b.activeAdviceAt) &&
		a.hasOpeningPeriodEnd == b.hasOpeningPeriodEnd &&
		a.providerReadHasTxnCoverage == b.providerReadHasTxnCoverage &&
		equalTimePtr(a.providerReadTxnWindowSince, b.providerReadTxnWindowSince) &&
		a.hasImport == b.hasImport &&
		a.importStatus == b.importStatus &&
		equalTimePtr(a.importPeriodEnd, b.importPeriodEnd) &&
		equalTimePtr(a.importCancelAt, b.importCancelAt) &&
		equalTimePtr(a.importEndedAt, b.importEndedAt) &&
		reflect.DeepEqual(a.importReason, b.importReason) &&
		a.importCAPE == b.importCAPE &&
		a.bookCutover.Equal(b.bookCutover) &&
		equalTimePtr(a.bookAccessEnd, b.bookAccessEnd)
}

func obsPtrExactEq(a, b *ObservationFact) bool {
	if a == nil || b == nil {
		return a == b
	}
	return obsExactEq(*a, *b)
}

func stage2Eq(a, b stage2Result) bool {
	return slices.EqualFunc(a.spans, b.spans, paidSpanEq) &&
		equalTimePtr(a.periodStart, b.periodStart) &&
		equalTimePtr(a.paidThrough, b.paidThrough) &&
		equalTimePtr(a.unpaidCycleDue, b.unpaidCycleDue) &&
		a.latestSettledPaymentAt.Equal(b.latestSettledPaymentAt) &&
		maps.Equal(a.reversedPaymentIDs, b.reversedPaymentIDs)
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
		a.DiscardedRetryResolved == b.DiscardedRetryResolved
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
		a.CustomerAttempt == b.CustomerAttempt &&
		a.ProviderSchedule == b.ProviderSchedule &&
		a.Terminal == b.Terminal &&
		a.Unrecorded == b.Unrecorded &&
		equalTimePtr(a.PeriodStartsAt, b.PeriodStartsAt) &&
		equalTimePtr(a.PeriodEndsAt, b.PeriodEndsAt)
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

func desiredOutboxEq(a, b desiredOutbox) bool {
	return equalTimePtr(a.deletionScheduledAt, b.deletionScheduledAt) &&
		slices.EqualFunc(a.intents, b.intents, desiredIntentEq) &&
		slices.EqualFunc(a.notifications, b.notifications, desiredNotificationEq)
}

func desiredIntentEq(a, b DesiredIntent) bool {
	return a.Kind == b.Kind &&
		a.IdempotencyKey == b.IdempotencyKey &&
		equalTimePtr(a.DueAt, b.DueAt) &&
		a.Pause == b.Pause &&
		a.Reason == b.Reason &&
		a.RailSubscriptionID == b.RailSubscriptionID
}

func desiredNotificationEq(a, b DesiredNotification) bool {
	return a.EventType == b.EventType &&
		a.IdempotencyKey == b.IdempotencyKey &&
		a.OccurredAt.Equal(b.OccurredAt) &&
		a.Reason == b.Reason
}

func equalTime(a, b time.Time) bool {
	return a.Equal(b)
}

func equalTimePtr(a, b *time.Time) bool {
	if a == nil || b == nil {
		return a == b
	}
	return a.Equal(*b)
}

func fmtDate(t time.Time) string {
	if t.IsZero() {
		return "<none>"
	}
	return t.UTC().Format("2006-01-02")
}

func fmtDatePtr(t *time.Time) string {
	if t == nil || t.IsZero() {
		return "<none>"
	}
	return t.UTC().Format("2006-01-02")
}
