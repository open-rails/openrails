// Zero-dependency browser helpers for OpenRails' claim-on-click offer funnel.
//
// When a buyer clicks a campaign/influencer/VIP link (e.g. `?offer=WELCOME20`),
// call `captureOfferFromUrl()` (or `savePendingOffer("WELCOME20")`) before the
// buyer signs in or creates an account. The moment the buyer authenticates,
// call `claimPendingOffer(client)` to claim the offer into
// `billing.customer_discounts` so OpenRails automatically applies it on their
// next eligible checkout — zero promo codes typed at checkout.
import type { BillingClient } from "../client/client"
import { isBillingError } from "../client/errors"
import type { CustomerDiscount } from "../client/types"

export const DEFAULT_PENDING_OFFER_STORAGE_KEY = "openrails:pending_offer"
export const DEFAULT_PENDING_OFFER_COOKIE_NAME = "openrails_pending_offer"
export const DEFAULT_PENDING_OFFER_PARAM = "offer"
export const DEFAULT_PENDING_OFFER_TTL_MS = 7 * 24 * 60 * 60 * 1000

const OFFER_CODE_PATTERN = /^[A-Za-z0-9_-]{1,64}$/

const PERMANENT_CLAIM_ERROR_CODES = new Set([
  "discount_invalid",
  "discount_expired",
  "discount_exhausted",
  "discount_not_applicable",
  "invalid_param",
  "resource_not_found",
])

export interface PendingOffer {
  code: string
  capturedAt: string
  expiresAt: string
}

export interface PendingOfferStorage {
  getItem(key: string): string | null
  setItem(key: string, value: string): void
  removeItem(key: string): void
}

export interface PendingOfferOptions {
  /** localStorage key. Default: `"openrails:pending_offer"`. */
  storageKey?: string
  /** Cookie name mirroring the offer across reloads/SSR. Pass `""` to disable cookies. Default: `"openrails_pending_offer"`. */
  cookieName?: string
  /** Query parameter name read by `captureOfferFromUrl`. Default: `"offer"`. */
  paramName?: string
  /** Lifetime in milliseconds before an unclaimed offer expires locally. Default: 7 days. */
  ttlMs?: number
  /** Custom storage backend (defaults to `window.localStorage` when available). Pass `null` to disable storage. */
  storage?: PendingOfferStorage | null
  /** Clock override in epoch milliseconds (for tests). */
  now?: () => number
}

function resolveStorage(
  options?: PendingOfferOptions
): PendingOfferStorage | null {
  if (options && "storage" in options) return options.storage ?? null
  try {
    if (typeof window !== "undefined" && window.localStorage) {
      return window.localStorage
    }
  } catch {
    // Private browsing or blocked storage.
  }
  return null
}

function resolveCookieName(options?: PendingOfferOptions): string {
  if (options && options.cookieName !== undefined) return options.cookieName
  return DEFAULT_PENDING_OFFER_COOKIE_NAME
}

function resolveStorageKey(options?: PendingOfferOptions): string {
  return options?.storageKey || DEFAULT_PENDING_OFFER_STORAGE_KEY
}

function currentMs(options?: PendingOfferOptions): number {
  return options?.now ? options.now() : Date.now()
}

function writeCookie(name: string, value: string, maxAgeSeconds: number): void {
  if (!name || typeof document === "undefined") return
  try {
    const secure =
      typeof window !== "undefined" && window.location?.protocol === "https:"
        ? "; Secure"
        : ""
    document.cookie = `${encodeURIComponent(name)}=${encodeURIComponent(value)}; Path=/; Max-Age=${Math.max(0, Math.floor(maxAgeSeconds))}; SameSite=Lax${secure}`
  } catch {
    // Ignore cookie write failures in restricted contexts.
  }
}

function readCookie(name: string): string | null {
  if (!name || typeof document === "undefined") return null
  try {
    const rawCookie = document.cookie
    if (!rawCookie) return null
    const prefix = `${encodeURIComponent(name)}=`
    for (const part of rawCookie.split(";")) {
      const trimmed = part.trim()
      if (trimmed.startsWith(prefix)) {
        return decodeURIComponent(trimmed.slice(prefix.length))
      }
    }
    return null
  } catch {
    return null
  }
}

