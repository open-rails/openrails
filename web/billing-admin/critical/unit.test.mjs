import assert from "node:assert/strict"
import fs from "node:fs"
import path from "node:path"
import { after, before, describe, it } from "node:test"
import React from "react"
import { renderToStaticMarkup } from "react-dom/server"
import { QueryClient } from "@tanstack/react-query"
import { createServer } from "vite"

const root = path.resolve(import.meta.dirname, "..")

const emptyAccess = {
  scope_id: "m_1",
  admin: "none",
  catalog: "none",
  merchant_config: "none",
  pending_actions: "none",
  deployment_incidents: "none",
  metrics: false,
}

const stubAuth = {
  authFetch: async () =>
    new Response(JSON.stringify({}), {
      status: 200,
      headers: { "Content-Type": "application/json" },
    }),
}

let ssr
let areaOf
let firstArea
let billingNav
let AdminConsole
let WARM_ADMIN_ROUTES
let toAdminRelativePath
let createAdminQueryClient
let createAdminServices
let KpiChange
let kpiBetter
let CohortViz
let knownThroughMonthIndex
let AREA_FILL_OPACITY
let MetricTooltip
let ChartContainer
let ChartLegendContent

before(async () => {
  ssr = await createServer({
    root,
    configFile: path.join(root, "vite.config.ts"),
    logLevel: "silent",
    server: { middlewareMode: true },
    appType: "custom",
  })
  ;({ areaOf } = await ssr.ssrLoadModule("/src/billing-admin.tsx"))
  ;({ firstArea } = await ssr.ssrLoadModule("/src/pages/dashboard/index.tsx"))
  ;({ billingNav } = await ssr.ssrLoadModule("/src/navigation.tsx"))
  ;({ AdminConsole } = await ssr.ssrLoadModule("/src/console.tsx"))
  ;({ WARM_ADMIN_ROUTES, toAdminRelativePath } =
    await ssr.ssrLoadModule("/src/routes.tsx"))
  ;({ createAdminQueryClient } = await ssr.ssrLoadModule(
    "/src/lib/query-client.ts"
  ))
  ;({ createAdminServices } = await ssr.ssrLoadModule("/src/context.tsx"))
  ;({ Change: KpiChange, better: kpiBetter } = await ssr.ssrLoadModule(
    "/src/pages/dashboard/viz/kpi.tsx"
  ))
  ;({ CohortViz, knownThroughMonthIndex } = await ssr.ssrLoadModule(
    "/src/pages/dashboard/viz/cohort.tsx"
  ))
  ;({ AREA_FILL_OPACITY } = await ssr.ssrLoadModule(
    "/src/pages/dashboard/viz/time-series.tsx"
  ))
  ;({ MetricTooltip } = await ssr.ssrLoadModule(
    "/src/pages/dashboard/viz/shared.tsx"
  ))
  ;({ ChartContainer, ChartLegendContent } = await ssr.ssrLoadModule(
    "/src/components/ui/chart.tsx"
  ))
})

after(async () => {
  await ssr?.close()
})

function renderConsole(pathname, access, extraProps = {}) {
  const queryClient = new QueryClient({
    defaultOptions: { queries: { gcTime: 0, retry: false } },
  })
  try {
    return renderToStaticMarkup(
      React.createElement(AdminConsole, {
        billingBaseUrl: "https://example.test/v1",
        auth: stubAuth,
        merchant: { id: "m_1", slug: "acme", display_name: "Acme" },
        navigation: { pathname, search: "", navigate: () => {} },
        queryClient,
        access: { ...emptyAccess, ...access },
        account: { name: "operator@example.test", onSignOut: () => {} },
        ...extraProps,
      })
    )
  } finally {
    queryClient.clear()
  }
}

