import { useCallback } from "react"

import { useAdminServices } from "#orba/context"
import { ApiError } from "#orba/lib/api/client"

export interface RevisionSafeErrorOptions {
  /** Human-readable name for the stale object (e.g. `PSP ${psp.key}`). */
  subject: string
  /** Action label passed to toastApiError on non-revision errors. */
  action: string
  /** Optional handler invoked after toastStaleEdit on 409 revision_mismatch. */
  onRevisionMismatch?: (err: ApiError) => void
}

export function isRevisionMismatch(err: unknown): err is ApiError {
  return err instanceof ApiError && err.revisionMismatch
}

/**
 * Handles a revision-guarded mutation error: if the server rejected the write
 * with 409 `revision_mismatch`, notifies via `toastStaleEdit` and runs the
 * optional recovery callback; otherwise reports the error via `toastApiError`.
 * Returns `true` when the error was a revision mismatch.
 */
export function useRevisionSafeError() {
  const { toastApiError, toastStaleEdit } = useAdminServices()
  return useCallback(
    (err: unknown, options: RevisionSafeErrorOptions): boolean => {
      if (isRevisionMismatch(err)) {
        toastStaleEdit(options.subject)
        options.onRevisionMismatch?.(err)
        return true
      }
      toastApiError(err, options.action)
      return false
    },
    [toastApiError, toastStaleEdit]
  )
}
