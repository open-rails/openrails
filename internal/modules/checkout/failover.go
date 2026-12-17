package checkout

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/custodians"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/decline"
	"github.com/open-rails/openrails/internal/intents"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/merchants"
	"github.com/open-rails/openrails/internal/modules/invoices"
	"github.com/open-rails/openrails/internal/modules/merchantconfig"
	"github.com/open-rails/openrails/internal/modules/payments"
	"github.com/open-rails/openrails/internal/modules/payments/charge"
	"github.com/open-rails/openrails/internal/psphealth"
	"github.com/open-rails/openrails/internal/shared/uuidutil"
)

type failoverSkippedPSP struct {
	Key    string `json:"key"`
	PSPID  string `json:"psp_id"`
	Rail   string `json:"rail"`
	Reason string `json:"reason"`
	Detail string `json:"detail,omitempty"`
}

type saleFailoverCtxKey struct{}

type saleFailoverCtx struct {
	request context.Context
}

func withSaleFailoverCtx(ctx context.Context, fc saleFailoverCtx) context.Context {
	return context.WithValue(ctx, saleFailoverCtxKey{}, fc)
}

func saleFailoverCtxFrom(ctx context.Context) (saleFailoverCtx, bool) {
	if ctx == nil {
		return saleFailoverCtx{}, false
	}
	v, ok := ctx.Value(saleFailoverCtxKey{}).(saleFailoverCtx)
	return v, ok
}

const probeUnavailable = "PSP recovery probe unavailable"

var errNoPSPFailover = errors.New(probeUnavailable)

type breakerProbeKey struct{}

type dispatchProbe struct {
	token    uint64
	deadline time.Time
	config   psphealth.BreakerConfig
}

func breakerProbe(ctx context.Context) uint64 {
	probe, _ := ctx.Value(breakerProbeKey{}).(dispatchProbe)
	return probe.token
}

func breakerProviderContext(ctx context.Context) (context.Context, context.CancelFunc) {
	if probe, ok := ctx.Value(breakerProbeKey{}).(dispatchProbe); ok {
		return context.WithDeadline(ctx, probe.deadline)
	}
	return ctx, func() {}
}

func beginBreakerDispatch(ctx context.Context, b *psphealth.Breaker, d *db.DB, in gen.BillingAction, recovery bool) (context.Context, func(), bool) {
	if b == nil || in.FailoverGroupID == nil || breakerProbe(ctx) != 0 {
		return ctx, func() {}, true
	}
	psp := *in.PspID
	cfg, err := failoverBreakerConfig(ctx, d)
	if err != nil {
		return ctx, func() {}, false
	}
	deadline := b.ProbeDispatchDeadline()
	allowed, _, token := b.AllowDispatch(ctx, in.MerchantID, psp, cfg, recovery)
	if token == 0 {
		return ctx, func() {}, allowed
	}
	return context.WithValue(ctx, breakerProbeKey{}, dispatchProbe{token, deadline, cfg}), func() {
		b.ReleaseProbe(in.MerchantID, psp, token)
	}, true
}

type citFailoverCandidate struct {
	Option   InvoiceOption
	FailSafe bool
}

type citFailoverPlan struct {
	eligible   bool
	candidates []citFailoverCandidate
	skipped    []failoverSkippedPSP
}

func failoverBreakerConfig(ctx context.Context, d *db.DB) (psphealth.BreakerConfig, error) {
	conf, _, err := merchantconfig.NewStore(d).Get(ctx)
	if err != nil {
		return psphealth.BreakerConfig{}, err
	}
	return merchantconfig.BreakerConfigOf(conf.PaymentFailover), nil
}

func loadPaymentFailoverConfig(ctx context.Context, d *db.DB) *models.PaymentFailoverConfiguration {
	if d == nil {
		return nil
	}
	conf, _, err := merchantconfig.NewStore(d).Get(ctx)
	if err != nil {
		return nil
	}
	return conf.PaymentFailover
}

func recordBreakerSuccess(ctx context.Context, breaker *psphealth.Breaker, merchantID, pspID uuid.UUID, probeToken uint64) {
	if breaker == nil || merchantID == uuid.Nil || pspID == uuid.Nil {
		return
	}
	breaker.RecordSuccess(ctx, merchantID, pspID, probeToken)
}

