import type { ComponentProps } from "react"

import type { BillingAppearance } from "./appearance"
import { useScopeProps } from "./scope-props"

/** Styling root for in-page billing surfaces. */
export function BillingUiRoot({
  appearance,
  className,
  style,
  ...props
}: ComponentProps<"div"> & { appearance?: BillingAppearance }) {
  const scope = useScopeProps(appearance)
  return (
    <div
      data-orck-theme={scope["data-orck-theme"]}
      className={
        className ? `${scope.className} ${className}` : scope.className
      }
      style={{ ...scope.style, ...style }}
      {...props}
    />
  )
}
