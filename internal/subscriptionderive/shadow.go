package subscriptionderive

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/causalgraph"
	"github.com/open-rails/openrails/internal/controls"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/decline"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/modules/collection"
	"github.com/open-rails/openrails/internal/modules/merchantconfig"
)

const (
	shadowPageSize      = 500
	shadowMaxSamples    = 10
	shadowTimeTolerance = time.Second
)

// Parity mismatch category keys reported by CheckMerchantParity.
const (
	ParityCategoryStatusDiff            = "status_diff"
	ParityCategoryPeriodStartDiff       = "period_start_diff"
	ParityCategoryPeriodEndDiff         = "period_end_diff"
	ParityCategoryCancelAtPeriodEndDiff = "cancel_at_period_end_diff"
	ParityCategoryEndedAtDiff           = "ended_at_diff"
	ParityCategoryEndReasonDiff         = "end_reason_diff"
	ParityCategoryInvariantError        = "invariant_error"
)

// ParityMismatch records one field-level divergence between a stored
// billing.subscriptions row and the pure derivation output.
type ParityMismatch struct {
	SubscriptionID uuid.UUID `json:"subscription_id"`
	Rail           string    `json:"rail"`
	Policy         string    `json:"collection_policy"`
	Field          string    `json:"field"`
	Stored         string    `json:"stored"`
	Derived        string    `json:"derived"`
	Detail         string    `json:"detail,omitempty"`
}

// ParityCategorySummary aggregates mismatch count and bounded sample diffs for
// one mismatch category.
type ParityCategorySummary struct {
	Category string           `json:"category"`
	Count    int              `json:"count"`
	Samples  []ParityMismatch `json:"samples"`
}

// ParityReport summarizes a read-only shadow derivation check for one merchant.
type ParityReport struct {
	MerchantID      uuid.UUID                        `json:"merchant_id"`
	CheckedAt       time.Time                        `json:"checked_at"`
	Checked         int                              `json:"checked"`
	Matched         int                              `json:"matched"`
	Mismatched      int                              `json:"mismatched"`
	InvariantErrors int                              `json:"invariant_errors"`
	CategoryCounts  map[string]int                   `json:"category_counts"`
	Categories      map[string]ParityCategorySummary `json:"categories"`
}

func (r *ParityReport) addMismatch(category string, m ParityMismatch) {
	if r.CategoryCounts == nil {
		r.CategoryCounts = make(map[string]int)
	}
	if r.Categories == nil {
		r.Categories = make(map[string]ParityCategorySummary)
	}
	r.CategoryCounts[category]++
	sum := r.Categories[category]
	sum.Category = category
	sum.Count++
	if len(sum.Samples) < shadowMaxSamples {
		sum.Samples = append(sum.Samples, m)
	}
	r.Categories[category] = sum
}

type shadowPSPFreshness struct {
	stale         bool
	historyCursor *time.Time
}

// MerchantContext holds preloaded merchant-wide derivation inputs shared
// across batches (dunning policy, merchant controls, PSP freshness watermarks,
// and an in-memory price cadence cache).
type MerchantContext struct {
	MerchantID         uuid.UUID
	Policy             collection.Policy
	AccountingTimezone string
	Controls           MerchantControls
	pspFreshness       map[uuid.UUID]shadowPSPFreshness
	PriceCache         map[uuid.UUID]PriceCadence
}

// LoadMerchantContext loads merchant controls and PSP freshness watermarks
// once for reuse across batches. Policy defaults to collection.DefaultPolicy;
// callers with a *db.DB handle may override it via LoadDunningPolicy.
func LoadMerchantContext(ctx context.Context, q *gen.Queries, merchantID uuid.UUID, _ time.Time) (*MerchantContext, error) {
	if q == nil {
		return nil, errors.New("subscription derive: queries handle is required")
	}
	if merchantID == uuid.Nil {
		return nil, errors.New("subscription derive: merchant_id is required")
	}
	baseControls, err := shadowLoadMerchantControls(ctx, q, merchantID)
	if err != nil {
		return nil, err
	}
	pspFresh, err := shadowLoadPSPFreshness(ctx, q, merchantID)
	if err != nil {
		return nil, err
	}
	return &MerchantContext{
		MerchantID:   merchantID,
		Policy:       collection.DefaultPolicy,
		Controls:     baseControls,
		pspFreshness: pspFresh,
		PriceCache:   make(map[uuid.UUID]PriceCadence),
	}, nil
}

// SetPSPNotStale overrides PSP freshness for pspID (for example when the caller
// holds a fresh provider read for pspID through now).
func (mc *MerchantContext) SetPSPNotStale(pspID uuid.UUID) {
	if mc == nil || pspID == uuid.Nil {
		return
	}
	if mc.pspFreshness == nil {
		mc.pspFreshness = make(map[uuid.UUID]shadowPSPFreshness)
	}
	f := mc.pspFreshness[pspID]
	f.stale = false
	mc.pspFreshness[pspID] = f
}

// LoadDunningPolicy reads the merchant's configured collection policy from d,
// falling back to collection.DefaultPolicy when unset or unavailable.
func LoadDunningPolicy(ctx context.Context, d *db.DB) collection.Policy {
	if d == nil {
		return collection.DefaultPolicy
	}
	policy, _ := shadowLoadMerchantConfig(ctx, d)
	return policy
}

// ApplyMerchantConfig loads the merchant's dunning policy and accounting
// timezone onto mc in one config read.
func (mc *MerchantContext) ApplyMerchantConfig(ctx context.Context, d *db.DB) {
	if mc == nil || d == nil {
		return
	}
	mc.Policy, mc.AccountingTimezone = shadowLoadMerchantConfig(ctx, d)
}

// CheckMerchantParity keyset-paginates billing.subscriptions for merchantID
// read-only, loads primary-truth facts and observations in batches of 500, runs
// Derive + ValidateDerivedInvariants, and reports field-level diffs against the
// stored subscription rows. Pass limit <= 0 to check every subscription.
func CheckMerchantParity(ctx context.Context, d *db.DB, merchantID uuid.UUID, now time.Time, limit int) (*ParityReport, error) {
	if d == nil {
		return nil, errors.New("subscription parity: database is required")
	}
	if merchantID == uuid.Nil {
		return nil, errors.New("subscription parity: merchant_id is required")
	}
	if now.IsZero() {
		now = time.Now().UTC()
	} else {
		now = now.UTC()
	}

	report := &ParityReport{
		MerchantID:     merchantID,
		CheckedAt:      now,
		CategoryCounts: make(map[string]int),
		Categories:     make(map[string]ParityCategorySummary),
	}

	mctx := merchant.WithID(ctx, billing.MerchantID(merchantID))
	err := d.RunInMerchantConn(mctx, func(ctx context.Context) error {
		q := d.ReadGen(ctx)

		mc, err := LoadMerchantContext(ctx, q, merchantID, now)
		if err != nil {
			return err
		}
		mc.ApplyMerchantConfig(ctx, d)

		var afterID *uuid.UUID
		for {
			if limit > 0 && report.Checked >= limit {
				return nil
			}
			pageLimit := int32(shadowPageSize)
			if limit > 0 {
				rem := limit - report.Checked
				if rem < shadowPageSize {
					pageLimit = int32(rem) // #nosec G115 -- rem < 500
				}
			}

			page, err := q.ListSubscriptionDerivationPage(ctx, gen.ListSubscriptionDerivationPageParams{
				MerchantID: merchantID,
				AfterID:    afterID,
				PageLimit:  pageLimit,
			})
			if err != nil {
				return fmt.Errorf("subscription parity: list page: %w", err)
			}
			if len(page) == 0 {
				return nil
			}
			lastID := page[len(page)-1].ID
			afterID = &lastID

			active := make([]gen.BillingSubscription, 0, len(page))
			for i := range page {
				if page[i].DeletedAt != nil {
					continue
				}
				active = append(active, page[i])
			}
			if len(active) > 0 {
				inputs, err := LoadBatchInputs(ctx, q, merchantID, active, now, mc)
				if err != nil {
					return err
				}
				for i := range active {
					got := Derive(inputs[i])
					invErr := ValidateDerivedInvariants(got)
					shadowCompareSubscription(report, active[i], got, invErr)
				}
			}
			if len(page) < int(pageLimit) {
				return nil
			}
		}
	})
	if err != nil {
		return nil, err
	}
	return report, nil
}

// ExplainSubscription loads a single subscription and its primary-truth facts
// read-only, evaluates the billing causal graph, and returns both the derived
// subscription snapshot and its causal proof tree.
func ExplainSubscription(ctx context.Context, d *db.DB, merchantID, subID uuid.UUID, now time.Time) (DerivedSubscription, causalgraph.Explanation, error) {
	if d == nil {
		return DerivedSubscription{}, causalgraph.Explanation{}, errors.New("subscription explain: database is required")
	}
	if merchantID == uuid.Nil {
		return DerivedSubscription{}, causalgraph.Explanation{}, errors.New("subscription explain: merchant_id is required")
	}
	if subID == uuid.Nil {
		return DerivedSubscription{}, causalgraph.Explanation{}, errors.New("subscription explain: subscription_id is required")
	}
	if now.IsZero() {
		now = time.Now().UTC()
	} else {
		now = now.UTC()
	}

	var (
		derived DerivedSubscription
		exp     causalgraph.Explanation
	)
	mctx := merchant.WithID(ctx, billing.MerchantID(merchantID))
	err := d.RunInMerchantConn(mctx, func(ctx context.Context) error {
		q := d.ReadGen(ctx)
		sub, err := q.GetSubscriptionByID(ctx, gen.GetSubscriptionByIDParams{
			ID:         subID,
			MerchantID: merchantID,
		})
		if err != nil {
			return fmt.Errorf("subscription explain: get subscription %s: %w", subID, err)
		}
		mc, err := LoadMerchantContext(ctx, q, merchantID, now)
		if err != nil {
			return err
		}
		mc.ApplyMerchantConfig(ctx, d)
		inputs, err := LoadBatchInputs(ctx, q, merchantID, []gen.BillingSubscription{sub}, now, mc)
		if err != nil {
			return err
		}
		derived, exp = DeriveWithExplanation(inputs[0])
		return nil
	})
	if err != nil {
		return DerivedSubscription{}, causalgraph.Explanation{}, err
	}
	return derived, exp, nil
}

