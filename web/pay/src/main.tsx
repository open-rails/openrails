import "./csp"

import { StrictMode } from "react"
import { createRoot } from "react-dom/client"
import { BillingProvider, useBillingMessages, useMessages } from "@openrails/billing-ui"

import { App, language } from "./app"
import { payableIdFromPath, takeSecret } from "./secret"
import "./styles.css"

const payableId = payableIdFromPath()
const secret = payableId ? takeSecret(payableId) : null

function NotFound() {
  return <p>{useMessages().t("payPage.pageNotFound")}</p>
}

// The first paint waits for the language's words, so no English flashes first.
function Page() {
  const { ready } = useBillingMessages(language)
  if (!ready) return null
  return payableId ? <App payableId={payableId} secret={secret} /> : <NotFound />
}

const root = createRoot(document.getElementById("root")!)
// A provider without a client: the page's own words, in its language.
root.render(
  <StrictMode>
    <BillingProvider language={language}>
      <Page />
    </BillingProvider>
  </StrictMode>
)
