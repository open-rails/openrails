import assert from "node:assert/strict"
import path from "node:path"
import { after, before, describe, it } from "node:test"
import React from "react"
import { renderToStaticMarkup } from "react-dom/server"
import { createServer } from "vite"

const root = path.resolve(import.meta.dirname, "..")

let ssr
let clientMod
let PciComplianceSection
let OutboundIPsSection
let RateLimitsSection
let CaptchaSection
let CardVaultSection
let HyperSwitchSection

before(async () => {
  ssr = await createServer({
    root,
    configFile: path.join(root, "vite.config.ts"),
    logLevel: "silent",
    server: { middlewareMode: true },
    appType: "custom",
    ssr: {
      noExternal: ["@openrails/billing-ui", /^@base-ui\//, /^@hugeicons\//],
    },
  })
  clientMod = await ssr.ssrLoadModule("/src/lib/deployment-config.ts")
  ;({ PciComplianceSection } = await ssr.ssrLoadModule(
    "/src/pages/deployment-settings/pci-section.tsx"
  ))
  ;({ OutboundIPsSection } = await ssr.ssrLoadModule(
    "/src/pages/deployment-settings/outbound-ips-section.tsx"
  ))
  ;({ RateLimitsSection } = await ssr.ssrLoadModule(
    "/src/pages/deployment-settings/rate-limits-section.tsx"
  ))
  ;({ CaptchaSection } = await ssr.ssrLoadModule(
    "/src/pages/deployment-settings/captcha-section.tsx"
  ))
  ;({ CardVaultSection, HyperSwitchSection } = await ssr.ssrLoadModule(
    "/src/pages/deployment-settings/platform-sections.tsx"
  ))
})

after(async () => {
  await ssr?.close()
})

const baseState = {
  writable: true,
  revision: 3,
  locks: {},
  vault_shadowed: {},
  effective: {
    pci_compliance: "saq_a",
    outbound_ips: ["203.0.113.10"],
    rate_limits: {
      purchase: { requests_per_minute: 60 },
      payment: { requests_per_minute: 30 },
      subscribe: { requests_per_minute: 20 },
      webhook: { requests_per_minute: 300 },
    },
    captcha: {
      enabled: true,
      provider: "turnstile",
      site_key: "site_1",
      secret_key_set: true,
    },
    card_vault: {
      tenant_id: "tenant_1",
      kv_mount: "secret",
    },
    hyperswitch: {
      api_base_url: "https://hs.example.test",
      sdk_url: "https://hs.example.test/sdk.js",
    },
    solana_rebilling_armed: false,
    solana: { crankers: [] },
  },
}

function isButtonDisabled(html, testId) {
  const marker = `data-testid="${testId}"`
  const idx = html.indexOf(marker)
  assert.ok(idx >= 0, `expected ${testId} in rendered HTML`)
  const tagStart = html.lastIndexOf("<button", idx)
  const tagEnd = html.indexOf(">", idx)
  const tag = html.slice(tagStart, tagEnd + 1)
  return /\bdisabled\b/.test(tag)
}

describe("Deployment Settings pristine Save button state", () => {
  it("disables Save buttons when drafts are pristine and enables each when dirty", () => {
    const noop = () => {}
    const pristineDrafts = clientMod.draftsFromState(baseState)
    const renderAll = (drafts) => {
      const props = {
        state: baseState,
        drafts,
        setDrafts: noop,
        canEdit: true,
        busySection: null,
        onRunPatch: async () => false,
      }
      return renderToStaticMarkup(
        React.createElement(
          React.Fragment,
          null,
          React.createElement(PciComplianceSection, {
            ...props,
            onSaveNotice: noop,
            onClearSaveError: noop,
            onReloadConfig: noop,
            onDialogOpenChange: noop,
          }),
          React.createElement(OutboundIPsSection, props),
          React.createElement(RateLimitsSection, {
            ...props,
            onValidationError: noop,
            onSaveNotice: noop,
          }),
          React.createElement(CaptchaSection, props),
          React.createElement(CardVaultSection, props),
          React.createElement(HyperSwitchSection, props)
        )
      )
    }

    const pristineHtml = renderAll(pristineDrafts)
    for (const testId of [
      "save-pci-btn",
      "save-outbound-ips-btn",
      "save-rate-limits-btn",
      "save-captcha-btn",
      "save-card-vault-btn",
      "save-hyperswitch-btn",
    ]) {
      assert.equal(
        isButtonDisabled(pristineHtml, testId),
        true,
        `${testId} must be disabled when pristine`
      )
    }

    const dirtyHtml = renderAll({
      ...pristineDrafts,
      pciCompliance: "saq_d",
      outboundIPs: "203.0.113.10\n198.51.100.1",
      rateLimits: { ...pristineDrafts.rateLimits, purchase: "120" },
      captchaSiteKey: "site_2",
      cardVaultTenantId: "tenant_2",
      hsApiBaseUrl: "https://hs2.example.test",
    })
    for (const testId of [
      "save-pci-btn",
      "save-outbound-ips-btn",
      "save-rate-limits-btn",
      "save-captcha-btn",
      "save-card-vault-btn",
      "save-hyperswitch-btn",
    ]) {
      assert.equal(
        isButtonDisabled(dirtyHtml, testId),
        false,
        `${testId} must be enabled when dirty`
      )
    }
  })
})