func shadowLoadMerchantConfig(ctx context.Context, d *db.DB) (collection.Policy, string) {
	cfg, _, err := merchantconfig.NewStore(d).Get(ctx)
	if err != nil {
		return collection.DefaultPolicy, ""
	}
	policy, err := collection.PolicyOf(cfg.DunningPolicy)
	if err != nil || len(policy.Tiers) == 0 {
		return collection.DefaultPolicy, cfg.AccountingTimezone
	}
	return policy, cfg.AccountingTimezone
}

func shadowLoadMerchantControls(ctx context.Context, q *gen.Queries, merchantID uuid.UUID) (MerchantControls, error) {
	ctrl, err := controls.Load(ctx, q, merchantID)
	if err != nil {
		return MerchantControls{}, fmt.Errorf("subscription parity: load merchant controls: %w", err)
	}
	var mc MerchantControls
	if ctrl.FirstPullCompletedAt != nil && !ctrl.FirstPullCompletedAt.IsZero() {
		mc.EvidenceFloor = ctrl.FirstPullCompletedAt.UTC()
	}
	return mc, nil
}

func shadowLoadPSPFreshness(ctx context.Context, q *gen.Queries, merchantID uuid.UUID) (map[uuid.UUID]shadowPSPFreshness, error) {
	rows, err := q.ListPSPFreshness(ctx, gen.ListPSPFreshnessParams{MerchantID: merchantID})
	if err != nil {
		return nil, fmt.Errorf("subscription parity: list psp freshness: %w", err)
	}
	out := make(map[uuid.UUID]shadowPSPFreshness, len(rows))
	for _, r := range rows {
		var cursor *time.Time
		if r.HistoryKnownFrom != nil && !r.HistoryKnownFrom.IsZero() {
			t := r.HistoryKnownFrom.UTC()
			cursor = &t
		}
		out[r.PspID] = shadowPSPFreshness{
			stale:         r.StaleSince != nil,
			historyCursor: cursor,
		}
	}
	return out, nil
}

type shadowObsKey struct {
	pspID uuid.UUID
	key   string
}

