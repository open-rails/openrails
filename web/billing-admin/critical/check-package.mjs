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
  assert.ok(css.includes(".orba"), "admin stylesheet must be scoped under .orba")
  assert.equal(
    css.includes("orck"),
    false,
    "admin stylesheet must not contain buyer .orck / data-orck-theme / --orck- tokens"
  )
  assert.ok(
    css.includes('.orba[data-orba-theme=light]') ||
      css.includes('.orba[data-orba-theme="light"]'),
    "admin stylesheet must define light theme tokens on .orba[data-orba-theme=light]"
  )
  assert.ok(
    css.includes('.orba[data-orba-theme=dark]') ||
      css.includes('.orba[data-orba-theme="dark"]'),
    "admin stylesheet must define dark theme tokens on .orba[data-orba-theme=dark]"
  )
  assert.ok(
    css.includes("--sidebar:"),
    "admin stylesheet must include sidebar theme tokens"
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
      renderSignIn: () => React.createElement("div", null, "Custom Host Sign-In"),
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

  // Verify Ops -> Pending actions nav entry and both /ops/pending-actions and
  // backwards-compatible /ops/forecast routes + area access gating.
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

  for (const route of [
    "/admin/billing/ops/pending-actions",
    "/admin/billing/ops/forecast",
  ]) {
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
  queryClient.clear()

  console.log(
    "Packed @openrails/billing-admin exports, declarations, scoped styles, auth-ui decoupling, and AdminConsole SSR passed."
  )
} finally {
  fs.rmSync(temp, { recursive: true, force: true })
}
