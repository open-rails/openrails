import fs from "node:fs"
import path from "node:path"
import { fileURLToPath } from "node:url"
import react from "@vitejs/plugin-react"
import type { Plugin } from "vite"
import { defineConfig } from "vite"
import { createDevAllowedHosts, createDevProxyConfig } from "./dev-proxy.ts"

const consoleRoot = path.dirname(fileURLToPath(import.meta.url))

const keepGoEmbedPlaceholder: Plugin = {
  name: "keep-go-embed-placeholder",
  apply: "build",
  writeBundle({ dir }) {
    if (dir) fs.writeFileSync(path.join(dir, ".gitkeep"), "")
  },
}

const DEFAULT_BILLING_UI_RELOAD_DEBOUNCE_MS = 150

function isNonEmptyFile(filePath: string): boolean {
  try {
    return fs.statSync(filePath).size > 0
  } catch {
    return false
  }
}

function relativeToDist(
  file: string,
  distDirs: readonly string[]
): string | null {
  const resolved = path.resolve(file)
  for (const dir of distDirs) {
    const rel = path.relative(dir, resolved)
    if (rel && !rel.startsWith("..") && !path.isAbsolute(rel)) {
      return rel.split(path.sep).join("/")
    }
  }
  return null
}

function isAdminDistArtifact(relPath: string): boolean {
  if (relPath === "admin.js" || relPath === "admin-styles.css") return true
  return (
    !relPath.includes("/") &&
    relPath.startsWith("admin-") &&
    relPath.endsWith(".js")
  )
}

export function createBillingUiDistReloadPlugin(options?: {
  distDir?: string
  symlinkDistDir?: string
  debounceMs?: number
}): Plugin {
  const resolvedDistDir = path.resolve(
    options?.distDir ?? path.resolve(consoleRoot, "../billing-ui/dist")
  )
  const distDirSet = new Set<string>([resolvedDistDir])
  if (options?.symlinkDistDir) {
    distDirSet.add(path.resolve(options.symlinkDistDir))
  } else {
    distDirSet.add(
      path.resolve(consoleRoot, "node_modules/@openrails/billing-ui/dist")
    )
  }
  try {
    distDirSet.add(fs.realpathSync(resolvedDistDir))
  } catch {
    // Dist directory may not exist yet before the first billing-ui build.
  }
  const distDirs = Array.from(distDirSet)
  const adminEntry = path.join(resolvedDistDir, "admin.js")
  const adminStyles = path.join(resolvedDistDir, "admin-styles.css")
  const debounceMs =
    options?.debounceMs ?? DEFAULT_BILLING_UI_RELOAD_DEBOUNCE_MS

  let timer: ReturnType<typeof setTimeout> | undefined
  const clearTimer = () => {
    if (timer !== undefined) {
      clearTimeout(timer)
      timer = undefined
    }
  }

  return {
    name: "billing-ui-dist-reload",
    apply: "serve",
    configureServer(server) {
      if (
        !server.config.server.middlewareMode &&
        fs.existsSync(resolvedDistDir)
      ) {
        server.watcher.add(resolvedDistDir)
      }
      server.watcher.once("close", clearTimer)
    },
    hotUpdate({ type, file }) {
      const rel = relativeToDist(file, distDirs)
      if (rel === null) return
      if (this.environment.name !== "client") return []

      if (type === "delete") {
        if (
          rel === "admin.js" ||
          rel === "admin-styles.css" ||
          !isNonEmptyFile(adminEntry)
        ) {
          clearTimer()
        }
        return []
      }

      if (isAdminDistArtifact(rel)) {
        clearTimer()
        const env = this.environment
        timer = setTimeout(() => {
          timer = undefined
          if (!isNonEmptyFile(adminEntry) || !isNonEmptyFile(adminStyles)) {
            return
          }
          for (const mod of env.moduleGraph.idToModuleMap.values()) {
            if (mod.file && relativeToDist(mod.file, distDirs) !== null) {
              env.moduleGraph.invalidateModule(mod)
            }
          }
          env.hot.send({ type: "full-reload", path: "*" })
        }, debounceMs)
      }

      return []
    },
  }
}

export default defineConfig(({ command }) => ({
  base: command === "build" ? "./" : "/admin/",
  plugins: [react(), createBillingUiDistReloadPlugin(), keepGoEmbedPlaceholder],
  resolve: {
    alias: { "@": path.resolve(consoleRoot, "src") },
    dedupe: [
      "react",
      "react-dom",
      "@tanstack/react-query",
      "@openrails/auth-ui",
    ],
  },
  // Prebundle externalized deps lazily pulled by @openrails/billing-ui/admin route
  // chunks so Vite dev never triggers on-demand re-optimization reloads on
  // first visit to a route.
  optimizeDeps: {
    include: [
      "@openrails/billing-ui > @base-ui/react/alert-dialog",
      "@openrails/billing-ui > @base-ui/react/button",
      "@openrails/billing-ui > @base-ui/react/dialog",
      "@openrails/billing-ui > @base-ui/react/input",
      "@openrails/billing-ui > @base-ui/react/menu",
      "@openrails/billing-ui > @base-ui/react/merge-props",
      "@openrails/billing-ui > @base-ui/react/popover",
      "@openrails/billing-ui > @base-ui/react/select",
      "@openrails/billing-ui > @base-ui/react/separator",
      "@openrails/billing-ui > @base-ui/react/switch",
      "@openrails/billing-ui > @base-ui/react/tabs",
      "@openrails/billing-ui > @base-ui/react/tooltip",
      "@openrails/billing-ui > @base-ui/react/use-render",
      "@openrails/billing-ui > @hugeicons/core-free-icons",
      "@openrails/billing-ui > @hugeicons/react",
      "@openrails/billing-ui > @tanstack/react-form",
      "@openrails/billing-ui > @tanstack/react-table",
      "@openrails/billing-ui > class-variance-authority",
      "@openrails/billing-ui > clsx",
      "@openrails/billing-ui > react-grid-layout",
      "@openrails/billing-ui > recharts",
      "@openrails/billing-ui > sonner",
      "@openrails/billing-ui > tailwind-merge",
      "@openrails/billing-ui > zod",
    ],
  },
  build: { outDir: "dist", emptyOutDir: true },
  // `task dev` makes this origin the API's public URL, so the port is fixed.
  // Both Vite and the API bind loopback IPv4 only. When `task dev:tunnel` sets
  // PUBLIC_URL to an HTTPS tunnel origin, allow only that exact hostname.
  server: {
    host: "127.0.0.1",
    port: 3054,
    strictPort: true,
    allowedHosts: createDevAllowedHosts(process.env.PUBLIC_URL),
    proxy: createDevProxyConfig(path.resolve(consoleRoot, "../../tmp/dev.log")),
  },
}))