func recordBreakerFailure(ctx context.Context, breaker *psphealth.Breaker, d *db.DB, merchantID, pspID uuid.UUID, probeToken uint64, immediateOpen bool) {
	if breaker == nil || merchantID == uuid.Nil || pspID == uuid.Nil {
		return
	}
	if probe, ok := ctx.Value(breakerProbeKey{}).(dispatchProbe); ok {
		breaker.RecordFailure(ctx, merchantID, pspID, probe.config, probeToken, immediateOpen)
		return
	}
	cfg, err := failoverBreakerConfig(ctx, d)
	if err != nil || !cfg.Enabled {
		return
	}
	breaker.RecordFailure(ctx, merchantID, pspID, cfg, probeToken, immediateOpen)
}

func recordBreakerVerdict(ctx context.Context, breaker *psphealth.Breaker, d *db.DB, merchantID, pspID uuid.UUID, probeToken uint64, verdict decline.Result) {
	if breaker == nil || merchantID == uuid.Nil || pspID == uuid.Nil {
		return
	}
	if decline.IsPSPHealthFailure(verdict) {
		recordBreakerFailure(ctx, breaker, d, merchantID, pspID, probeToken, false)
		return
	}
	breaker.RecordSuccess(ctx, merchantID, pspID, probeToken)
}

// filterHealthyPSPCandidates checks disarmed posture, credential holds, and
// circuit breaker state in priority order while preserving the all-open
// fail-safe from psphealth.FilterHealthyCandidates.
func filterHealthyPSPCandidates(
	ctx context.Context,
	merchantID uuid.UUID,
	candidates []psphealth.Candidate,
	breaker *psphealth.Breaker,
	breakerCfg psphealth.BreakerConfig,
	pspDisarmed func(uuid.UUID) bool,
) (psphealth.FilterResult, []failoverSkippedPSP) {
	if len(candidates) == 0 {
		return psphealth.FilterResult{}, nil
	}
	var skipped []failoverSkippedPSP
	armed := make([]psphealth.Candidate, 0, len(candidates))
	for _, c := range candidates {
		if pspDisarmed != nil && pspDisarmed(c.PSPID) {
			skipped = append(skipped, failoverSkippedPSP{
				Key:    c.Key,
				PSPID:  c.PSPID.String(),
				Rail:   c.Rail,
				Reason: string(psphealth.SkipReasonDisarmed),
			})
			continue
		}
		armed = append(armed, c)
	}
	res := psphealth.FilterHealthyCandidates(ctx, merchantID, armed, psphealth.HealthDeps{
		Breaker:       breaker,
		BreakerConfig: breakerCfg,
	})
	for _, s := range res.Skipped {
		skipped = append(skipped, failoverSkippedPSP{
			Key:    s.Key,
			PSPID:  s.PSPID.String(),
			Rail:   s.Rail,
			Reason: string(s.Reason),
			Detail: s.Detail,
		})
	}
	return res, skipped
}

// saleDeclineVerdict classifies a card_sale refusal from its stored evidence.
func saleDeclineVerdict(rail string, evidence map[string]any) decline.Result {
	code := evidenceText(evidence, "localization_id")
	if code == "" {
		code = evidenceText(evidence, "decline_code")
	}
	if code == "" || code == "0" || evidence["gateway_refused"] == true {
		if rc := evidenceText(evidence, "response_code"); rc != "" && rc != "0" {
			code = rc
		}
	}
	return decline.ClassifyEvidence(decline.Evidence{
		Rail:          rail,
		Code:          code,
		Text:          evidenceText(evidence, "response_text"),
		AVS:           evidenceText(evidence, "avs_response"),
		CVV:           evidenceText(evidence, "cvv_response"),
		Advice:        evidenceText(evidence, "advice_code"),
		NetworkAdvice: evidenceText(evidence, "network_advice_code"),
		IssuerCode:    evidenceText(evidence, "network_decline_code"),
	})
}

