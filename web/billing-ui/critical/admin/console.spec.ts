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

test("console-pull-link-map-apply-lands-once", async ({ page }) => {
  const fx = await fixture<{ carol: string; vault: string; gold: string }>(page)
  await open(page, "/ops/imports")
  await expect(page.getByText("No PSP has been pulled yet.")).toBeVisible()
  await page.getByRole("button", { name: "Pull", exact: true }).click()
  await page
    .getByRole("dialog")
    .getByRole("button", { name: "Pull", exact: true })
    .click()
  await expect(page.getByText("Pull started")).toBeVisible()
  await expect(page.getByRole("heading", { level: 1 })).toContainText(
    "Import of nmi"
  )
  const detail = page.url()
  await open(page, "/ops/imports")
  const row = page.locator("tr[data-import]")
  await expect(row).toHaveCount(1)
  await expect(row).toContainText("Pulling")
  await expect(row).toContainText("Reading catalog and roster")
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

  await open(page, "/ops/provider-prices")
  await expect(page.locator('tr[data-ref="gold"]')).toHaveCount(0)
  const silver = page.locator('tr[data-ref="silver"]')
  await expect(silver).toContainText("10.00 USD / 30 d")
  await silver.getByRole("button", { name: "Map to product" }).click()
  const map = page.getByRole("dialog")
  await expect(map.getByTestId("map-terms")).toHaveText("10.00 USD / 30 d")
  await map.getByLabel("Product").selectOption({ label: "Silver (silver)" })
  await expect(map.getByTestId("map-entitlements")).toContainText(
    "member:silver"
  )
  await expect(map.getByLabel("Price key")).toHaveValue("nmi-silver")
  await expect(
    map.getByLabel("Offer as a tier-change target")
  ).not.toBeChecked()
  await map.getByRole("button", { name: "Map", exact: true }).click()
  await expect(page.getByText("Price mapped")).toBeVisible()
  await expect(silver).toHaveCount(0)

  await page.goto(detail)
  await expect(page.locator('tr[data-ref="silver"]')).not.toContainText(
    "Unmapped"
  )
  await page.getByRole("button", { name: "Apply", exact: true }).click()
  await confirmTyped(page, "nmi", "Apply")
  await expect(cell(page, "subscription", "imported")).toHaveText("3")
  await expect(cell(page, "subscription", "unmatched")).toHaveText("0")
  await page.getByRole("button", { name: "Apply again" }).click()
  await confirmTyped(page, "nmi", "Apply again")
  await expect(cell(page, "subscription", "imported")).toHaveText("3")

  // Verify reads the provider price's terms at NMI again.
  await open(page, `/catalog/prices/${encodeURIComponent(fx.gold)}`)
  await page.getByRole("button", { name: "Verify", exact: true }).click()
  await expect(page.getByText("in_sync", { exact: true })).toBeVisible()
})

test("console-mapping-upload-and-ccbill-price", async ({ page }) => {
  const fx = await fixture<{ csv: string; blocked: string; picked: string }>(
    page
  )
  await open(page, "/ops/imports")
  await page.getByRole("button", { name: "Upload mappings" }).click()
  const upload = page.getByRole("dialog")
  await upload.getByLabel("Mappings file").setInputFiles({
    name: "mappings.csv",
    mimeType: "text/csv",
    buffer: Buffer.from(fx.csv),
  })
  await expect(upload).toContainText("149 to set, 1 to delete, in 2 requests.")
  await upload.getByRole("button", { name: "Upload", exact: true }).click()
  await expect(upload).toContainText("Mappings set: 149, deleted: 1")
  await upload.getByRole("button", { name: "Re-link" }).click()
  await expect(page.getByText("Re-link requested")).toBeVisible()
  await page.keyboard.press("Escape")

  await page.locator("tr[data-import]").getByRole("link").click()
  const detail = page.url()
  await expect(cell(page, "subscription", "linked")).toHaveText("2")
  await expect(cell(page, "subscription", "unmatched")).toHaveText("1")
  await cell(page, "subscription", "linked").getByRole("link").click()
  const linked = page.locator("tbody tr")
  await expect(linked).toHaveCount(2)
  for (const row of await linked.all())
    await expect(row).toContainText("via rule:1")

  await page.goto(detail)
  await page.getByRole("button", { name: "Apply", exact: true }).click()
  await confirmTyped(page, "ccbill", "Apply")
  await expect(cell(page, "subscription", "blocked")).toHaveText("1")
  await expect(cell(page, "subscription", "imported")).toHaveText("1")
  await cell(page, "subscription", "blocked").getByRole("link").click()
  const blocked = page.locator(`tr[data-ref="${fx.blocked}"]`)
  await expect(blocked).toContainText("2 match")
  await blocked.getByRole("button", { name: "Set price" }).click()
  const pick = page.getByRole("dialog")
  await pick.getByLabel("Provider price").selectOption(fx.picked)
  await pick.getByRole("button", { name: "Set price", exact: true }).click()
  await expect(page.getByText("Price saved: re-linking")).toBeVisible()
  await expect(blocked).toHaveCount(0)

  // A re-link returns the import to pulled: it applies again as Apply.
  await page.goto(detail)
  await page.getByRole("button", { name: "Apply", exact: true }).click()
  await confirmTyped(page, "ccbill", "Apply")
  await expect(cell(page, "subscription", "imported")).toHaveText("2")
  await expect(cell(page, "subscription", "unmatched")).toHaveText("1")
})

