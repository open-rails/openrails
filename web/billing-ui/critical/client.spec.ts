import { test as base, expect, type Page } from "@playwright/test"
import type {} from "./app"

const test = base.extend({
  page: async ({ page }, run, info) => {
    await page.goto("/")
    await expect(page.locator("body")).toHaveAttribute("data-ready", "true")
    await run(page)
    await info.attach("client-methods", {
      body: JSON.stringify(await page.evaluate(() => window.calls)),
      contentType: "application/json",
    })
  },
})
async function card(page: Page, decline = "") {
  return page.evaluate(async (decline) => {
    const response = await fetch("/__fixture/card", {
      method: "POST",
      body: JSON.stringify({ decline }),
    })
    if (!response.ok) throw new Error("external card fixture failed")
    return (await response.json()) as { token: string }
  }, decline)
}
async function authenticate(page: Page, secret: string) {
  const result = await page.evaluate(async (secret) => {
    const response = await fetch("/__fixture/authenticate", {
      method: "POST",
      body: JSON.stringify({ id: secret.split("_secret_")[0] }),
    })
    return response.status
  }, secret)
  expect(result).toBe(204)
}

test("OR-UI-01: exact draft, checkout ownership, paid receipt and customer policy", async ({
  page,
}) => {
  const facts = await page.evaluate(async () => {
    const c = window.billing,
      f = window.fixture
    const config = await c.getConfig(),
      customer = await c.getCustomerConfig(),
      account = await c.getAccount()
    const cart = await c.setDraftLine(f.price, { quantity: 3 })
    const draft = await c.getDraftCheckoutSession()
    await c.deleteDraftCheckoutSession()
    const empty = await c.getDraftCheckoutSession()
    const session = await c.createCheckoutSession({
      lines: [{ price_id: f.price, quantity: 3 }],
      idempotencyKey: "sdk-prepare-oneoff",
    })
    const own = await c.getCheckoutSession(session.id)
    let foreign: unknown
    try {
      await window.makeBilling(f.otherToken).getCheckoutSession(session.id)
    } catch (error) {
      foreign = {
        status: (error as { status: number }).status,
        code: (error as { code: string }).code,
      }
    }
    const low = await c.setLowBalanceLine({
      currency: "credits",
      amount: "25",
    })
    const changed = await c.getAccount()
    const usage = await c.getUsage({
      currency: "USD",
      groupBy: "event_type",
      from: "2026-01-01T00:00:00Z",
      to: "2030-01-01T00:00:00Z",
    })
    return {
      config,
      customer,
      account,
      cart,
      draft,
      empty,
      session: own,
      foreign,
      low,
      changed,
      usage,
      f,
    }
  })
  expect(facts.config.currencies.find((x) => x.code === "USD")).toMatchObject({
    decimals: 6,
  })
  expect(facts.customer.merchant.display_name).toBe("Alpha")
  expect(facts.account.id).toBe(facts.f.alice)
  expect(facts.cart).toMatchObject({ status: "draft", total: "29.97" })
  expect(facts.cart.lines[0]).toMatchObject({
    price_id: facts.f.price,
    quantity: 3,
    amount: "29.97",
    refusal: null,
  })
  expect(facts.draft?.id).toBe(facts.cart.id)
  expect(facts.empty).toBeNull()
  expect(facts.session).toMatchObject({
    customer_id: facts.f.alice,
    status: "open",
    total: "29.97",
    invoice_id: null,
  })
  expect(facts.foreign).toMatchObject({ status: 404 })
  expect(facts.low).toMatchObject({
    currency: "CREDITS",
    amount: "25",
    source: "customer",
  })
  expect(facts.changed.low_balance_lines).toContainEqual(facts.low)
  expect(facts.usage.customer_id).toBe(facts.f.alice)
  expect(facts.usage.data).toMatchObject([
    { key: "sdk-compute", amount: "0.00002", event_count: 1 },
  ])
  const entered = await card(page)
  const paid = await page.evaluate(
    async ({ id, token }) =>
      window.billing.payCheckoutSession(id, {
        payment: { token },
        expectedTotal: "29.97",
        reusable: true,
        idempotencyKey: "sdk-oneoff",
      }),
    { id: facts.session.id, token: entered.token }
  )
  expect(paid.error).toBeUndefined()
  expect(paid.session).toMatchObject({
    id: facts.session.id,
    status: "complete",
    total: "29.97",
  })
  expect(paid.session.invoice_id).toMatch(/^in_/)
  const invoice = await page.evaluate(
    (id) => window.billing.getInvoice(id!),
    paid.session.invoice_id
  )
  expect(invoice).toMatchObject({
    id: paid.session.invoice_id,
    checkout_session_id: facts.session.id,
    status: "paid",
    total: "29.97",
  })
  const receipt = await page.evaluate(
    (id) => window.billing.getCheckoutSessionPaymentIntent(id, "sdk-oneoff"),
    facts.session.id
  )
  expect(receipt).toMatchObject({
    checkout_session_id: facts.session.id,
    customer_id: facts.f.alice,
    status: "succeeded",
    amount: "29.97",
    currency: "USD",
    payment_id: invoice.payment.payment_id,
  })
  expect(receipt.invoice_id).toBeNull()
  expect(receipt.id).toMatch(/^pi_/)
  expect(receipt.payment_method_id).toBeTruthy()
  await page.evaluate(
    (id) =>
      window.billing.reportPortalFailure({
        payable_id: id,
        surface: "embedded",
        driver: "iframe",
        reason: "iframe_load_timeout",
      }),
    facts.session.id
  )
  const after = await page.evaluate(() =>
    window.billing.getEntitlements({ prefix: "library:" })
  )
  expect(after.data.map((row) => row.entitlement)).toEqual(["library:read"])
})

