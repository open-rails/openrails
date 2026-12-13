import type { MetricsResult, QueryMetricsParams } from "#orba/lib/api/metrics"
import {
  addDecimals,
  formatDate,
  formatSummaryAmount,
  isZeroDecimal,
} from "#orba/lib/format"
import {
  builtInVaultStatus,
  credentialLabel,
  isReadOnlyPSP,
  missingWebhookCredential,
  pspMissingReason,
  type Tone,
} from "#orba/lib/psp-words"
import type { CardVaultStats, Connection, PSP, ProviderRead } from "#orck/wire"

export const PSP_CHARGES_30D_QUERY: QueryMetricsParams = {
  measures: ["payments"],
  by: ["psp"],
  range: { last: "30d" },
  filters: { payment_kind: ["sale"] },
}

export const PSP_VOLUME_30D_QUERY: QueryMetricsParams = {
  measures: ["cash"],
  by: ["psp", "currency"],
  range: { last: "30d" },
  filters: { cash_kind: ["payment"] },
}

export function isQueryLoading(query: {
  isPending: boolean
  isLoading: boolean
  isFetching: boolean
  data: unknown
  error: unknown
}): boolean {
  return (
    query.isPending ||
    query.isLoading ||
    (!query.data && query.isFetching) ||
    (!query.data && !query.error)
  )
}

export function parseChargesByPSP(
  result?: MetricsResult
): Map<string, number | null> {
  const out = new Map<string, number | null>()
  if (!result) return out
  const pspCol = result.columns.findIndex((c) => c.name === "psp")
  const countCol = result.columns.findIndex((c) => c.name === "payments")
  if (pspCol < 0 || countCol < 0) return out
  for (const row of result.rows) {
    const pspId = typeof row[pspCol] === "string" ? row[pspCol] : ""
    if (!pspId) continue
    const raw = row[countCol]
    if (raw == null) {
      // Freshness-gated / undated PSP: preserve null so the UI renders "—"
      // instead of coercing null to 0 charges.
      if (!out.has(pspId)) out.set(pspId, null)
      continue
    }
    const n = typeof raw === "number" ? raw : Number(raw)
    if (Number.isFinite(n)) {
      const prev = out.get(pspId)
      out.set(pspId, (typeof prev === "number" ? prev : 0) + n)
    }
  }
  return out
}

// formatVolumeAmount formats a gross volume amount with its currency code
// without duplicating the code when formatSummaryAmount already includes it
// (for example non-ISO crypto/token codes like USDC or SOL).
export function formatVolumeAmount(amount: string, currency: string): string {
  const code = currency.trim().toUpperCase()
  const formatted = formatSummaryAmount(amount, code)
  const escaped = code.replace(/[.*+?^${}()|[\]\\]/g, "\\$&")
  const hasCode = new RegExp(`(^|[^A-Z0-9])${escaped}([^A-Z0-9]|$)`).test(
    formatted.toUpperCase()
  )
  return hasCode ? formatted : `${formatted} ${code}`
}

export function parseVolumeByPSP(
  result?: MetricsResult
): Map<string, { currency: string; amount: string }[]> {
  const out = new Map<string, { currency: string; amount: string }[]>()
  if (!result) return out
  const pspCol = result.columns.findIndex((c) => c.name === "psp")
  const currencyCol = result.columns.findIndex((c) => c.name === "currency")
  const cashCol = result.columns.findIndex((c) => c.name === "cash")
  if (pspCol < 0 || currencyCol < 0 || cashCol < 0) return out
  const totals = new Map<string, Map<string, string>>()
  for (const row of result.rows) {
    const pspId = typeof row[pspCol] === "string" ? row[pspCol] : ""
    const currency =
      typeof row[currencyCol] === "string"
        ? row[currencyCol].trim().toUpperCase()
        : ""
    const raw = row[cashCol]
    if (!pspId || !currency || raw == null) continue
    const amount = String(raw)
    if (isZeroDecimal(amount)) continue
    let perCurrency = totals.get(pspId)
    if (!perCurrency) {
      perCurrency = new Map<string, string>()
      totals.set(pspId, perCurrency)
    }
    const prev = perCurrency.get(currency)
    const next = prev ? (addDecimals(prev, amount) ?? amount) : amount
    perCurrency.set(currency, next)
  }
  for (const [pspId, perCurrency] of totals) {
    const list: { currency: string; amount: string }[] = []
    for (const [currency, amount] of perCurrency) {
      if (!isZeroDecimal(amount)) list.push({ currency, amount })
    }
    if (list.length > 0) {
      list.sort((a, b) => a.currency.localeCompare(b.currency))
      out.set(pspId, list)
    }
  }
  return out
}

