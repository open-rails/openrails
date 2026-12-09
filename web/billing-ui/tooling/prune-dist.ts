import fs from "node:fs"
import path from "node:path"
import type { Plugin } from "vite"

export interface PruneStaleOutputsOptions {
  /** Return true for dist-relative POSIX paths owned by this build pass. */
  owns: (relPath: string) => boolean
  /** Fallback output directory when Rollup outputOptions.dir is unset. */
  fallbackDir: string
}

function listFiles(dir: string, relPrefix = ""): string[] {
  if (!fs.existsSync(dir)) return []
  const out: string[] = []
  for (const entry of fs.readdirSync(dir, { withFileTypes: true })) {
    const rel = relPrefix ? `${relPrefix}/${entry.name}` : entry.name
    const full = path.join(dir, entry.name)
    if (entry.isDirectory()) {
      out.push(...listFiles(full, rel))
    } else if (entry.isFile()) {
      out.push(rel)
    }
  }
  return out
}

function removeEmptyDirs(dir: string, isRoot = true): void {
  if (!fs.existsSync(dir)) return
  for (const entry of fs.readdirSync(dir, { withFileTypes: true })) {
    if (entry.isDirectory()) {
      removeEmptyDirs(path.join(dir, entry.name), false)
    }
  }
  if (!isRoot && fs.readdirSync(dir).length === 0) {
    fs.rmdirSync(dir)
  }
}

export function isAdminDistRuntimeFile(relPath: string): boolean {
  if (relPath.includes("/")) return false
  if (!relPath.startsWith("admin.") && !relPath.startsWith("admin-")) {
    return false
  }
  return (
    relPath.endsWith(".js") ||
    relPath.endsWith(".js.map") ||
    relPath.endsWith(".css")
  )
}

export function isBuyerDistRuntimeFile(relPath: string): boolean {
  if (relPath.endsWith(".d.ts") || relPath.endsWith(".d.ts.map")) return false
  if (isAdminDistRuntimeFile(relPath)) return false
  return (
    relPath.endsWith(".js") ||
    relPath.endsWith(".js.map") ||
    relPath.endsWith(".css")
  )
}

/**
 * Prunes orphaned runtime files owned by this build pass after all new outputs
 * are on disk, so concurrent consumers (such as web/console's Vite dev server)
 * never see dist/admin.js vanish mid-build.
 */
export function pruneStaleOutputsPlugin(
  options: PruneStaleOutputsOptions
): Plugin {
  return {
    name: "billing-ui-prune-stale-outputs",
    enforce: "post",
    writeBundle(outputOptions, bundle) {
      const outDir = outputOptions.dir ?? options.fallbackDir
      const emitted = new Set<string>()
      for (const [fileName, item] of Object.entries(bundle)) {
        const normalized = fileName.split(path.sep).join("/")
        emitted.add(normalized)
        if (item.type === "chunk" && item.map) {
          emitted.add(`${normalized}.map`)
        }
      }
      for (const rel of listFiles(outDir)) {
        if (options.owns(rel) && !emitted.has(rel)) {
          fs.rmSync(path.join(outDir, rel), { force: true })
        }
      }
      removeEmptyDirs(outDir)
    },
  }
}

/**
 * Prunes orphaned declaration files left over from removed source modules
 * after a full (non-watch) declaration build finishes.
 */
export function pruneStaleDeclarations(
  distDir: string,
  emittedFiles: Map<string, string>
): void {
  if (emittedFiles.size === 0) return
  const emitted = new Set<string>()
  for (const filePath of emittedFiles.keys()) {
    const abs = path.isAbsolute(filePath)
      ? filePath
      : path.resolve(distDir, filePath)
    const rel = path.relative(distDir, abs).split(path.sep).join("/")
    if (rel && !rel.startsWith("..")) {
      emitted.add(rel)
    }
  }
  for (const rel of listFiles(distDir)) {
    if (
      (rel.endsWith(".d.ts") || rel.endsWith(".d.ts.map")) &&
      !emitted.has(rel)
    ) {
      fs.rmSync(path.join(distDir, rel), { force: true })
    }
  }
  removeEmptyDirs(distDir)
}
