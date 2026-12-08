package discounts

import (
	"errors"
	"math"
	"math/bits"
	"net/http"
	"slices"
	"strings"

	"github.com/ccoveille/go-safecast/v2"
	"github.com/google/uuid"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/shared/apperr"
	"github.com/open-rails/openrails/internal/shared/moneyutil"
)

// LineTarget is one priced line eligible for discount allocation.
type LineTarget struct {
	ProductID uuid.UUID
	PriceID   uuid.UUID
	Amount    int64
}

// Terms are the immutable pricing terms of a discount.
type Terms struct {
	Kind                billing.DiscountKind
	PercentBps          *int
	Amount              *int64
	Currency            *string
	AppliesToProductIDs []uuid.UUID
	AppliesToPriceIDs   []uuid.UUID
}

// Allocation is the exact native-unit breakdown of a discount across lines.
// Invariants:
//   - Total == Subtotal - DiscountAmount
//   - sum(LineDiscounts) == DiscountAmount
//   - 0 <= LineDiscounts[i] <= lines[i].Amount
type Allocation struct {
	Subtotal         int64
	EligibleSubtotal int64
	EligibleCount    int
	DiscountAmount   int64
	Total            int64
	LineDiscounts    []int64
	Eligible         []bool
}

// Allocate computes the deterministic discount breakdown across lines.
//
// Percent discounts use floor((eligibleUnits * percent_bps) / 10000), capped at
// eligibleUnits. Fixed discounts require an exact currency match (no FX) and
// cap at eligibleUnits. For fiat currencies whose rail minor unit is coarser
// than the native storage scale (e.g., USD cents = 10,000 micros), allocation
// operates in whole rail minor units whenever all eligible line amounts (and
// fixed amount) align to the rail minor unit, so the resulting net total is
// always representable on card rails.
//
// Line allocation uses the Hamilton largest-remainder method with ties broken
// by ascending line index so sum(LineDiscounts) == DiscountAmount always holds.
func Allocate(currency string, lines []LineTarget, terms Terms) (Allocation, error) {
	out := Allocation{
		LineDiscounts: make([]int64, len(lines)),
		Eligible:      make([]bool, len(lines)),
	}
	for _, l := range lines {
		if l.Amount < 0 {
			return Allocation{}, apperr.New(http.StatusBadRequest, billing.CodeDiscountNotApplicable, "Discounts require non-negative line amounts.").WithParam("discount_code")
		}
		if out.Subtotal > math.MaxInt64-l.Amount {
			return Allocation{}, apperr.Invalidf("checkout subtotal overflows").WithParam("lines")
		}
		out.Subtotal += l.Amount
	}

	if terms.Kind == billing.DiscountKindFixed {
		if terms.Currency == nil || terms.Amount == nil || *terms.Amount <= 0 {
			return Allocation{}, apperr.New(http.StatusBadRequest, billing.CodeDiscountInvalid, "Fixed discount is missing amount or currency.").WithParam("discount_code")
		}
		if !strings.EqualFold(*terms.Currency, currency) {
			return Allocation{}, apperr.New(http.StatusBadRequest, billing.CodeDiscountNotApplicable, "Discount currency does not match checkout currency.").WithParam("discount_code")
		}
	} else if terms.Kind == billing.DiscountKindPercent {
		if terms.PercentBps == nil || *terms.PercentBps < 1 || *terms.PercentBps > 10000 {
			return Allocation{}, apperr.New(http.StatusBadRequest, billing.CodeDiscountInvalid, "Percent discount basis points must be between 1 and 10000.").WithParam("discount_code")
		}
	} else if terms.Kind != billing.DiscountKindFreeShipping {
		return Allocation{}, apperr.New(http.StatusBadRequest, billing.CodeDiscountInvalid, "Unknown discount kind.").WithParam("discount_code")
	}

	scoped := len(terms.AppliesToProductIDs) > 0 || len(terms.AppliesToPriceIDs) > 0
	var eligibleIndices []int
	for i, l := range lines {
		eligible := !scoped ||
			slices.Contains(terms.AppliesToProductIDs, l.ProductID) ||
			slices.Contains(terms.AppliesToPriceIDs, l.PriceID)
		if !eligible {
			continue
		}
		out.Eligible[i] = true
		out.EligibleCount++
		eligibleIndices = append(eligibleIndices, i)
		out.EligibleSubtotal += l.Amount
	}
	if out.EligibleCount == 0 || out.EligibleSubtotal == 0 {
		return Allocation{}, apperr.New(http.StatusBadRequest, billing.CodeDiscountNotApplicable, "Discount does not apply to any eligible item in this purchase.").WithParam("discount_code")
	}
	if terms.Kind == billing.DiscountKindFreeShipping {
		out.DiscountAmount = 0
		out.Total = out.Subtotal
		return out, nil
	}

	step := quantizationStep(currency, lines, eligibleIndices, terms)
	eligibleUnits := out.EligibleSubtotal / step

	var totalDiscountUnits int64
	switch terms.Kind {
	case billing.DiscountKindPercent:
		q, _ := mulDivRem(eligibleUnits, int64(*terms.PercentBps), 10000)
		totalDiscountUnits = min(q, eligibleUnits)
	case billing.DiscountKindFixed:
		totalDiscountUnits = min(*terms.Amount/step, eligibleUnits)
	}

	out.DiscountAmount = totalDiscountUnits * step
	out.Total = out.Subtotal - out.DiscountAmount

	if totalDiscountUnits == 0 {
		return out, nil
	}

	type remainderEntry struct {
		index     int
		units     int64
		remainder uint64
	}
	allocUnits := make([]int64, len(lines))
	entries := make([]remainderEntry, 0, len(eligibleIndices))
	var assigned int64
	for _, idx := range eligibleIndices {
		lineUnits := lines[idx].Amount / step
		if lineUnits == 0 {
			continue
		}
		q, rem := mulDivRem(totalDiscountUnits, lineUnits, eligibleUnits)
		allocUnits[idx] = q
		assigned += q
		entries = append(entries, remainderEntry{index: idx, units: lineUnits, remainder: rem})
	}

	remaining := totalDiscountUnits - assigned
	if remaining > 0 {
		slices.SortFunc(entries, func(a, b remainderEntry) int {
			if a.remainder != b.remainder {
				if a.remainder > b.remainder {
					return -1
				}
				return 1
			}
			if a.index < b.index {
				return -1
			}
			if a.index > b.index {
				return 1
			}
			return 0
		})
		for _, e := range entries {
			if remaining == 0 {
				break
			}
			if allocUnits[e.index] < e.units {
				allocUnits[e.index]++
				remaining--
			}
		}
	}

	for _, idx := range eligibleIndices {
		out.LineDiscounts[idx] = allocUnits[idx] * step
	}
	return out, nil
}

