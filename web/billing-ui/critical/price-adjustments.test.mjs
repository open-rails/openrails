import assert from "node:assert/strict"
import path from "node:path"
import { after, before, describe, it } from "node:test"
import React from "react"
import { renderToStaticMarkup } from "react-dom/server"
import { createServer } from "vite"

const root = path.resolve(import.meta.dirname, "..")

let ssr
let adj
let reactEntry
let mainEntry

const NOW = Date.parse("2026-12-13T12:00:00.000Z")

function makeDiscount(overrides = {}) {
  return {
    id: "dis_1",
    name: "Welcome Offer",
    kind: "percent",
    percent_bps: 5000,
    amount: null,
    currency: null,
    duration: "once",
    duration_cycles: null,
    applies_to_product_ids: null,
    applies_to_price_ids: null,
    min_subtotal: null,
    min_subtotal_currency: null,
    first_time_only: false,
    max_redemptions: null,
    max_redemptions_per_customer: null,
    times_redeemed: 0,
    redeem_by: null,
    status: "active",
    created_at: "2026-12-01T00:00:00.000Z",
    updated_at: "2026-12-01T00:00:00.000Z",
    archived_at: null,
    ...overrides,
  }
}

function makeCustomerDiscount(overrides = {}, discountOverrides = {}) {
  const discount =
    overrides.discount === undefined
      ? makeDiscount(discountOverrides)
      : overrides.discount
  return {
    id: "cd_1",
    customer_id: "cus_1",
    discount_id: discount?.id ?? "dis_1",
    discount_code_id: null,
    discount,
    status: "active",
    source: "claim_link",
    claimed_via: null,
    expires_at: null,
    checkout_session_id: null,
    invoice_id: null,
    redeemed_at: null,
    revoked_at: null,
    created_at: "2026-12-01T00:00:00.000Z",
    updated_at: "2026-12-01T00:00:00.000Z",
    ...overrides,
  }
}

before(async () => {
  ssr = await createServer({
    root,
    configFile: path.join(root, "vite.config.ts"),
    logLevel: "silent",
    server: { middlewareMode: true },
    appType: "custom",
  })
  adj = await ssr.ssrLoadModule("/src/lib/price-adjustments.ts")
  reactEntry = await ssr.ssrLoadModule("/src/react/index.ts")
  mainEntry = await ssr.ssrLoadModule("/src/index.ts")
})

after(async () => {
  await ssr?.close()
})

