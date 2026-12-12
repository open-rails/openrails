import assert from "node:assert/strict"
import path from "node:path"
import { after, before, describe, it } from "node:test"
import React from "react"
import { renderToStaticMarkup } from "react-dom/server"
import { createServer } from "vite"

const root = path.resolve(import.meta.dirname, "..")

let ssr
let client
let reactEntry
let mainEntry

before(async () => {
  ssr = await createServer({
    root,
    configFile: path.join(root, "vite.config.ts"),
    logLevel: "silent",
    server: { middlewareMode: true },
    appType: "custom",
  })
  client = await ssr.ssrLoadModule("/src/client/index.ts")
  reactEntry = await ssr.ssrLoadModule("/src/react/index.ts")
  mainEntry = await ssr.ssrLoadModule("/src/index.ts")
})

after(async () => {
  await ssr?.close()
})

const jsonResponse = (body, status = 200) =>
  new Response(JSON.stringify(body), {
    status,
    headers: { "Content-Type": "application/json" },
  })

describe("@openrails/billing-ui buyer client, react, and PCI unit checks", () => {
  it("tracks language changes across setLanguage and withLanguage", async () => {
    const seenLanguages = []
    const baseClient = client.createBillingClient({
      baseUrl: "https://example.test/v1",
      fetch: async (_input, init) => {
        seenLanguages.push(new Headers(init.headers).get("Accept-Language"))
        return jsonResponse({
          capabilities: { route_groups: {}, features: {} },
          currencies: [],
        })
      },
    })
    const frClient = baseClient.withLanguage("fr")
    assert.notEqual(frClient, baseClient)
    assert.equal(baseClient.withLanguage(undefined), baseClient)
    await frClient.getConfig()
    await baseClient.getConfig()
    assert.deepEqual(seenLanguages, ["fr", null])

    baseClient.setLanguage("de")
    const clearedClient = baseClient.withLanguage(undefined)
    assert.notEqual(clearedClient, baseClient)
    await clearedClient.getConfig()
    frClient.setLanguage("es")
    const restoredFr = frClient.withLanguage("fr")
    assert.notEqual(restoredFr, frClient)
    await restoredFr.getConfig()
    assert.deepEqual(seenLanguages, ["fr", null, null, "fr"])
  })

  it("handles /v1/me/* endpoints, 402 payment errors, payment-intent lookups, and fire-and-forget reportPortalFailure", async () => {
    const calls = []
    const sampleSub = { id: "sub_1", status: "active" }
    const sampleInv = {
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
    let retryAttempt = 0
    const apiClient = client.createBillingClient({
      baseUrl: "https://example.test/v1",
      fetch: async (input, init) => {
        const headers = new Headers(init.headers)
        const method = init.method ?? "GET"
        calls.push({
          url: input,
          method,
          idempotencyKey: headers.get("Idempotency-Key"),
          keepalive: init.keepalive ?? false,
          body: init.body ? JSON.parse(String(init.body)) : undefined,
        })
        const parsed = new URL(input)
        const p = parsed.pathname
        if (p === "/v1/me/mandates" && method === "GET")
          return jsonResponse({ data: [sampleMandate], next_cursor: "mdt_next" })
        if (p === "/v1/me/mandates/mdt_1/revoke" && method === "POST")
          return jsonResponse({
            mandate: { ...sampleMandate, status: "revoked" },
            subscription: sampleSub,
            usage_invoices: [sampleInv],
          })
        if (p === "/v1/me/invoices/inv_1/payment-intent" && method === "GET") {
          assert.equal(parsed.searchParams.get("idempotency_key"), "idem_inv_1")
          assert.equal(headers.get("Idempotency-Key"), null)
          return jsonResponse({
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
          })
        }
        if (p === "/v1/me/checkout-sessions/cs_1/payment-intent" && method === "GET") {
          assert.equal(parsed.searchParams.get("idempotency_key"), "idem_cs_1")
          assert.equal(headers.get("Idempotency-Key"), null)
          return jsonResponse({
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
          })
        }
        if (p === "/v1/me/subscriptions/sub_1/retry-now" && method === "POST") {
          retryAttempt += 1
          return jsonResponse(
            {
              subscription: sampleSub,
              status: retryAttempt === 1 ? "processing" : "succeeded",
              replayed: retryAttempt > 1,
            },
            retryAttempt === 1 ? 202 : 200
          )
        }
        if (p === "/v1/me/credit-transactions" && method === "GET")
          return jsonResponse({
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
          })
        if (p === "/v1/me/access-tenure" && method === "GET")
          return jsonResponse({
            as_of: "2026-01-01T00:00:00Z",
            seconds: { pro: 86400, library: 3600 },
          })
        if (p === "/v1/me/stripe/billing-portal-sessions" && method === "POST")
          return jsonResponse({ url: "https://billing.stripe.com/session/test" })
        if (p === "/v1/me/invoices/inv_1/pay" && method === "POST")
          return jsonResponse(
            { error: { type: "card_error", code: "card_declined", message: "Declined.", invoice: sampleInv } },
            402
          )
        if (p === "/v1/me/checkout-sessions/cs_1/pay" && method === "POST")
          return jsonResponse(
            { error: { type: "card_error", code: "payment_failed", message: "Failed.", checkout_session: sampleSession } },
            402
          )
        if (p === "/v1/me/portal-failures" && method === "POST")
          return new Response(null, { status: 204 })
        throw new Error(`unexpected mock request ${method} ${input}`)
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

    assert.equal((await apiClient.getInvoicePaymentIntent("inv_1", "idem_inv_1")).id, "pi_1")
    assert.equal((await apiClient.getCheckoutSessionPaymentIntent("cs_1", "idem_cs_1")).id, "pi_2")

    await apiClient.reportPortalFailure({
      payable_id: "cs_1",
      surface: "direct",
      driver: "collect_js",
      reason: "elements_mount_timeout",
    })
    assert.equal(calls.at(-1)?.keepalive, true)
    assert.equal(calls.at(-1)?.url, "https://example.test/v1/me/portal-failures")

    const failingClient = client.createBillingClient({
      baseUrl: "https://example.test/v1",
      fetch: async () => {
        throw new TypeError("network down")
      },
    })
    await failingClient.reportPortalFailure({
      surface: "pay_url",
      driver: "page",
      reason: "page_boot_failed",
    })

    assert.deepEqual(
      calls.slice(0, 7).map((c) => [c.method, c.url, c.idempotencyKey, c.body]),
      [
        ["GET", "https://example.test/v1/me/mandates?limit=10&cursor=cur_1", null, undefined],
        ["POST", "https://example.test/v1/me/mandates/mdt_1/revoke", null, undefined],
        ["POST", "https://example.test/v1/me/subscriptions/sub_1/retry-now", "idem_retry_1", { payment_method_id: "pm_1" }],
        ["POST", "https://example.test/v1/me/subscriptions/sub_1/retry-now", "idem_retry_1", {}],
        ["GET", "https://example.test/v1/me/credit-transactions?limit=25&cursor=wcur_1&currency=USD", null, undefined],
        ["GET", "https://example.test/v1/me/access-tenure?entitlement=pro&entitlement=library&at=2026-01-01T00%3A00%3A00Z", null, undefined],
        ["POST", "https://example.test/v1/me/stripe/billing-portal-sessions", null, undefined],
      ]
    )
  })

  it("enforces CustomerSession auth combinations, public pricing slug validation, proactive refresh, and revoked refusal", async () => {
    assert.throws(
      () => client.createBillingClient({ getToken: () => "tok_1", clientSecret: "csess_1" }),
      /cannot combine/
    )
    assert.throws(
      () => client.createBillingClient({ getToken: () => "tok_1", fetchClientSecret: async () => "csess_1" }),
      /cannot combine/
    )
    assert.throws(
      () => client.createBillingClient({ clientSecret: "csess_1", fetchClientSecret: async () => "csess_2" }),
      /cannot combine/
    )
    assert.throws(() => client.createBillingClient({ clientSecret: "   " }), /non-empty/)

    const noopClient = client.createBillingClient({
      baseUrl: "https://example.test/v1",
      fetch: async () => jsonResponse({}),
    })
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

    // Static clientSecret sends Bearer on /me/* and NO Authorization on getPublicPricing.
    const seen = []
    const staticClient = client.createBillingClient({
      baseUrl: "https://example.test/v1",
      clientSecret: "csess_static_secret",
      fetch: async (input, init) => {
        seen.push({
          url: input,
          auth: new Headers(init.headers).get("Authorization"),
          body: init.body ? JSON.parse(String(init.body)) : undefined,
        })
        const p = new URL(input).pathname
        if (p === "/v1/merchants/acme/pricing")
          return jsonResponse({ merchant_slug: "acme", merchant_name: "Acme", products: [] })
        if (p === "/v1/me")
          return jsonResponse({ id: "cus_1", credit_balances: [], default_payment_method_id: null, low_balance_lines: [] })
        if (p === "/v1/me/subscriptions/sub_1/cancel")
          return jsonResponse({ id: "sub_1", status: "ended", dunning_state: null, end_reason: "user" })
        throw new Error(`unexpected ${input}`)
      },
    })
    assert.equal((await staticClient.getPublicPricing("acme")).merchant_slug, "acme")
    for (const badSlug of ["", "   ", ".", "..", " .. "]) {
      await assert.rejects(
        () => staticClient.getPublicPricing(badSlug),
        (err) => err?.code === "invalid_param"
      )
    }
    await staticClient.getAccount()
    await staticClient.cancelSubscription("sub_1", { reason: "too_expensive" })
    await staticClient.cancelSubscription("sub_1")
    assert.deepEqual(seen, [
      { url: "https://example.test/v1/merchants/acme/pricing", auth: null, body: undefined },
      { url: "https://example.test/v1/me", auth: "Bearer csess_static_secret", body: undefined },
      { url: "https://example.test/v1/me/subscriptions/sub_1/cancel", auth: "Bearer csess_static_secret", body: { reason: "too_expensive" } },
      { url: "https://example.test/v1/me/subscriptions/sub_1/cancel", auth: "Bearer csess_static_secret", body: {} },
    ])

    // Dynamic fetchClientSecret caches across withLanguage, retries once on 401 credential_expired,
    // proactively refreshes within skew, and refuses to retry 401 credential_revoked.
    let secretFetches = 0
    const secretQueue = [
      { client_secret: "csess_cached", expires_at: new Date(Date.now() + 60_000).toISOString() },
      { client_secret: "csess_near_expiry", expires_at: new Date(Date.now() + 15_000).toISOString() },
      "csess_refreshed_string",
    ]
    const dynamicAuthSeen = []
    let expiredOnce = false
    const dynamicClient = client.createBillingClient({
      baseUrl: "https://example.test/v1",
      fetchClientSecret: async () => {
        secretFetches += 1
        return secretQueue.shift()
      },
      fetch: async (input, init) => {
        dynamicAuthSeen.push(new Headers(init.headers).get("Authorization"))
        const p = new URL(input).pathname
        if (p === "/v1/me/subscriptions/sub_1/cancel" && !expiredOnce) {
          expiredOnce = true
          return jsonResponse(
            { error: { type: "authentication_error", code: "credential_expired", message: "Expired." } },
            401
          )
        }
        if (p === "/v1/me/subscriptions/sub_1/cancel")
          return jsonResponse({ id: "sub_1", status: "ended" })
        return jsonResponse({ id: "cus_1", credit_balances: [], default_payment_method_id: null, low_balance_lines: [] })
      },
    })
    await Promise.all([dynamicClient.getAccount(), dynamicClient.withLanguage("fr").getAccount()])
    assert.equal(secretFetches, 1)
    await dynamicClient.cancelSubscription("sub_1", { reason: "paused" })
    assert.equal(secretFetches, 2)
    await dynamicClient.getAccount()
    assert.equal(secretFetches, 3)
    assert.deepEqual(dynamicAuthSeen, [
      "Bearer csess_cached",
      "Bearer csess_cached",
      "Bearer csess_cached",
      "Bearer csess_near_expiry",
      "Bearer csess_refreshed_string",
    ])

    let revokedFetches = 0
    const revokedClient = client.createBillingClient({
      baseUrl: "https://example.test/v1",
      fetchClientSecret: async () => {
        revokedFetches += 1
        return "csess_revoked"
      },
      fetch: async () =>
        jsonResponse(
          { error: { type: "authentication_error", code: "credential_revoked", message: "Revoked." } },
          401
        ),
    })
    await assert.rejects(
      () => revokedClient.getAccount(),
      (err) => err?.status === 401 && err?.code === "credential_revoked"
    )
    assert.equal(revokedFetches, 1)
  })

  it("maps BillingChange events to per-resource version invalidations", () => {
    const v0 = reactEntry.initialBillingVersions()
    for (const resource of reactEntry.BILLING_RESOURCES) assert.equal(v0[resource], 0)
    assert.equal(reactEntry.bumpBillingVersions(v0, []), v0)

    const afterAll = reactEntry.bumpBillingVersions(v0)
    for (const resource of reactEntry.BILLING_RESOURCES) assert.equal(afterAll[resource], 1)

    const bump = (change) =>
      reactEntry.bumpBillingVersions(v0, reactEntry.resourcesForChange(change))

    const pmAdd = bump({ type: "payment_method.added", paymentMethodId: "pm_1" })
    assert.equal(pmAdd.paymentMethods, 1)
    assert.equal(pmAdd.mandates, 1)
    assert.equal(pmAdd.subscriptions, 0)
    assert.equal(pmAdd.wallet, 0)

    const pmDefault = bump({ type: "payment_method.default_changed", paymentMethodId: "pm_1" })
    assert.equal(pmDefault.paymentMethods, 1)
    assert.equal(pmDefault.subscriptions, 1)
    assert.equal(pmDefault.mandates, 1)
    assert.equal(pmDefault.invoices, 0)

    const revoked = bump({ type: "mandate.revoked", mandateId: "mdt_1" })
    assert.equal(revoked.mandates, 1)
    assert.equal(revoked.subscriptions, 1)
    assert.equal(revoked.invoices, 1)
    assert.equal(revoked.paymentMethods, 1)
    assert.equal(revoked.wallet, 0)

    const lowBal = bump({ type: "credit_balance.low_balance_line_updated", currency: "USD" })
    assert.equal(lowBal.wallet, 1)
    assert.equal(lowBal.invoices, 0)

    const invPaid = bump({ type: "invoice.paid", invoiceId: "inv_1" })
    assert.equal(invPaid.invoices, 1)
    assert.equal(invPaid.payments, 1)
    assert.equal(invPaid.wallet, 1)
    assert.equal(invPaid.subscriptions, 1)
    assert.equal(invPaid.entitlements, 1)
    assert.equal(invPaid.allowances, 1)

    const canceled = bump({
      type: "subscription.canceled",
      subscriptionId: "sub_1",
      feedback: { reason: "too_expensive", comment: "budget" },
    })
    assert.equal(canceled.subscriptions, 1)
    assert.equal(canceled.paymentMethods, 1)
    assert.equal(canceled.mandates, 1)
  })

  it("injects and replaces CSP nonced style tags safely and resolves localized country names", () => {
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
      assert.deepEqual(appendedOrder, [
        { id: "billing-ui-styles", nonce: "csp-nonce-1", hasCss: true, marker: "" },
      ])
      mainEntry.installBillingStyles("csp-nonce-other")
      assert.equal(elementsById.get("billing-ui-styles").nonce, "csp-nonce-1")

      // Replace stale un-nonced tag via replaceWith.
      elementsById.clear()
      const replaced = []
      const staleWithReplace = {
        id: "billing-ui-styles",
        nonce: "",
        textContent: "",
        replaceWith: (next) => {
          replaced.push(next.nonce)
          elementsById.set(next.id, next)
        },
      }
      elementsById.set("billing-ui-styles", staleWithReplace)
      mainEntry.installBillingStyles("csp-nonce-2")
      assert.deepEqual(replaced, ["csp-nonce-2"])
      assert.equal(elementsById.get("billing-ui-styles").nonce, "csp-nonce-2")

      // Fallback to removeChild + appendChild when replaceWith is unavailable.
      elementsById.clear()
      const removed = []
      const staleNoReplace = {
        id: "billing-ui-styles",
        nonce: "",
        textContent: "",
        parentNode: {
          removeChild: (node) => {
            removed.push(node)
            elementsById.delete(node.id)
          },
          appendChild: (node) => {
            elementsById.set(node.id, node)
            return node
          },
        },
      }
      elementsById.set("billing-ui-styles", staleNoReplace)
      mainEntry.installBillingStyles("csp-nonce-3")
      assert.deepEqual(removed, [staleNoReplace])
      assert.equal(elementsById.get("billing-ui-styles").nonce, "csp-nonce-3")
    } finally {
      globalThis.document = origDocument
    }

    assert.equal(mainEntry.countryOptions("de").find((c) => c.code === "DE")?.name, "Deutschland")
    assert.equal(mainEntry.countryOptions("en").find((c) => c.code === "DE")?.name, "Germany")
    assert.equal(mainEntry.countryOptions("ja").find((c) => c.code === "JP")?.name, "日本")
    assert.equal(mainEntry.countryOptions("invalid_locale_!!!").find((c) => c.code === "DE")?.name, "Germany")
  })

  it("enforces SAQ A PCI defaults for canSavePaymentMethod and SavePaymentMethod and preserves EmbeddedPayment URL fragments", () => {
    const serverCardPsp = { psp_id: "psp_nmi_server", key: "nmi-server", rail: "nmi", card_vault: "nmi", display_name: "NMI Server", flow: "card" }
    const collectJsPsp = { psp_id: "psp_nmi_collect", key: "nmi-collect", rail: "nmi", card_vault: "nmi", display_name: "NMI Collect", flow: "tokenize", config: { tokenization_key: "tok_test_key", tokenization_url: "https://secure.nmi.test/token/Collect.js" } }
    const platformPsp = { psp_id: "psp_platform", key: "platform-nmi", rail: "nmi", card_vault: "platform", display_name: "Platform Card", flow: "tokenize", config: { public_api_key: "key_test_platform" } }
    const stripePsp = { psp_id: "psp_stripe", key: "stripe", rail: "stripe", card_vault: "stripe", display_name: "Stripe", flow: "elements", config: { publishable_key: "pk_test_123" } }

    assert.equal(mainEntry.canSavePaymentMethod(serverCardPsp), false)
    assert.equal(mainEntry.canSavePaymentMethod(serverCardPsp, { serverCardEntry: false }), false)
    assert.equal(mainEntry.canSavePaymentMethod(serverCardPsp, { serverCardEntry: true }), true)
    assert.equal(mainEntry.canSavePaymentMethod(collectJsPsp), true)
    assert.equal(mainEntry.canSavePaymentMethod(platformPsp), true)
    assert.equal(mainEntry.canSavePaymentMethod(stripePsp), true)

    const noopClient = client.createBillingClient({
      baseUrl: "https://example.test/v1",
      fetch: async () => jsonResponse({}),
    })
    const renderInProvider = (element, psps = [serverCardPsp, collectJsPsp, platformPsp, stripePsp]) =>
      renderToStaticMarkup(
        React.createElement(
          mainEntry.BillingProvider,
          {
            client: noopClient,
            config: { capabilities: { route_groups: {}, features: {} }, currencies: [] },
            customerConfig: { merchant: { display_name: "Test", embed_origins: [] }, payment: { psps } },
          },
          element
        )
      )

    const defaultHtml = renderInProvider(
      React.createElement(mainEntry.SavePaymentMethod, { psp: serverCardPsp, onSaved: () => {} })
    )
    assert.ok(defaultHtml.includes('role="alert"'))
    assert.equal(defaultHtml.includes("<form"), false)

    const optedInHtml = renderInProvider(
      React.createElement(mainEntry.SavePaymentMethod, {
        psp: serverCardPsp,
        serverCardEntry: true,
        onSaved: () => {},
      })
    )
    assert.ok(optedInHtml.includes("<form"))
    assert.ok(optedInHtml.includes('autocomplete="cc-number"') || optedInHtml.includes('autoComplete="cc-number"'))

    const payUrl = "https://pay.example.test/pay/cs_00000000-0000-0000-0000-000000000001#pus_secret123"
    const embeddedHtml = renderInProvider(
      React.createElement(mainEntry.EmbeddedPayment, { url: payUrl })
    )
    assert.ok(embeddedHtml.includes(`src="${payUrl}"`))
  })
})
