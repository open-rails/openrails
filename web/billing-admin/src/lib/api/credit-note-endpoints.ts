import type { AdminClient, PageRequest } from "./client"
import type {
  CreateCreditNoteParams,
  CreditNote,
  CreditNotePreview,
  ListPage,
} from "@openrails/billing-ui/wire"

export interface CreditNoteFilters {
  invoice_id?: string
  customer_id?: string
}

export function createCreditNoteEndpoints(client: AdminClient) {
  const { api } = client

  const listCreditNotes = (
    filters: CreditNoteFilters,
    page: PageRequest,
    signal?: AbortSignal
  ) =>
    api<ListPage<CreditNote>>("/credit-notes", {
      query: { ...filters, ...page },
      signal,
    })

  const getCreditNote = (id: string, signal?: AbortSignal) =>
    api<CreditNote>(`/credit-notes/${encodeURIComponent(id)}`, { signal })

  const previewCreditNote = (
    body: CreateCreditNoteParams,
    signal?: AbortSignal
  ) =>
    api<CreditNotePreview>("/credit-notes/preview", {
      method: "POST",
      body,
      signal,
    })

  const createCreditNote = (
    body: CreateCreditNoteParams,
    idempotencyKey: string
  ) =>
    api<CreditNote>("/credit-notes", {
      method: "POST",
      body,
      headers: { "Idempotency-Key": idempotencyKey },
    })

  return {
    listCreditNotes,
    getCreditNote,
    previewCreditNote,
    createCreditNote,
  }
}
