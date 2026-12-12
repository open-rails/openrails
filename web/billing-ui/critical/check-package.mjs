import assert from "node:assert/strict"
import { execFileSync } from "node:child_process"
import fs from "node:fs"
import os from "node:os"
import path from "node:path"
import { pathToFileURL } from "node:url"

// Exercise the packed artifact using the already-built dist. This command
// deliberately does no build and runs no second source/browser suite.
const root = path.resolve(import.meta.dirname, "..")
const temp = fs.mkdtempSync(path.join(os.tmpdir(), "openrails-sdk-package-"))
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
    const targets = value.includes("*")
      ? ["en", "de", "es", "ja", "ko", "zh"].map((locale) =>
          value.replaceAll("*", locale)
        )
      : [value]
    for (const target of targets)
      assert.ok(
        fs.existsSync(path.join(packed, target)),
        `missing packed export ${target}`
      )
  }
  check(manifest.exports)
  assert.deepEqual(
    manifest.sideEffects,
    ["**/*.css"],
    "sideEffects must stay CSS-only for tree-shaking"
  )
  assert.equal(
    "./notifications" in manifest.exports,
    true,
    "./notifications subpath export must be present"
  )
  assert.equal(
    "./admin" in manifest.exports,
    true,
    "./admin subpath export must be present"
  )
  assert.equal(
    "./admin/styles.css" in manifest.exports,
    true,
    "./admin/styles.css subpath export must be present"
  )
  assert.equal(
    "./admin.css" in manifest.exports,
    false,
    "admin styles live at ./admin/styles.css"
  )
  assert.equal(manifest.peerDependencies?.react, ">=18 <20")
  assert.equal(manifest.peerDependencies?.["react-dom"], ">=18 <20")
  assert.equal(manifest.peerDependencies?.["@tanstack/react-query"], ">=5 <6")
  assert.equal(
    manifest.peerDependenciesMeta?.["@tanstack/react-query"]?.optional,
    true,
    "@tanstack/react-query must be an optional peer dependency (admin subpath only)"
  )
  assert.equal("@openrails/auth-ui" in (manifest.peerDependencies ?? {}), false)
  assert.equal("@openrails/auth-ui" in (manifest.dependencies ?? {}), false)
  assert.equal("lucide-react" in (manifest.dependencies ?? {}), false)

  const stylesCss = fs.readFileSync(
    path.join(packed, "dist/styles.css"),
    "utf8"
  )
  assert.ok(
    stylesCss.includes(".orck"),
    "buyer stylesheet must be scoped under .orck"
  )
  assert.equal(
    stylesCss.includes(".orba"),
    false,
    "buyer stylesheet must not contain admin .orba rules"
  )

  const adminStylesCss = fs.readFileSync(
    path.join(packed, "dist/admin-styles.css"),
    "utf8"
  )
  assert.ok(
    adminStylesCss.includes(".orba"),
    "admin stylesheet must be scoped under .orba"
  )
  assert.equal(
    adminStylesCss.includes("orck"),
    false,
    "admin stylesheet must not contain buyer .orck / data-orck-theme / --orck- tokens"
  )
  assert.ok(
    adminStylesCss.includes(".orba[data-orba-theme=light]") ||
      adminStylesCss.includes('.orba[data-orba-theme="light"]'),
    "admin stylesheet must define light theme tokens on .orba[data-orba-theme=light]"
  )
  assert.ok(
    adminStylesCss.includes(".orba[data-orba-theme=dark]") ||
      adminStylesCss.includes('.orba[data-orba-theme="dark"]'),
    "admin stylesheet must define dark theme tokens on .orba[data-orba-theme=dark]"
  )
  assert.ok(
    adminStylesCss.includes("--sidebar:"),
    "admin stylesheet must include sidebar theme tokens"
  )
  assert.ok(
    adminStylesCss.includes("-webkit-text-security"),
    "admin stylesheet must include masked secret input styling"
  )
  assert.equal(
    adminStylesCss.includes("orba-tw-orba-"),
    false,
    "isolateCss must not double-prefix Tailwind custom properties (e.g. --orba-tw-enter-opacity)"
  )

  // Verify no emitted dist file references @openrails/auth-ui, @openrails/billing-admin, or unresolved aliases.
  function listDistFiles(dir, rel = "") {
    const out = []
    for (const entry of fs.readdirSync(dir, { withFileTypes: true })) {
      const nextRel = rel ? `${rel}/${entry.name}` : entry.name
      const full = path.join(dir, entry.name)
      if (entry.isDirectory()) out.push(...listDistFiles(full, nextRel))
      else if (entry.name.endsWith(".js") || entry.name.endsWith(".d.ts")) {
        out.push(nextRel)
      }
    }
    return out
  }
  const leakedAliasRe = /["']#(orck|orba)\//
  for (const file of listDistFiles(path.join(packed, "dist"))) {
    const content = fs.readFileSync(path.join(packed, "dist", file), "utf8")
    assert.equal(
      content.includes("@openrails/auth-ui"),
      false,
      `dist/${file} must not reference @openrails/auth-ui`
    )
    assert.equal(
      content.includes("@openrails/billing-admin"),
      false,
      `dist/${file} must not reference retired @openrails/billing-admin`
    )
    assert.equal(
      leakedAliasRe.test(content),
      false,
      `dist/${file} must not contain unresolved #orck/ or #orba/ alias specifiers`
    )
  }

  // Tree-shaking & bundle-isolation proof (1): walk customer dist entry points
  // and their entire transitive relative import graph, asserting zero admin
  // dependencies, chunks, symbols, or styles leak into buyer entries.
  const forbiddenInCustomer = [
    "recharts",
    "react-grid-layout",
    "@tanstack/react-table",
    "@tanstack/react-form",
    "@tanstack/react-query",
    "sonner",
    "AdminConsole",
    "BillingAdmin",
    "AdminShell",
    ".orba",
  ]
  const customerEntryFiles = [
    "dist/index.js",
    "dist/client.js",
    "dist/react.js",
    "dist/notifications.js",
    "dist/wire.js",
    ...["en", "de", "es", "ja", "ko", "zh"].map((l) => `dist/locales/${l}.js`),
  ]
  const visitedCustomerFiles = new Set()
  const relativeImportRe = /(?:from|import\s*\(?)\s*["'](\.[^"']+)["']/g
  function walkCustomerDist(relPath) {
    if (visitedCustomerFiles.has(relPath)) return
    visitedCustomerFiles.add(relPath)
    const full = path.join(packed, relPath)
    assert.ok(fs.existsSync(full), `missing customer dist file ${relPath}`)
    const code = fs.readFileSync(full, "utf8")
    for (const forbidden of forbiddenInCustomer) {
      assert.equal(
        code.includes(forbidden),
        false,
        `customer dist file ${relPath} must not contain or import ${forbidden}`
      )
    }
    for (const match of code.matchAll(relativeImportRe)) {
      const spec = match[1]
      const target = path.posix.normalize(
        path.posix.join(path.posix.dirname(relPath), spec)
      )
      assert.equal(
        path.posix.basename(target).startsWith("admin"),
        false,
        `customer dist file ${relPath} must not import admin chunk ${target}`
      )
      if (target.endsWith(".js")) walkCustomerDist(target)
    }
  }
  for (const entry of customerEntryFiles) walkCustomerDist(entry)

  // Tree-shaking & bundle-isolation proof (1b): buyer build preserves modules
  // (thin barrel index.js, externalized Basis Theory), and ./notifications stays
  // strictly isolated from heavy buyer checkout/client/style/locale modules.
  const indexStat = fs.statSync(path.join(packed, "dist/index.js"))
  assert.ok(
    indexStat.size < 10_000,
    `dist/index.js must remain a preserved-modules barrel (< 10 kB), got ${indexStat.size} B`
  )
  assert.equal(
    fs.existsSync(path.join(packed, "dist/node_modules")),
    false,
    "dist must not contain a node_modules directory"
  )
  const platformCardFormCode = fs.readFileSync(
    path.join(packed, "dist/components/platform-card-form.js"),
    "utf8"
  )
  assert.equal(
    /from\s*["']@basis-theory\/web-elements["']/.test(platformCardFormCode),
    false,
    "PlatformCardForm must dynamically import @basis-theory/web-elements rather than statically importing it"
  )
  assert.ok(
    /import\s*\(\s*["']@basis-theory\/web-elements["']\s*\)/.test(
      platformCardFormCode
    ),
    "PlatformCardForm must dynamically import external @basis-theory/web-elements"
  )

  const forbiddenInNotifications = [
    "zod",
    "@basis-theory/web-elements",
    "@stripe/stripe-js",
    "@base-ui/react",
    'from "cn"',
    "from 'cn'",
    "orck-collect-field",
    "invoice-payment",
    "save-payment-method",
    "client/client.js",
    "locales/en.js",
  ]
  const staticImportRe = /from\s*["'](\.[^"']+)["']/g
  const visitedNotifFiles = new Set()
  function walkNotificationsDist(relPath) {
    if (visitedNotifFiles.has(relPath)) return
    visitedNotifFiles.add(relPath)
    const full = path.join(packed, relPath)
    assert.ok(fs.existsSync(full), `missing notification dist file ${relPath}`)
    const code = fs.readFileSync(full, "utf8")
    for (const forbidden of forbiddenInNotifications) {
      assert.equal(
        code.includes(forbidden),
        false,
        `./notifications graph file ${relPath} must not pull ${forbidden}`
      )
    }
    for (const match of code.matchAll(staticImportRe)) {
      const target = path.posix.normalize(
        path.posix.join(path.posix.dirname(relPath), match[1])
      )
      if (target.endsWith(".js")) walkNotificationsDist(target)
    }
  }
  walkNotificationsDist("dist/notifications.js")

  // Tree-shaking & bundle-isolation proof (2): verify consumer fixture bundles
  // built from @openrails/billing-ui contain zero admin code, while the admin
  // consumer fixture builds cleanly from @openrails/billing-ui/admin.
  for (const fixtureDirRel of [
    "test-results/critical-app",
    "test-results/hosted-app",
    "test-results/invoice-app",
  ]) {
    const fixtureDir = path.join(root, fixtureDirRel)
    const entryPath = path.join(fixtureDir, "app.js")
    assert.ok(
      fs.existsSync(entryPath),
      `missing consumer bundle ${fixtureDirRel}/app.js; run pnpm critical:build first`
    )
    const jsFiles = fs
      .readdirSync(fixtureDir)
      .filter((name) => name.endsWith(".js"))
    assert.ok(
      jsFiles.length > 0,
      `expected emitted JS files in ${fixtureDirRel}`
    )
    for (const jsFile of jsFiles) {
      const bundleCode = fs.readFileSync(path.join(fixtureDir, jsFile), "utf8")
      for (const forbidden of forbiddenInCustomer) {
        assert.equal(
          bundleCode.includes(forbidden),
          false,
          `customer consumer bundle ${fixtureDirRel}/${jsFile} must not bundle ${forbidden}`
        )
      }
    }
  }
  const adminFixtureBundle = path.join(root, "test-results/admin-app/app.js")
  assert.ok(
    fs.existsSync(adminFixtureBundle),
    "missing admin consumer bundle test-results/admin-app/app.js; run pnpm critical:build first"
  )
  assert.ok(
    fs.statSync(adminFixtureBundle).size > 0,
    "admin consumer bundle test-results/admin-app/app.js must be non-empty"
  )

  assert.ok(
    !fs.existsSync(path.join(packed, "critical")),
    "fixture drivers must not enter the published artifact"
  )
  fs.symlinkSync(
    path.join(root, "node_modules"),
    path.join(packed, "node_modules"),
    "dir"
  )

  // Smoke-import packed entry points and verify public surface & leak boundaries.
  const wire = await import(
    pathToFileURL(path.join(packed, "dist/wire.js")).href
  )
  assert.equal(wire.OPENRAILS_CURRENCY_SCALES.USD, 6)

  const client = await import(
    pathToFileURL(path.join(packed, "dist/client.js")).href
  )
  assert.equal(typeof client.createBillingClient, "function")
  assert.equal(typeof client.tokenSource, "function")
  assert.equal(typeof client.clientSecretSource, "function")
  assert.equal(client.createBillingClient().currencies.USD, 6)
  assert.equal(client.parseAmount("9.990", 6), "9.99")
  assert.equal(client.decimalToMinorUnits("9.99", 2), 999)

  const reactEntry = await import(
    pathToFileURL(path.join(packed, "dist/react.js")).href
  )
  for (const name of [
    "useInvoices",
    "useAccount",
    "useCreditTransactions",
    "useMandates",
    "usePublicPricing",
    "initialBillingVersions",
    "bumpBillingVersions",
    "resourcesForChange",
  ]) {
    assert.equal(
      typeof reactEntry[name],
      "function",
      `react entry must export ${name}`
    )
  }
  assert.equal("_setBillingLocaleLoadersForTest" in reactEntry, false)

  const notificationsEntry = await import(
    pathToFileURL(path.join(packed, "dist/notifications.js")).href
  )
  for (const name of [
    "BillingNotification",
    "isBillingNotification",
    "billingNotificationAction",
    "billingNotificationContent",
    "billingNotificationField",
  ]) {
    assert.equal(
      typeof notificationsEntry[name],
      "function",
      `notifications entry must export ${name}`
    )
  }
  assert.equal(
    notificationsEntry.isBillingNotification({
      kind: "openrails.payment_method_failed",
    }),
    true
  )
  assert.equal(
    notificationsEntry.isBillingNotification({ kind: "openrails.incident" }),
    false
  )

  const mainEntry = await import(
    pathToFileURL(path.join(packed, "dist/index.js")).href
  )
  for (const name of [
    "BillingProvider",
    "AccountBilling",
    "SavePaymentMethod",
    "EmbeddedPayment",
    "ProductList",
    "InvoicesPanel",
    "CreditBalancePanel",
    "MandatesPanel",
    "PricingTable",
    "useInvoices",
    "useAccount",
    "useCreditTransactions",
    "useMandates",
    "usePublicPricing",
    "installBillingStyles",
    "canSavePaymentMethod",
    "countryOptions",
    "loadBillingMessages",
    "useBillingMessages",
    "getLoadedBillingMessages",
    "normalizeLanguage",
  ]) {
    assert.equal(
      typeof mainEntry[name],
      "function",
      `root entry must export ${name}`
    )
  }
  assert.deepEqual(mainEntry.SUPPORTED_LANGUAGES, [
    "en",
    "de",
    "es",
    "ja",
    "ko",
    "zh",
  ])

  const forbiddenRootExports = [
    "cardSetupDriver",
    "pspConfigSchema",
    "routedPsps",
    "TokenizedCardForm",
    "readPaymentFragment",
    "withPaymentFallbacks",
    "_setBillingLocaleLoadersForTest",
  ]
  for (const name of forbiddenRootExports) {
    assert.equal(
      name in mainEntry,
      false,
      `root entry must not export internal symbol ${name}`
    )
  }
  const rootDts = fs.readFileSync(path.join(packed, "dist/index.d.ts"), "utf8")
  for (const name of [
    "cardSetupDriver",
    "pspConfigSchema",
    "routedPsps",
    "TokenizedCardForm",
    "CardSetupDriver",
    "TokenizedCardFormProps",
    "TokenizedCardData",
  ]) {
    assert.equal(
      new RegExp(`\\b${name}\\b`).test(rootDts),
      false,
      `dist/index.d.ts must not re-export internal gateway symbol ${name}`
    )
  }

  // Verify locale dictionary parity and dynamic code-splitting in packed dist.
  const enLocale = (
    await import(pathToFileURL(path.join(packed, "dist/locales/en.js")).href)
  ).en
  function collectLeaves(node, prefix = "") {
    const out = []
    for (const [k, v] of Object.entries(node)) {
      const next = prefix ? `${prefix}.${k}` : k
      if (typeof v === "string") out.push(next)
      else if (v && typeof v === "object") out.push(...collectLeaves(v, next))
    }
    return out
  }
  for (const code of ["de", "es", "ja", "ko", "zh"]) {
    const mod = await import(
      pathToFileURL(path.join(packed, `dist/locales/${code}.js`)).href
    )
    const bundle = mod[code]
    for (const section of [
      "cart",
      "embeddedPayment",
      "checkout",
      "shipping",
      "cardForm",
      "invoices",
      "creditBalance",
      "mandates",
      "pricing",
      "account",
      "payPage",
      "common",
      "status",
      "cancel",
    ]) {
      for (const leaf of collectLeaves(enLocale[section], section)) {
        const value = leaf.split(".").reduce((acc, part) => acc?.[part], bundle)
        assert.equal(
          typeof value,
          "string",
          `locale ${code} missing key ${leaf}`
        )
        assert.ok(value.length > 0, `locale ${code} has empty key ${leaf}`)
      }
    }
  }
  const packedJa = await mainEntry.loadBillingMessages("ja-JP")
  assert.ok(
    packedJa?.subscriptions?.title &&
      packedJa.subscriptions.title !== enLocale.subscriptions.title,
    "loadBillingMessages('ja-JP') must lazily load dist/locales/ja.js"
  )
  assert.equal(mainEntry.getLoadedBillingMessages("ja"), packedJa)
  for (const entryRel of ["dist/index.js", "dist/react.js"]) {
    const entryCode = fs.readFileSync(path.join(packed, entryRel), "utf8")
    for (const code of ["de", "es", "ja", "ko", "zh"]) {
      assert.equal(
        new RegExp(`from\\s*["'][^"']*locales/${code}\\.js["']`).test(entryCode),
        false,
        `${entryRel} must not statically import locales/${code}.js`
      )
    }
  }

  // Verify packed ./admin subpath exports and basic SSR smoke without @openrails/auth-ui.
  const admin = await import(
    pathToFileURL(path.join(packed, "dist/admin.js")).href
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
    "SecretInput",
    "billingConfirmWarnings",
    "billingNav",
    "billingPermissionHelp",
    "loadBillingConfirmWarnings",
    "useBillingAdminAccess",
    "useBillingNav",
    "useHistoryNavigation",
  ]) {
    assert.ok(name in admin, `missing ./admin export ${name}`)
  }

  const React = await import("react")
  const { renderToStaticMarkup } = await import("react-dom/server")
  const { QueryClient } = await import("@tanstack/react-query")
  const qc = new QueryClient({
    defaultOptions: { queries: { gcTime: 0, retry: false } },
  })
  try {
    const html = renderToStaticMarkup(
      React.createElement(admin.AdminConsole, {
        billingBaseUrl: "https://example.test/v1",
        auth: {
          authFetch: async () =>
            new Response("{}", {
              status: 200,
              headers: { "Content-Type": "application/json" },
            }),
        },
        navigation: { pathname: "/admin", search: "", navigate: () => {} },
        queryClient: qc,
        session: { status: "unauthenticated" },
      })
    )
    assert.ok(html.includes("Sign in required."))
  } finally {
    qc.clear()
  }

  console.log(
    "Packed @openrails/billing-ui (buyer + ./admin) artifact, exports, styles, tree-shake isolation, locale splitting, and smoke checks passed."
  )
} finally {
  fs.rmSync(temp, { recursive: true, force: true })
}
