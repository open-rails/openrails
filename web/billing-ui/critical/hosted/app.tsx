import { createRoot } from "react-dom/client"
import {
  EmbeddedPayment,
  type EmbeddedPaymentCompletion,
} from "@openrails/billing-ui"

declare global {
  interface Window {
    hostedFixture: { urls: string[]; invoices: string[]; attacker: string; checkoutSession?: string }
    completions: EmbeddedPaymentCompletion[]
    messageSeen: number
    showInvoice: (index: number) => void
    showURL: (url: string) => void
  }
}
window.hostedFixture = await (await fetch("/__fixture/config")).json()
window.completions = []
window.messageSeen = 0
window.addEventListener("message", () => {
  window.messageSeen++
})
const root = createRoot(document.getElementById("app")!)
window.showURL = (url) =>
  root.render(
    <EmbeddedPayment
      url={url}
      fallbacks={{ ccbill: { for: ["stripe"], afterFailures: 2 } }}
      onComplete={(result) => {
        window.completions.push(result)
      }}
    />
  )
window.showInvoice = (index) => window.showURL(window.hostedFixture.urls[index])
window.showInvoice(0)
document.body.dataset.ready = "true"
