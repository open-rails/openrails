import type { AdminClient } from "./client"
import { createEndpoints } from "./endpoints"
import { createMetrics } from "./metrics"
import { createCreditEndpoints } from "./credit-endpoints"
import { createInvoiceEndpoints } from "./invoice-endpoints"
import { createInvoiceProfileEndpoints } from "./invoice-profile-endpoints"
import { createImportEndpoints } from "./import-endpoints"
import { createDiscountEndpoints } from "./discount-endpoints"
import { createCreditNoteEndpoints } from "./credit-note-endpoints"
import { createDuplicateResolutionEndpoints } from "./duplicate-resolution-endpoints"
import { createTaxProviderEndpoints } from "./tax-provider-endpoints"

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
    ...createDuplicateResolutionEndpoints(client),
    ...createTaxProviderEndpoints(client),
  }
}

export type AdminAPI = ReturnType<typeof createAdminAPI>
