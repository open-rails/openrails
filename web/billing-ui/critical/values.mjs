import assert from "node:assert/strict"
import {
  addDecimals,
  compareDecimals,
  decimalToMinorUnits,
  formatAmount,
  isAmount,
  isPositiveDecimal,
  isZeroDecimal,
  subDecimals,
} from "@openrails/billing-ui"
import { parseAmount } from "@openrails/billing-ui/client"

// Independent literal vectors at the shipped public entrypoints. No DOM,
// browser, Intl formatting matrix, or copied private arithmetic algorithm.
for (const [raw, scale, canonical] of [
  ["29.9700", 6, "29.97"],
  ["10.00", 6, "10"],
  ["-0.00", 6, "0"],
  ["9007199254.740993", 6, "9007199254.740993"],
  ["9223372036854.775807", 6, "9223372036854.775807"],
  ["-9223372036854.775808", 6, "-9223372036854.775808"],
  ["0.000000001", 9, "0.000000001"],
  ["0.000000000000000001", 18, "0.000000000000000001"],
  ["1.2500000000", 2, "1.25"],
]) {
  assert.equal(parseAmount(raw, scale), canonical)
}
assert.equal(addDecimals("9.99", "9.99", "9.99"), "29.97")
assert.equal(
  addDecimals("9223372036854.775807", "-9223372036854.775808"),
  "-0.000001"
)
assert.equal(addDecimals("9223372036854.775807", "0.000001"), null)
assert.equal(addDecimals("-9223372036854.775808", "-0.000001"), null)
assert.equal(subDecimals("10", "3.25"), "6.75")
assert.equal(compareDecimals("9.99", "10"), -1)
assert.equal(compareDecimals("10.00", "10"), 0)
assert.equal(compareDecimals("10.0001", "10"), 1)
assert.equal(isZeroDecimal("0"), true)
assert.equal(isZeroDecimal("-0.00"), true)
assert.equal(isZeroDecimal("0.000001"), false)
assert.equal(isPositiveDecimal("0.000001"), true)
assert.equal(isPositiveDecimal("0"), false)
assert.equal(isPositiveDecimal("-0.01"), false)
assert.equal(decimalToMinorUnits("12.5", 2), 1250)
assert.equal(decimalToMinorUnits("12.500000", 2), 1250)
assert.equal(decimalToMinorUnits("12.501", 2), null)
assert.equal(decimalToMinorUnits("100", 0), 100)
assert.equal(formatAmount("9.99", "USD", 6, "en-US"), "$9.99")
assert.equal(formatAmount("0.0001", "USD", 6, "en-US"), "$0.0001")
for (const value of [
  "1.0000001",
  "9223372036854.775808",
  "-9223372036854.775809",
  "1e3",
  " 9.99",
  "NaN",
])
  assert.equal(parseAmount(value, 6), null)
for (const scale of [-1, 1.5, 19])
  assert.equal(parseAmount("1", scale), null)
assert.equal(isAmount(9007199254740993), false)
assert.equal(isAmount("9223372036854775808"), false)
assert.equal(isAmount("-9223372036854775808"), true)
assert.equal(isAmount("9.99"), true)
assert.equal(isAmount("0.0000000000000000001"), false)
console.log(
  "Built public monetary helpers preserve exact decimal arithmetic, scale precision and refusal boundaries."
)
