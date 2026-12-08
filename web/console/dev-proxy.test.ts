import assert from "node:assert/strict"
import fs from "node:fs"
import type http from "node:http"
import type net from "node:net"
import os from "node:os"
import path from "node:path"
import { describe, it } from "node:test"
import {
  BACKEND_TARGET,
  BACKEND_UNREACHABLE_ERROR,
  BACKEND_UNREACHABLE_HINT,
  createDevAllowedHosts,
  createDevProxyConfig,
  createDevProxyErrorHandler,
  extractDevLogError,
  readDevLogError,
} from "./dev-proxy.ts"

describe("extractDevLogError", () => {
  it("strips ANSI color codes and extracts the Error block before Process Exit", () => {
    const log = [
      "\x1b[2J\x1b[H\x1b[33m[17:01:02] building...\x1b[0m",
      "\x1b[32m[17:01:05] running...\x1b[0m",
      "\x1b[31mError: database migration failed: migratekit checksum mismatch\x1b[0m",
      "  migration: 0001_initial.sql",
      "  applied:   abc123",
      "  embedded:  def456",
      "\x1b[32m[17:01:06] Process Exit with Code: 1\x1b[0m",
    ].join("\r\n")

    assert.equal(
      extractDevLogError(log),
      [
        "Error: database migration failed: migratekit checksum mismatch",
        "  migration: 0001_initial.sql",
        "  applied:   abc123",
        "  embedded:  def456",
      ].join("\n")
    )
  })

  it("extracts only the last Error block when earlier errors exist", () => {
    const log = [
      "Error: old config error",
      "[17:00:01] Process Exit with Code: 1",
      "[17:00:10] building...",
      "[17:00:12] running...",
      "Error: new migration mismatch",
      "  version: 0004_invoices.sql",
      "[17:00:13] Process Exit with Code: 1",
    ].join("\n")

    assert.equal(
      extractDevLogError(log),
      "Error: new migration mismatch\n  version: 0004_invoices.sql"
    )
  })

  it("preserves indented nested Error lines under the outer Error block", () => {
    const log = [
      "Error: startup failed:",
      "  Error: vault sealed",
      "[17:00:13] Process Exit with Code: 1",
    ].join("\n")

    assert.equal(
      extractDevLogError(log),
      "Error: startup failed:\n  Error: vault sealed"
    )
  })

  it("caps extracted output to maxLines", () => {
    const lines = ["Error: verbose boot failure"]
    for (let i = 1; i <= 20; i++) {
      lines.push(`  detail line ${i}`)
    }
    const result = extractDevLogError(lines.join("\n"), 12)
    assert.ok(result)
    assert.equal(result.split("\n").length, 12)
    assert.ok(result.startsWith("Error: verbose boot failure"))
    assert.ok(result.endsWith("  detail line 11"))
  })

  it("ignores Error: appearing in the middle of structured log lines", () => {
    const log = [
      '{"level":"INFO","msg":"handling Error: not a startup failure"}',
      "[17:00:13] running...",
    ].join("\n")

    assert.equal(extractDevLogError(log), undefined)
  })

  it("handles timestamp-prefixed Error lines", () => {
    const log = "[17:01:05] Error: bind address already in use\n"
    assert.equal(
      extractDevLogError(log),
      "[17:01:05] Error: bind address already in use"
    )
  })
})

describe("readDevLogError", () => {
  it("returns undefined for missing or empty files", () => {
    const dir = fs.mkdtempSync(path.join(os.tmpdir(), "openrails-dev-proxy-"))
    try {
      assert.equal(readDevLogError(path.join(dir, "missing.log")), undefined)
      const empty = path.join(dir, "empty.log")
      fs.writeFileSync(empty, "")
      assert.equal(readDevLogError(empty), undefined)
    } finally {
      fs.rmSync(dir, { recursive: true, force: true })
    }
  })

  it("reads only the bounded tail of large log files", () => {
    const dir = fs.mkdtempSync(path.join(os.tmpdir(), "openrails-dev-proxy-"))
    try {
      const logPath = path.join(dir, "dev.log")
      const filler = "normal log line\n".repeat(2000)
      fs.writeFileSync(
        logPath,
        `Error: very old error\n${filler}Error: recent startup error\n[17:02:00] Process Exit with Code: 1\n`
      )
      assert.equal(readDevLogError(logPath), "Error: recent startup error")

      const oldOnlyPath = path.join(dir, "old-only.log")
      fs.writeFileSync(oldOnlyPath, `Error: very old error\n${filler}`)
      assert.equal(readDevLogError(oldOnlyPath), undefined)
    } finally {
      fs.rmSync(dir, { recursive: true, force: true })
    }
  })
})

