package anrok

import (
	"bytes"
	"encoding/json"
	"fmt"
	"math"
	"math/big"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/catalog"
)

const (
	ppmScale          = 1_000_000
	maxDisplayNameLen = 200
	maxJurisLen       = 128
	maxDecimalInput   = 64
	maxDecimalExp     = 18
)

var strictDecimalPattern = regexp.MustCompile(`^[0-9]+(\.[0-9]+)?([eE]([+-]?[0-9]{1,2}))?$`)

// jsonDecimal unmarshals either a JSON string ("721.5"), a JSON number (721.5),
// or null into a trimmed base-10 string without touching float64.
type jsonDecimal string

func (d *jsonDecimal) UnmarshalJSON(data []byte) error {
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		*d = ""
		return nil
	}
	if trimmed[0] == '"' {
		var s string
		if err := json.Unmarshal(trimmed, &s); err != nil {
			return err
		}
		*d = jsonDecimal(strings.TrimSpace(s))
		return nil
	}
	*d = jsonDecimal(string(trimmed))
	return nil
}

// anrokNotTaxedReason decodes either {"type": "productNotTaxed"} or a plain
// string "productNotTaxed".
type anrokNotTaxedReason struct {
	Type string
}

func (r *anrokNotTaxedReason) UnmarshalJSON(data []byte) error {
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		r.Type = ""
		return nil
	}
	if trimmed[0] == '"' {
		var s string
		if err := json.Unmarshal(trimmed, &s); err != nil {
			return err
		}
		r.Type = strings.TrimSpace(s)
		return nil
	}
	var obj struct {
		Type string `json:"type"`
	}
	if err := json.Unmarshal(trimmed, &obj); err != nil {
		return err
	}
	r.Type = strings.TrimSpace(obj.Type)
	return nil
}

type transactionResponse struct {
	ID                 string              `json:"id"`
	Version            int                 `json:"version"`
	TaxAmountToCollect *int64              `json:"taxAmountToCollect"`
	LineItems          []anrokResponseLine `json:"lineItems"`
}

type anrokResponseLine struct {
	ID                 string               `json:"id"`
	TaxAmountToCollect int64                `json:"taxAmountToCollect"`
	PreTaxAmount       jsonDecimal          `json:"preTaxAmount"`
	TaxableAmount      jsonDecimal          `json:"taxableAmount"`
	Jurises            []anrokJurisdiction  `json:"jurises"`
	Jurisdictions      []anrokJurisdiction  `json:"jurisdictions"`
	NotTaxedReason     *anrokNotTaxedReason `json:"notTaxedReason"`
}

type anrokJurisdiction struct {
	ID                 string               `json:"id"`
	Name               string               `json:"name"`
	Type               string               `json:"type"`
	TaxName            string               `json:"taxName"`
	TaxType            string               `json:"taxType"`
	TaxRate            jsonDecimal          `json:"taxRate"`
	Rate               jsonDecimal          `json:"rate"`
	TaxableAmount      jsonDecimal          `json:"taxableAmount"`
	TaxAmount          jsonDecimal          `json:"taxAmount"`
	TaxAmountToCollect *int64               `json:"taxAmountToCollect"`
	Taxes              []anrokJurisTax      `json:"taxes"`
	NotTaxedReason     *anrokNotTaxedReason `json:"notTaxedReason"`
}

type anrokJurisTax struct {
	ID            string      `json:"id"`
	TaxName       string      `json:"taxName"`
	TaxType       string      `json:"taxType"`
	TaxRate       jsonDecimal `json:"taxRate"`
	Rate          jsonDecimal `json:"rate"`
	TaxableAmount jsonDecimal `json:"taxableAmount"`
	TaxAmount     jsonDecimal `json:"taxAmount"`
}

type rawTaxComponent struct {
	displayName  string
	jurisdiction string
	taxTypeHint  string
	rateStr      string
	taxableStr   string
	taxAmountStr string
	providerRef  string
}

