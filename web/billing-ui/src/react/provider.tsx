import {
  useCallback,
  useEffect,
  useMemo,
  useRef,
  useState,
  type ReactNode,
} from "react"

import type { BillingAppearance } from "../appearance"
import { createBillingClient, type BillingClient } from "../client/client"
import type {
  ClientSecretFetcher,
  ClientSecretResponse,
} from "../client/token-source"
import {
  customerConfigSchema,
  publicConfigSchema,
  type CustomerConfig,
  type PublicConfig,
} from "../client/types"
import { MessagesContext } from "../i18n/context"
import { useBillingMessages } from "../i18n/locales"
import {
  createTranslator,
  resolveMessages,
  type BillingUiMessageBundle,
  type BillingUiTranslate,
} from "../i18n/messages"
import { UiContext, type Navigate } from "../scope-context"
import { createConfigStore, suppliedConfig } from "./config"
import {
  BILLING_RESOURCES,
  BillingContext,
  bumpBillingVersions,
  initialBillingVersions,
  resourcesForChange,
  type BillingChange,
  type BillingResource,
  type BillingVersions,
} from "./context"

let nextClientIdentity = 0
const clientIdentities = new WeakMap<BillingClient, number>()

function clientIdentity(client: BillingClient): number {
  let id = clientIdentities.get(client)
  if (id === undefined) {
    id = ++nextClientIdentity
    clientIdentities.set(client, id)
  }
  return id
}

function encodeSessionKey(
  sessionKey: string | number | null | undefined
): string {
  if (sessionKey === undefined) return "u"
  if (sessionKey === null) return "n"
  return `${typeof sessionKey}:${String(sessionKey)}`
}

export interface BillingProviderProps {
  /**
   * The customer's client: hooks and the account panels read it, and a
   * purchase saves a new card to the customer first. Leave it out where no
   * customer is signed in, such as the shared payment page, or pass
   * `clientSecret` / `fetchClientSecret` shorthand instead.
   */
  client?: BillingClient
  /**
   * Static short-lived customer session secret (`csess_...`). Shorthand for
   * creating a client when `client` is omitted.
   */
  clientSecret?: string
  /**
   * Fetches a short-lived customer session secret (`csess_...`). Shorthand
   * for creating a client when `client` is omitted; refreshes proactively
   * before expiry and retries once on 401 `credential_expired`.
   */
  fetchClientSecret?: ClientSecretFetcher
  /** OpenRails API base URL used with `clientSecret` or `fetchClientSecret`. Default `"/billing/v1"`. */
  baseUrl?: string
  /**
   * Non-secret identifier for the active signed-in customer session (for
   * example your app's user ID, or `null` when signed out). Changing
   * `sessionKey` discards any cached session secret, creates a fresh client,
   * resets resource versions, and remounts child billing state so data from a
   * previous account cannot carry across an account switch.
   */
  sessionKey?: string | number | null
  /**
   * The deployment's configuration as `GET /config` answers it, from the
   * host's own page response (Go: `Engine.PublicConfig`, or the server's
   * `GET /v1/config`). Supplied, billing-ui does not request it.
   */
  config?: PublicConfig
  /**
   * The customer's merchant's configuration as `GET /me/config` answers it,
   * from the host's own page response (Go: `Engine.CustomerConfig`).
   * Supplied, billing-ui does not request it to load; a retry still reads it.
   */
  customerConfig?: CustomerConfig
  /** Fires after each successful mutation: the host's cache-invalidation hook. */
  onChange?: (change: BillingChange) => void
  appearance?: BillingAppearance
  /**
   * Built-in language code (`en`, `de`, `es`, `ja`, `ko`, `zh`, or regional
   * tags like `zh-CN` / `ja-JP`). Loaded lazily and layered beneath `messages`;
   * falls back to English if loading fails. Also used as the default `locale`
   * when `locale` is omitted.
   */
  language?: string
  /** Locale bundle(s) layered over English (and `language`); later entries win. */
  messages?: BillingUiMessageBundle | readonly BillingUiMessageBundle[]
  /** Host translation hook, consulted before the bundles. */
  t?: BillingUiTranslate
  /** Optional originating site brand key stamped on checkouts for customer notices. */
  brand?: string
  /** BCP 47 tag for dates, money, plurals and `Accept-Language`; defaults to `language`, else the browser's. */
  locale?: string
  /** Host router for in-app links (e.g. the plans page). */
  navigate?: Navigate
  /** CSP nonce applied to injected `<style>` elements. */
  nonce?: string
  children?: ReactNode
}

/**
 * The one billing-ui provider: the client, and the appearance and words of
 * the styled components. Renders no DOM; surfaces create their own styling
 * roots, and no stylesheet loads until a styled component is imported.
 */
