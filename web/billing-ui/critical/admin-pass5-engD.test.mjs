import assert from "node:assert/strict"
import path from "node:path"
import { after, before, describe, it } from "node:test"
import React from "react"
import { renderToStaticMarkup } from "react-dom/server"
import { QueryClient, QueryClientProvider } from "@tanstack/react-query"
import { createServer } from "vite"

const root = path.resolve(import.meta.dirname, "..")

const fullAccess = {
  scope_id: "m_1",
  admin: "update",
  catalog: "update",
  merchant_config: "update",
  pending_actions: "update",
  deployment_incidents: "update",
  metrics: true,
}

let ssr
let AdminContext
let createAdminServices
let AdminUIContext
let AdminRouter
let ConfirmProvider
let TooltipProvider

before(async () => {
  ssr = await createServer({
    root,
    configFile: path.join(root, "vite.config.ts"),
    logLevel: "silent",
    server: { middlewareMode: true },
    appType: "custom",
  })
  ;({ AdminContext, createAdminServices } =
    await ssr.ssrLoadModule("/src/admin/context.tsx"))
  ;({ AdminUIContext } = await ssr.ssrLoadModule("/src/admin/ui-context.tsx"))
  ;({ AdminRouter } = await ssr.ssrLoadModule("/src/admin/router.tsx"))
  ;({ ConfirmProvider } = await ssr.ssrLoadModule(
    "/src/admin/components/confirm.tsx"
  ))
  ;({ TooltipProvider } = await ssr.ssrLoadModule(
    "/src/admin/components/ui/tooltip.tsx"
  ))
})

after(async () => {
  await ssr?.close()
})

function renderIncidents(element, { search = "", seed } = {}) {
  const merchant = {
    id: "m_1",
    slug: "acme",
    display_name: "Acme",
    environment: "live",
  }
  const services = createAdminServices({
    namespace: "engD-test",
    isCurrent: () => true,
    baseUrl: "https://example.test/v1",
    auth: {
      authFetch: async () =>
        new Response(JSON.stringify({}), {
          status: 200,
          headers: { "Content-Type": "application/json" },
        }),
    },
    merchant,
  })
  const queryClient = new QueryClient({
    defaultOptions: { queries: { gcTime: 0, retry: false } },
  })
  queryClient.setQueryData(services.adminQueries.access().queryKey, fullAccess)
  if (seed) seed(queryClient, services)
  try {
    return renderToStaticMarkup(
      React.createElement(
        AdminUIContext.Provider,
        { value: { namespace: "engD-test" } },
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
                navigation: {
                  pathname: "/admin/billing/ops/incidents",
                  search,
                  navigate: () => {},
                },
              },
              React.createElement(
                ConfirmProvider,
                null,
                React.createElement(TooltipProvider, null, element)
              )
            )
          )
        )
      )
    )
  } finally {
    queryClient.clear()
  }
}