// LoadBatchInputs loads all primary-truth facts, provider schedule
// observations, invoices, payments, attempts, disputes, actions, imports, and
// price cadences for subs in set-based queries and returns one pure derivation
// Input per subscription (preserving subs order).
//
// Pass a preloaded *MerchantContext to reuse merchant controls, PSP freshness,
// dunning policy, and the price cadence cache across batches.
func LoadBatchInputs(
	ctx context.Context,
	q *gen.Queries,
	merchantID uuid.UUID,
	subs []gen.BillingSubscription,
	now time.Time,
	preloaded ...*MerchantContext,
) ([]Input, error) {
	if len(subs) == 0 {
		return nil, nil
	}
	if q == nil {
		return nil, errors.New("subscription derive: queries handle is required")
	}
	if merchantID == uuid.Nil {
		return nil, errors.New("subscription derive: merchant_id is required")
	}
	if now.IsZero() {
		now = time.Now().UTC()
	} else {
		now = now.UTC()
	}

	var mc *MerchantContext
	if len(preloaded) > 0 {
		mc = preloaded[0]
	}
	if mc == nil {
		var err error
		mc, err = LoadMerchantContext(ctx, q, merchantID, now)
		if err != nil {
			return nil, err
		}
	}
	if mc.PriceCache == nil {
		mc.PriceCache = make(map[uuid.UUID]PriceCadence)
	}
	merchantPolicy := mc.Policy
	if len(merchantPolicy.Tiers) == 0 {
		merchantPolicy = collection.DefaultPolicy
	}
	baseControls := mc.Controls
	pspFresh := mc.pspFreshness
	priceCache := mc.PriceCache

	subIDs := make([]uuid.UUID, 0, len(subs))
	keysByPSP := make(map[uuid.UUID]map[string]struct{})
	missingPrices := make(map[uuid.UUID]struct{})

	for i := range subs {
		s := &subs[i]
		subIDs = append(subIDs, s.ID)
		if s.RailSubscriptionKey != nil && *s.RailSubscriptionKey != "" {
			set := keysByPSP[s.PspID]
			if set == nil {
				set = make(map[string]struct{})
				keysByPSP[s.PspID] = set
			}
			set[*s.RailSubscriptionKey] = struct{}{}
		}
		if s.PriceID != nil {
			if _, ok := priceCache[*s.PriceID]; !ok {
				missingPrices[*s.PriceID] = struct{}{}
			}
		}
	}

	factRows, err := q.ListSubscriptionFactsBySubscriptionIDs(ctx, gen.ListSubscriptionFactsBySubscriptionIDsParams{
		MerchantID:      merchantID,
		SubscriptionIds: subIDs,
	})
	if err != nil {
		return nil, fmt.Errorf("subscription derive: list facts: %w", err)
	}
	factsBySub := make(map[uuid.UUID][]gen.ListSubscriptionFactsBySubscriptionIDsRow, len(subs))
	for i := range factRows {
		r := factRows[i]
		factsBySub[r.SubscriptionID] = append(factsBySub[r.SubscriptionID], r)
		if r.PriceID != nil {
			if _, ok := priceCache[*r.PriceID]; !ok {
				missingPrices[*r.PriceID] = struct{}{}
			}
		}
	}

	obsByKey := make(map[shadowObsKey][]gen.ListProviderScheduleObservationsByKeysRow)
	for pspID, keySet := range keysByPSP {
		keys := make([]string, 0, len(keySet))
		for k := range keySet {
			keys = append(keys, k)
		}
		slices.Sort(keys)
		obsRows, err := q.ListProviderScheduleObservationsByKeys(ctx, gen.ListProviderScheduleObservationsByKeysParams{
			MerchantID:           merchantID,
			PspID:                pspID,
			RailSubscriptionKeys: keys,
		})
		if err != nil {
			return nil, fmt.Errorf("subscription derive: list schedule observations for psp %s: %w", pspID, err)
		}
		for i := range obsRows {
			r := obsRows[i]
			if r.RailSubscriptionKey == nil {
				continue
			}
			k := shadowObsKey{pspID: r.PspID, key: *r.RailSubscriptionKey}
			obsByKey[k] = append(obsByKey[k], r)
		}
	}

	invRows, err := q.ListSubscriptionInvoicesForDerivation(ctx, gen.ListSubscriptionInvoicesForDerivationParams{
		MerchantID:      merchantID,
		SubscriptionIds: subIDs,
	})
	if err != nil {
		return nil, fmt.Errorf("subscription derive: list invoices: %w", err)
	}
	invsBySub := make(map[uuid.UUID][]gen.ListSubscriptionInvoicesForDerivationRow, len(subs))
	for i := range invRows {
		r := invRows[i]
		if r.SubscriptionID != nil {
			invsBySub[*r.SubscriptionID] = append(invsBySub[*r.SubscriptionID], r)
		}
	}

	payRows, err := q.ListSubscriptionPaymentsForDerivation(ctx, gen.ListSubscriptionPaymentsForDerivationParams{
		MerchantID:      merchantID,
		SubscriptionIds: subIDs,
	})
	if err != nil {
		return nil, fmt.Errorf("subscription derive: list payments: %w", err)
	}
	paysBySub := make(map[uuid.UUID][]gen.ListSubscriptionPaymentsForDerivationRow, len(subs))
	for i := range payRows {
		r := payRows[i]
		if r.SubscriptionID != nil {
			paysBySub[*r.SubscriptionID] = append(paysBySub[*r.SubscriptionID], r)
		}
	}

	attRows, err := q.ListSubscriptionAttemptsForDerivation(ctx, gen.ListSubscriptionAttemptsForDerivationParams{
		MerchantID:      merchantID,
		SubscriptionIds: subIDs,
	})
	if err != nil {
		return nil, fmt.Errorf("subscription derive: list attempts: %w", err)
	}
	attsBySub := make(map[uuid.UUID][]gen.ListSubscriptionAttemptsForDerivationRow, len(subs))
	for i := range attRows {
		r := attRows[i]
		if r.SubscriptionID != nil {
			attsBySub[*r.SubscriptionID] = append(attsBySub[*r.SubscriptionID], r)
		}
	}

	dispRows, err := q.ListSubscriptionDisputesForDerivation(ctx, gen.ListSubscriptionDisputesForDerivationParams{
		MerchantID:      merchantID,
		SubscriptionIds: subIDs,
	})
	if err != nil {
		return nil, fmt.Errorf("subscription derive: list disputes: %w", err)
	}
	dispsBySub := make(map[uuid.UUID][]gen.ListSubscriptionDisputesForDerivationRow, len(subs))
	for i := range dispRows {
		r := dispRows[i]
		dispsBySub[r.SubscriptionID] = append(dispsBySub[r.SubscriptionID], r)
	}

	actRows, err := q.ListSubscriptionActionsForDerivation(ctx, gen.ListSubscriptionActionsForDerivationParams{
		MerchantID:      merchantID,
		SubscriptionIds: subIDs,
	})
	if err != nil {
		return nil, fmt.Errorf("subscription derive: list actions: %w", err)
	}
	actsBySub := make(map[uuid.UUID][]gen.ListSubscriptionActionsForDerivationRow, len(subs))
	for i := range actRows {
		r := actRows[i]
		if r.SubscriptionID != nil {
			actsBySub[*r.SubscriptionID] = append(actsBySub[*r.SubscriptionID], r)
		}
	}

	impRows, err := q.ListSubscriptionImportsForDerivation(ctx, gen.ListSubscriptionImportsForDerivationParams{
		MerchantID:      merchantID,
		SubscriptionIds: subIDs,
	})
	if err != nil {
		return nil, fmt.Errorf("subscription derive: list imports: %w", err)
	}
	impsBySub := make(map[uuid.UUID][]gen.ListSubscriptionImportsForDerivationRow, len(subs))
	for i := range impRows {
		r := impRows[i]
		impsBySub[r.SubscriptionID] = append(impsBySub[r.SubscriptionID], r)
	}

	if len(missingPrices) > 0 {
		ids := make([]uuid.UUID, 0, len(missingPrices))
		for id := range missingPrices {
			ids = append(ids, id)
		}
		prices, err := q.ListPricesByIDs(ctx, gen.ListPricesByIDsParams{
			MerchantID: merchantID,
			Ids:        ids,
		})
		if err != nil {
			return nil, fmt.Errorf("subscription derive: list prices: %w", err)
		}
		for i := range prices {
			p := prices[i]
			priceCache[p.ID] = PriceCadence{
				PriceID:               p.ID,
				ProductID:             p.ProductID,
				CycleHours:            shadowInt32Val(p.BillingIntervalHours),
				CycleMonths:           shadowInt32Val(p.BillingIntervalMonths),
				AccessDurationHours:   shadowIntPtrFromInt32(p.AccessDurationHours),
				ProviderAccessDefault: p.ProviderAccessDefault,
			}
		}
	}

	var (
		locationByCustomer map[uuid.UUID]gen.ListCustomerLocationHintsRow
		pmDetailsByID      map[uuid.UUID][]byte
	)
	custIDSet := make(map[uuid.UUID]struct{}, len(subs))
	pmIDSet := make(map[uuid.UUID]struct{})
	for i := range subs {
		if subs[i].CustomerID != uuid.Nil {
			custIDSet[subs[i].CustomerID] = struct{}{}
		}
		if subs[i].PaymentMethodID != nil && *subs[i].PaymentMethodID != uuid.Nil {
			pmIDSet[*subs[i].PaymentMethodID] = struct{}{}
		}
	}
	if len(custIDSet) > 0 {
		custIDs := make([]uuid.UUID, 0, len(custIDSet))
		for id := range custIDSet {
			custIDs = append(custIDs, id)
		}
		hints, herr := q.ListCustomerLocationHints(ctx, gen.ListCustomerLocationHintsParams{
			MerchantID:  merchantID,
			CustomerIds: custIDs,
		})
		if herr != nil {
			return nil, fmt.Errorf("subscription derive: list customer location hints: %w", herr)
		}
		locationByCustomer = make(map[uuid.UUID]gen.ListCustomerLocationHintsRow, len(hints))
		for i := range hints {
			locationByCustomer[hints[i].CustomerID] = hints[i]
		}
	}
	if len(pmIDSet) > 0 {
		pmIDs := make([]uuid.UUID, 0, len(pmIDSet))
		for id := range pmIDSet {
			pmIDs = append(pmIDs, id)
		}
		pms, perr := q.ListPaymentMethodBillingDetailsByIDs(ctx, gen.ListPaymentMethodBillingDetailsByIDsParams{
			MerchantID: merchantID,
			Ids:        pmIDs,
		})
		if perr != nil {
			return nil, fmt.Errorf("subscription derive: list payment method billing details: %w", perr)
		}
		pmDetailsByID = make(map[uuid.UUID][]byte, len(pms))
		for i := range pms {
			pmDetailsByID[pms[i].ID] = pms[i].BillingDetails
		}
	}

	inputs := make([]Input, len(subs))
	for i := range subs {
		s := subs[i]
		var obsRows []gen.ListProviderScheduleObservationsByKeysRow
		if s.RailSubscriptionKey != nil && *s.RailSubscriptionKey != "" {
			obsRows = obsByKey[shadowObsKey{pspID: s.PspID, key: *s.RailSubscriptionKey}]
		}
		if len(obsRows) == 0 && s.RailSubscriptionID != nil && *s.RailSubscriptionID != "" && s.PspID != uuid.Nil {
			ps, perr := q.GetProviderSchedule(ctx, gen.GetProviderScheduleParams{
				MerchantID:         merchantID,
				PspID:              s.PspID,
				Rail:               s.Rail,
				RailSubscriptionID: *s.RailSubscriptionID,
			})
			if perr == nil {
				psKey := ps.RailSubscriptionKey
				obsRows = []gen.ListProviderScheduleObservationsByKeysRow{{
					ID:                  uuid.NewSHA1(uuid.NameSpaceOID, []byte("provider_schedule:"+ps.PspID.String()+":"+ps.Rail+":"+ps.RailSubscriptionID)),
					PspID:               ps.PspID,
					Rail:                ps.Rail,
					RailSubscriptionID:  ps.RailSubscriptionID,
					RailSubscriptionKey: &psKey,
					Status:              ps.Status,
					RawStatus:           ps.RawStatus,
					RemoteCustomerRef:   ps.RemoteCustomerRef,
					RemotePlanID:        ps.RemotePlanID,
					RemoteItemCount:     ps.RemoteItemCount,
					Amount:              ps.Amount,
					RawAmount:           ps.RawAmount,
					Currency:            ps.Currency,
					IntervalDays:        ps.IntervalDays,
					IntervalMonths:      ps.IntervalMonths,
					PeriodStartsAt:      ps.PeriodStartsAt,
					NextBillingAt:       ps.NextBillingAt,
					LastBilledAt:        ps.LastBilledAt,
					StartedAt:           ps.StartedAt,
					CanceledAt:          ps.CanceledAt,
					EndReason:           ps.EndReason,
					ObservedAt:          ps.ObservedAt,
					ObservationSource:   ps.ObservationSource,
				}}
			} else if !errors.Is(perr, pgx.ErrNoRows) {
				return nil, fmt.Errorf("subscription derive: fallback provider schedule for %s: %w", s.ID, perr)
			}
		}
		inputs[i] = shadowBuildInput(
			s,
			now,
			merchantPolicy,
			baseControls,
			pspFresh[s.PspID],
			priceCache,
			factsBySub[s.ID],
			obsRows,
			invsBySub[s.ID],
			paysBySub[s.ID],
			attsBySub[s.ID],
			dispsBySub[s.ID],
			actsBySub[s.ID],
			impsBySub[s.ID],
		)
		inputs[i].RetryTimezone = resolveSubRetryTimezone(s, locationByCustomer, pmDetailsByID, mc.AccountingTimezone)
	}
	return inputs, nil
}

func resolveSubRetryTimezone(
	sub gen.BillingSubscription,
	locationByCustomer map[uuid.UUID]gen.ListCustomerLocationHintsRow,
	pmDetailsByID map[uuid.UUID][]byte,
	merchantTimezone string,
) string {
	var inputs []collection.LocationInput
	if sub.PaymentMethodID != nil && *sub.PaymentMethodID != uuid.Nil {
		if raw := pmDetailsByID[*sub.PaymentMethodID]; len(raw) > 0 {
			if loc, ok := collection.LocationInputFromBillingDetails(raw); ok {
				inputs = append(inputs, loc)
			}
		}
	}
	if hint, ok := locationByCustomer[sub.CustomerID]; ok {
		if sub.PaymentMethodID == nil || hint.DefaultPaymentMethodID == nil || *hint.DefaultPaymentMethodID != *sub.PaymentMethodID {
			if loc, ok := collection.LocationInputFromBillingDetails(hint.DefaultPmBillingDetails); ok {
				inputs = append(inputs, loc)
			}
		}
		if loc, ok := collection.LocationInputFromAddressJSON(hint.CustomerTaxAddress); ok {
			inputs = append(inputs, loc)
		}
		if loc, ok := collection.LocationInputFromAddressJSON(hint.CustomerDefaultAddress); ok {
			inputs = append(inputs, loc)
		}
	}
	_, zone := collection.ResolveLocation(inputs, merchantTimezone)
	return zone
}

