import { forwardRef, useState, type ComponentPropsWithoutRef } from "react"

function EyeSvg({ open }: { open: boolean }) {
  if (open) {
    return (
      <svg
        width="16"
        height="16"
        viewBox="0 0 24 24"
        fill="none"
        stroke="currentColor"
        strokeWidth="2"
        strokeLinecap="round"
        strokeLinejoin="round"
        aria-hidden="true"
      >
        <path d="M2.062 12.348a1 1 0 0 1 0-.696 10.75 10.75 0 0 1 19.876 0 1 1 0 0 1 0 .696 10.75 10.75 0 0 1-19.876 0" />
        <circle cx="12" cy="12" r="3" />
      </svg>
    )
  }
  return (
    <svg
      width="16"
      height="16"
      viewBox="0 0 24 24"
      fill="none"
      stroke="currentColor"
      strokeWidth="2"
      strokeLinecap="round"
      strokeLinejoin="round"
      aria-hidden="true"
    >
      <path d="M10.733 5.076a10.744 10.744 0 0 1 11.205 6.575 1 1 0 0 1 0 .696 10.747 10.747 0 0 1-1.444 2.49" />
      <path d="M14.084 14.158a3 3 0 0 1-4.242-4.242" />
      <path d="M17.479 17.499a10.75 10.75 0 0 1-15.417-5.151 1 1 0 0 1 0-.696 10.75 10.75 0 0 1 4.446-5.143" />
      <path d="m2 2 20 20" />
    </svg>
  )
}

/**
 * Masked text input for deployment secrets (API keys, private keys).
 * Renders as `type="text"` with CSS disc masking so password managers never
 * treat infrastructure secrets as login passwords, with an eye toggle so
 * operators can verify pasted values.
 */
export const ConsoleSecretInput = forwardRef<
  HTMLInputElement,
  Omit<ComponentPropsWithoutRef<"input">, "type">
>(function ConsoleSecretInput({ className, disabled, ...props }, ref) {
  const [revealed, setRevealed] = useState(false)
  const label = revealed ? "Hide secret" : "Show secret"

  return (
    <div className="deploy-secret-input">
      <input
        ref={ref}
        {...props}
        className={className}
        disabled={disabled}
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
        className="deploy-secret-input-toggle"
        disabled={disabled}
        aria-label={label}
        aria-pressed={revealed}
        title={label}
        data-testid="secret-input-toggle"
        onClick={() => setRevealed((prev) => !prev)}
      >
        <EyeSvg open={!revealed} />
      </button>
    </div>
  )
})