test("OR-UI-04: bounded read retry, inflight cancellation and write refusal", async ({
  page,
}) => {
  const retried = await page.evaluate(() =>
    window.makeBilling(window.fixture.token, "retry-once").getAccount()
  )
  expect(retried.id).toBe(await page.evaluate(() => window.fixture.alice))
  const failures = await page.evaluate(async () => {
    const out: number[] = []
    try {
      await window
        .makeBilling(window.fixture.token, "always-unavailable")
        .getAccount()
    } catch (error) {
      out.push((error as { status: number }).status)
    }
    try {
      await window
        .makeBilling(window.fixture.token, "write-unavailable")
        .setDraftLine(window.fixture.price, { quantity: 3 })
    } catch (error) {
      out.push((error as { status: number }).status)
    }
    return out
  })
  expect(failures).toEqual([503, 503])
  const canceled = await page.evaluate(async () => {
    const controller = new AbortController()
    const pending = window
      .makeBilling(window.fixture.token, "hang")
      .getAccount(controller.signal)
      .then(
        () => "unexpected-success",
        (error: Error) => error.name
      )
    const deadline = Date.now() + 5000
    let arrived = false
    while (Date.now() < deadline) {
      const counts = (await (
        await fetch("/__fixture/counts")
      ).json()) as Record<string, number>
      if (counts.hang === 1) {
        arrived = true
        break
      }
      await new Promise((resolve) => setTimeout(resolve, 10))
    }
    controller.abort()
    if (!arrived)
      throw new Error(
        "the real inflight request never reached the network barrier"
      )
    return pending
  })
  expect(canceled).toBe("AbortError")
  const counts = await page.evaluate(
    async () =>
      (await (await fetch("/__fixture/counts")).json()) as Record<
        string,
        number
      >
  )
  expect(counts).toMatchObject({
    "retry-once": 2,
    "always-unavailable": 2,
    "write-unavailable": 1,
    hang: 1,
  })
  const draft = await page.evaluate(() =>
    window.billing.getDraftCheckoutSession()
  )
  expect(draft).toBeNull()
})

test("OR-UI-05: a real expired-token refusal refreshes once before one accepted write", async ({
  page,
}) => {
  const accepted = await page.evaluate(async () => {
    const client = window.makeRefreshingBilling()
    const created = await client.createCheckoutSession({
      lines: [{ price_id: window.fixture.price, quantity: 2 }],
      idempotencyKey: "sdk-prepare-after-refresh",
    })
    const read = await client.getCheckoutSession(created.id)
    return { created, read, refreshes: window.refreshes }
  })
  expect(accepted.refreshes).toBe(2)
  expect(accepted.created).toMatchObject({
    status: "open",
    total: "19.98",
  })
  expect(accepted.read.id).toBe(accepted.created.id)
  const counts = await page.evaluate(
    async () =>
      (await (await fetch("/__fixture/counts")).json()) as Record<
        string,
        number
      >
  )
  expect(counts["POST /v1/me/checkout-sessions"]).toBe(2)
})