func parseCalculateResponse(
	resp transactionResponse,
	sentLines []sentLineMeta,
	scale int,
	inclusive bool,
	country string,
	taxExempt billing.TaxExempt,
	providerKey string,
) (billing.TaxCalculationResult, error) {
	if resp.TaxAmountToCollect != nil && *resp.TaxAmountToCollect < 0 {
		return billing.TaxCalculationResult{}, nonRetryableError("calculate", "negative taxAmountToCollect in response")
	}
	if len(resp.LineItems) == 0 {
		if resp.TaxAmountToCollect != nil && *resp.TaxAmountToCollect > 0 {
			return billing.TaxCalculationResult{}, nonRetryableError("calculate", "non-zero taxAmountToCollect with empty lineItems")
		}
		return billing.TaxCalculationResult{
			ProviderKey:        providerKey,
			CalculationID:      sanitizeText(resp.ID, 128),
			TaxAmount:          "0",
			TaxInclusiveAmount: "0",
		}, nil
	}

	sentByID := make(map[string]sentLineMeta, len(sentLines))
	for _, sl := range sentLines {
		sentByID[sl.id] = sl
	}

	var (
		outLines     []billing.TaxCalculatedLine
		sumLineMinor int64
		seenRespID   = make(map[string]bool, len(resp.LineItems))
	)

	for i, rl := range resp.LineItems {
		if rl.TaxAmountToCollect < 0 {
			return billing.TaxCalculationResult{}, nonRetryableError("calculate", fmt.Sprintf("line %d has negative taxAmountToCollect", i))
		}
		var meta sentLineMeta
		if id := strings.TrimSpace(rl.ID); id != "" {
			if seenRespID[id] {
				return billing.TaxCalculationResult{}, nonRetryableError("calculate", fmt.Sprintf("duplicate line item id %q in response", id))
			}
			seenRespID[id] = true
			found, ok := sentByID[id]
			if !ok {
				return billing.TaxCalculationResult{}, nonRetryableError("calculate", fmt.Sprintf("unknown line item id %q in response", id))
			}
			meta = found
		} else if i < len(sentLines) {
			meta = sentLines[i]
			if seenRespID[meta.id] {
				return billing.TaxCalculationResult{}, nonRetryableError("calculate", fmt.Sprintf("duplicate line item %q in response", meta.id))
			}
			seenRespID[meta.id] = true
		} else {
			return billing.TaxCalculationResult{}, nonRetryableError("calculate", "response returned more lineItems than requested")
		}

		if sumLineMinor > math.MaxInt64-rl.TaxAmountToCollect {
			return billing.TaxCalculationResult{}, nonRetryableError("calculate", "total tax amount overflows int64")
		}
		sumLineMinor += rl.TaxAmountToCollect

		jurs := rl.Jurises
		if len(jurs) == 0 {
			jurs = rl.Jurisdictions
		}
		components, seenReason, firstJuris := extractLineComponents(rl, jurs)

		defaultTaxable := defaultTaxableMinor(rl, meta.amountMinor, rl.TaxAmountToCollect, inclusive)

		if rl.TaxAmountToCollect == 0 {
			reason := mapNotTaxedReason(seenReason, taxExempt)
			taxType := inferTaxType("", country)
			displayName := zeroTaxDisplayName(reason, firstJuris, meta.isShipping, taxType)
			outLines = append(outLines, billing.TaxCalculatedLine{
				LinePosition:     meta.linePos,
				DisplayName:      displayName,
				Jurisdiction:     sanitizeText(firstJuris, maxJurisLen),
				TaxType:          taxType,
				RatePPM:          0,
				Inclusive:        inclusive,
				TaxableAmount:    catalog.FormatDecimal(defaultTaxable, scale),
				TaxAmount:        "0",
				TaxabilityReason: reason,
			})
			continue
		}

		active, rawAmounts, rawRates, err := filterActiveComponents(components)
		if err != nil {
			return billing.TaxCalculationResult{}, err
		}

		if len(active) == 0 {
			taxType := inferTaxType("", country)
			name := defaultTaxDisplayName(firstJuris, meta.isShipping, taxType)
			ratePPM := deriveRatePPM(rl.TaxAmountToCollect, defaultTaxable)
			outLines = append(outLines, billing.TaxCalculatedLine{
				LinePosition:     meta.linePos,
				DisplayName:      name,
				Jurisdiction:     sanitizeText(firstJuris, maxJurisLen),
				TaxType:          taxType,
				RatePPM:          ratePPM,
				Inclusive:        inclusive,
				TaxableAmount:    catalog.FormatDecimal(defaultTaxable, scale),
				TaxAmount:        catalog.FormatDecimal(rl.TaxAmountToCollect, scale),
				TaxabilityReason: billing.TaxabilityStandard,
			})
			continue
		}

		allocated, err := allocateMinorUnits(rl.TaxAmountToCollect, rawAmounts, rawRates)
		if err != nil {
			return billing.TaxCalculationResult{}, err
		}

		for idx, comp := range active {
			taxableMinor := defaultTaxable
			if comp.taxableStr != "" {
				r, err := parseNonNegativeRat(comp.taxableStr, "taxableAmount")
				if err != nil {
					return billing.TaxCalculationResult{}, nonRetryableError("calculate", err.Error())
				}
				rounded, err := roundRatHalfEvenInt64(r)
				if err != nil {
					return billing.TaxCalculationResult{}, nonRetryableError("calculate", err.Error())
				}
				taxableMinor = rounded
			}

			var ratePPM int
			if rawRates[idx] != nil {
				ratePPM, err = ratToRatePPM(rawRates[idx])
				if err != nil {
					return billing.TaxCalculationResult{}, nonRetryableError("calculate", err.Error())
				}
			} else {
				ratePPM = deriveRatePPM(allocated[idx], taxableMinor)
			}

			taxType := inferTaxType(comp.taxTypeHint+" "+comp.displayName, country)
			displayName := formatComponentDisplayName(comp.displayName, comp.jurisdiction, meta.isShipping, taxType)

			outLines = append(outLines, billing.TaxCalculatedLine{
				LinePosition:     meta.linePos,
				DisplayName:      displayName,
				Jurisdiction:     sanitizeText(comp.jurisdiction, maxJurisLen),
				TaxType:          taxType,
				RatePPM:          ratePPM,
				Inclusive:        inclusive,
				TaxableAmount:    catalog.FormatDecimal(taxableMinor, scale),
				TaxAmount:        catalog.FormatDecimal(allocated[idx], scale),
				TaxabilityReason: billing.TaxabilityStandard,
				ProviderRef:      sanitizeText(comp.providerRef, 128),
			})
		}
	}

	if resp.TaxAmountToCollect != nil && *resp.TaxAmountToCollect != sumLineMinor {
		return billing.TaxCalculationResult{}, nonRetryableError(
			"calculate",
			fmt.Sprintf("response taxAmountToCollect %d does not match lineItems sum %d", *resp.TaxAmountToCollect, sumLineMinor),
		)
	}

	res := billing.TaxCalculationResult{
		ProviderKey:   providerKey,
		CalculationID: sanitizeText(resp.ID, 128),
		Lines:         outLines,
	}
	if inclusive {
		res.TaxAmount = "0"
		res.TaxInclusiveAmount = catalog.FormatDecimal(sumLineMinor, scale)
	} else {
		res.TaxAmount = catalog.FormatDecimal(sumLineMinor, scale)
		res.TaxInclusiveAmount = "0"
	}
	return res, nil
}

