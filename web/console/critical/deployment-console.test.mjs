import assert from "node:assert/strict"
import { createRequire } from "node:module"
import path from "node:path"
import { after, before, describe, it } from "node:test"
import React from "react"
import { renderToStaticMarkup } from "react-dom/server"
import { MemoryRouter } from "react-router-dom"
import { createServer } from "vite"

const root = path.resolve(import.meta.dirname, "..")
const billingUiRequire = createRequire(
  path.resolve(root, "../billing-ui/package.json")
)
const BillingAdminReact = billingUiRequire("react")
const { renderToStaticMarkup: renderBillingAdminMarkup } =
  billingUiRequire("react-dom/server")

let ssr
let AdminShell
let EnvironmentToggle
let selectDefaultMerchant
let switcherMerchantEntries
let scopeMod
let clientMod
let DeploymentSettingsPage
let LockIndicator
let SecretInput
let SaqDConfirmDialog
let RemoveCrankerConfirmDialog
let DeploymentErrorAlert
let PciComplianceSection
let OutboundIPsSection
let RateLimitsSection
let CaptchaSection
let CardVaultSection
let HyperSwitchSection
let SolanaCrankersSection
let ManualCrankerCredentialField
let DeploymentHistoryPanel
let DeploymentExportPanel
let DeploymentMerchantsPage
let SetupMerchantPage
let ConsoleFrame

const baseConfigState = {
  writable: true,
  revision: 4,
  updated_at: "2026-12-06T20:00:00Z",
  vault_path: "secret/data/openrails/deployment",
  effective: {
    pci_compliance: "saq_a",
    rate_limits: {
      purchase: { requests_per_minute: 60 },
      payment: { requests_per_minute: 30 },
      subscribe: { requests_per_minute: 20 },
      webhook: { requests_per_minute: 300 },
    },
    captcha: {
      provider: "turnstile",
      site_key: "0x4AAAAAAA_test",
      secret_key_set: true,
      enabled: true,
    },
    card_vault: {
      tenant_id: "tenant_1",
      kv_mount: "cards",
    },
    hyperswitch: {
      api_base_url: "https://hs.example.test",
      sdk_url: "https://hs.example.test/sdk.js",
    },
    solana: {
      crankers: [],
    },
    solana_rebilling_armed: false,
    vault_transit_available: true,
  },
  locks: {
    "rate_limits.webhook": {
      source: "env",
      hint: "Unset RATE_LIMITS_WEBHOOK and restart",
    },
    captcha: {
      source: "config_file",
      hint: "Remove captcha from config.yaml and restart",
    },
    card_vault: {
      source: "secret_file",
      hint: "Remove the CARD_VAULT_* secret file and restart",
    },
  },
  vault_shadowed: {
    captcha: true,
  },
  audit: {
    actor: "usr_root_1",
    actor_label: "ops@example.test",
    source: "console",
    reason: "Initial rollout",
    request_id: "req_123",
  },
}

const sampleHistory = {
  metadata_degraded: true,
  has_more: false,
  next_cursor: null,
  data: [
    {
      revision: 4,
      created_at: "2026-12-06T20:00:00Z",
      audit: {
        actor_label: "ops@example.test",
        source: "console",
        reason: "Rotate captcha secret and bump purchase rate limit",
      },
      changes: [
        {
          field: "rate_limits.purchase.requests_per_minute",
          before: 30,
          after: 60,
        },
        {
          field: "captcha.secret_key",
          status: "changed",
        },
      ],
    },
  ],
}

const sampleExportYaml = `# OpenRails effective deployment runtime configuration
# Vault path: secret/data/openrails/deployment (revision 4)
# Secrets are omitted from export; manage them in Vault or secret files.

pci_compliance: saq_a # source: default
`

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
  ;({
    AdminShell,
    EnvironmentToggle,
    SecretInput,
    selectDefaultMerchant,
    switcherMerchantEntries,
  } = await import("../../billing-ui/dist/admin.js"))
  scopeMod = await ssr.ssrLoadModule("/src/lib/scope.ts")
  clientMod = await ssr.ssrLoadModule("/src/lib/deployment-config.ts")
  ;({
    DeploymentSettingsPage,
    LockIndicator,
    SaqDConfirmDialog,
    RemoveCrankerConfirmDialog,
    DeploymentErrorAlert,
  } = await ssr.ssrLoadModule("/src/pages/deployment-settings.tsx"))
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
  ;({ SolanaCrankersSection, ManualCrankerCredentialField } =
    await ssr.ssrLoadModule(
      "/src/pages/deployment-settings/solana-crankers-section.tsx"
    ))
  ;({ DeploymentHistoryPanel } = await ssr.ssrLoadModule(
    "/src/pages/deployment-settings/history-tab.tsx"
  ))
  ;({ DeploymentExportPanel } = await ssr.ssrLoadModule(
    "/src/pages/deployment-settings/export-tab.tsx"
  ))
  ;({ DeploymentMerchantsPage } = await ssr.ssrLoadModule(
    "/src/pages/deployment-merchants.tsx"
  ))
  ;({ SetupMerchantPage } = await ssr.ssrLoadModule(
    "/src/pages/setup-merchant.tsx"
  ))
  ;({ ConsoleFrame } = await ssr.ssrLoadModule("/src/frame.tsx"))
})

after(async () => {
  await ssr?.close()
})

