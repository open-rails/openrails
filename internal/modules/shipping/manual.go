package shipping

import (
	"fmt"
	"math"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/shared/apperr"
)

// ResolveManualRates selects the single most-specific active shipping rate per
// speed tier code matching (currency, addr, profile) from candidates.
//
// Specificity order:
//  1. Profile-specific (shipping_profile == profile) > catch-all (shipping_profile IS NULL)
//  2. Exact country match > wildcard country "*"
//  3. Longest matching postal_code_prefix > shorter/none
//  4. Matching state > state-less
//  5. Deterministic tie-breaker: lowest UUID string
//
// Returns matched rates keyed by speed tier code.
func ResolveManualRates(candidates []gen.BillingShippingRate, cur string, addr billing.ShippingAddress, profile string) map[string]gen.BillingShippingRate {
	normCur := strings.ToUpper(strings.TrimSpace(cur))
	country := strings.ToUpper(strings.TrimSpace(addr.Country))
	state := strings.ToUpper(strings.TrimSpace(addr.State))
	postal := strings.ToUpper(strings.TrimSpace(addr.PostalCode))
	prof := strings.TrimSpace(profile)

	bestByCode := make(map[string]gen.BillingShippingRate)
	for _, r := range candidates {
		if !r.Active || !strings.EqualFold(r.Currency, normCur) {
			continue
		}
		if r.Country != "*" && !strings.EqualFold(r.Country, country) {
			continue
		}
		if r.ShippingProfile != nil && *r.ShippingProfile != prof {
			continue
		}
		if r.State != nil {
			if state == "" || !strings.EqualFold(*r.State, state) {
				continue
			}
		}
		if r.PostalCodePrefix != nil {
			prefix := strings.ToUpper(strings.TrimSpace(*r.PostalCodePrefix))
			if postal == "" || !strings.HasPrefix(postal, prefix) {
				continue
			}
		}
		prev, exists := bestByCode[r.Code]
		if !exists || moreSpecific(r, prev) {
			bestByCode[r.Code] = r
		}
	}
	return bestByCode
}

// moreSpecific reports whether a has strictly higher specificity than b.
func moreSpecific(a, b gen.BillingShippingRate) bool {
	aProf, bProf := a.ShippingProfile != nil, b.ShippingProfile != nil
	if aProf != bProf {
		return aProf
	}
	aExactCountry, bExactCountry := a.Country != "*", b.Country != "*"
	if aExactCountry != bExactCountry {
		return aExactCountry
	}
	aPostal, bPostal := prefixLen(a.PostalCodePrefix), prefixLen(b.PostalCodePrefix)
	if aPostal != bPostal {
		return aPostal > bPostal
	}
	aState, bState := a.State != nil, b.State != nil
	if aState != bState {
		return aState
	}
	return a.ID.String() < b.ID.String()
}

func prefixLen(p *string) int {
	if p == nil {
		return 0
	}
	return len(strings.TrimSpace(*p))
}

