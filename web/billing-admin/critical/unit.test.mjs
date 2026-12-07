import assert from "node:assert/strict"
import fs from "node:fs"
import path from "node:path"
import { after, before, describe, it } from "node:test"
import React from "react"
import { renderToStaticMarkup } from "react-dom/server"
import { QueryClient } from "@tanstack/react-query"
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

const stubAuth = {
  authFetch: async () =>
    new Response(JSON.stringify({}), {
      status: 200,
      headers: { "Content-Type": "application/json" },
    }),
}

let ssr
let areaOf
let firstArea
let billingNav
let AdminConsole
let WARM_ADMIN_ROUTES
let toAdminRelativePath
let createAdminQueryClient
let createAdminServices

before(async () => {
  ssr = await createServer({
    root,
    configFile: path.join(root, "vite.config.ts"),
    logLevel: "silent",
    server: { middlewareMode: true },
    appType: "custom",
  })
  ;({ areaOf } = await ssr.ssrLoadModule("/src/billing-admin.tsx"))
  ;({ firstArea } = await ssr.ssrLoadModule("/src/pages/dashboard/index.tsx"))
  ;({ billingNav } = await ssr.ssrLoadModule("/src/navigation.tsx"))
  ;({ AdminConsole } = await ssr.ssrLoadModule("/src/console.tsx"))
  ;({ WARM_ADMIN_ROUTES, toAdminRelativePath } =
    await ssr.ssrLoadModule("/src/routes.tsx"))
  ;({ createAdminQueryClient } = await ssr.ssrLoadModule(
    "/src/lib/query-client.ts"
  ))
  ;({ createAdminServices } = await ssr.ssrLoadModule("/src/context.tsx"))
})

after(async () => {
  await ssr?.close()
})

function renderConsole(pathname, access, extraProps = {}) {
  const queryClient = new QueryClient({
    defaultOptions: { queries: { gcTime: 0, retry: false } },
  })
  try {
    return renderToStaticMarkup(
      React.createElement(AdminConsole, {
        billingBaseUrl: "https://example.test/v1",
        auth: stubAuth,
        merchant: { id: "m_1", slug: "acme", display_name: "Acme" },
        navigation: { pathname, search: "", navigate: () => {} },
        queryClient,
        access: { ...emptyAccess, ...access },
        account: { name: "operator@example.test", onSignOut: () => {} },
        ...extraProps,
      })
    )
  } finally {
    queryClient.clear()
  }
}