// canCascadeSaleEvidence reports whether a terminal card_sale failure may
// cascade to a backup PSP under policy.
func canCascadeSaleEvidence(rail string, evidence map[string]any, policy decline.FailoverPolicy) (bool, billing.AttemptCertainty) {
	if evidence == nil {
		return false, billing.AttemptCertaintyUnknown
	}
	if evidence["duplicate_refused"] == true || evidence["released_unconfirmed"] == true ||
		evidence["reenter_card"] == true || evidence["authentication_required"] == true {
		return false, billing.AttemptCertaintyDefinitive
	}
	if evidence["not_executed"] == true {
		code := evidenceText(evidence, "not_executed_code")
		if code == "not_dispatched" || code == intents.NonexecutionPSPUnavailable {
			return true, billing.AttemptCertaintyPreDispatchRefused
		}
		return false, billing.AttemptCertaintyUnknown
	}
	if evidence["request_refused"] == true && evidence["gateway_refused"] != true {
		return true, billing.AttemptCertaintyPreDispatchRefused
	}
	if evidence["declined"] == true || evidence["gateway_refused"] == true {
		verdict := saleDeclineVerdict(rail, evidence)
		return decline.ShouldCascade(verdict, policy), billing.AttemptCertaintyDefinitive
	}
	return false, billing.AttemptCertaintyUnknown
}

// admitSaleFailover runs after the refusal is recorded, inside the same
// transaction. A successor owns the payable as soon as the refusal commits.
func (h *CardSaleIntentHandler) admitSaleFailover(ctx context.Context, d *db.DB, prev gen.BillingAction, p payments.NMISalePayload, customer uuid.UUID, evidence map[string]any, now time.Time) (bool, error) {
	if len(p.FailoverRoutes) == 0 {
		return false, nil
	}
	presentation, inline := saleFailoverCtxFrom(ctx)
	inline = inline && presentation.request.Err() == nil
	if !inline && (p.NewCard || p.Token != "") {
		return false, nil
	}
	fc := loadPaymentFailoverConfig(ctx, d)
	if fc == nil || !fc.Enabled || int(prev.FailoverHop) >= fc.MaxHops {
		return false, nil
	}
	if _, err := intents.CheckFailoverFence(prev); err != nil {
		return false, nil
	}
	if cascade, _ := canCascadeSaleEvidence(prev.Rail, evidence, merchantconfig.FailoverPolicyOf(fc)); !cascade {
		return false, nil
	}
	if !p.NewCard && !p.ZeroVerify() {
		retryAt, err := authorizationRetryAt(ctx, d.Gen(ctx), prev.MerchantID, p.InvoiceID, p.PaymentMethodID, uuid.Nil, now)
		if err != nil || !retryAt.IsZero() {
			return false, err
		}
	}
	route := p.FailoverRoutes[0]
	p.FailoverRoutes = p.FailoverRoutes[1:]
	p.RecoveryProbe = false
	p.Provider, p.PSP = route.Rail, route.PSP
	p.PaymentID = uuidutil.NewV7()
	p.AcceptedAt = now.UTC().Truncate(time.Microsecond)
	if p.NewCard {
		p.PaymentMethodID = uuidutil.NewV7()
		p.Instrument.PSPID = route.PSPID
	} else if err := h.Collector.bindSavedSale(ctx, d, prev.MerchantID, customer, route.PSPID, &p, true); err != nil {
		if db.IsNotFound(err) || errors.Is(err, ErrPaymentMethodStale) {
			return false, nil
		}
		return false, err
	}
	rootKey, ok := intents.BaseFailoverIdempotencyKey(prev.IdempotencyKey, prev.FailoverHop)
	if !ok {
		return false, errors.New("sale failover prior key invalid")
	}
	hop := prev.FailoverHop + 1
	next, err := intents.NewStore(d).Enqueue(ctx, intents.EnqueueParams{
		MerchantID: prev.MerchantID, Provider: p.Provider, PspID: route.PSPID, CustodianID: uuidOf(prev.CardVaultID),
		IntentType: payments.TypeCardSale, OperationID: intents.FailoverHopOperationID(*prev.FailoverGroupID, hop),
		Payload: p, IdempotencyKey: intents.FailoverHopIdempotencyKey(rootKey, hop), NextAttemptAt: p.AcceptedAt,
		Origin: intents.Origin(prev.Origin), Actor: models.DerefStr(prev.Actor), OriginReason: "purchase payment failover", Inline: inline,
		FailoverGroupID: prev.FailoverGroupID, FailoverHop: hop, FailoverFromActionID: &prev.ID,
	})
	if err != nil {
		return false, err
	}
	if err := advanceActionPayable(ctx, d.Gen(ctx), prev.MerchantID, p.CheckoutSessionID, p.InvoiceID, prev.ID, next.ID, route.PSPID, now); err != nil {
		return false, err
	}
	return true, nil
}

