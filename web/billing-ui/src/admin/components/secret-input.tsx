import * as React from "react"

import { Input } from "#orba/components/ui/input"

/**
 * Masked text input for API keys, webhook secrets, and vault credentials.
 * Uses `type="text"` with CSS text masking instead of `type="password"` so
 * browsers and password managers never treat merchant secrets as login
 * passwords or offer to save/autofill them.
 */
const SecretInput = React.forwardRef<
  HTMLInputElement,
  Omit<React.ComponentProps<"input">, "type">
>(function SecretInput(props, ref) {
  return (
    <Input
      ref={ref}
      {...props}
      type="text"
      autoComplete="off"
      autoCorrect="off"
      autoCapitalize="off"
      spellCheck={false}
      data-1p-ignore="true"
      data-lpignore="true"
      data-bwignore="true"
      data-form-type="other"
      data-secret-input=""
    />
  )
})

export { SecretInput }
