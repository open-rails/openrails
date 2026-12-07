import { useMerchantConfig } from "#orba/lib/capabilities"
import { Navigate, useLocation } from "#orba/router"

export function connectionsRedirectTo(search: string) {
  if (!search) return "/ops/connections"
  return `/ops/connections${search.startsWith("?") ? search : `?${search}`}`
}

// Provider imports is unified into Connections (/ops/connections). Keep the
// legacy index path redirecting there while preserving query parameters such
// as ?psp=<id>, and keep /data/provider-imports/:id detail routes intact.
export function ImportsPage() {
  const { search } = useLocation()
  if (!useMerchantConfig()) return null
  return <Navigate to={connectionsRedirectTo(search)} replace />
}