// failoverKeysForInput selects the ordered backup PSP keys from fc: first
// matching rule in fc.Rules, else fc.FailoverPSPKeys.
func failoverKeysForInput(fc *models.PaymentFailoverConfiguration, in RoutingInput) []string {
	if fc == nil {
		return nil
	}
	for _, rule := range fc.Rules {
		if routingRuleMatches(rule.Match, in) {
			return rule.FailoverPSPKeys
		}
	}
	return fc.FailoverPSPKeys
}

func citRoutingInput(in InvoicePayInput, document payable) RoutingInput {
	ri := RoutingInput{Mode: models.PurchaseOneOff}
	if document.recurring {
		ri.Mode = models.PurchaseSubscription
	}
	if len(in.Prices) > 0 && in.Prices[0] != nil {
		ri.Price = in.Prices[0]
		ri.Mode = purchaseModeForRail(in.Prices[0], "")
	}
	if len(in.Products) > 0 && in.Products[0] != nil {
		ri.Product = in.Products[0]
	}
	return ri
}

// resolveCITFailoverPlan builds the ordered, health-filtered candidate PSP
// list for a CIT checkout or invoice card payment. Native PSP-vaulted cards
// are never eligible for failover.
func (s *Collector) resolveCITFailoverPlan(
	ctx context.Context,
	document payable,
	in InvoicePayInput,
	options []InvoiceOption,
	chosen InvoiceOption,
	card *newCard,
	savedMethod *models.PaymentMethod,
) citFailoverPlan {
	single := citFailoverPlan{
		candidates: []citFailoverCandidate{{Option: chosen}},
	}
	fc := loadPaymentFailoverConfig(ctx, s.deps.db)
	if fc == nil || !fc.Enabled {
		return single
	}
	// Only neutral-vaulted cards may cascade across PSPs.
	var vaultCustodian string
	var vaultID uuid.UUID
	if card != nil {
		if chosen.Custodian == "" || chosen.CustodianID == nil {
			return single
		}
		vaultCustodian, vaultID = chosen.Custodian, *chosen.CustodianID
	} else {
		if savedMethod == nil || savedMethod.PspID != nil || savedMethod.CustodianID == uuid.Nil {
			return single
		}
		vaultCustodian, vaultID = savedMethod.Custodian, savedMethod.CustodianID
	}
	desc, ok := custodians.DescriptorOf(vaultCustodian)
	if !ok || desc.Bound {
		return single
	}

	mid, err := merchant.Require(ctx)
	if err != nil {
		return single
	}
	q := s.deps.db.Gen(ctx)

	// Index options by lowercase PSP key and by PSP ID.
	optByKey := make(map[string]InvoiceOption, len(options))
	optByID := make(map[uuid.UUID]InvoiceOption, len(options))
	for _, o := range options {
		optByKey[strings.ToLower(strings.TrimSpace(o.PSPKey))] = o
		optByID[o.PSPID] = o
	}

	rawOptions := []InvoiceOption{chosen}
	seenPSPs := map[uuid.UUID]bool{chosen.PSPID: true}

	addOption := func(o InvoiceOption) {
		if o.PSPID == uuid.Nil || seenPSPs[o.PSPID] {
			return
		}
		rail := models.Rail(o.Rail)
		if rail != models.RailNMI && rail != models.RailStripe {
			return
		}
		if o.Custodian != vaultCustodian || o.CustodianID == nil || *o.CustodianID != vaultID {
			return
		}
		if !desc.SupportsRail(rail) {
			return
		}
		if savedMethod != nil {
			if err := payments.MayChargeCard(ctx, q, mid.UUID(), savedMethod, o.PSPID); err != nil {
				return
			}
		}
		seenPSPs[o.PSPID] = true
		rawOptions = append(rawOptions, o)
	}

	ri := citRoutingInput(in, document)
	backupKeys := failoverKeysForInput(fc, ri)
	if len(backupKeys) > 0 {
		for _, rawKey := range backupKeys {
			key := strings.ToLower(strings.TrimSpace(rawKey))
			if key == "" {
				continue
			}
			if o, exists := optByKey[key]; exists {
				addOption(o)
				continue
			}
			// Backup PSP key may be declared only in payment_failover (not
			// in psp_routing.prefer): evaluate directly for this payable.
			if o, ok := s.resolveCITBackupOption(ctx, in, ri, key, vaultCustodian, vaultID); ok {
				addOption(o)
			}
		}
	} else {
		// Fall back to remaining card options on the same neutral vault.
		for _, o := range options {
			addOption(o)
		}
	}

	if len(rawOptions) <= 1 && !fc.CircuitBreaker.Enabled {
		return single
	}

	pspCands := make([]psphealth.Candidate, len(rawOptions))
	optLookup := make(map[uuid.UUID]InvoiceOption, len(rawOptions))
	for i, o := range rawOptions {
		pspCands[i] = psphealth.Candidate{
			PSPID: o.PSPID,
			Key:   o.PSPKey,
			Rail:  o.Rail,
		}
		optLookup[o.PSPID] = o
	}

	breakerCfg := merchantconfig.BreakerConfigOf(fc)
	filtered, skipped := filterHealthyPSPCandidates(ctx, mid.UUID(), pspCands, s.deps.breaker, breakerCfg, s.deps.pspDisarmed)
	if len(filtered.Healthy) == 0 {
		return citFailoverPlan{
			eligible:   true,
			candidates: []citFailoverCandidate{{Option: chosen}},
			skipped:    skipped,
		}
	}

	maxCands := 1 + fc.MaxHops
	outCands := make([]citFailoverCandidate, 0, min(len(filtered.Healthy), maxCands))
	for i, hc := range filtered.Healthy {
		if i >= maxCands {
			continue
		}
		outCands = append(outCands, citFailoverCandidate{
			Option:   optLookup[hc.PSPID],
			FailSafe: hc.FailSafe,
		})
	}
	return citFailoverPlan{
		eligible:   true,
		candidates: outCands,
		skipped:    skipped,
	}
}

