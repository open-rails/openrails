import assert from "node:assert/strict"
import path from "node:path"
import { after, before, describe, it } from "node:test"
import { createServer } from "vite"

const root = path.resolve(import.meta.dirname, "..")
let ssr

before(async () => {
  ssr = await createServer({
    root,
    configFile: path.join(root, "vite.config.ts"),
    logLevel: "error",
    server: { middlewareMode: true },
  })
})

after(async () => {
  await ssr?.close()
})

describe("Pass-4 dunning, lists, details, and financial modal helpers", () => {
  it("dunningAttempt and dunningSummary handle 72h cutoff (0 of 0) and waiting_for_new_card", async () => {
    const dunningPage = await ssr.ssrLoadModule(
      "/src/admin/pages/subscriptions/dunning-page.tsx"
    )
    const dunning = await ssr.ssrLoadModule(
      "/src/admin/pages/subscriptions/dunning.ts"
    )

    const cutoffCase = {
      paused: false,
      pause_reason: "",
      invoice_id: "in_1",
      attempts: 0,
      retries_left: 0,
      next_retry_at: null,
      final_retry_at: null,
      waiting_for_new_card: false,
      last_failure_reason: "insufficient_funds",
      amount: "20",
      currency: "USD",
      resumed: true,
    }
    assert.equal(
      dunningPage.dunningAttempt(cutoffCase),
      "Skipped near next billing"
    )
    assert.equal(
      dunning.dunningSummary(cutoffCase),
      "Skipped near next billing"
    )

    const waitingNoDeadline = {
      ...cutoffCase,
      waiting_for_new_card: true,
      last_failure_reason: "expired_card",
    }
    assert.equal(
      dunningPage.dunningAttempt(waitingNoDeadline),
      "Waiting on new card"
    )
    assert.equal(
      dunning.dunningSummary(waitingNoDeadline),
      "Waiting on new card"
    )

    const waitingWithAttempts = {
      ...cutoffCase,
      attempts: 2,
      waiting_for_new_card: true,
    }
    assert.equal(
      dunningPage.dunningAttempt(waitingWithAttempts),
      "2 declined · waiting on new card"
    )
  })

  it("periodEnd falls back to provider_schedule.next_billing_at when current_period_ends_at is null", async () => {
    const subsIndex = await ssr.ssrLoadModule(
      "/src/admin/pages/subscriptions/index.tsx"
    )
    assert.equal(
      subsIndex.periodEnd({
        status: "active",
        ended_at: null,
        current_period_ends_at: null,
        provider_schedule: { next_billing_at: "2027-01-15T00:00:00Z" },
      }),
      "2027-01-15T00:00:00Z"
    )
    assert.equal(
      subsIndex.periodEnd({
        status: "ended",
        ended_at: "2026-10-01T00:00:00Z",
        current_period_ends_at: null,
        provider_schedule: { next_billing_at: "2027-01-15T00:00:00Z" },
      }),
      "2026-10-01T00:00:00Z"
    )
  })

  it("cancelMembershipDescription avoids past-date 'keeps until' copy on past_due subs", async () => {
    const detail = await ssr.ssrLoadModule(
      "/src/admin/pages/subscriptions/detail.tsx"
    )
    const now = new Date("2026-12-10T12:00:00Z")
    const pastDueText = detail.cancelMembershipDescription({
      who: "Alice",
      access: "Premium",
      revokeAccess: false,
      status: "past_due",
      periodEnd: "2026-11-14T00:00:00Z",
      now,
    })
    assert.doesNotMatch(pastDueText, /keeps Premium until/)
    assert.match(pastDueText, /paid period ended on/i)

    const activeFutureText = detail.cancelMembershipDescription({
      who: "Alice",
      access: "Membership",
      revokeAccess: false,
      status: "active",
      periodEnd: "2027-01-14T00:00:00Z",
      now,
    })
    assert.match(activeFutureText, /keeps Membership until/)
  })

  it("product-access labels book_history, sorts active first, and identifies noisy grace grants", async () => {
    const pa = await ssr.ssrLoadModule(
      "/src/admin/pages/customers/product-access.tsx"
    )
    assert.equal(
      pa.accessSource({ source_type: "book_history", grant_reason: null }),
      "Imported history"
    )
    assert.equal(
      pa.accessSource({ source_type: "grant", grant_reason: "staff" }),
      "Granted by staff"
    )

    const sorted = pa.sortProductAccessGrants([
      { id: "1", status: "expired" },
      { id: "2", status: "revoked" },
      { id: "3", status: "active" },
      { id: "4", status: "scheduled" },
      { id: "5", status: "active" },
    ])
    assert.deepEqual(
      sorted.map((g) => g.id),
      ["3", "5", "4", "1", "2"]
    )

    assert.equal(
      pa.isNoisyGraceGrant({
        source_type: "grace",
        ends_at: null,
        status: "active",
      }),
      true
    )
    assert.equal(
      pa.isNoisyGraceGrant({
        source_type: "grace",
        ends_at: "2026-12-20T00:00:00Z",
        status: "active",
      }),
      false
    )
    assert.equal(
      pa.isNoisyGraceGrant({
        source_type: "subscription",
        ends_at: null,
        status: "active",
      }),
      false
    )
  })

  it("invoiceOriginLabel classifies imported checkout invoices as Imported and invoiceSourceLabel humanizes", async () => {
    const invoicesIndex = await ssr.ssrLoadModule(
      "/src/admin/pages/invoices/index.tsx"
    )
    const invoicesDetail = await ssr.ssrLoadModule(
      "/src/admin/pages/invoices/detail.tsx"
    )
    assert.equal(
      invoicesIndex.invoiceOriginLabel({
        origin: "checkout",
        source: { kind: "import_payment", key: "nmi:123" },
        collection_owner: "provider",
      }),
      "Imported"
    )
    assert.equal(
      invoicesIndex.invoiceOriginLabel({
        origin: "checkout",
        source: null,
        collection_owner: "engine",
      }),
      "Purchase"
    )
    assert.equal(
      invoicesDetail.invoiceSourceLabel("import_payment"),
      "Imported payment"
    )
  })

  it("applyToInvoiceDisabledReason explains NMI-scheduled open invoices", async () => {
    const cnModel = await ssr.ssrLoadModule(
      "/src/admin/pages/invoices/credit-note-model.ts"
    )
    const reason = cnModel.applyToInvoiceDisabledReason({
      status: "open",
      origin: "subscription",
      collection_owner: "nmi_schedule",
      payment: { status: "requires_payment_method" },
    })
    assert.match(reason, /NMI/)
  })

  it("formatRefundChannel formats PSP key and rail cleanly instead of raw lowercase", async () => {
    const payDetail = await ssr.ssrLoadModule(
      "/src/admin/pages/payments/detail.tsx"
    )
    assert.equal(
      payDetail.formatRefundChannel("nmi", "rail", "mobius"),
      "mobius (NMI)"
    )
    assert.equal(payDetail.formatRefundChannel("nmi", "rail"), "NMI")
    assert.equal(
      payDetail.formatRefundChannel("stripe", "rail", "main"),
      "main (Stripe)"
    )
  })

  it("meterProductName resolves product display name instead of raw price_id", async () => {
    const metering = await ssr.ssrLoadModule(
      "/src/admin/pages/catalog/metering.tsx"
    )
    const priceById = new Map([
      ["pro:tokens", { id: "pro:tokens", product_id: "prod_1" }],
    ])
    const productById = new Map([
      ["prod_1", { id: "prod_1", key: "pro", display_name: "Pro Plan" }],
    ])
    const productByKey = new Map([
      ["pro", { id: "prod_1", key: "pro", display_name: "Pro Plan" }],
    ])

    assert.equal(
      metering.meterProductName(
        { price_id: "pro:tokens", plan_price_ids: [] },
        priceById,
        productById,
        productByKey
      ),
      "Pro Plan"
    )
    assert.equal(
      metering.meterProductName(
        { price_id: "pro:fallback_price", plan_price_ids: [] },
        new Map(),
        productById,
        productByKey
      ),
      "Pro Plan"
    )
    assert.equal(
      metering.meterProductName(
        { price_id: null, plan_price_ids: [] },
        priceById,
        productById,
        productByKey
      ),
      "—"
    )
  })
})
