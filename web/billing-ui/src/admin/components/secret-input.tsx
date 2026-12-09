import * as React from "react"
import { HugeiconsIcon } from "@hugeicons/react"
import { EyeIcon, EyeOffIcon } from "@hugeicons/core-free-icons"

import { Input } from "#orba/components/ui/input"
import { useAdminUI } from "#orba/ui-context"
import { cn } from "#orba/lib/utils"

/**
 * Masked text input for API keys, webhook secrets, and vault credentials.
 * Uses `type="text"` with CSS text masking instead of `type="password"` so
 * browsers and password managers never treat merchant secrets as login
 * passwords or offer to save/autofill them. Includes an eye toggle so users
 * can briefly reveal what they typed or pasted to verify accuracy.
 */
const SecretInput = React.forwardRef<
  HTMLInputElement,
  Omit<React.ComponentProps<"input">, "type">
>(function SecretInput({ className, disabled, ...props }, ref) {
  const { text } = useAdminUI()
  const [revealed, setRevealed] = React.useState(false)

  return (
    <div className="relative">
      <Input
        ref={ref}
        {...props}
        disabled={disabled}
        className={cn("pr-9", className)}
        type="text"
        autoComplete="off"
        autoCorrect="off"
        autoCapitalize="off"
        spellCheck={false}
        data-1p-ignore="true"
        data-lpignore="true"
        data-bwignore="true"
        data-form-type="other"
        data-secret-input={revealed ? "revealed" : "masked"}
      />
      <button
        type="button"
        disabled={disabled}
        aria-label={revealed ? text("Hide value") : text("Show value")}
        aria-pressed={revealed}
        data-testid="secret-input-toggle"
        onClick={() => setRevealed((prev) => !prev)}
        className="absolute inset-y-0 right-0 flex w-9 items-center justify-center rounded-r-md text-muted-foreground transition-colors hover:text-foreground focus-visible:ring-2 focus-visible:ring-ring focus-visible:outline-none disabled:pointer-events-none disabled:opacity-50"
      >
        <HugeiconsIcon
          icon={revealed ? EyeOffIcon : EyeIcon}
          className="size-4"
          aria-hidden="true"
        />
      </button>
    </div>
  )
})

export { SecretInput }
