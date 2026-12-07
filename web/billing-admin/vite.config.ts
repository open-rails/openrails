import path from "node:path"
import { fileURLToPath } from "node:url"

import tailwindcss from "@tailwindcss/vite"
import react from "@vitejs/plugin-react"
import { DiagnosticCategory } from "typescript"
import { defineConfig } from "vite"
import dts from "vite-plugin-dts"

import { isolateCss } from "./tooling/scoped-css/isolate.ts"

const root = path.dirname(fileURLToPath(import.meta.url))

export default defineConfig({
  plugins: [
    react(),
    tailwindcss(),
    dts({
      include: ["src"],
      entryRoot: "src",
      exclude: ["src/**/*.test.ts", "src/**/*.test.tsx", "src/**/test/**"],
      tsconfigPath: path.resolve(root, "tsconfig.json"),
      aliasesExclude: ["react", "class-variance-authority"],
      afterDiagnostic(diagnostics) {
        if (
          diagnostics.some(
            ({ category }) => category === DiagnosticCategory.Error
          )
        ) {
          throw new Error("Billing Admin declaration generation failed")
        }
      },
    }),
    {
      name: "billing-admin-css",
      enforce: "post",
      async generateBundle(_options, bundle) {
        for (const asset of Object.values(bundle)) {
          if (asset.type === "asset" && asset.fileName.endsWith(".css")) {
            asset.source = await isolateCss(String(asset.source))
          }
        }
      },
    },
  ],
  resolve: {
    alias: {
      "#orba": path.resolve(root, "src"),
    },
  },
  build: {
    sourcemap: true,
    lib: {
      entry: path.resolve(root, "src/index.ts"),
      formats: ["es"],
      fileName: () => "index.js",
      cssFileName: "styles",
    },
    rollupOptions: {
      external: (id) =>
        !id.startsWith(".") &&
        !id.startsWith("/") &&
        !id.startsWith("#orba") &&
        !id.startsWith("\0") &&
        !id.endsWith(".css"),
      output: { chunkFileNames: "admin-[name]-[hash].js" },
    },
  },
})
