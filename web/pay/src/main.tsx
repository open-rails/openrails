import "./csp"

import { StrictMode } from "react"
import { createRoot } from "react-dom/client"

import { App } from "./app"
import { payableIdFromPath, takeFragment } from "./secret"
import "./styles.css"

const payableId = payableIdFromPath()
const fragment = payableId ? takeFragment(payableId) : { secret: null }
const root = createRoot(document.getElementById("root")!)
root.render(
  <StrictMode>
    {payableId ? (
      <App payableId={payableId} secret={fragment.secret} fallbacks={fragment.fallbacks} />
    ) : (
      <p>Not found.</p>
    )}
  </StrictMode>
)