func shadowBuildInput(
	sub gen.BillingSubscription,
	now time.Time,
	merchantPolicy collection.Policy,
	baseControls MerchantControls,
	fresh shadowPSPFreshness,
	priceCache map[uuid.UUID]PriceCadence,
	factRows []gen.ListSubscriptionFactsBySubscriptionIDsRow,
	obsRows []gen.ListProviderScheduleObservationsByKeysRow,
	invRows []gen.ListSubscriptionInvoicesForDerivationRow,
	payRows []gen.ListSubscriptionPaymentsForDerivationRow,
	attRows []gen.ListSubscriptionAttemptsForDerivationRow,
	dispRows []gen.ListSubscriptionDisputesForDerivationRow,
	actRows []gen.ListSubscriptionActionsForDerivationRow,
	impRows []gen.ListSubscriptionImportsForDerivationRow,
) Input {
	policy := merchantPolicy
	if models.CollectionPolicy(sub.CollectionPolicy) == models.CollectionPolicyProvider {
		policy = collection.DefaultPolicy
	}

	ctrl := baseControls
	ctrl.PSPStale = fresh.stale
	ctrl.HistoryCursor = fresh.historyCursor
	if models.Rail(sub.Rail) == models.RailNMI {
		ctrl.DeferredDeleteCoolingOff = 24 * time.Hour
	}
	for i := range actRows {
		if actRows[i].IntentType == "nmi_schedule_takeover" {
			switch actRows[i].Status {
			case "pending", "in_flight", "unknown_needs_verify", "failed_retryable":
				ctrl.TakeoverInFlight = true
			}
		}
	}

	activeCadence := PriceCadence{
		ProductID:             sub.ProductID,
		AccessDurationHours:   shadowIntPtrFromInt32(sub.AccessDurationHoursSnapshot),
		ProviderAccessDefault: sub.ProviderAccessDefaultSnapshot,
	}
	if sub.PriceID != nil {
		if pc, ok := priceCache[*sub.PriceID]; ok {
			activeCadence.PriceID = pc.PriceID
			if pc.ProductID != uuid.Nil {
				activeCadence.ProductID = pc.ProductID
			}
			activeCadence.CycleHours = pc.CycleHours
			activeCadence.CycleMonths = pc.CycleMonths
		} else {
			activeCadence.PriceID = *sub.PriceID
		}
	}

	payments, reversedInvoices := shadowDecodePayments(payRows)
	invoices := shadowDecodeInvoices(invRows, reversedInvoices)
	facts := shadowDecodeFacts(factRows)
	observations := shadowDecodeObservations(obsRows, fresh)
	attempts := shadowDecodeAttempts(attRows)
	disputes := shadowDecodeDisputes(dispRows)
	actions := shadowDecodeActions(actRows)
	importBooks := shadowDecodeImports(impRows)

	facts = appendSynthesizedRawRowBaseline(sub, facts, invoices, attempts)
	facts = appendSynthesizedPendingChange(sub, facts)

	return Input{
		SubscriptionID:     sub.ID,
		MerchantID:         sub.MerchantID,
		CustomerID:         sub.CustomerID,
		PspID:              sub.PspID,
		Rail:               models.Rail(sub.Rail),
		CollectionPolicy:   models.CollectionPolicy(sub.CollectionPolicy),
		RailSubscriptionID: shadowStrVal(sub.RailSubscriptionID),
		CreatedAt:          sub.CreatedAt.UTC(),
		Now:                now.UTC(),
		Policy:             policy,
		PriceCadence:       activeCadence,
		PriceCadences:      priceCache,
		Controls:           ctrl,
		Facts:              facts,
		Observations:       observations,
		Invoices:           invoices,
		Payments:           payments,
		Attempts:           attempts,
		Disputes:           disputes,
		ImportBooks:        importBooks,
		Actions:            actions,
	}
}

// appendSynthesizedRawRowBaseline provides a deterministic baseline for
// subscriptions seeded directly via SQL (with neither opening_agreement nor
// import_declared facts). It never manufactures a PaidSpan from a premature
// NMI current_period_ends_at when an unpaid decline exists.
func appendSynthesizedRawRowBaseline(
	sub gen.BillingSubscription,
	facts []Fact,
	invoices []InvoiceFact,
	attempts []AttemptFact,
) []Fact {
	hasOpening := false
	hasProviderRead := false
	hasTerms := false
	hasCancel := false
	hasResumed := false
	for i := range facts {
		switch facts[i].Type {
		case FactOpeningAgreement, FactImportDeclared:
			hasOpening = true
		case FactProviderReadSettled:
			if facts[i].ProviderRead == nil || !facts[i].ProviderRead.StartOnly {
				hasProviderRead = true
			}
		case FactProviderTermsObserved:
			hasTerms = true
		case FactCancelRequested:
			if facts[i].Cancel == nil || !facts[i].Cancel.ReasonOnly {
				hasCancel = true
			}
		case FactCollectionResumed:
			hasResumed = true
		}
	}
	if hasOpening {
		return facts
	}

	hasFailedAttempt := false
	for i := range attempts {
		if attempts[i].Kind != "verify" && attempts[i].Outcome != "approved" {
			hasFailedAttempt = true
			break
		}
	}

	effAt := sub.CreatedAt.UTC()
	if sub.StartedAt != nil && !sub.StartedAt.IsZero() {
		effAt = sub.StartedAt.UTC()
	}

	var periodStart, periodEnd *time.Time
	policy := models.CollectionPolicy(sub.CollectionPolicy)
	if !(policy == models.CollectionPolicyNMISchedule && hasFailedAttempt) {
		periodStart = cloneTimePtr(sub.CurrentPeriodStartsAt)
		periodEnd = cloneTimePtr(sub.CurrentPeriodEndsAt)
	}

	var priceID uuid.UUID
	if sub.PriceID != nil {
		priceID = *sub.PriceID
	}

	out := make([]Fact, 0, len(facts)+4)
	out = append(out, Fact{
		ID:          uuid.NewSHA1(uuid.NameSpaceOID, []byte("raw_opening:"+sub.ID.String())),
		Type:        FactOpeningAgreement,
		EffectiveAt: effAt,
		ObservedAt:  sub.CreatedAt.UTC(),
		Source:      "system",
		Opening: &OpeningAgreementPayload{
			CollectionPolicy:              policy,
			Rail:                          models.Rail(sub.Rail),
			RailSubscriptionID:            shadowStrVal(sub.RailSubscriptionID),
			PriceID:                       priceID,
			ProductID:                     sub.ProductID,
			Quantity:                      shadowIntPtrFromInt32(sub.Quantity),
			PeriodStart:                   periodStart,
			PeriodEnd:                     periodEnd,
			CalendarAnchorAt:              cloneTimePtr(sub.CalendarAnchorAt),
			AccessDurationHoursSnapshot:   shadowIntPtrFromInt32(sub.AccessDurationHoursSnapshot),
			ProviderAccessDefaultSnapshot: sub.ProviderAccessDefaultSnapshot,
			PaymentMethodID:               cloneUUIDPtr(sub.PaymentMethodID),
			AwaitingMethod:                sub.Status == string(models.StatusPastDue) && len(attempts) == 0 && len(invoices) == 0 && policy == models.CollectionPolicyEngine,
		},
	})

	if !hasProviderRead && sub.ProviderReadAt != nil && !sub.ProviderReadAt.IsZero() {
		pr := sub.ProviderReadAt.UTC()
		out = append(out, Fact{
			ID:          uuid.NewSHA1(uuid.NameSpaceOID, []byte("raw_provider_read:"+sub.ID.String())),
			Type:        FactProviderReadSettled,
			EffectiveAt: pr,
			ObservedAt:  pr,
			Source:      "provider",
			ProviderRead: &ProviderReadPayload{
				ReadAt:    pr,
				StartedAt: cloneTimePtr(sub.StartedAt),
			},
		})
	}

	if !hasTerms && sub.TermsSource != nil && *sub.TermsSource != "" && sub.TermsPriceID != nil {
		var anchorAt, dueAt time.Time
		if sub.TermsAnchorAt != nil {
			anchorAt = sub.TermsAnchorAt.UTC()
		}
		if sub.TermsDueAt != nil {
			dueAt = sub.TermsDueAt.UTC()
		}
		tEff := effAt
		if !anchorAt.IsZero() {
			tEff = anchorAt
		}
		out = append(out, Fact{
			ID:          uuid.NewSHA1(uuid.NameSpaceOID, []byte("raw_terms:"+sub.ID.String())),
			Type:        FactProviderTermsObserved,
			EffectiveAt: tEff,
			ObservedAt:  tEff,
			Source:      "provider",
			Terms: &ProviderTermsPayload{
				Source:   *sub.TermsSource,
				PriceID:  *sub.TermsPriceID,
				Amount:   shadowInt64Val(sub.TermsAmount),
				Currency: shadowStrVal(sub.TermsCurrency),
				Hours:    shadowInt32Val(sub.TermsCadenceHours),
				Months:   shadowInt32Val(sub.TermsCadenceMonths),
				AnchorAt: anchorAt,
				DueAt:    dueAt,
			},
		})
	}

	if !hasCancel && (sub.Status == string(models.StatusEnded) || sub.CancelAtPeriodEnd) {
		er := models.EndReasonUnknown
		if sub.EndReason != nil && *sub.EndReason != "" {
			er = models.EndReason(*sub.EndReason)
		}
		cEff := sub.UpdatedAt.UTC()
		if sub.CanceledAt != nil && !sub.CanceledAt.IsZero() {
			cEff = sub.CanceledAt.UTC()
		} else if sub.EndedAt != nil && !sub.EndedAt.IsZero() {
			cEff = sub.EndedAt.UTC()
		}
		endedAfterCancel := sub.CanceledAt != nil && !sub.CanceledAt.IsZero() &&
			sub.EndedAt != nil && !sub.EndedAt.IsZero() && sub.EndedAt.UTC().After(sub.CanceledAt.UTC())
		imm := !sub.CancelAtPeriodEnd && !endedAfterCancel && (er == models.EndReasonChargeback ||
			(sub.EndedAt != nil && (sub.CurrentPeriodEndsAt == nil || !sub.EndedAt.After(*sub.CurrentPeriodEndsAt))))
		out = append(out, Fact{
			ID:          uuid.NewSHA1(uuid.NameSpaceOID, []byte("raw_cancel:"+sub.ID.String())),
			Type:        FactCancelRequested,
			EffectiveAt: cEff,
			ObservedAt:  cEff,
			Source:      "system",
			Cancel: &CancelRequestPayload{
				Reason:     er,
				Immediate:  imm,
				CanceledAt: cloneTimePtr(sub.CanceledAt),
				EndedAt:    cloneTimePtr(sub.EndedAt),
			},
		})
	}

	if !hasResumed {
		for i := range invoices {
			inv := invoices[i]
			if inv.Status == "open" && inv.BillKind == "renewal" && inv.PeriodStartsAt != nil && inv.DunningResumedAt != nil {
				resumedAt := inv.DunningResumedAt.UTC()
				out = append(out, Fact{
					ID:          uuid.NewSHA1(uuid.NameSpaceOID, []byte("raw_resumed:"+inv.ID.String())),
					Type:        FactCollectionResumed,
					EffectiveAt: resumedAt,
					ObservedAt:  resumedAt,
					Source:      "system",
					CollectionResumed: &CollectionResumedPayload{
						Due:       inv.PeriodStartsAt.UTC(),
						ResumedAt: &resumedAt,
					},
				})
			}
		}
	}

	out = append(out, facts...)
	return out
}