func extractLineComponents(rl anrokResponseLine, jurs []anrokJurisdiction) ([]rawTaxComponent, string, string) {
	var (
		components []rawTaxComponent
		seenReason string
		firstJuris string
	)
	if rl.NotTaxedReason != nil && rl.NotTaxedReason.Type != "" {
		seenReason = rl.NotTaxedReason.Type
	}
	for _, j := range jurs {
		jName := strings.TrimSpace(j.Name)
		if firstJuris == "" && jName != "" {
			firstJuris = jName
		}
		if seenReason == "" && j.NotTaxedReason != nil && j.NotTaxedReason.Type != "" {
			seenReason = j.NotTaxedReason.Type
		}
		if len(j.Taxes) > 0 {
			for _, t := range j.Taxes {
				rateStr := firstNonEmpty(string(t.TaxRate), string(t.Rate))
				taxableStr := firstNonEmpty(string(t.TaxableAmount), string(rl.PreTaxAmount), string(rl.TaxableAmount))
				components = append(components, rawTaxComponent{
					displayName:  strings.TrimSpace(t.TaxName),
					jurisdiction: jName,
					taxTypeHint:  strings.TrimSpace(firstNonEmpty(t.TaxType, j.TaxType)),
					rateStr:      rateStr,
					taxableStr:   taxableStr,
					taxAmountStr: string(t.TaxAmount),
					providerRef:  strings.TrimSpace(firstNonEmpty(t.ID, j.ID)),
				})
			}
			continue
		}
		// Flat jurisdiction object without nested taxes[].
		rateStr := firstNonEmpty(string(j.TaxRate), string(j.Rate))
		taxAmtStr := string(j.TaxAmount)
		if taxAmtStr == "" && j.TaxAmountToCollect != nil {
			taxAmtStr = fmt.Sprintf("%d", *j.TaxAmountToCollect)
		}
		if rateStr == "" && taxAmtStr == "" {
			continue
		}
		taxableStr := firstNonEmpty(string(j.TaxableAmount), string(rl.PreTaxAmount), string(rl.TaxableAmount))
		components = append(components, rawTaxComponent{
			displayName:  strings.TrimSpace(firstNonEmpty(j.TaxName, jName)),
			jurisdiction: jName,
			taxTypeHint:  strings.TrimSpace(firstNonEmpty(j.TaxType, j.Type)),
			rateStr:      rateStr,
			taxableStr:   taxableStr,
			taxAmountStr: taxAmtStr,
			providerRef:  strings.TrimSpace(j.ID),
		})
	}
	return components, seenReason, firstJuris
}