describe("console deployment scope switcher and navigation", () => {
  it("shows Deployment option for root operators (even with 0 merchants) and hides it from merchant-only users", () => {
    assert.equal(scopeMod.canUseDeploymentScope(true, "update"), true)
    assert.equal(scopeMod.canUseDeploymentScope(true, "none"), true)
    assert.equal(scopeMod.canUseDeploymentScope(false, "read"), true)
    assert.equal(scopeMod.canUseDeploymentScope(false, "none"), false)

    // 0-merchant deployment resolves cleanly to Deployment scope for root operators.
    assert.equal(
      scopeMod.resolveActiveScope({
        pathname: "/",
        preferred: "merchant",
        hasDeploymentScope: true,
        merchantCount: 0,
      }),
      "deployment"
    )
    assert.equal(
      scopeMod.defaultDeploymentPath({
        root: true,
        operators: true,
        deploymentConfig: "update",
      }),
      "/deployment/settings"
    )

    // Merchant-only user can never enter Deployment scope even on a /deployment path.
    assert.equal(
      scopeMod.resolveActiveScope({
        pathname: "/deployment/settings",
        preferred: "deployment",
        hasDeploymentScope: false,
        merchantCount: 1,
      }),
      "merchant"
    )

    // Root operator in Deployment scope sees Settings, Operators, Incidents, Merchants (zero billing or telemetry nav, works with 0 merchants).
    const deploymentSections = scopeMod.buildDeploymentSections({
      root: true,
      operators: true,
      deploymentConfig: "update",
      deploymentIncidents: "read",
    })
    assert.equal(deploymentSections.length, 1)
    assert.equal(deploymentSections[0].label, "Deployment")
    const depHrefs = deploymentSections[0].items.map((item) => item.href)
    assert.deepEqual(depHrefs, [
      "/admin/deployment/settings",
      "/admin/deployment/operators",
      "/admin/deployment/ops/incidents",
      "/admin/deployment/merchants",
    ])
    // The deployment's incidents need root configuration access, not deployment configuration access.
    assert.equal(
      scopeMod
        .buildDeploymentSections({
          root: true,
          operators: true,
          deploymentConfig: "update",
          deploymentIncidents: "none",
        })[0]
        .items.some((item) => item.href.includes("/incidents")),
      false
    )
    assert.equal(
      depHrefs.some((href) => href.includes("/telemetry")),
      false,
      "Deployment sidebar must not expose removed Telemetry route"
    )
    assert.equal(
      scopeMod.isDeploymentPath("/merchants/new"),
      false,
      "Removed /merchants/new route must not be treated as a deployment path"
    )
    assert.equal(
      depHrefs.some((href) => href.includes("/billing")),
      false,
      "Deployment sidebar must contain zero billing nav"
    )

    const deploymentShellHtml = renderBillingAdminMarkup(
      BillingAdminReact.createElement(
        AdminShell,
        {
          navigation: {
            pathname: "/admin/deployment/settings",
            search: "",
            navigate: () => {},
          },
          deployment: {
            active: true,
            detail: "Server-wide",
            onSelect: () => {},
          },
          merchants: [],
          sections: deploymentSections,
        },
        BillingAdminReact.createElement(
          "div",
          null,
          "Zero-merchant deployment body"
        )
      )
    )
    assert.ok(deploymentShellHtml.includes('data-scope="deployment"'))
    assert.ok(deploymentShellHtml.includes("Deployment"))
    assert.ok(deploymentShellHtml.includes("/admin/deployment/settings"))
    assert.ok(deploymentShellHtml.includes("/admin/deployment/operators"))
    assert.ok(deploymentShellHtml.includes("/admin/deployment/merchants"))

    // Merchant sidebar shows strictly Billing + Team + Settings with zero Server/Deployment section.
    const teamSection = {
      label: "Team",
      items: [
        { title: "People", href: "/admin/access/members" },
        { title: "API keys", href: "/admin/access/keys" },
        { title: "Signing keys", href: "/admin/access/applications" },
      ],
    }
    const billingNav = {
      items: [{ title: "Overview", href: "/admin/billing" }],
      settings: { title: "Settings", href: "/admin/billing/settings" },
    }
    const merchantSections = scopeMod.buildMerchantSections(
      teamSection,
      billingNav
    )
    const sectionLabels = merchantSections.map((s) => s.label)
    assert.deepEqual(sectionLabels, ["Billing", "Team", "Settings"])
    assert.equal(
      sectionLabels.includes("Server"),
      false,
      "Merchant sidebar must have zero Server section"
    )
    assert.equal(
      sectionLabels.includes("Deployment"),
      false,
      "Merchant sidebar must have zero Deployment section"
    )

    const merchantShellHtml = renderBillingAdminMarkup(
      BillingAdminReact.createElement(
        AdminShell,
        {
          navigation: {
            pathname: "/admin/billing",
            search: "",
            navigate: () => {},
          },
          merchant: {
            id: "m_1",
            slug: "doujins",
            display_name: "Doujins",
            role: "owner",
          },
          merchants: [
            {
              id: "m_1",
              slug: "doujins",
              display_name: "Doujins",
              role: "owner",
            },
          ],
          sections: merchantSections,
        },
        BillingAdminReact.createElement("div", null, "Merchant body")
      )
    )
    assert.equal(
      merchantShellHtml.includes('data-scope="deployment"'),
      false,
      "Merchant-only user must not see Deployment scope active"
    )
    assert.equal(
      merchantShellHtml.includes("Server-wide"),
      false,
      "Merchant-only user must not see Deployment scope option"
    )
    assert.equal(merchantShellHtml.includes("Server operators"), false)
    assert.ok(merchantShellHtml.includes("/admin/access/members"))
    assert.ok(merchantShellHtml.includes("/admin/access/keys"))
    assert.ok(merchantShellHtml.includes("/admin/access/applications"))
  })

  it("renders DeploymentMerchantsPage cleanly with 0 merchants and with existing merchants", () => {
    const emptyHtml = renderToStaticMarkup(
      React.createElement(
        MemoryRouter,
        null,
        React.createElement(DeploymentMerchantsPage, {
          merchants: [],
          root: true,
          onOpenMerchant: () => {},
        })
      )
    )
    assert.ok(emptyHtml.includes("No merchants yet"))
    assert.ok(
      emptyHtml.includes('href="/setup/merchant"') &&
        emptyHtml.includes("Create first merchant"),
      "DeploymentMerchantsPage must offer a first-run Create first merchant link to /setup/merchant when 0 merchants exist"
    )
    assert.equal(
      emptyHtml.includes("Add a merchant"),
      false,
      "DeploymentMerchantsPage must not render removed Add a merchant links"
    )
    assert.equal(
      emptyHtml.includes("/merchants/new"),
      false,
      "DeploymentMerchantsPage must not link to removed /merchants/new route"
    )

    const populatedHtml = renderToStaticMarkup(
      React.createElement(
        MemoryRouter,
        null,
        React.createElement(DeploymentMerchantsPage, {
          merchants: [
            {
              id: "m_1",
              slug: "doujins",
              display_name: "Doujins",
              role: "owner",
            },
          ],
          root: true,
          onOpenMerchant: () => {},
        })
      )
    )
    assert.ok(populatedHtml.includes("Doujins"))
    assert.ok(populatedHtml.includes("doujins"))
    assert.equal(populatedHtml.includes("Add a merchant"), false)
    assert.equal(populatedHtml.includes("/merchants/new"), false)
  })

  it("renders SetupMerchantPage for first-run setup and sets dark class on ConsoleFrame in dark mode", () => {
    const setupHtml = renderToStaticMarkup(
      React.createElement(
        MemoryRouter,
        null,
        React.createElement(SetupMerchantPage, {
          auth: { authFetch: async () => new Response("", { status: 200 }) },
          apiBaseURL: "https://example.test/v1",
          root: true,
          onCreated: () => {},
        })
      )
    )
    assert.ok(setupHtml.includes("Name your first merchant"))
    assert.ok(setupHtml.includes("Skip for now"))

    const lightFrameHtml = renderToStaticMarkup(
      React.createElement(
        ConsoleFrame,
        { theme: "light" },
        React.createElement("div", null, "body")
      )
    )
    assert.ok(lightFrameHtml.includes('class="console-shell"'))
    assert.ok(lightFrameHtml.includes('data-theme="light"'))

    const darkFrameHtml = renderToStaticMarkup(
      React.createElement(
        ConsoleFrame,
        { theme: "dark" },
        React.createElement("div", null, "body")
      )
    )
    assert.ok(darkFrameHtml.includes('class="console-shell dark"'))
    assert.ok(darkFrameHtml.includes('data-theme="dark"'))
  })
})

