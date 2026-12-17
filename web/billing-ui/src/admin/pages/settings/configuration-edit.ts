import { useAdminServices } from "#orba/context"
import * as React from "react"
import { useMutation, useQueryClient } from "@tanstack/react-query"

import { ApiError } from "#orba/lib/api/client"
import { useRevisionSafeError } from "#orba/lib/revision"
import type {
  MerchantConfigurationState,
  UpdateMerchantConfigurationParams,
} from "#orck/wire"

type Change = Omit<UpdateMerchantConfigurationParams, "expected_revision">

// useConfigurationEdit edits the merchant's configuration at the revision it
// held when the edit opened, so a change made since is refused instead of
// overwritten; a refused edit closes and the configuration reloads.
export function useConfigurationEdit(
  configuration: MerchantConfigurationState | undefined
) {
  const { toastSaved, adminMutations } = useAdminServices()
  const handleMutationError = useRevisionSafeError()

  const [revision, setRevision] = React.useState<number | null>(null)
  const queryClient = useQueryClient()
  const update = useMutation(
    adminMutations.updateMerchantConfiguration(queryClient)
  )
  return {
    editing: revision !== null,
    open: () => {
      if (configuration) setRevision(configuration.revision)
    },
    close: () => setRevision(null),
    save: async (change: Change, saved: string, action: string) => {
      if (revision === null) return
      try {
        toastSaved(
          await update.mutateAsync({ ...change, expected_revision: revision }),
          saved
        )
        setRevision(null)
      } catch (err) {
        const stale = handleMutationError(err, {
          subject: "The configuration",
          action,
          onRevisionMismatch: () => setRevision(null),
        })
        if (!stale && err instanceof ApiError && err.merchantConfigReadOnly)
          setRevision(null)
      }
    },
  }
}
