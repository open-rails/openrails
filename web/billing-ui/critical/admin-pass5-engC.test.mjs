import assert from "node:assert/strict"
import path from "node:path"
import { after, before, describe, it } from "node:test"
import React from "react"
import { renderToStaticMarkup } from "react-dom/server"
import { createServer } from "vite"

const root = path.resolve(import.meta.dirname, "..")

let ssr
let connMod
let ConnectionsHealthTable

before(async () => {
  ssr = await createServer({
    root,
    configFile: path.join(root, "vite.config.ts"),
    logLevel: "silent",
    server: { middlewareMode: true },
    appType: "custom",
  })
  connMod = await ssr.ssrLoadModule("/src/admin/pages/ops/connections-model.ts")
  ;({ ConnectionsHealthTable } = await ssr.ssrLoadModule(
    "/src/admin/pages/ops/connections-health-table.tsx"
  ))
})

after(async () => {
  await ssr?.close()
})

function makeCCBillConnection(overrides = {}) {
  const base = {
    psp: {
      id: "psp_ccbill",
      key: "ccbill-main",
      rail: "ccbill",
      environment: "live",
      status: "active",
      status_reason: null,
      archived: false,
      client_accnum: "945280",
      freshness: {
        current: false,
        last_read_at: null,
        known_through: "2026-12-10T00:00:00Z",
        failing_since: null,
        stale_since: "2026-12-10T00:00:00Z",
        cause: "catching_up",
        severity: "info",
        source: "read",
        catch_up: null,
        has_data: true,
        awaiting: [],
      },
      credentials: {
        datalink_username: { configured: true, required: true, validated_at: null },
        datalink_password: { configured: true, required: true, validated_at: null },
        webhook_encryption_key: { configured: true, required: false, validated_at: null },
      },
    },
    webhooks: { last_received_at: null, errors: 0, errors_since: "" },
    reads: { queued: 0 },
    active_subscriptions: 392,
  }
  return {
    ...base,
    ...overrides,
    psp: {
      ...base.psp,
      ...(overrides.psp ?? {}),
      freshness: {
        ...base.psp.freshness,
        ...(overrides.psp?.freshness ?? {}),
      },
    },
  }
}

function makeCCBillRead(psp, catchUpOverrides = {}) {
  return {
    psp,
    readable: true,
    catch_up: {
      read: 369,
      total: 392,
      queued: 0,
      next_at: null,
      finishes_at: null,
      ...catchUpOverrides,
    },
    daily_read: { through: null, next_at: null, transactions: null },
  }
}

