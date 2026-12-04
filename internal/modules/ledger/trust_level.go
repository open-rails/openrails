package ledger

import (
	"context"
	"errors"
	"math"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/catalog"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/modules/merchantconfig"
)

// TrustLevel reads the stored tier and its source for admission.
func (s *Service) TrustLevel(ctx context.Context, customer billing.CustomerID, currency string) (billing.EffectiveTrustLevel, error) {
	cur := normalizeCurrency(currency)
	// A merchant's own unit is never paid in nor given a level.
	if IsMerchantUnit(cur) || RequireBillingCurrency(cur) != nil {
		return defaultTrust(cur), nil
	}
	mid, err := merchant.Require(ctx)
	if err != nil {
		return billing.EffectiveTrustLevel{}, err
	}
	rows, err := s.db.Gen(ctx).ListCustomersTrustIn(ctx, gen.ListCustomersTrustInParams{
		MerchantID: mid.UUID(), CustomerIds: []uuid.UUID{customer.UUID()}, Currency: cur,
	})
	if err != nil || len(rows) == 0 {
		return defaultTrust(cur), err
	}
	r := rows[0]
	tier, source, err := s.effectiveTier(ctx, r.AssignedTier, r.EarnedTier, r.TierWaiting)
	return effectiveTrust(cur, tier, source, 0, nil), err
}

// effectiveTier is an account's effective tier. The merchant's tier order is
// read only to compare an assigned tier with an earned one.
func (s *Service) effectiveTier(ctx context.Context, assigned, earned *string, pending bool) (string, billing.TrustLevelSource, error) {
	var settings merchantconfig.Settings
	if assigned != nil && earned != nil {
		var err error
		if settings, err = s.merchantSettings(ctx); err != nil {
			return "", "", err
		}
	}
	return settings.EffectiveTier(assigned, earned, pending)
}

// QualifyingTiers are the trust tiers an allowance's tier level reads of a
// customer in one currency: its effective tier and, beside one staff
// assigned, the tier it earns, so an assignment never lowers it.
func QualifyingTiers(settings merchantconfig.Settings, assigned, earned *string, pending bool) ([]string, error) {
	tier, _, err := settings.EffectiveTier(assigned, earned, pending)
	if errors.Is(err, merchantconfig.ErrTierPending) {
		tier, err = merchantconfig.DefaultTrustLevel, nil
	}
	if err != nil {
		return nil, err
	}
	tiers := []string{tier}
	if earned != nil && *earned != tier {
		tiers = append(tiers, *earned)
	}
	return tiers, nil
}

// CustomersQualifyingTiers are QualifyingTiers of each customer, by
// currency.
func (s *Service) CustomersQualifyingTiers(ctx context.Context, customers []uuid.UUID) (map[uuid.UUID]map[string][]string, error) {
	out := make(map[uuid.UUID]map[string][]string, len(customers))
	for _, id := range customers {
		out[id] = map[string][]string{}
	}
	if len(customers) == 0 {
		return out, nil
	}
	mid, err := merchant.Require(ctx)
	if err != nil {
		return nil, err
	}
	settings, err := s.merchantSettings(ctx)
	if err != nil {
		return nil, err
	}
	rows, err := s.db.Gen(ctx).ListCustomersTrust(ctx, gen.ListCustomersTrustParams{MerchantID: mid.UUID(), CustomerIds: customers,
		RowLimit: int32(min(len(customers)*len(catalog.Currencies()), math.MaxInt32))}) // #nosec G115 -- clamped to int32
	if err != nil {
		return nil, err
	}
	for _, r := range rows {
		tiers, err := QualifyingTiers(settings, r.AssignedTier, r.EarnedTier, r.TierWaiting)
		if err != nil {
			return nil, err
		}
		out[r.CustomerID][r.Currency] = tiers
	}
	return out, nil
}

