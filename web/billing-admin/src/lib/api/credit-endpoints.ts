import type { AdminClient } from "./client"

import type {
  WalletGrant,
  WalletGrantInput,
  WalletTransaction,
  ListPage,
} from "./credit-types"

const customerPath = (id: string) =>
  `/customers/${encodeURIComponent(id)}`
export function createCreditEndpoints(client: AdminClient) {
  const { api } = client

  const listWalletGrants = (
    customer: string,
    currency: string,
    limit: number,
    cursor: string,
    signal?: AbortSignal
  ) =>
    api<ListPage<WalletGrant>>("/wallet-grants", {
      query: { customer_id: customer, currency, limit, cursor },
      signal,
    })

  const createWalletGrant = (customer: string, body: WalletGrantInput) =>
    api<WalletGrant>("/wallet-grants", {
      method: "POST",
      body: { customer_id: customer, ...body },
    })

  const listWalletTransactions = (
    customer: string,
    currency: string,
    limit: number,
    cursor: string,
    signal?: AbortSignal
  ) =>
    api<ListPage<WalletTransaction>>(
      `${customerPath(customer)}/wallet/transactions`,
      {
        query: { currency, limit, cursor },
        signal,
      }
    )
  return {
    listWalletGrants,
    createWalletGrant,
    listWalletTransactions,
  }
}