function formattedDate(iso?: string | null): string | undefined {
  const formatted = formatDate(iso)
  return formatted === "—" ? undefined : formatted
}

// connectionState is a connection in a sentence: connected, or what holds it and why.
export function connectionState(c: Connection): {
  label: string
  detail?: string
  tone: Tone
} {
  const p = c.psp
  const f = p.freshness
  if (p.archived || p.status === "archived") {
    return {
      label: "Archived",
      detail: "Historical only: reads and writes are paused.",
      tone: "muted",
    }
  }
  switch (p.status) {
    case "not_configured":
      if (isReadOnlyPSP(p)) {
        return {
          label: "Sync only",
          detail: pspMissingReason(p),
          tone: "muted",
        }
      }
      return {
        label: "Credentials missing: reads and payments are held",
        detail: pspMissingReason(p),
        tone: "held",
      }
    case "credentials_rejected":
      return {
        label: "Credentials rejected: reads and payments are held",
        detail: p.status_reason ?? undefined,
        tone: "held",
      }
  }
  switch (f.cause as string) {
    case "unreachable": {
      const since = formattedDate(f.failing_since)
      return {
        label: "Provider not answering",
        detail: since
          ? `Since ${since}. Reads retry on their own.`
          : "Reads retry on their own.",
        tone: "held",
      }
    }
    case "credentials_refused": {
      const since = formattedDate(f.failing_since)
      const reason = p.status_reason?.trim()
      return {
        label: "Credentials rejected on the last read",
        detail: reason
          ? since
            ? `${reason} (since ${since}).`
            : reason
          : since
            ? `Since ${since}. Check credentials and allowlisted IPs in Settings › Payment providers.`
            : "Check credentials and allowlisted IPs in Settings › Payment providers.",
        tone: "held",
      }
    }
    case "not_configured":
      return { label: "Credentials missing: reads are held", tone: "held" }
    case "webhooks_silent":
      return {
        label: "Webhooks silent",
        detail:
          "Reads work but no webhook arrives: register the webhook endpoint at the provider again.",
        tone: "held",
      }
    case "no_recent_updates": {
      const confirmed = formattedDate(f.known_through)
      return {
        label: "No recent updates",
        detail: confirmed
          ? `Last confirmed ${confirmed}. Check credentials and webhook delivery.`
          : "Check credentials and webhook delivery.",
        tone: "held",
      }
    }
  }
  const missingWebhook = missingWebhookCredential(p)
  if (missingWebhook) {
    return {
      label: "Webhooks off",
      detail: `${credentialLabel(missingWebhook)} not set`,
      tone: "held",
    }
  }
  if ((f.cause as string) === "catching_up") {
    const since = formattedDate(f.known_through)
    return {
      label: "Catching up",
      detail: since
        ? `Reading what happened since ${since}.`
        : "Reading provider history.",
      tone: "muted",
    }
  }
  return { label: "Healthy", tone: "settled" }
}

// readHeadlineText is the primary line in the Provider reads cell: the last
// read timestamp when recorded, or active catch-up subscription progress when
// reads have already completed without a persisted last_read_at timestamp.
export function readHeadlineText(
  c: Connection,
  read?: ProviderRead
): { text: string; muted: boolean; title?: string } {
  const f = c.psp.freshness
  if (f.last_read_at) {
    return {
      text: "",
      muted: false,
      title: formatDate(f.last_read_at),
    }
  }
  if (read && read.catch_up.total > 0 && read.catch_up.read > 0) {
    const done = read.catch_up.read.toLocaleString()
    const total = read.catch_up.total.toLocaleString()
    return {
      text:
        read.catch_up.read < read.catch_up.total
          ? `Reading subscriptions (${done} of ${total})`
          : `Subscriptions read (${done} of ${total})`,
      muted: false,
    }
  }
  if (
    read &&
    read.catch_up.total > 0 &&
    (read.catch_up.queued > 0 || c.reads.queued > 0)
  ) {
    return {
      text: `Catching up (${read.catch_up.read.toLocaleString()} of ${read.catch_up.total.toLocaleString()})`,
      muted: false,
    }
  }
  return { text: "Never read", muted: true }
}

