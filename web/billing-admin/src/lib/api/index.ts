import type { AdminClient } from "./client"
import { createEndpoints } from "./endpoints"
import { createMetrics } from "./metrics"
import { createCreditEndpoints } from "./credit-endpoints"
import { createInvoiceEndpoints } from "./invoice-endpoints"
import { createInvoiceProfileEndpoints } from "./invoice-profile-endpoints"
import { createImportEndpoints } from "./import-endpoints"
import { createDiscountEndpoints } from "./discount-endpoints"
import { createCreditNoteEndpoints } from "./credit-note-endpoints"
import { createTaxRateEndpoints } from "./tax-rate-endpoints"
import { createWebhookEndpoints } from "./webhook-endpoints"

export function createAdminAPI(client: AdminClient) {
  const endpoints = createEndpoints(client)
  return {
    ...endpoints,
    ...createMetrics(client),
    ...createCreditEndpoints(client),
    ...createInvoiceEndpoints(client),
    ...createInvoiceProfileEndpoints(endpoints),
    ...createImportEndpoints(client),
    ...createDiscountEndpoints(client),
    ...createCreditNoteEndpoints(client),
    ...createTaxRateEndpoints(client),
    ...createWebhookEndpoints(client),
  }
}

export type AdminAPI = ReturnType<typeof createAdminAPI>
