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
let settingsTab
let AdminConsole
let AdminShell
let EnvironmentToggle
let envMod
let StandaloneNavBar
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
let ConfirmContext
let ConnectionsPage
let PSP_CHARGES_30D_QUERY
let PSP_VOLUME_30D_QUERY
let formatVolumeAmount
let CustodySettings
let railSupportsCardVaultSelection
let editPSPCardVaultOptions
let PSPCardVaultSelectField
let ImportsPage
let connectionsRedirectTo
let ImportDetailPage
let ImportRecordsPage
let ReadNowForm
let SettingsPage
let PSPSettingsPage
let PSPsTab
let PSPRow
let buildUnarchivePSPRequest
let buildDeletePSPRequest
let EditPSPDialogFooter
let KpiChange
let kpiBetter
let CohortViz
let knownThroughMonthIndex
let tileInfo
let AREA_FILL_OPACITY
let firstStaleBucketIndex
let pivotTimeSeries
let staleAsOf
let isProjectedMemberFigure
let FreshnessNote
let MetricTooltip
let ChartContainer
let ChartLegendContent
let PSPWebhookSetup
let CCBillDataLinkSetup
let CCBILL_DATALINK_SUITE_URL
let formatCCBillDataLinkIP
let NMI_WEBHOOK_EVENTS
let buildPSPWebhookUrl
let generateWebhookToken
let webhookPublicUrlIssue
let pspWebhookAccount
let railSupportsWebhookSetup
let RotatingSecretList
let activeRetiringSecrets
let earliestRetiringExpiry
let CCBillWebhookTokenControl
let PSPCredentialInputs
let PSPSettingFields
let pspSettingFieldKeys
let splitPSPCredentialKeys
let buildCreatePSPPayload
let AddPSPWebhookStep
let webhookOnboardingSuffix
let IncidentDetailPage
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
  ;({ settingsTab } = await ssr.ssrLoadModule("/src/admin/lib/capabilities.ts"))
  ;({ AdminConsole } = await ssr.ssrLoadModule("/src/admin/console.tsx"))
  ;({ AdminShell, EnvironmentToggle } = await ssr.ssrLoadModule(
    "/src/admin/shell/admin-shell.tsx"
  ))
  envMod = await ssr.ssrLoadModule("/src/admin/lib/environment.ts")
  ;({ StandaloneNavBar } = await ssr.ssrLoadModule(
    "/src/admin/components/standalone-nav-bar.tsx"
  ))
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
  ;({ ConfirmContext } = await ssr.ssrLoadModule("/src/admin/lib/confirm.ts"))
  ;({
    ConnectionsPage,
    PSP_CHARGES_30D_QUERY,
    PSP_VOLUME_30D_QUERY,
    formatVolumeAmount,
  } = await ssr.ssrLoadModule("/src/admin/pages/ops/connections.tsx"))
  ;({ CustodySettings } = await ssr.ssrLoadModule(
    "/src/admin/pages/settings/custody.tsx"
  ))
  ;({ ImportsPage, connectionsRedirectTo } = await ssr.ssrLoadModule(
    "/src/admin/pages/imports/index.tsx"
  ))
  ;({ ImportDetailPage } = await ssr.ssrLoadModule(
    "/src/admin/pages/imports/detail.tsx"
  ))
  ;({ ImportRecordsPage } = await ssr.ssrLoadModule(
    "/src/admin/pages/imports/records.tsx"
  ))
  ;({ ReadNowForm } = await ssr.ssrLoadModule("/src/admin/pages/imports/shared.tsx"))
  ;({
    SettingsPage,
    PSPSettingsPage,
    PSPsTab,
    PSPRow,
    buildUnarchivePSPRequest,
    buildDeletePSPRequest,
    EditPSPDialogFooter,
    railSupportsCardVaultSelection,
    editPSPCardVaultOptions,
    PSPCardVaultSelectField,
  } = await ssr.ssrLoadModule("/src/admin/pages/settings/index.tsx"))
  ;({ Change: KpiChange, better: kpiBetter } = await ssr.ssrLoadModule(
    "/src/admin/pages/dashboard/viz/kpi.tsx"
  ))
  ;({ CohortViz, knownThroughMonthIndex } = await ssr.ssrLoadModule(
    "/src/admin/pages/dashboard/viz/cohort.tsx"
  ))
  ;({ tileInfo } = await ssr.ssrLoadModule(
    "/src/admin/pages/dashboard/info.ts"
  ))
  ;({ AREA_FILL_OPACITY, firstStaleBucketIndex } = await ssr.ssrLoadModule(
    "/src/admin/pages/dashboard/viz/time-series.tsx"
  ))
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
    PSPWebhookSetup,
    CCBillDataLinkSetup,
    CCBILL_DATALINK_SUITE_URL,
    formatCCBillDataLinkIP,
    NMI_WEBHOOK_EVENTS,
    buildPSPWebhookUrl,
    generateWebhookToken,
    webhookPublicUrlIssue,
    pspWebhookAccount,
    railSupportsWebhookSetup,
  } = await ssr.ssrLoadModule("/src/admin/pages/settings/psp-webhook-setup.tsx"))
  ;({
    RotatingSecretList,
    activeRetiringSecrets,
    earliestRetiringExpiry,
  } = await ssr.ssrLoadModule("/src/admin/components/rotating-secret-list.tsx"))
  ;({
    CCBillWebhookTokenControl,
    PSPCredentialInputs,
    PSPSettingFields,
    pspSettingFieldKeys,
    splitPSPCredentialKeys,
    buildCreatePSPPayload,
    AddPSPWebhookStep,
    webhookOnboardingSuffix,
  } = await ssr.ssrLoadModule("/src/admin/pages/settings/index.tsx"))
  ;({ IncidentDetailPage } = await ssr.ssrLoadModule(
    "/src/admin/pages/incidents/detail.tsx"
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

  it("combines Provider imports into Ops › Connections and keeps distinct icons for Payments, Checkout sessions, and Invoices", () => {
    const nav = billingNav(
      {
        ...emptyAccess,
        admin: "read",
        catalog: "read",
        merchant_config: "read",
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
    assert.equal(
      nav.items.some((item) => item.title === "Provider imports"),
      false
    )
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
      },
      (s) => s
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

  it("renders unified /ops/connections with connection health, provider reads, import runs, actions, and ?psp focus filter", () => {
    const nmiPsp = {
      id: "psp_nmi",
      key: "nmi",
      rail: "nmi",
      environment: "live",
      gateway_id: "gw-123",
      status: "active",
      status_reason: null,
      armed: true,
      archived: false,
      takes_new_payments: true,
      open_obligations: 0,
      revision: 1,
      freshness: {
        current: true,
        known_through: "2026-12-01T00:00:00Z",
        last_read_at: "2026-12-06T00:00:00Z",
        cause: "",
        failing_since: null,
      },
    }
    const stripePsp = {
      ...nmiPsp,
      id: "psp_stripe",
      key: "stripe_main",
      rail: "stripe",
      account_id: "acct_123",
    }
    const connectionsData = {
      data: [
        {
          psp: nmiPsp,
          webhooks: {
            last_received_at: null,
            errors: 0,
            errors_since: "2026-12-01T00:00:00Z",
          },
          reads: { queued: 0 },
        },
        {
          psp: stripePsp,
          webhooks: {
            last_received_at: "2026-12-06T00:00:00Z",
            errors: 0,
            errors_since: "2026-12-01T00:00:00Z",
          },
          reads: { queued: 0 },
        },
      ],
    }
    const readsData = {
      data: [
        {
          psp: nmiPsp,
          readable: true,
          catch_up: {
            total: 40,
            read: 12,
            queued: 3,
            finishes_at: null,
            next_at: null,
          },
          daily_read: {
            through: "2026-12-05T00:00:00Z",
            transactions: 7,
            next_at: null,
          },
        },
        {
          psp: stripePsp,
          readable: false,
          catch_up: {
            total: 0,
            read: 0,
            queued: 0,
            finishes_at: null,
            next_at: null,
          },
          daily_read: { through: null, transactions: null, next_at: null },
        },
      ],
    }
    const importsData = {
      data: [
        {
          id: "imp_1",
          psp: "psp_nmi",
          rail: "nmi",
          status: "pulled",
          created_at: "2026-12-05T12:00:00Z",
          pulled_at: "2026-12-05T12:05:00Z",
          applied_at: null,
          error: null,
          error_code: null,
          rules: [],
          counts: [
            { kind: "subscription", status: "linked", records: 2 },
            { kind: "subscription", status: "blocked", records: 1 },
          ],
        },
      ],
      next_cursor: "",
    }
    const seed = (qc, services, filter = {}) => {
      qc.setQueryData(
        services.adminQueries.connections().queryKey,
        connectionsData
      )
      qc.setQueryData(
        services.importQueries.providerReads().queryKey,
        readsData
      )
      qc.setQueryData(services.adminQueries.psps().queryKey, {
        data: [nmiPsp, stripePsp],
      })
      qc.setQueryData(
        services.importQueries.list(filter, 25, undefined).queryKey,
        importsData
      )
    }

    const html = renderWithServices(React.createElement(ConnectionsPage), {
      access: { merchant_config: "update" },
      seed: (qc, services) => seed(qc, services),
    })
    assert.ok(html.includes("Connections"))
    assert.ok(html.includes("Import your data"))
    assert.ok(html.includes("Read now"))
    assert.ok(html.includes('data-connection="nmi"'))
    assert.ok(html.includes('data-psp="nmi"'))
    assert.ok(html.includes("Connected"))
    assert.ok(html.includes("Catch-up"))
    assert.ok(html.includes("12 of 40 subscriptions read"))
    assert.ok(html.includes("Daily read"))
    assert.ok(html.includes("3 reads queued"))
    assert.ok(html.includes("Import runs"))
    assert.ok(html.includes('data-import="imp_1"'))
    assert.ok(
      html.includes('href="/admin/billing/data/provider-imports/imp_1"')
    )
    assert.ok(
      html.includes(
        'href="/admin/billing/data/provider-imports/imp_1/records?status=blocked"'
      )
    )
    // Header Read now + readable nmi row Read now (non-readable stripe_main omits row Read now).
    assert.equal(html.match(/Read now/g)?.length, 2)

    // Read-only merchant_config hides write actions while keeping the unified view.
    const readOnlyHtml = renderWithServices(
      React.createElement(ConnectionsPage),
      {
        access: { merchant_config: "read" },
        seed: (qc, services) => seed(qc, services),
      }
    )
    assert.ok(readOnlyHtml.includes("Import runs"))
    assert.equal(readOnlyHtml.includes("Import your data"), false)
    assert.equal(readOnlyHtml.includes("Read now"), false)

    // Focus filter ?psp=stripe_main (key) shows only stripe_main, keeps query key stable, and omits row Read now.
    const focusedHtml = renderWithServices(
      React.createElement(ConnectionsPage),
      {
        search: "?psp=stripe_main",
        access: { merchant_config: "update" },
        seed: (qc, services) => seed(qc, services, { psp: "stripe_main" }),
      }
    )
    assert.ok(focusedHtml.includes('data-testid="connections-psp-filter"'))
    assert.ok(focusedHtml.includes("Show all connections"))
    assert.ok(focusedHtml.includes('data-connection="stripe_main"'))
    assert.equal(focusedHtml.includes('data-connection="nmi"'), false)
    assert.ok(focusedHtml.includes('data-import="imp_1"'))
    // Only the header Read now button renders for non-readable stripe_main.
    assert.equal(focusedHtml.match(/Read now/g)?.length, 1)

    // Whitespace-only ?psp=%20 is ignored rather than activating a split-brain filter.
    const blankFocusHtml = renderWithServices(
      React.createElement(ConnectionsPage),
      {
        search: "?psp=%20",
        access: { merchant_config: "update" },
        seed: (qc, services) => seed(qc, services),
      }
    )
    assert.equal(
      blankFocusHtml.includes('data-testid="connections-psp-filter"'),
      false
    )
    assert.ok(blankFocusHtml.includes('data-connection="nmi"'))
    assert.ok(blankFocusHtml.includes('data-connection="stripe_main"'))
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

    // ImportsPage renders without throwing and returns null in SSR while queuing Navigate.
    const redirectHtml = renderWithServices(React.createElement(ImportsPage), {
      pathname: "/admin/billing/data/provider-imports",
      search: "?psp=foo",
      access: { merchant_config: "read" },
    })
    assert.equal(redirectHtml, "")

    // ImportDetailPage and ImportRecordsPage link back to /ops/connections.
    const imp = {
      id: "imp_1",
      psp: "psp_nmi",
      rail: "nmi",
      status: "pulled",
      created_at: "2026-12-05T12:00:00Z",
      pulled_at: "2026-12-05T12:05:00Z",
      applied_at: null,
      error: null,
      error_code: null,
      rules: [],
      counts: [],
    }
    const detailHtml = renderWithServices(
      React.createElement(ImportDetailPage),
      {
        pathname: "/admin/billing/data/provider-imports/imp_1",
        params: { id: "imp_1" },
        access: { merchant_config: "read" },
        seed: (qc, services) => {
          qc.setQueryData(services.importQueries.detail("imp_1").queryKey, imp)
          qc.setQueryData(services.adminQueries.psps().queryKey, { data: [] })
        },
      }
    )
    assert.ok(detailHtml.includes('href="/admin/billing/ops/connections"'))
    assert.ok(detailHtml.includes("← Connections"))

    const recordsHtml = renderWithServices(
      React.createElement(ImportRecordsPage),
      {
        pathname: "/admin/billing/data/provider-imports/imp_1/records",
        params: { id: "imp_1" },
        access: { merchant_config: "read" },
        seed: (qc, services) => {
          qc.setQueryData(services.importQueries.detail("imp_1").queryKey, imp)
          qc.setQueryData(services.adminQueries.psps().queryKey, { data: [] })
          qc.setQueryData(
            services.importQueries.records(
              "imp_1",
              { status: "unmatched", kind: undefined },
              50,
              undefined
            ).queryKey,
            { data: [], next_cursor: "" }
          )
        },
      }
    )
    assert.ok(recordsHtml.includes('href="/admin/billing/ops/connections"'))
    assert.ok(recordsHtml.includes("← Connections"))
    assert.ok(
      recordsHtml.includes('href="/admin/billing/data/provider-imports/imp_1"')
    )
  })

  it("never flashes empty-state messages while Connections, Import runs, ReadNowForm, or Settings PSPs are loading", async () => {
    // 1. ConnectionsPage pending: never renders empty-state text.
    const pendingConnectionsHtml = renderWithServices(
      React.createElement(ConnectionsPage),
      { access: { merchant_config: "update" } }
    )
    assert.equal(
      pendingConnectionsHtml.includes("No payment account yet"),
      false,
      "Connections must not flash 'No payment account yet' while pending"
    )
    assert.equal(
      pendingConnectionsHtml.includes("No PSP has been pulled yet."),
      false,
      "Import runs must not flash 'No PSP has been pulled yet.' while pending"
    )
    assert.ok(pendingConnectionsHtml.includes('data-skeleton="connections"'))
    assert.ok(pendingConnectionsHtml.includes('data-skeleton="imports"'))

    // ConnectionsPage resolved empty: renders true empty states.
    const emptyConnectionsHtml = renderWithServices(
      React.createElement(ConnectionsPage),
      {
        access: { merchant_config: "update" },
        seed: (qc, services) => {
          qc.setQueryData(services.adminQueries.connections().queryKey, {
            data: [],
          })
          qc.setQueryData(services.importQueries.providerReads().queryKey, {
            data: [],
          })
          qc.setQueryData(
            services.importQueries.list({}, 25, undefined).queryKey,
            { data: [], next_cursor: "" }
          )
        },
      }
    )
    assert.ok(
      emptyConnectionsHtml.includes(
        "No payment account yet: add one in Settings › Payment providers."
      )
    )
    assert.ok(emptyConnectionsHtml.includes("No PSP has been pulled yet."))

    // 2. ReadNowForm pending: never flashes "No PSP of this merchant is read this way yet.".
    const pendingReadNowHtml = renderWithServices(
      React.createElement(ReadNowForm, { onClose: () => {} }),
      { access: { merchant_config: "update" } }
    )
    assert.equal(
      pendingReadNowHtml.includes(
        "No PSP of this merchant is read this way yet."
      ),
      false,
      "ReadNowForm must not flash empty PSP message while psps query is pending"
    )
    assert.ok(pendingReadNowHtml.includes('data-skeleton="psps"'))

    // ReadNowForm resolved empty: renders empty message.
    const emptyReadNowHtml = renderWithServices(
      React.createElement(ReadNowForm, { onClose: () => {} }),
      {
        access: { merchant_config: "update" },
        seed: (qc, services) => {
          qc.setQueryData(services.adminQueries.psps().queryKey, { data: [] })
        },
      }
    )
    assert.ok(
      emptyReadNowHtml.includes("No PSP of this merchant is read this way yet.")
    )

    // 3. Settings PSPsTab pending: never flashes "No PSPs configured.".
    const pendingPspsHtml = renderWithServices(React.createElement(PSPsTab), {
      pathname: "/admin/billing/settings/psps",
      access: { merchant_config: "update" },
    })
    assert.equal(
      pendingPspsHtml.includes("No PSPs configured."),
      false,
      "Settings PSPs tab must not flash 'No PSPs configured.' while pending"
    )
    assert.ok(pendingPspsHtml.includes('data-skeleton="psps"'))

    // Settings PSPsTab resolved empty: renders "No PSPs configured.".
    const emptyPspsHtml = renderWithServices(React.createElement(PSPsTab), {
      pathname: "/admin/billing/settings/psps",
      access: { merchant_config: "update" },
      seed: (qc, services) => {
        qc.setQueryData(services.adminQueries.psps().queryKey, { data: [] })
        qc.setQueryData(services.adminQueries.rails().queryKey, [])
        qc.setQueryData(services.adminQueries.cardVaults().queryKey, {
          data: [],
        })
      },
    })
    assert.ok(emptyPspsHtml.includes("No PSPs configured."))

    // 4. ImportDetail Plans card: pending shows Loading…, error shows role="alert", resolved empty shows empty message.
    const nmiPsp = {
      id: "psp_nmi",
      key: "nmi",
      rail: "nmi",
      environment: "live",
      gateway_id: "gw-123",
      status: "active",
      status_reason: null,
      armed: true,
      archived: false,
      takes_new_payments: true,
      open_obligations: 0,
      revision: 1,
      freshness: {
        current: true,
        known_through: "2026-12-01T00:00:00Z",
        last_read_at: "2026-12-06T00:00:00Z",
        cause: "",
        failing_since: null,
      },
    }
    const pulledImport = {
      id: "imp_1",
      psp: "psp_nmi",
      rail: "nmi",
      status: "pulled",
      created_at: "2026-12-05T12:00:00Z",
      pulled_at: "2026-12-05T12:05:00Z",
      applied_at: null,
      error: null,
      error_code: null,
      rules: [],
      counts: [],
    }
    const pendingPlansHtml = renderWithServices(
      React.createElement(ImportDetailPage),
      {
        pathname: "/admin/billing/data/provider-imports/imp_1",
        params: { id: "imp_1" },
        access: { merchant_config: "read" },
        seed: (qc, services) => {
          qc.setQueryData(
            services.importQueries.detail("imp_1").queryKey,
            pulledImport
          )
          qc.setQueryData(services.adminQueries.psps().queryKey, {
            data: [nmiPsp],
          })
        },
      }
    )
    assert.ok(pendingPlansHtml.includes("Plans its subscriptions name"))
    assert.ok(pendingPlansHtml.includes("Loading…"))
    assert.equal(
      pendingPlansHtml.includes("No staged subscription names a plan."),
      false,
      "ImportDetail Plans must not flash empty message while pending"
    )

    const errorPlansHtml = await renderWithServicesAsync(
      React.createElement(ImportDetailPage),
      {
        pathname: "/admin/billing/data/provider-imports/imp_1",
        params: { id: "imp_1" },
        access: { merchant_config: "read" },
        seed: async (qc, services) => {
          qc.setQueryData(
            services.importQueries.detail("imp_1").queryKey,
            pulledImport
          )
          qc.setQueryData(services.adminQueries.psps().queryKey, {
            data: [nmiPsp],
          })
          const plansQueryKey = services.importQueries.plans(
            "imp_1",
            500
          ).queryKey
          await qc
            .fetchQuery({
              queryKey: plansQueryKey,
              queryFn: () => Promise.reject(new Error("Plans failed to load")),
              retry: false,
            })
            .catch(() => {})
        },
      }
    )
    assert.ok(errorPlansHtml.includes('role="alert"'))
    assert.ok(errorPlansHtml.includes("Plans failed to load"))
    assert.equal(
      errorPlansHtml.includes("No staged subscription names a plan."),
      false,
      "ImportDetail Plans must not render empty message on error"
    )

    const emptyPlansHtml = renderWithServices(
      React.createElement(ImportDetailPage),
      {
        pathname: "/admin/billing/data/provider-imports/imp_1",
        params: { id: "imp_1" },
        access: { merchant_config: "read" },
        seed: (qc, services) => {
          qc.setQueryData(
            services.importQueries.detail("imp_1").queryKey,
            pulledImport
          )
          qc.setQueryData(services.adminQueries.psps().queryKey, {
            data: [nmiPsp],
          })
          qc.setQueryData(services.importQueries.plans("imp_1", 500).queryKey, {
            data: [],
            next_cursor: "",
          })
        },
      }
    )
    assert.ok(emptyPlansHtml.includes("No staged subscription names a plan."))
  })

  it("renders copyable per-rail PSP Webhook URLs, NMI 14 events, and localhost/unset public_url warnings", () => {
    const nmiHtml = renderToStaticMarkup(
      React.createElement(PSPWebhookSetup, {
        rail: "nmi",
        publicUrl: "https://billing.example.com/",
        account: { gateway_id: "gw_579145" },
      })
    )
    assert.ok(nmiHtml.includes("POST"))
    assert.ok(
      nmiHtml.includes("https://billing.example.com/v1/webhooks/nmi/gw_579145")
    )
    assert.ok(nmiHtml.includes(">Copy<"))
    assert.equal(
      nmiHtml.includes('data-testid="psp-webhook-url-warning"'),
      false,
      "valid HTTPS public_url must not show a warning"
    )
    assert.equal(NMI_WEBHOOK_EVENTS.length, 14)
    for (const eventType of NMI_WEBHOOK_EVENTS) {
      assert.ok(
        nmiHtml.includes(eventType),
        `NMI setup must list required event ${eventType}`
      )
    }

    const nmiPlaceholderHtml = renderToStaticMarkup(
      React.createElement(PSPWebhookSetup, {
        rail: "nmi",
        publicUrl: "https://billing.example.com",
        account: {},
      })
    )
    assert.ok(
      nmiPlaceholderHtml.includes(
        "https://billing.example.com/v1/webhooks/nmi/&lt;gateway_id&gt;"
      )
    )

    const ccbillHtml = renderToStaticMarkup(
      React.createElement(PSPWebhookSetup, {
        rail: "ccbill",
        publicUrl: "https://billing.example.com",
        account: { client_accnum: "945280" },
      })
    )
    assert.ok(
      ccbillHtml.includes(
        "https://billing.example.com/v1/webhooks/ccbill/945280/&lt;webhook-token&gt;"
      )
    )

    const stripeHtml = renderToStaticMarkup(
      React.createElement(PSPWebhookSetup, {
        rail: "stripe",
        publicUrl: "https://billing.example.com",
        account: { account_id: "acct_123" },
      })
    )
    assert.ok(
      stripeHtml.includes(
        "https://billing.example.com/v1/webhooks/stripe/acct_123"
      )
    )
    assert.ok(stripeHtml.includes("Vault mode"))

    const solanaHtml = renderToStaticMarkup(
      React.createElement(PSPWebhookSetup, {
        rail: "solana",
        publicUrl: "https://billing.example.com",
        account: {},
      })
    )
    assert.equal(solanaHtml, "", "Solana has no inbound HTTP webhook URL")

    const unsetHtml = renderToStaticMarkup(
      React.createElement(PSPWebhookSetup, {
        rail: "nmi",
        publicUrl: undefined,
        account: { gateway_id: "gw_1" },
      })
    )
    assert.ok(unsetHtml.includes("{public_url}/v1/webhooks/nmi/gw_1"))
    assert.ok(unsetHtml.includes('data-warning-kind="unset"'))

    // While /v1/config is still pending, do not flash the unset warning.
    const loadingHtml = renderToStaticMarkup(
      React.createElement(PSPWebhookSetup, {
        rail: "nmi",
        publicUrl: undefined,
        publicUrlLoading: true,
        account: { gateway_id: "gw_1" },
      })
    )
    assert.equal(
      loadingHtml.includes('data-testid="psp-webhook-url-warning"'),
      false,
      "unset warning must not flash while publicConfig is pending"
    )

    for (const loopback of [
      "http://localhost:8080",
      "http://127.0.0.1:8080",
      "http://[::1]:8080",
      "http://[::]:8080",
      "http://[::ffff:127.0.0.1]:8080",
      "http://[::ffff:7f00:1]:8080",
    ]) {
      assert.equal(webhookPublicUrlIssue(loopback)?.kind, "loopback")
      const html = renderToStaticMarkup(
        React.createElement(PSPWebhookSetup, {
          rail: "nmi",
          publicUrl: loopback,
          account: { gateway_id: "gw_1" },
        })
      )
      assert.ok(
        html.includes('data-warning-kind="loopback"'),
        `expected loopback warning for ${loopback}`
      )
    }

    // Reject URLs with userinfo, query strings, fragments, or non-http(s) schemes and never echo them.
    for (const badUrl of [
      "https://user:pass@billing.example.com",
      "https://billing.example.com?api_key=secret",
      "https://billing.example.com#secret",
      "postgres://app:pass@db.example.com/openrails",
    ]) {
      assert.equal(webhookPublicUrlIssue(badUrl)?.kind, "invalid")
      const built = buildPSPWebhookUrl("nmi", badUrl, { gateway_id: "gw_1" })
      assert.equal(built, "{public_url}/v1/webhooks/nmi/gw_1")
    }

    // Encode account path segments while keeping fallback placeholders unencoded.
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

    assert.equal(
      webhookPublicUrlIssue("http://billing.example.com")?.kind,
      "insecure"
    )
    assert.equal(webhookPublicUrlIssue("https://billing.example.com"), null)
  })

  it("renders a single Webhook signing secret input with RotatingSecretList (current + retiring + revoke) and CCBill auto-generate/rotate UX", () => {
    // 1. generateWebhookToken produces 40-char URL-safe base64url tokens.
    const generated1 = generateWebhookToken()
    const generated2 = generateWebhookToken()
    assert.match(generated1, /^[A-Za-z0-9_-]{40}$/)
    assert.match(generated2, /^[A-Za-z0-9_-]{40}$/)
    assert.notEqual(generated1, generated2)

    // 2. buildPSPWebhookUrl embeds a revealed CCBill token when provided.
    assert.equal(
      buildPSPWebhookUrl(
        "ccbill",
        "https://billing.example.com",
        { client_accnum: "945280" },
        generated1
      ),
      `https://billing.example.com/v1/webhooks/ccbill/945280/${generated1}`
    )

    // 2a. Persisted active CCBill token (not just rotated): embeds full URL with calm CCBill Admin instructions (no amber rotated alert).
    const activeSetupHtml = renderToStaticMarkup(
      React.createElement(PSPWebhookSetup, {
        rail: "ccbill",
        publicUrl: "https://billing.example.com",
        account: { client_accnum: "945280" },
        ccbillToken: generated1,
        ccbillTokenConfigured: true,
      })
    )
    assert.ok(
      activeSetupHtml.includes(
        `https://billing.example.com/v1/webhooks/ccbill/945280/${generated1}`
      )
    )
    assert.ok(
      activeSetupHtml.includes('data-testid="ccbill-subaccount-admin-link"')
    )
    assert.ok(
      activeSetupHtml.includes(
        "https://admin.ccbill.com/megamenus/ccbillHome.html#AccountInfo/SubAccountAdmin(subAccountAdmin)"
      )
    )
    assert.equal(
      activeSetupHtml.includes('data-testid="ccbill-webhook-token-revealed"'),
      false,
      "persisted CCBill token must not show the just-rotated action-required alert"
    )
    assert.ok(
      activeSetupHtml.includes(
        "In CCBill Admin (Account Info › Sub Account Admin › Webhooks › Webhook URL, format: JSON), paste this Webhook URL into each configured subaccount and click Update."
      )
    )

    // 2b. Just-rotated CCBill token: embeds full URL and shows 24h action-required banner without obsolete "not shown again" copy.
    const rotatedSetupHtml = renderToStaticMarkup(
      React.createElement(PSPWebhookSetup, {
        rail: "ccbill",
        publicUrl: "https://billing.example.com",
        account: { client_accnum: "945280" },
        ccbillToken: generated2,
        ccbillTokenConfigured: true,
        ccbillTokenJustRotated: true,
      })
    )
    assert.ok(
      rotatedSetupHtml.includes(
        `https://billing.example.com/v1/webhooks/ccbill/945280/${generated2}`
      )
    )
    assert.ok(
      rotatedSetupHtml.includes('data-testid="ccbill-webhook-token-revealed"')
    )
    assert.ok(
      rotatedSetupHtml.includes(
        "Account Info › Sub Account Admin › Webhooks › Webhook URL"
      )
    )
    assert.ok(
      rotatedSetupHtml.includes(
        "for each configured subaccount within 24 hours, or webhooks will stop being accepted once the previous token expires."
      )
    )
    assert.equal(
      rotatedSetupHtml.includes("not be shown again"),
      false,
      "rotated CCBill banner must drop obsolete not-shown-again sentence"
    )

    // 2c. Unconfigured CCBill token: prompts to generate without obsolete write-only copy.
    const unconfiguredCCBillHtml = renderToStaticMarkup(
      React.createElement(PSPWebhookSetup, {
        rail: "ccbill",
        publicUrl: "https://billing.example.com",
        account: { client_accnum: "945280" },
      })
    )
    assert.ok(
      unconfiguredCCBillHtml.includes(
        "Generate a webhook token below to get a complete copyable Webhook URL for CCBill Admin."
      )
    )
    assert.equal(
      unconfiguredCCBillHtml.includes("never shown again"),
      false,
      "unconfigured CCBill hint must not claim tokens are never shown again"
    )

    // 3. RotatingSecretList renders Current + unexpired Retiring entries with Revoke buttons, filtering expired ones.
    const nowIso = new Date().toISOString()
    const futureExpiry1 = new Date(
      Date.now() + 12 * 60 * 60 * 1000
    ).toISOString()
    const futureExpiry2 = new Date(
      Date.now() + 20 * 60 * 60 * 1000
    ).toISOString()
    const pastExpiry = new Date(Date.now() - 60 * 1000).toISOString()

    const ring = {
      current: { id: "sec_cur", hint: "…9f3a", created_at: nowIso },
      retiring: [
        {
          id: "sec_ret_1",
          hint: "…4b1c",
          created_at: nowIso,
          expires_at: futureExpiry1,
        },
        {
          id: "sec_ret_2",
          hint: "…8d2e",
          created_at: nowIso,
          expires_at: futureExpiry2,
        },
        {
          id: "sec_expired",
          hint: "…0000",
          created_at: nowIso,
          expires_at: pastExpiry,
        },
      ],
    }

    assert.equal(activeRetiringSecrets(ring).length, 2)
    assert.equal(
      earliestRetiringExpiry(activeRetiringSecrets(ring)),
      futureExpiry1
    )

    const ringHtml = renderToStaticMarkup(
      React.createElement(RotatingSecretList, {
        ring,
        kind: "secret",
        onRevoke: () => {},
      })
    )
    assert.ok(ringHtml.includes('data-testid="rotating-secret-current"'))
    assert.ok(ringHtml.includes("…9f3a"))
    assert.ok(ringHtml.includes("Active"))
    assert.ok(ringHtml.includes("…4b1c"))
    assert.ok(ringHtml.includes("…8d2e"))
    assert.equal(
      ringHtml.includes("…0000"),
      false,
      "expired retiring secret must not be rendered"
    )
    assert.equal(
      (ringHtml.match(/data-testid="rotating-secret-revoke"/g) ?? []).length,
      2,
      "each unexpired retiring entry must render a Revoke button"
    )
    assert.equal(
      ringHtml.includes('data-testid="rotating-secret-toggle"'),
      false,
      "entries without value (NMI/Stripe) must not render reveal toggle"
    )
    assert.equal(
      ringHtml.includes('data-testid="rotating-secret-copy"'),
      false,
      "entries without value (NMI/Stripe) must not render Copy button"
    )

    // 3b. RotatingSecretList with entry values (CCBill) renders eye reveal toggle and Copy on BOTH Active and Retiring rows.
    const ccbillTokenRing = {
      current: {
        id: "sec_ccb_cur",
        value: generated1,
        hint: `…${generated1.slice(-4)}`,
        created_at: nowIso,
      },
      retiring: [
        {
          id: "sec_ccb_ret_1",
          value: generated2,
          hint: `…${generated2.slice(-4)}`,
          created_at: nowIso,
          expires_at: futureExpiry1,
        },
        {
          id: "sec_ccb_expired",
          value: "expired_token_value_should_not_appear_0000",
          hint: "…0000",
          created_at: nowIso,
          expires_at: pastExpiry,
        },
      ],
    }
    const ccbillRingHtml = renderToStaticMarkup(
      React.createElement(RotatingSecretList, {
        ring: ccbillTokenRing,
        kind: "token",
        onRevoke: () => {},
      })
    )
    assert.equal(
      (ccbillRingHtml.match(/data-testid="rotating-secret-toggle"/g) ?? [])
        .length,
      2,
      "both active and unexpired retiring CCBill tokens must render reveal toggle"
    )
    assert.equal(
      (ccbillRingHtml.match(/data-testid="rotating-secret-copy"/g) ?? []).length,
      2,
      "both active and unexpired retiring CCBill tokens must render Copy button"
    )
    assert.equal(
      (ccbillRingHtml.match(/aria-pressed="false"/g) ?? []).length,
      2,
      "reveal toggles must default to masked (aria-pressed=false)"
    )
    assert.ok(ccbillRingHtml.includes('aria-label="Show value"'))
    assert.equal(
      ccbillRingHtml.includes("expired_token_value_should_not_appear_0000"),
      false,
      "expired retiring token value must not be rendered"
    )

    const ccbillReadOnlyRingHtml = renderToStaticMarkup(
      React.createElement(RotatingSecretList, {
        ring: ccbillTokenRing,
        kind: "token",
      })
    )
    assert.equal(
      (
        ccbillReadOnlyRingHtml.match(/data-testid="rotating-secret-toggle"/g) ??
        []
      ).length,
      2,
      "read-only CCBill RotatingSecretList still renders reveal toggles"
    )
    assert.equal(
      (
        ccbillReadOnlyRingHtml.match(/data-testid="rotating-secret-copy"/g) ??
        []
      ).length,
      2,
      "read-only CCBill RotatingSecretList still renders Copy buttons"
    )
    assert.equal(
      ccbillReadOnlyRingHtml.includes('data-testid="rotating-secret-revoke"'),
      false,
      "read-only CCBill RotatingSecretList must not render Revoke buttons"
    )

    const readOnlyRingHtml = renderToStaticMarkup(
      React.createElement(RotatingSecretList, { ring, kind: "secret" })
    )
    assert.equal(
      readOnlyRingHtml.includes('data-testid="rotating-secret-revoke"'),
      false,
      "read-only RotatingSecretList must not render Revoke buttons"
    )

    // 4. PSPCredentialInputs renders one webhook_signing_secret input + RotatingSecretList for NMI/Stripe.
    const editWithRingHtml = renderToStaticMarkup(
      React.createElement(PSPCredentialInputs, {
        idPrefix: "edit-psp-1",
        credentialKeys: ["secret_key", "webhook_signing_secret"],
        existing: {
          secret_key: { configured: true, required: true, validated_at: null },
          webhook_signing_secret: {
            configured: true,
            required: true,
            validated_at: null,
          },
        },
        webhookSecretRing: ring,
        onRevokeWebhookSecret: () => {},
        values: {},
        onChange: () => {},
        showNeverShownNote: true,
      })
    )
    assert.equal(
      (editWithRingHtml.match(/name="webhook_signing_secret"/g) ?? []).length,
      1,
      "Edit PSP must render exactly one webhook_signing_secret input"
    )
    assert.ok(editWithRingHtml.includes('data-testid="rotating-secret-list"'))
    assert.ok(editWithRingHtml.includes("…9f3a"))
    assert.ok(editWithRingHtml.includes("…4b1c"))
    assert.ok(
      editWithRingHtml.includes('data-testid="rotating-secret-revoke"')
    )

    // 5. CCBillWebhookTokenControl shows Generate button when unset and RotatingSecretList + Rotate button when set.
    const ccbillUnsetHtml = renderToStaticMarkup(
      React.createElement(CCBillWebhookTokenControl, {
        configured: false,
        onGenerateOrRotate: () => {},
      })
    )
    assert.ok(
      ccbillUnsetHtml.includes('data-testid="ccbill-generate-webhook-token"')
    )
    assert.ok(ccbillUnsetHtml.includes("Generate webhook token"))
    assert.equal(
      ccbillUnsetHtml.includes('data-testid="ccbill-rotate-webhook-token"'),
      false
    )

    const ccbillSetHtml = renderToStaticMarkup(
      React.createElement(CCBillWebhookTokenControl, {
        configured: true,
        ring,
        onGenerateOrRotate: () => {},
        onRevoke: () => {},
      })
    )
    assert.ok(
      ccbillSetHtml.includes('data-testid="ccbill-rotate-webhook-token"')
    )
    assert.ok(ccbillSetHtml.includes("Rotate webhook token"))
    assert.ok(ccbillSetHtml.includes("…9f3a"))
    assert.ok(ccbillSetHtml.includes("…4b1c"))
    assert.ok(ccbillSetHtml.includes('data-testid="rotating-secret-revoke"'))

    // 6. PSPRow renders retiring secret count & next expiry summary for both single and multiple retiring entries.
    const ccbillRowHtml = renderWithServices(
      React.createElement(
        "table",
        null,
        React.createElement(
          "tbody",
          null,
          React.createElement(PSPRow, {
            psp: {
              id: "psp_ccb_row",
              key: "ccbill-main",
              rail: "ccbill",
              environment: "live",
              archived: false,
              takes_new_payments: true,
              open_obligations: 0,
              armed: true,
              status: "active",
              status_reason: null,
              freshness: { state: "current" },
              client_accnum: "945280",
              subaccounts: [
                { subaccount: "0000", default: true, salt_configured: true },
              ],
              card_storage_options: [],
              credentials: {
                webhook_token: {
                  configured: true,
                  required: false,
                  validated_at: null,
                },
              },
              webhook_secret_ring: ring,
              revision: 4,
              created_at: nowIso,
              updated_at: nowIso,
            },
            vaultKinds: {},
            railDefinitions: [],
            edits: false,
          })
        )
      )
    )
    assert.ok(
      ccbillRowHtml.includes('data-testid="psp-retiring-secrets-summary"')
    )
    assert.ok(ccbillRowHtml.includes("2 retiring webhook tokens (next expires "))

    const singleRetiringRowHtml = renderWithServices(
      React.createElement(
        "table",
        null,
        React.createElement(
          "tbody",
          null,
          React.createElement(PSPRow, {
            psp: {
              id: "psp_nmi_row",
              key: "nmi-main",
              rail: "nmi",
              environment: "live",
              archived: false,
              takes_new_payments: true,
              open_obligations: 0,
              armed: true,
              status: "active",
              status_reason: null,
              freshness: { state: "current" },
              gateway_id: "579145",
              card_storage_options: [],
              credentials: {
                security_key: {
                  configured: true,
                  required: true,
                  validated_at: null,
                },
                webhook_signing_secret: {
                  configured: true,
                  required: true,
                  validated_at: null,
                },
              },
              webhook_secret_ring: {
                current: ring.current,
                retiring: [ring.retiring[0]],
              },
              revision: 3,
              created_at: nowIso,
              updated_at: nowIso,
            },
            vaultKinds: {},
            railDefinitions: [],
            edits: false,
          })
        )
      )
    )
    assert.ok(
      singleRetiringRowHtml.includes(
        "1 retiring webhook secret accepted until "
      )
    )
  })

  it("renders CCBill DataLink Services Suite link and copyable outbound IPs (or fallback notice) without removed datalink_account_level toggle", async () => {
    // Add PSP (CCBill) with configured outbound_ips
    const ccbillAddWithIPs = renderToStaticMarkup(
      React.createElement(PSPCredentialInputs, {
        idPrefix: "pv-credential",
        rail: "ccbill",
        credentialKeys: ["datalink_username", "datalink_password"],
        outboundIPs: ["203.0.113.10", "198.51.100.0/24"],
        values: {},
        onChange: () => {},
      })
    )
    assert.ok(
      ccbillAddWithIPs.includes('data-testid="ccbill-datalink-setup"'),
      "CCBill Add PSP must render DataLink setup callout"
    )
    assert.ok(
      ccbillAddWithIPs.includes(
        `href="${CCBILL_DATALINK_SUITE_URL}"`
      ) &&
        ccbillAddWithIPs.includes('target="_blank"') &&
        ccbillAddWithIPs.includes('rel="noreferrer"'),
      "CCBill DataLink setup must include external link to DataLinkServicesSuite(234)"
    )
    assert.ok(
      ccbillAddWithIPs.includes("203.0.113.10") &&
        ccbillAddWithIPs.includes("198.51.100.0/24"),
      "CCBill Add PSP must display configured outbound_ips"
    )
    assert.equal(
      (ccbillAddWithIPs.match(/data-testid="ccbill-datalink-outbound-ip"/g) ?? []).length,
      2,
      "must render one monospace code block per configured outbound IP"
    )
    assert.ok(
      ccbillAddWithIPs.includes(
        'data-testid="ccbill-datalink-start-ip">198.51.100.0</code>'
      ) &&
        ccbillAddWithIPs.includes(
          'data-testid="ccbill-datalink-end-ip">198.51.100.255</code>'
        ),
      "must expand IPv4 CIDR into explicit Start IP and End IP values for CCBill DataLink"
    )
    assert.ok(
      ccbillAddWithIPs.includes("Add under Valid IPs and click Add To Valid IPs."),
      "must guide single IPv4 entries into Valid IPs and Add To Valid IPs"
    )
    assert.ok(
      ccbillAddWithIPs.includes("Click Enter IP Range in CCBill."),
      "must guide CIDR range entries to click Enter IP Range in CCBill"
    )
    assert.equal(
      (ccbillAddWithIPs.match(/>Copy<\/button>/g) ?? []).length,
      3,
      "must render one Copy button for single IPv4 and two Copy buttons (Start IP / End IP) for IPv4 CIDR"
    )
    assert.ok(
      ccbillAddWithIPs.includes(
        "Create one account-level DataLink user and password in CCBill DataLink Services Suite (select All subaccounts) so OpenRails can access your CCBill data across all configured subaccounts."
      ) &&
        ccbillAddWithIPs.includes(
          "Add the IP address(es) below under Valid IPs (click Enter IP Range for CIDR ranges)."
        )
    )
    assert.equal(
      ccbillAddWithIPs.includes('data-testid="ccbill-datalink-account-level"'),
      false,
      "removed Account-level DataLink toggle must not render"
    )
    assert.ok(
      ccbillAddWithIPs.includes("Under Subsystem, enable Datalink Extract and SMS - viewSubscriptionStatus.") &&
        ccbillAddWithIPs.includes("SMS - cancelSubscription") &&
        ccbillAddWithIPs.includes("SMS - refundTransaction") &&
        ccbillAddWithIPs.includes("SMS - voidOrRefundTransaction") &&
        ccbillAddWithIPs.includes("ask your CCBill account admin or support to enable them."),
      "must explain required and optional CCBill DataLink Subsystem privileges"
    )

    // Edit PSP (CCBill) without outbound_ips configured falls back to generic notice
    const ccbillEditWithoutIPs = renderToStaticMarkup(
      React.createElement(PSPCredentialInputs, {
        idPrefix: "edit-psp-ccbill",
        rail: "ccbill",
        credentialKeys: [
          "datalink_username",
          "datalink_password",
          "webhook_token",
        ],
        existing: {
          datalink_username: {
            configured: false,
            required: false,
            validated_at: null,
          },
          datalink_password: {
            configured: false,
            required: false,
            validated_at: null,
          },
          webhook_token: {
            configured: false,
            required: false,
            validated_at: null,
          },
        },
        values: {},
        onChange: () => {},
      })
    )
    assert.ok(
      ccbillEditWithoutIPs.includes(
        "AccountInfo/DataLinkServicesSuite(234)"
      )
    )
    assert.ok(
      ccbillEditWithoutIPs.includes(
        "Create one account-level DataLink user and password in CCBill DataLink Services Suite (select All subaccounts) so OpenRails can access your CCBill data across all configured subaccounts."
      ) &&
        ccbillEditWithoutIPs.includes(
          "Add this server&#x27;s outbound IP address under Valid IPs (or configure outbound_ips in Deployment Settings to display it here)."
        ) &&
        ccbillEditWithoutIPs.includes(
          "Under Subsystem, enable Datalink Extract and SMS - viewSubscriptionStatus."
        )
    )
    assert.equal(
      ccbillEditWithoutIPs.includes('data-testid="ccbill-datalink-outbound-ips"'),
      false,
      "must not render IP list when outbound_ips is unset"
    )

    // Non-CCBill rails must never render CCBill DataLink setup
    const nmiHtml = renderToStaticMarkup(
      React.createElement(PSPCredentialInputs, {
        idPrefix: "pv-credential",
        rail: "nmi",
        credentialKeys: ["security_key"],
        outboundIPs: ["203.0.113.10"],
        values: {},
        onChange: () => {},
      })
    )
    assert.equal(nmiHtml.includes('data-testid="ccbill-datalink-setup"'), false)

    const { billingAdminMessages } = await ssr.ssrLoadModule("/src/admin/messages.ts")
    for (const key of [
      "Create one account-level DataLink user and password in CCBill DataLink Services Suite (select All subaccounts) so OpenRails can access your CCBill data across all configured subaccounts.",
      "Subaccounts",
      "Add subaccount",
      "Default",
    ]) {
      assert.equal(
        billingAdminMessages[key],
        key,
        `expected message key ${JSON.stringify(key)} in messages.ts`
      )
    }

    // Direct CCBillDataLinkSetup trims, deduplicates, and skips empty entries
    const directHtml = renderToStaticMarkup(
      React.createElement(CCBillDataLinkSetup, {
        outboundIPs: ["  203.0.113.55  ", "203.0.113.55", ""],
      })
    )
    assert.ok(directHtml.includes(">203.0.113.55</code>"))
    assert.equal(
      (directHtml.match(/data-testid="ccbill-datalink-outbound-ip"/g) ?? []).length,
      1
    )

    // formatCCBillDataLinkIP covers single IPv4, /32 normalization, CIDR ranges, and IPv6 fallback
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

    const ipv6Html = renderToStaticMarkup(
      React.createElement(CCBillDataLinkSetup, {
        outboundIPs: ["2001:db8::1"],
      })
    )
    assert.ok(
      ipv6Html.includes("CCBill DataLink requires IPv4 addresses or ranges."),
      "IPv6 outbound entries must explain CCBill DataLink requires IPv4"
    )

    // Detected outbound IPv4 shows Detected badge, subtle production pinning note, and copyable IP
    const detectedHtml = renderToStaticMarkup(
      React.createElement(PSPCredentialInputs, {
        idPrefix: "pv-credential-detected",
        rail: "ccbill",
        credentialKeys: ["salt", "datalink_username", "datalink_password"],
        outboundIPs: ["198.51.100.42"],
        outboundIPsSource: "detected",
        values: {},
        onChange: () => {},
      })
    )
    assert.ok(
      detectedHtml.includes('data-testid="ccbill-datalink-outbound-ip-source"') &&
        detectedHtml.includes(">Detected<"),
      "detected outbound IP must display the Detected badge"
    )
    assert.ok(
      detectedHtml.includes('data-testid="ccbill-datalink-detected-note"') &&
        detectedHtml.includes(
          "Detected from this server&#x27;s current egress. For production, pin static egress IPs in Deployment Settings › Outbound IPs."
        ),
      "detected outbound IP must remind operators to pin static egress IPs for production"
    )
    assert.ok(
      detectedHtml.includes('data-testid="ccbill-datalink-outbound-ip">198.51.100.42</code>') &&
        detectedHtml.includes("Add under Valid IPs and click Add To Valid IPs.") &&
        detectedHtml.includes(">Copy</button>"),
      "detected outbound IP must keep copyable IP box and Valid IPs instruction"
    )

    // Configured outbound IPv4 must NOT show Detected badge or detected note
    const configuredHtml = renderToStaticMarkup(
      React.createElement(CCBillDataLinkSetup, {
        outboundIPs: ["203.0.113.10"],
        outboundIPsSource: "configured",
      })
    )
    assert.equal(
      configuredHtml.includes('data-testid="ccbill-datalink-outbound-ip-source"'),
      false,
      "configured outbound IP must not show Detected badge"
    )
    assert.equal(
      configuredHtml.includes('data-testid="ccbill-datalink-detected-note"'),
      false,
      "configured outbound IP must not show detected pinning note"
    )

    // Detected source with empty IPs must not show Detected badge or note
    const emptyDetectedHtml = renderToStaticMarkup(
      React.createElement(CCBillDataLinkSetup, {
        outboundIPs: [],
        outboundIPsSource: "detected",
      })
    )
    assert.equal(
      emptyDetectedHtml.includes('data-testid="ccbill-datalink-outbound-ip-source"'),
      false,
      "empty outbound IPs must not show Detected badge"
    )
    assert.equal(
      emptyDetectedHtml.includes('data-testid="ccbill-datalink-detected-note"'),
      false,
      "empty outbound IPs must not show detected pinning note"
    )
  })

  // Owner decision (2026-12-06): Disabled (archived) PSPs stop all reads and
  // writes immediately and can be re-enabled (unarchived) with automatic catch-up.
  it("renders Unarchive on archived PSPs when editable and sends { archived: false }", async () => {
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
            method: init?.method,
            body: init?.body ? JSON.parse(String(init.body)) : null,
          })
          return new Response(
            JSON.stringify({
              id: "psp_arch_1",
              key: "stripe-legacy",
              rail: "stripe",
              environment: "test",
              archived: false,
              takes_new_payments: false,
              open_obligations: 0,
              armed: true,
              status: "active",
              status_reason: null,
              revision: 8,
            }),
            { status: 200, headers: { "Content-Type": "application/json" } }
          )
        },
      },
      merchant: { id: "m_1", slug: "acme", display_name: "Acme" },
    })

    const basePSP = {
      id: "psp_arch_1",
      key: "stripe-legacy",
      rail: "stripe",
      environment: "test",
      archived: true,
      takes_new_payments: false,
      open_obligations: 0,
      armed: false,
      status: "archived",
      status_reason: null,
      freshness: {
        psp_id: "psp_arch_1",
        key: "stripe-legacy",
        rail: "stripe",
        current: true,
        has_data: false,
        known_through: null,
        source: "none",
        cause: "",
        severity: "info",
        awaiting: [],
      },
      account_id: "acct_legacy",
      card_storage_options: [""],
      credentials: {
        secret_key: { configured: true, required: true, validated_at: null },
      },
      revision: 7,
      created_at: "2026-01-01T00:00:00Z",
      updated_at: "2026-01-02T00:00:00Z",
    }

    const renderRow = (psp, edits) =>
      renderToStaticMarkup(
        React.createElement(
          QueryClientProvider,
          { client: queryClient },
          React.createElement(
            AdminContext.Provider,
            {
              value: {
                host: {},
                services,
                activeMerchant: {
                  id: "m_1",
                  slug: "acme",
                  display_name: "Acme",
                },
                basePath: "/admin/billing",
              },
            },
            React.createElement(
              ConfirmContext.Provider,
              { value: async () => true },
              React.createElement(
                "table",
                null,
                React.createElement(
                  "tbody",
                  null,
                  React.createElement(PSPRow, {
                    psp,
                    railDefinitions: [],
                    vaultKinds: {},
                    edits,
                  })
                )
              )
            )
          )
        )
      )

    try {
      const archivedEditableHtml = renderRow(basePSP, true)
      assert.ok(
        archivedEditableHtml.includes(">Unarchive</button>"),
        "archived PSP with edits enabled must render Unarchive button"
      )
      assert.equal(
        archivedEditableHtml.includes(">Archive</button>"),
        false,
        "archived PSP must not render Archive button"
      )

      const archivedReadOnlyHtml = renderRow(basePSP, false)
      assert.equal(
        archivedReadOnlyHtml.includes(">Unarchive</button>"),
        false,
        "archived PSP without edits permission must not render Unarchive button"
      )

      const liveEditableHtml = renderRow(
        { ...basePSP, archived: false, status: "active" },
        true
      )
      assert.ok(
        liveEditableHtml.includes(">Archive</button>"),
        "live PSP with edits enabled must render Archive button"
      )
      assert.equal(
        liveEditableHtml.includes(">Unarchive</button>"),
        false,
        "live PSP must not render Unarchive button"
      )

      const req = buildUnarchivePSPRequest(basePSP)
      assert.equal(req.confirm.title, "Unarchive stripe-legacy?")
      assert.equal(req.confirm.confirmLabel, "Unarchive PSP")
      assert.deepEqual(req.mutation, {
        id: "psp_arch_1",
        psp: { archived: false, expected_revision: 7 },
      })

      const missingDocPSP = {
        ...basePSP,
        revision: 0,
        credentials: {
          secret_key: { configured: false, required: true, validated_at: null },
        },
      }
      const missingDocHtml = renderRow(missingDocPSP, true)
      assert.ok(
        missingDocHtml.includes(">Unarchive</button>"),
        "archived PSP without Vault doc (revision 0) must still render Unarchive button"
      )
      assert.ok(
        missingDocHtml.includes(
          "Not configured in Vault. Unarchive to restore and configure credentials."
        ),
        "archived PSP without Vault doc (revision 0) must explain it is not configured in Vault"
      )
      const missingReq = buildUnarchivePSPRequest(missingDocPSP)
      assert.equal(
        missingReq.confirm.description,
        "Creates this PSP's configuration in Vault so you can enter credentials and resume reads and writes. New payments stay off until you turn them on."
      )
      assert.deepEqual(missingReq.mutation, {
        id: "psp_arch_1",
        psp: { archived: false, expected_revision: 0 },
      })

      const mutation = services.adminMutations.updatePSP(queryClient)
      await mutation.mutationFn(req.mutation)
      assert.equal(requests.length, 1)
      assert.equal(requests[0].method, "PATCH")
      assert.equal(requests[0].url, "https://example.test/v1/psps/psp_arch_1")
      assert.deepEqual(requests[0].body, {
        archived: false,
        expected_revision: 7,
      })
    } finally {
      queryClient.clear()
    }
  })

  it("renders Delete instead of Archive for deletable PSPs and calls DELETE /v1/psps/{id}", async () => {
    const { billingAdminMessages } = await ssr.ssrLoadModule("/src/admin/messages.ts")
    for (const key of [
      "Delete",
      "Delete PSP",
      "PSP deleted",
      "This PSP has no subscriptions, payments, or history and will be permanently removed.",
    ]) {
      assert.equal(
        billingAdminMessages[key],
        key,
        `expected message key ${key} in messages.ts`
      )
    }

    const requests = []
    const services = createAdminServices({
      baseUrl: "https://example.test/v1",
      auth: {
        authFetch: async (url, init) => {
          requests.push({
            url: String(url),
            method: init?.method ?? "GET",
            body: init?.body ? JSON.parse(String(init.body)) : undefined,
          })
          return new Response(
            JSON.stringify({ id: "psp_unused_1", deleted: true }),
            {
              status: 200,
              headers: { "Content-Type": "application/json" },
            }
          )
        },
      },
      merchant: { id: "m_1", slug: "acme", display_name: "Acme" },
    })
    const queryClient = new QueryClient({
      defaultOptions: { queries: { retry: false } },
    })

    const unusedLivePSP = {
      id: "psp_unused_1",
      key: "stripe-fresh",
      rail: "stripe",
      environment: "test",
      account_id: "acct_unused_1",
      archived: false,
      deletable: true,
      takes_new_payments: false,
      open_obligations: 0,
      armed: true,
      status: "active",
      status_reason: null,
      freshness: { state: "current" },
      credentials: {
        secret_key: { configured: true, required: true, validated_at: null },
      },
      revision: 1,
      created_at: "2026-12-08T00:00:00Z",
      updated_at: "2026-12-08T00:00:00Z",
    }

    const renderRow = (psp, edits) =>
      renderToStaticMarkup(
        React.createElement(
          QueryClientProvider,
          { client: queryClient },
          React.createElement(
            AdminContext.Provider,
            {
              value: {
                host: {},
                services,
                activeMerchant: {
                  id: "m_1",
                  slug: "acme",
                  display_name: "Acme",
                },
                basePath: "/admin/billing",
              },
            },
            React.createElement(
              ConfirmContext.Provider,
              { value: async () => true },
              React.createElement(
                "table",
                null,
                React.createElement(
                  "tbody",
                  null,
                  React.createElement(PSPRow, {
                    psp,
                    railDefinitions: [],
                    vaultKinds: {},
                    edits,
                  })
                )
              )
            )
          )
        )
      )

    try {
      const deletableLiveHtml = renderRow(unusedLivePSP, true)
      assert.ok(
        deletableLiveHtml.includes(">Delete</button>"),
        "deletable live PSP with edits enabled must render Delete button"
      )
      assert.equal(
        deletableLiveHtml.includes(">Archive</button>"),
        false,
        "deletable live PSP must not render Archive button"
      )

      const usedLiveHtml = renderRow({ ...unusedLivePSP, deletable: false }, true)
      assert.ok(
        usedLiveHtml.includes(">Archive</button>"),
        "non-deletable live PSP must render Archive button"
      )
      assert.equal(
        usedLiveHtml.includes(">Delete</button>"),
        false,
        "non-deletable live PSP must not render Delete button"
      )

      const deletableArchivedHtml = renderRow(
        { ...unusedLivePSP, archived: true, status: "archived", deletable: true },
        true
      )
      assert.ok(
        deletableArchivedHtml.includes(">Unarchive</button>"),
        "deletable archived PSP must still render Unarchive button"
      )
      assert.ok(
        deletableArchivedHtml.includes(">Delete</button>"),
        "deletable archived PSP must render Delete button"
      )

      const readOnlyHtml = renderRow(unusedLivePSP, false)
      assert.equal(
        readOnlyHtml.includes(">Delete</button>"),
        false,
        "read-only view must not render Delete button"
      )

      const req = buildDeletePSPRequest(unusedLivePSP)
      assert.equal(req.confirm.title, "Delete stripe-fresh?")
      assert.equal(
        req.confirm.description,
        "This PSP has no subscriptions, payments, or history and will be permanently removed."
      )
      assert.equal(req.confirm.confirmLabel, "Delete PSP")
      assert.equal(req.id, "psp_unused_1")

      const mutation = services.adminMutations.deletePSP(queryClient)
      await mutation.mutationFn(req.id)
      assert.equal(requests.length, 1)
      assert.equal(requests[0].method, "DELETE")
      assert.equal(requests[0].url, "https://example.test/v1/psps/psp_unused_1")
    } finally {
      queryClient.clear()
    }
  })

  it("omits Clear credentials from EditPSPDialogFooter, leaves datalink_username unmasked, and adds eye reveal toggle to SecretInput", async () => {
    const { billingAdminMessages } = await ssr.ssrLoadModule("/src/admin/messages.ts")
    for (const key of ["Show value", "Hide value"]) {
      assert.equal(
        billingAdminMessages[key],
        key,
        `expected message key ${key} in messages.ts`
      )
    }

    const footerHtml = renderWithServices(
      React.createElement(EditPSPDialogFooter, {
        saveDisabled: false,
        saving: false,
        hasEditableCredentials: true,
      })
    )
    assert.ok(footerHtml.includes("Save"))
    assert.equal(
      footerHtml.includes('data-testid="psp-clear-credentials"'),
      false,
      "EditPSPDialogFooter must not render Clear credentials"
    )
    assert.equal(footerHtml.includes("Clear credentials"), false)

    const ccbillInputsHtml = renderWithServices(
      React.createElement(PSPCredentialInputs, {
        idPrefix: "edit-ccbill",
        rail: "ccbill",
        credentialKeys: ["salt", "datalink_username", "datalink_password"],
        values: {
          salt: "",
          datalink_username: "dl_user",
          datalink_password: "",
        },
        onChange: () => {},
      })
    )
    // datalink_username renders as an unmasked text input (no data-secret-input).
    const usernameMatch = ccbillInputsHtml.match(
      /<input[^>]*name="datalink_username"[^>]*>/
    )
    assert.ok(usernameMatch, "expected datalink_username input")
    assert.equal(
      usernameMatch[0].includes("data-secret-input"),
      false,
      "datalink_username must not be masked with data-secret-input"
    )

    // salt and datalink_password render SecretInput with masked state and eye toggle button.
    const secretInputs = ccbillInputsHtml.match(/data-secret-input="masked"/g) ?? []
    assert.equal(
      secretInputs.length,
      2,
      "expected exactly 2 masked SecretInput fields (salt and datalink_password)"
    )
    const eyeToggles =
      ccbillInputsHtml.match(/data-testid="secret-input-toggle"/g) ?? []
    assert.equal(
      eyeToggles.length,
      2,
      "expected eye reveal toggle on each SecretInput"
    )
    assert.ok(ccbillInputsHtml.includes('aria-label="Show value"'))
  })

  it("renders archived PSPs with open obligations or catching_up freshness as Archived, never Catching up or Draining", () => {
    const archivedPsp = {
      id: "psp_arch_conn_1",
      key: "nmi-archived",
      rail: "nmi",
      environment: "test",
      account: { gateway_id: "gw_arch_conn" },
      status: "archived",
      archived: true,
      takes_new_payments: false,
      armed: false,
      open_obligations: 4,
      freshness: {
        known_through: "2026-12-01T00:00:00Z",
        cause: "catching_up",
        stale_since: "2026-12-01T00:00:00Z",
      },
      credentials: {},
      revision: 3,
      created_at: "2026-01-01T00:00:00Z",
      updated_at: "2026-12-01T00:00:00Z",
    }

    const html = renderWithServices(React.createElement(ConnectionsPage), {
      pathname: "/admin/billing/ops/connections",
      access: { merchant_config: "update" },
      seed: (qc, services) => {
        qc.setQueryData(services.adminQueries.connections().queryKey, {
          data: [
            {
              psp: archivedPsp,
              webhooks: {
                last_received_at: null,
                errors: 0,
                errors_since: "2026-12-01T00:00:00Z",
              },
              reads: { queued: 0 },
            },
          ],
        })
        qc.setQueryData(services.importQueries.providerReads().queryKey, {
          data: [],
        })
        qc.setQueryData(services.adminQueries.psps().queryKey, {
          data: [archivedPsp],
        })
        qc.setQueryData(
          services.importQueries.list({}, 25, undefined).queryKey,
          {
            data: [],
            next_cursor: "",
          }
        )
      },
    })

    assert.ok(
      html.includes("Archived"),
      "Connections must label archived PSP as Archived"
    )
    assert.ok(
      html.includes("Historical only: reads and writes are paused."),
      "Connections must explain that archived PSP reads and writes are paused"
    )
    assert.equal(
      html.includes("Catching up"),
      false,
      "Connections must never label an archived PSP as Catching up"
    )
    assert.equal(
      html.includes("Draining"),
      false,
      "Connections must never label an archived PSP as Draining"
    )
    assert.equal(
      html.includes(
        "existing subscriptions, refunds and webhooks still use it"
      ),
      false,
      "Connections must never claim an archived PSP still processes subscriptions/webhooks"
    )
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
          deployment: {
            active: true,
            onSelect: () => {},
          },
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
    assert.ok(
      deploymentHtml.includes('data-scope="deployment"'),
      "active Deployment scope must mark switcher as deployment"
    )
    assert.ok(
      deploymentHtml.includes("Deployment") &&
        deploymentHtml.includes("Server-wide"),
      "active Deployment scope must display Deployment and Server-wide even with 0 merchants"
    )
    assert.ok(deploymentHtml.includes("/admin/deployment/settings"))
    assert.ok(deploymentHtml.includes("/admin/deployment/operators"))
    assert.ok(deploymentHtml.includes("/admin/deployment/merchants"))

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
    assert.equal(
      merchantOnlyHtml.includes('data-scope="deployment"'),
      false,
      "merchant-only shell must never activate deployment scope"
    )
    assert.equal(
      merchantOnlyHtml.includes("Server-wide"),
      false,
      "merchant-only shell must not display deployment scope subtitle"
    )
    assert.ok(merchantOnlyHtml.includes("Acme"))
  })

  it("shows non-alarming Solana one-time-only capability hint only when solana_rebilling is false", () => {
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

    function renderPspsTab(solanaRebilling) {
      const queryClient = new QueryClient({
        defaultOptions: { queries: { gcTime: 0, retry: false } },
      })
      const merchant = { id: "m_1", slug: "acme", display_name: "Acme" }
      const services = createAdminServices({
        baseUrl: "https://example.test/v1",
        auth: stubAuth,
        merchant,
      })
      queryClient.setQueryData(services.adminQueries.access().queryKey, {
        ...emptyAccess,
        merchant_config: "read",
      })
      queryClient.setQueryData(services.adminQueries.config().queryKey, {
        capabilities: {
          route_groups: { merchant_config: true },
          features: {
            merchant_config_edits: false,
            solana_rebilling: solanaRebilling,
          },
        },
        currencies: [],
        rails: [
          {
            rail: "solana",
            environments: ["mainnet", "devnet"],
            credential_keys: [],
          },
          {
            rail: "stripe",
            environments: ["live", "test"],
            credential_keys: ["secret_key"],
          },
        ],
        usage: false,
      })
      queryClient.setQueryData(services.adminQueries.rails().queryKey, [
        {
          rail: "solana",
          environments: ["mainnet", "devnet"],
          credential_keys: [],
        },
        {
          rail: "stripe",
          environments: ["live", "test"],
          credential_keys: ["secret_key"],
        },
      ])
      queryClient.setQueryData(services.adminQueries.cardVaults().queryKey, {
        data: [],
        has_more: false,
        next_cursor: null,
      })
      queryClient.setQueryData(
        services.adminQueries.merchantControls().queryKey,
        {
          provider_writes_enabled: true,
          renewal_dispatch_enabled: true,
        }
      )
      queryClient.setQueryData(services.adminQueries.psps().queryKey, {
        data: [
          {
            id: "psp_sol",
            key: "sol-main",
            rail: "solana",
            environment: "mainnet",
            treasury: "7xKXtg2CW87d97TXJSDpbD5jBkheTqA83TZRuJosgAsU",
            status: "active",
            takes_new_payments: true,
            archived: false,
            revision: 1,
            open_obligations: 0,
            credentials: {},
          },
          {
            id: "psp_str",
            key: "stripe-live",
            rail: "stripe",
            environment: "live",
            account_id: "acct_123",
            status: "active",
            takes_new_payments: true,
            archived: false,
            revision: 1,
            open_obligations: 0,
            credentials: {},
          },
        ],
        has_more: false,
        next_cursor: null,
      })
      try {
        return renderToStaticMarkup(
          React.createElement(
            QueryClientProvider,
            { client: queryClient },
            React.createElement(
              AdminUIContext.Provider,
              { value: { namespace: "test:" } },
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
                  ConfirmProvider,
                  null,
                  React.createElement(PSPsTab)
                )
              )
            )
          )
        )
      } finally {
        queryClient.clear()
      }
    }

    const unarmedHtml = renderPspsTab(false)
    assert.ok(
      unarmedHtml.includes('data-testid="psp-solana-capability"'),
      "Solana PSP row should render capability hint when solana_rebilling is false"
    )
    assert.ok(
      unarmedHtml.includes(SOLANA_ONE_TIME_ONLY_HINT),
      "hint text must match expected wording"
    )
    assert.equal(
      unarmedHtml.split('data-testid="psp-solana-capability"').length - 1,
      1,
      "only the Solana PSP row (not Stripe) should show the Solana capability hint"
    )

    const armedHtml = renderPspsTab(true)
    assert.equal(
      armedHtml.includes('data-testid="psp-solana-capability"'),
      false,
      "Solana PSP row must not show unarmed hint when solana_rebilling is true"
    )
  })

  it("shows NMI built-in vaults in CustodySettings, removes Card vault subtitle from CCBill and Solana, and keeps Settings free of operational stats", () => {
    const nmiPsp = {
      id: "psp_nmi_live",
      key: "mobius",
      rail: "nmi",
      environment: "live",
      gateway_id: "579145",
      archived: false,
      takes_new_payments: true,
      open_obligations: 0,
      armed: true,
      status: "active",
      status_reason: null,
      card_vault: "",
      card_storage_options: ["", "bt-live"],
      freshness: { current: true, cause: "" },
      credentials: {
        security_key: { configured: true, required: true, validated_at: null },
      },
      revision: 1,
      created_at: "2026-01-01T00:00:00Z",
      updated_at: "2026-01-01T00:00:00Z",
    }
    const nmiArchivedPsp = {
      ...nmiPsp,
      id: "psp_nmi_old",
      key: "mobius-old",
      gateway_id: "111222",
      archived: true,
      takes_new_payments: false,
      status: "archived",
    }
    const ccbillPsp = {
      id: "psp_ccbill",
      key: "ccbill-main",
      rail: "ccbill",
      environment: "sandbox",
      client_accnum: "900001",
      subaccounts: [{ subaccount: "0000", default: true, salt_configured: true }],
      archived: false,
      takes_new_payments: false,
      open_obligations: 0,
      armed: true,
      status: "active",
      status_reason: null,
      card_storage_options: null,
      freshness: { current: true, cause: "" },
      credentials: {},
      revision: 1,
      created_at: "2026-01-01T00:00:00Z",
      updated_at: "2026-01-01T00:00:00Z",
    }
    const solanaPsp = {
      id: "psp_solana",
      key: "solana-dev",
      rail: "solana",
      environment: "devnet",
      treasury: "So11111111111111111111111111111111111111112",
      archived: false,
      takes_new_payments: true,
      open_obligations: 0,
      armed: true,
      status: "active",
      status_reason: null,
      card_storage_options: null,
      freshness: { current: true, cause: "" },
      credentials: {},
      revision: 1,
      created_at: "2026-01-01T00:00:00Z",
      updated_at: "2026-01-01T00:00:00Z",
    }
    const btVault = {
      key: "bt-live",
      kind: "basis_theory",
      environment: "live",
      account_id: "ten_12345",
      settings: { public_api_key: "key_pub" },
      credentials: {
        api_key: { configured: true, required: true, validated_at: null },
      },
      archived: false,
      revision: 1,
    }

    const html = renderWithServices(React.createElement(PSPsTab), {
      pathname: "/admin/billing/settings/psps",
      access: { merchant_config: "update", metrics: true },
      seed: (qc, services) => {
        qc.setQueryData(services.adminQueries.config().queryKey, {
          capabilities: { features: { merchant_config_edits: true } },
          public_url: "https://billing.example.com",
          rails: [],
        })
        qc.setQueryData(services.adminQueries.rails().queryKey, [])
        qc.setQueryData(services.adminQueries.psps().queryKey, {
          data: [nmiPsp, nmiArchivedPsp, ccbillPsp, solanaPsp],
        })
        qc.setQueryData(services.adminQueries.cardVaults().queryKey, {
          data: [btVault],
        })
      },
    })

    // Built-in NMI vaults appear alongside external Basis Theory vault in CustodySettings.
    assert.ok(html.includes('data-vault="bt-live"'))
    assert.ok(html.includes('data-vault="psp:mobius"'))
    assert.ok(html.includes('data-vault-builtin="nmi"'))
    assert.ok(html.includes('data-vault="psp:mobius-old"'))
    assert.ok(html.includes("Built-in"))
    assert.ok(html.includes("Uses PSP credentials"))
    assert.ok(html.includes("Managed on PSP"))
    assert.ok(html.includes("Gateway ID 579145"))
    assert.ok(html.includes("Gateway ID 111222"))

    // CCBill and Solana never appear as built-in card vaults.
    assert.equal(html.includes('data-vault="psp:ccbill-main"'), false)
    assert.equal(html.includes('data-vault="psp:solana-dev"'), false)

    // CCBill and Solana PSP rows must NOT show "Card vault:" subtitle, while NMI does.
    const ccbillRow = html.match(/<tr[^>]*data-psp="ccbill-main"[\s\S]*?<\/tr>/)?.[0] ?? ""
    const solanaRow = html.match(/<tr[^>]*data-psp="solana-dev"[\s\S]*?<\/tr>/)?.[0] ?? ""
    const nmiRow = html.match(/<tr[^>]*data-psp="mobius"[\s\S]*?<\/tr>/)?.[0] ?? ""
    assert.ok(ccbillRow.length > 0)
    assert.ok(solanaRow.length > 0)
    assert.ok(nmiRow.length > 0)
    assert.equal(
      ccbillRow.includes('data-testid="psp-card-storage"'),
      false,
      "CCBill PSP row must not display Card vault subtitle"
    )
    assert.equal(
      solanaRow.includes('data-testid="psp-card-storage"'),
      false,
      "Solana PSP row must not display Card vault subtitle"
    )
    assert.ok(
      nmiRow.includes('data-testid="psp-card-storage"'),
      "NMI PSP row must display Card vault subtitle"
    )
    assert.ok(nmiRow.includes("Self-vaulted (NMI)"))

    // Built-in vault rows are read-only (no Edit button).
    const builtInRow = html.match(/<tr[^>]*data-vault="psp:mobius"[\s\S]*?<\/tr>/)?.[0] ?? ""
    assert.ok(builtInRow.length > 0)
    assert.equal(builtInRow.includes(">Edit<"), false)

    // Settings stays pure config: zero operational stats rendered here.
    assert.equal(html.includes("Payment providers (30d activity)"), false)
    assert.equal(html.includes("Card vaults (stored cards)"), false)
    assert.equal(html.includes("30d charges"), false)
    assert.equal(html.includes("Vaulted cards"), false)

    // CustodySettings standalone also renders built-in NMI vault when external vaults list is empty.
    const standaloneHtml = renderWithServices(
      React.createElement(CustodySettings, {
        psps: [nmiPsp, ccbillPsp, solanaPsp],
      }),
      {
        access: { merchant_config: "read" },
        seed: (qc, services) => {
          qc.setQueryData(services.adminQueries.cardVaults().queryKey, {
            data: [],
          })
        },
      }
    )
    assert.ok(standaloneHtml.includes('data-vault="psp:mobius"'))
    assert.equal(standaloneHtml.includes('data-vault="psp:ccbill-main"'), false)
    assert.equal(standaloneHtml.includes('data-vault="psp:solana-dev"'), false)

    // H1: Neither Add PSP nor Edit PSP renders "Card vault" for CCBill or Solana, while NMI & Stripe do.
    assert.equal(railSupportsCardVaultSelection("ccbill"), false)
    assert.equal(railSupportsCardVaultSelection("solana"), false)
    assert.equal(railSupportsCardVaultSelection("nmi"), true)
    assert.equal(railSupportsCardVaultSelection("stripe"), true)
    assert.deepEqual(editPSPCardVaultOptions(ccbillPsp), [])
    assert.deepEqual(editPSPCardVaultOptions(solanaPsp), [])
    assert.deepEqual(editPSPCardVaultOptions(nmiPsp), ["", "bt-live"])

    const ccbillVaultFieldHtml = renderWithServices(
      React.createElement(PSPCardVaultSelectField, {
        rail: "ccbill",
        id: "pv-card-vault",
        options: [""],
        value: "",
        vaultKinds: {},
        onChange: () => {},
      }),
      { access: { merchant_config: "update" } }
    )
    const solanaVaultFieldHtml = renderWithServices(
      React.createElement(PSPCardVaultSelectField, {
        rail: "solana",
        id: "pv-card-vault",
        options: [""],
        value: "",
        vaultKinds: {},
        onChange: () => {},
      }),
      { access: { merchant_config: "update" } }
    )
    const nmiVaultFieldHtml = renderWithServices(
      React.createElement(PSPCardVaultSelectField, {
        rail: "nmi",
        id: "pv-card-vault",
        options: ["", "bt-live"],
        value: "",
        vaultKinds: { "bt-live": "basis_theory" },
        onChange: () => {},
      }),
      { access: { merchant_config: "update" } }
    )
    assert.equal(ccbillVaultFieldHtml.includes("Card vault"), false)
    assert.equal(solanaVaultFieldHtml.includes("Card vault"), false)
    assert.ok(nmiVaultFieldHtml.includes("Card vault"))
    assert.ok(nmiVaultFieldHtml.includes("Self-vaulted (NMI)"))

    // M4: CustodySettings shows skeleton while cardVaults is pending (no partial pop-in of built-in rows).
    const pendingCustodyHtml = renderWithServices(
      React.createElement(CustodySettings, { psps: [nmiPsp] }),
      { access: { merchant_config: "read" } }
    )
    assert.ok(pendingCustodyHtml.includes('data-skeleton="card-vaults"'))
    assert.equal(pendingCustodyHtml.includes('data-vault="psp:mobius"'), false)
  })

  it("renders CustodySettings error alert when cardVaults query fails", async () => {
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
    assert.ok(errorHtml.includes("Retry"))
  })

  it("renders separate PSP 30d activity and Card vault stats on /ops/connections with loading, unused, permission, and error states", async () => {
    const nmiPsp = {
      id: "psp_nmi_1",
      key: "mobius",
      rail: "nmi",
      environment: "live",
      gateway_id: "579145",
      archived: false,
      takes_new_payments: true,
      open_obligations: 0,
      armed: true,
      status: "active",
      status_reason: null,
      freshness: { current: true, cause: "" },
      credentials: {},
      revision: 1,
      created_at: "2026-01-01T00:00:00Z",
      updated_at: "2026-01-01T00:00:00Z",
    }
    const ccbillPsp = {
      id: "psp_ccbill_1",
      key: "ccbill",
      rail: "ccbill",
      environment: "sandbox",
      client_accnum: "900001",
      subaccounts: [{ subaccount: "0000", default: true, salt_configured: true }],
      archived: false,
      takes_new_payments: false,
      open_obligations: 0,
      armed: true,
      status: "active",
      status_reason: null,
      freshness: { current: true, cause: "" },
      credentials: {},
      revision: 1,
      created_at: "2026-01-01T00:00:00Z",
      updated_at: "2026-01-01T00:00:00Z",
    }
    const connectionsData = {
      data: [
        {
          psp: nmiPsp,
          webhooks: {
            last_received_at: "2026-12-06T10:00:00Z",
            errors: 0,
            errors_since: "2026-12-05T00:00:00Z",
          },
          reads: { queued: 0 },
          active_subscriptions: 2186,
        },
        {
          psp: ccbillPsp,
          webhooks: {
            last_received_at: null,
            errors: 0,
            errors_since: "2026-12-05T00:00:00Z",
          },
          reads: { queued: 0 },
          active_subscriptions: 0,
        },
      ],
    }
    const vaultStatsData = {
      data: [
        {
          key: "bt-live",
          kind: "basis_theory",
          built_in: false,
          psp_id: null,
          environment: "live",
          account_id: "ten_bt_live",
          archived: false,
          payment_methods_count: 0,
          unique_customers_count: 0,
        },
        {
          key: "mobius",
          kind: "nmi",
          built_in: true,
          psp_id: "psp_nmi_1",
          rail: "nmi",
          environment: "live",
          account_id: "579145",
          archived: false,
          payment_methods_count: 18010,
          unique_customers_count: 17500,
        },
      ],
    }

    // 1. Populated state with metrics access: shows 30d charges, multi-currency volume, active subs, and vault stats + Unused badge.
    const fullHtml = renderWithServices(React.createElement(ConnectionsPage), {
      pathname: "/admin/billing/ops/connections",
      access: { merchant_config: "read", metrics: true },
      seed: (qc, services) => {
        qc.setQueryData(
          services.adminQueries.connections().queryKey,
          connectionsData
        )
        qc.setQueryData(services.importQueries.providerReads().queryKey, {
          data: [],
        })
        qc.setQueryData(services.adminQueries.psps().queryKey, {
          data: [nmiPsp, ccbillPsp],
        })
        qc.setQueryData(
          services.importQueries.list({}, 25, undefined).queryKey,
          { data: [], next_cursor: "" }
        )
        qc.setQueryData(
          services.adminQueries.cardVaultStats().queryKey,
          vaultStatsData
        )
        qc.setQueryData(
          services.adminQueries.widgetMetrics(PSP_CHARGES_30D_QUERY).queryKey,
          {
            timezone: "UTC",
            range: { from: "2026-11-07", to: "2026-12-07" },
            columns: [
              { name: "psp", kind: "dimension" },
              { name: "payments", kind: "measure" },
            ],
            rows: [["psp_nmi_1", 2925]],
            truncated: false,
            freshness: [],
            known_through: null,
          }
        )
        qc.setQueryData(
          services.adminQueries.widgetMetrics(PSP_VOLUME_30D_QUERY).queryKey,
          {
            timezone: "UTC",
            range: { from: "2026-11-07", to: "2026-12-07" },
            columns: [
              { name: "psp", kind: "dimension" },
              { name: "currency", kind: "dimension" },
              { name: "cash", kind: "measure" },
            ],
            rows: [
              ["psp_nmi_1", "USD", "64883.00"],
              ["psp_nmi_1", "EUR", "120.50"],
            ],
            truncated: false,
            freshness: [],
            known_through: null,
          }
        )
      },
    })

    assert.ok(fullHtml.includes("Payment providers (30d activity)"))
    assert.ok(fullHtml.includes("Card vaults (stored cards)"))
    assert.ok(fullHtml.includes('data-psp-activity="mobius"'))
    assert.ok(fullHtml.includes("2,925"))
    assert.ok(fullHtml.includes("64,883.00 USD"))
    assert.ok(fullHtml.includes("120.50 EUR"))
    assert.ok(fullHtml.includes("2,186"))
    assert.ok(fullHtml.includes('data-vault-stats="bt-live"'))
    assert.ok(fullHtml.includes('data-vault-stats="psp:mobius"'))
    assert.ok(fullHtml.includes("Built-in (NMI)"))
    assert.ok(fullHtml.includes("Basis Theory"))
    assert.ok(fullHtml.includes("18,010"))
    assert.ok(fullHtml.includes("17,500"))
    assert.ok(
      fullHtml.includes('data-testid="vault-unused"'),
      "Idle/empty card vault must render Unused badge"
    )
    assert.equal(
      fullHtml.includes("30-day charge and volume metrics require metrics read access."),
      false
    )

    // 2. Without metrics access: gracefully notes permission requirement while keeping active subscriptions & vault stats.
    const noMetricsHtml = renderWithServices(
      React.createElement(ConnectionsPage),
      {
        pathname: "/admin/billing/ops/connections",
        access: { merchant_config: "read", metrics: false },
        seed: (qc, services) => {
          qc.setQueryData(
            services.adminQueries.connections().queryKey,
            connectionsData
          )
          qc.setQueryData(services.importQueries.providerReads().queryKey, {
            data: [],
          })
          qc.setQueryData(services.adminQueries.psps().queryKey, {
            data: [nmiPsp, ccbillPsp],
          })
          qc.setQueryData(
            services.importQueries.list({}, 25, undefined).queryKey,
            { data: [], next_cursor: "" }
          )
          qc.setQueryData(
            services.adminQueries.cardVaultStats().queryKey,
            vaultStatsData
          )
        },
      }
    )
    assert.ok(
      noMetricsHtml.includes(
        "30-day charge and volume metrics require metrics read access."
      )
    )
    assert.ok(noMetricsHtml.includes("2,186"))
    assert.ok(noMetricsHtml.includes("18,010"))

    // 3. Loading state: never flashes empty states for PSP activity or Card vaults.
    const loadingHtml = renderWithServices(
      React.createElement(ConnectionsPage),
      {
        pathname: "/admin/billing/ops/connections",
        access: { merchant_config: "read", metrics: true },
      }
    )
    assert.ok(loadingHtml.includes('data-skeleton="psp-activity"'))
    assert.ok(loadingHtml.includes('data-skeleton="card-vault-stats"'))
    assert.equal(loadingHtml.includes("No payment account activity yet."), false)
    assert.equal(loadingHtml.includes("No card vaults configured yet."), false)

    // 4. Error state: renders alert cleanly on card vault stats error and metrics error.
    const errorHtml = await renderWithServicesAsync(
      React.createElement(ConnectionsPage),
      {
        pathname: "/admin/billing/ops/connections",
        access: { merchant_config: "read", metrics: true },
        seed: async (qc, services) => {
          qc.setQueryData(
            services.adminQueries.connections().queryKey,
            connectionsData
          )
          qc.setQueryData(services.importQueries.providerReads().queryKey, {
            data: [],
          })
          qc.setQueryData(
            services.importQueries.list({}, 25, undefined).queryKey,
            { data: [], next_cursor: "" }
          )
          await qc
            .fetchQuery({
              queryKey: services.adminQueries.cardVaultStats().queryKey,
              queryFn: () => Promise.reject(new Error("Vault stats unavailable")),
              retry: false,
            })
            .catch(() => {})
          await qc
            .fetchQuery({
              queryKey: services.adminQueries.widgetMetrics(
                PSP_CHARGES_30D_QUERY
              ).queryKey,
              queryFn: () =>
                Promise.reject(new Error("Metrics backend unavailable")),
              retry: false,
            })
            .catch(() => {})
        },
      }
    )
    assert.ok(errorHtml.includes('role="alert"'))
    assert.ok(errorHtml.includes("Vault stats unavailable"))
    assert.ok(errorHtml.includes("Metrics backend unavailable"))
    assert.equal(errorHtml.includes("No card vaults configured yet."), false)

    // 5. H2 + L10: Solana 30d gross volume formats USDC and SOL without duplicate currency suffixes
    //    and defensively sums duplicate (psp, currency) rows.
    assert.equal(formatVolumeAmount("250.5", "USDC").includes("USDC USDC"), false)
    assert.ok(formatVolumeAmount("250.5", "USDC").includes("USDC"))
    assert.equal(formatVolumeAmount("1.5", "SOL").includes("SOL 1.50 SOL"), false)
    assert.equal((formatVolumeAmount("1.5", "SOL").match(/SOL/g) ?? []).length, 1)
    assert.ok(formatVolumeAmount("1450.5", "USD").endsWith(" USD"))

    const solanaPsp = {
      id: "psp_solana_1",
      key: "solana-main",
      rail: "solana",
      environment: "mainnet",
      treasury: "So11111111111111111111111111111111111111112",
      archived: false,
      takes_new_payments: true,
      open_obligations: 0,
      armed: true,
      status: "active",
      status_reason: null,
      freshness: { current: true, cause: "" },
      credentials: {},
      revision: 1,
      created_at: "2026-01-01T00:00:00Z",
      updated_at: "2026-01-01T00:00:00Z",
    }
    const solanaHtml = renderWithServices(React.createElement(ConnectionsPage), {
      pathname: "/admin/billing/ops/connections",
      access: { merchant_config: "read", metrics: true },
      seed: (qc, services) => {
        qc.setQueryData(services.adminQueries.connections().queryKey, {
          data: [
            {
              psp: solanaPsp,
              webhooks: {
                last_received_at: null,
                errors: 0,
                errors_since: "2026-12-05T00:00:00Z",
              },
              reads: { queued: 0 },
              active_subscriptions: 12,
            },
          ],
        })
        qc.setQueryData(services.importQueries.providerReads().queryKey, {
          data: [],
        })
        qc.setQueryData(services.adminQueries.psps().queryKey, {
          data: [solanaPsp],
        })
        qc.setQueryData(
          services.importQueries.list({}, 25, undefined).queryKey,
          { data: [], next_cursor: "" }
        )
        qc.setQueryData(services.adminQueries.cardVaultStats().queryKey, {
          data: [],
        })
        qc.setQueryData(
          services.adminQueries.widgetMetrics(PSP_CHARGES_30D_QUERY).queryKey,
          {
            timezone: "UTC",
            range: { from: "2026-11-07", to: "2026-12-07" },
            columns: [
              { name: "psp", kind: "dimension" },
              { name: "payments", kind: "measure" },
            ],
            rows: [["psp_solana_1", 19]],
            truncated: false,
            freshness: [],
            known_through: null,
          }
        )
        qc.setQueryData(
          services.adminQueries.widgetMetrics(PSP_VOLUME_30D_QUERY).queryKey,
          {
            timezone: "UTC",
            range: { from: "2026-11-07", to: "2026-12-07" },
            columns: [
              { name: "psp", kind: "dimension" },
              { name: "currency", kind: "dimension" },
              { name: "cash", kind: "measure" },
            ],
            rows: [
              ["psp_solana_1", "USDC", "100.25"],
              ["psp_solana_1", "USDC", "150.25"],
              ["psp_solana_1", "SOL", "1.5"],
            ],
            truncated: false,
            freshness: [],
            known_through: null,
          }
        )
      },
    })
    assert.ok(solanaHtml.includes("250.5 USDC"))
    assert.equal(solanaHtml.includes("USDC USDC"), false)
    assert.equal(solanaHtml.includes("SOL SOL"), false)
    assert.equal(/SOL[^<]*SOL/.test(solanaHtml), false)

    // 6. L8: Partial metrics failure keeps the healthy column rendered.
    const partialErrorHtml = await renderWithServicesAsync(
      React.createElement(ConnectionsPage),
      {
        pathname: "/admin/billing/ops/connections",
        access: { merchant_config: "read", metrics: true },
        seed: async (qc, services) => {
          qc.setQueryData(
            services.adminQueries.connections().queryKey,
            connectionsData
          )
          qc.setQueryData(services.importQueries.providerReads().queryKey, {
            data: [],
          })
          qc.setQueryData(
            services.importQueries.list({}, 25, undefined).queryKey,
            { data: [], next_cursor: "" }
          )
          qc.setQueryData(
            services.adminQueries.cardVaultStats().queryKey,
            vaultStatsData
          )
          await qc
            .fetchQuery({
              queryKey: services.adminQueries.widgetMetrics(
                PSP_CHARGES_30D_QUERY
              ).queryKey,
              queryFn: () => Promise.reject(new Error("Charges query failed")),
              retry: false,
            })
            .catch(() => {})
          qc.setQueryData(
            services.adminQueries.widgetMetrics(PSP_VOLUME_30D_QUERY).queryKey,
            {
              timezone: "UTC",
              range: { from: "2026-11-07", to: "2026-12-07" },
              columns: [
                { name: "psp", kind: "dimension" },
                { name: "currency", kind: "dimension" },
                { name: "cash", kind: "measure" },
              ],
              rows: [["psp_nmi_1", "USD", "64883.00"]],
              truncated: false,
              freshness: [],
              known_through: null,
            }
          )
        },
      }
    )
    assert.ok(partialErrorHtml.includes("Charges query failed"))
    assert.ok(
      partialErrorHtml.includes("64,883.00 USD"),
      "Volume column must still render when only charges query failed"
    )

    // 7. M5: ?psp=<key> and ?psp=<id> focus filtering on both stats sections (case-insensitive vault match, no flash while loading).
    const nmiWithExtVault = { ...nmiPsp, card_vault: "BT-LIVE" }
    const otherVault = {
      key: "hs-other",
      kind: "hyperswitch",
      built_in: false,
      psp_id: null,
      environment: "live",
      account_id: "mer_other",
      archived: false,
      payment_methods_count: 5,
      unique_customers_count: 5,
    }
    const focusSeed = (qc, services) => {
      qc.setQueryData(services.adminQueries.connections().queryKey, {
        data: [
          { ...connectionsData.data[0], psp: nmiWithExtVault },
          connectionsData.data[1],
        ],
      })
      qc.setQueryData(services.importQueries.providerReads().queryKey, {
        data: [],
      })
      qc.setQueryData(services.adminQueries.psps().queryKey, {
        data: [nmiWithExtVault, ccbillPsp],
      })
      qc.setQueryData(
        services.importQueries.list({ psp: "mobius" }, 25, undefined).queryKey,
        { data: [], next_cursor: "" }
      )
      qc.setQueryData(
        services.importQueries.list({ psp: "psp_nmi_1" }, 25, undefined)
          .queryKey,
        { data: [], next_cursor: "" }
      )
      qc.setQueryData(services.adminQueries.cardVaultStats().queryKey, {
        data: [...vaultStatsData.data, otherVault],
      })
    }
    for (const search of ["?psp=mobius", "?psp=psp_nmi_1"]) {
      const focusedStatsHtml = renderWithServices(
        React.createElement(ConnectionsPage),
        {
          pathname: "/admin/billing/ops/connections",
          search,
          access: { merchant_config: "read", metrics: false },
          seed: focusSeed,
        }
      )
      assert.ok(focusedStatsHtml.includes('data-psp-activity="mobius"'))
      assert.equal(
        focusedStatsHtml.includes('data-psp-activity="ccbill"'),
        false
      )
      assert.ok(focusedStatsHtml.includes('data-vault-stats="psp:mobius"'))
      assert.ok(
        focusedStatsHtml.includes('data-vault-stats="bt-live"'),
        `focus ${search} must include selected external vault case-insensitively`
      )
      assert.equal(
        focusedStatsHtml.includes('data-vault-stats="hs-other"'),
        false,
        `focus ${search} must exclude unrelated external vaults`
      )
    }
    // Loading connections while ?psp=<id> is set must show skeleton instead of empty-filter flash.
    const focusLoadingHtml = renderWithServices(
      React.createElement(ConnectionsPage),
      {
        pathname: "/admin/billing/ops/connections",
        search: "?psp=psp_nmi_1",
        access: { merchant_config: "read", metrics: false },
        seed: (qc, services) => {
          qc.setQueryData(services.adminQueries.cardVaultStats().queryKey, {
            data: [otherVault],
          })
        },
      }
    )
    assert.ok(focusLoadingHtml.includes('data-skeleton="card-vault-stats"'))
    assert.equal(
      focusLoadingHtml.includes("No card vault matches this filter."),
      false
    )
  })

  it("renders TaxSettingsPage skeleton while loading and supports Anrok, Sphere, and HTTP external providers", async () => {
    const { TaxSettingsPage, TaxProviderForm, buildTaxProviderRequest } =
      await ssr.ssrLoadModule("/src/admin/pages/settings/tax.tsx")
    // Pending configuration shows skeleton instead of flashing Disabled (none) copy.
    const loadingHtml = renderWithServices(
      React.createElement(TaxSettingsPage),
      {
        pathname: "/admin/billing/settings/tax",
        access: { merchant_config: "update" },
      }
    )
    assert.ok(loadingHtml.includes('data-skeleton="tax-settings"'))
    assert.equal(loadingHtml.includes("Manual rates"), false)

    // Loaded external mode shows External provider, Anrok, Sphere, and HTTP rows.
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
    const anrokMinimalProvider = {
      key: "anrok-test",
      kind: "anrok",
      environment: "test",
      settings: {},
      credentials: { api_key: { configured: true, required: true } },
      active: false,
      archived: false,
      revision: 1,
    }
    const sphereProvider = {
      key: "sphere-global",
      kind: "sphere",
      environment: "live",
      settings: {
        default_product_id: "prod_saas_default",
      },
      credentials: { api_key: { configured: true, required: true } },
      active: false,
      archived: false,
      revision: 1,
    }
    const httpProvider = {
      key: "http-bridge",
      kind: "http",
      environment: "live",
      settings: {
        endpoint_url: "https://tax-bridge.example.com",
        timeout_seconds: 10,
      },
      credentials: { api_key: { configured: true, required: true } },
      active: false,
      archived: true,
      revision: 2,
    }
    const loadedHtml = renderWithServices(
      React.createElement(TaxSettingsPage),
      {
        pathname: "/admin/billing/settings/tax",
        access: { merchant_config: "update" },
        seed: (qc, services) => {
          qc.setQueryData(
            services.adminQueries.merchantConfiguration("Load tax settings")
              .queryKey,
            {
              display_name: "Shop",
              revision: 3,
              tax: {
                mode: "external",
                default_behavior: "exclusive",
                require_address: true,
                fallback_on_error: "fail_closed",
              },
            }
          )
          qc.setQueryData(services.adminQueries.taxProviders().queryKey, {
            data: [
              anrokProvider,
              anrokMinimalProvider,
              sphereProvider,
              httpProvider,
            ],
            has_more: false,
          })
        },
      }
    )
    assert.ok(loadedHtml.includes("External provider"))
    assert.ok(loadedHtml.includes("anrok-live"))
    assert.ok(loadedHtml.includes("api.anrok.com · saas-default"))
    assert.ok(loadedHtml.includes("anrok-test"))
    assert.ok(loadedHtml.includes("api.anrok.com"))
    assert.ok(loadedHtml.includes("http-bridge"))
    assert.ok(loadedHtml.includes("https://tax-bridge.example.com"))
    assert.ok(loadedHtml.includes("sphere-global"))
    assert.ok(loadedHtml.includes("Sphere"))
    assert.ok(loadedHtml.includes("prod_saas_default"))
    assert.equal(loadedHtml.includes("Manual rates"), false)
    assert.equal(loadedHtml.includes("Manual tax rates"), false)

    // Add form exposes Anrok, Sphere, and External HTTP kinds and shows default_product_id for Anrok.
    const anrokFormHtml = renderWithServices(
      React.createElement(TaxProviderForm, {
        provider: null,
        initialKind: "anrok",
        onClose: () => {},
      }),
      {
        pathname: "/admin/billing/settings/tax",
        access: { merchant_config: "update" },
      }
    )
    assert.ok(anrokFormHtml.includes('value="anrok"'))
    assert.ok(anrokFormHtml.includes('value="sphere"'))
    assert.ok(anrokFormHtml.includes('value="http"'))
    assert.ok(anrokFormHtml.includes("Default product ID (optional)"))
    assert.equal(anrokFormHtml.includes("HTTPS endpoint URL"), false)
    assert.equal(
      anrokFormHtml.includes('type="password"'),
      false,
      "TaxProviderForm must not render raw type=password inputs"
    )
    const anrokApiKeyMatch = anrokFormHtml.match(
      /<input[^>]*id="[^"]*tp-api-key"[^>]*>/
    )
    assert.ok(anrokApiKeyMatch, "expected tp-api-key input")
    assert.ok(
      anrokApiKeyMatch[0].includes('type="text"'),
      "tp-api-key must render as type=text"
    )
    assert.ok(
      anrokApiKeyMatch[0].includes('data-secret-input="masked"'),
      "tp-api-key must be masked via SecretInput"
    )
    assert.equal(
      (anrokFormHtml.match(/data-testid="secret-input-toggle"/g) ?? []).length,
      1,
      "expected eye reveal toggle on tp-api-key"
    )

    // Sphere form also shows default_product_id and sph_ placeholder.
    const sphereFormHtml = renderWithServices(
      React.createElement(TaxProviderForm, {
        provider: sphereProvider,
        onClose: () => {},
      }),
      {
        pathname: "/admin/billing/settings/tax",
        access: { merchant_config: "update" },
      }
    )
    assert.ok(sphereFormHtml.includes("prod_saas_default"))
    assert.equal(sphereFormHtml.includes("HTTPS endpoint URL"), false)

    // Edit form for HTTP keeps endpoint_url and hides default_product_id.
    const httpEditHtml = renderWithServices(
      React.createElement(TaxProviderForm, {
        provider: httpProvider,
        onClose: () => {},
      }),
      {
        pathname: "/admin/billing/settings/tax",
        access: { merchant_config: "update" },
      }
    )
    assert.ok(httpEditHtml.includes("HTTPS endpoint URL"))
    assert.ok(httpEditHtml.includes("https://tax-bridge.example.com"))
    assert.equal(httpEditHtml.includes("Default product ID (optional)"), false)

    // Payload builder: Anrok does not require endpoint_url and persists optional default_product_id.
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
    assert.deepEqual(anrokBuilt.body.settings, {
      default_product_id: "saas-core",
    })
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

    // Payload builder: HTTP still requires https:// endpoint_url.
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
    assert.ok("error" in httpBad)
    assert.ok(httpBad.error.includes("https://"))
  })

  it("renders Numeral tax provider rows and enforces Numeral environments and key prefixes", async () => {
    const {
      TaxSettingsPage,
      environmentsForTaxProviderKind,
      normalizeNumeralIPResolution,
      providerEndpointSummary,
      validateTaxProviderDraft,
    } = await ssr.ssrLoadModule("/src/admin/pages/settings/tax.tsx")
    const { billingAdminMessages } = await ssr.ssrLoadModule("/src/admin/messages.ts")

    assert.equal(normalizeNumeralIPResolution("  LENIENT "), "lenient")
    assert.equal(normalizeNumeralIPResolution("STRICT"), "strict")
    assert.equal(normalizeNumeralIPResolution("unknown"), "off")

    for (const key of [
      "Numeral",
      "Sandbox",
      "IP resolution",
      "Off (address only)",
      "Lenient (fallback to IP)",
      "Strict (IP when incomplete)",
      "Numeral live environment requires an API key starting with sk_prod_.",
      "Numeral sandbox environment requires an API key starting with sk_test_.",
    ]) {
      assert.equal(
        billingAdminMessages[key],
        key,
        `expected message key ${key} in messages.ts`
      )
    }

    assert.deepEqual(
      environmentsForTaxProviderKind("numeral").map((o) => o.value),
      ["live", "sandbox"]
    )
    assert.deepEqual(
      environmentsForTaxProviderKind("http").map((o) => o.value),
      ["live", "test"]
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

    // Validation enforces sk_prod_ / sk_test_ prefixes for Numeral without requiring endpoint_url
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

    // Bare prefix without key body is rejected for both live and sandbox.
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

    // HTTP still requires https:// endpoint URL
    const httpNoUrl = validateTaxProviderDraft({
      isEdit: false,
      providerKey: "custom-http",
      kind: "http",
      environment: "live",
      endpointUrl: "http://insecure.example.com",
      apiKey: "secret",
    })
    assert.ok(httpNoUrl && httpNoUrl.includes("https://"))

    // TaxSettingsPage renders both Numeral and HTTP rows cleanly
    const html = renderWithServices(React.createElement(TaxSettingsPage), {
      pathname: "/admin/billing/settings/tax",
      access: { merchant_config: "update" },
      seed: (qc, services) => {
        qc.setQueryData(
          services.adminQueries.merchantConfiguration("Load tax settings")
            .queryKey,
          {
            display_name: "Shop",
            revision: 4,
            tax: {
              mode: "external",
              default_behavior: "exclusive",
              require_address: false,
              fallback_on_error: "fail_closed",
            },
          }
        )
        qc.setQueryData(services.adminQueries.taxProviders().queryKey, {
          data: [
            {
              key: "numeral-prod",
              kind: "numeral",
              environment: "live",
              settings: { ip_resolution: "strict" },
              credentials: { api_key: { configured: true, required: true } },
              active: true,
              archived: false,
              revision: 3,
            },
            {
              key: "legacy-http",
              kind: "http",
              environment: "live",
              settings: { endpoint_url: "https://tax.example.com" },
              credentials: { api_key: { configured: true, required: true } },
              active: false,
              archived: true,
              revision: 1,
            },
            {
              key: "avalara-sbx",
              kind: "avalara",
              environment: "sandbox",
              settings: {
                company_code: "ACME-US",
                origin_address: {
                  country: "US",
                  state: "WA",
                  postal_code: "98101",
                },
              },
              credentials: {
                account_id: { configured: true, required: true },
                license_key: { configured: true, required: true },
              },
              active: false,
              archived: false,
              revision: 1,
            },
            {
              key: "avalara-incomplete",
              kind: "avalara",
              environment: "live",
              settings: {
                company_code: "ACME-EU",
              },
              credentials: {
                account_id: { configured: true, required: true },
                license_key: { configured: false, required: true },
              },
              active: false,
              archived: false,
              revision: 1,
            },
          ],
          has_more: false,
        })
      },
    })
    assert.ok(html.includes("numeral-prod"))
    assert.ok(html.includes("Numeral"))
    assert.ok(html.includes("api.numeralhq.com · IP: strict"))
    assert.ok(html.includes("legacy-http"))
    assert.ok(html.includes("https://tax.example.com"))
    assert.ok(html.includes("avalara-sbx"))
    assert.ok(html.includes("Avalara AvaTax"))
    assert.ok(html.includes("ACME-US (US-WA)"))
    assert.ok(html.includes("avalara-incomplete"))
    assert.ok(html.includes("ACME-EU"))
    assert.ok(html.includes("Configured"))
    assert.ok(html.includes("Not set"))
  })

  it("supports Avalara AvaTax environments, validation, message keys, and origin_address.line2 preservation", async () => {
    const {
      TaxProviderForm,
      buildTaxProviderRequest,
      environmentsForTaxProviderKind,
      providerConfiguration,
      validateTaxProviderDraft,
    } = await ssr.ssrLoadModule("/src/admin/pages/settings/tax.tsx")
    const { billingAdminMessages } = await ssr.ssrLoadModule("/src/admin/messages.ts")

    for (const key of [
      "Avalara AvaTax",
      "Company code",
      "Account ID (write-only)",
      "License key (write-only)",
      "Leave blank to keep stored Account ID",
      "Leave blank to keep stored License key",
      "Origin address (optional shipFrom)",
      "Country (ISO-2)",
      "State / region",
      "Postal code",
      "City",
      "Address line 1",
      "Address line 2",
      "Company code is required for Avalara AvaTax.",
      "Account ID and license key are required when adding Avalara AvaTax.",
      "Origin country must be a 2-letter ISO code when an origin address is provided.",
    ]) {
      assert.equal(
        billingAdminMessages[key],
        key,
        `expected message key ${key} in messages.ts`
      )
    }

    assert.deepEqual(
      environmentsForTaxProviderKind("avalara").map((o) => o.value),
      ["live", "sandbox"]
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

    // Validation requires company_code and both secrets on create.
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

    // Payload builder preserves origin_address.line2 and write-only credentials.
    const built = buildTaxProviderRequest({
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
    assert.ok("body" in built)
    assert.equal(built.body.kind, "avalara")
    assert.deepEqual(built.body.settings, {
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
    assert.deepEqual(built.body.credentials, {
      account_id: "2000123456",
      license_key: "lic_123",
    })

    // Form preserves origin_address.line2 when editing an Avalara provider.
    const dialogHtml = renderWithServices(
      React.createElement(TaxProviderForm, {
        provider: {
          key: "avalara-sbx",
          kind: "avalara",
          environment: "sandbox",
          settings: {
            company_code: "ACME-US",
            origin_address: {
              country: "US",
              state: "WA",
              postal_code: "98101",
              city: "Seattle",
              line1: "255 S King St",
              line2: "Suite 400",
            },
          },
          credentials: {
            account_id: { configured: true, required: true },
            license_key: { configured: true, required: true },
          },
          active: true,
          archived: false,
          revision: 3,
        },
        onClose: () => {},
      }),
      {
        pathname: "/admin/billing/settings/tax",
        access: { merchant_config: "update" },
      }
    )
    assert.ok(dialogHtml.includes('value="avalara"'))
    assert.ok(dialogHtml.includes("Address line 2"))
    assert.ok(dialogHtml.includes("Suite 400"))
    assert.equal(
      dialogHtml.includes('type="password"'),
      false,
      "Avalara TaxProviderForm must not render raw type=password inputs"
    )
    const avalaraAccountIdMatch = dialogHtml.match(
      /<input[^>]*id="[^"]*tp-account-id"[^>]*>/
    )
    assert.ok(avalaraAccountIdMatch, "expected tp-account-id input")
    assert.ok(
      avalaraAccountIdMatch[0].includes('type="text"'),
      "Avalara account_id must render as plain type=text"
    )
    assert.equal(
      avalaraAccountIdMatch[0].includes("data-secret-input"),
      false,
      "Avalara account_id must not be masked with data-secret-input"
    )
    const avalaraLicenseKeyMatch = dialogHtml.match(
      /<input[^>]*id="[^"]*tp-license-key"[^>]*>/
    )
    assert.ok(avalaraLicenseKeyMatch, "expected tp-license-key input")
    assert.ok(
      avalaraLicenseKeyMatch[0].includes('data-secret-input="masked"'),
      "Avalara license_key must be masked via SecretInput"
    )
    assert.equal(
      (dialogHtml.match(/data-secret-input="masked"/g) ?? []).length,
      1,
      "expected exactly 1 masked SecretInput (license_key) in Avalara form"
    )
    assert.equal(
      (dialogHtml.match(/data-testid="secret-input-toggle"/g) ?? []).length,
      1,
      "expected eye reveal toggle on Avalara license_key"
    )
  })

  it("exposes dedicated /settings/psps sidebar item and route, removes psps from General settingsTab, and suppresses SettingsPage render during ?tab=psps redirect", () => {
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
    assert.deepEqual(
      areaOf("/settings/psps", { ...emptyAccess, merchant_config: "read" }),
      { name: "merchant configuration", allowed: true }
    )
    assert.deepEqual(
      areaOf("/settings/psps", { ...emptyAccess, merchant_config: "update" }),
      { name: "merchant configuration", allowed: true }
    )
    assert.deepEqual(
      areaOf("/settings/psps", { ...emptyAccess, admin: "read" }),
      { name: "merchant configuration", allowed: false }
    )

    assert.equal(settingsTab("psps", true), "merchant")
    assert.equal(settingsTab("psps", false, ["custom"]), "custom")
    assert.equal(settingsTab("usage", true, ["usage"]), "usage")

    const redirectHtml = renderWithServices(React.createElement(SettingsPage), {
      pathname: "/admin/billing/settings",
      search: "?tab=psps",
      access: { merchant_config: "update" },
    })
    assert.equal(redirectHtml, "")

    const generalHtml = renderWithServices(React.createElement(SettingsPage), {
      pathname: "/admin/billing/settings",
      access: { merchant_config: "update", catalog: "read" },
      seed: (qc, services) => {
        qc.setQueryData(services.adminQueries.config().queryKey, {
          usage: false,
          capabilities: { features: { merchant_config_edits: true } },
        })
        qc.setQueryData(services.adminQueries.allProducts().queryKey, {
          data: [],
        })
        qc.setQueryData(services.adminQueries.allUsageMeters().queryKey, {
          data: [],
        })
        qc.setQueryData(
          services.adminQueries.merchantConfiguration("Load settings").queryKey,
          {
            display_name: "Acme",
            profile: {},
            reprice_notice_window_days: 30,
            revision: 1,
          }
        )
      },
    })
    assert.ok(generalHtml.includes("Merchant profile"))
    assert.equal(generalHtml.includes("No PSPs configured."), false)
    assert.equal(generalHtml.includes('role="tab"'), false)

    const generalWithUsageHtml = renderWithServices(
      React.createElement(SettingsPage),
      {
        pathname: "/admin/billing/settings",
        access: { merchant_config: "update" },
        seed: (qc, services) => {
          qc.setQueryData(
            services.adminQueries.merchantConfiguration("Load settings")
              .queryKey,
            {
              display_name: "Acme",
              profile: {},
              reprice_notice_window_days: 30,
              revision: 1,
            }
          )
        },
      }
    )
    assert.ok(generalWithUsageHtml.includes("Merchant profile"))
    assert.ok(generalWithUsageHtml.includes("Usage billing"))
    assert.equal(generalWithUsageHtml.includes(">PSPs<"), false)

    const pspPageAllowedHtml = renderWithServices(
      React.createElement(PSPSettingsPage),
      {
        pathname: "/admin/billing/settings/psps",
        access: { merchant_config: "update" },
        seed: (qc, services) => {
          qc.setQueryData(services.adminQueries.psps().queryKey, { data: [] })
          qc.setQueryData(services.adminQueries.rails().queryKey, [])
          qc.setQueryData(services.adminQueries.cardVaults().queryKey, {
            data: [],
          })
        },
      }
    )
    assert.ok(pspPageAllowedHtml.includes("No PSPs configured."))
    assert.ok(pspPageAllowedHtml.includes("Card vaults"))

    const pspPageDeniedHtml = renderWithServices(
      React.createElement(PSPSettingsPage),
      {
        pathname: "/admin/billing/settings/psps",
        access: { admin: "read" },
      }
    )
    assert.equal(pspPageDeniedHtml, "")

    const consoleAllowedHtml = renderConsole("/admin/billing/settings/psps", {
      merchant_config: "read",
    })
    assert.ok(consoleAllowedHtml.includes('href="/admin/billing/settings/psps"'))
    assert.ok(consoleAllowedHtml.includes("Payment providers"))

    const consoleDeniedHtml = renderConsole("/admin/billing/settings/psps", {
      admin: "read",
    })
    assert.ok(consoleDeniedHtml.includes("merchant configuration"))
  })

  it("keeps Add PSP and Edit PSP setting fields in parity, splits webhook credentials out of Step 1, and renders concrete post-create webhook onboarding", async () => {
    const { billingAdminMessages } = await ssr.ssrLoadModule(
      "/src/admin/messages.ts"
    )
    for (const key of [
      "PSP added",
      "Set up webhooks",
      "PSP ",
      webhookOnboardingSuffix("nmi"),
      webhookOnboardingSuffix("ccbill"),
      webhookOnboardingSuffix("stripe"),
      webhookOnboardingSuffix("other"),
      "Skip for now",
      "Done",
      "Save webhook secret",
      "Webhook secret saved",
      "Save webhook token",
      "Webhook token saved",
    ]) {
      assert.equal(
        billingAdminMessages[key],
        key,
        `expected message key ${JSON.stringify(key)} in messages.ts`
      )
    }
    assert.equal(
      webhookOnboardingSuffix("stripe").includes("Vault mode"),
      false,
      "Stripe onboarding description must not duplicate PSPWebhookSetup Vault-mode copy"
    )

    // 1. Rail setting fields resolve identically from RailDefinition.fields or rail defaults.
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

    const nmiSettingHtml = renderWithServices(
      React.createElement(PSPSettingFields, {
        idPrefix: "pv-setting",
        fieldKeys: pspSettingFieldKeys("nmi", { fields: ["tokenization_key"] }),
        values: { tokenization_key: "tok_live_123" },
        onChange: () => {},
      })
    )
    assert.ok(nmiSettingHtml.includes("Tokenization key"))
    assert.ok(nmiSettingHtml.includes('name="tokenization_key"'))
    assert.ok(nmiSettingHtml.includes('value="tok_live_123"'))

    const stripeSettingHtml = renderWithServices(
      React.createElement(PSPSettingFields, {
        idPrefix: "pv-setting",
        fieldKeys: pspSettingFieldKeys("stripe", {
          fields: ["publishable_key"],
        }),
        values: { publishable_key: "pk_live_abc" },
        onChange: () => {},
      })
    )
    assert.ok(stripeSettingHtml.includes("Publishable key"))
    assert.ok(stripeSettingHtml.includes('name="publishable_key"'))
    assert.ok(stripeSettingHtml.includes('value="pk_live_abc"'))

    // 2. Credential splitting separates Step 1 gateway credentials from Step 2 webhook credentials.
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

    // 3. buildCreatePSPPayload includes non-empty rail setting fields and setup credentials only (never webhook secrets or stale rail fields).
    const nmiPayload = buildCreatePSPPayload({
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
    })
    assert.deepEqual(nmiPayload, {
      key: "nmi-main",
      rail: "nmi",
      environment: "live",
      card_vault: "bt_live",
      gateway_id: "579145",
      tokenization_key: "tok_live_xyz",
      credentials: { security_key: "sec_live_1" },
    })

    const stripeBlankSettingPayload = buildCreatePSPPayload({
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
    })
    assert.deepEqual(stripeBlankSettingPayload, {
      key: "stripe-test",
      rail: "stripe",
      environment: "test",
      account_id: "acct_123",
      credentials: { secret_key: "sk_test_abc" },
    })

    const ccbillConsolidatedPayload = buildCreatePSPPayload({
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
    })
    assert.deepEqual(ccbillConsolidatedPayload, {
      key: "ccbill-main",
      rail: "ccbill",
      environment: "live",
      client_accnum: "945280",
      subaccounts: [
        { subaccount: "0000", default: true, salt: "salt-zero" },
        { subaccount: "0001" },
      ],
      credentials: {
        datalink_username: "all_user",
        datalink_password: "p",
      },
    })

    // 4. Webhook onboarding eligibility & concrete account resolution.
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
      {
        gateway_id: "579145",
        account_id: undefined,
        client_accnum: undefined,
      }
    )
    assert.deepEqual(pspWebhookAccount({}, { gateway_id: "579145" }), {
      gateway_id: "579145",
      account_id: undefined,
      client_accnum: undefined,
    })

    // 5. AddPSPWebhookStep renders concrete copyable Webhook URLs, secret inputs, and Skip/Save buttons.
    const nmiStepHtml = renderWithServices(
      React.createElement(AddPSPWebhookStep, {
        psp: {
          id: "psp_nmi_1",
          key: "nmi-main",
          rail: "nmi",
          gateway_id: "579145",
        },
        account: pspWebhookAccount({ gateway_id: "579145" }),
        webhookCredentialKeys: ["webhook_signing_secret"],
        credentials: {},
        onCredentialsChange: () => {},
        publicUrl: "https://billing.example.com",
        saving: false,
        onSave: () => {},
        onSkip: () => {},
      })
    )
    assert.ok(
      nmiStepHtml.includes("https://billing.example.com/v1/webhooks/nmi/579145")
    )
    assert.equal(nmiStepHtml.includes("&lt;gateway_id&gt;"), false)
    assert.ok(nmiStepHtml.includes('name="webhook_signing_secret"'))
    assert.ok(nmiStepHtml.includes("Skip for now"))
    assert.ok(nmiStepHtml.includes("Save webhook secret"))

    const ccbillStepHtml = renderWithServices(
      React.createElement(AddPSPWebhookStep, {
        psp: {
          id: "psp_ccb_1",
          key: "ccbill-main",
          rail: "ccbill",
          client_accnum: "945280",
        },
        account: pspWebhookAccount({
          client_accnum: "945280",
        }),
        webhookCredentialKeys: ["webhook_token"],
        credentials: {},
        onCredentialsChange: () => {},
        onGenerateOrRotateCCBillToken: () => {},
        publicUrl: "https://billing.example.com",
        saving: false,
        onSave: () => {},
        onSkip: () => {},
      })
    )
    assert.ok(
      ccbillStepHtml.includes(
        "https://billing.example.com/v1/webhooks/ccbill/945280/&lt;webhook-token&gt;"
      )
    )
    assert.equal(ccbillStepHtml.includes("&lt;client_accnum&gt;"), false)
    assert.equal(ccbillStepHtml.includes('name="webhook_token"'), false)
    assert.ok(
      ccbillStepHtml.includes('data-testid="ccbill-generate-webhook-token"')
    )
    assert.ok(ccbillStepHtml.includes("Generate webhook token"))
    assert.ok(ccbillStepHtml.includes("Skip for now"))
    assert.equal(ccbillStepHtml.includes("Save webhook secret"), false)

    const revealedToken = "0123456789abcdefghijklmnopqrstuvwxyzABCD"
    const ccbillGeneratedStepHtml = renderWithServices(
      React.createElement(AddPSPWebhookStep, {
        psp: {
          id: "psp_ccb_1",
          key: "ccbill-main",
          rail: "ccbill",
          client_accnum: "945280",
          credentials: {
            webhook_token: {
              configured: true,
              required: false,
              validated_at: null,
            },
          },
          webhook_secret_ring: {
            current: {
              id: "sec_ccb_1",
              hint: "…ABCD",
              created_at: new Date().toISOString(),
            },
          },
        },
        account: pspWebhookAccount({
          client_accnum: "945280",
        }),
        webhookCredentialKeys: ["webhook_token"],
        credentials: {},
        onCredentialsChange: () => {},
        revealedCCBillToken: revealedToken,
        onGenerateOrRotateCCBillToken: () => {},
        publicUrl: "https://billing.example.com",
        saving: false,
        onSave: () => {},
        onSkip: () => {},
      })
    )
    assert.ok(
      ccbillGeneratedStepHtml.includes(
        `https://billing.example.com/v1/webhooks/ccbill/945280/${revealedToken}`
      )
    )
    assert.ok(ccbillGeneratedStepHtml.includes("…ABCD"))
    assert.ok(
      ccbillGeneratedStepHtml.includes(
        'data-testid="ccbill-rotate-webhook-token"'
      )
    )
    assert.ok(ccbillGeneratedStepHtml.includes(">Done<"))
    assert.ok(
      ccbillGeneratedStepHtml.includes(
        'data-testid="ccbill-webhook-token-revealed"'
      ),
      "just-generated token in onboarding step shows the rotated alert"
    )

    // Persisted CCBill token in webhook_secret_ring.current.value populates Webhook URL even without local revealedCCBillToken.
    const ccbillPersistedStepHtml = renderWithServices(
      React.createElement(AddPSPWebhookStep, {
        psp: {
          id: "psp_ccb_1",
          key: "ccbill-main",
          rail: "ccbill",
          client_accnum: "945280",
          credentials: {
            webhook_token: {
              configured: true,
              required: false,
              validated_at: null,
            },
          },
          webhook_secret_ring: {
            current: {
              id: "sec_ccb_1",
              value: revealedToken,
              hint: "…ABCD",
              created_at: new Date().toISOString(),
            },
          },
        },
        account: pspWebhookAccount({
          client_accnum: "945280",
        }),
        webhookCredentialKeys: ["webhook_token"],
        credentials: {},
        onCredentialsChange: () => {},
        onGenerateOrRotateCCBillToken: () => {},
        publicUrl: "https://billing.example.com",
        saving: false,
        onSave: () => {},
        onSkip: () => {},
      })
    )
    assert.ok(
      ccbillPersistedStepHtml.includes(
        `https://billing.example.com/v1/webhooks/ccbill/945280/${revealedToken}`
      )
    )
    assert.equal(
      ccbillPersistedStepHtml.includes(
        'data-testid="ccbill-webhook-token-revealed"'
      ),
      false,
      "persisted CCBill token from ring must not show the just-rotated alert"
    )
    assert.ok(
      ccbillPersistedStepHtml.includes('data-testid="rotating-secret-toggle"')
    )
    assert.ok(
      ccbillPersistedStepHtml.includes('data-testid="rotating-secret-copy"')
    )
    assert.ok(
      ccbillPersistedStepHtml.includes(
        'data-testid="ccbill-rotate-webhook-token"'
      )
    )
    assert.equal(
      ccbillPersistedStepHtml.includes(
        'data-testid="ccbill-generate-webhook-token"'
      ),
      false
    )
    assert.ok(ccbillPersistedStepHtml.includes(">Done<"))

    const stripeStepHtml = renderWithServices(
      React.createElement(AddPSPWebhookStep, {
        psp: {
          id: "psp_str_1",
          key: "stripe-main",
          rail: "stripe",
          account_id: "acct_live_999",
        },
        account: pspWebhookAccount({ account_id: "acct_live_999" }),
        webhookCredentialKeys: [
          "webhook_signing_secret",
          "webhook_signing_secret_thin",
        ],
        credentials: {},
        onCredentialsChange: () => {},
        publicUrl: "http://localhost:8080",
        saving: false,
        onSave: () => {},
        onSkip: () => {},
      })
    )
    assert.ok(
      stripeStepHtml.includes(
        "http://localhost:8080/v1/webhooks/stripe/acct_live_999"
      )
    )
    assert.equal(stripeStepHtml.includes("&lt;account_id&gt;"), false)
    assert.ok(stripeStepHtml.includes('data-warning-kind="loopback"'))
    assert.ok(stripeStepHtml.includes('name="webhook_signing_secret"'))
    assert.ok(stripeStepHtml.includes('name="webhook_signing_secret_thin"'))
    assert.ok(stripeStepHtml.includes("Skip for now"))

    // 6. Already-configured webhook credentials show Set / Leave blank to keep and switch Skip for now to Done.
    const stripeConfiguredStepHtml = renderWithServices(
      React.createElement(AddPSPWebhookStep, {
        psp: {
          id: "psp_str_2",
          key: "stripe-auto",
          rail: "stripe",
          account_id: "acct_live_auto",
          credentials: {
            secret_key: { configured: true, required: true, validated_at: null },
            webhook_signing_secret: {
              configured: true,
              required: true,
              validated_at: null,
            },
            webhook_signing_secret_thin: {
              configured: false,
              required: false,
              validated_at: null,
            },
          },
        },
        account: pspWebhookAccount({ account_id: "acct_live_auto" }),
        webhookCredentialKeys: [
          "webhook_signing_secret",
          "webhook_signing_secret_thin",
        ],
        credentials: {},
        onCredentialsChange: () => {},
        publicUrl: "https://billing.example.com",
        saving: false,
        onSave: () => {},
        onSkip: () => {},
      })
    )
    assert.ok(stripeConfiguredStepHtml.includes("Leave blank to keep"))
    assert.ok(stripeConfiguredStepHtml.includes(">Set<"))
    assert.ok(stripeConfiguredStepHtml.includes(">Done<"))
    assert.equal(stripeConfiguredStepHtml.includes("Skip for now"), false)

    const nmiConfiguredStepHtml = renderWithServices(
      React.createElement(AddPSPWebhookStep, {
        psp: {
          id: "psp_nmi_2",
          key: "nmi-replay",
          rail: "nmi",
          gateway_id: "579145",
          credentials: {
            security_key: {
              configured: true,
              required: true,
              validated_at: null,
            },
            webhook_signing_secret: {
              configured: true,
              required: true,
              validated_at: null,
            },
          },
        },
        account: pspWebhookAccount({ gateway_id: "579145" }),
        webhookCredentialKeys: ["webhook_signing_secret"],
        credentials: {},
        onCredentialsChange: () => {},
        publicUrl: "https://billing.example.com",
        saving: false,
        onSave: () => {},
        onSkip: () => {},
      })
    )
    assert.ok(nmiConfiguredStepHtml.includes("Leave blank to keep"))
    assert.ok(nmiConfiguredStepHtml.includes(">Done<"))
    assert.equal(nmiConfiguredStepHtml.includes("Skip for now"), false)
  })

  it("renders pull.charge.after_cancel incident detail as an actionable ticket with hydrated customer, hidden recommendation.params, collapsed technical details, and button tooltips", () => {
    const customerId = "019d0000-0000-7000-8000-000000000111"
    const subId = "sub_019d0000-0000-7000-8000-000000000222"
    const payId = "pay_019d0000-0000-7000-8000-000000000333"
    const invId = "in_019d0000-0000-7000-8000-000000000444"
    const evidence = {
      provider: "nmi",
      local: {
        customer_id: customerId,
        subscription_id: subId,
        payment_id: payId,
        invoice_id: invId,
        cancel_type: "user",
        canceled_at: "2026-10-01T13:12:00Z",
        schedule_active: true,
        actions: {
          refund_charge: {
            refund_payment_id: payId,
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
        rail_subscription_id: "nmi-sched-77",
      },
    }

    assert.equal(formatAfterCancelGap("2026-10-01T14:30:00Z", "2026-10-01T13:12:00Z"), "1.3 hours")
    assert.equal(
      JSON.stringify(stripRecommendation(evidence)).includes("refund_payment_id"),
      false
    )
    assert.equal(evidenceMatches(evidence, structuredClone(evidence)), true)

    const baseIncident = {
      id: "inc_after_cancel_1",
      deployment: false,
      type: "pull.charge.after_cancel",
      label: "Provider charged after cancellation",
      severity: "critical",
      status: "open",
      needs_person: true,
      subject: `payment:019d0000-0000-7000-8000-000000000333`,
      provider: "nmi",
      psp_id: "psp_1",
      open_items: 1,
      items_dropped: 0,
      episode: 1,
      opened_at: "2026-10-01T14:35:00Z",
      last_seen_at: "2026-10-01T14:35:00Z",
      acknowledged_at: null,
      acknowledged_by: null,
      snoozed_until: null,
      resolved_at: null,
      resolved_by: null,
      reason: null,
      hold: null,
      expires_at: null,
      fix: "Operator action: refund the charge (refund_charge), or dismiss it saying why.",
      action: "Provider charged 23.00 USD on Oct 1, 2026 after cancellation (user) on Oct 1, 2026. Refund this charge.",
      evidence,
      actions: ["refund_charge"],
    }
    const singleItem = {
      key: `payment:019d0000-0000-7000-8000-000000000333`,
      body: structuredClone(evidence),
      first_seen_at: "2026-10-01T14:35:00Z",
      last_seen_at: "2026-10-01T14:35:00Z",
      cleared_at: null,
      dismissed_at: null,
      dismissed_by: null,
      action: null,
      acted_by: null,
      acted_at: null,
      action_failed: false,
      failed_operation_ids: [],
      actions: ["refund_charge"],
    }

    const subtitle = incidentListSubtitle(baseIncident)
    assert.ok(subtitle.includes("$23.00 USD"))
    assert.ok(subtitle.includes("1.3 hours after cancel"))
    assert.ok(subtitle.includes("schedule active"))
    assert.equal(subtitle.includes("payment:019d"), false)

    const html = renderWithServices(React.createElement(IncidentDetailPage), {
      pathname: "/admin/billing/ops/incidents/inc_after_cancel_1",
      params: { id: "inc_after_cancel_1" },
      access: { admin: "update", merchant_config: "update" },
      seed: (qc, services) => {
        qc.setQueryData(
          services.adminQueries.incident("inc_after_cancel_1").queryKey,
          baseIncident
        )
        qc.setQueryData(
          services.adminQueries.incidentItems(
            "inc_after_cancel_1",
            { limit: 25, cursor: "" },
            false
          ).queryKey,
          { data: [singleItem], next_cursor: "" }
        )
        qc.setQueryData(
          services.adminQueries.customer(customerId).queryKey,
          {
            id: customerId,
            key: null,
            contact: {
              name: "Jane Doe",
              email: "jane@example.com",
              username: null,
            },
            created_at: "2026-01-01T00:00:00Z",
            settings: {},
            credit_balances: [],
            default_payment_method_id: null,
            default_address_id: null,
            payment_summaries: [],
            tax_address: null,
            tax_id: null,
            tax_exempt: "none",
          }
        )
      },
    })

    // Live customer hydration & plain-English summary card.
    assert.ok(html.includes('data-testid="incident-summary"'))
    assert.ok(html.includes("Jane Doe (jane@example.com)"))
    assert.ok(html.includes("$23.00 USD"))
    assert.ok(html.includes("1.3 hours"))
    assert.ok(html.includes("canceled by customer"))
    assert.ok(html.includes("Still active"))
    assert.ok(html.includes(`/customers/${customerId}`))
    assert.ok(html.includes(`/subscriptions/${subId}`))
    assert.ok(html.includes(`/payments/${payId}`))
    assert.ok(html.includes(`/invoices/${invId}`))

    // Never render recommendation.params / refund_payment_id, never duplicate "What OpenRails saw".
    assert.equal(html.includes("refund_payment_id"), false)
    assert.equal(html.includes("What OpenRails saw"), false)
    assert.ok(html.includes('data-testid="technical-details"'))
    assert.ok(html.includes("<details"))
    assert.equal(html.includes("<details open"), false)

    // Prominent primary remediation button + clear tooltips on ticket controls.
    assert.ok(html.includes("Refund the charge"))
    assert.ok(
      html.includes(
        "Marks this ticket as seen/in progress while keeping it open"
      )
    )
    assert.ok(html.includes("Fixed — will reopen if detected again"))
    assert.ok(
      html.includes(
        "Not an issue / false positive — suppresses future alerts for this item"
      )
    )
    assert.ok(html.includes("Hides for 24h, then returns automatically"))

    // Acknowledged state renders explicit "Acknowledged (in progress)" badge + who/when,
    // and gracefully falls back to customer_id when customer record is missing.
    const ackHtml = renderWithServices(React.createElement(IncidentDetailPage), {
      pathname: "/admin/billing/ops/incidents/inc_after_cancel_1",
      params: { id: "inc_after_cancel_1" },
      access: { admin: "read", merchant_config: "update" },
      seed: (qc, services) => {
        qc.setQueryData(
          services.adminQueries.incident("inc_after_cancel_1").queryKey,
          {
            ...baseIncident,
            acknowledged_at: "2026-10-01T15:00:00Z",
            acknowledged_by: "staff:alice",
          }
        )
        qc.setQueryData(
          services.adminQueries.incidentItems(
            "inc_after_cancel_1",
            { limit: 25, cursor: "" },
            false
          ).queryKey,
          { data: [singleItem], next_cursor: "" }
        )
      },
    })
    assert.ok(ackHtml.includes("Acknowledged (in progress)"))
    assert.ok(ackHtml.includes('data-testid="incident-acknowledged-badge"'))
    assert.ok(ackHtml.includes("staff:alice"))
    assert.ok(ackHtml.includes(customerId))
  })

  it("renders drift.duplicate_billing incident detail with side-by-side PSP vs Local comparison, upfront blast radius, hydrated customer, and hidden internal action params", () => {
    const customerId = "019d0000-0000-7000-8000-000000000555"
    const dupSubId = "sub_019d0000-0000-7000-8000-000000000666"
    const keptSubId = "sub_019d0000-0000-7000-8000-000000000777"
    const payId = "pay_019d0000-0000-7000-8000-000000000888"
    const dupBody = {
      drift_class: "duplicate_billing",
      customer_id: customerId,
      product_key: "pro",
      match: "customer",
      provider_schedule: {
        psp_id: "psp_1",
        rail: "nmi",
        rail_subscription_id: "nmi-dup-99",
        status: "active",
        raw_status: "active",
        amount: 10000000,
        currency: "USD",
        interval_months: 1,
        next_billing_at: "2026-11-01T10:00:00Z",
        observed_at: "2026-10-01T12:00:00Z",
        observation_source: "roster",
      },
      local_subscription: {
        subscription_id: dupSubId,
        status: "active",
        amount: 10000000,
        currency: "USD",
      },
      duplicate: {
        subscription_id: dupSubId,
        amount: "10000000",
        currency: "USD",
        rail: "nmi",
      },
      kept: {
        subscription_id: keptSubId,
        amount: "10000000",
        currency: "USD",
        rail: "stripe",
        status: "active",
        started_at: "2026-08-01T10:00:00Z",
      },
      blast_radius: {
        currency: "USD",
        months_billed: 2,
        total_billed: 20000000,
        recommended_refund_amount: 20000000,
        refundable_charges: [
          {
            payment_id: payId,
            transaction_id: "txn_dup_1",
            occurred_at: "2026-10-01T10:00:00Z",
            amount: 10000000,
            refunded_amount: 0,
            refundable_amount: 10000000,
            currency: "USD",
            refundable: true,
          },
        ],
      },
      refundable_totals: { USD: "20000000" },
      actions: {
        cancel_and_refund: {
          subscription_id: dupSubId,
          kept_subscription_id: keptSubId,
        },
        cancel_provider_schedule: {
          subscription_id: dupSubId,
          kept_subscription_id: keptSubId,
        },
      },
      recommended_action: "cancel_and_refund",
    }
    const seedDup = (qc, services) => {
      qc.setQueryData(
        services.adminQueries.incident("inc_dup_1").queryKey,
        {
          id: "inc_dup_1",
          deployment: false,
          type: "drift.duplicate_billing",
          label: "Customer billed twice",
          severity: "critical",
          status: "open",
          needs_person: true,
          subject: "subscription",
          provider: "self",
          psp_id: "psp_1",
          open_items: 1,
          items_dropped: 0,
          episode: 1,
          opened_at: "2026-10-01T12:00:00Z",
          last_seen_at: "2026-10-01T12:00:00Z",
          acknowledged_at: null,
          acknowledged_by: null,
          snoozed_until: null,
          resolved_at: null,
          resolved_by: null,
          reason: null,
          hold: null,
          expires_at: null,
          fix: "Cancel and refund the duplicate subscription.",
          action: null,
          evidence: null,
          actions: ["cancel_and_refund", "cancel_provider_schedule"],
        }
      )
      qc.setQueryData(
        services.adminQueries.incidentItems(
          "inc_dup_1",
          { limit: 25, cursor: "" },
          false
        ).queryKey,
        {
          data: [
            {
              key: "dup:1",
              body: dupBody,
              first_seen_at: "2026-10-01T12:00:00Z",
              last_seen_at: "2026-10-01T12:00:00Z",
              cleared_at: null,
              dismissed_at: null,
              dismissed_by: null,
              action: null,
              acted_by: null,
              acted_at: null,
              action_failed: false,
              failed_operation_ids: [],
              actions: ["cancel_and_refund", "cancel_provider_schedule"],
            },
          ],
          next_cursor: "",
        }
      )
      qc.setQueryData(
        services.adminQueries.customer(customerId).queryKey,
        {
          id: customerId,
          key: null,
          contact: {
            name: "Sam Member",
            email: "sam@example.com",
            username: null,
          },
          created_at: "2026-01-01T00:00:00Z",
          settings: {},
          credit_balances: [],
          default_payment_method_id: null,
          default_address_id: null,
          payment_summaries: [],
          tax_address: null,
          tax_id: null,
          tax_exempt: "none",
        }
      )
    }
    const html = renderWithServices(React.createElement(IncidentDetailPage), {
      pathname: "/admin/billing/ops/incidents/inc_dup_1",
      params: { id: "inc_dup_1" },
      access: { admin: "update", merchant_config: "update" },
      seed: seedDup,
    })

    assert.ok(html.includes("Sam Member (sam@example.com)"))
    assert.ok(html.includes('data-testid="incident-drift-badge"'))
    assert.ok(html.includes("Duplicate billing"))
    assert.ok(html.includes('data-testid="drift-item-card"'))
    assert.ok(html.includes('data-testid="drift-provider-schedule"'))
    assert.ok(html.includes('data-testid="drift-local-subscription"'))
    assert.ok(html.includes('data-testid="drift-kept-subscription"'))
    assert.ok(html.includes('data-testid="drift-blast-radius"'))
    assert.ok(html.includes('data-testid="blast-refundable-charges"'))
    assert.ok(html.includes("Provider Schedule"))
    assert.ok(html.includes("Local Subscription"))
    assert.equal(html.includes("(PSP Truth)"), false)
    assert.equal(html.includes("(Merchant Intent)"), false)
    assert.ok(html.includes("nmi-dup-99"))
    assert.ok(html.includes("Every month"))
    assert.ok(html.includes(`/subscriptions/${dupSubId}`))
    assert.ok(html.includes(`/subscriptions/${keptSubId}`))
    assert.ok(html.includes(`/payments/${payId}`))
    assert.ok(html.includes("txn_dup_1"))
    assert.ok(html.includes('data-field="refundable_totals"'))
    assert.ok(html.includes("$20.00"))
    assert.ok(html.includes("$0.00 (no refund)"))
    assert.ok(html.includes("Cancel, delete schedule &amp; refund ($20.00)"))
    assert.ok(html.includes("Cancel &amp; delete schedule (no refund)"))
    assert.ok(html.includes('data-testid="recommended-badge"'))
    assert.equal(html.includes("kept_subscription_id"), false)
    assert.ok(html.includes('data-testid="technical-details"'))

    // Read-only staff sees the full comparison and expandable charges with zero <button> elements inside the item card.
    const readOnlyHtml = renderWithServices(
      React.createElement(IncidentDetailPage),
      {
        pathname: "/admin/billing/ops/incidents/inc_dup_1",
        params: { id: "inc_dup_1" },
        access: { admin: "read", merchant_config: "read" },
        seed: seedDup,
      }
    )
    const itemIdx = readOnlyHtml.indexOf('data-item="dup:1"')
    assert.ok(itemIdx > 0)
    const itemFragment = readOnlyHtml.slice(itemIdx)
    assert.equal(
      itemFragment.includes("<button"),
      false,
      "read-only drift item must contain zero button elements"
    )
    assert.ok(itemFragment.includes('data-testid="blast-refundable-charges"'))
  })

  it("supports unified drift.* labels, multi-action parsing, symmetric Match PSP vs Match Local actions, blast radius aggregation, drift filtering, and bulk triage", async () => {
    const model = await ssr.ssrLoadModule("/src/admin/pages/incidents/model.ts")
    const summaryMod = await ssr.ssrLoadModule(
      "/src/admin/pages/incidents/summary.ts"
    )
    const { IncidentsPage } = await ssr.ssrLoadModule(
      "/src/admin/pages/incidents/index.tsx"
    )
    const { billingAdminMessages } = await ssr.ssrLoadModule(
      "/src/admin/messages.ts"
    )

    // Dead envelope actions are removed cleanly.
    assert.equal("deliver_envelope" in model.ACTIONS, false)
    assert.equal("discard_envelope" in model.ACTIONS, false)

    // Canonical drift.* badge labels.
    assert.equal(
      model.driftBadgeLabel("drift.duplicate_billing"),
      "Duplicate billing"
    )
    assert.equal(
      model.driftBadgeLabel("drift.still_billing_canceled"),
      "Still billing canceled"
    )
    assert.equal(
      model.driftBadgeLabel("drift.unlinked_schedule"),
      "Unlinked schedule"
    )
    assert.equal(
      model.driftBadgeLabel("drift.provider_ended"),
      "Ended at provider"
    )
    assert.equal(
      model.driftBadgeLabel("drift.terms_mismatch"),
      "Terms mismatch"
    )
    assert.equal(model.driftBadgeLabel("pull.charge.after_cancel"), null)

    // Contextual adopt_or_revive and cancel_provider_schedule labels & descriptions.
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
      model.actionLabel(
        "cancel_provider_schedule",
        "drift.still_billing_canceled"
      ),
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
    assert.equal(model.actionSide("adopt_or_revive"), "match_psp")
    assert.equal(model.actionSide("cancel_provider_schedule"), "match_local")
    assert.equal(model.actionSide("cancel_and_refund"), "match_local")
    assert.equal(model.actionWritesProvider("adopt_or_revive"), false)
    assert.equal(model.actionWritesProvider("cancel_provider_schedule"), true)
    assert.equal(model.actionWritesProvider("cancel_and_refund"), true)

    // Multi-action offers parsing (both top-level and nested under local).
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

    // incidentBulkActions supports drift.* actions and scopes by evidence offers or subject.
    const baseDupInc = {
      id: "inc_dup_sb_1",
      deployment: false,
      type: "drift.duplicate_billing",
      label: "Customer billed twice",
      severity: "critical",
      status: "open",
      needs_person: true,
      subject: "duplicate:sub-1:sub-2",
      provider: "self",
      psp_id: null,
      open_items: 1,
      items_dropped: 0,
      episode: 1,
      opened_at: "2026-10-01T12:00:00Z",
      last_seen_at: "2026-10-01T12:00:00Z",
      acknowledged_at: null,
      acknowledged_by: null,
      snoozed_until: null,
      resolved_at: null,
      resolved_by: null,
      reason: null,
      hold: null,
      expires_at: null,
      fix: "Cancel or refund.",
      action: null,
      evidence: null,
      actions: [
        "cancel_and_refund",
        "cancel_provider_schedule",
        "refund_charge",
      ],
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
      label: "Canceled subscription still billing at provider",
      subject: "subscription:sub-solo-1",
      actions: [
        "adopt_or_revive",
        "cancel_provider_schedule",
        "cancel_and_refund",
      ],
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

    // Aggregate blast radius across multiple items sums per currency cleanly.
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
    assert.equal(
      summaryMod.formatBigIntTotals(agg.totalBilledByCurrency),
      "$39.96"
    )
    assert.equal(
      summaryMod.formatBigIntTotals(agg.recommendedRefundByCurrency),
      "$39.96"
    )

    // Detail page for drift.still_billing_canceled renders symmetric Match PSP vs Match Local bars,
    // side-by-side provider_schedule vs local_subscription, blast_radius, and multi-item selection.
    const stillBillingItem = (key, subId) => ({
      key,
      body: {
        drift_class: "still_billing_canceled_solo",
        customer_id: "019d0000-0000-7000-8000-000000000555",
        product_key: "pro_monthly",
        provider_schedule: {
          psp_id: "psp_1",
          rail: "nmi",
          rail_subscription_id: `nmi-${key}`,
          status: "active",
          amount: 9990000,
          currency: "USD",
          interval_months: 1,
          next_billing_at: "2026-12-15T00:00:00Z",
          observed_at: "2026-12-09T06:00:00Z",
        },
        local_subscription: {
          subscription_id: subId,
          status: "ended",
          sub_status: "user_cancel",
          cancel_type: "user",
          ended_at: "2026-09-01T00:00:00Z",
          amount: 9990000,
          currency: "USD",
        },
        blast_radius: {
          currency: "USD",
          months_billed: 3,
          total_billed: 29970000,
          recommended_refund_amount: 29970000,
          refundable_charges: [
            {
              payment_id: `pay_${key}_1`,
              transaction_id: `txn_${key}_1`,
              occurred_at: "2026-11-15T00:00:00Z",
              amount: 9990000,
              refunded_amount: 0,
              refundable_amount: 9990000,
              currency: "USD",
              refundable: true,
            },
          ],
        },
        actions: {
          adopt_or_revive: { subscription_id: subId },
          cancel_provider_schedule: { subscription_id: subId },
          cancel_and_refund: { subscription_id: subId },
        },
        recommended_action: "cancel_and_refund",
      },
      first_seen_at: "2026-10-01T12:00:00Z",
      last_seen_at: "2026-10-01T12:00:00Z",
      cleared_at: null,
      dismissed_at: null,
      dismissed_by: null,
      action: null,
      acted_by: null,
      acted_at: null,
      action_failed: false,
      failed_operation_ids: [],
      actions: [
        "adopt_or_revive",
        "cancel_provider_schedule",
        "cancel_and_refund",
      ],
    })
    const sbDetailHtml = renderWithServices(
      React.createElement(IncidentDetailPage),
      {
        pathname: "/admin/billing/ops/incidents/inc_sb_multi",
        params: { id: "inc_sb_multi" },
        access: { admin: "update", merchant_config: "update" },
        seed: (qc, services) => {
          qc.setQueryData(
            services.adminQueries.incident("inc_sb_multi").queryKey,
            { ...stillBillingInc, id: "inc_sb_multi", open_items: 2 }
          )
          qc.setQueryData(
            services.adminQueries.incidentItems(
              "inc_sb_multi",
              { limit: 25, cursor: "" },
              false
            ).queryKey,
            {
              data: [
                stillBillingItem("sub:1", "sub_1"),
                stillBillingItem("sub:2", "sub_2"),
              ],
              next_cursor: "",
            }
          )
        },
      }
    )
    assert.ok(sbDetailHtml.includes('data-testid="drift-action-bar"'))
    assert.ok(sbDetailHtml.includes('data-action-group="match_psp"'))
    assert.ok(sbDetailHtml.includes('data-action-group="match_local"'))
    assert.ok(sbDetailHtml.includes("Match PSP"))
    assert.ok(sbDetailHtml.includes("Match Local"))
    assert.ok(sbDetailHtml.includes("Revive local subscription"))
    assert.ok(sbDetailHtml.includes("Delete provider schedule (no refund)"))
    assert.ok(sbDetailHtml.includes("Delete provider schedule &amp; refund ($29.97)"))
    assert.ok(sbDetailHtml.includes('data-testid="blast-months-billed">3<'))
    assert.ok(sbDetailHtml.includes('data-testid="blast-total-billed">$29.97<'))
    assert.ok(sbDetailHtml.includes("user_cancel"))
    assert.ok(sbDetailHtml.includes("Select all"))
    assert.ok(sbDetailHtml.includes('aria-label="Select record"'))

    // Incidents list page renders Drift quick filter, drift sub-type filter bar when active,
    // drift badges, and selection checkboxes for single-item drift incidents.
    const listHtml = renderWithServices(React.createElement(IncidentsPage), {
      pathname: "/admin/billing/ops/incidents",
      search: "?type=drift.*",
      access: { admin: "update", merchant_config: "update" },
      seed: (qc, services) => {
        qc.setQueryData(
          services.adminQueries.incidents(
            {
              scope: undefined,
              status: "open",
              severity: undefined,
              type: "drift.*",
              needs_person: undefined,
              acknowledged: undefined,
              include_snoozed: undefined,
            },
            { limit: 25, cursor: "" }
          ).queryKey,
          { data: [baseDupInc, stillBillingInc], next_cursor: "" }
        )
      },
    })
    assert.ok(listHtml.includes('data-testid="filter-drift"'))
    assert.ok(listHtml.includes('data-testid="drift-type-filters"'))
    assert.ok(listHtml.includes("All drift"))
    assert.ok(listHtml.includes("Still billing canceled"))
    assert.ok(listHtml.includes("Unlinked schedule"))
    assert.ok(listHtml.includes("Ended at provider"))
    assert.ok(listHtml.includes("Terms mismatch"))
    assert.ok(listHtml.includes('aria-label="Select incident"'))
    assert.ok(listHtml.includes('aria-label="Select all"'))

    for (const key of [
      "Drift",
      "All drift",
      "Drift type",
      "Duplicate billing",
      "Still billing canceled",
      "Unlinked schedule",
      "Ended at provider",
      "Terms mismatch",
      "Any type, or a prefix like drift.*",
      "Adopt / Revive",
      "Revive local subscription",
      "Adopt into local book",
      "Accept provider end",
      "Adopt provider terms",
      "Delete provider schedule (no refund)",
      "Cancel & delete schedule (no refund)",
      "Delete provider schedule & refund",
      "Cancel, delete schedule & refund",
      "Re-reads the duplicate schedule at its provider, deletes the provider schedule, and cancels the duplicate local subscription in OpenRails without issuing any refund.",
      "Match PSP",
      "Match Local",
      "Recommended",
      "Provider Schedule",
      "Local Subscription",
      "No provider schedule snapshot recorded.",
      "No local subscription linked.",
      "Blast radius",
      "Months billed",
      "Total billed",
      "Refund action issues",
      "No-refund actions issue",
      "Refundable charges",
      "Included in refund",
      "Not refundable",
      "Estimated refund",
      "Refund issued",
      "Refund to issue",
      "Select all",
      "Select incident",
      "Select record",
      "Applies to ",
      " selected record.",
      " selected records.",
      " selected incident.",
      " selected incidents.",
    ]) {
      assert.ok(
        Object.prototype.hasOwnProperty.call(billingAdminMessages, key),
        `expected message key ${JSON.stringify(key)} in messages.ts`
      )
    }
  })

  it("renders 3-status subscription model tabs, sub_status labels, sync filter/indicators, and transition history", async () => {
    const statusMod = await ssr.ssrLoadModule(
      "/src/admin/pages/subscriptions/status.tsx"
    )
    const { SubscriptionsPage } = await ssr.ssrLoadModule(
      "/src/admin/pages/subscriptions/index.tsx"
    )
    const { SubscriptionHistory } = await ssr.ssrLoadModule(
      "/src/admin/pages/subscriptions/history.tsx"
    )
    const { billingAdminMessages } = await ssr.ssrLoadModule(
      "/src/admin/messages.ts"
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
        sub_status: "awaiting_method",
        cancel_at_period_end: false,
        cancel_type: null,
        current_period_ends_at: null,
        ended_at: null,
      }),
      "Past due · Awaiting payment method"
    )
    assert.equal(
      statusMod.statusLabel({
        status: "ended",
        sub_status: "user_cancel",
        cancel_at_period_end: false,
        cancel_type: "user",
        current_period_ends_at: null,
        ended_at: "2026-10-01T00:00:00Z",
      }),
      "Ended · User canceled"
    )
    assert.equal(
      statusMod.statusLabel({
        status: "ended",
        sub_status: "dunning_exhausted",
        cancel_at_period_end: false,
        cancel_type: "expired",
        current_period_ends_at: null,
        ended_at: "2026-10-01T00:00:00Z",
      }),
      "Ended · Dunning exhausted"
    )

    const listHtml = renderWithServices(
      React.createElement(SubscriptionsPage),
      {
        pathname: "/subscriptions",
        search: "?status=past_due",
        seed: (qc, services) => {
          qc.setQueryData(
            services.adminQueries.subscriptions(
              {
                sort: "started_at",
                status: "past_due",
              },
              50,
              ""
            ).queryKey,
            {
              data: [
                {
                  id: "sub_past_due_1",
                  customer_id: "cus_1",
                  customer_contact: {
                    name: "Pat Member",
                    email: "pat@example.com",
                    username: null,
                  },
                  product_id: "prod_1",
                  product: {
                    id: "prod_1",
                    key: "pro",
                    display_name: "Pro Plan",
                  },
                  price_id: null,
                  quantity: null,
                  mrr: null,
                  mrr_risk: null,
                  psp_id: "psp_1",
                  rail: "stripe",
                  rail_subscription_id: null,
                  collection_policy: "engine",
                  dunning: null,
                  status: "past_due",
                  sub_status: "awaiting_method",
                  cancel_at_period_end: false,
                  terms: null,
                  scheduled_change: null,
                  payment_method_id: null,
                  mandate_id: null,
                  started_at: "2026-09-01T00:00:00Z",
                  ended_at: null,
                  current_period_starts_at: "2026-09-01T00:00:00Z",
                  current_period_ends_at: "2026-10-01T00:00:00Z",
                  canceled_at: null,
                  cancel_type: null,
                  resumable: false,
                  cancel_mode: "reversible",
                  next_action: null,
                  created_at: "2026-09-01T00:00:00Z",
                  updated_at: "2026-09-01T00:00:00Z",
                },
                {
                  id: "sub_verified_1",
                  customer_id: "cus_2",
                  customer_contact: {
                    name: "Val Member",
                    email: "val@example.com",
                    username: null,
                  },
                  product_id: "prod_1",
                  product: {
                    id: "prod_1",
                    key: "pro",
                    display_name: "Pro Plan",
                  },
                  price_id: null,
                  quantity: null,
                  mrr: null,
                  mrr_risk: null,
                  psp_id: "psp_1",
                  rail: "stripe",
                  rail_subscription_id: null,
                  collection_policy: "engine",
                  dunning: null,
                  status: "active",
                  sub_status: null,
                  cancel_at_period_end: false,
                  terms: null,
                  scheduled_change: null,
                  payment_method_id: null,
                  mandate_id: null,
                  started_at: "2026-09-01T00:00:00Z",
                  ended_at: null,
                  current_period_starts_at: "2026-09-01T00:00:00Z",
                  current_period_ends_at: "2026-10-01T00:00:00Z",
                  canceled_at: null,
                  cancel_type: null,
                  resumable: false,
                  cancel_mode: "reversible",
                  next_action: null,
                  created_at: "2026-09-01T00:00:00Z",
                  updated_at: "2026-09-01T00:00:00Z",
                },
              ],
              has_more: false,
              next_cursor: null,
            }
          )
        },
      }
    )

    assert.ok(listHtml.includes("Past Due"))
    assert.ok(listHtml.includes("Ended"))
    assert.ok(listHtml.includes("Past due · Awaiting payment method"))

    const historyHtml = renderWithServices(
      React.createElement(SubscriptionHistory, {
        subscriptionId: "sub_past_due_1",
      }),
      {
        pathname: "/subscriptions/sub_past_due_1",
        seed: (qc, services) => {
          qc.setQueryData(
            services.adminQueries.subscriptionHistory(
              "sub_past_due_1",
              25,
              undefined
            ).queryKey,
            {
              events: {
                data: [
                  {
                    id: "evt_1",
                    at: "2026-10-01T00:00:00Z",
                    recorded_at: "2026-10-01T00:00:00Z",
                    kind: "transition",
                    transition: {
                      from_status: "past_due",
                      to_status: "ended",
                      from_sub_status: "awaiting_method",
                      to_sub_status: "dunning_exhausted",
                      from_period_end: "2026-10-01T00:00:00Z",
                      to_period_end: "2026-10-01T00:00:00Z",
                    },
                  },
                ],
                has_more: false,
                next_cursor: null,
              },
              coverage: {
                sources: ["subscription_history"],
                retention_days: 365,
                gaps: [],
              },
            }
          )
        },
      }
    )

    assert.ok(
      historyHtml.includes(
        "Past due · Awaiting payment method → Ended · Dunning exhausted"
      )
    )

    for (const key of [
      "Past Due",
      "Awaiting payment method",
      "Retrying",
      "Resumed backlog",
      "Issuer deferred",
      "User canceled",
      "Merchant canceled",
      "Dunning exhausted",
      "Unpaid cutoff",
      "Provider ended",
      "Chargeback",
      "Refund",
      "Upgrade",
      "Unknown reason",
      "Sync",
      "Verified",
      "Unverified",
      "Unconfirmed",
    ]) {
      assert.ok(
        key in billingAdminMessages,
        `expected message key ${JSON.stringify(key)} in messages.ts`
      )
    }
  })

  it("relabels /ops/pending-actions as Provider Outbox with outbound PSP copy, hold link, and message keys", async () => {
    const { PendingActionsPage } = await ssr.ssrLoadModule(
      "/src/admin/pages/ops/pending-actions.tsx"
    )
    const { IncidentDetailPage } = await ssr.ssrLoadModule(
      "/src/admin/pages/incidents/detail.tsx"
    )
    const { ControlsCard } = await ssr.ssrLoadModule(
      "/src/admin/pages/settings/controls.tsx"
    )
    const { billingAdminMessages } = await ssr.ssrLoadModule(
      "/src/admin/messages.ts"
    )

    const nav = billingNav(
      {
        ...emptyAccess,
        merchant_config: "read",
        pending_actions: "read",
      },
      "/admin/billing"
    )
    const ops = nav.items.find((item) => item.title === "Ops")
    assert.ok(
      ops?.items?.some(
        (item) =>
          item.title === "Provider Outbox" &&
          item.href === "/admin/billing/ops/pending-actions"
      ),
      "Ops nav must label /ops/pending-actions as Provider Outbox"
    )

    const outboxHtml = renderWithServices(React.createElement(PendingActionsPage), {
      pathname: "/admin/billing/ops/pending-actions",
      access: { admin: "read", pending_actions: "update" },
      seed: (qc, services) => {
        qc.setQueryData(services.adminQueries.pendingActions().queryKey, {
          at: "2026-12-08T19:00:00Z",
          controls: {
            writes: "readonly",
            destructive_armed: false,
            book_armed: true,
          },
          items: [],
          totals: [],
        })
      },
    })
    assert.ok(outboxHtml.includes(">Provider Outbox</h1>"))
    assert.ok(outboxHtml.includes("Queued outbound PSP writes"))
    assert.ok(outboxHtml.includes('href="/admin/billing/subscriptions/dunning"'))
    assert.ok(outboxHtml.includes("Subscriptions › Dunning"))
    assert.ok(
      outboxHtml.includes(
        "No outbound provider writes or held notices are queued."
      )
    )
    assert.ok(
      outboxHtml.includes(
        "No outbound PSP write or customer notice sends under readonly writes."
      )
    )
    assert.ok(outboxHtml.includes("Charges (0)"))
    assert.ok(outboxHtml.includes("Provider writes (0)"))
    assert.ok(outboxHtml.includes("Messages (0)"))
    assert.equal(outboxHtml.includes("Ends (0)"), false)
    assert.equal(outboxHtml.includes("Reconcile (0)"), false)

    const holdHtml = renderWithServices(React.createElement(IncidentDetailPage), {
      pathname: "/admin/billing/ops/incidents/inc_hold_1",
      params: { id: "inc_hold_1" },
      access: { merchant_config: "read", pending_actions: "read" },
      seed: (qc, services) => {
        qc.setQueryData(services.adminQueries.incident("inc_hold_1").queryKey, {
          id: "inc_hold_1",
          type: "hold.controls",
          subject: "readonly",
          label: "Merchant writes are read-only",
          severity: "warning",
          status: "open",
          deployment: false,
          hold: "provider writes",
          fix: "Raise writes when ready.",
          action: null,
          actions: ["release_held", "discard_held"],
          open_items: 0,
          items_dropped: 0,
          opened_at: "2026-12-08T18:00:00Z",
          last_seen_at: "2026-12-08T19:00:00Z",
          evidence: null,
        })
        qc.setQueryData(
          services.adminQueries.incidentItems("inc_hold_1", { limit: 25 }, false)
            .queryKey,
          { data: [], next_cursor: null }
        )
      },
    })
    assert.ok(
      holdHtml.includes('href="/admin/billing/ops/pending-actions"'),
      "hold incident detail must link to Provider Outbox when pending_actions is granted"
    )
    assert.ok(holdHtml.includes("Review queued writes in Provider Outbox"))

    const controlsHtml = renderWithServices(React.createElement(ControlsCard), {
      pathname: "/admin/billing/settings/psps",
      access: { merchant_config: "read" },
      seed: (qc, services) => {
        qc.setQueryData(services.adminQueries.merchantControls().queryKey, {
          writes: "full",
          destructive_armed: false,
          book_armed: true,
        })
      },
    })
    assert.ok(
      controlsHtml.includes(
        "External provider cancels and deletes require approval"
      )
    )

    const readonlyDisarmedHtml = renderWithServices(
      React.createElement(ControlsCard),
      {
        pathname: "/admin/billing/settings/psps",
        access: { merchant_config: "read" },
        seed: (qc, services) => {
          qc.setQueryData(services.adminQueries.merchantControls().queryKey, {
            writes: "readonly",
            destructive_armed: false,
            book_armed: true,
          })
        },
      }
    )
    assert.ok(
      readonlyDisarmedHtml.includes(
        "External provider cancels and deletes require approval"
      ),
      "readonly mode must still display the destructive approval badge"
    )

    const readonlyArmedHtml = renderWithServices(
      React.createElement(ControlsCard),
      {
        pathname: "/admin/billing/settings/psps",
        access: { merchant_config: "read" },
        seed: (qc, services) => {
          qc.setQueryData(services.adminQueries.merchantControls().queryKey, {
            writes: "readonly",
            destructive_armed: true,
            book_armed: true,
          })
        },
      }
    )
    assert.ok(
      readonlyArmedHtml.includes(
        "External provider cancels and deletes armed (held while read-only)"
      ),
      "readonly mode with destructive_armed=true must clarify actions are armed but held"
    )

    const limitedArmedHtml = renderWithServices(
      React.createElement(ControlsCard),
      {
        pathname: "/admin/billing/settings/psps",
        access: { merchant_config: "read" },
        seed: (qc, services) => {
          qc.setQueryData(services.adminQueries.merchantControls().queryKey, {
            writes: "limited",
            destructive_armed: true,
            book_armed: true,
          })
        },
      }
    )
    assert.ok(
      limitedArmedHtml.includes(
        "External provider cancels and deletes armed (held while limited)"
      ),
      "limited mode with destructive_armed=true must clarify actions are armed but held"
    )

    for (const key of [
      "Provider Outbox",
      "Queued outbound PSP writes (charges, provider cancels and deletes, refunds) and held customer notices waiting on writes posture, destructive_armed, or manual approval. Verified local state updates apply automatically; future-day dunning lives under ",
      "Subscriptions › Dunning",
      "Review queued writes in Provider Outbox",
      "Reads the provider read-only. Verified facts and local updates are recorded; any external provider writes wait in Provider Outbox.",
      "This database is a disarmed copy of the billing book. No outbound write runs until the book is armed.",
      "No outbound PSP write or customer notice sends under readonly writes. Pre-approvals stay parked until writes are raised to limited or full. Discard works now.",
      "Every queued outbound write re-checks live provider and billing state before sending and self-cancels if state moved.",
      "No outbound provider writes or held notices are queued.",
      "No queued items in this category.",
      "Nothing here has been sent to a provider. As of ",
      "Approve outbox actions",
      "Discard outbox items",
      "Discarding permanently cancels unsent queued writes or held customer notices and prevents them from re-queuing.",
      "External provider cancels and deletes run",
      "External provider cancels and deletes require approval",
      "External provider cancels and deletes armed (held while read-only)",
      "External provider cancels and deletes armed (held while limited)",
      "Require approval for external provider cancels and deletes",
      "When checked, automated card deletions and non-Stripe provider cancels wait in Provider Outbox for review. Automated card renewals and dunning retries still run under Full writes, and verified local endings and revocations apply automatically.",
      "Full immediately enables automated card renewals and dunning retries (even while external cancels and deletes require approval), charging real money on a live account. Turn it on only on the one copy of this merchant that stays live.",
    ]) {
      assert.ok(
        key in billingAdminMessages,
        `expected message key ${JSON.stringify(key)} in messages.ts`
      )
    }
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

  it("shows Test mode banner and badge in test mode, hides them in live mode, and omits toggle for unpaired merchants", async () => {
    const sections = [
      { label: "Billing", items: [{ title: "Overview", href: "/admin/billing" }] },
    ]
    const nav = { pathname: "/admin/billing", search: "", navigate: () => {} }

    const liveHtml = renderToStaticMarkup(
      React.createElement(
        AdminShell,
        {
          navigation: nav,
          merchant: liveMerchant,
          merchants: [liveMerchant, testMerchant],
          onMerchantChange: () => {},
          sections,
        },
        React.createElement("div", null, "Live body")
      )
    )
    assert.ok(liveHtml.includes('data-environment="live"'))
    assert.ok(liveHtml.includes("data-environment-toggle"))
    assert.ok(liveHtml.includes('data-environment-option="live"'))
    assert.ok(liveHtml.includes('data-environment-option="test"'))
    assert.equal(
      liveHtml.includes("data-test-mode-banner"),
      false,
      "Live mode must not show the Test mode banner"
    )

    const testHtml = renderToStaticMarkup(
      React.createElement(
        AdminShell,
        {
          navigation: nav,
          merchant: testMerchant,
          merchants: [liveMerchant, testMerchant],
          onMerchantChange: () => {},
          sections,
        },
        React.createElement("div", null, "Test body")
      )
    )
    assert.ok(testHtml.includes('data-environment="test"'))
    assert.ok(testHtml.includes("data-environment-toggle"))
    assert.ok(testHtml.includes("data-test-mode-banner"))
    assert.ok(testHtml.includes("data-test-mode-badge"))
    assert.ok(testHtml.includes("Test mode"))
    assert.ok(
      testHtml.includes(
        "Viewing test data. No real money moves in this environment."
      )
    )
    assert.ok(testHtml.includes("Switch to live"))
    assert.ok(testHtml.includes("bg-amber-500"))

    // Single unpaired live merchant must not render a broken toggle or test banner.
    const soloLiveHtml = renderToStaticMarkup(
      React.createElement(
        AdminShell,
        {
          navigation: nav,
          merchant: soloLiveMerchant,
          merchants: [soloLiveMerchant],
          onMerchantChange: () => {},
          sections,
        },
        React.createElement("div", null, "Solo live body")
      )
    )
    assert.equal(soloLiveHtml.includes("data-environment-toggle"), false)
    assert.equal(soloLiveHtml.includes("data-test-mode-banner"), false)

    // Unpaired test merchant renders Test mode banner + badge without a broken toggle or Switch to live button.
    const soloTestHtml = renderToStaticMarkup(
      React.createElement(
        AdminShell,
        {
          navigation: nav,
          merchant: soloTestMerchant,
          merchants: [soloTestMerchant],
          onMerchantChange: () => {},
          sections,
        },
        React.createElement("div", null, "Solo test body")
      )
    )
    assert.equal(soloTestHtml.includes("data-environment-toggle"), false)
    assert.equal(soloTestHtml.includes("data-switch-to-live"), false)
    assert.ok(soloTestHtml.includes("data-test-mode-banner"))
    assert.ok(soloTestHtml.includes("data-test-mode-header-badge"))
    assert.ok(soloTestHtml.includes("Test mode"))

    // StandaloneNavBar also surfaces the Test mode banner for drop-in BillingAdmin hosts.
    const standaloneTestHtml = renderWithServices(
      React.createElement(StandaloneNavBar),
      {
        pathname: "/admin/billing",
        access: { scope_id: "m_test_1", metrics: true },
        merchant: testMerchant,
      }
    )
    assert.ok(standaloneTestHtml.includes("data-test-mode-banner"))
    assert.ok(standaloneTestHtml.includes("Test mode"))

    const { billingAdminMessages } = await ssr.ssrLoadModule(
      "/src/admin/messages.ts"
    )
    for (const key of [
      "Environment",
      "Live",
      "Test",
      "Test mode",
      "Viewing test data. No real money moves in this environment.",
      "Switch to live",
    ]) {
      assert.ok(
        key in billingAdminMessages,
        `expected message key ${JSON.stringify(key)} in messages.ts`
      )
    }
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

  it("re-anchors forecast coordinates at the top above historical widgets on drag and registers all new messages", async () => {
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

    const { billingAdminMessages } = await ssr.ssrLoadModule(
      "/src/admin/messages.ts"
    )
    for (const key of [
      "Forecast",
      "Forecast horizon",
      "Forward projection",
      "Projects forward from today using scheduled changes and recent rates, independent of the historical date range above.",
      "Next 30 days",
      "Next 90 days",
      "Next 6 months",
      "Next 12 months",
      "Follows the forecast horizon picked on the dashboard.",
      "Follows the range picked on the dashboard.",
      "Scheduled MRR changes from pending cancellations, downgrades, and upgrades.",
      "Paid deferred revenue scheduled to be recognised over the window.",
      "Needs new-sales history",
      "Projected new sales cash based on recent daily rate and linear trend.",
      "Daily rate",
      "Trend",
      "per 30 days",
      "Waiting for provider history.",
      "New sales paid",
    ]) {
      assert.ok(
        key in billingAdminMessages,
        `expected message key ${JSON.stringify(key)} in messages.ts`
      )
    }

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
    const { billingAdminMessages } = await ssr.ssrLoadModule(
      "/src/admin/messages.ts"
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

    // ForecastViz renders accurate `when` tooltip for both renewal and initial, and omits delta when compareWhen is null.
    const stubRegistry = {
      direction: () => "up_is_good",
    }
    const collectedResult = {
      range: { from: "2025-12-09T00:00:00Z", to: "2026-01-08T00:00:00Z" },
      columns: [{ name: "cash", kind: "measure", unit: "money" }],
      rows: [["4000.00"]],
      freshness: [],
    }
    const renewalResult = {
      range: { from: "2026-12-09T00:00:00Z", to: "2027-01-08T00:00:00Z" },
      columns: [
        { name: "expected_renewal_revenue", kind: "measure", unit: "money" },
      ],
      rows: [["5200.00"]],
    }
    const newSalesResult = {
      range: { from: "2026-12-09T00:00:00Z", to: "2027-01-08T00:00:00Z" },
      columns: [
        { name: "expected_new_sales", kind: "measure", unit: "money" },
      ],
      rows: [["3500.00"]],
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
    assert.ok(
      renewalPrevHtml.includes("in renewals collected last 30 days"),
      `expected renewal previous label in: ${renewalPrevHtml}`
    )

    const newSalesYearHtml = renderToStaticMarkup(
      React.createElement(ForecastViz, {
        result: newSalesResult,
        collected: collectedResult,
        compareWhen: forecastComparisonWhen("30d", "year", "initial"),
        currency: "USD",
        registry: stubRegistry,
      })
    )
    assert.ok(newSalesYearHtml.includes("data-change"))
    assert.ok(
      newSalesYearHtml.includes("in new sales collected same period last year"),
      `expected new sales year label in: ${newSalesYearHtml}`
    )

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

    const newSalesNoneHtml = renderToStaticMarkup(
      React.createElement(ForecastViz, {
        result: newSalesResult,
        collected: undefined,
        compareWhen: null,
        currency: "USD",
        registry: stubRegistry,
      })
    )
    assert.equal(newSalesNoneHtml.includes("data-change"), false)

    // Message keys registered in messages.ts.
    for (const key of [
      "Forecast comparison",
      "vs last",
      "vs last 30 days",
      "vs last 90 days",
      "vs last 6 months",
      "vs last 12 months",
      "vs same period last year",
      "No comparison",
      "in renewals collected",
      "in new sales collected",
      "collected",
      "last",
      "same period last year",
      "week",
      "weeks",
      "month",
      "months",
      "year",
      "years",
    ]) {
      assert.ok(
        key in billingAdminMessages,
        `expected message key ${JSON.stringify(key)} in messages.ts`
      )
    }

    // Dashboard Forecast header renders the Forecast comparison selector synchronized with URL params.
    const forecastWidgets = [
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
        query: {
          measures: ["expected_renewal_revenue"],
          range: { next: "30d" },
        },
        grid: { x: 0, y: 1, w: 6, h: 3 },
        fixed_range: false,
      },
      {
        id: "kpi-expected-new-sales",
        title: "Expected new sales",
        viz: "forecast",
        query: {
          measures: ["expected_new_sales"],
          range: { next: "30d" },
        },
        grid: { x: 6, y: 1, w: 6, h: 3 },
        fixed_range: false,
      },
    ]
    const seedDashboard = (queryClient, services) => {
      queryClient.setQueryData(services.adminQueries.dashboard().queryKey, {
        widgets: forecastWidgets,
        is_default: true,
        profile: { subscriptions: true, card_payments: true },
      })
      queryClient.setQueryData(
        services.adminQueries.metricsSchema().queryKey,
        { measures: [], dimensions: [] }
      )
    }

    const defaultHtml = renderWithServices(
      React.createElement(dashMod.DashboardPage),
      {
        pathname: "/admin/billing",
        search: "?forecast=90d",
        access: { metrics: true },
        seed: seedDashboard,
      }
    )
    assert.ok(defaultHtml.includes('aria-label="Forecast comparison"'))
    assert.ok(defaultHtml.includes("vs last 90 days"))

    const yearHtml = renderWithServices(
      React.createElement(dashMod.DashboardPage),
      {
        pathname: "/admin/billing",
        search: "?forecast=90d&forecast_compare=year",
        access: { metrics: true },
        seed: seedDashboard,
      }
    )
    assert.ok(yearHtml.includes("vs same period last year"))

    const noneHtml = renderWithServices(
      React.createElement(dashMod.DashboardPage),
      {
        pathname: "/admin/billing",
        search: "?forecast=90d&forecast_compare=none",
        access: { metrics: true },
        seed: seedDashboard,
      }
    )
    assert.ok(noneHtml.includes("No comparison"))
  })
})

describe("PSP status labels and Takes new payments gate", () => {
  it("renders Healthy / Read-only / clean Not configured and gates Takes new payments on required payment credentials", async () => {
    const {
      pspStatus,
      pspMissingReason,
      isReadOnlyPSP,
      missingPaymentCredentials,
      takesNewPaymentsBlockedReason,
    } = await ssr.ssrLoadModule("/src/admin/lib/psp-words.ts")
    const { billingAdminMessages } = await ssr.ssrLoadModule(
      "/src/admin/messages.ts"
    )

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

    const queryClient = new QueryClient({
      defaultOptions: { queries: { retry: false } },
    })
    const services = createAdminServices({
      baseUrl: "https://example.test/v1",
      auth: {
        authFetch: async () =>
          new Response(JSON.stringify({}), {
            status: 200,
            headers: { "Content-Type": "application/json" },
          }),
      },
      merchant: { id: "m_1", slug: "acme", display_name: "Acme" },
    })
    const renderRow = (psp, edits = true) =>
      renderToStaticMarkup(
        React.createElement(
          QueryClientProvider,
          { client: queryClient },
          React.createElement(
            AdminContext.Provider,
            {
              value: {
                host: {},
                services,
                activeMerchant: {
                  id: "m_1",
                  slug: "acme",
                  display_name: "Acme",
                },
                basePath: "/admin/billing",
              },
            },
            React.createElement(
              ConfirmContext.Provider,
              { value: async () => true },
              React.createElement(
                "table",
                null,
                React.createElement(
                  "tbody",
                  null,
                  React.createElement(PSPRow, {
                    psp,
                    railDefinitions: [],
                    vaultKinds: {},
                    edits,
                  })
                )
              )
            )
          )
        )
      )

    try {
      // 1. Configured PSP renders "Healthy" (orthogonal to takes_new_payments=false).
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
        freshness: { ...baseFreshness, psp_id: "psp_nmi_ok", key: "nmi-direct" },
        gateway_id: "579145",
        card_storage_options: [""],
        credentials: {
          security_key: {
            configured: true,
            required: true,
            validated_at: nowIso,
          },
          webhook_signing_secret: {
            configured: false,
            required: false,
            validated_at: null,
          },
        },
        revision: 2,
        created_at: nowIso,
        updated_at: nowIso,
      }
      // NMI with security_key set but webhook_signing_secret unset is "Webhooks off" (not Healthy),
      // while Takes new payments stays enabled and missing tokenization_key shows a clear note.
      assert.deepEqual(pspStatus(healthyNmiOff), {
        label: "Webhooks off",
        tone: "held",
      })
      assert.deepEqual(missingPaymentCredentials(healthyNmiOff), [])
      assert.equal(takesNewPaymentsBlockedReason(healthyNmiOff), undefined)

      const nmiRowHtml = renderRow(healthyNmiOff, true)
      assert.ok(
        nmiRowHtml.includes('data-testid="psp-status">Webhooks off</span>'),
        "NMI without webhook_signing_secret must display Webhooks off instead of Healthy"
      )
      assert.equal(
        nmiRowHtml.includes('data-testid="psp-status">Healthy</span>'),
        false,
        "NMI without webhook_signing_secret must not claim Healthy"
      )
      assert.ok(
        nmiRowHtml.includes("Webhook signing secret: Not set"),
        "optional NMI webhook_signing_secret pill remains visible"
      )
      assert.ok(
        nmiRowHtml.includes(
          "Tokenization key not set · browser card checkout off"
        ),
        "NMI without tokenization_key must note browser card checkout is off"
      )
      // Once webhook_signing_secret and tokenization_key are both set, NMI is Healthy with no tokenization note.
      const fullyConfiguredNmi = {
        ...healthyNmiOff,
        tokenization_key: "pub_tok_123",
        credentials: {
          ...healthyNmiOff.credentials,
          webhook_signing_secret: {
            configured: true,
            required: false,
            validated_at: null,
          },
        },
      }
      assert.deepEqual(pspStatus(fullyConfiguredNmi), {
        label: "Healthy",
        tone: "settled",
      })
      const fullNmiHtml = renderRow(fullyConfiguredNmi, true)
      assert.ok(
        fullNmiHtml.includes('data-testid="psp-status">Healthy</span>'),
        "NMI with security_key and webhook_signing_secret must display Healthy"
      )
      assert.equal(
        fullNmiHtml.includes('data-testid="psp-status">Active</span>'),
        false,
        "configured PSP must not display ambiguous Active status badge"
      )
      assert.equal(
        fullNmiHtml.includes("Tokenization key not set"),
        false,
        "NMI with tokenization_key set must not display missing tokenization key note"
      )
      // NMI with security_key configured and webhook_signing_secret unset keeps switch enabled.
      const nmiSwitch =
        nmiRowHtml.match(/<span[^>]*role="switch"[^>]*>/)?.[0] ??
        nmiRowHtml.match(/<button[^>]*role="switch"[^>]*>/)?.[0] ??
        ""
      assert.ok(nmiSwitch.length > 0, "expected switch element in PSPRow")
      const isSwitchDisabled = (tag) =>
        /\sdisabled(?:=|\s|>)|aria-disabled="true"|data-disabled=""/.test(tag)
      assert.equal(
        isSwitchDisabled(nmiSwitch),
        false,
        "NMI switch must stay enabled when security_key is set even without webhook_signing_secret"
      )

      // 2. CCBill with DataLink configured and Salt unset renders "Read-only" with no redundant Salt subtitle,
      //    and disables Takes new payments with a Salt tooltip.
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
        freshness: {
          ...baseFreshness,
          psp_id: "psp_ccb_ro",
          key: "ccbill-ro",
          rail: "ccbill",
        },
        client_accnum: "945280",
        subaccounts: [
          { subaccount: "0000", default: true, salt_configured: false },
          { subaccount: "0001", default: false, salt_configured: false },
        ],
        card_storage_options: [],
        credentials: {
          datalink_username: {
            configured: true,
            required: false,
            validated_at: nowIso,
          },
          datalink_password: {
            configured: true,
            required: false,
            validated_at: nowIso,
          },
          webhook_token: {
            configured: false,
            required: false,
            validated_at: null,
          },
        },
        revision: 3,
        created_at: nowIso,
        updated_at: nowIso,
      }
      assert.equal(isReadOnlyPSP(ccbillReadOnly), true)
      assert.deepEqual(pspStatus(ccbillReadOnly), {
        label: "Read-only",
        tone: "muted",
      })
      assert.deepEqual(missingPaymentCredentials(ccbillReadOnly), ["salt"])
      assert.equal(
        takesNewPaymentsBlockedReason(ccbillReadOnly),
        "Configure Salt to take new payments."
      )

      const ccbillRoHtml = renderRow(ccbillReadOnly, true)
      assert.ok(
        ccbillRoHtml.includes('data-testid="psp-status">Read-only</span>'),
        "CCBill with DataLink configured and Salt unset must render Read-only"
      )
      assert.equal(
        ccbillRoHtml.includes("Salt not set"),
        false,
        "Status column must not repeat redundant Salt not set subtitle"
      )
      assert.ok(
        ccbillRoHtml.includes('title="Configure Salt to take new payments."'),
        "disabled Takes new payments switch must explain missing Salt"
      )
      const ccbillRoSwitch =
        ccbillRoHtml.match(/<span[^>]*role="switch"[^>]*>/)?.[0] ??
        ccbillRoHtml.match(/<button[^>]*role="switch"[^>]*>/)?.[0] ??
        ""
      assert.ok(ccbillRoSwitch.length > 0)
      assert.equal(
        isSwitchDisabled(ccbillRoSwitch),
        true,
        "CCBill missing Salt must disable Takes new payments switch"
      )

      // CCBill with refused DataLink credentials must NOT claim Read-only.
      const ccbillRefused = {
        ...ccbillReadOnly,
        freshness: {
          ...ccbillReadOnly.freshness,
          cause: "credentials_refused",
        },
      }
      assert.equal(isReadOnlyPSP(ccbillRefused), false)
      assert.deepEqual(pspStatus(ccbillRefused), {
        label: "Not configured",
        reason: undefined,
        tone: "held",
      })

      // 3. Not configured PSP omits redundant credential subtitle in Status column,
      //    while pspMissingReason preserves it for Connections and non-credential reasons stay shown.
      const nmiUnconfigured = {
        ...healthyNmiOff,
        id: "psp_nmi_missing",
        key: "nmi-missing",
        armed: false,
        status: "not_configured",
        status_reason: "security_key",
        credentials: {
          security_key: {
            configured: false,
            required: true,
            validated_at: null,
          },
          webhook_signing_secret: {
            configured: false,
            required: false,
            validated_at: null,
          },
        },
      }
      assert.deepEqual(pspStatus(nmiUnconfigured), {
        label: "Not configured",
        reason: undefined,
        tone: "held",
      })
      assert.equal(pspMissingReason(nmiUnconfigured), "Security key not set")
      assert.equal(
        takesNewPaymentsBlockedReason(nmiUnconfigured),
        "Configure Security key to take new payments."
      )
      const nmiUnconfiguredHtml = renderRow(nmiUnconfigured, true)
      assert.ok(
        nmiUnconfiguredHtml.includes(
          'data-testid="psp-status">Not configured</span>'
        )
      )
      assert.equal(
        nmiUnconfiguredHtml.includes("Security key not set"),
        false,
        "Status column must not repeat Security key not set when Credentials pill already shows it"
      )
      assert.ok(
        nmiUnconfiguredHtml.includes(
          'title="Configure Security key to take new payments."'
        )
      )

      // Non-credential status_reason is preserved.
      assert.deepEqual(
        pspStatus({
          ...nmiUnconfigured,
          status_reason: "its settings do not resolve",
        }),
        {
          label: "Not configured",
          reason: "its settings do not resolve",
          tone: "held",
        }
      )

      // 4. Stripe missing secret_key, Solana missing treasury, and credentials_rejected block turning ON,
      //    while a PSP that is currently ON can still be toggled OFF.
      const stripeMissing = {
        ...healthyNmiOff,
        id: "psp_stripe_missing",
        key: "stripe-missing",
        rail: "stripe",
        gateway_id: undefined,
        account_id: "acct_123",
        status: "not_configured",
        status_reason: "secret_key",
        credentials: {
          secret_key: { configured: false, required: true, validated_at: null },
          webhook_signing_secret: {
            configured: true,
            required: true,
            validated_at: null,
          },
        },
      }
      assert.equal(
        takesNewPaymentsBlockedReason(stripeMissing),
        "Configure Secret key to take new payments."
      )

      const solanaMissingTreasury = {
        ...healthyNmiOff,
        id: "psp_sol_missing",
        key: "sol-missing",
        rail: "solana",
        environment: "devnet",
        gateway_id: undefined,
        treasury: "",
        credentials: {},
      }
      assert.equal(
        takesNewPaymentsBlockedReason(solanaMissingTreasury),
        "Configure Treasury wallet to take new payments."
      )

      const rejectedPSP = {
        ...healthyNmiOff,
        status: "credentials_rejected",
        status_reason: "provider refused key",
      }
      assert.equal(
        takesNewPaymentsBlockedReason(rejectedPSP),
        "Update rejected credentials to take new payments."
      )

      // Turning OFF remains enabled if takes_new_payments is somehow true while missing credentials.
      const nmiStuckOnHtml = renderRow(
        { ...nmiUnconfigured, takes_new_payments: true },
        true
      )
      const stuckOnSwitch =
        nmiStuckOnHtml.match(/<span[^>]*role="switch"[^>]*>/)?.[0] ??
        nmiStuckOnHtml.match(/<button[^>]*role="switch"[^>]*>/)?.[0] ??
        ""
      assert.ok(stuckOnSwitch.length > 0)
      assert.equal(
        isSwitchDisabled(stuckOnSwitch),
        false,
        "switch must remain enabled to turn OFF even if required credentials are missing"
      )

      // 5. All new UI message keys are registered in messages.ts.
      for (const key of [
        "Healthy",
        "Read-only",
        "Treasury wallet",
        "Configure Salt to take new payments.",
        "Configure Security key to take new payments.",
        "Configure Secret key to take new payments.",
        "Configure Treasury wallet to take new payments.",
        "Update rejected credentials to take new payments.",
        "Unarchive this PSP to take new payments.",
      ]) {
        assert.ok(
          Object.prototype.hasOwnProperty.call(billingAdminMessages, key),
          `expected message key ${JSON.stringify(key)} in messages.ts`
        )
      }
    } finally {
      queryClient.clear()
    }
  })

  it("manages consolidated CCBill subaccounts with optional per-subaccount Salt, default selection, and account subtitle", async () => {
    const settingsMod = await ssr.ssrLoadModule(
      "/src/admin/pages/settings/index.tsx"
    )
    const wordsMod = await ssr.ssrLoadModule("/src/admin/lib/psp-words.ts")
    const {
      emptyCCBillSubaccounts,
      ccbillDraftSaltConfigured,
      ccbillSubaccountDraftsFromPSP,
      ccbillSubaccountsValid,
      ccbillSubaccountsDirty,
      buildCCBillSubaccountParams,
      CCBillSubaccountsEditor,
    } = settingsMod

    // 1. pspAccount formats consolidated CCBill account + singular/plural subaccounts.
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

    // 2. Empty default, validation, dirty-tracking, and payload builder.
    const initial = emptyCCBillSubaccounts()
    assert.equal(initial.length, 1)
    assert.equal(initial[0].isDefault, true)
    assert.equal(ccbillSubaccountsValid(initial), false, "blank subaccount is invalid")
    assert.equal(
      ccbillSubaccountsValid([
        { id: "a", subaccount: "0000", isDefault: true, salt: "", clearSalt: false, saltConfigured: false },
        { id: "b", subaccount: "0000", isDefault: false, salt: "", clearSalt: false, saltConfigured: false },
      ]),
      false,
      "duplicate subaccounts are invalid"
    )
    assert.equal(
      ccbillSubaccountsValid([
        { id: "a", subaccount: "00ab", isDefault: true, salt: "", clearSalt: false, saltConfigured: false },
      ]),
      false,
      "non-digit subaccounts are invalid"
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

    // 3. CCBillSubaccountsEditor renders rows, SecretInput for salt, and Clear Salt in edit mode.
    const editorHtml = renderToStaticMarkup(
      React.createElement(CCBillSubaccountsEditor, {
        idPrefix: "edit-ccbill",
        mode: "edit",
        rows: drafts,
        onChange: () => {},
      })
    )
    assert.ok(editorHtml.includes('data-testid="ccbill-subaccounts-editor"'))
    assert.equal(
      (editorHtml.match(/data-testid="ccbill-subaccount-row"/g) ?? []).length,
      2
    )
    assert.ok(editorHtml.includes('name="salt.0000"'))
    assert.ok(editorHtml.includes('name="salt.0001"'))
    assert.equal(
      (editorHtml.match(/data-testid="ccbill-subaccount-clear-salt"/g) ?? []).length,
      1,
      "only the subaccount with configured salt must show Clear salt button"
    )

    // 4. Renaming an existing subaccount in-place clears its effective saltConfigured state.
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
    const renamedHtml = renderToStaticMarkup(
      React.createElement(CCBillSubaccountsEditor, {
        idPrefix: "edit-ccbill-renamed",
        mode: "edit",
        rows: renamed,
        onChange: () => {},
      })
    )
    assert.equal(
      (renamedHtml.match(/data-testid="ccbill-subaccount-clear-salt"/g) ?? []).length,
      0,
      "renamed subaccount must not show Clear salt button"
    )
    assert.equal(
      renamedHtml.includes("Leave blank to keep"),
      false,
      "renamed subaccount must not show Leave blank to keep placeholder"
    )
    assert.equal(
      (renamedHtml.match(/>Not set</g) ?? []).length,
      2,
      "renamed subaccount must immediately reflect Not set"
    )
  })
})
