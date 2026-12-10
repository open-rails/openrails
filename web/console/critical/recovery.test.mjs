import assert from "node:assert/strict"
import fs from "node:fs"
import os from "node:os"
import path from "node:path"
import { after, before, describe, it } from "node:test"
import React from "react"
import { renderToStaticMarkup } from "react-dom/server"
import { createServer } from "vite"
import { createBillingUiDistReloadPlugin } from "../vite.config.ts"

const root = path.resolve(import.meta.dirname, "..")

let ssr
let recoveryMod
let ConsoleErrorBoundary

before(async () => {
  ssr = await createServer({
    root,
    configFile: path.join(root, "vite.config.ts"),
    logLevel: "silent",
    server: { middlewareMode: true },
    appType: "custom",
  })
  recoveryMod = await ssr.ssrLoadModule("/src/lib/recovery.ts")
  ;({ ConsoleErrorBoundary } = await ssr.ssrLoadModule(
    "/src/components/error-boundary.tsx"
  ))
})

after(async () => {
  await ssr?.close()
})

function makeMemoryStorage() {
  const map = new Map()
  return {
    getItem(key) {
      return map.has(key) ? map.get(key) : null
    },
    setItem(key, value) {
      map.set(key, String(value))
    },
  }
}

describe("console stale-chunk and render error recovery", () => {
  it("detects dynamic import and preload chunk-load errors across browsers", () => {
    assert.equal(
      recoveryMod.isChunkLoadError(
        new TypeError(
          "Failed to fetch dynamically imported module: http://localhost:3054/admin/admin-customers-ABC.js"
        )
      ),
      true
    )
    assert.equal(
      recoveryMod.isChunkLoadError(
        new TypeError("Importing a module script failed.")
      ),
      true
    )
    assert.equal(
      recoveryMod.isChunkLoadError(
        new TypeError(
          "error loading dynamically imported module: http://localhost:3054/admin/admin-settings-DEF.js"
        )
      ),
      true
    )
    assert.equal(
      recoveryMod.isChunkLoadError(
        new Error("Unable to preload CSS for /admin/assets/index.css")
      ),
      true
    )
    assert.equal(
      recoveryMod.isChunkLoadError({
        payload: new TypeError("Failed to fetch dynamically imported module"),
      }),
      true
    )

    assert.equal(
      recoveryMod.isChunkLoadError(
        new TypeError("Cannot read properties of undefined (reading 'id')")
      ),
      false
    )
    assert.equal(recoveryMod.isChunkLoadError(new Error("boom")), false)
    assert.equal(recoveryMod.isChunkLoadError(null), false)
    assert.equal(recoveryMod.isChunkLoadError(undefined), false)
    assert.equal(recoveryMod.isChunkLoadError(""), false)
  })

  it("maps unreachable server and gateway errors to plain-language copy", () => {
    assert.equal(
      recoveryMod.transportErrorMessage(new TypeError("Failed to fetch")),
      "Couldn't reach the server. Check your connection and try again."
    )
    assert.equal(
      recoveryMod.transportErrorMessage({ status: 503 }),
      "The server isn't responding right now. Please try again in a moment."
    )
    assert.equal(
      recoveryMod.transportErrorMessage({ status: 502 }),
      "The server isn't responding right now. Please try again in a moment."
    )
    assert.equal(
      recoveryMod.transportErrorMessage({ status: 400 }),
      undefined
    )
  })

  it("tryReloadOnce reloads once, blocks repeat reloads within cooldown, and allows reload after cooldown", () => {
    const storage = makeMemoryStorage()
    let now = 1_000_000
    let reloads = 0
    const reload = () => {
      reloads += 1
    }

    assert.equal(
      recoveryMod.tryReloadOnce({
        storage,
        reload,
        now: () => now,
        cooldownMs: 10_000,
      }),
      true
    )
    assert.equal(reloads, 1)

    // Immediate second attempt within 10s cooldown is blocked.
    now += 1_000
    assert.equal(
      recoveryMod.tryReloadOnce({
        storage,
        reload,
        now: () => now,
        cooldownMs: 10_000,
      }),
      false
    )
    assert.equal(reloads, 1)

    // Still blocked at 9.999s.
    now += 8_999
    assert.equal(
      recoveryMod.tryReloadOnce({
        storage,
        reload,
        now: () => now,
        cooldownMs: 10_000,
      }),
      false
    )
    assert.equal(reloads, 1)

    // Allowed again once the 10s cooldown has elapsed.
    now += 1
    assert.equal(
      recoveryMod.tryReloadOnce({
        storage,
        reload,
        now: () => now,
        cooldownMs: 10_000,
      }),
      true
    )
    assert.equal(reloads, 2)

    // Unavailable or throwing storage fails closed without infinite reloads.
    assert.equal(
      recoveryMod.tryReloadOnce({
        storage: null,
        reload,
        now: () => now + 60_000,
      }),
      false
    )
    assert.equal(
      recoveryMod.tryReloadOnce({
        storage: {
          getItem() {
            throw new Error("SecurityError")
          },
          setItem() {
            throw new Error("SecurityError")
          },
        },
        reload,
        now: () => now + 60_000,
      }),
      false
    )
    assert.equal(reloads, 2)
  })

  it("installPreloadErrorRecovery handles vite:preloadError and chunk unhandledrejections with loop protection", () => {
    const listeners = new Map()
    const target = {
      addEventListener(type, fn) {
        listeners.set(type, fn)
      },
      removeEventListener(type, fn) {
        if (listeners.get(type) === fn) listeners.delete(type)
      },
    }
    const storage = makeMemoryStorage()
    let now = 5_000_000
    let reloads = 0

    const dispose = recoveryMod.installPreloadErrorRecovery(target, {
      storage,
      reload: () => {
        reloads += 1
      },
      now: () => now,
      cooldownMs: 10_000,
    })

    let prevented = false
    listeners.get("vite:preloadError")({
      preventDefault() {
        prevented = true
      },
    })
    assert.equal(reloads, 1)
    assert.equal(prevented, true)

    // Second preload error inside cooldown must not reload or suppress default.
    prevented = false
    now += 500
    listeners.get("vite:preloadError")({
      preventDefault() {
        prevented = true
      },
    })
    assert.equal(reloads, 1)
    assert.equal(prevented, false)

    // Non-chunk unhandledrejection is ignored even after cooldown.
    now += 15_000
    prevented = false
    listeners.get("unhandledrejection")({
      reason: new Error("ordinary api error"),
      preventDefault() {
        prevented = true
      },
    })
    assert.equal(reloads, 1)
    assert.equal(prevented, false)

    // Chunk-load unhandledrejection reloads once after cooldown.
    listeners.get("unhandledrejection")({
      reason: new TypeError("Failed to fetch dynamically imported module"),
      preventDefault() {
        prevented = true
      },
    })
    assert.equal(reloads, 2)
    assert.equal(prevented, true)

    dispose()
    assert.equal(listeners.size, 0)
  })

  it("ConsoleErrorBoundary renders children when healthy and renders .console-boot-error recovery UI with Reload button on errors", () => {
    const healthyHtml = renderToStaticMarkup(
      React.createElement(
        ConsoleErrorBoundary,
        null,
        React.createElement("main", null, "Healthy console")
      )
    )
    assert.equal(healthyHtml, "<main>Healthy console</main>")

    let autoReloadCalls = 0
    let manualReloadCalls = 0
    const boundary = new ConsoleErrorBoundary({
      children: React.createElement("div", null, "child"),
      onReload: () => {
        manualReloadCalls += 1
      },
      tryAutoReload: () => {
        autoReloadCalls += 1
        return true
      },
    })

    const renderErr = new Error("Unexpected null customer record")
    boundary.state = ConsoleErrorBoundary.getDerivedStateFromError(renderErr)
    boundary.componentDidCatch(renderErr, { componentStack: "" })
    assert.equal(
      autoReloadCalls,
      0,
      "non-chunk render errors must not auto-reload"
    )

    const errorTree = boundary.render()
    const errorHtml = renderToStaticMarkup(errorTree)
    assert.ok(errorHtml.includes('role="alert"'))
    assert.ok(errorHtml.includes('class="console-boot-error"'))
    assert.ok(errorHtml.includes('class="console-boot-error-card"'))
    assert.ok(errorHtml.includes("Admin console encountered an error"))
    assert.ok(errorHtml.includes("Unexpected null customer record"))
    assert.ok(errorHtml.includes('class="console-boot-error-retry"'))
    assert.ok(errorHtml.includes(">Reload</button>"))

    // Verify Reload button invokes onReload.
    const cardChildren = errorTree.props.children.props.children
    const actionsDiv = cardChildren.find(
      (node) => node?.props?.className === "console-boot-error-actions"
    )
    actionsDiv.props.children.props.onClick()
    assert.equal(manualReloadCalls, 1)

    // Chunk-load error triggers auto-reload and renders update hint if still visible.
    const chunkErr = new TypeError(
      "Failed to fetch dynamically imported module: /admin/admin-customers-123.js"
    )
    boundary.state = ConsoleErrorBoundary.getDerivedStateFromError(chunkErr)
    boundary.componentDidCatch(chunkErr, { componentStack: "" })
    assert.equal(autoReloadCalls, 1)
    const chunkHtml = renderToStaticMarkup(boundary.render())
    assert.ok(chunkHtml.includes("Admin console updated"))
    assert.ok(chunkHtml.includes("A newer bundle was built"))
    assert.ok(chunkHtml.includes(">Reload</button>"))
  })
})