func filterActiveComponents(components []rawTaxComponent) ([]rawTaxComponent, []*big.Rat, []*big.Rat, error) {
	var (
		active     []rawTaxComponent
		rawAmounts []*big.Rat
		rawRates   []*big.Rat
	)
	for _, c := range components {
		var amtRat *big.Rat
		if c.taxAmountStr != "" {
			r, err := parseNonNegativeRat(c.taxAmountStr, "taxAmount")
			if err != nil {
				return nil, nil, nil, nonRetryableError("calculate", err.Error())
			}
			amtRat = r
		}
		var rateRat *big.Rat
		if c.rateStr != "" {
			r, err := parseNonNegativeRat(c.rateStr, "taxRate")
			if err != nil {
				return nil, nil, nil, nonRetryableError("calculate", err.Error())
			}
			rateRat = r
		}
		if amtRat != nil {
			if amtRat.Sign() == 0 {
				continue
			}
		} else if rateRat == nil || rateRat.Sign() == 0 {
			continue
		}
		active = append(active, c)
		rawAmounts = append(rawAmounts, amtRat)
		rawRates = append(rawRates, rateRat)
	}
	return active, rawAmounts, rawRates, nil
}

// allocateMinorUnits distributes target integer minor units across components
// using exact rational largest-remainder reconciliation so every component is
// an exact non-negative integer minor unit and sum(result) == target.
func allocateMinorUnits(target int64, rawAmounts []*big.Rat, rawRates []*big.Rat) ([]int64, error) {
	n := len(rawAmounts)
	if n == 0 {
		return nil, nil
	}
	if n == 1 {
		if rawAmounts[0] != nil {
			delta := new(big.Rat).Sub(rawAmounts[0], new(big.Rat).SetInt64(target))
			delta.Abs(delta)
			if delta.Cmp(big.NewRat(1, 1)) > 0 {
				return nil, nonRetryableError("calculate", "jurisdiction taxAmount diverges from line taxAmountToCollect")
			}
		}
		return []int64{target}, nil
	}

	weights := make([]*big.Rat, n)
	allHaveAmounts := true
	sumRaw := new(big.Rat)
	for i, a := range rawAmounts {
		if a == nil {
			allHaveAmounts = false
			break
		}
		weights[i] = new(big.Rat).Set(a)
		sumRaw.Add(sumRaw, a)
	}

	if allHaveAmounts && sumRaw.Sign() > 0 {
		delta := new(big.Rat).Sub(sumRaw, new(big.Rat).SetInt64(target))
		delta.Abs(delta)
		if delta.Cmp(new(big.Rat).SetInt64(int64(n))) > 0 {
			return nil, nonRetryableError("calculate", "sum of jurisdiction tax amounts diverges from line taxAmountToCollect")
		}
	}

	// If any component omitted taxAmount, fall back to proportional allocation by taxRate.
	if !allHaveAmounts || sumRaw.Sign() == 0 {
		sumRate := new(big.Rat)
		for _, r := range rawRates {
			if r != nil {
				sumRate.Add(sumRate, r)
			}
		}
		if sumRate.Sign() == 0 {
			out := make([]int64, n)
			out[0] = target
			return out, nil
		}
		targetRat := new(big.Rat).SetInt64(target)
		for i, r := range rawRates {
			if r == nil || r.Sign() == 0 {
				weights[i] = new(big.Rat)
				continue
			}
			w := new(big.Rat).Mul(targetRat, r)
			w.Quo(w, sumRate)
			weights[i] = w
		}
	}

	floors := make([]int64, n)
	rems := make([]*big.Rat, n)
	var sumFloor int64
	for i, w := range weights {
		q, rem := new(big.Int).QuoRem(w.Num(), w.Denom(), new(big.Int))
		if !q.IsInt64() {
			return nil, nonRetryableError("calculate", "tax component overflows int64")
		}
		fv := q.Int64()
		floors[i] = fv
		rems[i] = new(big.Rat).SetFrac(rem, w.Denom())
		if sumFloor > math.MaxInt64-fv {
			return nil, nonRetryableError("calculate", "tax components sum overflows int64")
		}
		sumFloor += fv
	}

	diff := target - sumFloor
	if diff == 0 {
		return floors, nil
	}

	indices := make([]int, n)
	for i := range indices {
		indices[i] = i
	}
	if diff > 0 {
		slices.SortStableFunc(indices, func(a, b int) int {
			if cmp := rems[b].Cmp(rems[a]); cmp != 0 {
				return cmp
			}
			return a - b
		})
		for k := int64(0); k < diff; k++ {
			floors[indices[int(k)%n]]++
		}
		return floors, nil
	}

	// diff < 0: subtract 1 minor unit from smallest remainders with positive value.
	slices.SortStableFunc(indices, func(a, b int) int {
		if cmp := rems[a].Cmp(rems[b]); cmp != 0 {
			return cmp
		}
		return a - b
	})
	need := -diff
	for need > 0 {
		progress := false
		for _, idx := range indices {
			if need == 0 {
				break
			}
			if floors[idx] > 0 {
				floors[idx]--
				need--
				progress = true
			}
		}
		if !progress {
			break
		}
	}
	return floors, nil
}

