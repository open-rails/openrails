import { transportFailure } from "@openrails/billing-ui/client"
import { en } from "@openrails/billing-ui/locales/en"

export const RELOAD_COOLDOWN_MS = 10_000
export const RELOAD_STORAGE_KEY = "openrails:console:last-chunk-reload-at"

/**
 * Returns a plain-language message when OpenRails never answered (network error,
 * timeout, or 502/503/504/52x gateway response), matching billing-ui's wording.
 */
export function transportErrorMessage(error: unknown): string | undefined {
  const failure = transportFailure(error)
  return failure ? en.errors[failure] : undefined
}

const CHUNK_LOAD_ERROR_PATTERNS = [
  /failed to fetch dynamically imported module/i,
  /importing a module script failed/i,
  /error loading dynamically imported module/i,
  /unable to preload css/i,
]

function extractErrorMessage(error: unknown): string {
  if (typeof error === "string") return error
  if (error instanceof Error) return error.message
  if (error && typeof error === "object") {
    if ("payload" in error) {
      const payloadMessage = extractErrorMessage(
        (error as { payload?: unknown }).payload
      )
      if (payloadMessage) return payloadMessage
    }
    if (
      "message" in error &&
      typeof (error as { message?: unknown }).message === "string"
    ) {
      return (error as { message: string }).message
    }
  }
  return ""
}

export function isChunkLoadError(error: unknown): boolean {
  if (error instanceof Error && error.name === "ChunkLoadError") {
    return true
  }
  const message = extractErrorMessage(error)
  if (!message) return false
  return CHUNK_LOAD_ERROR_PATTERNS.some((pattern) => pattern.test(message))
}

export interface TryReloadOnceOptions {
  storage?: Pick<Storage, "getItem" | "setItem"> | null
  reload?: () => void
  now?: () => number
  cooldownMs?: number
  key?: string
}

/**
 * Reloads the page at most once per cooldown window using a sessionStorage
 * timestamp guard so stale-chunk recovery never enters an infinite reload loop.
 */
export function tryReloadOnce(options?: TryReloadOnceOptions): boolean {
  const cooldownMs = options?.cooldownMs ?? RELOAD_COOLDOWN_MS
  const key = options?.key ?? RELOAD_STORAGE_KEY
  const now = (options?.now ?? Date.now)()
  const reload =
    options?.reload ??
    (() => {
      if (typeof window !== "undefined") {
        window.location.reload()
      }
    })

  let storage: Pick<Storage, "getItem" | "setItem"> | null = null
  if (options && "storage" in options) {
    storage = options.storage ?? null
  } else if (typeof window !== "undefined") {
    try {
      storage = window.sessionStorage
    } catch {
      storage = null
    }
  }
  if (!storage) return false

  try {
    const raw = storage.getItem(key)
    if (raw !== null) {
      const lastReloadAt = Number(raw)
      if (
        Number.isFinite(lastReloadAt) &&
        now >= lastReloadAt &&
        now - lastReloadAt < cooldownMs
      ) {
        return false
      }
    }
    storage.setItem(key, String(now))
  } catch {
    return false
  }

  reload()
  return true
}

export function installPreloadErrorRecovery(
  target:
    | Pick<Window, "addEventListener" | "removeEventListener">
    | undefined = typeof window !== "undefined" ? window : undefined,
  options?: TryReloadOnceOptions
): () => void {
  if (!target) return () => {}

  const onPreloadError = (event: Event) => {
    if (tryReloadOnce(options)) {
      event.preventDefault()
    }
  }

  const onUnhandledRejection = (event: Event) => {
    const reason = (event as PromiseRejectionEvent).reason
    if (isChunkLoadError(reason) && tryReloadOnce(options)) {
      event.preventDefault()
    }
  }

  target.addEventListener("vite:preloadError", onPreloadError)
  target.addEventListener("unhandledrejection", onUnhandledRejection)

  return () => {
    target.removeEventListener("vite:preloadError", onPreloadError)
    target.removeEventListener("unhandledrejection", onUnhandledRejection)
  }
}