test("OR-UI-02: bank challenges, saved cards and subscription changes", async ({
  page,
}) => {
  const entered = await card(page, "auth")
  const pending = await page.evaluate(
    (token) =>
      window.billing.addPaymentMethod({ psp_id: window.fixture.psp, token }),
    entered.token
  )
  expect(pending.status).toBe("requires_action")
  expect(pending.next_action?.type).toBe("authenticate")
  await authenticate(page, pending.next_action!.payload!.client_secret)
  const saved = await page.evaluate(
    (id) => window.billing.confirmPaymentMethod(id),
    pending.id
  )
  expect(saved.id).toBe(pending.id)
  expect(saved.status).toBe("active")
  const methods = await page.evaluate(() => window.billing.listPaymentMethods())
  expect(methods.data.map((item) => item.id)).toContain(saved.id)
  await page.evaluate(
    (id) => window.billing.setDefaultPaymentMethod({ paymentMethodId: id }),
    saved.id
  )
  const account = await page.evaluate(() => window.billing.getAccount())
  expect(account.default_payment_method_id).toBe(saved.id)
  const purchase = await page.evaluate(
    async (id) => {
      const session = await window.billing.createCheckoutSession({
        lines: [{ price_id: window.fixture.subscriptionPrice }],
        idempotencyKey: "sdk-prepare-enrollment",
      })
      return window.billing.payCheckoutSession(session.id, {
        expectedTotal: "10",
        payment: { payment_method_id: id },
        idempotencyKey: "sdk-enrollment",
      })
    },
    saved.id
  )
  expect(purchase.session.payment.status).toBe("requires_action")
  await authenticate(
    page,
    purchase.session.payment.next_action!.payload!.client_secret
  )
  const complete = await page.evaluate(
    (id) => window.billing.confirmCheckoutSession(id),
    purchase.session.id
  )
  expect(complete.session.status).toBe("complete")
  expect(complete.session.invoice_id).toMatch(/^in_/)
  const invoice = await page.evaluate(
    (id) => window.billing.getInvoice(id!),
    complete.session.invoice_id
  )
  expect(invoice.status).toBe("paid")
  let subscriptionID = invoice.lines[0].subscription_id!
  const original = await page.evaluate(
    (id) => window.billing.getSubscription(id),
    subscriptionID
  )
  expect(original.status).toBe("active")
  const assigned = await page.evaluate(
    ({ id, method }) => window.billing.setSubscriptionPaymentMethod(id, method),
    { id: subscriptionID, method: saved.id }
  )
  expect(assigned.payment_method_id).toBe(saved.id)
  const preview = await page.evaluate(
    (id) =>
      window.billing.previewSubscriptionChange(id, {
        priceId: window.fixture.upgradePrice,
      }),
    subscriptionID
  )
  expect(preview).toMatchObject({
    currency: "USD",
    effective: "now",
    amount_due_now: "10",
    next_charge_amount: "20",
    price_id: await page.evaluate(() => window.fixture.upgradePrice),
  })
  const change = await page.evaluate(
    (id) =>
      window.billing.changeSubscription(id, {
        priceId: window.fixture.upgradePrice,
        idempotencyKey: "sdk-upgrade",
      }),
    subscriptionID
  )
  expect(change.status).toBe("requires_action")
  await authenticate(page, change.next_action!.payload!.client_secret)
  const upgraded = await page.evaluate(
    (id) => window.billing.confirmSubscriptionChange(id),
    subscriptionID
  )
  expect(upgraded.status).toBe("succeeded")
  expect(upgraded.subscription_id).toBeTruthy()
  subscriptionID = upgraded.subscription_id!
  const live = await page.evaluate(
    (id) => window.billing.getSubscription(id),
    subscriptionID
  )
  expect(live.price_id).toBe(
    await page.evaluate(() => window.fixture.upgradePrice)
  )
  const canceled = await page.evaluate(
    (id) => window.billing.cancelSubscription(id),
    subscriptionID
  )
  expect(canceled.status).toBe("active")
  expect(canceled.cancel_at_period_end).toBe(true)
  const resumed = await page.evaluate(
    (id) => window.billing.resumeSubscription(id),
    subscriptionID
  )
  expect(resumed.status).toBe("active")
  expect(resumed.cancel_at_period_end).toBe(false)
  expect(resumed.current_period_ends_at).toBe(original.current_period_ends_at)
  const disposable = await card(page)
  const extra = await page.evaluate(
    (token) =>
      window.billing.addPaymentMethod({ psp_id: window.fixture.psp, token }),
    disposable.token
  )
  const unsupported = await page.evaluate(async (id) => {
    try {
      await window.billing.removePaymentMethod(id)
      return null
    } catch (error) {
      return {
        status: (error as { status: number }).status,
        code: (error as { code: string }).code,
      }
    }
  }, extra.id)
  expect(unsupported).toEqual({
    status: 400,
    code: "payment_method_delete_unsupported",
  })
  const kept = await page.evaluate(() => window.billing.listPaymentMethods())
  expect(kept.data.map((item) => item.id)).toContain(extra.id)
  expect(kept.data.map((item) => item.id)).toContain(saved.id)
})