test("console-parked-signup-lands-after-mapping", async ({ page }) => {
  const fx = await fixture<{ subscription: string; finding: string }>(page)
  await open(page, `/ops?finding=${fx.finding}`)
  const finding = page.locator("tr", { hasText: "catalog.price.unmapped" })
  await expect(
    finding.getByRole("link", { name: "Provider prices" })
  ).toBeVisible()
  await expect(finding.getByRole("button", { name: "Resolve" })).toHaveCount(0)

  await open(page, "/ops/parked")
  const park = page.locator(`tr[data-ref="${fx.subscription}"]`)
  await expect(park).toContainText("price_unmapped")
  await expect(park).toContainText("price_gold")
  await park.getByRole("button", { name: "Map to product" }).click()
  const map = page.getByRole("dialog")
  await expect(map.getByTestId("map-terms")).toHaveText(/^15\.00 usd \/ 1 mo$/i)
  await map.getByLabel("Product").selectOption({ label: "gold (gold)" })
  await map.getByRole("button", { name: "Map", exact: true }).click()
  await expect(page.getByText("Price mapped")).toBeVisible()
  // Mapping wakes the parked subscription's converge; run it now.
  await act(page, "settle")
  await page.getByLabel("Show released").check()
  await expect(park).toContainText("Landed")
  await expect(park.getByRole("link")).toBeVisible()
  // Stripe bills it and keeps the card: staff are offered no card change.
  const landed = await park.getByRole("link").getAttribute("href")
  await open(page, landed!.replace(/^\/console/, ""), "owner")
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
  await open(page, "/")
  await page.addStyleTag({
    content: "#app { max-width: 1230px; margin: auto }",
  })
  for (const section of [
    "Revenue and cash",
    "Recurring",
    "Retention",
    "Payment health",
  ])
    await expect(page.getByRole("heading", { name: section })).toBeVisible()
  await expect(page.locator('[data-widget="cohort-retention"]')).toBeVisible()
  // The overview leads with the renewals it expects and the chain from MRR
  // that reaches them, then churn by its two causes.
  const forecast = page.locator('[data-widget="kpi-expected-renewals"]')
  await expect(forecast.locator("[data-chain]")).toContainText(
    /^MRR .+ → .+ after scheduled cancels \(CMRR\) → .+ due by .+ → .+ after expected cancels \(.+\) and failed payments \(.+\)$/
  )
  await expect(forecast.locator("[data-period]")).toBeVisible()
  for (const tile of ["kpi-voluntary-churn", "kpi-involuntary-churn"])
    await expect(page.locator(`[data-widget="${tile}"]`)).toBeVisible()
  await expect(page.locator('[data-widget="kpi-mrr"]')).toHaveCount(0)
  await expect(
    page
      .locator('[data-widget="cash-by-psp"]')
      .getByText("stripe", { exact: true })
  ).toBeVisible()
  const health = page
    .locator('[data-widget="attempts-by-psp"]')
    .getByRole("table")
  await expect(health.getByRole("columnheader").first()).toHaveText("PSP")
  await expect(health.getByRole("cell").first()).toHaveText("stripe")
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

  // Customer controls find the customer by name and offer its currencies.
  await open(page, "/settings?tab=customer-controls")
  await page.getByPlaceholder("Customer email, ref, or id").fill(fx.who)
  await page.getByRole("button", { name: "Search", exact: true }).click()
  await expect(page.getByRole("combobox", { name: "Currency" })).toContainText(
    "USD"
  )
  await page.getByRole("button", { name: "Look up" }).click()
  await expect(page.getByText("Credit and trust")).toBeVisible()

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
    "Canceled"
  )
  for (const name of ["Change subscription", "Change payment method"])
    await expect(page.getByRole("button", { name })).toHaveCount(0)

  await open(page, "/ops")
  // At 1440, in the 1230px column a host mounts it in, the findings table
  // fits: a long recommendation leaves Resolve on screen, not scrolled off.
  await page.setViewportSize({ width: 1440, height: 900 })
  await page.addStyleTag({
    content: "#app { max-width: 1230px; margin: auto }",
  })
  await expect(
    page
      .getByRole("row", { name: /accounts\/nmi\/0000000/ })
      .getByRole("button", { name: "Resolve" })
  ).toBeInViewport({ ratio: 1 })
  await page.getByRole("button", { name: "Clear hold" }).click()
  const clear = page.getByRole("dialog")
  await clear.getByLabel("Reason (required)").fill("Reviewed the revokes")
  await clear.getByRole("button", { name: "Clear hold" }).click()
  await expect(page.getByText("Hold cleared")).toBeVisible()
  await expect(page.getByText("Holds on refunds and cancels")).toHaveCount(0)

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
  await open(page, "/ops/imports", "reader")
  await expect(
    page.locator(`tr[data-import="${fx.stripeImport}"]`)
  ).toContainText("Failed")
  await expect(page.getByRole("button", { name: "Pull" })).toHaveCount(0)
  await expect(
    page.getByRole("button", { name: "Upload mappings" })
  ).toHaveCount(0)

  await open(page, `/ops/imports/${fx.stripeImport}`, "reader")
  const failure = page.getByRole("alert")
  await expect(failure).toContainText("psp_credentials_rejected")
  await expect(
    failure.getByRole("link", { name: "Settings › PSPs" })
  ).toHaveAttribute("href", "/console/settings?tab=psps")
  await expect(page.locator("tr[data-kind] a")).toHaveCount(0)
  await expect(page.getByRole("button", { name: /Apply|Re-link/ })).toHaveCount(
    0
  )
  await open(page, `/ops/imports/${fx.stripeImport}/records`, "reader")
  await expect(page.getByText("No records in this state.")).toBeVisible()

  await open(page, `/ops/imports/${fx.nmiImport}`, "reader")
  await expect(page.locator('tr[data-ref="gold"]')).toContainText("Unmapped")
  for (const name of ["Map to product", "Apply", "Re-link"])
    await expect(page.getByRole("button", { name, exact: true })).toHaveCount(0)
  await open(
    page,
    `/ops/imports/${fx.nmiImport}/records?state=linked`,
    "reader"
  )
  await expect(page.locator("tbody tr").first()).toContainText("via ")
  await expect(
    page.getByRole("button", { name: "Link to customer" })
  ).toHaveCount(0)

  await open(page, "/ops/provider-prices", "reader")
  await page.getByLabel("PSP").selectOption({ label: "nmi (nmi)" })
  await expect(page.locator('tr[data-ref="gold"]')).toBeVisible()
  await expect(
    page.getByRole("button", { name: "Map to product" })
  ).toHaveCount(0)
  await expect(page.getByRole("button", { name: "Dismiss" })).toHaveCount(0)
  await open(page, "/ops/parked", "reader")
  await expect(page.getByText("Nothing is parked.")).toBeVisible()

  // Configuration without catalog manage: Map is there, disabled, naming
  // the permission it needs.
  await open(page, "/ops/provider-prices", "config")
  await page.getByLabel("PSP").selectOption({ label: "nmi (nmi)" })
  await expect(page.getByRole("note")).toContainText("merchant:catalog:manage")
  const map = page
    .locator('tr[data-ref="gold"]')
    .getByRole("button", { name: "Map to product" })
  await expect(map).toBeDisabled()
  await expect(map).toHaveAttribute("title", "Needs merchant:catalog:manage")
  await open(page, "/ops/imports", "config")
  await expect(
    page.getByRole("button", { name: "Pull", exact: true })
  ).toBeVisible()
})

