import assert from "node:assert/strict"
import path from "node:path"
import { after, before, describe, it } from "node:test"
import React from "react"
import { renderToStaticMarkup } from "react-dom/server"
import { QueryClient, QueryClientProvider } from "@tanstack/react-query"
import { createServer } from "vite"

const root = path.resolve(import.meta.dirname, "../../../..")

const stubAuth = {
  authFetch: async () =>
    new Response(JSON.stringify({}), {
      status: 200,
      headers: { "Content-Type": "application/json" },
    }),
}

let ssr
let dunningPage
let views
let subStatus
let invoicesIndex
let invoicesDetail
let paymentsIndex
let healthPage
let healthModel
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
  dunningPage = await ssr.ssrLoadModule(
    "/src/admin/pages/subscriptions/dunning-page.tsx"
  )
  views = await ssr.ssrLoadModule("/src/admin/pages/subscriptions/views.ts")
  subStatus = await ssr.ssrLoadModule(
    "/src/admin/pages/subscriptions/status.tsx"
  )
  invoicesIndex = await ssr.ssrLoadModule("/src/admin/pages/invoices/index.tsx")
  invoicesDetail = await ssr.ssrLoadModule(
    "/src/admin/pages/invoices/detail.tsx"
  )
  paymentsIndex = await ssr.ssrLoadModule("/src/admin/pages/payments/index.tsx")
  healthPage = await ssr.ssrLoadModule("/src/admin/pages/payments/health.tsx")
  healthModel = await ssr.ssrLoadModule(
    "/src/admin/pages/payments/health-model.ts"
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

function renderAdmin(element, { pathname, seed }) {
  const merchant = { id: "m_1", slug: "acme", display_name: "Acme" }
  const services = createAdminServices({
    namespace: "iter5-test",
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
        { value: { namespace: "iter5-test" } },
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
                navigation: { pathname, search: "", navigate: () => {} },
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

describe("Iteration-5 #1743 & #1745 item 2", () => {
  it("counts total billing attempts consistently in dunningAttempt (Attempt 1 of 6)", () => {
    const base = {
      paused: true,
      pause_reason: "provider_writes_disabled",
      invoice_id: "in_1",
      attempts: 0,
      retries_left: 5,
      next_retry_at: "2026-12-12T00:00:00Z",
      final_retry_at: null,
      waiting_for_new_card: false,
      last_failure_reason: "insufficient_funds",
      amount: "20",
      currency: "USD",
      resumed: true,
    }
    assert.equal(dunningPage.dunningAttempt(base), "Attempt 1 of 6")
    assert.equal(
      dunningPage.dunningAttempt({ ...base, attempts: 1, retries_left: 4 }),
      "Attempt 2 of 6"
    )
    assert.equal(
      dunningPage.dunningAttempt({
        ...base,
        resumed: false,
        attempts: 1,
        retries_left: 5,
      }),
      "Attempt 1 of 6"
    )
    assert.equal(
      dunningPage.dunningAttempt({
        ...base,
        resumed: false,
        attempts: 0,
        retries_left: 5,
      }),
      "Attempt 1 of 6"
    )
    assert.equal(
      dunningPage.dunningAttempt({
        ...base,
        attempts: 0,
        retries_left: 0,
      }),
      "Skipped near next billing"
    )
  })

  it("filters upcoming renewals and awaiting-payment-method subscriptions accurately", () => {
    const now = new Date("2026-12-12T12:00:00Z")
    assert.equal(
      views.isUpcomingRenewal(
        { current_period_ends_at: "2026-12-11T23:59:59Z" },
        now
      ),
      false
    )
    assert.equal(
      views.isUpcomingRenewal(
        { current_period_ends_at: "2026-12-12T00:00:00Z" },
        now
      ),
      true
    )
    assert.equal(
      views.isUpcomingRenewal(
        { current_period_ends_at: "2026-12-18T12:00:00Z" },
        now
      ),
      true
    )
    assert.deepEqual(views.viewFilters("awaiting_method"), {
      status: "past_due",
      dunning: "true",
    })
    assert.equal(
      views.isAwaitingPaymentMethod({
        status: "past_due",
        sub_status: "resumed_backlog",
        dunning: { waiting_for_new_card: true },
      }),
      true
    )
    assert.equal(
      views.isAwaitingPaymentMethod({
        status: "past_due",
        sub_status: "resumed_backlog",
        dunning: { waiting_for_new_card: false },
      }),
      false
    )
  })

  it("defends against future ended_at on subscription status labels", () => {
    const now = new Date("2026-12-12T12:00:00Z")
    const futureEnded = {
      status: "ended",
      sub_status: "user_cancel",
      cancel_at_period_end: false,
      cancel_type: "user",
      current_period_ends_at: null,
      ended_at: "2026-12-28T00:00:00Z",
    }
    assert.equal(subStatus.isFutureEnded(futureEnded, now), true)
    assert.match(subStatus.statusLabel(futureEnded, now), /^Ends on /)
    assert.equal(
      subStatus.isFutureEnded(
        { ...futureEnded, ended_at: "2026-12-01T00:00:00Z" },
        now
      ),
      false
    )
    // Immediate cancel under server-vs-browser clock skew (ended_at === canceled_at > browser now)
    // is already ended, never "Ends on ...".
    const immediateWithClockSkew = {
      ...futureEnded,
      sub_status: "merchant_cancel",
      cancel_type: "merchant",
      canceled_at: "2026-12-12T13:00:00Z",
      ended_at: "2026-12-12T13:00:00Z",
    }
    assert.equal(subStatus.isFutureEnded(immediateWithClockSkew, now), false)
    assert.equal(
      subStatus.statusLabel(immediateWithClockSkew, now),
      "Ended · Merchant canceled"
    )
  })

  it("aligns invoice origin filter, source labels, line sources, and payment descriptions", () => {
    const importedInv = {
      origin: "checkout",
      source: { kind: "import_payment", key: "nmi:1" },
      collection_owner: "provider",
    }
    const purchaseInv = {
      origin: "checkout",
      source: null,
      collection_owner: "engine",
    }
    assert.equal(invoicesIndex.matchesOriginFilter(importedInv, "imported"), true)
    assert.equal(
      invoicesIndex.matchesOriginFilter(importedInv, "checkout"),
      false
    )
    assert.equal(invoicesIndex.matchesOriginFilter(purchaseInv, "checkout"), true)
    assert.equal(
      invoicesDetail.invoiceSourceLabel("provider_pre_schedule"),
      "Imported history"
    )
    assert.equal(
      invoicesDetail.invoiceSourceLabel("provider_cycle"),
      "Provider renewal"
    )
    assert.equal(invoicesDetail.invoiceLineSourceLabel("import_payment"), null)
    assert.equal(
      invoicesDetail.invoiceLineSourceLabel("provider_cycle"),
      "Provider renewal"
    )

    // Payments descriptions never show "Historical payment" or duplicate "Renewal" next to Kind.
    assert.equal(
      paymentsIndex.formatPaymentDescription("Historical payment", "rebill", {
        hasKindColumn: true,
      }),
      "—"
    )
    assert.equal(
      paymentsIndex.formatPaymentDescription("Renewal", "rebill", {
        hasKindColumn: true,
      }),
      "—"
    )
    assert.equal(
      paymentsIndex.formatPaymentDescription("VIP Monthly", "rebill", {
        hasKindColumn: true,
      }),
      "VIP Monthly"
    )
    assert.equal(
      paymentsIndex.formatPaymentDescription("Historical payment", "charge", {
        hasKindColumn: false,
      }),
      "Charge"
    )
  })

  it("collapses read-only dunning recovery charts and omits empty bottom Missed rebills panel on PaymentHealthPage", () => {
    const scope = { owner: "", last: "30d" }
    const html = renderAdmin(React.createElement(healthPage.PaymentHealthPage), {
      pathname: "/admin/billing/payments/health",
      seed: (qc, services) => {
        qc.setQueryData(services.adminQueries.merchantControls().queryKey, {
          writes: "readonly",
        })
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
          ],
        })
        qc.setQueryData(
          services.adminQueries.widgetMetrics(healthModel.missedQuery(scope))
            .queryKey,
          {
            range: { from: "2026-11-12T00:00:00Z", to: "2026-12-12T00:00:00Z" },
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
            ],
            columns: [
              { name: "miss_reason", kind: "dimension" },
              { name: "psp", kind: "dimension" },
              { name: "rebills", kind: "measure", unit: "count" },
            ],
            rows: [],
          }
        )
      },
    })

    assert.ok(
      html.includes('data-panel="dunning-recovery-paused"'),
      "read-only mode renders compact dunning-recovery-paused notice"
    )
    assert.ok(
      html.includes(
        "Dunning recovery charts will populate once provider writes are enabled and automatic retries run."
      )
    )
    assert.ok(html.includes("/subscriptions/dunning"))
    assert.equal(
      html.includes('data-panel="dunning-recovery-by-channel"'),
      false,
      "empty read-only recovery channel panel is collapsed"
    )
    assert.equal(
      html.includes("No missed rebills in this range."),
      false,
      "duplicate empty bottom Missed rebills panel is omitted"
    )
  })
})