describe("Pass-5 Engineer D regressions (Customer Subscriptions sort & Incidents gauge group sub-pills)", () => {
  it("passes sort=started_at in customerSubscriptions so live subscriptions appear first", async () => {
    const requestedUrls = []
    const services = createAdminServices({
      namespace: "engD-subs",
      isCurrent: () => true,
      baseUrl: "https://example.test/v1",
      auth: {
        authFetch: async (url) => {
          requestedUrls.push(String(url))
          return new Response(JSON.stringify({ data: [], next_cursor: null }), {
            status: 200,
            headers: { "Content-Type": "application/json" },
          })
        },
      },
      merchant: {
        id: "m_1",
        slug: "acme",
        display_name: "Acme",
        environment: "live",
      },
    })

    const opts = services.adminQueries.customerSubscriptions("cust_123", 25, "")
    await opts.queryFn({
      client: new QueryClient(),
      queryKey: opts.queryKey,
      signal: new AbortController().signal,
      meta: opts.meta,
    })

    assert.equal(requestedUrls.length, 1)
    const parsed = new URL(requestedUrls[0])
    assert.equal(parsed.pathname, "/v1/subscriptions")
    assert.equal(parsed.searchParams.get("customer_id"), "cust_123")
    assert.equal(parsed.searchParams.get("sort"), "started_at")
    assert.equal(parsed.searchParams.get("limit"), "25")
  })

  it("keeps Paying, no access (group=orphaned) sub-pills scoped to no-access rows", async () => {
    const model = await ssr.ssrLoadModule("/src/admin/pages/incidents/model.ts")
    const { IncidentsPage } = await ssr.ssrLoadModule(
      "/src/admin/pages/incidents/index.tsx"
    )

    // 1. resolveIncidentGaugeGroup keeps group active when type belongs to the group.
    assert.deepEqual(model.resolveIncidentGaugeGroup("orphaned", "", false), {
      group: "orphaned",
      groupType: "",
    })
    assert.deepEqual(
      model.resolveIncidentGaugeGroup(
        "orphaned",
        "drift.still_billing_canceled",
        false
      ),
      {
        group: "orphaned",
        groupType: "drift.still_billing_canceled",
      }
    )
    assert.deepEqual(
      model.resolveIncidentGaugeGroup(
        "freeloader",
        "drift.provider_ended",
        false
      ),
      {
        group: "freeloader",
        groupType: "drift.provider_ended",
      }
    )
    // Unrelated types or deployment scope exit the group.
    assert.deepEqual(
      model.resolveIncidentGaugeGroup(
        "orphaned",
        "drift.duplicate_billing",
        false
      ),
      { group: "", groupType: "" }
    )
    assert.deepEqual(
      model.resolveIncidentGaugeGroup("orphaned", "drift.*", false),
      { group: "", groupType: "" }
    )
    assert.deepEqual(
      model.resolveIncidentGaugeGroup(
        "orphaned",
        "drift.still_billing_canceled",
        true
      ),
      { group: "", groupType: "" }
    )

    // 2. incidentGaugeGroupTypes narrows fetching to only the chosen sub-pill type.
    assert.equal(model.incidentGaugeGroupTypes("orphaned", "").length, 3)
    assert.deepEqual(
      model.incidentGaugeGroupTypes("orphaned", "drift.still_billing_canceled"),
      [
        {
          type: "drift.still_billing_canceled",
          label: "Still billing canceled",
        },
      ]
    )

    // 3. Applying the orphaned group predicate to drift.still_billing_canceled still
    // excludes customers who already have active access.
    const candidates = [
      {
        id: "inc_no_access",
        type: "drift.still_billing_canceled",
        evidence: { local: { has_active_access: false } },
      },
      {
        id: "inc_has_access",
        type: "drift.still_billing_canceled",
        evidence: { local: { has_active_access: true } },
      },
    ]
    const scoped = candidates.filter((inc) =>
      model.INCIDENT_GAUGE_GROUPS.orphaned.matches(inc)
    )
    assert.deepEqual(
      scoped.map((inc) => inc.id),
      ["inc_no_access"]
    )

    // 4. SSR with ?group=orphaned&type=drift.still_billing_canceled keeps the gauge
    // group bar rendered, highlights the sub-pill, and suppresses the separate drift bar.
    const html = renderIncidents(React.createElement(IncidentsPage), {
      search: "?group=orphaned&type=drift.still_billing_canceled",
      seed: (qc, services) => {
        qc.setQueryData(services.adminQueries.incidentGauges().queryKey, {
          total_open: 400,
          orphaned_members: 322,
          freeloaders: 12,
          duplicate_coverage: 40,
        })
        qc.setQueryData(
          [
            ...services.queryKeys.ops(),
            "incidents",
            "group",
            "orphaned",
            "drift.still_billing_canceled",
            {
              scope: undefined,
              status: "open",
              severity: undefined,
              type: "drift.still_billing_canceled",
              needs_person: undefined,
              acknowledged: undefined,
              include_snoozed: undefined,
            },
            25,
            0,
          ],
          { data: [], next_cursor: null }
        )
      },
    })

    const barStart = html.indexOf('data-testid="gauge-group-filters"')
    assert.ok(barStart > 0, "gauge-group-filters bar must stay visible")
    const barEnd = html.indexOf("</div>", barStart)
    const barHtml = html.slice(barStart, barEnd)
    assert.match(
      barHtml,
      /aria-pressed="false"[^>]*>All matching</,
      "All matching pill must be unpressed when a sub-pill is active"
    )
    assert.match(
      barHtml,
      /aria-pressed="true"[^>]*>Still billing canceled</,
      "Still billing canceled sub-pill must be pressed"
    )
    assert.equal(
      html.includes('data-testid="drift-type-filters"'),
      false,
      "separate drift-type-filters bar must not appear while group=orphaned is active"
    )
  })
})