test("OR-UI-03: unknown checkout and invoice lookups retain typed errors and portal failure reporting never throws", async ({
  page,
}) => {
  const errors = await page.evaluate(async () => {
    const out: { method: string; status: number; code: string }[] = []
    for (const [method, call] of [
      [
        "getCheckoutSession",
        () =>
          window.billing.getCheckoutSession(
            "cs_00000000000040008000000000000001"
          ),
      ],
      [
        "getInvoice",
        () =>
          window.billing.getInvoice(
            "in_00000000000040008000000000000001"
          ),
      ],
    ] as const) {
      try {
        await call()
        throw new Error(`${method} unexpectedly succeeded`)
      } catch (error) {
        out.push({
          method,
          status: (error as { status: number }).status,
          code: (error as { code: string }).code,
        })
      }
    }
    await window.billing.reportPortalFailure({
      payable_id: "not_a_payable",
      surface: "embedded",
      driver: "iframe",
      reason: "iframe_load_timeout",
    })
    return out
  })
  expect(errors).toEqual([
    { method: "getCheckoutSession", status: 404, code: "resource_not_found" },
    { method: "getInvoice", status: 404, code: "resource_not_found" },
  ])
  expect((await page.evaluate(() => window.billing.getAccount())).id).toBe(
    await page.evaluate(() => window.fixture.alice)
  )
})

test("OR-UI-07: double clicks and a lost response reuse the NMI card removal", async ({
  page,
}) => {
  const saved = await page.evaluate(async () => {
    const f = window.fixture
    if (!f.nmiToken || !f.nmiPSP || !f.nmiCardToken)
      throw new Error("the actual NMI wire fixture is required")
    const client = window.makeBilling(f.nmiToken, "", "/__nmi/v1")
    const saved = await client.addPaymentMethod({
      psp_id: f.nmiPSP,
      token: f.nmiCardToken,
      billing_details: { address: { country: "US", postal_code: "10001" } },
    })
    window.showPaymentMethods(client)
    return saved
  })
  expect(saved.card).toMatchObject({ brand: "visa", last4: "5454" })
  const row = page.getByTestId("payment-method-row")
  await expect(row).toContainText("5454")
  let removalRequests = 0
  const responseStatuses: number[] = []
  await page.route(
    `**/__nmi/v1/me/payment-methods/${saved.id}`,
    async (route) => {
      if (route.request().method() !== "DELETE") return route.continue()
      const first = ++removalRequests === 1
      const response = await route.fetch()
      responseStatuses.push(response.status())
      if (first) return route.abort("failed")
      await route.fulfill({ response })
    }
  )
  await row.getByRole("button", { name: /Remove/ }).click()
  const dialog = page.getByRole("alertdialog")
  await dialog
    .getByRole("button", { name: "Remove card" })
    .evaluate((button: HTMLButtonElement) => {
      button.click()
      button.click()
    })
  await expect(dialog.getByRole("alert")).toContainText(
    "Card removal could not be confirmed"
  )
  expect(removalRequests).toBe(1)
  expect(responseStatuses).toEqual([200])
  await expect(row).toBeVisible()
  await dialog.getByRole("button", { name: "Retry removal" }).click()
  await expect(dialog).toHaveCount(0)
  await expect(row).toHaveCount(0)
  await expect(page.getByText("Card removed.")).toBeVisible()
  expect(removalRequests).toBe(2)
  expect(responseStatuses).toEqual([200, 200])
})