// appendSynthesizedPendingChange preserves a pending_* scheduled change written
// directly on the subscription row when no scheduled-change fact exists at or
// after pending_at.
func appendSynthesizedPendingChange(sub gen.BillingSubscription, facts []Fact) []Fact {
	if sub.PendingPriceID == nil || sub.PendingEffectiveAt == nil {
		return facts
	}
	pendingAt := sub.UpdatedAt.UTC()
	if sub.PendingAt != nil && !sub.PendingAt.IsZero() {
		pendingAt = sub.PendingAt.UTC()
	}
	for i := range facts {
		switch facts[i].Type {
		case FactScheduledChangeSet, FactScheduledChangeApplied, FactScheduledChangeCanceled:
			if !facts[i].EffectiveAt.UTC().Before(pendingAt) {
				return facts
			}
		}
	}
	var fromPrice uuid.UUID
	if sub.PendingFromPriceID != nil {
		fromPrice = *sub.PendingFromPriceID
	} else if sub.PriceID != nil {
		fromPrice = *sub.PriceID
	}
	out := make([]Fact, 0, len(facts)+1)
	out = append(out, facts...)
	out = append(out, Fact{
		ID:          uuid.NewSHA1(uuid.NameSpaceOID, []byte("raw_pending:"+sub.ID.String()+":"+pendingAt.Format(time.RFC3339Nano))),
		Type:        FactScheduledChangeSet,
		EffectiveAt: pendingAt,
		ObservedAt:  pendingAt,
		Source:      "system",
		ScheduledChange: &ScheduledChangePayload{
			FromPriceID: fromPrice,
			PriceID:     *sub.PendingPriceID,
			Quantity:    shadowIntPtrFromInt32(sub.PendingQuantity),
			EffectiveAt: sub.PendingEffectiveAt.UTC(),
			CreatedAt:   pendingAt,
		},
	})
	return out
}

