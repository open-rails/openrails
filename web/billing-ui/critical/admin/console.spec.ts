import { test, expect, type Page } from "@playwright/test"

// Each case drives the built console against the real router; the Go test
// that serves it asserts what landed. A case reads its fixture from
// /__fixture/config and asks the fixture for provider-side steps.

async function fixture<T>(page: Page): Promise<T> {
  return (await (await page.request.get("/__fixture/config")).json()) as T
}

async function act(page: Page, action: string) {
  const res = await page.request.post(`/__fixture/${action}`)
  expect(res.ok(), await res.text()).toBe(true)
}

// open loads a console page as one of the fixture's staff members.
async function open(page: Page, path: string, as = "staff") {
  await page.addInitScript(
    (who) => localStorage.setItem("critical-as", who),
    as
  )
  await page.goto(`/console${path}`)
}

async function confirmTyped(page: Page, word: string, action: string) {
  const dialog = page.getByRole("dialog")
  await dialog.getByRole("textbox").fill(word)
  await dialog.getByRole("button", { name: action, exact: true }).click()
  await expect(page.getByText("Apply queued").last()).toBeVisible()
}

const cell = (page: Page, kind: string, state: string) =>
  page.locator(`tr[data-kind="${kind}"] [data-state="${state}"]`)

// cellCount reads a matrix cell's count; the compact import matrix omits
// columns whose counts are zero across every visible kind.
async function cellCount(page: Page, kind: string, state: string) {
  const loc = cell(page, kind, state)
  if ((await loc.count()) === 0) return 0
  return Number(((await loc.textContent()) ?? "0").replaceAll(",", ""))
}

// applied counts a kind's records an apply landed: each awaits a read of its
// provider, which the running fleet makes, or one has settled it.
async function applied(page: Page, kind: string) {
  let n = 0
  for (const state of ["awaiting_read", "read"])
    n += await cellCount(page, kind, state)
  return n
}

test("console-previews-a-book-and-applies-the-reviewed-file", async ({
  page,
}) => {
  const fx = await fixture<{ book: unknown }>(page)
  await open(page, "/data/provider-imports")
  await page.getByRole("button", { name: "Import your data" }).click()
  const dialog = page.getByRole("dialog")
  await dialog.getByLabel("Billing book").setInputFiles({
    name: "book.json",
    mimeType: "application/json",
    buffer: Buffer.from(JSON.stringify(fx.book)),
  })
  await dialog.getByRole("button", { name: "Preview import" }).click()
  const count = (label: string) =>
    dialog.getByText(label, { exact: true }).locator("..").locator("dd")
  await expect(count("Would create")).toHaveText("1")
  await expect(count("Blocked")).toHaveText("1")
  await dialog.getByText("Review blocked items").click()
  await expect(dialog.getByText("needs-price", { exact: true })).toBeVisible()
  await expect(dialog.getByText(/price not found/)).toBeVisible()
  await act(page, "assert-preview-rolled-back")

  await dialog.getByRole("button", { name: "Apply import" }).click()
  await expect(count("Created")).toHaveText("1")
  await expect(count("Blocked")).toHaveText("1")
})

test("console-pull-link-map-apply-lands-once", async ({ page }) => {
  const fx = await fixture<{ carol: string; vault: string; gold: string }>(page)
  await open(page, "/data/provider-imports")
  await expect(page.getByText("No PSP has been pulled yet.")).toBeVisible()
  // Each readable account shows its catch-up and daily read.
  await expect(page.locator('[data-psp="nmi"]')).toContainText("Catch-up")
  // Reconcile now of the whole account is a new import.
  await page
    .getByRole("button", { name: "Reconcile now", exact: true })
    .first()
    .click()
  await page
    .getByRole("dialog")
    .getByRole("button", { name: "Reconcile now", exact: true })
    .click()
  await expect(page.getByText("Pull started")).toBeVisible()
  await expect(page.getByRole("heading", { level: 1 })).toContainText(
    "Import of nmi"
  )
  const detail = page.url()
  await open(page, "/data/provider-imports")
  const row = page.locator("tr[data-import]")
  await expect(row).toHaveCount(1)
  await expect(row).toContainText("Pulling")
  await expect(row).toContainText("Reading roster")
  await act(page, "start")
  // The list polls while the pull runs.
  await expect(row).toContainText("Pulled: ready to apply")
  await expect(row).toContainText("unmatched")
  await row.getByRole("link").click()
  await expect(page).toHaveURL(detail)
  await expect(cell(page, "subscription", "linked")).toHaveText("2")
  await expect(cell(page, "subscription", "unmatched")).toHaveText("1")
  await expect(page.locator('tr[data-ref="gold"]')).not.toContainText(
    "Unmapped"
  )
  await expect(page.locator('tr[data-ref="silver"]')).toContainText("Unmapped")

  await page.getByRole("link", { name: "Review records" }).click()
  const record = page.locator(`tr[data-ref="${fx.vault}"]`)
  await expect(record).toContainText("carol@legacy.invalid")
  await record.getByRole("button", { name: "Link to customer" }).click()
  const link = page.getByRole("dialog")
  await link.getByLabel("Customer id").fill(fx.carol)
  await link.getByRole("button", { name: "Link", exact: true }).click()
  await expect(page.getByText("Link saved: re-linking")).toBeVisible()
  await expect(page.getByText("No records in this state.")).toBeVisible()
  await page.getByRole("button", { name: "linked", exact: true }).click()
  await expect(page.locator(`tr[data-ref="${fx.vault}"]`)).toContainText(
    "via manual"
  )

  // The unmapped plan is mapped from its product's node in the catalog.
  await open(page, "/catalog")
  const silver = page.locator('li[data-node="product"][data-key="silver"]')
  await silver.getByRole("button", { name: "Map provider price" }).click()
  const map = page.getByRole("dialog")
  const plans = map.getByLabel("Provider price")
  await expect(plans.locator('option[value="silver"]')).toContainText(
    "10.00 USD / 30 d"
  )
  await expect(plans.locator('option[value="gold"]')).toHaveCount(0)
  await plans.selectOption("silver")
  await expect(map.getByTestId("map-terms")).toHaveText("10.00 USD / 30 d")
  await expect(map.getByTestId("map-entitlements")).toContainText(
    "member:silver"
  )
  await expect(map.getByLabel("Price key")).toHaveValue("nmi-silver")
  await expect(
    map.getByLabel("Offer as a tier-change target")
  ).not.toBeChecked()
  await map.getByRole("button", { name: "Map", exact: true }).click()
  await expect(page.getByText("Price mapped")).toBeVisible()
  // Not offered, it sits with Silver's archived prices.
  const folded = silver.locator('li[data-node="archived"]')
  await folded.getByRole("button", { name: "Archived (1)" }).click()
  await expect(
    folded.locator('li[data-node="price"][data-key="nmi-silver"]')
  ).toContainText("nmi")

  await page.goto(detail)
  await expect(page.locator('tr[data-ref="silver"]')).not.toContainText(
    "Unmapped"
  )
  await page.getByRole("button", { name: "Apply", exact: true }).click()
  await confirmTyped(page, "nmi", "Apply")
  await expect.poll(() => applied(page, "subscription")).toBe(3)
  await expect(page.locator('tr[data-kind="subscription"]')).toBeVisible()
  await expect
    .poll(() => cellCount(page, "subscription", "unmatched"))
    .toBe(0)
  await page.getByRole("button", { name: "Apply again" }).click()
  await confirmTyped(page, "nmi", "Apply again")
  await expect.poll(() => applied(page, "subscription")).toBe(3)

  // Verify reads the provider price's terms at NMI again.
  await open(page, `/catalog/prices/${encodeURIComponent(fx.gold)}`)
  await page.getByRole("button", { name: "Verify", exact: true }).click()
  await expect(page.getByText("in_sync", { exact: true })).toBeVisible()
})

test("console-orphaned-signup-lands-after-mapping", async ({ page }) => {
  const fx = await fixture<{ subscription: string; incident: string }>(page)
  await open(page, `/ops/incidents/${fx.incident}`)
  await expect(page.getByRole("heading", { level: 1 })).toHaveText(
    "Provider facts OpenRails cannot place"
  )
  // Kept provider facts are neither resolved nor dismissed whole: the
  // subscriptions waiting on its price are dismissed one at a time.
  const controls = page.getByTestId("incident-controls")
  for (const name of ["Resolve", "Dismiss"])
    await expect(controls.getByRole("button", { name })).toHaveCount(0)
  const item = page
    .getByTestId("incident-items")
    .locator(`[data-item="subscription:${fx.subscription}"]`)
  await expect(item).toBeVisible()
  await expect(item.getByRole("button", { name: "Dismiss" })).toBeVisible()
  // Its link opens the price's Map dialog on the catalog; mapping lands them.
  await controls.getByRole("link", { name: "Map in catalog" }).click()
  const map = page.getByRole("dialog")
  await expect(map).toContainText("price_gold")
  await expect(map.getByTestId("map-terms")).toHaveText(/^15\.00 usd \/ 1 mo$/i)
  await map.getByLabel("Product").selectOption({ label: "gold (gold)" })
  await map.getByRole("button", { name: "Map", exact: true }).click()
  await expect(page.getByText("Price mapped")).toBeVisible()
  // Mapping places what waited on the price; run its converge now.
  await act(page, "settle")
  // Stripe bills it and keeps the card: staff are offered no card change.
  await open(page, "/subscriptions", "owner")
  await page.locator('tbody tr[role="link"]').first().click()
  await expect(page.getByRole("heading", { level: 1 })).toContainText("Active")
  await expect(
    page.getByRole("button", { name: "Change subscription" })
  ).toBeVisible()
  await expect(
    page.getByRole("button", { name: "Change payment method" })
  ).toHaveCount(0)
})