describe("billingUiDistReload Vite dev plugin", () => {
  it("ignores delete/partial writes under billing-ui/dist and sends a single full-reload once admin.js exists", async () => {
    const tempDir = fs.mkdtempSync(
      path.join(os.tmpdir(), "openrails-console-dist-reload-")
    )
    try {
      const distDir = path.join(tempDir, "dist")
      fs.mkdirSync(distDir, { recursive: true })
      const adminJs = path.join(distDir, "admin.js")
      const adminCss = path.join(distDir, "admin-styles.css")
      const chunkJs = path.join(distDir, "admin-customers-NEW.js")

      const plugin = createBillingUiDistReloadPlugin({
        distDir,
        symlinkDistDir: path.join(tempDir, "symlink-dist"),
        debounceMs: 30,
      })

      const sentPayloads = []
      const invalidated = []
      const distModule = { id: adminJs, file: adminJs }
      const consoleModule = {
        id: path.join(tempDir, "src/app.tsx"),
        file: path.join(tempDir, "src/app.tsx"),
      }
      const env = {
        name: "client",
        hot: {
          send(payload) {
            sentPayloads.push(payload)
          },
        },
        moduleGraph: {
          idToModuleMap: new Map([
            [distModule.id, distModule],
            [consoleModule.id, consoleModule],
          ]),
          invalidateModule(mod) {
            invalidated.push(mod.file)
          },
        },
      }
      const ctx = { environment: env }
      const hotUpdate = plugin.hotUpdate.bind(ctx)

      // Unrelated console source file falls through to normal Vite HMR.
      assert.equal(
        hotUpdate({
          type: "update",
          file: path.join(tempDir, "src/app.tsx"),
          timestamp: Date.now(),
          modules: [],
          read: async () => "",
          server: {},
        }),
        undefined
      )

      // Deleting dist/admin.js suppresses HMR and schedules zero reloads.
      assert.deepEqual(
        hotUpdate({
          type: "delete",
          file: adminJs,
          timestamp: Date.now(),
          modules: [],
          read: async () => "",
          server: {},
        }),
        []
      )

      // Partial chunk write while admin.js is missing schedules nothing that fires.
      fs.writeFileSync(chunkJs, "export const x = 1")
      assert.deepEqual(
        hotUpdate({
          type: "create",
          file: chunkJs,
          timestamp: Date.now(),
          modules: [],
          read: async () => "",
          server: {},
        }),
        []
      )
      await new Promise((r) => setTimeout(r, 60))
      assert.equal(sentPayloads.length, 0)

      // Buyer entry write inside dist/ does not trigger a console reload.
      fs.writeFileSync(path.join(distDir, "index.js"), "export {}")
      assert.deepEqual(
        hotUpdate({
          type: "update",
          file: path.join(distDir, "index.js"),
          timestamp: Date.now(),
          modules: [],
          read: async () => "",
          server: {},
        }),
        []
      )
      await new Promise((r) => setTimeout(r, 60))
      assert.equal(sentPayloads.length, 0)

      // Rapid burst of admin-styles.css + chunk + admin.js + old-chunk delete
      // coalesces into a single full-reload once admin.js and admin-styles.css exist.
      fs.writeFileSync(adminCss, ".orba {}")
      fs.writeFileSync(adminJs, "export const AdminConsole = () => null")
      hotUpdate({
        type: "update",
        file: adminCss,
        timestamp: Date.now(),
        modules: [],
        read: async () => "",
        server: {},
      })
      hotUpdate({
        type: "create",
        file: chunkJs,
        timestamp: Date.now(),
        modules: [],
        read: async () => "",
        server: {},
      })
      hotUpdate({
        type: "update",
        file: adminJs,
        timestamp: Date.now(),
        modules: [],
        read: async () => "",
        server: {},
      })
      hotUpdate({
        type: "delete",
        file: path.join(distDir, "admin-customers-OLD.js"),
        timestamp: Date.now(),
        modules: [],
        read: async () => "",
        server: {},
      })

      await new Promise((r) => setTimeout(r, 80))
      assert.deepEqual(sentPayloads, [{ type: "full-reload", path: "*" }])
      assert.deepEqual(invalidated, [adminJs])
    } finally {
      fs.rmSync(tempDir, { recursive: true, force: true })
    }
  })
})
