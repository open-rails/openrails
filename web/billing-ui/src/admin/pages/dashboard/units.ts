// The merchant's own units, as the dashboard formats their amounts: at
// each unit's scale with its name. Catalog staff read them from the catalog,
// others from the merchant's configuration; staff who can read neither see a
// unit's code instead.
import * as React from "react"
import { useQuery } from "@tanstack/react-query"

import { useAdminServices } from "#orck/admin/context"
import { useCatalogArea, useMerchantConfig } from "#orck/admin/lib/capabilities"
import { merchantUnits, type MerchantUnits } from "#orck/admin/lib/format"

export const MerchantUnitsContext = React.createContext<MerchantUnits>({})

// useDeclaredUnits reads the units the merchant declares.
export function useDeclaredUnits(): MerchantUnits {
  const { adminQueries } = useAdminServices()
  const catalog = useCatalogArea()
  const config = useMerchantConfig()
  const fromCatalog = useQuery({
    ...adminQueries.units(),
    enabled: catalog,
    retry: false,
  }).data
  const fromConfig = useQuery({
    ...adminQueries.merchantConfiguration(),
    enabled: !catalog && config,
    retry: false,
  }).data?.currencies
  const currencies = catalog ? fromCatalog : fromConfig
  return React.useMemo(() => merchantUnits(currencies), [currencies])
}

// useUnits are the units of the widget being drawn.
export const useUnits = () => React.useContext(MerchantUnitsContext)
