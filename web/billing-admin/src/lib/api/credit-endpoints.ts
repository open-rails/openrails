import type { AdminClient } from "./client"

import type {
  CreditGrant,
  CreditGrantInput,
  CreditTransaction,
  ListPage,
} from "./credit-types"

const customerPath = (id: string) =>
  `/customers/${encodeURIComponent(id)}`
export function createCreditEndpoints(client: AdminClient) {
  const { api } = client

  const listCreditGrants = (
    customer: string,
    currency: string,
    limit: number,
    cursor: string,
    signal?: AbortSignal
  ) =>
    api<ListPage<CreditGrant>>("/credit-grants", {
      query: { customer_id: customer, currency, limit, cursor },
      signal,
    })

  const createCreditGrant = (customer: string, body: CreditGrantInput) =>
    api<CreditGrant>("/credit-grants", {
      method: "POST",
      body: { customer_id: customer, ...body },
    })

  const listCreditTransactions = (
    customer: string,
    currency: string,
    limit: number,
    cursor: string,
    signal?: AbortSignal
  ) =>
    api<ListPage<CreditTransaction>>(
      `${customerPath(customer)}/credit-transactions`,
      {
        query: { currency, limit, cursor },
        signal,
      }
    )
  return {
    listCreditGrants,
    createCreditGrant,
    listCreditTransactions,
  }
}
