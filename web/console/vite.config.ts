import fs from "node:fs"
import path from "node:path"
import react from "@vitejs/plugin-react"
import type { Plugin } from "vite"
import { defineConfig } from "vite"
import { createDevProxyConfig } from "./dev-proxy.ts"

const keepGoEmbedPlaceholder: Plugin = {
  name: "keep-go-embed-placeholder",
  apply: "build",
  writeBundle({ dir }) {
    if (dir) fs.writeFileSync(path.join(dir, ".gitkeep"), "")
  },
}
export default defineConfig(({ command }) => ({
  base: command === "build" ? "./" : "/admin/",
  plugins: [react(), keepGoEmbedPlaceholder],
  resolve: {
    alias: { "@": path.resolve(__dirname, "src") },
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
  // The API listens on loopback IPv4 only.
  server: {
    port: 3054,
    strictPort: true,
    proxy: createDevProxyConfig(path.resolve(__dirname, "../../tmp/dev.log")),
  },
}))
