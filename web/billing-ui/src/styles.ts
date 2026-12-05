// The isolated stylesheet, installed when the first scope root mounts: an
// import of the package, or of a helper from it, adds no CSS to the page.
import { useInsertionEffect } from "react"

import { useUiSettings } from "./scope-context"
import "./styles.css"

// The build replaces this with the stylesheet (tooling/scoped-css).
const STYLESHEET = "__BILLING_UI_STYLESHEET__"
const ID = "billing-ui-styles"

function createStyleElement(nonce?: string): HTMLStyleElement {
  const style = document.createElement("style")
  style.id = ID
  style.setAttribute("data-billing-ui", "")
  if (nonce) style.nonce = nonce
  style.textContent = STYLESHEET
  return style
}

/**
 * Installs or updates the billing-ui stylesheet tag in the document.
 * Safe in SSR / non-DOM environments; attaches `nonce` for CSP when provided.
 */
export function installBillingStyles(nonce?: string) {
  if (typeof document === "undefined") return
  const existing = document.getElementById(ID) as HTMLStyleElement | null
  if (!existing) {
    const style = createStyleElement(nonce)
    ;(document.head || document.documentElement)?.appendChild(style)
    return
  }
  if (nonce && !existing.nonce) {
    // Browsers evaluate CSP nonces at insertion time and ignore mutating
    // `nonce` in place on an already-rejected <style> tag, so replace it with
    // a fresh element whose nonce and CSS are set before insertion.
    const next = createStyleElement(nonce)
    if (typeof existing.replaceWith === "function") {
      existing.replaceWith(next)
    } else {
      const parent =
        existing.parentNode ?? document.head ?? document.documentElement
      existing.parentNode?.removeChild(existing)
      parent?.appendChild(next)
    }
    return
  }
  if (existing.textContent !== STYLESHEET) existing.textContent = STYLESHEET
}

/** Installs the stylesheet before a scope root's first paint. */
export function useBillingStyles(nonce?: string) {
  const settings = useUiSettings()
  const resolved = nonce ?? settings.nonce
  useInsertionEffect(() => {
    installBillingStyles(resolved)
  }, [resolved])
}