describe("Engineer C (#1731): Ops > Connections surfaces psp_history read failures", () => {
  it("formats readFailureText and connectionState for credentials refusal, unreachable, and explicit failures", () => {
    const healthy = makeCCBillConnection({
      psp: {
        freshness: {
          current: true,
          cause: "",
          failing_since: null,
          stale_since: null,
        },
      },
    })
    assert.equal(connMod.readFailureText(healthy), null)

    const archived = makeCCBillConnection({
      psp: {
        archived: true,
        status: "archived",
        freshness: {
          cause: "credentials_refused",
          failing_since: "2026-12-11T08:00:00Z",
        },
      },
    })
    assert.equal(connMod.readFailureText(archived), null)

    const credRefused = makeCCBillConnection({
      psp: {
        freshness: {
          cause: "credentials_refused",
          severity: "critical",
          failing_since: "2026-12-11T08:00:00Z",
        },
      },
    })
    assert.match(
      connMod.readFailureText(credRefused) ?? "",
      /Credentials or outbound IP rejected.*Settings › Payment providers/
    )
    const credState = connMod.connectionState(credRefused)
    assert.equal(credState.label, "Credentials rejected on the last read")
    assert.match(credState.detail ?? "", /Settings › Payment providers/)

    const credWithReason = makeCCBillConnection({
      psp: {
        status_reason: "Error: IP address 203.0.113.5 is not allowed",
        freshness: {
          cause: "credentials_refused",
          severity: "critical",
          failing_since: "2026-12-11T08:00:00Z",
        },
      },
    })
    assert.match(
      connMod.readFailureText(credWithReason) ?? "",
      /Error: IP address 203\.0\.113\.5 is not allowed/
    )
    assert.match(
      connMod.connectionState(credWithReason).detail ?? "",
      /Error: IP address 203\.0\.113\.5 is not allowed/
    )

    const unreachableWithFailure = makeCCBillConnection({
      psp: {
        freshness: {
          cause: "unreachable",
          failing_since: "2026-12-11T08:00:00Z",
          failure: "Error: DataLink scheduled maintenance",
        },
      },
    })
    assert.match(
      connMod.readFailureText(unreachableWithFailure) ?? "",
      /Error: DataLink scheduled maintenance/
    )

    const unreachableGeneric = makeCCBillConnection({
      psp: {
        freshness: {
          cause: "unreachable",
          failing_since: "2026-12-11T08:00:00Z",
        },
      },
    })
    assert.match(
      connMod.readFailureText(unreachableGeneric) ?? "",
      /Provider returned an error or did not answer/
    )
  })

  it("renders read-failure directly under catch-up instead of hiding behind Catching up · stalled", () => {
    const now = Date.parse("2026-12-11T09:00:00Z")
    const failingConn = makeCCBillConnection({
      psp: {
        status_reason: "Error: IP address 203.0.113.5 is not allowed",
        freshness: {
          cause: "credentials_refused",
          severity: "critical",
          failing_since: "2026-12-11T08:00:00Z",
          known_through: "2026-12-10T00:00:00Z",
        },
      },
    })
    const failingRead = makeCCBillRead(failingConn.psp)

    const html = renderToStaticMarkup(
      React.createElement(ConnectionsHealthTable, {
        error: null,
        loading: false,
        allConnections: [failingConn],
        visibleConnections: [failingConn],
        readsById: new Map([[failingConn.psp.id, failingRead]]),
        readsLoading: false,
        canUpdate: true,
        canReadMetrics: true,
        metricsError: null,
        chargesError: null,
        volumeError: null,
        chargesLoading: false,
        volumeLoading: false,
        chargesByPSP: new Map(),
        volumeByPSP: new Map(),
        now,
        onRead: () => {},
      })
    )

    assert.ok(html.includes('data-testid="read-failure"'), "must render read-failure element")
    assert.ok(
      html.includes("Error: IP address 203.0.113.5 is not allowed"),
      "must display concise failure message"
    )
    assert.ok(html.includes("Reads failing"), "read-status must state Reads failing")
    assert.ok(
      html.includes("369 of 392 subscriptions read · failing"),
      "catch-up must show failing instead of stalled"
    )
    assert.equal(
      html.includes("stalled"),
      false,
      "must not hide an explicit failure behind generic stalled label"
    )
    const catchUpIdx = html.indexOf('data-testid="catch-up"')
    const failureIdx = html.indexOf('data-testid="read-failure"')
    assert.ok(
      catchUpIdx > 0 && failureIdx > catchUpIdx,
      "read-failure must appear directly after catch-up"
    )

    // Once the history window succeeds and failure clears, read-failure disappears.
    const recoveredConn = makeCCBillConnection({
      psp: {
        status_reason: null,
        freshness: {
          cause: "catching_up",
          failing_since: null,
        },
      },
    })
    const recoveredRead = makeCCBillRead(recoveredConn.psp, {
      finishes_at: "2026-12-11T10:00:00Z",
    })
    const recoveredHtml = renderToStaticMarkup(
      React.createElement(ConnectionsHealthTable, {
        error: null,
        loading: false,
        allConnections: [recoveredConn],
        visibleConnections: [recoveredConn],
        readsById: new Map([[recoveredConn.psp.id, recoveredRead]]),
        readsLoading: false,
        canUpdate: true,
        canReadMetrics: true,
        metricsError: null,
        chargesError: null,
        volumeError: null,
        chargesLoading: false,
        volumeLoading: false,
        chargesByPSP: new Map(),
        volumeByPSP: new Map(),
        now,
        onRead: () => {},
      })
    )
    assert.equal(
      recoveredHtml.includes('data-testid="read-failure"'),
      false,
      "read-failure must clear once failure is resolved"
    )
    assert.ok(recoveredHtml.includes("Catching up"))
  })
})