describe("billing-admin unit checks (browser-free)", () => {
  it("maps /data/provider-imports routes to merchant configuration in areaOf", () => {
    assert.deepEqual(areaOf("/data/provider-imports", emptyAccess), {
      name: "merchant configuration",
      allowed: false,
    })
    assert.deepEqual(
      areaOf("/data/provider-imports/imp_1/records", emptyAccess),
      {
        name: "merchant configuration",
        allowed: false,
      }
    )
    assert.deepEqual(
      areaOf("/data/provider-imports", {
        ...emptyAccess,
        merchant_config: "read",
      }),
      {
        name: "merchant configuration",
        allowed: true,
      }
    )
  })

  it("redirects pending_actions-only callers to /ops/pending-actions in firstArea", () => {
    assert.equal(
      firstArea({ ...emptyAccess, pending_actions: "read" }),
      "/ops/pending-actions"
    )
    assert.equal(
      firstArea({ ...emptyAccess, pending_actions: "update" }),
      "/ops/pending-actions"
    )
    assert.equal(
      firstArea({ ...emptyAccess, merchant_config: "read" }),
      "/settings"
    )
    assert.equal(firstArea({ ...emptyAccess, admin: "read" }), "/customers")
    assert.equal(firstArea({ ...emptyAccess, catalog: "read" }), "/catalog")
    assert.equal(firstArea(emptyAccess), "/settings")
  })

  it("exposes Provider imports directly and distinct icons for Payments, Checkout sessions, and Invoices", () => {
    const nav = billingNav(
      {
        ...emptyAccess,
        admin: "read",
        catalog: "read",
        merchant_config: "read",
      },
      "/admin/billing"
    )
    const providerImports = nav.items.find(
      (item) => item.title === "Provider imports"
    )
    assert.ok(providerImports)
    assert.equal(providerImports.href, "/admin/billing/data/provider-imports")
    assert.equal(providerImports.items, undefined)
    assert.equal(
      nav.items.some((item) => item.title === "Data"),
      false
    )

    const payments = nav.items.find((item) => item.title === "Payments")
    const checkouts = nav.items.find(
      (item) => item.title === "Checkout sessions"
    )
    const invoices = nav.items.find((item) => item.title === "Invoices")
    assert.ok(payments?.icon && checkouts?.icon && invoices?.icon)
    assert.notEqual(payments.icon, checkouts.icon)
    assert.notEqual(payments.icon, invoices.icon)
    assert.notEqual(checkouts.icon, invoices.icon)
  })

  it("gates AdminConsole Settings sidebar on merchant_config or host settingsTabs and renders NoAccess on /data/provider-imports", () => {
    const deniedHtml = renderConsole("/admin/billing/data/provider-imports", {
      admin: "read",
    })
    assert.ok(deniedHtml.includes("merchant configuration"))
    assert.equal(deniedHtml.includes('href="/admin/billing/settings"'), false)

    const configHtml = renderConsole("/admin/billing/customers", {
      admin: "read",
      merchant_config: "read",
    })
    assert.ok(configHtml.includes('href="/admin/billing/settings"'))

    const hostTabsHtml = renderConsole(
      "/admin/billing/customers",
      { admin: "read" },
      {
        settingsTabs: [
          {
            value: "custom",
            title: "Custom",
            element: React.createElement("div"),
          },
        ],
      }
    )
    assert.ok(hostTabsHtml.includes('href="/admin/billing/settings"'))
  })

  it("resolves host paths for route preloading and warms core sidebar routes", () => {
    assert.equal(toAdminRelativePath("/admin/billing", "/admin/billing"), "/")
    assert.equal(
      toAdminRelativePath(
        "/admin/billing/customers?page=2#top",
        "/admin/billing"
      ),
      "/customers"
    )
    assert.equal(
      toAdminRelativePath("/admin/access/members", "/admin/billing"),
      null
    )
    assert.equal(
      toAdminRelativePath("https://example.test/customers", "/admin/billing"),
      null
    )
    assert.equal(toAdminRelativePath("/payments?status=paid"), "/payments")

    for (const route of [
      "/",
      "/customers",
      "/subscriptions",
      "/payments",
      "/invoices",
      "/catalog",
      "/settings",
      "/ops/connections",
      "/ops/incidents",
    ]) {
      assert.ok(
        WARM_ADMIN_ROUTES.includes(route),
        `expected ${route} in WARM_ADMIN_ROUTES`
      )
    }
  })

  it("configures tuned TanStack Query staleTime tiers and drops lucide-react", () => {
    const qc = createAdminQueryClient("unit-test")
    assert.equal(qc.getDefaultOptions().queries?.staleTime, 30_000)

    const services = createAdminServices({
      namespace: "unit-test",
      isCurrent: () => true,
      baseUrl: "https://example.test/v1",
      auth: stubAuth,
      merchant: { id: "m_1", slug: "acme" },
    })
    const { adminQueries } = services

    for (const opts of [
      adminQueries.psps(),
      adminQueries.cardVaults(),
      adminQueries.merchantConfiguration(),
      adminQueries.merchantControls(),
      adminQueries.dashboard(),
    ]) {
      assert.ok(
        typeof opts.staleTime === "number" && opts.staleTime >= 5 * 60_000,
        `expected >= 5m staleTime for ${JSON.stringify(opts.queryKey)}`
      )
    }

    for (const opts of [
      adminQueries.allProducts(),
      adminQueries.allPrices(),
      adminQueries.allUsageMeters(),
    ]) {
      assert.ok(
        typeof opts.staleTime === "number" && opts.staleTime >= 2 * 60_000,
        `expected >= 2m staleTime for ${JSON.stringify(opts.queryKey)}`
      )
    }

    const bellOpts = adminQueries.notifications(true)
    assert.ok(
      typeof bellOpts.staleTime === "number" && bellOpts.staleTime >= 60_000
    )
    assert.equal(
      bellOpts.placeholderData,
      undefined,
      "notifications must not use keepPreviousData to prevent cross-merchant incident leaks"
    )

    const manifest = JSON.parse(
      fs.readFileSync(path.join(root, "package.json"), "utf8")
    )
    assert.equal("lucide-react" in (manifest.dependencies ?? {}), false)
  })

  it("renders KPI delta directional arrows with semantic green/red/muted coloring", () => {
    const directions = {
      mrr: "up_is_good",
      subscriber_churn_rate: "down_is_good",
      payments: "neutral",
    }
    const registry = {
      direction: (name) => directions[name] ?? "neutral",
    }

    const renderChange = (measure, change, unit) =>
      renderToStaticMarkup(
        React.createElement(KpiChange, {
          change,
          unit,
          currency: unit === "money" ? "USD" : undefined,
          good: kpiBetter(registry, measure, change.amount),
          when: "last 30d",
        })
      )

    // up_is_good: up -> green up arrow; down -> red down arrow.
    const mrrUp = renderChange(
      "mrr",
      {
        amount: 250,
        share: 0.25,
        before: 1000,
        exactAmount: "250.00",
        exactBefore: "1000.00",
      },
      "money"
    )
    assert.ok(mrrUp.includes("text-settled"), "MRR up must be green")
    assert.ok(mrrUp.includes('data-change-direction="up"'))
    assert.ok(mrrUp.includes('aria-label="Up"'))

    const mrrDown = renderChange(
      "mrr",
      {
        amount: -250,
        share: -0.25,
        before: 1000,
        exactAmount: "-250.00",
        exactBefore: "1000.00",
      },
      "money"
    )
    assert.ok(mrrDown.includes("text-failed"), "MRR down must be red")
    assert.ok(mrrDown.includes('data-change-direction="down"'))
    assert.ok(mrrDown.includes('aria-label="Down"'))

    // down_is_good (voluntary churn): down -> green down arrow; up -> red up arrow.
    const churnDown = renderChange(
      "subscriber_churn_rate",
      { amount: -0.02, share: -0.2, before: 0.1 },
      "ratio"
    )
    assert.ok(churnDown.includes("text-settled"), "churn down must be green")
    assert.ok(churnDown.includes('data-change-direction="down"'))
    assert.ok(churnDown.includes('aria-label="Down"'))

    const churnUp = renderChange(
      "subscriber_churn_rate",
      { amount: 0.02, share: 0.2, before: 0.1 },
      "ratio"
    )
    assert.ok(churnUp.includes("text-failed"), "churn up must be red")
    assert.ok(churnUp.includes('data-change-direction="up"'))
    assert.ok(churnUp.includes('aria-label="Up"'))

    // neutral: keeps muted color while still rendering directional arrow.
    const neutralUp = renderChange(
      "payments",
      { amount: 15, share: 0.15, before: 100 },
      "count"
    )
    assert.ok(neutralUp.includes("text-muted-foreground"))
    assert.ok(
      !neutralUp.includes("text-settled") && !neutralUp.includes("text-failed")
    )
    assert.ok(neutralUp.includes('data-change-direction="up"'))
    assert.ok(neutralUp.includes('aria-label="Up"'))

    // negative prior: direction still follows numeric delta and semantic direction.
    const fromNegUp = renderChange(
      "mrr",
      {
        amount: 50,
        share: 0.5,
        before: -100,
        exactAmount: "50.00",
        exactBefore: "-100.00",
      },
      "money"
    )
    assert.ok(
      fromNegUp.includes("text-settled"),
      "increase from negative prior must be green for up_is_good"
    )
    assert.ok(fromNegUp.includes('data-change-direction="up"'))

    const fromNegDown = renderChange(
      "mrr",
      {
        amount: -50,
        share: -0.5,
        before: -100,
        exactAmount: "-50.00",
        exactBefore: "-100.00",
      },
      "money"
    )
    assert.ok(
      fromNegDown.includes("text-failed"),
      "decrease from negative prior must be red for up_is_good"
    )
    assert.ok(fromNegDown.includes('data-change-direction="down"'))

    // zero/flat: muted color and no arrow.
    const flat = renderChange(
      "mrr",
      {
        amount: 0,
        share: 0,
        before: 1000,
        exactAmount: "0.00",
        exactBefore: "1000.00",
      },
      "money"
    )
    assert.ok(flat.includes("text-muted-foreground"))
    assert.ok(flat.includes('data-change-direction="flat"'))
    assert.equal(
      flat.includes("<svg"),
      false,
      "flat change must not render an arrow"
    )
  })

  it("matches stacked area legend and tooltip swatches to AREA_FILL_OPACITY including Unknown grey", () => {
    const config = {
      "series-0": { label: "Stable", color: "var(--settled)" },
      "series-1": { label: "Unknown", color: "var(--inactive)" },
    }
    const series = [
      {
        key: "series-0",
        label: "Stable",
        measure: "members",
        dimensions: ["stable"],
        unit: "count",
        color: "var(--settled)",
      },
      {
        key: "series-1",
        label: "Unknown",
        measure: "members",
        dimensions: ["unknown"],
        unit: "count",
        color: "var(--inactive)",
      },
    ]

    const legendHtml = renderToStaticMarkup(
      React.createElement(
        ChartContainer,
        { config },
        React.createElement(ChartLegendContent, {
          swatchFillOpacity: AREA_FILL_OPACITY,
          payload: [
            {
              value: "series-0",
              dataKey: "series-0",
              color: "var(--settled)",
              type: "rect",
            },
            {
              value: "series-1",
              dataKey: "series-1",
              color: "var(--inactive)",
              type: "rect",
            },
          ],
        })
      )
    )
    assert.ok(legendHtml.includes('data-legend-swatch="area"'))
    assert.ok(legendHtml.includes(`opacity:${AREA_FILL_OPACITY}`))
    assert.ok(legendHtml.includes("border-color:var(--inactive)"))
    assert.ok(legendHtml.includes("background-color:var(--inactive)"))
    assert.ok(legendHtml.includes("Unknown"))
    assert.ok(legendHtml.includes("Stable"))

    const tooltipHtml = renderToStaticMarkup(
      React.createElement(
        ChartContainer,
        { config },
        React.createElement(MetricTooltip, {
          active: true,
          label: "Dec 5",
          series,
          swatchFillOpacity: AREA_FILL_OPACITY,
          payload: [
            {
              name: "series-0",
              dataKey: "series-0",
              value: 420,
              color: "var(--settled)",
              payload: { "series-0:exact": 420, "series-1:exact": 85 },
            },
            {
              name: "series-1",
              dataKey: "series-1",
              value: 85,
              color: "var(--inactive)",
              payload: { "series-0:exact": 420, "series-1:exact": 85 },
            },
          ],
        })
      )
    )
    assert.ok(tooltipHtml.includes('data-tooltip-swatch="area"'))
    assert.ok(tooltipHtml.includes(`opacity:${AREA_FILL_OPACITY}`))
    assert.ok(tooltipHtml.includes("border-color:var(--inactive)"))
    assert.ok(tooltipHtml.includes("Unknown"))
    assert.ok(tooltipHtml.includes("85"))
    assert.ok(tooltipHtml.includes("Stable"))
    assert.ok(tooltipHtml.includes("420"))
  })

  it("gates CohortViz cells extending past known_through and hides all-nulled survivorship grids", () => {
    assert.equal(
      knownThroughMonthIndex("2026-09-01T00:00:00Z", "UTC"),
      2026 * 12 + 8
    )
    assert.equal(
      knownThroughMonthIndex("2026-09-01T03:00:00Z", "America/New_York"),
      2026 * 12 + 7
    )
    assert.equal(
      knownThroughMonthIndex("2026-11-30T23:59:59Z", "UTC"),
      2026 * 12 + 10
    )
    assert.equal(
      knownThroughMonthIndex("2026-11-30T23:59:59Z", "America/New_York"),
      2026 * 12 + 10
    )
    assert.equal(
      knownThroughMonthIndex("2024-02-29T23:59:59Z", "UTC"),
      2024 * 12 + 1
    )
    assert.equal(
      knownThroughMonthIndex("2024-03-01T00:00:00Z", "UTC"),
      2024 * 12 + 2
    )

    const columns = [
      { name: "cohort", kind: "dimension" },
      { name: "months_since_start", kind: "dimension" },
      { name: "basis", kind: "dimension" },
      { name: "currency", kind: "dimension" },
      { name: "cohort_retention", kind: "measure", unit: "ratio" },
    ]

    // Partial known_through (mid-Sep 2026): Aug 2026 complete, Sep 2026 gated with year in tooltip.
    const partialHtml = renderToStaticMarkup(
      React.createElement(CohortViz, {
        result: {
          timezone: "UTC",
          range: { from: "2026-07-01T00:00:00Z", to: "2026-10-01T00:00:00Z" },
          known_through: "2026-09-15T00:00:00Z",
          columns,
          rows: [
            ["2026-07", "0", "subscribers", "USD", 1.0],
            ["2026-07", "1", "subscribers", "USD", 0.8],
            ["2026-07", "2", "subscribers", "USD", 0.99],
            ["2026-08", "0", "subscribers", "USD", 1.0],
            ["2026-08", "1", "subscribers", "USD", 1.0],
          ],
        },
      })
    )
    assert.ok(partialHtml.includes("80%"), "completed Aug cell renders")
    assert.equal(
      partialHtml.includes("99%"),
      false,
      "partial Sep cell past known_through must be gated"
    )
    assert.ok(partialHtml.includes('data-cohort-gated="true"'))
    assert.ok(partialHtml.includes("2026"), "gated tooltip must include year")
    assert.ok(partialHtml.includes('data-unknown-from="2026-09-15T00:00:00Z"'))
    assert.equal(
      /Incomplete/.test(partialHtml),
      false,
      "must never render the word Incomplete"
    )

    // Dated stale PSP with zero rows (no cohorts before known_through): consistent awaiting empty state.
    const datedEmptyHtml = renderToStaticMarkup(
      React.createElement(CohortViz, {
        result: {
          timezone: "UTC",
          range: { from: "2026-07-01T00:00:00Z", to: "2026-10-01T00:00:00Z" },
          known_through: "2026-06-15T00:00:00Z",
          columns,
          rows: [],
        },
      })
    )
    assert.ok(datedEmptyHtml.includes("Awaiting provider history"))
    assert.equal(datedEmptyHtml.includes("<table"), false)

    // Multi-PSP with fresh PSP data + an unrelated undated PSP: genuine 0-denom null cell must NOT be falsely gated.
    const freshWithZeroDenomHtml = renderToStaticMarkup(
      React.createElement(CohortViz, {
        result: {
          timezone: "UTC",
          range: { from: "2026-07-01T00:00:00Z", to: "2026-10-01T00:00:00Z" },
          known_through: null,
          freshness: [
            {
              psp_id: "psp_fresh",
              key: "stripe",
              rail: "stripe",
              current: true,
              has_data: true,
              known_through: "2026-10-01T00:00:00Z",
              source: "now",
              cause: "",
              severity: "info",
              awaiting: [],
            },
            {
              psp_id: "psp_old",
              key: "legacy",
              rail: "nmi",
              current: false,
              has_data: true,
              known_through: null,
              source: "none",
              cause: "not_configured",
              severity: "info",
              awaiting: [],
            },
          ],
          columns,
          rows: [
            ["2026-07", "0", "subscribers", "USD", 1.0],
            ["2026-07", "1", "subscribers", "USD", 0.75],
            ["2026-08", "0", "subscribers", "USD", null],
          ],
        },
      })
    )
    assert.ok(freshWithZeroDenomHtml.includes("75%"))
    assert.equal(
      freshWithZeroDenomHtml.includes('data-cohort-gated="true"'),
      false,
      "genuine 0-denom null cell must not be falsely gated when known_through is null and known cells exist"
    )

    // Undated stale PSP with nulled rows: renders empty awaiting state, never a blank skeleton grid.
    const undatedHtml = renderToStaticMarkup(
      React.createElement(CohortViz, {
        result: {
          timezone: "UTC",
          range: { from: "2025-12-01T00:00:00Z", to: "2026-12-01T00:00:00Z" },
          known_through: null,
          freshness: [
            {
              psp_id: "psp_1",
              key: "nmi",
              rail: "nmi",
              current: false,
              has_data: true,
              known_through: null,
              source: "none",
              cause: "catching_up",
              severity: "info",
              awaiting: [],
            },
          ],
          columns,
          rows: [
            ["2026-01", "0", "subscribers", "USD", null],
            ["2026-01", "1", "subscribers", "USD", null],
          ],
        },
      })
    )
    assert.ok(undatedHtml.includes("Awaiting provider history"))
    assert.equal(undatedHtml.includes("<table"), false)
    assert.equal(/Incomplete/.test(undatedHtml), false)
  })
})
