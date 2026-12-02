import * as React from "react"
import { useMutation, useQueryClient } from "@tanstack/react-query"

import { Button } from "#orck/admin/components/ui/button"
import {
  Dialog,
  DialogContent,
  DialogDescription,
  DialogFooter,
  DialogHeader,
  DialogTitle,
} from "#orck/admin/components/ui/dialog"
import { Input } from "#orck/admin/components/ui/input"
import { Label } from "#orck/admin/components/ui/label"
import { useAdminServices } from "#orck/admin/context"
import { DIALOG_FORM } from "#orck/admin/lib/dialog-width"
import { errorText } from "#orck/admin/lib/error-text"
import { AdminMessage, useAdminUI } from "#orck/admin/ui-context"
import type { DeclaredBilling } from "#orck/client/generated/wire"

export function BookImportDialog({ onClose }: { onClose: () => void }) {
  const { text } = useAdminUI()
  const { previewBillingImport, applyBillingImport, queryRoot } = useAdminServices()
  const queryClient = useQueryClient()
  const fileInput = React.useId()
  const [file, setFile] = React.useState<File>()
  const preview = useMutation({
    mutationFn: async (selection: File) => {
      let book: unknown
      try {
        book = JSON.parse(await selection.text()) as unknown
      } catch {
        throw new Error(text("Choose a valid JSON file."))
      }
      if (!book || typeof book !== "object" || Array.isArray(book)) {
        throw new Error(text("Choose a billing book JSON object."))
      }
      const input = book as DeclaredBilling
      return { input, result: await previewBillingImport(input) }
    },
  })
  const apply = useMutation({
    mutationFn: applyBillingImport,
    onSuccess: () => queryClient.invalidateQueries({ queryKey: queryRoot() }),
  })
  const busy = preview.isPending || apply.isPending
  const result = apply.data ?? preview.data?.result
  const error = apply.error ?? preview.error
  const reviewedBook = preview.data?.input

  return (
    <Dialog open onOpenChange={(open) => !open && !busy && onClose()}>
      <DialogContent className={DIALOG_FORM}>
        <DialogHeader>
          <DialogTitle>
            <AdminMessage id="Import your data" />
          </DialogTitle>
          <DialogDescription>
            <AdminMessage id="Choose a billing book JSON file and review the changes before applying it." />
          </DialogDescription>
        </DialogHeader>
        <div className="grid gap-2">
          <Label htmlFor={fileInput}>
            <AdminMessage id="Billing book" />
          </Label>
          <Input
            id={fileInput}
            type="file"
            accept=".json,application/json"
            disabled={busy}
            onChange={(event) => {
              setFile(event.currentTarget.files?.[0])
              preview.reset()
              apply.reset()
            }}
          />
        </div>
        {error && (
          <p role="alert" className="text-sm text-destructive">
            {errorText(error).text}
          </p>
        )}
        {result && (
          <div className="grid gap-3 text-sm" role="status">
            <dl className="grid grid-cols-2 gap-3 sm:grid-cols-4">
              {[
                {
                  label: apply.isSuccess ? "Created" : "Would create",
                  count: result.imported.length,
                },
                {
                  label: apply.isSuccess ? "Updated" : "Would update",
                  count: result.updated.length,
                },
                { label: "Skipped", count: result.skipped.length },
                { label: "Blocked", count: result.blocked.length },
              ].map(({ label, count }) => (
                <div key={label}>
                  <dt className="text-muted-foreground">{text(label)}</dt>
                  <dd className="font-medium">{count}</dd>
                </div>
              ))}
            </dl>
            {result.blocked.length > 0 && (
              <details>
                <summary>
                  <AdminMessage id="Review blocked items" />
                </summary>
                <ul className="mt-2 max-h-52 space-y-2 overflow-y-auto">
                  {result.blocked.map((source, index) => (
                    <li key={`${source}:${index}`} className="break-words">
                      <span className="font-medium">{source}</span>
                      {result.reasons?.[source] && <p>{result.reasons[source]}</p>}
                    </li>
                  ))}
                </ul>
              </details>
            )}
          </div>
        )}
        <DialogFooter>
          <Button
            variant={preview.isSuccess ? "outline" : "default"}
            disabled={busy || !file}
            onClick={() => {
              if (!file) return
              apply.reset()
              preview.mutate(file)
            }}
          >
            <AdminMessage id={preview.isPending ? "Previewing…" : "Preview import"} />
          </Button>
          {reviewedBook && !apply.isSuccess && (
            <Button disabled={busy} onClick={() => apply.mutate(reviewedBook)}>
              <AdminMessage id={apply.isPending ? "Applying…" : "Apply import"} />
            </Button>
          )}
        </DialogFooter>
      </DialogContent>
    </Dialog>
  )
}