func shadowDecodeFacts(rows []gen.ListSubscriptionFactsBySubscriptionIDsRow) []Fact {
	out := make([]Fact, 0, len(rows))
	hasExplicitProviderRead := false
	for i := range rows {
		if FactType(rows[i].FactType) == FactProviderReadSettled {
			var raw map[string]json.RawMessage
			if len(rows[i].Payload) > 0 {
				_ = json.Unmarshal(rows[i].Payload, &raw)
			}
			if !shadowJSONBool(raw, "start_only") {
				hasExplicitProviderRead = true
				break
			}
		}
	}
	for i := range rows {
		r := rows[i]
		f := Fact{
			ID:          r.ID,
			Type:        FactType(r.FactType),
			EffectiveAt: r.EffectiveAt.UTC(),
			ObservedAt:  r.ObservedAt.UTC(),
			Source:      r.Source,
		}
		var raw map[string]json.RawMessage
		if len(r.Payload) > 0 {
			_ = json.Unmarshal(r.Payload, &raw)
		}

		switch f.Type {
		case FactOpeningAgreement:
			p := &OpeningAgreementPayload{
				CollectionPolicy:              models.CollectionPolicy(shadowJSONString(raw, "collection_policy")),
				Rail:                          models.Rail(shadowJSONString(raw, "rail")),
				RailSubscriptionID:            shadowJSONString(raw, "rail_subscription_id"),
				PriceID:                       shadowJSONUUID(raw, "price_id", r.PriceID),
				ProductID:                     shadowJSONUUID(raw, "product_id", r.ProductID),
				Quantity:                      shadowJSONIntPtr(raw, "quantity"),
				PeriodStart:                   shadowJSONTimePtr(raw, "current_period_starts_at", "period_start"),
				PeriodEnd:                     shadowJSONTimePtr(raw, "current_period_ends_at", "period_end"),
				CalendarAnchorAt:              shadowJSONTimePtr(raw, "calendar_anchor_at"),
				AccessDurationHoursSnapshot:   shadowJSONIntPtr(raw, "access_duration_hours_snapshot"),
				ProviderAccessDefaultSnapshot: shadowJSONBool(raw, "provider_access_default_snapshot"),
				PaymentMethodID:               shadowJSONUUIDPtr(raw, "payment_method_id", r.PaymentMethodID),
				AwaitingMethod:                shadowJSONBool(raw, "awaiting_method"),
			}
			f.Opening = p
			// Migration 0009 stores pre-existing provider_read_at on the opening_agreement payload.
			if !hasExplicitProviderRead {
				if pr := shadowJSONTimePtr(raw, "provider_read_at"); pr != nil {
					out = append(out, Fact{
						ID:          r.ID,
						Type:        FactProviderReadSettled,
						EffectiveAt: *pr,
						ObservedAt:  r.ObservedAt.UTC(),
						Source:      r.Source,
						ProviderRead: &ProviderReadPayload{
							ReadAt:    *pr,
							StartedAt: shadowJSONTimePtr(raw, "started_at"),
						},
					})
				}
			}

		case FactImportDeclared:
			f.ImportDecl = &ImportDeclaredPayload{
				CollectionPolicy:              models.CollectionPolicy(shadowJSONString(raw, "collection_policy")),
				Rail:                          models.Rail(shadowJSONString(raw, "rail")),
				RailSubscriptionID:            shadowJSONString(raw, "rail_subscription_id"),
				PriceID:                       shadowJSONUUID(raw, "price_id", r.PriceID),
				ProductID:                     shadowJSONUUID(raw, "product_id", r.ProductID),
				AccessDurationHoursSnapshot:   shadowJSONIntPtr(raw, "access_duration_hours_snapshot"),
				ProviderAccessDefaultSnapshot: shadowJSONBoolPtr(raw, "provider_access_default_snapshot"),
				Status:                        models.SubscriptionStatus(shadowJSONString(raw, "status")),
				StartedAt:                     shadowJSONTimePtr(raw, "started_at"),
				PeriodStart:                   shadowJSONTimePtr(raw, "current_period_starts_at", "period_start"),
				PeriodEnd:                     shadowJSONTimePtr(raw, "current_period_ends_at", "period_end"),
				CanceledAt:                    shadowJSONTimePtr(raw, "canceled_at"),
				EndedAt:                       shadowJSONTimePtr(raw, "ended_at"),
				EndReason:                     shadowEndReasonPtr(r.EndReason, shadowJSONString(raw, "end_reason")),
				CancelAtPeriodEnd:             shadowJSONBool(raw, "cancel_at_period_end"),
			}

		case FactProviderReadSettled:
			readAt := r.EffectiveAt.UTC()
			if t := shadowJSONTimePtr(raw, "read_at"); t != nil {
				readAt = *t
			}
			f.ProviderRead = &ProviderReadPayload{
				ReadAt:                 readAt,
				StartedAt:              shadowJSONTimePtr(raw, "started_at"),
				StartOnly:              shadowJSONBool(raw, "start_only"),
				HasTransactionCoverage: shadowJSONBool(raw, "has_transaction_coverage"),
				TransactionWindowSince: shadowJSONTimePtr(raw, "transaction_window_since"),
			}

		case FactProviderTermsObserved:
			f.Terms = &ProviderTermsPayload{
				Source:   shadowJSONString(raw, "source"),
				PriceID:  shadowJSONUUID(raw, "price_id", r.PriceID),
				Amount:   shadowJSONInt64(raw, "amount"),
				Currency: shadowJSONString(raw, "currency"),
				Hours:    shadowJSONInt(raw, "hours"),
				Months:   shadowJSONInt(raw, "months"),
				AnchorAt: shadowJSONTime(raw, "anchor_at"),
				DueAt:    shadowJSONTime(raw, "due_at"),
			}

		case FactPlanChanged:
			f.PlanChange = &PlanChangePayload{
				PriceID:                       shadowJSONUUID(raw, "price_id", r.PriceID),
				ProductID:                     shadowJSONUUID(raw, "product_id", r.ProductID),
				Quantity:                      shadowJSONIntPtr(raw, "quantity"),
				CalendarAnchorAt:              shadowJSONTimePtr(raw, "calendar_anchor_at"),
				AccessDurationHoursSnapshot:   shadowJSONIntPtr(raw, "access_duration_hours_snapshot"),
				ProviderAccessDefaultSnapshot: shadowJSONBool(raw, "provider_access_default_snapshot"),
				Prorated:                      shadowJSONBool(raw, "prorated"),
				PeriodStart:                   shadowJSONTimePtr(raw, "period_start", "current_period_starts_at"),
				PeriodEnd:                     shadowJSONTimePtr(raw, "period_end", "current_period_ends_at"),
			}

		case FactScheduledChangeSet, FactScheduledChangeApplied:
			f.ScheduledChange = &ScheduledChangePayload{
				FromPriceID:                   shadowJSONUUID(raw, "from_price_id", nil),
				PriceID:                       shadowJSONUUID(raw, "price_id", r.PriceID),
				ProductID:                     shadowJSONUUID(raw, "product_id", r.ProductID),
				PublicPriceID:                 billing.PriceID(shadowJSONString(raw, "public_price_id")),
				Quantity:                      shadowJSONIntPtr(raw, "quantity"),
				EffectiveAt:                   shadowJSONTime(raw, "effective_at"),
				CreatedAt:                     shadowJSONTime(raw, "created_at"),
				Source:                        billing.ScheduledChangeSource(shadowJSONString(raw, "source")),
				PriceMigrationID:              shadowJSONUUIDPtr(raw, "price_migration_id", nil),
				CalendarAnchorAt:              shadowJSONTimePtr(raw, "calendar_anchor_at"),
				AccessDurationHoursSnapshot:   shadowJSONIntPtr(raw, "access_duration_hours_snapshot"),
				ProviderAccessDefaultSnapshot: shadowJSONBool(raw, "provider_access_default_snapshot"),
			}

		case FactCancelRequested:
			er := models.EndReasonUnknown
			if p := shadowEndReasonPtr(r.EndReason, shadowJSONString(raw, "reason")); p != nil {
				er = *p
			}
			imm := shadowJSONBool(raw, "immediate")
			if r.Immediate != nil {
				imm = *r.Immediate
			}
			cancelReason := shadowJSONString(raw, "cancel_reason")
			if cancelReason == "" && r.Reason != nil {
				cancelReason = *r.Reason
			}
			f.Cancel = &CancelRequestPayload{
				Reason:              er,
				Immediate:           imm,
				CancelReason:        cancelReason,
				ProviderPaidThrough: shadowJSONTimePtr(raw, "provider_paid_through"),
				CanceledAt:          shadowJSONTimePtr(raw, "canceled_at"),
				EndedAt:             shadowJSONTimePtr(raw, "ended_at"),
				ReasonOnly:          shadowJSONBool(raw, "reason_only"),
				OverwriteImport:     shadowJSONBool(raw, "overwrite_import"),
				HistoricalBackfill:  r.DedupeKey == "migration:0009:cancel",
			}

		case FactReinstateRequested:
			ps := shadowJSONTime(raw, "period_start")
			pe := shadowJSONTime(raw, "period_end")
			f.Reinstate = &ReinstatePayload{
				PeriodStart: ps,
				PeriodEnd:   pe,
			}

		case FactPaymentMethodUpdated:
			pmID := shadowJSONUUIDPtr(raw, "payment_method_id", r.PaymentMethodID)
			replaced := shadowJSONBool(raw, "replaced")
			clearPM := shadowJSONBool(raw, "clear") || (pmID == nil && !replaced)
			f.PaymentMethod = &PaymentMethodPayload{
				PaymentMethodID:    pmID,
				Replaced:           replaced,
				Clear:              clearPM,
				ScheduleReadbackID: shadowJSONUUID(raw, "schedule_readback_id", nil),
			}

		case FactCardAdviceObserved:
			reason := shadowJSONString(raw, "reason")
			if reason == "" && r.Reason != nil {
				reason = *r.Reason
			}
			f.CardAdvice = &CardAdvicePayload{
				Reason: billing.DeclineReason(reason),
			}

		case FactRenewalSkipped:
			f.RenewalSkipped = &RenewalSkippedPayload{
				PeriodStart: shadowJSONTime(raw, "period_start"),
			}

		case FactCollectionResumed:
			f.CollectionResumed = &CollectionResumedPayload{
				PeriodStart: shadowJSONTime(raw, "period_start"),
				Due:         shadowJSONTime(raw, "due"),
				ResumedAt:   shadowJSONTimePtr(raw, "resumed_at"),
			}

		case FactRenewalReanchored:
			f.RenewalReanchored = &RenewalReanchoredPayload{
				At:             shadowJSONTime(raw, "at"),
				NewPeriodStart: shadowJSONTimePtr(raw, "new_period_start"),
				CalendarAnchor: shadowJSONBool(raw, "calendar_anchor"),
			}

		case FactRenewalMissed:
			f.RenewalMissed = &RenewalMissedPayload{
				PeriodStart: shadowJSONTime(raw, "period_start"),
			}

		case FactNMIPassOver:
			f.PassOver = &NMIPassOverPayload{
				FromDue:       shadowJSONTime(raw, "from_due"),
				NextBillingAt: shadowJSONTime(raw, "next_billing_at"),
			}

		case FactTakeoverCompleted:
			f.Takeover = &TakeoverPayload{
				OldRailSubscriptionID: shadowJSONString(raw, "old_rail_subscription_id"),
				NewCollectionPolicy:   models.CollectionPolicy(shadowJSONString(raw, "new_collection_policy")),
				PaymentMethodID:       shadowJSONUUIDPtr(raw, "payment_method_id", r.PaymentMethodID),
				Open:                  shadowJSONBool(raw, "open"),
			}

		case FactTerminalHoldRecorded:
			reason := shadowJSONString(raw, "reason")
			if reason == "" && r.Reason != nil {
				reason = *r.Reason
			}
			certainty := shadowJSONString(raw, "certainty")
			if certainty == "" && r.CertaintyLeg != nil {
				certainty = *r.CertaintyLeg
			}
			f.Hold = &TerminalHoldPayload{
				Reason:    reason,
				Certainty: certainty,
				Stale:     shadowJSONBool(raw, "stale"),
			}

		case FactNoticeDisputed:
			var er models.EndReason
			if p := shadowEndReasonPtr(r.EndReason, shadowJSONString(raw, "end_reason")); p != nil {
				er = *p
			}
			reason := shadowJSONString(raw, "reason")
			if reason == "" && r.Reason != nil {
				reason = *r.Reason
			}
			f.NoticeDisputed = &NoticeDisputedPayload{
				EndReason: er,
				Reason:    reason,
			}

		case FactScheduleBound:
			f.ScheduleBound = &ScheduleBoundPayload{
				RailSubscriptionID: shadowJSONString(raw, "rail_subscription_id"),
				PspID:              shadowJSONUUID(raw, "psp_id", nil),
			}

		case FactPruned:
			delAt := r.EffectiveAt.UTC()
			if t := shadowJSONTimePtr(raw, "deleted_at"); t != nil {
				delAt = *t
			}
			f.Pruned = &PrunedPayload{DeletedAt: delAt}
		}

		out = append(out, f)
	}
	return out
}

func shadowDecodeObservations(rows []gen.ListProviderScheduleObservationsByKeysRow, fresh shadowPSPFreshness) []ObservationFact {
	if len(rows) == 0 {
		return nil
	}
	out := make([]ObservationFact, 0, len(rows))
	for i := range rows {
		r := rows[i]
		status := ObsStatusActive
		paused := false
		switch r.Status {
		case "active":
			status = ObsStatusActive
		case "past_due":
			if r.Rail == string(models.RailStripe) && strings.EqualFold(shadowStrVal(r.RawStatus), "unpaid") {
				status = ObsStatusExpired
			} else {
				status = ObsStatusPastDue
			}
		case "paused":
			status = ObsStatusActive
			paused = true
		case "canceled":
			status = ObsStatusCanceled
		case "absent":
			status = ObsStatusAbsent
		}
		var er models.EndReason
		if r.EndReason != nil {
			er = models.EndReason(*r.EndReason)
		}
		keepsPaidTime := r.Rail == string(models.RailCCBill) && status == ObsStatusCanceled && r.NextBillingAt != nil
		out = append(out, ObservationFact{
			ID:                     r.ID,
			ObservedAt:             r.ObservedAt.UTC(),
			Status:                 status,
			Paused:                 paused,
			NextBillingAt:          cloneTimePtr(r.NextBillingAt),
			PeriodStartsAt:         cloneTimePtr(r.PeriodStartsAt),
			StartedAt:              cloneTimePtr(r.StartedAt),
			CanceledAt:             cloneTimePtr(r.CanceledAt),
			EndReason:              er,
			KeepsPaidTime:          keepsPaidTime,
			IntervalDays:           shadowInt32Val(r.IntervalDays),
			IntervalMonths:         shadowInt32Val(r.IntervalMonths),
			Amount:                 shadowInt64Val(r.Amount),
			Currency:               shadowStrVal(r.Currency),
			Source:                 r.ObservationSource,
			ExhaustiveRoster:       r.ExhaustiveRoster,
			HasTransactionCoverage: fresh.historyCursor != nil,
			TransactionWindowSince: cloneTimePtr(fresh.historyCursor),
			RailSubscriptionID:     r.RailSubscriptionID,
		})
	}
	return out
}

