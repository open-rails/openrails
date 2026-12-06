import { test, expect, type Page, type Response } from "@playwright/test"

// Each pay's Idempotency-Key, each read back of one, and the invoice's reads
// (GET and confirm) with how many were in flight at once.
function watch(page: Page) {
  const seen = { pays: [] as string[], attempts: [] as string[], confirms: 0, reads: 0, inflight: 0, most: 0 }
  const read = (method: string, path: string) =>
    (method === "POST" && path.endsWith("/confirm")) ||
    (method === "GET" && /\/v1\/me\/invoices\/[^/]+$/.test(path))
  page.on("request", (request) => {
    const url = new URL(request.url())
    const path = url.pathname
    const key = request.headers()["idempotency-key"] ?? ""
    if (request.method() === "POST" && path.endsWith("/pay")) seen.pays.push(key)
    if (request.method() === "POST" && path.endsWith("/confirm")) seen.confirms++
    if (request.method() === "GET" && path.endsWith("/payment-intent"))
      seen.attempts.push(url.searchParams.get("idempotency_key") ?? "")
    if (request.method() === "GET" && /\/v1\/me\/invoices\/[^/]+$/.test(path)) seen.reads++
    if (read(request.method(), path)) seen.most = Math.max(seen.most, ++seen.inflight)
  })
  const done = (request: { method(): string; url(): string }) => {
    if (read(request.method(), new URL(request.url()).pathname)) seen.inflight--
  }
  page.on("requestfinished", done)
  page.on("requestfailed", done)
  return seen
}

type Seen = ReturnType<typeof watch>

// awaiting pays the invoice with a Solana wallet and stops the page's clock
// once it waits for the wallet: from then on only advance moves it.
async function awaiting(page: Page) {
  await page.clock.install()
  const seen = watch(page)
  await page.goto("/")
  await expect(page.locator("body")).toHaveAttribute("data-ready", "true")
  await page.getByRole("button", { name: "Pay with USDC on Solana" }).click()
  await expect(page.getByText("Waiting for your wallet's payment")).toBeVisible()
  await expect.poll(() => seen.inflight).toBe(0)
  await page.clock.pauseAt(await page.evaluate(() => Date.now() + 100))
  return seen
}

// advance moves the page's clock a second at a time, letting each read
// answer before the next second.
async function advance(page: Page, seen: Seen, seconds: number) {
  for (let i = 0; i < seconds; i++) {
    await page.clock.runFor(1_000)
    await expect.poll(() => seen.inflight).toBe(0)
    await page.waitForTimeout(20)
  }
}

async function visibility(page: Page, state: "hidden" | "visible") {
  await page.evaluate((state) => {
    Object.defineProperty(document, "visibilityState", { configurable: true, get: () => state })
    Object.defineProperty(document, "hidden", { configurable: true, get: () => state === "hidden" })
    document.dispatchEvent(new Event("visibilitychange"))
  }, state)
}

const invoiceReads = (seen: Seen) => seen.reads + seen.confirms

test("OR-ORDERPAY-01: a lost pay answer is read back under its key, and a retry keeps the key", async ({
  page,
}) => {
  const seen = watch(page)
  let pays = 0
  await page.route("**/v1/me/invoices/*/pay", async (route) => {
    pays++
    // The first never reaches OpenRails.
    if (pays === 1) return route.abort("failed")
    // The second reaches it, and its answer is lost.
    if (pays === 2) {
      await route.fetch()
      return route.abort("failed")
    }
    return route.continue()
  })
  await page.goto("/")
  await expect(page.locator("body")).toHaveAttribute("data-ready", "true")
  const pay = page.getByRole("button", { name: "Pay with USDC on Solana" })
  await pay.click()
  await expect(page.getByRole("alert")).toBeVisible()
  await expect.poll(() => seen.attempts.length).toBe(1)
  expect(seen.attempts).toEqual([seen.pays[0]])
  await pay.click()
  await expect(page.getByText("Waiting for your wallet's payment")).toBeVisible()
  expect(seen.pays).toHaveLength(2)
  expect(seen.pays[1]).toBe(seen.pays[0])
  expect(seen.attempts).toEqual([seen.pays[0], seen.pays[0]])
})

test("OR-ORDERPAY-02: an invoice awaiting its wallet is read, and confirmed twice a minute at most", async ({
  page,
}) => {
  const seen = await awaiting(page)
  const confirms = seen.confirms
  const reads = invoiceReads(seen)
  await advance(page, seen, 60)
  expect(invoiceReads(seen) - reads).toBeGreaterThanOrEqual(15)
  expect(seen.confirms - confirms).toBeLessThanOrEqual(2)
  await expect(page.getByText("Waiting for your wallet's payment")).toBeVisible()
})

