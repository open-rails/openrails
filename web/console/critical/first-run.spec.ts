import { createHmac } from "node:crypto"
import { expect, test, type Page, type TestInfo } from "@playwright/test"

// A fresh server's first run, from the setup link it logged
// (OPENRAILS_SETUP_LINK); the Go test asserts what landed.

const password = "Authtest-password-1"

// An authenticator app: RFC 6238 over the setup key enrollment issued.
function totp(secret: string, at = Date.now()) {
  const alphabet = "ABCDEFGHIJKLMNOPQRSTUVWXYZ234567"
  const bytes: number[] = []
  let word = 0
  let bits = 0
  for (const symbol of secret.replace(/=+$/, "").toUpperCase()) {
    word = (word << 5) | alphabet.indexOf(symbol)
    bits += 5
    if (bits >= 8) {
      bits -= 8
      bytes.push((word >>> bits) & 255)
      word &= (1 << bits) - 1
    }
  }
  const counter = Buffer.alloc(8)
  counter.writeBigUInt64BE(BigInt(Math.floor(at / 30_000)))
  const digest = createHmac("sha1", Buffer.from(bytes)).update(counter).digest()
  return String(
    (digest.readUInt32BE(digest[19] & 15) & 0x7fffffff) % 1_000_000
  ).padStart(6, "0")
}

// The first run's owner: the setup link creates them and they enroll a second
// factor, reaching the step that names the first merchant.
async function ownerSetup(page: Page) {
  const link = process.env.OPENRAILS_SETUP_LINK
  expect(link, "the Go test passes the setup link").toBeTruthy()

  // 1. The setup link creates the owner, who enrolls a second factor.
  await page.goto(link!)
  await expect(page.getByText("Set up the owner account")).toBeVisible()
  await page.getByLabel("Email").fill("owner@critical.invalid")
  await page.getByLabel("Username").fill("owner")
  await page.getByLabel("Password", { exact: true }).fill(password)
  await page.getByLabel("Confirm password").fill(password)
  await page.getByRole("button", { name: "Create owner account" }).click()
  const enrollment = page.waitForResponse(
    (r) =>
      r.url().endsWith("/auth/v1/me/2fa/setup") &&
      r.request().method() === "POST"
  )
  await page.getByRole("button", { name: "Set up authenticator" }).click()
  const { secret } = (await (await enrollment).json()) as { secret: string }
  const configuration = page.waitForResponse((r) =>
    r.url().endsWith("/v1/config")
  )
  await page.getByLabel("Verification code").fill(totp(secret))
  const merchantStep = page.getByRole("heading", {
    name: "Name your first merchant",
  })
  const backupCodes = page.getByRole("button", {
    name: /saved my backup codes/,
  })
  await expect(merchantStep.or(backupCodes)).toBeVisible()
  if (await backupCodes.isVisible()) await backupCodes.click()
  await expect(merchantStep).toBeVisible()
  return { merchantStep, configuration }
}

// The first run: the setup link's owner names the first merchant and lands
// on its overview.
async function firstRun(page: Page, info: TestInfo) {
  const { merchantStep, configuration } = await ownerSetup(page)

  // 2. The same flow names the first merchant. A file holds this server's
  // merchant configuration, so it asks for no display name.
  await expect(merchantStep).toBeVisible()
  await expect(page).toHaveURL(/\/admin\/setup\/merchant$/)
  await configuration
  await expect(page.getByLabel(/Display name/)).toHaveCount(0)
  await expect(page.getByRole("button", { name: "Skip for now" })).toBeVisible()
  await page.getByLabel("Name", { exact: true }).fill("first-shop")
  await page.screenshot({ path: info.outputPath("first-merchant.png") })
  const created = page.waitForResponse(
    (r) =>
      r.url().endsWith("/admin/merchants") && r.request().method() === "POST"
  )
  await page.getByRole("button", { name: "Create merchant" }).click()
  const answer = await created
  expect(answer.status()).toBe(201)
  expect(await answer.json()).toMatchObject({
    slug: "first-shop",
    role: "owner",
  })
  await expect(page).toHaveURL(/\/admin\/billing/)
}