func shadowDecodePayments(rows []gen.ListSubscriptionPaymentsForDerivationRow) ([]PaymentFact, map[uuid.UUID]bool) {
	if len(rows) == 0 {
		return nil, nil
	}
	credits := make(map[uuid.UUID]int64)
	for _, r := range rows {
		if r.ChargebackPaymentID != nil && shadowStrVal(r.Status) == "succeeded" {
			credits[*r.ChargebackPaymentID] += r.Amount
		}
	}
	chargebacked := make(map[uuid.UUID]bool)
	for _, r := range rows {
		if shadowStrVal(r.ReversalKind) == "chargeback" && shadowStrVal(r.Status) == "succeeded" &&
			r.RefundedPaymentID != nil && -r.Amount > credits[r.ID] {
			chargebacked[*r.RefundedPaymentID] = true
		}
	}

	reversedInvoices := make(map[uuid.UUID]bool)
	out := make([]PaymentFact, 0, len(rows))
	for i := range rows {
		r := rows[i]
		if r.ReversalKind != nil {
			continue
		}
		isReversed := chargebacked[r.ID]
		if isReversed && r.InvoiceID != nil {
			reversedInvoices[*r.InvoiceID] = true
		}
		out = append(out, PaymentFact{
			ID:            r.ID,
			TransactionID: r.TransactionID,
			InvoiceID:     cloneUUIDPtr(r.InvoiceID),
			OccurredAt:    r.OccurredAt.UTC(),
			AmountCents:   r.Amount,
			Currency:      r.Currency,
			Succeeded:     r.Amount > 0,
			Reversed:      isReversed,
			Source:        r.Channel,
		})
	}
	return out, reversedInvoices
}

func shadowDecodeInvoices(rows []gen.ListSubscriptionInvoicesForDerivationRow, reversedInvoices map[uuid.UUID]bool) []InvoiceFact {
	if len(rows) == 0 {
		return nil
	}
	out := make([]InvoiceFact, 0, len(rows))
	for i := range rows {
		r := rows[i]
		eff := r.CreatedAt.UTC()
		if r.CompletedAt != nil && !r.CompletedAt.IsZero() {
			eff = r.CompletedAt.UTC()
		} else if r.PeriodStartsAt != nil && !r.PeriodStartsAt.IsZero() {
			eff = r.PeriodStartsAt.UTC()
		} else if r.DueAt != nil && !r.DueAt.IsZero() {
			eff = r.DueAt.UTC()
		}
		out = append(out, InvoiceFact{
			ID:                     r.ID,
			EffectiveAt:            eff,
			Status:                 r.Status,
			Origin:                 r.Origin,
			SourceKind:             shadowStrVal(r.SourceKind),
			BillKind:               shadowStrVal(r.SubscriptionBillKind),
			PeriodStartsAt:         cloneTimePtr(r.PeriodStartsAt),
			PeriodEndsAt:           cloneTimePtr(r.PeriodEndsAt),
			DueAt:                  cloneTimePtr(r.DueAt),
			PaidAt:                 cloneTimePtr(r.CompletedAt),
			AmountCents:            r.Total,
			PrepaidCreditCents:     r.CreditedAmount,
			Currency:               r.Currency,
			Reversed:               reversedInvoices[r.ID],
			CollectionMethod:       r.CollectionMethod,
			DunningWait:            shadowStrVal(r.DunningWait),
			DunningResumedAt:       cloneTimePtr(r.DunningResumedAt),
			DunningRetryReason:     billing.DunningRetryReason(shadowStrVal(r.DunningRetryReason)),
			DunningScheduledWindow: shadowStrVal(r.DunningScheduledWindow),
			NextAttemptAt:          cloneTimePtr(r.NextCollectionAttemptAt),
		})
	}
	return out
}

func shadowDecodeAttempts(rows []gen.ListSubscriptionAttemptsForDerivationRow) []AttemptFact {
	if len(rows) == 0 {
		return nil
	}
	out := make([]AttemptFact, 0, len(rows))
	for i := range rows {
		r := rows[i]
		ev := decline.ClassifyEvidence(decline.Evidence{
			Rail:          r.Rail,
			Code:          shadowStrVal(r.ResponseCode),
			Text:          shadowStrVal(r.ResponseText),
			IssuerCode:    shadowStrVal(r.IssuerCode),
			IssuerText:    shadowStrVal(r.IssuerText),
			AVS:           shadowStrVal(r.AvsResult),
			CVV:           shadowStrVal(r.CvvResult),
			Advice:        shadowStrVal(r.AdviceCode),
			NetworkAdvice: shadowStrVal(r.NetworkAdviceCode),
		})
		var classified *decline.Result
		var actionOverride decline.Action
		terminal := false
		if r.Rail == "stripe" && shadowStrVal(r.ResponseCode) == "canceled" {
			act := decline.FixPaymentMethod
			actionOverride = act
			ev.Action = act
			ev.Reason = billing.DeclineReason("authentication_required")
			classified = &ev
		} else if r.Action != nil && *r.Action != "" {
			act := decline.Action(*r.Action)
			actionOverride = act
			terminal = act == decline.NonRecoverable
			ev.Action = act
			if cause := shadowStrVal(r.DeclineCause); cause != "" {
				ev.Cause = billing.DeclineCause(cause)
			}
			if reason := shadowStrVal(r.Reason); reason != "" {
				ev.Reason = billing.DeclineReason(reason)
			}
			classified = &ev
		}
		failureText := shadowStrVal(r.ResponseText)
		if failureText == "" {
			failureText = shadowStrVal(r.Reason)
		}
		out = append(out, AttemptFact{
			ID:                   r.ID,
			InvoiceID:            cloneUUIDPtr(r.InvoiceID),
			AttemptedAt:          r.AttemptedAt.UTC(),
			Kind:                 r.Kind,
			Outcome:              r.Outcome,
			Rail:                 r.Rail,
			TransactionID:        shadowStrVal(r.TransactionID),
			FailureCode:          shadowStrVal(r.ResponseCode),
			FailureText:          failureText,
			IssuerCode:           shadowStrVal(r.IssuerCode),
			IssuerText:           shadowStrVal(r.IssuerText),
			AVS:                  shadowStrVal(r.AvsResult),
			CVV:                  shadowStrVal(r.CvvResult),
			Advice:               shadowStrVal(r.AdviceCode),
			NetworkAdvice:        shadowStrVal(r.NetworkAdviceCode),
			Classified:           classified,
			ActionOverride:       actionOverride,
			RetryAfter:           ev.RetryAfter,
			AuthorizationRetryAt: r.AuthorizationRetryAt.UTC(),
			CustomerAttempt:      r.Kind == "customer_retry" || r.Source == "customer" || r.Owner == "customer",
			ProviderSchedule:     r.Source == "provider_schedule",
			Terminal:             terminal,
			PeriodStartsAt:       cloneTimePtr(r.RenewalDueAt),
		})
	}
	return out
}

func shadowDecodeDisputes(rows []gen.ListSubscriptionDisputesForDerivationRow) []DisputeFact {
	if len(rows) == 0 {
		return nil
	}
	out := make([]DisputeFact, 0, len(rows))
	for i := range rows {
		r := rows[i]
		occ := r.DisputedAt.UTC()
		if r.ChargebackAt != nil && !r.ChargebackAt.IsZero() {
			occ = r.ChargebackAt.UTC()
		}
		var wonAt *time.Time
		if r.Status == "won" {
			if r.ClosedAt != nil && !r.ClosedAt.IsZero() {
				t := r.ClosedAt.UTC()
				wonAt = &t
			} else if r.EndedAt != nil && !r.EndedAt.IsZero() {
				t := r.EndedAt.UTC()
				wonAt = &t
			}
		}
		out = append(out, DisputeFact{
			ID:         r.ID,
			PaymentID:  cloneUUIDPtr(r.PaymentID),
			OccurredAt: occ,
			Status:     r.Status,
			WonAt:      wonAt,
		})
	}
	return out
}

func shadowDecodeActions(rows []gen.ListSubscriptionActionsForDerivationRow) []ActionFact {
	if len(rows) == 0 {
		return nil
	}
	out := make([]ActionFact, 0, len(rows))
	for i := range rows {
		r := rows[i]
		var nextAt *time.Time
		if !r.NextAttemptAt.IsZero() {
			t := r.NextAttemptAt.UTC()
			nextAt = &t
		}
		out = append(out, ActionFact{
			ID:             r.ID,
			Kind:           DesiredIntentKind(r.IntentType),
			IdempotencyKey: r.IdempotencyKey,
			Status:         r.Status,
			Origin:         r.Origin,
			CreatedAt:      r.CreatedAt.UTC(),
			NextAttemptAt:  nextAt,
			CompletedAt:    cloneTimePtr(r.ExecutedAt),

			RenewalHandoffAt:    r.RenewalHandoffAt,
			RenewalHandoffDueAt: r.RenewalHandoffDueAt,

			AuthorizationDeferredAt: r.AuthorizationDeferredAt.UTC(),
			AuthorizationRetryAt:    r.AuthorizationRetryAt.UTC(),
			AuthorizationDueAt:      r.AuthorizationDueAt.UTC(),
		})
	}
	return out
}

