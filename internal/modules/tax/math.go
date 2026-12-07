// Package tax implements vendor-neutral tax calculation (zero-overhead none,
// built-in manual billing.tax_rates, and pluggable external TaxCalculator),
// exact integer math via math/big, and pro-rata tax reversals on refunds and
// credit notes.
package tax

import (
	"math/big"

	"github.com/open-rails/openrails/internal/shared/moneyutil"
)

// PPMScale is the denominator for rate_ppm (1,000,000 = 100%, 88,750 = 8.875%).
const PPMScale int64 = 1_000_000

// MinorUnitStep returns the native-unit quantization step for a currency.
// Fiat currencies quantize to their rail minor unit (e.g. 10_000 micros = $0.01
// for USD, 1_000_000 micros = 1 JPY for JPY) so calculated taxes are always
// representable on card rails without sub-cent remainders. Crypto and merchant
// units return 1.
func MinorUnitStep(currency string) int64 {
	cur, ok := moneyutil.LookupCurrency(currency)
	if !ok || cur.Kind != "fiat" || cur.Decimals <= cur.MinorDecimals {
		return 1
	}
	step := int64(1)
	for range cur.Decimals - cur.MinorDecimals {
		step *= 10
	}
	return step
}

// RoundHalfUpDiv computes floor((2*num + den) / (2*den)) for non-negative num
// and positive den using exact arbitrary-precision integer arithmetic.
func RoundHalfUpDiv(num, den *big.Int) int64 {
	if num.Sign() <= 0 || den.Sign() <= 0 {
		return 0
	}
	two := big.NewInt(2)
	scaledNum := new(big.Int).Mul(num, two)
	scaledNum.Add(scaledNum, den)
	scaledDen := new(big.Int).Mul(den, two)
	quot := new(big.Int).Quo(scaledNum, scaledDen)
	return quot.Int64()
}

// ComputeExclusiveTax computes roundHalfUp(taxable * ratePPM / PPMScale),
// quantized to step (the currency's minor unit step).
func ComputeExclusiveTax(taxable int64, ratePPM int, step int64) int64 {
	if taxable <= 0 || ratePPM <= 0 {
		return 0
	}
	if step <= 0 {
		step = 1
	}
	num := new(big.Int).Mul(big.NewInt(taxable), big.NewInt(int64(ratePPM)))
	den := new(big.Int).Mul(big.NewInt(PPMScale), big.NewInt(step))
	return RoundHalfUpDiv(num, den) * step
}

// ComputeInclusiveTax extracts the tax already embedded inside an inclusive
// price: roundHalfUp(taxable * ratePPM / (PPMScale + ratePPM)), quantized to
// step. The caller must NOT add this amount to total.
func ComputeInclusiveTax(taxable int64, ratePPM int, step int64) int64 {
	return ComputeCombinedInclusiveTax(taxable, ratePPM, int64(ratePPM), step)
}

// ComputeCombinedInclusiveTax extracts one inclusive tax rate's share from a
// price containing multiple stacked inclusive taxes whose rates sum to
// totalInclusivePPM: roundHalfUp(taxable * ratePPM / (PPMScale + totalInclusivePPM)),
// quantized to step.
func ComputeCombinedInclusiveTax(taxable int64, ratePPM int, totalInclusivePPM int64, step int64) int64 {
	if taxable <= 0 || ratePPM <= 0 || totalInclusivePPM <= 0 {
		return 0
	}
	if step <= 0 {
		step = 1
	}
	num := new(big.Int).Mul(big.NewInt(taxable), big.NewInt(int64(ratePPM)))
	den := new(big.Int).Mul(big.NewInt(PPMScale+totalInclusivePPM), big.NewInt(step))
	return RoundHalfUpDiv(num, den) * step
}

// ProRataLineTaxReversal computes the tax reversed for a line-level credit
// note line referencing an invoice line:
//
//	tax_reversed = min(lineRemainingTax, invoiceRemainingTax,
//	    roundHalfUp(lineCreditSubtotal * lineTaxAmount / lineNetSubtotal))
//
// When exhaustingLine is true (crediting all remaining net amount on the line),
// it returns min(lineRemainingTax, invoiceRemainingTax) so cumulative line tax
// reversals sum to lineTaxAmount with zero penny drift.
func ProRataLineTaxReversal(lineCreditSubtotal, lineNetSubtotal, lineTaxAmount, lineRemainingTax, invoiceRemainingTax int64, exhaustingLine bool, step int64) int64 {
	capTax := min(lineRemainingTax, invoiceRemainingTax)
	if capTax <= 0 || lineCreditSubtotal <= 0 || lineNetSubtotal <= 0 || lineTaxAmount <= 0 {
		return 0
	}
	if exhaustingLine || lineCreditSubtotal >= lineNetSubtotal {
		return capTax
	}
	if step <= 0 {
		step = 1
	}
	num := new(big.Int).Mul(big.NewInt(lineCreditSubtotal), big.NewInt(lineTaxAmount))
	den := new(big.Int).Mul(big.NewInt(lineNetSubtotal), big.NewInt(step))
	calc := RoundHalfUpDiv(num, den) * step
	return min(capTax, calc)
}

// ProRataGrossTaxReversal computes the tax reversed for a flat partial or full
// refund of gross amount R against an invoice with total T and total tax X:
//
//	tax_reversed = min(invoiceRemainingTax, roundHalfUp(R * X / T))
//
// When priorGrossReversed + grossAmount >= invoiceTotal (final partial or full
// reversal reaching invoice.total), it returns invoiceRemainingTax to guarantee
// SUM(tax_reversed) == invoiceTaxTotal with zero penny drift.
func ProRataGrossTaxReversal(grossAmount, invoiceTotal, invoiceTaxTotal, priorGrossReversed, invoiceRemainingTax int64, step int64) int64 {
	if invoiceRemainingTax <= 0 || invoiceTaxTotal <= 0 || invoiceTotal <= 0 || grossAmount <= 0 {
		return 0
	}
	if priorGrossReversed+grossAmount >= invoiceTotal {
		return invoiceRemainingTax
	}
	if step <= 0 {
		step = 1
	}
	num := new(big.Int).Mul(big.NewInt(grossAmount), big.NewInt(invoiceTaxTotal))
	den := new(big.Int).Mul(big.NewInt(invoiceTotal), big.NewInt(step))
	calc := RoundHalfUpDiv(num, den) * step
	return min(invoiceRemainingTax, calc)
}

// ProRataCustomLineTaxReversal computes the pro-rata exclusive tax for a
// custom_line_item credit note whose pre-tax amount is creditSubtotal against
// an invoice with net pre-tax subtotal invoiceNetSubtotal and exclusive tax
// invoiceTaxTotal.
func ProRataCustomLineTaxReversal(creditSubtotal, invoiceNetSubtotal, invoiceTaxTotal, priorSubtotalCredited, invoiceRemainingTax int64, step int64) int64 {
	if invoiceRemainingTax <= 0 || invoiceTaxTotal <= 0 || invoiceNetSubtotal <= 0 || creditSubtotal <= 0 {
		return 0
	}
	if priorSubtotalCredited+creditSubtotal >= invoiceNetSubtotal {
		return invoiceRemainingTax
	}
	if step <= 0 {
		step = 1
	}
	num := new(big.Int).Mul(big.NewInt(creditSubtotal), big.NewInt(invoiceTaxTotal))
	den := new(big.Int).Mul(big.NewInt(invoiceNetSubtotal), big.NewInt(step))
	calc := RoundHalfUpDiv(num, den) * step
	return min(invoiceRemainingTax, calc)
}