describe("deployment settings UI and API contract", () => {
  it("renders DeploymentSettingsPage without auto-invoking mutations and renders lock/shadowed badges and manual Generate cranker button", () => {
    const fetchCalls = []
    const stubAuth = {
      authFetch: async (url, init) => {
        fetchCalls.push({ url, method: init?.method ?? "GET" })
        return new Response(JSON.stringify(baseConfigState), {
          status: 200,
          headers: { "Content-Type": "application/json" },
        })
      },
    }

    const pageHtml = renderToStaticMarkup(
      React.createElement(DeploymentSettingsPage, {
        auth: stubAuth,
        apiBaseUrl: "https://example.test/v1",
        access: "update",
      })
    )
    assert.ok(pageHtml.includes('data-testid="deployment-settings-page"'))
    assert.equal(
      fetchCalls.length,
      0,
      "Rendering DeploymentSettingsPage must NEVER auto-invoke generate cranker or any mutation"
    )

    // Field/section lock badges for env, config_file, secret_file, and shadowed Vault value
    const locksHtml = renderToStaticMarkup(
      React.createElement(
        React.Fragment,
        null,
        React.createElement(LockIndicator, {
          lockKey: "rate_limits.webhook",
          locks: baseConfigState.locks,
          shadowed: baseConfigState.vault_shadowed,
        }),
        React.createElement(LockIndicator, {
          lockKey: "captcha",
          locks: baseConfigState.locks,
          shadowed: baseConfigState.vault_shadowed,
        }),
        React.createElement(LockIndicator, {
          lockKey: "card_vault",
          locks: baseConfigState.locks,
          shadowed: baseConfigState.vault_shadowed,
        })
      )
    )
    assert.ok(locksHtml.includes('data-testid="lock-badge-rate_limits.webhook"'))
    assert.ok(locksHtml.includes("Locked by env"))
    assert.ok(locksHtml.includes("Unset RATE_LIMITS_WEBHOOK and restart"))
    assert.ok(locksHtml.includes('data-testid="lock-badge-captcha"'))
    assert.ok(locksHtml.includes("Locked by config_file"))
    assert.ok(locksHtml.includes('data-testid="lock-badge-card_vault"'))
    assert.ok(locksHtml.includes("Locked by secret_file"))
    assert.ok(locksHtml.includes('data-testid="shadowed-badge-captcha"'))
    assert.ok(locksHtml.includes("Vault value shadowed"))

    // Manual Generate cranker key button — never auto-invoked on render
    let generateCalls = 0
    const crankerHtml = renderToStaticMarkup(
      React.createElement(SolanaCrankersSection, {
        state: baseConfigState,
        canEdit: true,
        busySection: null,
        onClearSaveError: () => {},
        onReloadConfig: () => {},
        onRunPatch: async () => false,
        onGenerateCranker: async () => {
          generateCalls += 1
          return { ok: false, newest: null }
        },
        onDialogOpenChange: () => {},
      })
    )
    assert.ok(crankerHtml.includes('data-testid="generate-cranker-btn"'))
    assert.ok(crankerHtml.includes("Generate cranker key"))
    assert.equal(generateCalls, 0)
  })

  it("enforces SAQ D confirmation + required reason in helper and dialog", () => {
    assert.equal(clientMod.needsSaqDAttestation("saq_a", "saq_d"), true)
    assert.equal(clientMod.needsSaqDAttestation("saq_d", "saq_a"), false)
    assert.equal(clientMod.needsSaqDAttestation("saq_d", "saq_d"), false)

    assert.equal(clientMod.canConfirmSaqD(false, "PCI audit approved"), false)
    assert.equal(clientMod.canConfirmSaqD(true, "   "), false)
    assert.equal(clientMod.canConfirmSaqD(true, "PCI audit #42"), true)

    const disabledDialogHtml = renderToStaticMarkup(
      React.createElement(SaqDConfirmDialog, {
        attested: true,
        reason: "",
        onAttestedChange: () => {},
        onReasonChange: () => {},
        onConfirm: () => {},
        onCancel: () => {},
      })
    )
    assert.ok(disabledDialogHtml.includes('data-testid="saq-d-confirm-dialog"'))
    assert.ok(disabledDialogHtml.includes("Confirm transition to PCI SAQ D"))
    assert.ok(disabledDialogHtml.includes("Reason (required)"))
    assert.ok(
      disabledDialogHtml.includes('class="deploy-btn-danger" disabled=""'),
      "SAQ D confirm button must remain disabled when reason is empty"
    )

    const enabledDialogHtml = renderToStaticMarkup(
      React.createElement(SaqDConfirmDialog, {
        attested: true,
        reason: "Approved SAQ D compliance ticket SEC-91",
        onAttestedChange: () => {},
        onReasonChange: () => {},
        onConfirm: () => {},
        onCancel: () => {},
      })
    )
    assert.equal(
      enabledDialogHtml.includes('class="deploy-btn-danger" disabled=""'),
      false,
      "SAQ D confirm button must enable once attested and reason is non-empty"
    )
  })

  it("renders KV v2 History panel (redacted diffs, metadata_degraded, error state) and Export YAML panel states", () => {
    const historyHtml = renderToStaticMarkup(
      React.createElement(DeploymentHistoryPanel, {
        history: sampleHistory,
        loading: false,
        onReload: () => {},
      })
    )
    assert.ok(historyHtml.includes('data-testid="deployment-history-panel"'))
    assert.ok(historyHtml.includes('data-testid="history-rev-4"'))
    assert.ok(historyHtml.includes("rate_limits.purchase.requests_per_minute"))
    assert.ok(historyHtml.includes("captcha.secret_key"))
    assert.ok(historyHtml.includes("Redacted"))
    assert.ok(historyHtml.includes("changed"))
    assert.ok(
      historyHtml.includes("Vault token cannot read KV v2 metadata"),
      "must surface metadata_degraded warning"
    )

    const historyErrHtml = renderToStaticMarkup(
      React.createElement(DeploymentHistoryPanel, {
        loading: false,
        error: "Vault metadata read failed (503).",
        onReload: () => {},
      })
    )
    assert.ok(historyErrHtml.includes("Vault metadata read failed (503)."))
    assert.equal(
      historyErrHtml.includes("No Vault configuration revisions recorded yet."),
      false,
      "History error must not render empty-state copy"
    )

    const exportErrHtml = renderToStaticMarkup(
      React.createElement(DeploymentExportPanel, {
        clean: false,
        loading: false,
        error: "Export unavailable (503).",
        copied: false,
        onCleanChange: () => {},
        onCopy: () => {},
        onDownload: () => {},
        onRetry: () => {},
      })
    )
    assert.ok(exportErrHtml.includes("Export unavailable (503)."))
    assert.equal(
      exportErrHtml.includes('data-testid="deployment-export-yaml"'),
      false,
      "Export error with no cached YAML must not render blank <pre>"
    )

    const exportUpdatingHtml = renderToStaticMarkup(
      React.createElement(DeploymentExportPanel, {
        yaml: sampleExportYaml,
        clean: false,
        loading: true,
        copied: false,
        onCleanChange: () => {},
        onCopy: () => {},
        onDownload: () => {},
        onRetry: () => {},
      })
    )
    assert.ok(exportUpdatingHtml.includes("Updating YAML…"))
    assert.ok(
      exportUpdatingHtml.includes('data-testid="deployment-export-yaml"')
    )
    assert.ok(
      exportUpdatingHtml.includes("pci_compliance: saq_a # source: default")
    )
  })

  it("builds rate-limit patches skipping locked buckets and preserves cranker keys across edits", () => {
    const result = clientMod.buildRateLimitsPatch(
      baseConfigState.effective.rate_limits,
      {
        purchase: "120",
        payment: "30",
        subscribe: "20",
        webhook: "999", // locked by env — must be omitted!
      },
      baseConfigState.locks
    )
    assert.deepEqual(result, {
      patch: {
        purchase: { requests_per_minute: 120 },
      },
    })

    const badResult = clientMod.buildRateLimitsPatch(
      baseConfigState.effective.rate_limits,
      {
        purchase: "-5",
        payment: "30",
        subscribe: "20",
        webhook: "300",
      },
      baseConfigState.locks
    )
    assert.ok(badResult.error?.includes("non-negative whole number"))

    const inputs = clientMod.crankersToInputs([
      {
        mode: "vault_transit",
        key: "openrails-cranker-1",
        public_key: "PubTransit111",
      },
      {
        mode: "local_keypair",
        public_key: "PubLocal222",
        private_key_set: true,
      },
    ])
    assert.deepEqual(inputs, [
      { mode: "vault_transit", key: "openrails-cranker-1" },
      { mode: "local_keypair", public_key: "PubLocal222" },
    ])

    assert.deepEqual(
      clientMod.parseOutboundIPsInput(
        " 203.0.113.10 , 198.51.100.0/24\n\n2001:db8::1 "
      ),
      ["203.0.113.10", "198.51.100.0/24", "2001:db8::1"]
    )
    assert.deepEqual(clientMod.parseOutboundIPsInput("  \n , "), [])

    const withOutbound = {
      ...baseConfigState,
      effective: {
        ...baseConfigState.effective,
        outbound_ips: ["203.0.113.10", "198.51.100.0/24"],
      },
      locks: {
        ...baseConfigState.locks,
        outbound_ips: {
          source: "env",
          hint: "Unset OUTBOUND_IPS and restart",
        },
      },
    }
    const outboundHtml = renderToStaticMarkup(
      React.createElement(OutboundIPsSection, {
        state: withOutbound,
        drafts: clientMod.draftsFromState(withOutbound),
        setDrafts: () => {},
        canEdit: true,
        busySection: null,
        onRunPatch: async () => false,
      })
    )
    assert.ok(outboundHtml.includes('data-testid="lock-badge-outbound_ips"'))
    assert.ok(outboundHtml.includes("Unset OUTBOUND_IPS and restart"))
    assert.ok(outboundHtml.includes("2 configured"))
    assert.ok(outboundHtml.includes("203.0.113.10\n198.51.100.0/24"))
  })

  it("calls PR 1 deployment configuration endpoints with exact paths, methods, payloads, and parses 409 lock/CAS errors", async () => {
    const calls = []
    const mockAuth = {
      authFetch: async (url, init = {}) => {
        calls.push({
          url,
          method: init.method ?? "GET",
          body: init.body ? JSON.parse(String(init.body)) : undefined,
        })
        if (url.endsWith("/solana-cranker/generate")) {
          return new Response(
            JSON.stringify({
              ...baseConfigState,
              revision: 5,
              effective: {
                ...baseConfigState.effective,
                solana_rebilling_armed: true,
                solana: {
                  crankers: [
                    {
                      mode: "vault_transit",
                      key: "cranker-prod",
                      public_key:
                        "7xKXtg2CW87d97TXJSDpbD5jBkheTqA83TZRuJosgAsU",
                    },
                  ],
                },
              },
            }),
            { status: 200, headers: { "Content-Type": "application/json" } }
          )
        }
        if (url.includes("/export")) {
          return new Response(sampleExportYaml, {
            status: 200,
            headers: { "Content-Type": "text/yaml; charset=utf-8" },
          })
        }
        if (url.includes("/history")) {
          return new Response(JSON.stringify(sampleHistory), {
            status: 200,
            headers: { "Content-Type": "application/json" },
          })
        }
        if (init.method === "PATCH") {
          return new Response(
            JSON.stringify({
              error: {
                code: "revision_mismatch",
                message: "deployment configuration revision mismatch",
                metadata: { revision: 9 },
              },
            }),
            { status: 409, headers: { "Content-Type": "application/json" } }
          )
        }
        return new Response(JSON.stringify(baseConfigState), {
          status: 200,
          headers: { "Content-Type": "application/json" },
        })
      },
    }

    const generated = await clientMod.generateSolanaCranker(
      mockAuth,
      "https://api.example.test/v1/",
      {
        expected_revision: 4,
        key_name: "cranker-prod",
        reason: "Enable recurring",
      }
    )
    assert.equal(generated.revision, 5)
    assert.equal(generated.effective.solana_rebilling_armed, true)
    assert.equal(
      generated.effective.solana.crankers[0].public_key,
      "7xKXtg2CW87d97TXJSDpbD5jBkheTqA83TZRuJosgAsU"
    )
    assert.deepEqual(calls[0], {
      url: "https://api.example.test/v1/deployment/configuration/solana-cranker/generate",
      method: "POST",
      body: {
        expected_revision: 4,
        key_name: "cranker-prod",
        reason: "Enable recurring",
      },
    })

    const yaml = await clientMod.exportDeploymentConfigurationYAML(
      mockAuth,
      "https://api.example.test/v1",
      true
    )
    assert.equal(yaml, sampleExportYaml)
    assert.equal(
      calls[1].url,
      "https://api.example.test/v1/deployment/configuration/export?clean=true"
    )

    const history = await clientMod.listDeploymentConfigurationHistory(
      mockAuth,
      "https://api.example.test/v1",
      10
    )
    assert.equal(history.data.length, 1)
    assert.equal(
      calls[2].url,
      "https://api.example.test/v1/deployment/configuration/history?limit=10"
    )

    await assert.rejects(
      () =>
        clientMod.updateDeploymentConfiguration(
          mockAuth,
          "https://api.example.test/v1",
          {
            expected_revision: 4,
            pci_compliance: "saq_d",
            attest_saq_d: true,
            reason: "SAQ D approved",
          }
        ),
      (err) => {
        assert.ok(err instanceof clientMod.DeploymentConfigError)
        assert.equal(err.status, 409)
        assert.equal(err.code, "revision_mismatch")
        assert.equal(err.currentRevision, 9)
        return true
      }
    )
  })

  it("renders inline mutation errors and Reload latest inside SaqDConfirmDialog and lock hints on config_field_locked", () => {
    const revErr = new clientMod.DeploymentConfigError(
      409,
      "deployment configuration revision mismatch",
      {
        code: "revision_mismatch",
        metadata: { revision: 12 },
      }
    )
    const dialogErrHtml = renderToStaticMarkup(
      React.createElement(SaqDConfirmDialog, {
        attested: true,
        reason: "PCI audit approved",
        error: revErr,
        onReloadLatest: () => {},
        onAttestedChange: () => {},
        onReasonChange: () => {},
        onConfirm: () => {},
        onCancel: () => {},
      })
    )
    assert.ok(dialogErrHtml.includes('role="alert"'))
    assert.ok(
      dialogErrHtml.includes("deployment configuration revision mismatch")
    )
    assert.ok(dialogErrHtml.includes("Current revision is v12"))
    assert.ok(dialogErrHtml.includes("Reload latest"))

    const lockedErr = new clientMod.DeploymentConfigError(
      409,
      "configuration field is locked",
      {
        code: "config_field_locked",
        metadata: {
          locked_fields: {
            pci_compliance: {
              source: "env",
              hint: "Unset PCI_COMPLIANCE and restart",
            },
          },
        },
      }
    )
    const lockedAlertHtml = renderToStaticMarkup(
      React.createElement(DeploymentErrorAlert, {
        error: lockedErr,
        onReloadLatest: () => {},
      })
    )
    assert.ok(lockedAlertHtml.includes("pci_compliance"))
    assert.ok(lockedAlertHtml.includes("Unset PCI_COMPLIANCE and restart"))
    assert.ok(lockedAlertHtml.includes("Reload latest"))
  })

  it("disables all mutation buttons across sections while any mutation is busy", () => {
    const unlockedWithCranker = {
      ...baseConfigState,
      locks: {},
      effective: {
        ...baseConfigState.effective,
        solana_rebilling_armed: true,
        solana: {
          crankers: [
            {
              mode: "vault_transit",
              key: "cranker-1",
              public_key: "7xKXtg2CW87d97TXJSDpbD5jBkheTqA83TZRuJosgAsU",
            },
          ],
        },
      },
    }
    const drafts = clientMod.draftsFromState(unlockedWithCranker)
    const noop = () => {}
    const baseSection = {
      state: unlockedWithCranker,
      canEdit: true,
      busySection: "pci",
      onRunPatch: async () => false,
    }
    const baseDraft = { ...baseSection, drafts, setDrafts: noop }
    const busyHtml = renderToStaticMarkup(
      React.createElement(
        React.Fragment,
        null,
        React.createElement(PciComplianceSection, {
          ...baseDraft,
          onSaveNotice: noop,
          onClearSaveError: noop,
          onReloadConfig: noop,
          onDialogOpenChange: noop,
        }),
        React.createElement(OutboundIPsSection, baseDraft),
        React.createElement(RateLimitsSection, {
          ...baseDraft,
          onValidationError: noop,
          onSaveNotice: noop,
        }),
        React.createElement(CaptchaSection, baseDraft),
        React.createElement(CardVaultSection, baseDraft),
        React.createElement(HyperSwitchSection, baseDraft),
        React.createElement(SolanaCrankersSection, {
          ...baseSection,
          onClearSaveError: noop,
          onReloadConfig: noop,
          onGenerateCranker: async () => ({ ok: false, newest: null }),
          onDialogOpenChange: noop,
        })
      )
    )
    for (const testId of [
      "save-pci-btn",
      "save-outbound-ips-btn",
      "save-rate-limits-btn",
      "save-captcha-btn",
      "save-card-vault-btn",
      "save-hyperswitch-btn",
      "generate-cranker-btn",
      "remove-cranker-btn-0",
      "add-manual-cranker-btn",
    ]) {
      const marker = `data-testid="${testId}"`
      const idx = busyHtml.indexOf(marker)
      assert.ok(idx >= 0, `expected ${testId} in rendered HTML`)
      const tagEnd = busyHtml.indexOf(">", idx)
      const tag = busyHtml.slice(idx, tagEnd)
      assert.ok(
        tag.includes("disabled"),
        `${testId} must be disabled while another mutation is busy`
      )
    }
    assert.ok(busyHtml.includes("Saving…"))
    assert.ok(busyHtml.includes("Save rate limits"))
    assert.ok(busyHtml.includes("Generate cranker key"))
  })

  it("preserves unsaved drafts in other sections when one section saves", () => {
    const dirty = {
      ...clientMod.draftsFromState(baseConfigState),
      pciCompliance: "saq_d",
      rateLimits: {
        purchase: "180",
        payment: "30",
        subscribe: "20",
        webhook: "300",
      },
      captchaSiteKey: "unsaved-site-key",
      cardVaultTenantId: "unsaved-tenant",
      hsApiBaseUrl: "https://unsaved-hs.example.test",
    }
    const updatedState = {
      ...baseConfigState,
      revision: 5,
      effective: {
        ...baseConfigState.effective,
        rate_limits: {
          ...baseConfigState.effective.rate_limits,
          purchase: { requests_per_minute: 180 },
        },
      },
    }

    const afterRateSave = clientMod.syncSectionDrafts(
      dirty,
      updatedState,
      "rate_limits"
    )
    assert.equal(afterRateSave.rateLimits.purchase, "180")
    assert.equal(afterRateSave.pciCompliance, "saq_d")
    assert.equal(afterRateSave.captchaSiteKey, "unsaved-site-key")
    assert.equal(afterRateSave.cardVaultTenantId, "unsaved-tenant")
    assert.equal(afterRateSave.hsApiBaseUrl, "https://unsaved-hs.example.test")

    const afterCrankerGen = clientMod.syncSectionDrafts(
      dirty,
      updatedState,
      "solana_generate"
    )
    assert.deepEqual(afterCrankerGen, dirty)
  })

  it("waits for ownAccounts.loading before denying /deployment/operators or redirecting default deployment landing", () => {
    assert.equal(
      scopeMod.deploymentOperatorsGate({
        root: true,
        ownAccountsLoading: true,
        ownAccountsTeam: false,
      }),
      "loading"
    )
    assert.equal(
      scopeMod.deploymentOperatorsGate({
        root: true,
        ownAccountsLoading: false,
        ownAccountsTeam: true,
      }),
      "allow"
    )
    assert.equal(
      scopeMod.deploymentOperatorsGate({
        root: true,
        ownAccountsLoading: false,
        ownAccountsTeam: false,
      }),
      "deny"
    )
    assert.equal(
      scopeMod.deploymentOperatorsGate({
        root: false,
        ownAccountsLoading: true,
        ownAccountsTeam: true,
      }),
      "deny"
    )
    assert.equal(
      scopeMod.isDeploymentLandingPending({
        root: true,
        ownAccountsLoading: true,
        deploymentConfig: "none",
      }),
      true
    )
    assert.equal(
      scopeMod.isDeploymentLandingPending({
        root: true,
        ownAccountsLoading: true,
        deploymentConfig: "read",
      }),
      false
    )
    assert.equal(
      scopeMod.isDeploymentLandingPending({
        root: true,
        ownAccountsLoading: false,
        deploymentConfig: "none",
      }),
      false
    )
  })

  it("uses a select for Captcha provider and warns when removing the last Solana cranker", () => {
    const customProviderState = {
      ...baseConfigState,
      locks: {},
      effective: {
        ...baseConfigState.effective,
        captcha: {
          ...baseConfigState.effective.captcha,
          provider: "custom-vendor",
        },
      },
    }
    const html = renderToStaticMarkup(
      React.createElement(CaptchaSection, {
        state: customProviderState,
        drafts: clientMod.draftsFromState(customProviderState),
        setDrafts: () => {},
        canEdit: true,
        busySection: null,
        onRunPatch: async () => false,
      })
    )
    assert.ok(html.includes('<select aria-label="Captcha provider"'))
    assert.ok(html.includes('value="turnstile"'))
    assert.ok(html.includes('value="recaptcha-v3"'))
    assert.ok(html.includes('value="hcaptcha"'))
    assert.ok(html.includes('value="custom-vendor"'))

    const removeLastHtml = renderToStaticMarkup(
      React.createElement(RemoveCrankerConfirmDialog, {
        cranker: {
          mode: "vault_transit",
          key: "cranker-prod",
          public_key: "7xKXtg2CW87d97TXJSDpbD5jBkheTqA83TZRuJosgAsU",
        },
        isLastCranker: true,
        onConfirm: () => {},
        onCancel: () => {},
      })
    )
    assert.ok(
      removeLastHtml.includes('data-testid="remove-cranker-confirm-dialog"')
    )
    assert.ok(
      removeLastHtml.includes("This is the last configured Solana cranker")
    )
    assert.ok(
      removeLastHtml.includes("disarms recurring Solana subscription renewals")
    )
  })

  it("renders masked secret inputs with eye reveal toggles and zero type=password inputs for deployment secrets", () => {
    const standaloneHtml = renderBillingAdminMarkup(
      BillingAdminReact.createElement(SecretInput, {
        "aria-label": "Test secret",
        value: "sk_test_123",
        onChange: () => {},
      })
    )
    assert.equal(standaloneHtml.includes('type="password"'), false)
    assert.ok(standaloneHtml.includes('type="text"'))
    assert.ok(standaloneHtml.includes('data-secret-input="masked"'))
    assert.ok(standaloneHtml.includes('data-testid="secret-input-toggle"'))
    assert.ok(standaloneHtml.includes('aria-label="Show secret"'))
    assert.ok(standaloneHtml.includes('aria-pressed="false"'))
    assert.ok(standaloneHtml.includes('data-1p-ignore="true"'))
    assert.ok(standaloneHtml.includes('data-lpignore="true"'))
    assert.ok(standaloneHtml.includes('data-bwignore="true"'))
    assert.ok(standaloneHtml.includes('data-form-type="other"'))

    const disabledHtml = renderBillingAdminMarkup(
      BillingAdminReact.createElement(SecretInput, {
        "aria-label": "Disabled secret",
        disabled: true,
        value: "",
        onChange: () => {},
      })
    )
    assert.equal(
      (disabledHtml.match(/\sdisabled=""/g) ?? []).length,
      2,
      "SecretInput must disable both the input and its toggle button when disabled"
    )

    const unlockedState = {
      ...baseConfigState,
      locks: {},
    }
    const secretsHtml = renderToStaticMarkup(
      React.createElement(
        React.Fragment,
        null,
        React.createElement(CaptchaSection, {
          state: unlockedState,
          drafts: clientMod.draftsFromState(unlockedState),
          setDrafts: () => {},
          canEdit: true,
          busySection: null,
          onRunPatch: async () => false,
        }),
        React.createElement(ManualCrankerCredentialField, {
          mode: "local_keypair",
          keyName: "",
          privateKey: "",
          onKeyNameChange: () => {},
          onPrivateKeyChange: () => {},
        })
      )
    )
    assert.equal(
      secretsHtml.includes('type="password"'),
      false,
      "Deployment secret inputs must never render raw type=password inputs"
    )
    const captchaSecretMatch = secretsHtml.match(
      /<input[^>]*aria-label="Captcha secret key"[^>]*>/
    )
    assert.ok(captchaSecretMatch, "expected Captcha secret key input")
    assert.ok(
      captchaSecretMatch[0].includes('data-secret-input="masked"'),
      "Captcha secret key must use masked ConsoleSecretInput"
    )
    const crankerPrivateKeyMatch = secretsHtml.match(
      /<input[^>]*aria-label="Base58 private key"[^>]*>/
    )
    assert.ok(crankerPrivateKeyMatch, "expected Base58 private key input")
    assert.ok(
      crankerPrivateKeyMatch[0].includes('data-secret-input="masked"'),
      "Manual Solana cranker private key must use masked ConsoleSecretInput"
    )
    assert.equal(
      (secretsHtml.match(/data-secret-input="masked"/g) ?? []).length,
      2,
      "expected exactly 2 masked secret inputs (Captcha secret key and Base58 private key)"
    )
    assert.equal(
      (secretsHtml.match(/data-testid="secret-input-toggle"/g) ?? []).length,
      2,
      "expected eye reveal toggle on each deployment secret input"
    )
  })
})

