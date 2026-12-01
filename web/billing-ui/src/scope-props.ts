import type { CSSProperties } from "react"

import {
  appearanceStyle,
  appearanceTheme,
  type BillingAppearance,
  type BillingTheme,
} from "./appearance"
import { useUiSettings } from "./scope-context"
import { useBillingStyles } from "./styles"

export interface ScopeProps {
  className: string
  "data-orck-theme": BillingTheme
  style?: CSSProperties
}

/** Props that make an element a styling root; portals carry them too. */
export function useScopeProps(appearance?: BillingAppearance): ScopeProps {
  useBillingStyles()
  const settings = useUiSettings()
  const resolved = appearance ?? settings.appearance
  return {
    className: "orck",
    "data-orck-theme": appearanceTheme(resolved),
    style: appearanceStyle(resolved),
  }
}