func defaultTaxableMinor(rl anrokResponseLine, sentMinor, taxMinor int64, inclusive bool) int64 {
	raw := firstNonEmpty(string(rl.PreTaxAmount), string(rl.TaxableAmount))
	if raw != "" {
		if r, err := parseNonNegativeRat(raw, "preTaxAmount"); err == nil {
			if rounded, err := roundRatHalfEvenInt64(r); err == nil {
				return rounded
			}
		}
	}
	if inclusive {
		return max(sentMinor-taxMinor, 0)
	}
	return sentMinor
}

func normalizeCurrency(cur catalog.Currency, op string) (string, int, error) {
	code := strings.ToUpper(strings.TrimSpace(string(cur)))
	if len(code) != 3 {
		return "", 0, nonRetryableError(op, fmt.Sprintf("currency %q must be a 3-letter ISO 4217 code", cur))
	}
	for i := 0; i < 3; i++ {
		if code[i] < 'A' || code[i] > 'Z' {
			return "", 0, nonRetryableError(op, fmt.Sprintf("currency %q must be a 3-letter ISO 4217 code", cur))
		}
	}
	if u, ok := catalog.Currency(code).Units(); ok && u.MinorDecimals > 3 {
		return "", 0, nonRetryableError(op, fmt.Sprintf("currency %q is non-fiat and requires fiat valuation", code))
	}
	return code, currencyMinorDecimals(code), nil
}

// currencyMinorDecimals returns the ISO 4217 minor-unit exponent used by Anrok
// for integer minor-unit transaction amounts.
func currencyMinorDecimals(code string) int {
	switch code {
	case "BIF", "CLP", "DJF", "GNF", "ISK", "JPY", "KMF", "KRW", "PYG", "RWF", "UGX", "VND", "VUV", "XAF", "XOF", "XPF":
		return 0
	case "BHD", "IQD", "JOD", "KWD", "LYD", "OMR", "TND":
		return 3
	default:
		return 2
	}
}

