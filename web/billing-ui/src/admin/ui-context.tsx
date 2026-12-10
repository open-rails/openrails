import { createContext, useContext } from "react"

export const AdminUIContext = createContext<{
  namespace: string
}>({ namespace: "" })

export function useAdminUI() {
  const context = useContext(AdminUIContext)
  function id(value: string): string
  function id(value: string | undefined): string | undefined
  function id(value: string | undefined) {
    return value === undefined ? undefined : `${context.namespace}${value}`
  }
  return {
    id,
  }
}

// PortalContext is the scope root overlays render into: dialogs, menus,
// tooltips and popovers stay inside the admin's styles.
export const PortalContext = createContext<HTMLElement | null>(null)

export const usePortal = () => useContext(PortalContext)