export function BillingProvider({
  client,
  clientSecret,
  fetchClientSecret,
  baseUrl,
  sessionKey,
  config,
  customerConfig,
  onChange,
  appearance,
  language,
  messages,
  t,
  brand,
  locale,
  navigate,
  nonce,
  children,
}: BillingProviderProps) {
  if (
    client &&
    (clientSecret !== undefined || fetchClientSecret !== undefined)
  ) {
    throw new Error(
      "BillingProvider: pass either client or clientSecret/fetchClientSecret, not both"
    )
  }

  const { messages: loadedLocale } = useBillingMessages(language)
  const normalizedLanguageTag =
    language?.trim().replaceAll("_", "-") || undefined
  const effectiveLocale = locale?.trim() || normalizedLanguageTag
  const translator = useMemo(() => {
    const overrides = messages
      ? Array.isArray(messages)
        ? messages
        : [messages as BillingUiMessageBundle]
      : []
    const bundles = loadedLocale ? [loadedLocale, ...overrides] : overrides
    return createTranslator(resolveMessages(bundles), t, effectiveLocale)
  }, [loadedLocale, messages, t, effectiveLocale])
  const resolvedBrand = brand?.trim() || undefined
  const ui = useMemo(
    () => ({
      appearance,
      brand: resolvedBrand,
      locale: effectiveLocale,
      navigate,
      nonce,
    }),
    [appearance, resolvedBrand, effectiveLocale, navigate, nonce]
  )

  return (
    <UiContext.Provider value={ui}>
      <MessagesContext.Provider value={translator}>
        <SessionBoundary
          key={encodeSessionKey(sessionKey)}
          client={client}
          clientSecret={clientSecret}
          fetchClientSecret={fetchClientSecret}
          baseUrl={baseUrl}
          effectiveLocale={effectiveLocale}
          config={config}
          customerConfig={customerConfig}
          onChange={onChange}
        >
          {children}
        </SessionBoundary>
      </MessagesContext.Provider>
    </UiContext.Provider>
  )
}

function SessionBoundary({
  client,
  clientSecret,
  fetchClientSecret,
  baseUrl,
  effectiveLocale,
  config,
  customerConfig,
  onChange,
  children,
}: {
  client?: BillingClient
  clientSecret?: string
  fetchClientSecret?: ClientSecretFetcher
  baseUrl?: string
  effectiveLocale?: string
  config?: PublicConfig
  customerConfig?: CustomerConfig
  onChange?: (change: BillingChange) => void
  children?: ReactNode
}) {
  const hasFetchClientSecret = fetchClientSecret !== undefined
  const [secretSlot] = useState(() => {
    let current: ClientSecretFetcher | undefined = fetchClientSecret
    return {
      set(next: ClientSecretFetcher | undefined) {
        current = next
      },
      fetch: async (): Promise<ClientSecretResponse> => {
        if (!current) await Promise.resolve()
        if (!current) {
          throw new Error(
            "BillingProvider: fetchClientSecret is not configured"
          )
        }
        return current()
      },
    }
  })
  useEffect(() => {
    secretSlot.set(fetchClientSecret)
  }, [secretSlot, fetchClientSecret])

  const resolvedClient = useMemo(() => {
    if (client) return client
    if (clientSecret !== undefined && hasFetchClientSecret) {
      return createBillingClient({
        baseUrl,
        clientSecret,
        fetchClientSecret: secretSlot.fetch,
      })
    }
    if (clientSecret !== undefined) {
      return createBillingClient({ baseUrl, clientSecret })
    }
    if (hasFetchClientSecret) {
      return createBillingClient({
        baseUrl,
        fetchClientSecret: secretSlot.fetch,
      })
    }
    return undefined
  }, [client, clientSecret, hasFetchClientSecret, baseUrl, secretSlot])

  // The language its components show is the language its requests ask
  // for, from the first request on (child effects run before parent effects).
  // Bound via a pure view so render never mutates the caller's client.
  const scopedClient = useMemo(
    () => resolvedClient?.withLanguage(effectiveLocale),
    [resolvedClient, effectiveLocale]
  )
  if (!resolvedClient || !scopedClient) return <>{children}</>
  return (
    <ClientProvider
      key={clientIdentity(resolvedClient)}
      client={scopedClient}
      config={config}
      customerConfig={customerConfig}
      onChange={onChange}
    >
      {children}
    </ClientProvider>
  )
}

function ClientProvider({
  client,
  config: hostConfig,
  customerConfig: hostCustomerConfig,
  onChange,
  children,
}: {
  client: BillingClient
  config?: PublicConfig
  customerConfig?: CustomerConfig
  onChange?: (change: BillingChange) => void
  children?: ReactNode
}) {
  const [state, setState] = useState<{
    version: number
    versions: BillingVersions
  }>(() => ({
    version: 0,
    versions: initialBillingVersions(),
  }))
  const onChangeRef = useRef(onChange)
  useEffect(() => {
    onChangeRef.current = onChange
  })
  const refresh = useCallback((resources?: readonly BillingResource[]) => {
    const targets = resources ?? BILLING_RESOURCES
    if (targets.length === 0) return
    setState((prev) => ({
      version: prev.version + 1,
      versions: bumpBillingVersions(prev.versions, targets),
    }))
  }, [])
  const notify = useCallback(
    (change: BillingChange) => {
      refresh(resourcesForChange(change))
      onChangeRef.current?.(change)
    },
    [refresh]
  )
  const config = useMemo(
    () =>
      createConfigStore(
        () => client.getConfig(),
        hostConfig && suppliedConfig(publicConfigSchema, "config", hostConfig)
      ),
    [client, hostConfig]
  )
  const customerConfig = useMemo(
    () =>
      createConfigStore(
        () => client.getCustomerConfig(),
        hostCustomerConfig &&
          suppliedConfig(
            customerConfigSchema,
            "customerConfig",
            hostCustomerConfig
          )
      ),
    [client, hostCustomerConfig]
  )
  const value = useMemo(
    () => ({
      client,
      version: state.version,
      versions: state.versions,
      notify,
      refresh,
      config,
      customerConfig,
    }),
    [client, state, notify, refresh, config, customerConfig]
  )
  return (
    <BillingContext.Provider value={value}>{children}</BillingContext.Provider>
  )
}
