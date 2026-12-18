import assert from "node:assert/strict"
import path from "node:path"
import { after, before, describe, it } from "node:test"
import React from "react"
import { renderToStaticMarkup } from "react-dom/server"
import { QueryClient, QueryClientProvider } from "@tanstack/react-query"
import { createServer } from "vite"

const root = path.resolve(import.meta.dirname, "..")

const stubAuth = {
  authFetch: async () =>
    new Response(JSON.stringify({}), {
      status: 200,
      headers: { "Content-Type": "application/json" },
    }),
}

let ssr
let namesMod
let infoMod
let libMod
let rangeMod
let incompleteMod
let bannerMod
let reportsModelMod
let reportsMod
let paymentsMod
let dunningMod
let dunningPageMod
let filteredPagesMod
let registryMod
let AdminContext
let createAdminServices
let AdminUIContext
let AdminRouter
let ConfirmProvider

before(async () => {
  ssr = await createServer({
    root,
    configFile: path.join(root, "vite.config.ts"),
    logLevel: "error",
    server: { middlewareMode: true },
    appType: "custom",
  })
  namesMod = await ssr.ssrLoadModule("/src/admin/pages/dashboard/names.ts")
  infoMod = await ssr.ssrLoadModule("/src/admin/pages/dashboard/info.ts")
  libMod = await ssr.ssrLoadModule("/src/admin/pages/dashboard/lib.ts")
  rangeMod = await ssr.ssrLoadModule("/src/admin/pages/dashboard/range.ts")
  incompleteMod = await ssr.ssrLoadModule(
    "/src/admin/pages/dashboard/incomplete.ts"
  )
  bannerMod = await ssr.ssrLoadModule(
    "/src/admin/pages/dashboard/data-completeness-banner.tsx"
  )
  reportsModelMod = await ssr.ssrLoadModule(
    "/src/admin/pages/dashboard/reports-model.ts"
  )
  reportsMod = await ssr.ssrLoadModule("/src/admin/pages/dashboard/reports.tsx")
  paymentsMod = await ssr.ssrLoadModule("/src/admin/pages/payments/index.tsx")
  dunningMod = await ssr.ssrLoadModule(
    "/src/admin/pages/subscriptions/dunning.ts"
  )
  dunningPageMod = await ssr.ssrLoadModule(
    "/src/admin/pages/subscriptions/dunning-page.tsx"
  )
  filteredPagesMod = await ssr.ssrLoadModule("/src/admin/lib/filtered-pages.ts")
  registryMod = await ssr.ssrLoadModule(
    "/src/admin/pages/dashboard/registry.ts"
  )
  ;({ AdminContext, createAdminServices } = await ssr.ssrLoadModule(
    "/src/admin/context.tsx"
  ))
  ;({ AdminUIContext } = await ssr.ssrLoadModule("/src/admin/ui-context.tsx"))
  ;({ AdminRouter } = await ssr.ssrLoadModule("/src/admin/router.tsx"))
  ;({ ConfirmProvider } = await ssr.ssrLoadModule(
    "/src/admin/components/confirm.tsx"
  ))
})

after(async () => {
  await ssr?.close()
})

function renderAdmin(element, { pathname, search = "", seed }) {
  const merchant = { id: "m_1", slug: "acme", display_name: "Acme" }
  const services = createAdminServices({
    namespace: "pass6-test",
    isCurrent: () => true,
    baseUrl: "https://example.test/v1",
    auth: stubAuth,
    merchant,
  })
  const queryClient = new QueryClient({
    defaultOptions: { queries: { gcTime: 0, retry: false } },
  })
  queryClient.setQueryData(services.adminQueries.access().queryKey, {
    scope_id: "m_1",
    admin: "manage",
    catalog: "read",
    merchant_config: "read",
    pending_actions: "read",
    deployment_incidents: "none",
    metrics: true,
  })
  if (seed) seed(queryClient, services)
  try {
    return renderToStaticMarkup(
      React.createElement(
        AdminUIContext.Provider,
        { value: { namespace: "pass6-test" } },
        React.createElement(
          AdminContext.Provider,
          {
            value: {
              host: {},
              services,
              activeMerchant: merchant,
              basePath: "/admin/billing",
            },
          },
          React.createElement(
            QueryClientProvider,
            { client: queryClient },
            React.createElement(
              AdminRouter,
              {
                basePath: "/admin/billing",
                navigation: { pathname, search, navigate: () => {} },
              },
              React.createElement(ConfirmProvider, null, element)
            )
          )
        )
      )
    )
  } finally {
    queryClient.clear()
  }
}

