import path from "node:path"
import { fileURLToPath } from "node:url"

import tailwindcss from "@tailwindcss/vite"
import react from "@vitejs/plugin-react"
import { DiagnosticCategory } from "typescript"
import { defineConfig } from "vite"
import dts from "vite-plugin-dts"

import { scopedCssPlugin } from "./tooling/scoped-css/vite-plugin.ts"

const root = path.dirname(fileURLToPath(import.meta.url))
const src = (p: string) => path.resolve(root, "src", p)

const LOCALES = ["en", "de", "es", "ja", "ko", "zh"]

const EXTERNAL = [
  "@base-ui/react",
  "@stripe/stripe-js",
  "@hugeicons/core-free-icons",
  "@hugeicons/react",
  "class-variance-authority",
  "cn",
  "react",
  "react-dom",
  "zod",
]

export default defineConfig({
  plugins: [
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
    }),
    scopedCssPlugin(),
  ],
  resolve: {
    alias: {
      "#orck": path.resolve(root, "src"),
      "#orba": path.resolve(root, "src/admin"),
    },
  },
  build: {
    lib: {
      entry: {
        index: src("index.ts"),
        client: src("client/index.ts"),
        react: src("react/index.ts"),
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
    },
  },
})
