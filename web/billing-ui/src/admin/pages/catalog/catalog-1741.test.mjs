import assert from "node:assert/strict"
import { describe, it } from "node:test"
import { createServer } from "vite"
import path from "node:path"
import { fileURLToPath } from "node:url"

const here = path.dirname(fileURLToPath(import.meta.url))
const root = path.resolve(here, "../../../..")

describe("catalog price subscriber summary formatting (#1741)", () => {
  it("formats active, past due, MRR, empty, and archived rollups", async () => {
    const ssr = await createServer({
      root,
      configFile: path.join(root, "vite.config.ts"),
      server: { middlewareMode: true, hmr: false },
      appType: "custom",
      logLevel: "error",
    })
    try {
      const mod = await ssr.ssrLoadModule(
        "/src/admin/pages/catalog/price-format.ts"
      )

      const populated = mod.formatPriceSubscribers({
        currency: "USD",
        subscribers: { active: 2601, past_due: 421, mrr: "59823" },
      })
      assert.equal(populated.active, 2601)
      assert.equal(populated.pastDue, 421)
      assert.equal(populated.total, 3022)
      assert.ok(populated.inlineText.includes("2,601 active"))
      assert.ok(populated.inlineText.includes("421 past due"))
      assert.ok(populated.inlineText.includes("$59,823.00/mo"))

      const empty = mod.formatPriceSubscribers({
        currency: "USD",
        subscribers: { active: 0, past_due: 0, mrr: "0" },
      })
      assert.equal(empty.total, 0)
      assert.equal(empty.mrrText, null)
      assert.equal(empty.inlineText, "0 subscribers")

      const missing = mod.formatPriceSubscribers({ currency: "USD" })
      assert.equal(missing, null)

      const sum = mod.sumPriceSubscribers([
        { subscribers: { active: 100, past_due: 12, mrr: "1900" } },
        { subscribers: { active: 2601, past_due: 421, mrr: "59823" } },
      ])
      assert.deepEqual(sum, { active: 2701, pastDue: 433, total: 3134 })
    } finally {
      await ssr.close()
    }
  })
})
