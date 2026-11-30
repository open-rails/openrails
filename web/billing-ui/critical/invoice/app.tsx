import { createRoot } from "react-dom/client"
import { BillingProvider, InvoicePayment } from "@openrails/billing-ui"
import { createBillingClient, type Invoice } from "@openrails/billing-ui/client"

// The customer's open invoice, paid on this page through the real router;
// given as the host already read it when the fixture holds it.
const fixture = (await (await fetch("/__fixture/config")).json()) as {
  invoiceId: string
  invoice?: Invoice
  token: string
}
const client = createBillingClient({ baseUrl: "/v1", getToken: () => fixture.token })
const given = fixture.invoice ? { invoice: fixture.invoice } : {}
createRoot(document.getElementById("app")!).render(
  <BillingProvider client={client}>
    <InvoicePayment invoiceId={fixture.invoiceId} {...given} />
  </BillingProvider>
)
document.body.dataset.ready = "true"