describe("console live and test environment switching", () => {
  const liveMerchant = {
    id: "m_acme_live",
    slug: "acme",
    display_name: "Acme",
    role: "owner",
    environment: "live",
    paired_merchant_id: "m_acme_test",
  }
  const testMerchant = {
    id: "m_acme_test",
    slug: "acme",
    display_name: "Acme",
    role: "owner",
    environment: "test",
    paired_merchant_id: "m_acme_live",
  }
  const soloMerchant = {
    id: "m_solo",
    slug: "solo",
    display_name: "Solo",
    role: "owner",
    environment: "live",
    paired_merchant_id: null,
  }

  it("renders Live/Test toggle for paired merchants, Test mode banner in test mode, and omits toggle for unpaired merchants", () => {
    const sections = [
      { label: "Billing", items: [{ title: "Overview", href: "/admin/billing" }] },
    ]
    const nav = {
      pathname: "/admin/billing/customers",
      search: "?status=active",
      navigate: () => {},
    }

    const liveHtml = renderBillingAdminMarkup(
      BillingAdminReact.createElement(
        AdminShell,
        {
          navigation: nav,
          merchant: liveMerchant,
          merchants: [liveMerchant, testMerchant],
          onMerchantChange: () => {},
          sections,
        },
        BillingAdminReact.createElement("div", null, "Live customers")
      )
    )
    assert.ok(liveHtml.includes('data-environment="live"'))
    assert.ok(liveHtml.includes("data-environment-toggle"))
    assert.equal(liveHtml.includes("data-test-mode-banner"), false)

    const testHtml = renderBillingAdminMarkup(
      BillingAdminReact.createElement(
        AdminShell,
        {
          navigation: nav,
          merchant: testMerchant,
          merchants: [liveMerchant, testMerchant],
          onMerchantChange: () => {},
          sections,
        },
        BillingAdminReact.createElement("div", null, "Test customers")
      )
    )
    assert.ok(testHtml.includes('data-environment="test"'))
    assert.ok(testHtml.includes("data-environment-toggle"))
    assert.ok(testHtml.includes("data-test-mode-banner"))
    assert.ok(testHtml.includes("Test mode"))
    assert.ok(testHtml.includes("Switch to live"))

    const unpairedHtml = renderBillingAdminMarkup(
      BillingAdminReact.createElement(
        AdminShell,
        {
          navigation: nav,
          merchant: soloMerchant,
          merchants: [soloMerchant],
          onMerchantChange: () => {},
          sections,
        },
        BillingAdminReact.createElement("div", null, "Solo customers")
      )
    )
    assert.equal(unpairedHtml.includes("data-environment-toggle"), false)
    assert.equal(unpairedHtml.includes("data-test-mode-banner"), false)

    const captureToggle = (props) => {
      let tree
      function Capture() {
        tree = EnvironmentToggle(props)
        return tree
      }
      renderBillingAdminMarkup(BillingAdminReact.createElement(Capture))
      return tree
    }
    const transitions = []
    const toggleFromLive = captureToggle({
      merchant: liveMerchant,
      pairedMerchant: testMerchant,
      onMerchantChange: (next) => transitions.push(next.id),
    })
    toggleFromLive.props.children[1].props.onClick()
    const toggleFromTest = captureToggle({
      merchant: testMerchant,
      pairedMerchant: liveMerchant,
      onMerchantChange: (next) => transitions.push(next.id),
    })
    toggleFromTest.props.children[0].props.onClick()
    assert.deepEqual(transitions, ["m_acme_test", "m_acme_live"])
  })

  it("preserves merchant route paths across Live/Test switches and defaults initial selection to Live", () => {
    assert.equal(scopeMod.merchantSwitchRedirect("/billing"), null)
    assert.equal(scopeMod.merchantSwitchRedirect("/billing/customers"), null)
    assert.equal(
      scopeMod.merchantSwitchRedirect("/billing/payments/health"),
      null
    )
    assert.equal(scopeMod.merchantSwitchRedirect("/billing/settings/psps"), null)
    assert.equal(scopeMod.merchantSwitchRedirect("/access/keys"), null)
    assert.equal(
      scopeMod.merchantSwitchRedirect("/deployment/merchants"),
      "/"
    )
    assert.equal(
      scopeMod.merchantSwitchRedirect("/deployment/settings"),
      "/"
    )

    assert.equal(
      selectDefaultMerchant([testMerchant, liveMerchant], "")?.id,
      "m_acme_live",
      "initial selection must prefer Live over Test when no merchant is saved"
    )
    assert.equal(
      selectDefaultMerchant([testMerchant, liveMerchant], "m_acme_test")?.id,
      "m_acme_test",
      "explicit saved Test merchant ID must be preserved"
    )

    // Merchant switcher deduplicates paired live + test books into one entry per merchant.
    const deduped = switcherMerchantEntries(
      [testMerchant, soloMerchant, liveMerchant],
      testMerchant,
      false
    )
    assert.equal(deduped.length, 2)
    assert.equal(deduped[0].slug, "acme")
    assert.equal(deduped[0].active, true)
    assert.equal(deduped[0].target.id, "m_acme_test")
    assert.equal(deduped[0].paired, true)
    assert.equal(deduped[0].testOnly, false)
    assert.equal(deduped[1].slug, "solo")
    assert.equal(deduped[1].active, false)
    assert.equal(deduped[1].target.id, "m_solo")

    const fromDeployment = switcherMerchantEntries(
      [testMerchant, liveMerchant],
      testMerchant,
      true
    )
    assert.equal(fromDeployment.length, 1)
    assert.equal(fromDeployment[0].active, false)
    assert.equal(fromDeployment[0].target.id, "m_acme_live")
  })

  it("surfaces Live and Test environment badges cleanly on DeploymentMerchantsPage and groups pairs together", () => {
    const html = renderToStaticMarkup(
      React.createElement(
        MemoryRouter,
        null,
        React.createElement(DeploymentMerchantsPage, {
          merchants: [testMerchant, soloMerchant, liveMerchant],
          root: true,
          onOpenMerchant: () => {},
        })
      )
    )
    assert.ok(html.includes("<th>Environment</th>"))
    assert.ok(
      html.includes('data-environment="live" class="deploy-badge deploy-badge-live">Live</span>')
    )
    assert.ok(
      html.includes('data-environment="test" class="deploy-badge deploy-badge-test">Test</span>')
    )
    // Paired live and test rows for acme stay grouped together (Live before Test) ahead of solo.
    const liveIdx = html.indexOf("deploy-badge-live")
    const testIdx = html.indexOf("deploy-badge-test")
    const soloIdx = html.indexOf("Solo")
    assert.ok(liveIdx > 0 && testIdx > liveIdx && soloIdx > testIdx)
  })
})
