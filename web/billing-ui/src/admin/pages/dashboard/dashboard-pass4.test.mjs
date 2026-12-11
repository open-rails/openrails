import assert from "node:assert/strict"
import path from "node:path"
import { after, before, describe, it } from "node:test"
import React from "react"
import { renderToStaticMarkup } from "react-dom/server"
import { QueryClient, QueryClientProvider } from "@tanstack/react-query"
import { createServer } from "vite"

const root = path.resolve(import.meta.dirname, "../../../..")

let ssr
let infoMod
let reportsModel
let cohortMod
let editorMod
let widgetTileMod
let productPickerMod
let routerMod
let kpiMod
let tileToggleMod
let rangeMod
let libMod
let adminContextMod

before(async () => {
  ssr = await createServer({
    root,
    configFile: path.join(root, "vite.config.ts"),
    logLevel: "silent",
    server: { middlewareMode: true },
    appType: "custom",
  })
  infoMod = await ssr.ssrLoadModule("/src/admin/pages/dashboard/info.ts")
  reportsModel = await ssr.ssrLoadModule(
    "/src/admin/pages/dashboard/reports-model.ts"
  )
  cohortMod = await ssr.ssrLoadModule("/src/admin/pages/dashboard/viz/cohort.tsx")
  editorMod = await ssr.ssrLoadModule(
    "/src/admin/pages/dashboard/widget-editor.tsx"
  )
  widgetTileMod = await ssr.ssrLoadModule(
    "/src/admin/pages/dashboard/widget-tile.tsx"
  )
  productPickerMod = await ssr.ssrLoadModule(
    "/src/admin/pages/dashboard/product-picker.tsx"
  )
  routerMod = await ssr.ssrLoadModule("/src/admin/router.tsx")
  kpiMod = await ssr.ssrLoadModule("/src/admin/pages/dashboard/viz/kpi.tsx")
  tileToggleMod = await ssr.ssrLoadModule(
    "/src/admin/pages/dashboard/tile-toggle.ts"
  )
  rangeMod = await ssr.ssrLoadModule("/src/admin/pages/dashboard/range.ts")
  libMod = await ssr.ssrLoadModule("/src/admin/pages/dashboard/lib.ts")
  adminContextMod = await ssr.ssrLoadModule("/src/admin/context.tsx")
})

after(async () => {
  await ssr?.close()
})

const makeRegistry = (measures = {}) => ({
  loaded: true,
  measures: Object.values(measures),
  measure: (name) => measures[name],
  dims: () => [],
  direction: () => "neutral",
  thresholds: () => [],
  values: () => null,
  perProduct: () => false,
  takesCurrency: () => true,
})