describe("Pass-6 #1750 & #1751 billing-ui fixes", () => {
  it("registers committed_nrr with daily sparkline grain on <=183d and adds returning member_state", () => {
    assert.ok(namesMod.MEASURE_NAMES.committed_nrr)
    assert.equal(
      rangeMod.sparkQuery(
        { measures: ["committed_nrr"], range: { last: "30d" } },
        true
      ).grain,
      "day"
    )
    assert.equal(
      rangeMod.sparkQuery(
        { measures: ["committed_nrr"], range: { last: "3m" } },
        true
      ).grain,
      "day"
    )
    assert.equal(
      rangeMod.sparkQuery(
        { measures: ["committed_nrr"], range: { last: "12m" } },
        true
      ).grain,
      "month"
    )
    // Regular ratios still use week on 30d.
    assert.equal(
      rangeMod.sparkQuery(
        { measures: ["authorization_rate"], range: { last: "30d" } },
        true
      ).grain,
      "week"
    )

    const returning = libMod.dimValue("member_state", "returning")
    assert.ok(returning)
    assert.equal(returning.label, "Returning")
    assert.equal(returning.color, "var(--chart-2)")
    assert.equal(libMod.dimValueLabel("member_state", "returning"), "Returning")

    const reg = registryMod.registry({
      measures: [
        { name: "committed_nrr", class: "ratio", unit: "ratio", dims: [] },
      ],
      dimensions: [],
    })
    const info = infoMod.tileInfo(
      {
        id: "kpi-nrr",
        title: "NRR",
        viz: "kpi",
        query: { measures: ["committed_nrr"], range: { last: "30d" } },
        grid: { x: 0, y: 0, w: 3, h: 3 },
      },
      undefined,
      reg
    )
    assert.match(info.what, /30-day/i)
  })

  it("never hides real rate drops or fabricates carried-forward nulls in sparklines", () => {
    const reg = registryMod.registry({
      measures: [
        { name: "cash", class: "additive", unit: "money", dims: [] },
        { name: "sales_customers", class: "distinct", unit: "count", dims: [] },
        { name: "authorization_rate", class: "ratio", unit: "ratio", dims: [] },
        { name: "committed_nrr", class: "ratio", unit: "ratio", dims: [] },
        { name: "mrr", class: "snapshot", unit: "money", dims: [] },
        { name: "cmrr", class: "difference", unit: "money", dims: [] },
      ],
      dimensions: [],
    })
    assert.equal(incompleteMod.isAccumulatingFlowOnly(["cash"], reg), true)
    assert.equal(
      incompleteMod.isAccumulatingFlowOnly(["sales_customers"], reg),
      true
    )
    assert.equal(
      incompleteMod.isAccumulatingFlowOnly(["authorization_rate"], reg),
      false
    )
    assert.equal(
      incompleteMod.isAccumulatingFlowOnly(["committed_nrr"], reg),
      false
    )
    assert.equal(incompleteMod.isAccumulatingFlowOnly(["mrr"], reg), false)
    assert.equal(incompleteMod.isAccumulatingFlowOnly(["cmrr"], reg), false)

    // Rate drop in partial bucket is preserved (not overwritten with anchor 0.85).
    const ratePrepared = incompleteMod.prepareSparklineData(
      [
        { bucket: "Dec 11", "series-0": 0.85 },
        { bucket: "Dec 12", "series-0": 0.62 },
      ],
      [{ key: "series-0" }],
      1,
      false
    )
    assert.equal(
      ratePrepared.data[1][incompleteMod.tailKey("series-0")],
      0.62
    )

    // Snapshot with explicit backend null stays null (never carries anchor 50000 forward).
    const snapPrepared = incompleteMod.prepareSparklineData(
      [
        { bucket: "Dec 10", "series-0": 50000 },
        { bucket: "Dec 11", "series-0": null },
        { bucket: "Dec 12", "series-0": null },
      ],
      [{ key: "series-0" }],
      1,
      false
    )
    assert.equal(
      snapPrepared.data[1][incompleteMod.tailKey("series-0")],
      null
    )
    assert.equal(
      snapPrepared.data[2][incompleteMod.tailKey("series-0")],
      null
    )

    // Additive flow with explicit null also stays null (not fabricated), while
    // in-progress 0 holds last complete value flat.
    const flowNull = incompleteMod.prepareSparklineData(
      [
        { bucket: "Dec 10", "series-0": 2600 },
        { bucket: "Dec 11", "series-0": null },
      ],
      [{ key: "series-0" }],
      1,
      true
    )
    assert.equal(flowNull.data[1][incompleteMod.tailKey("series-0")], null)
  })

  it("shows DataCompletenessBanner even when awaitingMRR > 0 and warns on Monthly revenue report", () => {
    const connections = [
      {
        psp: {
          id: "psp_mobius",
          key: "mobius",
          rail: "nmi",
          environment: "live",
          archived: false,
          freshness: {
            current: true,
            known_through: "2026-12-12T00:00:00Z",
            awaiting: [],
          },
        },
        active_subscriptions: 1600,
      },
      {
        psp: {
          id: "psp_ccbill",
          key: "ccbill",
          rail: "ccbill",
          environment: "live",
          archived: false,
          freshness: {
            current: false,
            known_through: null,
            awaiting: [{ currency: "USD", mrr: "200.00" }],
          },
        },
        active_subscriptions: 240,
      },
    ]
    const payments = {
      columns: [
        { name: "psp", kind: "dimension" },
        { name: "payments", kind: "measure", unit: "count" },
      ],
      rows: [["psp_mobius", 5000]],
    }
    const incomplete = bannerMod.findIncompletePSPs(connections, payments)
    assert.equal(incomplete.length, 1)
    assert.equal(incomplete[0].key, "ccbill")
    assert.equal(incomplete[0].hasAwaitingMRR, true)
    assert.equal(incomplete[0].paymentsUnknown, false)

    // When PAYMENTS_BY_PSP returns null for a syncing PSP (already landing real
    // payments), the banner reports syncing history instead of "0 recorded payments".
    const syncingPayments = {
      columns: [
        { name: "psp", kind: "dimension" },
        { name: "payments", kind: "measure", unit: "count" },
      ],
      rows: [
        ["psp_mobius", 5000],
        ["psp_ccbill", null],
      ],
    }
    const incompleteSyncing = bannerMod.findIncompletePSPs(
      connections,
      syncingPayments
    )
    assert.equal(incompleteSyncing.length, 1)
    assert.equal(incompleteSyncing[0].paymentsUnknown, true)

    const bannerSyncingHtml = renderAdmin(
      React.createElement(bannerMod.DataCompletenessBanner),
      {
        pathname: "/admin/billing",
        seed: (qc, services) => {
          qc.setQueryData(services.adminQueries.connections().queryKey, {
            data: connections,
          })
          qc.setQueryData(
            services.adminQueries.widgetMetrics({
              measures: ["payments"],
              by: ["psp"],
              range: { last: "12m" },
            }).queryKey,
            syncingPayments
          )
        },
      }
    )
    assert.ok(bannerSyncingHtml.includes("history is still syncing"))
    assert.ok(
      bannerSyncingHtml.includes(
        "totals are partial until provider catch-up completes"
      )
    )
    assert.equal(bannerSyncingHtml.includes("0 recorded payments"), false)
    assert.equal(bannerSyncingHtml.includes("exclude this PSP"), false)

    const bannerZeroHtml = renderAdmin(
      React.createElement(bannerMod.DataCompletenessBanner),
      {
        pathname: "/admin/billing",
        seed: (qc, services) => {
          qc.setQueryData(services.adminQueries.connections().queryKey, {
            data: connections,
          })
          qc.setQueryData(
            services.adminQueries.widgetMetrics({
              measures: ["payments"],
              by: ["psp"],
              range: { last: "12m" },
            }).queryKey,
            payments
          )
        },
      }
    )
    assert.ok(bannerZeroHtml.includes("0 recorded payments"))
    assert.equal(bannerZeroHtml.includes("exclude this PSP"), false)

    assert.equal(
      libMod.partialBoundLabel(["ccbill"], "partial_syncing"),
      "Partial · ccbill syncing"
    )
    assert.equal(
      libMod.partialBoundLabel(["ccbill"], "lower_bound"),
      "Partial · ccbill syncing"
    )
    assert.equal(
      libMod.partialBoundLabel(["ccbill"], "partial"),
      "Partial · ccbill syncing"
    )

    // Monthly revenue report renders partial-syncing warning when an undated PSP exists.
    const html = renderAdmin(React.createElement(reportsMod.ReportsPage), {
      pathname: "/admin/billing/reports",
      search: "",
      seed: (qc, services) => {
        qc.setQueryData(
          services.adminQueries.metricsPage({
            range: { last: "30d" },
            currency: "",
          }).queryKey,
          {
            range: { from: "2026-11-12T00:00:00Z", to: "2026-12-12T00:00:00Z" },
            timezone: "UTC",
            currencies: ["USD"],
            currency: "USD",
            freshness: [
              {
                psp_id: "psp_mobius",
                key: "mobius",
                rail: "nmi",
                current: true,
                has_data: true,
                known_through: "2026-12-12T00:00:00Z",
                awaiting: [],
              },
              {
                psp_id: "psp_ccbill",
                key: "ccbill",
                rail: "ccbill",
                current: false,
                has_data: true,
                known_through: null,
                awaiting: [],
              },
            ],
            products: [],
          }
        )
      },
    })
    assert.ok(html.includes('data-testid="revenue-completeness-warning"'))
    assert.ok(html.includes("Partial · ccbill syncing"))
    assert.ok(
      html.includes("Recognized and deferred revenue are partial while")
    )
    assert.equal(html.includes("Excludes ccbill"), false)
  })

  it("routes Payments All/Succeeded to /v1/payments while keeping Failed and Health deep-links on attempts", () => {
    assert.equal(paymentsMod.paymentsTabSource("", {}), "payments")
    assert.equal(paymentsMod.paymentsTabSource("succeeded", {}), "payments")
    assert.equal(
      paymentsMod.paymentsTabSource("", { transaction_id: "tx_hist_1" }),
      "payments"
    )
    assert.equal(
      paymentsMod.paymentsTabSource("succeeded", { customer_id: "cus_1" }),
      "payments"
    )
    assert.equal(paymentsMod.paymentsTabSource("failed", {}), "attempts")
    assert.equal(
      paymentsMod.paymentsTabSource("", { reason: "insufficient_funds" }),
      "attempts"
    )
    assert.equal(
      paymentsMod.paymentsTabSource("", { outcome: "declined" }),
      "attempts"
    )
    assert.equal(paymentsMod.paymentsTabSource("refunded", {}), "payments")
    assert.equal(paymentsMod.paymentsTabSource("disputed", {}), "payments")

    assert.deepEqual(
      paymentsMod.paymentStatus({ kind: "charge", status: "succeeded" }),
      { label: "Succeeded", tone: "settled" }
    )
    assert.deepEqual(
      paymentsMod.paymentStatus({ kind: "charge", status: "refunded" }),
      { label: "Refunded", tone: "refunded" }
    )
    assert.deepEqual(
      paymentsMod.paymentStatus({
        kind: "charge",
        status: "partially_refunded",
      }),
      { label: "Partially refunded", tone: "refunded" }
    )
    assert.deepEqual(
      paymentsMod.paymentStatus({ kind: "chargeback", status: "succeeded" }),
      { label: "Chargeback", tone: "failed" }
    )
  })

  it("aligns dunningSummary with dunningAttempt total-attempts convention", () => {
    const resumedFirst = {
      paused: false,
      pause_reason: "",
      invoice_id: "in_1",
      attempts: 0,
      retries_left: 5,
      next_retry_at: null,
      final_retry_at: null,
      waiting_for_new_card: false,
      last_failure_reason: "insufficient_funds",
      amount: "20",
      currency: "USD",
      resumed: true,
    }
    assert.equal(dunningPageMod.dunningAttempt(resumedFirst), "Attempt 1 of 6")
    assert.equal(dunningMod.dunningSummary(resumedFirst), "Attempt 1 of 6")
    assert.equal(
      dunningMod.dunningSummary({
        ...resumedFirst,
        paused: true,
        pause_reason: "provider_writes_disabled",
      }),
      "Attempt 1 of 6 · Paused (read-only mode)"
    )

    const skipped = dunningPageMod.dunningSkippedSummary({
      recoverable: {
        count: 421,
        mrr: [{ currency: "USD", amount: "8420" }],
      },
      auto_retrying: {
        count: 327,
        mrr: [{ currency: "USD", amount: "6540" }],
      },
      resumed_backlog: {
        count: 327,
        mrr: [{ currency: "USD", amount: "6540" }],
      },
      waiting_on_new_card: {
        count: 43,
        mrr: [{ currency: "USD", amount: "860" }],
      },
      non_recoverable_30d: { count: 0, mrr: [] },
      aging: [],
    })
    assert.equal(skipped.count, 51)
    assert.deepEqual(skipped.mrr, [{ currency: "USD", amount: "1020" }])

    const dunningHtml = renderAdmin(
      React.createElement(dunningPageMod.DunningPage),
      {
        pathname: "/admin/billing/dunning",
        seed: (qc, services) => {
          qc.setQueryData(services.adminQueries.dunningPlan().queryKey, {
            attempts_per_day: 25,
            cases: [],
            truncated: false,
            summary: {
              recoverable: {
                count: 421,
                mrr: [{ currency: "USD", amount: "8420" }],
              },
              auto_retrying: {
                count: 327,
                mrr: [{ currency: "USD", amount: "6540" }],
              },
              resumed_backlog: {
                count: 327,
                mrr: [{ currency: "USD", amount: "6540" }],
              },
              waiting_on_new_card: {
                count: 43,
                mrr: [{ currency: "USD", amount: "860" }],
              },
              non_recoverable_30d: { count: 0, mrr: [] },
              aging: [],
            },
          })
        },
      }
    )
    assert.ok(dunningHtml.includes('data-testid="dunning-skipped-caption"'))
    assert.ok(dunningHtml.includes("Includes 51 skipped near next billing"))
  })

  it("filters reversed/upgrade cancellations and flags mixed MTD cutoffs on Monthly renewals", () => {
    const cq = reportsModelMod.cancellationsQuery(
      { from: "2026-11-01", to: "2026-12-12" },
      undefined,
      "UTC"
    )
    assert.deepEqual(cq.measures, ["cancellations"])
    assert.deepEqual(cq.filters.reversed, ["false"])
    assert.equal(cq.filters.end_reason.includes("upgrade"), false)
    assert.equal(cq.filters.end_reason.includes("abandoned"), false)
    assert.equal(cq.filters.end_reason.includes("user"), true)

    const notice = reportsModelMod.monthlyCutoffNotice(
      { known_through: "2026-12-12T12:00:00Z", columns: [], rows: [] },
      { known_through: "2026-12-10T17:31:44Z", columns: [], rows: [] },
      undefined,
      "UTC"
    )
    assert.ok(notice)
    assert.equal(notice.renewalsThrough, "2026-12-12")
    assert.equal(notice.churnThrough, "2026-12-10")
    assert.match(notice.label, /Dec 12/)
    assert.match(notice.label, /Dec 10/)

    // Same known_through day yields no mixed-cutoff notice.
    assert.equal(
      reportsModelMod.monthlyCutoffNotice(
        { known_through: "2026-12-12T12:00:00Z", columns: [], rows: [] },
        { known_through: "2026-12-12T08:00:00Z", columns: [], rows: [] },
        undefined,
        "UTC"
      ),
      null
    )
  })

  it("paginates client-filtered lists accurately without overflow, skips, or bogus cursors", async () => {
    // 1. Renewing soon: 100 matching items on pageSize 50 -> exact 50 + 50, zero skips.
    const allSubs = Array.from({ length: 100 }, (_, i) => ({
      id: `sub_${i + 1}`,
      match: true,
    }))
    const fetchSubs = async (limit, cursor) => {
      const start = cursor ? Number(cursor) : 0
      const slice = allSubs.slice(start, start + limit)
      const next = start + limit < allSubs.length ? String(start + limit) : null
      return { data: slice, next_cursor: next }
    }
    const p1 = await filteredPagesMod.scanFilteredPage(
      fetchSubs,
      (x) => x.match,
      { pageSize: 50, batchLimit: 100 }
    )
    assert.equal(p1.data.length, 50)
    assert.equal(p1.data[0].id, "sub_1")
    assert.equal(p1.data[49].id, "sub_50")
    assert.ok(p1.next_cursor)

    const p2 = await filteredPagesMod.scanFilteredPage(
      fetchSubs,
      (x) => x.match,
      { pageSize: 50, cursor: p1.next_cursor, batchLimit: 100 }
    )
    assert.equal(p2.data.length, 50)
    assert.equal(p2.data[0].id, "sub_51")
    assert.equal(p2.data[49].id, "sub_100")
    assert.equal(p2.next_cursor, null)

    // 2. Invoices Origin=Imported: 250 non-imported followed by 40 imported -> full 25-row page 1 + 15-row page 2.
    const allInvs = [
      ...Array.from({ length: 250 }, (_, i) => ({
        id: `sub_inv_${i}`,
        imported: false,
      })),
      ...Array.from({ length: 40 }, (_, i) => ({
        id: `imp_inv_${i + 1}`,
        imported: true,
      })),
    ]
    const fetchInvs = async (limit, cursor) => {
      const start = cursor ? Number(cursor) : 0
      const slice = allInvs.slice(start, start + limit)
      const next = start + limit < allInvs.length ? String(start + limit) : null
      return { data: slice, next_cursor: next }
    }
    const imp1 = await filteredPagesMod.scanFilteredPage(
      fetchInvs,
      (x) => x.imported,
      { pageSize: 25, batchLimit: 200 }
    )
    assert.equal(imp1.data.length, 25)
    assert.equal(imp1.data[0].id, "imp_inv_1")
    assert.equal(imp1.data[24].id, "imp_inv_25")
    assert.ok(imp1.next_cursor)

    const imp2 = await filteredPagesMod.scanFilteredPage(
      fetchInvs,
      (x) => x.imported,
      { pageSize: 25, cursor: imp1.next_cursor, batchLimit: 200 }
    )
    assert.equal(imp2.data.length, 15)
    assert.equal(imp2.data[0].id, "imp_inv_26")
    assert.equal(imp2.data[14].id, "imp_inv_40")
    assert.equal(imp2.next_cursor, null)

    // 3. Invoices Origin=Purchase with 0 matches in the first maxScans server
    // pages: the page is empty, marked partial, and continues where it stopped.
    const allImportedCheckout = Array.from({ length: 10000 }, (_, i) => ({
      id: `imp_${i}`,
      isPurchase: false,
    }))
    const fetchCheckout = async (limit, cursor) => {
      const start = cursor ? Number(cursor) : 0
      const slice = allImportedCheckout.slice(start, start + limit)
      const next =
        start + limit < allImportedCheckout.length
          ? String(start + limit)
          : null
      return { data: slice, next_cursor: next }
    }
    const pur1 = await filteredPagesMod.scanFilteredPage(
      fetchCheckout,
      (x) => x.isPurchase,
      { pageSize: 25, batchLimit: 200, maxScans: 5 }
    )
    assert.equal(pur1.data.length, 0)
    assert.equal(pur1.partial, true)
    assert.equal(pur1.next_cursor, "1000")
  })
})
