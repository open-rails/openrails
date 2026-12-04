package merchantconfig

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/shared/moneyutil"
)

// TrustRule is one trust tier's requirement in one currency (Settings.TrustTier):
// the tier, the net amount paid and the 24-hour days since the first payment
// it asks.
type TrustRule struct {
	Tier          string `json:"tier"`
	NetPaidAmount int64  `json:"net_paid_amount"`
	Days          int    `json:"days"`
}

// DefaultTrustLevel is the tier of a customer with no explicit trust level
// that meets no trust tier's requirement.
const DefaultTrustLevel = "free"

const (
	// maxTrustTiers bounds the tiers a merchant declares.
	maxTrustTiers = 32
	// maxTrustTierBytes bounds a tier's name, as a customer's trust level is.
	maxTrustTierBytes = 64
)

// NormalizeTrustTiers validates the merchant's trust tiers against its
// bindings (tier to policy) and returns each currency's rules, highest tier
// first, and the tiers, lowest first.
func NormalizeTrustTiers(in []billing.TrustTier, bound map[string]string) (map[string][]TrustRule, []string, error) {
	if len(in) > maxTrustTiers {
		return nil, nil, fmt.Errorf("trust_tiers declares %d tiers; at most %d", len(in), maxTrustTiers)
	}
	rules := map[string][]TrustRule{}
	named := map[string]bool{}
	order := make([]string, 0, len(in))
	for i, tier := range in {
		field := fmt.Sprintf("trust_tiers[%d]", i)
		name := strings.TrimSpace(tier.Name)
		switch {
		case name == "":
			return nil, nil, fmt.Errorf("%s.name is required", field)
		case len(name) > maxTrustTierBytes:
			return nil, nil, fmt.Errorf("%s.name exceeds %d bytes", field, maxTrustTierBytes)
		case name == DefaultTrustLevel:
			return nil, nil, fmt.Errorf("%s.name %q is the default tier: a customer is at it until it meets a tier's requirement", field, name)
		case named[name]:
			return nil, nil, fmt.Errorf("trust_tiers names %q twice", name)
		case bound[name] == "":
			return nil, nil, fmt.Errorf("trust tier %q has no billing_policy_bindings entry: bind it a policy, or reaching it changes nothing", name)
		case len(tier.Requirements) == 0:
			return nil, nil, fmt.Errorf("%s (%s) has no requirements", field, name)
		}
		named[name] = true
		order = append(order, name)
		seen := map[string]bool{}
		for j, req := range tier.Requirements {
			at := fmt.Sprintf("%s.requirements[%d]", field, j)
			code := moneyutil.NormalizeCurrency(string(req.Currency))
			units, ok := moneyutil.LookupCurrency(code)
			if !ok {
				return nil, nil, fmt.Errorf("%s.currency: unknown currency %q", at, req.Currency)
			}
			if seen[code] {
				return nil, nil, fmt.Errorf("%s (%s) names %s twice", field, name, code)
			}
			seen[code] = true
			if req.NetPaidAmount < 0 || req.DaysSinceFirstPayment < 0 || req.DaysSinceFirstPayment > maxSettingDays {
				return nil, nil, fmt.Errorf("%s: net_paid_amount must be >= 0 and days_since_first_payment 0 to %d", at, maxSettingDays)
			}
			if req.NetPaidAmount == 0 && req.DaysSinceFirstPayment == 0 {
				return nil, nil, fmt.Errorf("%s asks nothing: name net_paid_amount or days_since_first_payment", at)
			}
			if step := minorUnit(units); req.NetPaidAmount%step != 0 {
				return nil, nil, fmt.Errorf("%s.net_paid_amount %d is not whole minor units of %s: amounts are in its native units (%s is %d)",
					at, req.NetPaidAmount, code, moneyutil.FormatAmount(step, code), step)
			}
			rule := TrustRule{Tier: name, NetPaidAmount: req.NetPaidAmount, Days: req.DaysSinceFirstPayment}
			if below := rules[code]; len(below) > 0 {
				prev := below[len(below)-1]
				if rule.NetPaidAmount < prev.NetPaidAmount || rule.Days < prev.Days || rule.NetPaidAmount == prev.NetPaidAmount && rule.Days == prev.Days {
					return nil, nil, fmt.Errorf("%s (%s) asks no more than %s in %s: a tier asks at least what the tier below it asks, and more of one criterion", field, name, prev.Tier, code)
				}
			}
			rules[code] = append(rules[code], rule)
		}
	}
	for code := range rules {
		slices.Reverse(rules[code])
	}
	return rules, order, nil
}

