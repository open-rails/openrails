import fs from "node:fs"
import type http from "node:http"
import net from "node:net"
import { stripVTControlCharacters } from "node:util"
import type { ProxyOptions } from "vite"

const MAX_TAIL_BYTES = 16 * 1024
const MAX_ERROR_LINES = 12
const ERROR_START_RE = /^(?:\[\d{2}:\d{2}:\d{2}\]\s+)?Error:/
const PROCESS_EXIT_RE = /^\[\d{2}:\d{2}:\d{2}\]\s+Process Exit\b/

export const BACKEND_TARGET = "http://127.0.0.1:3053"
export const BACKEND_UNREACHABLE_ERROR =
  "OpenRails backend (127.0.0.1:3053) is not reachable."
export const BACKEND_UNREACHABLE_HINT =
  "Check tmp/dev.log for backend startup or migration errors."

export interface DevProxyErrorBody {
  error: string
  hint: string
  detail?: string
}

const PROXY_PATHS = [
  "/v1",
  "/auth",
  "/oauth2",
  "/.well-known",
  "/health",
  "/admin/config.json",
  "/admin/merchants",
] as const

export function readLogTail(
  logPath: string,
  maxBytes: number = MAX_TAIL_BYTES
): string | undefined {
  let fd: number | undefined
  try {
    fd = fs.openSync(logPath, "r")
    const { size } = fs.fstatSync(fd)
    if (size === 0) return undefined
    const length = Math.min(size, maxBytes)
    const offset = size - length
    const buf = Buffer.allocUnsafe(length)
    const bytesRead = fs.readSync(fd, buf, 0, length, offset)
    return buf.subarray(0, bytesRead).toString("utf8")
  } catch {
    return undefined
  } finally {
    if (fd !== undefined) {
      try {
        fs.closeSync(fd)
      } catch {
        // Ignore close failure on read-only handle.
      }
    }
  }
}

export function extractDevLogError(
  raw: string,
  maxLines: number = MAX_ERROR_LINES
): string | undefined {
  const clean = stripVTControlCharacters(raw).replace(/\r\n?/g, "\n")
  const lines = clean.split("\n")

  let start = -1
  for (let i = lines.length - 1; i >= 0; i--) {
    if (ERROR_START_RE.test(lines[i])) {
      start = i
      break
    }
  }
  if (start === -1) return undefined

  const block: string[] = []
  for (let i = start; i < lines.length && block.length < maxLines; i++) {
    const line = lines[i]
    if (i > start && PROCESS_EXIT_RE.test(line.trim())) break
    block.push(line)
  }

  const detail = block.join("\n").trimEnd()
  return detail || undefined
}

export function readDevLogError(
  logPath: string,
  maxBytes: number = MAX_TAIL_BYTES,
  maxLines: number = MAX_ERROR_LINES
): string | undefined {
  const tail = readLogTail(logPath, maxBytes)
  if (!tail) return undefined
  return extractDevLogError(tail, maxLines)
}

export function buildDevProxyErrorBody(
  logPath: string,
  includeLogDetail: boolean
): DevProxyErrorBody {
  const body: DevProxyErrorBody = {
    error: BACKEND_UNREACHABLE_ERROR,
    hint: BACKEND_UNREACHABLE_HINT,
  }
  if (includeLogDetail) {
    const detail = readDevLogError(logPath)
    if (detail) body.detail = detail
  }
  return body
}

function isServerResponse(
  res: http.ServerResponse | net.Socket
): res is http.ServerResponse {
  return "writeHead" in res
}

export function createDevProxyErrorHandler(
  logPath: string,
  includeLogDetail: boolean
) {
  return (
    _err: Error,
    _req: http.IncomingMessage,
    res: http.ServerResponse | net.Socket
  ): void => {
    if (!isServerResponse(res) || res.headersSent || res.writableEnded) return
    const body = buildDevProxyErrorBody(logPath, includeLogDetail)
    const json = JSON.stringify(body)
    res.writeHead(503, {
      "Content-Type": "application/json; charset=utf-8",
      "Cache-Control": "no-store",
      "Content-Length": Buffer.byteLength(json),
    })
    res.end(json)
  }
}

const LOOPBACK_IPV4_RE = /^127\./

function isLoopbackHostname(hostname: string): boolean {
  if (hostname === "localhost" || hostname.endsWith(".localhost")) {
    return true
  }
  if (hostname === "[::1]" || hostname === "::1") {
    return true
  }
  return net.isIPv4(hostname) && LOOPBACK_IPV4_RE.test(hostname)
}

export function createDevAllowedHosts(
  publicUrl: string | undefined
): string[] | undefined {
  const trimmed = publicUrl?.trim()
  if (!trimmed) return undefined
  let parsed: URL
  try {
    parsed = new URL(trimmed)
  } catch {
    return undefined
  }
  if (parsed.protocol !== "http:" && parsed.protocol !== "https:") {
    return undefined
  }
  const hostname = parsed.hostname.toLowerCase()
  if (!hostname || hostname.startsWith(".") || isLoopbackHostname(hostname)) {
    return undefined
  }
  return [hostname]
}

export function createDevProxyConfig(
  logPath: string
): Record<string, ProxyOptions> {
  return Object.fromEntries(
    PROXY_PATHS.map((p): [string, ProxyOptions] => {
      const onError = createDevProxyErrorHandler(
        logPath,
        p === "/admin/config.json"
      )
      const options: ProxyOptions = {
        target: BACKEND_TARGET,
        changeOrigin: true,
        configure(proxy) {
          proxy.on("error", onError)
        },
      }
      // `/admin/merchants` is an exact backend API route (GET/POST), whereas
      // subpaths such as `/admin/merchants/:id/billing` are Vite SPA routes.
      if (p === "/admin/merchants") {
        options.bypass = (req) => {
          const pathname = (req.url ?? "").split("?", 1)[0]
          if (pathname !== "/admin/merchants") {
            return req.url
          }
          return undefined
        }
      }
      return [p, options]
    })
  )
}
