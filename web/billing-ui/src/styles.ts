// The isolated stylesheet, installed when the first scope root mounts: an
// import of the package, or of a helper from it, adds no CSS to the page.
import { useInsertionEffect } from "react"

import "./styles.css"

// The build replaces this with the stylesheet (tooling/scoped-css).
const STYLESHEET = "__BILLING_UI_STYLESHEET__"
const ID = "billing-ui-styles"

let installed = false

function install() {
  if (installed || typeof document === "undefined") return
  installed = true
  let style = document.getElementById(ID)
  if (!style) {
    style = document.createElement("style")
    style.id = ID
    style.setAttribute("data-billing-ui", "")
    ;(document.head || document.documentElement).appendChild(style)
  }
  if (style.textContent !== STYLESHEET) style.textContent = STYLESHEET
}

/** Installs the stylesheet before a scope root's first paint. */
export function useBillingStyles() {
  useInsertionEffect(install, [])
}
