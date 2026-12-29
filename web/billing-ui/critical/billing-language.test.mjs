import assert from "node:assert/strict"
import path from "node:path"
import { after, before, beforeEach, describe, it } from "node:test"
import React, { act } from "react"
import { renderToStaticMarkup } from "react-dom/server"
import { createServer } from "vite"

const root = path.resolve(import.meta.dirname, "..")

function createMinimalDom() {
  class FakeNode {
    constructor(nodeType, nodeName, ownerDocument) {
      this.nodeType = nodeType
      this.nodeName = nodeName
      this.ownerDocument = ownerDocument
      this.parentNode = null
      this.childNodes = []
      this._listeners = new Map()
    }
    get firstChild() {
      return this.childNodes[0] ?? null
    }
    get lastChild() {
      return this.childNodes[this.childNodes.length - 1] ?? null
    }
    get nextSibling() {
      if (!this.parentNode) return null
      const idx = this.parentNode.childNodes.indexOf(this)
      return idx >= 0 ? (this.parentNode.childNodes[idx + 1] ?? null) : null
    }
    get previousSibling() {
      if (!this.parentNode) return null
      const idx = this.parentNode.childNodes.indexOf(this)
      return idx > 0 ? (this.parentNode.childNodes[idx - 1] ?? null) : null
    }
    appendChild(child) {
      if (child.parentNode) child.parentNode.removeChild(child)
      child.parentNode = this
      this.childNodes.push(child)
      return child
    }
    insertBefore(child, ref) {
      if (!ref) return this.appendChild(child)
      if (child.parentNode) child.parentNode.removeChild(child)
      const idx = this.childNodes.indexOf(ref)
      if (idx === -1) return this.appendChild(child)
      child.parentNode = this
      this.childNodes.splice(idx, 0, child)
      return child
    }
    removeChild(child) {
      const idx = this.childNodes.indexOf(child)
      if (idx >= 0) {
        this.childNodes.splice(idx, 1)
        child.parentNode = null
      }
      return child
    }
    contains(other) {
      let cur = other
      while (cur) {
        if (cur === this) return true
        cur = cur.parentNode
      }
      return false
    }
    addEventListener(type, fn) {
      let set = this._listeners.get(type)
      if (!set) {
        set = new Set()
        this._listeners.set(type, set)
      }
      set.add(fn)
    }
    removeEventListener(type, fn) {
      this._listeners.get(type)?.delete(fn)
    }
    dispatchEvent() {
      return true
    }
    get textContent() {
      return this.childNodes.map((c) => c.textContent).join("")
    }
    set textContent(value) {
      for (const c of this.childNodes) c.parentNode = null
      this.childNodes = []
      const text = String(value ?? "")
      if (text !== "") {
        this.appendChild(new FakeText(text, this.ownerDocument ?? this))
      }
    }
  }

  class FakeText extends FakeNode {
    constructor(data, ownerDocument) {
      super(3, "#text", ownerDocument)
      this._nodeValue = String(data)
    }
    get nodeValue() {
      return this._nodeValue
    }
    set nodeValue(v) {
      this._nodeValue = String(v)
    }
    get data() {
      return this._nodeValue
    }
    set data(v) {
      this._nodeValue = String(v)
    }
    get textContent() {
      return this._nodeValue
    }
    set textContent(v) {
      this._nodeValue = String(v)
    }
  }

  class FakeComment extends FakeNode {
    constructor(data, ownerDocument) {
      super(8, "#comment", ownerDocument)
      this.data = String(data)
    }
    get textContent() {
      return ""
    }
  }

  class FakeElement extends FakeNode {
    constructor(tagName, ownerDocument, namespaceURI = "http://www.w3.org/1999/xhtml") {
      super(1, tagName.toUpperCase(), ownerDocument)
      this.tagName = tagName.toUpperCase()
      this.namespaceURI = namespaceURI
      this.attributes = new Map()
      this.style = {}
      this.id = ""
      this.nonce = ""
      this.className = ""
    }
    setAttribute(name, value) {
      const str = String(value)
      this.attributes.set(name, str)
      if (name === "id") this.id = str
      if (name === "class") this.className = str
    }
    removeAttribute(name) {
      this.attributes.delete(name)
      if (name === "id") this.id = ""
      if (name === "class") this.className = ""
    }
    getAttribute(name) {
      return this.attributes.get(name) ?? null
    }
    hasAttribute(name) {
      return this.attributes.has(name)
    }
    focus() {}
    blur() {}
  }

  class FakeDocument extends FakeNode {
    constructor() {
      super(9, "#document", null)
      this.ownerDocument = null
      this.documentElement = new FakeElement("html", this)
      this.head = new FakeElement("head", this)
      this.body = new FakeElement("body", this)
      this.documentElement.appendChild(this.head)
      this.documentElement.appendChild(this.body)
      this.appendChild(this.documentElement)
      this.activeElement = this.body
      this.defaultView = null
    }
    createElement(tag) {
      return new FakeElement(tag, this)
    }
    createElementNS(ns, tag) {
      return new FakeElement(tag, this, ns)
    }
    createTextNode(text) {
      return new FakeText(text, this)
    }
    createComment(data) {
      return new FakeComment(data, this)
    }
    getElementById(id) {
      const search = (node) => {
        if (node.nodeType === 1 && node.id === id) return node
        for (const child of node.childNodes) {
          const found = search(child)
          if (found) return found
        }
        return null
      }
      return search(this.documentElement)
    }
  }

  class FakeIFrameElement extends FakeElement {}
  const document = new FakeDocument()
  const window = {
    document,
    Node: FakeNode,
    Element: FakeElement,
    HTMLElement: FakeElement,
    HTMLIFrameElement: FakeIFrameElement,
    Document: FakeDocument,
    addEventListener() {},
    removeEventListener() {},
    dispatchEvent() {
      return true
    },
    setTimeout,
    clearTimeout,
    queueMicrotask,
    requestAnimationFrame: (cb) => setTimeout(() => cb(Date.now()), 0),
    cancelAnimationFrame: clearTimeout,
    navigator: globalThis.navigator ?? { userAgent: "node", language: "en-US" },
    location: { hostname: "example.test", href: "https://example.test/" },
  }
  document.defaultView = window
  return { window, document, FakeElement, FakeIFrameElement, FakeNode }
}