describe("createDevProxyErrorHandler", () => {
  function makeMockResponse(overrides?: {
    headersSent?: boolean
    writableEnded?: boolean
  }) {
    let statusCode: number | undefined
    let headers: Record<string, string | number> | undefined
    let body = ""
    const res = {
      headersSent: overrides?.headersSent ?? false,
      writableEnded: overrides?.writableEnded ?? false,
      writeHead(status: number, hdrs: Record<string, string | number>) {
        statusCode = status
        headers = hdrs
        res.headersSent = true
        return res
      },
      end(chunk?: string) {
        if (chunk) body += chunk
        res.writableEnded = true
        return res
      },
    }
    return {
      res: res as unknown as http.ServerResponse,
      result: () => ({ statusCode, headers, body }),
    }
  }

  it("returns 503 JSON with extracted detail for /admin/config.json", () => {
    const dir = fs.mkdtempSync(path.join(os.tmpdir(), "openrails-dev-proxy-"))
    try {
      const logPath = path.join(dir, "dev.log")
      fs.writeFileSync(
        logPath,
        "\x1b[31mError: migration mismatch\x1b[0m\n  file: 0002.sql\n[12:00:00] Process Exit with Code: 1\n"
      )
      const handler = createDevProxyErrorHandler(logPath, true)
      const mock = makeMockResponse()
      handler(
        new Error("connect ECONNREFUSED 127.0.0.1:3053"),
        {} as http.IncomingMessage,
        mock.res
      )
      const { statusCode, headers, body } = mock.result()
      assert.equal(statusCode, 503)
      assert.match(String(headers?.["Content-Type"]), /^application\/json\b/)
      assert.deepEqual(JSON.parse(body), {
        error: BACKEND_UNREACHABLE_ERROR,
        hint: BACKEND_UNREACHABLE_HINT,
        detail: "Error: migration mismatch\n  file: 0002.sql",
      })
    } finally {
      fs.rmSync(dir, { recursive: true, force: true })
    }
  })

  it("omits detail when dev.log is missing or has no Error line", () => {
    const dir = fs.mkdtempSync(path.join(os.tmpdir(), "openrails-dev-proxy-"))
    try {
      const handler = createDevProxyErrorHandler(
        path.join(dir, "missing.log"),
        true
      )
      const mock = makeMockResponse()
      handler(
        new Error("connect ECONNREFUSED 127.0.0.1:3053"),
        {} as http.IncomingMessage,
        mock.res
      )
      const { statusCode, body } = mock.result()
      assert.equal(statusCode, 503)
      const parsed = JSON.parse(body) as Record<string, unknown>
      assert.deepEqual(parsed, {
        error: BACKEND_UNREACHABLE_ERROR,
        hint: BACKEND_UNREACHABLE_HINT,
      })
      assert.equal("detail" in parsed, false)
    } finally {
      fs.rmSync(dir, { recursive: true, force: true })
    }
  })

  it("returns 503 JSON cleanly for non-config proxy routes", () => {
    const handler = createDevProxyErrorHandler("/nonexistent/dev.log", false)
    const mock = makeMockResponse()
    handler(new Error("ECONNREFUSED"), {} as http.IncomingMessage, mock.res)
    const { statusCode, body } = mock.result()
    assert.equal(statusCode, 503)
    assert.deepEqual(JSON.parse(body), {
      error: BACKEND_UNREACHABLE_ERROR,
      hint: BACKEND_UNREACHABLE_HINT,
    })
  })

  it("does not write when headers are already sent or res is a raw socket", () => {
    const handler = createDevProxyErrorHandler("/nonexistent/dev.log", true)

    const alreadySent = makeMockResponse({ headersSent: true })
    handler(
      new Error("ECONNREFUSED"),
      {} as http.IncomingMessage,
      alreadySent.res
    )
    assert.equal(alreadySent.result().statusCode, undefined)

    const fakeSocket = {} as net.Socket
    assert.doesNotThrow(() =>
      handler(new Error("ECONNREFUSED"), {} as http.IncomingMessage, fakeSocket)
    )
  })
})

