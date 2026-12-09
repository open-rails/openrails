import path from "node:path"
import { fileURLToPath } from "node:url"

import tailwindcss from "@tailwindcss/vite"
import react from "@vitejs/plugin-react"
import { defineConfig } from "vite"

import {
  isAdminDistRuntimeFile,
  pruneStaleOutputsPlugin,
} from "./tooling/prune-dist.ts"
import { isolateCss } from "./tooling/scoped-css/isolate.ts"

const root = path.dirname(fileURLToPath(import.meta.url))
const distDir = path.resolve(root, "dist")

const BILLING_UI_SUBPATHS: Record<string, string> = {
  "#orck/client": "./client.js",
  "#orck/react": "./react.js",
  "#orck/wire": "./wire.js",
  "#orck/locales/en": "./locales/en.js",
}

export default defineConfig({
  plugins: [
    {
      name: "billing-ui-admin-subpath-externals",
      enforce: "pre",
      resolveId(source) {
        const mapped = BILLING_UI_SUBPATHS[source]
        if (mapped) return { id: mapped, external: true }
        return null
      },
    },
    react(),
    tailwindcss(),
    {
      name: "billing-admin-css",
      enforce: "post",
      async generateBundle(_options, bundle) {
        for (const asset of Object.values(bundle)) {
          if (asset.type === "asset" && asset.fileName.endsWith(".css")) {
            asset.source = await isolateCss(String(asset.source), {
              scopeRoot: ".orba",
              prefix: "orba",
            })
          }
        }
      },
    },
    pruneStaleOutputsPlugin({
      owns: isAdminDistRuntimeFile,
      fallbackDir: distDir,
    }),
  ],
  resolve: {
    alias: {
      "#orba": path.resolve(root, "src/admin"),
    },
  },
  build: {
    emptyOutDir: false,
    sourcemap: true,
    lib: {
      entry: path.resolve(root, "src/admin/index.ts"),
      formats: ["es"],
      fileName: () => "admin.js",
      cssFileName: "admin-styles",
    },
    rollupOptions: {
      external: (id) =>
        !id.startsWith(".") &&
        !id.startsWith("/") &&
        !id.startsWith("#orba") &&
        !id.startsWith("#orck") &&
        !id.startsWith("\0") &&
        !id.endsWith(".css"),
      output: { chunkFileNames: "admin-[name]-[hash].js" },
    },
  },
})
