import assert from "node:assert/strict"
import path from "node:path"
import { after, before, describe, it } from "node:test"
import { createServer } from "vite"

const root = path.resolve(import.meta.dirname, "../../../..")

let ssr
let healthModel
let dashLib

before(async () => {
  ssr = await createServer({
    root,
    configFile: path.join(root, "vite.config.ts"),
    logLevel: "silent",
    server: { middlewareMode: true },
    appType: "custom",
  })
  healthModel = await ssr.ssrLoadModule("/src/admin/pages/payments/health-model.ts")
  dashLib = await ssr.ssrLoadModule("/src/admin/pages/dashboard/lib.ts")
})

after(async () => {
  await ssr?.close()
})

describe("Payment Health model fixes", () => {
  it("passes psp filter to buyers (outcomes) and card_testers queries", () => {
    const scope = { owner: "", psp: { id: "psp_mobius" }, last: "30d" }
    const risk = healthModel.riskQueries(scope)
    assert.deepEqual(risk.cardTesters.filters, { psp: ["psp_mobius"] })

    const friction = healthModel.checkoutFrictionQueries(scope)
    assert.deepEqual(friction.outcomes.filters, { psp: ["psp_mobius"] })
    assert.deepEqual(friction.failuresByCause.filters, { psp: ["psp_mobius"] })
  })

  it("never coerces freshness-nulled counts to 0 in reasons, checks, or checkout outcomes", () => {
    const undatedFreshness = [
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
    ]

    // 1. Decline reasons: 25+ codes all nulled by freshness -> returns [] and isResultHeld=true.
    const reasonsRes = {
      range: { from: "2026-11-11T00:00:00Z", to: "2026-12-11T00:00:00Z" },
      known_through: null,
      freshness: undatedFreshness,
      columns: [
        { name: "decline_cause", kind: "dimension" },
        { name: "reason", kind: "dimension" },
        { name: "response_code", kind: "dimension" },
        { name: "attempts", kind: "measure", unit: "count" },
      ],
      rows: [
        ["issuer", "do_not_honor", "200", null],
        ["customer", "insufficient_funds", "201", null],
      ],
      compare_rows: [
        ["issuer", "do_not_honor", "200", null],
        ["customer", "insufficient_funds", "201", null],
      ],
    }
    assert.equal(healthModel.isResultHeld(reasonsRes), true)
    assert.deepEqual(healthModel.reasonGroups(reasonsRes), [])

    // 2. AVS/CVV checks: nulled rows -> returns [] and isResultHeld=true.
    const checksRes = {
      range: { from: "2026-11-11T00:00:00Z", to: "2026-12-11T00:00:00Z" },
      known_through: null,
      freshness: undatedFreshness,
      columns: [
        { name: "avs_result", kind: "dimension" },
        { name: "outcome", kind: "dimension" },
        { name: "attempts", kind: "measure", unit: "count" },
      ],
      rows: [
        ["Y", "approved", null],
        ["N", "declined", null],
      ],
    }
    assert.equal(healthModel.isResultHeld(checksRes, "attempts"), true)
    assert.deepEqual(healthModel.checkRows(checksRes), [])

    // 3. Checkout outcomes: nulled buyers -> held=true, total=null (never 0).
    const buyersRes = {
      range: { from: "2026-11-11T00:00:00Z", to: "2026-12-11T00:00:00Z" },
      known_through: null,
      freshness: undatedFreshness,
      columns: [
        { name: "checkout_outcome", kind: "dimension" },
        { name: "buyers", kind: "measure", unit: "count" },
      ],
      rows: [
        ["paid_first_try", null],
        ["lost", null],
      ],
    }
    const summary = healthModel.checkoutOutcomeSummary(buyersRes)
    assert.equal(summary.held, true)
    assert.equal(summary.total, null)
    assert.deepEqual(summary.rows, [])

    // 4. Compare rows null -> ReasonRow.previous stays null (not coerced to 0).
    const knownWithNullCompare = {
      ...reasonsRes,
      known_through: "2026-12-10T00:00:00Z",
      rows: [["issuer", "do_not_honor", "200", 12]],
      compare_rows: [["issuer", "do_not_honor", "200", null]],
    }
    const groups = healthModel.reasonGroups(knownWithNullCompare)
    assert.equal(groups.length, 1)
    assert.equal(groups[0].rows[0].count, 12)
    assert.equal(groups[0].rows[0].previous, null)
  })

  it("links Missed rebills to failed rebills rather than all rebills", () => {
    const scope = { owner: "", psp: { id: "psp_mobius" }, last: "30d" }
    const url = healthModel.listURL(
      "cycles",
      { first_outcome: ["missed"] },
      scope,
      { from: "2026-11-11T00:00:00Z", to: "2026-12-11T00:00:00Z" }
    )
    const params = new URL(url, "https://example.test").searchParams
    assert.equal(params.get("kind"), "rebill")
    assert.equal(params.get("tab"), "failed")
    assert.equal(params.get("outcome"), "declined,refused,error")
    assert.equal(params.get("psp_id"), "psp_mobius")
  })

  it("humanizes snake_case decline codes and owner legend labels", () => {
    assert.equal(
      healthModel.humanizeCode("insufficient_funds"),
      "Insufficient funds"
    )
    assert.equal(healthModel.humanizeCode("do_not_honor"), "Do not honor")
    assert.equal(healthModel.humanizeCode("cvv_mismatch"), "CVV mismatch")
    assert.equal(healthModel.humanizeCode("Y"), "Y")
    assert.equal(healthModel.declineCauseLabel("issuer"), "Issuer")
    assert.equal(
      healthModel.declineCauseLabel("processing"),
      "Processing error"
    )

    // Owner legend labels in dashboard/lib.ts
    assert.equal(dashLib.dimValueLabel("owner", "nmi_schedule"), "NMI-owned")
    assert.equal(dashLib.dimValueLabel("owner", "engine"), "OpenRails-owned")
    assert.equal(dashLib.dimValueLabel("owner", "provider"), "Provider-owned")
    assert.equal(dashLib.dimValueLabel("owner", "none"), "No subscription")
  })

  it("scopes undatedPSPs and isResultHeld to the selected PSP and handles partial-PSP bounds (#1733, #1728)", () => {
    const mixedFreshness = [
      {
        psp_id: "psp_mobius",
        key: "mobius",
        rail: "nmi",
        current: true,
        has_data: true,
        known_through: "2026-12-11T00:00:00Z",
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
    ]

    const emptyMobiusPanel = {
      range: { from: "2026-11-11T00:00:00Z", to: "2026-12-11T00:00:00Z" },
      known_through: null,
      freshness: mixedFreshness,
      columns: [
        { name: "miss_reason", kind: "dimension" },
        { name: "psp", kind: "dimension" },
        { name: "rebills", kind: "measure", unit: "count" },
      ],
      rows: [],
    }

    // Filtered to mobius: empty panel is genuinely empty, NEVER held by undated ccbill.
    assert.deepEqual(dashLib.undatedPSPs(emptyMobiusPanel, "psp_mobius"), [])
    assert.equal(
      healthModel.isResultHeld(emptyMobiusPanel, undefined, "psp_mobius"),
      false
    )
    assert.deepEqual(
      dashLib.partialExcludedPSPs(emptyMobiusPanel, "psp_mobius"),
      []
    )

    // Filtered to ccbill alone: 0 synced PSPs in scope -> held!
    assert.deepEqual(dashLib.undatedPSPs(emptyMobiusPanel, "psp_ccbill"), [
      "ccbill",
    ])
    assert.equal(
      healthModel.isResultHeld(emptyMobiusPanel, undefined, "psp_ccbill"),
      true
    )

    // All PSPs with mobius synced + ccbill undated: NOT held, partial excludes ccbill.
    assert.equal(healthModel.isResultHeld(emptyMobiusPanel), false)
    assert.deepEqual(dashLib.partialExcludedPSPs(emptyMobiusPanel), ["ccbill"])

    // Zero synced PSPs: partialExcludedPSPs is [] and empty result stays held.
    const zeroSyncedEmpty = {
      ...emptyMobiusPanel,
      freshness: [mixedFreshness[1]],
    }
    assert.deepEqual(dashLib.partialExcludedPSPs(zeroSyncedEmpty), [])
    assert.equal(healthModel.isResultHeld(zeroSyncedEmpty), true)

    // checkoutOutcomeSummary also respects pspId on empty mobius result.
    const emptyBuyers = {
      range: { from: "2026-11-11T00:00:00Z", to: "2026-12-11T00:00:00Z" },
      known_through: null,
      freshness: mixedFreshness,
      columns: [
        { name: "checkout_outcome", kind: "dimension" },
        { name: "buyers", kind: "measure", unit: "count" },
      ],
      rows: [],
    }
    assert.equal(
      healthModel.checkoutOutcomeSummary(emptyBuyers, "psp_mobius").held,
      false
    )
    assert.equal(
      healthModel.checkoutOutcomeSummary(emptyBuyers, "psp_ccbill").held,
      true
    )
  })

  it("clamps near-zero pp deltas, gates processing error border, and provides AVS/CVV/gateway/KPI labels (#1742)", () => {
    const procTile = healthModel.TILES.find(
      (t) => t.id === "processing-error-rate"
    )
    const refusalTile = healthModel.TILES.find(
      (t) => t.id === "merchant-refusal-rate"
    )
    assert.ok(procTile?.info)
    assert.ok(refusalTile?.info)
    assert.ok(
      healthModel.TILES.find((t) => t.id === "first-try-rebill")?.info?.includes(
        "Renewals paid"
      )
    )
    assert.ok(
      healthModel.TILES.find((t) => t.id === "rebill-rate")?.info?.includes(
        "First-try rebill approval"
      )
    )

    // Near-zero ratio deltas clamp to "No change vs previous period" and worse=false.
    const nearZeroDown = {
      value: 0.0005,
      unit: "ratio",
      change: -0.0001,
      worse: false,
    }
    assert.equal(healthModel.isSignificantChange(nearZeroDown), false)
    assert.equal(
      healthModel.formatChange(nearZeroDown),
      "No change vs previous period"
    )
    assert.equal(healthModel.formatChange(nearZeroDown).includes("-0.0"), false)

    const nearZeroUp = {
      value: 0.0005,
      unit: "ratio",
      change: 0.0002,
      worse: false,
    }
    assert.equal(healthModel.isSignificantChange(nearZeroUp), false)
    assert.equal(
      healthModel.formatChange(nearZeroUp),
      "No change vs previous period"
    )
    assert.equal(healthModel.formatChange(nearZeroUp).includes("+0.0"), false)

    const tileValTinyRise = healthModel.tileValue(
      {
        range: { from: "2026-11-12T00:00:00Z", to: "2026-12-12T00:00:00Z" },
        columns: [
          { name: "processing_error_rate", kind: "measure", unit: "ratio" },
        ],
        rows: [[0.0005]],
        compare_rows: [[0.0003]],
      },
      procTile
    )
    assert.equal(tileValTinyRise.worse, false)
    assert.equal(
      healthModel.formatChange(tileValTinyRise),
      "No change vs previous period"
    )

    // Significant ratio delta still formats cleanly with pp.
    const sigRise = { value: 0.025, unit: "ratio", change: 0.012, worse: true }
    assert.equal(healthModel.isSignificantChange(sigRise), true)
    assert.equal(
      healthModel.formatChange(sigRise),
      "+1.2 pp vs previous period"
    )

    // Processing error alert tone: neutral at 0.05%, warn at 0.5%, error at >= 1%.
    assert.equal(healthModel.tileAlertTone(procTile, 0.0005), null)
    assert.equal(healthModel.tileAlertTone(procTile, 0.005), "warn")
    assert.equal(healthModel.tileAlertTone(procTile, 0.012), "error")
    assert.equal(healthModel.tileAlertTone(refusalTile, 0.004), null)
    assert.equal(healthModel.tileAlertTone(refusalTile, 0.015), "warn")

    // AVS & CVV human meanings.
    assert.equal(
      healthModel.checkCodeMeaning("avs_result", "Z"),
      "ZIP matches (address no match)"
    )
    assert.equal(
      healthModel.checkCodeMeaning("avs_result", "Y"),
      "Address + ZIP match"
    )
    assert.equal(
      healthModel.checkCodeMeaning("avs_result", "N"),
      "Neither address nor ZIP matches"
    )
    assert.equal(healthModel.checkCodeMeaning("cvv_result", "M"), "Match")
    assert.equal(healthModel.checkCodeMeaning("cvv_result", "N"), "No match")
    assert.equal(
      healthModel.checkCodeMeaning("cvv_result", "P"),
      "Not processed"
    )

    // Gateway response code descriptions distinguish rows sharing a normalized reason.
    assert.equal(
      healthModel.gatewayCodeLabel("225"),
      "Invalid card security code"
    )
    assert.equal(healthModel.gatewayCodeLabel("201"), "Do not honor")
    assert.equal(
      healthModel.gatewayCodeLabel("222"),
      "No card number on file with issuer"
    )
    assert.equal(healthModel.gatewayCodeLabel("202"), "Insufficient funds")
    assert.equal(healthModel.gatewayCodeLabel("440"), "Processor format error")

    // Distinct labels when generic gateway codes (201 Do not honor) are refined
    // via CVV/AVS mismatch evidence alongside direct codes (225).
    assert.deepEqual(healthModel.declineReasonLabel("incorrect_cvc", "225"), {
      label: "Incorrect CVC",
      title: "incorrect_cvc",
    })
    assert.equal(
      healthModel.declineReasonLabel("incorrect_cvc", "201").label,
      "Incorrect CVC (CVV mismatch)"
    )
    assert.equal(
      healthModel.declineReasonLabel("incorrect_zip", "201").label,
      "Incorrect ZIP (AVS mismatch)"
    )
    assert.equal(
      healthModel.declineReasonLabel("do_not_honor", "201").label,
      "Do not honor"
    )
  })
})