describe("Dashboard Pass-4 fixes", () => {
  it("fixes info popover bugs: cross-year dates, known_through snapshot date, freshness null, entry_arpa, at-risk, and duplicate term", () => {
    // 1. Cross-year sameYear check must include years on Dec 12, 2025 – Dec 11, 2026.
    const crossYear = infoMod.tileInfo(
      {
        id: "w1",
        title: "MRR",
        viz: "line",
        query: { measures: ["mrr"], by: ["time"], range: { last: "12m" } },
        grid: { x: 0, y: 0, w: 6, h: 4 },
      },
      {
        timezone: "UTC",
        range: { from: "2025-12-12T00:00:00Z", to: "2026-12-12T00:00:00Z" },
        columns: [
          { name: "time", kind: "time" },
          { name: "mrr", kind: "measure", unit: "money" },
        ],
        rows: [],
      },
      makeRegistry({ mrr: { name: "mrr", class: "snapshot", unit: "money" } })
    )
    assert.ok(
      crossYear.window.includes("2025") && crossYear.window.includes("2026"),
      `cross-year span must show years, got: ${crossYear.window}`
    )

    // 2. Snapshot tile prints known_through date when earlier than range.to.
    const snap = infoMod.tileInfo(
      {
        id: "kpi-mrr",
        title: "MRR",
        viz: "kpi",
        query: { measures: ["mrr"], range: { last: "30d" } },
        grid: { x: 0, y: 0, w: 3, h: 3 },
      },
      {
        timezone: "UTC",
        range: { from: "2026-11-11T00:00:00Z", to: "2026-12-12T00:00:00Z" },
        known_through: "2026-12-10T17:31:44Z",
        columns: [
          { name: "currency", kind: "dimension" },
          { name: "mrr", kind: "measure", unit: "money" },
        ],
        rows: [["USD", "1000.00"]],
      },
      makeRegistry({ mrr: { name: "mrr", class: "snapshot", unit: "money" } })
    )
    assert.ok(
      snap.window.includes("Dec 10"),
      `snapshot with known_through Dec 10 must say Dec 10, got: ${snap.window}`
    )

    // 3. Freshness-nulled ratio says waiting for provider history instead of "No denominator in this window."
    const heldRatio = infoMod.tileInfo(
      {
        id: "kpi-auth",
        title: "Authorization rate",
        viz: "kpi",
        query: { measures: ["authorization_rate"], range: { last: "30d" } },
        grid: { x: 0, y: 0, w: 3, h: 3 },
      },
      {
        timezone: "UTC",
        range: { from: "2026-11-11T00:00:00Z", to: "2026-12-11T00:00:00Z" },
        known_through: null,
        freshness: [
          {
            psp_id: "psp_ccbill",
            key: "ccbill",
            rail: "ccbill",
            current: false,
            has_data: true,
            known_through: null,
            source: "none",
            cause: "not_configured",
            severity: "info",
            awaiting: [],
          },
        ],
        columns: [
          { name: "authorization_rate", kind: "measure", unit: "ratio" },
        ],
        rows: [[null]],
      },
      makeRegistry({
        authorization_rate: {
          name: "authorization_rate",
          class: "ratio",
          unit: "ratio",
        },
      })
    )
    assert.ok(
      heldRatio.notes.includes("Waiting for provider history."),
      `got notes: ${JSON.stringify(heldRatio.notes)}`
    )
    assert.equal(
      heldRatio.notes.includes("No denominator in this window."),
      false
    )

    // 4. entry_arpa says "Average over ..." instead of "Total over ...".
    const entryArpa = infoMod.tileInfo(
      {
        id: "kpi-entry-arpa",
        title: "New customers' average MRR",
        viz: "kpi",
        query: { measures: ["entry_arpa"], range: { last: "30d" } },
        grid: { x: 0, y: 0, w: 3, h: 3 },
      },
      {
        timezone: "UTC",
        range: { from: "2026-11-11T00:00:00Z", to: "2026-12-11T00:00:00Z" },
        columns: [
          { name: "currency", kind: "dimension" },
          { name: "entry_arpa", kind: "measure", unit: "money" },
        ],
        rows: [["USD", "20.00"]],
      },
      makeRegistry({
        entry_arpa: { name: "entry_arpa", class: "ratio", unit: "money" },
      })
    )
    assert.ok(
      entryArpa.window.startsWith("Average over "),
      `entry_arpa must say Average over, got: ${entryArpa.window}`
    )

    // 5. At-risk MRR (with state-only reasons) suppresses unrendered Chart & Change notes.
    const atRisk = infoMod.tileInfo(
      {
        id: "kpi-at-risk",
        title: "At-risk MRR",
        viz: "kpi",
        chart: {
          measures: ["mrr_at_risk"],
          by: ["risk_reason"],
          label: "At-risk MRR by reason",
        },
        query: {
          measures: ["mrr_at_risk"],
          filters: {
            risk_reason: [
              "past_due",
              "needs_payment_method",
              "delinquent",
              "card_expiring",
            ],
          },
          compare: "previous_period",
          range: { last: "30d" },
        },
        grid: { x: 0, y: 0, w: 3, h: 3 },
      },
      {
        timezone: "UTC",
        range: { from: "2026-11-11T00:00:00Z", to: "2026-12-11T00:00:00Z" },
        columns: [
          { name: "currency", kind: "dimension" },
          { name: "mrr_at_risk", kind: "measure", unit: "money" },
        ],
        rows: [["USD", "500.00"]],
        compare_rows: [["USD", null]],
      },
      makeRegistry({
        mrr_at_risk: { name: "mrr_at_risk", class: "snapshot", unit: "money" },
      })
    )
    assert.equal(
      atRisk.notes.some((n) => n.startsWith("Chart:")),
      false
    )
    assert.equal(
      atRisk.notes.some((n) => n.startsWith("Change")),
      false
    )

    // 6. Net expansion MRR does not emit duplicate "Its standard name: net expansion MRR."
    const netExp = infoMod.tileInfo(
      {
        id: "kpi-net-expansion",
        title: "Net expansion MRR",
        viz: "kpi",
        query: { measures: ["net_expansion_mrr"], range: { last: "30d" } },
        grid: { x: 0, y: 0, w: 3, h: 3 },
      },
      {
        timezone: "UTC",
        range: { from: "2026-11-11T00:00:00Z", to: "2026-12-11T00:00:00Z" },
        columns: [
          { name: "currency", kind: "dimension" },
          { name: "net_expansion_mrr", kind: "measure", unit: "money" },
        ],
        rows: [["USD", "0.00"]],
      },
      makeRegistry({
        net_expansion_mrr: {
          name: "net_expansion_mrr",
          class: "additive",
          unit: "money",
        },
      })
    )
    assert.equal(
      netExp.notes.some((n) => n.includes("Its standard name:")),
      false
    )
  })

  it("computes partial daily totals, PSP-filtered reports queries, and exact revenue totals", () => {
    const totals = reportsModel.dailyTotals([
      { date: "2026-12-08", started: 10, canceled: 4, net: 6 },
      { date: "2026-12-09", started: 5, canceled: 2, net: 3 },
      { date: "2026-12-10", started: null, canceled: null, net: null },
    ])
    assert.deepEqual(totals, {
      started: 15,
      canceled: 6,
      net: 9,
      partial: true,
      missingDays: 1,
    })

    const allNull = reportsModel.dailyTotals([
      { date: "2026-12-10", started: null, canceled: null, net: null },
    ])
    assert.deepEqual(allNull, {
      started: null,
      canceled: null,
      net: null,
      partial: false,
      missingDays: 1,
    })

    // PSP filter wires into renewalsQuery and churnQuery.
    const ren = reportsModel.renewalsQuery(
      { preset: "30d" },
      undefined,
      "UTC",
      "psp_mobius"
    )
    assert.deepEqual(ren.filters.psp, ["psp_mobius"])
    const ch = reportsModel.churnQuery(
      { preset: "30d" },
      undefined,
      "UTC",
      "psp_mobius"
    )
    assert.deepEqual(ch.filters, { psp: ["psp_mobius"] })

    // Revenue totals sum exact decimals per currency.
    const revTotals = reportsModel.revenueTotals([
      {
        currency: "USD",
        product: "prod_a",
        net: "100.25",
        figures: {
          deferred_revenue_opening: "10.10",
          deferred_revenue_closing: "15.20",
          credit_closing: "0",
          credits_sold: "0",
        },
      },
      {
        currency: "USD",
        product: null,
        net: "25.75",
        figures: {
          deferred_revenue_opening: "0",
          deferred_revenue_closing: "0",
          credit_closing: "0",
          credits_sold: "0",
        },
      },
    ])
    assert.equal(revTotals.length, 1)
    assert.equal(revTotals[0].net, "126")
    assert.equal(revTotals[0].deferred_revenue_opening, "10.1")
    assert.equal(revTotals[0].deferred_revenue_closing, "15.2")
  })

  it("renders cohort size (n), CSV export, and pre-history_known_from LTV gating", () => {
    assert.equal(
      cohortMod.isCohortBeforeHistory("2026-03", "2026-04-15T00:00:00Z", "UTC"),
      true
    )
    assert.equal(
      cohortMod.isCohortBeforeHistory("2026-04", "2026-04-15T00:00:00Z", "UTC"),
      true
    )
    assert.equal(
      cohortMod.isCohortBeforeHistory("2026-04", "2026-04-01T00:00:00Z", "UTC"),
      false
    )
    assert.equal(
      cohortMod.isCohortBeforeHistory("2026-05", "2026-04-15T00:00:00Z", "UTC"),
      false
    )

    const ltvResult = {
      timezone: "UTC",
      range: { from: "2026-03-01T00:00:00Z", to: "2026-06-01T00:00:00Z" },
      known_through: null,
      freshness: [
        {
          psp_id: "psp_mobius",
          key: "mobius",
          rail: "nmi",
          current: true,
          has_data: true,
          known_through: "2026-06-01T00:00:00Z",
          history_known_from: "2026-04-15T00:00:00Z",
          source: "now",
          cause: "",
          severity: "info",
          awaiting: [],
        },
      ],
      columns: [
        { name: "cohort", kind: "dimension" },
        { name: "months_since_start", kind: "dimension" },
        { name: "currency", kind: "dimension" },
        { name: "cohort_ltv", kind: "measure", unit: "money" },
        { name: "cohort_members", kind: "measure", unit: "count" },
      ],
      rows: [
        ["2026-03", "0", "USD", null, 120],
        ["2026-05", "0", "USD", "19.99", 85],
      ],
    }

    const html = renderToStaticMarkup(
      React.createElement(cohortMod.CohortViz, { result: ltvResult })
    )
    assert.ok(html.includes('data-cohort-size="120"'))
    assert.ok(html.includes('data-cohort-size="85"'))
    assert.ok(html.includes("data-cohort-download"))
    assert.ok(html.includes('data-cohort-gated="true"'))
    assert.ok(html.includes("Payment history starts"))
    assert.ok(html.includes("$19.99"))

    const csv = cohortMod.cohortCsv(ltvResult, null, "USD")
    assert.deepEqual(csv.header, ["cohort", "n", "Month 0"])
    assert.deepEqual(csv.rows, [
      ["2026-03", 120, ""],
      ["2026-05", 85, "19.99"],
    ])
  })

  it("validates incompatible widget chart + measure combos and cleans up single-product titles", () => {
    assert.ok(
      editorMod.widgetCompatibilityError("cohort", {
        measures: ["cash"],
        time: false,
        grain: "auto",
        dims: [],
      })
    )
    assert.equal(
      editorMod.widgetCompatibilityError("cohort", {
        measures: ["cohort_retention"],
        time: false,
        grain: "auto",
        dims: ["cohort", "months_since_start"],
      }),
      null
    )
    assert.ok(
      editorMod.widgetCompatibilityError("line", {
        measures: ["cohort_retention"],
        time: true,
        grain: "auto",
        dims: ["cohort", "months_since_start"],
      })
    )

    // Single-product Members tile drops redundant " · Premium" suffix; multi-product keeps it.
    assert.equal(
      widgetTileMod.displayWidgetTitle(
        { id: "kpi-members:prod_1", title: "Members · Premium" },
        [{ id: "prod_1" }]
      ),
      "Members"
    )
    assert.equal(
      widgetTileMod.displayWidgetTitle(
        { id: "kpi-members:prod_1", title: "Members · Premium" },
        [{ id: "prod_1" }, { id: "prod_2" }]
      ),
      "Members · Premium"
    )

    // ProductPicker hides when <= 1 product.
    assert.equal(
      renderToStaticMarkup(
        React.createElement(
          routerMod.AdminRouter,
          { basePath: "/admin", initialPath: "/admin" },
          React.createElement(productPickerMod.ProductPicker, {
            products: [
              {
                id: "prod_1",
                name: "Premium",
                archived: false,
                product_ids: ["prod_1"],
              },
            ],
          })
        )
      ),
      ""
    )
  })

  it("renders partial-PSP lower bounds and partial rate qualifiers (#1728)", () => {
    const mixedFreshness = [
      {
        psp_id: "psp_mobius",
        key: "mobius",
        rail: "nmi",
        current: true,
        has_data: true,
        known_through: "2026-12-11T00:00:00Z",
        source: "now",
        cause: "",
        severity: "info",
        awaiting: [],
      },
      {
        psp_id: "psp_ccbill",
        key: "ccbill",
        rail: "ccbill",
        current: false,
        has_data: true,
        known_through: null,
        source: "none",
        cause: "not_configured",
        severity: "info",
        awaiting: [],
      },
    ]

    assert.equal(libMod.partialBoundKind("cash", "money"), "lower_bound")
    assert.equal(libMod.partialBoundKind("mrr", "money"), "lower_bound")
    assert.equal(
      libMod.partialBoundKind("subscriber_movements", "count", {
        movement: ["new"],
      }),
      "lower_bound"
    )
    assert.equal(
      libMod.partialBoundKind("authorization_rate", "ratio"),
      "partial"
    )
    assert.equal(libMod.partialBoundKind("nrr", "ratio"), "partial")
    assert.equal(libMod.partialBoundKind("expected_renewal_revenue", "money"), null)

    // Monotonic total (cash) shows lower-bound qualifier in KpiViz & info popover.
    const cashResult = {
      timezone: "UTC",
      range: { from: "2026-11-11T00:00:00Z", to: "2026-12-11T00:00:00Z" },
      known_through: null,
      freshness: mixedFreshness,
      columns: [
        { name: "currency", kind: "dimension" },
        { name: "cash", kind: "measure", unit: "money" },
      ],
      rows: [["USD", "72720.00"]],
    }
    const cashReg = makeRegistry({
      cash: { name: "cash", class: "additive", unit: "money" },
    })
    const renderKpi = (props) => {
      const qc = new QueryClient({
        defaultOptions: { queries: { retry: false } },
      })
      try {
        return renderToStaticMarkup(
          React.createElement(
            QueryClientProvider,
            { client: qc },
            React.createElement(
              adminContextMod.AdminContext.Provider,
              {
                value: {
                  host: {},
                  services: {
                    adminQueries: {
                      disputePrograms: () => ({
                        queryKey: ["dispute-programs"],
                        queryFn: async () => ({ data: [] }),
                      }),
                    },
                  },
                  activeMerchant: { id: "m_1", slug: "test" },
                  basePath: "/admin",
                },
              },
              React.createElement(kpiMod.KpiViz, props)
            )
          )
        )
      } finally {
        qc.clear()
      }
    }

    const cashHtml = renderKpi({
      result: cashResult,
      currency: "USD",
      registry: cashReg,
    })
    assert.ok(cashHtml.includes("≥ $72,720.00"), `expected lower bound, got: ${cashHtml}`)
    assert.ok(cashHtml.includes("Excludes ccbill"))
    assert.ok(cashHtml.includes('data-partial-bound="lower_bound"'))

    // Filtered to mobius omits partial qualifier.
    const mobiusHtml = renderKpi({
      result: cashResult,
      currency: "USD",
      psp: "psp_mobius",
      registry: cashReg,
    })
    assert.equal(mobiusHtml.includes("≥"), false)
    assert.equal(mobiusHtml.includes("Excludes ccbill"), false)

    // Ratio (authorization_rate) shows Partial · excludes ccbill without ≥ prefix.
    const authResult = {
      timezone: "UTC",
      range: { from: "2026-11-11T00:00:00Z", to: "2026-12-11T00:00:00Z" },
      known_through: null,
      freshness: mixedFreshness,
      columns: [
        { name: "authorization_rate", kind: "measure", unit: "ratio" },
      ],
      rows: [[0.7707]],
    }
    const authReg = makeRegistry({
      authorization_rate: {
        name: "authorization_rate",
        class: "ratio",
        unit: "ratio",
      },
    })
    const authHtml = renderKpi({
      result: authResult,
      registry: authReg,
    })
    assert.ok(authHtml.includes("77.1%") || authHtml.includes("77.07%"))
    assert.equal(authHtml.includes("≥"), false)
    assert.ok(authHtml.includes("Partial · excludes ccbill"))
    assert.ok(authHtml.includes('data-partial-bound="partial"'))

    // Info popovers explain exact lower-bound and partial-rate semantics.
    const cashInfo = infoMod.tileInfo(
      {
        id: "kpi-cash",
        title: "Cash collected",
        viz: "kpi",
        query: { measures: ["cash"], range: { last: "30d" } },
        grid: { x: 0, y: 0, w: 3, h: 3 },
      },
      cashResult,
      cashReg
    )
    assert.ok(
      cashInfo.notes.some((n) =>
        n.includes("Lower bound from synced PSPs; true total is higher once ccbill finishes syncing.")
      )
    )
    const authInfo = infoMod.tileInfo(
      {
        id: "kpi-auth",
        title: "Authorization rate",
        viz: "kpi",
        query: { measures: ["authorization_rate"], range: { last: "30d" } },
        grid: { x: 0, y: 0, w: 3, h: 3 },
      },
      authResult,
      authReg
    )
    assert.ok(
      authInfo.notes.some((n) =>
        n.includes("Computed from synced PSPs only; combined rate may move higher or lower once ccbill finishes syncing.")
      )
    )
  })

  it("supports independent per-tile $ / Users and $ / # toggles on Overview and Forecast tiles (#1730)", () => {
    const reg = makeRegistry({
      mrr: { name: "mrr", class: "snapshot", unit: "money" },
      subscribers: { name: "subscribers", class: "snapshot", unit: "count" },
      cash: { name: "cash", class: "additive", unit: "money" },
      payments: { name: "payments", class: "additive", unit: "count" },
      mrr_at_risk: { name: "mrr_at_risk", class: "snapshot", unit: "money" },
      subscribers_at_risk: {
        name: "subscribers_at_risk",
        class: "snapshot",
        unit: "count",
      },
      expected_renewal_revenue: {
        name: "expected_renewal_revenue",
        class: "additive",
        unit: "money",
      },
      expected_renewals: {
        name: "expected_renewals",
        class: "additive",
        unit: "count",
      },
      expected_new_sales: {
        name: "expected_new_sales",
        class: "additive",
        unit: "money",
      },
      expected_new_sales_count: {
        name: "expected_new_sales_count",
        class: "additive",
        unit: "count",
      },
      nrr: { name: "nrr", class: "ratio", unit: "ratio" },
    })

    const mrrWidget = {
      id: "kpi-mrr",
      title: "MRR",
      viz: "kpi",
      query: { measures: ["mrr"], range: { last: "30d" }, compare: "previous_period" },
      grid: { x: 0, y: 0, w: 3, h: 3 },
    }
    const cashWidget = {
      id: "kpi-cash",
      title: "Cash collected",
      viz: "kpi",
      query: { measures: ["cash"], filters: { cash_kind: ["payment"] }, range: { last: "30d" } },
      grid: { x: 3, y: 0, w: 3, h: 3 },
    }
    const atRiskWidget = {
      id: "kpi-at-risk",
      title: "At-risk MRR",
      viz: "kpi",
      query: {
        measures: ["mrr_at_risk"],
        filters: { risk_reason: ["past_due", "card_expiring"] },
        range: { last: "30d" },
      },
      grid: { x: 6, y: 0, w: 3, h: 3 },
    }
    const renewWidget = {
      id: "forecast-renewals",
      title: "Expected renewals",
      viz: "forecast",
      query: {
        measures: ["expected_renewal_revenue", "renewals_due"],
        range: { next: "30d" },
      },
      grid: { x: 0, y: 3, w: 6, h: 3 },
    }
    const newSalesWidget = {
      id: "forecast-new-sales",
      title: "Expected new sales",
      viz: "forecast",
      query: {
        measures: ["expected_new_sales", "expected_new_sales_daily_rate", "expected_new_sales_trend"],
        range: { next: "30d" },
      },
      grid: { x: 6, y: 3, w: 6, h: 3 },
    }
    const nrrWidget = {
      id: "kpi-nrr",
      title: "NRR",
      viz: "kpi",
      query: { measures: ["nrr"], range: { last: "30d" } },
      grid: { x: 0, y: 6, w: 3, h: 3 },
    }

    assert.equal(tileToggleMod.tileToggleSpec(mrrWidget, reg)?.countLabel, "Users")
    assert.equal(tileToggleMod.tileToggleSpec(cashWidget, reg)?.countLabel, "#")
    assert.equal(tileToggleMod.tileToggleSpec(atRiskWidget, reg)?.countLabel, "Users")
    assert.equal(tileToggleMod.tileToggleSpec(renewWidget, reg)?.countLabel, "#")
    assert.equal(tileToggleMod.tileToggleSpec(newSalesWidget, reg)?.countLabel, "#")
    assert.equal(tileToggleMod.tileToggleSpec(nrrWidget, reg), null)

    // Default "money" mode leaves widgets untouched.
    assert.equal(tileToggleMod.applyTileToggle(mrrWidget, "money"), mrrWidget)

    // Toggling to "count" switches only that widget's measure, title, and filters cleanly.
    const mrrUsers = tileToggleMod.applyTileToggle(mrrWidget, "count")
    assert.deepEqual(mrrUsers.query.measures, ["subscribers"])
    assert.equal(mrrUsers.title, "Paying subscribers")

    const cashCount = tileToggleMod.applyTileToggle(cashWidget, "count")
    assert.deepEqual(cashCount.query.measures, ["payments"])
    assert.deepEqual(cashCount.query.filters, { payment_kind: ["sale"] })

    const atRiskUsers = tileToggleMod.applyTileToggle(atRiskWidget, "count")
    assert.deepEqual(atRiskUsers.query.measures, ["subscribers_at_risk"])
    assert.deepEqual(atRiskUsers.query.filters, { risk_reason: ["past_due", "card_expiring"] })

    const renewCount = tileToggleMod.applyTileToggle(renewWidget, "count")
    assert.equal(renewCount.query.measures[0], "expected_renewals")

    const newSalesCount = tileToggleMod.applyTileToggle(newSalesWidget, "count")
    assert.equal(newSalesCount.query.measures[0], "expected_new_sales_count")

    // Forecast collectedQuery supports count mode (payments with payment_kind=sale).
    const cqCount = rangeMod.collectedQuery(
      { forecastHorizon: "30d", forecastCompare: "previous" },
      "USD",
      "renewal",
      new Date("2026-12-11T00:00:00Z"),
      "count"
    )
    assert.deepEqual(cqCount.measures, ["payments"])
    assert.deepEqual(cqCount.filters, {
      kind: ["renewal"],
      payment_kind: ["sale"],
      currency: ["USD"],
    })
  })
})