type FreshnessWithOptionalFailure = Connection["psp"]["freshness"] & {
  failure?: string | null
}

// readFailureText returns a concise failure reason when provider reads
// (including history backfill) are currently failing, so Ops › Connections
// surfaces why reads stopped right under catch-up instead of hiding it behind
// "Catching up · stalled".
export function readFailureText(c: Connection): string | null {
  const p = c.psp
  if (p.archived || p.status === "archived") return null
  const f = p.freshness as FreshnessWithOptionalFailure
  const rawFailure = typeof f.failure === "string" ? f.failure.trim() : ""
  const cause = (f.cause as string) || ""
  const effectiveCause =
    cause ||
    (rawFailure === "credentials_refused" ||
    rawFailure === "unreachable" ||
    rawFailure === "not_configured"
      ? rawFailure
      : "")
  const hasReadFailure = Boolean(
    f.failing_since ||
    rawFailure ||
    effectiveCause === "credentials_refused" ||
    effectiveCause === "unreachable" ||
    effectiveCause === "not_configured" ||
    p.status === "credentials_rejected"
  )
  if (!hasReadFailure) return null

  const since = formattedDate(f.failing_since)
  const statusReason = p.status_reason?.trim() || ""
  const explicitMessage =
    rawFailure &&
    rawFailure !== "credentials_refused" &&
    rawFailure !== "unreachable" &&
    rawFailure !== "not_configured"
      ? rawFailure
      : statusReason

  if (
    effectiveCause === "credentials_refused" ||
    p.status === "credentials_rejected"
  ) {
    if (explicitMessage) {
      return since ? `${explicitMessage} (since ${since})` : explicitMessage
    }
    return since
      ? `Credentials or outbound IP rejected since ${since} — check Settings › Payment providers.`
      : "Credentials or outbound IP rejected — check Settings › Payment providers."
  }
  if (effectiveCause === "unreachable") {
    if (explicitMessage) {
      return since ? `${explicitMessage} (since ${since})` : explicitMessage
    }
    return since
      ? `Provider returned an error or did not answer since ${since}; retrying automatically.`
      : "Provider returned an error or did not answer; retrying automatically."
  }
  if (effectiveCause === "not_configured") {
    return since
      ? `Provider credentials missing since ${since} — add them in Settings › Payment providers.`
      : "Provider credentials missing — add them in Settings › Payment providers."
  }
  if (explicitMessage) {
    return since ? `${explicitMessage} (since ${since})` : explicitMessage
  }
  return since ? `Provider reads failing since ${since}.` : "Provider reads failing."
}

// readStatusText describes a connection's read freshness without falsely
// claiming "Up to date" or "Nothing read yet" when catching up, failing, or
// queued.
export function readStatusText(c: Connection, read?: ProviderRead): string {
  const f = c.psp.freshness
  if (f.failing_since || readFailureText(c)) {
    return f.known_through
      ? `Reads failing · complete through ${formatDate(f.known_through)}`
      : "Reads failing"
  }
  if (
    read &&
    read.catch_up.total > 0 &&
    read.catch_up.read < read.catch_up.total
  ) {
    return "Catching up"
  }
  const queued = Math.max(read?.catch_up.queued ?? 0, c.reads.queued)
  if (queued > 0) {
    return "Reads queued"
  }
  if (!f.last_read_at) {
    if (read && read.catch_up.total > 0 && read.catch_up.read > 0) {
      return f.known_through
        ? `Complete through ${formatDate(f.known_through)}`
        : f.cause === "catching_up"
          ? "Catching up"
          : "Subscriptions read"
    }
    return f.known_through
      ? `Complete through ${formatDate(f.known_through)}`
      : "Nothing read yet"
  }
  if (f.current && f.cause !== "no_recent_updates") {
    return "Up to date"
  }
  return f.known_through
    ? `Complete through ${formatDate(f.known_through)}`
    : "Nothing read yet"
}