describe("billing-admin unit checks (browser-free)", () => {
  it("maps /data/provider-imports routes to merchant configuration in areaOf", () => {
    assert.deepEqual(areaOf("/data/provider-imports", emptyAccess), {
      name: "merchant configuration",
      allowed: false,
    })
    assert.deepEqual(
      areaOf("/data/provider-imports/imp_1/records", emptyAccess),
      {
        name: "merchant configuration",
        allowed: false,
      }
    )
    assert.deepEqual(
      areaOf("/data/provider-imports", {
        ...emptyAccess,
        merchant_config: "read",
      }),
      {
        name: "merchant configuration",
        allowed: true,
      }
    )
  })

  it("redirects pending_actions-only callers to /ops/pending-actions in firstArea", () => {
    assert.equal(
      firstArea({ ...emptyAccess, pending_actions: "read" }),
      "/ops/pending-actions"
    )
    assert.equal(
      firstArea({ ...emptyAccess, pending_actions: "update" }),
      "/ops/pending-actions"
    )
    assert.equal(
      firstArea({ ...emptyAccess, merchant_config: "read" }),
      "/settings"
    )
    assert.equal(firstArea({ ...emptyAccess, admin: "read" }), "/customers")
    assert.equal(firstArea({ ...emptyAccess, catalog: "read" }), "/catalog")
    assert.equal(firstArea(emptyAccess), "/settings")
  })

  it("exposes Provider imports directly and distinct icons for Payments, Checkout sessions, and Invoices", () => {
    const nav = billingNav(
      {
        ...emptyAccess,
        admin: "read",
        catalog: "read",
        merchant_config: "read",
      },
      "/admin/billing"
    )
    const providerImports = nav.items.find(
      (item) => item.title === "Provider imports"
    )
    assert.ok(providerImports)
    assert.equal(providerImports.href, "/admin/billing/data/provider-imports")
    assert.equal(providerImports.items, undefined)
    assert.equal(
      nav.items.some((item) => item.title === "Data"),
      false
    )

    const payments = nav.items.find((item) => item.title === "Payments")
    const checkouts = nav.items.find(
      (item) => item.title === "Checkout sessions"
    )
    const invoices = nav.items.find((item) => item.title === "Invoices")
    assert.ok(payments?.icon && checkouts?.icon && invoices?.icon)
    assert.notEqual(payments.icon, checkouts.icon)
    assert.notEqual(payments.icon, invoices.icon)
    assert.notEqual(checkouts.icon, invoices.icon)
  })

  it("gates AdminConsole Settings sidebar on merchant_config or host settingsTabs and renders NoAccess on /data/provider-imports", () => {
    const deniedHtml = renderConsole("/admin/billing/data/provider-imports", {
      admin: "read",
    })
    assert.ok(deniedHtml.includes("merchant configuration"))
    assert.equal(deniedHtml.includes('href="/admin/billing/settings"'), false)

    const configHtml = renderConsole("/admin/billing/customers", {
      admin: "read",
      merchant_config: "read",
    })
    assert.ok(configHtml.includes('href="/admin/billing/settings"'))

    const hostTabsHtml = renderConsole(
      "/admin/billing/customers",
      { admin: "read" },
      {
        settingsTabs: [
          {
            value: "custom",
            title: "Custom",
            element: React.createElement("div"),
          },
        ],
      }
    )
    assert.ok(hostTabsHtml.includes('href="/admin/billing/settings"'))
  })

  it("resolves host paths for route preloading and warms core sidebar routes", () => {
    assert.equal(
      toAdminRelativePath("/admin/billing", "/admin/billing"),
      "/"
    )
    assert.equal(
      toAdminRelativePath("/admin/billing/customers?page=2#top", "/admin/billing"),
      "/customers"
    )
    assert.equal(
      toAdminRelativePath("/admin/access/members", "/admin/billing"),
      null
    )
    assert.equal(
      toAdminRelativePath("https://example.test/customers", "/admin/billing"),
      null
    )
    assert.equal(toAdminRelativePath("/payments?status=paid"), "/payments")

    for (const route of [
      "/",
      "/customers",
      "/subscriptions",
      "/payments",
      "/invoices",
      "/catalog",
      "/settings",
      "/ops/connections",
      "/ops/incidents",
    ]) {
      assert.ok(
        WARM_ADMIN_ROUTES.includes(route),
        `expected ${route} in WARM_ADMIN_ROUTES`
      )
    }
  })

  it("configures tuned TanStack Query staleTime tiers and drops lucide-react", () => {
    const qc = createAdminQueryClient("unit-test")
    assert.equal(qc.getDefaultOptions().queries?.staleTime, 30_000)

    const services = createAdminServices({
      namespace: "unit-test",
      isCurrent: () => true,
      baseUrl: "https://example.test/v1",
      auth: stubAuth,
      merchant: { id: "m_1", slug: "acme" },
    })
    const { adminQueries } = services

    for (const opts of [
      adminQueries.psps(),
      adminQueries.cardVaults(),
      adminQueries.merchantConfiguration(),
      adminQueries.merchantControls(),
      adminQueries.dashboard(),
    ]) {
      assert.ok(
        typeof opts.staleTime === "number" && opts.staleTime >= 5 * 60_000,
        `expected >= 5m staleTime for ${JSON.stringify(opts.queryKey)}`
      )
    }

    for (const opts of [
      adminQueries.allProducts(),
      adminQueries.allPrices(),
      adminQueries.allUsageMeters(),
    ]) {
      assert.ok(
        typeof opts.staleTime === "number" && opts.staleTime >= 2 * 60_000,
        `expected >= 2m staleTime for ${JSON.stringify(opts.queryKey)}`
      )
    }

    const bellOpts = adminQueries.notifications(true)
    assert.ok(
      typeof bellOpts.staleTime === "number" && bellOpts.staleTime >= 60_000
    )
    assert.equal(
      bellOpts.placeholderData,
      undefined,
      "notifications must not use keepPreviousData to prevent cross-merchant incident leaks"
    )

    const manifest = JSON.parse(
      fs.readFileSync(path.join(root, "package.json"), "utf8")
    )
    assert.equal("lucide-react" in (manifest.dependencies ?? {}), false)
  })
})
