import assert from "node:assert/strict"
import fs from "node:fs"
import path from "node:path"
import { after, before, describe, it } from "node:test"
import React from "react"
import { renderToStaticMarkup } from "react-dom/server"
import { QueryClient, QueryClientProvider } from "@tanstack/react-query"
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
let billingConfirmWarnings
let settingsTab
let AdminShell
let EnvironmentToggle
let envMod
let solanaPspCapabilityHint
let SOLANA_ONE_TIME_ONLY_HINT
let WARM_ADMIN_ROUTES
let matchAdminRoute
let toAdminRelativePath
let createAdminQueryClient
let createAdminServices
let AdminContext
let AdminUIContext
let AdminRouter
let RouteParams
let ConfirmProvider
let formatVolumeAmount
let CustodySettings
let railSupportsCardVaultSelection
let editPSPCardVaultOptions
let connectionsRedirectTo
let SettingsPage
let PSPSettingsPage
let buildUnarchivePSPRequest
let buildDeletePSPRequest
let KpiChange
let KpiViz
let kpiBetter
let CohortViz
let knownThroughMonthIndex
let tileInfo
let AREA_FILL_OPACITY
let TimeSeriesViz
let firstStaleBucketIndex
let trailingIncompleteMod
let pivotTimeSeries
let staleAsOf
let isProjectedMemberFigure
let FreshnessNote
let MetricTooltip
let ChartContainer
let ChartLegendContent
let formatCCBillDataLinkIP
let NMI_WEBHOOK_EVENTS
let buildPSPWebhookUrl
let generateWebhookToken
let webhookPublicUrlIssue
let pspWebhookAccount
let railSupportsWebhookSetup
let activeRetiringSecrets
let earliestRetiringExpiry
let pspSettingFieldKeys
let splitPSPCredentialKeys
let buildCreatePSPPayload
let webhookOnboardingSuffix
let stripRecommendation
let evidenceMatches
let formatAfterCancelGap
let incidentListSubtitle

before(async () => {
  ssr = await createServer({
    root,
    configFile: path.join(root, "vite.config.ts"),
    logLevel: "silent",
    server: { middlewareMode: true },
    appType: "custom",
  })
  ;({ areaOf } = await ssr.ssrLoadModule("/src/admin/billing-admin.tsx"))
  ;({ firstArea } = await ssr.ssrLoadModule("/src/admin/pages/dashboard/index.tsx"))
  ;({ billingNav } = await ssr.ssrLoadModule("/src/admin/navigation.tsx"))
  ;({ billingConfirmWarnings } = await ssr.ssrLoadModule("/src/admin/summary.tsx"))
  ;({ settingsTab } = await ssr.ssrLoadModule("/src/admin/lib/capabilities.ts"))
  ;({ AdminShell, EnvironmentToggle } = await ssr.ssrLoadModule(
    "/src/admin/shell/admin-shell.tsx"
  ))
  envMod = await ssr.ssrLoadModule("/src/admin/lib/environment.ts")
  ;({ solanaPspCapabilityHint, SOLANA_ONE_TIME_ONLY_HINT } =
    await ssr.ssrLoadModule("/src/admin/lib/psp-words.ts"))
  ;({ WARM_ADMIN_ROUTES, matchAdminRoute, toAdminRelativePath } =
    await ssr.ssrLoadModule("/src/admin/routes.tsx"))
  ;({ createAdminQueryClient } = await ssr.ssrLoadModule(
    "/src/admin/lib/query-client.ts"
  ))
  ;({ AdminContext, createAdminServices } =
    await ssr.ssrLoadModule("/src/admin/context.tsx"))
  ;({ AdminUIContext } = await ssr.ssrLoadModule("/src/admin/ui-context.tsx"))
  ;({ AdminRouter, RouteParams } = await ssr.ssrLoadModule("/src/admin/router.tsx"))
  ;({ ConfirmProvider } = await ssr.ssrLoadModule(
    "/src/admin/components/confirm.tsx"
  ))
  ;({ formatVolumeAmount } = await ssr.ssrLoadModule(
    "/src/admin/pages/ops/connections.tsx"
  ))
  ;({ CustodySettings } = await ssr.ssrLoadModule(
    "/src/admin/pages/settings/custody.tsx"
  ))
  ;({ connectionsRedirectTo } = await ssr.ssrLoadModule(
    "/src/admin/pages/imports/index.tsx"
  ))
  ;({ SettingsPage, PSPSettingsPage } = await ssr.ssrLoadModule(
    "/src/admin/pages/settings/index.tsx"
  ))
  ;({
    buildUnarchivePSPRequest,
    buildDeletePSPRequest,
    railSupportsCardVaultSelection,
    editPSPCardVaultOptions,
    pspSettingFieldKeys,
    splitPSPCredentialKeys,
    buildCreatePSPPayload,
    webhookOnboardingSuffix,
  } = await ssr.ssrLoadModule("/src/admin/pages/settings/psp-model.ts"))
  ;({ Change: KpiChange, KpiViz, better: kpiBetter } = await ssr.ssrLoadModule(
    "/src/admin/pages/dashboard/viz/kpi.tsx"
  ))
  ;({ CohortViz, knownThroughMonthIndex } = await ssr.ssrLoadModule(
    "/src/admin/pages/dashboard/viz/cohort.tsx"
  ))
  ;({ tileInfo } = await ssr.ssrLoadModule(
    "/src/admin/pages/dashboard/info.ts"
  ))
  ;({ AREA_FILL_OPACITY, TimeSeriesViz, firstStaleBucketIndex } =
    await ssr.ssrLoadModule("/src/admin/pages/dashboard/viz/time-series.tsx"))
  trailingIncompleteMod = await ssr.ssrLoadModule(
    "/src/admin/pages/dashboard/incomplete.ts"
  )
  ;({ pivotTimeSeries } = await ssr.ssrLoadModule(
    "/src/admin/pages/dashboard/lib.ts"
  ))
  ;({ staleAsOf, isProjectedMemberFigure } = await ssr.ssrLoadModule(
    "/src/admin/pages/dashboard/widget-tile.tsx"
  ))
  ;({ FreshnessNote } = await ssr.ssrLoadModule(
    "/src/admin/pages/dashboard/freshness-note.tsx"
  ))
  ;({ MetricTooltip } = await ssr.ssrLoadModule(
    "/src/admin/pages/dashboard/viz/shared.tsx"
  ))
  ;({ ChartContainer, ChartLegendContent } = await ssr.ssrLoadModule(
    "/src/admin/components/ui/chart.tsx"
  ))
  ;({
    formatCCBillDataLinkIP,
    NMI_WEBHOOK_EVENTS,
    buildPSPWebhookUrl,
    generateWebhookToken,
    webhookPublicUrlIssue,
    pspWebhookAccount,
    railSupportsWebhookSetup,
  } = await ssr.ssrLoadModule("/src/admin/pages/settings/psp-webhook-setup.tsx"))
  ;({ activeRetiringSecrets, earliestRetiringExpiry } = await ssr.ssrLoadModule(
    "/src/admin/components/rotating-secret-list.tsx"
  ))
  ;({
    stripRecommendation,
    evidenceMatches,
    formatAfterCancelGap,
    incidentListSubtitle,
  } = await ssr.ssrLoadModule("/src/admin/pages/incidents/summary.ts"))
})

after(async () => {
  await ssr?.close()
})

function renderWithServices(
  element,
  {
    pathname = "/admin/billing/ops/connections",
    search = "",
    access = {},
    params = {},
    merchant = { id: "m_1", slug: "acme", display_name: "Acme" },
    seed,
  } = {}
) {
  const services = createAdminServices({
    namespace: "unit-test",
    isCurrent: () => true,
    baseUrl: "https://example.test/v1",
    auth: stubAuth,
    merchant,
  })
  const queryClient = new QueryClient({
    defaultOptions: { queries: { gcTime: 0, retry: false } },
  })
  queryClient.setQueryData(services.adminQueries.access().queryKey, {
    ...emptyAccess,
    ...access,
  })
  if (seed) seed(queryClient, services)
  const content = Object.keys(params).length
    ? React.createElement(RouteParams, { params }, element)
    : element
  try {
    return renderToStaticMarkup(
      React.createElement(
        AdminUIContext.Provider,
        { value: { namespace: "unit-test" } },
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
              React.createElement(ConfirmProvider, null, content)
            )
          )
        )
      )
    )
  } finally {
    queryClient.clear()
  }
}

async function renderWithServicesAsync(
  element,
  {
    pathname = "/admin/billing/ops/connections",
    search = "",
    access = {},
    params = {},
    seed,
  } = {}
) {
  const merchant = { id: "m_1", slug: "acme", display_name: "Acme" }
  const services = createAdminServices({
    namespace: "unit-test",
    isCurrent: () => true,
    baseUrl: "https://example.test/v1",
    auth: stubAuth,
    merchant,
  })
  const queryClient = new QueryClient({
    defaultOptions: {
      queries: { gcTime: 60_000, retry: false, retryOnMount: false },
    },
  })
  queryClient.setQueryData(services.adminQueries.access().queryKey, {
    ...emptyAccess,
    ...access,
  })
  if (seed) await seed(queryClient, services)
  const content = Object.keys(params).length
    ? React.createElement(RouteParams, { params }, element)
    : element
  try {
    return renderToStaticMarkup(
      React.createElement(
        AdminUIContext.Provider,
        { value: { namespace: "unit-test" } },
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
              React.createElement(ConfirmProvider, null, content)
            )
          )
        )
      )
    )
  } finally {
    queryClient.clear()
  }
}