// minorUnit is one minor unit of a currency in its native units: 10000 for
// USD's micros.
func minorUnit(units moneyutil.Currency) int64 {
	step := int64(1)
	for range units.NativeShift() {
		step *= 10
	}
	return step
}

// TrustTier is a customer's effective trust tier in currency at now: the
// higher of its assigned tier and the first of the currency's rules (highest
// first) its net amount paid and its first payment's age meet, else
// DefaultTrustLevel.
func (s Settings) TrustTier(currency string, assigned *string, netPaid int64, firstPaidAt *time.Time, now time.Time) string {
	earned, _ := s.earnedTier(currency, netPaid, firstPaidAt, now)
	tier, _, _ := s.EffectiveTier(assigned, &earned, false)
	return tier
}

// AccountPolicy is the billing policy bound to a usage account from what its
// customer is: policy assignment, assigned tier and paid totals in the
// currency.
func (s Settings) AccountPolicy(currency string, policy, assignedTier *string, netPaid int64, firstPaidAt *time.Time, now time.Time) (models.BillingPolicy, bool) {
	return s.BoundAccountPolicy(policy, s.TrustTier(currency, assignedTier, netPaid, firstPaidAt, now))
}

// tierRank orders tiers: DefaultTrustLevel lowest, then the declared trust
// tiers, then any other, as a tier no longer declared or never earned is.
func (s Settings) tierRank(tier string) int { return TierRank(s.TierOrder, tier) }

// TierRank is tier's rank among order, the declared trust tiers lowest
// first: DefaultTrustLevel 0, a declared tier its place from 1, any other
// above them all.
func TierRank(order []string, tier string) int {
	if tier == DefaultTrustLevel {
		return 0
	}
	if i := slices.Index(order, tier); i >= 0 {
		return i + 1
	}
	return len(order) + 1
}

// BoundAccountPolicy resolves a persisted tier and any named account policy.
func (s Settings) BoundAccountPolicy(assigned *string, tier string) (models.BillingPolicy, bool) {
	name := ""
	if assigned != nil {
		name = *assigned
	}
	_, p, ok, _ := s.Policy(name, tier)
	return p, ok
}

// UsageCreditLimit is a usage account's credit line in currency: its own when
// it has one, else its bound policy's cap in its currency, else terms.
func UsageCreditLimit(currency string, p models.BillingPolicy, bound bool, own *int64, terms int64) int64 {
	switch {
	case own != nil:
		return *own
	case bound && (p.PolicyCurrency == "" || p.PolicyCurrency == currency) && p.OutstandingCapAmount != 0:
		return p.OutstandingCapAmount
	}
	return terms
}

// UsageCollectionThreshold is when a usage account's arrears are invoiced:
// its bound policy's threshold in its currency, else terms; nil for none.
func UsageCollectionThreshold(currency string, p models.BillingPolicy, bound bool, terms *int64) *int64 {
	if bound && (p.PolicyCurrency == "" || p.PolicyCurrency == currency) && p.CollectionThresholdAmount != nil && *p.CollectionThresholdAmount > 0 {
		return p.CollectionThresholdAmount
	}
	if terms != nil && *terms > 0 {
		return terms
	}
	return nil
}

// LevelTierRemoved names a trust tier an allowance's level names that order
// (the tiers settings declare) no longer has, or "" when none.
func LevelTierRemoved(ctx context.Context, q *gen.Queries, merchant uuid.UUID, order []string) (string, error) {
	rows, err := q.ListAllowanceLevelTiers(ctx, merchant)
	if err != nil {
		return "", err
	}
	for _, r := range rows {
		if !slices.Contains(order, r.Tier) {
			return fmt.Sprintf("trust tier %q is named by a level of allowance %q: change the level first", r.Tier, r.AllowanceKey), nil
		}
	}
	return "", nil
}
