import { useAdminContext } from "../context"

// BillingAdmin's merchant: the host's, or a placeholder for a host whose
// connection is bound to one.
export function useAuth() {
  return { activeMerchant: useAdminContext().activeMerchant }
}

export function useSelectedMerchant() {
  const { activeMerchant } = useAdminContext()
  return activeMerchant.id || activeMerchant.slug
}
