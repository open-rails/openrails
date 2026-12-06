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
      import { AdminConsole } from "/src/index.ts"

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
        name: "billing-admin-test-harness",
        configureServer(viteServer) {
          viteServer.middlewares.use(async (req, res, next) => {
            const url = req.url ?? ""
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

describe("billing-admin audit browser component regressions", () => {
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

  it("shows an error alert with Retry on Settings > PSPs, recovers on retry, and masks PSP & Card Vault secret inputs without type=password", async () => {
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
      "/admin/billing/settings?tab=psps",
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
          "Configure or enable a payment provider under Settings › PSPs, or update this price's selling methods."
        )
        .waitFor()
      assert.equal(await page.getByText("Not sent to provider").count(), 0)
    } finally {
      await context.close()
    }
  })
})
