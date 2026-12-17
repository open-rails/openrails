import assert from "node:assert/strict"
import path from "node:path"
import { after, before, describe, it } from "node:test"
import { chromium } from "@playwright/test"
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
  catalog_source: "dashboard",
  merchant_config: "update",
  pending_actions: "update",
  deployment_incidents: "none",
  metrics: true,
}

const baseConfig = {
  usage: true,
  rails: [],
  capabilities: {
    features: {
      merchant_config_edits: true,
    },
  },
}

const baseMerchantConfiguration = {
  display_name: "Acme Store",
  reprice_notice_window_days: 30,
  revision: 1,
  profile: {
    from_email: "billing@acme.test",
    support_url: "https://acme.test/support",
  },
}

const harnessHtml = `<!doctype html>
<html>
  <head><meta charset="utf-8" /></head>
  <body>
    <div id="root"></div>
    <script type="module">
      import React from "react"
      import { createRoot } from "react-dom/client"
      import { QueryClient } from "@tanstack/react-query"
      import { AdminConsole } from "/src/admin/index.ts"

      const access = window.__TEST_ACCESS__
      const settingsTabs = window.__TEST_SETTINGS_TABS__
      const queryClient = new QueryClient({
        defaultOptions: {
          queries: { retry: false, gcTime: 0 },
          mutations: { retry: false },
        },
      })

      const auth = {
        authFetch(input, init) {
          return fetch(input, init)
        },
      }

      createRoot(document.getElementById("root")).render(
        React.createElement(AdminConsole, {
          billingBaseUrl: window.location.origin + "/v1",
          auth,
          merchant: { id: "m_1", slug: "acme", display_name: "Acme" },
          basePath: "/admin",
          access,
          settingsTabs,
          queryClient,
          account: { name: "operator@acme.test", onSignOut: () => {} },
        })
      )
    </script>
  </body>
</html>`

let server
let baseUrl
let browser

before(async () => {
  server = await createServer({
    root,
    configFile: path.join(root, "vite.config.ts"),
    logLevel: "error",
    server: {
      host: "127.0.0.1",
      port: 0,
    },
    plugins: [
      {
        name: "billing-ui-admin-test-harness",
        configureServer(viteServer) {
          viteServer.middlewares.use(async (req, res, next) => {
            const url = req.url ?? ""
            if (url === "/__perf-harness") {
              const perfHtml = `<!doctype html>
<html>
  <head><meta charset="utf-8" /></head>
  <body>
    <div id="root" style="width: 1200px"></div>
    <script type="module">
      import React from "react"
      import { createRoot } from "react-dom/client"
      import { flushSync } from "react-dom"
      import { QueryClient } from "@tanstack/react-query"
      import { AdminRouter, Link } from "/src/admin/router.tsx"
      import { BillingAdminProvider, PageBoundary } from "/src/admin/billing-admin.tsx"
      import { DashboardPage } from "/src/admin/pages/dashboard/index.tsx"
      import { useAdminServices } from "/src/admin/context.tsx"

      window.__PERF_MODS__ = {
        React,
        createRoot,
        flushSync,
        QueryClient,
        AdminRouter,
        Link,
        BillingAdminProvider,
        PageBoundary,
        DashboardPage,
        useAdminServices,
      }
    </script>
  </body>
</html>`
              const transformed = await viteServer.transformIndexHtml(
                url,
                perfHtml
              )
              res.statusCode = 200
              res.setHeader("Content-Type", "text/html; charset=utf-8")
              res.end(transformed)
              return
            }
            if (
              url === "/admin" ||
              url.startsWith("/admin/") ||
              url.startsWith("/admin?")
            ) {
              const transformed = await viteServer.transformIndexHtml(
                url,
                harnessHtml
              )
              res.statusCode = 200
              res.setHeader("Content-Type", "text/html; charset=utf-8")
              res.end(transformed)
              return
            }
            next()
          })
        },
      },
    ],
  })
  await server.listen()
  const address = server.httpServer.address()
  baseUrl = `http://127.0.0.1:${address.port}`
  browser = await chromium.launch()
})

after(async () => {
  await browser?.close()
  await server?.close()
})

async function openHarness(
  routePath,
  { access = fullAccess, handlers = {} } = {}
) {
  const context = await browser.newContext()
  const page = await context.newPage()
  await page.addInitScript((initialAccess) => {
    window.__TEST_ACCESS__ = initialAccess
  }, access)

  await page.route("**/v1/**", async (route) => {
    const req = route.request()
    const url = new URL(req.url())
    const pathname = url.pathname.replace(/^\/v1/, "")
    const key = `${req.method()} ${pathname}`
    const custom = handlers[key] ?? handlers[pathname]
    if (custom) {
      await custom(route, req, url)
      return
    }
    if (req.method() === "GET" && pathname === "/access") {
      await route.fulfill({ json: access })
      return
    }
    if (req.method() === "GET" && pathname === "/config") {
      await route.fulfill({ json: baseConfig })
      return
    }
    if (req.method() === "GET" && pathname === "/incidents") {
      await route.fulfill({ json: { data: [], next_cursor: "" } })
      return
    }
    if (req.method() === "GET" && pathname === "/products") {
      await route.fulfill({ json: { data: [], next_cursor: "" } })
      return
    }
    if (req.method() === "GET" && pathname === "/meters") {
      await route.fulfill({ json: { data: [], next_cursor: "" } })
      return
    }
    if (req.method() === "GET" && pathname === "/configuration") {
      await route.fulfill({ json: baseMerchantConfiguration })
      return
    }
    if (req.method() === "GET" && pathname === "/pending-actions") {
      await route.fulfill({ json: { data: [], next_cursor: "" } })
      return
    }
    await route.fulfill({ json: { data: [], next_cursor: "" } })
  })

  await page.goto(`${baseUrl}${routePath}`, { waitUntil: "domcontentloaded" })
  return { context, page }
}

