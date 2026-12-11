import { useMerchantConfig } from "#orba/lib/capabilities"
import { Navigate, useLocation, useParams } from "#orba/router"

export function connectionsRedirectTo(search: string) {
  if (!search) return "/ops/connections"
  return `/ops/connections${search.startsWith("?") ? search : `?${search}`}`
}

export function importDetailRedirectTo(id: string, search: string) {
  const base = `/ops/connections/imports/${encodeURIComponent(id)}`
  if (!search) return base
  return `${base}${search.startsWith("?") ? search : `?${search}`}`
}

export function importRecordsRedirectTo(id: string, search: string) {
  const base = `/ops/connections/imports/${encodeURIComponent(id)}/records`
  if (!search) return base
  return `${base}${search.startsWith("?") ? search : `?${search}`}`
}

// Provider imports is unified into Connections (/ops/connections). Redirect
// legacy /data/provider-imports/* paths under /ops/connections so sidebar and
// breadcrumb highlight Ops › Connections while preserving query parameters.
export function ImportsPage() {
  const { search } = useLocation()
  if (!useMerchantConfig()) return null
  return <Navigate to={connectionsRedirectTo(search)} replace />
}

export function ImportDetailRedirectPage() {
  const { id = "" } = useParams<"id">()
  const { search } = useLocation()
  if (!useMerchantConfig()) return null
  return <Navigate to={importDetailRedirectTo(id, search)} replace />
}

export function ImportRecordsRedirectPage() {
  const { id = "" } = useParams<"id">()
  const { search } = useLocation()
  if (!useMerchantConfig()) return null
  return <Navigate to={importRecordsRedirectTo(id, search)} replace />
}
