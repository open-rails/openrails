import assert from "node:assert/strict"
import fs from "node:fs"
import path from "node:path"
import { after, before, describe, it } from "node:test"
import React, { act } from "react"
import { createServer } from "vite"

const root = path.resolve(import.meta.dirname, "..")
const paySrcDir = path.resolve(root, "../pay/src")

function createMinimalDom() {
  class FakeEvent {
    constructor(type, init = {}) {
      this.type = type
      this.bubbles = Boolean(init.bubbles)
      this.cancelable = Boolean(init.cancelable)
      this.defaultPrevented = false
      this.target = null
      this.currentTarget = null
      this.isTrusted = false
      this._stopped = false
      this._stoppedImmediate = false
    }
    preventDefault() {
      if (this.cancelable) this.defaultPrevented = true
    }
    stopPropagation() {
      this._stopped = true
    }
    stopImmediatePropagation() {
      this._stopped = true
      this._stoppedImmediate = true
    }
  }

  class FakeClassList {
    constructor(el) {
      this._el = el
    }
    _tokens() {
      return new Set(
        (this._el.className || "").split(/\s+/).filter(Boolean)
      )
    }
    _save(set) {
      this._el.className = Array.from(set).join(" ")
    }
    add(...names) {
      const set = this._tokens()
      for (const n of names) if (n) set.add(n)
      this._save(set)
    }
    remove(...names) {
      const set = this._tokens()
      for (const n of names) set.delete(n)
      this._save(set)
    }
    toggle(name, force) {
      const set = this._tokens()
      const has = set.has(name)
      const next = force === undefined ? !has : Boolean(force)
      if (next) set.add(name)
      else set.delete(name)
      this._save(set)
      return next
    }
    contains(name) {
      return this._tokens().has(name)
    }
  }

  class FakeNode {
    constructor(nodeType, nodeName, ownerDocument) {
      this.nodeType = nodeType
      this.nodeName = nodeName
      this.ownerDocument = ownerDocument
      this.parentNode = null
      this.childNodes = []
      this._listeners = new Map()
    }
    get parentElement() {
      return this.parentNode && this.parentNode.nodeType === 1
        ? this.parentNode
        : null
    }
    get isConnected() {
      let cur = this
      while (cur) {
        if (cur.nodeType === 9) return true
        cur = cur.parentNode
      }
      return false
    }
    getRootNode() {
      let cur = this
      while (cur.parentNode) cur = cur.parentNode
      return cur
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
    compareDocumentPosition(other) {
      if (this === other) return 0
      if (this.contains(other)) return 16 | 4
      if (other.contains?.(this)) return 8 | 2
      const root = this.getRootNode()
      if (root !== other.getRootNode?.()) return 1
      const order = []
      const walk = (n) => {
        order.push(n)
        for (const c of n.childNodes) walk(c)
      }
      walk(root)
      return order.indexOf(this) < order.indexOf(other) ? 4 : 2
    }
    addEventListener(type, fn, opts) {
      const capture = typeof opts === "boolean" ? opts : Boolean(opts?.capture)
      const key = `${type}:${capture ? "1" : "0"}`
      let set = this._listeners.get(key)
      if (!set) {
        set = new Set()
        this._listeners.set(key, set)
      }
      set.add(fn)
    }
    removeEventListener(type, fn, opts) {
      const capture = typeof opts === "boolean" ? opts : Boolean(opts?.capture)
      const key = `${type}:${capture ? "1" : "0"}`
      this._listeners.get(key)?.delete(fn)
    }
    _invoke(type, capture, event) {
      const key = `${type}:${capture ? "1" : "0"}`
      const set = this._listeners.get(key)
      if (!set) return
      event.currentTarget = this
      for (const fn of Array.from(set)) {
        if (event._stoppedImmediate) break
        if (typeof fn === "function") fn.call(this, event)
        else if (fn && typeof fn.handleEvent === "function") fn.handleEvent(event)
      }
    }
    dispatchEvent(event) {
      event.target = this
      const path = []
      let cur = this
      while (cur) {
        path.push(cur)
        cur = cur.parentNode
      }
      if (this.ownerDocument?.defaultView) path.push(this.ownerDocument.defaultView)
      for (let i = path.length - 1; i >= 0; i--) {
        if (event._stopped) break
        path[i]._invoke(event.type, true, event)
      }
      if (!event._stopped) {
        this._invoke(event.type, false, event)
      }
      if (event.bubbles) {
        for (let i = 1; i < path.length; i++) {
          if (event._stopped) break
          path[i]._invoke(event.type, false, event)
        }
      }
      return !event.defaultPrevented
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
    constructor(
      tagName,
      ownerDocument,
      namespaceURI = "http://www.w3.org/1999/xhtml"
    ) {
      super(1, tagName.toUpperCase(), ownerDocument)
      this.tagName = tagName.toUpperCase()
      this.namespaceURI = namespaceURI
      this.attributes = new Map()
      this.style = {
        setProperty(k, v) {
          this[k] = v
        },
        removeProperty(k) {
          delete this[k]
        },
      }
      this.id = ""
      this.nonce = ""
      this.className = ""
      this.classList = new FakeClassList(this)
      this.disabled = false
      this.checked = false
      this.value = ""
      this.type = ""
      this.scrollHeight = 400
    }
    get children() {
      return this.childNodes.filter((c) => c.nodeType === 1)
    }
    get options() {
      return this.querySelectorAll("OPTION")
    }
    setAttribute(name, value) {
      const str = String(value)
      this.attributes.set(name, str)
      if (name === "id") this.id = str
      if (name === "class") this.className = str
      if (name === "disabled") this.disabled = true
      if (name === "value") this.value = str
      if (name === "type") this.type = str
    }
    removeAttribute(name) {
      this.attributes.delete(name)
      if (name === "id") this.id = ""
      if (name === "class") this.className = ""
      if (name === "disabled") this.disabled = false
    }
    getAttribute(name) {
      return this.attributes.get(name) ?? null
    }
    hasAttribute(name) {
      return this.attributes.has(name)
    }
    getBoundingClientRect() {
      return { top: 0, left: 0, right: 100, bottom: 20, width: 100, height: 20 }
    }
    matches(selector) {
      if (selector.startsWith("[") && selector.endsWith("]")) {
        const inner = selector.slice(1, -1)
        const eq = inner.indexOf("=")
        if (eq === -1) return this.hasAttribute(inner)
        const k = inner.slice(0, eq)
        const v = inner.slice(eq + 1).replace(/^["']|["']$/g, "")
        return this.getAttribute(k) === v
      }
      return this.tagName === selector.toUpperCase()
    }
    closest(selector) {
      let cur = this
      while (cur && cur.nodeType === 1) {
        if (cur.matches(selector)) return cur
        cur = cur.parentNode
      }
      return null
    }
    querySelectorAll(selector) {
      const out = []
      const walk = (node) => {
        for (const child of node.childNodes) {
          if (child.nodeType === 1) {
            if (child.matches(selector)) out.push(child)
            walk(child)
          }
        }
      }
      walk(this)
      return out
    }
    querySelector(selector) {
      return this.querySelectorAll(selector)[0] ?? null
    }
    focus() {
      if (this.ownerDocument) this.ownerDocument.activeElement = this
    }
    blur() {
      if (this.ownerDocument && this.ownerDocument.activeElement === this) {
        this.ownerDocument.activeElement = this.ownerDocument.body
      }
    }
    click() {
      this.dispatchEvent(
        new FakeEvent("click", { bubbles: true, cancelable: true })
      )
    }
  }

  class FakeIFrameElement extends FakeElement {}

  class FakeDocument extends FakeNode {
    constructor() {
      super(9, "#document", null)
      this.ownerDocument = null
      this.visibilityState = "visible"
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
    querySelectorAll(selector) {
      return this.documentElement.querySelectorAll(selector)
    }
    querySelector(selector) {
      return this.documentElement.querySelector(selector)
    }
  }

  const document = new FakeDocument()
  const windowListeners = new Map()
  const window = {
    document,
    Node: FakeNode,
    Element: FakeElement,
    HTMLElement: FakeElement,
    HTMLIFrameElement: FakeIFrameElement,
    Document: FakeDocument,
    Event: FakeEvent,
    MouseEvent: FakeEvent,
    PointerEvent: FakeEvent,
    KeyboardEvent: FakeEvent,
    CustomEvent: FakeEvent,
    _listeners: windowListeners,
    addEventListener(type, fn, opts) {
      const capture = typeof opts === "boolean" ? opts : Boolean(opts?.capture)
      const key = `${type}:${capture ? "1" : "0"}`
      let set = windowListeners.get(key)
      if (!set) {
        set = new Set()
        windowListeners.set(key, set)
      }
      set.add(fn)
    },
    removeEventListener(type, fn, opts) {
      const capture = typeof opts === "boolean" ? opts : Boolean(opts?.capture)
      const key = `${type}:${capture ? "1" : "0"}`
      windowListeners.get(key)?.delete(fn)
    },
    _invoke(type, capture, event) {
      const key = `${type}:${capture ? "1" : "0"}`
      const set = windowListeners.get(key)
      if (!set) return
      event.currentTarget = window
      for (const fn of Array.from(set)) {
        if (event._stoppedImmediate) break
        if (typeof fn === "function") fn.call(window, event)
      }
    },
    dispatchEvent(event) {
      this._invoke(event.type, false, event)
      return !event.defaultPrevented
    },
    getComputedStyle() {
      return {
        getPropertyValue: () => "",
        overflow: "visible",
        overflowX: "visible",
        overflowY: "visible",
        position: "static",
      }
    },
    matchMedia() {
      return {
        matches: false,
        addEventListener() {},
        removeEventListener() {},
      }
    },
    setTimeout: (...args) => globalThis.setTimeout(...args),
    clearTimeout: (...args) => globalThis.clearTimeout(...args),
    queueMicrotask,
    requestAnimationFrame: (cb) => globalThis.setTimeout(() => cb(Date.now()), 0),
    cancelAnimationFrame: (id) => globalThis.clearTimeout(id),
    navigator: {
      userAgent: "node",
      language: "en-US",
      languages: ["en-US"],
    },
    location: {
      origin: "https://pay.example.test",
      pathname: "/pay/cs_1",
      hostname: "pay.example.test",
      href: "https://pay.example.test/pay/cs_1",
      replace() {},
      assign() {},
    },
  }
  window.parent = window
  window.self = window
  window.top = window
  document.defaultView = window

  class FakeResizeObserver {
    observe() {}
    disconnect() {}
    unobserve() {}
  }

  return {
    window,
    document,
    FakeElement,
    FakeIFrameElement,
    FakeNode,
    FakeEvent,
    FakeResizeObserver,
  }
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

async function flushMicrotasks(turns = 12) {
  for (let i = 0; i < turns; i++) {
    await Promise.resolve()
  }
}

const jsonResponse = (body, status = 200) =>
  new Response(JSON.stringify(body), {
    status,
    headers: { "Content-Type": "application/json" },
  })

function findAll(node, predicate, out = []) {
  if (!node) return out
  if (node.nodeType === 1 && predicate(node)) out.push(node)
  for (const child of node.childNodes ?? []) findAll(child, predicate, out)
  return out
}

function findFirst(node, predicate) {
  return findAll(node, predicate)[0] ?? null
}

function clickButtonByText(rootNode, text) {
  const btn = findFirst(
    rootNode,
    (el) => el.tagName === "BUTTON" && el.textContent.trim().includes(text)
  )
  assert.ok(btn, `expected button matching "${text}"`)
  btn.click()
  return btn
}

const basePublicConfig = {
  capabilities: { route_groups: {}, features: {} },
  currencies: [{ code: "USD", decimals: 6, minor_decimals: 2 }],
}

const baseCustomerConfig = {
  merchant: {
    display_name: "Acme Store",
    embed_origins: ["https://merchant.test"],
  },
  payment: {
    psps: [
      {
        psp_id: "psp_stripe",
        key: "stripe-main",
        rail: "stripe",
        card_vault: "stripe",
        display_name: "Stripe",
        flow: "elements",
        config: { publishable_key: "pk_test_123" },
      },
      {
        psp_id: "psp_hosted",
        key: "hosted-main",
        rail: "ccbill",
        card_vault: "ccbill",
        display_name: "Hosted Checkout",
        flow: "redirect",
      },
    ],
  },
}

let ssr
let createRoot
let dom
let BillingProvider
let BillingContext
let createBillingClient
let useAccount
let useInvoices
let useBillingContext
let useRemote
let InvoicesPanel
let ShippingPicker
let Cart
let BuyButton
let PAYMENT_COMPLETE_MESSAGE
let PayApp
let resolvePayLanguage

const savedGlobals = {}

before(async () => {
  dom = createMinimalDom()
  for (const key of [
    "window",
    "document",
    "HTMLElement",
    "HTMLIFrameElement",
    "Element",
    "Node",
    "Event",
    "MouseEvent",
    "PointerEvent",
    "KeyboardEvent",
    "CustomEvent",
    "ResizeObserver",
    "requestAnimationFrame",
    "cancelAnimationFrame",
    "navigator",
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
  globalThis.Event = dom.FakeEvent
  globalThis.MouseEvent = dom.FakeEvent
  globalThis.PointerEvent = dom.FakeEvent
  globalThis.KeyboardEvent = dom.FakeEvent
  globalThis.CustomEvent = dom.FakeEvent
  globalThis.ResizeObserver = dom.FakeResizeObserver
  globalThis.requestAnimationFrame = dom.window.requestAnimationFrame
  globalThis.cancelAnimationFrame = dom.window.cancelAnimationFrame
  Object.defineProperty(globalThis, "navigator", {
    configurable: true,
    value: dom.window.navigator,
  })
  globalThis.IS_REACT_ACT_ENVIRONMENT = true

  ;({ createRoot } = await import("react-dom/client"))

  const virtualPayPrefix = path.join(root, "__pay_src__") + path.sep
  ssr = await createServer({
    root,
    configFile: path.join(root, "vite.config.ts"),
    plugins: [
      {
        name: "load-pay-under-billing-ui-root",
        enforce: "pre",
        resolveId(source, importer) {
          if (source === "/__pay_src__/app.tsx") {
            return path.join(virtualPayPrefix, "app.tsx")
          }
          if (
            importer &&
            importer.startsWith(virtualPayPrefix) &&
            source.startsWith(".")
          ) {
            const base = path.resolve(
              paySrcDir,
              path.relative(virtualPayPrefix, path.dirname(importer)),
              source
            )
            for (const ext of ["", ".ts", ".tsx"]) {
              if (fs.existsSync(base + ext)) {
                return path.join(
                  virtualPayPrefix,
                  path.relative(paySrcDir, base + ext)
                )
              }
            }
          }
          return null
        },
        load(id) {
          if (id.startsWith(virtualPayPrefix)) {
            const realPath = path.join(
              paySrcDir,
              path.relative(virtualPayPrefix, id)
            )
            return fs.readFileSync(realPath, "utf8")
          }
          return null
        },
      },
    ],
    resolve: {
      alias: [
        {
          find: "@openrails/billing-ui/client",
          replacement: path.join(root, "src/client/index.ts"),
        },
        {
          find: "@openrails/billing-ui",
          replacement: path.join(root, "src/index.ts"),
        },
      ],
    },
    logLevel: "silent",
    server: { middlewareMode: true },
    appType: "custom",
  })

  ;({ BillingProvider } = await ssr.ssrLoadModule("/src/react/provider.tsx"))
  ;({ BillingContext, useBillingContext } = await ssr.ssrLoadModule(
    "/src/react/context.ts"
  ))
  ;({ createBillingClient } = await ssr.ssrLoadModule("/src/client/client.ts"))
  ;({ useAccount, useInvoices } = await ssr.ssrLoadModule(
    "/src/react/hooks.ts"
  ))
  ;({ useRemote } = await ssr.ssrLoadModule("/src/react/remote.ts"))
  ;({ InvoicesPanel } = await ssr.ssrLoadModule(
    "/src/account/invoices-panel.tsx"
  ))
  ;({ ShippingPicker } = await ssr.ssrLoadModule(
    "/src/components/shipping-picker.tsx"
  ))
  ;({ Cart } = await ssr.ssrLoadModule("/src/cart.tsx"))
  ;({ BuyButton } = await ssr.ssrLoadModule("/src/buy-button.tsx"))
  ;({ PAYMENT_COMPLETE_MESSAGE } = await ssr.ssrLoadModule(
    "/src/embedded-payment.tsx"
  ))
  ;({ App: PayApp, resolveLanguage: resolvePayLanguage } =
    await ssr.ssrLoadModule("/__pay_src__/app.tsx"))
})

after(async () => {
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
    await flushMicrotasks()
  })
  return {
    container,
    async rerender(nextElement) {
      await act(async () => {
        rootInstance.render(nextElement)
        await flushMicrotasks()
      })
    },
    async unmount() {
      await act(async () => {
        rootInstance.unmount()
        await flushMicrotasks()
      })
      container.parentNode?.removeChild(container)
    },
  }
}

describe("buyer billing-ui and payment page regressions", () => {
  it("F08: isolates BillingProvider sessions across sessionKey switches and discards late responses", async () => {
    const origFetch = globalThis.fetch
    const seenAuth = []
    const userADeferred = deferred()
    let secretACalls = 0
    let secretBCalls = 0
    let mountCount = 0

    globalThis.fetch = async (input, init) => {
      const auth = new Headers(init?.headers).get("Authorization")
      seenAuth.push({ url: String(input), auth })
      if (auth === "Bearer csess_user_a") {
        // Deliberately ignore AbortSignal so we prove late responses are discarded too.
        const body = await userADeferred.promise
        return jsonResponse(body)
      }
      if (auth === "Bearer csess_user_b") {
        return jsonResponse({
          id: "cus_b",
          credit_balances: [],
          default_payment_method_id: null,
          low_balance_lines: [],
        })
      }
      throw new Error(`unexpected auth ${auth}`)
    }

    let lastCtxVersion = -1
    let lastAccount = null
    function Probe() {
      const ctx = useBillingContext()
      const { account, loading } = useAccount()
      React.useEffect(() => {
        mountCount += 1
      }, [])
      lastCtxVersion = ctx.version
      lastAccount = account
      return React.createElement(
        "div",
        { "data-testid": "probe" },
        loading ? "loading" : (account?.id ?? "none")
      )
    }

    const fetchA = async () => {
      secretACalls += 1
      return {
        client_secret: "csess_user_a",
        expires_at: new Date(Date.now() + 600_000).toISOString(),
      }
    }
    const fetchB = async () => {
      secretBCalls += 1
      return {
        client_secret: "csess_user_b",
        expires_at: new Date(Date.now() + 600_000).toISOString(),
      }
    }

    try {
      const mounted = await mount(
        React.createElement(
          BillingProvider,
          {
            baseUrl: "https://api.example.test/v1",
            sessionKey: "user-a",
            fetchClientSecret: fetchA,
            config: basePublicConfig,
            customerConfig: baseCustomerConfig,
          },
          React.createElement(Probe)
        )
      )

      assert.equal(mountCount, 1)
      assert.equal(secretACalls, 1)
      assert.equal(mounted.container.textContent, "loading")

      // Re-rendering with the SAME sessionKey and a fresh inline fetcher keeps
      // the cached secret and does not remount children.
      await mounted.rerender(
        React.createElement(
          BillingProvider,
          {
            baseUrl: "https://api.example.test/v1",
            sessionKey: "user-a",
            fetchClientSecret: async () => fetchA(),
            config: basePublicConfig,
            customerConfig: baseCustomerConfig,
          },
          React.createElement(Probe)
        )
      )
      assert.equal(mountCount, 1)
      assert.equal(secretACalls, 1)

      // Switch to user-b while user-a's /v1/me request is still in flight.
      await mounted.rerender(
        React.createElement(
          BillingProvider,
          {
            baseUrl: "https://api.example.test/v1",
            sessionKey: "user-b",
            fetchClientSecret: fetchB,
            config: basePublicConfig,
            customerConfig: baseCustomerConfig,
          },
          React.createElement(Probe)
        )
      )

      assert.equal(mountCount, 2)
      assert.equal(secretBCalls, 1)
      assert.equal(lastCtxVersion, 0)
      assert.equal(mounted.container.textContent, "cus_b")
      assert.equal(lastAccount?.id, "cus_b")
      assert.ok(
        seenAuth.some((c) => c.auth === "Bearer csess_user_b"),
        "user-b must fetch with user-b's secret, never user-a's cached token"
      )

      // Now resolve user-a's stale in-flight response AFTER switching to user-b.
      await act(async () => {
        userADeferred.resolve({
          id: "cus_a",
          credit_balances: [],
          default_payment_method_id: null,
          low_balance_lines: [],
        })
        await flushMicrotasks()
      })
      assert.equal(mounted.container.textContent, "cus_b")
      assert.equal(lastAccount?.id, "cus_b")

      await mounted.unmount()
    } finally {
      globalThis.fetch = origFetch
    }
  })

  it("F08: useRemote and useInvoices (useCursorList) drop prior data and ignore late responses when client changes", async () => {
    const remoteADef = deferred()
    const listADef = deferred()
    const listBDef = deferred()
    const invA = {
      id: "in_a_1",
      customer_id: "cus_a",
      origin: "checkout",
      collection_method: "charge_automatically",
      status: "paid",
      currency: "USD",
      total: "10.00",
      lines: [],
      payment: { status: "succeeded" },
      created_at: "2026-01-01T00:00:00Z",
    }
    const invB = {
      ...invA,
      id: "in_b_1",
      customer_id: "cus_b",
    }

    const clientA = createBillingClient({
      baseUrl: "https://api.example.test/v1",
      fetch: async () => jsonResponse(await listADef.promise),
    })
    const clientB = createBillingClient({
      baseUrl: "https://api.example.test/v1",
      fetch: async () => jsonResponse(await listBDef.promise),
    })

    const snapshots = []
    function DirectHooksProbe({ activeClient }) {
      const remote = useRemote(
        "acct",
        () =>
          activeClient === clientA
            ? remoteADef.promise
            : Promise.resolve("remote-b"),
        activeClient
      )
      const invoices = useInvoices()
      snapshots.push({
        remoteData: remote.data,
        remoteLoading: remote.loading,
        invoiceIds: invoices.invoices?.map((i) => i.id) ?? null,
        invoicesLoading: invoices.loading,
      })
      return React.createElement(
        "div",
        null,
        `${remote.data ?? "null"}|${invoices.invoices?.map((i) => i.id).join(",") ?? "null"}`
      )
    }

    const mkCtx = (client) => ({
      client,
      version: 0,
      versions: {
        subscriptions: 0,
        paymentMethods: 0,
        payments: 0,
        invoices: 0,
        usage: 0,
        entitlements: 0,
        allowances: 0,
        wallet: 0,
        mandates: 0,
        discounts: 0,
      },
      notify() {},
      refresh() {},
      config: null,
      customerConfig: null,
    })

    const mounted = await mount(
      React.createElement(
        BillingContext.Provider,
        { value: mkCtx(clientA) },
        React.createElement(DirectHooksProbe, { activeClient: clientA })
      )
    )

    // Switch client directly in BillingContext without remounting the hook tree.
    await mounted.rerender(
      React.createElement(
        BillingContext.Provider,
        { value: mkCtx(clientB) },
        React.createElement(DirectHooksProbe, { activeClient: clientB })
      )
    )
    // While clientB's invoice list is still loading, clientA's data must not show.
    assert.equal(snapshots.at(-1).remoteData, "remote-b")
    assert.equal(snapshots.at(-1).invoiceIds, null)

    // Late responses from clientA must be ignored completely.
    await act(async () => {
      remoteADef.resolve("remote-a-stale")
      listADef.resolve({ data: [invA], next_cursor: null })
      await flushMicrotasks()
    })
    assert.equal(snapshots.at(-1).remoteData, "remote-b")
    assert.equal(snapshots.at(-1).invoiceIds, null)

    await act(async () => {
      listBDef.resolve({ data: [invB], next_cursor: null })
      await flushMicrotasks()
    })
    assert.equal(mounted.container.textContent, "remote-b|in_b_1")
    await mounted.unmount()
  })

  it("F09 & F10 residual: InvoicesPanel displays top-level amount_due and Pay Now fetches full invoice detail", async () => {
    const requestedPaths = []
    const partialCreditInv = {
      id: "in_partial_credit",
      customer_id: "cus_1",
      origin: "merchant",
      collection_owner: "engine",
      collection_method: "send_invoice",
      status: "open",
      number: 101,
      currency: "USD",
      total: "25.00",
      credited_amount: "10.00",
      amount_due: "15.00",
      lines: [
        {
          id: "il_1",
          description: "Pro Plan",
          unit_amount: "25.00",
          amount: "25.00",
          quantity: 1,
        },
      ],
      payment: { status: "requires_payment_method" },
      // List endpoint deliberately returns empty payment_options.
      payment_options: [],
      created_at: "2026-01-01T00:00:00Z",
    }
    const fullyCreditedOpenInv = {
      ...partialCreditInv,
      id: "in_full_credit",
      number: 102,
      total: "20.00",
      credited_amount: "20.00",
      amount_due: "0",
    }
    const detailInv = {
      ...partialCreditInv,
      payment_options: [
        {
          psp_id: "psp_hosted",
          rail: "ccbill",
          accepts: ["redirect"],
        },
      ],
    }

    const client = createBillingClient({
      baseUrl: "https://api.example.test/v1",
      fetch: async (input) => {
        const pathname = new URL(String(input)).pathname
        requestedPaths.push(pathname)
        if (pathname === "/v1/me/invoices") {
          return jsonResponse({
            data: [partialCreditInv, fullyCreditedOpenInv],
            next_cursor: null,
          })
        }
        if (pathname === "/v1/me/invoices/in_partial_credit") {
          return jsonResponse(detailInv)
        }
        if (pathname === "/v1/me/payment-methods") {
          return jsonResponse({ data: [], next_cursor: null })
        }
        throw new Error(`unexpected ${pathname}`)
      },
    })

    const mounted = await mount(
      React.createElement(
        BillingProvider,
        {
          client,
          config: basePublicConfig,
          customerConfig: baseCustomerConfig,
        },
        React.createElement(InvoicesPanel, { savedPaymentMethods: false })
      )
    )

    // F10 residual: partially credited non-usage invoice must display $15.00 due (not $25.00).
    const rows = findAll(
      mounted.container,
      (el) => el.getAttribute("data-testid") === "invoice-row"
    )
    assert.equal(rows.length, 2)
    const partialDue = findFirst(
      rows[0],
      (el) => el.getAttribute("data-testid") === "invoice-amount-due"
    )
    assert.ok(partialDue, "expected amount due row for partially credited invoice")
    assert.ok(
      partialDue.textContent.includes("$15.00"),
      `expected $15.00 due, got: ${partialDue.textContent}`
    )
    assert.equal(partialDue.textContent.includes("$25.00"), false)

    // Fully credited open invoice (amount_due: "0") should not show a non-zero amount due.
    const zeroDue = findFirst(
      rows[1],
      (el) => el.getAttribute("data-testid") === "invoice-amount-due"
    )
    assert.equal(zeroDue, null)

    // F09: Clicking Pay now must fetch GET /v1/me/invoices/in_partial_credit (not reuse empty list row).
    await act(async () => {
      clickButtonByText(rows[0], "Pay now")
      // Allow React.lazy(() => import("#orck/invoice-payment")) + detail fetch to resolve.
      await new Promise((r) => setTimeout(r, 25))
      await flushMicrotasks()
    })

    assert.ok(
      requestedPaths.includes("/v1/me/invoices/in_partial_credit"),
      `expected GET /v1/me/invoices/in_partial_credit, saw: ${JSON.stringify(requestedPaths)}`
    )
    const bodyText = dom.document.body.textContent
    assert.ok(
      bodyText.includes("Hosted Checkout"),
      `expected fetched payment option to render, body was: ${bodyText}`
    )
    assert.equal(
      bodyText.includes("Secure card entry is unavailable"),
      false,
      "must not show unavailable when detail endpoint returns payment_options"
    )

    await mounted.unmount()
  })

  it("F11: ShippingPicker strictly shows session.shipping_address, matches all fields including line2, and reverts on PATCH error", async () => {
    const savedDefault = {
      id: "addr_default",
      customer_id: "cus_1",
      label: "Home",
      recipient_name: "Ada Lovelace",
      phone: "555-0100",
      address: {
        line1: "100 Main St",
        line2: "Apt 2A",
        city: "Austin",
        state: "TX",
        postal_code: "78701",
        country: "US",
      },
      default: true,
      created_at: "2026-01-01T00:00:00Z",
      updated_at: "2026-01-01T00:00:00Z",
    }
    const savedWork = {
      id: "addr_work",
      customer_id: "cus_1",
      label: "Work",
      recipient_name: "Ada Lovelace",
      phone: "555-0199",
      address: {
        line1: "200 Congress Ave",
        line2: "Floor 9",
        city: "Austin",
        state: "TX",
        postal_code: "78701",
        country: "US",
      },
      default: false,
      created_at: "2026-01-01T00:00:00Z",
      updated_at: "2026-01-01T00:00:00Z",
    }

    let failNextPatch = false
    const patchCalls = []
    const makeSession = (shippingAddress) => ({
      id: "cs_ship_1",
      customer_id: "cus_1",
      origin: "customer",
      status: "open",
      revision: 1,
      invoice_id: null,
      currency: "USD",
      total: "30.00",
      collect_shipping: true,
      shipping_address: shippingAddress,
      shipping_options: [],
      lines: [],
      payment: { status: "requires_payment_method" },
      expires_at: "2026-01-02T00:00:00Z",
      created_at: "2026-01-01T00:00:00Z",
    })

    const client = createBillingClient({
      baseUrl: "https://api.example.test/v1",
      fetch: async (input, init) => {
        const pathname = new URL(String(input)).pathname
        const method = init?.method ?? "GET"
        if (pathname === "/v1/me/addresses" && method === "GET") {
          return jsonResponse({ data: [savedDefault, savedWork], next_cursor: null })
        }
        if (pathname === "/v1/me/checkout-sessions/cs_ship_1" && method === "PATCH") {
          const body = JSON.parse(String(init.body))
          patchCalls.push(body)
          if (failNextPatch) {
            return jsonResponse(
              {
                error: {
                  type: "invalid_request_error",
                  code: "shipping_calculation_failed",
                  message: "Cannot ship to that address.",
                },
              },
              400
            )
          }
          const chosen =
            body.shipping_address_id === "addr_work"
              ? {
                  recipient_name: savedWork.recipient_name,
                  phone: savedWork.phone,
                  ...savedWork.address,
                }
              : body.shipping_address
          return jsonResponse(makeSession(chosen))
        }
        throw new Error(`unexpected ${method} ${pathname}`)
      },
    })

    function Harness({ initialSession }) {
      const [session, setSession] = React.useState(initialSession)
      return React.createElement(
        BillingProvider,
        {
          client,
          config: basePublicConfig,
          customerConfig: baseCustomerConfig,
        },
        React.createElement(ShippingPicker, {
          client,
          session,
          formatMoney: (v) => `$${v}`,
          onUpdated: setSession,
        })
      )
    }

    const checkedRadioFor = (container) => {
      const checked = findFirst(
        container,
        (el) =>
          el.getAttribute("data-slot") === "radio-group-item" &&
          (el.getAttribute("aria-checked") === "true" ||
            el.hasAttribute("data-checked"))
      )
      return checked?.closest("LABEL")?.getAttribute("for") ?? null
    }

    // 1. Session has an address differing ONLY by line2 ("Apt 4B" vs default's "Apt 2A").
    // Must NOT fall back to savedDefault; must display the unmatched confirmed snapshot as active.
    const unmatchedLine2 = makeSession({
      recipient_name: "Ada Lovelace",
      phone: "555-0100",
      line1: "100 Main St",
      line2: "Apt 4B",
      city: "Austin",
      state: "TX",
      postal_code: "78701",
      country: "US",
    })
    const m1 = await mount(
      React.createElement(Harness, { initialSession: unmatchedLine2 })
    )
    assert.equal(checkedRadioFor(m1.container), "orck-ship-cs_ship_1-addr-current")
    const currentRow = findFirst(
      m1.container,
      (el) => el.getAttribute("data-testid") === "shipping-current-address"
    )
    assert.ok(currentRow, "unmatched confirmed address must be displayed")
    assert.ok(currentRow.textContent.includes("Apt 4B"))
    assert.ok(m1.container.textContent.includes("Apt 2A"))

    // 2. Switching to savedWork when PATCH fails must NOT leave savedWork highlighted:
    // selection must revert back to the confirmed current address and show the error.
    failNextPatch = true
    const workLabel = findFirst(
      m1.container,
      (el) =>
        el.tagName === "LABEL" &&
        el.getAttribute("for") === "orck-ship-cs_ship_1-addr-addr_work"
    )
    const workRadio = findFirst(
      workLabel,
      (el) => el.getAttribute("data-slot") === "radio-group-item"
    )
    assert.ok(workRadio)
    await act(async () => {
      workRadio.click()
      await flushMicrotasks()
    })
    assert.equal(patchCalls.length, 1)
    assert.equal(patchCalls[0].shipping_address_id, "addr_work")
    assert.equal(
      checkedRadioFor(m1.container),
      "orck-ship-cs_ship_1-addr-current",
      "failed PATCH must revert selection back to confirmed destination"
    )
    assert.ok(m1.container.textContent.includes("Cannot ship to that address."))
    await m1.unmount()

    // 3. When session.shipping_address is absent/null, saved default IS auto-selected.
    const noAddrSession = makeSession(null)
    const m2 = await mount(
      React.createElement(Harness, { initialSession: noAddrSession })
    )
    assert.equal(checkedRadioFor(m2.container), "orck-ship-cs_ship_1-addr-addr_default")
    await m2.unmount()
  })

  it("F22: Cart preserves idempotency key and frozen payload on unanswered errors and rotates on definitive refusal", async () => {
    const draftV1 = {
      id: "cs_draft_1",
      customer_id: "cus_1",
      origin: "customer",
      status: "draft",
      revision: 3,
      invoice_id: null,
      currency: "USD",
      total: "19.99",
      amount_due: "19.99",
      lines: [
        {
          price_id: "price_pro",
          description: "Pro Pack",
          unit_amount: "19.99",
          amount: "19.99",
          quantity: 1,
        },
      ],
      payment: { status: "requires_payment_method" },
      expires_at: "2026-01-02T00:00:00Z",
      created_at: "2026-01-01T00:00:00Z",
    }
    const frozenSession = {
      ...draftV1,
      status: "open",
    }

    let draftReads = 0
    let freezeAttempt = 0
    let draftStillExists = true
    const freezeRequests = []

    const client = createBillingClient({
      baseUrl: "https://api.example.test/v1",
      fetch: async (input, init) => {
        const pathname = new URL(String(input)).pathname
        const method = init?.method ?? "GET"
        if (pathname === "/v1/me/checkout-sessions/draft" && method === "GET") {
          draftReads += 1
          if (!draftStillExists) {
            return jsonResponse(
              { error: { type: "invalid_request_error", code: "resource_not_found", message: "No draft." } },
              404
            )
          }
          return jsonResponse(draftV1)
        }
        if (pathname === "/v1/me/checkout-sessions" && method === "POST") {
          freezeAttempt += 1
          freezeRequests.push({
            idempotencyKey: new Headers(init.headers).get("Idempotency-Key"),
            body: JSON.parse(String(init.body)),
          })
          if (freezeAttempt === 1) {
            // Simulate server committing freeze (draft gone) before transport drops.
            draftStillExists = false
            throw new TypeError("Failed to fetch")
          }
          if (freezeAttempt === 2) {
            // Simulate 409 idempotency_key_in_use while first commit is still completing.
            return jsonResponse(
              {
                error: {
                  type: "idempotency_error",
                  code: "idempotency_key_in_use",
                  message: "Request in flight.",
                },
              },
              409
            )
          }
          // Third attempt replays the same idempotency key and recovers the open session.
          return jsonResponse(frozenSession)
        }
        throw new Error(`unexpected ${method} ${pathname}`)
      },
    })

    const checkedOut = []
    const mounted = await mount(
      React.createElement(
        BillingProvider,
        {
          client,
          config: basePublicConfig,
          customerConfig: baseCustomerConfig,
        },
        React.createElement(Cart, {
          attribution: { utm_source: "newsletter" },
          onCheckout: (s) => checkedOut.push(s),
        })
      )
    )
    assert.equal(draftReads, 1)
    assert.ok(mounted.container.textContent.includes("Pro Pack"))

    // Attempt 1: transport error after server commit.
    await act(async () => {
      const form = findFirst(mounted.container, (el) => el.tagName === "FORM")
      assert.ok(form)
      form.dispatchEvent(
        new dom.FakeEvent("submit", { bubbles: true, cancelable: true })
      )
      await flushMicrotasks()
    })
    assert.equal(
      draftReads,
      1,
      "unanswered freeze error must NOT refetch draft and wipe cart"
    )
    assert.ok(mounted.container.textContent.includes("Pro Pack"))
    assert.equal(mounted.container.textContent.includes("Your cart is empty"), false)

    // Attempt 2: 409 idempotency_key_in_use — still unanswered, must preserve key.
    await act(async () => {
      const form = findFirst(mounted.container, (el) => el.tagName === "FORM")
      form.dispatchEvent(
        new dom.FakeEvent("submit", { bubbles: true, cancelable: true })
      )
      await flushMicrotasks()
    })
    assert.equal(draftReads, 1)

    // Attempt 3: succeeds with identical key and payload, recovering open session!
    await act(async () => {
      const form = findFirst(mounted.container, (el) => el.tagName === "FORM")
      form.dispatchEvent(
        new dom.FakeEvent("submit", { bubbles: true, cancelable: true })
      )
      await flushMicrotasks()
    })
    assert.equal(freezeRequests.length, 3)
    assert.equal(
      freezeRequests[1].idempotencyKey,
      freezeRequests[0].idempotencyKey
    )
    assert.equal(
      freezeRequests[2].idempotencyKey,
      freezeRequests[0].idempotencyKey
    )
    assert.deepEqual(freezeRequests[2].body, freezeRequests[0].body)
    assert.equal(checkedOut.length, 1)
    assert.equal(checkedOut[0].id, "cs_draft_1")
    await mounted.unmount()

    // Definitive refusal (409 total_changed) MUST rotate idempotency key and refetch draft.
    const refusalKeys = []
    let refusalDraftReads = 0
    const draftV2 = { ...draftV1, revision: 4, total: "24.99", amount_due: "24.99" }
    const refusalClient = createBillingClient({
      baseUrl: "https://api.example.test/v1",
      fetch: async (input, init) => {
        const pathname = new URL(String(input)).pathname
        const method = init?.method ?? "GET"
        if (pathname === "/v1/me/checkout-sessions/draft" && method === "GET") {
          refusalDraftReads += 1
          return jsonResponse(refusalDraftReads === 1 ? draftV1 : draftV2)
        }
        if (pathname === "/v1/me/checkout-sessions" && method === "POST") {
          refusalKeys.push(new Headers(init.headers).get("Idempotency-Key"))
          if (refusalKeys.length === 1) {
            return jsonResponse(
              {
                error: {
                  type: "invalid_request_error",
                  code: "total_changed",
                  message: "Total changed.",
                },
              },
              409
            )
          }
          return jsonResponse({ ...draftV2, status: "open" })
        }
        throw new Error(`unexpected ${method} ${pathname}`)
      },
    })

    const mRefusal = await mount(
      React.createElement(
        BillingProvider,
        {
          client: refusalClient,
          config: basePublicConfig,
          customerConfig: baseCustomerConfig,
        },
        React.createElement(Cart, { onCheckout: () => {} })
      )
    )
    await act(async () => {
      const form = findFirst(mRefusal.container, (el) => el.tagName === "FORM")
      form.dispatchEvent(
        new dom.FakeEvent("submit", { bubbles: true, cancelable: true })
      )
      await flushMicrotasks()
    })
    assert.equal(refusalDraftReads, 2)
    await act(async () => {
      const form = findFirst(mRefusal.container, (el) => el.tagName === "FORM")
      form.dispatchEvent(
        new dom.FakeEvent("submit", { bubbles: true, cancelable: true })
      )
      await flushMicrotasks()
    })
    assert.equal(refusalKeys.length, 2)
    assert.notEqual(
      refusalKeys[1],
      refusalKeys[0],
      "definitive refusal must rotate Idempotency-Key"
    )
    await mRefusal.unmount()
  })

  it("F24: embedded web/pay keeps CheckoutPayment polling on processing until complete or decline, while standalone still redirects", async () => {
    const origFetch = globalThis.fetch
    const origSetTimeout = globalThis.setTimeout
    const origParent = dom.window.parent
    const origReplace = dom.window.location.replace

    const baseSession = {
      id: "cs_embed_1",
      customer_id: "cus_1",
      origin: "customer",
      status: "open",
      revision: 1,
      invoice_id: "in_embed_1",
      currency: "USD",
      total: "15.00",
      embedded: true,
      success_url: "https://merchant.test/thanks",
      saved_payment_methods: false,
      lines: [
        {
          price_id: "price_starter",
          description: "Starter Plan",
          unit_amount: "15.00",
          amount: "15.00",
          quantity: 1,
        },
      ],
      payment: { status: "processing" },
      payment_options: [
        {
          psp_id: "psp_hosted",
          rail: "ccbill",
          accepts: ["redirect"],
        },
      ],
      expires_at: "2026-01-02T00:00:00Z",
      created_at: "2026-01-01T00:00:00Z",
    }

    const runScenario = async ({ framed, pollAnswers }) => {
      const posted = []
      const replacedUrls = []
      const pendingTimers = []
      let sessionReads = 0

      dom.window.parent = framed
        ? {
            postMessage(msg, origin) {
              posted.push({ msg, origin })
            },
          }
        : dom.window
      dom.window.location.replace = (url) => {
        replacedUrls.push(url)
      }
      globalThis.setTimeout = (fn, ms, ...args) => {
        if (ms >= 1000) {
          const handle = { fn: () => fn(...args), cleared: false }
          pendingTimers.push(handle)
          return handle
        }
        return origSetTimeout(fn, ms, ...args)
      }
      const origClearTimeout = globalThis.clearTimeout
      globalThis.clearTimeout = (handle) => {
        if (handle && typeof handle === "object" && "cleared" in handle) {
          handle.cleared = true
          return
        }
        origClearTimeout(handle)
      }

      globalThis.fetch = async (input) => {
        const url = String(input)
        if (url.endsWith("/v1/config")) return jsonResponse(basePublicConfig)
        if (url.endsWith("/v1/me/config")) return jsonResponse(baseCustomerConfig)
        if (url.endsWith("/v1/me/checkout-sessions/cs_embed_1")) {
          const answer = pollAnswers[Math.min(sessionReads, pollAnswers.length - 1)]
          sessionReads += 1
          return jsonResponse(answer)
        }
        throw new Error(`unexpected fetch ${url}`)
      }

      try {
        const mounted = await mount(
          React.createElement(
            BillingProvider,
            null,
            React.createElement(PayApp, {
              payableId: "cs_embed_1",
              secret: "pus_test_secret",
            })
          )
        )
        return {
          mounted,
          posted,
          replacedUrls,
          getSessionReads: () => sessionReads,
          async tickPoll() {
            const active = pendingTimers.filter((t) => !t.cleared)
            pendingTimers.length = 0
            await act(async () => {
              for (const t of active) t.fn()
              await flushMicrotasks()
            })
          },
          cleanup: () => {
            globalThis.clearTimeout = origClearTimeout
          },
        }
      } catch (err) {
        globalThis.clearTimeout = origClearTimeout
        throw err
      }
    }

    try {
      // 1. Embedded mode: processing -> complete.
      const completeRun = await runScenario({
        framed: true,
        pollAnswers: [
          baseSession,
          {
            ...baseSession,
            status: "complete",
            payment: { status: "succeeded" },
          },
        ],
      })
      try {
        assert.equal(
          completeRun.posted.filter(
            (p) => p.msg.type === PAYMENT_COMPLETE_MESSAGE
          ).length,
          0,
          "must NOT post PAYMENT_COMPLETE_MESSAGE while payment is processing"
        )
        assert.ok(
          completeRun.mounted.container.textContent.includes(
            "confirming this payment"
          ),
          "CheckoutPayment must stay mounted showing processing message"
        )

        // Advance CheckoutPayment's processing poll timer -> server answers complete.
        await completeRun.tickPoll()
        assert.equal(completeRun.getSessionReads(), 2)
        const completeMsgs = completeRun.posted.filter(
          (p) => p.msg.type === PAYMENT_COMPLETE_MESSAGE
        )
        assert.equal(completeMsgs.length, 1)
        assert.deepEqual(completeMsgs[0], {
          origin: "https://merchant.test",
          msg: {
            type: PAYMENT_COMPLETE_MESSAGE,
            checkout_session_id: "cs_embed_1",
            invoice_id: "in_embed_1",
            success_url: "https://merchant.test/thanks",
          },
        })
        await completeRun.mounted.unmount()
      } finally {
        completeRun.cleanup()
      }

      // 2. Embedded mode: processing -> async decline (back to retryable open state).
      const declineRun = await runScenario({
        framed: true,
        pollAnswers: [
          baseSession,
          {
            ...baseSession,
            status: "open",
            payment: {
              status: "requires_payment_method",
              last_payment_error: {
                reason: "card_declined",
                message: "Insufficient funds.",
              },
            },
          },
        ],
      })
      try {
        await declineRun.tickPoll()
        assert.equal(
          declineRun.posted.filter(
            (p) => p.msg.type === PAYMENT_COMPLETE_MESSAGE
          ).length,
          0,
          "async decline must NOT post PAYMENT_COMPLETE_MESSAGE"
        )
        const text = declineRun.mounted.container.textContent
        assert.ok(text.includes("Insufficient funds."))
        assert.ok(
          text.includes("Hosted Checkout"),
          "declined embedded checkout must return to retryable payment form"
        )
        await declineRun.mounted.unmount()
      } finally {
        declineRun.cleanup()
      }

      // 3. Standalone (unframed) mode: processing still redirects immediately.
      const standaloneRun = await runScenario({
        framed: false,
        pollAnswers: [baseSession],
      })
      try {
        assert.deepEqual(standaloneRun.replacedUrls, [
          "https://merchant.test/thanks",
        ])
        await standaloneRun.mounted.unmount()
      } finally {
        standaloneRun.cleanup()
      }
    } finally {
      globalThis.fetch = origFetch
      globalThis.setTimeout = origSetTimeout
      dom.window.parent = origParent
      dom.window.location.replace = origReplace
    }
  })

  it("A022-02: BuyButton opens inline CheckoutModal for processing sessions without pay_url on embedded origins", async () => {
    const origOrigin = dom.window.location.origin
    const origSetTimeout = globalThis.setTimeout
    const origClearTimeout = globalThis.clearTimeout
    const pendingTimers = []

    const testPrice = {
      id: "price_pro_monthly",
      product_id: "prod_pro",
      currency: "USD",
      pricing_type: "fixed",
      fixed: {
        unit_amount: "9.99",
        billing_interval_months: 1,
      },
    }
    const processingSession = {
      id: "cs_proc_1",
      customer_id: "cus_1",
      origin: "customer",
      status: "open",
      revision: 1,
      invoice_id: "in_proc_1",
      currency: "USD",
      subtotal: "9.99",
      discount_amount: "0",
      tax_amount: "0",
      tax_inclusive_amount: "0",
      total: "9.99",
      credited_amount: "0",
      amount_due: "9.99",
      embedded: true,
      pay_url: null,
      success_url: null,
      cancel_url: null,
      saved_payment_methods: true,
      lines: [
        {
          price_id: "price_pro_monthly",
          product_id: "prod_pro",
          description: "Pro Monthly",
          unit_amount: "9.99",
          amount: "9.99",
          quantity: 1,
        },
      ],
      payment: { status: "processing" },
      payment_options: [],
      expires_at: "2026-01-02T00:00:00Z",
      created_at: "2026-01-01T00:00:00Z",
    }

    dom.window.location.origin = "https://merchant.test"
    globalThis.setTimeout = (fn, ms, ...args) => {
      if (ms >= 1000) {
        const handle = { fn: () => fn(...args), cleared: false }
        pendingTimers.push(handle)
        return handle
      }
      return origSetTimeout(fn, ms, ...args)
    }
    globalThis.clearTimeout = (handle) => {
      if (handle && typeof handle === "object" && "cleared" in handle) {
        handle.cleared = true
        return
      }
      origClearTimeout(handle)
    }

    try {
      let pollReads = 0
      const paidSessions = []
      const client = createBillingClient({
        baseUrl: "https://api.example.test/v1",
        fetch: async (input, init) => {
          const pathname = new URL(String(input)).pathname
          const method = init?.method ?? "GET"
          if (pathname === "/v1/me/checkout-sessions" && method === "POST") {
            return jsonResponse(processingSession)
          }
          if (
            pathname === "/v1/me/checkout-sessions/cs_proc_1" &&
            method === "GET"
          ) {
            pollReads += 1
            return jsonResponse({
              ...processingSession,
              status: "complete",
              payment: { status: "succeeded" },
            })
          }
          throw new Error(`unexpected ${method} ${pathname}`)
        },
      })

      const mounted = await mount(
        React.createElement(
          BillingProvider,
          {
            client,
            config: basePublicConfig,
            customerConfig: baseCustomerConfig,
          },
          React.createElement(BuyButton, {
            price: testPrice,
            label: "Subscribe Now",
            signedIn: true,
            customerDiscounts: [],
            creditBalances: [],
            onPaid: (s) => paidSessions.push(s),
            onSignInRequired: () => {
              throw new Error("unexpected sign-in prompt")
            },
          })
        )
      )

      await act(async () => {
        clickButtonByText(mounted.container, "Subscribe Now")
        await flushMicrotasks(20)
      })
      // Allow React.lazy(#orck/modal) resolution to commit.
      await act(async () => {
        await new Promise((r) => origSetTimeout(r, 20))
        await flushMicrotasks(20)
      })

      const alertEl = findFirst(
        mounted.container,
        (el) => el.getAttribute("role") === "alert"
      )
      assert.equal(
        alertEl,
        null,
        `processing session without pay_url must not fail: ${alertEl?.textContent}`
      )
      assert.ok(
        dom.document.body.textContent.includes("confirming this payment"),
        "expected inline CheckoutModal showing processing state"
      )

      // Advance processing poll timer -> session completes -> onPaid fires.
      const active = pendingTimers.filter((t) => !t.cleared)
      pendingTimers.length = 0
      assert.ok(active.length > 0, "expected CheckoutPayment to schedule poll timer")
      await act(async () => {
        for (const t of active) t.fn()
        await flushMicrotasks(20)
      })
      assert.equal(pollReads, 1)
      assert.equal(paidSessions.length, 1)
      assert.equal(paidSessions[0].id, "cs_proc_1")
      assert.equal(paidSessions[0].status, "complete")
      await mounted.unmount()

      // Contrast: a non-processing open session without pay_url on an embedded origin still fails.
      const brokenClient = createBillingClient({
        baseUrl: "https://api.example.test/v1",
        fetch: async (input, init) => {
          const pathname = new URL(String(input)).pathname
          if (pathname === "/v1/me/checkout-sessions" && init?.method === "POST") {
            return jsonResponse({
              ...processingSession,
              id: "cs_missing_url",
              payment: { status: "requires_payment_method" },
            })
          }
          throw new Error(`unexpected ${init?.method ?? "GET"} ${pathname}`)
        },
      })
      const mBroken = await mount(
        React.createElement(
          BillingProvider,
          {
            client: brokenClient,
            config: basePublicConfig,
            customerConfig: baseCustomerConfig,
          },
          React.createElement(BuyButton, {
            price: testPrice,
            label: "Buy Broken",
            signedIn: true,
            customerDiscounts: [],
            creditBalances: [],
            onPaid: () => {},
            onSignInRequired: () => {},
          })
        )
      )
      await act(async () => {
        clickButtonByText(mBroken.container, "Buy Broken")
        await flushMicrotasks(20)
      })
      const brokenAlert = findFirst(
        mBroken.container,
        (el) => el.getAttribute("role") === "alert"
      )
      assert.ok(
        brokenAlert && brokenAlert.textContent.trim().length > 0,
        "missing pay_url on non-processing embedded checkout must still report an error"
      )
      await mBroken.unmount()
    } finally {
      dom.window.location.origin = origOrigin
      globalThis.setTimeout = origSetTimeout
      globalThis.clearTimeout = origClearTimeout
    }
  })

  it("A021-A022-N2: web/pay resolveLanguage prefers ?lang query parameter over navigator.languages", () => {
    assert.equal(resolvePayLanguage("?lang=ja", ["en-US"]), "ja")
    assert.equal(resolvePayLanguage("?lang=de-AT", ["en-US"]), "de-AT")
    assert.equal(resolvePayLanguage("?foo=1&lang=en-US", ["ja-JP"]), "en-US")
    assert.equal(
      resolvePayLanguage("?lang=fr", ["ko-KR", "en-US"]),
      "ko-KR",
      "unsupported ?lang must fall back to navigator.languages"
    )
    assert.equal(
      resolvePayLanguage("?lang=", ["zh-CN"]),
      "zh-CN",
      "blank ?lang must fall back to navigator.languages"
    )
    assert.equal(resolvePayLanguage("", ["es-419"]), "es-419")
    assert.equal(resolvePayLanguage("?lang=fr", ["fr-FR"]), undefined)
  })

  it("A033-N3: BuyButton forwards optional brand from BillingProvider or prop override", async () => {
    const testPrice = {
      id: "price_brand_test",
      product_id: "prod_pro",
      currency: "USD",
      pricing_type: "fixed",
      fixed: { unit_amount: "5.00" },
    }
    const bodies = []
    const client = createBillingClient({
      baseUrl: "https://api.example.test/v1",
      fetch: async (input, init) => {
        const pathname = new URL(String(input)).pathname
        if (pathname === "/v1/me/checkout-sessions" && init?.method === "POST") {
          bodies.push(JSON.parse(init.body))
          return jsonResponse({
            id: "cs_brand_1",
            origin: "customer",
            status: "complete",
            revision: 1,
            currency: "USD",
            subtotal: "5.00",
            discount_amount: "0",
            tax_amount: "0",
            tax_inclusive_amount: "0",
            total: "5.00",
            credited_amount: "0",
            amount_due: "5.00",
            lines: [],
            payment: { status: "succeeded" },
            payment_options: [],
            expires_at: "2026-01-02T00:00:00Z",
            created_at: "2026-01-01T00:00:00Z",
          })
        }
        throw new Error(`unexpected ${init?.method ?? "GET"} ${pathname}`)
      },
    })

    const runClick = async (providerBrand, buttonBrand) => {
      const mounted = await mount(
        React.createElement(
          BillingProvider,
          {
            client,
            config: basePublicConfig,
            customerConfig: baseCustomerConfig,
            ...(providerBrand !== undefined ? { brand: providerBrand } : {}),
          },
          React.createElement(BuyButton, {
            price: testPrice,
            label: "Buy",
            signedIn: true,
            customerDiscounts: [],
            creditBalances: [],
            ...(buttonBrand !== undefined ? { brand: buttonBrand } : {}),
            onPaid: () => {},
            onSignInRequired: () => {},
          })
        )
      )
      await act(async () => {
        clickButtonByText(mounted.container, "Buy")
        await flushMicrotasks(10)
      })
      await mounted.unmount()
    }

    await runClick("host-two", undefined)
    await runClick("host-two", "host-three")
    await runClick(undefined, undefined)

    assert.equal(bodies.length, 3)
    assert.equal(bodies[0].brand, "host-two")
    assert.equal(bodies[1].brand, "host-three")
    assert.equal("brand" in bodies[2], false)
  })
})
