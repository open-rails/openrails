import type { AdminClient } from "./client"

import type {
  WalletGrant,
  WalletGrantInput,
  WalletTransaction,
  ListPage,
} from "./credit-types"

const customerPath = (id: string) =>
  `/admin/customers/${encodeURIComponent(id)}`
export function createCreditEndpoints(client: AdminClient) {
  const { api } = client

  const listWalletGrants = (
    customer: string,
    currency: string,
    limit: number,
    cursor: string,
    signal?: AbortSignal
  ) =>
    api<ListPage<WalletGrant>>("/admin/wallet-grants", {
      query: { customer_id: customer, currency, limit, cursor },
      signal,
    })

  // A grant is a batch of one; the batch route is all or none.
  const createWalletGrant = async (
    customer: string,
    body: WalletGrantInput
  ) => {
    const out = await api<{ items: WalletGrant[] }>("/admin/wallet-grants", {
      method: "POST",
      body: { items: [{ customer_id: customer, ...body }] },
    })
    return out.items[0]
  }

  const listWalletTransactions = (
    customer: string,
    currency: string,
    limit: number,
    cursor: string,
    signal?: AbortSignal
  ) =>
    api<ListPage<WalletTransaction>>(
      `${customerPath(customer)}/balance/transactions`,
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