// resolveCITBackupOption evaluates a backup PSP key named in payment_failover
// that wasn't already present in InvoiceOptions (e.g. when psp_routing only
// listed the primary PSP).
func (s *Collector) resolveCITBackupOption(
	ctx context.Context,
	in InvoicePayInput,
	ri RoutingInput,
	key string,
	vaultCustodian string,
	vaultID uuid.UUID,
) (InvoiceOption, bool) {
	if s == nil || s.railSource() == nil {
		return InvoiceOption{}, false
	}
	// Evaluate every price line to ensure the backup PSP can sell the entire payable.
	var resolved InvoiceOption
	if len(in.Prices) > 0 && len(in.Prices) == len(in.Products) {
		for i, price := range in.Prices {
			if price == nil {
				continue
			}
			lineIn := RoutingInput{Price: price, Product: in.Products[i], Mode: purchaseModeForRail(price, "")}
			target, skip := s.evaluateCandidate(ctx, lineIn, key)
			if skip != "" || target.Scope == nil {
				return InvoiceOption{}, false
			}
			rail := models.Rail(target.Rail)
			if rail != models.RailNMI && rail != models.RailStripe {
				return InvoiceOption{}, false
			}
			if in.Products[i] != nil && in.Products[i].CreditGrant != nil && price.IsRecurring() && !railsSupportsRecurringCreditGrant(rail) {
				return InvoiceOption{}, false
			}
			resolved = InvoiceOption{PSPID: target.Scope.ID, PSPKey: target.PSP, Rail: target.Rail}
		}
	} else {
		target, err := s.resolveNewPaymentTarget(ctx, key)
		if err != nil || target.Scope == nil || newPaymentsSkip(target) != "" {
			return InvoiceOption{}, false
		}
		if _, err := s.routingConfig(ctx, target); err != nil {
			return InvoiceOption{}, false
		}
		resolved = InvoiceOption{PSPID: target.Scope.ID, PSPKey: target.PSP, Rail: target.Rail}
	}
	if resolved.PSPID == uuid.Nil {
		return InvoiceOption{}, false
	}
	cust, cid, err := s.custodyOf(ctx, resolved)
	if err != nil || cust != vaultCustodian || cid == nil || *cid != vaultID {
		return InvoiceOption{}, false
	}
	resolved.Custodian = cust
	resolved.CustodianID = cid
	return resolved, true
}

