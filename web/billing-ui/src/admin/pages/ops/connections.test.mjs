import assert from "node:assert/strict"
import path from "node:path"
import { after, before, describe, it } from "node:test"
import React from "react"
import { renderToStaticMarkup } from "react-dom/server"
import { createServer } from "vite"

const root = path.resolve(import.meta.dirname, "../../../..")

let ssr
let connModel
let healthTable
let activitySections
let routerMod

before(async () => {
  ssr = await createServer({
    root,
    configFile: path.join(root, "vite.config.ts"),
    logLevel: "silent",
    server: { middlewareMode: true },
    appType: "custom",
  })
  connModel = await ssr.ssrLoadModule(
    "/src/admin/pages/ops/connections-model.ts"
  )
  healthTable = await ssr.ssrLoadModule(
    "/src/admin/pages/ops/connections-health-table.tsx"
  )
  activitySections = await ssr.ssrLoadModule(
    "/src/admin/pages/ops/connections-activity-sections.tsx"
  )
  routerMod = await ssr.ssrLoadModule("/src/admin/router.tsx")
})

after(async () => {
  await ssr?.close()
})

describe("Connections page copy and layout regressions", () => {
  it("avoids contradictory Catch-up vs Hourly read copy while history catch-up is still crawling", () => {
    const ccbillRead = {
      psp: {
        id: "psp_ccbill",
        key: "ccbill",
        rail: "ccbill",
        freshness: {
          current: true,
          cause: "",
          severity: "info",
          last_read_at: "2026-12-13T07:52:58Z",
          known_through: "2026-12-13T07:52:58Z",
          failing_since: null,
          stale_since: null,
          history_known_from: "2026-12-04T01:35:02Z",
          catch_up: null,
          has_data: true,
          awaiting: [],
        },
      },
      readable: true,
      catch_up: {
        read: 360,
        total: 360,
        queued: 0,
        next_at: null,
        finishes_at: null,
      },
      daily_read: {
        through: null,
        transactions: null,
        next_at: null,
      },
    }

    assert.equal(
      connModel.catchUpText(ccbillRead, Date.now()),
      "Reading history (360 of 360 subscriptions read)"
    )
    assert.equal(
      connModel.dailyReadText(ccbillRead),
      "Begins once history catch-up finishes."
    )

    // Once catch_up completes and daily_read is still awaiting its first run,
    // copy stays consistent instead of saying "Begins once the catch-up is read."
    const caughtUpAwaitingDaily = {
      ...ccbillRead,
      psp: {
        ...ccbillRead.psp,
        freshness: {
          ...ccbillRead.psp.freshness,
          catch_up: {
            from: "2026-12-13T00:00:00Z",
            through: "2026-12-13T08:00:00Z",
            renewed: 0,
            failed: 0,
            canceled: 0,
            unconfirmed: 0,
          },
        },
      },
    }
    assert.equal(
      connModel.catchUpText(caughtUpAwaitingDaily, Date.now()),
      "Caught up (360 of 360 subscriptions read)"
    )
    assert.equal(
      connModel.dailyReadText(caughtUpAwaitingDaily),
      "Waiting for first scheduled read."
    )

    const conn = {
      psp: {
        id: "psp_nmi_1",
        key: "nmi-live",
        rail: "nmi",
        environment: "live",
        account_id: "gw-1",
        status: "active",
        archived: false,
        credentials: [],
        webhook: null,
        freshness: caughtUpAwaitingDaily.psp.freshness,
      },
      reads: {
        queued: 0,
        last_error: null,
        last_error_at: null,
      },
      webhooks: {
        status: "healthy",
        last_received_at: null,
        recent_failures: 0,
      },
    }
    const tableHtml = renderToStaticMarkup(
      React.createElement(
        routerMod.AdminRouter,
        {
          basePath: "/admin/billing",
          navigation: {
            pathname: "/admin/billing/ops/connections",
            search: "",
            navigate: () => {},
          },
        },
        React.createElement(healthTable.ConnectionsHealthTable, {
          error: null,
          loading: false,
          allConnections: [conn],
          visibleConnections: [conn],
          readsById: new Map([["psp_nmi_1", caughtUpAwaitingDaily]]),
          readsLoading: false,
          canUpdate: false,
          canReadMetrics: false,
          metricsError: null,
          chargesError: null,
          volumeError: null,
          chargesLoading: false,
          volumeLoading: false,
          chargesByPSP: new Map(),
          volumeByPSP: new Map(),
          now: Date.now(),
          onRead: () => {},
        })
      )
    )
    assert.ok(tableHtml.includes("Hourly read:"), "Connections table must label periodic transaction polling as Hourly read:")
    assert.ok(!tableHtml.includes("Daily read:"), "Connections table must no longer display Daily read:")
  })

  it("wraps Import runs record counts cleanly so trailing counts like 67 unresolved never clip", () => {
    const imp = {
      id: "imp_book_wrap",
      psp: "00000000-0000-0000-0000-000000000000",
      rail: "nmi",
      status: "applied",
      history_since: null,
      history_through: null,
      pulled_at: null,
      applied_at: "2026-12-13T01:01:56Z",
      error: null,
      error_code: null,
      rules: [],
      counts: [
        { kind: "subscription", status: "read", records: 3413 },
        { kind: "payment_method", status: "landed", records: 88294 },
        { kind: "subscription", status: "unresolved", records: 67 },
        { kind: "subscription", status: "blocked", records: 12 },
      ],
      created_at: "2026-12-13T00:34:55Z",
      updated_at: "2026-12-13T01:01:56Z",
    }

    const html = renderToStaticMarkup(
      React.createElement(
        routerMod.AdminRouter,
        {
          basePath: "/admin/billing",
          navigation: {
            pathname: "/admin/billing/ops/connections",
            search: "",
            navigate: () => {},
          },
        },
        React.createElement(activitySections.ImportRunsSection, {
          error: null,
          loading: false,
          rows: [imp],
          pspById: new Map(),
          paging: {
            cursor: "",
            size: 25,
            hasPrev: false,
            next: () => {},
            prev: () => {},
          },
          nextCursor: null,
          busy: false,
        })
      )
    )

    assert.ok(
      html.includes("whitespace-normal"),
      "Records cell must allow wrapping instead of inheriting TableCell whitespace-nowrap"
    )
    assert.ok(html.includes("flex-wrap"), "CountsText must wrap cleanly between count tokens")
    assert.ok(html.includes("67 unresolved"))
    assert.ok(html.includes("88,294 landed"))
  })
})
