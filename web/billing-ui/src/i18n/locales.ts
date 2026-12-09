import { useEffect, useMemo, useSyncExternalStore } from "react"

import type { BillingUiMessageBundle } from "./messages.ts"

export type BillingLocaleLoader = () => Promise<BillingUiMessageBundle>

const DEFAULT_LOCALE_LOADERS: Readonly<Record<string, BillingLocaleLoader>> = {
  de: () => import("../locales/de.ts").then((m) => m.de),
  es: () => import("../locales/es.ts").then((m) => m.es),
  ja: () => import("../locales/ja.ts").then((m) => m.ja),
  ko: () => import("../locales/ko.ts").then((m) => m.ko),
  zh: () => import("../locales/zh.ts").then((m) => m.zh),
}

/** The languages `@openrails/billing-ui` ships built-in translations for. */
export const SUPPORTED_LANGUAGES = ["en", "de", "es", "ja", "ko", "zh"] as const

export type SupportedLanguage = (typeof SUPPORTED_LANGUAGES)[number]

export interface UseBillingMessagesResult {
  /**
   * The loaded built-in locale bundle, or `undefined` for English,
   * unsupported locales, failed loads (English fallback), or while loading.
   */
  messages: BillingUiMessageBundle | undefined
  /**
   * `true` once settled: immediately `true` for English, unsupported locales,
   * cached locales, or after a load succeeds or fails.
   */
  ready: boolean
}

/**
 * Normalizes a BCP 47 or POSIX locale tag to its lowercase base language
 * subtag (e.g. `"zh-CN"` -> `"zh"`, `"en-US"` -> `"en"`, `"ja_JP"` -> `"ja"`).
 */
export function normalizeLanguage(language?: string): string | undefined {
  const trimmed = language?.trim()
  if (!trimmed) return undefined
  const base = trimmed.toLowerCase().split(/[-_]/)[0]
  return base || undefined
}

// 0 = pending/unloaded, 1 = loaded, 2 = failed (English fallback)
type LocaleSnapshot = 0 | 1 | 2

interface LocaleStore {
  hasLoader(lang: string): boolean
  getLoaded(lang: string): BillingUiMessageBundle | undefined
  getSnapshot(lang: string): LocaleSnapshot
  load(lang: string): Promise<BillingUiMessageBundle | undefined>
  subscribe(listener: () => void): () => void
  reset(nextLoaders: Partial<Record<string, BillingLocaleLoader>>): void
}

function createLocaleStore(
  initialLoaders: Partial<Record<string, BillingLocaleLoader>>
): LocaleStore {
  let loaders: Partial<Record<string, BillingLocaleLoader>> = initialLoaders
  let generation = 0
  const loaded = new Map<string, BillingUiMessageBundle>()
  const failed = new Set<string>()
  const promises = new Map<
    string,
    Promise<BillingUiMessageBundle | undefined>
  >()
  const listeners = new Set<() => void>()

  function emit() {
    for (const listener of listeners) listener()
  }

  function hasLoader(lang: string): boolean {
    return (
      lang !== "en" &&
      Object.hasOwn(loaders, lang) &&
      typeof loaders[lang] === "function"
    )
  }

  function getLoaded(lang: string): BillingUiMessageBundle | undefined {
    return loaded.get(lang)
  }

  function getSnapshot(lang: string): LocaleSnapshot {
    if (loaded.has(lang)) return 1
    if (failed.has(lang)) return 2
    return 0
  }

  function load(lang: string): Promise<BillingUiMessageBundle | undefined> {
    if (!hasLoader(lang)) return Promise.resolve(undefined)
    const hit = loaded.get(lang)
    if (hit) return Promise.resolve(hit)
    if (failed.has(lang)) return Promise.resolve(undefined)
    const existing = promises.get(lang)
    if (existing) return existing

    const loader = loaders[lang]!
    const runGeneration = generation
    const promise = Promise.resolve()
      .then(() => loader())
      .then((bundle) => {
        if (runGeneration !== generation) return undefined
        if (bundle && typeof bundle === "object") {
          loaded.set(lang, bundle)
          emit()
          return bundle
        }
        failed.add(lang)
        emit()
        return undefined
      })
      .catch(() => {
        if (runGeneration !== generation) return undefined
        failed.add(lang)
        emit()
        return undefined
      })

    promises.set(lang, promise)
    return promise
  }

  function subscribe(listener: () => void): () => void {
    listeners.add(listener)
    return () => {
      listeners.delete(listener)
    }
  }

  function reset(nextLoaders: Partial<Record<string, BillingLocaleLoader>>) {
    generation += 1
    loaders = nextLoaders
    loaded.clear()
    failed.clear()
    promises.clear()
    emit()
  }

  return {
    hasLoader,
    getLoaded,
    getSnapshot,
    load,
    subscribe,
    reset,
  }
}

const defaultStore = createLocaleStore(DEFAULT_LOCALE_LOADERS)

/**
 * Lazily loads the built-in `@openrails/billing-ui` message bundle for
 * `language` (`en`, `de`, `es`, `ja`, `ko`, `zh`, or regional tags like
 * `zh-CN` / `en-US`). Resolves to `undefined` for English, unsupported
 * languages, or if loading the locale chunk fails (so callers fall back to
 * English cleanly without unhandled rejections).
 */
export function loadBillingMessages(
  language?: string
): Promise<BillingUiMessageBundle | undefined> {
  const lang = normalizeLanguage(language)
  if (!lang || lang === "en") return Promise.resolve(undefined)
  return defaultStore.load(lang)
}

/**
 * Synchronously returns the already-loaded built-in message bundle for
 * `language`, or `undefined` if English, unsupported, failed, or not yet
 * loaded.
 */
export function getLoadedBillingMessages(
  language?: string
): BillingUiMessageBundle | undefined {
  const lang = normalizeLanguage(language)
  if (!lang || lang === "en") return undefined
  return defaultStore.getLoaded(lang)
}

/**
 * Lazily loads the built-in `@openrails/billing-ui` locale bundle for
 * `language`. English (`en`, `en-US`, or omitted) and unsupported languages
 * settle synchronously (`ready: true`, `messages: undefined`) with no async
 * work. Failed chunk loads also settle to `{ messages: undefined, ready: true }`
 * so consumers fall back to English and never hang rendering `null`.
 */
export function useBillingMessages(
  language?: string
): UseBillingMessagesResult {
  const lang = normalizeLanguage(language)
  const supported = lang !== undefined && defaultStore.hasLoader(lang)

  const snapshot = useSyncExternalStore(
    defaultStore.subscribe,
    () => (lang && supported ? defaultStore.getSnapshot(lang) : 0),
    () => (lang && supported ? defaultStore.getSnapshot(lang) : 0)
  )

  useEffect(() => {
    if (!lang || !supported) return
    if (defaultStore.getSnapshot(lang) !== 0) return
    void defaultStore.load(lang)
  }, [lang, supported])

  const messages =
    lang && supported && snapshot === 1
      ? defaultStore.getLoaded(lang)
      : undefined
  const ready = !supported || snapshot !== 0

  return useMemo(() => ({ messages, ready }), [messages, ready])
}

/**
 * @internal Test helper to inject custom/failing/deferred locale loaders and
 * reset the internal cache between test cases.
 */
export function _setBillingLocaleLoadersForTest(
  loaders?: Partial<Record<string, BillingLocaleLoader>>
): void {
  defaultStore.reset(loaders ?? DEFAULT_LOCALE_LOADERS)
}