func railsSupportsRecurringCreditGrant(rail models.Rail) bool {
	return rail == models.RailNMI || rail == models.RailStripe
}

type mitFailoverCandidate struct {
	PSPID                uuid.UUID
	Key                  string
	Rail                 string
	Mandate              *charge.Mandate
	NetworkTransactionID string

	FailSafe bool
}

// resolveMITFailoverCandidates resolves ordered healthy MIT-eligible backup
// PSPs for an off-session renewal or usage invoice collection on a neutral
// vault card, excluding any PSP in excludePSPs.
func resolveMITFailoverCandidates(
	ctx context.Context,
	d *db.DB,
	configuration *merchants.Service,
	breaker *psphealth.Breaker,
	pspDisarmed func(uuid.UUID) bool,
	fc *models.PaymentFailoverConfiguration,
	method gen.BillingPaymentMethod,
	sourceMandate *charge.Mandate,
	agreement charge.Agreement,
	ri RoutingInput,
	excludePSPs map[uuid.UUID]bool,
) ([]mitFailoverCandidate, []failoverSkippedPSP, error) {
	if fc == nil || !fc.Enabled || !fc.AllowMIT || configuration == nil || method.PspID != nil {
		return nil, nil, nil
	}
	custodian, ok := custodians.Of(method.Custodian)
	if !ok || custodian.Bound() {
		return nil, nil, nil
	}
	q := d.Gen(ctx)
	mid := billing.MerchantID(method.MerchantID)

	// Load all live mandates on the card once.
	cardMandates, err := q.ListLiveMandatesOfPaymentMethods(ctx, gen.ListLiveMandatesOfPaymentMethodsParams{
		MerchantID:       method.MerchantID,
		CustomerID:       method.CustomerID,
		PaymentMethodIds: []uuid.UUID{method.ID},
	})
	if err != nil {
		return nil, nil, err
	}

	// Build candidate PSP scopes on this neutral vault across all card rails the custodian reaches.
	allReachable, err := payments.RoutePSPCandidates(ctx, configuration, method)
	if err != nil {
		return nil, nil, nil
	}
	scopeByID := make(map[uuid.UUID]merchants.PSPScope, len(allReachable))
	scopeByKey := make(map[string]merchants.PSPScope, len(allReachable))
	for _, id := range allReachable {
		sc, found, serr := configuration.PSPScopeByID(ctx, mid, id)
		if serr != nil || !found || sc.Archived || !sc.Declared {
			continue
		}
		if err := payments.MayCharge(ctx, q, method, sc.ID); err != nil {
			continue
		}
		scopeByID[sc.ID] = sc
		scopeByKey[strings.ToLower(strings.TrimSpace(sc.Key))] = sc
	}

	orderedScopes := make([]merchants.PSPScope, 0, len(scopeByID))
	added := make(map[uuid.UUID]bool, len(scopeByID))
	addScope := func(sc merchants.PSPScope) {
		if sc.ID == uuid.Nil || added[sc.ID] || excludePSPs[sc.ID] {
			return
		}
		added[sc.ID] = true
		orderedScopes = append(orderedScopes, sc)
	}

	backupKeys := failoverKeysForInput(fc, ri)
	if len(backupKeys) > 0 {
		for _, rawKey := range backupKeys {
			if sc, exists := scopeByKey[strings.ToLower(strings.TrimSpace(rawKey))]; exists {
				addScope(sc)
			}
		}
	} else {
		for _, id := range allReachable {
			if sc, exists := scopeByID[id]; exists {
				addScope(sc)
			}
		}
	}

	if len(orderedScopes) == 0 {
		return nil, nil, nil
	}

	// First check MIT mandate eligibility before acquiring circuit-breaker probe tokens.
	var skipped []failoverSkippedPSP
	mitEligible := make(map[uuid.UUID]payments.MITFailoverDecision, len(orderedScopes))
	pspCands := make([]psphealth.Candidate, 0, len(orderedScopes))
	for _, sc := range orderedScopes {
		dec := payments.EvaluateMITFailover(payments.MITFailoverInput{
			Policy:        fc,
			Method:        method,
			SourceMandate: sourceMandate,
			CardMandates:  cardMandates,
			Target: payments.MITFailoverTarget{
				PSPID: sc.ID,
				Key:   sc.Key,
				Rail:  sc.Rail,
			},
			Agreement: agreement,
		})
		if !dec.Eligible {
			skipped = append(skipped, failoverSkippedPSP{
				Key:    sc.Key,
				PSPID:  sc.ID.String(),
				Rail:   sc.Rail,
				Reason: string(dec.Reason),
			})
			continue
		}
		mitEligible[sc.ID] = dec
		pspCands = append(pspCands, psphealth.Candidate{
			PSPID: sc.ID,
			Key:   sc.Key,
			Rail:  sc.Rail,
		})
	}

	if len(pspCands) == 0 {
		return nil, skipped, nil
	}

	filtered, healthSkipped := filterHealthyPSPCandidates(ctx, method.MerchantID, pspCands, breaker, merchantconfig.BreakerConfigOf(fc), pspDisarmed)
	skipped = append(skipped, healthSkipped...)

	out := make([]mitFailoverCandidate, 0, len(filtered.Healthy))
	for _, hc := range filtered.Healthy {
		dec := mitEligible[hc.PSPID]
		out = append(out, mitFailoverCandidate{
			PSPID:                hc.PSPID,
			Key:                  hc.Key,
			Rail:                 hc.Rail,
			Mandate:              dec.Mandate,
			NetworkTransactionID: dec.NetworkTransactionID,
			FailSafe:             hc.FailSafe,
		})
	}
	return out, skipped, nil
}