// ComputeRenewalDiscount computes the discount amount for a single-line engine
// renewal invoice using the frozen subscription_discounts terms. It returns
// (0, false) if a fixed discount's currency does not match the renewal currency.
func ComputeRenewalDiscount(subtotal int64, currency string, sd gen.BillingSubscriptionDiscount) (int64, bool, error) {
	alloc, applied, err := ComputeRenewalDiscountLines(currency, []LineTarget{{Amount: subtotal}}, sd, nil, nil)
	if err != nil || !applied {
		return 0, false, err
	}
	return alloc.DiscountAmount, true, nil
}

// ComputeRenewalDiscountLines allocates a subscription's frozen recurring
// discount across one or more renewal lines using deterministic largest-
// remainder rounding so sum(LineDiscounts) == DiscountAmount. When
// appliesToProductIDs or appliesToPriceIDs are non-empty, only matching lines
// are eligible; zero eligible lines returns (Allocation{}, false, nil).
func ComputeRenewalDiscountLines(currency string, lines []LineTarget, sd gen.BillingSubscriptionDiscount, appliesToProductIDs, appliesToPriceIDs []uuid.UUID) (Allocation, bool, error) {
	if len(lines) == 0 {
		return Allocation{}, false, nil
	}
	var subtotal int64
	for _, l := range lines {
		subtotal += l.Amount
	}
	if subtotal <= 0 {
		return Allocation{}, false, nil
	}
	terms := Terms{
		Kind:                billing.DiscountKind(sd.Kind),
		Amount:              sd.Amount,
		Currency:            sd.Currency,
		AppliesToProductIDs: appliesToProductIDs,
		AppliesToPriceIDs:   appliesToPriceIDs,
	}
	if sd.PercentBps != nil {
		bps := int(*sd.PercentBps)
		terms.PercentBps = &bps
	}
	if terms.Kind == billing.DiscountKindFixed && (terms.Currency == nil || !strings.EqualFold(*terms.Currency, currency)) {
		return Allocation{}, false, nil
	}
	alloc, err := Allocate(currency, lines, terms)
	if err != nil {
		var ae *apperr.Error
		if errors.Is(err, ErrNotApplicable) || (errors.As(err, &ae) && ae.Code == billing.CodeDiscountNotApplicable) {
			return Allocation{}, false, nil
		}
		return Allocation{}, false, err
	}
	return alloc, true, nil
}

// quantizationStep returns the minor-unit step for registered fiat currencies
// whose storage scale is finer than their rail minor unit (e.g. USD: 10,000
// micros per cent), provided every eligible line and any fixed discount amount
// is already aligned to that step. Otherwise it returns 1.
func quantizationStep(currency string, lines []LineTarget, eligibleIndices []int, terms Terms) int64 {
	cur, ok := moneyutil.LookupCurrency(currency)
	if !ok {
		return 1
	}
	shift := cur.NativeShift()
	if shift <= 0 {
		return 1
	}
	step := int64(1)
	for range shift {
		step *= 10
	}
	for _, idx := range eligibleIndices {
		if lines[idx].Amount%step != 0 {
			return 1
		}
	}
	if terms.Kind == billing.DiscountKindFixed && terms.Amount != nil && *terms.Amount%step != 0 {
		return 1
	}
	return step
}

// mulDivRem computes floor((a * b) / d) and (a * b) % d using 128-bit
// intermediate arithmetic so int64 multiplication never overflows.
// Callers must pass a >= 0, b >= 0, d > 0 with result <= math.MaxInt64.
func mulDivRem(a, b, d int64) (int64, uint64) {
	hi, lo := bits.Mul64(safecast.MustConvert[uint64](a), safecast.MustConvert[uint64](b))
	q, r := bits.Div64(hi, lo, safecast.MustConvert[uint64](d))
	return safecast.MustConvert[int64](q), r
}