test("console-proposals-group-approve-held-dismiss", async ({
  page,
  context,
}) => {
  await open(page, "/ops/imports")
  await page.getByRole("button", { name: "Pull", exact: true }).click()
  const pull = page.getByRole("dialog")
  await pull.getByLabel("History since").selectOption({ label: "Full history" })
  await pull.getByRole("button", { name: "Pull", exact: true }).click()
  await expect(page.getByTestId("import-progress")).toContainText(
    "Pulled: ready to apply"
  )
  const counts = page.getByTestId("import-proposals")
  await expect(counts).toContainText(
    "5 open proposals (4 corrections Apply approves)"
  )
  const detail = page.url()

  // A pull's proposals are reviewed in the inbox, never resolved as findings.
  await open(page, "/ops")
  const pulls = page.locator("tr", { hasText: "pull." })
  await expect(pulls).toHaveCount(5)
  await expect(pulls.getByRole("link", { name: "Review" })).toHaveCount(5)
  await expect(pulls.getByRole("button", { name: "Resolve" })).toHaveCount(0)

  // The pull supersedes the first import: it says so and offers nothing.
  const fx = await fixture<{ first: string }>(page)
  await open(page, `/ops/imports/${fx.first}`)
  await expect(page.getByTestId("superseded")).toContainText(
    "A newer import of this PSP supersedes this one"
  )
  await expect(
    page.getByRole("button", { name: "Apply again", exact: true })
  ).toBeDisabled()
  await expect(
    page.getByRole("button", { name: "Re-link", exact: true })
  ).toBeDisabled()
  await page.getByTestId("superseded").getByRole("link").click()
  await expect(page).toHaveURL(detail)

  await page.getByRole("button", { name: "Apply", exact: true }).click()
  await confirmTyped(page, "nmi", "Apply")
  await expect(counts).toContainText("1 open proposals")
  await expect(counts).toContainText("· 2 approved")
  await counts.getByRole("link").click()
  const group = page.locator("section[data-group]")
  await expect(group).toHaveCount(1)
  await expect(group).toContainText(
    "nmi · 1 subscriptions ended at the provider"
  )
  await expect(group).toContainText("ends access")
  const inbox = page.url()
  // Another person's view, loaded before this one decides.
  const stale = await context.newPage()
  await stale.goto(inbox)
  await expect(stale.locator("tr[data-proposal]")).toHaveCount(1)

  const row = page.locator("tr[data-proposal]")
  await row.getByRole("checkbox").check()
  await page.getByRole("button", { name: "Approve 1" }).click()
  const approve = page.getByRole("dialog")
  const confirm = approve.getByRole("button", { name: "Approve", exact: true })
  await expect(confirm).toBeDisabled()
  await approve.getByLabel("Type 1 to confirm").fill("1")
  await confirm.click()
  await expect(row.getByTestId("outcome")).toContainText("held")
  await expect(row.getByTestId("outcome")).toContainText(
    "destructive_actions_held"
  )

  await page.getByRole("button", { name: "Reload" }).click()
  await row.getByRole("checkbox").check()
  await page.getByRole("button", { name: "Dismiss 1" }).click()
  const dismiss = page.getByRole("dialog")
  const confirmDismiss = dismiss.getByRole("button", {
    name: "Dismiss",
    exact: true,
  })
  await expect(confirmDismiss).toBeDisabled()
  await dismiss.getByLabel("Notes (required)").fill("kept: the member paid us")
  await confirmDismiss.click()
  await expect(row.getByTestId("outcome")).toContainText("Dismissed")

  const late = stale.locator("tr[data-proposal]")
  await late.getByRole("checkbox").check()
  await stale.getByRole("button", { name: "Approve 1" }).click()
  await stale.getByRole("dialog").getByLabel("Type 1 to confirm").fill("1")
  await stale
    .getByRole("dialog")
    .getByRole("button", { name: "Approve", exact: true })
    .click()
  await expect(late.getByTestId("outcome")).toContainText("Already resolved")
  await stale.close()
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
  await expect(page).toHaveURL(/\/console\/settings\?tab=psps$/)
  await expect(page.getByText("No PSPs configured.")).toBeVisible()

  // A PSP is armed (as another staff member adds one): the step is gone.
  await act(page, "arm")
  const listed = page.waitForResponse(
    (r) => r.url().includes("/v1/merchant/psps") && r.ok()
  )
  await open(page, "/")
  await listed
  await expect(
    page.getByRole("heading", { name: "Dashboard", level: 1 })
  ).toBeVisible()
  // Settled on the armed list, the overview shows no step.
  await page.waitForLoadState("networkidle")
  await expect(setup).toHaveCount(0)
  await open(page, "/settings?tab=psps")
  await expect(page.locator("tbody tr", { hasText: "acct_e2e" })).toContainText(
    "active"
  )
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
  await expect(page.locator("[data-as-of]").first()).toContainText("As of ")
  await expect(page.getByText(/Incomplete/)).toHaveCount(0)
  await note.click()
  const psp = page.locator('[data-psp="nmi"]')
  await expect(psp).toContainText(": data through ")
  await expect(psp).toContainText("imported, not connected")
  await expect(psp).toContainText("MRR awaiting nmi")
  await expect(page.locator('[data-psp="live"]')).toHaveCount(0)
})