test("OR-UI-08: the account's cancel dialog asks no reason and still cancels", async ({
  page,
}) => {
  await page.evaluate(() => window.showSubscriptions(window.billing))
  await page.getByRole("button", { name: /^Cancel / }).click()
  const dialog = page.getByRole("alertdialog")
  await expect(dialog).toBeVisible()
  await expect(dialog.getByRole("textbox")).toHaveCount(0)
  await dialog.getByRole("button", { name: "Cancel subscription" }).click()
  await expect(dialog).toHaveCount(0)
  // The host hears the cancel and may ask why itself.
  const changes = await page.evaluate(() => window.changes)
  expect(changes).toHaveLength(1)
  expect(changes[0]).toMatchObject({ type: "subscription.canceled" })
  const canceled = await page.evaluate(
    (id) => window.billing.getSubscription(id),
    (changes[0] as { subscriptionId: string }).subscriptionId
  )
  expect(canceled.status).toBe("active")
  expect(canceled.cancel_at_period_end).toBe(true)
})

test("OR-UI-09: an OpenRails notice renders from its kind, keyed fields and link", async ({
  page,
}) => {
  // As OpenRails publishes a renewal's failure to an inbox: kind
  // openrails.<event type>, data its message.
  await page.evaluate(() =>
    window.showNotification(
      {
        kind: "openrails.payment_method_failed",
        data: {
          title: "Your payment to Alpha didn't go through",
          body: "We couldn't take your payment.",
          fields: [
            { key: "retry_status", value: "payment_method_required", type: "data" },
            { key: "recovery_action", value: "update_payment_method", type: "data" },
          ],
          link: { label: "Update your payment method", url: "https://alpha.example/billing" },
          locale: "en",
          brand: "alpha",
        },
      },
      { update_payment_method: "https://alpha.example/cards" }
    )
  )
  const failed = page.locator('[data-orck="billing-notification"]').nth(0)
  await expect(failed.getByText("Payment failed")).toBeVisible()
  await expect(
    failed.getByText("A new payment method was required before another payment attempt.")
  ).toBeVisible()
  await expect(failed.getByRole("link", { name: "Update payment method" })).toHaveAttribute(
    "href",
    "https://alpha.example/cards"
  )
  // A notice billing has no words of its own for shows its own, and links its
  // own action when the host gives none.
  await page.evaluate(() =>
    window.showNotification(
      {
        kind: "openrails.subscription_canceled",
        data: {
          title: "You canceled your subscription to Alpha",
          body: "This confirms that you canceled your subscription.",
          fields: [{ key: "recovery_action", value: "resubscribe", type: "data" }],
          link: { label: "Resume your subscription", url: "https://alpha.example/billing" },
        },
      },
      {}
    )
  )
  const canceled = page.locator('[data-orck="billing-notification"]').nth(1)
  await expect(canceled.getByText("You canceled your subscription to Alpha")).toBeVisible()
  await expect(canceled.getByRole("link", { name: "Resume your subscription" })).toHaveAttribute(
    "href",
    "https://alpha.example/billing"
  )
  // A bare kind is not OpenRails' notice, nor is an incident its operators
  // are told of.
  await page.evaluate(() =>
    window.showNotification({ kind: "payment_method_failed", data: {} }, {})
  )
  await page.evaluate(() =>
    window.showNotification(
      { kind: "openrails.incident", data: { title: "Customer notices wait for their destination", body: "", fields: [] } },
      {}
    )
  )
  await expect(page.locator('[data-orck="billing-notification"]')).toHaveCount(2)
})
