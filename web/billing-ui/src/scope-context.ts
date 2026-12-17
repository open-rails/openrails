import { createContext, useContext } from "react"

import type { BillingAppearance } from "./appearance"

export type Navigate = (to: string) => void

export interface UiSettings {
  appearance?: BillingAppearance
  brand?: string
  locale?: string
  navigate?: Navigate
  nonce?: string
}

export const UiContext = createContext<UiSettings>({})

export const useUiSettings = (): UiSettings => useContext(UiContext)
