import path from "node:path"
import { fileURLToPath } from "node:url"

import tailwindcss from "@tailwindcss/vite"
import react from "@vitejs/plugin-react"
import { DiagnosticCategory } from "typescript"
import { defineConfig } from "vite"
import dts from "vite-plugin-dts"

import {
  isBuyerDistRuntimeFile,
  pruneStaleDeclarations,
  pruneStaleOutputsPlugin,
} from "./tooling/prune-dist.ts"
import { scopedCssPlugin } from "./tooling/scoped-css/vite-plugin.ts"

const root = path.dirname(fileURLToPath(import.meta.url))
const distDir = path.resolve(root, "dist")
const src = (p: string) => path.resolve(root, "src", p)

const LOCALES = ["en", "de", "es", "ja", "ko", "zh"]

const EXTERNAL = [
  "@base-ui/react",
  "@basis-theory/web-elements",
  "@stripe/stripe-js",
  "@hugeicons/core-free-icons",
  "@hugeicons/react",
  "class-variance-authority",
  "cn",
  "react",
  "react-dom",
  "zod",
]

let isWatchBuild = false

export default defineConfig({
  plugins: [
    {
      name: "billing-ui-watch-mode",
      configResolved(config) {
        isWatchBuild = Boolean(config.build.watch)
      },
    },
    react(),
    tailwindcss(),
    dts({
      include: ["src"],
      entryRoot: "src",
      exclude: ["src/**/*.test.ts", "src/**/*.test.tsx", "src/**/test/**"],
      tsconfigPath: path.resolve(root, "tsconfig.json"),
      // These paths make pnpm's inferred types portable; consumers still
      // resolve the normal peer/dependency package names.
      aliasesExclude: ["react", "class-variance-authority"],
      afterDiagnostic(diagnostics) {
        if (
          diagnostics.some(
            ({ category }) => category === DiagnosticCategory.Error
          )
        ) {
          throw new Error("Billing UI declaration generation failed")
        }
      },
      afterBuild(emittedFiles) {
        if (!isWatchBuild) {
          pruneStaleDeclarations(distDir, emittedFiles)
        }
      },
    }),
    scopedCssPlugin(),
    pruneStaleOutputsPlugin({
      owns: isBuyerDistRuntimeFile,
      fallbackDir: distDir,
    }),
  ],
  resolve: {
    alias: {
      "#orck": path.resolve(root, "src"),
      "#orba": path.resolve(root, "src/admin"),
    },
  },
  build: {
    // Keep existing dist/admin.js and sibling outputs intact during the buyer
    // build so web/console's dev server never reloads against a missing entry.
    emptyOutDir: false,
    lib: {
      entry: {
        index: src("index.ts"),
        client: src("client/index.ts"),
        react: src("react/index.ts"),
        notifications: src("notifications.ts"),
        wire: src("wire.ts"),
        ...Object.fromEntries(
          LOCALES.map((l) => [`locales/${l}`, src(`locales/${l}.ts`)])
        ),
      },
      formats: ["es"],
      cssFileName: "styles",
    },
    sourcemap: true,
    rollupOptions: {
      external: (id) =>
        EXTERNAL.some((dep) => id === dep || id.startsWith(`${dep}/`)),
      output: {
        preserveModules: true,
        preserveModulesRoot: "src",
        entryFileNames: (chunk) => {
          if (chunk.name === "client/index") return "client.js"
          if (chunk.name === "react/index") return "react.js"
          if (chunk.name.includes("node_modules")) {
            return `_vendor/${chunk.name.replace(/^.*node_modules\//, "")}.js`
          }
          return "[name].js"
        },
      },
    },
  },
})
