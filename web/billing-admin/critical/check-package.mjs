import assert from "node:assert/strict"
import { execFileSync } from "node:child_process"
import fs from "node:fs"
import os from "node:os"
import path from "node:path"
import { pathToFileURL } from "node:url"

// Exercise the packed @openrails/billing-admin artifact using the already-built dist.
const root = path.resolve(import.meta.dirname, "..")
const temp = fs.mkdtempSync(path.join(os.tmpdir(), "openrails-admin-package-"))
try {
  execFileSync("pnpm", ["pack", "--pack-destination", temp], {
    cwd: root,
    stdio: "pipe",
  })
  const archives = fs.readdirSync(temp).filter((name) => name.endsWith(".tgz"))
  assert.equal(archives.length, 1)
  execFileSync("tar", ["-xzf", path.join(temp, archives[0]), "-C", temp])
  const packed = path.join(temp, "package")
  const manifest = JSON.parse(
    fs.readFileSync(path.join(packed, "package.json"), "utf8")
  )

  function check(value) {
    if (typeof value === "object") {
      for (const nested of Object.values(value)) check(nested)
      return
    }
    if (typeof value !== "string") return
    assert.ok(
      fs.existsSync(path.join(packed, value)),
      `missing packed export ${value}`
    )
  }
  check(manifest.exports)

  assert.ok(
    !fs.existsSync(path.join(packed, "critical")),
    "fixture drivers must not enter the published artifact"
  )
  assert.equal(manifest.peerDependencies?.react, ">=18 <20")
  assert.equal(manifest.peerDependencies?.["react-dom"], ">=18 <20")
  assert.equal(manifest.peerDependencies?.["@tanstack/react-query"], ">=5 <6")
  assert.equal(
    "@openrails/auth-ui" in (manifest.dependencies ?? {}),
    false,
    "@openrails/billing-admin must not depend on @openrails/auth-ui"
  )
  assert.equal(
    "@openrails/auth-ui" in (manifest.peerDependencies ?? {}),
    false,
    "@openrails/billing-admin must not peer-depend on @openrails/auth-ui"
  )

  const css = fs.readFileSync(path.join(packed, "dist/styles.css"), "utf8")
  assert.ok(
    css.includes(".orba"),
    "admin stylesheet must be scoped under .orba"
  )
  assert.equal(
    css.includes("orck"),
    false,
    "admin stylesheet must not contain buyer .orck / data-orck-theme / --orck- tokens"
  )
  assert.ok(
    css.includes(".orba[data-orba-theme=light]") ||
      css.includes('.orba[data-orba-theme="light"]'),
    "admin stylesheet must define light theme tokens on .orba[data-orba-theme=light]"
  )
  assert.ok(
    css.includes(".orba[data-orba-theme=dark]") ||
      css.includes('.orba[data-orba-theme="dark"]'),
    "admin stylesheet must define dark theme tokens on .orba[data-orba-theme=dark]"
  )
  assert.ok(
    css.includes("--sidebar:"),
    "admin stylesheet must include sidebar theme tokens"
  )
  assert.ok(
    css.includes("-webkit-text-security"),
    "admin stylesheet must include masked secret input styling"
  )
  assert.equal(
    css.includes("orba-tw-orba-"),
    false,
    "isolateCss must not double-prefix Tailwind custom properties (e.g. --orba-tw-enter-opacity)"
  )

  const distFiles = fs
    .readdirSync(path.join(packed, "dist"))
    .filter((f) => f.endsWith(".js") || f.endsWith(".d.ts"))
  for (const file of distFiles) {
    const content = fs.readFileSync(path.join(packed, "dist", file), "utf8")
    assert.equal(
      content.includes("@openrails/auth-ui"),
      false,
      `dist/${file} must not reference @openrails/auth-ui`
    )
  }

  fs.symlinkSync(
    path.join(root, "node_modules"),
    path.join(packed, "node_modules"),
    "dir"
  )

  const admin = await import(
    pathToFileURL(path.join(packed, "dist/index.js")).href
  )
  for (const name of [
    "AdminConsole",
    "AdminShell",
    "BillingAdmin",
    "BillingAdminPages",
    "BillingAdminProvider",
    "BillingCustomerSummary",
    "BillingNotifications",
    "BillingPageSkeleton",
    "billingConfirmWarnings",
    "billingNav",
    "billingPermissionHelp",
    "loadBillingConfirmWarnings",
    "useBillingAdminAccess",
    "useBillingNav",
    "useHistoryNavigation",
  ]) {
    assert.ok(name in admin, `missing export ${name}`)
  }

  assert.equal(
    admin.billingConfirmWarnings({ subscriptions: [{ status: "active" }] })
      .length,
    1
  )
  assert.equal(
    admin.billingConfirmWarnings({ subscriptions: [{ status: "canceled" }] })
      .length,
    0
  )

  // Verify AdminConsole renders cleanly in SSR without @openrails/auth-ui:
  // 1) unauthenticated with custom renderSignIn slot
  // 2) unauthenticated with default fallback
  // 3) authenticated with preloaded access + custom accounts section
  const React = await import("react")
  const { renderToStaticMarkup } = await import("react-dom/server")
  const { QueryClient } = await import("@tanstack/react-query")
  const queryClient = new QueryClient({
    defaultOptions: { queries: { gcTime: 0, retry: false } },
  })
  const stubAuth = {
    authFetch: async () =>
      new Response(JSON.stringify({}), {
        status: 200,
        headers: { "Content-Type": "application/json" },
      }),
  }
  const stubNav = {
    pathname: "/admin",
    search: "",
    navigate: () => {},
  }

  const customSignInHtml = renderToStaticMarkup(
    React.createElement(admin.AdminConsole, {
      billingBaseUrl: "https://example.test/v1",
      auth: stubAuth,
      navigation: stubNav,
      queryClient,
      session: { status: "unauthenticated" },
      renderSignIn: () =>
        React.createElement("div", null, "Custom Host Sign-In"),
    })
  )
  assert.ok(customSignInHtml.includes("Custom Host Sign-In"))

  const defaultSignInHtml = renderToStaticMarkup(
    React.createElement(admin.AdminConsole, {
      billingBaseUrl: "https://example.test/v1",
      auth: stubAuth,
      navigation: stubNav,
      queryClient,
      session: { status: "unauthenticated" },
    })
  )
  assert.ok(defaultSignInHtml.includes("Sign in required."))

  const accountsHtml = renderToStaticMarkup(
    React.createElement(admin.AdminConsole, {
      billingBaseUrl: "https://example.test/v1",
      auth: stubAuth,
      navigation: stubNav,
      queryClient,
      access: {
        admin: "read",
        catalog: "none",
        merchant_config: "none",
        pending_actions: "none",
        deployment_incidents: "none",
        metrics: false,
      },
      account: {
        name: "operator@example.test",
        onSignOut: () => {},
      },
      accounts: {
        allowed: true,
        render: ({ billing }) =>
          React.createElement(
            "div",
            null,
            `Host Accounts (${billing.hasCustomerAccess ? billing.customerHref("cus_1") : "none"})`
          ),
      },
    })
  )
  assert.ok(
    accountsHtml.includes("Host Accounts (/admin/billing/customers/cus_1)")
  )
  assert.equal(
    accountsHtml.includes("data-billing-standalone-nav"),
    false,
    "AdminConsole must not render standalone nav chrome"
  )

  // Verify Ops -> Pending actions nav entry and /ops/pending-actions route + area access gating.
  const nav = admin.billingNav(
    {
      admin: "none",
      catalog: "none",
      merchant_config: "read",
      pending_actions: "read",
      deployment_incidents: "none",
      metrics: false,
    },
    "/admin/billing"
  )
  const opsNav = nav.items.find((item) => item.title === "Ops")
  assert.ok(opsNav, "Ops nav entry must be present")
  assert.ok(
    opsNav.items?.some(
      (item) =>
        item.title === "Pending actions" &&
        item.href === "/admin/billing/ops/pending-actions"
    ),
    "Ops nav must expose Pending actions at /ops/pending-actions"
  )
  assert.equal(
    opsNav.items?.some(
      (item) =>
        item.title === "Forecast" || item.href === "/admin/billing/ops/forecast"
    ),
    false,
    "Ops nav must no longer label Pending actions as Forecast"
  )

  const testMerchant = { id: "m_1", name: "Shop", slug: "shop" }
  const renderConsole = (pathname, access) => {
    const qc = new QueryClient({
      defaultOptions: { queries: { gcTime: 0, retry: false } },
    })
    try {
      return renderToStaticMarkup(
        React.createElement(admin.AdminConsole, {
          billingBaseUrl: "https://example.test/v1",
          auth: stubAuth,
          merchant: testMerchant,
          navigation: { pathname, search: "", navigate: () => {} },
          queryClient: qc,
          access: { scope_id: testMerchant.id, ...access },
          account: { name: "operator@example.test", onSignOut: () => {} },
        })
      )
    } finally {
      qc.clear()
    }
  }

  const missingHtml = renderConsole("/admin/billing/ops/does-not-exist", {
    admin: "none",
    catalog: "none",
    merchant_config: "read",
    pending_actions: "read",
    deployment_incidents: "none",
    metrics: false,
  })
  assert.ok(
    missingHtml.includes("This billing page does not exist."),
    "unknown /ops route must render not-found message"
  )

  const legacyForecastHtml = renderConsole("/admin/billing/ops/forecast", {
    admin: "none",
    catalog: "none",
    merchant_config: "read",
    pending_actions: "read",
    deployment_incidents: "none",
    metrics: false,
  })
  assert.ok(
    legacyForecastHtml.includes("This billing page does not exist."),
    "legacy /ops/forecast route alias must be removed"
  )

  for (const route of ["/admin/billing/ops/pending-actions"]) {
    const allowedHtml = renderConsole(route, {
      admin: "none",
      catalog: "none",
      merchant_config: "none",
      pending_actions: "read",
      deployment_incidents: "none",
      metrics: false,
    })
    assert.equal(
      allowedHtml.includes("This billing page does not exist."),
      false,
      `${route} must resolve as a valid billing page`
    )
    assert.equal(
      allowedHtml.includes("pending actions"),
      false,
      `${route} must be allowed when pending_actions is read`
    )

    const deniedHtml = renderConsole(route, {
      admin: "none",
      catalog: "none",
      merchant_config: "read",
      pending_actions: "none",
      deployment_incidents: "none",
      metrics: false,
    })
    assert.equal(
      deniedHtml.includes("This billing page does not exist."),
      false,
      `${route} must match a route before checking area access`
    )
    assert.ok(
      deniedHtml.includes("pending actions"),
      `${route} must gate access by pending_actions, not merchant_config`
    )
  }

  // Verify Discounts, Credit Notes, Tax Rates, and Webhooks nav entries and route + RBAC gating.
  const fullNav = admin.billingNav(
    {
      admin: "read",
      catalog: "read",
      merchant_config: "read",
      pending_actions: "none",
      deployment_incidents: "none",
      metrics: false,
    },
    "/admin/billing"
  )
  const catalogNav = fullNav.items.find((item) => item.title === "Catalog")
  assert.ok(
    catalogNav?.items?.some(
      (item) =>
        item.title === "Discounts" &&
        item.href === "/admin/billing/catalog/discounts"
    ),
    "Catalog nav must expose Discounts at /catalog/discounts"
  )
  const paymentsNav = fullNav.items.find((item) => item.title === "Payments")
  const checkoutNav = fullNav.items.find(
    (item) => item.title === "Checkout sessions"
  )
  const invoicesNav = fullNav.items.find((item) => item.title === "Invoices")
  assert.ok(paymentsNav?.icon, "Payments nav must have an icon")
  assert.ok(checkoutNav?.icon, "Checkout sessions nav must have an icon")
  assert.ok(invoicesNav?.icon, "Invoices nav must have an icon")
  assert.notEqual(
    paymentsNav.icon,
    checkoutNav.icon,
    "Payments and Checkout sessions must use distinct icons"
  )
  assert.notEqual(
    paymentsNav.icon,
    invoicesNav.icon,
    "Payments and Invoices must use distinct icons"
  )
  assert.notEqual(
    checkoutNav.icon,
    invoicesNav.icon,
    "Checkout sessions and Invoices must use distinct icons"
  )
  assert.ok(
    invoicesNav?.items?.some(
      (item) =>
        item.title === "Credit notes" &&
        item.href === "/admin/billing/invoices/credit-notes"
    ),
    "Invoices nav must expose Credit notes at /invoices/credit-notes"
  )
  const fullOpsNav = fullNav.items.find((item) => item.title === "Ops")
  assert.ok(
    fullOpsNav?.items?.some(
      (item) =>
        item.title === "Connections" &&
        item.href === "/admin/billing/ops/connections"
    ),
    "Ops nav must expose Connections at /ops/connections"
  )
  assert.equal(
    fullNav.items.some((item) => item.title === "Provider imports"),
    false,
    "Provider imports must be removed from top-level nav now that it is combined into Connections"
  )
  assert.equal(
    fullNav.items.some((item) => item.title === "Data"),
    false,
    "Data nav section must remain absent"
  )
  assert.ok(
    fullNav.settings.items?.some(
      (item) =>
        item.title === "Tax" && item.href === "/admin/billing/settings/tax"
    ),
    "Settings nav must expose Tax at /settings/tax when merchant_config is granted"
  )
  assert.ok(
    fullNav.settings.items?.some(
      (item) =>
        item.title === "Webhooks" &&
        item.href === "/admin/billing/settings/webhooks"
    ),
    "Settings nav must expose Webhooks at /settings/webhooks when merchant_config is granted"
  )
  const noConfigNav = admin.billingNav(
    {
      admin: "read",
      catalog: "none",
      merchant_config: "none",
      pending_actions: "none",
      deployment_incidents: "none",
      metrics: false,
    },
    "/admin/billing"
  )
  assert.equal(
    noConfigNav.settings.items,
    undefined,
    "Settings nav must omit Tax and Webhooks sub-items when merchant_config is none"
  )

  // Verify AdminConsole omits the Settings sidebar section when merchant_config is none
  // and no host settingsTabs are provided, and includes it when merchant_config is granted
  // or host settingsTabs are provided.
  const supportOnlyConsoleHtml = renderConsole("/admin/billing/customers", {
    admin: "read",
    catalog: "none",
    merchant_config: "none",
    pending_actions: "none",
    deployment_incidents: "none",
    metrics: false,
  })
  assert.equal(
    supportOnlyConsoleHtml.includes('href="/admin/billing/settings"'),
    false,
    "AdminConsole must omit Settings nav when merchant_config is none and no host settingsTabs exist"
  )
  const configConsoleHtml = renderConsole("/admin/billing/customers", {
    admin: "read",
    catalog: "none",
    merchant_config: "read",
    pending_actions: "none",
    deployment_incidents: "none",
    metrics: false,
  })
  assert.ok(
    configConsoleHtml.includes('href="/admin/billing/settings"'),
    "AdminConsole must include Settings nav when merchant_config is granted"
  )
  const hostTabsQc = new QueryClient({
    defaultOptions: { queries: { gcTime: 0, retry: false } },
  })
  const hostTabsConsoleHtml = renderToStaticMarkup(
    React.createElement(admin.AdminConsole, {
      billingBaseUrl: "https://example.test/v1",
      auth: stubAuth,
      merchant: testMerchant,
      navigation: {
        pathname: "/admin/billing/customers",
        search: "",
        navigate: () => {},
      },
      queryClient: hostTabsQc,
      access: {
        scope_id: testMerchant.id,
        admin: "read",
        catalog: "none",
        merchant_config: "none",
        pending_actions: "none",
        deployment_incidents: "none",
        metrics: false,
      },
      settingsTabs: [
        {
          value: "custom",
          title: "Custom",
          element: React.createElement("div"),
        },
      ],
      account: { name: "operator@example.test", onSignOut: () => {} },
    })
  )
  hostTabsQc.clear()
  assert.ok(
    hostTabsConsoleHtml.includes('href="/admin/billing/settings"'),
    "AdminConsole must include Settings nav when host settingsTabs are provided"
  )

  for (const checkCase of [
    {
      route: "/admin/billing/catalog/discounts",
      allowAccess: {
        admin: "none",
        catalog: "read",
        merchant_config: "none",
        pending_actions: "none",
        deployment_incidents: "none",
        metrics: false,
      },
      denyAccess: {
        admin: "read",
        catalog: "none",
        merchant_config: "read",
        pending_actions: "none",
        deployment_incidents: "none",
        metrics: false,
      },
      deniedArea: "the catalog",
    },
    {
      route: "/admin/billing/invoices/credit-notes",
      allowAccess: {
        admin: "read",
        catalog: "none",
        merchant_config: "none",
        pending_actions: "none",
        deployment_incidents: "none",
        metrics: false,
      },
      denyAccess: {
        admin: "none",
        catalog: "read",
        merchant_config: "read",
        pending_actions: "none",
        deployment_incidents: "none",
        metrics: false,
      },
      deniedArea: "customer support",
    },
    {
      route: "/admin/billing/settings/tax",
      allowAccess: {
        admin: "none",
        catalog: "none",
        merchant_config: "read",
        pending_actions: "none",
        deployment_incidents: "none",
        metrics: false,
      },
      denyAccess: {
        admin: "read",
        catalog: "read",
        merchant_config: "none",
        pending_actions: "none",
        deployment_incidents: "none",
        metrics: false,
      },
      deniedArea: "merchant configuration",
    },
    {
      route: "/admin/billing/settings/webhooks",
      allowAccess: {
        admin: "none",
        catalog: "none",
        merchant_config: "read",
        pending_actions: "none",
        deployment_incidents: "none",
        metrics: false,
      },
      denyAccess: {
        admin: "read",
        catalog: "read",
        merchant_config: "none",
        pending_actions: "none",
        deployment_incidents: "none",
        metrics: false,
      },
      deniedArea: "merchant configuration",
    },
    {
      route: "/admin/billing/ops/connections",
      allowAccess: {
        admin: "none",
        catalog: "none",
        merchant_config: "read",
        pending_actions: "none",
        deployment_incidents: "none",
        metrics: false,
      },
      denyAccess: {
        admin: "read",
        catalog: "read",
        merchant_config: "none",
        pending_actions: "none",
        deployment_incidents: "none",
        metrics: false,
      },
      deniedArea: "merchant configuration",
    },
    {
      route: "/admin/billing/data/provider-imports",
      allowAccess: {
        admin: "none",
        catalog: "none",
        merchant_config: "read",
        pending_actions: "none",
        deployment_incidents: "none",
        metrics: false,
      },
      denyAccess: {
        admin: "read",
        catalog: "read",
        merchant_config: "none",
        pending_actions: "none",
        deployment_incidents: "none",
        metrics: false,
      },
      deniedArea: "merchant configuration",
    },
    {
      route: "/admin/billing/data/provider-imports/imp_1",
      allowAccess: {
        admin: "none",
        catalog: "none",
        merchant_config: "read",
        pending_actions: "none",
        deployment_incidents: "none",
        metrics: false,
      },
      denyAccess: {
        admin: "read",
        catalog: "read",
        merchant_config: "none",
        pending_actions: "none",
        deployment_incidents: "none",
        metrics: false,
      },
      deniedArea: "merchant configuration",
    },
    {
      route: "/admin/billing/data/provider-imports/imp_1/records",
      allowAccess: {
        admin: "none",
        catalog: "none",
        merchant_config: "read",
        pending_actions: "none",
        deployment_incidents: "none",
        metrics: false,
      },
      denyAccess: {
        admin: "read",
        catalog: "read",
        merchant_config: "none",
        pending_actions: "none",
        deployment_incidents: "none",
        metrics: false,
      },
      deniedArea: "merchant configuration",
    },
  ]) {
    const allowedHtml = renderConsole(checkCase.route, checkCase.allowAccess)
    assert.equal(
      allowedHtml.includes("This billing page does not exist."),
      false,
      `${checkCase.route} must resolve as a valid billing page`
    )
    assert.equal(
      allowedHtml.includes(checkCase.deniedArea),
      false,
      `${checkCase.route} must be allowed with its required access`
    )

    const deniedHtml = renderConsole(checkCase.route, checkCase.denyAccess)
    assert.equal(
      deniedHtml.includes("This billing page does not exist."),
      false,
      `${checkCase.route} must match a route before checking area access`
    )
    assert.ok(
      deniedHtml.includes(checkCase.deniedArea),
      `${checkCase.route} must gate access by ${checkCase.deniedArea}`
    )
  }

  // Verify standalone BillingAdmin renders built-in navigation bar + incident
  // bell by default (navigationChrome="bar"), respects navigationChrome="none",
  // hides the bar when the caller has no billing access, and keeps
  // BillingAdminPages strictly content-only.
  const billingNav = {
    pathname: "/admin/billing/customers",
    search: "",
    navigate: () => {},
  }
  const fullAccess = {
    scope_id: "m_1",
    admin: "update",
    catalog: "update",
    merchant_config: "update",
    pending_actions: "update",
    deployment_incidents: "none",
    metrics: true,
  }
  const standaloneHtml = renderToStaticMarkup(
    React.createElement(admin.BillingAdmin, {
      baseUrl: "https://example.test/v1",
      auth: stubAuth,
      basePath: "/admin/billing",
      navigation: billingNav,
      merchant: { id: "m_1", slug: "acme" },
      access: fullAccess,
      queryClient,
    })
  )
  assert.ok(
    standaloneHtml.includes("data-billing-standalone-nav"),
    "standalone BillingAdmin must render built-in navigation bar by default"
  )
  assert.ok(
    standaloneHtml.includes('href="/admin/billing/customers"'),
    "standalone nav must link to basePath-prefixed sections"
  )
  assert.ok(
    standaloneHtml.includes('href="/admin/billing/settings"'),
    "standalone nav must include Settings when merchant_config is granted"
  )
  assert.equal(
    standaloneHtml.includes("/admin/billing/admin/billing"),
    false,
    "standalone nav must not double-prefix basePath"
  )
  assert.ok(
    standaloneHtml.includes("data-billing-standalone-subnav"),
    "standalone nav must render active section sub-navigation"
  )
  assert.ok(
    standaloneHtml.includes("Shared cards"),
    "standalone nav sub-navigation must list active section child items"
  )
  assert.ok(
    standaloneHtml.includes('aria-label="Notifications"'),
    "standalone nav must mount BillingNotifications when permitted"
  )

  const chromeNoneHtml = renderToStaticMarkup(
    React.createElement(admin.BillingAdmin, {
      baseUrl: "https://example.test/v1",
      auth: stubAuth,
      basePath: "/admin/billing",
      navigation: billingNav,
      merchant: { id: "m_1", slug: "acme" },
      access: fullAccess,
      navigationChrome: "none",
      queryClient,
    })
  )
  assert.equal(
    chromeNoneHtml.includes("data-billing-standalone-nav"),
    false,
    'BillingAdmin with navigationChrome="none" must suppress standalone nav bar'
  )

  const noAccessQueryClient = new QueryClient({
    defaultOptions: { queries: { gcTime: 0, retry: false } },
  })
  const noAccessHtml = renderToStaticMarkup(
    React.createElement(admin.BillingAdmin, {
      baseUrl: "https://example.test/v1",
      auth: stubAuth,
      basePath: "/admin/billing",
      navigation: billingNav,
      merchant: { id: "m_1", slug: "acme" },
      access: {
        scope_id: "m_1",
        admin: "none",
        catalog: "none",
        merchant_config: "none",
        pending_actions: "none",
        deployment_incidents: "none",
        metrics: false,
      },
      queryClient: noAccessQueryClient,
    })
  )
  assert.equal(
    noAccessHtml.includes("data-billing-standalone-nav"),
    false,
    "standalone nav must not render when the caller has no billing access"
  )
  noAccessQueryClient.clear()

  const pagesOnlyHtml = renderToStaticMarkup(
    React.createElement(
      admin.BillingAdminProvider,
      {
        baseUrl: "https://example.test/v1",
        auth: stubAuth,
        basePath: "/admin/billing",
        navigation: billingNav,
        merchant: { id: "m_1", slug: "acme" },
        access: fullAccess,
        queryClient,
      },
      React.createElement(admin.BillingAdminPages)
    )
  )
  assert.equal(
    pagesOnlyHtml.includes("data-billing-standalone-nav"),
    false,
    "BillingAdminPages must stay content-only without standalone nav chrome"
  )
  queryClient.clear()

  // Verify firstArea landing redirect rules without a browser.
  const { createServer } = await import("vite")
  const ssr = await createServer({
    root,
    configFile: path.join(root, "vite.config.ts"),
    logLevel: "silent",
    server: { middlewareMode: true },
    appType: "custom",
  })
  try {
    const { firstArea } = await ssr.ssrLoadModule(
      "/src/pages/dashboard/index.tsx"
    )
    const none = {
      admin: "none",
      catalog: "none",
      merchant_config: "none",
      pending_actions: "none",
      deployment_incidents: "none",
      metrics: false,
    }
    assert.equal(
      firstArea({ ...none, pending_actions: "read" }),
      "/ops/pending-actions",
      "pending_actions-only read caller must land on /ops/pending-actions"
    )
    assert.equal(
      firstArea({ ...none, pending_actions: "update" }),
      "/ops/pending-actions",
      "pending_actions-only update caller must land on /ops/pending-actions"
    )
    assert.equal(
      firstArea({ ...none, merchant_config: "read" }),
      "/settings",
      "merchant_config-only caller must land on /settings"
    )
    assert.equal(
      firstArea({ ...none, admin: "read" }),
      "/customers",
      "admin caller without metrics must land on /customers"
    )
    assert.equal(
      firstArea({ ...none, catalog: "read" }),
      "/catalog",
      "catalog caller without metrics or admin must land on /catalog"
    )
  } finally {
    await ssr.close()
  }

  console.log(
    "Packed @openrails/billing-admin exports, declarations, scoped styles, auth-ui decoupling, AdminConsole SSR, BillingAdmin standalone nav SSR, and firstArea checks passed."
  )
} finally {
  fs.rmSync(temp, { recursive: true, force: true })
}