describe("price-adjustments BigInt math & eligibility parity", () => {
  it("quantizes percent discounts down to rail minor units matching backend", () => {
    const target = {
      productId: "prod_1",
      priceId: "prc_1",
      amount: "9.99",
      currency: "USD",
      recurring: true,
    }
    // 15% of 999 cents = 149.85 -> floor = 149 cents = $1.49 off, net $8.50
    const cd = makeCustomerDiscount({}, { percent_bps: 1500 })
    const res = adj.selectDiscountForPrice([cd], target, undefined, undefined, NOW)
    assert.ok(res)
    assert.equal(res.discountAmount, "1.49")
    assert.equal(res.discountedAmount, "8.5")
    assert.equal(res.isFree, false)

    // JPY has 0 minor decimals: 15% of 999 JPY = floor(149.85) = 149 JPY off -> 850 JPY
    const jpyRes = adj.selectDiscountForPrice(
      [cd],
      { ...target, amount: "999", currency: "JPY" },
      undefined,
      undefined,
      NOW
    )
    assert.ok(jpyRes)
    assert.equal(jpyRes.discountAmount, "149")
    assert.equal(jpyRes.discountedAmount, "850")
  })

  it("enforces 100%-off rules for recurring, forever, provider-owned, and credit packs", () => {
    const recurringTarget = {
      productId: "prod_sub",
      priceId: "prc_sub",
      amount: "23",
      currency: "USD",
      recurring: true,
    }

    // 100% off once on engine-owned recurring -> allowed
    const once100 = makeCustomerDiscount(
      { id: "cd_once" },
      { percent_bps: 10000, duration: "once" }
    )
    const onceRes = adj.selectDiscountForPrice(
      [once100],
      recurringTarget,
      undefined,
      undefined,
      NOW
    )
    assert.ok(onceRes)
    assert.equal(onceRes.discountAmount, "23")
    assert.equal(onceRes.discountedAmount, "0")
    assert.equal(onceRes.isFree, true)

    // 100% off repeating (2 cycles) on engine-owned recurring -> allowed
    const rep100 = makeCustomerDiscount(
      { id: "cd_rep" },
      { percent_bps: 10000, duration: "repeating", duration_cycles: 2 }
    )
    const repRes = adj.selectDiscountForPrice(
      [rep100],
      recurringTarget,
      undefined,
      undefined,
      NOW
    )
    assert.ok(repRes)
    assert.equal(repRes.discountedAmount, "0")
    assert.equal(repRes.isFree, true)

    // 100% off forever on recurring -> rejected
    const forever100 = makeCustomerDiscount(
      { id: "cd_forever" },
      { percent_bps: 10000, duration: "forever" }
    )
    assert.equal(
      adj.selectDiscountForPrice(
        [forever100],
        recurringTarget,
        undefined,
        undefined,
        NOW
      ),
      null
    )

    // 100% off on provider-owned recurring -> rejected
    assert.equal(
      adj.selectDiscountForPrice(
        [once100],
        { ...recurringTarget, providerOwned: true },
        undefined,
        undefined,
        NOW
      ),
      null
    )

    // 100% off on credit pack or recurring credit-grant product -> rejected
    assert.equal(
      adj.selectDiscountForPrice(
        [once100],
        { ...recurringTarget, recurring: false, isCredit: true },
        undefined,
        undefined,
        NOW
      ),
      null
    )
    assert.equal(
      adj.selectDiscountForPrice(
        [once100],
        { ...recurringTarget, isCredit: true },
        undefined,
        undefined,
        NOW
      ),
      null
    )
  })

  it("ranks discounts deterministically by amount, expiry, created_at, and id", () => {
    const target = {
      productId: "prod_1",
      priceId: "prc_1",
      amount: "20",
      currency: "USD",
      recurring: true,
    }

    const small = makeCustomerDiscount(
      { id: "cd_a", expires_at: "2026-12-14T00:00:00.000Z" },
      { id: "dis_small", kind: "fixed", percent_bps: null, amount: "5", currency: "USD" }
    )
    const bigLater = makeCustomerDiscount(
      { id: "cd_b", expires_at: "2026-12-20T00:00:00.000Z" },
      { id: "dis_big1", kind: "percent", percent_bps: 5000 }
    )
    const bigSooner = makeCustomerDiscount(
      { id: "cd_c", expires_at: "2026-12-15T00:00:00.000Z" },
      { id: "dis_big2", kind: "percent", percent_bps: 5000 }
    )

    const winner = adj.selectDiscountForPrice(
      [small, bigLater, bigSooner],
      target,
      undefined,
      undefined,
      NOW
    )
    assert.equal(winner?.customerDiscount.id, "cd_c")
    assert.equal(winner?.discountAmount, "10")
  })

  it("filters out expired, pinned, exhausted, currency-mismatched, and out-of-scope discounts", () => {
    const target = {
      productId: "prod_1",
      priceId: "prc_1",
      amount: "10",
      currency: "USD",
      recurring: false,
    }
    const ineligible = [
      makeCustomerDiscount({ id: "cd_exp", expires_at: "2026-12-12T00:00:00.000Z" }),
      makeCustomerDiscount({ id: "cd_pin", checkout_session_id: "cs_open" }),
      makeCustomerDiscount(
        { id: "cd_max" },
        { max_redemptions: 5, times_redeemed: 5 }
      ),
      makeCustomerDiscount(
        { id: "cd_scope" },
        { applies_to_product_ids: ["prod_other"] }
      ),
      makeCustomerDiscount(
        { id: "cd_min" },
        { min_subtotal: "50", min_subtotal_currency: "USD" }
      ),
      makeCustomerDiscount(
        { id: "cd_eur" },
        { kind: "fixed", percent_bps: null, amount: "5", currency: "EUR" }
      ),
    ]
    assert.equal(
      adj.selectDiscountForPrice(ineligible, target, undefined, undefined, NOW),
      null
    )
  })

  it("applies same-currency fiat credit strictly currency-firewalled after discounts", () => {
    const balances = [
      {
        currency: "EUR",
        balance: "100",
        available_amount: "100",
        pending_amount: "0",
        overdraft_amount: "0",
        unit: null,
      },
      {
        currency: "TOKENS",
        balance: "500",
        available_amount: "500",
        pending_amount: "0",
        overdraft_amount: "0",
        unit: { code: "TOKENS", name: "Tokens", symbol: "TK", scale: 0 },
      },
      {
        currency: "USD",
        balance: "4",
        available_amount: "4",
        pending_amount: "0",
        overdraft_amount: "0",
        unit: null,
      },
    ]

    // EUR balance and custom unit never apply to USD; $4 USD credit reduces $23 -> $11.50 (50% off) -> $7.50
    const cd = makeCustomerDiscount({}, { percent_bps: 5000, duration: "once" })
    const res = adj.computePriceAdjustment(
      {
        productId: "prod_1",
        priceId: "prc_1",
        amount: "23",
        currency: "USD",
        recurring: true,
      },
      { discounts: [cd], creditBalances: balances, nowMs: NOW }
    )
    assert.equal(res.discount?.discountAmount, "11.5")
    assert.equal(res.afterDiscountAmount, "11.5")
    assert.equal(res.credit?.creditApplied, "4")
    assert.equal(res.finalAmount, "7.5")
    assert.equal(res.isAdjusted, true)
    assert.equal(res.isFreeFirstCycle, false)

    // Full credit coverage on recurring ($20 credit on $15 plan) -> $0 due today, isFreeFirstCycle = true
    const fullCreditRes = adj.computePriceAdjustment(
      {
        productId: "prod_1",
        priceId: "prc_1",
        amount: "15",
        currency: "USD",
        recurring: true,
      },
      {
        creditBalances: [
          {
            currency: "USD",
            balance: "20",
            available_amount: "20",
            pending_amount: "0",
            overdraft_amount: "0",
            unit: null,
          },
        ],
        nowMs: NOW,
      }
    )
    assert.equal(fullCreditRes.credit?.creditApplied, "15")
    assert.equal(fullCreditRes.finalAmount, "0")
    assert.equal(fullCreditRes.isFreeFirstCycle, true)
  })

  it("never draws prepaid fiat credit for credit packs or recurring credit-grant products", () => {
    const usdBalance = [
      {
        currency: "USD",
        balance: "50",
        available_amount: "50",
        pending_amount: "0",
        overdraft_amount: "0",
        unit: null,
      },
    ]
    const halfOff = makeCustomerDiscount({}, { percent_bps: 5000, duration: "once" })

    // One-time credit pack: credit balance must NOT apply; <100% discount still applies.
    const oneTimeCreditPack = adj.computePriceAdjustment(
      {
        productId: "prod_pack",
        priceId: "prc_pack",
        amount: "20",
        currency: "USD",
        recurring: false,
        isCredit: true,
      },
      { discounts: [halfOff], creditBalances: usdBalance, nowMs: NOW }
    )
    assert.equal(oneTimeCreditPack.discount?.discountAmount, "10")
    assert.equal(oneTimeCreditPack.credit, null)
    assert.equal(oneTimeCreditPack.finalAmount, "10")
    assert.equal(oneTimeCreditPack.isAdjusted, true)

    // Recurring credit-grant product with no discount: credit balance must NOT apply.
    const recurringCreditPlan = adj.computePriceAdjustment(
      {
        productId: "prod_credits_sub",
        priceId: "prc_credits_sub",
        amount: "25",
        currency: "USD",
        recurring: true,
        isCredit: true,
      },
      { creditBalances: usdBalance, nowMs: NOW }
    )
    assert.equal(recurringCreditPlan.credit, null)
    assert.equal(recurringCreditPlan.finalAmount, "25")
    assert.equal(recurringCreditPlan.isAdjusted, false)
    assert.equal(recurringCreditPlan.isFreeFirstCycle, false)
  })
})

