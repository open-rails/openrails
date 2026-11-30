import { createRoot } from "react-dom/client"
import { BillingProvider, BuyButton, InvoicePayment } from "@openrails/billing-ui"
import { createBillingClient, type Invoice, type Price } from "@openrails/billing-ui/client"

// The customer's open invoice, paid on this page through the real router;
// given as the host already read it when the fixture holds it, or bought
// with a buy button of its price.
const fixture = (await (await fetch("/__fixture/config")).json()) as {
  invoiceId: string
  invoice?: Invoice
  buy?: string
  token: string
}
const client = createBillingClient({ baseUrl: "/v1", getToken: () => fixture.token })
const given = fixture.invoice ? { invoice: fixture.invoice } : {}
createRoot(document.getElementById("app")!).render(
  <BillingProvider client={client}>
    {fixture.buy ? (
      <BuyButton
        price={{ id: fixture.buy } as Price}
        label="Buy"
        onPaid={() => undefined}
        onSignInRequired={() => undefined}
      />
    ) : (
      <InvoicePayment invoiceId={fixture.invoiceId} {...given} />
    )}
  </BillingProvider>
)
document.body.dataset.ready = "true"