test("first-run-owner-then-merchant-then-payment-provider", async ({
  page,
}, info) => {
  await firstRun(page, info)

  // 3. Its overview asks for a payment provider: declared in the file.
  const setup = page.locator('[data-setup="psp"]')
  await expect(setup).toContainText(
    "Connect a payment provider to take payments"
  )
  await expect(setup).toContainText("configuration is read from a file")
  // A new merchant writes nothing to a provider until an operator says so.
  await expect(setup).toContainText(
    "This merchant is read-only until its provider writes are turned on"
  )
  await expect(setup.getByRole("button")).toHaveCount(0)
  await expect(
    page.getByRole("button", { name: "Merchant", exact: true })
  ).toContainText("first-shop")
  await page.screenshot({
    path: info.outputPath("payment-provider.png"),
    fullPage: true,
  })

  // 4. Reloaded, the console reads the billing access once: the read that
  // chose the Billing tab opens it. A read is one answered; a request the
  // server sends back for a fresh proof is the same read.
  let access = 0
  page.on("response", (response) => {
    if (
      response.request().method() === "GET" &&
      new URL(response.url()).pathname === "/v1/access" &&
      response.ok()
    )
      access++
  })
  await page.reload()
  await expect(setup).toContainText(
    "Connect a payment provider to take payments"
  )
  await page.waitForLoadState("networkidle")
  expect(access, "billing access reads").toBe(1)
})

test("reload-shows-the-frame-while-the-session-restores", async ({
  page,
}, info) => {
  await firstRun(page, info)
  const setup = page.locator('[data-setup="psp"]')
  await expect(setup).toBeVisible()

  // 1. Reloaded with the session's token held, the console shows its frame
  // and the overview's placeholders at once, not a restoring page.
  let release!: () => void
  const held = new Promise<void>((resolve) => (release = resolve))
  const token = "**/auth/v1/token"
  await page.route(token, async (route) => {
    await held
    await route.continue()
  })
  const reads = new Map<string, number>()
  page.on("response", (response) => {
    if (!response.ok()) return
    const read = `${response.request().method()} ${new URL(response.url()).pathname}`
    reads.set(read, (reads.get(read) ?? 0) + 1)
  })
  await page.reload()
  await expect(page.locator("[data-admin-shell]")).toBeVisible()
  await expect(page.locator('[data-skeleton="dashboard"]')).toBeVisible()
  await expect(page.getByText("Restoring your session")).toHaveCount(0)
  await page.screenshot({ path: info.outputPath("restoring.png") })

  // 2. The session back, the frame fills in: the merchant, then its overview.
  // Later token requests pass the route at once.
  release()
  await expect(setup).toContainText(
    "Connect a payment provider to take payments"
  )
  await expect(
    page.getByRole("button", { name: "Merchant", exact: true })
  ).toContainText("first-shop")
  await expect(page.locator('[data-skeleton="dashboard"]')).toHaveCount(0)
  await page.waitForLoadState("networkidle")
  expect(reads.get("POST /auth/v1/token"), "one restore").toBe(1)
  expect(reads.get("GET /admin/merchants"), "one directory read").toBe(1)
  expect(
    reads.get("GET /auth/v1/me/permissions"),
    "the tabs read the operator's access once"
  ).toBe(1)
  expect(reads.get("GET /v1/access"), "one billing access read").toBe(1)

  // 3. Without a session the frame gives way to sign-in.
  await page.context().clearCookies()
  await page.reload()
  await expect(page).toHaveURL(/\/admin\/login\?return_to=/)
})

test("one-merchant-switcher-and-the-profile-menu", async ({ page }, info) => {
  await firstRun(page, info)
  await expect(page.locator('[data-setup="psp"]')).toBeVisible()

  // 1. One merchant switcher, top-left in the sidebar: no other picker.
  const switcher = page.getByRole("button", { name: "Merchant", exact: true })
  await expect(switcher).toHaveCount(1)
  await expect(switcher).toContainText("first-shop")
  await expect(
    page.getByRole("combobox", { name: "Merchant", exact: true })
  ).toHaveCount(0)
  await switcher.click()
  await expect(page.getByRole("menuitem", { name: /Deployment/ })).toBeVisible()
  await expect(
    page.getByRole("menuitem", { name: "New merchant" })
  ).toHaveCount(0)
  await page.keyboard.press("Escape")
  // Escape closes it: its menu leaves once its exit animation ends.
  await expect(
    page.getByRole("menu", { name: "Merchant", exact: true })
  ).toHaveCount(0)

  // 2. The profile button is the far right of the top bar; the overview's
  // period row sits at the right beneath it.
  const profile = page.getByRole("button", { name: "Account", exact: true })
  const controls = page.locator("[data-page-controls]")
  await expect(controls.getByLabel("Date range")).toBeVisible()
  const top = (await profile.boundingBox())!
  const row = (await controls.boundingBox())!
  expect(row.y, "the period row is beneath the profile button").toBeGreaterThan(
    top.y + top.height
  )
  expect(
    Math.abs(row.x + row.width - (top.x + top.width)),
    "both keep to the right edge"
  ).toBeLessThan(48)
  await expect(page.getByRole("button", { name: "Sign out" })).toHaveCount(0)
  await page.screenshot({ path: info.outputPath("shell.png") })

  // 3. Its menu names the person and holds account settings and sign-out.
  await profile.click()
  const menu = page.getByRole("menu", { name: "Account", exact: true })
  await expect(menu).toContainText("owner")
  await menu.getByRole("menuitem", { name: "Account settings" }).click()
  await expect(page).toHaveURL(/\/admin\/account$/)
  await profile.click()
  await page.getByRole("menuitem", { name: "Sign out" }).click()
  await expect(page).toHaveURL(/\/admin\/login/)
})