// resolveCITInvoiceFailoverCandidates resolves ordered healthy backup PSPs for
// a customer-present (CIT) usage invoice collection on a neutral vault card.
func resolveCITInvoiceFailoverCandidates(
	ctx context.Context,
	d *db.DB,
	configuration *merchants.Service,
	breaker *psphealth.Breaker,
	pspDisarmed func(uuid.UUID) bool,
	fc *models.PaymentFailoverConfiguration,
	method gen.BillingPaymentMethod,
	ri RoutingInput,
	excludePSPs map[uuid.UUID]bool,
) ([]mitFailoverCandidate, []failoverSkippedPSP, error) {
	if fc == nil || !fc.Enabled || configuration == nil || method.PspID != nil {
		return nil, nil, nil
	}
	custodian, ok := custodians.Of(method.Custodian)
	if !ok || custodian.Bound() {
		return nil, nil, nil
	}
	q := d.Gen(ctx)
	mid := billing.MerchantID(method.MerchantID)

	allReachable, err := payments.RoutePSPCandidates(ctx, configuration, method)
	if err != nil {
		return nil, nil, nil
	}
	scopeByID := make(map[uuid.UUID]merchants.PSPScope, len(allReachable))
	scopeByKey := make(map[string]merchants.PSPScope, len(allReachable))
	for _, id := range allReachable {
		sc, found, serr := configuration.PSPScopeByID(ctx, mid, id)
		if serr != nil || !found || sc.Archived || !sc.Declared {
			continue
		}
		if err := payments.MayCharge(ctx, q, method, sc.ID); err != nil {
			continue
		}
		scopeByID[sc.ID] = sc
		scopeByKey[strings.ToLower(strings.TrimSpace(sc.Key))] = sc
	}

	orderedScopes := make([]merchants.PSPScope, 0, len(scopeByID))
	added := make(map[uuid.UUID]bool, len(scopeByID))
	addScope := func(sc merchants.PSPScope) {
		if sc.ID == uuid.Nil || added[sc.ID] || excludePSPs[sc.ID] {
			return
		}
		added[sc.ID] = true
		orderedScopes = append(orderedScopes, sc)
	}
	if backupKeys := failoverKeysForInput(fc, ri); len(backupKeys) > 0 {
		for _, rawKey := range backupKeys {
			if sc, exists := scopeByKey[strings.ToLower(strings.TrimSpace(rawKey))]; exists {
				addScope(sc)
			}
		}
	} else {
		for _, id := range allReachable {
			if sc, exists := scopeByID[id]; exists {
				addScope(sc)
			}
		}
	}
	if len(orderedScopes) == 0 {
		return nil, nil, nil
	}
	pspCands := make([]psphealth.Candidate, len(orderedScopes))
	for i, sc := range orderedScopes {
		pspCands[i] = psphealth.Candidate{PSPID: sc.ID, Key: sc.Key, Rail: sc.Rail}
	}
	filtered, skipped := filterHealthyPSPCandidates(ctx, method.MerchantID, pspCands, breaker, merchantconfig.BreakerConfigOf(fc), pspDisarmed)
	out := make([]mitFailoverCandidate, 0, len(filtered.Healthy))
	for _, hc := range filtered.Healthy {
		out = append(out, mitFailoverCandidate{
			PSPID:    hc.PSPID,
			Key:      hc.Key,
			Rail:     hc.Rail,
			FailSafe: hc.FailSafe,
		})
	}
	return out, skipped, nil
}