describe("createDevProxyConfig", () => {
  it("preserves all routes with changeOrigin and configure hooks", () => {
    const config = createDevProxyConfig("/tmp/dev.log")
    assert.deepEqual(Object.keys(config), [
      "/v1",
      "/auth",
      "/oauth2",
      "/.well-known",
      "/health",
      "/admin/config.json",
      "/admin/merchants",
    ])
    for (const opts of Object.values(config)) {
      assert.equal(opts.target, BACKEND_TARGET)
      assert.equal(opts.changeOrigin, true)
      assert.equal(typeof opts.configure, "function")
    }
  })

  it("bypasses SPA subpaths under /admin/merchants while proxying the exact API route", () => {
    const config = createDevProxyConfig("/tmp/dev.log")
    const merchants = config["/admin/merchants"]
    assert.equal(typeof merchants.bypass, "function")
    const bypass = merchants.bypass!
    const res = {} as http.ServerResponse

    // Exact API routes proxy to the backend (return undefined).
    assert.equal(
      bypass(
        { url: "/admin/merchants" } as http.IncomingMessage,
        res,
        merchants
      ),
      undefined
    )
    assert.equal(
      bypass(
        { url: "/admin/merchants?cursor=abc" } as http.IncomingMessage,
        res,
        merchants
      ),
      undefined
    )

    // SPA routes bypass the proxy so Vite serves the React app.
    assert.equal(
      bypass(
        { url: "/admin/merchants/m_1/billing" } as http.IncomingMessage,
        res,
        merchants
      ),
      "/admin/merchants/m_1/billing"
    )
    assert.equal(
      bypass(
        {
          url: "/admin/merchants/m_1/billing?last=24h",
        } as http.IncomingMessage,
        res,
        merchants
      ),
      "/admin/merchants/m_1/billing?last=24h"
    )
  })
})

describe("createDevAllowedHosts", () => {
  it("returns undefined for unset, blank, invalid, or non-http(s) URLs", () => {
    assert.equal(createDevAllowedHosts(undefined), undefined)
    assert.equal(createDevAllowedHosts(""), undefined)
    assert.equal(createDevAllowedHosts("   "), undefined)
    assert.equal(createDevAllowedHosts("not-a-url"), undefined)
    assert.equal(createDevAllowedHosts("ftp://tunnel.ngrok.app"), undefined)
    assert.equal(createDevAllowedHosts("javascript:alert(1)"), undefined)
    assert.equal(createDevAllowedHosts("https://.ngrok.app"), undefined)
  })

  it("returns undefined for loopback URLs so plain task dev keeps defaults", () => {
    assert.equal(createDevAllowedHosts("http://localhost:3054"), undefined)
    assert.equal(createDevAllowedHosts("https://LOCALHOST:3054"), undefined)
    assert.equal(createDevAllowedHosts("http://app.localhost:3054"), undefined)
    assert.equal(createDevAllowedHosts("http://127.0.0.1:3054"), undefined)
    assert.equal(createDevAllowedHosts("http://127.0.0.2:3054"), undefined)
    assert.equal(createDevAllowedHosts("http://[::1]:3054"), undefined)
  })

  it("allows only the exact normalized hostname for non-loopback http(s) URLs", () => {
    assert.deepEqual(
      createDevAllowedHosts("https://openrails-dev-3053.ngrok.app"),
      ["openrails-dev-3053.ngrok.app"]
    )
    assert.deepEqual(
      createDevAllowedHosts("  https://AbC-123.ngrok-free.app:8443/admin/  "),
      ["abc-123.ngrok-free.app"]
    )
    assert.deepEqual(createDevAllowedHosts("http://dev.example.com:3054"), [
      "dev.example.com",
    ])
  })
})