function deferred() {
  let resolve
  let reject
  const promise = new Promise((res, rej) => {
    resolve = res
    reject = rej
  })
  return { promise, resolve, reject }
}

async function flushMicrotasks(turns = 6) {
  for (let i = 0; i < turns; i++) {
    await Promise.resolve()
  }
}

let ssr
let createRoot
let BillingProvider
let BillingNotification
let createBillingClient
let useMessages
let useUiSettings
let useBillingClient
let localesMod
let enMessages
let jaMessages
let zhMessages
let deMessages
let CheckoutPayment
let EmbeddedPayment
let BillingError
let createTranslator
let resolveMessages
let useCollectJS
let useCardEntry
let localeBundles
let isBillingNotification
let billingNotificationAction

const savedGlobals = {}

before(async () => {
  const dom = createMinimalDom()
  for (const key of [
    "window",
    "document",
    "HTMLElement",
    "HTMLIFrameElement",
    "Element",
    "Node",
    "IS_REACT_ACT_ENVIRONMENT",
  ]) {
    savedGlobals[key] = Object.getOwnPropertyDescriptor(globalThis, key)
  }
  globalThis.window = dom.window
  globalThis.document = dom.document
  globalThis.HTMLElement = dom.FakeElement
  globalThis.HTMLIFrameElement = dom.FakeIFrameElement
  globalThis.Element = dom.FakeElement
  globalThis.Node = dom.FakeNode
  globalThis.IS_REACT_ACT_ENVIRONMENT = true

  ;({ createRoot } = await import("react-dom/client"))

  ssr = await createServer({
    root,
    configFile: path.join(root, "vite.config.ts"),
    logLevel: "silent",
    server: { middlewareMode: true },
    appType: "custom",
  })

  localesMod = await ssr.ssrLoadModule("/src/i18n/locales.ts")
  ;({ BillingProvider } = await ssr.ssrLoadModule("/src/react/provider.tsx"))
  ;({ BillingNotification } = await ssr.ssrLoadModule(
    "/src/components/billing-notification.tsx"
  ))
  ;({ isBillingNotification, billingNotificationAction } =
    await ssr.ssrLoadModule("/src/lib/billing-notification.ts"))
  ;({ createBillingClient } = await ssr.ssrLoadModule("/src/client/client.ts"))
  ;({ useMessages } = await ssr.ssrLoadModule("/src/i18n/context.ts"))
  ;({ useUiSettings } = await ssr.ssrLoadModule("/src/scope-context.ts"))
  ;({ useBillingClient } = await ssr.ssrLoadModule("/src/react/context.ts"))
  ;({ en: enMessages } = await ssr.ssrLoadModule("/src/locales/en.ts"))
  ;({ ja: jaMessages } = await ssr.ssrLoadModule("/src/locales/ja.ts"))
  ;({ zh: zhMessages } = await ssr.ssrLoadModule("/src/locales/zh.ts"))
  ;({ de: deMessages } = await ssr.ssrLoadModule("/src/locales/de.ts"))
  ;({ CheckoutPayment } = await ssr.ssrLoadModule("/src/invoice-payment.tsx"))
  ;({ EmbeddedPayment } = await ssr.ssrLoadModule("/src/embedded-payment.tsx"))
  ;({ BillingError } = await ssr.ssrLoadModule("/src/client/errors.ts"))
  ;({ createTranslator, resolveMessages } = await ssr.ssrLoadModule(
    "/src/i18n/messages.ts"
  ))
  ;({ useCollectJS } = await ssr.ssrLoadModule("/src/lib/collect.ts"))
  ;({ useCardEntry } = await ssr.ssrLoadModule("/src/lib/card-entry.ts"))
  localeBundles = {}
  for (const code of ["en", "de", "es", "ja", "ko", "zh"]) {
    const bundle = await ssr.ssrLoadModule(`/src/locales/${code}.ts`)
    localeBundles[code] = bundle[code]
  }
})