test("the-team-is-the-merchants-and-server-operators-are-apart", async ({
  page,
}, info) => {
  await firstRun(page, info)
  await expect(page.locator('[data-setup="psp"]')).toBeVisible()

  // 1. The Team is the merchant's people and keys: no role editor, no
  // operators.
  const link = (name: string) => page.getByRole("link", { name, exact: true })
  for (const name of ["People", "API keys", "Signing keys"])
    await expect(link(name)).toBeVisible()
  for (const name of ["Roles", "Operators"])
    await expect(link(name)).toHaveCount(0)

  // 2. A person is invited with one preset role.
  await page.goto("/admin/access/members/invitations")
  const role = page.getByLabel("Role", { exact: true })
  await expect(role).toBeVisible()
  // The roles load after the select renders: wait for them.
  await expect
    .poll(async () =>
      (await role.locator("option").allTextContents())
        .map((o) => o.toLowerCase().replace("-", " "))
        .sort()
    )
    .toEqual([
      "admin",
      "analyst",
      "billing manager",
      "developer",
      "owner",
      "support",
    ])
  await page.screenshot({ path: info.outputPath("invite-roles.png") })

  // 3. No Server clutter sits on the merchant sidebar; deployment operators
  // live under the top-left Deployment scope switcher.
  for (const name of ["Server operators", "Add a merchant"])
    await expect(link(name)).toHaveCount(0)
  await page.getByRole("button", { name: "Merchant", exact: true }).click()
  await page.getByRole("menuitem", { name: /Deployment/ }).click()
  await expect(link("Operators")).toBeVisible()
  await expect(link("Merchants")).toBeVisible()
  await expect(link("Telemetry")).toHaveCount(0)
  await link("Operators").click()
  await expect(page).toHaveURL(/\/admin\/deployment\/operators/)
  await expect(page.getByRole("heading", { name: "Operators" })).toBeVisible()
  await expect(page.locator(".console-section")).toContainText(
    "People who run this OpenRails deployment. They can open every merchant and manage deployment settings. A merchant's own team is under that merchant's Team › People."
  )
})

test("the-owner-opens-the-deployments-incidents", async ({ page }, info) => {
  // 1. With no merchant yet, the owner skips naming one and lands in the
  // Deployment area, which lists the deployment's own incidents.
  const { configuration } = await ownerSetup(page)
  await configuration
  await page.getByRole("button", { name: "Skip for now" }).click()
  await expect(page).toHaveURL(/\/admin\/deployment\//)
  const heading = page.getByRole("heading", { level: 1 })
  await page.getByRole("link", { name: "Incidents", exact: true }).click()
  await expect(page).toHaveURL(/\/admin\/deployment\/ops\/incidents$/)
  await expect(page.getByRole("group", { name: "Scope" })).toHaveCount(0)
  const row = page.locator("tr[data-incident]", {
    hasText: "Usage rollup blocked by missing data",
  })
  await expect(row).toHaveCount(1)
  const id = await row.getAttribute("data-incident")
  await page.screenshot({ path: info.outputPath("deployment-incidents.png") })

  // 2. Its page acknowledges it through the deployment's incident API.
  await row.click()
  await expect(heading).toHaveText("Usage rollup blocked by missing data")
  const acknowledged = page.waitForResponse(
    (r) =>
      new URL(r.url()).pathname ===
        `/v1/deployment/incidents/${id}/acknowledge` &&
      r.request().method() === "POST"
  )
  await page
    .getByTestId("incident-controls")
    .getByRole("button", { name: "Acknowledge" })
    .click()
  expect((await acknowledged).status()).toBe(200)

  // 3. A notice's link opens the same page.
  await page.goto(`/admin/deployment/incidents/${id}`)
  await expect(page).toHaveURL(
    new RegExp(`/admin/deployment/ops/incidents/${id}$`)
  )
  await expect(heading).toHaveText("Usage rollup blocked by missing data")
})
