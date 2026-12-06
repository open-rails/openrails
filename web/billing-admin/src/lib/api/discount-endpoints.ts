import type { AdminClient, PageRequest } from "./client"
import type {
  CreateDiscountCodeParams,
  CreateDiscountParams,
  Discount,
  DiscountCode,
  ListPage,
  UpdateDiscountCodeParams,
  UpdateDiscountParams,
} from "@openrails/billing-ui/wire"

export interface DiscountFilters {
  status?: "active" | "archived"
}

export interface DiscountCodeFilters {
  discount_id?: string
  status?: "active" | "inactive"
  code?: string
}

export function createDiscountEndpoints(client: AdminClient) {
  const { api } = client

  const listDiscounts = (
    filters: DiscountFilters,
    page: PageRequest,
    signal?: AbortSignal
  ) =>
    api<ListPage<Discount>>("/discounts", {
      query: { ...filters, ...page },
      signal,
    })

  const getDiscount = (id: string, signal?: AbortSignal) =>
    api<Discount>(`/discounts/${encodeURIComponent(id)}`, { signal })

  const createDiscount = (
    body: CreateDiscountParams,
    idempotencyKey?: string
  ) =>
    api<Discount>("/discounts", {
      method: "POST",
      body,
      headers: {
        "Idempotency-Key": idempotencyKey ?? crypto.randomUUID(),
      },
    })

  const updateDiscount = (id: string, body: UpdateDiscountParams) =>
    api<Discount>(`/discounts/${encodeURIComponent(id)}`, {
      method: "PATCH",
      body,
    })

  const listDiscountCodes = (
    filters: DiscountCodeFilters,
    page: PageRequest,
    signal?: AbortSignal
  ) =>
    api<ListPage<DiscountCode>>("/discount-codes", {
      query: { ...filters, ...page },
      signal,
    })

  const getDiscountCode = (id: string, signal?: AbortSignal) =>
    api<DiscountCode>(`/discount-codes/${encodeURIComponent(id)}`, { signal })

  const createDiscountCode = (
    body: CreateDiscountCodeParams,
    idempotencyKey?: string
  ) =>
    api<DiscountCode>("/discount-codes", {
      method: "POST",
      body,
      headers: {
        "Idempotency-Key": idempotencyKey ?? crypto.randomUUID(),
      },
    })

  const updateDiscountCode = (id: string, body: UpdateDiscountCodeParams) =>
    api<DiscountCode>(`/discount-codes/${encodeURIComponent(id)}`, {
      method: "PATCH",
      body,
    })

  return {
    listDiscounts,
    getDiscount,
    createDiscount,
    updateDiscount,
    listDiscountCodes,
    getDiscountCode,
    createDiscountCode,
    updateDiscountCode,
  }
}