func shadowDecodeImports(rows []gen.ListSubscriptionImportsForDerivationRow) []ImportBookFact {
	if len(rows) == 0 {
		return nil
	}
	out := make([]ImportBookFact, 0, len(rows))
	for i := range rows {
		r := rows[i]
		declaredAt := r.CreatedAt.UTC()
		if r.AppliedAsOf != nil && !r.AppliedAsOf.IsZero() {
			declaredAt = r.AppliedAsOf.UTC()
		} else if r.FirstActiveAsOf != nil && !r.FirstActiveAsOf.IsZero() {
			declaredAt = r.FirstActiveAsOf.UTC()
		} else if r.OccurredAt != nil && !r.OccurredAt.IsZero() {
			declaredAt = r.OccurredAt.UTC()
		}
		ib := ImportBookFact{
			ID:              r.ID,
			DeclaredAt:      declaredAt,
			FirstActiveAsOf: r.FirstActiveAsOf,
			BookAccessEnd:   r.BookAccessEnd,
		}
		switch r.State {
		case "ended", "canceled":
			ib.Status = models.StatusEnded
		case "past_due":
			ib.Status = models.StatusPastDue
		case "active":
			ib.Status = models.StatusActive
		}
		if len(r.PendingEnd) > 0 {
			var pe struct {
				CanceledAt        *time.Time `json:"canceled_at"`
				EndedAt           *time.Time `json:"ended_at"`
				EndReason         string     `json:"end_reason"`
				CancelAtPeriodEnd bool       `json:"cancel_at_period_end"`
			}
			if json.Unmarshal(r.PendingEnd, &pe) == nil {
				ib.CanceledAt = cloneTimePtr(pe.CanceledAt)
				ib.EndedAt = cloneTimePtr(pe.EndedAt)
				ib.CancelAtPeriodEnd = pe.CancelAtPeriodEnd
				if pe.EndReason != "" {
					er := models.EndReason(pe.EndReason)
					ib.EndReason = &er
				}
			}
		}
		out = append(out, ib)
	}
	return out
}

func shadowCompareSubscription(report *ParityReport, stored gen.BillingSubscription, derived DerivedSubscription, invErr error) {
	report.Checked++
	hadDiff := false

	add := func(cat, field, storedVal, derivedVal, detail string) {
		hadDiff = true
		report.addMismatch(cat, ParityMismatch{
			SubscriptionID: stored.ID,
			Rail:           stored.Rail,
			Policy:         stored.CollectionPolicy,
			Field:          field,
			Stored:         storedVal,
			Derived:        derivedVal,
			Detail:         detail,
		})
	}

	if invErr != nil {
		report.InvariantErrors++
		add(ParityCategoryInvariantError, "invariants", "valid", "invalid", invErr.Error())
	}
	if string(derived.Status) != stored.Status {
		add(ParityCategoryStatusDiff, "status", stored.Status, string(derived.Status), "")
	}
	if derived.CancelAtPeriodEnd != stored.CancelAtPeriodEnd {
		add(ParityCategoryCancelAtPeriodEndDiff, "cancel_at_period_end", strconv.FormatBool(stored.CancelAtPeriodEnd), strconv.FormatBool(derived.CancelAtPeriodEnd), "")
	}
	if !shadowTimesClose(stored.CurrentPeriodStartsAt, derived.CurrentPeriodStartsAt, shadowTimeTolerance) {
		add(ParityCategoryPeriodStartDiff, "current_period_starts_at", shadowFormatTimePtr(stored.CurrentPeriodStartsAt), shadowFormatTimePtr(derived.CurrentPeriodStartsAt), "")
	}
	if !shadowTimesClose(stored.CurrentPeriodEndsAt, derived.CurrentPeriodEndsAt, shadowTimeTolerance) {
		add(ParityCategoryPeriodEndDiff, "current_period_ends_at", shadowFormatTimePtr(stored.CurrentPeriodEndsAt), shadowFormatTimePtr(derived.CurrentPeriodEndsAt), "")
	}
	if !shadowTimesClose(stored.EndedAt, derived.EndedAt, shadowTimeTolerance) {
		add(ParityCategoryEndedAtDiff, "ended_at", shadowFormatTimePtr(stored.EndedAt), shadowFormatTimePtr(derived.EndedAt), "")
	}
	if !shadowEndReasonsEqual(stored.EndReason, derived.EndReason) {
		add(ParityCategoryEndReasonDiff, "end_reason", shadowFormatStrPtr(stored.EndReason), shadowFormatEndReasonPtr(derived.EndReason), "")
	}

	if hadDiff {
		report.Mismatched++
	} else {
		report.Matched++
	}
}

func shadowTimesClose(a, b *time.Time, tol time.Duration) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	d := a.UTC().Sub(b.UTC())
	if d < 0 {
		d = -d
	}
	return d <= tol
}

func shadowEndReasonsEqual(stored *string, derived *models.EndReason) bool {
	if stored == nil && derived == nil {
		return true
	}
	if stored == nil || derived == nil {
		return false
	}
	return *stored == string(*derived)
}

func shadowFormatTimePtr(t *time.Time) string {
	if t == nil {
		return "<nil>"
	}
	return t.UTC().Format(time.RFC3339)
}

func shadowFormatStrPtr(s *string) string {
	if s == nil {
		return "<nil>"
	}
	return *s
}

func shadowFormatEndReasonPtr(r *models.EndReason) string {
	if r == nil {
		return "<nil>"
	}
	return string(*r)
}

func shadowStrVal(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}

func shadowInt32Val(v *int32) int {
	if v == nil {
		return 0
	}
	return int(*v)
}

func shadowInt64Val(v *int64) int64 {
	if v == nil {
		return 0
	}
	return *v
}

func shadowIntPtrFromInt32(v *int32) *int {
	if v == nil {
		return nil
	}
	n := int(*v)
	return &n
}

func shadowJSONString(m map[string]json.RawMessage, keys ...string) string {
	for _, k := range keys {
		raw, ok := m[k]
		if !ok || len(raw) == 0 {
			continue
		}
		var s string
		if json.Unmarshal(raw, &s) == nil && s != "" {
			return s
		}
	}
	return ""
}

func shadowJSONBool(m map[string]json.RawMessage, keys ...string) bool {
	if p := shadowJSONBoolPtr(m, keys...); p != nil {
		return *p
	}
	return false
}

func shadowJSONBoolPtr(m map[string]json.RawMessage, keys ...string) *bool {
	for _, k := range keys {
		raw, ok := m[k]
		if !ok || len(raw) == 0 || string(raw) == "null" {
			continue
		}
		var b bool
		if json.Unmarshal(raw, &b) == nil {
			return &b
		}
	}
	return nil
}

func shadowJSONInt(m map[string]json.RawMessage, keys ...string) int {
	if p := shadowJSONIntPtr(m, keys...); p != nil {
		return *p
	}
	return 0
}

func shadowJSONIntPtr(m map[string]json.RawMessage, keys ...string) *int {
	for _, k := range keys {
		raw, ok := m[k]
		if !ok || len(raw) == 0 || string(raw) == "null" {
			continue
		}
		var v int
		if json.Unmarshal(raw, &v) == nil {
			return &v
		}
	}
	return nil
}

func shadowJSONInt64(m map[string]json.RawMessage, keys ...string) int64 {
	for _, k := range keys {
		raw, ok := m[k]
		if !ok || len(raw) == 0 || string(raw) == "null" {
			continue
		}
		var v int64
		if json.Unmarshal(raw, &v) == nil {
			return v
		}
	}
	return 0
}

func shadowJSONUUID(m map[string]json.RawMessage, key string, fallback *uuid.UUID) uuid.UUID {
	if p := shadowJSONUUIDPtr(m, key, fallback); p != nil {
		return *p
	}
	return uuid.Nil
}

func shadowJSONUUIDPtr(m map[string]json.RawMessage, key string, fallback *uuid.UUID) *uuid.UUID {
	if raw, ok := m[key]; ok && len(raw) > 0 && string(raw) != "null" {
		var s string
		if json.Unmarshal(raw, &s) == nil && s != "" {
			if id, err := uuid.Parse(strings.TrimSpace(s)); err == nil && id != uuid.Nil {
				return &id
			}
		}
	}
	if fallback != nil && *fallback != uuid.Nil {
		id := *fallback
		return &id
	}
	return nil
}

func shadowJSONTime(m map[string]json.RawMessage, keys ...string) time.Time {
	if p := shadowJSONTimePtr(m, keys...); p != nil {
		return *p
	}
	return time.Time{}
}

func shadowJSONTimePtr(m map[string]json.RawMessage, keys ...string) *time.Time {
	for _, k := range keys {
		raw, ok := m[k]
		if !ok || len(raw) == 0 || string(raw) == "null" {
			continue
		}
		var t time.Time
		if json.Unmarshal(raw, &t) == nil && !t.IsZero() {
			u := t.UTC()
			return &u
		}
		var s string
		if json.Unmarshal(raw, &s) == nil && strings.TrimSpace(s) != "" {
			for _, layout := range []string{time.RFC3339Nano, time.RFC3339, "2006-01-02 15:04:05.999999-07", "2006-01-02 15:04:05-07"} {
				if parsed, err := time.Parse(layout, strings.TrimSpace(s)); err == nil {
					u := parsed.UTC()
					return &u
				}
			}
		}
	}
	return nil
}

func shadowEndReasonPtr(col *string, payload string) *models.EndReason {
	if col != nil && *col != "" {
		r := models.EndReason(*col)
		return &r
	}
	if payload != "" {
		r := models.EndReason(payload)
		return &r
	}
	return nil
}