beforeEach(() => {
  localesMod._setBillingLocaleLoadersForTest()
})

after(async () => {
  localesMod?._setBillingLocaleLoadersForTest()
  await ssr?.close()
  for (const [key, desc] of Object.entries(savedGlobals)) {
    if (desc) Object.defineProperty(globalThis, key, desc)
    else delete globalThis[key]
  }
})

async function mount(element) {
  const container = globalThis.document.createElement("div")
  globalThis.document.body.appendChild(container)
  const rootInstance = createRoot(container)
  await act(async () => {
    rootInstance.render(element)
  })
  return {
    container,
    async rerender(nextElement) {
      await act(async () => {
        rootInstance.render(nextElement)
      })
    },
    async unmount() {
      await act(async () => {
        rootInstance.unmount()
      })
      container.parentNode?.removeChild(container)
    },
  }
}

describe("@openrails/billing-ui built-in language & lazy locale loading", () => {
  it("normalizes BCP 47 and POSIX locale tags and ignores prototype keys", async () => {
    const {
      SUPPORTED_LANGUAGES,
      normalizeLanguage,
      loadBillingMessages,
      getLoadedBillingMessages,
    } = localesMod

    assert.deepEqual(SUPPORTED_LANGUAGES, ["en", "de", "es", "ja", "ko", "zh"])
    assert.equal(normalizeLanguage(undefined), undefined)
    assert.equal(normalizeLanguage(""), undefined)
    assert.equal(normalizeLanguage("   "), undefined)
    assert.equal(normalizeLanguage("en"), "en")
    assert.equal(normalizeLanguage("en-US"), "en")
    assert.equal(normalizeLanguage("EN_gb"), "en")
    assert.equal(normalizeLanguage(" zh-CN "), "zh")
    assert.equal(normalizeLanguage("zh-Hans-CN"), "zh")
    assert.equal(normalizeLanguage("ja_JP"), "ja")
    assert.equal(normalizeLanguage("de-AT"), "de")
    assert.equal(normalizeLanguage("es-419"), "es")
    assert.equal(normalizeLanguage("ko-KR"), "ko")

    // Prototype keys must not match loaders.
    assert.equal(await loadBillingMessages("toString"), undefined)
    assert.equal(await loadBillingMessages("constructor"), undefined)
    assert.equal(await loadBillingMessages("__proto__"), undefined)
    assert.equal(getLoadedBillingMessages("toString"), undefined)
  })

  it("renders default English and en-US synchronously with no async load", async () => {
    let loaderCalls = 0
    localesMod._setBillingLocaleLoadersForTest({
      ja: async () => {
        loaderCalls += 1
        return jaMessages
      },
      de: async () => {
        loaderCalls += 1
        return deMessages
      },
    })

    const snapshots = []
    function Probe({ language }) {
      const m = useMessages()
      const ui = useUiSettings()
      const hook = localesMod.useBillingMessages(language)
      snapshots.push({
        title: m.t("subscriptions.title"),
        locale: ui.locale,
        translatorLocale: m.locale,
        ready: hook.ready,
        hasBundle: hook.messages !== undefined,
      })
      return React.createElement("span", null, m.t("subscriptions.title"))
    }

    // Default (omitted language)
    const mountedDefault = await mount(
      React.createElement(
        BillingProvider,
        null,
        React.createElement(Probe, { language: undefined })
      )
    )
    assert.equal(mountedDefault.container.textContent, enMessages.subscriptions.title)
    assert.equal(snapshots.at(-1).ready, true)
    assert.equal(snapshots.at(-1).hasBundle, false)
    assert.equal(snapshots.at(-1).locale, undefined)
    await mountedDefault.unmount()

    // en-US with client Accept-Language check
    const seenHeaders = []
    const client = createBillingClient({
      baseUrl: "https://example.test/v1",
      fetch: async (_input, init) => {
        seenHeaders.push(new Headers(init.headers).get("Accept-Language"))
        return new Response(
          JSON.stringify({
            capabilities: { route_groups: {}, features: {} },
            currencies: [],
          }),
          { status: 200, headers: { "Content-Type": "application/json" } }
        )
      },
    })

    let scopedClient
    function ClientProbe() {
      scopedClient = useBillingClient()
      return React.createElement(Probe, { language: "en-US" })
    }

    const mountedEnUs = await mount(
      React.createElement(
        BillingProvider,
        { client, language: "en-US" },
        React.createElement(ClientProbe)
      )
    )
    assert.equal(mountedEnUs.container.textContent, enMessages.subscriptions.title)
    assert.equal(snapshots.at(-1).ready, true)
    assert.equal(snapshots.at(-1).hasBundle, false)
    assert.equal(snapshots.at(-1).locale, "en-US")
    assert.equal(snapshots.at(-1).translatorLocale, "en-US")
    await scopedClient.getConfig()
    assert.deepEqual(seenHeaders, ["en-US"])
    assert.equal(loaderCalls, 0)
    await mountedEnUs.unmount()
  })

  it("lazily loads built-in non-English locales (ja, zh-CN) and caches deduplicated loads", async () => {
    const snapshots = []
    function Probe({ language }) {
      const m = useMessages()
      const ui = useUiSettings()
      const hook = localesMod.useBillingMessages(language)
      snapshots.push({
        title: m.t("subscriptions.title"),
        locale: ui.locale,
        ready: hook.ready,
      })
      return React.createElement("span", null, m.t("subscriptions.title"))
    }

    // Real built-in ja locale chunk
    const mountedJa = await mount(
      React.createElement(
        BillingProvider,
        { language: "ja" },
        React.createElement(Probe, { language: "ja" })
      )
    )
    await act(async () => {
      await localesMod.loadBillingMessages("ja")
      await flushMicrotasks()
    })
    assert.equal(mountedJa.container.textContent, jaMessages.subscriptions.title)
    assert.notEqual(jaMessages.subscriptions.title, enMessages.subscriptions.title)
    assert.equal(snapshots.at(-1).ready, true)
    assert.equal(snapshots.at(-1).locale, "ja")
    assert.equal(localesMod.getLoadedBillingMessages("ja-JP"), jaMessages)
    await mountedJa.unmount()

    // Real built-in zh-CN -> zh locale chunk, with explicit locale override
    const mountedZh = await mount(
      React.createElement(
        BillingProvider,
        { language: "zh-CN" },
        React.createElement(Probe, { language: "zh-CN" })
      )
    )
    await act(async () => {
      await localesMod.loadBillingMessages("zh-CN")
      await flushMicrotasks()
    })
    assert.equal(mountedZh.container.textContent, zhMessages.subscriptions.title)
    assert.equal(snapshots.at(-1).locale, "zh-CN")
    await mountedZh.unmount()

    // Deduplication: concurrent calls invoke loader only once
    let loadCount = 0
    const d = deferred()
    localesMod._setBillingLocaleLoadersForTest({
      de: () => {
        loadCount += 1
        return d.promise
      },
    })
    const p1 = localesMod.loadBillingMessages("de")
    const p2 = localesMod.loadBillingMessages("de-DE")
    await flushMicrotasks()
    assert.equal(loadCount, 1)
    d.resolve(deMessages)
    const [r1, r2] = await Promise.all([p1, p2])
    assert.equal(r1, deMessages)
    assert.equal(r2, deMessages)
    assert.equal(await localesMod.loadBillingMessages("de"), deMessages)
    assert.equal(loadCount, 1)
  })

  it("falls back to English instead of blocking render when a locale chunk fails to load", async () => {
    let jaAttempts = 0
    const jaFailure = deferred()
    localesMod._setBillingLocaleLoadersForTest({
      ja: () => {
        jaAttempts += 1
        return jaFailure.promise
      },
      de: () => {
        throw new Error("sync chunk failure")
      },
    })

    const hookStates = []
    function Probe({ language }) {
      const m = useMessages()
      const state = localesMod.useBillingMessages(language)
      hookStates.push({ ...state, title: m.t("subscriptions.title") })
      return React.createElement("div", null, m.t("subscriptions.title"))
    }

    const mounted = await mount(
      React.createElement(
        BillingProvider,
        { language: "ja" },
        React.createElement(Probe, { language: "ja" })
      )
    )
    // While loading, BillingProvider still renders children (English fallback, never null).
    assert.equal(mounted.container.textContent, enMessages.subscriptions.title)
    assert.equal(hookStates.at(-1).ready, false)

    // Reject the chunk load: must settle cleanly with ready=true and English fallback.
    await act(async () => {
      jaFailure.reject(new Error("ChunkLoadError: failed to fetch ja.js"))
      await flushMicrotasks()
    })
    assert.equal(mounted.container.textContent, enMessages.subscriptions.title)
    assert.equal(hookStates.at(-1).ready, true)
    assert.equal(hookStates.at(-1).messages, undefined)
    assert.equal(jaAttempts, 1)

    // Subsequent loads / mounts for the failed locale settle immediately without re-fetching.
    assert.equal(await localesMod.loadBillingMessages("ja"), undefined)
    assert.equal(jaAttempts, 1)
    await mounted.unmount()

    const remounted = await mount(
      React.createElement(
        BillingProvider,
        { language: "ja" },
        React.createElement(Probe, { language: "ja" })
      )
    )
    assert.equal(remounted.container.textContent, enMessages.subscriptions.title)
    assert.equal(hookStates.at(-1).ready, true)
    assert.equal(jaAttempts, 1)
    await remounted.unmount()

    // Synchronous throw inside loader is also caught cleanly.
    assert.equal(await localesMod.loadBillingMessages("de"), undefined)
  })

  it("preserves explicit messages prop and layers it over language", async () => {
    const customOverride = {
      subscriptions: {
        title: "Custom Membership Override",
      },
    }

    function Probe() {
      const m = useMessages()
      return React.createElement(
        "div",
        null,
        `${m.t("subscriptions.title")}|${m.t("paymentMethods.title")}`
      )
    }

    // Explicit messages without language (backwards-compatible)
    const mountedOnlyMessages = await mount(
      React.createElement(
        BillingProvider,
        { messages: customOverride },
        React.createElement(Probe)
      )
    )
    assert.equal(
      mountedOnlyMessages.container.textContent,
      `Custom Membership Override|${enMessages.paymentMethods.title}`
    )
    await mountedOnlyMessages.unmount()

    // Explicit messages layered over lazy-loaded language="ja"
    const mountedLayered = await mount(
      React.createElement(
        BillingProvider,
        { language: "ja", messages: customOverride },
        React.createElement(Probe)
      )
    )
    await act(async () => {
      await localesMod.loadBillingMessages("ja")
      await flushMicrotasks()
    })
    assert.equal(
      mountedLayered.container.textContent,
      `Custom Membership Override|${jaMessages.paymentMethods.title}`
    )
    assert.notEqual(
      jaMessages.paymentMethods.title,
      enMessages.paymentMethods.title
    )

    // Array of message bundles layered over language (later wins)
    await mountedLayered.rerender(
      React.createElement(
        BillingProvider,
        {
          language: "ja",
          messages: [
            customOverride,
            { subscriptions: { title: "Second Override Wins" } },
          ],
        },
        React.createElement(Probe)
      )
    )
    assert.equal(
      mountedLayered.container.textContent,
      `Second Override Wins|${jaMessages.paymentMethods.title}`
    )
    await mountedLayered.unmount()
  })

  it("does not apply stale locale results on rapid language switching", async () => {
    const jaDeferred = deferred()
    const deDeferred = deferred()
    const esDeferred = deferred()
    const koDeferred = deferred()

    localesMod._setBillingLocaleLoadersForTest({
      ja: () => jaDeferred.promise,
      de: () => deDeferred.promise,
      es: () => esDeferred.promise,
      ko: () => koDeferred.promise,
    })

    const hookSnapshots = []
    function Probe({ language }) {
      const m = useMessages()
      const state = localesMod.useBillingMessages(language)
      hookSnapshots.push({ language, ready: state.ready, title: m.t("subscriptions.title") })
      return React.createElement("span", null, m.t("subscriptions.title"))
    }

    // 1. Start loading slow "ja", immediately switch to "de", resolve "de" first, then resolve stale "ja".
    const mounted = await mount(
      React.createElement(
        BillingProvider,
        { language: "ja" },
        React.createElement(Probe, { language: "ja" })
      )
    )
    await mounted.rerender(
      React.createElement(
        BillingProvider,
        { language: "de" },
        React.createElement(Probe, { language: "de" })
      )
    )
    await act(async () => {
      deDeferred.resolve(deMessages)
      await flushMicrotasks()
    })
    assert.equal(mounted.container.textContent, deMessages.subscriptions.title)

    // Stale "ja" resolves AFTER "de": must NOT overwrite "de".
    await act(async () => {
      jaDeferred.resolve(jaMessages)
      await flushMicrotasks()
    })
    assert.equal(mounted.container.textContent, deMessages.subscriptions.title)

    // 2. Switch to slow "es", immediately switch to "en", resolve stale "es": must stay English.
    await mounted.rerender(
      React.createElement(
        BillingProvider,
        { language: "es" },
        React.createElement(Probe, { language: "es" })
      )
    )
    await mounted.rerender(
      React.createElement(
        BillingProvider,
        { language: "en" },
        React.createElement(Probe, { language: "en" })
      )
    )
    assert.equal(mounted.container.textContent, enMessages.subscriptions.title)
    await act(async () => {
      esDeferred.resolve(esMessages())
      await flushMicrotasks()
    })
    assert.equal(mounted.container.textContent, enMessages.subscriptions.title)

    // 3. Switch to slow failing "ko" -> switch to "fr" (unsupported) or fresh slow locale
    //    Verify stale failure does not corrupt active language.
    const zhDeferred = deferred()
    localesMod._setBillingLocaleLoadersForTest({
      ko: () => koDeferred.promise,
      zh: () => zhDeferred.promise,
    })
    await mounted.rerender(
      React.createElement(
        BillingProvider,
        { language: "ko" },
        React.createElement(Probe, { language: "ko" })
      )
    )
    await mounted.rerender(
      React.createElement(
        BillingProvider,
        { language: "zh" },
        React.createElement(Probe, { language: "zh" })
      )
    )
    await act(async () => {
      koDeferred.reject(new Error("ko network failure"))
      await flushMicrotasks()
    })
    // "zh" is still pending, not falsely settled by stale "ko" failure.
    assert.equal(hookSnapshots.at(-1).language, "zh")
    assert.equal(hookSnapshots.at(-1).ready, false)

    await act(async () => {
      zhDeferred.resolve(zhMessages)
      await flushMicrotasks()
    })
    assert.equal(mounted.container.textContent, zhMessages.subscriptions.title)
    assert.equal(hookSnapshots.at(-1).ready, true)

    await mounted.unmount()
  })

  it("supports lazy language loading and English fallback in standalone BillingNotification", async () => {
    const item = {
      kind: "openrails.payment_method_failed",
      data: {
        title: "Payment failed",
        body: "Please update your card.",
        fields: [
          { key: "retry_status", value: "stopped" },
          { key: "recovery_action", value: "update_payment_method" },
        ],
      },
    }

    const mounted = await mount(
      React.createElement(BillingNotification, {
        item,
        language: "ja",
        actions: { update_payment_method: "/billing" },
      })
    )
    try {
      await act(async () => {
        await localesMod.loadBillingMessages("ja")
        await flushMicrotasks()
      })
      assert.ok(
        mounted.container.textContent.includes(
          jaMessages.billingNotifications.paymentFailed
        ),
        `expected Japanese notification heading, got: ${mounted.container.textContent}`
      )
    } finally {
      await mounted.unmount()
    }

    // Explicit messages overrides language in BillingNotification.
    const mountedOverride = await mount(
      React.createElement(BillingNotification, {
        item,
        language: "ja",
        messages: {
          billingNotifications: { paymentFailed: "Custom Alert Title" },
        },
        actions: { update_payment_method: "/billing" },
      })
    )
    try {
      assert.ok(mountedOverride.container.textContent.includes("Custom Alert Title"))
      assert.ok(
        mountedOverride.container.textContent.includes(
          jaMessages.billingNotifications.retryStopped
        )
      )
    } finally {
      await mountedOverride.unmount()
    }

    // Failed chunk falls back to English in BillingNotification too.
    localesMod._setBillingLocaleLoadersForTest({
      de: async () => {
        throw new Error("de load failed")
      },
    })
    const mountedFallback = await mount(
      React.createElement(BillingNotification, {
        item,
        language: "de",
        actions: { update_payment_method: "/billing" },
      })
    )
    try {
      await act(async () => {
        await localesMod.loadBillingMessages("de")
        await flushMicrotasks()
      })
      assert.ok(
        mountedFallback.container.textContent.includes(
          enMessages.billingNotifications.paymentFailed
        )
      )
    } finally {
      await mountedFallback.unmount()
    }
  })

  it("recognizes access_renewal_required and access_renewal_reminder notices and maps their action to resubscribe", async () => {
    for (const [kind, title] of [
      ["openrails.access_renewal_required", "Action required: renew your Pro access"],
      ["openrails.access_renewal_reminder", "Final reminder: your Pro access ends on January 15, 2027"],
    ]) {
      const item = {
        kind,
        data: {
          title,
          body: "Your Pro access ends on January 15, 2027.",
          fields: [],
        },
      }
      assert.equal(isBillingNotification(item), true)
      assert.equal(billingNotificationAction(item), "resubscribe")

      const mounted = await mount(
        React.createElement(BillingNotification, {
          item,
          actions: { resubscribe: "/plans" },
        })
      )
      try {
        assert.ok(mounted.container.textContent.includes(title))
        const link = mounted.container.querySelector("a")
        assert.equal(link?.getAttribute("href"), "/plans")
      } finally {
        await mounted.unmount()
      }
    }
  })

  it("renders the checkout payment form's status and action texts in each built-in locale", () => {
    const escape = (text) =>
      text
        .replaceAll("&", "&amp;")
        .replaceAll("<", "&lt;")
        .replaceAll(">", "&gt;")
        .replaceAll('"', "&quot;")
        .replaceAll("'", "&#x27;")
    const session = (status, payment) => ({
      id: "cs_test",
      status,
      currency: "USD",
      total: "10.00",
      invoice_id: null,
      payment_options: [],
      lines: [{ description: "Plan", amount: "10.00", price_id: "price_test" }],
      payment,
    })
    const cases = [
      [session("open", { status: "processing" }), ["processing"]],
      [
        session("expired", { status: "requires_payment_method" }),
        ["checkoutExpired"],
      ],
      [
        session("open", {
          status: "requires_action",
          next_action: { type: "authenticate", psp_id: "psp_test" },
        }),
        ["authenticate", "confirm"],
      ],
      [session("complete", { status: "succeeded" }), ["complete"]],
      [
        session("open", {
          status: "requires_action",
          next_action: { type: "solana_pay", url: "solana:test" },
        }),
        ["waitingForWallet", "scanWithWallet", "openInWallet"],
      ],
      [
        session("open", {
          status: "requires_action",
          next_action: {
            type: "redirect_to_url",
            url: "https://psp.test/pay",
            psp_id: "psp_test",
          },
        }),
        ["redirectWaitingPage", "continueToPage"],
      ],
    ]
    for (const [code, bundle] of Object.entries(localeBundles)) {
      for (const [payable, keys] of cases) {
        const html = renderToStaticMarkup(
          React.createElement(
            BillingProvider,
            { clientSecret: "test", messages: bundle },
            React.createElement(CheckoutPayment, {
              sessionId: payable.id,
              session: payable,
            })
          )
        )
        for (const text of [
          bundle.cart.total,
          ...keys.map((key) => bundle.checkout[key]),
        ]) {
          assert.ok(
            html.includes(escape(text)),
            `${code}: expected ${JSON.stringify(text)} in ${html}`
          )
        }
        if (code !== "en") {
          for (const key of keys) {
            assert.ok(
              !html.includes(escape(enMessages.checkout[key])),
              `${code}: English checkout.${key} leaked into ${html}`
            )
          }
        }
      }
    }
  })

  it("names the card fields and shows their errors in the page's language", async () => {
    // A stand-in for the gateway script: it records the configuration and
    // reports the fields as the real one does.
    let configured
    class FakeScript extends globalThis.HTMLElement {}
    globalThis.HTMLScriptElement = FakeScript
    const script = new FakeScript("script", globalThis.document)
    script.id = "openrails-collectjs"
    script.src = "https://secure.nmi.test/token/Collect.js"
    globalThis.document.head.appendChild(script)
    globalThis.document.querySelector = () => null
    globalThis.window.CollectJS = {
      configure(config) {
        configured = config
        config.fieldsAvailableCallback()
      },
      startPaymentRequest() {},
    }
    function Probe() {
      const collect = useCollectJS({
        enabled: true,
        active: true,
        tokenizationKey: "tok_test",
        scriptURL: script.src,
        selectors: { number: "#n", expiry: "#e", cvv: "#c" },
      })
      return React.createElement(
        "span",
        null,
        Object.values(collect.fieldErrors).join("|")
      )
    }
    try {
      for (const code of ["en", "de"]) {
        const bundle = localeBundles[code]
        const mounted = await mount(
          React.createElement(
            BillingProvider,
            { clientSecret: "test", messages: bundle },
            React.createElement(Probe)
          )
        )
        assert.deepEqual(
          Object.values(configured.fields).map((field) => field.title),
          [
            bundle.cardForm.cardNumber,
            bundle.cardForm.expiryDate,
            bundle.cardForm.securityCode,
          ]
        )
        assert.deepEqual(
          [
            configured.fields.ccexp.placeholder,
            configured.fields.cvv.placeholder,
          ],
          [bundle.cardForm.expiryPlaceholder, bundle.cardForm.cvc]
        )
        await act(async () => {
          configured.validationCallback(
            "ccnumber",
            false,
            "Card number is invalid"
          )
          configured.validationCallback("ccexp", false, "Field is empty")
          configured.validationCallback("cvv", false, "CVV is invalid")
        })
        const v = bundle.cardForm.validation
        assert.equal(
          mounted.container.textContent,
          [v.invalidCardNumber, v.invalidExpiry, v.invalidSecurityCode].join(
            "|"
          )
        )
        await mounted.unmount()
      }
    } finally {
      script.parentNode?.removeChild(script)
      delete globalThis.window.CollectJS
      delete globalThis.HTMLScriptElement
      delete globalThis.document.querySelector
    }
  })

  it("shows the native card fields' errors in the page's language", async () => {
    let card
    function Probe() {
      card = useCardEntry()
      return React.createElement(
        "span",
        null,
        Object.values(card.fieldErrors).join("|")
      )
    }
    const mounted = await mount(
      React.createElement(
        BillingProvider,
        { clientSecret: "test", messages: deMessages },
        React.createElement(Probe)
      )
    )
    await act(async () => {
      card.take()
    })
    const v = deMessages.cardForm.validation
    assert.equal(
      mounted.container.textContent,
      [v.invalidCardNumber, v.invalidExpiry, v.invalidSecurityCode].join("|")
    )
    await mounted.unmount()
  })

  it("renders BillingProvider with language cleanly during SSR without blocking", () => {
    function Probe() {
      const m = useMessages()
      const ui = useUiSettings()
      return React.createElement(
        "p",
        null,
        `${ui.locale}:${m.t("subscriptions.title")}`
      )
    }
    const html = renderToStaticMarkup(
      React.createElement(
        BillingProvider,
        { language: "ja-JP" },
        React.createElement(Probe)
      )
    )
    assert.equal(html, `<p>ja-JP:${enMessages.subscriptions.title}</p>`)
  })

  it("translates errors.already_owned in every shipped locale without falling back to raw server text", () => {
    const enErrorKeys = Object.keys(enMessages.errors)
    assert.ok(
      enErrorKeys.includes("already_owned"),
      "en.errors must include already_owned"
    )
    const serverErr = new BillingError(409, {
      type: "invalid_request_error",
      code: "already_owned",
      message: "Customer already holds this subscription.",
    })
    for (const [code, bundle] of Object.entries(localeBundles)) {
      for (const key of enErrorKeys) {
        assert.equal(
          typeof bundle.errors?.[key],
          "string",
          `${code}: missing errors.${key}`
        )
        assert.ok(
          bundle.errors[key].trim().length > 0,
          `${code}: empty errors.${key}`
        )
      }
      if (code !== "en") {
        assert.notEqual(
          bundle.errors.already_owned,
          enMessages.errors.already_owned,
          `${code}: errors.already_owned must be localized`
        )
      }
      const translator = createTranslator(resolveMessages(bundle))
      assert.equal(translator.error(serverErr), bundle.errors.already_owned)
      assert.notEqual(translator.error(serverErr), serverErr.message)
    }
  })

  it("passes BillingProvider language and locale override to EmbeddedPayment iframe via ?lang while preserving #pus fragment", () => {
    const iframeSrc = (html) => {
      const match = /<iframe[^>]*\ssrc="([^"]+)"/.exec(html)
      assert.ok(match, `expected iframe src in ${html}`)
      return match[1].replaceAll("&amp;", "&")
    }

    const fromProvider = renderToStaticMarkup(
      React.createElement(
        BillingProvider,
        { language: "ja" },
        React.createElement(EmbeddedPayment, {
          url: "https://pay.test/pay/cs_123#pus_secret",
        })
      )
    )
    assert.equal(
      iframeSrc(fromProvider),
      "https://pay.test/pay/cs_123?lang=ja#pus_secret"
    )

    const withPropOverride = renderToStaticMarkup(
      React.createElement(
        BillingProvider,
        { language: "ja" },
        React.createElement(EmbeddedPayment, {
          url: "https://pay.test/pay/cs_123#pus_secret",
          locale: "de-AT",
        })
      )
    )
    assert.equal(
      iframeSrc(withPropOverride),
      "https://pay.test/pay/cs_123?lang=de-AT#pus_secret"
    )

    const withExistingQuery = renderToStaticMarkup(
      React.createElement(
        BillingProvider,
        { language: "ko" },
        React.createElement(EmbeddedPayment, {
          url: "https://pay.test/pay/cs_123?theme=dark#pus_secret",
        })
      )
    )
    assert.equal(
      iframeSrc(withExistingQuery),
      "https://pay.test/pay/cs_123?theme=dark&lang=ko#pus_secret"
    )

    const keepsExistingLang = renderToStaticMarkup(
      React.createElement(
        BillingProvider,
        { language: "ja" },
        React.createElement(EmbeddedPayment, {
          url: "https://pay.test/pay/cs_123?lang=es#pus_secret",
        })
      )
    )
    assert.equal(
      iframeSrc(keepsExistingLang),
      "https://pay.test/pay/cs_123?lang=es#pus_secret"
    )

    const withoutLocale = renderToStaticMarkup(
      React.createElement(
        BillingProvider,
        null,
        React.createElement(EmbeddedPayment, {
          url: "https://pay.test/pay/cs_123#pus_secret",
        })
      )
    )
    assert.equal(
      iframeSrc(withoutLocale),
      "https://pay.test/pay/cs_123#pus_secret"
    )
  })
})

function esMessages() {
  return { subscriptions: { title: "Suscripciones" } }
}