// CustomersTrustLevels are the customers' effective trust tiers in each
// currency, with payment history for the customer settings response.
func (s *Service) CustomersTrustLevels(ctx context.Context, customers []uuid.UUID) (map[uuid.UUID][]billing.EffectiveTrustLevel, error) {
	out := make(map[uuid.UUID][]billing.EffectiveTrustLevel, len(customers))
	for _, id := range customers {
		out[id] = []billing.EffectiveTrustLevel{}
	}
	if len(customers) == 0 {
		return out, nil
	}
	mid, err := merchant.Require(ctx)
	if err != nil {
		return nil, err
	}
	settings, err := s.merchantSettings(ctx)
	if err != nil {
		return nil, err
	}
	rows, err := s.db.Gen(ctx).ListCustomersTrust(ctx, gen.ListCustomersTrustParams{MerchantID: mid.UUID(), CustomerIds: customers,
		RowLimit: int32(min(len(customers)*len(catalog.Currencies()), math.MaxInt32))}) // #nosec G115 -- clamped to int32
	if err != nil {
		return nil, err
	}
	accounts := make([]merchantconfig.TierAccount, 0, len(rows))
	for _, row := range rows {
		accounts = append(accounts, merchantconfig.TierAccount{CustomerID: row.CustomerID, Currency: row.Currency})
	}
	inputs, err := merchantconfig.PaymentTierInputs(ctx, s.db.Gen(ctx), mid.UUID(), accounts)
	if err != nil {
		return nil, err
	}
	for _, r := range rows {
		tier, source, err := settings.EffectiveTier(r.AssignedTier, r.EarnedTier, r.TierWaiting)
		if errors.Is(err, merchantconfig.ErrTierPending) {
			// Shown at the default until its first evaluation.
			tier, source, err = merchantconfig.DefaultTrustLevel, billing.TrustLevelDefault, nil
		}
		if err != nil {
			return nil, err
		}
		in := inputs[merchantconfig.TierAccount{CustomerID: r.CustomerID, Currency: r.Currency}]
		out[r.CustomerID] = append(out[r.CustomerID], effectiveTrust(r.Currency, tier, source, in.NetPaidAmount, in.FirstPaidAt))
	}
	for id, levels := range out {
		for cur := range settings.TrustRules {
			if !slices.ContainsFunc(levels, func(l billing.EffectiveTrustLevel) bool { return string(l.Currency) == cur }) {
				levels = append(levels, defaultTrust(cur))
			}
		}
		slices.SortFunc(levels, func(a, b billing.EffectiveTrustLevel) int {
			return strings.Compare(string(a.Currency), string(b.Currency))
		})
		out[id] = levels
	}
	return out, nil
}

// trustTier reads the stored tier that sets a customer's credit line. One
// whose first tier is pending has the default tier's line until it is known.
func trustTier(ctx context.Context, q *gen.Queries, settings merchantconfig.Settings, merchantID, customer uuid.UUID, currency string) (string, error) {
	rows, err := q.ListCustomersTrustIn(ctx, gen.ListCustomersTrustInParams{MerchantID: merchantID, CustomerIds: []uuid.UUID{customer}, Currency: currency})
	if err != nil || len(rows) == 0 {
		return merchantconfig.DefaultTrustLevel, err
	}
	tier, _, err := settings.EffectiveTier(rows[0].AssignedTier, rows[0].EarnedTier, rows[0].TierWaiting)
	if errors.Is(err, merchantconfig.ErrTierPending) {
		return merchantconfig.DefaultTrustLevel, nil
	}
	return tier, err
}

// merchantSettings are the merchant's validated settings; none bound is the
// defaults.
// TierOrder is the merchant's declared trust tiers, lowest first.
func (s *Service) TierOrder(ctx context.Context) ([]string, error) {
	settings, err := s.merchantSettings(ctx)
	return settings.TierOrder, err
}

func (s *Service) merchantSettings(ctx context.Context) (merchantconfig.Settings, error) {
	settings, err := merchantconfig.NewStore(s.db).Settings(ctx)
	if errors.Is(err, merchantconfig.ErrNoSettings) {
		return merchantconfig.Settings{}, nil
	}
	return settings, err
}

func defaultTrust(currency string) billing.EffectiveTrustLevel {
	return billing.EffectiveTrustLevel{Currency: catalog.Currency(currency), TrustLevel: merchantconfig.DefaultTrustLevel, Source: billing.TrustLevelDefault}
}

func effectiveTrust(currency, level string, source billing.TrustLevelSource, netPaid int64, firstPaidAt *time.Time) billing.EffectiveTrustLevel {
	out := billing.EffectiveTrustLevel{Currency: catalog.Currency(currency), TrustLevel: level, Source: source, NetPaidAmount: netPaid}
	if firstPaidAt != nil {
		at := firstPaidAt.UTC()
		out.FirstPaidAt = &at
	}
	return out
}
