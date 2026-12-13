// Iteration-5 (#1744 & #1745 items 3-4) regressions for Incidents, Provider Outbox,
// Notification Bell, Connections, Import Detail, FreshnessNote, Settings, and Shell.
import assert from "node:assert/strict"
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

const fullAccess = {
  scope_id: "m_1",
  admin: "update",
  catalog: "update",
  merchant_config: "update",
  pending_actions: "update",
  deployment_incidents: "update",
  metrics: true,
}

const stubAuth = {
  authFetch: async () =>
    new Response(JSON.stringify({}), {
      status: 200,
      headers: { "Content-Type": "application/json" },
    }),
}

let ssr
let AdminContext
let createAdminServices
let AdminUIContext
let AdminRouter
let RouteParams
let ConfirmProvider
let TooltipProvider
let billingNav
let AdminShell

function renderWithServices(
  element,
  {
    pathname = "/admin/billing/ops/incidents",
    search = "",
    access = fullAccess,
    params = {},
    merchant = {
      id: "m_1",
      slug: "acme",
      display_name: "Acme",
      environment: "live",
    },
    seed,
  } = {}
) {
  const services = createAdminServices({
    namespace: "ops1744-test",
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
        { value: { namespace: "ops1744-test" } },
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
              React.createElement(
                ConfirmProvider,
                null,
                React.createElement(TooltipProvider, null, content)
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
  ;({ AdminRouter, RouteParams } = await ssr.ssrLoadModule("/src/admin/router.tsx"))
  ;({ ConfirmProvider } = await ssr.ssrLoadModule(
    "/src/admin/components/confirm.tsx"
  ))
  ;({ TooltipProvider } = await ssr.ssrLoadModule(
    "/src/admin/components/ui/tooltip.tsx"
  ))
  ;({ billingNav } = await ssr.ssrLoadModule("/src/admin/navigation.tsx"))
  ;({ AdminShell } = await ssr.ssrLoadModule("/src/admin/shell/admin-shell.tsx"))
})

after(async () => {
  await ssr?.close()
})

describe("Iteration-5 Ops, Incidents, Outbox, Bell, Connections, Imports, Settings (#1744 / #1745)", () => {
  it("simplifies Incidents toolbar, formats large counts, and never bleeds OPEN counts onto Resolved or Deployment", async () => {
    const { IncidentsPage } = await ssr.ssrLoadModule(
      "/src/admin/pages/incidents/index.tsx"
    )
    const { INCIDENT_TRIAGE_QUERY } = await ssr.ssrLoadModule(
      "/src/admin/pages/incidents/model.ts"
    )
    const seed = (qc, services) => {
      qc.setQueryData(services.adminQueries.incidentGauges().queryKey, {
        total_open: 1456,
        orphaned_members: 120,
        freeloaders: 34,
        duplicate_coverage: 18,
      })
      qc.setQueryData(
        services.adminQueries.widgetMetrics(INCIDENT_TRIAGE_QUERY).queryKey,
        {
          columns: [
            { name: "incident_type", kind: "dimension" },
            { name: "needs_person", kind: "dimension" },
            { name: "severity", kind: "dimension" },
            { name: "open_incidents", kind: "measure" },
          ],
          rows: [
            ["drift.duplicate_billing", "true", "critical", 1075],
            ["access.missing", "true", "critical", 312],
            ["orphan.unplaced", "false", "low", 69],
          ],
        }
      )
      qc.setQueryData(
        services.adminQueries.incidents({ status: "open" }, { limit: 25, cursor: "" }).queryKey,
        { data: [], next_cursor: null }
      )
      qc.setQueryData(
        services.adminQueries.incidents({ status: "resolved" }, { limit: 25, cursor: "" }).queryKey,
        { data: [], next_cursor: null }
      )
      qc.setQueryData(
        services.adminQueries.incidents(
          { scope: "deployment", status: "open" },
          { limit: 25, cursor: "" }
        ).queryKey,
        { data: [], next_cursor: null }
      )
    }

    const openHtml = renderWithServices(React.createElement(IncidentsPage), {
      pathname: "/admin/billing/ops/incidents",
      search: "",
      seed,
    })
    assert.ok(openHtml.includes("1,456"), "OPEN INCIDENTS gauge must format with commas")
    assert.equal(openHtml.includes("Focus actionable"), false, "redundant Focus actionable button must be removed")
    assert.equal((openHtml.match(/data-testid="filter-drift"/g) ?? []).length, 1, "Drift filter must appear once, not twice")
    assert.ok(openHtml.includes('data-testid="incidents-scope-divider"'), "divider must separate scope and status")
    assert.ok(openHtml.includes('placeholder="Filter by issue type..."'))
    assert.equal(openHtml.includes("Any type, or a prefix like drift.*"), false)
    assert.ok(openHtml.includes("1,387"), "Open tab shows needs_person count on Needs a person toggle")

    const resolvedHtml = renderWithServices(React.createElement(IncidentsPage), {
      pathname: "/admin/billing/ops/incidents",
      search: "?status=resolved",
      seed,
    })
    const resolvedNeedsPersonBtn =
      resolvedHtml.match(/data-testid="filter-needs-person"[\s\S]*?<\/button>/)?.[0] ?? ""
    const resolvedDriftBtn =
      resolvedHtml.match(/data-testid="filter-drift"[\s\S]*?<\/button>/)?.[0] ?? ""
    assert.ok(resolvedNeedsPersonBtn.length > 0)
    assert.equal(resolvedNeedsPersonBtn.includes("1,387"), false, "Resolved tab Needs a person button must not bleed OPEN count")
    assert.equal(resolvedDriftBtn.includes("1,075"), false, "Resolved tab Drift button must not bleed OPEN count")

    const deploymentHtml = renderWithServices(React.createElement(IncidentsPage), {
      pathname: "/admin/billing/ops/incidents",
      search: "?scope=deployment",
      seed,
    })
    assert.equal(deploymentHtml.includes("1,387"), false, "Deployment tab must not bleed merchant OPEN count")
  })

  it("fixes provider.unapplied multi-record summary, access.missing subtitle, pull.reversal.unlinked, pull.charge.after_cancel, and hold.controls copy", async () => {
    const summaryMod = await ssr.ssrLoadModule("/src/admin/pages/incidents/summary.ts")
    const { IncidentDetailPage } = await ssr.ssrLoadModule(
      "/src/admin/pages/incidents/detail.tsx"
    )

    // 1. Multi-record provider.unapplied must never blame a single customer in the header summary card.
    const unappliedIncident = {
      id: "inc_unapplied_1",
      deployment: false,
      type: "provider.unapplied",
      label: "Provider facts OpenRails could not apply",
      severity: "medium",
      status: "open",
      needs_person: true,
      subject: "unplaced",
      fix: "The merchant's operator: apply each at the provider or in OpenRails by hand, then resolve it, or dismiss it with why.",
      action: "NMI holds this charge on the customer's vault.",
      evidence: {
        transaction_id: "10843033183",
        customer_id: "cus_single_victim",
      },
      actions: [],
      open_items: 10000,
      items_dropped: 14202,
      opened_at: "2026-12-01T00:00:00Z",
      last_seen_at: "2026-12-10T00:00:00Z",
    }
    const facts = summaryMod.extractIncidentFacts(unappliedIncident)
    assert.equal(summaryMod.hasTicketSummary(unappliedIncident, facts), false)
    const unappliedHtml = renderWithServices(React.createElement(IncidentDetailPage), {
      pathname: "/admin/billing/ops/incidents/inc_unapplied_1",
      params: { id: "inc_unapplied_1" },
      seed: (qc, services) => {
        qc.setQueryData(services.adminQueries.incident("inc_unapplied_1").queryKey, unappliedIncident)
        qc.setQueryData(
          services.adminQueries.incidentItems("inc_unapplied_1", { limit: 25, cursor: "" }, false).queryKey,
          {
            data: [
              {
                key: "transaction:10843033183",
                first_seen_at: "2026-12-01T00:00:00Z",
                last_seen_at: "2026-12-10T00:00:00Z",
                actions: [],
                failed_operation_ids: [],
                body: {
                  transaction_id: "10843033183",
                  customer_id: "cus_019a1234-5678-7000-8000-000000000001",
                  amount: "23000000",
                  currency: "USD",
                  charged_at: "2026-12-05T12:00:00Z",
                  vault: "vlt_999",
                },
              },
            ],
            next_cursor: "next_2",
          }
        )
      },
    })
    assert.equal(unappliedHtml.includes('data-testid="incident-summary"'), false)
    assert.ok(unappliedHtml.includes("10,000"), "Open records must be formatted with commas")
    assert.ok(unappliedHtml.includes("14,202"), "Not kept past its cap must be formatted with commas")
    assert.ok(unappliedHtml.includes('data-testid="unapplied-item-summary"'))
    assert.ok(unappliedHtml.includes("23.00") && unappliedHtml.includes("USD"))
    assert.ok(unappliedHtml.includes("vlt_999"))

    // 1b. Multi-item incident where all loaded items belong to one customer shows summary-customer-link.
    const dupIncident = {
      id: "inc_dup_1",
      deployment: false,
      type: "billing.duplicate",
      label: "Duplicate billing",
      severity: "high",
      status: "open",
      needs_person: true,
      subject: "subscription",
      fix: "Review duplicate subscriptions.",
      action: null,
      evidence: null,
      actions: [],
      open_items: 2,
      items_dropped: 0,
      opened_at: "2026-12-01T00:00:00Z",
      last_seen_at: "2026-12-10T00:00:00Z",
    }
    const dupHtml = renderWithServices(React.createElement(IncidentDetailPage), {
      pathname: "/admin/billing/ops/incidents/inc_dup_1",
      params: { id: "inc_dup_1" },
      seed: (qc, services) => {
        qc.setQueryData(services.adminQueries.incident("inc_dup_1").queryKey, dupIncident)
        qc.setQueryData(
          services.adminQueries.incidentItems("inc_dup_1", { limit: 25, cursor: "" }, false).queryKey,
          {
            data: [
              {
                key: "sub_dup_1",
                first_seen_at: "2026-12-01T00:00:00Z",
                last_seen_at: "2026-12-10T00:00:00Z",
                actions: [],
                failed_operation_ids: [],
                body: { customer_id: "cus_same_1" },
              },
              {
                key: "sub_dup_2",
                first_seen_at: "2026-12-01T00:00:00Z",
                last_seen_at: "2026-12-10T00:00:00Z",
                actions: [],
                failed_operation_ids: [],
                body: { customer_id: "cus_same_1" },
              },
            ],
            next_cursor: null,
          }
        )
      },
    })
    assert.ok(dupHtml.includes('data-testid="summary-customer-link"'))
    assert.ok(dupHtml.includes("/customers/cus_same_1"))

    assert.equal(
      summaryMod.sharedItemsCustomerId(
        [{ body: { customer_id: "cus_a" } }, { body: { customer_id: "cus_b" } }],
        { openItems: 2 }
      ),
      undefined
    )

    // 2. access.missing list subtitle must not fall back to raw access.missing · active_subscription:<uuid>.
    const accessSub = summaryMod.incidentListSubtitle({
      type: "access.missing",
      subject: "active_subscription:019a1234-5678-7000-8000-000000000002",
      evidence: {
        product_key: "pro_monthly",
        rail: "ccbill",
        subscription_id: "sub_019a1234-5678-7000-8000-000000000002",
      },
    })
    assert.equal(accessSub.includes("active_subscription:"), false)
    assert.ok(accessSub.includes("pro_monthly"))
    assert.ok(accessSub.includes("CCBill"))

    // 3. formatAfterCancelGap formats thousands of days with commas.
    assert.equal(
      summaryMod.formatAfterCancelGap("2026-12-10T00:00:00Z", "2021-01-10T00:00:00Z"),
      "2,160 days"
    )

    // 4. pull.reversal.unlinked formats amount positively, links sub_<uuid>, and replaces stale guidance.
    const reversalIncident = {
      id: "inc_rev_1",
      deployment: false,
      type: "pull.reversal.unlinked",
      label: "Reversal of an unknown sale",
      severity: "high",
      status: "open",
      needs_person: true,
      subject: "nmi:10843033183",
      fix: "The merchant's operator: find the sale it reverses at the provider, then dismiss it saying why.",
      action:
        "a refund of -23.00 USD (transaction 10843033183) was reported for subscription sub_019a1234-5678-7000-8000-000000000003 without its original sale; record it against the sale it reverses",
      evidence: {},
      actions: [],
      open_items: 0,
      items_dropped: 0,
      opened_at: "2026-12-01T00:00:00Z",
      last_seen_at: "2026-12-10T00:00:00Z",
    }
    const reversalHtml = renderWithServices(React.createElement(IncidentDetailPage), {
      pathname: "/admin/billing/ops/incidents/inc_rev_1",
      params: { id: "inc_rev_1" },
      seed: (qc, services) => {
        qc.setQueryData(services.adminQueries.incident("inc_rev_1").queryKey, reversalIncident)
        qc.setQueryData(
          services.adminQueries.incidentItems("inc_rev_1", { limit: 25, cursor: "" }, false).queryKey,
          { data: [], next_cursor: null }
        )
      },
    })
    assert.ok(reversalHtml.includes("$23.00 USD"))
    assert.equal(reversalHtml.includes("-23.00 USD"), false)
    assert.equal(reversalHtml.includes("record it against the sale it reverses"), false)
    assert.ok(reversalHtml.includes("/admin/billing/subscriptions/sub_019a1234-5678-7000-8000-000000000003"))

    // 5. pull.charge.after_cancel suppresses duplicate action paragraph when summary card is shown.
    const afterCancelIncident = {
      id: "inc_ac_1",
      deployment: false,
      type: "pull.charge.after_cancel",
      label: "Provider charged after cancellation",
      severity: "critical",
      status: "open",
      needs_person: true,
      subject: "payment:pay_1",
      fix: "The merchant's operator: refund the charge (refund_charge), or dismiss it saying why.",
      action: "Provider charged $23.00 USD on Dec 10, 2026 after cancellation (user) on Jan 10, 2021. Refund this charge, or dismiss if already handled.",
      evidence: {
        customer_id: "cus_1",
        amount: "23000000",
        currency: "USD",
        charged_at: "2026-12-10T00:00:00Z",
        canceled_at: "2021-01-10T00:00:00Z",
        end_reason: "user",
        schedule_active: false,
      },
      actions: ["refund_charge"],
      open_items: 1,
      items_dropped: 0,
      opened_at: "2026-12-10T00:00:00Z",
      last_seen_at: "2026-12-10T00:00:00Z",
    }
    const afterCancelHtml = renderWithServices(React.createElement(IncidentDetailPage), {
      pathname: "/admin/billing/ops/incidents/inc_ac_1",
      params: { id: "inc_ac_1" },
      seed: (qc, services) => {
        qc.setQueryData(services.adminQueries.incident("inc_ac_1").queryKey, afterCancelIncident)
        qc.setQueryData(
          services.adminQueries.incidentItems("inc_ac_1", { limit: 25, cursor: "" }, false).queryKey,
          { data: [], next_cursor: null }
        )
      },
    })
    assert.ok(afterCancelHtml.includes("(canceled by customer)"))
    assert.equal(afterCancelHtml.includes('data-testid="incident-action-note"'), false)
    assert.ok(
      summaryMod.humanizeIncidentText("after cancellation (user)").includes("(canceled by customer)")
    )

    // 6. hold.controls humanizes by_type, manual_rebill, and provider_cancel in evidence.
    const holdIncident = {
      id: "inc_hold_1",
      deployment: false,
      type: "hold.controls",
      label: "Work waits for the merchant's controls",
      severity: "high",
      status: "open",
      needs_person: true,
      subject: "readonly",
      fix: "The merchant's operator: raise the control.",
      action: "openrails merchant writes limited",
      evidence: {
        operations: 116,
        by_type: { manual_rebill: 100, provider_cancel: 16 },
        reads: 0,
      },
      actions: ["release_held", "discard_held"],
      open_items: 0,
      items_dropped: 0,
      opened_at: "2026-12-10T00:00:00Z",
      last_seen_at: "2026-12-10T00:00:00Z",
    }
    const holdHtml = renderWithServices(React.createElement(IncidentDetailPage), {
      pathname: "/admin/billing/ops/incidents/inc_hold_1",
      params: { id: "inc_hold_1" },
      seed: (qc, services) => {
        qc.setQueryData(services.adminQueries.incident("inc_hold_1").queryKey, holdIncident)
        qc.setQueryData(
          services.adminQueries.incidentItems("inc_hold_1", { limit: 25, cursor: "" }, false).queryKey,
          { data: [], next_cursor: null }
        )
      },
    })
    assert.ok(holdHtml.includes("By operation type"))
    assert.ok(holdHtml.includes("Manual rebill"))
    assert.ok(holdHtml.includes("Cancel at provider"))
    assert.equal(holdHtml.includes(">by_type<"), false)
    assert.equal(holdHtml.includes(">manual_rebill<"), false)
  })

  it("humanizes Outbox reasons, links Controls now to provider-access, paginates via server cursor, and warns on in-flight/uncertain actions", async () => {
    const outbox = await ssr.ssrLoadModule("/src/admin/pages/ops/pending-actions.tsx")
    const wire = await ssr.ssrLoadModule("/src/wire.ts")
    assert.equal(wire.MAX_BATCH_ITEMS, 100)
    assert.equal(
      outbox.humanizeOutboxReason("resumed recurring recovery, budget day 2026-12-11"),
      "Resumed dunning retry (2026-12-11)"
    )
    assert.equal(
      outbox.humanizeOutboxReason("terminal lifecycle outcome; the provider schedule must stop billing"),
      "Subscription ended — stop recurring billing at provider"
    )
    const pendingOnlyBanner = outbox.outboxStatusBanner([{ status: "pending" }])
    assert.equal(pendingOnlyBanner.warning, null)
    assert.equal(
      pendingOnlyBanner.summary.includes("Nothing here has been sent to a provider."),
      false
    )
    const riskyBanner = outbox.outboxStatusBanner([
      { status: "pending" },
      { status: "in_flight" },
      { status: "unknown_needs_verify" },
    ])
    assert.ok(riskyBanner.warning)
    assert.match(riskyBanner.warning, /1 action is currently in flight/)
    assert.match(riskyBanner.warning, /1 action has an uncertain outcome/)

    const pageItems = Array.from({ length: 25 }, (_, i) => ({
      id: `act_${String(i).padStart(4, "0")}`,
      source: "action",
      category: "charge",
      kind: "manual_rebill",
      status: i === 0 ? "unknown_needs_verify" : "pending",
      approved: false,
      can_approve: i !== 0,
      can_discard: i !== 0,
      requires_destructive_confirm: false,
      blockers: ["writes_readonly"],
      at: "2026-12-11T00:00:00Z",
      customer_id: `cus_${i}`,
      subscription_id: `sub_${i}`,
      amount: "23.00",
      currency: "USD",
      psp_id: null,
      rail: "nmi",
      reason: "resumed recurring recovery, budget day 2026-12-11",
    }))
    const html = renderWithServices(React.createElement(outbox.PendingActionsPage), {
      pathname: "/admin/billing/ops/pending-actions",
      seed: (qc, services) => {
        qc.setQueryData(services.adminQueries.psps().queryKey, { data: [], next_cursor: null })
        qc.setQueryData(services.adminQueries.pendingActions().queryKey, {
          at: "2026-12-11T00:00:00Z",
          controls: { writes: "readonly", destructive_armed: false, book_armed: true },
          totals: [{ category: "charge", count: 30, currency: "USD", amount: "690.00" }],
          items: pageItems,
          has_more: true,
          next_cursor: "cur_page_2",
        })
      },
    })
    assert.ok(html.includes("/admin/billing/settings/psps#provider-access"))
    assert.ok(html.includes('data-testid="outbox-pagination"'))
    assert.ok(html.includes("Showing 1–25 of 30"))
    assert.ok(html.includes('data-testid="outbox-in-flight-warning"'))
    assert.equal(html.includes("Nothing here has been sent to a provider."), false)
    assert.ok(html.includes(">Resumed dunning retry (2026-12-11)<"))
    assert.equal(html.includes(">resumed recurring recovery, budget day"), false)
  })

  it("diversifies Notification Bell by type, strips UUIDs, and uses triage total count", async () => {
    const bellMod = await ssr.ssrLoadModule(
      "/src/admin/components/notification-bell.tsx"
    )
    const incidents = [
      ...Array.from({ length: 12 }, (_, i) => ({
        id: `inc_acc_${i}`,
        type: "access.missing",
        label: "Paid without access",
        severity: "critical",
        status: "open",
        needs_person: true,
        subject: `active_subscription:019a1234-5678-7000-8000-0000000000${String(i).padStart(2, "0")}`,
        fix: "The merchant's operator: grant the access paid for (grant_access).",
        action:
          "Active ccbill subscription sub_019a1234-5678-7000-8000-000000000001 has zero access: approve grant_access to restore access now.",
        evidence: { product_key: "pro", rail: "ccbill" },
        open_items: 1,
        items_dropped: 0,
        opened_at: "2026-12-11T00:00:00Z",
        last_seen_at: "2026-12-11T00:00:00Z",
      })),
      {
        id: "inc_hold_1",
        type: "hold.controls",
        label: "Work waits for the merchant's controls",
        severity: "high",
        status: "open",
        needs_person: true,
        subject: "readonly",
        fix: "Raise writes.",
        action: null,
        evidence: { operations: 116 },
        open_items: 0,
        items_dropped: 0,
        opened_at: "2026-12-11T00:00:00Z",
        last_seen_at: "2026-12-11T00:00:00Z",
      },
    ]
    const entries = bellMod.buildBellEntries(incidents, 10)
    assert.equal(entries.length, 2, "12 identical access.missing rows must group into 1 entry alongside hold.controls")
    assert.equal(entries[0].kind, "group")
    assert.equal(entries[0].count, 12)
    assert.equal(entries[0].subtitle.includes("019a1234"), false)
    assert.equal(entries[0].subtitle.includes("grant_access"), false)
    assert.equal(entries[1].kind, "single")
    assert.equal(entries[1].href, "/ops/incidents/inc_hold_1")
  })

  it("removes duplicate Card vaults from Connections, cleans Solana/CCBill/Mobius copy, trims Import Detail zeros, and links FreshnessNote to Connections", async () => {
    const { ConnectionsPage } = await ssr.ssrLoadModule("/src/admin/pages/ops/connections.tsx")
    const { catchUpText } = await ssr.ssrLoadModule("/src/admin/pages/ops/connections-model.ts")
    const { ImportDetailPage } = await ssr.ssrLoadModule("/src/admin/pages/imports/detail.tsx")
    const { FreshnessNote } = await ssr.ssrLoadModule("/src/admin/pages/dashboard/freshness-note.tsx")

    assert.equal(
      catchUpText(
        {
          readable: true,
          catch_up: { read: 2954, total: 2954, queued: 0, next_at: null, finishes_at: null },
          daily_read: { through: null, transactions: null, next_at: null },
        },
        Date.now()
      ),
      "Caught up (2,954 of 2,954 subscriptions read)"
    )

    const connHtml = renderWithServices(React.createElement(ConnectionsPage), {
      pathname: "/admin/billing/ops/connections",
      seed: (qc, services) => {
        qc.setQueryData(services.adminQueries.psps().queryKey, { data: [], next_cursor: null })
        qc.setQueryData(services.adminQueries.connections().queryKey, {
          data: [
            {
              psp: {
                id: "psp_sol",
                key: "solana",
                rail: "solana",
                environment: "live",
                status: "active",
                archived: false,
                treasury: "7xKX...abc",
                credentials: {},
                freshness: { current: true, cause: "", severity: "info", last_read_at: null, known_through: null, failing_since: null, awaiting: [] },
              },
              webhooks: { last_received_at: null, errors: 0, errors_since: "" },
              reads: { queued: 0 },
              active_subscriptions: 0,
            },
            {
              psp: {
                id: "psp_mobius",
                key: "mobius",
                rail: "nmi",
                environment: "live",
                status: "active",
                archived: false,
                gateway_id: "gw_1",
                credentials: {
                  security_key: { configured: true, required: true },
                  webhook_signing_secret: { configured: false, required: false },
                },
                freshness: { current: true, cause: "", severity: "info", last_read_at: null, known_through: null, failing_since: null, awaiting: [] },
              },
              webhooks: { last_received_at: null, errors: 0, errors_since: "" },
              reads: { queued: 0 },
              active_subscriptions: 2954,
            },
            {
              psp: {
                id: "psp_ccbill",
                key: "ccbill",
                rail: "ccbill",
                environment: "live",
                status: "active",
                archived: false,
                client_accnum: "953706",
                credentials: {},
                freshness: { current: false, cause: "catching_up", severity: "info", last_read_at: null, known_through: null, failing_since: null, awaiting: [] },
              },
              webhooks: { last_received_at: "2026-12-11T00:00:00Z", errors: 0, errors_since: "" },
              reads: { queued: 23 },
              active_subscriptions: 391,
            },
          ],
          next_cursor: null,
        })
        qc.setQueryData(services.importQueries.providerReads().queryKey, {
          data: [
            {
              psp: { id: "psp_sol", key: "solana", rail: "solana" },
              readable: false,
              catch_up: { read: 0, total: 0, queued: 0, next_at: null, finishes_at: null },
              daily_read: { through: null, transactions: null, next_at: null },
            },
            {
              psp: { id: "psp_ccbill", key: "ccbill", rail: "ccbill" },
              readable: true,
              catch_up: { read: 368, total: 391, queued: 23, next_at: null, finishes_at: null },
              daily_read: { through: null, transactions: null, next_at: null },
            },
          ],
          next_cursor: null,
        })
        qc.setQueryData(services.importQueries.list({}, 25, undefined).queryKey, {
          data: [],
          next_cursor: null,
        })
      },
    })
    assert.equal(connHtml.includes("Card vaults (stored cards)"), false, "duplicate Card vaults table must be removed from Connections")
    assert.ok(connHtml.includes("Not used (on-chain)"))
    assert.ok(connHtml.includes("OpenRails does not poll Solana accounts yet."))
    assert.equal((connHtml.match(/368 of 391/g) ?? []).length, 1, "ccbill 368 of 391 must appear once")
    assert.equal((connHtml.match(/stalled/g) ?? []).length, 1, "ccbill stalled must appear once")
    assert.ok(connHtml.includes(">Off<"))

    // Import detail hides all-zero rows & columns, uses Title Case, and badges status=landed once cleanly.
    const imp = {
      id: "imp_landed_1",
      psp: "psp_ccbill",
      source: "provider",
      status: "landed",
      created_at: "2026-12-10T00:00:00Z",
      applied_at: null,
      pulled_at: "2026-12-10T00:01:00Z",
      rules: [],
      counts: [
        { kind: "subscription", status: "read", records: 368 },
        { kind: "subscription", status: "awaiting_read", records: 23 },
      ],
    }
    const detailHtml = renderWithServices(React.createElement(ImportDetailPage), {
      pathname: "/admin/billing/ops/connections/imports/imp_landed_1",
      params: { id: "imp_landed_1" },
      seed: (qc, services) => {
        qc.setQueryData(services.adminQueries.psps().queryKey, { data: [], next_cursor: null })
        qc.setQueryData(services.importQueries.detail("imp_landed_1").queryKey, imp)
      },
    })
    assert.ok(detailHtml.includes("Catching up"))
    assert.equal(detailHtml.includes(">Applied<"), false)
    assert.equal(detailHtml.includes('data-kind="customer"'), false, "all-zero customer row must be hidden")
    assert.equal(detailHtml.includes('data-kind="transaction"'), false, "all-zero transaction row must be hidden")
    assert.equal(detailHtml.includes('data-state="unmatched"'), false, "all-zero unmatched column must be hidden")
    assert.ok(detailHtml.includes(">Subscription<"), "row header must be Title Case")
    assert.ok(detailHtml.includes(">Awaiting read<"), "column header must be Title Case")

    // FreshnessNote stays mounted cleanly (trigger renders).
    const freshHtml = renderWithServices(
      React.createElement(FreshnessNote, {
        freshness: [
          {
            psp_id: "psp_ccbill",
            key: "ccbill",
            rail: "ccbill",
            has_data: true,
            current: false,
            cause: "catching_up",
            severity: "info",
            known_through: "2026-12-09T00:00:00Z",
            failing_since: null,
            awaiting: [],
          },
        ],
      })
    )
    assert.ok(freshHtml.includes("Out of date: ccbill"))
  })

  it("flattens Settings nav, renames Payments/Invoices children, and renders Team & Account breadcrumbs", () => {
    const nav = billingNav(fullAccess, "/admin/billing")
    const payments = nav.items.find((i) => i.title === "Payments")
    const invoices = nav.items.find((i) => i.title === "Invoices")
    assert.equal(payments?.items?.[0]?.title, "All payments")
    assert.equal(invoices?.items?.[0]?.title, "All invoices")
    assert.deepEqual(
      nav.settingsItems.map((i) => i.title),
      ["General", "Payment providers", "Tax"]
    )

    const sections = [
      {
        label: "Team",
        items: [
          { title: "People", href: "/admin/access/members" },
          { title: "API keys", href: "/admin/access/keys" },
        ],
      },
      { label: "Settings", items: nav.settingsItems },
    ]
    const teamCrumbHtml = renderToStaticMarkup(
      React.createElement(
        AdminShell,
        {
          navigation: { pathname: "/admin/access/keys", search: "", navigate: () => {} },
          sections,
        },
        React.createElement("div", null, "Body")
      )
    )
    const teamNav = teamCrumbHtml.match(/<nav aria-label="breadcrumb"[\s\S]*?<\/nav>/)?.[0] ?? ""
    assert.ok(teamNav.includes("Team") && teamNav.includes("API keys"))

    const accountCrumbHtml = renderToStaticMarkup(
      React.createElement(
        AdminShell,
        {
          navigation: { pathname: "/admin/account", search: "", navigate: () => {} },
          sections,
          account: {
            name: "Admin",
            settingsHref: "/admin/account",
            onSignOut: () => {},
          },
        },
        React.createElement("div", null, "Body")
      )
    )
    const accountNav = accountCrumbHtml.match(/<nav aria-label="breadcrumb"[\s\S]*?<\/nav>/)?.[0] ?? ""
    assert.ok(accountNav.includes("Account"))
  })
})