// CalculateManualOptions evaluates candidates against the shippable lines of in
// and builds all available QuotedOptions sorted by (Amount ASC, Code ASC,
// OptionID ASC).
func CalculateManualOptions(candidates []gen.BillingShippingRate, settings billing.ShippingSettings, in Input, shippable []LineInput, now time.Time, loc *time.Location) ([]QuotedOption, error) {
	if in.Destination == nil || len(shippable) == 0 {
		return nil, nil
	}

	// Group shippable quantities by shipping_profile in deterministic order.
	profileQty := make(map[string]int64)
	var profiles []string
	for _, l := range shippable {
		p := strings.TrimSpace(l.ShippingProfile)
		if p == "" {
			continue
		}
		qty := l.Quantity
		if qty <= 0 {
			qty = 1
		}
		if _, exists := profileQty[p]; !exists {
			profiles = append(profiles, p)
		}
		if profileQty[p] > math.MaxInt64-int64(qty) {
			return nil, apperr.Invalidf("shippable quantity overflows")
		}
		profileQty[p] += int64(qty)
	}
	slices.Sort(profiles)

	// Resolve best rate per code for each profile, then take the intersection of
	// speed tier codes supported across all profiles in the cart.
	perProfile := make(map[string]map[string]gen.BillingShippingRate, len(profiles))
	var commonCodes []string
	for i, p := range profiles {
		matched := ResolveManualRates(candidates, in.Currency, *in.Destination, p)
		perProfile[p] = matched
		if i == 0 {
			for code := range matched {
				commonCodes = append(commonCodes, code)
			}
		} else {
			filtered := commonCodes[:0]
			for _, code := range commonCodes {
				if _, ok := matched[code]; ok {
					filtered = append(filtered, code)
				}
			}
			commonCodes = filtered
		}
	}
	if len(commonCodes) == 0 {
		return nil, nil
	}
	slices.Sort(commonCodes)

	basisAmount := freeShippingBasisAmount(settings, in, shippable)
	options := make([]QuotedOption, 0, len(commonCodes))

	for _, code := range commonCodes {
		// Group by resolved rate ID so multiple profiles falling back to the same
		// catch-all rate pay base_amount once and per_extra_unit_amount for extra units.
		type rateBucket struct {
			rate gen.BillingShippingRate
			qty  int64
		}
		buckets := make(map[uuid.UUID]*rateBucket)
		var bucketOrder []uuid.UUID
		for _, p := range profiles {
			r := perProfile[p][code]
			b, ok := buckets[r.ID]
			if !ok {
				b = &rateBucket{rate: r}
				buckets[r.ID] = b
				bucketOrder = append(bucketOrder, r.ID)
			}
			if b.qty > math.MaxInt64-profileQty[p] {
				return nil, apperr.Invalidf("shippable quantity overflows")
			}
			b.qty += profileQty[p]
		}

		var totalOriginal int64
		var totalFinal int64
		var hMin, hMax, tMin, tMax *int

		for _, rid := range bucketOrder {
			b := buckets[rid]
			rawAmt, err := computeRateAmount(b.rate, b.qty)
			if err != nil {
				return nil, err
			}
			if totalOriginal > math.MaxInt64-rawAmt {
				return nil, apperr.Invalidf("shipping amount overflows")
			}
			totalOriginal += rawAmt

			finalAmt := rawAmt
			if in.FreeShippingCoupon || (b.rate.FreeThresholdAmount != nil && basisAmount >= *b.rate.FreeThresholdAmount) {
				finalAmt = 0
			}
			if totalFinal > math.MaxInt64-finalAmt {
				return nil, apperr.Invalidf("shipping amount overflows")
			}
			totalFinal += finalAmt

			rhMin := int32PtrToIntPtr(b.rate.HandlingDaysMin)
			rhMax := int32PtrToIntPtr(b.rate.HandlingDaysMax)
			if rhMin == nil && rhMax == nil {
				rhMin = settings.DefaultHandlingDaysMin
				rhMax = settings.DefaultHandlingDaysMax
			}
			hMin = maxIntPtr(hMin, rhMin)
			hMax = maxIntPtr(hMax, rhMax)
			tMin = maxIntPtr(tMin, int32PtrToIntPtr(b.rate.TransitDaysMin))
			tMax = maxIntPtr(tMax, int32PtrToIntPtr(b.rate.TransitDaysMax))
		}

		firstRate := buckets[bucketOrder[0]].rate
		opt := QuotedOption{
			Code:             code,
			DisplayName:      firstRate.DisplayName,
			Description:      firstRate.Description,
			Amount:           totalFinal,
			OriginalAmount:   totalOriginal,
			FreeShipping:     totalFinal == 0 && (in.FreeShippingCoupon || totalOriginal > 0 || firstRate.FreeThresholdAmount != nil),
			DeliveryEstimate: ComputeDeliveryWindow(now, loc, hMin, hMax, tMin, tMax),
		}
		if len(bucketOrder) == 1 {
			rid := firstRate.ID
			opt.OptionID = billing.ShippingRateID(rid).String()
			opt.ShippingRateID = &rid
		} else {
			opt.OptionID = "manual:" + code
		}
		options = append(options, opt)
	}

	slices.SortFunc(options, func(a, b QuotedOption) int {
		if a.Amount != b.Amount {
			if a.Amount < b.Amount {
				return -1
			}
			return 1
		}
		if c := strings.Compare(a.Code, b.Code); c != 0 {
			return c
		}
		return strings.Compare(a.OptionID, b.OptionID)
	})
	return options, nil
}

func computeRateAmount(r gen.BillingShippingRate, qty int64) (int64, error) {
	if qty <= 1 || r.PerExtraUnitAmount == 0 {
		return r.BaseAmount, nil
	}
	extraUnits := qty - 1
	if extraUnits > math.MaxInt64/r.PerExtraUnitAmount {
		return 0, fmt.Errorf("shipping: extra unit amount overflows")
	}
	extraCost := extraUnits * r.PerExtraUnitAmount
	if r.BaseAmount > math.MaxInt64-extraCost {
		return 0, fmt.Errorf("shipping: total amount overflows")
	}
	return r.BaseAmount + extraCost, nil
}

func freeShippingBasisAmount(settings billing.ShippingSettings, in Input, shippable []LineInput) int64 {
	subtotal := in.Subtotal
	discount := in.DiscountAmount
	if subtotal == 0 && discount == 0 {
		for _, l := range shippable {
			if l.Amount > 0 {
				subtotal += l.Amount
			}
			if l.DiscountAmount > 0 {
				discount += l.DiscountAmount
			}
		}
	}
	basis := settings.FreeShippingBasis
	if basis == "" {
		basis = billing.FreeShippingBasisPostDiscount
	}
	if basis == billing.FreeShippingBasisPreDiscount {
		return max(subtotal, 0)
	}
	return max(subtotal-discount, 0)
}

func maxIntPtr(a, b *int) *int {
	if a == nil {
		return cloneIntPtr(b)
	}
	if b == nil {
		return cloneIntPtr(a)
	}
	v := max(*a, *b)
	return &v
}
