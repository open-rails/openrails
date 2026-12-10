import assert from "node:assert/strict"
import path from "node:path"
import { after, before, describe, it } from "node:test"
import React from "react"
import { renderToStaticMarkup } from "react-dom/server"
import { createServer } from "vite"

const root = path.resolve(import.meta.dirname, "..")

let ssr
let findIncompletePSPs
let collectedPausedReason
let collectedRevenue
let ForecastViz

before(async () => {
  ssr = await createServer({
    root,
    configFile: path.join(root, "vite.config.ts"),
    logLevel: "silent",
    server: { middlewareMode: true },
    appType: "custom",
  })
  ;({ findIncompletePSPs } = await ssr.ssrLoadModule(
    "/src/admin/pages/dashboard/data-completeness-banner.tsx"
  ))
  ;({ collectedPausedReason, collectedRevenue } = await ssr.ssrLoadModule(
    "/src/admin/pages/dashboard/lib.ts"
  ))
  ;({ ForecastViz } = await ssr.ssrLoadModule(
    "/src/admin/pages/dashboard/viz/kpi.tsx"
  ))
})

after(async () => {
  await ssr?.close()
})

describe("Dashboard metrics & UX fixes (#1713)", () => {
  it("computes DataCompletenessBanner share from active_subscriptions instead of open_obligations", () => {
    const connections = [
      {
        psp: {
          id: "psp_mobius",
          key: "mobius",
          rail: "nmi",
          environment: "live",
          archived: false,
          open_obligations: 2000,
          freshness: {
            current: true,
            known_through: "2026-12-10T17:00:00Z",
            awaiting: [],
          },
        },
        active_subscriptions: 1618,
      },
      {
        psp: {
          id: "psp_ccbill",
          key: "ccbill",
          rail: "ccbill",
          environment: "live",
          archived: false,
          open_obligations: 259,
          freshness: {
            current: false,
            known_through: null,
            awaiting: [],
          },
        },
        active_subscriptions: 240,
      },
    ]
    const payments = {
      columns: [
        { name: "psp", kind: "dimension" },
        { name: "payments", kind: "measure", unit: "count" },
      ],
      rows: [["psp_mobius", 5000]],
    }
    const incomplete = findIncompletePSPs(connections, payments)
    assert.equal(incomplete.length, 1)
    assert.equal(incomplete[0].key, "ccbill")
    assert.equal(incomplete[0].subscriptions, 240)
    // 240 / (1618 + 240) = 12.92% -> 13% (not 259 / 2259 = 11%).
    assert.equal(incomplete[0].sharePct, 13)
  })

  it("explains paused forecast comparison when collected baseline is stale", () => {
    const staleCollected = {
      range: { from: "2026-11-10T00:00:00Z", to: "2026-12-10T00:00:00Z" },
      columns: [{ name: "cash", kind: "measure", unit: "money" }],
      rows: [["4000.00"]],
      known_through: "2026-12-10T17:31:44Z",
      freshness: [
        {
          psp_id: "psp_mobius",
          key: "mobius",
          rail: "nmi",
          current: false,
          has_data: true,
          known_through: "2026-12-10T17:31:44Z",
        },
      ],
    }
    assert.equal(collectedRevenue(staleCollected), null)
    assert.equal(
      collectedPausedReason(staleCollected),
      "Comparison paused while mobius catches up"
    )

    const stubRegistry = { direction: () => "up_is_good" }
    const renewalResult = {
      range: { from: "2026-12-10T00:00:00Z", to: "2027-01-09T00:00:00Z" },
      columns: [
        { name: "expected_renewal_revenue", kind: "measure", unit: "money" },
      ],
      rows: [["5200.00"]],
    }
    const pausedHtml = renderToStaticMarkup(
      React.createElement(ForecastViz, {
        result: renewalResult,
        collected: staleCollected,
        compareWhen: "in renewals collected last 30 days",
        currency: "USD",
        registry: stubRegistry,
      })
    )
    assert.ok(pausedHtml.includes("data-forecast-compare-paused"))
    assert.ok(pausedHtml.includes("Comparison paused while mobius catches up"))

    const disabledHtml = renderToStaticMarkup(
      React.createElement(ForecastViz, {
        result: renewalResult,
        collected: staleCollected,
        compareWhen: null,
        currency: "USD",
        registry: stubRegistry,
      })
    )
    assert.equal(disabledHtml.includes("data-forecast-compare-paused"), false)
  })
})