describe("@openrails/billing-ui/admin audit browser component regressions", () => {
  it("submits Merchant profile and Pricing policies forms when clicking Save on Settings > General", async () => {
    let configState = structuredClone(baseMerchantConfiguration)
    const patchBodies = []

    const { context, page } = await openHarness("/admin/billing/settings", {
      handlers: {
        "GET /configuration": async (route) => {
          await route.fulfill({ json: configState })
        },
        "PATCH /configuration": async (route, req) => {
          const body = req.postDataJSON()
          patchBodies.push(body)
          configState = {
            ...configState,
            ...(body.display_name !== undefined
              ? { display_name: body.display_name }
              : {}),
            ...(body.profile !== undefined ? { profile: body.profile } : {}),
            ...(body.reprice_notice_window_days !== undefined
              ? { reprice_notice_window_days: body.reprice_notice_window_days }
              : {}),
            revision: configState.revision + 1,
          }
          await route.fulfill({ json: configState })
        },
      },
    })

    try {
      const profileSection = page
        .locator("section")
        .filter({ has: page.getByRole("heading", { name: "Merchant profile" }) })
      await profileSection.getByRole("button", { name: "Edit" }).click()
      const displayNameInput = profileSection.getByLabel("Display name")
      await displayNameInput.fill("Acme Updated")
      await profileSection.getByRole("button", { name: "Save" }).click()
      await profileSection.getByRole("button", { name: "Edit" }).waitFor()

      assert.equal(patchBodies.length, 1)
      assert.equal(patchBodies[0].display_name, "Acme Updated")
      assert.equal(patchBodies[0].expected_revision, 1)

      const noticeSection = page
        .locator("section")
        .filter({ has: page.getByRole("heading", { name: "Pricing policies" }) })
      await noticeSection.getByRole("button", { name: "Edit" }).click()
      const daysInput = noticeSection.getByLabel("Notice period (days)")
      await daysInput.fill("45")
      await noticeSection.getByRole("button", { name: "Save" }).click()
      await noticeSection.getByRole("button", { name: "Edit" }).waitFor()

      assert.equal(patchBodies.length, 2)
      assert.equal(patchBodies[1].reprice_notice_window_days, 45)
      assert.equal(patchBodies[1].expected_revision, 2)
    } finally {
      await context.close()
    }
  })

  it("shows an error alert with Retry on Settings > Payment providers, recovers on retry, and masks PSP & Card Vault secret inputs without type=password", async () => {
    let attempts = 0
    const stripeRail = {
      rail: "stripe",
      display_name: "Stripe",
      account_fields: ["account_id"],
      fields: [],
      credential_keys: ["api_key"],
      environments: ["live", "test"],
    }
    const { context, page } = await openHarness(
      "/admin/billing/settings/psps",
      {
        handlers: {
          "GET /config": async (route) => {
            await route.fulfill({
              json: {
                ...baseConfig,
                rails: [stripeRail],
              },
            })
          },
          "GET /psps": async (route) => {
            attempts += 1
            if (attempts === 1) {
              await route.fulfill({
                status: 500,
                json: { error: { message: "PSP list temporarily unavailable" } },
              })
              return
            }
            await route.fulfill({
              json: {
                data: [
                  {
                    id: "psp_1",
                    key: "stripe_main",
                    rail: "stripe",
                    environment: "live",
                    active: true,
                    archived: false,
                    takes_new_payments: true,
                    revision: 1,
                    credentials: {
                      api_key: { configured: true, required: true },
                    },
                  },
                ],
                next_cursor: "",
              },
            })
          },
          "GET /card-vaults": async (route) => {
            await route.fulfill({ json: { data: [], next_cursor: "" } })
          },
          "GET /controls": async (route) => {
            await route.fulfill({ json: { writes: "open", revision: 1 } })
          },
        },
      }
    )

    const assertSecretInput = async (input) => {
      await input.waitFor()
      assert.equal(await input.getAttribute("type"), "text")
      assert.equal(await input.getAttribute("autocomplete"), "off")
      assert.equal(await input.getAttribute("data-1p-ignore"), "true")
      assert.equal(await input.getAttribute("data-lpignore"), "true")
      assert.equal(await input.getAttribute("data-bwignore"), "true")
      assert.equal(await input.getAttribute("data-form-type"), "other")
    }

    try {
      const pspSection = page
        .locator("section")
        .filter({ has: page.getByRole("heading", { name: "PSPs" }) })
      const alert = pspSection.getByRole("alert")
      await alert.waitFor()
      assert.equal(
        await pspSection.getByText("No PSPs configured.").count(),
        0
      )
      await alert.getByRole("button", { name: "Retry" }).click()
      const row = pspSection.locator('[data-psp="stripe_main"]')
      await row.waitFor()
      assert.equal(attempts, 2)
      assert.equal(await pspSection.getByRole("alert").count(), 0)

      // Edit PSP credential input uses SecretInput (type="text", autocomplete="off").
      await row.getByRole("button", { name: "Edit" }).click()
      const editDialog = page.getByRole("dialog")
      await editDialog.waitFor()
      assert.equal(await editDialog.locator('input[type="password"]').count(), 0)
      await assertSecretInput(editDialog.locator("input[data-secret-input]").first())
      await page.keyboard.press("Escape")
      await editDialog.waitFor({ state: "hidden" })

      // Add PSP credential input uses SecretInput.
      await pspSection.getByRole("button", { name: "Add PSP" }).click()
      const addPspDialog = page.getByRole("dialog")
      await addPspDialog.waitFor()
      await addPspDialog.getByRole("combobox", { name: "Payment rail" }).click()
      await page.getByRole("option", { name: "Stripe" }).click()
      assert.equal(
        await addPspDialog.locator('input[type="password"]').count(),
        0
      )
      await assertSecretInput(
        addPspDialog.locator("input[data-secret-input]").first()
      )
      await page.keyboard.press("Escape")
      await addPspDialog.waitFor({ state: "hidden" })

      // Add Card Vault secret input uses SecretInput.
      await page.getByRole("button", { name: "Add vault" }).click()
      const vaultDialog = page.getByRole("dialog")
      await vaultDialog.waitFor()
      assert.equal(
        await vaultDialog.locator('input[type="password"]').count(),
        0
      )
      await assertSecretInput(
        vaultDialog.locator('input[name="private_key"]')
      )
      await page.keyboard.press("Escape")
      await vaultDialog.waitFor({ state: "hidden" })
    } finally {
      await context.close()
    }
  })

  it("hides Settings sidebar for non-config roles and shows NoAccess on /data/provider-imports", async () => {
    const supportOnly = { ...emptyAccess, admin: "read" }
    const { context, page } = await openHarness(
      "/admin/billing/data/provider-imports",
      { access: supportOnly }
    )
    try {
      await page.getByText("merchant configuration").waitFor()
      const settingsLinks = await page
        .locator('a[href="/admin/billing/settings"]')
        .count()
      assert.equal(settingsLinks, 0)
    } finally {
      await context.close()
    }
  })

  it("redirects pending_actions-only callers from / to /ops/pending-actions", async () => {
    const pendingOnly = { ...emptyAccess, pending_actions: "read" }
    const { context, page } = await openHarness("/admin/billing", {
      access: pendingOnly,
    })
    try {
      await page.waitForURL(/\/admin\/billing\/ops\/pending-actions$/)
    } finally {
      await context.close()
    }
  })

  it("shows an error alert with Retry on SharedCardsPage and recovers on retry", async () => {
    let attempts = 0
    const { context, page } = await openHarness(
      "/admin/billing/customers/shared-cards",
      {
        handlers: {
          "GET /shared-cards": async (route) => {
            attempts += 1
            if (attempts === 1) {
              await route.fulfill({
                status: 500,
                json: { error: { message: "Shared cards lookup failed" } },
              })
              return
            }
            await route.fulfill({
              json: {
                data: [
                  {
                    card: {
                      brand: "visa",
                      last4: "4242",
                      exp_month: 12,
                      exp_year: 2035,
                    },
                    match: "fingerprint",
                    customer_count: 2,
                    customers: [
                      {
                        id: "cus_1",
                        contact: { email: "ann@acme.test" },
                        subscriptions: [
                          {
                            id: "sub_1",
                            product_name: "Pro",
                            amount: "10.00",
                            currency: "USD",
                            started_at: "2026-01-01T00:00:00Z",
                          },
                        ],
                      },
                    ],
                  },
                ],
                next_cursor: "",
              },
            })
          },
        },
      }
    )
    try {
      const alert = page.getByRole("alert")
      await alert.waitFor()
      assert.equal(
        await page
          .getByText("No card is shared by two subscribed customers.")
          .count(),
        0
      )
      await alert.getByRole("button", { name: "Retry" }).click()
      await page.locator('[data-shared-card="4242"]').waitFor()
      assert.equal(attempts, 2)
      assert.equal(await page.getByRole("alert").count(), 0)
    } finally {
      await context.close()
    }
  })

  it("supports Retry, Status/Origin Select filtering and reset, CustomerSearch, active customer_id filter clear, and upgraded detail page on CheckoutSessions", async () => {
    let listAttempts = 0
    const sampleSession = {
      id: "cs_1",
      customer_id: "cus_42",
      customer_contact: { email: "buyer@acme.test" },
      status: "complete",
      origin: "customer",
      currency: "USD",
      total: "25.00",
      created_at: "2026-06-01T10:00:00Z",
      expires_at: "2026-06-01T11:00:00Z",
      completed_at: "2026-06-01T10:05:00Z",
      invoice_id: "inv_99",
      lines: [{ description: "Pro plan", quantity: 1, amount: "25.00" }],
      payment: {},
    }

    const { context, page } = await openHarness(
      "/admin/billing/checkout-sessions?customer_id=cus_42&cursor=cur_1",
      {
        handlers: {
          "GET /checkout-sessions": async (route) => {
            listAttempts += 1
            if (listAttempts === 1) {
              await route.fulfill({
                status: 500,
                json: { error: { message: "Checkout list unavailable" } },
              })
              return
            }
            await route.fulfill({
              json: { data: [sampleSession], next_cursor: "" },
            })
          },
          "GET /checkout-sessions/cs_1": async (route) => {
            await route.fulfill({ json: sampleSession })
          },
          "GET /customers": async (route) => {
            await route.fulfill({
              json: {
                data: [
                  {
                    id: "cus_42",
                    contact: { email: "buyer@acme.test" },
                  },
                ],
                next_cursor: "",
              },
            })
          },
        },
      }
    )

    try {
      const alert = page.getByRole("alert")
      await alert.waitFor()
      await alert.getByRole("button", { name: "Retry" }).click()
      await page.getByRole("link", { name: "Pro plan" }).waitFor()

      assert.equal(await page.locator("select").count(), 0)

      // Set Status filter and verify cursor is cleared; reset back to All statuses.
      await page.getByRole("combobox", { name: "Status" }).click()
      await page.getByRole("option", { name: "Open" }).click()
      await page.waitForFunction(() => {
        const sp = new URL(window.location.href).searchParams
        return sp.get("status") === "open" && !sp.has("cursor")
      })
      await page.getByRole("combobox", { name: "Status" }).click()
      await page.getByRole("option", { name: "All statuses" }).click()
      await page.waitForFunction(
        () => !new URL(window.location.href).searchParams.has("status")
      )

      // Set Origin filter and reset back to All origins.
      await page.getByRole("combobox", { name: "Origin" }).click()
      await page.getByRole("option", { name: "Merchant" }).click()
      await page.waitForFunction(
        () =>
          new URL(window.location.href).searchParams.get("origin") ===
          "merchant"
      )
      await page.getByRole("combobox", { name: "Origin" }).click()
      await page.getByRole("option", { name: "All origins" }).click()
      await page.waitForFunction(
        () => !new URL(window.location.href).searchParams.has("origin")
      )

      // Active customer_id URL filter chip displays cus_42 and clears cleanly.
      const chip = page.getByTestId("active-customer-filter")
      await chip.waitFor()
      assert.ok((await chip.textContent())?.includes("cus_42"))
      await chip.getByRole("button", { name: "Clear customer filter" }).click()
      await page.waitForFunction(
        () => !new URL(window.location.href).searchParams.has("customer_id")
      )

      // CustomerSearch picks a customer and surfaces their label in the filter pill.
      await page.getByLabel("Search customers").fill("buyer@acme.test")
      await page.getByRole("button", { name: "Search", exact: true }).click()
      await page.waitForFunction(() => {
        const sp = new URL(window.location.href).searchParams
        return (
          sp.get("customer_id") === "cus_42" &&
          sp.get("customer") === "buyer@acme.test"
        )
      })
      await chip.waitFor()
      assert.ok((await chip.textContent())?.includes("buyer@acme.test"))

      // Detail page renders upgraded Back button, Fact tiles, Line items Card, and invoice link.
      await page.getByRole("link", { name: "Pro plan" }).click()
      await page.waitForURL(/\/admin\/billing\/checkout-sessions\/cs_1$/)
      await page.getByRole("button", { name: "Back" }).waitFor()
      await page.getByText("Line items", { exact: true }).waitFor()
      await page.getByRole("link", { name: "View paid invoice" }).waitFor()
      await page.getByText("Expires", { exact: true }).waitFor()
    } finally {
      await context.close()
    }
  })

  it("supports editing existing allowances, meter validation, cancel error reset, saving new allowance, and updated PSPReadinessCard copy", async () => {
    const putCalls = []
    const existingAllowance = {
      key: "ai_quota",
      meter: "ai-requests",
      amount: "10",
      levels: [],
      usage_period: { interval: "1 week", kind: "fixed" },
      overage: "refuse",
      overrun: "require_estimate",
      max_rollover_amount: "20",
      min_rollover_amount: "0",
      preserve_overage_at_reset: false,
      revision: 3,
    }
    const storedAllowances = [existingAllowance]

    const { context, page } = await openHarness(
      "/admin/billing/catalog/metering",
      {
        handlers: {
          "GET /allowances": async (route) => {
            await route.fulfill({
              json: { data: storedAllowances, next_cursor: "" },
            })
          },
          "PUT /allowances/burst_limit": async (route, req) => {
            const body = req.postDataJSON()
            putCalls.push(body)
            const created = {
              key: "burst_limit",
              meter: body.meter ?? null,
              amount: body.amount,
              levels: body.levels ?? [],
              usage_period: body.usage_period ?? null,
              overage: body.overage ?? "refuse",
              overrun: body.overrun ?? "require_estimate",
              max_rollover_amount: body.max_rollover_amount ?? "0",
              min_rollover_amount: body.min_rollover_amount ?? "0",
              preserve_overage_at_reset: Boolean(
                body.preserve_overage_at_reset
              ),
              revision: 1,
            }
            storedAllowances.push(created)
            await route.fulfill({ json: created })
          },
          "GET /meters": async (route) => {
            await route.fulfill({
              json: {
                data: [
                  {
                    id: "mtr_1",
                    key: "ai-requests",
                    display_name: "AI requests",
                    aggregation: "count",
                    unit: "request",
                    price_id: null,
                    plan_price_ids: [],
                  },
                  {
                    id: "mtr_2",
                    key: "api-calls",
                    display_name: "API calls",
                    aggregation: "count",
                    unit: "call",
                    price_id: null,
                    plan_price_ids: [],
                  },
                ],
                next_cursor: "",
              },
            })
          },
          "GET /prices/price_1": async (route) => {
            await route.fulfill({
              json: {
                id: "price_1",
                product_id: "prod_1",
                display_name: "Monthly",
                currency: "USD",
                amount: "10.00",
                status: "active",
                fixed: { amount: "10.00", currency: "USD", interval: "month" },
              },
            })
          },
          "GET /products/prod_1": async (route) => {
            await route.fulfill({
              json: {
                id: "prod_1",
                slug: "pro",
                display_name: "Pro",
                status: "active",
                prices: [],
              },
            })
          },
          "GET /prices/price_1/history": async (route) => {
            await route.fulfill({ json: { data: [], next_cursor: "" } })
          },
          "POST /psps/routing-preview": async (route) => {
            await route.fulfill({
              json: {
                psp: "",
                rail: "",
                candidates: [
                  { psp: "stripe_main", rail: "stripe", skip: "not_armed" },
                ],
              },
            })
          },
        },
      }
    )

    try {
      const allowances = page.locator("section", {
        has: page.getByRole("heading", { name: "Allowances" }),
      })

      // Editing an existing allowance shows its meter in the Base UI combobox.
      await allowances.getByRole("button", { name: "Edit" }).click()
      const editMeter = allowances.getByRole("combobox", {
        name: "Meter",
        exact: true,
      })
      await editMeter.waitFor()
      assert.equal((await editMeter.textContent())?.trim(), "ai-requests")
      assert.equal(
        await allowances.getByLabel("Carries over at most").inputValue(),
        "20"
      )
      await allowances.getByRole("button", { name: "Cancel" }).click()

      // Adding a new allowance validates missing meter, clears error on Cancel, and saves when picked.
      await allowances.getByRole("button", { name: "Add allowance" }).click()
      const form = allowances.locator("form").filter({
        has: page.getByRole("button", { name: "Save allowance" }),
      })
      await form.waitFor()
      assert.equal(await form.locator("select").count(), 0)
      assert.equal(
        await form
          .locator('input[type="checkbox"]:not([aria-hidden="true"])')
          .count(),
        0
      )
      assert.equal(await form.locator('[role="switch"]').count(), 2)
      await form.getByText("When used up", { exact: true }).waitFor()
      assert.ok(
        (await form.textContent())?.includes(
          "Refuse — further requests are refused once the allowance is exhausted."
        )
      )

      await form.getByLabel("Allowance key").fill("burst_limit")
      await form.getByLabel("Amount", { exact: true }).fill("50")
      await form.getByRole("button", { name: "Save allowance" }).click()
      const errorAlert = form.getByRole("alert")
      await errorAlert.waitFor()
      assert.equal((await errorAlert.textContent())?.trim(), "Choose a meter")
      const meterCombo = form.getByRole("combobox", {
        name: "Meter",
        exact: true,
      })
      assert.equal(await meterCombo.getAttribute("aria-invalid"), "true")
      assert.equal(putCalls.length, 0)

      // Cancel clears formError cleanly on reopen.
      await form.getByRole("button", { name: "Cancel" }).click()
      await allowances.getByRole("button", { name: "Add allowance" }).click()
      await form.waitFor()
      assert.equal(await form.getByRole("alert").count(), 0)
      assert.equal(await meterCombo.getAttribute("aria-invalid"), null)

      // Pick a meter and save.
      await form.getByLabel("Allowance key").fill("burst_limit")
      await meterCombo.click()
      await page.getByRole("option", { name: "api-calls" }).click()
      await form.getByLabel("Amount", { exact: true }).fill("50")
      await form.getByRole("button", { name: "Save allowance" }).click()
      await allowances.getByText("burst_limit", { exact: true }).waitFor()
      assert.equal(putCalls.length, 1)
      assert.equal(putCalls[0].meter, "api-calls")
      assert.equal(putCalls[0].amount, "50")
      assert.equal(putCalls[0].overage, "refuse")

      // PSPReadinessCard renders updated copy.
      await page.goto(`${baseUrl}/admin/billing/catalog/prices/price_1`, {
        waitUntil: "domcontentloaded",
      })
      await page
        .getByText(
          "Configure or enable a payment provider under Settings › Payment providers, or update this price's selling methods."
        )
        .waitFor()
      assert.equal(await page.getByText("Not sent to provider").count(), 0)
    } finally {
      await context.close()
    }
  })

  it("invokes chunk preloader on Link hover and focus, resets PageBoundary on pathname change without remounting healthy children, and renders Dashboard synchronously on mount when cached", async () => {
    const context = await browser.newContext({
      viewport: { width: 1280, height: 800 },
    })
    const page = await context.newPage()
    try {
      await page.goto(`${baseUrl}/__perf-harness`, {
        waitUntil: "domcontentloaded",
      })
      await page.waitForFunction(() => Boolean(window.__PERF_MODS__))

      // 1. Hover/focus preloading on Link invokes the chunk preloader cleanly.
      await page.evaluate(() => {
        const { React, createRoot, flushSync, AdminRouter, Link } =
          window.__PERF_MODS__

        window.__PRELOADED__ = []
        const root = createRoot(document.getElementById("root"))
        window.__TEST_ROOT__ = root
        flushSync(() => {
          root.render(
            React.createElement(
              AdminRouter,
              {
                basePath: "/admin/billing",
                navigation: {
                  pathname: "/admin/billing",
                  search: "",
                  navigate: () => {},
                },
                onPreload: (pathname) => window.__PRELOADED__.push(pathname),
              },
              React.createElement(
                "nav",
                null,
                React.createElement(
                  Link,
                  { to: "/customers?status=active" },
                  "Customers"
                ),
                React.createElement(Link, { to: "/payments" }, "Payments"),
                React.createElement(
                  Link,
                  { to: "https://external.example/docs" },
                  "Docs"
                )
              )
            )
          )
        })
      })

      await page.getByRole("link", { name: "Customers" }).hover()
      await page.getByRole("link", { name: "Payments" }).focus()
      await page.getByRole("link", { name: "Docs" }).hover()
      const preloaded = await page.evaluate(() => window.__PRELOADED__)
      assert.deepEqual(preloaded, ["/customers", "/payments"])

      // 2. PageBoundary resets error state on pathname change without remounting
      //    healthy sibling children across normal route changes.
      const boundaryResult = await page.evaluate(() => {
        const { React, flushSync, AdminRouter, PageBoundary } =
          window.__PERF_MODS__

        let healthyMounts = 0
        function HealthySibling({ label }) {
          React.useEffect(() => {
            healthyMounts += 1
          }, [])
          return React.createElement("div", { "data-healthy": label }, label)
        }
        function MaybeThrow({ broken }) {
          if (broken) throw new Error("boom on broken route")
          return React.createElement("div", { "data-ok": "true" }, "OK")
        }

        const origConsoleError = console.error
        console.error = () => {}
        try {
          const root = window.__TEST_ROOT__
          const renderBoundary = (pathname, broken) => {
            flushSync(() => {
              root.render(
                React.createElement(
                  AdminRouter,
                  {
                    basePath: "/admin/billing",
                    navigation: {
                      pathname: "/admin/billing" + pathname,
                      search: "",
                      navigate: () => {},
                    },
                  },
                  React.createElement(
                    PageBoundary,
                    { pathname },
                    React.createElement(HealthySibling, { label: pathname }),
                    React.createElement(MaybeThrow, { broken })
                  )
                )
              )
            })
          }

          renderBoundary("/customers", false)
          const mountsAfterFirst = healthyMounts
          renderBoundary("/subscriptions", false)
          const mountsAfterHealthyNav = healthyMounts

          renderBoundary("/broken", true)
          const alertText =
            document.querySelector('[role="alert"]')?.textContent ?? ""

          renderBoundary("/recovered", false)
          const recoveredText =
            document.querySelector('[data-ok="true"]')?.textContent ?? ""
          const alertAfterRecovery = document.querySelector('[role="alert"]')

          return {
            mountsAfterFirst,
            mountsAfterHealthyNav,
            alertText,
            recoveredText,
            hasAlertAfterRecovery: Boolean(alertAfterRecovery),
          }
        } finally {
          console.error = origConsoleError
        }
      })

      assert.equal(boundaryResult.mountsAfterFirst, 1)
      assert.equal(
        boundaryResult.mountsAfterHealthyNav,
        1,
        "PageBoundary must not remount healthy children when pathname changes"
      )
      assert.ok(
        boundaryResult.alertText.includes("This page failed to load."),
        "PageBoundary must catch render errors"
      )
      assert.equal(boundaryResult.recoveredText, "OK")
      assert.equal(
        boundaryResult.hasAlertAfterRecovery,
        false,
        "PageBoundary must clear error state when pathname changes"
      )

      // 3. Dashboard renders synchronously on mount when data is cached even
      //    before any async ResizeObserver callback fires (zero blank frame).
      const dashboardSync = await page.evaluate(() => {
        const {
          React,
          flushSync,
          QueryClient,
          BillingAdminProvider,
          DashboardPage,
          useAdminServices,
        } = window.__PERF_MODS__

        const OriginalResizeObserver = window.ResizeObserver
        window.ResizeObserver = class NoopResizeObserver {
          observe() {}
          unobserve() {}
          disconnect() {}
        }

        try {
          const queryClient = new QueryClient({
            defaultOptions: {
              queries: { retry: false, staleTime: 60_000, gcTime: 60_000 },
            },
          })
          // Pre-seed dashboard layout and schema in TanStack Query cache so the
          // component mounts with cached data on the very first render.
          const cachedDashboard = {
            is_default: true,
            profile: {
              subscriptions: true,
              card_payments: true,
              usage: false,
              credits: false,
            },
            widgets: [
              {
                id: "heading-overview",
                title: "Members and revenue",
                viz: "heading",
                query: {
                  measures: ["cash"],
                  by: [],
                  grain: "auto",
                  range: { last: "30d" },
                },
                grid: { x: 0, y: 0, w: 12, h: 1 },
                fixed_range: false,
              },
            ],
          }
          const origFetch = window.fetch
          window.fetch = async () =>
            new Response(JSON.stringify({ data: [], next_cursor: "" }), {
              status: 200,
              headers: { "Content-Type": "application/json" },
            })

          const auth = {
            authFetch: (input, init) => window.fetch(input, init),
          }
          const access = {
            scope_id: "m_1",
            admin: "update",
            catalog: "update",
            merchant_config: "update",
            pending_actions: "update",
            deployment_incidents: "none",
            metrics: true,
          }
          const root = window.__TEST_ROOT__

          // Seed the exact namespaced dashboard & schema query keys, then mount
          // DashboardPage synchronously and check for immediate widget paint.
          function SeedAndMount() {
            const { adminQueries } = useAdminServices()
            const [ready, setReady] = React.useState(false)
            React.useLayoutEffect(() => {
              queryClient.setQueryData(
                adminQueries.dashboard().queryKey,
                cachedDashboard
              )
              queryClient.setQueryData(adminQueries.metricsSchema().queryKey, {
                measures: [],
                dimensions: [],
              })
              queryClient.setQueryData(adminQueries.psps().queryKey, {
                data: [
                  {
                    id: "psp_1",
                    key: "stripe",
                    rail: "stripe",
                    environment: "live",
                    active: true,
                    archived: false,
                    takes_new_payments: true,
                  },
                ],
                next_cursor: "",
              })
              setReady(true)
            }, [adminQueries])
            return ready ? React.createElement(DashboardPage) : null
          }

          flushSync(() => {
            root.render(
              React.createElement(
                BillingAdminProvider,
                {
                  baseUrl: window.location.origin + "/v1",
                  auth,
                  merchant: { id: "m_1", slug: "acme", display_name: "Acme" },
                  basePath: "/admin/billing",
                  navigation: {
                    pathname: "/admin/billing",
                    search: "",
                    navigate: () => {},
                  },
                  access,
                  queryClient,
                },
                React.createElement(SeedAndMount)
              )
            )
          })

          const headingRendered = Boolean(
            document.querySelector('[data-widget="heading-overview"]')
          )
          const containerWidth = Math.round(
            document
              .querySelector(".min-h-0.w-full")
              ?.getBoundingClientRect().width ?? 0
          )
          queryClient.clear()
          window.fetch = origFetch
          return { headingRendered, containerWidth }
        } finally {
          window.ResizeObserver = OriginalResizeObserver
        }
      })

      assert.ok(
        dashboardSync.containerWidth > 0,
        "test container must have non-zero width"
      )
      assert.equal(
        dashboardSync.headingRendered,
        true,
        "Dashboard must render widgets synchronously on mount via useLayoutEffect without waiting for ResizeObserver"
      )
    } finally {
      await context.close()
    }
  })

  it("preloads sidebar route chunks on hover in AdminShell and refreshes NotificationBell in the background on navigation without flashing Loading", async () => {
    let bellReads = 0
    const { context, page } = await openHarness("/admin/billing/customers", {
      handlers: {
        "GET /incidents": async (route, _req, url) => {
          if (
            url.searchParams.get("needs_person") === "true" &&
            url.searchParams.get("acknowledged") === "false"
          ) {
            bellReads += 1
            await route.fulfill({
              json: {
                data: [
                  {
                    id: "inc_1",
                    label: "Webhook failing",
                    severity: "high",
                    open_items: 1,
                    opened_at: "2026-06-01T10:00:00Z",
                    action: "Check endpoint",
                  },
                ],
                next_cursor: "",
              },
            })
            return
          }
          await route.fulfill({ json: { data: [], next_cursor: "" } })
        },
      },
    })
    try {
      const bell = page.getByRole("button", { name: "Notifications" })
      await bell.getByText("1").waitFor()
      const readsBeforeNav = bellReads
      assert.ok(readsBeforeNav >= 1)

      const requestedChunks = []
      page.on("request", (req) => {
        if (req.url().includes("/src/admin/pages/")) requestedChunks.push(req.url())
      })

      // Hovering a sidebar link not in idle warm-up preloads its page module
      // before clicking.
      await page
        .getByRole("link", { name: "Checkout sessions", exact: true })
        .hover()
      await page.waitForTimeout(150)
      assert.ok(
        requestedChunks.some((u) => u.includes("/src/admin/pages/checkout-sessions")),
        `expected hover to preload checkout-sessions chunk, saw: ${requestedChunks.join(", ")}`
      )

      // Navigating triggers background bell refresh while keeping cached badge visible.
      // Settings is a sidebar group; its General entry opens /settings.
      await page.getByRole("link", { name: "General", exact: true }).click()
      await page.waitForURL(/\/admin\/billing\/settings$/)
      assert.equal((await bell.textContent())?.trim(), "1")
      await page.waitForTimeout(300)
      assert.ok(
        bellReads > readsBeforeNav,
        "expected NotificationBell to refresh in background after navigation"
      )
    } finally {
      await context.close()
    }
  })

  it("resets detail page local state on entity-to-entity navigation while keeping it mounted across query-string changes", async () => {
    const makeIncident = (id, label) => ({
      id,
      kind: "webhook_refused",
      label,
      severity: "high",
      status: "open",
      needs_person: true,
      open_items: 1,
      items_dropped: 0,
      opened_at: "2026-06-01T10:00:00Z",
      last_seen_at: "2026-06-01T10:05:00Z",
      fix: "Check webhook configuration",
      actions: [],
    })

    const { context, page } = await openHarness(
      "/admin/billing/ops/incidents/inc_1",
      {
        handlers: {
          "GET /incidents/inc_1": async (route) => {
            await route.fulfill({ json: makeIncident("inc_1", "Incident One") })
          },
          "GET /incidents/inc_2": async (route) => {
            await route.fulfill({ json: makeIncident("inc_2", "Incident Two") })
          },
          "GET /incidents/inc_1/items": async (route) => {
            await route.fulfill({ json: { data: [], next_cursor: "" } })
          },
          "GET /incidents/inc_2/items": async (route) => {
            await route.fulfill({ json: { data: [], next_cursor: "" } })
          },
        },
      }
    )

    try {
      await page.getByRole("heading", { level: 1, name: "Incident One" }).waitFor()
      await page
        .getByTestId("incident-controls")
        .getByRole("button", { name: "Resolve" })
        .click()
      const dialog = page.getByRole("dialog")
      await dialog.waitFor()
      await dialog.getByRole("textbox").fill("Draft note for inc_1")

      // Changing only query params keeps the current page mounted with its local state.
      await page.evaluate(() => {
        window.history.pushState(
          null,
          "",
          "/admin/billing/ops/incidents/inc_1?view=all"
        )
        window.dispatchEvent(new PopStateEvent("popstate"))
      })
      await page.waitForFunction(
        () => new URL(window.location.href).searchParams.get("view") === "all"
      )
      assert.equal(await dialog.count(), 1)
      assert.equal(
        await dialog.getByRole("textbox").inputValue(),
        "Draft note for inc_1"
      )

      // Navigating to another entity on the same detail route resets local component state.
      await page.evaluate(() => {
        window.history.pushState(null, "", "/admin/billing/ops/incidents/inc_2")
        window.dispatchEvent(new PopStateEvent("popstate"))
      })
      await page.getByRole("heading", { level: 1, name: "Incident Two" }).waitFor()
      assert.equal(
        await page.getByRole("dialog").count(),
        0,
        "Resolve dialog must close when navigating from inc_1 to inc_2"
      )
      await page
        .getByTestId("incident-controls")
        .getByRole("button", { name: "Resolve" })
        .click()
      await dialog.waitFor()
      assert.equal(
        await dialog.getByRole("textbox").inputValue(),
        "",
        "Resolve form state must reset cleanly for inc_2"
      )
    } finally {
      await context.close()
    }
  })

  it("exposes Payment providers in Settings sidebar and redirects /settings?tab=psps to /settings/psps", async () => {
    // Each /configuration read with the page URL it was made from: the
    // redirect must land before Settings reads it, and a caller without
    // merchant configuration access never reads it.
    let configReads = []
    const handlers = {
      "GET /configuration": async (route) => {
        configReads.push(route.request().frame().url())
        await route.fulfill({ json: baseMerchantConfiguration })
      },
      "GET /psps": async (route) => {
        await route.fulfill({ json: { data: [] } })
      },
      "GET /card-vaults": async (route) => {
        await route.fulfill({ json: { data: [] } })
      },
    }

    // 1. Legacy bookmark /settings?tab=psps redirects to /settings/psps before
    // any read; the PSPs tab then reads the configuration itself (outbound IPs).
    const redirected = await openHarness("/admin/billing/settings?tab=psps", {
      handlers,
    })
    try {
      await redirected.page.waitForURL(/\/admin\/billing\/settings\/psps$/)
      await redirected.page
        .getByRole("heading", { name: "PSPs", exact: true })
        .waitFor()
      await redirected.page
        .getByRole("heading", { name: "Card vaults", exact: true })
        .waitFor()
      assert.deepEqual(
        configReads.filter((url) => !/\/admin\/billing\/settings\/psps$/.test(url)),
        [],
        "Legacy /settings?tab=psps must redirect before /configuration is read"
      )
      assert.equal(
        await redirected.page
          .locator('nav[aria-label="breadcrumb"]')
          .textContent()
          .then((t) => t?.includes("Payment providers")),
        true,
        "Breadcrumb must show Payment providers on /settings/psps"
      )
      const pspSubLink = redirected.page.locator(
        'a[data-sidebar="menu-button"][href="/admin/billing/settings/psps"]'
      )
      const generalSubLink = redirected.page.locator(
        'a[data-sidebar="menu-button"][href="/admin/billing/settings"]'
      )
      await pspSubLink.waitFor()
      assert.notEqual(
        await pspSubLink.getAttribute("data-active"),
        null,
        "Payment providers sidebar sub-link must be active on /settings/psps"
      )
      assert.equal(
        await generalSubLink.getAttribute("data-active"),
        null,
        "General sidebar sub-link must not be active on /settings/psps"
      )
    } finally {
      await redirected.context.close()
    }

    // 2. Settings sidebar lists General, Payment providers, and Tax; Settings > General has no PSPs tab.
    const general = await openHarness("/admin/billing/settings", { handlers })
    try {
      await general.page
        .getByRole("heading", { name: "Merchant profile" })
        .waitFor()
      assert.equal(
        await general.page.getByRole("tab", { name: "PSPs" }).count(),
        0,
        "Settings > General must not render a PSPs tab"
      )
      const generalSubLink = general.page.locator(
        'a[data-sidebar="menu-button"][href="/admin/billing/settings"]'
      )
      const pspLink = general.page.locator(
        'a[data-sidebar="menu-button"][href="/admin/billing/settings/psps"]'
      )
      await generalSubLink.waitFor()
      await pspLink.waitFor()
      assert.equal((await pspLink.textContent())?.trim(), "Payment providers")
      await general.page
        .locator(
          'a[data-sidebar="menu-button"][href="/admin/billing/settings/tax"]'
        )
        .waitFor()

      await pspLink.click()
      await general.page.waitForURL(/\/admin\/billing\/settings\/psps$/)
      await general.page
        .getByRole("heading", { name: "PSPs", exact: true })
        .waitFor()
      assert.notEqual(
        await pspLink.getAttribute("data-active"),
        null,
        "Payment providers sidebar sub-link must be active after clicking it"
      )
      assert.equal(
        await generalSubLink.getAttribute("data-active"),
        null,
        "General sidebar sub-link must not be active after navigating to /settings/psps"
      )
    } finally {
      await general.context.close()
    }

    // 3. Denied-access caller visiting legacy /settings?tab=psps lands on NoAccess.
    configReads = []
    const denied = await openHarness("/admin/billing/settings?tab=psps", {
      access: { ...emptyAccess, admin: "read", merchant_config: "none" },
      handlers,
    })
    try {
      await denied.page.waitForURL(/\/admin\/billing\/settings\/psps$/)
      await denied.page
        .getByRole("heading", {
          name: "You don't have access to merchant configuration",
        })
        .waitFor()
      assert.deepEqual(configReads, [], "a caller without access never reads /configuration")
    } finally {
      await denied.context.close()
    }
  })

  it("enforces Add PSP / Edit PSP field parity and runs post-create webhook onboarding with concrete IDs, CAS retry, Skip, Escape reset, and non-webhook close", async () => {
    const rails = [
      {
        rail: "nmi",
        display_name: "Credit Card",
        account_fields: ["gateway_id"],
        fields: ["tokenization_key"],
        credential_keys: ["security_key", "webhook_signing_secret"],
        environments: ["live", "test", "sandbox"],
      },
      {
        rail: "stripe",
        display_name: "Stripe",
        account_fields: ["account_id"],
        fields: ["publishable_key"],
        credential_keys: [
          "secret_key",
          "webhook_signing_secret",
          "webhook_signing_secret_thin",
        ],
        environments: ["live", "test"],
      },
      {
        rail: "ccbill",
        display_name: "Credit Card",
        account_fields: ["client_accnum"],
        fields: [],
        credential_keys: [
          "datalink_username",
          "datalink_password",
          "webhook_token",
        ],
        environments: ["live", "sandbox"],
      },
      {
        rail: "solana",
        display_name: "Solana",
        account_fields: ["treasury"],
        fields: [],
        credential_keys: [],
        environments: ["mainnet", "devnet", "testnet"],
      },
    ]

    const storedPsps = []
    const createBodies = []
    const patchCalls = []
    let pspListGets = 0
    let nmiPatchAttempt = 0
    let releaseSolanaCreate = null
    let solanaCreateStarted = null
    const solanaCreateStartedPromise = new Promise((resolve) => {
      solanaCreateStarted = resolve
    })

    const handlers = {
      "GET /config": async (route) => {
        await route.fulfill({
          json: {
            ...baseConfig,
            public_url: "https://billing.example.com",
            rails,
          },
        })
      },
      "GET /psps": async (route) => {
        pspListGets += 1
        await route.fulfill({
          json: { data: [...storedPsps], next_cursor: "" },
        })
      },
      "POST /psps": async (route) => {
        const body = route.request().postDataJSON()
        if (body.rail === "solana") {
          solanaCreateStarted()
          await new Promise((resolve) => {
            releaseSolanaCreate = resolve
          })
        }
        createBodies.push(body)
        const id = `psp_${body.rail}_${storedPsps.length + 1}`
        const def = rails.find((r) => r.rail === body.rail)
        const autoCCBillToken =
          body.rail === "ccbill"
            ? body.credentials?.webhook_token ||
              "0123456789abcdefghijklmnopqrstuvwxyzABCD"
            : null
        const creds = Object.fromEntries(
          (def?.credential_keys ?? []).map((key) => [
            key,
            {
              configured: Boolean(
                body.credentials?.[key] ||
                  (key === "webhook_token" && autoCCBillToken)
              ),
              required:
                key === "security_key" || key === "secret_key" || key === "salt",
              validated_at: null,
            },
          ])
        )
        const created = {
          id,
          key: body.key,
          rail: body.rail,
          environment: body.environment,
          archived: false,
          takes_new_payments: false,
          open_obligations: 0,
          armed: true,
          status: "active",
          status_reason: null,
          freshness: { status: "fresh" },
          gateway_id: body.gateway_id,
          account_id: body.account_id,
          client_accnum: body.client_accnum,
          subaccounts:
            body.rail === "ccbill"
              ? (body.subaccounts ?? []).map((s) => ({
                  subaccount: s.subaccount,
                  default: Boolean(s.default),
                  salt_configured: Boolean(s.salt),
                }))
              : undefined,
          treasury: body.treasury,
          tokenization_key: body.tokenization_key,
          publishable_key: body.publishable_key,
          card_vault: body.card_vault,
          card_storage_options:
            body.rail === "nmi" || body.rail === "stripe" ? [""] : [],
          credentials: creds,
          ...(autoCCBillToken
            ? {
                webhook_secret_ring: {
                  current: {
                    id: "sec_ccbill_auto_1",
                    value: autoCCBillToken,
                    hint: `…${autoCCBillToken.slice(-4)}`,
                    created_at: "2026-12-07T00:00:00Z",
                  },
                },
              }
            : {}),
          revision: 1,
          created_at: "2026-12-07T00:00:00Z",
          updated_at: "2026-12-07T00:00:00Z",
        }
        storedPsps.push(created)
        await route.fulfill({ status: 201, json: created })
      },
      "PATCH /psps/psp_nmi_1": async (route) => {
        const id = "psp_nmi_1"
        const body = route.request().postDataJSON()
        patchCalls.push({ id, body })
        const existing = storedPsps.find((p) => p.id === id)
        if (nmiPatchAttempt === 0) {
          nmiPatchAttempt += 1
          existing.revision = 2
          // Match real Go backend's metadata-less 409 revision_mismatch response.
          await route.fulfill({
            status: 409,
            json: {
              error: {
                code: "revision_mismatch",
                message: "PSP changed since it was read",
              },
            },
          })
          return
        }
        existing.revision += 1
        for (const [k, v] of Object.entries(body.credentials ?? {})) {
          if (v) {
            existing.credentials[k] = {
              ...(existing.credentials[k] ?? { required: false, validated_at: null }),
              configured: true,
            }
          }
        }
        await route.fulfill({ status: 200, json: existing })
      },
      "PATCH /psps/psp_stripe_2": async (route) => {
        patchCalls.push({ id: "psp_stripe_2", body: route.request().postDataJSON() })
        await route.fulfill({ status: 200, json: storedPsps[1] })
      },
      "PATCH /psps/psp_ccbill_3": async (route) => {
        patchCalls.push({ id: "psp_ccbill_3", body: route.request().postDataJSON() })
        await route.fulfill({ status: 200, json: storedPsps[2] })
      },
      "GET /card-vaults": async (route) => {
        await route.fulfill({ json: { data: [], next_cursor: "" } })
      },
      "GET /controls": async (route) => {
        await route.fulfill({ json: { writes: "open", revision: 1 } })
      },
    }

    const { context, page } = await openHarness("/admin/billing/settings/psps", {
      handlers,
    })

    try {
      const pspSection = page
        .locator("section")
        .filter({ has: page.getByRole("heading", { name: "PSPs", exact: true }) })
      await pspSection.getByText("No PSPs configured.").waitFor()
      const getsBeforeCreate = pspListGets

      // 1. Add NMI PSP: Step 1 shows tokenization_key + security_key, hides webhook URL & webhook_signing_secret.
      await pspSection.getByRole("button", { name: "Add PSP" }).click()
      const dialog = page.getByRole("dialog")
      await dialog.waitFor()
      await dialog.getByRole("combobox", { name: "Payment rail" }).click()
      await page.getByRole("option", { name: "NMI" }).click()

      await dialog.getByLabel("Tokenization key").waitFor()
      assert.equal(
        await dialog.getByTestId("psp-webhook-setup").count(),
        0,
        "Add PSP Step 1 must not render webhook setup panel"
      )
      assert.equal(
        await dialog.locator('input[name="webhook_signing_secret"]').count(),
        0,
        "Add PSP Step 1 must not render webhook_signing_secret"
      )
      await dialog.locator('input[name="security_key"]').waitFor()

      await dialog.getByLabel("Name").fill("nmi-main")
      await dialog.getByLabel("Gateway ID").fill("579145")
      await dialog.getByLabel("Tokenization key").fill("tok_live_abc")
      await dialog.locator('input[name="security_key"]').fill("sec_live_123")
      await dialog.getByRole("button", { name: "Add PSP" }).click()

      // Step 2: Set up webhooks with concrete gateway_id pre-filled (never <gateway_id>).
      await dialog.getByRole("heading", { name: "Set up webhooks" }).waitFor()
      assert.ok(
        (await dialog.textContent())?.includes("nmi-main"),
        "Step 2 must confirm created PSP key"
      )
      const nmiWebhookUrl = (
        await dialog.getByTestId("psp-webhook-url").textContent()
      )?.trim()
      assert.equal(
        nmiWebhookUrl,
        "https://billing.example.com/v1/webhooks/nmi/579145"
      )
      assert.equal(nmiWebhookUrl?.includes("<gateway_id>"), false)
      assert.equal(createBodies.length, 1)
      assert.deepEqual(createBodies[0], {
        key: "nmi-main",
        rail: "nmi",
        environment: "live",
        gateway_id: "579145",
        tokenization_key: "tok_live_abc",
        credentials: { security_key: "sec_live_123" },
      })

      // PSP list must refresh immediately after POST /v1/psps even while Step 2 is open.
      // (Use CSS selector while the modal dialog marks background content aria-hidden.)
      await page.locator('tr[data-psp="nmi-main"]').waitFor()
      assert.ok(pspListGets > getsBeforeCreate)

      // Save webhook secret is disabled until entered, handles CAS revision_mismatch retry, then closes cleanly.
      const saveWebhookBtn = dialog.getByRole("button", {
        name: "Save webhook secret",
      })
      assert.equal(await saveWebhookBtn.isDisabled(), true)
      await dialog
        .locator('input[name="webhook_signing_secret"]')
        .fill("whsec_nmi_123")
      assert.equal(await saveWebhookBtn.isDisabled(), false)

      // First click hits real backend's metadata-less 409 revision_mismatch (rev 1 -> 2),
      // refetches GET /v1/psps to pick up revision 2, and keeps dialog open with entered secret intact.
      const getsBeforeConflict = pspListGets
      const firstPatch = page.waitForResponse(
        (res) =>
          res.request().method() === "PATCH" &&
          res.url().includes("/psps/psp_nmi_1")
      )
      const refetchAfterConflict = page.waitForResponse(
        (res) =>
          res.request().method() === "GET" &&
          new URL(res.url()).pathname.endsWith("/v1/psps")
      )
      await saveWebhookBtn.click()
      assert.equal((await firstPatch).status(), 409)
      assert.equal((await refetchAfterConflict).status(), 200)
      assert.ok(pspListGets > getsBeforeConflict)
      await dialog.getByRole("heading", { name: "Set up webhooks" }).waitFor()
      assert.equal(
        await dialog
          .locator('input[name="webhook_signing_secret"]')
          .inputValue(),
        "whsec_nmi_123"
      )
      // Retry click succeeds with expected_revision: 2.
      await saveWebhookBtn.click()
      await dialog.waitFor({ state: "hidden" })

      assert.equal(patchCalls.length, 2)
      assert.deepEqual(patchCalls[0], {
        id: "psp_nmi_1",
        body: {
          expected_revision: 1,
          credentials: { webhook_signing_secret: "whsec_nmi_123" },
        },
      })
      assert.deepEqual(patchCalls[1], {
        id: "psp_nmi_1",
        body: {
          expected_revision: 2,
          credentials: { webhook_signing_secret: "whsec_nmi_123" },
        },
      })

      // Edit PSP for nmi-main also shows tokenization_key and concrete gateway_id in Webhook URL.
      await pspSection
        .locator('tr[data-psp="nmi-main"]')
        .getByRole("button", { name: "Edit" })
        .click()
      const editDialog = page.getByRole("dialog")
      await editDialog.waitFor()
      assert.equal(
        await editDialog.getByLabel("Tokenization key").inputValue(),
        "tok_live_abc"
      )
      assert.equal(
        (await editDialog.getByTestId("psp-webhook-url").textContent())?.trim(),
        "https://billing.example.com/v1/webhooks/nmi/579145"
      )
      await page.keyboard.press("Escape")
      await editDialog.waitFor({ state: "hidden" })

      // 2. Add Stripe PSP: Step 1 shows publishable_key + secret_key, hides webhook inputs; Step 2 allows Skip for now.
      await pspSection.getByRole("button", { name: "Add PSP" }).click()
      await dialog.waitFor()
      await dialog.getByRole("heading", { name: "Add a PSP" }).waitFor()
      await dialog.getByRole("combobox", { name: "Payment rail" }).click()
      await page.getByRole("option", { name: "Stripe" }).click()

      await dialog.getByLabel("Publishable key").waitFor()
      assert.equal(await dialog.getByTestId("psp-webhook-setup").count(), 0)
      assert.equal(
        await dialog.locator('input[name="webhook_signing_secret"]').count(),
        0
      )
      assert.equal(
        await dialog.locator('input[name="webhook_signing_secret_thin"]').count(),
        0
      )

      await dialog.getByLabel("Name").fill("stripe-main")
      await dialog.getByLabel("Account ID").fill("acct_live_999")
      await dialog.getByLabel("Publishable key").fill("pk_live_123")
      await dialog.locator('input[name="secret_key"]').fill("sk_live_456")
      await dialog.getByRole("button", { name: "Add PSP" }).click()

      await dialog.getByRole("heading", { name: "Set up webhooks" }).waitFor()
      assert.equal(
        (await dialog.getByTestId("psp-webhook-url").textContent())?.trim(),
        "https://billing.example.com/v1/webhooks/stripe/acct_live_999"
      )
      assert.deepEqual(createBodies[1], {
        key: "stripe-main",
        rail: "stripe",
        environment: "live",
        account_id: "acct_live_999",
        publishable_key: "pk_live_123",
        credentials: { secret_key: "sk_live_456" },
      })

      await dialog.getByRole("button", { name: "Skip for now" }).click()
      await dialog.waitFor({ state: "hidden" })
      assert.equal(
        patchCalls.length,
        2,
        "Skip for now must not issue a PATCH request"
      )
      await pspSection.locator('tr[data-psp="stripe-main"]').waitFor()

      // 3. Add CCBill PSP: Step 1 hides webhook_token; Step 2 shows concrete accnum-subacc; Escape resets state cleanly.
      await pspSection.getByRole("button", { name: "Add PSP" }).click()
      await dialog.waitFor()
      await dialog.getByRole("heading", { name: "Add a PSP" }).waitFor()
      await dialog.getByRole("combobox", { name: "Payment rail" }).click()
      await page.getByRole("option", { name: "CCBill" }).click()

      assert.equal(await dialog.getByTestId("psp-webhook-setup").count(), 0)
      assert.equal(await dialog.locator('input[name="webhook_token"]').count(), 0)
      await dialog.getByTestId("ccbill-subaccounts-editor").waitFor()

      await dialog.getByLabel("Name", { exact: true }).fill("ccbill-main")
      await dialog.getByLabel("Client account number").fill("945280")
      await dialog.getByLabel("Subaccount number").first().fill("0000")
      await dialog.locator('input[name="salt.0000"]').fill("salt_secret")
      await dialog.getByRole("button", { name: "Add PSP" }).click()

      await dialog.getByRole("heading", { name: "Set up webhooks" }).waitFor()
      assert.equal(
        (await dialog.getByTestId("psp-webhook-url").textContent())?.trim(),
        "https://billing.example.com/v1/webhooks/ccbill/945280/0123456789abcdefghijklmnopqrstuvwxyzABCD"
      )
      assert.equal(await dialog.locator('input[name="webhook_token"]').count(), 0)
      await dialog.getByTestId("ccbill-rotate-webhook-token").waitFor()
      assert.equal(
        await dialog.getByTestId("ccbill-generate-webhook-token").count(),
        0
      )
      await dialog.getByRole("button", { name: "Done" }).waitFor()
      await page.keyboard.press("Escape")
      await dialog.waitFor({ state: "hidden" })

      // 4. Re-opening Add PSP starts fresh on Step 1; Solana closes immediately after create without Step 2.
      await pspSection.getByRole("button", { name: "Add PSP" }).click()
      await dialog.waitFor()
      await dialog.getByRole("heading", { name: "Add a PSP" }).waitFor()
      assert.equal(await dialog.getByTestId("psp-webhook-onboarding").count(), 0)

      await dialog.getByRole("combobox", { name: "Payment rail" }).click()
      await page.getByRole("option", { name: "Solana" }).click()
      await dialog.getByLabel("Name").fill("solana-main")
      await dialog
        .getByLabel("Treasury Address")
        .fill("11111111111111111111111111111111")
      await dialog.getByRole("button", { name: "Add PSP" }).click()
      await solanaCreateStartedPromise
      // While Step 1 POST /v1/psps is in flight, Cancel is disabled and Escape cannot close the dialog.
      assert.equal(
        await dialog.getByRole("button", { name: "Cancel" }).isDisabled(),
        true,
        "Step 1 Cancel button must be disabled while POST /v1/psps is in flight"
      )
      await page.keyboard.press("Escape")
      assert.equal(
        await dialog.isVisible(),
        true,
        "Escape must not close Add PSP dialog while POST /v1/psps is in flight"
      )
      releaseSolanaCreate()

      await dialog.waitFor({ state: "hidden" })
      assert.equal(
        await page.getByTestId("psp-webhook-onboarding").count(),
        0,
        "Solana must not show post-create webhook onboarding step"
      )
      await pspSection.locator('tr[data-psp="solana-main"]').waitFor()
    } finally {
      await context.close()
    }
  })
})