test("console-cancel-says-what-ends-and-a-cleared-hold-confirms", async ({
  page,
}) => {
  const fx = await fixture<{
    subscription: string
    customer: string
    who: string
    missing: Record<"customer" | "subscription" | "payment", string>
  }>(page)
  // The health overview at 1440 in a host's 1230px column: its sections
  // follow what the merchant sells, and a PSP reads as its key in the cash
  // donut and the attempts table.
  await page.setViewportSize({ width: 1440, height: 900 })
  // Viewing the overview saves nothing: a board nobody changed keeps
  // following the defaults.
  const saves: string[] = []
  page.on("request", (request) => {
    if (request.method() === "PUT" && request.url().includes("/v1/dashboard"))
      saves.push(request.url())
  })
  await open(page, "/")
  await page.addStyleTag({
    content: "#app { max-width: 1230px; margin: auto }",
  })
  for (const section of [
    "Members and revenue",
    "Retention",
    "Payment health",
    "Forecast",
  ])
    await expect(
      page.getByRole("heading", { name: section, exact: true })
    ).toBeVisible()
  // One recurring plan: no customer can move between plans.
  await expect(
    page.getByRole("heading", { name: "Plans", exact: true })
  ).toHaveCount(0)
  await expect(page.locator('[data-widget="cohort-retention"]')).toBeVisible()
  // Forward-looking projections live in their own Forecast section with an
  // independent forward horizon selector: the renewals expected over the
  // chosen horizon alone on its tile, and in its info how it is reached (what
  // is due, less what is scheduled, less what is expected) and the rates it
  // assumes, or what it needs when unknown.
  const forecastSection = page.locator('[data-dashboard-section="forecast"]')
  await expect(
    forecastSection.getByRole("combobox", { name: "Forecast horizon" })
  ).toHaveText("Next 30 days")
  const forecast = forecastSection.locator(
    '[data-widget="kpi-expected-renewals"]'
  )
  await expect(forecast.locator("[data-headline]")).toBeVisible()
  const newSalesForecast = forecastSection.locator(
    '[data-widget="kpi-expected-new-sales"]'
  )
  await expect(newSalesForecast.locator("[data-headline]")).toBeVisible()
  await expect(forecast.locator("[data-figure]")).toHaveCount(0)
  await expect(forecast).not.toContainText("→")
  await expect(forecast).not.toContainText("next 30 days")
  await forecast.locator("[data-tile-info]").hover()
  const info = page.locator("[data-tile-info-content]")
  await expect(info).toContainText("Next 30 days")
  await expect(info.locator("[data-figure] dt")).toContainText([
    "Due",
    "Scheduled cancels and downgrades",
    "Expected cancels and failed payments",
    "Expected",
    "Cancel rate",
    /Renewals paid|Failed payments/,
    "Collected over the range",
  ])
  await page.mouse.move(0, 0)
  await expect(info).toHaveCount(0)
  // Titles name no window: the page's range is every tile's.
  await expect(
    page.locator('[data-widget^="kpi-members:"] span.uppercase[title]')
  ).toHaveText("Members")
  for (const [tile, title] of [
    ["kpi-new-customers", "New sales"],
    ["kpi-voluntary-churn", "Voluntary churn"],
    ["kpi-involuntary-churn", "Involuntary churn"],
  ])
    await expect(
      page.locator(`[data-widget="${tile}"] span.uppercase[title]`)
    ).toHaveText(title)
  // A change reads as one line, signed, from what: a count's percentage,
  // money's amount, never both; the page's comparison says when, and the
  // line's title names it (a level a range ago, a flow the window before).
  const mrrChange = page.locator('[data-widget="kpi-mrr"] [data-change]')
  await expect(mrrChange).toContainText(
    /^([+−]\$[\d,.]+|No change) from \$[\d,.]+$/
  )
  await expect(mrrChange).toHaveAttribute("title", /30 days ago$/)
  await expect(mrrChange).not.toContainText("vs ")
  const joined = page.locator('[data-widget="kpi-new-customers"] [data-change]')
  await expect(joined).toContainText(/^([+−][\d,.]+%?|No change) from [\d,]+$/)
  await expect(joined).toHaveAttribute("title", /in the previous 30 days$/)
  await expect(joined).not.toContainText(" · ")
  // The sparkline is a shape: nothing follows the pointer over it.
  const newTile = page.locator('[data-widget="kpi-new-customers"]')
  const line = (await newTile.locator("[data-sparkline]").boundingBox())!
  await page.mouse.move(line.x + line.width / 2, line.y + line.height / 2)
  await expect(newTile.locator(".recharts-active-dot")).toHaveCount(0)
  // A tile opens large by click or keyboard: each day with axes and a
  // tooltip of its date and value, the figure and its change above.
  await newTile.locator("[data-expand]").focus()
  await page.keyboard.press("Enter")
  const expanded = page.locator('[data-expanded-widget="kpi-new-customers"]')
  await expect(expanded).toBeVisible()
  await expect(expanded.getByRole("heading")).toHaveText("New sales")
  await expect(expanded.locator("[data-change]")).toHaveAttribute(
    "title",
    /in the previous 30 days$/
  )
  const chart = expanded.locator("[data-expanded-chart]")
  await expect(
    chart.locator(".recharts-xAxis .recharts-cartesian-axis-tick")
  ).not.toHaveCount(0)
  await expect(
    chart.locator(".recharts-yAxis .recharts-cartesian-axis-tick")
  ).not.toHaveCount(0)
  const box = (await chart.locator(".recharts-surface").boundingBox())!
  await page.mouse.move(box.x + box.width - 24, box.y + box.height / 2)
  await expect(chart.locator(".recharts-tooltip-wrapper")).toContainText(
    /\w{3} \d{1,2}/
  )
  await page.keyboard.press("Escape")
  await expect(expanded).toHaveCount(0)
  await page.locator('[data-widget="kpi-mrr"] [data-expand]').click()
  // A level draws a line (flat when it held: no box to be visible in).
  await expect(
    page.locator(
      '[data-expanded-widget="kpi-mrr"] [data-expanded-chart] .recharts-line'
    )
  ).toHaveCount(1)
  await page.keyboard.press("Escape")
  // A churn tile reads its rate and draws what it is made of each day: the
  // cancel decisions, the ends for a failed payment.
  // At-risk MRR opens on its reasons.
  for (const [tile, label] of [
    ["kpi-voluntary-churn", "Cancellations each day"],
    ["kpi-involuntary-churn", "Ended for failed payment each day"],
    ["kpi-at-risk", "At-risk MRR by reason"],
  ]) {
    await page.locator(`[data-widget="${tile}"] [data-expand]`).click()
    const opened = page.locator(`[data-expanded-widget="${tile}"]`)
    await expect(opened.locator("[data-expanded-label]")).toContainText(label)
    await page.keyboard.press("Escape")
    await expect(opened).toHaveCount(0)
  }
  // Every tile carries its info, reachable by keyboard and by a tap.
  const mrr = page.locator('[data-widget="kpi-mrr"]')
  await mrr.locator("[data-tile-info]").focus()
  await page.keyboard.press("Enter")
  await expect(page.locator("[data-tile-info-content]")).toContainText(
    "Monthly recurring revenue"
  )
  await page.keyboard.press("Escape")
  const membersTile = page.locator('[data-widget^="kpi-members:"]')
  await expect(membersTile).toBeVisible()
  await expect(membersTile.locator("[data-tile-info]")).toBeVisible()
  for (const tile of [
    "kpi-mrr",
    "kpi-new-customers",
    "kpi-voluntary-churn",
    "kpi-involuntary-churn",
    "kpi-nrr",
    "kpi-at-risk",
  ]) {
    const card = page.locator(`[data-widget="${tile}"]`)
    await expect(card).toBeVisible()
    await expect(card.locator("[data-tile-info]")).toBeVisible()
  }
  for (const dropped of [
    "kpi-recognized-revenue",
    "kpi-renewals-due",
    "kpi-scheduled-loss",
    "kpi-scheduled-revenue",
  ]) {
    await expect(page.locator(`[data-widget="${dropped}"]`)).toHaveCount(0)
  }
  // Members now is the total; no tile repeats it.
  await expect(page.locator('[data-widget="members-by-state"]')).toHaveCount(0)
  for (const chart of [
    "members-by-day",
    "mrr-movements",
    "renewals-due",
    "scheduled-mrr",
  ])
    await expect(page.locator(`[data-widget="${chart}"]`)).toBeVisible()
  await expect(page.locator('[data-widget="kpi-subscribers"]')).toHaveCount(0)
  // Payment health on Overview keeps only the headline KPIs (authorization rate
  // and VAMP ratio); its forensic charts and tables live on /payments/health.
  for (const gone of [
    "mrr",
    "revenue-vs-cash",
    "cash-by-psp",
    "at-risk-by-reason",
    "rebill-rate",
    "kpi-refund-rate",
    "rebills-by-outcome",
    "dunning-recovery",
    "failed-first-payments",
    "authorization-by-psp",
    "dispute-programs",
  ])
    await expect(page.locator(`[data-widget="${gone}"]`)).toHaveCount(0)
  for (const tile of ["kpi-authorization-rate", "kpi-chargeback-ratio"])
    await expect(page.locator(`[data-widget="${tile}"]`)).toBeVisible()
  await expect(page.getByTestId("payment-health-alert")).toHaveCount(0)
  // Single-PSP merchant: toolbar PSP filter stays hidden.
  await expect(page.locator("[data-psp-picker]")).toHaveCount(0)
  // In a narrower or wider column every tile label still fits its two
  // lines: a tile too narrow for one reflows the grid instead of clamping.
  for (let width = 1000; width <= 1440; width += 40) {
    await page.evaluate((w) => {
      document.getElementById("app")!.style.maxWidth = `${w}px`
    }, width)
    await expect
      .poll(() =>
        page
          .locator("span.uppercase.line-clamp-2[title]")
          .evaluateAll((labels) =>
            labels.every((el) => el.scrollHeight <= el.clientHeight)
          )
      )
      .toBe(true)
  }

  await page.waitForTimeout(1_200)
  expect(saves).toEqual([])

  // Forensic payment health tables live on /payments/health, resolving PSP keys.
  await open(page, "/payments/health")
  const health = page
    .locator('[data-panel="authorization-by-psp"]')
    .getByRole("table")
  await expect(health.getByRole("columnheader").first()).toHaveText("PSP")
  await expect(health.getByRole("cell").first()).toHaveText("stripe")

  // Lists lead with who and what: the customer's contact and the plan, on
  // the customer's page what each subscription and payment bought.
  await open(page, "/subscriptions")
  await expect(page.locator("tr", { hasText: fx.who })).toContainText(
    "Membership"
  )
  await open(page, "/invoices")
  await expect(page.locator("tr", { hasText: fx.who })).toHaveCount(1)
  await open(page, `/customers/${fx.customer}`)
  for (const kind of ["subscriptions", "payments"])
    await expect(
      page.locator(`a[href*="/${kind}/"]`, { hasText: "Membership" })
    ).toHaveCount(1)

  // The breaker is tripped: reset it before the cancel, which it would refuse.
  await open(page, "/ops/incidents")
  // At 1440, in the 1230px column a host mounts it in, the incidents table
  // fits: a row's last column is on screen, not scrolled off.
  await page.setViewportSize({ width: 1440, height: 900 })
  await page.addStyleTag({
    content: "#app { max-width: 1230px; margin: auto }",
  })
  await expect(
    page
      .locator("tr", { hasText: "accounts/nmi/0000000" })
      .getByRole("cell")
      .last()
  ).toBeInViewport({ ratio: 1 })
  // The trip is an incident: on its page, resolving it, saying why, resets
  // the breaker.
  await page
    .getByRole("link", {
      name: "Destructive actions tripped their breaker",
      exact: true,
    })
    .click()
  const controls = page.getByTestId("incident-controls")
  await controls.getByRole("button", { name: "Resolve" }).click()
  const reset = page.getByRole("dialog")
  const resolved = reset.getByRole("button", {
    name: "Mark resolved",
    exact: true,
  })
  await expect(resolved).toBeDisabled()
  await reset.getByRole("textbox").fill("Reviewed the revokes")
  await resolved.click()
  await expect(page.getByText("Incident resolved")).toBeVisible()
  await expect(controls.getByRole("button", { name: "Resolve" })).toHaveCount(0)

  await open(page, `/subscriptions/${fx.subscription}`)
  await expect(
    page.getByRole("button", { name: "Change payment method" })
  ).toBeVisible()
  // No other plan qualifies: Change subscription says so instead of opening.
  const changePlan = page.getByRole("button", { name: "Change subscription" })
  await expect(changePlan).toHaveAttribute(
    "title",
    "No eligible recurring plans share this tier group and currency."
  )
  await expect(changePlan).toBeDisabled()
  await page.getByRole("button", { name: "Cancel membership" }).click()
  const cancel = page.getByRole("dialog")
  await expect(cancel).toContainText("keeps Membership until")
  await cancel.getByLabel("End access now instead (no refund is made)").check()
  await expect(cancel).toContainText("loses Membership now. No refund is made.")
  await expect(cancel).not.toContainText("keeps")
  await cancel.getByLabel(/to confirm/).fill("CANCEL")
  await cancel
    .getByRole("button", { name: "Cancel membership", exact: true })
    .click()
  await expect(page.getByText("Subscription canceled")).toBeVisible()
  // Ended, it takes neither a plan nor a card.
  await open(page, `/subscriptions/${fx.subscription}`)
  await expect(page.getByRole("heading", { level: 1 })).toContainText(
    "Ended · Merchant canceled"
  )
  for (const name of ["Change subscription", "Change payment method"])
    await expect(page.getByRole("button", { name })).toHaveCount(0)

  // A record that is not there is reported once, by its page: no toast too.
  for (const [path, title] of [
    [`/customers/${fx.missing.customer}`, "Customer not found"],
    [`/subscriptions/${fx.missing.subscription}`, "Subscription not found"],
    [`/payments/${fx.missing.payment}`, "Payment not found"],
  ]) {
    await open(page, path)
    await expect(page.getByRole("heading", { level: 1 })).toHaveText(title)
    // The query cache would have toasted in the same render; a toast
    // dismisses itself, so this counts once rather than waiting for none.
    await page.waitForTimeout(300)
    expect(await page.getByText(/^Couldn't load/).count()).toBe(0)
  }
})

test("console-failed-pull-and-read-only-access", async ({ page }) => {
  const fx = await fixture<{ nmiImport: string; stripeImport: string }>(page)
  await open(page, "/data/provider-imports", "reader")
  await expect(
    page.locator(`tr[data-import="${fx.stripeImport}"]`)
  ).toContainText("Failed")
  await expect(page.getByRole("button", { name: "Reconcile now" })).toHaveCount(
    0
  )

  await open(page, `/data/provider-imports/${fx.stripeImport}`, "reader")
  const failure = page.getByRole("alert")
  await expect(failure).toContainText("psp_credentials_rejected")
  await expect(
    failure.getByRole("link", { name: "Settings › Payment providers" })
  ).toHaveAttribute("href", "/console/settings/psps")
  await expect(page.locator("tr[data-kind] a")).toHaveCount(0)
  await expect(page.getByRole("button", { name: /Apply|Re-link/ })).toHaveCount(
    0
  )
  await open(
    page,
    `/data/provider-imports/${fx.stripeImport}/records`,
    "reader"
  )
  await expect(page.getByText("No records in this state.")).toBeVisible()

  await open(page, `/data/provider-imports/${fx.nmiImport}`, "reader")
  await expect(page.locator('tr[data-ref="gold"]')).toContainText("Unmapped")
  for (const name of ["Map to product", "Apply", "Re-link"])
    await expect(page.getByRole("button", { name, exact: true })).toHaveCount(0)
  await open(
    page,
    `/data/provider-imports/${fx.nmiImport}/records?status=linked`,
    "reader"
  )
  await expect(page.locator("tbody tr").first()).toContainText("via ")
  await expect(
    page.getByRole("button", { name: "Link to customer" })
  ).toHaveCount(0)

  // Configuration without catalog manage: Map is there, disabled, naming
  // the permission it needs.
  await open(page, `/data/provider-imports/${fx.nmiImport}`, "config")
  const map = page
    .locator('tr[data-ref="gold"]')
    .getByRole("button", { name: "Map to product" })
  await expect(map).toBeDisabled()
  await expect(map).toHaveAttribute("title", "Needs merchant:catalog:manage")
  await open(page, "/data/provider-imports", "config")
  await expect(
    page.getByRole("button", { name: "Reconcile now", exact: true }).first()
  ).toBeVisible()
})

// Connections: each payment account's link to its provider in the
// merchant's words; Signals is gone.
test("console-connections-say-what-holds-each-account", async ({ page }) => {
  await open(page, "/ops/connections")
  const row = page.locator('tr[data-connection="nmi"]')
  await expect(row).toContainText("NMI · Gateway ID critical-gateway")
  await expect(row.getByTestId("connection-state")).toHaveText(
    "Credentials missing: reads and payments are held"
  )
  await expect(row).toContainText("Security key not set")
  await expect(row.getByTestId("connection-webhooks")).toContainText(
    "None received yet"
  )
  await expect(row.getByTestId("connection-webhooks")).toContainText(
    "1 refused or out of step since"
  )
  await expect(row.getByTestId("connection-reads")).toBeVisible()
  await expect(
    page.getByRole("link", { name: "Signals", exact: true })
  ).toHaveCount(0)
  await open(page, "/ops/signals")
  await expect(
    page.getByText("This billing page does not exist.")
  ).toBeVisible()
})

test("console-dashboard-shows-merchant-units", async ({ page }) => {
  // Credit held in the merchant's own units reads at each unit's scale with
  // its name, never as an unregistered currency.
  for (const [currency, amount] of [
    ["CREDITS", "20.00 Credits"],
    ["GOLD", "400 Gold coins"],
  ]) {
    await open(page, `/?currency=${currency}`)
    await expect(
      page.locator('[data-widget="kpi-outstanding-credit"]')
    ).toContainText(amount)
    await expect(page.getByText("unregistered currency")).toHaveCount(0)
  }
})

test("console-plans-section-reads-net-expansion", async ({ page }) => {
  // Basic and Pro: Alice, paying as the 30 days began, upgraded in them.
  // The Plans section reads her upgrade as net expansion against nothing
  // the period before, its change one line with no period phrase, the time
  // she took to upgrade, each tile saying what it counts, and the move in
  // its matrix.
  await page.setViewportSize({ width: 1440, height: 900 })
  await open(page, "/")
  await expect(
    page.getByRole("heading", { name: "Plans", exact: true })
  ).toBeVisible()
  const net = page.locator('[data-widget="kpi-net-expansion"]')
  await expect(net.locator("span.uppercase[title]")).toHaveText(
    "Net expansion MRR"
  )
  await expect(net.locator("[data-change]")).toHaveText("+$15.00 from $0.00")
  await expect(net.locator("[data-change]")).toHaveAttribute(
    "title",
    /in the previous 30 days$/
  )
  // Nobody was new in the 30 days, so what new customers began with is unknown.
  await expect(page.locator('[data-widget="kpi-entry-arpa"]')).toContainText(
    "—"
  )
  for (const [tile, says] of [
    ["kpi-net-expansion", "Net MRR change among existing paying customers"],
    ["kpi-entry-arpa", "Its standard name: entry ARPA"],
  ]) {
    await page.locator(`[data-widget="${tile}"] [data-tile-info]`).hover()
    await expect(page.locator("[data-tile-info-content]")).toContainText(says)
    await page.mouse.move(0, 0)
    await expect(page.locator("[data-tile-info-content]")).toHaveCount(0)
  }
  await expect(page.locator('[data-widget="net-expansion"]')).toBeVisible()
  // The plan movement matrix: all of Basic's subscriptions as the range
  // began moved to Pro, the move in the cell's title.
  const cell = page.locator(
    '[data-widget="plan-moves"] [data-matrix-cell="basic:basic-plan pro:pro-plan"]'
  )
  await expect(cell).toContainText("100")
  await expect(cell).toHaveAttribute("title", /Plan moves: 1/)
})

test("console-overview-asks-for-a-payment-provider-until-one-is-armed", async ({
  page,
}) => {
  // Vault holds the merchant's configuration and none of its PSPs is armed:
  // the overview leads to the PSPs page.
  await open(page, "/")
  const setup = page.locator('[data-setup="psp"]')
  await expect(setup).toContainText(
    "Connect a payment provider to take payments"
  )
  await setup
    .getByRole("button", { name: "Connect a payment provider" })
    .click()
  await expect(page).toHaveURL(/\/console\/settings\/psps$/)
  await expect(page.getByText("No PSPs configured.")).toBeVisible()

  // A PSP is armed (as another staff member adds one): the step is gone.
  await act(page, "arm")
  const listed = page.waitForResponse(
    (r) => r.url().includes("/v1/psps") && r.ok()
  )
  await open(page, "/")
  await listed
  await expect(
    page.getByRole("heading", { name: "Dashboard", level: 1 })
  ).toBeVisible()
  // Settled on the armed list, the overview shows no step.
  await page.waitForLoadState("networkidle")
  await expect(setup).toHaveCount(0)
  // A PSP starts off for new payments: the next step says to turn one on.
  const newPayments = page.locator('[data-setup="new-payments"]')
  await expect(newPayments).toContainText(
    "Turn on a payment provider for new payments"
  )
  await open(page, "/settings/psps")
  // The row in the provider's words: its account, environment, which
  // credentials are set, and what its configuration lets it do.
  const row = page.locator('tr[data-psp="stripe"]')
  await expect(row.getByTestId("psp-account")).toHaveText(
    "Stripe · Account acct_e2e"
  )
  await expect(row).toContainText("Test")
  await expect(row).toContainText("Secret key: Set")
  await expect(row).not.toContainText("_previous")
  await expect(row.getByTestId("psp-status")).toHaveText("Healthy")
  await expect(row.getByTestId("psp-card-storage")).toHaveText(
    "Card vault: Self-vaulted (Stripe)"
  )
  const takes = row.getByRole("switch", { name: "stripe takes new payments" })
  await expect(takes).not.toBeChecked()
  await expect(row.getByTestId("psp-new-payments")).toContainText("Off")
  await page.getByRole("button", { name: "About Takes new payments" }).click()
  await expect(
    page.getByText(
      "Off: existing subscriptions still renew, refunds and webhooks still work; no new checkout uses it."
    )
  ).toBeVisible()
  await page.keyboard.press("Escape")
  await takes.click()
  await expect(takes).toBeChecked()
  await expect(row.getByTestId("psp-new-payments")).toContainText("On")
  await expect(page.locator("#provider-access")).toContainText(
    "Provider access"
  )
  // One Edit dialog: the account fixed, the public key editable, secrets
  // write-only.
  await row.getByRole("button", { name: "Edit", exact: true }).click()
  const edit = page.getByRole("dialog")
  await expect(edit.getByTestId("psp-identity")).toContainText("acct_e2e")
  await expect(edit).toContainText(
    "To use a different account, add a new PSP and archive this one."
  )
  await expect(edit.getByLabel("Publishable key")).toHaveValue(
    "pk_test_critical"
  )
  await expect(edit.getByLabel("Secret key")).toHaveAttribute(
    "placeholder",
    "Leave blank to keep"
  )
  await expect(edit.getByTestId("rotating-secret-current")).toContainText(
    "Active"
  )
  await expect(edit).toContainText("Saved values are never shown.")
  // A Stripe account always renders a real Card vault select with self-vaulting selected.
  await expect(edit.getByLabel("Card vault")).toHaveValue("")
  await expect(edit.getByLabel("Card vault")).toContainText(
    "Self-vaulted (Stripe)"
  )
  await expect(edit).toContainText(
    "Changing this moves no saved card; existing cards and subscriptions keep where they are."
  )
  await expect(
    page.getByRole("button", { name: "Rotate", exact: true })
  ).toHaveCount(0)
  await page.keyboard.press("Escape")
  await open(page, "/")
  await expect(
    page.getByRole("heading", { name: "Dashboard", level: 1 })
  ).toBeVisible()
  await page.waitForLoadState("networkidle")
  await expect(newPayments).toHaveCount(0)
})

test("console-dashboard-notes-what-is-out-of-date", async ({ page }) => {
  // nmi is known through 24 days ago, live through now. One note beside the
  // range names nmi; charts draw what it has not told as missing, figures
  // read as of its known-through, and no widget says "Incomplete".
  await open(page, "/")
  const note = page.locator("[data-freshness-note]")
  await expect(note).toHaveCount(1)
  await expect(note).toContainText("Out of date: nmi")
  await expect(note).not.toContainText("live")
  await expect(page.locator("[data-unknown-from]").first()).toBeVisible()
  await expect(page.locator("[data-as-of]").first()).toContainText(
    "Stale as of "
  )
  await expect(page.getByText(/Incomplete/)).toHaveCount(0)
  await note.click()
  const psp = page.locator('[data-psp="nmi"]')
  await expect(psp).toContainText(": data through ")
  await expect(psp).toContainText("credentials missing")
  await expect(psp).toContainText("MRR awaiting nmi")
  await expect(page.locator('[data-psp="live"]')).toHaveCount(0)
  await page.keyboard.press("Escape")

  // Multi-PSP merchant: PSP filter lives in the top toolbar, never per tile,
  // and narrows via ?psp=<id> without saving the layout.
  await expect(page.locator("[data-widget] [data-psp-picker]")).toHaveCount(0)
  const pspPicker = page.locator("[data-page-controls] [data-psp-picker]")
  await expect(pspPicker).toBeVisible()
  await expect(pspPicker).toContainText("All PSPs")
  const narrowedBatch = page.waitForRequest(
    (req) =>
      req.method() === "POST" &&
      new URL(req.url()).pathname === "/v1/metrics/batch" &&
      (req.postData() ?? "").includes('"psp":[')
  )
  await pspPicker.click()
  await page.getByRole("option", { name: "live", exact: true }).click()
  await expect(pspPicker).toContainText("live")
  await expect(page).toHaveURL(/[?&]psp=[^&]+/)
  const batchReq = await narrowedBatch
  const pickedId = new URL(page.url()).searchParams.get("psp")
  expect(pickedId).toBeTruthy()
  expect(batchReq.postData() ?? "").toContain(`"psp":["${pickedId}"]`)
  await pspPicker.click()
  await page.getByRole("option", { name: "All PSPs", exact: true }).click()
  await expect(pspPicker).toContainText("All PSPs")
  expect(new URL(page.url()).searchParams.get("psp")).toBeNull()
})

// Soft: a run reports every property it breaks, not only the first.
const soft = expect.configure({ soft: true })

// Idle watches what a page does while nobody touches it: its metrics reads
// and the bell's reads (the unacknowledged incidents needing a person), its
// React commits (a
// DevTools hook installed before it loads; React calls one in production
// builds too) and changes to its charts' DOM.
async function idle(page: Page) {
  const seen = { inflight: 0, metrics: 0, bell: 0 }
  page.on("request", (request) => {
    seen.inflight++
    seen.metrics += metricsReads(request).length
    const url = new URL(request.url())
    if (
      url.pathname === "/v1/incidents" &&
      url.searchParams.get("needs_person") === "true" &&
      url.searchParams.get("acknowledged") === "false"
    )
      seen.bell++
  })
  const done = () => seen.inflight--
  page.on("requestfinished", done)
  page.on("requestfailed", done)
  await page.addInitScript(() => {
    const w = window as unknown as {
      __commits: number
      __lastCommit: number
      __chartChanges: number
      __lastChartChange: number
      __chartLog: string[]
    }
    w.__commits = 0
    w.__lastCommit = performance.now()
    w.__chartChanges = 0
    w.__lastChartChange = performance.now()
    w.__chartLog = []
    Object.assign(window, {
      __REACT_DEVTOOLS_GLOBAL_HOOK__: {
        supportsFiber: true,
        isDisabled: false,
        renderers: new Map(),
        inject: () => 1,
        checkDCE: () => {},
        onCommitFiberRoot: () => {
          w.__commits++
          w.__lastCommit = performance.now()
        },
        onCommitFiberUnmount: () => {},
        onPostCommitFiberRoot: () => {},
      },
    })
    const inChart = (node: Node | null) =>
      !!(node instanceof Element ? node : node?.parentElement)?.closest(
        '[data-slot="chart"]'
      )
    const holdsChart = (node: Node) =>
      node instanceof Element &&
      (node.matches('[data-slot="chart"]') ||
        !!node.querySelector('[data-slot="chart"]'))
    // name is a node as a failure reports it: its tag, its widget, and
    // its slot or first class.
    const name = (node: Node) => {
      const el = node instanceof Element ? node : node.parentElement
      if (!el) return node.nodeName
      const widget = el.closest("[data-widget]")?.getAttribute("data-widget")
      const mark = el.getAttribute("data-slot") ?? el.classList[0] ?? ""
      return `${el.tagName.toLowerCase()}${mark ? "." + mark : ""}${widget ? " in " + widget : ""}`
    }
    new MutationObserver((records) => {
      for (const r of records)
        if (
          inChart(r.target) ||
          [...r.addedNodes, ...r.removedNodes].some(holdsChart)
        ) {
          w.__chartChanges++
          w.__lastChartChange = performance.now()
          const now =
            r.type === "attributes" && r.target instanceof Element
              ? r.target.getAttribute(r.attributeName ?? "")
              : r.type === "characterData"
                ? r.target.textContent
                : null
          w.__chartLog.push(
            `${r.type} ${name(r.target)} ${r.attributeName ?? ""} ${JSON.stringify(r.oldValue)} -> ${JSON.stringify(now)} +${r.addedNodes.length} -${r.removedNodes.length}`.slice(
              0,
              300
            )
          )
        }
    }).observe(document, {
      subtree: true,
      childList: true,
      attributes: true,
      attributeOldValue: true,
      characterData: true,
      characterDataOldValue: true,
    })
  })
  const page_ = page
  return {
    seen,
    commits: () =>
      page_.evaluate(
        () => (window as unknown as { __commits: number }).__commits
      ),
    chartChanges: () =>
      page_.evaluate(
        () => (window as unknown as { __chartChanges: number }).__chartChanges
      ),
    // chartLog is what each chart change from the from'th changed.
    chartLog: (from: number) =>
      page_.evaluate(
        (from) =>
          (window as unknown as { __chartLog: string[] }).__chartLog.slice(
            from
          ),
        from
      ),
    // settled: nothing in flight and neither React commits nor chart DOM
    // mutations for 3 s, so every chart has drawn and animated.
    settled: () =>
      expect
        .poll(
          async () =>
            seen.inflight === 0 &&
            (await page_.evaluate(() => {
              const w = window as unknown as {
                __lastCommit: number
                __lastChartChange: number
              }
              const now = performance.now()
              return (
                now - w.__lastCommit > 3_000 &&
                now - w.__lastChartChange > 3_000
              )
            })),
          { timeout: 90_000, intervals: [500] }
        )
        .toBe(true),
  }
}

test("console-idle-dashboard-reads-and-redraws-nothing", async ({ page }) => {
  test.setTimeout(300_000)
  // The page's own clock: an idle minute passes at once, every timer due in
  // it run.
  await page.clock.install()
  const watch = await idle(page)
  await open(page, "/")
  // The note beside the range comes from the widgets' own reads.
  const note = page.locator("[data-freshness-note]")
  await expect(note).toContainText("Out of date: nmi")
  const charts = page.locator('[data-slot="chart"]')
  await expect(charts.first()).toBeVisible()
  await watch.settled()
  expect(await charts.count()).toBeGreaterThan(1)
  // A minute passes at OpenRails too: a current PSP is known through each
  // read's own instant, so every read from now on tells a moved freshness.
  await act(page, "tick")
  const metrics = watch.seen.metrics
  const commits = await watch.commits()
  const changes = await watch.chartChanges()
  await page.clock.runFor(65_000)
  await expect.poll(() => watch.seen.inflight).toBe(0)
  await page.waitForTimeout(500)
  soft(watch.seen.metrics - metrics, "metrics reads while idle").toBe(0)
  soft((await watch.commits()) - commits, "React commits while idle").toBe(0)
  soft(await watch.chartLog(changes), "chart changes while idle").toEqual([])

  // Back on the page, every widget reads again: the same figures, so no chart
  // is drawn again, and the note still names nmi.
  const before = await watch.chartChanges()
  const read = watch.seen.metrics
  await page.evaluate(() => window.dispatchEvent(new Event("visibilitychange")))
  await expect.poll(() => watch.seen.metrics - read).toBeGreaterThan(3)
  await watch.settled()
  soft(
    await watch.chartLog(before),
    "chart changes after reading the same figures again"
  ).toEqual([])
  await expect(note).toContainText("Out of date: nmi")
})

// metricsReads are the metrics queries a request asks: a query's body, or
// each query of a batch.
function metricsReads(request: {
  method(): string
  url(): string
  postData(): string | null
}): string[] {
  if (request.method() !== "POST") return []
  const path = new URL(request.url()).pathname
  if (path === "/v1/metrics/query") return [request.postData() ?? ""]
  if (path !== "/v1/metrics/batch") return []
  const batch = JSON.parse(request.postData() ?? "{}") as {
    queries?: { query: unknown }[]
  }
  return (batch.queries ?? []).map((q) => JSON.stringify(q.query))
}

// shape is a metrics read without the currency it names, its keys in order:
// one figure, whatever currency it is read in.
function shape(body: string): string {
  const query = JSON.parse(body) as { filters?: Record<string, unknown> }
  if (query.filters) {
    delete query.filters.currency
    if (Object.keys(query.filters).length === 0) delete query.filters
  }
  const sorted = (value: unknown): unknown =>
    Array.isArray(value)
      ? value.map(sorted)
      : value && typeof value === "object"
        ? Object.fromEntries(
            Object.entries(value)
              .sort(([a], [b]) => a.localeCompare(b))
              .map(([k, v]) => [k, sorted(v)])
          )
        : value
  return JSON.stringify(sorted(query))
}

// The overview asks its figures in one request: the page and every
// widget's reads, each answered on its own line as it is computed.
test("console-dashboard-loads-in-one-request", async ({ page }) => {
  const asked: string[] = []
  page.on("request", (request) => {
    const path = new URL(request.url()).pathname
    if (request.method() === "POST" && path.startsWith("/v1/metrics/"))
      asked.push(path)
  })
  await open(page, "/")
  await expect(page.locator('[data-slot="chart"]').first()).toBeVisible()
  await expect(
    page.locator('[data-widget] [data-slot="skeleton"]')
  ).toHaveCount(0)
  await page.waitForLoadState("networkidle")
  expect(asked, "the overview's metrics requests").toEqual([
    "/v1/metrics/batch",
  ])
})

test("console-dashboard-reads-each-figure-once", async ({ page }) => {
  test.setTimeout(120_000)
  const watch = await idle(page)
  // Each metrics read sent, and whether OpenRails failed it: a retry of a
  // failed read is the same read. The page settles its currency on the
  // server, in the batch its widgets read in, so none waits for it.
  const sent: { body: string; failed: boolean }[] = []
  const reads = new Map<object, { body: string; failed: boolean }[]>()
  page.on("request", (request) => {
    const asked = metricsReads(request).map((body) => ({ body, failed: false }))
    if (!asked.length) return
    reads.set(request, asked)
    sent.push(...asked)
  })
  page.on("response", (response) => {
    for (const read of reads.get(response.request()) ?? [])
      if (response.status() >= 500) read.failed = true
  })
  await open(page, "/")
  await expect(page.locator('[data-slot="chart"]').first()).toBeVisible()
  await watch.settled()
  // Every widget reads once, in the currency the page shows: none is read
  // first without it and again with it.
  const again = sent.filter((read, i) =>
    sent
      .slice(0, i)
      .some(
        (earlier) =>
          shape(earlier.body) === shape(read.body) &&
          !(earlier.failed && earlier.body === read.body)
      )
  )
  console.log(`dashboard metrics reads: ${sent.length}`)
  soft(
    again.map((read) => read.body),
    "figures read more than once"
  ).toEqual([])
  soft(sent.length, "metrics reads").toBeGreaterThan(5)
})

// PickerFixture is a merchant selling two products (staff) beside one
// selling one (single): each product's entry as the page lists it, the
// MRR its tile reads and the members holding it; mrr is both products'.
interface PickerFixture {
  products: { id: string; name: string; mrr: string; members: number }[]
  mrr: string
}

// MetricsBatch is what a metrics batch asks of its page: the products
// picked.
interface MetricsBatch {
  page: { products?: string[] } | null
}

// batches are the metrics batches the page asks, as they are asked.
function batches(page: Page): MetricsBatch[] {
  const asked: MetricsBatch[] = []
  page.on("request", (request) => {
    if (
      request.method() === "POST" &&
      new URL(request.url()).pathname === "/v1/metrics/batch"
    )
      asked.push(JSON.parse(request.postData() ?? "{}") as MetricsBatch)
  })
  return asked
}

// pickProducts picks names in the page's product picker, All products
// clearing it.
async function pickProducts(page: Page, ...names: string[]) {
  await page.getByRole("combobox", { name: "Products" }).click()
  for (const name of names)
    await page.getByRole("option", { name, exact: true }).click()
  await page.keyboard.press("Escape")
}

const picked = (page: Page) =>
  new URL(page.url()).searchParams.getAll("product")

// figure matches a tile's figure holding amount as a whole number.
const figure = (amount: string | number) =>
  new RegExp(`(^|[^\\d.,])${amount}([^\\d,]|$)`)

test("console-product-picker-narrows-the-dashboard-to-a-product", async ({
  page,
}) => {
  const fx = await fixture<PickerFixture>(page)
  const [gold] = fx.products
  const asked = batches(page)
  await open(page, "/")
  // Every product by default: the page names none.
  const picker = page.getByRole("combobox", { name: "Products" })
  await expect(picker).toContainText("All products")
  const mrr = page.locator('[data-widget="kpi-mrr"] [data-headline]')
  await expect(mrr).toHaveText(figure(fx.mrr))
  expect(asked.length).toBeGreaterThan(0)
  for (const batch of asked) expect(batch.page?.products ?? []).toEqual([])

  // One product picked: the page's reads name it, the server reads its
  // revenue alone, and the URL keeps it beside the range.
  let from = asked.length
  await pickProducts(page, gold.name)
  await expect(picker).toContainText(gold.name)
  expect(picked(page)).toEqual([gold.id])
  await expect(mrr).toHaveText(figure(gold.mrr))
  const narrowed = asked.slice(from)
  expect(narrowed.length).toBeGreaterThan(0)
  for (const batch of narrowed) expect(batch.page?.products).toEqual([gold.id])
  // Its info says whose revenue it is.
  await page.locator('[data-widget="kpi-mrr"] [data-tile-info]').hover()
  await expect(page.locator("[data-tile-info-content]")).toContainText(
    `For ${gold.name} only.`
  )
  await page.mouse.move(0, 0)

  // A link to it opens the same products, read at once.
  from = asked.length
  await page.reload()
  await expect(picker).toContainText(gold.name)
  await expect(mrr).toHaveText(figure(gold.mrr))
  const reloaded = asked.slice(from).filter((batch) => batch.page)
  expect(reloaded.length).toBeGreaterThan(0)
  for (const batch of reloaded) expect(batch.page?.products).toEqual([gold.id])

  // All products again: the URL names none.
  await pickProducts(page, "All products")
  await expect(picker).toContainText("All products")
  expect(picked(page)).toEqual([])
  await expect(mrr).toHaveText(figure(fx.mrr))

  // A merchant selling one product has nothing to pick: once its one
  // product is read (its Members tile drops the product name), no picker.
  await open(page, "/", "single")
  await expect(page.locator("[data-admin-shell]")).toBeVisible()
  await expect(
    page.locator('[data-widget^="kpi-members:"] span.uppercase[title]')
  ).toHaveText("Members")
  await expect(picker).toHaveCount(0)
})

// Members count each product's holders apart: a customer holding both
// counts in each, and no figure sums them. Each product gets its own KPI
// tile; picking a product hides the others and brings them back on All.
test("console-member-tiles-count-each-product-apart", async ({ page }) => {
  const fx = await fixture<PickerFixture>(page)
  const [gold, silver] = fx.products
  const asked = batches(page)
  const tile = (id: string) => page.locator(`[data-widget="kpi-members:${id}"]`)
  await open(page, "/")
  for (const product of fx.products) {
    const card = tile(product.id)
    await expect(card.locator("span.uppercase[title]")).toHaveText(
      `Members · ${product.name}`
    )
    await expect(card.locator("[data-headline]")).toHaveText(
      String(product.members)
    )
  }
  await tile(gold.id).locator("[data-tile-info]").hover()
  const info = page.locator("[data-tile-info-content]")
  await expect(info).toContainText(gold.name)
  await expect(info).toContainText(
    "a customer holding two products counts in each"
  )
  await page.mouse.move(0, 0)
  await expect(info).toHaveCount(0)
  // Members by state over time: a chart per product.
  for (const product of fx.products)
    await expect(
      page.locator(
        `[data-widget="members-by-day"] [data-product="${product.id}"]`
      )
    ).toContainText(product.name)

  // One product picked: other product tiles hide; the picked one stays.
  const from = asked.length
  await pickProducts(page, silver.name)
  await expect(tile(gold.id)).toHaveCount(0)
  await expect(tile(silver.id)).toBeVisible()
  await expect(tile(silver.id).locator("[data-headline]")).toHaveText(
    String(silver.members)
  )
  const narrowed = asked.slice(from).filter((batch) => batch.page)
  expect(narrowed.length).toBeGreaterThan(0)
  for (const batch of narrowed)
    expect(batch.page?.products).toEqual([silver.id])

  // All products again: both product tiles return.
  await pickProducts(page, "All products")
  for (const product of fx.products) {
    const card = tile(product.id)
    await expect(card).toBeVisible()
    await expect(card.locator("[data-headline]")).toHaveText(
      String(product.members)
    )
  }
})

test("console-reports-count-renewals-paid-by-the-month-they-came-due", async ({
  page,
}) => {
  // A renewal due on a month's last day, declined, then collected two days
  // later: Monthly renewals counts it paid in the month it came due, as the
  // renewal rates do, not in the month its payment went through.
  const fx = await fixture<{
    from: string
    to: string
    due: string
    paid: string
  }>(page)
  await open(page, `/reports?tab=subscribers&from=${fx.from}&to=${fx.to}`)
  const report = page.locator('[data-report="monthly-renewals"]')
  await expect(
    report.locator(`tr[data-month="${fx.due}"] [data-cell="renewals"]`)
  ).toHaveText("1")
  await expect(
    report.locator(`tr[data-month="${fx.paid}"] [data-cell="renewals"]`)
  ).toHaveText("0")
})

test("console-range-presets-count-back-in-their-own-unit", async ({ page }) => {
  // One rule: a preset counts back in the unit its label names, three
  // calendar months for Last 3 months and twelve for Last 12 months.
  await open(page, "/reports?tab=subscribers&range=3m")
  const picker = page.getByRole("combobox", { name: "Date range" })
  await expect(picker).toHaveText("Last 3 months")
  await picker.click()
  await expect(page.getByRole("option")).toHaveText([
    "Last 7 days",
    "Last 30 days",
    "Last 3 months",
    "Last 6 months",
    "Last 12 months",
    "Custom range",
  ])
})

test("console-widget-editor-reads-plain-names-and-picks-a-product-by-name", async ({
  page,
}) => {
  // The dashboard's widget editor names measures and dimensions in words, a
  // value in its words, and picks a product by its name, never its id.
  const fx = await fixture<{ product: string }>(page)
  await open(page, "/")
  await page.getByRole("button", { name: "Add widget", exact: true }).click()
  const dialog = page.getByRole("dialog")
  const measure = dialog.getByRole("combobox", { name: "Measure" })
  await expect(measure).toHaveText("Net cash collected")
  await measure.click()
  await expect(
    page.getByRole("option", {
      name: "Monthly recurring revenue (MRR)",
      exact: true,
    })
  ).toHaveCount(1)
  await expect(
    page.getByRole("option", { name: /\(operations\)/i })
  ).toHaveCount(0)
  await page
    .getByRole("option", { name: "Net cash collected", exact: true })
    .click()
  const where = dialog.getByRole("combobox", { name: "Only where" })
  await where.click()
  await page.getByRole("option", { name: "Cash movement", exact: true }).click()
  await expect(
    dialog.getByRole("button", { name: "dispute reversal", exact: true })
  ).toBeVisible()
  await where.click()
  await page.getByRole("option", { name: "Product", exact: true }).click()
  const product = dialog.getByRole("button", { name: fx.product, exact: true })
  await product.click()
  await expect(product).toHaveAttribute("aria-pressed", "true")
  await expect(dialog.getByLabel("Values, comma separated")).toHaveCount(0)
})

test("console-bell-reads-when-opened-and-on-navigation", async ({ page }) => {
  // open: the incidents that need a person, two of them raised for this case.
  const fx = await fixture<{ open: number }>(page)
  const watch = await idle(page)
  await open(page, "/ops/incidents")
  const bell = page.getByRole("button", { name: "Notifications" })
  await expect(bell).toHaveText(String(fx.open))
  await watch.settled()
  // Opening the bell reads it again.
  let reads = watch.seen.bell
  await bell.click()
  await soft
    .poll(() => watch.seen.bell, {
      message: "count read on open",
      timeout: 3_000,
    })
    .toBeGreaterThan(reads)
  await expect(page.getByRole("menu")).toContainText(
    "Configuration OpenRails cannot use"
  )
  await page.keyboard.press("Escape")
  // So does a navigation, there and back.
  reads = watch.seen.bell
  await page
    .getByRole("link", { name: "Settings", exact: true })
    .first()
    .click()
  await expect(page).toHaveURL(/\/console\/settings/)
  await soft
    .poll(() => watch.seen.bell, {
      message: "count read on navigation",
      timeout: 3_000,
    })
    .toBeGreaterThan(reads)
  reads = watch.seen.bell
  await page.goBack()
  await expect(page).toHaveURL(/\/console\/ops\/incidents$/)
  await soft
    .poll(() => watch.seen.bell, {
      message: "count read on navigation back",
      timeout: 3_000,
    })
    .toBeGreaterThan(reads)
  // An incident resolved on its page leaves the bell at once.
  await page.locator("tr", { hasText: "accounts/nmi/1111111" }).click()
  await expect(page).toHaveURL(/\/console\/ops\/incidents\/inc_/)
  await page
    .getByTestId("incident-controls")
    .getByRole("button", { name: "Resolve" })
    .click()
  const resolve = page.getByRole("dialog")
  await resolve.getByRole("textbox").fill("Declared elsewhere")
  await resolve
    .getByRole("button", { name: "Mark resolved", exact: true })
    .click()
  await expect(page.getByText("Incident resolved")).toBeVisible()
  await soft(bell, "the bell after a resolve").toHaveText(String(fx.open - 1), {
    timeout: 3_000,
  })
})

test("console-import-polls-stop-after-a-failed-read", async ({ page }) => {
  const fx = await fixture<{ import: string }>(page)
  // The page's own clock, so the polls a failed read stops can be run at
  // once.
  await page.clock.install()
  // Each toast shown, by its text: one dismisses itself after 4 s.
  await page.addInitScript(() => {
    const w = window as unknown as { __toasts: string[] }
    w.__toasts = []
    new MutationObserver((records) => {
      for (const r of records)
        for (const node of r.addedNodes)
          if (node instanceof Element)
            for (const toast of node.matches("[data-sonner-toast]")
              ? [node]
              : node.querySelectorAll("[data-sonner-toast]"))
              w.__toasts.push(toast.textContent ?? "")
    }).observe(document, { subtree: true, childList: true })
  })
  const toasts = (text: string) =>
    page.evaluate(
      (text) =>
        (window as unknown as { __toasts: string[] }).__toasts.filter((t) =>
          t.includes(text)
        ).length,
      text
    )
  let reads = 0
  let failing = false
  await page.route(`**/v1/psp-imports/${fx.import}`, (route) => {
    reads++
    return failing ? route.abort("failed") : route.continue()
  })
  await open(page, `/data/provider-imports/${fx.import}`)
  await expect(page.getByRole("heading", { level: 1 })).toContainText(
    "Import of nmi"
  )
  // A pull that runs is read again every 2 s at first.
  await expect.poll(() => reads, { timeout: 10_000 }).toBeGreaterThanOrEqual(3)
  // A read that fails, its retries spent, stops the polling: one message.
  failing = true
  const failed = page.getByText("Couldn't load PSP import")
  await expect(failed).toBeVisible()
  const stopped = reads
  // Every poll the next ten seconds would make, run at once.
  await page.clock.runFor(10_000)
  await page.waitForTimeout(500)
  soft(reads, "reads after the failed one").toBe(stopped)
  soft(
    await toasts("Couldn't load PSP import"),
    "messages for the failed read"
  ).toBe(1)
  // Coming back to the page reads it again, and polling resumes.
  failing = false
  await page.evaluate(() => window.dispatchEvent(new Event("visibilitychange")))
  await expect.poll(() => reads).toBeGreaterThan(stopped)
  const resumed = reads
  await expect.poll(() => reads, { timeout: 10_000 }).toBeGreaterThan(resumed)
})

// The sidebar is the viewport's height whatever the page: a short page does
// not shorten it, and a long one scrolled to its end leaves it in place.
test("console-sidebar-is-the-viewports-height-whatever-the-page", async ({
  page,
}) => {
  const sidebar = page.locator('[data-slot="sidebar-container"]')
  const box = async () => {
    const found = await sidebar.boundingBox()
    expect(found).not.toBeNull()
    return found!
  }
  // A short page: the incidents of a merchant with none.
  await page.setViewportSize({ width: 1280, height: 600 })
  await open(page, "/ops/incidents")
  await expect(sidebar).toBeVisible()
  await page.waitForLoadState("networkidle")
  await expect.poll(async () => Math.round((await box()).height)).toBe(600)

  // A long page scrolled down: the sidebar stays at the top. (Halfway: at
  // the very end a host page's own margin may lift it by that margin.)
  await page.setViewportSize({ width: 1280, height: 400 })
  await open(page, "/")
  await expect(sidebar).toBeVisible()
  await page.waitForLoadState("networkidle")
  const overflow = await page.evaluate(
    () => document.documentElement.scrollHeight - window.innerHeight
  )
  expect(overflow).toBeGreaterThan(100)
  await page.evaluate((by) => window.scrollTo(0, by), Math.round(overflow / 2))
  await expect
    .poll(() => page.evaluate(() => window.scrollY))
    .toBeGreaterThan(50)
  await expect.poll(async () => Math.round((await box()).y)).toBe(0)
  expect(Math.round((await box()).height)).toBe(400)
})

test("console-names-customers-by-username-then-email", async ({ page }) => {
  const fx = await fixture<{
    named: string[]
    ids: string[]
    subscriber: string
  }>(page)
  // No list shows a customer's id, whole or begun.
  const noIds = async () => {
    const rows = page.locator("tbody").first()
    await expect(rows.locator("tr").first()).toBeVisible()
    for (const id of fx.ids)
      await expect(rows).not.toContainText(id.slice(0, 8))
  }
  // The customers list names each by username, else email: the directory's
  // and the merchant's own copy alike.
  await open(page, "/customers")
  for (const name of fx.named)
    await expect(page.locator("tbody tr", { hasText: name })).toHaveCount(1)
  await noIds()
  // Every other list names the subscriber the same way.
  for (const path of ["/subscriptions", "/invoices"]) {
    await open(page, path)
    await expect(
      page.locator("tbody tr", { hasText: fx.subscriber })
    ).toHaveCount(1)
    await noIds()
  }
  // A customer's own page is titled by its name and shows its id apart.
  await open(page, `/customers/${fx.ids[1]}`)
  await expect(page.getByRole("heading", { level: 1 })).toHaveText(fx.named[1])
  await expect(page.getByText(fx.ids[1]).first()).toBeVisible()
})

test("console-customers-are-a-customer-book", async ({ page }) => {
  const fx = await fixture<{
    member: string
    memberId: string
    spent: string
    carol: { id: string; username: string; email: string }
  }>(page)
  const rows = page.locator("tbody tr")
  // Who, what they paid, since when: no balance, no id.
  await open(page, "/customers?limit=25")
  await expect(
    page.getByRole("button", { name: "Export CSV", exact: true })
  ).toBeEnabled()
  await expect(page.getByRole("columnheader")).toHaveText([
    "Username",
    "Email",
    "Total spent",
    "Created",
  ])
  // The page is kept in the URL: a customer's page and Back return to it.
  await page.getByRole("button", { name: "Next page" }).click()
  await expect(page.getByText(/^Showing 26–/)).toBeVisible()
  await expect(page).toHaveURL(/cursor=/)
  await rows.first().click()
  await expect(page).toHaveURL(/\/customers\/[0-9a-f-]{36}$/)
  await page.goBack()
  await expect(page.getByText(/^Showing 26–/)).toBeVisible()
  // Members are the customers holding access now, with what they paid.
  await page.getByRole("tab", { name: "Members" }).click()
  await expect(page).toHaveURL(/members=true/)
  await expect(rows).toHaveCount(1)
  await expect(rows).toContainText(fx.member)
  await expect(rows).toContainText(fx.spent)
  // A search finds a customer by its id's start or its email.
  await page.getByRole("tab", { name: "All customers" }).click()
  for (const term of [fx.carol.id.slice(0, 8), fx.carol.email]) {
    await page.getByRole("textbox", { name: "Search customers" }).fill(term)
    await page.keyboard.press("Enter")
    await expect(rows).toHaveCount(1)
    await expect(rows).toContainText(fx.carol.username)
    await expect(
      page.getByRole("button", { name: "Export CSV (up to 200 matches)" })
    ).toBeEnabled()
  }
  // A customer's page: what it paid, where its access comes from, in words.
  await open(page, `/customers/${fx.memberId}`)
  await expect(page.locator('[data-tile="total-spent"]')).toContainText(
    fx.spent
  )
  await expect(page.getByText(/last seen/i)).toHaveCount(0)
  const access = page.locator('[data-slot="card"]', {
    has: page.getByText("Product access", { exact: true }),
  })
  await expect(access.getByText("Subscription", { exact: true })).toBeVisible()
  await expect(access).not.toContainText("subscription")
  // A merchant selling subscriptions alone sets no spending limits.
  await expect(page.locator('[data-section="spending-limits"]')).toHaveCount(0)
})

test("console-subscriptions-name-product-amount-and-state", async ({
  page,
}) => {
  const fx = await fixture<{ unpriced: string; quit: string; quitId: string }>(
    page
  )
  const row = (who: string) => page.locator("tbody tr", { hasText: who })
  // Each row: who, the product it grants, what it bills a month, its state.
  await open(page, "/subscriptions")
  await expect(page.getByRole("columnheader")).toHaveText([
    "Customer",
    "Product",
    "Amount",
    "Status",
    "Started",
    "Period ends",
    "Billed by",
    "Sync",
  ])
  await expect(row(fx.unpriced)).toContainText("NMI membership")
  await expect(row(fx.unpriced)).toContainText("Amount pending provider read")
  await expect(row(fx.unpriced)).toContainText("Active")
  // Its price bills $10 a week: $43.33 a month, as MRR counts it.
  await expect(row(fx.quit)).toContainText("$43.33 USD / month")
  await expect(row(fx.quit)).toContainText("Ended · User canceled")
  // The statuses filter the list, kept in the URL.
  await page.getByRole("tab", { name: "Ended", exact: true }).click()
  await expect(page).toHaveURL(/status=ended/)
  await expect(page.locator("tbody tr")).toHaveCount(1)
  await expect(row(fx.quit)).toBeVisible()
  // A subscription's page: why it ended, who ended it, what it billed, and
  // its renewals and history.
  await open(page, `/subscriptions/${fx.quitId}`)
  await expect(page.getByRole("heading", { level: 1 })).toContainText(
    "NMI membership"
  )
  await expect(page.getByRole("heading", { level: 1 })).toContainText(
    "Ended · User canceled"
  )
  await expect(page.locator("[data-terms]")).toContainText(
    "$10.00 USD every week"
  )
  await expect(page.getByText("By the member")).toBeVisible()
  for (const section of ["renewals", "history"])
    await expect(page.locator(`[data-section="${section}"]`)).toBeVisible()
})

test("console-payments-list-every-charge", async ({ page }) => {
  const fx = await fixture<{ paid: string; declined: string; payment: string }>(
    page
  )
  const row = (who: string) => page.locator("tbody tr", { hasText: who })
  // Settled payments appear under All; failed attempts appear under Failed.
  await open(page, "/payments")
  await expect(page.getByRole("columnheader")).toHaveText([
    "Amount",
    "Status",
    "Description",
    "Customer",
    "Provider",
    "Card",
    "Date",
  ])
  await expect(row(fx.paid)).toContainText("Succeeded")
  await expect(row(fx.paid)).toContainText("Membership")
  // Failed keeps the failures, in the URL.
  await page.getByRole("tab", { name: "Failed", exact: true }).click()
  await expect(page).toHaveURL(/tab=failed/)
  await expect(page.getByRole("columnheader")).toHaveText([
    "Amount",
    "Status",
    "Description",
    "Customer",
    "Kind",
    "Card",
    "Date",
  ])
  await expect(page.locator("tbody tr")).toHaveCount(1)
  await expect(row(fx.declined)).toBeVisible()
  await expect(row(fx.declined)).toContainText("Failed")
  await expect(row(fx.declined)).toContainText("Insufficient funds")
  await expect(row(fx.declined)).toContainText("Signup")
  // Attempts and Renewals are no lists of their own.
  for (const gone of ["Attempts", "Renewals"])
    await expect(
      page.getByRole("link", { name: gone, exact: true })
    ).toHaveCount(0)
  // A charge's page is titled by its amount.
  await open(page, `/payments/${fx.payment}`)
  await expect(page.getByRole("heading", { level: 1 })).toContainText(
    "$10.00 USD"
  )
  await expect(page.getByRole("heading", { level: 1 })).toContainText(
    "Succeeded"
  )
})

test("console-invoices-name-their-origin-and-find-a-customer", async ({
  page,
}) => {
  const fx = await fixture<{ buyer: string; customer: string }>(page)
  await open(page, "/invoices")
  // What each bills, in words.
  const row = page.locator("tbody tr", { hasText: fx.buyer })
  await expect(row).toContainText("Purchase")
  await expect(row).toContainText("Paid")
  // A customer is found by name, never typed in as an id.
  await expect(page.getByLabel("Customer ID")).toHaveCount(0)
  await page.getByPlaceholder("Search username, email, or ID").fill(fx.buyer)
  await page.getByRole("button", { name: "Search", exact: true }).click()
  await expect(page).toHaveURL(new RegExp(`customer_id=${fx.customer}`))
  await expect(page.locator("tbody tr")).toHaveCount(1)
  await expect(row).toBeVisible()
})

test("console-customer-page-shows-spending-limits-where-credit-is-sold", async ({
  page,
}) => {
  const fx = await fixture<{ customer: string }>(page)
  await open(page, `/customers/${fx.customer}`)
  const panel = page.locator('[data-section="spending-limits"]')
  await expect(panel).toBeVisible()
  // Per currency: no limit yet and what she paid.
  const usd = panel.locator('tr[data-currency="USD"]')
  await expect(usd).toContainText("None")
  await expect(usd).toContainText("$20.00")
  await panel.getByLabel("New credit limit").fill("25")
  // A credit limit is a trust term: its change records why.
  await expect(
    panel.getByRole("button", { name: "Set credit limit" })
  ).toBeDisabled()
  await panel.getByLabel("Why the limit changes").fill("pays reliably")
  await panel.getByRole("button", { name: "Set credit limit" }).click()
  await expect(usd).toContainText("$25.00")
  await expect(
    panel.locator('[data-section="customer-changes"]')
  ).toContainText("pays reliably")
  // A merchant selling credit has a Usage billing settings tab: its default
  // credit limits.
  await open(page, "/settings?tab=usage")
  await expect(page.getByRole("tab", { name: "Usage billing" })).toBeVisible()
  await expect(
    page.locator('[data-section="default-credit-limit"]')
  ).toContainText("Default credit limit")
})

test("console-catalog-tree-folds-archived-and-shows-the-document", async ({
  page,
}) => {
  const fx = await fixture<{ monthly: string; flex: string }>(page)
  await open(page, "/catalog")
  const tree = page.locator('[data-tree="catalog"]')
  const top = tree.locator(":scope > li")
  // Live first: Gold, then the fold that holds archived Bronze.
  await expect(top).toHaveCount(2)
  await expect(top.first()).toHaveAttribute("data-key", "gold")
  await expect(top.last()).toHaveAttribute("data-node", "archived")
  const bronze = tree.locator('li[data-node="product"][data-key="bronze"]')
  await expect(bronze).toHaveCount(0)
  await top.last().getByRole("button", { name: "Archived (1)" }).click()
  await expect(bronze).toHaveAttribute("data-state", "archived")

  // Gold's prices on sale, by key; its archived price folds away.
  const gold = top.first()
  const prices = gold.locator(':scope > ul > li[data-node="price"]')
  await expect(prices).toHaveCount(2)
  await expect(prices.first()).toHaveAttribute("data-key", "ccbill-monthly")
  await expect(prices.last()).toHaveAttribute("data-key", "monthly")
  await expect(gold.locator('[data-key="entitlements"]')).toContainText(
    "member:gold"
  )
  const launch = gold.locator('li[data-node="price"][data-key="launch"]')
  await expect(launch).toHaveCount(0)
  const folded = gold.locator(':scope > ul > li[data-node="archived"]')
  await folded.getByRole("button", { name: "Archived (1)" }).click()
  await expect(launch).toHaveAttribute("data-state", "archived")
  await expect(launch).toContainText("15.00")

  // Under the provider price: its PSP and the FlexForm.
  const ccbill = prices.first()
  await ccbill.getByRole("button", { name: "ccbill-monthly" }).click()
  await expect(ccbill.locator('li[data-node="provider"]')).toContainText(
    `flex_id=${fx.flex}`
  )

  // The price wizard starts from the product's node, and a price's change
  // from its own.
  await gold.getByRole("button", { name: "Add price" }).click()
  const add = page.getByRole("dialog")
  await expect(add).toContainText("New price for Gold")
  await add.getByRole("button", { name: "Cancel" }).click()
  await expect(add).toHaveCount(0)
  const monthly = prices.last()
  await monthly.getByRole("button", { name: "Change price" }).click()
  const change = page.getByRole("dialog")
  await expect(change).toContainText("Change price for Gold")
  await page.keyboard.press("Escape")
  await expect(change).toHaveCount(0)

  // A price's node opens its detail.
  await monthly.getByRole("link", { name: "Details" }).click()
  await expect(page).toHaveURL(
    (url) =>
      url.pathname ===
      `/console/catalog/prices/${encodeURIComponent(fx.monthly)}`
  )
  await expect(page.getByRole("heading", { level: 1 })).toContainText(
    "Gold · $20.00"
  )
  await expect(page.locator("code", { hasText: fx.monthly })).toBeVisible()

  // YAML is the live catalog as the document openrails catalog apply takes.
  await open(page, "/catalog")
  await page.getByRole("tab", { name: "YAML" }).click()
  const yaml = page.getByTestId("catalog-yaml")
  await expect(yaml).toContainText("schema_version: 1")
  await expect(yaml).not.toContainText("expected_revision")
  await expect(yaml).toContainText("display_name: Gold")
  await expect(yaml).toContainText(`flex_id: "${fx.flex}"`)
  // Every amount is written in major units with its currency.
  await expect(yaml).toContainText(/amount: "?20 USD"?/)
  // A file holds what is live: archived Bronze and Launch are no part of it.
  await expect(yaml).not.toContainText("archived:")
  await expect(yaml).not.toContainText("bronze:")
  await expect(yaml).not.toContainText("launch:")
  const text = (await yaml.textContent()) ?? ""
  expect(text.indexOf("\n  gold:")).toBeGreaterThan(0)
  await expect(page).toHaveURL((url) => url.searchParams.get("view") === "yaml")

  // A catalog that comes from a file is read-only here.
  await act(page, "from-file")
  await open(page, "/catalog")
  await expect(page.getByTestId("catalog-read-only")).toContainText(
    "comes from a file"
  )
  await expect(page.getByRole("button", { name: "Add price" })).toHaveCount(0)
})

test("console-allowance-edit-keeps-rollover", async ({ page }) => {
  await open(page, "/catalog/metering")
  const allowances = page.locator("section", {
    has: page.getByRole("heading", { name: "Allowances" }),
  })
  await expect(allowances).toContainText("rolls over up to 20")
  await allowances.getByRole("button", { name: "Edit" }).click()
  await expect(
    allowances.getByRole("combobox", { name: "Meter", exact: true })
  ).toHaveText("ai-requests")
  await expect(allowances.getByLabel("Carries over at most")).toHaveValue("20")
  await allowances.getByLabel("Amount", { exact: true }).fill("12")
  await allowances.getByRole("button", { name: "Save allowance" }).click()
  await expect(
    allowances.getByRole("button", { name: "Save allowance" })
  ).toHaveCount(0)
  await expect(allowances).toContainText(
    "12 · 1 week · rolls over up to 20 · ai-requests"
  )
})

test("console-incident-records-cancel-and-refund-or-dismiss-one-by-one-and-retry-a-failed-one", async ({
  page,
}) => {
  const fx = await fixture<{
    incident: string
    approve: string
    dismiss: string
    customer: string
    kept: string
  }>(page)
  await open(page, `/ops/incidents/${fx.incident}`)
  const records = page.getByTestId("incident-items")
  const approve = records.locator(`[data-item="${fx.approve}"]`)
  const dismiss = records.locator(`[data-item="${fx.dismiss}"]`)
  // The incident names its customer once, in its summary, and each record
  // shows both subscriptions, their amounts and what it would refund.
  await expect(page.getByTestId("summary-customer-link")).toHaveAttribute(
    "href",
    new RegExp(`/customers/${fx.customer}$`)
  )
  await expect(page.getByTestId("summary-customer-link")).toBeVisible()
  await expect(
    approve.locator('[data-field="duplicate"] [data-field="amount"]')
  ).toHaveText("$10.00")
  await expect(
    approve.locator(`[data-field="kept"] a[href$="/subscriptions/${fx.kept}"]`)
  ).toBeVisible()
  await expect(
    approve.locator('[data-field="refundable_totals"]').first()
  ).toHaveText("$10.00")
  // It offers the one action its recommendation names.
  await expect(
    approve.getByRole("button", { name: "Cancel, delete schedule & refund" })
  ).toBeVisible()
  await expect(
    approve.getByRole("button", { name: "Refund the charge" })
  ).toHaveCount(0)

  // Dismissing a record asks why; it clears.
  await dismiss.getByRole("button", { name: "Dismiss" }).click()
  const why = page.getByRole("dialog")
  const dismissed = why.getByRole("button", { name: "Dismiss", exact: true })
  await expect(dismissed).toBeDisabled()
  await why.getByRole("textbox").fill("Not a duplicate")
  await dismissed.click()
  await expect(page.getByText("Record dismissed")).toBeVisible()
  await expect(dismiss).toHaveCount(0)

  // Cancel and refund says what it does, shows the record with what it
  // refunds, and that a read-only merchant holds its writes; the record then
  // names who approved it until its refunds run, and can still be dismissed.
  await approve
    .getByRole("button", { name: "Cancel, delete schedule & refund" })
    .click()
  const confirm = page.getByRole("dialog")
  await expect(confirm).toContainText("refunds its most recent charge")
  await expect(confirm.getByTestId("action-record")).toContainText("$10.00")
  await expect(confirm.getByTestId("writes-note")).toContainText("read-only")
  await confirm.getByRole("textbox").fill("billed twice")
  await confirm
    .getByRole("button", {
      name: "Cancel, delete schedule & refund",
      exact: true,
    })
    .click()
  await expect(
    page.getByText("Cancel, delete schedule & refund: 1 queued")
  ).toBeVisible()
  await expect(approve.locator('[data-item-state="approved"]')).toContainText(
    "Cancel, delete schedule & refund approved by"
  )
  await expect(
    approve.getByRole("button", { name: "Cancel, delete schedule & refund" })
  ).toHaveCount(0)
  await expect(approve.getByRole("button", { name: "Dismiss" })).toBeVisible()

  // Its held work is canceled: the record says so and offers the approval
  // again, which stops and refunds anew, or its dismissal.
  await act(page, "cancel")
  await page.reload()
  await expect(approve.locator('[data-item-state="failed"]')).toContainText(
    "its work did not complete. Approve it again, or dismiss it."
  )
  await expect(approve.getByRole("button", { name: "Dismiss" })).toBeVisible()
  await approve
    .getByRole("button", { name: "Cancel, delete schedule & refund" })
    .click()
  const retry = page.getByRole("dialog")
  await retry.getByRole("textbox").fill("billed twice, again")
  await retry
    .getByRole("button", {
      name: "Cancel, delete schedule & refund",
      exact: true,
    })
    .click()
  await expect(
    page.getByText("Cancel, delete schedule & refund: 1 queued")
  ).toBeVisible()
  await expect(approve.locator('[data-item-state="approved"]')).toContainText(
    "it clears once its operations have run"
  )
  await expect(
    approve.getByRole("button", { name: "Cancel, delete schedule & refund" })
  ).toHaveCount(0)
})

test("console-settles-a-stuck-nmi-sale-from-its-incident", async ({ page }) => {
  const fx = await fixture<{
    incident: string
    charged: string
    released: string
    transaction: string
    other: string
    otherItem: string
  }>(page)
  await open(page, `/ops/incidents/${fx.incident}`)
  const records = page.getByTestId("incident-items")
  const charged = records.locator(`[data-item="${fx.charged}"]`)
  const released = records.locator(`[data-item="${fx.released}"]`)

  // It was charged: the person names the NMI transaction and says why.
  await charged.getByRole("button", { name: "It was charged" }).click()
  const confirm = page.getByRole("dialog")
  const book = confirm.getByRole("button", {
    name: "It was charged",
    exact: true,
  })
  await confirm.getByLabel("Reason (required)").fill("Found it at NMI")
  await expect(book).toBeDisabled()
  await confirm.getByLabel("NMI transaction id (required)").fill(fx.transaction)
  await book.click()
  await expect(page.getByText("It was charged: 1 done")).toBeVisible()
  await expect(charged).toHaveCount(0)

  // It wasn't charged: no transaction, a reason, and a warning that the
  // customer can pay again.
  await released.getByRole("button", { name: "It wasn't charged" }).click()
  const release = page.getByRole("dialog")
  await expect(release.getByTestId("release-sale-warning")).toContainText(
    "The customer can then pay for this purchase again"
  )
  await expect(release.getByLabel("NMI transaction id (required)")).toHaveCount(
    0
  )
  const free = release.getByRole("button", {
    name: "It wasn't charged",
    exact: true,
  })
  await expect(free).toBeDisabled()
  await release.getByLabel("Reason (required)").fill("NMI shows nothing")
  await free.click()
  await expect(page.getByText("It wasn't charged: 1 done")).toBeVisible()

  // Another unsettled operation's incident offers neither.
  await open(page, `/ops/incidents/${fx.other}`)
  const other = page
    .getByTestId("incident-items")
    .locator(`[data-item="${fx.otherItem}"]`)
  await expect(other).toBeVisible()
  await expect(
    other.getByRole("button", { name: /^It (was|wasn't) charged$/ })
  ).toHaveCount(0)
})

test("console-incident-record-partly-done-names-what-did-not-succeed-and-is-dismissed", async ({
  page,
}) => {
  const fx = await fixture<{
    incident: string
    record: string
    failed: string
  }>(page)
  await open(page, `/ops/incidents/${fx.incident}`)
  const record = page
    .getByTestId("incident-items")
    .locator(`[data-item="${fx.record}"]`)
  // Its work ended with a refund undone: it says so, names that refund, and
  // offers its dismissal, not the approval again.
  await expect(record.locator('[data-item-state="failed"]')).toContainText(
    "its work did not complete. Dismiss it once you have handled it."
  )
  await expect(record.getByTestId("failed-operations")).toContainText(fx.failed)
  await expect(
    record.getByRole("button", { name: "Cancel, delete schedule & refund" })
  ).toHaveCount(0)
  await record.getByRole("button", { name: "Dismiss" }).click()
  const why = page.getByRole("dialog")
  await why.getByRole("textbox").fill("refunded the rest by hand")
  await why.getByRole("button", { name: "Dismiss", exact: true }).click()
  await expect(page.getByText("Record dismissed")).toBeVisible()
})

test("console-incident-record-actions-need-their-own-permission", async ({
  page,
}) => {
  const fx = await fixture<{ incident: string; item: string }>(page)
  const record = page
    .getByTestId("incident-items")
    .locator(`[data-item="${fx.item}"]`)
  // Configuration's manage dismisses a record; approving cancels and refunds,
  // which need customer support's manage too.
  await open(page, `/ops/incidents/${fx.incident}`)
  await expect(
    record.locator('[data-field="refundable_totals"]').first()
  ).toBeVisible()
  await expect(record.getByRole("button", { name: "Dismiss" })).toBeVisible()
  await expect(
    record.getByRole("button", { name: "Cancel, delete schedule & refund" })
  ).toHaveCount(0)
  // Read-only staff see the record and no action.
  await open(page, `/ops/incidents/${fx.incident}`, "reader")
  await expect(
    record.locator('[data-field="refundable_totals"]').first()
  ).toBeVisible()
  await expect(record.getByRole("button")).toHaveCount(0)
  await expect(
    page.getByTestId("incident-controls").getByRole("button")
  ).toHaveCount(0)
})

test("console-refund-retried-after-a-lost-answer-refunds-once", async ({
  page,
}) => {
  const fx = await fixture<{ payment: string }>(page)
  // A lost answer: the refund reaches the server, its answer never the page.
  const keys: string[] = []
  let lose = false
  await page.route(/\/v1\/payments\/[^/]+\/refunds$/, async (route) => {
    keys.push(route.request().headers()["idempotency-key"])
    const answer = await route.fetch()
    if (lose) {
      lose = false
      return route.abort("connectionreset")
    }
    return route.fulfill({ response: answer })
  })
  await open(page, `/payments/${fx.payment}`)
  const dialog = page.getByRole("dialog")
  const start = async () => {
    await page.getByRole("button", { name: "Refund", exact: true }).click()
    await expect(dialog).toBeVisible()
  }
  const send = async (amount: string) => {
    await dialog.getByLabel(/^Amount/).fill(amount)
    await dialog.getByRole("button", { name: `Refund $${amount}` }).click()
  }
  const refund = async (amount: string) => {
    await start()
    await send(amount)
  }
  // answered waits until the page has sent n refunds and the last one's
  // answer, or its loss, is handled: the dialog offers amount again.
  const answered = async (n: number, amount: string) => {
    await expect.poll(() => keys.length).toBe(n)
    await expect(
      dialog.getByRole("button", { name: `Refund $${amount}` })
    ).toBeEnabled()
  }
  const toast = (text: string) =>
    page.locator("[data-sonner-toast]", { hasText: text })

  lose = true
  await refund("1.00")
  await answered(1, "1.00")
  await expect(toast("Couldn't reach the server").first()).toBeVisible()
  // Its dialog stays open; trying again replays the same refund.
  await dialog.getByRole("button", { name: "Refund $1.00" }).click()
  await expect(toast("Refunded")).toBeVisible()
  await expect(dialog).toBeHidden()
  expect(keys).toHaveLength(2)
  expect(keys[1]).toBe(keys[0])

  // Lost, then the page reloaded: the pending key outlives it, so the same
  // refund sent again replays.
  lose = true
  await refund("2.00")
  await answered(3, "2.00")
  expect(keys[2]).not.toBe(keys[0])
  await page.reload()
  await refund("2.00")
  await expect(toast("Refunded")).toBeVisible()
  await expect(dialog).toBeHidden()
  expect(keys).toHaveLength(4)
  expect(keys[3]).toBe(keys[2])

  // Lost again, then edited: the edit goes with the same key, and billing
  // names the refund the key already made; the page says so and reloads
  // instead of refunding again.
  lose = true
  await refund("3.00")
  await answered(5, "3.00")
  await dialog.getByLabel("Reason (optional)").fill("Asked twice")
  await dialog.getByText("Keep granted access").click()
  await dialog.getByRole("button", { name: "Refund $3.00" }).click()
  await expect(toast("This refund was already sent")).toBeVisible()
  await expect(dialog).toBeHidden()
  expect(keys).toHaveLength(6)
  expect(keys[5]).toBe(keys[4])

  // Stripe declines one whose answer is lost; edited, its key is refused
  // again, and the reloaded payment shows nothing went through: the page
  // says so, and trying again is a refund of its own.
  await act(page, "refuse-refunds")
  await start()
  await expect(dialog).toContainText("Up to $4.00 can still be refunded")
  lose = true
  await send("1.00")
  await answered(7, "1.00")
  await dialog.getByLabel("Reason (optional)").fill("Declined, try again")
  await dialog.getByRole("button", { name: "Refund $1.00" }).click()
  await expect(toast("The earlier attempt didn't go through")).toBeVisible()
  await expect(dialog).toBeVisible()
  expect(keys).toHaveLength(8)
  expect(keys[7]).toBe(keys[6])
  await act(page, "allow-refunds")
  await dialog.getByRole("button", { name: "Refund $1.00" }).click()
  await expect(dialog).toBeHidden()
  expect(keys).toHaveLength(9)
  expect(keys[8]).not.toBe(keys[6])

  // A decline answered: nothing was refunded, so trying again is a refund
  // of its own.
  await act(page, "refuse-refunds")
  await refund("2.00")
  await answered(10, "2.00")
  await expect(toast("Code: refund_failed").first()).toBeVisible()
  await act(page, "allow-refunds")
  await dialog.getByRole("button", { name: "Refund $2.00" }).click()
  await expect(dialog).toBeHidden()
  expect(keys).toHaveLength(11)
  expect(keys[9]).not.toBe(keys[8])
  expect(keys[10]).not.toBe(keys[9])
})

test("console-grant-retried-after-a-lost-answer-grants-once", async ({
  page,
}) => {
  const fx = await fixture<{ customer: string }>(page)
  // The first grant reaches the server; its answer never reaches the page.
  const keys: string[] = []
  let lose = true
  await page.route(/\/v1\/entitlement-grants$/, async (route) => {
    if (route.request().method() !== "POST") return route.continue()
    keys.push(route.request().headers()["idempotency-key"])
    const answer = await route.fetch()
    if (lose) {
      lose = false
      return route.abort("connectionreset")
    }
    return route.fulfill({ response: answer })
  })
  await open(page, `/customers/${fx.customer}`)
  const dialog = page.getByRole("dialog")
  const toast = (text: string) =>
    page.locator("[data-sonner-toast]", { hasText: text })
  const grant = async () => {
    await page.getByRole("button", { name: "Grant access" }).click()
    await expect(dialog).toBeVisible()
    await dialog.getByRole("combobox", { name: "Product" }).click()
    await page.getByRole("option", { name: /^Membership/ }).click()
    await dialog
      .getByRole("button", { name: "Grant access", exact: true })
      .click()
  }

  await grant()
  await expect.poll(() => keys.length).toBe(1)
  await expect(toast("Couldn't reach the server").first()).toBeVisible()
  await expect(dialog).toBeVisible()
  // Trying again replays the first grant.
  await dialog
    .getByRole("button", { name: "Grant access", exact: true })
    .click()
  await expect(toast("Product access granted")).toBeVisible()
  await expect(dialog).toBeHidden()
  expect(keys).toHaveLength(2)
  expect(keys[1]).toBe(keys[0])

  // A new grant from a fresh dialog is a grant of its own.
  await grant()
  await expect(dialog).toBeHidden()
  expect(keys).toHaveLength(3)
  expect(keys[2]).not.toBe(keys[0])
})

test("console-refund-still-processing-keeps-its-key", async ({ page }) => {
  const fx = await fixture<{ payment: string }>(page)
  // The first try reaches billing and waits there, behind the payment's
  // refund lock; the page never hears from it.
  const keys: string[] = []
  let detach = false
  let first: Promise<unknown> | undefined
  await page.route(/\/v1\/payments\/[^/]+\/refunds$/, async (route) => {
    const request = route.request()
    keys.push(request.headers()["idempotency-key"])
    if (detach) {
      detach = false
      const headers = Object.fromEntries(
        Object.entries(await request.allHeaders()).filter(
          ([name]) => !["host", "content-length", "connection"].includes(name)
        )
      )
      first = page.request.fetch(request.url(), {
        method: "POST",
        headers,
        data: request.postData() ?? undefined,
        timeout: 0,
      })
      return route.abort("connectionreset")
    }
    return route.fulfill({ response: await route.fetch() })
  })
  await open(page, `/payments/${fx.payment}`)
  const dialog = page.getByRole("dialog")
  const toast = (text: string) =>
    page.locator("[data-sonner-toast]", { hasText: text })
  const refund = dialog.getByRole("button", { name: "Refund $1.00" })

  await act(page, "hold-refunds")
  detach = true
  await page.getByRole("button", { name: "Refund", exact: true }).click()
  await dialog.getByLabel(/^Amount/).fill("1.00")
  await refund.click()
  await expect.poll(() => keys.length).toBe(1)
  await expect(refund).toBeEnabled()
  await act(page, "await-admitted")

  // Edited, the same key goes; billing says the first try may still refund,
  // so the page keeps the key and its dialog and sends no new refund.
  await dialog.getByLabel("Reason (optional)").fill("Asked twice")
  await refund.click()
  await expect(toast("The earlier attempt is still processing")).toBeVisible()
  await expect(dialog).toBeVisible()
  await expect(refund).toBeEnabled()
  expect(keys).toHaveLength(2)
  expect(keys[1]).toBe(keys[0])

  // Once the first try has refunded, asking again says so.
  await act(page, "release-refunds")
  await first
  await refund.click()
  await expect(toast("This refund was already sent")).toBeVisible()
  await expect(dialog).toBeHidden()
  expect(keys).toHaveLength(3)
  expect(keys[2]).toBe(keys[0])
})

test("console-erasure-hold-resolves-for-one-who-also-manages-customers", async ({
  page,
}) => {
  // The second contact erasure waits under the erasure hold, an incident
  // only a person resolves.
  const fx = await fixture<{ hold: string }>(page)
  await open(page, "/ops/incidents")
  await page
    .getByRole("link", {
      name: "Contact erasures over their budget wait",
      exact: true,
    })
    .click()
  await expect(page).toHaveURL(new RegExp(`/console/ops/incidents/${fx.hold}$`))
  const controls = page.getByTestId("incident-controls")
  await expect(controls.getByRole("button", { name: "Dismiss" })).toHaveCount(0)
  await expect(controls.getByRole("button", { name: "Resolve" })).toHaveCount(0)

  await open(page, `/ops/incidents/${fx.hold}`, "opener")
  await expect(controls.getByRole("button", { name: "Acknowledge" })).toBeVisible()
  await expect(controls.getByRole("button", { name: "Resolve" })).toHaveCount(0)

  await open(page, `/ops/incidents/${fx.hold}`, "support")
  await controls.getByRole("button", { name: "Resolve" }).click()
  const reset = page.getByRole("dialog")
  await reset.getByRole("textbox").fill("Reviewed the erasures")
  await reset
    .getByRole("button", { name: "Mark resolved", exact: true })
    .click()
  await expect(page.getByText("Incident resolved")).toBeVisible()
  await expect(controls.getByRole("button", { name: "Resolve" })).toHaveCount(0)
})

test.describe(() => {
  // Fourteen hours ahead of UTC, the subscription's day here is not UTC's.
  const timeZone = "Pacific/Kiritimati"
  test.use({ timezoneId: timeZone })

  test("console-subscription-dates-filter-the-days-the-list-shows", async ({
    page,
  }) => {
    const fx = await fixture<{ started: string }>(page)
    const started = new Date(fx.started)
    const day = (offset: number) =>
      new Intl.DateTimeFormat("en-CA", { timeZone }).format(
        new Date(started.getTime() + offset * 86_400_000)
      )
    const rows = page.locator("tbody tr")
    // The day it started, from and to, finds it, on the day the list shows.
    await open(
      page,
      `/subscriptions?started_after=${day(0)}&started_before=${day(0)}`
    )
    await expect(rows).toHaveCount(1)
    await expect(rows.first()).toContainText(
      started.toLocaleDateString("en-US", { dateStyle: "medium", timeZone })
    )
    // The day before and the day after do not.
    for (const offset of [-1, 1]) {
      await open(
        page,
        `/subscriptions?started_after=${day(offset)}&started_before=${day(offset)}`
      )
      await expect(page.getByText("No subscriptions match.")).toBeVisible()
    }
  })
})

test("console-shared-cards-name-each-account-on-a-card", async ({ page }) => {
  type Person = { id: string; email: string }
  const fx = await fixture<{
    ann: Person
    ben: Person
    cat: Person
    eve: Person
  }>(page)
  // Customers › Shared cards: one group per card two subscribed customers
  // hold, newest first; a card no one shares is absent.
  await open(page, "/customers/shared-cards")
  await expect(page.getByRole("heading", { level: 1 })).toHaveText(
    "Shared cards"
  )
  const groups = page.locator("[data-shared-card]")
  await expect(groups).toHaveCount(2)
  await expect(groups.first()).toHaveAttribute("data-shared-card", "4242")
  await expect(page.locator('[data-shared-card="4444"]')).toHaveCount(0)
  const shared = page.locator('[data-shared-card="4242"]')
  await expect(shared).toContainText("••••4242")
  await expect(shared).toContainText("12/2035")
  await expect(shared.locator("tbody tr")).toHaveCount(2)
  await expect(
    shared.locator(`tr[data-customer="${fx.ben.id}"]`)
  ).toContainText("NMI membership")
  // Each customer links to its page, which notes the card's other account.
  await shared
    .locator(`tr[data-customer="${fx.ann.id}"]`)
    .getByRole("link", { name: fx.ann.email })
    .click()
  await expect(page).toHaveURL(new RegExp(`/customers/${fx.ann.id}$`))
  await expect(page.getByRole("heading", { level: 1 })).toHaveText(fx.ann.email)
  const note = page.getByTestId("shared-card-note")
  await expect(note).toContainText("••••4242")
  await note.getByRole("link", { name: fx.ben.email }).click()
  await expect(page.getByRole("heading", { level: 1 })).toHaveText(fx.ben.email)
  await expect(page.getByTestId("shared-card-note")).toContainText(fx.ann.email)
  // Cat shares a card too; Eve's is hers alone.
  await open(page, `/customers/${fx.cat.id}`)
  await expect(page.getByRole("heading", { level: 1 })).toHaveText(fx.cat.email)
  await expect(page.getByTestId("shared-card-note")).toContainText("••••1881")
  await open(page, `/customers/${fx.eve.id}`)
  await expect(page.getByRole("heading", { level: 1 })).toHaveText(fx.eve.email)
  await expect(page.getByTestId("shared-card-note")).toHaveCount(0)
})

test("console-checkout-is-separate-from-invoices", async ({ page }) => {
  const fx = await fixture<{ checkoutID: string; description: string }>(page)
  await open(page, "/checkout-sessions")
  await expect(
    page.getByRole("heading", { name: "Checkout sessions" })
  ).toBeVisible()
  const checkout = page.getByRole("link", { name: fx.description, exact: true })
  await checkout.click()
  await expect(page).toHaveURL(
    new RegExp(`/checkout-sessions/${fx.checkoutID}$`)
  )
  await expect(
    page.getByRole("heading", { name: fx.description })
  ).toBeVisible()
  await expect(page.getByText("Expires", { exact: true })).toBeVisible()
  await expect(
    page.getByRole("link", { name: "View paid invoice" })
  ).toHaveCount(0)
})

// The Incidents page: a list filtered in its URL, each incident's page with
// its records, and what a person does there.
test("console-incidents-filter-by-state-severity-type-and-need", async ({
  page,
}) => {
  const fx = await fixture<{
    config: string
    repairing: string
    messages: string
    resolved: string
    snoozed: string
  }>(page)
  const row = (id: string) => page.locator(`tr[data-incident="${id}"]`)
  const state = page.getByRole("group", { name: "State" })
  await open(page, "/ops/incidents")
  // The open ones: the resolved one is not listed.
  for (const id of [fx.config, fx.repairing, fx.messages])
    await expect(row(id)).toBeVisible()
  await expect(row(fx.resolved)).toHaveCount(0)
  await expect(row(fx.repairing)).toContainText("Repairing")
  await expect(row(fx.config)).toContainText("Needs a person")
  // Needs a person leaves out the one OpenRails is repairing.
  await page.getByRole("button", { name: "Needs a person" }).click()
  await expect(page).toHaveURL(/needs_person=1/)
  await expect(row(fx.repairing)).toHaveCount(0)
  await expect(row(fx.config)).toBeVisible()
  // Not acknowledged leaves out the one a person took, as the bell does.
  const unacknowledged = page.getByRole("button", { name: "Not acknowledged" })
  await unacknowledged.click()
  await expect(page).toHaveURL(/acknowledged=0/)
  await expect(row(fx.messages)).toHaveCount(0)
  await expect(row(fx.config)).toBeVisible()
  await unacknowledged.click()
  // Severity narrows it to the medium one.
  await page.getByLabel("Severity").selectOption("medium")
  await expect(row(fx.config)).toHaveCount(0)
  await expect(row(fx.messages)).toBeVisible()
  // Type takes one type, or a prefix ending in ".*".
  await page.getByLabel("Severity").selectOption("")
  await page.getByRole("button", { name: "Needs a person" }).click()
  await page.getByLabel("Type").fill("operation.*")
  await page.getByLabel("Type").press("Enter")
  await expect(row(fx.repairing)).toBeVisible()
  await expect(row(fx.config)).toHaveCount(0)
  await expect(row(fx.messages)).toHaveCount(0)
  // Resolved lists the closed one; a reload keeps the filters.
  await page.getByLabel("Type").fill("")
  await page.getByLabel("Type").press("Enter")
  await state.getByRole("button", { name: "Resolved" }).click()
  await expect(row(fx.resolved)).toBeVisible()
  await expect(row(fx.config)).toHaveCount(0)
  // One snoozed when it closed is listed too, snoozed no more.
  await expect(row(fx.snoozed)).toBeVisible()
  await expect(row(fx.snoozed)).not.toContainText("Snoozed until")
  await page.reload()
  await expect(row(fx.resolved)).toBeVisible()
  await expect(state.getByRole("button", { name: "Resolved" })).toHaveAttribute(
    "aria-pressed",
    "true"
  )
  // A row opens its incident's page.
  await row(fx.resolved).click()
  await expect(page).toHaveURL(
    new RegExp(`/console/ops/incidents/${fx.resolved}$`)
  )
  await expect(page.getByRole("heading", { level: 1 })).toHaveText(
    "Provider event the ledger could not book"
  )
})

test("console-incident-page-shows-what-was-seen-and-is-acknowledged-and-snoozed", async ({
  page,
}) => {
  const fx = await fixture<{ incident: string; items: string[] }>(page)
  // A notice's link opens the incident's page.
  await open(page, `/ops/incidents/${fx.incident}`)
  await expect(page.getByRole("heading", { level: 1 })).toHaveText(
    "Renewals not billing"
  )
  await expect(page.getByTestId("incident-fix")).not.toBeEmpty()
  // What OpenRails saw, and each record with what it was seen with: an
  // amount beside its currency as money, a subscription as its page.
  const evidence = page.getByTestId("incident-evidence")
  await expect(evidence.locator('[data-field="refused"]')).toHaveText("2")
  // Each amount in its own currency: beside it, its object's, the enclosing.
  await expect(
    evidence.locator(':scope > dl > dd[data-field="amount"]')
  ).toHaveText("$1.00")
  await expect(evidence.locator('[data-field="expected_amount"]')).toHaveText(
    "€2.00"
  )
  await expect(
    evidence.locator('[data-field="lines"] [data-field="amount"]')
  ).toHaveText("$0.50")
  const items = page.getByTestId("incident-items")
  for (const key of fx.items)
    await expect(items.locator(`[data-item="${key}"]`)).toBeVisible()
  const first = items.locator(`[data-item="${fx.items[0]}"]`)
  await expect(first.locator('[data-field="amount"]')).toHaveText("$15.00")
  await expect(
    first.locator(`[data-field="subscription_id"] a`)
  ).toHaveAttribute("href", /\/console\/subscriptions\/sub_/)
  // Acknowledged, it says so and is not offered again.
  const controls = page.getByTestId("incident-controls")
  await controls.getByRole("button", { name: "Acknowledge" }).click()
  await expect(
    page.getByText("Acknowledged", { exact: true }).first()
  ).toBeVisible()
  await expect(
    controls.getByRole("button", { name: "Acknowledge" })
  ).toHaveCount(0)
  // Snoozed for a day, then woken.
  await controls.getByRole("button", { name: "Snooze a day" }).click()
  await expect(page.getByText("Snoozed for a day")).toBeVisible()
  await controls.getByRole("button", { name: "Wake" }).click()
  await expect(page.getByText("Woken")).toBeVisible()
  await expect(
    controls.getByRole("button", { name: "Snooze a day" })
  ).toBeVisible()
  // An incident that is not there says so, once.
  await open(page, "/ops/incidents/inc_00000000-0000-7000-8000-000000000000")
  await expect(page.getByRole("heading", { level: 1 })).toHaveText(
    "Incident not found"
  )
})

test("console-hold-releases-the-count-it-holds", async ({ page }) => {
  const fx = await fixture<{ hold: string; operations: number }>(page)
  await open(page, `/ops/incidents/${fx.hold}`)
  const controls = page.getByTestId("incident-controls")
  // A hold lifts when its cause clears; it is neither dismissed nor resolved.
  for (const name of ["Dismiss", "Resolve"])
    await expect(controls.getByRole("button", { name })).toHaveCount(0)
  // Releasing says how many it releases, and asks why.
  await controls.getByRole("button", { name: "Release what it holds" }).click()
  const release = page.getByRole("dialog")
  await expect(release.getByTestId("held-count")).toHaveText(
    `It holds ${fx.operations} operations.`
  )
  const confirm = release.getByRole("button", {
    name: "Release what it holds",
    exact: true,
  })
  await expect(confirm).toBeDisabled()
  await release.getByRole("textbox").fill("reviewed: they renew")
  await confirm.click()
  await expect(
    page.getByText(`Release what it holds: ${fx.operations} done`)
  ).toBeVisible()
})

test("console-hold-discards-the-count-it-holds", async ({ page }) => {
  const fx = await fixture<{ hold: string; operations: number }>(page)
  await open(page, `/ops/incidents/${fx.hold}`)
  const controls = page.getByTestId("incident-controls")
  // Discarding says how many it holds, and asks why.
  await controls.getByRole("button", { name: "Discard what it holds" }).click()
  const discard = page.getByRole("dialog")
  await expect(discard).toContainText("a renewal or a bill's payment is owed")
  await expect(discard.getByTestId("held-count")).toHaveText(
    `It holds ${fx.operations} operations.`
  )
  const confirm = discard.getByRole("button", {
    name: "Discard what it holds",
    exact: true,
  })
  await expect(confirm).toBeDisabled()
  await discard.getByRole("textbox").fill("legacy schedule")
  await confirm.click()
  // The renewals are owed: only the recovery is discarded.
  await expect(
    page.getByText("Discard what it holds: 1 done, 2 skipped")
  ).toBeVisible()
})

test("console-incident-dismissed-with-a-reason", async ({ page }) => {
  const fx = await fixture<{ incident: string; single: string }>(page)
  const controls = page.getByTestId("incident-controls")
  // One open record is dismissed as that record, not as the incident.
  await open(page, `/ops/incidents/${fx.single}`)
  await expect(
    page.getByTestId("incident-items").getByRole("button", { name: "Dismiss" })
  ).toBeVisible()
  await expect(controls.getByRole("button", { name: "Dismiss" })).toHaveCount(0)
  await open(page, `/ops/incidents/${fx.incident}`)
  await controls.getByRole("button", { name: "Dismiss" }).click()
  const why = page.getByRole("dialog")
  await expect(why).toContainText(
    "It is told no more, and resolves when its records clear."
  )
  const dismiss = why.getByRole("button", { name: "Dismiss", exact: true })
  // A dismissal says why.
  await expect(dismiss).toBeDisabled()
  await why.getByRole("textbox").fill("   ")
  await expect(dismiss).toBeDisabled()
  await why.getByRole("textbox").fill("Expected during the migration")
  await dismiss.click()
  await expect(page.getByText("Incident dismissed")).toBeVisible()
  await expect(page.getByText("Expected during the migration")).toBeVisible()
  await expect(controls.getByRole("button", { name: "Dismiss" })).toHaveCount(0)
  // Dismissed, it leaves the open list and is listed as dismissed.
  await open(page, "/ops/incidents")
  await expect(page.locator(`tr[data-incident="${fx.incident}"]`)).toHaveCount(
    0
  )
  await open(page, "/ops/incidents?status=dismissed")
  await expect(page.locator(`tr[data-incident="${fx.incident}"]`)).toBeVisible()
})

test("console-deployment-incidents-are-roots-alone", async ({ page }) => {
  const fx = await fixture<{ deployment: string; merchant: string }>(page)
  const controls = page.getByTestId("incident-controls")
  const row = (id: string) => page.locator(`tr[data-incident="${id}"]`)
  // A root operator switches to the deployment's own incidents.
  await open(page, "/ops/incidents", "root")
  const scope = page.getByRole("group", { name: "Scope" })
  await expect(row(fx.merchant)).toBeVisible()
  await expect(row(fx.deployment)).toHaveCount(0)
  await scope.getByRole("button", { name: "Deployment" }).click()
  await expect(page).toHaveURL(/scope=deployment/)
  await expect(row(fx.deployment)).toBeVisible()
  await expect(row(fx.merchant)).toHaveCount(0)
  // Its page says whose it is; root manages it.
  await row(fx.deployment).click()
  await expect(page.getByRole("heading", { level: 1 })).toHaveText(
    "Replicas disagree"
  )
  await expect(
    controls.getByRole("button", { name: "Acknowledge" })
  ).toBeVisible()
  await expect(
    page.getByText("Deployment", { exact: true }).first()
  ).toBeVisible()
  await expect(page.getByRole("link", { name: "← Incidents" })).toHaveAttribute(
    "href",
    /scope=deployment/
  )
  // A root reader reads it and is offered nothing to do, though the
  // merchant's configuration is theirs to manage.
  await open(page, `/ops/incidents/${fx.deployment}`, "reader")
  await expect(page.getByRole("heading", { level: 1 })).toHaveText(
    "Replicas disagree"
  )
  await expect(controls.getByRole("button")).toHaveCount(0)
  await open(page, `/ops/incidents/${fx.merchant}`, "reader")
  await expect(
    controls.getByRole("button", { name: "Acknowledge" })
  ).toBeVisible()
  // A merchant's staff have no scope to switch, and the deployment's
  // incident is not theirs to open.
  await open(page, "/ops/incidents?scope=deployment")
  await expect(page.getByRole("group", { name: "Scope" })).toHaveCount(0)
  await expect(row(fx.merchant)).toBeVisible()
  await expect(row(fx.deployment)).toHaveCount(0)
  await open(page, `/ops/incidents/${fx.deployment}`)
  await expect(page.getByRole("heading", { level: 1 })).toHaveText(
    "Incident not found"
  )
})

test("console-offers-resolve-only-where-a-hold-reset-works", async ({
  page,
}) => {
  const fx = await fixture<{ deployment: string; erasures: string }>(page)
  const controls = page.getByTestId("incident-controls")
  const acknowledge = controls.getByRole("button", { name: "Acknowledge" })
  const resolve = controls.getByRole("button", { name: "Resolve" })

  await open(page, `/ops/incidents/${fx.erasures}`, "configOnly")
  await expect(acknowledge).toBeVisible()
  await expect(resolve).toHaveCount(0)

  await open(page, `/ops/incidents/${fx.deployment}`, "rootManager")
  await expect(acknowledge).toBeVisible()
  await expect(resolve).toHaveCount(0)
  await open(page, `/ops/incidents/${fx.erasures}`, "rootManager")
  await expect(acknowledge).toBeVisible()
  await expect(resolve).toHaveCount(0)

  await open(page, `/ops/incidents/${fx.deployment}`, "unlocker")
  await expect(resolve).toBeVisible()
  await open(page, `/ops/incidents/${fx.erasures}`, "unlocker")
  await expect(resolve).toBeVisible()
})