// triedPSPsInGroup returns the set of PSP IDs already attempted in a failover
// chain (including currentActionID's PSP).
func triedPSPsInGroup(ctx context.Context, d *db.DB, groupID *uuid.UUID, currentPSP uuid.UUID) (map[uuid.UUID]bool, error) {
	tried := map[uuid.UUID]bool{}
	if currentPSP != uuid.Nil {
		tried[currentPSP] = true
	}
	if groupID == nil || *groupID == uuid.Nil {
		return tried, nil
	}
	rows, err := intents.NewStore(d).ListByFailoverGroup(ctx, *groupID)
	if err != nil {
		return nil, err
	}
	for _, r := range rows {
		if r.PspID != nil {
			tried[*r.PspID] = true
		}
	}
	return tried, nil
}

// advanceActionPayable atomically re-points a processing checkout session or
// invoice from prevOp to nextOp during cascading failover.
func advanceActionPayable(ctx context.Context, q *gen.Queries, merchantID uuid.UUID, sessionID, invoiceID uuid.UUID, prevOp, nextOp, nextPSP uuid.UUID, now time.Time) error {
	if sessionID != uuid.Nil {
		n, err := q.AdvanceCheckoutActionCollection(ctx, gen.AdvanceCheckoutActionCollectionParams{
			MerchantID:      merchantID,
			ID:              sessionID,
			OperationID:     nextOp,
			PspID:           nextPSP,
			PrevOperationID: prevOp,
			Now:             now,
		})
		if err == nil && n != 1 {
			return ErrNotPayable
		}
		return err
	}
	n, err := q.AdvanceInvoiceActionCollection(ctx, gen.AdvanceInvoiceActionCollectionParams{
		MerchantID:      merchantID,
		ID:              invoiceID,
		OperationID:     nextOp,
		PspID:           nextPSP,
		PrevOperationID: prevOp,
		Now:             now,
	})
	if err == nil && n != 1 {
		return invoices.ErrNotPayable
	}
	return err
}

// recordSaleSkippedEvidence attaches pre-dispatch skipped PSP metadata onto
// hop 0's result_evidence for observability without affecting execution fences.
func recordFailoverSkippedEvidence(ctx context.Context, d *db.DB, actionID uuid.UUID, skipped []failoverSkippedPSP) {
	if d == nil || actionID == uuid.Nil || len(skipped) == 0 {
		return
	}
	_, _ = intents.NewStore(d).RecordProgressIfAbsent(ctx, actionID, "failover_skipped_psps", skipped)
}