describe("billing-ui context invalidation and SSR surfaces for #1772", () => {
  it("registers discounts resource and discount.claimed invalidation", () => {
    assert.ok(reactEntry.BILLING_RESOURCES.includes("discounts"))
    const initial = reactEntry.initialBillingVersions()
    assert.equal(initial.discounts, 0)
    assert.deepEqual(
      reactEntry.resourcesForChange({
        type: "discount.claimed",
        discountId: "dis_1",
      }),
      ["discounts"]
    )
    assert.ok(
      reactEntry
        .resourcesForChange({ type: "invoice.paid", invoiceId: "in_1" })
        .includes("discounts")
    )
  })

  it("renders BuyButton with 100%-off first-month offer and credit indicator", () => {
    const client = mainEntry.createBillingClient({
      baseUrl: "https://example.test/v1",
      fetch: async () => new Response("{}", { status: 200 }),
    })
    const price = {
      id: "prc_pro_monthly",
      product_id: "prod_pro",
      kind: "fixed",
      currency: "USD",
      fixed: {
        unit_amount: "23",
        billing_interval_months: 1,
      },
    }
    const once100 = makeCustomerDiscount(
      {},
      { percent_bps: 10000, duration: "once" }
    )
    const html = renderToStaticMarkup(
      React.createElement(
        mainEntry.BillingProvider,
        {
          client,
          config: { capabilities: { route_groups: {}, features: {} }, currencies: [{ code: "USD", decimals: 6, minor_decimals: 2 }] },
          customerConfig: { merchant: { slug: "demo", embed_origins: [] }, payment: { psps: [], billing_fields: { name: "required", country: "required", postal_code: "required", address: "off" } }, pricing_units: [] },
        },
        React.createElement(mainEntry.BuyButton, {
          price,
          signedIn: false,
          customerDiscounts: [once100],
          creditBalances: [],
          onPaid: () => undefined,
          onSignInRequired: () => undefined,
        })
      )
    )
    assert.match(html, /Start free first month/)
    assert.match(html, /data-testid="buy-button-offer"/)
    assert.match(html, /100% off/)
  })

  it("renders CheckoutPayment $0 first-cycle recurring copy with no promo-code input", () => {
    const client = mainEntry.createBillingClient({
      baseUrl: "https://example.test/v1",
      fetch: async () => new Response("{}", { status: 200 }),
    })
    const session = {
      id: "cs_zero_1",
      customer_id: "cus_1",
      origin: "customer",
      status: "open",
      currency: "USD",
      subtotal: "23",
      discount_amount: "23",
      total: "0",
      credited_amount: "0",
      amount_due: "0",
      discount: {
        discount_id: "dis_1",
        name: "First Month Free",
        kind: "percent",
        percent_bps: 10000,
        duration: "once",
      },
      lines: [
        {
          price_id: "prc_pro",
          product_id: "prod_pro",
          description: "Pro Monthly",
          unit_amount: "23",
          amount: "23",
          discount_amount: "23",
          billing_interval_months: 1,
        },
      ],
      payment: {
        status: "requires_payment_method",
      },
      payment_options: [
        {
          psp_id: "psp_nmi_1",
          rail: "nmi",
          accepts: ["saved_card", "new_card"],
        },
      ],
      created_at: "2026-12-13T12:00:00.000Z",
      expires_at: "2026-12-14T12:00:00.000Z",
    }
    const html = renderToStaticMarkup(
      React.createElement(
        mainEntry.BillingProvider,
        {
          client,
          config: { capabilities: { route_groups: {}, features: {} }, currencies: [{ code: "USD", decimals: 6, minor_decimals: 2 }] },
          customerConfig: {
            merchant: { slug: "demo", embed_origins: [] },
            payment: {
              psps: [
                {
                  psp_id: "psp_nmi_1",
                  rail: "nmi",
                  display_name: "Card",
                  config: { tokenization_key: "tok_test" },
                },
              ],
              billing_fields: {
                name: "required",
                country: "required",
                postal_code: "required",
                address: "off",
              },
            },
            pricing_units: [],
          },
        },
        React.createElement(mainEntry.CheckoutPayment, {
          sessionId: session.id,
          session,
        })
      )
    )
    assert.match(html, /Due today/)
    assert.match(html, /\$0\.00/)
    assert.match(html, /data-testid="checkout-zero-recurring-terms"/)
    assert.match(html, /Then \$23\.00 \/ month/)
    assert.match(html, /data-testid="checkout-zero-verify-note"/)
    assert.doesNotMatch(html, /promo|coupon/i)
  })
})
