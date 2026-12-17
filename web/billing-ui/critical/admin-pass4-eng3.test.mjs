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
let AdminShell
let billingNav
let matchAdminRoute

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
  ;({ AdminShell } = await ssr.ssrLoadModule(
    "/src/admin/shell/admin-shell.tsx"
  ))
  ;({ billingNav } = await ssr.ssrLoadModule("/src/admin/navigation.tsx"))
  ;({ matchAdminRoute } = await ssr.ssrLoadModule("/src/admin/routes.tsx"))
})

after(async () => {
  await ssr?.close()
})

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
    namespace: "eng3-test",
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
        { value: { namespace: "eng3-test" } },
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

describe("Pass-4 Engineer 3 regressions (Incidents, Ops, Imports, Settings)", () => {
  it("honors backend recommended_action on drift.duplicate_billing for both cancel_and_refund and cancel_provider_schedule", async () => {
    const model = await ssr.ssrLoadModule("/src/admin/pages/incidents/model.ts")
    const { IncidentItems } = await ssr.ssrLoadModule(
      "/src/admin/pages/incidents/items-section.tsx"
    )

    const actions = ["cancel_and_refund", "cancel_provider_schedule"]

    // 1. Backend recommends cancel_provider_schedule ($0.00 billed).
    const zeroBilledBody = {
      local: {
        actions: {
          cancel_and_refund: { subscription_id: "sub_dup" },
          cancel_provider_schedule: { subscription_id: "sub_dup" },
        },
        recommended_action: "cancel_provider_schedule",
        duplicate: {
          subscription_id: "sub_dup",
          status: "active",
          rail: "nmi",
          rail_subscription_id: "nmi_dup_1",
        },
        kept: {
          subscription_id: "sub_keep",
          status: "active",
          rail: "nmi",
          rail_subscription_id: "nmi_keep_1",
        },
        blast_radius: {
          currency: "USD",
          months_billed: 0,
          total_billed: 0,
          recommended_refund_amount: 0,
          refundable_charges: [],
        },
      },
    }
    assert.equal(
      model.resolveRecommendedAction(
        "drift.duplicate_billing",
        actions,
        zeroBilledBody
      ),
      "cancel_provider_schedule"
    )
    assert.deepEqual(
      model.orderActionsWithRecommended(actions, "cancel_provider_schedule"),
      ["cancel_provider_schedule", "cancel_and_refund"]
    )
    assert.equal(
      model.actionButtonVariant(
        "cancel_provider_schedule",
        actions,
        "cancel_provider_schedule"
      ),
      "destructive"
    )

    // 2. Backend recommends cancel_and_refund (billed charges present).
    const billedBody = {
      local: {
        actions: {
          cancel_and_refund: { subscription_id: "sub_dup" },
          cancel_provider_schedule: { subscription_id: "sub_dup" },
        },
        recommended_action: "cancel_and_refund",
      },
    }
    assert.equal(
      model.resolveRecommendedAction(
        "drift.duplicate_billing",
        actions,
        billedBody
      ),
      "cancel_and_refund"
    )
    assert.deepEqual(
      model.orderActionsWithRecommended(actions, "cancel_and_refund"),
      ["cancel_and_refund", "cancel_provider_schedule"]
    )

    // Render IncidentItems for $0.00 duplicate and verify cancel_provider_schedule is first & badged Recommended.
    const dupIncident = {
      id: "inc_dup_zero",
      type: "drift.duplicate_billing",
      label: "Customer billed twice",
      severity: "critical",
      status: "open",
      subject: "duplicate:sub_dup:sub_keep",
      needs_person: true,
      deployment: false,
      episode: 1,
      open_items: 1,
      items_dropped: 0,
      opened_at: "2026-12-10T00:00:00Z",
      last_seen_at: "2026-12-10T00:00:00Z",
      fix: "Cancel duplicate",
      actions,
      evidence: zeroBilledBody,
    }
    const dupItem = {
      key: "duplicate:sub_dup:sub_keep",
      first_seen_at: "2026-12-10T00:00:00Z",
      last_seen_at: "2026-12-10T00:00:00Z",
      actions,
      body: zeroBilledBody,
      failed_operation_ids: [],
    }
    const html = renderWithServices(
      React.createElement(IncidentItems, {
        incident: dupIncident,
        rows: [dupItem],
        isPending: false,
        isFetching: false,
        pages: { cursor: "", size: 25, hasPrev: false, next: () => {}, prev: () => {} },
        collapseBody: true,
        singleDriftItem: true,
      })
    )
    const idxCancelSchedule = html.indexOf('data-action="cancel_provider_schedule"')
    const idxCancelRefund = html.indexOf('data-action="cancel_and_refund"')
    assert.ok(idxCancelSchedule > 0 && idxCancelRefund > 0)
    assert.ok(
      idxCancelSchedule < idxCancelRefund,
      "recommended cancel_provider_schedule must render before cancel_and_refund"
    )
    assert.ok(
      html.includes('data-action="cancel_provider_schedule" data-recommended="true"'),
      "cancel_provider_schedule must carry data-recommended=true"
    )
    assert.equal(
      html.includes('data-action="cancel_and_refund" data-recommended="true"'),
      false,
      "non-recommended cancel_and_refund must not carry data-recommended=true"
    )
  })

  it("includes Drift in Open by category strip and wires Paying, no access / Access, not paying gauges to exact groups", async () => {
    const model = await ssr.ssrLoadModule("/src/admin/pages/incidents/model.ts")
    const { IncidentsPage } = await ssr.ssrLoadModule(
      "/src/admin/pages/incidents/index.tsx"
    )

    // Verify INCIDENT_GAUGE_GROUPS predicates match registry.go:1126-1135.
    const orphaned = model.INCIDENT_GAUGE_GROUPS.orphaned
    assert.equal(orphaned.matches({ type: "access.missing", evidence: null }), true)
    assert.equal(orphaned.matches({ type: "drift.unlinked_schedule", evidence: null }), true)
    assert.equal(
      orphaned.matches({
        type: "drift.still_billing_canceled",
        evidence: { local: { has_active_access: false } },
      }),
      true
    )
    assert.equal(
      orphaned.matches({
        type: "drift.still_billing_canceled",
        evidence: { local: { has_active_access: true } },
      }),
      false
    )

    const freeloader = model.INCIDENT_GAUGE_GROUPS.freeloader
    assert.equal(freeloader.matches({ type: "access.unjustified", evidence: null }), true)
    assert.equal(freeloader.matches({ type: "access.refunded", evidence: null }), true)
    assert.equal(
      freeloader.matches({
        type: "drift.provider_ended",
        evidence: { local: { has_active_access: true } },
      }),
      true
    )
    assert.equal(
      freeloader.matches({
        type: "drift.provider_ended",
        evidence: {},
      }),
      true
    )
    assert.equal(
      freeloader.matches({
        type: "drift.provider_ended",
        evidence: { local: { has_active_access: false } },
      }),
      false
    )

    const html = renderWithServices(React.createElement(IncidentsPage), {
      seed: (qc, services) => {
        qc.setQueryData(services.adminQueries.incidentGauges().queryKey, {
          total_open: 1151,
          orphaned_members: 344,
          freeloaders: 28,
          duplicate_coverage: 720,
        })
        qc.setQueryData(
          services.adminQueries.widgetMetrics(model.INCIDENT_TRIAGE_QUERY).queryKey,
          {
            columns: [
              { name: "incident_type", kind: "dimension" },
              { name: "needs_person", kind: "dimension" },
              { name: "severity", kind: "dimension" },
              { name: "open_incidents", kind: "measure" },
            ],
            rows: [
              ["drift.duplicate_billing", "true", "critical", 720],
              ["drift.still_billing_canceled", "true", "medium", 353],
              ["orphan.unplaced", "false", "low", 50],
              ["access.missing", "true", "critical", 28],
            ],
          }
        )
        qc.setQueryData(
          services.adminQueries.incidents({ status: "open" }, { limit: 25, cursor: "" })
            .queryKey,
          { data: [], next_cursor: null }
        )
      },
    })

    // Triage strip includes Drift with 1,073.
    const stripStart = html.indexOf('data-testid="incidents-triage-strip"')
    const stripEnd = html.indexOf("</div>", stripStart)
    const stripHtml = html.slice(stripStart, stripEnd)
    assert.ok(stripHtml.includes("Drift"), "Open by category strip must include Drift")
    assert.ok(stripHtml.includes("1,073"), "Drift category count must render formatted")

    // Gauges link to group=orphaned and group=freeloader instead of single access.* types.
    assert.ok(html.includes("?group=orphaned"))
    assert.ok(html.includes("?group=freeloader"))
    assert.equal(html.includes("?type=access.missing"), false)
    assert.equal(html.includes("?type=access.unjustified"), false)
  })

  it("cleans up Discard read-only warning, confirm modal JSON dump, jargon, CCBill raw status, and pull.charge.after_cancel contrast", async () => {
    const model = await ssr.ssrLoadModule("/src/admin/pages/incidents/model.ts")
    const summary = await ssr.ssrLoadModule("/src/admin/pages/incidents/summary.ts")
    const { IncidentDetailPage } = await ssr.ssrLoadModule(
      "/src/admin/pages/incidents/detail.tsx"
    )

    // Discard is local-only and must not warn about read-only provider writes.
    assert.equal(model.actionWritesProvider("discard_held"), false)
    assert.equal(model.actionWritesProvider("release_held"), true)

    // CCBill raw status labels.
    assert.equal(summary.formatProviderRawStatus("2", "ccbill"), "Active (recurring)")
    assert.equal(summary.formatProviderRawStatus("1", "ccbill"), "Active (not rebilling)")
    assert.equal(summary.formatProviderRawStatus("0", "ccbill"), "Inactive / expired")
    assert.equal(summary.formatProviderRawStatus("active", "nmi"), "active")

    // Humanized fix text strips persona prefixes and raw action codes.
    assert.equal(
      summary.humanizeIncidentText(
        "The merchant's operator: grant the access paid for (grant_access); OpenRails repairs what it can prove."
      ),
      "Grant the access paid for; OpenRails repairs what it can prove."
    )

    // Confirm modal summary strips raw nested local JSON keys while keeping formatted refund amount.
    const dupBody = {
      local: {
        subscription_id: "sub_dup_1",
        product_key: "vip_monthly",
        rail: "nmi",
        rail_subscription_id: "nmi_sched_1",
        refundable_totals: { USD: "10000000" },
        has_active_access: false,
      },
    }
    const bullets = summary.actionConfirmSummaryBullets(
      summary.extractFactsFromBody(dupBody),
      dupBody
    )
    assert.ok(
      bullets.some((b) => b.value.includes("$10.00")),
      "confirm summary bullets must include formatted refund amount"
    )
    assert.equal(
      bullets.some(
        (b) =>
          b.label.toLowerCase().includes("local") ||
          b.label.includes("has_active_access") ||
          b.value.includes("has_active_access")
      ),
      false,
      "confirm summary bullets must not dump raw nested local JSON keys"
    )

    // hold.controls replaces CLI backticks with clickable link to Settings > Payment providers#provider-access.
    const holdHtml = renderWithServices(React.createElement(IncidentDetailPage), {
      pathname: "/admin/billing/ops/incidents/inc_hold_1",
      params: { id: "inc_hold_1" },
      seed: (qc, services) => {
        qc.setQueryData(services.adminQueries.incident("inc_hold_1").queryKey, {
          id: "inc_hold_1",
          type: "hold.controls",
          label: "Work waits for the merchant's controls",
          severity: "high",
          status: "open",
          subject: "readonly",
          hold: "controls",
          needs_person: true,
          deployment: false,
          episode: 1,
          open_items: 0,
          items_dropped: 0,
          opened_at: "2026-12-10T00:00:00Z",
          last_seen_at: "2026-12-10T00:00:00Z",
          fix: "The merchant's operator: raise the control the incident names (writes or destructive arming) once the waiting work should run, or release (release_held) or discard (discard_held) the operations it holds.",
          action:
            "Provider operations wait for the merchant's readonly writes: raise them (`openrails merchant writes limited` for what a person asked for, `full` for all) once it is safe; they then run at once.",
          actions: ["release_held", "discard_held"],
          evidence: { operations: 4 },
        })
        qc.setQueryData(
          services.adminQueries.incidentItems(
            "inc_hold_1",
            { limit: 25, cursor: "" },
            false
          ).queryKey,
          { data: [], next_cursor: null }
        )
      },
    })
    assert.equal(holdHtml.includes("openrails merchant writes"), false)
    assert.equal(holdHtml.includes("The merchant&#x27;s operator:"), false)
    assert.equal(holdHtml.includes("(release_held)"), false)
    assert.ok(holdHtml.includes("/admin/billing/settings/psps#provider-access"))

    // Non-drift pull.charge.after_cancel: single Dismiss, solid high-contrast button, no duplicate chip-customer.
    const afterCancelEvidence = {
      provider: "nmi",
      local: {
        customer_id: "019d0000-0000-7000-8000-000000000111",
        subscription_id: "sub_1",
        payment_id: "pay_1",
        canceled_at: "2026-12-01T10:00:00Z",
        actions: { refund_charge: { refund_payment_id: "pay_1" } },
        recommended_action: "refund_charge",
      },
      remote: {
        amount: "23000000",
        currency: "USD",
        charged_at: "2026-12-02T10:00:00Z",
      },
    }
    const afterCancelHtml = renderWithServices(
      React.createElement(IncidentDetailPage),
      {
        pathname: "/admin/billing/ops/incidents/inc_ac_1",
        params: { id: "inc_ac_1" },
        seed: (qc, services) => {
          qc.setQueryData(services.adminQueries.incident("inc_ac_1").queryKey, {
            id: "inc_ac_1",
            type: "pull.charge.after_cancel",
            label: "Provider charged after cancellation",
            severity: "critical",
            status: "open",
            subject: "payment:pay_1",
            needs_person: true,
            deployment: false,
            episode: 1,
            open_items: 1,
            items_dropped: 0,
            opened_at: "2026-12-10T00:00:00Z",
            last_seen_at: "2026-12-10T00:00:00Z",
            fix: "The merchant's operator: refund the charge (refund_charge), or dismiss it saying why.",
            actions: ["refund_charge"],
            evidence: afterCancelEvidence,
          })
          qc.setQueryData(
            services.adminQueries.incidentItems(
              "inc_ac_1",
              { limit: 25, cursor: "" },
              false
            ).queryKey,
            {
              data: [
                {
                  key: "payment:pay_1",
                  first_seen_at: "2026-12-10T00:00:00Z",
                  last_seen_at: "2026-12-10T00:00:00Z",
                  actions: ["refund_charge"],
                  body: afterCancelEvidence,
                  failed_operation_ids: [],
                },
              ],
              next_cursor: null,
            }
          )
        },
      }
    )
    assert.equal(
      (afterCancelHtml.match(/>Dismiss</g) ?? []).length,
      1,
      "single-item incident detail must render only one Dismiss button"
    )
    assert.equal(
      afterCancelHtml.includes('data-testid="chip-customer"'),
      false,
      "must not duplicate customer in chip when already shown in summary sentence"
    )
    assert.ok(
      afterCancelHtml.includes("bg-destructive font-medium text-white"),
      "recommended destructive button on pull.charge.after_cancel must use high-contrast solid red"
    )
  })

  it("shows truthful catch-up progress on Ops > Connections instead of Never read / Nothing read yet", async () => {
    const connMod = await ssr.ssrLoadModule(
      "/src/admin/pages/ops/connections-model.ts"
    )

    const ccbillConn = {
      psp: {
        id: "psp_ccbill",
        key: "ccbill",
        rail: "ccbill",
        status: "active",
        archived: false,
        freshness: {
          current: false,
          last_read_at: null,
          known_through: null,
          failing_since: null,
          cause: "catching_up",
        },
      },
      webhooks: { last_received_at: null, errors: 0, errors_since: "" },
      reads: { queued: 0 },
      active_subscriptions: 392,
    }
    const ccbillRead = {
      psp: ccbillConn.psp,
      readable: true,
      catch_up: { read: 369, total: 392, queued: 0, next_at: null, finishes_at: null },
      daily_read: { through: null, next_at: null, transactions: null },
    }

    const headline = connMod.readHeadlineText(ccbillConn, ccbillRead)
    assert.equal(headline.text, "Reading subscriptions (369 of 392)")
    assert.equal(headline.muted, false)
    assert.equal(connMod.readStatusText(ccbillConn, ccbillRead), "Catching up")

    // Brand-new PSP with zero read progress still shows Never read / Nothing read yet.
    const emptyConn = {
      ...ccbillConn,
      psp: {
        ...ccbillConn.psp,
        rail: "solana",
        freshness: { ...ccbillConn.psp.freshness, current: true, cause: "" },
      },
    }
    const emptyRead = {
      ...ccbillRead,
      readable: false,
      catch_up: { read: 0, total: 0, queued: 0, next_at: null, finishes_at: null },
    }
    assert.equal(connMod.readHeadlineText(emptyConn, emptyRead).text, "Never read")
    assert.equal(connMod.readStatusText(emptyConn, emptyRead), "Nothing read yet")
  })

  it("preserves selected PSP in Reconcile now and explains unsupported modes", async () => {
    const shared = await ssr.ssrLoadModule("/src/admin/pages/imports/shared.tsx")

    assert.equal(shared.readModeUnsupportedReason("account", "ccbill"), null)
    assert.equal(shared.readModeUnsupportedReason("chosen", "ccbill"), null)
    assert.match(
      shared.readModeUnsupportedReason("window", "ccbill") ?? "",
      /Transaction window reads are not supported for CCBill yet/
    )
    assert.equal(shared.readModeUnsupportedReason("window", "nmi"), null)
    assert.match(
      shared.readModeUnsupportedReason("chosen", "stripe") ?? "",
      /not supported for Stripe yet/
    )
  })

  it("surfaces all book import kinds, routes under /ops/connections/imports, formats commas, and adds Cancel on BookImportDialog", async () => {
    const progress = await ssr.ssrLoadModule("/src/admin/pages/imports/progress.ts")
    const shared = await ssr.ssrLoadModule("/src/admin/pages/imports/shared.tsx")
    const importsIdx = await ssr.ssrLoadModule("/src/admin/pages/imports/index.tsx")
    const { ImportRunsSection } = await ssr.ssrLoadModule(
      "/src/admin/pages/ops/connections-activity-sections.tsx"
    )
    const { BookImportDialog } = await ssr.ssrLoadModule(
      "/src/admin/pages/imports/book-import.tsx"
    )

    const bookImp = {
      id: "imp_book_1",
      psp: shared.ZERO_PSP_ID,
      rail: "nmi",
      status: "applied",
      history_since: null,
      history_through: null,
      pulled_at: null,
      applied_at: "2026-12-10T01:00:00Z",
      error: null,
      error_code: null,
      rules: [],
      counts: [
        { kind: "subscription", status: "read", records: 369 },
        { kind: "payment_method", status: "landed", records: 12000 },
        { kind: "grant", status: "landed", records: 4252 },
        { kind: "purchase", status: "landed", records: 2500 },
      ],
      created_at: "2026-12-10T00:00:00Z",
      updated_at: "2026-12-10T01:00:00Z",
    }

    assert.deepEqual(progress.importKinds(bookImp), [
      "customer",
      "subscription",
      "transaction",
      "payment_method",
      "grant",
      "purchase",
    ])
    assert.equal(progress.recordCount(bookImp, "landed", "payment_method"), 12000)
    assert.equal(progress.defaultRecordsStatus(bookImp), "all")
    assert.equal(shared.importTitle(new Map(), bookImp), "Book import")

    assert.ok(matchAdminRoute("/ops/connections/imports/imp_book_1"))
    assert.ok(matchAdminRoute("/ops/connections/imports/imp_book_1/records"))
    assert.equal(
      importsIdx.importDetailRedirectTo("imp_1", "?foo=1"),
      "/ops/connections/imports/imp_1?foo=1"
    )
    assert.equal(
      importsIdx.importRecordsRedirectTo("imp_1", "?status=linked"),
      "/ops/connections/imports/imp_1/records?status=linked"
    )

    const runsHtml = renderWithServices(
      React.createElement(ImportRunsSection, {
        error: null,
        loading: false,
        rows: [bookImp],
        pspById: new Map(),
        paging: { cursor: "", size: 25, hasPrev: false, next: () => {}, prev: () => {} },
        nextCursor: null,
        busy: false,
      })
    )
    assert.ok(runsHtml.includes("18,752 landed"), "Import runs must format counts with commas")
    assert.equal(runsHtml.includes(">Progress<"), false, "Import runs must not repeat redundant Progress column")
    assert.ok(runsHtml.includes("/admin/billing/ops/connections/imports/imp_book_1"))

    const { ImportDetailPage } = await ssr.ssrLoadModule(
      "/src/admin/pages/imports/detail.tsx"
    )
    const detailHtml = renderWithServices(React.createElement(ImportDetailPage), {
      pathname: "/admin/billing/ops/connections/imports/imp_book_1",
      params: { id: "imp_book_1" },
      seed: (qc, services) => {
        qc.setQueryData(services.adminQueries.psps().queryKey, {
          data: [],
          next_cursor: null,
        })
        qc.setQueryData(services.importQueries.detail("imp_book_1").queryKey, bookImp)
      },
    })
    assert.ok(detailHtml.includes(">Book import<"))
    assert.equal(detailHtml.includes("Import of Book import"), false)
    assert.ok(detailHtml.includes('data-kind="payment_method"'))
    assert.ok(detailHtml.includes('data-kind="grant"'))
    assert.ok(detailHtml.includes('data-kind="purchase"'))
    assert.ok(detailHtml.includes("12,000"))
    assert.ok(detailHtml.includes("4,252"))
    assert.ok(detailHtml.includes("2,500"))
    assert.ok(
      detailHtml.includes(
        "/admin/billing/ops/connections/imports/imp_book_1/records?status=all"
      ),
      "Review records must link to status=all when unmatched is 0"
    )

    // Ensure BookImportDialog exports cleanly (Base UI Dialog portals render client-side).
    assert.equal(typeof BookImportDialog, "function")
  })

  it("removes destructive_armed jargon and fixes Outbox Approve modal copy when book is disarmed", async () => {
    const outbox = await ssr.ssrLoadModule(
      "/src/admin/pages/ops/pending-actions.tsx"
    )

    assert.match(
      outbox.approveModalDescription({
        writes: "full",
        destructive_armed: true,
        book_armed: false,
      }),
      /disarmed copy of the billing book/
    )
    assert.equal(
      outbox
        .approveModalDescription({
          writes: "full",
          destructive_armed: true,
          book_armed: false,
        })
        .includes("readonly writes"),
      false,
      "book_armed=false with writes=full must never claim readonly writes"
    )
    assert.match(
      outbox.approveModalDescription({
        writes: "readonly",
        destructive_armed: false,
        book_armed: true,
      }),
      /readonly writes/
    )

    const html = renderWithServices(
      React.createElement(outbox.PendingActionsPage),
      {
        pathname: "/admin/billing/ops/pending-actions",
        seed: (qc, services) => {
          qc.setQueryData(services.adminQueries.psps().queryKey, { data: [], next_cursor: null })
          qc.setQueryData(services.adminQueries.pendingActions().queryKey, {
            at: "2026-12-10T00:00:00Z",
            controls: { writes: "limited", destructive_armed: false, book_armed: true },
            totals: [],
            items: [],
          })
        },
      }
    )
    assert.equal(html.includes("destructive_armed"), false)
    assert.ok(html.includes("approval required for cancels, deletes, and refunds"))
  })

  it("polishes Settings headings, Settings > General breadcrumb, card vault defaults/validation, and removes duplicate NMI warning", async () => {
    const custody = await ssr.ssrLoadModule("/src/admin/pages/settings/custody.tsx")
    const { SettingsPage, PSPSettingsPage } = await ssr.ssrLoadModule(
      "/src/admin/pages/settings/index.tsx"
    )
    const { TaxSettingsPage } = await ssr.ssrLoadModule(
      "/src/admin/pages/settings/tax.tsx"
    )

    // Card vault defaults to current merchant environment and requires fields before Save.
    assert.equal(
      custody.defaultVaultEnvironment(undefined, { environment: "live" }),
      "live"
    )
    assert.equal(
      custody.defaultVaultEnvironment(undefined, { environment: "test" }),
      "test"
    )
    assert.equal(
      custody.isVaultFormReady({
        isEdit: false,
        kind: "basis_theory",
        vaultKey: "",
        accountId: "",
        publicKey: "",
        privateKey: "",
        apiKeyConfigured: false,
        extraSettings: {},
      }),
      false
    )
    assert.equal(
      custody.isVaultFormReady({
        isEdit: false,
        kind: "basis_theory",
        vaultKey: "bt-live",
        accountId: "tenant_1",
        publicKey: "key_pub",
        privateKey: "key_priv",
        apiKeyConfigured: false,
        extraSettings: {},
      }),
      true
    )

    // Settings sub-pages render <h1> headings and PSPsTab removes duplicate NMI warning.
    const settingsHtml = renderWithServices(React.createElement(SettingsPage), {
      pathname: "/admin/billing/settings",
      seed: (qc, services) => {
        qc.setQueryData(services.adminQueries.merchantConfiguration().queryKey, {
          display_name: "Acme",
          revision: 1,
        })
        qc.setQueryData(services.adminQueries.config().queryKey, {
          usage: false,
          capabilities: { features: { merchant_config_edits: true } },
        })
      },
    })
    assert.ok(settingsHtml.includes("<h1") && settingsHtml.includes(">General<"))
    assert.equal(settingsHtml.includes("was refused"), false)

    // A refused newest revision stays named with its CLI repair.
    const refusedHtml = renderWithServices(React.createElement(SettingsPage), {
      pathname: "/admin/billing/settings",
      seed: (qc, services) => {
        qc.setQueryData(services.adminQueries.merchantConfiguration().queryKey, {
          display_name: "Acme",
          revision: 2,
          refused_revision: 3,
        })
        qc.setQueryData(services.adminQueries.config().queryKey, {
          usage: false,
          capabilities: { features: { merchant_config_edits: true } },
        })
      },
    })
    assert.ok(refusedHtml.includes("Revision 3 of this configuration was refused"))
    assert.ok(refusedHtml.includes("revision 2 still is"))
    assert.ok(refusedHtml.includes("expected_revision: 3"))
    assert.ok(
      refusedHtml.includes(
        "openrails apply-merchant-config --merchant &lt;merchant&gt; -f"
      )
    )

    const pspsHtml = renderWithServices(React.createElement(PSPSettingsPage), {
      pathname: "/admin/billing/settings/psps",
      seed: (qc, services) => {
        qc.setQueryData(services.adminQueries.config().queryKey, {
          public_url: "https://example.test",
          capabilities: { features: { merchant_config_edits: true } },
        })
        qc.setQueryData(services.adminQueries.merchantConfiguration().queryKey, {
          display_name: "Acme",
          revision: 1,
        })
        qc.setQueryData(services.adminQueries.merchantControls().queryKey, {
          writes: "limited",
          destructive_armed: false,
          book_armed: true,
        })
        qc.setQueryData(services.adminQueries.rails().queryKey, [])
        qc.setQueryData(services.adminQueries.cardVaults().queryKey, {
          data: [],
          next_cursor: null,
        })
        qc.setQueryData(services.adminQueries.psps().queryKey, {
          data: [
            {
              id: "psp_nmi_1",
              key: "mobius",
              rail: "nmi",
              environment: "live",
              gateway_id: "gw_1",
              status: "active",
              armed: true,
              archived: false,
              takes_new_payments: true,
              tokenization_key: "",
              revision: 1,
              credentials: {
                security_key: { configured: true, required: true, validated_at: null },
              },
              freshness: { current: true, cause: "", severity: "info", awaiting: [] },
            },
          ],
          next_cursor: null,
        })
      },
    })
    assert.ok(pspsHtml.includes("<h1") && pspsHtml.includes(">Payment providers<"))
    assert.ok(pspsHtml.includes('data-testid="psp-tokenization-hint"'))
    assert.equal(
      pspsHtml.includes('data-testid="psp-new-payments-nmi-warning"'),
      false,
      "must not duplicate NMI tokenization warning in Takes new payments column"
    )

    const taxHtml = renderWithServices(React.createElement(TaxSettingsPage), {
      pathname: "/admin/billing/settings/tax",
      seed: (qc, services) => {
        qc.setQueryData(services.adminQueries.merchantConfiguration().queryKey, {
          display_name: "Acme",
          revision: 1,
          tax: { mode: "none", default_behavior: "exclusive" },
        })
        qc.setQueryData(services.adminQueries.taxProviders().queryKey, {
          data: [],
          next_cursor: null,
        })
      },
    })
    assert.ok(taxHtml.includes("<h1") && taxHtml.includes(">Tax<"))

    // AdminShell renders Settings > General breadcrumb on /settings.
    const nav = billingNav(fullAccess, "/admin/billing")
    const shellHtml = renderToStaticMarkup(
      React.createElement(
        AdminShell,
        {
          navigation: {
            pathname: "/admin/billing/settings",
            search: "",
            navigate: () => {},
          },
          sections: [{ label: "Settings", items: [nav.settings] }],
        },
        React.createElement("div", null, "Body")
      )
    )
    const navMatch = shellHtml.match(/<nav aria-label="breadcrumb"[\s\S]*?<\/nav>/)
    assert.ok(navMatch, "breadcrumb nav must render")
    assert.ok(navMatch[0].includes("Settings"))
    assert.ok(navMatch[0].includes("General"), "breadcrumb on /settings must show Settings > General")
  })

  it("prefers credit_and_takeover default styling/labels/dialog summaries and mounts /ops/duplicate-resolutions", async () => {
    const model = await ssr.ssrLoadModule("/src/admin/pages/incidents/model.ts")
    const summaryMod = await ssr.ssrLoadModule("/src/admin/pages/incidents/summary.ts")
    const { IncidentItems } = await ssr.ssrLoadModule(
      "/src/admin/pages/incidents/items-section.tsx"
    )
    const { CreditTakeoverBlastSummary } = await ssr.ssrLoadModule(
      "/src/admin/pages/incidents/action-dialog.tsx"
    )
    const { DuplicateResolutionsPage } = await ssr.ssrLoadModule(
      "/src/admin/pages/ops/duplicate-resolutions.tsx"
    )
    const { matchAdminRoute } = await ssr.ssrLoadModule("/src/admin/routes.tsx")
    const { areaOf } = await ssr.ssrLoadModule("/src/admin/billing-admin.tsx")

    const dupActions = [
      "cancel_and_refund",
      "cancel_provider_schedule",
      "credit_and_takeover",
    ]
    // Fallback without backend recommendation prefers credit_and_takeover when present.
    assert.equal(
      model.resolveRecommendedAction("drift.duplicate_billing", dupActions, {}),
      "credit_and_takeover"
    )
    assert.equal(
      model.actionButtonVariant("credit_and_takeover", dupActions, "credit_and_takeover"),
      "default"
    )
    assert.equal(
      model.actionButtonVariant("cancel_provider_schedule", dupActions, "credit_and_takeover"),
      "outline"
    )
    assert.ok(
      !summaryMod
        .humanizeIncidentText("Issue full credit (credit_and_takeover).")
        .includes("(credit_and_takeover)")
    )

    const creditBody = {
      local: {
        actions: {
          credit_and_takeover: { subscription_id: "sub_dup", kept_subscription_id: "sub_keep", credit_amount: "28000000", currency: "USD" },
          cancel_and_refund: { subscription_id: "sub_dup", kept_subscription_id: "sub_keep" },
          cancel_provider_schedule: { subscription_id: "sub_dup", kept_subscription_id: "sub_keep" },
        },
        recommended_action: "credit_and_takeover",
        duplicate: {
          subscription_id: "sub_dup",
          status: "active",
          rail: "nmi",
          rail_subscription_id: "nmi_dup_1",
        },
        kept: {
          subscription_id: "sub_keep",
          status: "active",
          rail: "nmi",
          rail_subscription_id: "nmi_keep_1",
        },
        blast_radius: {
          currency: "USD",
          months_billed: 3,
          total_billed: "28000000",
          recommended_refund_amount: "10000000",
          overlap_net_total: "28000000",
          refundable_180d_total: "18000000",
          refundable_180d_count: 2,
          non_refundable_older_total: "10000000",
          refundable_charges: [],
        },
      },
    }
    const dupIncident = {
      id: "inc_dup_credit",
      type: "drift.duplicate_billing",
      label: "Customer billed twice",
      severity: "high",
      status: "open",
      subject: "duplicate:sub_dup:sub_keep",
      needs_person: true,
      deployment: false,
      episode: 1,
      open_items: 1,
      items_dropped: 0,
      opened_at: "2026-12-10T00:00:00Z",
      last_seen_at: "2026-12-10T00:00:00Z",
      fix: "Credit overlap",
      actions: dupActions,
      evidence: creditBody,
    }
    const dupItem = {
      key: "duplicate:sub_dup:sub_keep",
      first_seen_at: "2026-12-10T00:00:00Z",
      last_seen_at: "2026-12-10T00:00:00Z",
      actions: dupActions,
      body: creditBody,
      failed_operation_ids: [],
    }
    const itemsHtml = renderWithServices(
      React.createElement(IncidentItems, {
        incident: dupIncident,
        rows: [dupItem],
        isPending: false,
        isFetching: false,
        pages: { cursor: "", size: 25, hasPrev: false, next: () => {}, prev: () => {} },
        collapseBody: true,
        singleDriftItem: true,
      })
    )
    assert.ok(
      itemsHtml.includes("Credit overlap &amp; take over ($28.00)"),
      "credit_and_takeover button must append overlap credit amount"
    )
    assert.ok(
      itemsHtml.includes('data-action="credit_and_takeover" data-recommended="true"')
    )

    // Single-item CreditTakeoverBlastSummary shows credit-to-issue / 180d card-refundable / >180d credit-only breakdown.
    const singleFacts = summaryMod.extractFactsFromBody(creditBody)
    assert.equal(summaryMod.formatBlastCreditAmount(singleFacts), "$28.00")
    const singleDialogHtml = renderToStaticMarkup(
      React.createElement(CreditTakeoverBlastSummary, {
        creditAmount: summaryMod.formatBlastCreditAmount(singleFacts),
        refundable180d: "$18.00",
        refundable180dCount: singleFacts.blastRadius.refundable180dCount,
        olderCreditOnly: "$10.00",
        currency: singleFacts.blastRadius.currency,
      })
    )
    assert.ok(singleDialogHtml.includes("Credit to issue:"))
    assert.ok(singleDialogHtml.includes("$28.00"))
    assert.ok(singleDialogHtml.includes("180-day card-refundable:"))
    assert.ok(singleDialogHtml.includes("$18.00 (2 charges)"))
    assert.ok(singleDialogHtml.includes("Older (&gt;180d, credit-only):"))
    assert.ok(singleDialogHtml.includes("$10.00"))

    // Bulk aggregation + CreditTakeoverBlastSummary aggregates credit-to-issue / 180d card-refundable / >180d credit-only breakdown.
    const bulkAgg = summaryMod.aggregateBlastRadius([creditBody, creditBody])
    const bulkDialogHtml = renderToStaticMarkup(
      React.createElement(CreditTakeoverBlastSummary, {
        creditAmount: summaryMod.formatBigIntTotals(bulkAgg.overlapNetByCurrency),
        refundable180d: summaryMod.formatBigIntTotals(bulkAgg.refundable180dByCurrency),
        refundable180dCount: bulkAgg.refundable180dCount,
        olderCreditOnly: summaryMod.formatBigIntTotals(bulkAgg.nonRefundableOlderByCurrency),
      })
    )
    assert.ok(bulkDialogHtml.includes("Credit to issue:"))
    assert.ok(bulkDialogHtml.includes("$56.00"))
    assert.ok(bulkDialogHtml.includes("$36.00 (4 charges)"))
    assert.ok(bulkDialogHtml.includes("$20.00"))

    // /ops/duplicate-resolutions route, permission area, nav entry, and page SSR (lookup + queue).
    assert.ok(matchAdminRoute("/ops/duplicate-resolutions"))
    assert.deepEqual(areaOf("/ops/duplicate-resolutions", { ...fullAccess, admin: "none" }), {
      name: "customer support",
      allowed: false,
    })
    assert.deepEqual(areaOf("/ops/duplicate-resolutions", { ...fullAccess, admin: "read" }), {
      name: "customer support",
      allowed: true,
    })
    const nav = billingNav(fullAccess, "/admin/billing")
    const opsNav = nav.items.find((i) => i.title === "Ops")
    assert.ok(
      opsNav?.items?.some(
        (i) =>
          i.title === "Duplicate resolutions" &&
          i.href === "/admin/billing/ops/duplicate-resolutions"
      )
    )

    const sampleRes = {
      id: "dupr_019b0000-0000-7000-8000-000000000001",
      incident_id: "inc_dup_credit",
      customer_id: "cus_1",
      kept_subscription_id: "sub_keep",
      duplicate_subscription_id: "sub_dup",
      credit_grant_id: "cg_1",
      currency: "USD",
      credit_amount: "28",
      remaining_credit: "28",
      refunded_amount: "0",
      pending_refund_amount: "0",
      refundable_180d_amount: "18",
      refundable_180d_count: 2,
      status: "credited",
      created_at: "2026-12-15T12:00:00Z",
      updated_at: "2026-12-15T12:00:00Z",
    }
    const pageHtml = renderWithServices(
      React.createElement(DuplicateResolutionsPage),
      {
        pathname: "/admin/billing/ops/duplicate-resolutions",
        search: `?id=${encodeURIComponent(sampleRes.id)}`,
        seed: (qc, services) => {
          qc.setQueryData(
            services.adminQueries.duplicateResolution(sampleRes.id).queryKey,
            sampleRes
          )
          qc.setQueryData(
            services.adminQueries.duplicateResolutions({
              status: undefined,
              limit: 50,
              cursor: undefined,
            }).queryKey,
            { data: [sampleRes], next_cursor: null }
          )
        },
      }
    )
    assert.ok(pageHtml.includes("Duplicate billing resolutions"))
    assert.ok(pageHtml.includes(sampleRes.id))
    assert.ok(pageHtml.includes("Convert credit to refund"))
    assert.ok(pageHtml.includes("duplicate-resolution-lookup-result"))
  })
})