test("OR-ORDERPAY-03: an invoice awaiting its wallet is read one request at a time, not while hidden, once on return, and not past its wait", async ({
  page,
}) => {
  test.setTimeout(120_000)
  const seen = await awaiting(page)
  // A slow chain answer: still one read at a time.
  await page.route("**/v1/me/invoices/*", async (route) => {
    await new Promise((resolve) => setTimeout(resolve, 200))
    await route.continue()
  })
  await page.clock.runFor(30_000)
  await advance(page, seen, 30)
  expect(seen.most, "reads in flight at once").toBe(1)

  // A hidden page reads nothing; shown again, it reads once at once.
  await visibility(page, "hidden")
  const hidden = invoiceReads(seen)
  await advance(page, seen, 60)
  expect(invoiceReads(seen), "reads while hidden").toBe(hidden)
  await visibility(page, "visible")
  await expect.poll(() => invoiceReads(seen)).toBe(hidden + 1)
  await expect.poll(() => seen.inflight).toBe(0)
  await page.waitForTimeout(500)
  expect(invoiceReads(seen), "reads on return").toBe(hidden + 1)

  // Twenty minutes after it began waiting (the quote's fifteen and a
  // transfer sent before their end), the page stops reading.
  await page.clock.runFor(20 * 60_000)
  await expect.poll(() => seen.inflight).toBe(0)
  await page.waitForTimeout(500)
  const expired = invoiceReads(seen)
  await advance(page, seen, 30)
  expect(invoiceReads(seen), "reads past the expiry").toBe(expired)
})

test("OR-ORDERPAY-04: an invoice the page already read shows its payment without reading it again", async ({
  page,
}) => {
  const seen = watch(page)
  await page.goto("/")
  await expect(page.locator("body")).toHaveAttribute("data-ready", "true")
  await expect(page.getByRole("button", { name: "Pay with USDC on Solana" })).toBeVisible()
  await page.waitForLoadState("networkidle")
  expect(seen.reads, "reads of the invoice it was given").toBe(0)
})

test("OR-ORDERPAY-05: the buy button shows its new checkout without reading it or the merchant config again", async ({
  page,
}) => {
  let configs = 0
  let creates = 0
  let reads = 0
  page.on("request", (request) => {
    const path = new URL(request.url()).pathname
    if (request.method() === "GET" && path === "/v1/me/config") configs++
    if (request.method() === "POST" && path === "/v1/me/checkout-sessions") creates++
    if (request.method() === "GET" && /^\/v1\/me\/(checkout-sessions|invoices)\/[^/]+$/.test(path)) reads++
  })
  await page.goto("/")
  await expect(page.locator("body")).toHaveAttribute("data-ready", "true")
  await page.getByRole("button", { name: "Buy", exact: true }).click()
  await expect(page.getByRole("dialog").getByText("Total", { exact: true })).toBeVisible()
  await page.waitForLoadState("networkidle")
  expect(creates, "checkout create requests").toBe(1)
  expect(reads, "reads of the new checkout or an invoice").toBe(0)
  expect(configs, "merchant config reads").toBe(1)
})

test("OR-ORDERPAY-06: a second click on the buy button reopens the customer's open checkout", async ({
  page,
}) => {
  const created = (response: Response) =>
    response.request().method() === "POST" &&
    new URL(response.url()).pathname === "/v1/me/checkout-sessions"
  await page.goto("/")
  await expect(page.locator("body")).toHaveAttribute("data-ready", "true")
  const buy = page.getByRole("button", { name: "Buy", exact: true })
  const dialog = page.getByRole("dialog")
  const [first] = await Promise.all([page.waitForResponse(created), buy.click()])
  await expect(dialog.getByText("Total", { exact: true })).toBeVisible()
  await page.keyboard.press("Escape")
  await expect(dialog).toBeHidden()
  const [second] = await Promise.all([page.waitForResponse(created), buy.click()])
  await expect(dialog.getByText("Total", { exact: true })).toBeVisible()
  expect(first.request().headers()["idempotency-key"], "the first create sends no key").toBeUndefined()
  expect(second.request().headers()["idempotency-key"], "the second create sends no key").toBeUndefined()
  expect(first.status()).toBe(201)
  expect(second.status(), "the open checkout answers again").toBe(200)
  expect((await second.json()).id).toBe((await first.json()).id)
})

test("OR-ORDERPAY-07: keeping the default card is offered, unticked, for another card and sent when ticked", async ({
  page,
}) => {
  // Card entry stays on this page: nothing reaches another host.
  await page.route("**/*", async (route) => {
    const host = new URL(route.request().url()).hostname
    if (host === "127.0.0.1" || host === "localhost") await route.continue()
    else await route.abort()
  })
  const fixture = (await (await page.request.get("/__fixture/config")).json()) as {
    keep: { defaultLast4: string; otherLast4: string; other: string }
  }
  await page.goto("/")
  await expect(page.locator("body")).toHaveAttribute("data-ready", "true")
  const keep = page.getByRole("checkbox", { name: /as my default card/ })
  const card = (last4: string) => page.getByRole("radio", { name: new RegExp(`ending ${last4}`) })

  // A new card would replace the default; the default itself would not.
  await expect(card(fixture.keep.otherLast4)).toBeVisible()
  await expect(keep).toBeVisible()
  await card(fixture.keep.defaultLast4).click()
  await expect(keep).toBeHidden()
  await card(fixture.keep.otherLast4).click()
  await expect(keep).toBeVisible()
  await expect(keep).not.toBeChecked()
  await expect(keep).toHaveAccessibleName(new RegExp(fixture.keep.defaultLast4))

  await keep.check()
  const [pay] = await Promise.all([
    page.waitForRequest(
      (request) => request.method() === "POST" && /\/v1\/me\/invoices\/[^/]+\/pay$/.test(new URL(request.url()).pathname)
    ),
    page.getByRole("button", { name: "Pay", exact: true }).click(),
  ])
  expect(pay.postDataJSON()).toMatchObject({
    payment: { payment_method_id: fixture.keep.other },
    keep_default: true,
  })
  await expect(page.getByText("Payment complete")).toBeVisible()
})
