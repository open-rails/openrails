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
  assert.equal("./admin" in manifest.exports, false, "admin entry moved to @openrails/billing-admin")
  assert.equal("./admin.css" in manifest.exports, false, "admin.css moved to @openrails/billing-admin")
  assert.equal(manifest.peerDependencies?.react, ">=18 <20")
  assert.equal(manifest.peerDependencies?.["react-dom"], ">=18 <20")
  assert.equal("@openrails/auth-ui" in (manifest.peerDependencies ?? {}), false)
  assert.equal("@tanstack/react-query" in (manifest.peerDependencies ?? {}), false)
  for (const adminDep of [
    "@openrails/auth-ui",
    "@tanstack/react-form",
    "@tanstack/react-query",
    "@tanstack/react-table",
    "lucide-react",
    "react-grid-layout",
    "recharts",
    "sonner",
  ]) {
    assert.equal(
      adminDep in (manifest.dependencies ?? {}),
      false,
      `buyer @openrails/billing-ui must not depend on ${adminDep}`
    )
  }
  const stylesCss = fs.readFileSync(path.join(packed, "dist/styles.css"), "utf8")
  assert.ok(stylesCss.includes(".orck"), "buyer stylesheet must be scoped under .orck")
  assert.equal(stylesCss.includes(".orba"), false, "buyer stylesheet must not contain admin .orba rules")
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
          JSON.stringify({ id: "sub_1", status: "canceled" }),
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
          JSON.stringify({ id: "sub_1", status: "canceled" }),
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

  console.log(
    "Packed SDK exports, declarations, assets, i18n, CSP nonce, per-resource invalidation, PCI defaults, customer session auth, portal panels, pricing table and client routes passed."
  )
} finally {
  fs.rmSync(temp, { recursive: true, force: true })
}