describe("@openrails/billing-ui/admin unit checks (browser-free)", () => {
  it("labels a customer search CSV with its limit before download", async () => {
    const { CustomersPage } = await ssr.ssrLoadModule(
      "/src/admin/pages/customers/index.tsx"
    )
    const markup = renderWithServices(React.createElement(CustomersPage), {
      pathname: "/admin/billing/customers",
      search: "?search=export-needle",
    })
    assert.match(markup, /Export CSV \(up to 200 matches\)/)
  })

  it("downloads one customer search CSV page and all unfiltered pages", async () => {
    const firstPage = Array.from({ length: 200 }, (_, id) => ({ id: String(id) }))
    const requests = []
    const services = createAdminServices({
      namespace: "customer-export-test",
      isCurrent: () => true,
      baseUrl: "https://example.test/v1",
      merchant: { id: "m_1", slug: "acme", display_name: "Acme" },
      auth: {
        authFetch: async (input) => {
          const url = new URL(input)
          const cursor = url.searchParams.get("cursor") || ""
          requests.push([
            url.searchParams.get("search") || "",
            url.searchParams.get("limit"),
            cursor,
          ])
          return Response.json(
            cursor
              ? { data: [{ id: "200" }], next_cursor: null }
              : { data: firstPage, next_cursor: "second-page" }
          )
        },
      },
    })
    const download = services.adminMutations.exportCustomers().mutationFn
    const all = await download({})
    assert.deepEqual(all, [...firstPage, { id: "200" }])
    assert.deepEqual(requests.splice(0), [
      ["", "200", ""],
      ["", "200", "second-page"],
    ])

    const matches = await download({ search: "export-needle" })
    assert.deepEqual(requests, [["export-needle", "200", ""]])
    assert.deepEqual(matches, firstPage)
  })

  it("maps admin routes to their required permission area in areaOf and computes confirm warnings", () => {
    const cases = [
      ["/ops/pending-actions", "pending_actions", "the provider outbox"],
      ["/catalog/discounts", "catalog", "the catalog"],
      ["/invoices/credit-notes", "admin", "customer support"],
      ["/settings/psps", "merchant_config", "merchant configuration"],
      ["/settings/tax", "merchant_config", "merchant configuration"],
      ["/ops/connections", "merchant_config", "merchant configuration"],
      ["/data/provider-imports", "merchant_config", "merchant configuration"],
      [
        "/data/provider-imports/imp_1/records",
        "merchant_config",
        "merchant configuration",
      ],
    ]
    for (const [route, perm, expectedName] of cases) {
      assert.deepEqual(areaOf(route, emptyAccess), {
        name: expectedName,
        allowed: false,
      })
      assert.deepEqual(areaOf(route, { ...emptyAccess, [perm]: "read" }), {
        name: expectedName,
        allowed: true,
      })
    }
    assert.equal(matchAdminRoute("/ops/forecast"), undefined)
    assert.equal(
      billingConfirmWarnings({ subscriptions: [{ status: "active" }] }).length,
      1
    )
    assert.equal(
      billingConfirmWarnings({ subscriptions: [{ status: "ended" }] }).length,
      0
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

  it("combines Provider imports into Ops › Connections, labels Provider Outbox, and keeps distinct icons", () => {
    const nav = billingNav(
      {
        ...emptyAccess,
        admin: "read",
        catalog: "read",
        merchant_config: "read",
        pending_actions: "read",
      },
      "/admin/billing"
    )
    const ops = nav.items.find((item) => item.title === "Ops")
    assert.ok(ops)
    assert.ok(
      ops.items?.some(
        (item) =>
          item.title === "Connections" &&
          item.href === "/admin/billing/ops/connections"
      )
    )
    assert.ok(
      ops.items?.some(
        (item) =>
          item.title === "Provider Outbox" &&
          item.href === "/admin/billing/ops/pending-actions"
      )
    )
    assert.equal(
      ops.items?.some(
        (item) =>
          item.title === "Pending actions" ||
          item.title === "Forecast" ||
          item.href === "/admin/billing/ops/forecast"
      ),
      false
    )
    assert.equal(
      nav.items.some((item) => item.title === "Provider imports"),
      false
    )
    assert.equal(
      nav.items.some((item) => item.title === "Data"),
      false
    )

    const catalog = nav.items.find((item) => item.title === "Catalog")
    assert.ok(
      catalog?.items?.some(
        (item) =>
          item.title === "Discounts" &&
          item.href === "/admin/billing/catalog/discounts"
      )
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
    assert.ok(
      invoices.items?.some(
        (item) =>
          item.title === "Credit notes" &&
          item.href === "/admin/billing/invoices/credit-notes"
      )
    )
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

    // Live current PSP + undated unpriced PSP with book.as_of known_through: completed months render cleanly, partial current month gates.
    const bookAsOfWithUndatedHtml = renderToStaticMarkup(
      React.createElement(CohortViz, {
        result: {
          timezone: "UTC",
          range: { from: "2026-09-01T00:00:00Z", to: "2026-12-08T12:00:00Z" },
          known_through: "2026-12-05T20:34:33Z",
          freshness: [
            {
              psp_id: "psp_mobius",
              key: "mobius",
              rail: "nmi",
              current: true,
              has_data: true,
              known_through: "2026-12-08T12:00:00Z",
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
          ],
          columns,
          rows: [
            ["2026-09", "0", "subscribers", "USD", 1.0],
            ["2026-09", "1", "subscribers", "USD", 0.88],
            ["2026-09", "2", "subscribers", "USD", 0.81],
            ["2026-12", "0", "subscribers", "USD", 1.0],
          ],
        },
      })
    )
    assert.ok(bookAsOfWithUndatedHtml.includes("88%"))
    assert.ok(bookAsOfWithUndatedHtml.includes("81%"))
    assert.ok(bookAsOfWithUndatedHtml.includes('data-cohort-gated="true"'))
    assert.equal(
      bookAsOfWithUndatedHtml.includes("Awaiting provider history"),
      false
    )

    // Plain-English Retention by cohort popover copy explains both Customers and MRR without semicolon truncation.
    const cohortInfo = tileInfo(
      {
        id: "cohort",
        title: "Retention by cohort",
        viz: "cohort",
        query: {
          measures: ["cohort_retention"],
          by: ["cohort", "months_since_start", "basis"],
        },
      },
      undefined,
      {
        measure: () => ({
          name: "cohort_retention",
          class: "ratio",
          unit: "ratio",
          description: "fallback should not be truncated",
        }),
        values: () => undefined,
        perProduct: () => true,
      }
    )
    assert.ok(
      cohortInfo.what.startsWith(
        "Groups customers by the month they first started paying"
      )
    )
    assert.ok(cohortInfo.what.includes("Customers measures"))
    assert.ok(cohortInfo.what.includes("MRR measures"))
    assert.ok(cohortInfo.what.includes("exceed 100%"))
  })

  it("pivots stale MRR nulls without fake zeros, keeps projected Members across known_through, and dates stale charts/tiles", () => {
    // Stale MRR: known through Dec 5, null after Dec 5, absent combo on Dec 6 stays null.
    const mrrPivoted = pivotTimeSeries(
      {
        columns: [
          { name: "time", kind: "time" },
          { name: "currency", kind: "dimension" },
          { name: "mrr", kind: "measure", unit: "money" },
        ],
        rows: [
          ["2026-12-04T00:00:00Z", "USD", "70120.00"],
          ["2026-12-05T00:00:00Z", "USD", null],
          ["2026-12-06T00:00:00Z", "USD", null],
        ],
        grain: "day",
        timezone: "UTC",
        range: { from: "2026-12-04T00:00:00Z", to: "2026-12-07T00:00:00Z" },
        known_through: "2026-12-05T00:00:00Z",
        undated: true,
      },
      "USD"
    )
    assert.equal(mrrPivoted.data.length, 3)
    assert.equal(mrrPivoted.data[0]["series-0"], 70120)
    assert.equal(mrrPivoted.data[1]["series-0"], null)
    assert.equal(mrrPivoted.data[2]["series-0"], null)

    // Projected Members: non-null values at/after known_through are preserved while known_through drives the grey band.
    const membersPivoted = pivotTimeSeries({
      columns: [
        { name: "time", kind: "time" },
        { name: "member_state", kind: "dimension" },
        { name: "members", kind: "measure", unit: "count" },
      ],
      rows: [
        ["2026-12-04T00:00:00Z", "stable", 1500],
        ["2026-12-04T00:00:00Z", "leaving", 10],
        ["2026-12-05T00:00:00Z", "stable", 1498],
        ["2026-12-06T00:00:00Z", "stable", 1495],
      ],
      grain: "day",
      timezone: "UTC",
      range: { from: "2026-12-04T00:00:00Z", to: "2026-12-07T00:00:00Z" },
      known_through: "2026-12-05T00:00:00Z",
      undated: true,
    })
    assert.equal(membersPivoted.data.length, 3)
    const stableKey = membersPivoted.series.find((s) => s.label === "Stable").key
    const leavingKey = membersPivoted.series.find(
      (s) => s.label === "Leaving"
    ).key
    assert.equal(membersPivoted.data[0][stableKey], 1500)
    assert.equal(membersPivoted.data[1][stableKey], 1498)
    assert.equal(membersPivoted.data[2][stableKey], 1495)
    assert.equal(
      membersPivoted.data[2][leavingKey],
      0,
      "projected bucket fills 0 for absent member_state so stacked area aligns"
    )

    // Fractional-second known_through ("2026-12-05T00:00:00.5Z"): numeric Date.parse keeps 00:00:00Z < 00:00:00.5Z.
    const fractionalPivoted = pivotTimeSeries(
      {
        columns: [
          { name: "time", kind: "time" },
          { name: "currency", kind: "dimension" },
          { name: "mrr", kind: "measure", unit: "money" },
        ],
        rows: [
          ["2026-12-05T00:00:00Z", "USD", null],
          ["2026-12-06T00:00:00Z", "USD", null],
        ],
        grain: "day",
        timezone: "UTC",
        range: { from: "2026-12-05T00:00:00Z", to: "2026-12-07T00:00:00Z" },
        known_through: "2026-12-05T00:00:00.5Z",
        undated: false,
      },
      "USD"
    )
    assert.equal(
      fractionalPivoted.data[0]["series-0"],
      0,
      "2026-12-05T00:00:00Z is numerically before 2026-12-05T00:00:00.5Z"
    )
    assert.equal(fractionalPivoted.data[1]["series-0"], null)

    // Multi-PSP cash chart past known_through: live stripe present, absent stale nmi stays null (never 0).
    const multiPSPCash = pivotTimeSeries(
      {
        columns: [
          { name: "time", kind: "time" },
          { name: "psp", kind: "dimension" },
          { name: "currency", kind: "dimension" },
          { name: "cash", kind: "measure", unit: "money" },
        ],
        rows: [
          ["2026-12-04T00:00:00Z", "psp_stripe", "USD", "500.00"],
          ["2026-12-04T00:00:00Z", "psp_nmi", "USD", "300.00"],
          ["2026-12-06T00:00:00Z", "psp_stripe", "USD", "550.00"],
        ],
        grain: "day",
        timezone: "UTC",
        range: { from: "2026-12-04T00:00:00Z", to: "2026-12-07T00:00:00Z" },
        known_through: "2026-12-05T00:00:00Z",
        undated: false,
      },
      "USD"
    )
    const stripeKey = multiPSPCash.series.find((s) =>
      s.dimensions.includes("psp_stripe")
    ).key
    const nmiKey = multiPSPCash.series.find((s) =>
      s.dimensions.includes("psp_nmi")
    ).key
    assert.equal(multiPSPCash.data[1][stripeKey], 550)
    assert.equal(
      multiPSPCash.data[1][nmiKey],
      null,
      "absent stale PSP on multi-PSP cash chart must stay null, never fabricate 0"
    )

    // firstStaleBucketIndex detects partial final bucket and fractional timestamps.
    assert.equal(
      firstStaleBucketIndex(
        [
          { bucket: "Dec 4", bucketISO: "2026-12-04T00:00:00Z" },
          { bucket: "Dec 5", bucketISO: "2026-12-05T00:00:00Z" },
        ],
        "2026-12-05T00:00:00.5Z",
        "2026-12-06T00:00:00Z"
      ),
      1,
      "partial final bucket containing fractional incompleteFrom must be flagged"
    )
    assert.equal(
      firstStaleBucketIndex(
        [
          { bucket: "Dec 4", bucketISO: "2026-12-04T00:00:00Z" },
          { bucket: "Dec 5", bucketISO: "2026-12-05T00:00:00Z" },
        ],
        "2026-12-06T00:00:00Z",
        "2026-12-06T00:00:00Z"
      ),
      -1
    )

    // staleAsOf applies to both KPI figures and time-series charts when known_through is >=24h behind range end,
    // and never fires on a transient <24h blip even when range.to is in the future.
    assert.equal(
      staleAsOf({
        columns: [
          { name: "time", kind: "time" },
          { name: "mrr", kind: "measure", unit: "money" },
        ],
        rows: [],
        range: { from: "2026-12-01T00:00:00Z", to: "2026-12-07T00:00:00Z" },
        known_through: "2026-12-05T00:00:00Z",
      }),
      "2026-12-05T00:00:00Z"
    )
    const oneMinAgo = new Date(Date.now() - 60_000).toISOString()
    const thirtyDaysAhead = new Date(
      Date.now() + 30 * 86_400_000
    ).toISOString()
    assert.equal(
      staleAsOf({
        columns: [{ name: "mrr", kind: "measure", unit: "money" }],
        rows: [],
        range: { from: oneMinAgo, to: thirtyDaysAhead },
        known_through: oneMinAgo,
      }),
      null,
      "transient 1-minute blip must not be marked stale due to future range.to"
    )
    assert.equal(
      staleAsOf({
        columns: [{ name: "mrr", kind: "measure", unit: "money" }],
        rows: [],
        range: { from: "2026-12-01T00:00:00Z", to: "2026-12-07T00:00:00Z" },
        known_through: null,
      }),
      null
    )

    // Projected Members KPI uses distinct copy from rewound MRR KPIs and time series.
    assert.equal(
      isProjectedMemberFigure({
        columns: [{ name: "members", kind: "measure", unit: "count" }],
        rows: [[1500]],
        range: { from: "2026-12-01T00:00:00Z", to: "2026-12-07T00:00:00Z" },
      }),
      true
    )
    assert.equal(
      isProjectedMemberFigure({
        columns: [
          { name: "time", kind: "time" },
          { name: "members", kind: "measure", unit: "count" },
        ],
        rows: [],
        range: { from: "2026-12-01T00:00:00Z", to: "2026-12-07T00:00:00Z" },
      }),
      false
    )
    assert.equal(
      isProjectedMemberFigure({
        columns: [{ name: "mrr", kind: "measure", unit: "money" }],
        rows: [],
        range: { from: "2026-12-01T00:00:00Z", to: "2026-12-07T00:00:00Z" },
      }),
      false
    )

    // FreshnessNote displays current=true advisory no_recent_updates PSPs as out of date.
    const noteHtml = renderToStaticMarkup(
      React.createElement(FreshnessNote, {
        freshness: [
          {
            psp_id: "psp_quiet",
            key: "mobius",
            rail: "nmi",
            current: true,
            has_data: true,
            known_through: "2026-12-05T00:00:00Z",
            source: "read",
            cause: "no_recent_updates",
            severity: "warning",
            awaiting: [],
          },
        ],
      })
    )
    assert.ok(noteHtml.includes("Out of date: "))
    assert.ok(noteHtml.includes("mobius"))
    assert.ok(noteHtml.includes('data-severity="warning"'))
  })

  it("redirects /data/provider-imports to /ops/connections preserving query params while keeping detail routes working", () => {
    assert.equal(connectionsRedirectTo(""), "/ops/connections")
    assert.equal(connectionsRedirectTo("?psp=foo"), "/ops/connections?psp=foo")
    assert.equal(
      connectionsRedirectTo("?psp=foo&cursor=c_2"),
      "/ops/connections?psp=foo&cursor=c_2"
    )

    assert.ok(matchAdminRoute("/data/provider-imports"))
    const detailMatch = matchAdminRoute("/data/provider-imports/imp_1")
    assert.ok(detailMatch)
    assert.deepEqual(detailMatch.params, { id: "imp_1" })
    const recordsMatch = matchAdminRoute("/data/provider-imports/imp_1/records")
    assert.ok(recordsMatch)
    assert.deepEqual(recordsMatch.params, { id: "imp_1" })
  })

  it("validates per-rail PSP webhook URLs, NMI 14 events, token generation, secret ring expiry, and CCBill DataLink IP formatting", () => {
    assert.equal(NMI_WEBHOOK_EVENTS.length, 14)

    for (const loopback of [
      "http://localhost:8080",
      "http://127.0.0.1:8080",
      "http://[::1]:8080",
      "http://[::]:8080",
      "http://[::ffff:127.0.0.1]:8080",
      "http://[::ffff:7f00:1]:8080",
    ]) {
      assert.equal(webhookPublicUrlIssue(loopback)?.kind, "loopback")
    }

    for (const badUrl of [
      "https://user:pass@billing.example.com",
      "https://billing.example.com?api_key=secret",
      "https://billing.example.com#secret",
      "postgres://app:pass@db.example.com/openrails",
    ]) {
      assert.equal(webhookPublicUrlIssue(badUrl)?.kind, "invalid")
      assert.equal(
        buildPSPWebhookUrl("nmi", badUrl, { gateway_id: "gw_1" }),
        "{public_url}/v1/webhooks/nmi/gw_1"
      )
    }

    assert.equal(
      webhookPublicUrlIssue("http://billing.example.com")?.kind,
      "insecure"
    )
    assert.equal(webhookPublicUrlIssue("https://billing.example.com"), null)

    assert.equal(
      buildPSPWebhookUrl("nmi", "https://billing.example.com", {
        gateway_id: "gw/1?x=2",
      }),
      "https://billing.example.com/v1/webhooks/nmi/gw%2F1%3Fx%3D2"
    )
    assert.equal(
      buildPSPWebhookUrl("ccbill", "https://billing.example.com", {
        client_accnum: "945/280",
      }),
      "https://billing.example.com/v1/webhooks/ccbill/945%2F280/<webhook-token>"
    )
    assert.equal(
      buildPSPWebhookUrl("stripe", "https://billing.example.com", {
        account_id: "acct_1/2",
      }),
      "https://billing.example.com/v1/webhooks/stripe/acct_1%2F2"
    )

    const generated1 = generateWebhookToken()
    const generated2 = generateWebhookToken()
    assert.match(generated1, /^[A-Za-z0-9_-]{40}$/)
    assert.match(generated2, /^[A-Za-z0-9_-]{40}$/)
    assert.notEqual(generated1, generated2)
    assert.equal(
      buildPSPWebhookUrl(
        "ccbill",
        "https://billing.example.com",
        { client_accnum: "945280" },
        generated1
      ),
      `https://billing.example.com/v1/webhooks/ccbill/945280/${generated1}`
    )

    const nowIso = new Date().toISOString()
    const futureExpiry1 = new Date(Date.now() + 12 * 60 * 60 * 1000).toISOString()
    const futureExpiry2 = new Date(Date.now() + 20 * 60 * 60 * 1000).toISOString()
    const pastExpiry = new Date(Date.now() - 60 * 1000).toISOString()
    const ring = {
      current: { id: "sec_cur", hint: "…9f3a", created_at: nowIso },
      retiring: [
        { id: "sec_ret_1", hint: "…4b1c", created_at: nowIso, expires_at: futureExpiry1 },
        { id: "sec_ret_2", hint: "…8d2e", created_at: nowIso, expires_at: futureExpiry2 },
        { id: "sec_expired", hint: "…0000", created_at: nowIso, expires_at: pastExpiry },
      ],
    }
    assert.equal(activeRetiringSecrets(ring).length, 2)
    assert.equal(
      earliestRetiringExpiry(activeRetiringSecrets(ring)),
      futureExpiry1
    )

    assert.deepEqual(formatCCBillDataLinkIP("203.0.113.10"), {
      kind: "single",
      raw: "203.0.113.10",
      ip: "203.0.113.10",
    })
    assert.deepEqual(formatCCBillDataLinkIP("198.51.100.42/32"), {
      kind: "single",
      raw: "198.51.100.42/32",
      ip: "198.51.100.42",
    })
    assert.deepEqual(formatCCBillDataLinkIP("203.0.113.0/24"), {
      kind: "range",
      raw: "203.0.113.0/24",
      start: "203.0.113.0",
      end: "203.0.113.255",
    })
    assert.deepEqual(formatCCBillDataLinkIP("198.51.100.17/28"), {
      kind: "range",
      raw: "198.51.100.17/28",
      start: "198.51.100.16",
      end: "198.51.100.31",
    })
    assert.deepEqual(formatCCBillDataLinkIP("2001:db8::1"), {
      kind: "other",
      raw: "2001:db8::1",
    })
    assert.deepEqual(formatCCBillDataLinkIP("0.0.0.0/0"), {
      kind: "other",
      raw: "0.0.0.0/0",
    })
  })

  // Owner decision (2026-12-06): Disabled (archived) PSPs stop all reads and
  // writes immediately and can be re-enabled (unarchived) with automatic catch-up.
  it("builds unarchive and delete PSP requests and dispatches PATCH / DELETE mutations", async () => {
    const requests = []
    const queryClient = new QueryClient({
      defaultOptions: { queries: { gcTime: 0, retry: false } },
    })
    const services = createAdminServices({
      baseUrl: "https://example.test/v1",
      auth: {
        authFetch: async (url, init) => {
          requests.push({
            url: String(url),
            method: init?.method ?? "GET",
            body: init?.body ? JSON.parse(String(init.body)) : undefined,
          })
          return new Response(JSON.stringify({ id: "psp_arch_1", ok: true }), {
            status: 200,
            headers: { "Content-Type": "application/json" },
          })
        },
      },
      merchant: { id: "m_1", slug: "acme", display_name: "Acme" },
    })
    try {
      const req = buildUnarchivePSPRequest({
        id: "psp_arch_1",
        key: "stripe-legacy",
        revision: 7,
      })
      assert.equal(req.confirm.title, "Unarchive stripe-legacy?")
      assert.equal(req.confirm.confirmLabel, "Unarchive PSP")
      assert.deepEqual(req.mutation, {
        id: "psp_arch_1",
        psp: { archived: false, expected_revision: 7 },
      })

      const missingReq = buildUnarchivePSPRequest({
        id: "psp_arch_1",
        key: "stripe-legacy",
        revision: 0,
      })
      assert.ok(missingReq.confirm.description.includes("Vault"))
      assert.deepEqual(missingReq.mutation, {
        id: "psp_arch_1",
        psp: { archived: false, expected_revision: 0 },
      })

      await services.adminMutations.updatePSP(queryClient).mutationFn(req.mutation)
      assert.equal(requests[0].method, "PATCH")
      assert.equal(requests[0].url, "https://example.test/v1/psps/psp_arch_1")
      assert.deepEqual(requests[0].body, { archived: false, expected_revision: 7 })

      const delReq = buildDeletePSPRequest({
        id: "psp_unused_1",
        key: "stripe-fresh",
      })
      assert.equal(delReq.confirm.title, "Delete stripe-fresh?")
      assert.equal(delReq.confirm.confirmLabel, "Delete PSP")
      assert.equal(delReq.id, "psp_unused_1")

      await services.adminMutations.deletePSP(queryClient).mutationFn(delReq.id)
      assert.equal(requests[1].method, "DELETE")
      assert.equal(requests[1].url, "https://example.test/v1/psps/psp_unused_1")
    } finally {
      queryClient.clear()
    }
  })

  it("renders AdminShell top-left scope switcher for Deployment vs Merchant and hides Deployment when omitted", () => {
    const deploymentHtml = renderToStaticMarkup(
      React.createElement(
        AdminShell,
        {
          navigation: {
            pathname: "/admin/deployment/settings",
            search: "",
            navigate: () => {},
          },
          deployment: { active: true, onSelect: () => {} },
          merchants: [],
          sections: [
            {
              label: "Deployment",
              items: [
                { title: "Settings", href: "/admin/deployment/settings" },
                { title: "Operators", href: "/admin/deployment/operators" },
                { title: "Merchants", href: "/admin/deployment/merchants" },
              ],
            },
          ],
        },
        React.createElement("div", null, "Deployment body")
      )
    )
    assert.ok(deploymentHtml.includes('data-scope="deployment"'))
    assert.ok(deploymentHtml.includes("/admin/deployment/settings"))

    const merchantOnlyHtml = renderToStaticMarkup(
      React.createElement(
        AdminShell,
        {
          navigation: {
            pathname: "/admin/billing",
            search: "",
            navigate: () => {},
          },
          merchant: { id: "m_1", slug: "acme", display_name: "Acme" },
          merchants: [{ id: "m_1", slug: "acme", display_name: "Acme" }],
          sections: [
            {
              label: "Billing",
              items: [{ title: "Overview", href: "/admin/billing" }],
            },
          ],
        },
        React.createElement("div", null, "Merchant body")
      )
    )
    assert.equal(merchantOnlyHtml.includes('data-scope="deployment"'), false)
    assert.ok(merchantOnlyHtml.includes("Acme"))
  })

  it("evaluates Solana capability hints, rail card vault eligibility, volume formatting, and CustodySettings error alert", async () => {
    assert.equal(
      solanaPspCapabilityHint({ rail: "solana", archived: false }, false),
      SOLANA_ONE_TIME_ONLY_HINT
    )
    assert.equal(
      solanaPspCapabilityHint({ rail: "solana", archived: false }, true),
      undefined
    )
    assert.equal(
      solanaPspCapabilityHint({ rail: "solana", archived: false }, undefined),
      undefined
    )
    assert.equal(
      solanaPspCapabilityHint({ rail: "solana", archived: true }, false),
      undefined
    )
    assert.equal(
      solanaPspCapabilityHint({ rail: "stripe", archived: false }, false),
      undefined
    )

    assert.equal(railSupportsCardVaultSelection("ccbill"), false)
    assert.equal(railSupportsCardVaultSelection("solana"), false)
    assert.equal(railSupportsCardVaultSelection("nmi"), true)
    assert.equal(railSupportsCardVaultSelection("stripe"), true)
    assert.deepEqual(
      editPSPCardVaultOptions({ rail: "ccbill", card_storage_options: null }),
      []
    )
    assert.deepEqual(
      editPSPCardVaultOptions({ rail: "solana", card_storage_options: null }),
      []
    )
    assert.deepEqual(
      editPSPCardVaultOptions({
        rail: "nmi",
        card_storage_options: ["", "bt-live"],
      }),
      ["", "bt-live"]
    )

    assert.equal(formatVolumeAmount("250.5", "USDC").includes("USDC USDC"), false)
    assert.ok(formatVolumeAmount("250.5", "USDC").includes("USDC"))
    assert.equal((formatVolumeAmount("1.5", "SOL").match(/SOL/g) ?? []).length, 1)
    assert.ok(formatVolumeAmount("1450.5", "USD").endsWith(" USD"))

    const errorHtml = await renderWithServicesAsync(
      React.createElement(CustodySettings, { psps: [] }),
      {
        access: { merchant_config: "read" },
        seed: async (qc, services) => {
          await qc
            .fetchQuery({
              queryKey: services.adminQueries.cardVaults().queryKey,
              queryFn: () => Promise.reject(new Error("Card vaults unavailable")),
              retry: false,
            })
            .catch(() => {})
        },
      }
    )
    assert.ok(errorHtml.includes('role="alert"'))
    assert.ok(errorHtml.includes("Card vaults unavailable"))
  })

  it("validates and builds Anrok, Sphere, Numeral, Avalara, and HTTP tax provider payloads", async () => {
    const {
      buildTaxProviderRequest,
      environmentsForTaxProviderKind,
      normalizeNumeralIPResolution,
      providerConfiguration,
      providerEndpointSummary,
      validateTaxProviderDraft,
    } = await ssr.ssrLoadModule("/src/admin/pages/settings/tax.tsx")

    const anrokProvider = {
      key: "anrok-live",
      kind: "anrok",
      environment: "live",
      settings: { default_product_id: "saas-default" },
      credentials: { api_key: { configured: true, required: true } },
      active: true,
      archived: false,
      revision: 4,
    }
    const anrokBuilt = buildTaxProviderRequest({
      provider: null,
      providerKey: "anrok-prod",
      kind: "anrok",
      environment: "live",
      endpointUrl: "",
      defaultProductId: " saas-core ",
      apiKey: "ak_live_123",
      active: true,
      archived: false,
    })
    assert.ok("body" in anrokBuilt)
    assert.equal(anrokBuilt.key, "anrok-prod")
    assert.equal(anrokBuilt.body.kind, "anrok")
    assert.deepEqual(anrokBuilt.body.settings, { default_product_id: "saas-core" })
    assert.deepEqual(anrokBuilt.body.credentials, { api_key: "ak_live_123" })

    const anrokCleared = buildTaxProviderRequest({
      provider: anrokProvider,
      providerKey: "anrok-live",
      kind: "anrok",
      environment: "live",
      endpointUrl: "",
      defaultProductId: "   ",
      apiKey: "",
      active: true,
      archived: false,
    })
    assert.ok("body" in anrokCleared)
    assert.deepEqual(anrokCleared.body.settings, {})
    assert.equal(anrokCleared.body.credentials, undefined)

    const httpBad = buildTaxProviderRequest({
      provider: null,
      providerKey: "http-prod",
      kind: "http",
      environment: "live",
      endpointUrl: "http://insecure.example.com",
      defaultProductId: "",
      apiKey: "sk_test",
      active: true,
      archived: false,
    })
    assert.ok("error" in httpBad && httpBad.error.includes("https://"))

    assert.equal(normalizeNumeralIPResolution("  LENIENT "), "lenient")
    assert.equal(normalizeNumeralIPResolution("STRICT"), "strict")
    assert.equal(normalizeNumeralIPResolution("unknown"), "off")

    assert.deepEqual(
      environmentsForTaxProviderKind("numeral").map((o) => o.value),
      ["live", "sandbox"]
    )
    assert.deepEqual(
      environmentsForTaxProviderKind("http").map((o) => o.value),
      ["live", "test"]
    )
    assert.deepEqual(
      environmentsForTaxProviderKind("avalara").map((o) => o.value),
      ["live", "sandbox"]
    )

    assert.equal(
      providerEndpointSummary({
        key: "numeral-live",
        kind: "numeral",
        environment: "live",
        settings: { ip_resolution: "off" },
        credentials: { api_key: { configured: true, required: true } },
        active: true,
        archived: false,
        revision: 1,
      }),
      "api.numeralhq.com"
    )
    assert.equal(
      providerEndpointSummary({
        key: "numeral-sbx",
        kind: "numeral",
        environment: "sandbox",
        settings: { ip_resolution: "lenient" },
        credentials: { api_key: { configured: true, required: true } },
        active: false,
        archived: false,
        revision: 2,
      }),
      "api.numeralhq.com · IP: lenient"
    )
    assert.equal(
      providerConfiguration({
        key: "avalara-sbx",
        kind: "avalara",
        environment: "sandbox",
        settings: {
          company_code: "ACME-US",
          origin_address: { country: "US", state: "WA" },
        },
        credentials: {
          account_id: { configured: true, required: true },
          license_key: { configured: true, required: true },
        },
        active: true,
        archived: false,
        revision: 1,
      }),
      "ACME-US (US-WA)"
    )

    assert.equal(
      validateTaxProviderDraft({
        isEdit: false,
        providerKey: "numeral-sbx",
        kind: "numeral",
        environment: "sandbox",
        endpointUrl: "",
        apiKey: "sk_test_valid_123",
      }),
      null
    )
    const liveMismatch = validateTaxProviderDraft({
      isEdit: false,
      providerKey: "numeral-live",
      kind: "numeral",
      environment: "live",
      endpointUrl: "",
      apiKey: "sk_test_wrong_secret_999",
    })
    assert.ok(liveMismatch && liveMismatch.includes("sk_prod_"))
    assert.equal(liveMismatch.includes("sk_test_wrong_secret_999"), false)
    assert.ok(
      validateTaxProviderDraft({
        isEdit: false,
        providerKey: "numeral-live",
        kind: "numeral",
        environment: "live",
        endpointUrl: "",
        apiKey: "sk_prod_",
      })
    )
    assert.ok(
      validateTaxProviderDraft({
        isEdit: false,
        providerKey: "numeral-sbx",
        kind: "numeral",
        environment: "sandbox",
        endpointUrl: "",
        apiKey: "sk_test_",
      })
    )
    assert.equal(
      validateTaxProviderDraft({
        isEdit: false,
        providerKey: "avalara-sbx",
        kind: "avalara",
        environment: "sandbox",
        endpointUrl: "",
        apiKey: "",
        companyCode: "ACME-US",
        accountId: "2000123456",
        licenseKey: "lic_123",
      }),
      null
    )
    assert.ok(
      validateTaxProviderDraft({
        isEdit: false,
        providerKey: "avalara-sbx",
        kind: "avalara",
        environment: "sandbox",
        endpointUrl: "",
        apiKey: "",
        companyCode: "",
        accountId: "2000123456",
        licenseKey: "lic_123",
      })
    )

    const avalaraBuilt = buildTaxProviderRequest({
      provider: null,
      providerKey: "avalara-sbx",
      kind: "avalara",
      environment: "sandbox",
      endpointUrl: "",
      defaultProductId: "",
      apiKey: "",
      companyCode: "ACME-US",
      accountId: "2000123456",
      licenseKey: "lic_123",
      originCountry: "us",
      originState: "WA",
      originPostalCode: "98101",
      originCity: "Seattle",
      originLine1: "255 S King St",
      originLine2: "Suite 400",
      active: true,
      archived: false,
    })
    assert.ok("body" in avalaraBuilt)
    assert.equal(avalaraBuilt.body.kind, "avalara")
    assert.deepEqual(avalaraBuilt.body.settings, {
      company_code: "ACME-US",
      origin_address: {
        country: "US",
        state: "WA",
        postal_code: "98101",
        city: "Seattle",
        line1: "255 S King St",
        line2: "Suite 400",
      },
    })
    assert.deepEqual(avalaraBuilt.body.credentials, {
      account_id: "2000123456",
      license_key: "lic_123",
    })
  })

  it("exposes dedicated /settings/psps nav & route, removes psps from General settingsTab, and gates SettingsPage/PSPSettingsPage", () => {
    const configNav = billingNav(
      { ...emptyAccess, merchant_config: "read" },
      "/admin/billing"
    )
    assert.deepEqual(configNav.settings.items, [
      { title: "General", href: "/admin/billing/settings" },
      { title: "Payment providers", href: "/admin/billing/settings/psps" },
      { title: "Tax", href: "/admin/billing/settings/tax" },
    ])

    const noConfigNav = billingNav(
      { ...emptyAccess, admin: "read" },
      "/admin/billing"
    )
    assert.equal(noConfigNav.settings.items, undefined)

    assert.ok(matchAdminRoute("/settings/psps"))
    assert.equal(settingsTab("psps", true), "merchant")
    assert.equal(settingsTab("psps", false, ["custom"]), "custom")
    assert.equal(settingsTab("usage", true, ["usage"]), "usage")

    const redirectHtml = renderWithServices(React.createElement(SettingsPage), {
      pathname: "/admin/billing/settings",
      search: "?tab=psps",
      access: { merchant_config: "update" },
    })
    assert.equal(redirectHtml, "")

    const pspPageDeniedHtml = renderWithServices(
      React.createElement(PSPSettingsPage),
      {
        pathname: "/admin/billing/settings/psps",
        access: { admin: "read" },
      }
    )
    assert.equal(pspPageDeniedHtml, "")
  })

  it("keeps Add/Edit PSP setting fields in parity, splits webhook credentials out of Step 1, and builds create payloads", () => {
    assert.equal(webhookOnboardingSuffix("stripe").includes("Vault mode"), false)

    assert.deepEqual(
      pspSettingFieldKeys("nmi", { fields: ["tokenization_key"] }),
      ["tokenization_key"]
    )
    assert.deepEqual(pspSettingFieldKeys("nmi", { fields: [] }), [
      "tokenization_key",
    ])
    assert.deepEqual(
      pspSettingFieldKeys("stripe", { fields: ["publishable_key"] }),
      ["publishable_key"]
    )
    assert.deepEqual(pspSettingFieldKeys("stripe"), ["publishable_key"])
    assert.deepEqual(pspSettingFieldKeys("ccbill", { fields: [] }), [])
    assert.deepEqual(pspSettingFieldKeys("solana", { fields: [] }), [])

    assert.deepEqual(
      splitPSPCredentialKeys(["security_key", "webhook_signing_secret"]),
      {
        setupKeys: ["security_key"],
        webhookKeys: ["webhook_signing_secret"],
      }
    )
    assert.deepEqual(
      splitPSPCredentialKeys([
        "datalink_username",
        "datalink_password",
        "webhook_token",
      ]),
      {
        setupKeys: ["datalink_username", "datalink_password"],
        webhookKeys: ["webhook_token"],
      }
    )
    assert.deepEqual(
      splitPSPCredentialKeys([
        "secret_key",
        "webhook_signing_secret",
        "webhook_signing_secret_thin",
      ]),
      {
        setupKeys: ["secret_key"],
        webhookKeys: ["webhook_signing_secret", "webhook_signing_secret_thin"],
      }
    )
    assert.deepEqual(splitPSPCredentialKeys([]), {
      setupKeys: [],
      webhookKeys: [],
    })

    assert.deepEqual(
      buildCreatePSPPayload({
        value: {
          rail: "nmi",
          environment: "live",
          key: " NMI-Main ",
          card_vault: "bt_live",
          account: { gateway_id: " 579145 " },
          settings: {
            tokenization_key: " tok_live_xyz ",
            publishable_key: "pk_should_not_leak",
          },
          credentials: {
            security_key: " sec_live_1 ",
            webhook_signing_secret: "whsec_should_not_send_on_create",
          },
        },
        definition: {
          account_fields: ["gateway_id"],
          fields: ["tokenization_key"],
          credential_keys: ["security_key", "webhook_signing_secret"],
        },
        eligibleVaults: ["", "bt_live"],
      }),
      {
        key: "nmi-main",
        rail: "nmi",
        environment: "live",
        card_vault: "bt_live",
        gateway_id: "579145",
        tokenization_key: "tok_live_xyz",
        credentials: { security_key: "sec_live_1" },
      }
    )

    assert.deepEqual(
      buildCreatePSPPayload({
        value: {
          rail: "stripe",
          environment: "test",
          key: "stripe-test",
          card_vault: "",
          account: { account_id: "acct_123" },
          settings: { publishable_key: "   " },
          credentials: { secret_key: "sk_test_abc" },
        },
        definition: {
          account_fields: ["account_id"],
          fields: ["publishable_key"],
          credential_keys: [
            "secret_key",
            "webhook_signing_secret",
            "webhook_signing_secret_thin",
          ],
        },
        eligibleVaults: [""],
      }),
      {
        key: "stripe-test",
        rail: "stripe",
        environment: "test",
        account_id: "acct_123",
        credentials: { secret_key: "sk_test_abc" },
      }
    )

    assert.deepEqual(
      buildCreatePSPPayload({
        value: {
          rail: "ccbill",
          environment: "live",
          key: "ccbill-main",
          card_vault: "",
          account: { client_accnum: "945280" },
          subaccounts: [
            { id: "s0", subaccount: "0000", isDefault: true, salt: "salt-zero", clearSalt: false, saltConfigured: false },
            { id: "s1", subaccount: "0001", isDefault: false, salt: "", clearSalt: false, saltConfigured: false },
          ],
          settings: {},
          credentials: { datalink_username: "all_user", datalink_password: "p" },
        },
        definition: {
          account_fields: ["client_accnum"],
          fields: [],
          credential_keys: [
            "datalink_username",
            "datalink_password",
            "webhook_token",
          ],
        },
        eligibleVaults: [],
      }),
      {
        key: "ccbill-main",
        rail: "ccbill",
        environment: "live",
        client_accnum: "945280",
        subaccounts: [
          { subaccount: "0000", default: true, salt: "salt-zero" },
          { subaccount: "0001" },
        ],
        credentials: { datalink_username: "all_user", datalink_password: "p" },
      }
    )

    assert.equal(railSupportsWebhookSetup("nmi"), true)
    assert.equal(railSupportsWebhookSetup("ccbill"), true)
    assert.equal(railSupportsWebhookSetup("stripe"), true)
    assert.equal(railSupportsWebhookSetup("solana"), false)
    assert.equal(railSupportsWebhookSetup(""), false)

    assert.deepEqual(
      pspWebhookAccount(
        { gateway_id: "579145" },
        { gateway_id: "fallback_should_not_win" }
      ),
      { gateway_id: "579145", account_id: undefined, client_accnum: undefined }
    )
    assert.deepEqual(pspWebhookAccount({}, { gateway_id: "579145" }), {
      gateway_id: "579145",
      account_id: undefined,
      client_accnum: undefined,
    })
  })

  it("supports incident summaries, unified drift.* labels, multi-action parsing, blast radius aggregation, and bulk triage", async () => {
    const model = await ssr.ssrLoadModule("/src/admin/pages/incidents/model.ts")
    const summaryMod = await ssr.ssrLoadModule(
      "/src/admin/pages/incidents/summary.ts"
    )

    const evidence = {
      provider: "nmi",
      local: {
        customer_id: "019d0000-0000-7000-8000-000000000111",
        subscription_id: "sub_019d0000-0000-7000-8000-000000000222",
        payment_id: "pay_019d0000-0000-7000-8000-000000000333",
        end_reason: "user",
        canceled_at: "2026-10-01T13:12:00Z",
        schedule_active: true,
        actions: {
          refund_charge: {
            refund_payment_id: "pay_019d0000-0000-7000-8000-000000000333",
            refund_reason: "charged_after_cancel",
          },
        },
        recommended_action: "refund_charge",
      },
      remote: {
        transaction_id: "txn_999",
        amount: "23000000",
        currency: "USD",
        charged_at: "2026-10-01T14:30:00Z",
      },
    }

    assert.equal(
      formatAfterCancelGap("2026-10-01T14:30:00Z", "2026-10-01T13:12:00Z"),
      "1.3 hours"
    )
    assert.equal(
      JSON.stringify(stripRecommendation(evidence)).includes("refund_payment_id"),
      false
    )
    assert.equal(evidenceMatches(evidence, structuredClone(evidence)), true)

    const subtitle = incidentListSubtitle({
      id: "inc_after_cancel_1",
      type: "pull.charge.after_cancel",
      subject: "payment:019d0000-0000-7000-8000-000000000333",
      provider: "nmi",
      evidence,
    })
    assert.ok(subtitle.includes("$23.00 USD"))
    assert.ok(subtitle.includes("1.3 hours after cancel"))
    assert.ok(subtitle.includes("schedule active"))
    assert.equal(subtitle.includes("payment:019d"), false)

    assert.equal("deliver_envelope" in model.ACTIONS, false)
    assert.equal("discard_envelope" in model.ACTIONS, false)

    assert.equal(model.driftBadgeLabel("drift.duplicate_billing"), "Duplicate billing")
    assert.equal(model.driftBadgeLabel("drift.still_billing_canceled"), "Still billing canceled")
    assert.equal(model.driftBadgeLabel("drift.unlinked_schedule"), "Unlinked schedule")
    assert.equal(model.driftBadgeLabel("drift.provider_ended"), "Ended at provider")
    assert.equal(model.driftBadgeLabel("drift.terms_mismatch"), "Terms mismatch")
    assert.equal(model.driftBadgeLabel("pull.charge.after_cancel"), null)

    assert.equal(
      model.actionLabel("adopt_or_revive", "drift.still_billing_canceled"),
      "Revive local subscription"
    )
    assert.equal(
      model.actionLabel("adopt_or_revive", "drift.unlinked_schedule"),
      "Adopt into local book"
    )
    assert.equal(
      model.actionLabel("adopt_or_revive", "drift.provider_ended"),
      "Accept provider end"
    )
    assert.equal(
      model.actionLabel("adopt_or_revive", "drift.terms_mismatch"),
      "Adopt provider terms"
    )
    assert.equal(
      model.actionLabel("cancel_provider_schedule", "drift.duplicate_billing"),
      "Cancel & delete schedule (no refund)"
    )
    assert.equal(
      model.actionLabel("cancel_provider_schedule", "drift.still_billing_canceled"),
      "Delete provider schedule (no refund)"
    )
    assert.equal(
      model.actionLabel("cancel_and_refund", "drift.duplicate_billing"),
      "Cancel, delete schedule & refund"
    )
    assert.equal(
      model.actionLabel("cancel_and_refund", "drift.still_billing_canceled"),
      "Delete provider schedule & refund"
    )
    assert.ok(
      model
        .actionDoes("cancel_provider_schedule", "drift.duplicate_billing")
        .includes("without issuing any refund")
    )
    assert.equal(
      model.actionDoes("cancel_and_refund", "drift.duplicate_billing"),
      "Deletes the duplicate provider schedule, cancels the duplicate local subscription in OpenRails, and refunds its most recent charge (within the last month) after re-reading it."
    )
    assert.equal(
      model.actionDoes("cancel_and_refund", "drift.still_billing_canceled"),
      "Re-reads the schedule and its most recent post-cancel charge at the provider, deletes the provider schedule, and refunds the most recent charge (within the last month)."
    )
    assert.equal(
      model.actionDoes("cancel_and_refund", "drift.unlinked_schedule"),
      "Re-reads the unlinked schedule and its most recent charge at the provider, deletes the provider schedule, and refunds the most recent charge (within the last month)."
    )
    assert.equal(model.actionSide("adopt_or_revive"), "match_psp")
    assert.equal(model.actionSide("cancel_provider_schedule"), "match_local")
    assert.equal(model.actionSide("cancel_and_refund"), "match_local")
    assert.equal(model.actionWritesProvider("adopt_or_revive"), false)
    assert.equal(model.actionWritesProvider("cancel_provider_schedule"), true)
    assert.equal(model.actionWritesProvider("cancel_and_refund"), true)

    const topOffers = model.parseActionOffers({
      actions: {
        adopt_or_revive: { subscription_id: "sub_1" },
        cancel_provider_schedule: { rail_subscription_id: "123" },
        cancel_and_refund: { payment_ids: ["pay_1"] },
      },
      recommended_action: "cancel_and_refund",
    })
    assert.equal(topOffers?.recommendedAction, "cancel_and_refund")
    assert.deepEqual(Object.keys(topOffers?.actions ?? {}).sort(), [
      "adopt_or_revive",
      "cancel_and_refund",
      "cancel_provider_schedule",
    ])
    const nestedOffers = model.parseActionOffers({
      local: {
        actions: {
          adopt_or_revive: { rail_subscription_id: "r_1" },
          cancel_provider_schedule: { rail_subscription_id: "r_1" },
        },
        recommended_action: "adopt_or_revive",
      },
    })
    assert.equal(nestedOffers?.recommendedAction, "adopt_or_revive")
    assert.deepEqual(Object.keys(nestedOffers?.actions ?? {}).sort(), [
      "adopt_or_revive",
      "cancel_provider_schedule",
    ])

    const baseDupInc = {
      id: "inc_dup_sb_1",
      type: "drift.duplicate_billing",
      status: "open",
      subject: "duplicate:sub-1:sub-2",
      open_items: 1,
      evidence: null,
      actions: ["cancel_and_refund", "cancel_provider_schedule", "refund_charge"],
    }
    assert.deepEqual(model.incidentBulkActions(baseDupInc), [
      "cancel_and_refund",
      "cancel_provider_schedule",
    ])
    assert.deepEqual(
      model.incidentBulkActions({ ...baseDupInc, subject: "charge" }),
      ["refund_charge"]
    )
    assert.deepEqual(
      model.incidentBulkActions({ ...baseDupInc, open_items: 2 }),
      []
    )
    const stillBillingInc = {
      ...baseDupInc,
      id: "inc_sb_1",
      type: "drift.still_billing_canceled",
      subject: "subscription:sub-solo-1",
      actions: ["adopt_or_revive", "cancel_provider_schedule", "cancel_and_refund"],
      evidence: {
        product_key: "pro_monthly",
        rail: "nmi",
        blast_radius: {
          currency: "USD",
          months_billed: 3,
          total_billed: 29970000,
          recommended_refund_amount: 29970000,
          refundable_charges: [],
        },
        actions: {
          adopt_or_revive: { subscription_id: "sub_solo_1" },
          cancel_provider_schedule: { subscription_id: "sub_solo_1" },
          cancel_and_refund: { subscription_id: "sub_solo_1" },
        },
        recommended_action: "cancel_and_refund",
      },
    }
    assert.deepEqual(model.incidentBulkActions(stillBillingInc), [
      "adopt_or_revive",
      "cancel_provider_schedule",
      "cancel_and_refund",
    ])
    const sbSubtitle = summaryMod.incidentListSubtitle(stillBillingInc)
    assert.ok(sbSubtitle.includes("pro_monthly"))
    assert.ok(sbSubtitle.includes("NMI"))
    assert.ok(sbSubtitle.includes("3 months billed"))
    assert.ok(sbSubtitle.includes("$29.97 billed"))
    assert.ok(sbSubtitle.includes("$29.97 refundable"))

    const agg = summaryMod.aggregateBlastRadius([
      stillBillingInc.evidence,
      {
        blast_radius: {
          currency: "USD",
          months_billed: 1,
          total_billed: 9990000,
          recommended_refund_amount: 9990000,
          refundable_charges: [
            {
              payment_id: "pay_a",
              amount: 9990000,
              refunded_amount: 0,
              refundable_amount: 9990000,
              currency: "USD",
              refundable: true,
            },
          ],
        },
      },
    ])
    assert.equal(agg.itemCount, 2)
    assert.equal(agg.refundableChargeCount, 1)
    assert.equal(summaryMod.formatBigIntTotals(agg.totalBilledByCurrency), "$39.96")
    assert.equal(
      summaryMod.formatBigIntTotals(agg.recommendedRefundByCurrency),
      "$39.96"
    )
  })

  it("defines 3-status subscription model tabs and dunning_state / end_reason labels", async () => {
    const statusMod = await ssr.ssrLoadModule(
      "/src/admin/pages/subscriptions/status.tsx"
    )

    assert.deepEqual(
      statusMod.STATUS_TABS.map((t) => [t.value, t.label, t.status]),
      [
        ["active", "Active", "active"],
        ["past_due", "Past Due", "past_due"],
        ["ended", "Ended", "ended"],
      ]
    )

    assert.equal(
      statusMod.statusLabel({
        status: "past_due",
        dunning_state: "awaiting_method",
        cancel_at_period_end: false,
        end_reason: null,
        current_period_ends_at: null,
        ended_at: null,
      }),
      "Past due · Awaiting payment method"
    )
    assert.equal(
      statusMod.statusLabel({
        status: "ended",
        dunning_state: null,
        cancel_at_period_end: false,
        end_reason: "user",
        current_period_ends_at: null,
        ended_at: "2026-10-01T00:00:00Z",
      }),
      "Ended · User canceled"
    )
    assert.equal(
      statusMod.statusLabel({
        status: "ended",
        dunning_state: null,
        cancel_at_period_end: false,
        end_reason: "dunning_exhausted",
        current_period_ends_at: null,
        ended_at: "2026-10-01T00:00:00Z",
      }),
      "Ended · Dunning exhausted"
    )
  })
})

describe("live and test merchant environment switching and visual indicators", () => {
  const liveMerchant = {
    id: "m_live_1",
    slug: "acme",
    display_name: "Acme",
    role: "owner",
    environment: "live",
    paired_merchant_id: "m_test_1",
  }
  const testMerchant = {
    id: "m_test_1",
    slug: "acme",
    display_name: "Acme",
    role: "owner",
    environment: "test",
    paired_merchant_id: "m_live_1",
  }
  const soloLiveMerchant = {
    id: "m_solo_1",
    slug: "solo",
    display_name: "Solo",
    role: "support",
    environment: "live",
    paired_merchant_id: null,
  }
  const soloTestMerchant = {
    id: "m_solo_test",
    slug: "sandbox-only",
    display_name: "Sandbox Only",
    role: "support",
    environment: "test",
    paired_merchant_id: "m_inaccessible_live",
  }

  it("renders a working Live/Test toggle for paired merchants and switches to paired_merchant_id", () => {
    assert.deepEqual(
      envMod.findPairedMerchant(liveMerchant, [liveMerchant, testMerchant]),
      testMerchant
    )
    assert.deepEqual(
      envMod.findPairedMerchant(testMerchant, [liveMerchant, testMerchant]),
      liveMerchant
    )
    assert.equal(
      envMod.findPairedMerchant(soloLiveMerchant, [soloLiveMerchant]),
      undefined
    )
    assert.equal(
      envMod.findPairedMerchant(soloTestMerchant, [soloTestMerchant]),
      undefined,
      "unaccessible paired_merchant_id must not produce a broken toggle target"
    )

    // Group non-adjacent paired live/test books cleanly (live first, test second).
    const grouped = envMod.groupMerchantsByPair([
      testMerchant,
      soloLiveMerchant,
      liveMerchant,
    ])
    assert.equal(grouped.length, 2)
    assert.equal(grouped[0].slug, "acme")
    assert.deepEqual(
      grouped[0].items.map((m) => [m.id, m.environment]),
      [
        ["m_live_1", "live"],
        ["m_test_1", "test"],
      ]
    )
    assert.equal(grouped[1].slug, "solo")
    assert.deepEqual(
      grouped[1].items.map((m) => [m.id, m.environment]),
      [["m_solo_1", "live"]]
    )

    // Switcher entries collapse paired live + test books into one logical merchant.
    const entriesWhenTestActive = envMod.switcherMerchantEntries(
      [testMerchant, soloLiveMerchant, liveMerchant, soloTestMerchant],
      testMerchant,
      false
    )
    assert.equal(entriesWhenTestActive.length, 3)
    assert.deepEqual(
      entriesWhenTestActive.map((e) => ({
        slug: e.slug,
        targetId: e.target.id,
        active: e.active,
        paired: e.paired,
        testOnly: e.testOnly,
      })),
      [
        {
          slug: "acme",
          targetId: "m_test_1",
          active: true,
          paired: true,
          testOnly: false,
        },
        {
          slug: "solo",
          targetId: "m_solo_1",
          active: false,
          paired: false,
          testOnly: false,
        },
        {
          slug: "sandbox-only",
          targetId: "m_solo_test",
          active: false,
          paired: false,
          testOnly: true,
        },
      ]
    )

    // When switching from another merchant or Deployment scope, paired entries target Live.
    const entriesFromDeployment = envMod.switcherMerchantEntries(
      [testMerchant, liveMerchant, soloLiveMerchant],
      testMerchant,
      true
    )
    assert.equal(entriesFromDeployment.length, 2)
    assert.equal(entriesFromDeployment[0].slug, "acme")
    assert.equal(entriesFromDeployment[0].active, false)
    assert.equal(entriesFromDeployment[0].target.id, "m_live_1")
    assert.equal(entriesFromDeployment[0].testOnly, false)

    // A single paired merchant (without Deployment scope or newMerchantHref) omits a redundant dropdown trigger
    // while keeping the header Live/Test toggle active.
    const singlePairedShellHtml = renderToStaticMarkup(
      React.createElement(
        AdminShell,
        {
          navigation: { pathname: "/admin/billing", search: "", navigate: () => {} },
          merchant: liveMerchant,
          merchants: [liveMerchant, testMerchant],
          onMerchantChange: () => {},
          sections: [
            { label: "Billing", items: [{ title: "Overview", href: "/admin/billing" }] },
          ],
        },
        React.createElement("div", null, "Single paired merchant body")
      )
    )
    assert.ok(singlePairedShellHtml.includes("data-environment-toggle"))
    assert.equal(
      singlePairedShellHtml.includes('data-scope="merchant"'),
      false,
      "a single deduplicated merchant without Deployment scope should not render a 1-item dropdown trigger"
    )

    // Verify EnvironmentToggle invokes onMerchantChange with the paired twin in both directions.
    const captureToggle = (props) => {
      let tree
      function Capture() {
        tree = EnvironmentToggle(props)
        return tree
      }
      renderToStaticMarkup(React.createElement(Capture))
      return tree
    }
    const switched = []
    const liveToggleTree = captureToggle({
      merchant: liveMerchant,
      pairedMerchant: testMerchant,
      onMerchantChange: (next) => switched.push(next),
    })
    const [liveBtnFromLive, testBtnFromLive] = liveToggleTree.props.children
    assert.equal(liveBtnFromLive.props["aria-pressed"], true)
    assert.equal(testBtnFromLive.props["aria-pressed"], false)
    liveBtnFromLive.props.onClick()
    assert.equal(switched.length, 0, "clicking active Live option is a no-op")
    testBtnFromLive.props.onClick()
    assert.deepEqual(switched, [testMerchant])

    const testToggleTree = captureToggle({
      merchant: testMerchant,
      pairedMerchant: liveMerchant,
      onMerchantChange: (next) => switched.push(next),
    })
    const [liveBtnFromTest, testBtnFromTest] = testToggleTree.props.children
    assert.equal(liveBtnFromTest.props["aria-pressed"], false)
    assert.equal(testBtnFromTest.props["aria-pressed"], true)
    testBtnFromTest.props.onClick()
    assert.equal(switched.length, 1, "clicking active Test option is a no-op")
    liveBtnFromTest.props.onClick()
    assert.deepEqual(switched, [testMerchant, liveMerchant])
  })

  it("toggles Test mode banner and environment indicators cleanly for paired and unpaired merchants", () => {
    const sections = [
      { label: "Billing", items: [{ title: "Overview", href: "/admin/billing" }] },
    ]
    const nav = { pathname: "/admin/billing", search: "", navigate: () => {} }
    const renderShell = (merchant, merchants) =>
      renderToStaticMarkup(
        React.createElement(
          AdminShell,
          { navigation: nav, merchant, merchants, onMerchantChange: () => {}, sections },
          React.createElement("div", null, "Body")
        )
      )

    const liveHtml = renderShell(liveMerchant, [liveMerchant, testMerchant])
    assert.ok(liveHtml.includes('data-environment="live"'))
    assert.ok(liveHtml.includes("data-environment-toggle"))
    assert.equal(liveHtml.includes("data-test-mode-banner"), false)

    const testHtml = renderShell(testMerchant, [liveMerchant, testMerchant])
    assert.ok(testHtml.includes('data-environment="test"'))
    assert.ok(testHtml.includes("data-test-mode-banner"))
    assert.ok(testHtml.includes("data-test-mode-badge"))

    const soloLiveHtml = renderShell(soloLiveMerchant, [soloLiveMerchant])
    assert.equal(soloLiveHtml.includes("data-environment-toggle"), false)
    assert.equal(soloLiveHtml.includes("data-test-mode-banner"), false)

    const soloTestHtml = renderShell(soloTestMerchant, [soloTestMerchant])
    assert.equal(soloTestHtml.includes("data-environment-toggle"), false)
    assert.equal(soloTestHtml.includes("data-switch-to-live"), false)
    assert.ok(soloTestHtml.includes("data-test-mode-banner"))
    assert.ok(soloTestHtml.includes("data-test-mode-header-badge"))
  })

  it("evicts stale React Query cache for the previous merchant and separates paired same-slug books", () => {
    const queryClient = new QueryClient({
      defaultOptions: { queries: { gcTime: 60_000, retry: false } },
    })
    try {
      const liveServices = createAdminServices({
        namespace: "ns-1",
        baseUrl: "https://example.test/v1",
        auth: stubAuth,
        merchant: liveMerchant,
      })
      const testServices = createAdminServices({
        namespace: "ns-1",
        baseUrl: "https://example.test/v1",
        auth: stubAuth,
        merchant: testMerchant,
      })

      assert.equal(liveServices.selectedMerchant(), "m_live_1")
      assert.equal(testServices.selectedMerchant(), "m_test_1")
      assert.notEqual(
        liveServices.selectedMerchant(),
        testServices.selectedMerchant(),
        "paired live and test books sharing the same slug must have distinct selectedMerchant identifiers"
      )

      const liveRoot = liveServices.queryRoot()
      const testRoot = testServices.queryRoot()
      const liveCustomerKey = [...liveRoot, "customers", "cus_1"]
      const testCustomerKey = [...testRoot, "customers", "cus_1"]
      const hostKey = ["host", "profile"]

      queryClient.setQueryData(liveCustomerKey, { id: "cus_1", env: "live" })
      queryClient.setQueryData(testCustomerKey, { id: "cus_1", env: "test" })
      queryClient.setQueryData(hostKey, { ok: true })

      assert.equal(
        envMod.evictMerchantQueries(queryClient, liveRoot, liveRoot),
        false
      )
      assert.deepEqual(queryClient.getQueryData(liveCustomerKey), {
        id: "cus_1",
        env: "live",
      })

      assert.equal(
        envMod.evictMerchantQueries(queryClient, liveRoot, testRoot),
        true
      )
      assert.equal(
        queryClient.getQueryData(liveCustomerKey),
        undefined,
        "stale live merchant cache must be evicted when switching to test mode"
      )
      assert.deepEqual(
        queryClient.getQueryData(testCustomerKey),
        { id: "cus_1", env: "test" },
        "target test merchant cache must stay intact"
      )
      assert.deepEqual(
        queryClient.getQueryData(hostKey),
        { ok: true },
        "unrelated host queries must stay untouched"
      )
    } finally {
      queryClient.clear()
    }
  })
})

describe("Dashboard Forecast separation and forward horizon", () => {
  it("classifies forecast widgets and splits historical vs forecast sections", async () => {
    const rangeMod = await ssr.ssrLoadModule(
      "/src/admin/pages/dashboard/range.ts"
    )
    const { isForecastWidget, isForecastHeading, splitDashboardWidgets } =
      rangeMod

    const mrr = {
      id: "kpi-mrr",
      title: "MRR",
      viz: "kpi",
      query: { measures: ["mrr"], range: { last: "30d" }, compare: "previous_period" },
      grid: { x: 0, y: 0, w: 3, h: 3 },
      fixed_range: false,
    }
    const revHeading = {
      id: "section-members-revenue",
      title: "Members and revenue",
      viz: "heading",
      query: {},
      grid: { x: 0, y: 3, w: 12, h: 1 },
      fixed_range: false,
    }
    const mrrMoves = {
      id: "mrr-movements",
      title: "MRR movements over time",
      viz: "bar",
      query: { measures: ["mrr_movements"], by: ["time", "movement"], grain: "auto", range: { last: "30d" } },
      grid: { x: 6, y: 4, w: 6, h: 4 },
      fixed_range: false,
    }
    const forecastHeading = {
      id: "section-forecast",
      title: "Forecast",
      viz: "heading",
      query: {},
      grid: { x: 0, y: 8, w: 12, h: 1 },
      fixed_range: false,
    }
    const expectedRenewals = {
      id: "kpi-expected-renewals",
      title: "Expected renewal revenue",
      viz: "forecast",
      query: { measures: ["expected_renewal_revenue", "renewals_due"], range: { next: "30d" } },
      grid: { x: 0, y: 9, w: 3, h: 3 },
      fixed_range: false,
    }
    const scheduledMrr = {
      id: "scheduled-mrr",
      title: "Scheduled cancels and downgrades",
      viz: "bar",
      query: { measures: ["scheduled_mrr"], by: ["time", "movement"], grain: "auto", range: { next: "30d" } },
      grid: { x: 6, y: 12, w: 6, h: 4 },
      fixed_range: false,
    }
    const runoffByMeasureOnly = {
      id: "kpi-scheduled-revenue",
      title: "Revenue still to recognise",
      viz: "stat",
      query: { measures: ["scheduled_revenue"] },
      grid: { x: 9, y: 9, w: 3, h: 3 },
      fixed_range: false,
    }

    assert.equal(isForecastWidget(mrr), false)
    assert.equal(isForecastWidget(revHeading), false)
    assert.equal(isForecastWidget(mrrMoves), false)
    assert.equal(isForecastWidget(forecastHeading), false)
    assert.equal(isForecastHeading(forecastHeading), true)
    assert.equal(isForecastHeading(revHeading), false)
    assert.equal(isForecastWidget(expectedRenewals), true)
    assert.equal(isForecastWidget(scheduledMrr), true)
    assert.equal(isForecastWidget(runoffByMeasureOnly), true)

    const split = splitDashboardWidgets([
      mrr,
      revHeading,
      mrrMoves,
      forecastHeading,
      expectedRenewals,
      scheduledMrr,
      runoffByMeasureOnly,
    ])
    assert.deepEqual(
      split.historical.map((w) => w.id),
      ["kpi-mrr", "section-members-revenue", "mrr-movements"]
    )
    assert.equal(split.forecastHeading?.id, "section-forecast")
    assert.deepEqual(
      split.forecast.map((w) => w.id),
      ["kpi-expected-renewals", "scheduled-mrr", "kpi-scheduled-revenue"]
    )
  })

  it("maps forward horizon range, grain, dates, and comparison independently of historical range", async () => {
    const rangeMod = await ssr.ssrLoadModule(
      "/src/admin/pages/dashboard/range.ts"
    )
    const {
      DEFAULT_FORECAST_HORIZON,
      forecastHorizonFromParams,
      withForecastHorizon,
      forecastGrain,
      forecastDates,
      widgetQuery,
      collectedQuery,
    } = rangeMod

    assert.equal(
      forecastHorizonFromParams(new URLSearchParams("")),
      DEFAULT_FORECAST_HORIZON
    )
    assert.equal(
      forecastHorizonFromParams(new URLSearchParams("forecast=90d")),
      "90d"
    )
    assert.equal(
      forecastHorizonFromParams(new URLSearchParams("forecast=invalid")),
      "30d"
    )
    assert.equal(
      withForecastHorizon(new URLSearchParams("range=6m"), "30d").toString(),
      "range=6m"
    )
    assert.equal(
      withForecastHorizon(new URLSearchParams("range=6m"), "12m").toString(),
      "range=6m&forecast=12m"
    )

    assert.equal(forecastGrain("30d"), "day")
    assert.equal(forecastGrain("90d"), "week")
    assert.equal(forecastGrain("6m"), "month")
    assert.equal(forecastGrain("12m"), "month")

    const anchor = new Date("2026-12-08T12:00:00Z")
    assert.deepEqual(forecastDates("30d", anchor), {
      from: "2026-12-08",
      to: "2027-01-06",
    })
    assert.deepEqual(forecastDates("6m", anchor), {
      from: "2026-12-08",
      to: "2027-06-07",
    })

    const stubRegistry = {
      loaded: true,
      takesCurrency: () => true,
      dims: () => ["currency", "product_group"],
      perProduct: () => false,
    }
    const view = {
      range: { from: "2026-11-09", to: "2026-12-08" },
      forecastHorizon: "90d",
      currency: "EUR",
      compare: "previous_year",
      products: ["prod_1"],
    }

    const forecastTile = {
      id: "kpi-expected-renewals",
      title: "Expected renewal revenue",
      viz: "forecast",
      query: { measures: ["expected_renewal_revenue"], range: { next: "30d" } },
      grid: { x: 0, y: 0, w: 3, h: 3 },
      fixed_range: false,
    }
    const forecastSeries = {
      id: "scheduled-mrr",
      title: "Scheduled cancels and downgrades",
      viz: "bar",
      query: {
        measures: ["scheduled_mrr"],
        by: ["time", "movement"],
        grain: "auto",
        range: { next: "30d" },
      },
      grid: { x: 0, y: 3, w: 6, h: 4 },
      fixed_range: false,
    }
    const historicalTile = {
      id: "kpi-mrr",
      title: "MRR",
      viz: "kpi",
      query: {
        measures: ["mrr"],
        range: { last: "30d" },
        compare: "previous_period",
      },
      grid: { x: 0, y: 0, w: 3, h: 3 },
      fixed_range: false,
    }

    const qForecastTile = widgetQuery(forecastTile, view, stubRegistry)
    assert.deepEqual(qForecastTile.range, { next: "90d" })
    assert.equal(qForecastTile.compare, undefined)
    assert.deepEqual(qForecastTile.filters?.currency, ["EUR"])
    assert.deepEqual(qForecastTile.filters?.product_group, ["prod_1"])

    const qForecastSeries = widgetQuery(forecastSeries, view, stubRegistry)
    assert.deepEqual(qForecastSeries.range, { next: "90d" })
    assert.equal(qForecastSeries.grain, "week")
    assert.deepEqual(qForecastSeries.filters?.currency, ["EUR"])

    const qForecastSeries6m = widgetQuery(
      forecastSeries,
      { ...view, forecastHorizon: "6m" },
      stubRegistry
    )
    assert.deepEqual(qForecastSeries6m.range, { next: "6m" })
    assert.equal(qForecastSeries6m.grain, "month")

    const qHistorical = widgetQuery(historicalTile, view, stubRegistry)
    assert.deepEqual(qHistorical.range, { from: "2026-11-09", to: "2026-12-08" })
    assert.equal(qHistorical.compare, "previous_year")

    const qCollected = collectedQuery(view, "EUR")
    assert.deepEqual(qCollected.range, { last: "90d" })
    assert.deepEqual(qCollected.filters?.currency, ["EUR"])
  })

  it("re-anchors forecast coordinates at the top above historical widgets on drag", async () => {
    const dashMod = await ssr.ssrLoadModule(
      "/src/admin/pages/dashboard/index.tsx"
    )
    const { normalizeSectionLayout, mergeSectionLayout } = dashMod

    const widgets = [
      {
        id: "section-forecast",
        title: "Forecast",
        viz: "heading",
        query: {},
        grid: { x: 0, y: 0, w: 12, h: 1 },
        fixed_range: false,
      },
      {
        id: "kpi-expected-renewals",
        title: "Expected renewal revenue",
        viz: "forecast",
        query: { measures: ["expected_renewal_revenue"], range: { next: "30d" } },
        grid: { x: 0, y: 1, w: 6, h: 3 },
        fixed_range: false,
      },
      {
        id: "scheduled-mrr",
        title: "Scheduled cancels and downgrades",
        viz: "bar",
        query: { measures: ["scheduled_mrr"], by: ["time", "movement"], range: { next: "30d" } },
        grid: { x: 0, y: 4, w: 6, h: 4 },
        fixed_range: false,
      },
      {
        id: "kpi-mrr",
        title: "MRR",
        viz: "kpi",
        query: { measures: ["mrr"], range: { last: "30d" } },
        grid: { x: 0, y: 8, w: 3, h: 3 },
        fixed_range: false,
      },
    ]

    const forecastNorm = normalizeSectionLayout(widgets.slice(1, 3), false)
    assert.equal(forecastNorm[0].y, 0)
    assert.equal(forecastNorm[1].y, 3)

    const afterForecastDrag = mergeSectionLayout(widgets, "forecast", [
      { i: "kpi-expected-renewals", x: 6, y: 0, w: 6, h: 3 },
      { i: "scheduled-mrr", x: 6, y: 3, w: 6, h: 5 },
    ])
    assert.ok(afterForecastDrag)
    assert.deepEqual(
      afterForecastDrag.find((w) => w.id === "section-forecast")?.grid,
      { x: 0, y: 0, w: 12, h: 1 }
    )
    assert.deepEqual(
      afterForecastDrag.find((w) => w.id === "kpi-expected-renewals")?.grid,
      { x: 6, y: 1, w: 6, h: 3 }
    )
    assert.deepEqual(
      afterForecastDrag.find((w) => w.id === "scheduled-mrr")?.grid,
      { x: 6, y: 4, w: 6, h: 5 }
    )
    // Historical widgets re-anchor cleanly below the grown forecast section.
    assert.equal(
      afterForecastDrag.find((w) => w.id === "kpi-mrr")?.grid.y,
      9
    )

    const afterHistMove = mergeSectionLayout(widgets, "historical", [
      { i: "kpi-mrr", x: 3, y: 0, w: 6, h: 5 },
    ])
    assert.ok(afterHistMove)
    assert.equal(
      afterHistMove.find((w) => w.id === "section-forecast")?.grid.y,
      0
    )
    assert.equal(
      afterHistMove.find((w) => w.id === "kpi-expected-renewals")?.grid.y,
      1
    )
    assert.deepEqual(
      afterHistMove.find((w) => w.id === "kpi-mrr")?.grid,
      { x: 3, y: 8, w: 6, h: 5 }
    )

    const html = renderWithServices(
      React.createElement(dashMod.DashboardPage),
      {
        pathname: "/admin/billing",
        search: "?range=7d&forecast=90d",
        access: { metrics: true },
        seed: (queryClient, services) => {
          queryClient.setQueryData(services.adminQueries.dashboard().queryKey, {
            widgets,
            is_default: true,
            profile: { subscriptions: true, card_payments: true },
          })
          queryClient.setQueryData(
            services.adminQueries.metricsSchema().queryKey,
            { measures: [], dimensions: [] }
          )
        },
      }
    )
    assert.ok(html.includes('data-dashboard-section="forecast"'))
    assert.ok(html.includes("Forward projection"))
    assert.ok(html.includes("Forecast horizon"))
    assert.ok(
      html.includes(
        "Projects forward from today using scheduled changes and recent rates, independent of the historical date range above."
      )
    )
  })

  it("returns null from collectedRevenue when cells are null or an undated stale PSP holds data", async () => {
    const libMod = await ssr.ssrLoadModule(
      "/src/admin/pages/dashboard/lib.ts"
    )
    const rangeMod = await ssr.ssrLoadModule(
      "/src/admin/pages/dashboard/range.ts"
    )
    const { collectedRevenue } = libMod
    const { collectedQuery, isForecastWidget } = rangeMod

    const base = {
      range: { from: "2026-11-08T00:00:00Z", to: "2026-12-08T00:00:00Z" },
      columns: [{ name: "cash", kind: "measure", unit: "money" }],
    }

    // Normal collected row.
    assert.equal(
      collectedRevenue({ ...base, rows: [["1234.50"]], freshness: [] }),
      "1234.50"
    )
    // Genuine empty rows with no stale PSPs -> "0".
    assert.equal(
      collectedRevenue({
        ...base,
        rows: [],
        freshness: [
          {
            psp_id: "psp_nmi",
            key: "nmi",
            rail: "nmi",
            current: true,
            has_data: true,
            known_through: "2026-12-08T00:00:00Z",
          },
        ],
      }),
      "0"
    )
    // Nulled cell from held undated stale PSP (rows: [[null]]) MUST return null, never "0"!
    assert.equal(
      collectedRevenue({ ...base, rows: [[null]], freshness: [] }),
      null
    )
    // Undated stale PSP with has_data=true, current=false, known_through=null returns null even if rows is [].
    const undatedFreshness = [
      {
        psp_id: "psp_ccbill",
        key: "ccbill",
        rail: "ccbill",
        current: false,
        has_data: true,
        known_through: null,
      },
      {
        psp_id: "psp_nmi",
        key: "nmi",
        rail: "nmi",
        current: true,
        has_data: true,
        known_through: "2026-12-08T00:00:00Z",
      },
    ]
    assert.equal(
      collectedRevenue({ ...base, rows: [], freshness: undatedFreshness }),
      null
    )
    // When filtered to the fresh PSP, the unrelated undated PSP does not null it.
    assert.equal(
      collectedRevenue(
        { ...base, rows: [["500.00"]], freshness: undatedFreshness },
        "psp_nmi"
      ),
      "500.00"
    )
    // When filtered to the undated PSP, it returns null.
    assert.equal(
      collectedRevenue(
        { ...base, rows: [], freshness: undatedFreshness },
        "psp_ccbill"
      ),
      null
    )
    // Dated stale known_through returns null.
    assert.equal(
      collectedRevenue({
        ...base,
        rows: [["500.00"]],
        known_through: "2026-12-01T00:00:00Z",
      }),
      null
    )

    // expected_new_sales is classified as a forecast widget and compares against initial cash.
    assert.equal(
      isForecastWidget({
        id: "kpi-expected-new-sales",
        title: "Expected new sales",
        viz: "forecast",
        query: {
          measures: [
            "expected_new_sales",
            "expected_new_sales_daily_rate",
            "expected_new_sales_trend",
          ],
          range: { next: "30d" },
        },
        grid: { x: 6, y: 1, w: 6, h: 3 },
        fixed_range: false,
      }),
      true
    )
    const initialCollected = collectedQuery(
      { range: { preset: "30d" }, forecastHorizon: "90d" },
      "USD",
      "initial"
    )
    assert.deepEqual(initialCollected.filters, {
      kind: ["initial"],
      cash_kind: ["payment"],
      currency: ["USD"],
    })
  })

  it("supports forecast comparison modes (previous, year, none) in URL params, collectedQuery, labels, and ForecastViz", async () => {
    const rangeMod = await ssr.ssrLoadModule(
      "/src/admin/pages/dashboard/range.ts"
    )
    const kpiMod = await ssr.ssrLoadModule(
      "/src/admin/pages/dashboard/viz/kpi.tsx"
    )
    const dashMod = await ssr.ssrLoadModule(
      "/src/admin/pages/dashboard/index.tsx"
    )
    const {
      DEFAULT_FORECAST_COMPARE,
      forecastCompareFromParams,
      withForecastCompare,
      collectedQuery,
      forecastCompareOptionLabel,
      forecastComparisonWhen,
      shiftYearBack,
    } = rangeMod
    const { ForecastViz } = kpiMod

    // URL param parsing and round-trip (default "previous" leaves no trace).
    assert.equal(
      forecastCompareFromParams(new URLSearchParams("")),
      DEFAULT_FORECAST_COMPARE
    )
    assert.equal(
      forecastCompareFromParams(new URLSearchParams("forecast_compare=year")),
      "year"
    )
    assert.equal(
      forecastCompareFromParams(new URLSearchParams("forecast_compare=none")),
      "none"
    )
    assert.equal(
      forecastCompareFromParams(
        new URLSearchParams("forecast_compare=invalid")
      ),
      "previous"
    )
    assert.equal(
      withForecastCompare(
        new URLSearchParams("range=7d&forecast=90d&forecast_compare=year"),
        "previous"
      ).toString(),
      "range=7d&forecast=90d"
    )
    assert.equal(
      withForecastCompare(
        new URLSearchParams("range=7d&forecast=90d"),
        "year"
      ).toString(),
      "range=7d&forecast=90d&forecast_compare=year"
    )
    assert.equal(
      withForecastCompare(
        new URLSearchParams("range=7d&forecast=90d"),
        "none"
      ).toString(),
      "range=7d&forecast=90d&forecast_compare=none"
    )

    // collectedQuery for "previous": presets (30d, 45d, 90d, 6m, 12m) and custom N-day range.
    for (const horizon of ["30d", "45d", "90d", "6m", "12m"]) {
      for (const kind of ["renewal", "initial"]) {
        const q = collectedQuery(
          { forecastHorizon: horizon, forecastCompare: "previous" },
          "USD",
          kind
        )
        assert.ok(q)
        assert.deepEqual(q.measures, ["cash"])
        assert.deepEqual(q.range, { last: horizon })
        assert.deepEqual(q.filters, {
          kind: [kind],
          cash_kind: ["payment"],
          currency: ["USD"],
        })
      }
    }

    // Custom forward [from, to] range computes inclusive day count N -> last: "${N}d".
    assert.deepEqual(
      collectedQuery(
        {
          forecastRange: { from: "2026-12-09", to: "2027-01-22" },
          forecastCompare: "previous",
        },
        "USD",
        "renewal"
      )?.range,
      { last: "45d" }
    )
    assert.deepEqual(
      collectedQuery(
        {
          forecastRange: { from: "2026-12-09", to: "2026-12-09" },
          forecastCompare: "previous",
        },
        "USD",
        "initial"
      )?.range,
      { last: "1d" }
    )
    // Reversed bounds still normalize cleanly.
    assert.deepEqual(
      collectedQuery(
        {
          forecastRange: { from: "2027-01-07", to: "2026-12-09" },
          forecastCompare: "previous",
        },
        "USD"
      )?.range,
      { last: "30d" }
    )

    // collectedQuery for "year": exact 1-year calendar shift across year boundary.
    const dec9 = new Date("2026-12-09T12:00:00Z")
    for (const kind of ["renewal", "initial"]) {
      const q30 = collectedQuery(
        { forecastHorizon: "30d", forecastCompare: "year" },
        "USD",
        kind,
        dec9
      )
      assert.deepEqual(q30, {
        measures: ["cash"],
        range: { from: "2025-12-09", to: "2026-01-07" },
        filters: {
          kind: [kind],
          cash_kind: ["payment"],
          currency: ["USD"],
        },
      })
    }
    assert.deepEqual(
      collectedQuery(
        { forecastHorizon: "90d", forecastCompare: "year" },
        "EUR",
        "renewal",
        dec9
      )?.range,
      { from: "2025-12-09", to: "2026-03-08" }
    )
    assert.deepEqual(
      collectedQuery(
        { forecastHorizon: "6m", forecastCompare: "year" },
        "EUR",
        "initial",
        dec9
      )?.range,
      { from: "2025-12-09", to: "2026-06-08" }
    )
    assert.deepEqual(
      collectedQuery(
        { forecastHorizon: "12m", forecastCompare: "year" },
        "EUR",
        "renewal",
        dec9
      )?.range,
      { from: "2025-12-09", to: "2026-12-08" }
    )
    assert.deepEqual(
      collectedQuery(
        {
          forecastRange: { from: "2026-12-09", to: "2027-01-07" },
          forecastCompare: "year",
        },
        "USD",
        "initial"
      )?.range,
      { from: "2025-12-09", to: "2026-01-07" }
    )

    // Accounting timezone: 2026-12-10T02:00:00Z is still 2026-12-09 in America/New_York.
    assert.deepEqual(
      collectedQuery(
        {
          forecastHorizon: "30d",
          forecastCompare: "year",
          timezone: "America/New_York",
        },
        "USD",
        "renewal",
        new Date("2026-12-10T02:00:00Z")
      )?.range,
      { from: "2025-12-09", to: "2026-01-07" }
    )

    // Leap-day handling: Feb 29 clamps to Feb 28 in non-leap years (never spills to Mar 1).
    assert.equal(shiftYearBack("2028-02-29"), "2027-02-28")
    assert.equal(shiftYearBack("2025-02-28"), "2024-02-28")
    assert.deepEqual(
      collectedQuery(
        { forecastHorizon: "30d", forecastCompare: "year" },
        "USD",
        "renewal",
        new Date("2028-02-29T12:00:00Z")
      )?.range,
      { from: "2027-02-28", to: "2027-03-29" }
    )
    assert.deepEqual(
      collectedQuery(
        { forecastHorizon: "30d", forecastCompare: "year" },
        "USD",
        "renewal",
        new Date("2028-01-31T12:00:00Z")
      )?.range,
      { from: "2027-01-31", to: "2027-02-28" }
    )
    assert.deepEqual(
      collectedQuery(
        {
          forecastRange: { from: "2028-02-01", to: "2028-02-29" },
          forecastCompare: "year",
        },
        "USD",
        "initial"
      )?.range,
      { from: "2027-02-01", to: "2027-02-28" }
    )
    assert.deepEqual(
      collectedQuery(
        {
          forecastRange: { from: "2028-02-29", to: "2028-02-29" },
          forecastCompare: "year",
        },
        "USD",
        "renewal"
      )?.range,
      { from: "2027-02-28", to: "2027-02-28" }
    )

    // "none" disables the collected query for both renewal and initial.
    assert.equal(
      collectedQuery(
        { forecastHorizon: "30d", forecastCompare: "none" },
        "USD",
        "renewal",
        dec9
      ),
      null
    )
    assert.equal(
      collectedQuery(
        { forecastHorizon: "90d", forecastCompare: "none" },
        "USD",
        "initial",
        dec9
      ),
      null
    )

    // Option labels and ForecastViz comparison `when` labels.
    assert.equal(forecastCompareOptionLabel("previous", "30d"), "vs last 30 days")
    assert.equal(forecastCompareOptionLabel("previous", "45d"), "vs last 45 days")
    assert.equal(forecastCompareOptionLabel("previous", "90d"), "vs last 90 days")
    assert.equal(forecastCompareOptionLabel("previous", "6m"), "vs last 6 months")
    assert.equal(
      forecastCompareOptionLabel("previous", "12m"),
      "vs last 12 months"
    )
    assert.equal(
      forecastCompareOptionLabel("previous", {
        from: "2026-12-09",
        to: "2027-01-22",
      }),
      "vs last 45 days"
    )
    assert.equal(
      forecastCompareOptionLabel("year", "30d"),
      "vs same period last year"
    )
    assert.equal(forecastCompareOptionLabel("none", "30d"), "No comparison")

    assert.equal(
      forecastComparisonWhen("30d", "previous", "renewal"),
      "in renewals collected last 30 days"
    )
    assert.equal(
      forecastComparisonWhen("30d", "previous", "initial"),
      "in new sales collected last 30 days"
    )
    assert.equal(
      forecastComparisonWhen("6m", "previous", "renewal"),
      "in renewals collected last 6 months"
    )
    assert.equal(
      forecastComparisonWhen("30d", "year", "renewal"),
      "in renewals collected same period last year"
    )
    assert.equal(
      forecastComparisonWhen("30d", "year", "initial"),
      "in new sales collected same period last year"
    )
    assert.equal(forecastComparisonWhen("30d", "none", "renewal"), null)
    assert.equal(forecastComparisonWhen("30d", "none", "initial"), null)

    // ForecastViz renders delta when compareWhen is provided and omits it when null.
    const stubRegistry = { direction: () => "up_is_good" }
    const collectedResult = {
      range: { from: "2025-12-09T00:00:00Z", to: "2026-01-08T00:00:00Z" },
      columns: [{ name: "cash", kind: "measure", unit: "money" }],
      rows: [["4000.00"]],
      freshness: [],
    }
    const renewalResult = {
      range: { from: "2026-12-09T00:00:00Z", to: "2027-01-08T00:00:00Z" },
      columns: [{ name: "expected_renewal_revenue", kind: "measure", unit: "money" }],
      rows: [["5200.00"]],
    }
    const renewalPrevHtml = renderToStaticMarkup(
      React.createElement(ForecastViz, {
        result: renewalResult,
        collected: collectedResult,
        compareWhen: forecastComparisonWhen("30d", "previous", "renewal"),
        currency: "USD",
        registry: stubRegistry,
      })
    )
    assert.ok(renewalPrevHtml.includes("data-change"))
    const renewalNoneHtml = renderToStaticMarkup(
      React.createElement(ForecastViz, {
        result: renewalResult,
        collected: collectedResult,
        compareWhen: null,
        currency: "USD",
        registry: stubRegistry,
      })
    )
    assert.equal(renewalNoneHtml.includes("data-change"), false)
  })
})

describe("PSP status labels, Takes new payments gate, and CCBill subaccounts", () => {
  it("computes Healthy / Webhooks off / Read-only / Not configured / Archived status and Takes new payments gate", async () => {
    const {
      builtInVaultStatus,
      pspStatus,
      pspMissingReason,
      isReadOnlyPSP,
      missingPaymentCredentials,
      takesNewPaymentsBlockedReason,
      nmiTokenizationHint,
    } = await ssr.ssrLoadModule("/src/admin/lib/psp-words.ts")

    const nowIso = "2026-12-08T12:00:00Z"
    const baseFreshness = {
      psp_id: "psp_1",
      key: "psp",
      rail: "nmi",
      current: true,
      has_data: false,
      known_through: null,
      source: "none",
      cause: "",
      severity: "info",
      awaiting: [],
    }

    const healthyNmiOff = {
      id: "psp_nmi_ok",
      key: "nmi-direct",
      rail: "nmi",
      environment: "live",
      archived: false,
      takes_new_payments: false,
      open_obligations: 0,
      armed: true,
      status: "active",
      status_reason: null,
      freshness: baseFreshness,
      gateway_id: "579145",
      credentials: {
        security_key: { configured: true, required: true, validated_at: nowIso },
        webhook_signing_secret: { configured: false, required: false, validated_at: null },
      },
      revision: 2,
    }
    assert.deepEqual(pspStatus(healthyNmiOff), { label: "Webhooks off", tone: "held" })
    assert.deepEqual(builtInVaultStatus(healthyNmiOff), {
      label: "Existing cards only",
      reason: "Tokenization key not set: cannot vault new cards in browser",
      tone: "held",
    })
    assert.deepEqual(missingPaymentCredentials(healthyNmiOff), [])
    assert.equal(takesNewPaymentsBlockedReason(healthyNmiOff), undefined)
    assert.ok(nmiTokenizationHint(healthyNmiOff)?.includes("Tokenization key not set"))

    const fullyConfiguredNmi = {
      ...healthyNmiOff,
      tokenization_key: "pub_tok_123",
      credentials: {
        ...healthyNmiOff.credentials,
        webhook_signing_secret: { configured: true, required: false, validated_at: null },
      },
    }
    assert.deepEqual(pspStatus(fullyConfiguredNmi), { label: "Healthy", tone: "settled" })
    assert.deepEqual(builtInVaultStatus(fullyConfiguredNmi), { label: "Active", tone: "settled" })
    assert.equal(nmiTokenizationHint(fullyConfiguredNmi), undefined)

    // Archived PSP with open obligations or catching_up freshness stays Archived, never Catching up or Draining.
    assert.deepEqual(
      pspStatus({
        ...healthyNmiOff,
        archived: true,
        status: "archived",
        open_obligations: 4,
        freshness: { ...baseFreshness, cause: "catching_up", current: false },
      }),
      {
        label: "Archived",
        reason: "Historical only: reads and writes are paused.",
        tone: "muted",
      }
    )

    const ccbillReadOnly = {
      id: "psp_ccb_ro",
      key: "ccbill-ro",
      rail: "ccbill",
      environment: "live",
      archived: false,
      takes_new_payments: false,
      open_obligations: 0,
      armed: false,
      status: "not_configured",
      status_reason: "salt",
      freshness: { ...baseFreshness, rail: "ccbill" },
      client_accnum: "945280",
      subaccounts: [
        { subaccount: "0000", default: true, salt_configured: false },
        { subaccount: "0001", default: false, salt_configured: false },
      ],
      credentials: {
        datalink_username: { configured: true, required: false, validated_at: nowIso },
        datalink_password: { configured: true, required: false, validated_at: nowIso },
        webhook_token: { configured: false, required: false, validated_at: null },
      },
      revision: 3,
    }
    assert.equal(isReadOnlyPSP(ccbillReadOnly), true)
    assert.deepEqual(pspStatus(ccbillReadOnly), {
      label: "Sync only",
      reason: "Missing Salt (0000) for checkout",
      tone: "muted",
    })
    assert.deepEqual(missingPaymentCredentials(ccbillReadOnly), ["salt"])
    assert.equal(
      takesNewPaymentsBlockedReason(ccbillReadOnly),
      "Configure Salt to take new payments."
    )

    const ccbillRefused = {
      ...ccbillReadOnly,
      freshness: { ...ccbillReadOnly.freshness, cause: "credentials_refused" },
    }
    assert.equal(isReadOnlyPSP(ccbillRefused), false)
    assert.deepEqual(pspStatus(ccbillRefused), {
      label: "Not configured",
      reason: undefined,
      tone: "held",
    })

    const nmiUnconfigured = {
      ...healthyNmiOff,
      armed: false,
      status: "not_configured",
      status_reason: "security_key",
      credentials: {
        security_key: { configured: false, required: true, validated_at: null },
        webhook_signing_secret: { configured: false, required: false, validated_at: null },
      },
    }
    assert.deepEqual(pspStatus(nmiUnconfigured), {
      label: "Not configured",
      reason: undefined,
      tone: "held",
    })
    assert.deepEqual(builtInVaultStatus(nmiUnconfigured), {
      label: "Not configured",
      tone: "held",
    })
    assert.deepEqual(
      builtInVaultStatus({ ...healthyNmiOff, archived: true, status: "archived" }),
      { label: "Archived", tone: "muted" }
    )
    assert.deepEqual(
      builtInVaultStatus({ ...healthyNmiOff, status: "credentials_rejected" }),
      { label: "Credentials rejected", tone: "held" }
    )
    assert.equal(pspMissingReason(nmiUnconfigured), "Security key not set")
    assert.equal(
      takesNewPaymentsBlockedReason(nmiUnconfigured),
      "Configure Security key to take new payments."
    )
    assert.deepEqual(
      pspStatus({ ...nmiUnconfigured, status_reason: "its settings do not resolve" }),
      {
        label: "Not configured",
        reason: "its settings do not resolve",
        tone: "held",
      }
    )

    assert.equal(
      takesNewPaymentsBlockedReason({
        ...healthyNmiOff,
        rail: "stripe",
        gateway_id: undefined,
        account_id: "acct_123",
        status: "not_configured",
        status_reason: "secret_key",
        credentials: {
          secret_key: { configured: false, required: true, validated_at: null },
          webhook_signing_secret: { configured: true, required: true, validated_at: null },
        },
      }),
      "Configure Secret key to take new payments."
    )
    assert.equal(
      takesNewPaymentsBlockedReason({
        ...healthyNmiOff,
        rail: "solana",
        environment: "devnet",
        gateway_id: undefined,
        treasury: "",
        credentials: {},
      }),
      "Configure Treasury wallet to take new payments."
    )
    assert.equal(
      takesNewPaymentsBlockedReason({
        ...healthyNmiOff,
        status: "credentials_rejected",
        status_reason: "provider refused key",
      }),
      "Update rejected credentials to take new payments."
    )
  })

  it("manages consolidated CCBill subaccounts with optional per-subaccount Salt, default selection, and account subtitle", async () => {
    const modelMod = await ssr.ssrLoadModule(
      "/src/admin/pages/settings/psp-model.ts"
    )
    const wordsMod = await ssr.ssrLoadModule("/src/admin/lib/psp-words.ts")
    const {
      emptyCCBillSubaccounts,
      ccbillDraftSaltConfigured,
      ccbillSubaccountDraftsFromPSP,
      ccbillSubaccountsValid,
      ccbillSubaccountsDirty,
      buildCCBillSubaccountParams,
    } = modelMod

    assert.deepEqual(
      wordsMod.pspAccount({
        rail: "ccbill",
        client_accnum: "945280",
        subaccounts: [{ subaccount: "0000", default: true, salt_configured: true }],
      }),
      { text: "Account 945280 · Subaccount 0000" }
    )
    assert.deepEqual(
      wordsMod.pspAccount({
        rail: "ccbill",
        client_accnum: "945280",
        subaccounts: [
          { subaccount: "0000", default: true, salt_configured: true },
          { subaccount: "0001", default: false, salt_configured: false },
        ],
      }),
      { text: "Account 945280 · Subaccounts 0000, 0001" }
    )

    const initial = emptyCCBillSubaccounts()
    assert.equal(initial.length, 1)
    assert.equal(initial[0].isDefault, true)
    assert.equal(ccbillSubaccountsValid(initial), false)
    assert.equal(
      ccbillSubaccountsValid([
        { id: "a", subaccount: "0000", isDefault: true, salt: "", clearSalt: false, saltConfigured: false },
        { id: "b", subaccount: "0000", isDefault: false, salt: "", clearSalt: false, saltConfigured: false },
      ]),
      false
    )
    assert.equal(
      ccbillSubaccountsValid([
        { id: "a", subaccount: "00ab", isDefault: true, salt: "", clearSalt: false, saltConfigured: false },
      ]),
      false
    )
    assert.equal(
      ccbillSubaccountsValid([
        { id: "a", subaccount: "0000", isDefault: true, salt: "", clearSalt: false, saltConfigured: false },
        { id: "b", subaccount: "0001", isDefault: false, salt: "s1", clearSalt: false, saltConfigured: false },
      ]),
      true
    )

    const existingSubaccounts = [
      { subaccount: "0000", default: true, salt_configured: true },
      { subaccount: "0001", default: false, salt_configured: false },
    ]
    const drafts = ccbillSubaccountDraftsFromPSP(existingSubaccounts)
    assert.equal(ccbillSubaccountsDirty(existingSubaccounts, drafts), false)
    assert.deepEqual(buildCCBillSubaccountParams(drafts), [
      { subaccount: "0000", default: true },
      { subaccount: "0001" },
    ])

    const edited = [
      { ...drafts[0], isDefault: false, clearSalt: true },
      { ...drafts[1], isDefault: true, salt: "new-salt-0001" },
    ]
    assert.equal(ccbillSubaccountsDirty(existingSubaccounts, edited), true)
    assert.deepEqual(buildCCBillSubaccountParams(edited), [
      { subaccount: "0000", clear_salt: true },
      { subaccount: "0001", default: true, salt: "new-salt-0001" },
    ])

    assert.equal(ccbillDraftSaltConfigured(drafts[0]), true)
    const renamed = [
      { ...drafts[0], subaccount: "0002", clearSalt: true },
      drafts[1],
    ]
    assert.equal(ccbillDraftSaltConfigured(renamed[0]), false)
    assert.deepEqual(buildCCBillSubaccountParams(renamed), [
      { subaccount: "0002", default: true },
      { subaccount: "0001" },
    ])
  })

  it("gates Connections readStatusText/hasReadProgress, Dunning pause summaries, book import labels, and exchange access gating", async () => {
    const connMod = await ssr.ssrLoadModule(
      "/src/admin/pages/ops/connections-model.ts"
    )
    const dunningMod = await ssr.ssrLoadModule(
      "/src/admin/pages/subscriptions/dunning.ts"
    )
    const importsMod = await ssr.ssrLoadModule(
      "/src/admin/pages/imports/shared.tsx"
    )
    const clientMod = await ssr.ssrLoadModule(
      "/src/admin/lib/api/client.ts"
    )
    const apiMod = await ssr.ssrLoadModule("/src/admin/lib/api/index.ts")
    const queriesMod = await ssr.ssrLoadModule("/src/admin/lib/queries.ts")

    const baseConnection = {
      psp: {
        id: "psp_1",
        key: "solana-main",
        rail: "solana",
        status: "active",
        archived: false,
        freshness: {
          current: true,
          last_read_at: null,
          known_through: null,
          failing_since: null,
          cause: "",
        },
      },
      webhooks: { last_received_at: null, errors: 0, errors_since: "" },
      reads: { queued: 0 },
      active_subscriptions: 0,
    }
    const baseRead = {
      psp: baseConnection.psp,
      readable: false,
      catch_up: { read: 0, total: 0, queued: 0, next_at: null, finishes_at: null },
      daily_read: { through: null, next_at: null, transactions: null },
    }

    // Never-read Solana never renders "Up to date" and shows unsupported notice.
    assert.equal(connMod.readStatusText(baseConnection, baseRead), "Nothing read yet")
    assert.equal(connMod.hasReadProgress(baseConnection, baseRead), false)

    // Mid-catch-up Mobius never renders "Up to date".
    const mobiusConn = {
      ...baseConnection,
      psp: {
        ...baseConnection.psp,
        key: "mobius",
        rail: "nmi",
        freshness: {
          current: true,
          last_read_at: "2026-12-10T07:50:00Z",
          known_through: "2026-12-10T08:00:00Z",
          failing_since: null,
          cause: "",
        },
      },
      reads: { queued: 5467 },
    }
    const mobiusRead = {
      ...baseRead,
      readable: true,
      catch_up: { read: 30651, total: 38169, queued: 5467, next_at: null, finishes_at: null },
    }
    assert.equal(connMod.readStatusText(mobiusConn, mobiusRead), "Catching up")
    assert.equal(connMod.hasReadProgress(mobiusConn, mobiusRead), true)

    // Non-readable rail with actual read progress / queued reads shows progress instead of unsupported notice.
    const ccbillConn = {
      ...mobiusConn,
      psp: { ...mobiusConn.psp, key: "ccbill-main", rail: "ccbill" },
      reads: { queued: 37 },
    }
    const ccbillRead = {
      ...baseRead,
      readable: false,
      catch_up: { read: 0, total: 0, queued: 37, next_at: null, finishes_at: null },
    }
    assert.equal(connMod.readStatusText(ccbillConn, ccbillRead), "Reads queued")
    assert.equal(connMod.hasReadProgress(ccbillConn, ccbillRead), true)

    // Healthy caught-up PSP with zero queued reads renders "Up to date".
    const healthyConn = { ...mobiusConn, reads: { queued: 0 } }
    const healthyRead = {
      ...baseRead,
      readable: true,
      catch_up: { read: 100, total: 100, queued: 0, next_at: null, finishes_at: null },
    }
    assert.equal(connMod.readStatusText(healthyConn, healthyRead), "Up to date")

    // Unified connectionState matches pspStatus ("Webhooks off" / "Healthy").
    const mobiusWebhookOffConn = {
      ...mobiusConn,
      psp: {
        ...mobiusConn.psp,
        credentials: {
          security_key: { configured: true, required: true, validated_at: null },
          webhook_signing_secret: { configured: false, required: false, validated_at: null },
        },
      },
    }
    assert.deepEqual(connMod.connectionState(mobiusWebhookOffConn), {
      label: "Webhooks off",
      detail: "Webhook signing secret not set",
      tone: "held",
    })
    // Webhooks off surfaces consistently with Settings even while freshness.cause is catching_up.
    const mobiusCatchingUpWebhookOffConn = {
      ...mobiusWebhookOffConn,
      psp: {
        ...mobiusWebhookOffConn.psp,
        freshness: {
          ...mobiusWebhookOffConn.psp.freshness,
          current: false,
          cause: "catching_up",
          known_through: "2026-12-09T00:00:00Z",
        },
      },
    }
    assert.deepEqual(connMod.connectionState(mobiusCatchingUpWebhookOffConn), {
      label: "Webhooks off",
      detail: "Webhook signing secret not set",
      tone: "held",
    })
    // When webhooks are configured, catching_up still shows Catching up.
    const mobiusCatchingUpConn = {
      ...mobiusConn,
      psp: {
        ...mobiusConn.psp,
        freshness: {
          ...mobiusConn.psp.freshness,
          current: false,
          cause: "catching_up",
          known_through: null,
        },
      },
    }
    assert.deepEqual(connMod.connectionState(mobiusCatchingUpConn), {
      label: "Catching up",
      detail: "Reading provider history.",
      tone: "muted",
    })
    assert.deepEqual(connMod.connectionState(baseConnection), {
      label: "Healthy",
      tone: "settled",
    })

    // Stalled / paused catch-up detection when finishes_at is null (done_recently === 0).
    const nowMs = Date.parse("2026-12-10T12:00:00Z")
    assert.equal(connMod.isCatchUpStalled(mobiusRead, nowMs), true)
    assert.match(connMod.catchUpText(mobiusRead, nowMs), /stalled \(0 read in the last hour\)/)
    const pausedRead = {
      ...mobiusRead,
      catch_up: { ...mobiusRead.catch_up, next_at: "2026-12-10T13:00:00Z" },
    }
    assert.equal(connMod.isCatchUpStalled(pausedRead, nowMs), false)
    assert.match(connMod.catchUpText(pausedRead, nowMs), /paused until/)
    assert.equal(connMod.isCatchUpStalled(healthyRead, nowMs), false)

    // Live-scoped catch-up text renders accurate ETA for CCBill (380/418) and Mobius (750/3,100).
    const ccbillLiveRead = {
      ...baseRead,
      readable: true,
      catch_up: {
        read: 380,
        total: 418,
        queued: 38,
        next_at: null,
        finishes_at: "2026-12-10T12:06:00Z",
      },
    }
    assert.equal(
      connMod.catchUpText(ccbillLiveRead, nowMs),
      "380 of 418 subscriptions read · about 6 min left"
    )
    const mobiusLiveRead = {
      ...baseRead,
      readable: true,
      catch_up: {
        read: 750,
        total: 3100,
        queued: 2350,
        next_at: null,
        finishes_at: "2026-12-10T15:08:00Z",
      },
    }
    assert.equal(
      connMod.catchUpText(mobiusLiveRead, nowMs),
      "750 of 3,100 subscriptions read · about 3 h 8 min left"
    )

    // Connections Card vaults status stays in sync with Settings -> Payment providers via builtInVaultStatus.
    const nmiNoTokPsp = {
      ...mobiusConn.psp,
      rail: "nmi",
      status: "active",
      archived: false,
      tokenization_key: "",
      credentials: {
        security_key: { configured: true, required: true, validated_at: null },
      },
    }
    const nmiWithTokPsp = {
      ...nmiNoTokPsp,
      tokenization_key: "tok_live_abc",
    }
    assert.deepEqual(
      connMod.cardVaultRowStatus(
        { built_in: true, archived: false, payment_methods_count: 142 },
        nmiNoTokPsp
      ),
      {
        label: "Existing cards only",
        reason: "Tokenization key not set: cannot vault new cards in browser",
        tone: "held",
      }
    )
    assert.deepEqual(
      connMod.cardVaultRowStatus(
        { built_in: true, archived: false, payment_methods_count: 0 },
        nmiNoTokPsp
      ),
      {
        label: "Existing cards only",
        reason: "Tokenization key not set: cannot vault new cards in browser",
        tone: "held",
      }
    )
    assert.deepEqual(
      connMod.cardVaultRowStatus(
        { built_in: true, archived: false, payment_methods_count: 142 },
        nmiWithTokPsp
      ),
      { label: "Active", tone: "settled" }
    )
    assert.equal(
      connMod.cardVaultRowStatus(
        { built_in: true, archived: false, payment_methods_count: 0 },
        nmiWithTokPsp
      ),
      null
    )
    assert.deepEqual(
      connMod.cardVaultRowStatus(
        { built_in: true, archived: true, payment_methods_count: 5 },
        nmiWithTokPsp
      ),
      { label: "Archived", tone: "muted" }
    )
    assert.deepEqual(
      connMod.cardVaultRowStatus(
        { built_in: false, archived: false, payment_methods_count: 10 },
        undefined
      ),
      { label: "Active", tone: "settled" }
    )
    assert.equal(
      connMod.cardVaultRowStatus(
        { built_in: false, archived: false, payment_methods_count: 0 },
        undefined
      ),
      null
    )

    // Invoice origin labels distinguish imported and provider-collected merchant invoices.
    const invoicesMod = await ssr.ssrLoadModule("/src/admin/pages/invoices/index.tsx")
    assert.equal(
      invoicesMod.invoiceOriginLabel({
        origin: "merchant",
        source: { kind: "import_payment", key: "tx_1" },
        collection_owner: "engine",
      }),
      "Imported"
    )
    assert.equal(
      invoicesMod.invoiceOriginLabel({
        origin: "merchant",
        source: null,
        collection_owner: "provider",
      }),
      "Provider"
    )
    assert.equal(
      invoicesMod.invoiceOriginLabel({
        origin: "merchant",
        source: null,
        collection_owner: "engine",
      }),
      "Created by you"
    )
    assert.equal(
      invoicesMod.invoiceOriginLabel({
        origin: "subscription",
        source: null,
        collection_owner: "provider",
      }),
      "Subscription"
    )

    // Incident triage breakdown separates needs_person from low-severity orphans and categories.
    const incidentsModelMod = await ssr.ssrLoadModule("/src/admin/pages/incidents/model.ts")
    const triage = incidentsModelMod.parseIncidentTriage({
      columns: [
        { name: "incident_type", type: "string" },
        { name: "needs_person", type: "string" },
        { name: "severity", type: "string" },
        { name: "open_incidents", type: "number" },
      ],
      rows: [
        ["orphan.unplaced", "false", "low", 48],
        ["drift.duplicate_billing", "true", "high", 2],
        ["hold.breaker", "true", "critical", 1],
      ],
    })
    assert.equal(triage.total, 51)
    assert.equal(triage.needsPerson, 3)
    assert.equal(triage.repairing, 48)
    assert.equal(triage.lowSeverityOrphans, 48)
    assert.equal(triage.driftCount, 2)
    assert.equal(
      incidentsModelMod.openIncidentsSubtitle(triage),
      "3 need a person · 48 low-sev orphans"
    )

    // Dunning pause summaries surface total-attempts convention and pause state.
    assert.equal(
      dunningMod.dunningSummary({
        paused: true,
        pause_reason: "provider_writes_disabled",
        invoice_id: "in_1",
        attempts: 1,
        retries_left: 3,
        next_retry_at: "2026-12-09T12:00:00Z",
        final_retry_at: null,
        waiting_for_new_card: false,
        last_failure_reason: null,
        amount: "23",
        currency: "USD",
        resumed: true,
      }),
      "Attempt 2 of 5 · Paused (read-only mode)"
    )
    assert.match(
      dunningMod.dunningPauseDescription("provider_writes_disabled"),
      /provider writes are disabled/
    )

    // Book import label helper.
    assert.equal(importsMod.isBookImport({ psp: importsMod.ZERO_PSP_ID }), true)
    assert.equal(importsMod.pspKey(new Map(), importsMod.ZERO_PSP_ID), "Book import")
    assert.equal(importsMod.isBookImport({ psp: "psp_1" }), false)

    // Exchange-configured client without merchant disables adminQueries.access().
    const authStub = { authFetch: async () => new Response("{}") }
    const unreadyClient = clientMod.createAdminClient({
      baseUrl: "/v1",
      auth: authStub,
      exchange: { resource: "https://example.invalid", scope: "openrails:merchant" },
    })
    assert.equal(unreadyClient.canAuthenticate, false)
    const unreadyQueries = queriesMod.createQueries(
      unreadyClient,
      apiMod.createAdminAPI(unreadyClient)
    )
    assert.equal(unreadyQueries.adminQueries.access().enabled, false)

    const readyClient = clientMod.createAdminClient({
      baseUrl: "/v1",
      auth: { ...authStub, resourceFetch: async () => new Response("{}") },
      merchant: { id: "mch_1", slug: "shop" },
      exchange: { resource: "https://example.invalid", scope: "openrails:merchant" },
    })
    assert.equal(readyClient.canAuthenticate, true)
    const readyQueries = queriesMod.createQueries(
      readyClient,
      apiMod.createAdminAPI(readyClient)
    )
    assert.equal(readyQueries.adminQueries.access().enabled, true)
  })
})

describe("Dashboard Reports, Range URL sync, and Net expansion copy", () => {
  it("snaps monthly renewals queries to full calendar months and resolves revenue product names", async () => {
    const reportsModel = await ssr.ssrLoadModule(
      "/src/admin/pages/dashboard/reports-model.ts"
    )
    const rangeMod = await ssr.ssrLoadModule(
      "/src/admin/pages/dashboard/range.ts"
    )
    const namesMod = await ssr.ssrLoadModule(
      "/src/admin/pages/dashboard/names.ts"
    )

    // 30d ending Dec 10 snaps to Nov 1 .. Dec 31 so Nov isn't truncated and Dec isn't annualized.
    const dec10 = new Date("2026-12-10T15:00:00Z")
    assert.deepEqual(
      reportsModel.monthlyRange({ preset: "30d" }, undefined, dec10, "UTC"),
      { from: "2026-11-01", to: "2026-12-31" }
    )
    assert.deepEqual(
      reportsModel.monthlyRange(
        { from: "2026-05-31", to: "2026-06-05" },
        undefined,
        dec10,
        "UTC"
      ),
      { from: "2026-05-01", to: "2026-06-30" }
    )
    assert.deepEqual(
      reportsModel.monthlyRange(
        { from: "2024-02-10", to: "2024-02-15" },
        undefined,
        dec10,
        "UTC"
      ),
      { from: "2024-02-01", to: "2024-02-29" }
    )
    assert.equal(reportsModel.isCurrentMonth("2026-12", "UTC", dec10), true)
    assert.equal(reportsModel.isCurrentMonth("2026-11", "UTC", dec10), false)

    // Revenue product name lookup prefers catalog display_name, then offered metrics product, then raw id.
    assert.equal(
      reportsModel.revenueProductName(
        "prod_abc",
        [{ id: "prod_abc", key: "premium", display_name: "Premium" }],
        []
      ),
      "Premium"
    )
    assert.equal(
      reportsModel.revenueProductName(
        "prod_key_only",
        [{ id: "prod_key_only", key: "premium-legacy", display_name: "" }],
        []
      ),
      "premium-legacy"
    )
    assert.equal(
      reportsModel.revenueProductName("prod_abc", [], [
        { id: "tier_main", name: "Premium", archived: false, product_ids: ["prod_abc"] },
      ]),
      "Premium"
    )
    assert.equal(
      reportsModel.revenueProductName("prod_unknown", [], []),
      "prod_unknown"
    )
    assert.equal(reportsModel.revenueProductName(null, [], []), "—")

    // ?range= deep-link parsing accepts both standard presets and valid relative spans like 90d.
    assert.deepEqual(
      rangeMod.rangeFromParams(new URLSearchParams("range=90d")),
      { preset: "90d" }
    )
    assert.deepEqual(
      rangeMod.rangeFromParams(new URLSearchParams("range=3m")),
      { preset: "3m" }
    )
    assert.deepEqual(
      rangeMod.rangeFromParams(new URLSearchParams("range=1y")),
      { preset: "1y" }
    )
    assert.deepEqual(
      rangeMod.rangeFromParams(new URLSearchParams("range=0d")),
      { preset: "30d" }
    )
    assert.deepEqual(
      rangeMod.rangeFromParams(new URLSearchParams("range=bogus")),
      { preset: "30d" }
    )

    // Net expansion label and tooltip copy clarify multi-subscription changes.
    assert.equal(namesMod.MEASURE_NAMES.net_expansion_mrr, "Net expansion MRR")
    const info = tileInfo(
      {
        id: "kpi-net-expansion",
        title: "Net expansion MRR",
        viz: "kpi",
        query: { measures: ["net_expansion_mrr"], range: { last: "30d" } },
        grid: { x: 0, y: 0, w: 3, h: 3 },
        fixed_range: false,
      },
      undefined,
      {
        loaded: true,
        measure: () => undefined,
        dims: () => [],
        direction: () => undefined,
        thresholds: () => [],
        values: () => undefined,
        perProduct: () => false,
        takesCurrency: () => true,
      }
    )
    assert.match(info.what, /added or canceled subscriptions/)
  })

  it("detects trailing incomplete/in-progress periods and splits sparkline and time-series tails cleanly", () => {
    const {
      trailingIncomplete,
      trailingIncompleteIndex,
      prepareSparklineData,
      sparklineDomain,
      splitSeriesTail,
      tailKey,
      inProgressLabel,
    } = trailingIncompleteMod

    const reg = {
      loaded: true,
      measures: [],
      measure: (name) =>
        ({
          mrr: { name: "mrr", class: "snapshot", unit: "money" },
          members: { name: "members", class: "snapshot", unit: "count" },
          cash: { name: "cash", class: "additive", unit: "money" },
          subscriber_movements: {
            name: "subscriber_movements",
            class: "additive",
            unit: "count",
          },
          nrr: { name: "nrr", class: "ratio", unit: "ratio" },
          entry_arpa: { name: "entry_arpa", class: "ratio", unit: "money" },
          net_expansion_mrr: {
            name: "net_expansion_mrr",
            class: "additive",
            unit: "money",
          },
          renewals_due: {
            name: "renewals_due",
            class: "additive",
            unit: "money",
          },
          scheduled_mrr: {
            name: "scheduled_mrr",
            class: "additive",
            unit: "money",
          },
        })[name],
      dims: () => [],
      direction: () => "neutral",
      thresholds: () => [],
      values: () => null,
      perProduct: () => false,
      takesCurrency: () => true,
    }

    const now = new Date("2026-12-12T00:25:00Z")
    const dailyData = [
      { bucket: "Dec 10", bucketISO: "2026-12-10T00:00:00Z", "series-0": 2400 },
      { bucket: "Dec 11", bucketISO: "2026-12-11T00:00:00Z", "series-0": 2600 },
      { bucket: "Dec 12", bucketISO: "2026-12-12T00:00:00Z", "series-0": 0 },
    ]

    // 1. Flow measure (cash) flags today's in-progress UTC day.
    assert.deepEqual(
      trailingIncomplete(dailyData, {
        rangeEnd: "2026-12-13T00:00:00Z",
        grain: "day",
        timeZone: "UTC",
        measures: ["cash"],
        registry: reg,
        now,
      }),
      { index: 2, reason: "in_progress", staleIndex: -1, inProgressIndex: 2 }
    )

    // 2. Ratio measure (nrr) flags current in-progress week.
    const weeklyData = [
      { bucket: "Nov 30", bucketISO: "2026-11-30T00:00:00Z", "series-0": 1.02 },
      { bucket: "Dec 7", bucketISO: "2026-12-07T00:00:00Z", "series-0": 0.1 },
    ]
    assert.equal(
      trailingIncompleteIndex(weeklyData, {
        rangeEnd: "2026-12-13T00:00:00Z",
        grain: "week",
        timeZone: "UTC",
        measures: ["nrr"],
        registry: reg,
        now,
      }),
      1
    )

    // 3. Monthly flow (net_expansion_mrr) flags current in-progress UTC month.
    const monthlyData = [
      { bucket: "Oct 2026", bucketISO: "2026-10-01T00:00:00Z", "series-0": 500 },
      { bucket: "Nov 2026", bucketISO: "2026-11-01T00:00:00Z", "series-0": 620 },
      { bucket: "Dec 2026", bucketISO: "2026-12-01T00:00:00Z", "series-0": 40 },
    ]
    assert.equal(
      trailingIncompleteIndex(monthlyData, {
        rangeEnd: "2026-12-13T00:00:00Z",
        grain: "month",
        timeZone: "UTC",
        measures: ["net_expansion_mrr"],
        registry: reg,
        now,
      }),
      2
    )

    // 4. Historical completed ranges never flag in-progress buckets.
    const novData = [
      { bucket: "Nov 29", bucketISO: "2026-11-29T00:00:00Z", "series-0": 2100 },
      { bucket: "Nov 30", bucketISO: "2026-11-30T00:00:00Z", "series-0": 2300 },
    ]
    assert.equal(
      trailingIncompleteIndex(novData, {
        rangeEnd: "2026-12-01T00:00:00Z",
        grain: "day",
        timeZone: "UTC",
        measures: ["cash"],
        registry: reg,
        now,
      }),
      -1
    )
    // Historical weekly range ending Nov 30 stays solid even on Dec 3 (same calendar week as Nov 30).
    assert.equal(
      trailingIncompleteIndex(
        [
          { bucket: "Nov 23", bucketISO: "2026-11-23T00:00:00Z", "series-0": 90 },
          { bucket: "Nov 30", bucketISO: "2026-11-30T00:00:00Z", "series-0": 15 },
        ],
        {
          rangeEnd: "2026-12-01T00:00:00Z",
          grain: "week",
          timeZone: "UTC",
          measures: ["cash"],
          registry: reg,
          now: new Date("2026-12-03T12:00:00Z"),
        }
      ),
      -1
    )

    // 5. Forecast charts (explicit isForecast OR forecast measures) are NEVER flagged.
    const forecastData = [
      { bucket: "Dec 12", bucketISO: "2026-12-12T00:00:00Z", "series-0": 1200 },
      { bucket: "Dec 13", bucketISO: "2026-12-13T00:00:00Z", "series-0": 1500 },
      { bucket: "Dec 14", bucketISO: "2026-12-14T00:00:00Z", "series-0": 900 },
    ]
    assert.equal(
      trailingIncompleteIndex(forecastData, {
        rangeEnd: "2027-01-11T00:00:00Z",
        grain: "day",
        timeZone: "UTC",
        measures: ["renewals_due"],
        registry: reg,
        now,
      }),
      -1
    )
    assert.equal(
      trailingIncompleteIndex(forecastData, {
        rangeEnd: "2027-01-11T00:00:00Z",
        grain: "day",
        timeZone: "UTC",
        measures: ["scheduled_mrr"],
        registry: reg,
        isForecast: true,
        now,
      }),
      -1
    )

    // 6. Snapshot measures (mrr, members) stay solid for today when synced,
    //    and only flag trailing buckets when incompleteFrom marks them stale.
    assert.equal(
      trailingIncompleteIndex(dailyData, {
        rangeEnd: "2026-12-13T00:00:00Z",
        grain: "day",
        timeZone: "UTC",
        measures: ["mrr"],
        registry: reg,
        now,
      }),
      -1
    )
    assert.deepEqual(
      trailingIncomplete(dailyData, {
        incompleteFrom: "2026-12-11T06:00:00Z",
        rangeEnd: "2026-12-13T00:00:00Z",
        grain: "day",
        timeZone: "UTC",
        measures: ["mrr"],
        registry: reg,
        now,
      }),
      { index: 1, reason: "stale", staleIndex: 1, inProgressIndex: -1 }
    )

    // 7. Accounting timezone respects local calendar day boundary.
    assert.equal(
      trailingIncompleteIndex(
        [
          { bucket: "Dec 10", bucketISO: "2026-12-10T05:00:00Z", "series-0": 100 },
          { bucket: "Dec 11", bucketISO: "2026-12-11T05:00:00Z", "series-0": 80 },
        ],
        {
          rangeEnd: "2026-12-12T05:00:00Z",
          grain: "day",
          timeZone: "America/New_York",
          measures: ["cash"],
          registry: reg,
          now: new Date("2026-12-12T03:00:00Z"), // 22:00 EST on Dec 11
        }
      ),
      1
    )

    // 8. prepareSparklineData holds last complete value horizontally for flows
    //    and keeps Y-axis domain unpoisoned by $0 incomplete day.
    const sparkInput = [
      { bucket: "Dec 9", bucketISO: "2026-12-09T00:00:00Z", "series-0": 2000 },
      { bucket: "Dec 10", bucketISO: "2026-12-10T00:00:00Z", "series-0": 3000 },
      { bucket: "Dec 11", bucketISO: "2026-12-11T00:00:00Z", "series-0": 2600 },
      { bucket: "Dec 12", bucketISO: "2026-12-12T00:00:00Z", "series-0": 0 },
    ]
    const preparedFlow = prepareSparklineData(
      sparkInput,
      [{ key: "series-0" }],
      3,
      true
    )
    assert.equal(preparedFlow.hasTail, true)
    assert.equal(preparedFlow.data[2]["series-0"], 2600)
    assert.equal(preparedFlow.data[2][tailKey("series-0")], 2600)
    assert.equal(preparedFlow.data[3]["series-0"], null)
    assert.equal(
      preparedFlow.data[3][tailKey("series-0")],
      2600,
      "flow sparkline tail must hold last complete value flat rather than plunging to 0"
    )
    const domain = sparklineDomain(
      preparedFlow.data,
      ["series-0", tailKey("series-0")],
      false
    )
    assert.deepEqual(domain, [1900, 3100])

    // Stale snapshot sparkline with projected values preserves projected tail;
    // nulled stale snapshot holds anchor horizontally.
    const projectedSnap = prepareSparklineData(
      [
        { bucket: "Dec 10", "series-0": 1500 },
        { bucket: "Dec 11", "series-0": 1490 },
        { bucket: "Dec 12", "series-0": 1475 },
      ],
      [{ key: "series-0" }],
      1,
      false
    )
    assert.equal(projectedSnap.data[0][tailKey("series-0")], 1500)
    assert.equal(projectedSnap.data[1]["series-0"], null)
    assert.equal(projectedSnap.data[1][tailKey("series-0")], 1490)
    assert.equal(projectedSnap.data[2][tailKey("series-0")], 1475)

    // 9. splitSeriesTail preserves exact wire cells and bridges across interior nulls for ratios.
    const split = splitSeriesTail(
      [
        { bucket: "W1", "series-0": 0.95, "series-0:exact": 0.95 },
        { bucket: "W2", "series-0": null, "series-0:exact": null },
        { bucket: "W3", "series-0": 0.2, "series-0:exact": 0.2 },
      ],
      [{ key: "series-0", connectNulls: true }],
      2
    )
    assert.equal(split[0][tailKey("series-0")], 0.95)
    assert.equal(split[1][tailKey("series-0")], null)
    assert.equal(split[2]["series-0"], null)
    assert.equal(split[2][tailKey("series-0")], 0.2)
    assert.equal(split[2]["series-0:exact"], 0.2)

    // 10. MetricTooltip deduplicates bridge point and labels in-progress tail accurately.
    const tipConfig = { "series-0": { label: "Cash", color: "var(--chart-1)" } }
    const tipSeries = [
      {
        key: "series-0",
        label: "Cash",
        measure: "cash",
        dimensions: [],
        unit: "money",
        currency: "USD",
      },
    ]
    const bridgeTipHtml = renderToStaticMarkup(
      React.createElement(
        ChartContainer,
        { config: tipConfig },
        React.createElement(MetricTooltip, {
          active: true,
          label: "Dec 11",
          series: tipSeries,
          inProgressBucketFromMs: Date.parse("2026-12-12T00:00:00Z"),
          grain: "day",
          payload: [
            {
              name: "series-0",
              dataKey: "series-0",
              value: 2600,
              color: "var(--chart-1)",
              payload: {
                bucketISO: "2026-12-11T00:00:00Z",
                "series-0:exact": "2600.00",
              },
            },
            {
              name: tailKey("series-0"),
              dataKey: tailKey("series-0"),
              value: 2600,
              color: "var(--muted-foreground)",
              payload: {
                bucketISO: "2026-12-11T00:00:00Z",
                "series-0:exact": "2600.00",
              },
            },
          ],
        })
      )
    )
    assert.equal(
      (bridgeTipHtml.match(/\$2,600\.00/g) ?? []).length,
      1,
      "bridge point tooltip must not duplicate the series row"
    )
    assert.equal(bridgeTipHtml.includes("in progress"), false)

    const tailTipHtml = renderToStaticMarkup(
      React.createElement(
        ChartContainer,
        { config: tipConfig },
        React.createElement(MetricTooltip, {
          active: true,
          label: "Dec 12",
          series: tipSeries,
          inProgressBucketFromMs: Date.parse("2026-12-12T00:00:00Z"),
          grain: "day",
          payload: [
            {
              name: tailKey("series-0"),
              dataKey: tailKey("series-0"),
              value: 0,
              color: "var(--muted-foreground)",
              payload: {
                bucketISO: "2026-12-12T00:00:00Z",
                "series-0:exact": "0.00",
              },
            },
          ],
        })
      )
    )
    assert.ok(tailTipHtml.includes("Cash"))
    assert.ok(tailTipHtml.includes("$0.00"))
    assert.ok(tailTipHtml.includes(inProgressLabel("day")))
    assert.ok(tailTipHtml.includes('data-tooltip-in-progress="true"'))

    // 11. Live SSR checks for KpiViz sparklines and TimeSeriesViz charts using current UTC dates.
    const todayStart = new Date()
    todayStart.setUTCHours(0, 0, 0, 0)
    const yesterdayStart = new Date(todayStart.getTime() - 86_400_000)
    const tomorrowStart = new Date(todayStart.getTime() + 86_400_000)
    const monthStart = new Date(
      Date.UTC(todayStart.getUTCFullYear(), todayStart.getUTCMonth(), 1)
    )
    const prevMonthStart = new Date(
      Date.UTC(todayStart.getUTCFullYear(), todayStart.getUTCMonth() - 1, 1)
    )

    const cashKpiHtml = renderWithServices(
      React.createElement(KpiViz, {
        result: {
          timezone: "UTC",
          range: {
            from: yesterdayStart.toISOString(),
            to: tomorrowStart.toISOString(),
          },
          columns: [
            { name: "currency", kind: "dimension" },
            { name: "cash", kind: "measure", unit: "money" },
          ],
          rows: [["USD", "2600.00"]],
        },
        spark: {
          grain: "day",
          timezone: "UTC",
          range: {
            from: yesterdayStart.toISOString(),
            to: tomorrowStart.toISOString(),
          },
          columns: [
            { name: "time", kind: "time" },
            { name: "currency", kind: "dimension" },
            { name: "cash", kind: "measure", unit: "money" },
          ],
          rows: [
            [yesterdayStart.toISOString(), "USD", "2600.00"],
            [todayStart.toISOString(), "USD", "0.00"],
          ],
        },
        currency: "USD",
        registry: reg,
      })
    )
    assert.ok(
      cashKpiHtml.includes('data-sparkline-incomplete="true"'),
      "cash sparkline including today must mark trailing incomplete segment"
    )

    const mrrKpiHtml = renderWithServices(
      React.createElement(KpiViz, {
        result: {
          timezone: "UTC",
          range: {
            from: yesterdayStart.toISOString(),
            to: tomorrowStart.toISOString(),
          },
          columns: [
            { name: "currency", kind: "dimension" },
            { name: "mrr", kind: "measure", unit: "money" },
          ],
          rows: [["USD", "50000.00"]],
        },
        spark: {
          grain: "day",
          timezone: "UTC",
          range: {
            from: yesterdayStart.toISOString(),
            to: tomorrowStart.toISOString(),
          },
          columns: [
            { name: "time", kind: "time" },
            { name: "currency", kind: "dimension" },
            { name: "mrr", kind: "measure", unit: "money" },
          ],
          rows: [
            [yesterdayStart.toISOString(), "USD", "49500.00"],
            [todayStart.toISOString(), "USD", "50000.00"],
          ],
        },
        currency: "USD",
        registry: reg,
      })
    )
    assert.equal(
      mrrKpiHtml.includes("data-sparkline-incomplete"),
      false,
      "synced snapshot MRR sparkline must stay solid"
    )

    const forecastChartHtml = renderWithServices(
      React.createElement(TimeSeriesViz, {
        viz: "bar",
        isForecast: true,
        result: {
          grain: "day",
          timezone: "UTC",
          range: {
            from: todayStart.toISOString(),
            to: new Date(todayStart.getTime() + 2 * 86_400_000).toISOString(),
          },
          columns: [
            { name: "time", kind: "time" },
            { name: "currency", kind: "dimension" },
            { name: "renewals_due", kind: "measure", unit: "money" },
          ],
          rows: [
            [todayStart.toISOString(), "USD", "1200.00"],
            [tomorrowStart.toISOString(), "USD", "1500.00"],
          ],
        },
        currency: "USD",
        registry: reg,
      })
    )
    assert.equal(
      forecastChartHtml.includes("data-incomplete-from"),
      false,
      "forecast time-series chart must never be shaded as incomplete"
    )

    const monthlyFlowHtml = renderWithServices(
      React.createElement(TimeSeriesViz, {
        viz: "bar",
        result: {
          grain: "month",
          timezone: "UTC",
          range: {
            from: prevMonthStart.toISOString(),
            to: tomorrowStart.toISOString(),
          },
          columns: [
            { name: "time", kind: "time" },
            { name: "currency", kind: "dimension" },
            { name: "net_expansion_mrr", kind: "measure", unit: "money" },
          ],
          rows: [
            [prevMonthStart.toISOString(), "USD", "620.00"],
            [monthStart.toISOString(), "USD", "40.00"],
          ],
        },
        currency: "USD",
        registry: reg,
      })
    )
    assert.ok(
      monthlyFlowHtml.includes(`data-incomplete-from="${monthStart.toISOString()}"`),
      "monthly flow chart containing current month must mark trailing incomplete month"
    )
    assert.equal(
      monthlyFlowHtml.includes("incomplete-hatch-"),
      false,
      "single final incomplete bar must not render a full-height hatched ReferenceArea wall"
    )
  })

  it("verifies #1742 Reports monthly cancellations scope, Payment Health SSR, and bar-chart incomplete tails", async () => {
    const { ReportsPage } = await ssr.ssrLoadModule(
      "/src/admin/pages/dashboard/reports.tsx"
    )
    const { renewalsQuery, churnQuery } = await ssr.ssrLoadModule(
      "/src/admin/pages/dashboard/reports-model.ts"
    )
    const { PaymentHealthPage } = await ssr.ssrLoadModule(
      "/src/admin/pages/payments/health.tsx"
    )
    const { checkQueries, coverageQuery, reasonsQuery } = await ssr.ssrLoadModule(
      "/src/admin/pages/payments/health-model.ts"
    )
    const { TimeSeriesViz, incompleteOverlayMode } = await ssr.ssrLoadModule(
      "/src/admin/pages/dashboard/viz/time-series.tsx"
    )
    const { registry } = await ssr.ssrLoadModule(
      "/src/admin/pages/dashboard/registry.ts"
    )

    const mixedFreshness = [
      {
        psp_id: "psp_mobius",
        key: "mobius",
        rail: "nmi",
        current: true,
        has_data: true,
        known_through: "2026-12-12T00:00:00Z",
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

    // 1. Single final incomplete bucket uses a vertical dashed ReferenceLine ("line"),
    // while multi-bucket stale tails use a subtle background ReferenceArea ("area").
    assert.equal(incompleteOverlayMode(-1, 10), "none")
    assert.equal(incompleteOverlayMode(9, 10), "line")
    assert.equal(incompleteOverlayMode(7, 10), "area")

    const reg = registry({
      measures: [{ name: "cash", class: "additive", unit: "money", dims: [] }],
      dimensions: [],
    })
    const staleBarHtml = renderWithServices(
      React.createElement(TimeSeriesViz, {
        viz: "bar",
        result: {
          grain: "day",
          timezone: "UTC",
          known_through: "2026-12-09T00:00:00Z",
          range: { from: "2026-12-08T00:00:00Z", to: "2026-12-12T00:00:00Z" },
          columns: [
            { name: "time", kind: "time" },
            { name: "currency", kind: "dimension" },
            { name: "cash", kind: "measure", unit: "money" },
          ],
          rows: [
            ["2026-12-08T00:00:00Z", "USD", "1000.00"],
            ["2026-12-09T00:00:00Z", "USD", "1200.00"],
            ["2026-12-10T00:00:00Z", "USD", "900.00"],
            ["2026-12-11T00:00:00Z", "USD", "0.00"],
          ],
        },
        currency: "USD",
        registry: reg,
      })
    )
    assert.ok(staleBarHtml.includes('data-incomplete-from="2026-12-09T00:00:00Z"'))
    assert.ok(staleBarHtml.includes('data-unknown-from="2026-12-09T00:00:00Z"'))

    // 2. Reports > Monthly renewals: Canceled cell has NO ">=" prefix while Renewals paid keeps ">=".
    const range = { from: "2026-11-01", to: "2026-11-30" }
    const reportsHtml = renderWithServices(React.createElement(ReportsPage), {
      pathname: "/admin/billing/reports",
      search: "?tab=subscribers&from=2026-11-01&to=2026-11-30",
      access: { metrics: true, merchant_config: "read" },
      seed: (qc, services) => {
        qc.setQueryData(
          services.adminQueries.metricsPage({
            range: { from: "2026-11-01", to: "2026-11-30" },
            currency: "",
          }).queryKey,
          {
            range: { from: "2026-11-01T00:00:00Z", to: "2026-12-01T00:00:00Z" },
            timezone: "UTC",
            currencies: ["USD"],
            currency: "USD",
            freshness: mixedFreshness,
            products: [],
          }
        )
        qc.setQueryData(
          services.adminQueries.widgetMetrics(
            renewalsQuery(range, range, "UTC")
          ).queryKey,
          {
            range: { from: "2026-11-01T00:00:00Z", to: "2026-12-01T00:00:00Z" },
            timezone: "UTC",
            freshness: mixedFreshness,
            columns: [
              { name: "time", kind: "time" },
              { name: "rebills", kind: "measure", unit: "count" },
            ],
            rows: [["2026-11-01T00:00:00Z", 1420]],
          }
        )
        qc.setQueryData(
          services.adminQueries.widgetMetrics(churnQuery(range, range, "UTC"))
            .queryKey,
          {
            range: { from: "2026-11-01T00:00:00Z", to: "2026-12-01T00:00:00Z" },
            timezone: "UTC",
            freshness: mixedFreshness,
            columns: [
              { name: "time", kind: "time" },
              { name: "cancellations", kind: "measure", unit: "count" },
              { name: "subscriber_churn_rate", kind: "measure", unit: "ratio" },
            ],
            rows: [["2026-11-01T00:00:00Z", 310, 0.082]],
          }
        )
      },
    })
    assert.ok(reportsHtml.includes("Renewals exclude ccbill · churn partial"))
    assert.match(reportsHtml, /data-cell="renewals"[^>]*>≥ 1,420</)
    assert.match(reportsHtml, /data-cell="canceled"[^>]*>310</)
    assert.equal(reportsHtml.includes("≥ 310"), false)

    // 3. PaymentHealthPage: no DataCompletenessBanner, Dunning paused badge in read-only mode,
    // overflow-y-auto on BIN table, formatted webhook count, AVS/CVV & gateway code meanings.
    const scope = { owner: "", last: "30d" }
    const healthHtml = renderWithServices(
      React.createElement(PaymentHealthPage),
      {
        pathname: "/admin/billing/payments/health",
        access: { metrics: true, merchant_config: "read" },
        seed: (qc, services) => {
          qc.setQueryData(services.adminQueries.psps().queryKey, {
            data: [
              {
                id: "psp_mobius",
                key: "mobius",
                rail: "nmi",
                environment: "live",
                archived: false,
                freshness: {
                  current: true,
                  has_data: true,
                  known_through: "2026-12-12T00:00:00Z",
                  awaiting: [],
                },
              },
              {
                id: "psp_ccbill",
                key: "ccbill",
                rail: "ccbill",
                environment: "live",
                archived: false,
                freshness: {
                  current: false,
                  has_data: true,
                  known_through: null,
                  awaiting: [],
                },
              },
            ],
          })
          qc.setQueryData(services.adminQueries.merchantControls().queryKey, {
            writes: "readonly",
          })
          qc.setQueryData(
            services.adminQueries.widgetMetrics(reasonsQuery(scope)).queryKey,
            {
              range: { from: "2026-11-12T00:00:00Z", to: "2026-12-12T00:00:00Z" },
              freshness: mixedFreshness,
              columns: [
                { name: "decline_cause", kind: "dimension" },
                { name: "reason", kind: "dimension" },
                { name: "response_code", kind: "dimension" },
                { name: "attempts", kind: "measure", unit: "count" },
              ],
              rows: [
                ["customer", "incorrect_cvc", "225", 45],
                ["customer", "incorrect_cvc", "201", 12],
              ],
              compare_rows: [
                ["customer", "incorrect_cvc", "225", 30],
                ["customer", "incorrect_cvc", "201", 20],
              ],
            }
          )
          const cq = checkQueries(scope)
          qc.setQueryData(
            services.adminQueries.widgetMetrics(cq.avs).queryKey,
            {
              range: { from: "2026-11-12T00:00:00Z", to: "2026-12-12T00:00:00Z" },
              freshness: mixedFreshness,
              columns: [
                { name: "avs_result", kind: "dimension" },
                { name: "outcome", kind: "dimension" },
                { name: "attempts", kind: "measure", unit: "count" },
              ],
              rows: [["Z", "approved", 120]],
            }
          )
          qc.setQueryData(
            services.adminQueries.widgetMetrics(cq.cvv).queryKey,
            {
              range: { from: "2026-11-12T00:00:00Z", to: "2026-12-12T00:00:00Z" },
              freshness: mixedFreshness,
              columns: [
                { name: "cvv_result", kind: "dimension" },
                { name: "outcome", kind: "dimension" },
                { name: "attempts", kind: "measure", unit: "count" },
              ],
              rows: [["M", "approved", 200]],
            }
          )
          qc.setQueryData(
            services.adminQueries.widgetMetrics(coverageQuery(scope)).queryKey,
            {
              range: { from: "2026-11-12T00:00:00Z", to: "2026-12-12T00:00:00Z" },
              freshness: mixedFreshness,
              columns: [
                { name: "psp", kind: "dimension" },
                { name: "observed_via", kind: "dimension" },
                { name: "attempts", kind: "measure", unit: "count" },
              ],
              rows: [
                ["psp_mobius", "webhook", 4233],
                ["psp_mobius", "pull", 1200],
              ],
            }
          )
        },
      }
    )
    assert.equal(
      healthHtml.includes('data-testid="data-completeness-banner"'),
      false,
      "Payment Health must not render the redundant DataCompletenessBanner"
    )
    assert.ok(healthHtml.includes('data-dunning-paused="true"'))
    assert.ok(healthHtml.includes("Dunning paused (read-only)"))
    assert.ok(healthHtml.includes("max-h-72 overflow-y-auto"))
    assert.ok(healthHtml.includes(">4,233<"))
    assert.ok(healthHtml.includes(">1,200<"))
    assert.ok(healthHtml.includes("ZIP matches (address no match)"))
    assert.ok(healthHtml.includes("Invalid card security code"))
    assert.ok(healthHtml.includes("Do not honor"))
    assert.ok(healthHtml.includes("↑ +15"))
    assert.ok(healthHtml.includes("↓ −8"))
  })

  it("renders Reports with only Revenue and Subscribers & renewals tabs and falls back from ?tab=explore", async () => {
    const { ReportsPage } = await ssr.ssrLoadModule(
      "/src/admin/pages/dashboard/reports.tsx"
    )
    const { recentMonths, revenueCsv } = await ssr.ssrLoadModule(
      "/src/admin/pages/dashboard/reports-model.ts"
    )
    const report = {
      month: recentMonths(13, "UTC")[1],
      timezone: "UTC",
      lines: [
        { currency: "USD", product_id: null, figure: "usage_owed_opening", amount: "3" },
        { currency: "USD", product_id: null, figure: "usage_owed_closing", amount: "1.25" },
      ],
    }
    const csv = revenueCsv(report)
    assert.equal(csv.rows[0][csv.header.indexOf("usage_owed_opening")], "3")
    assert.equal(csv.rows[0][csv.header.indexOf("usage_owed_closing")], "1.25")
    assert.equal(csv.rows[0][csv.header.indexOf("net_revenue")], "0")
    const html = renderWithServices(React.createElement(ReportsPage), {
      pathname: "/admin/billing/reports",
      search: "?tab=explore",
      access: { metrics: true, merchant_config: "update" },
      seed: (qc, services) => {
        qc.setQueryData(
          services.adminQueries.revenueReport(report.month).queryKey,
          report
        )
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
            freshness: [],
            products: [],
          }
        )
      },
    })
    assert.ok(html.includes(">Revenue<"))
    assert.ok(html.includes(">Subscribers &amp; renewals<"))
    assert.equal(html.includes(">Explore<"), false)
    assert.equal(html.includes("data-save-to-dashboard"), false)
    assert.ok(html.includes("Monthly revenue report"))
    assert.ok(html.includes("Opening usage owed"))
    assert.ok(html.includes("Closing usage owed"))
    assert.match(html, /data-revenue-total="USD"[^>]*>.*?\$3\.00.*?\$1\.25/)
  })

  it("keeps Incidents gauges and triage pills consistent, preserves null 30d charges, and clarifies nmi_schedule_pause copy", async () => {
    const incidentsModel = await ssr.ssrLoadModule(
      "/src/admin/pages/incidents/model.ts"
    )
    assert.ok(
      incidentsModel.INCIDENT_TRIAGE_QUERY.by.includes("incident_group"),
      "INCIDENT_TRIAGE_QUERY must group by incident_group so gauges and pills share one snapshot"
    )
    const triage = incidentsModel.parseIncidentTriage({
      columns: [
        { name: "incident_group", kind: "dimension" },
        { name: "incident_type", kind: "dimension" },
        { name: "needs_person", kind: "dimension" },
        { name: "severity", kind: "dimension" },
        { name: "open_incidents", kind: "measure" },
      ],
      rows: [
        ["orphaned", "drift.still_billing_canceled", "true", "critical", 34],
        ["orphaned", "drift.unlinked_schedule", "true", "critical", 3],
        ["freeloader", "drift.provider_ended", "true", "high", 1],
        ["duplicate_coverage", "drift.duplicate_billing", "true", "critical", 11],
        ["other", "pull.charge.after_cancel", "true", "critical", 28],
        ["other", "orphan.unplaced", "false", "low", 5],
      ],
    })
    assert.equal(triage.total, 82)
    assert.equal(triage.gauges.total_open, 82)
    assert.equal(triage.gauges.orphaned_members, 37)
    assert.equal(triage.gauges.freeloaders, 1)
    assert.equal(triage.gauges.duplicate_coverage, 11)
    assert.equal(
      triage.categories.reduce((sum, cat) => sum + cat.count, 0),
      triage.gauges.total_open,
      "category pills must sum to Open incidents total"
    )
    assert.ok(triage.needsPerson <= triage.gauges.total_open)

    const connModel = await ssr.ssrLoadModule(
      "/src/admin/pages/ops/connections-model.ts"
    )
    const charges = connModel.parseChargesByPSP({
      columns: [
        { name: "psp", kind: "dimension" },
        { name: "payments", kind: "measure" },
      ],
      rows: [
        ["psp_mobius", 3092],
        ["psp_catching_up", null],
        ["psp_empty", 0],
      ],
    })
    assert.equal(charges.get("psp_mobius"), 3092)
    assert.equal(
      charges.get("psp_catching_up"),
      null,
      "freshness-held null payments cell must stay null, never coerce to 0"
    )
    assert.equal(charges.get("psp_empty"), 0)

    const pendingMod = await ssr.ssrLoadModule(
      "/src/admin/pages/ops/pending-actions.tsx"
    )
    assert.equal(
      pendingMod.humanizeOutboxReason(
        "terminal lifecycle outcome; the provider schedule must stop billing",
        "nmi_schedule_pause"
      ),
      "Waiting on new card — pause recurring billing at provider"
    )
    assert.equal(
      pendingMod.humanizeOutboxReason(
        "terminal lifecycle outcome; the provider schedule must stop billing",
        "provider_cancel"
      ),
      "Subscription ended — stop recurring billing at provider"
    )
  })

  it("invokes guard on 401 step_up_required and replays the admin write with the same Idempotency-Key", async () => {
    const { createAdminClient } = await ssr.ssrLoadModule(
      "/src/admin/lib/api/client.ts"
    )
    const seenHeaders = []
    let calls = 0
    const auth = {
      authFetch: async (_url, init) => {
        calls += 1
        seenHeaders.push(init?.headers)
        if (calls === 1) {
          return new Response(
            JSON.stringify({
              error: {
                type: "authentication_error",
                code: "step_up_required",
                message: "Confirm your identity to continue.",
                metadata: {
                  step_up_methods: ["2fa", "passkey"],
                  max_age_seconds: 900,
                },
              },
            }),
            { status: 401, headers: { "Content-Type": "application/json" } }
          )
        }
        return new Response(JSON.stringify({ id: "rf_1", status: "succeeded" }), {
          status: 201,
          headers: { "Content-Type": "application/json" },
        })
      },
    }
    let caught = null
    const guard = async (action) => {
      try {
        return await action()
      } catch (err) {
        caught = err
        return await action()
      }
    }
    const client = createAdminClient({
      baseUrl: "https://host.example/billing/v1",
      auth,
      guard,
    })
    const res = await client.api("/payments/pay_1/refunds", {
      method: "POST",
      headers: { "Idempotency-Key": "idem-step-up-1" },
      body: { amount: "5.00" },
    })
    assert.equal(res.id, "rf_1")
    assert.equal(calls, 2)
    assert.equal(caught?.status, 401)
    assert.equal(caught?.code, "step_up_required")
    assert.deepEqual(caught?.metadata?.step_up_methods, ["2fa", "passkey"])
    assert.equal(seenHeaders[0]["Idempotency-Key"], "idem-step-up-1")
    assert.equal(seenHeaders[1]["Idempotency-Key"], "idem-step-up-1")
  })
})
