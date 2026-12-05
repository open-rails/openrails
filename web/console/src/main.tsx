import { StrictMode, type ReactNode } from "react"
import { createRoot } from "react-dom/client"
import { BrowserRouter } from "react-router-dom"
import "@openrails/billing-admin/styles.css"
import "./style.css"
import { bootstrapURL } from "./lib/mount"
import { ConsoleApp, ConsoleBoot } from "./app"
import type { BootstrapConfig } from "./config"

const root = createRoot(document.getElementById("root")!)
const render = (page: ReactNode) =>
  root.render(
    <StrictMode>
      <BrowserRouter basename="/admin">{page}</BrowserRouter>
    </StrictMode>
  )
render(<ConsoleBoot />)
fetch(bootstrapURL(), { cache: "no-store" })
  .then(async (response) => {
    if (!response.ok)
      throw new Error(`Console configuration failed (${response.status})`)
    const config = (await response.json()) as BootstrapConfig
    render(<ConsoleApp config={config} />)
  })
  .catch((error: unknown) =>
    root.render(
      <div role="alert">
        Admin console failed to start:{" "}
        {error instanceof Error ? error.message : String(error)}
      </div>
    )
  )