func parseNonNegativeMinor(d catalog.Decimal, scale int, op, field string) (int64, error) {
	trimmed := catalog.Decimal(strings.TrimSpace(string(d)))
	v, err := trimmed.ParseInt64(scale)
	if err != nil {
		return 0, nonRetryableError(op, fmt.Sprintf("invalid %s: %v", field, err))
	}
	if v < 0 {
		return 0, nonRetryableError(op, fmt.Sprintf("%s must not be negative", field))
	}
	return v, nil
}

func parseOptionalNonNegativeMinor(d catalog.Decimal, scale int, op, field string) (int64, error) {
	if strings.TrimSpace(string(d)) == "" {
		return 0, nil
	}
	return parseNonNegativeMinor(d, scale, op, field)
}

func parseNonNegativeRat(raw, field string) (*big.Rat, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return nil, fmt.Errorf("%s is empty", field)
	}
	if len(s) > maxDecimalInput {
		return nil, fmt.Errorf("%s exceeds maximum length of %d bytes", field, maxDecimalInput)
	}
	m := strictDecimalPattern.FindStringSubmatch(s)
	if m == nil {
		return nil, fmt.Errorf("invalid %s %q", field, raw)
	}
	if m[3] != "" {
		exp, err := strconv.Atoi(m[3])
		if err != nil || exp < -maxDecimalExp || exp > maxDecimalExp {
			return nil, fmt.Errorf("%s exponent out of bounds", field)
		}
	}
	r, ok := new(big.Rat).SetString(s)
	if !ok {
		return nil, fmt.Errorf("invalid %s %q", field, raw)
	}
	if r.Sign() < 0 {
		return nil, fmt.Errorf("%s must not be negative", field)
	}
	return r, nil
}

func roundRatHalfEvenInt64(r *big.Rat) (int64, error) {
	if r == nil || r.Sign() == 0 {
		return 0, nil
	}
	neg := r.Sign() < 0
	abs := new(big.Rat).Abs(r)
	q, rem := new(big.Int).QuoRem(abs.Num(), abs.Denom(), new(big.Int))
	twiceRem := new(big.Int).Lsh(rem, 1)
	cmp := twiceRem.Cmp(abs.Denom())
	if cmp > 0 || (cmp == 0 && q.Bit(0) == 1) {
		q.Add(q, big.NewInt(1))
	}
	if neg {
		q.Neg(q)
	}
	if !q.IsInt64() {
		return 0, fmt.Errorf("rounded value overflows int64")
	}
	return q.Int64(), nil
}

func ratToRatePPM(rate *big.Rat) (int, error) {
	scaled := new(big.Rat).Mul(rate, big.NewRat(ppmScale, 1))
	ppm, err := roundRatHalfEvenInt64(scaled)
	if err != nil {
		return 0, fmt.Errorf("tax rate overflows int64: %w", err)
	}
	if ppm < 0 || ppm > ppmScale {
		return 0, fmt.Errorf("tax rate %s out of valid range [0, 1]", rate.RatString())
	}
	return int(ppm), nil
}

func deriveRatePPM(taxMinor, taxableMinor int64) int {
	if taxMinor <= 0 || taxableMinor <= 0 {
		return 0
	}
	r := new(big.Rat).SetFrac(big.NewInt(taxMinor), big.NewInt(taxableMinor))
	ppm, err := ratToRatePPM(r)
	if err != nil {
		return 0
	}
	return ppm
}

func mapNotTaxedReason(anrokReason string, exempt billing.TaxExempt) billing.TaxabilityReason {
	norm := strings.ToLower(strings.TrimSpace(anrokReason))
	switch {
	case strings.Contains(norm, "reverse") || strings.Contains(norm, "vatidvalid") || strings.Contains(norm, "vat_id_valid"):
		return billing.TaxabilityReverseCharge
	case strings.Contains(norm, "exempt"):
		return billing.TaxabilityExempt
	case strings.Contains(norm, "zerorated") || strings.Contains(norm, "zero_rated"):
		return billing.TaxabilityZeroRated
	case norm != "":
		return billing.TaxabilityNotSubjectToTax
	}
	switch exempt {
	case billing.TaxExemptReverse:
		return billing.TaxabilityReverseCharge
	case billing.TaxExemptExempt:
		return billing.TaxabilityExempt
	default:
		return billing.TaxabilityNotSubjectToTax
	}
}

