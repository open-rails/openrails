import type { AdminClient, PageRequest } from "./client"
import type {
  CreateWebhookEndpointParams,
  DeleteResult,
  ListPage,
  RotateWebhookSecretParams,
  UpdateWebhookEndpointParams,
  WebhookDelivery,
  WebhookEndpoint,
  WebhookEndpointWithSecret,
} from "@openrails/billing-ui/wire"

export interface WebhookEndpointFilters {
  status?: "enabled" | "disabled"
}

export interface WebhookDeliveryFilters {
  status?: "pending" | "succeeded" | "failed"
  event_type?: string
}

export function createWebhookEndpoints(client: AdminClient) {
  const { api } = client

  const listWebhookEndpoints = (
    filters: WebhookEndpointFilters,
    page: PageRequest,
    signal?: AbortSignal
  ) =>
    api<ListPage<WebhookEndpoint>>("/webhook-endpoints", {
      query: { ...filters, ...page },
      signal,
    })

  const getWebhookEndpoint = (id: string, signal?: AbortSignal) =>
    api<WebhookEndpoint>(`/webhook-endpoints/${encodeURIComponent(id)}`, {
      signal,
    })

  const createWebhookEndpoint = (body: CreateWebhookEndpointParams) =>
    api<WebhookEndpointWithSecret>("/webhook-endpoints", {
      method: "POST",
      body,
    })

  const updateWebhookEndpoint = (
    id: string,
    body: UpdateWebhookEndpointParams
  ) =>
    api<WebhookEndpoint>(`/webhook-endpoints/${encodeURIComponent(id)}`, {
      method: "PATCH",
      body,
    })

  const deleteWebhookEndpoint = (id: string) =>
    api<DeleteResult>(`/webhook-endpoints/${encodeURIComponent(id)}`, {
      method: "DELETE",
    })

  const rotateWebhookSecret = (
    id: string,
    body?: RotateWebhookSecretParams
  ) =>
    api<WebhookEndpointWithSecret>(
      `/webhook-endpoints/${encodeURIComponent(id)}/rotate-secret`,
      {
        method: "POST",
        body,
      }
    )

  const testWebhookEndpoint = (id: string) =>
    api<WebhookDelivery>(
      `/webhook-endpoints/${encodeURIComponent(id)}/test`,
      {
        method: "POST",
      }
    )

  const listWebhookDeliveries = (
    endpointId: string,
    filters: WebhookDeliveryFilters,
    page: PageRequest,
    signal?: AbortSignal
  ) =>
    api<ListPage<WebhookDelivery>>(
      `/webhook-endpoints/${encodeURIComponent(endpointId)}/deliveries`,
      {
        query: { ...filters, ...page },
        signal,
      }
    )

  const replayWebhookDelivery = (endpointId: string, deliveryId: string) =>
    api<WebhookDelivery>(
      `/webhook-endpoints/${encodeURIComponent(endpointId)}/deliveries/${encodeURIComponent(deliveryId)}/replay`,
      {
        method: "POST",
      }
    )

  return {
    listWebhookEndpoints,
    getWebhookEndpoint,
    createWebhookEndpoint,
    updateWebhookEndpoint,
    deleteWebhookEndpoint,
    rotateWebhookSecret,
    testWebhookEndpoint,
    listWebhookDeliveries,
    replayWebhookDelivery,
  }
}
