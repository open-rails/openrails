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
  assert.deepEqual(manifest.sideEffects, ["**/*.css"], "sideEffects must stay CSS-only for tree-shaking")
  assert.equal("./admin" in manifest.exports, true, "./admin subpath export must be present")
  assert.equal("./admin/styles.css" in manifest.exports, true, "./admin/styles.css subpath export must be present")
  assert.equal("./admin.css" in manifest.exports, false, "admin styles live at ./admin/styles.css")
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

  const stylesCss = fs.readFileSync(path.join(packed, "dist/styles.css"), "utf8")
  assert.ok(stylesCss.includes(".orck"), "buyer stylesheet must be scoped under .orck")
  assert.equal(stylesCss.includes(".orba"), false, "buyer stylesheet must not contain admin .orba rules")

  const adminStylesCss = fs.readFileSync(path.join(packed, "dist/admin-styles.css"), "utf8")
  assert.ok(adminStylesCss.includes(".orba"), "admin stylesheet must be scoped under .orba")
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

  // Verify no emitted dist file references @openrails/auth-ui or @openrails/billing-admin.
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

  // Tree-shaking & bundle-isolation proof (2): verify consumer fixture bundles
  // (entry + every emitted chunk) built from @openrails/billing-ui contain zero
  // admin code, while the admin consumer fixture builds cleanly from
  // @openrails/billing-ui/admin.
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
  const wire = await import(
    pathToFileURL(path.join(packed, "dist/wire.js")).href
  )
  assert.equal(wire.OPENRAILS_CURRENCY_SCALES.USD, 6)
  const client = await import(
    pathToFileURL(path.join(packed, "dist/client.js")).href
  )
  assert.equal(typeof client.createBillingClient, "function")
  assert.equal(typeof client.tokenSource, "function")
  assert.equal(client.createBillingClient().currencies.USD, 6)
  assert.equal(client.parseAmount("9.990", 6), "9.99")
  assert.equal(client.decimalToMinorUnits("9.99", 2), 999)
  const seenLanguages = []
  const baseClient = client.createBillingClient({
    baseUrl: "https://example.test/v1",
    fetch: async (_input, init) => {
      seenLanguages.push(new Headers(init.headers).get("Accept-Language"))
      return new Response(
        JSON.stringify({
          capabilities: { route_groups: {}, features: {} },
          currencies: [],
        }),
        { status: 200, headers: { "Content-Type": "application/json" } }
      )
    },
  })
  const frClient = baseClient.withLanguage("fr")
  assert.notEqual(frClient, baseClient)
  assert.equal(baseClient.withLanguage(undefined), baseClient)
  await frClient.getConfig()
  await baseClient.getConfig()
  assert.deepEqual(seenLanguages, ["fr", null])
  // setLanguage updates tracked language so withLanguage never short-circuits stale state.
  baseClient.setLanguage("de")
  const clearedClient = baseClient.withLanguage(undefined)
  assert.notEqual(clearedClient, baseClient)
  await clearedClient.getConfig()
  frClient.setLanguage("es")
  const restoredFr = frClient.withLanguage("fr")
  assert.notEqual(restoredFr, frClient)
  await restoredFr.getConfig()
  assert.deepEqual(seenLanguages, ["fr", null, null, "fr"])

  // Verify the 6 /v1/me/* methods and standardized 402 handling against mock fetch.
  const calls = []
  const sampleSubscription = {
    id: "sub_1",
    status: "active",
  }
  const sampleInvoice = {
    id: "inv_1",
    customer_id: "cus_1",
    origin: "checkout",
    collection_method: "charge_automatically",
    status: "open",
    currency: "USD",
    total: "10000000",
    lines: [],
    payment: { status: "requires_payment_method" },
    created_at: "2026-01-01T00:00:00Z",
  }
  const sampleSession = {
    id: "cs_1",
    customer_id: "cus_1",
    origin: "customer",
    status: "open",
    revision: 1,
    invoice_id: null,
    currency: "USD",
    total: "10000000",
    lines: [],
    payment: { status: "requires_payment_method" },
    expires_at: "2026-01-02T00:00:00Z",
    created_at: "2026-01-01T00:00:00Z",
  }
  const sampleMandate = {
    id: "mdt_1",
    kind: "recurring",
    status: "active",
    currency: "USD",
    payment_method_id: "pm_1",
    card: { brand: "visa", last4: "4242", exp_month: 12, exp_year: 2030 },
    subscription: {
      id: "sub_1",
      product: "Pro",
      amount: "10000000",
      billing_interval_hours: null,
      billing_interval_months: 1,
      next_charge_at: "2026-02-01T00:00:00Z",
    },
    accepted_at: "2026-01-01T00:00:00Z",
    ended_at: null,
  }
  const sampleInvoicePaymentIntent = {
    id: "pi_1",
    invoice_id: "inv_1",
    checkout_session_id: null,
    customer_id: "cus_1",
    status: "succeeded",
    payment_id: "pay_1",
    payment_method_id: "pm_1",
    psp_id: "psp_1",
    amount: "10",
    currency: "USD",
  }
  const sampleCheckoutPaymentIntent = {
    id: "pi_2",
    invoice_id: null,
    checkout_session_id: "cs_1",
    customer_id: "cus_1",
    status: "succeeded",
    payment_id: "pay_2",
    payment_method_id: "pm_1",
    psp_id: "psp_1",
    amount: "10",
    currency: "USD",
  }
  let retryAttempt = 0
  const apiClient = client.createBillingClient({
    baseUrl: "https://example.test/v1",
    fetch: async (input, init) => {
      const headers = new Headers(init.headers)
      calls.push({
        url: input,
        method: init.method ?? "GET",
        idempotencyKey: headers.get("Idempotency-Key"),
        keepalive: init.keepalive ?? false,
        body: init.body ? JSON.parse(String(init.body)) : undefined,
      })
      const parsedUrl = new URL(input)
      const pathname = parsedUrl.pathname
      if (pathname === "/v1/me/mandates" && (init.method ?? "GET") === "GET") {
        return new Response(
          JSON.stringify({ data: [sampleMandate], next_cursor: "mdt_next" }),
          { status: 200, headers: { "Content-Type": "application/json" } }
        )
      }
      if (pathname === "/v1/me/mandates/mdt_1/revoke" && init.method === "POST") {
        return new Response(
          JSON.stringify({
            mandate: { ...sampleMandate, status: "revoked" },
            subscription: sampleSubscription,
            usage_invoices: [sampleInvoice],
          }),
          { status: 200, headers: { "Content-Type": "application/json" } }
        )
      }
      if (pathname === "/v1/me/invoices/inv_1/payment-intent" && (init.method ?? "GET") === "GET") {
        assert.equal(parsedUrl.searchParams.get("idempotency_key"), "idem_inv_1")
        assert.equal(headers.get("Idempotency-Key"), null)
        return new Response(JSON.stringify(sampleInvoicePaymentIntent), {
          status: 200,
          headers: { "Content-Type": "application/json" },
        })
      }
      if (
        pathname === "/v1/me/checkout-sessions/cs_1/payment-intent" &&
        (init.method ?? "GET") === "GET"
      ) {
        assert.equal(parsedUrl.searchParams.get("idempotency_key"), "idem_cs_1")
        assert.equal(headers.get("Idempotency-Key"), null)
        return new Response(JSON.stringify(sampleCheckoutPaymentIntent), {
          status: 200,
          headers: { "Content-Type": "application/json" },
        })
      }
      if (pathname === "/v1/me/subscriptions/sub_1/retry-now" && init.method === "POST") {
        retryAttempt += 1
        return new Response(
          JSON.stringify({
            subscription: sampleSubscription,
            status: retryAttempt === 1 ? "processing" : "succeeded",
            replayed: retryAttempt > 1,
          }),
          {
            status: retryAttempt === 1 ? 202 : 200,
            headers: { "Content-Type": "application/json" },
          }
        )
      }
      if (pathname === "/v1/me/credit-transactions" && (init.method ?? "GET") === "GET") {
        return new Response(
          JSON.stringify({
            data: [
              {
                id: "txn_1",
                customer_id: "cus_1",
                currency: "USD",
                type: "deposit",
                amount: "5000000",
                ending_balance: "5000000",
                credit_grant_id: "wgr_1",
                invoker: null,
                resource: null,
                source: "checkout",
                source_id: "cs_1",
                invoice_id: "inv_1",
                created_at: "2026-01-01T00:00:00Z",
              },
            ],
            next_cursor: null,
          }),
          { status: 200, headers: { "Content-Type": "application/json" } }
        )
      }
      if (pathname === "/v1/me/access-tenure" && (init.method ?? "GET") === "GET") {
        return new Response(
          JSON.stringify({
            as_of: "2026-01-01T00:00:00Z",
            seconds: { pro: 86400, library: 3600 },
          }),
          { status: 200, headers: { "Content-Type": "application/json" } }
        )
      }
      if (pathname === "/v1/me/stripe/billing-portal-sessions" && init.method === "POST") {
        return new Response(
          JSON.stringify({ url: "https://billing.stripe.com/session/test" }),
          { status: 200, headers: { "Content-Type": "application/json" } }
        )
      }
      if (pathname === "/v1/me/invoices/inv_1/pay" && init.method === "POST") {
        return new Response(
          JSON.stringify({
            error: {
              type: "card_error",
              code: "card_declined",
              message: "Card declined.",
              invoice: sampleInvoice,
            },
          }),
          { status: 402, headers: { "Content-Type": "application/json" } }
        )
      }
      if (pathname === "/v1/me/checkout-sessions/cs_1/pay" && init.method === "POST") {
        return new Response(
          JSON.stringify({
            error: {
              type: "card_error",
              code: "payment_failed",
              message: "Payment failed.",
              checkout_session: sampleSession,
            },
          }),
          { status: 402, headers: { "Content-Type": "application/json" } }
        )
      }
      if (pathname === "/v1/me/portal-failures" && init.method === "POST") {
        return new Response(null, { status: 204 })
      }
      throw new Error(`unexpected mock request ${init.method ?? "GET"} ${input}`)
    },
  })

  const mandates = await apiClient.listMandates({ limit: 10, cursor: "cur_1" })
  assert.equal(mandates.data.length, 1)
  assert.equal(mandates.next_cursor, "mdt_next")

  const revoked = await apiClient.revokeMandate("mdt_1")
  assert.equal(revoked.mandate.status, "revoked")
  assert.equal(revoked.usage_invoices.length, 1)

  const retry202 = await apiClient.retrySubscriptionNow("sub_1", {
    paymentMethodId: "pm_1",
    idempotencyKey: "idem_retry_1",
  })
  assert.equal(retry202.status, "processing")
  assert.equal(retry202.replayed, false)
  const retry200 = await apiClient.retrySubscriptionNow("sub_1", {
    idempotencyKey: "idem_retry_1",
  })
  assert.equal(retry200.status, "succeeded")
  assert.equal(retry200.replayed, true)

  const creditTxs = await apiClient.listCreditTransactions({
    currency: "USD",
    limit: 25,
    cursor: "wcur_1",
  })
  assert.equal(creditTxs.data[0].id, "txn_1")
  assert.equal(creditTxs.next_cursor, null)

  const tenure = await apiClient.getAccessTenure({
    entitlements: ["pro", "library"],
    at: "2026-01-01T00:00:00Z",
  })
  assert.deepEqual(tenure.seconds, { pro: 86400, library: 3600 })

  const portal = await apiClient.createStripeBillingPortalSession()
  assert.equal(portal.url, "https://billing.stripe.com/session/test")

  const failedInv = await apiClient.payInvoice("inv_1", {
    payment: { payment_method_id: "pm_1" },
    expectedTotal: "10000000",
    idempotencyKey: "idem_inv_1",
  })
  assert.equal(failedInv.invoice.id, "inv_1")
  assert.equal(failedInv.error?.status, 402)
  assert.equal(failedInv.error?.code, "card_declined")

  const failedCs = await apiClient.payCheckoutSession("cs_1", {
    payment: { payment_method_id: "pm_1" },
    expectedTotal: "10000000",
    idempotencyKey: "idem_cs_1",
  })
  assert.equal(failedCs.session.id, "cs_1")
  assert.equal(failedCs.error?.status, 402)
  assert.equal(failedCs.error?.code, "payment_failed")

  const invPaymentIntent = await apiClient.getInvoicePaymentIntent("inv_1", "idem_inv_1")
  assert.equal(invPaymentIntent.id, "pi_1")
  const csPaymentIntent = await apiClient.getCheckoutSessionPaymentIntent("cs_1", "idem_cs_1")
  assert.equal(csPaymentIntent.id, "pi_2")

  await apiClient.reportPortalFailure({
    payable_id: "cs_1",
    surface: "direct",
    driver: "collect_js",
    reason: "elements_mount_timeout",
  })
  const portalFailureCall = calls.at(-1)
  assert.equal(portalFailureCall?.method, "POST")
  assert.equal(portalFailureCall?.url, "https://example.test/v1/me/portal-failures")
  assert.equal(portalFailureCall?.keepalive, true)
  assert.deepEqual(portalFailureCall?.body, {
    payable_id: "cs_1",
    surface: "direct",
    driver: "collect_js",
    reason: "elements_mount_timeout",
  })

  // reportPortalFailure is fire-and-forget and never rejects on network failure.
  const failingPortalClient = client.createBillingClient({
    baseUrl: "https://example.test/v1",
    fetch: async () => {
      throw new TypeError("network down")
    },
  })
  await failingPortalClient.reportPortalFailure({
    surface: "pay_url",
    driver: "page",
    reason: "page_boot_failed",
  })

  assert.deepEqual(
    calls.slice(0, 7).map((c) => [c.method, c.url, c.idempotencyKey, c.body]),
    [
      ["GET", "https://example.test/v1/me/mandates?limit=10&cursor=cur_1", null, undefined],
      ["POST", "https://example.test/v1/me/mandates/mdt_1/revoke", null, undefined],
      [
        "POST",
        "https://example.test/v1/me/subscriptions/sub_1/retry-now",
        "idem_retry_1",
        { payment_method_id: "pm_1" },
      ],
      [
        "POST",
        "https://example.test/v1/me/subscriptions/sub_1/retry-now",
        "idem_retry_1",
        {},
      ],
      [
        "GET",
        "https://example.test/v1/me/credit-transactions?limit=25&cursor=wcur_1&currency=USD",
        null,
        undefined,
      ],
      [
        "GET",
        "https://example.test/v1/me/access-tenure?entitlement=pro&entitlement=library&at=2026-01-01T00%3A00%3A00Z",
        null,
        undefined,
      ],
      ["POST", "https://example.test/v1/me/stripe/billing-portal-sessions", null, undefined],
    ]
  )

  // Verify per-resource invalidation helpers in @openrails/billing-ui/react.
  const reactEntry = await import(
    pathToFileURL(path.join(packed, "dist/react.js")).href
  )
  const v0 = reactEntry.initialBillingVersions()
  for (const resource of reactEntry.BILLING_RESOURCES) {
    assert.equal(v0[resource], 0)
  }
  const afterPmAdd = reactEntry.bumpBillingVersions(
    v0,
    reactEntry.resourcesForChange({
      type: "payment_method.added",
      paymentMethodId: "pm_1",
    })
  )
  assert.equal(afterPmAdd.paymentMethods, 1)
  assert.equal(afterPmAdd.mandates, 1)
  assert.equal(afterPmAdd.subscriptions, 0)
  assert.equal(afterPmAdd.payments, 0)
  assert.equal(afterPmAdd.invoices, 0)
  assert.equal(afterPmAdd.usage, 0)
  assert.equal(afterPmAdd.entitlements, 0)
  assert.equal(afterPmAdd.allowances, 0)
  assert.equal(afterPmAdd.wallet, 0)

  const afterPmDefault = reactEntry.bumpBillingVersions(
    v0,
    reactEntry.resourcesForChange({
      type: "payment_method.default_changed",
      paymentMethodId: "pm_1",
    })
  )
  assert.equal(afterPmDefault.paymentMethods, 1)
  assert.equal(afterPmDefault.subscriptions, 1)
  assert.equal(afterPmDefault.mandates, 1)
  assert.equal(afterPmDefault.invoices, 0)
  assert.equal(afterPmDefault.usage, 0)

  const afterAll = reactEntry.bumpBillingVersions(v0)
  for (const resource of reactEntry.BILLING_RESOURCES) {
    assert.equal(afterAll[resource], 1)
  }
  assert.equal(reactEntry.bumpBillingVersions(v0, []), v0)

  // Verify CSP nonce injection (SSR safety, first injection, and existing tag backfill)
  // and localized country names + locale parity in @openrails/billing-ui.
  const mainEntry = await import(
    pathToFileURL(path.join(packed, "dist/index.js")).href
  )
  assert.doesNotThrow(() => mainEntry.installBillingStyles("ssr-nonce"))

  const elementsById = new Map()
  const appendedOrder = []
  const origDocument = globalThis.document
  globalThis.document = {
    getElementById: (id) => elementsById.get(id) ?? null,
    createElement: (tag) => {
      const attrs = new Map()
      return {
        tagName: tag.toUpperCase(),
        id: "",
        nonce: "",
        textContent: "",
        setAttribute: (k, v) => attrs.set(k, v),
        getAttribute: (k) => attrs.get(k) ?? null,
      }
    },
    head: {
      appendChild: (node) => {
        // Capture nonce & textContent at insertion time to verify CSP ordering.
        appendedOrder.push({
          id: node.id,
          nonce: node.nonce,
          hasCss: typeof node.textContent === "string" && node.textContent.length > 0,
          marker: node.getAttribute("data-billing-ui"),
        })
        elementsById.set(node.id, node)
        return node
      },
    },
  }
  try {
    mainEntry.installBillingStyles("csp-nonce-1")
    assert.equal(appendedOrder.length, 1)
    assert.deepEqual(appendedOrder[0], {
      id: "billing-ui-styles",
      nonce: "csp-nonce-1",
      hasCss: true,
      marker: "",
    })
    // Existing nonce is preserved on subsequent calls.
    mainEntry.installBillingStyles("csp-nonce-other")
    assert.equal(elementsById.get("billing-ui-styles").nonce, "csp-nonce-1")

    // Existing style tag without a nonce is replaced with a fresh <style>
    // element whose nonce & CSS are set before insertion (replaceWith path).
    elementsById.clear()
    const replacedEvents = []
    const staleWithReplace = {
      id: "billing-ui-styles",
      nonce: "",
      textContent: "",
      replaceWith: (next) => {
        replacedEvents.push({
          id: next.id,
          nonce: next.nonce,
          hasCss: typeof next.textContent === "string" && next.textContent.length > 0,
          marker: next.getAttribute("data-billing-ui"),
        })
        elementsById.set(next.id, next)
      },
    }
    elementsById.set("billing-ui-styles", staleWithReplace)
    mainEntry.installBillingStyles("csp-nonce-2")
    assert.equal(replacedEvents.length, 1)
    assert.deepEqual(replacedEvents[0], {
      id: "billing-ui-styles",
      nonce: "csp-nonce-2",
      hasCss: true,
      marker: "",
    })
    assert.notEqual(elementsById.get("billing-ui-styles"), staleWithReplace)
    assert.equal(elementsById.get("billing-ui-styles").nonce, "csp-nonce-2")

    // Existing style tag without a nonce falls back to removeChild + appendChild
    // when replaceWith is unavailable.
    elementsById.clear()
    const removedNodes = []
    const fallbackParent = {
      removeChild: (node) => {
        removedNodes.push(node)
        elementsById.delete(node.id)
      },
      appendChild: (node) => {
        appendedOrder.push({
          id: node.id,
          nonce: node.nonce,
          hasCss: typeof node.textContent === "string" && node.textContent.length > 0,
          marker: node.getAttribute("data-billing-ui"),
        })
        elementsById.set(node.id, node)
        return node
      },
    }
    const staleNoReplace = {
      id: "billing-ui-styles",
      nonce: "",
      textContent: "",
      parentNode: fallbackParent,
    }
    elementsById.set("billing-ui-styles", staleNoReplace)
    mainEntry.installBillingStyles("csp-nonce-3")
    assert.deepEqual(removedNodes, [staleNoReplace])
    assert.equal(appendedOrder.length, 2)
    assert.deepEqual(appendedOrder[1], {
      id: "billing-ui-styles",
      nonce: "csp-nonce-3",
      hasCss: true,
      marker: "",
    })
    assert.notEqual(elementsById.get("billing-ui-styles"), staleNoReplace)
    assert.equal(elementsById.get("billing-ui-styles").nonce, "csp-nonce-3")
  } finally {
    globalThis.document = origDocument
  }

  const deCountries = mainEntry.countryOptions("de")
  const enCountries = mainEntry.countryOptions("en")
  const jaCountries = mainEntry.countryOptions("ja")
  const fallbackCountries = mainEntry.countryOptions("invalid_locale_!!!")
  assert.equal(deCountries.find((c) => c.code === "DE")?.name, "Deutschland")
  assert.equal(enCountries.find((c) => c.code === "DE")?.name, "Germany")
  assert.equal(jaCountries.find((c) => c.code === "JP")?.name, "日本")
  assert.equal(fallbackCountries.find((c) => c.code === "DE")?.name, "Germany")

  // Verify locale dictionary parity for cart, embeddedPayment, and cardForm across all locales.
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
  const requiredSections = ["cart", "embeddedPayment", "cardForm"]
  for (const code of ["de", "es", "ja", "ko", "zh"]) {
    const mod = await import(
      pathToFileURL(path.join(packed, `dist/locales/${code}.js`)).href
    )
    const bundle = mod[code]
    for (const section of requiredSections) {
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

  // Verify built-in lazy locale loader exports and runtime loading from packed dist.
  assert.deepEqual(mainEntry.SUPPORTED_LANGUAGES, [
    "en",
    "de",
    "es",
    "ja",
    "ko",
    "zh",
  ])
  assert.equal(typeof mainEntry.loadBillingMessages, "function")
  assert.equal(typeof mainEntry.useBillingMessages, "function")
  assert.equal(typeof mainEntry.getLoadedBillingMessages, "function")
  assert.equal(mainEntry.normalizeLanguage("zh-CN"), "zh")
  assert.equal(mainEntry.normalizeLanguage("en-US"), "en")
  assert.equal("_setBillingLocaleLoadersForTest" in mainEntry, false)
  assert.equal("_setBillingLocaleLoadersForTest" in reactEntry, false)
  assert.equal(await mainEntry.loadBillingMessages("en-US"), undefined)
  assert.equal(await mainEntry.loadBillingMessages("fr"), undefined)
  const packedJa = await mainEntry.loadBillingMessages("ja-JP")
  assert.ok(
    packedJa?.subscriptions?.title &&
      packedJa.subscriptions.title !== enLocale.subscriptions.title,
    "loadBillingMessages('ja-JP') must lazily load dist/locales/ja.js"
  )
  const packedZh = await mainEntry.loadBillingMessages("zh-CN")
  assert.ok(
    packedZh?.subscriptions?.title &&
      packedZh.subscriptions.title !== enLocale.subscriptions.title,
    "loadBillingMessages('zh-CN') must lazily load dist/locales/zh.js"
  )
  assert.equal(mainEntry.getLoadedBillingMessages("ja"), packedJa)
  // Non-English locales must remain dynamically code-split, never statically imported by entry chunks.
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

  // Verify PCI hardening on the packed root @openrails/billing-ui entry:
  // 1) Gateway internals must not be exported from root entry or its declarations.
  const forbiddenRootExports = [
    "cardSetupDriver",
    "pspConfigSchema",
    "routedPsps",
    "TokenizedCardForm",
  ]
  for (const name of forbiddenRootExports) {
    assert.equal(
      name in mainEntry,
      false,
      `root entry must not export internal gateway symbol ${name}`
    )
    assert.equal(
      mainEntry[name],
      undefined,
      `root entry must not expose internal gateway symbol ${name}`
    )
  }
  const rootDts = fs.readFileSync(path.join(packed, "dist/index.d.ts"), "utf8")
  for (const name of [
    ...forbiddenRootExports,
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

  // 2) canSavePaymentMethod and SavePaymentMethod default to SAQ A safe (serverCardEntry = false).
  const serverCardPsp = {
    psp_id: "psp_nmi_server",
    key: "nmi-server",
    rail: "nmi",
    card_vault: "nmi",
    display_name: "NMI Server",
    flow: "card",
  }
  const collectJsPsp = {
    psp_id: "psp_nmi_collect",
    key: "nmi-collect",
    rail: "nmi",
    card_vault: "nmi",
    display_name: "NMI Collect",
    flow: "tokenize",
    config: {
      tokenization_key: "tok_test_key",
      tokenization_url: "https://secure.nmi.test/token/Collect.js",
    },
  }
  const platformPsp = {
    psp_id: "psp_platform",
    key: "platform-nmi",
    rail: "nmi",
    card_vault: "platform",
    display_name: "Platform Card",
    flow: "tokenize",
    config: {
      public_api_key: "key_test_platform",
    },
  }
  const stripePsp = {
    psp_id: "psp_stripe",
    key: "stripe",
    rail: "stripe",
    card_vault: "stripe",
    display_name: "Stripe",
    flow: "elements",
    config: {
      publishable_key: "pk_test_123",
    },
  }
  assert.equal(mainEntry.canSavePaymentMethod(serverCardPsp), false)
  assert.equal(
    mainEntry.canSavePaymentMethod(serverCardPsp, { serverCardEntry: false }),
    false
  )
  assert.equal(
    mainEntry.canSavePaymentMethod(serverCardPsp, { serverCardEntry: true }),
    true
  )
  assert.equal(mainEntry.canSavePaymentMethod(collectJsPsp), true)
  assert.equal(mainEntry.canSavePaymentMethod(platformPsp), true)
  assert.equal(mainEntry.canSavePaymentMethod(stripePsp), true)

  const React = await import("react")
  const { renderToStaticMarkup } = await import("react-dom/server")
  const noopClient = client.createBillingClient({
    baseUrl: "https://example.test/v1",
    fetch: async () =>
      new Response(JSON.stringify({}), {
        status: 200,
        headers: { "Content-Type": "application/json" },
      }),
  })
  const renderInProvider = (
    element,
    psps = [serverCardPsp, collectJsPsp, platformPsp, stripePsp]
  ) =>
    renderToStaticMarkup(
      React.createElement(
        mainEntry.BillingProvider,
        {
          client: noopClient,
          config: { capabilities: { route_groups: {}, features: {} }, currencies: [] },
          customerConfig: {
            merchant: {
              display_name: "Test Merchant",
              embed_origins: [],
            },
            payment: { psps },
          },
        },
        element
      )
    )

  // Raw-PAN server card entry is refused by default and when serverCardEntry is false.
  for (const extraProps of [{}, { serverCardEntry: false }]) {
    const html = renderInProvider(
      React.createElement(mainEntry.SavePaymentMethod, {
        psp: serverCardPsp,
        onSaved: () => {},
        ...extraProps,
      })
    )
    assert.ok(
      html.includes('role="alert"'),
      "SavePaymentMethod must show unavailable alert for server card entry by default"
    )
    assert.equal(
      html.includes("<form"),
      false,
      "SavePaymentMethod must not render raw-PAN form without explicit serverCardEntry opt-in"
    )
  }

  // Explicit serverCardEntry={true} opts in to rendering native raw-PAN card fields.
  const optedInHtml = renderInProvider(
    React.createElement(mainEntry.SavePaymentMethod, {
      psp: serverCardPsp,
      serverCardEntry: true,
      onSaved: () => {},
    })
  )
  assert.ok(
    optedInHtml.includes("<form"),
    "SavePaymentMethod with serverCardEntry={true} must render native card form"
  )
  assert.ok(
    optedInHtml.includes('autoComplete="cc-number"') ||
      optedInHtml.includes('autocomplete="cc-number"'),
    "SavePaymentMethod with serverCardEntry={true} must render raw card number input"
  )

  // Tokenized / Basis Theory / Stripe Elements flows continue working with serverCardEntry default (false).
  for (const tokenizedPsp of [collectJsPsp, platformPsp, stripePsp]) {
    const html = renderInProvider(
      React.createElement(mainEntry.SavePaymentMethod, {
        psp: tokenizedPsp,
        onSaved: () => {},
      })
    )
    assert.equal(
      html.includes('role="alert"'),
      false,
      `SavePaymentMethod must render tokenized flow for ${tokenizedPsp.key} without serverCardEntry`
    )
    assert.ok(
      html.includes("<form"),
      `SavePaymentMethod must render a setup form for ${tokenizedPsp.key}`
    )
  }

  // The account panels offer a card_entry: server PSP for new cards only when
  // the host opts in.
  for (const component of ["PaymentMethodsPanel", "AccountBilling"]) {
    for (const serverCardEntry of [undefined, false, true]) {
      const html = renderInProvider(
        React.createElement(
          mainEntry[component],
          serverCardEntry === undefined ? {} : { serverCardEntry }
        ),
        [serverCardPsp]
      )
      assert.equal(
        html.includes("Add card"),
        serverCardEntry === true,
        `${component} serverCardEntry=${serverCardEntry} must offer a server card PSP only when opted in`
      )
    }
  }

  // Client-side fallback helpers are removed: fallback rules are evaluated server-side.
  assert.equal("readPaymentFragment" in mainEntry, false)
  assert.equal("withPaymentFallbacks" in mainEntry, false)

  // EmbeddedPayment keeps the pay URL fragment untouched (#pus_... only).
  const payUrl = "https://pay.example.test/pay/cs_00000000-0000-0000-0000-000000000001#pus_secret123"
  const embeddedHtml = renderInProvider(
    React.createElement(mainEntry.EmbeddedPayment, { url: payUrl })
  )
  assert.ok(
    embeddedHtml.includes(`src="${payUrl}"`),
    "EmbeddedPayment must pass pay URL through unchanged without &fallbacks="
  )

  // ProductList renders every live fixed price provided by the host (relying on billing.BuyerPrices).
  const productListHtml = renderInProvider(
    React.createElement(mainEntry.ProductList, {
      products: [
        {
          id: "prod_1",
          key: "pro",
          display_name: "Pro",
          archived: false,
          prices: [
            {
              id: "pro:monthly:v1",
              key: "monthly",
              kind: "fixed",
              currency: "USD",
              archived: false,
              fixed: {
                unit_amount: "10.00",
                billing_interval_hours: 720,
                access_duration_hours: 720,
              },
            },
            {
              id: "pro:ccbill:v1",
              key: "ccbill",
              kind: "fixed",
              currency: "USD",
              archived: false,
              fixed: {
                unit_amount: "10.00",
                billing_interval_hours: 720,
                access_duration_hours: 720,
              },
              provider: {
                psp: "ccbill",
                psp_id: "psp_ccbill",
                rail: "ccbill",
                access_duration_default: false,
                ids: {},
              },
            },
            {
              id: "pro:deposit:v1",
              key: "deposit",
              kind: "fixed",
              currency: "USD",
              archived: false,
              fixed: {
                unit_amount: "0",
                customer_amount: { min: "5.00", max: "100.00" },
              },
            },
          ],
        },
      ],
      onPaid: () => {},
      onSignInRequired: () => {},
    })
  )
  const buttonMatches = productListHtml.match(/<button\b/g) ?? []
  assert.equal(
    buttonMatches.length,
    2,
    "ProductList must render every live non-deposit fixed price without hardcoded CCBill dedup"
  )

  // Verify CustomerSession auth (clientSecret / fetchClientSecret), invalid combo refusal,
  // public pricing (no Authorization header), cancelSubscription reason, new invalidation
  // events, and new portal/pricing-table exports + SSR safety.
  assert.equal(typeof client.clientSecretSource, "function")
  for (const name of [
    "InvoicesPanel",
    "CreditBalancePanel",
    "MandatesPanel",
    "PricingTable",
    "useInvoices",
    "useAccount",
    "useCreditTransactions",
    "useMandates",
    "usePublicPricing",
  ]) {
    assert.equal(
      typeof mainEntry[name],
      "function",
      `root entry must export ${name}`
    )
  }
  for (const name of [
    "useInvoices",
    "useAccount",
    "useCreditTransactions",
    "useMandates",
    "usePublicPricing",
  ]) {
    assert.equal(
      typeof reactEntry[name],
      "function",
      `react entry must export ${name}`
    )
  }

  // Invalid auth option combinations must throw immediately at construction time.
  assert.throws(
    () =>
      client.createBillingClient({
        getToken: () => "tok_1",
        clientSecret: "csess_1",
      }),
    /cannot combine/
  )
  assert.throws(
    () =>
      client.createBillingClient({
        getToken: () => "tok_1",
        fetchClientSecret: async () => "csess_1",
      }),
    /cannot combine/
  )
  assert.throws(
    () =>
      client.createBillingClient({
        clientSecret: "csess_1",
        fetchClientSecret: async () => "csess_2",
      }),
    /cannot combine/
  )
  assert.throws(
    () => client.createBillingClient({ clientSecret: "   " }),
    /non-empty/
  )
  assert.throws(
    () =>
      renderToStaticMarkup(
        React.createElement(mainEntry.BillingProvider, {
          client: noopClient,
          clientSecret: "csess_1",
        })
      ),
    /not both/
  )
  assert.throws(
    () =>
      renderToStaticMarkup(
        React.createElement(mainEntry.BillingProvider, {
          client: noopClient,
          fetchClientSecret: async () => "csess_1",
        })
      ),
    /not both/
  )

  // Static clientSecret sends Bearer on /me/* and NO Authorization header on getPublicPricing.
  const pricingAuthHeaders = []
  const samplePricingTable = {
    merchant_slug: "acme",
    merchant_name: "Acme",
    products: [
      {
        id: "prod_starter",
        key: "starter",
        display_name: "Starter",
        description: "For small teams",
        tier_group: "core",
        tier_rank: 1,
        entitlements: ["app:basic"],
        credit_grant: {
          currency: "CREDITS",
          amount: "100",
          unit_price: { amount: "0.10", currency: "USD" },
        },
        prices: [
          {
            id: "price_starter_mo",
            key: "starter-monthly",
            billing_type: "recurring",
            amount: "10",
            currency: "USD",
            billing_interval_months: 1,
          },
          {
            id: "price_starter_yr",
            key: "starter-annual",
            billing_type: "recurring",
            amount: "100",
            currency: "USD",
            billing_interval_months: 12,
          },
        ],
      },
    ],
  }
  const staticSessionClient = client.createBillingClient({
    baseUrl: "https://example.test/v1",
    clientSecret: "csess_static_secret",
    fetch: async (input, init) => {
      const headers = new Headers(init.headers)
      pricingAuthHeaders.push({
        url: input,
        auth: headers.get("Authorization"),
        body: init.body ? JSON.parse(String(init.body)) : undefined,
      })
      const pathname = new URL(input).pathname
      if (pathname === "/v1/merchants/acme/pricing") {
        return new Response(JSON.stringify(samplePricingTable), {
          status: 200,
          headers: { "Content-Type": "application/json" },
        })
      }
      if (pathname === "/v1/me") {
        return new Response(
          JSON.stringify({
            id: "cus_1",
            credit_balances: [
              {
                currency: "TOKENS",
                unit: { code: "TOKENS", name: "Tokens", symbol: "TOK", scale: 3 },
                balance: "10",
                overdraft_amount: "0",
                pending_amount: "0",
                accrued_amount: "0",
                available_amount: "10",
                accrual_rate_per_hour: "0",
                as_of: "2026-12-05T00:00:00Z",
                depletes_at: null,
                receivable: null,
              },
            ],
            default_payment_method_id: null,
            low_balance_lines: [],
          }),
          { status: 200, headers: { "Content-Type": "application/json" } }
        )
      }
      if (pathname === "/v1/me/subscriptions/sub_1/cancel") {
        return new Response(
          JSON.stringify({
            id: "sub_1",
            status: "ended",
            sub_status: "user_cancel",
            sync_status: "verified",
          }),
          { status: 200, headers: { "Content-Type": "application/json" } }
        )
      }
      throw new Error(`unexpected static session request ${input}`)
    },
  })
  const pricing = await staticSessionClient.getPublicPricing("acme")
  assert.equal(pricing.merchant_slug, "acme")
  assert.equal(pricing.products.length, 1)
  assert.deepEqual(pricing.products[0].credit_grant?.unit_price, {
    amount: "0.10",
    currency: "USD",
  })
  // Invalid / traversal merchant slugs must be refused locally before issuing fetch.
  for (const badSlug of ["", "   ", ".", "..", " .. "]) {
    await assert.rejects(
      () => staticSessionClient.getPublicPricing(badSlug),
      (err) => err?.code === "invalid_param"
    )
  }
  const acct = await staticSessionClient.getAccount()
  assert.deepEqual(acct.credit_balances[0].unit, {
    code: "TOKENS",
    name: "Tokens",
    symbol: "TOK",
    scale: 3,
  })
  await staticSessionClient.cancelSubscription("sub_1", {
    reason: "too_expensive: over budget",
  })
  await staticSessionClient.cancelSubscription("sub_1")
  assert.deepEqual(pricingAuthHeaders, [
    {
      url: "https://example.test/v1/merchants/acme/pricing",
      auth: null,
      body: undefined,
    },
    {
      url: "https://example.test/v1/me",
      auth: "Bearer csess_static_secret",
      body: undefined,
    },
    {
      url: "https://example.test/v1/me/subscriptions/sub_1/cancel",
      auth: "Bearer csess_static_secret",
      body: { reason: "too_expensive: over budget" },
    },
    {
      url: "https://example.test/v1/me/subscriptions/sub_1/cancel",
      auth: "Bearer csess_static_secret",
      body: {},
    },
  ])

  // fetchClientSecret caches across calls & withLanguage() (including 60s min-TTL
  // sessions under the 30s default skew), refreshes proactively before expiry,
  // retries once on 401 credential_expired, and refuses to retry 401 credential_revoked.
  let secretFetches = 0
  const secretQueue = [
    {
      client_secret: "csess_cached",
      expires_at: new Date(Date.now() + 60 * 1000).toISOString(),
    },
    {
      client_secret: "csess_near_expiry",
      expires_at: new Date(Date.now() + 15 * 1000).toISOString(),
    },
    "csess_refreshed_string",
  ]
  const dynamicAuthSeen = []
  let expiredOnce = false
  const dynamicClient = client.createBillingClient({
    baseUrl: "https://example.test/v1",
    fetchClientSecret: async () => {
      secretFetches += 1
      const next = secretQueue.shift()
      if (!next) throw new Error("unexpected secret fetch")
      return next
    },
    fetch: async (input, init) => {
      const auth = new Headers(init.headers).get("Authorization")
      dynamicAuthSeen.push(auth)
      const pathname = new URL(input).pathname
      if (pathname === "/v1/me/subscriptions/sub_1/cancel" && !expiredOnce) {
        expiredOnce = true
        return new Response(
          JSON.stringify({
            error: {
              type: "authentication_error",
              code: "credential_expired",
              message: "Session expired.",
            },
          }),
          { status: 401, headers: { "Content-Type": "application/json" } }
        )
      }
      if (pathname === "/v1/me/subscriptions/sub_1/cancel") {
        return new Response(
          JSON.stringify({
            id: "sub_1",
            status: "ended",
            sub_status: "user_cancel",
            sync_status: "verified",
          }),
          { status: 200, headers: { "Content-Type": "application/json" } }
        )
      }
      if (pathname === "/v1/me") {
        return new Response(
          JSON.stringify({
            id: "cus_1",
            credit_balances: [
              {
                currency: "TOKENS",
                unit: { code: "TOKENS", name: "Tokens", symbol: "TOK", scale: 3 },
                balance: "10",
                overdraft_amount: "0",
                pending_amount: "0",
                accrued_amount: "0",
                available_amount: "10",
                accrual_rate_per_hour: "0",
                as_of: "2026-12-05T00:00:00Z",
                depletes_at: null,
                receivable: null,
              },
            ],
            default_payment_method_id: null,
            low_balance_lines: [],
          }),
          { status: 200, headers: { "Content-Type": "application/json" } }
        )
      }
      throw new Error(`unexpected dynamic request ${input}`)
    },
  })
  // Concurrent calls deduplicate to one fetchClientSecret and share cache across withLanguage.
  const frDynamic = dynamicClient.withLanguage("fr")
  await Promise.all([dynamicClient.getAccount(), frDynamic.getAccount()])
  assert.equal(secretFetches, 1)
  // Write receives 401 credential_expired -> invalidates & retries once with csess_near_expiry.
  await dynamicClient.cancelSubscription("sub_1", { reason: "paused" })
  assert.equal(secretFetches, 2)
  // Next call sees csess_near_expiry is within 60s skew -> proactively refreshes to csess_refreshed_string.
  await dynamicClient.getAccount()
  assert.equal(secretFetches, 3)
  assert.deepEqual(dynamicAuthSeen, [
    "Bearer csess_cached",
    "Bearer csess_cached",
    "Bearer csess_cached",
    "Bearer csess_near_expiry",
    "Bearer csess_refreshed_string",
  ])

  // 401 credential_revoked must NOT trigger a secret refresh retry.
  let revokedFetches = 0
  const revokedClient = client.createBillingClient({
    baseUrl: "https://example.test/v1",
    fetchClientSecret: async () => {
      revokedFetches += 1
      return "csess_revoked"
    },
    fetch: async () =>
      new Response(
        JSON.stringify({
          error: {
            type: "authentication_error",
            code: "credential_revoked",
            message: "Session revoked.",
          },
        }),
        { status: 401, headers: { "Content-Type": "application/json" } }
      ),
  })
  await assert.rejects(
    () => revokedClient.getAccount(),
    (err) => err?.status === 401 && err?.code === "credential_revoked"
  )
  assert.equal(revokedFetches, 1)

  // Verify new BillingChange invalidation mappings.
  const afterMandateRevoke = reactEntry.bumpBillingVersions(
    v0,
    reactEntry.resourcesForChange({
      type: "mandate.revoked",
      mandateId: "mdt_1",
    })
  )
  assert.equal(afterMandateRevoke.mandates, 1)
  assert.equal(afterMandateRevoke.subscriptions, 1)
  assert.equal(afterMandateRevoke.invoices, 1)
  assert.equal(afterMandateRevoke.paymentMethods, 1)
  assert.equal(afterMandateRevoke.usage, 0)
  assert.equal(afterMandateRevoke.wallet, 0)

  const afterLowBalance = reactEntry.bumpBillingVersions(
    v0,
    reactEntry.resourcesForChange({
      type: "credit_balance.low_balance_line_updated",
      currency: "USD",
    })
  )
  assert.equal(afterLowBalance.wallet, 1)
  assert.equal(afterLowBalance.invoices, 0)

  const afterInvoicePaid = reactEntry.bumpBillingVersions(
    v0,
    reactEntry.resourcesForChange({
      type: "invoice.paid",
      invoiceId: "inv_1",
    })
  )
  assert.equal(afterInvoicePaid.invoices, 1)
  assert.equal(afterInvoicePaid.payments, 1)
  assert.equal(afterInvoicePaid.wallet, 1)
  assert.equal(afterInvoicePaid.subscriptions, 1)
  assert.equal(afterInvoicePaid.entitlements, 1)
  assert.equal(afterInvoicePaid.allowances, 1)

  const afterCanceledFeedback = reactEntry.bumpBillingVersions(
    v0,
    reactEntry.resourcesForChange({
      type: "subscription.canceled",
      subscriptionId: "sub_1",
      feedback: { reason: "too_expensive", comment: "budget" },
    })
  )
  assert.equal(afterCanceledFeedback.subscriptions, 1)
  assert.equal(afterCanceledFeedback.paymentMethods, 1)
  assert.equal(afterCanceledFeedback.mandates, 1)

  // Verify SSR rendering of BillingProvider clientSecret shorthand, new portal panels,
  // AccountBilling stack/tabs/toggles, standalone PricingTable, and CancelSubscriptionDialog.
  const shorthandHtml = renderToStaticMarkup(
    React.createElement(
      mainEntry.BillingProvider,
      {
        clientSecret: "csess_shorthand_ssr",
        baseUrl: "https://example.test/v1",
        config: { capabilities: { route_groups: {}, features: {} }, currencies: [] },
        customerConfig: {
          merchant: { display_name: "Acme", embed_origins: [] },
          payment: { psps: [] },
        },
      },
      React.createElement(mainEntry.AccountBilling)
    )
  )
  for (const testId of [
    "account-billing",
    "subscriptions-panel",
    "payment-methods-panel",
    "invoices-panel",
    "credit-balance-panel",
    "mandates-panel",
    "payment-history",
  ]) {
    assert.ok(
      shorthandHtml.includes(`data-testid="${testId}"`),
      `AccountBilling default stack must render ${testId}`
    )
  }

  const tabbedHtml = renderInProvider(
    React.createElement(mainEntry.AccountBilling, {
      layout: "tabs",
      showMandates: false,
    })
  )
  assert.ok(
    tabbedHtml.includes('role="tablist"'),
    "AccountBilling layout='tabs' must render a tablist"
  )
  assert.ok(
    tabbedHtml.includes("aria-controls=") && tabbedHtml.includes("aria-labelledby="),
    "AccountBilling layout='tabs' must link tabs and tabpanel via aria-controls/aria-labelledby"
  )
  assert.equal(
    tabbedHtml.includes("Authorizations"),
    false,
    "AccountBilling showMandates=false must omit mandates tab"
  )

  const standalonePricingHtml = renderToStaticMarkup(
    React.createElement(mainEntry.PricingTable, {
      merchantSlug: "acme",
      baseUrl: "https://example.test/v1",
    })
  )
  assert.ok(
    standalonePricingHtml.includes('data-testid="pricing-table"'),
    "PricingTable must render standalone outside BillingProvider"
  )

  // Verify packed @openrails/billing-ui/admin exports, SSR, routing, RBAC, and firstArea rules.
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
    admin.billingConfirmWarnings({ subscriptions: [{ status: "ended" }] })
      .length,
    0
  )

  // Verify AdminConsole renders cleanly in SSR without @openrails/auth-ui:
  // 1) unauthenticated with custom renderSignIn slot
  // 2) unauthenticated with default fallback
  // 3) authenticated with preloaded access + custom accounts section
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

  // Verify Ops -> Provider Outbox nav entry and /ops/pending-actions route + area access gating.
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
        item.title === "Provider Outbox" &&
        item.href === "/admin/billing/ops/pending-actions"
    ),
    "Ops nav must expose Provider Outbox at /ops/pending-actions"
  )
  assert.equal(
    opsNav.items?.some(
      (item) =>
        item.title === "Pending actions" ||
        item.title === "Forecast" ||
        item.href === "/admin/billing/ops/forecast"
    ),
    false,
    "Ops nav must label /ops/pending-actions as Provider Outbox, not Pending actions or Forecast"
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
      allowedHtml.includes("the provider outbox"),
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
      deniedHtml.includes("the provider outbox"),
      `${route} must gate access by pending_actions, not merchant_config`
    )
  }

  // Verify Discounts, Credit Notes, and Tax Rates nav entries and route + RBAC gating.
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
  assert.deepEqual(
    fullNav.settings.items,
    [
      { title: "General", href: "/admin/billing/settings" },
      { title: "Payment providers", href: "/admin/billing/settings/psps" },
      { title: "Tax", href: "/admin/billing/settings/tax" },
    ],
    "Settings nav must expose General, Payment providers, and Tax when merchant_config is granted"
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
    "Settings nav must omit Tax sub-items when merchant_config is none"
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
      route: "/admin/billing/settings/psps",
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
      "/src/admin/pages/dashboard/index.tsx"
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
    "Packed @openrails/billing-ui (buyer + ./admin) exports, declarations, scoped styles, tree-shake isolation, i18n, CSP nonce, PCI defaults, portal panels, AdminConsole SSR, BillingAdmin standalone nav SSR, and firstArea checks passed."
  )
} finally {
  fs.rmSync(temp, { recursive: true, force: true })
}