func inferTaxType(hint, country string) billing.TaxType {
	upper := strings.ToUpper(strings.TrimSpace(hint))
	switch {
	case strings.Contains(upper, "HST"):
		return billing.TaxTypeHST
	case strings.Contains(upper, "QST"):
		return billing.TaxTypeQST
	case strings.Contains(upper, "PST"):
		return billing.TaxTypePST
	case strings.Contains(upper, "GST"):
		return billing.TaxTypeGST
	case strings.Contains(upper, "VAT"):
		return billing.TaxTypeVAT
	case strings.Contains(upper, "SALES"):
		return billing.TaxTypeSalesTax
	}
	switch strings.ToUpper(strings.TrimSpace(country)) {
	case "US":
		return billing.TaxTypeSalesTax
	case "CA", "AU", "NZ", "SG", "IN":
		return billing.TaxTypeGST
	case "GB", "UK", "AT", "BE", "BG", "HR", "CY", "CZ", "DK", "EE", "FI", "FR", "DE", "GR", "HU", "IE", "IT", "LV", "LT", "LU", "MT", "NL", "PL", "PT", "RO", "SK", "SI", "ES", "SE", "NO", "CH", "IS", "ZA", "AE", "SA":
		return billing.TaxTypeVAT
	default:
		return billing.TaxTypeOther
	}
}

func formatComponentDisplayName(taxName, jurisdiction string, isShipping bool, taxType billing.TaxType) string {
	tn := sanitizeText(taxName, maxDisplayNameLen)
	jur := sanitizeText(jurisdiction, maxDisplayNameLen)

	var base string
	switch {
	case jur != "" && tn != "" && !strings.EqualFold(jur, tn):
		if strings.HasPrefix(strings.ToLower(tn), strings.ToLower(jur)) {
			base = tn
		} else {
			base = jur + " " + tn
		}
	case tn != "":
		base = tn
	case jur != "":
		base = jur + " " + taxTypeLabel(taxType)
	default:
		base = taxTypeLabel(taxType)
	}
	if isShipping && !strings.Contains(strings.ToLower(base), "shipping") {
		base = "Shipping - " + base
	}
	return sanitizeText(base, maxDisplayNameLen)
}

func defaultTaxDisplayName(jurisdiction string, isShipping bool, taxType billing.TaxType) string {
	return formatComponentDisplayName("", jurisdiction, isShipping, taxType)
}

func zeroTaxDisplayName(reason billing.TaxabilityReason, jurisdiction string, isShipping bool, taxType billing.TaxType) string {
	var base string
	switch reason {
	case billing.TaxabilityReverseCharge:
		base = "Reverse Charge " + taxTypeLabel(taxType)
	case billing.TaxabilityExempt:
		base = "Tax Exempt"
	case billing.TaxabilityZeroRated:
		base = "Zero-Rated " + taxTypeLabel(taxType)
	default:
		if jur := sanitizeText(jurisdiction, maxDisplayNameLen); jur != "" {
			base = jur + " Non-Taxable"
		} else {
			base = "Non-Taxable"
		}
	}
	if isShipping && !strings.Contains(strings.ToLower(base), "shipping") {
		base = "Shipping - " + base
	}
	return sanitizeText(base, maxDisplayNameLen)
}

func taxTypeLabel(t billing.TaxType) string {
	switch t {
	case billing.TaxTypeSalesTax:
		return "Sales Tax"
	case billing.TaxTypeVAT:
		return "VAT"
	case billing.TaxTypeGST:
		return "GST"
	case billing.TaxTypeHST:
		return "HST"
	case billing.TaxTypePST:
		return "PST"
	case billing.TaxTypeQST:
		return "QST"
	default:
		return "Tax"
	}
}

func sanitizeText(s string, maxBytes int) string {
	s = strings.ReplaceAll(s, "\x00", "")
	s = strings.ToValidUTF8(s, "")
	s = strings.TrimSpace(s)
	if len(s) <= maxBytes {
		return s
	}
	n := 0
	for i := range s {
		if i > maxBytes {
			break
		}
		n = i
	}
	out := strings.TrimSpace(s[:n])
	if !utf8.ValidString(out) {
		return ""
	}
	return out
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if s := strings.TrimSpace(v); s != "" {
			return s
		}
	}
	return ""
}
