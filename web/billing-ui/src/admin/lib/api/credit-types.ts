export type {
  WalletGrant,
  WalletTransaction,
  ListPage,
} from "#orck/client/generated/wire"

export interface WalletGrantInput {
  currency: string
  // Major-unit decimal string (docs/client.md#without-the-go-client).
  amount: string
  source: "admin"
  source_id: string
  expires_at?: string // RFC3339
  description?: string
}
