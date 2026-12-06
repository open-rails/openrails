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
  build: { outDir: "dist", emptyOutDir: true },
  // `task dev` makes this origin the API's public URL, so the port is fixed.
  // The API listens on loopback IPv4 only.
  server: {
    port: 3054,
    strictPort: true,
    proxy: createDevProxyConfig(path.resolve(__dirname, "../../tmp/dev.log")),
  },
}))
