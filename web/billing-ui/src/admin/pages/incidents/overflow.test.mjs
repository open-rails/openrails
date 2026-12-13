import assert from "node:assert/strict"
import path from "node:path"
import { after, before, describe, it } from "node:test"
import React from "react"
import { renderToStaticMarkup } from "react-dom/server"
import { createServer } from "vite"

const root = path.resolve(import.meta.dirname, "../../../..")

let ssr
let indexMod
let detailMod

before(async () => {
  ssr = await createServer({
    root,
    configFile: path.join(root, "vite.config.ts"),
    logLevel: "silent",
    server: { middlewareMode: true },
    appType: "custom",
  })
  indexMod = await ssr.ssrLoadModule("/src/admin/pages/incidents/index.tsx")
  detailMod = await ssr.ssrLoadModule("/src/admin/pages/incidents/detail.tsx")
})

after(async () => {
  await ssr?.close()
})

describe("Incident items_dropped overflow UI", () => {
  it("renders plain affected count when items_dropped is 0", () => {
    const html = renderToStaticMarkup(
      React.createElement(indexMod.IncidentAffectedCount, {
        openItems: 42,
        itemsDropped: 0,
      })
    )
    assert.equal(html, "42")
    assert.ok(!html.includes("dropped"))
  })

  it("renders prominent warning pill and tooltip when items_dropped > 0", () => {
    const html = renderToStaticMarkup(
      React.createElement(indexMod.IncidentAffectedCount, {
        openItems: 10000,
        itemsDropped: 1234,
      })
    )
    assert.ok(html.includes('data-testid="incident-affected-overflow"'))
    assert.ok(html.includes("10,000"))
    assert.ok(html.includes("(+1,234 dropped)"))
    assert.ok(
      html.includes(
        "1,234 additional items exceeded the 10,000-item display cap and were not stored"
      )
    )
  })

  it("omits detail overflow banner when items_dropped is 0", () => {
    const html = renderToStaticMarkup(
      React.createElement(detailMod.IncidentItemsOverflowBanner, {
        itemsDropped: 0,
      })
    )
    assert.equal(html, "")
  })

  it("renders prominent detail warning banner when items_dropped > 0", () => {
    const plural = renderToStaticMarkup(
      React.createElement(detailMod.IncidentItemsOverflowBanner, {
        itemsDropped: 2500,
      })
    )
    assert.ok(plural.includes('role="alert"'))
    assert.ok(plural.includes('data-testid="incident-items-dropped-banner"'))
    assert.ok(
      plural.includes(
        "2,500 additional items exceeded the 10,000-item display cap and were not stored."
      )
    )

    const singular = renderToStaticMarkup(
      React.createElement(detailMod.IncidentItemsOverflowBanner, {
        itemsDropped: 1,
      })
    )
    assert.ok(
      singular.includes(
        "1 additional item exceeded the 10,000-item display cap and was not stored."
      )
    )
  })
})
