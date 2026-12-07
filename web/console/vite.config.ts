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
  // Prebundle externalized deps lazily pulled by @openrails/billing-admin route
  // chunks so Vite dev never triggers on-demand re-optimization reloads on
  // first visit to a route.
  optimizeDeps: {
    include: [
      "@openrails/billing-admin > @base-ui/react/alert-dialog",
      "@openrails/billing-admin > @base-ui/react/button",
      "@openrails/billing-admin > @base-ui/react/dialog",
      "@openrails/billing-admin > @base-ui/react/input",
      "@openrails/billing-admin > @base-ui/react/menu",
      "@openrails/billing-admin > @base-ui/react/merge-props",
      "@openrails/billing-admin > @base-ui/react/popover",
      "@openrails/billing-admin > @base-ui/react/select",
      "@openrails/billing-admin > @base-ui/react/separator",
      "@openrails/billing-admin > @base-ui/react/switch",
      "@openrails/billing-admin > @base-ui/react/tabs",
      "@openrails/billing-admin > @base-ui/react/tooltip",
      "@openrails/billing-admin > @base-ui/react/use-render",
      "@openrails/billing-admin > @hugeicons/core-free-icons",
      "@openrails/billing-admin > @hugeicons/react",
      "@openrails/billing-admin > @openrails/billing-ui/client",
      "@openrails/billing-admin > @openrails/billing-ui/locales/en",
      "@openrails/billing-admin > @openrails/billing-ui/react",
      "@openrails/billing-admin > @openrails/billing-ui/wire",
      "@openrails/billing-admin > @tanstack/react-form",
      "@openrails/billing-admin > @tanstack/react-table",
      "@openrails/billing-admin > class-variance-authority",
      "@openrails/billing-admin > clsx",
      "@openrails/billing-admin > react-grid-layout",
      "@openrails/billing-admin > recharts",
      "@openrails/billing-admin > sonner",
      "@openrails/billing-admin > tailwind-merge",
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
