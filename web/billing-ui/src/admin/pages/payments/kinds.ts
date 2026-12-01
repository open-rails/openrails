import { statusLabel } from "#orck/admin/components/status-badge"

// KINDS are the charges a merchant tells apart; a card check is no charge.
export const KINDS = [
  { value: "initial", label: "Signup" },
  { value: "rebill", label: "Renewal" },
  { value: "dunning_retry,customer_retry", label: "Retry" },
  { value: "upgrade", label: "Upgrade" },
  { value: "collection", label: "Invoice" },
] as const
export const CHARGES = "initial,upgrade,rebill,dunning_retry,customer_retry,collection"

// kindLabel names an attempt's kind.
export function kindLabel(kind: string): string {
  return KINDS.find((k) => k.value.split(",").includes(kind))?.label ?? statusLabel(kind)
}

