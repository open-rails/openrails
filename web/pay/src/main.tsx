import "./csp"

import { StrictMode } from "react"
import { createRoot } from "react-dom/client"

import { App } from "./app"
import { payableIdFromPath, takeSecret } from "./secret"
import "./styles.css"

const payableId = payableIdFromPath()
const secret = payableId ? takeSecret(payableId) : null
const root = createRoot(document.getElementById("root")!)
root.render(
  <StrictMode>
    {payableId ? (
      <App payableId={payableId} secret={secret} />
    ) : (
      <p>Not found.</p>
    )}
  </StrictMode>
)