// hasReadProgress reports whether a connection has provider-read capability or
// observed read activity/queueing that should be shown instead of an
// unsupported-rail notice.
export function hasReadProgress(c: Connection, read?: ProviderRead): boolean {
  return Boolean(
    read?.readable ||
    (read &&
      (read.catch_up.read > 0 ||
        read.catch_up.total > 0 ||
        read.catch_up.queued > 0)) ||
    c.reads.queued > 0 ||
    c.psp.freshness.last_read_at
  )
}

// isCatchUpStalled reports when a readable PSP still has imported
// subscriptions waiting for catch-up, is not held by a future provider
// rate-limit window, and completed zero reads in the last hour.
export function isCatchUpStalled(
  read?: ProviderRead,
  now = Date.now()
): boolean {
  if (!read?.readable) return false
  const up = read.catch_up
  if (up.total <= 0 || up.read >= up.total) return false
  if (up.finishes_at) return false
  if (up.next_at && Date.parse(up.next_at) > now) return false
  return true
}

// isHistoryCatchingUp reports when subscription reads finished but transaction
// history catch-up has not completed yet (caught_up_at / daily_read still null).
function isHistoryCatchingUp(read: ProviderRead): boolean {
  return Boolean(
    read.psp && !read.psp.freshness?.catch_up && !read.daily_read?.through
  )
}

// catchUpText is "120 of 400 subscriptions read · about 3 h left", or a
// paused/failing/stalled note when nothing completed in the last hour.
export function catchUpText(
  read: ProviderRead,
  now: number,
  failure?: string | null
): string {
  const up = read.catch_up
  if (up.total === 0) return "No imported subscription waits for a read."
  const done = `${up.read.toLocaleString()} of ${up.total.toLocaleString()} subscriptions read`
  if (up.read >= up.total) {
    if (isHistoryCatchingUp(read)) {
      return `Reading history (${done})`
    }
    return `Caught up (${done})`
  }
  if (up.finishes_at) {
    return `${done} · about ${timeLeft(up.finishes_at, now)} left`
  }
  if (up.next_at && Date.parse(up.next_at) > now) {
    return `${done} · paused until ${formatDate(up.next_at)}`
  }
  if (failure) {
    return `${done} · failing`
  }
  return up.queued > 0
    ? `${done} · stalled (0 read in the last hour)`
    : `${done} · stalled (no reads queued)`
}

export function dailyReadText(read: ProviderRead): string {
  const daily = read.daily_read
  if (!daily.through) {
    const up = read.catch_up
    if (up.total > 0 && up.read >= up.total) {
      return isHistoryCatchingUp(read)
        ? "Begins once history catch-up finishes."
        : "Waiting for first scheduled read."
    }
    return "Begins once the catch-up is read."
  }
  return (
    `Read through ${formatDate(daily.through)}` +
    (daily.transactions != null
      ? ` · ${daily.transactions} transactions in its latest read`
      : "") +
    (daily.next_at ? ` · next around ${formatDate(daily.next_at)}` : "")
  )
}

// cardVaultRowStatus reports the operational status badge and optional reason
// for a Card vaults row on Connections, keeping built-in card vaults in sync
// with Settings › Payment providers via builtInVaultStatus.
export function cardVaultRowStatus(
  vault: Pick<CardVaultStats, "built_in" | "archived" | "payment_methods_count">,
  psp?: PSP
): { label: string; reason?: string; tone: Tone } | null {
  const unused = vault.payment_methods_count === 0
  if (vault.built_in && psp) {
    const status = builtInVaultStatus(
      vault.archived ? { ...psp, archived: true } : psp
    )
    if (unused && status.tone === "settled") return null
    return status
  }
  if (vault.archived) return { label: "Archived", tone: "muted" }
  if (!unused) return { label: "Active", tone: "settled" }
  return null
}

// timeLeft is the time from now until at, in hours and minutes.
function timeLeft(at: string, now: number): string {
  const minutes = Math.max(1, Math.round((Date.parse(at) - now) / 60_000))
  if (minutes < 60) return `${minutes} min`
  const hours = Math.floor(minutes / 60)
  const rest = minutes % 60
  return rest ? `${hours} h ${rest} min` : `${hours} h`
}