function parsePendingOffer(raw: string | null, nowMs: number): PendingOffer | null {
  if (!raw) return null
  try {
    const parsed = JSON.parse(raw) as Partial<PendingOffer> | null
    if (
      !parsed ||
      typeof parsed.code !== "string" ||
      typeof parsed.capturedAt !== "string" ||
      typeof parsed.expiresAt !== "string"
    ) {
      return null
    }
    const code = parsed.code.trim()
    if (!OFFER_CODE_PATTERN.test(code)) return null
    const expiresMs = Date.parse(parsed.expiresAt)
    if (!Number.isFinite(expiresMs) || expiresMs <= nowMs) return null
    return {
      code,
      capturedAt: parsed.capturedAt,
      expiresAt: parsed.expiresAt,
    }
  } catch {
    return null
  }
}

/**
 * Saves a campaign offer code locally (localStorage + SameSite=Lax cookie) with
 * a TTL so it survives navigation and authentication before claiming.
 * Returns `null` if `code` is empty or invalid.
 */
export function savePendingOffer(
  code: string,
  options?: PendingOfferOptions
): PendingOffer | null {
  const trimmed = code.trim()
  if (!OFFER_CODE_PATTERN.test(trimmed)) return null
  const nowMs = currentMs(options)
  const ttlMs =
    options?.ttlMs !== undefined && options.ttlMs > 0
      ? options.ttlMs
      : DEFAULT_PENDING_OFFER_TTL_MS
  const offer: PendingOffer = {
    code: trimmed,
    capturedAt: new Date(nowMs).toISOString(),
    expiresAt: new Date(nowMs + ttlMs).toISOString(),
  }
  const serialized = JSON.stringify(offer)
  const storage = resolveStorage(options)
  if (storage) {
    try {
      storage.setItem(resolveStorageKey(options), serialized)
    } catch {
      // Quota exceeded or disabled.
    }
  }
  const cookieName = resolveCookieName(options)
  if (cookieName) {
    writeCookie(cookieName, serialized, ttlMs / 1000)
  }
  return offer
}

/**
 * Reads an offer code from a campaign URL (default `?offer=<slug>`) and saves
 * it via `savePendingOffer`. Safe to call on every landing page load.
 */
export function captureOfferFromUrl(
  url?: string | URL,
  options?: PendingOfferOptions
): PendingOffer | null {
  const source =
    url ?? (typeof window !== "undefined" ? window.location?.href : undefined)
  if (!source) return null
  let parsed: URL
  try {
    parsed = source instanceof URL ? source : new URL(source, "http://localhost")
  } catch {
    return null
  }
  const param = options?.paramName || DEFAULT_PENDING_OFFER_PARAM
  const code = parsed.searchParams.get(param)
  if (!code) return null
  return savePendingOffer(code, options)
}

/**
 * Returns the stored pending offer if present and unexpired; automatically
 * clears expired or malformed entries.
 */
export function readPendingOffer(
  options?: PendingOfferOptions
): PendingOffer | null {
  const nowMs = currentMs(options)
  const storage = resolveStorage(options)
  const key = resolveStorageKey(options)
  let raw: string | null = null
  if (storage) {
    try {
      raw = storage.getItem(key)
    } catch {
      raw = null
    }
  }
  const cookieName = resolveCookieName(options)
  if (!raw && cookieName) {
    raw = readCookie(cookieName)
  }
  if (!raw) return null
  const offer = parsePendingOffer(raw, nowMs)
  if (!offer) {
    clearPendingOffer(options)
    return null
  }
  return offer
}

/** Removes any locally stored pending offer from localStorage and cookies. */
export function clearPendingOffer(options?: PendingOfferOptions): void {
  const storage = resolveStorage(options)
  if (storage) {
    try {
      storage.removeItem(resolveStorageKey(options))
    } catch {
      // Ignore storage errors.
    }
  }
  const cookieName = resolveCookieName(options)
  if (cookieName) {
    writeCookie(cookieName, "", 0)
  }
}

/**
 * Claims any locally stored pending offer onto the signed-in customer's account
 * via `POST /v1/me/discounts/claim`. Clears the pending offer on success or on
 * permanent validation/expiry errors, while preserving it on transient network
 * or 5xx failures so a subsequent page load can retry.
 */
export async function claimPendingOffer(
  client: Pick<BillingClient, "claimDiscount">,
  options?: PendingOfferOptions & { signal?: AbortSignal }
): Promise<CustomerDiscount | null> {
  const pending = readPendingOffer(options)
  if (!pending) return null
  const clearIfUnchanged = () => {
    const current = readPendingOffer(options)
    if (current?.code === pending.code) {
      clearPendingOffer(options)
    }
  }
  try {
    const claimed = await client.claimDiscount(pending.code, options?.signal)
    clearIfUnchanged()
    return claimed
  } catch (err) {
    if (isBillingError(err) && PERMANENT_CLAIM_ERROR_CODES.has(err.code)) {
      clearIfUnchanged()
    }
    throw err
  }
}
