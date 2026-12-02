import { AdminMessage, useAdminUI } from "#orck/admin/ui-context"
import { useAdminServices } from "#orck/admin/context"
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
  DialogTrigger,
} from "#orck/admin/components/ui/dialog"
import { Label } from "#orck/admin/components/ui/label"
import { Textarea } from "#orck/admin/components/ui/textarea"
import { ApiError } from "#orck/admin/lib/api/client"
import { type CatalogApplicationReceipt } from "#orck/admin/lib/api/endpoints"
import type { CatalogConflict } from "#orck/client/generated/wire"
import { DIALOG_WIDE } from "#orck/admin/lib/dialog-width"

export function CatalogApplicationDialog() {
  const { toast, toastApiError, selectedMerchant, adminMutations } =
    useAdminServices()

  const { id: adminId, text: adminText } = useAdminUI()

  const [open, setOpen] = React.useState(false)
  const [document, setDocument] = React.useState("")
  const [reviewed, setReviewed] = React.useState(false)
  const [submitted, setSubmitted] = React.useState<string>()
  const [receipt, setReceipt] = React.useState<CatalogApplicationReceipt>()
  const [message, setMessage] = React.useState("")
  const [canEdit, setCanEdit] = React.useState(false)
  const [draftMerchant, setDraftMerchant] = React.useState<string>()
  const apply = useMutation(adminMutations.applyCatalog(useQueryClient()))

  const start = () => {
    setDraftMerchant(selectedMerchant())
    setDocument(
      JSON.stringify(
        {
          schema_version: 1,
          products: {},
        },
        null,
        2
      )
    )
    setSubmitted(undefined)
    setReceipt(undefined)
    setReviewed(false)
    setCanEdit(false)
    setMessage("")
  }

  const run = async () => {
    if (selectedMerchant() !== draftMerchant) {
      setMessage(
        "This draft belongs to another selected merchant. Return to that merchant before applying it."
      )
      return
    }
    const exactDocument = submitted ?? document
    setSubmitted(exactDocument)
    setCanEdit(false)
    setMessage("")
    try {
      const result = await apply.mutateAsync(exactDocument)
      setReceipt(result)
      const skipped = result.conflicts?.length ?? 0
      setMessage(
        result.replayed
          ? "This batch was already applied. No changes were repeated, and later catalog edits were preserved."
          : skipped > 0
            ? `${skipped} ${skipped === 1 ? "declaration was" : "declarations were"} skipped. Read the current catalog before reapplying those changes.`
            : "Batch applied. Review the current catalog before preparing another batch."
      )
      if (skipped > 0) {
        setCanEdit(true)
        toast.warning(`Catalog batch applied; ${skipped} skipped`)
      } else {
        toast.success(
          result.replayed
            ? "Original batch receipt returned"
            : "Catalog batch applied"
        )
      }
    } catch (err) {
      const refused =
        err instanceof ApiError &&
        err.status >= 400 &&
        err.status < 500 &&
        err.status !== 408
      setCanEdit(refused)
      setMessage(
        refused
          ? "Batch refused. Review the error and edit the document before trying again."
          : "The outcome could not be confirmed. Retry this exact document to retrieve its receipt without repeating changes."
      )
      toastApiError(err, "Apply catalog")
    }
  }

  return (
    <Dialog
      open={open}
      onOpenChange={(next) => {
        if (apply.isPending) return
        setOpen(next)
        if (next && !document) start()
      }}
    >
      <DialogTrigger
        render={
          <Button variant="outline" size="sm">
            <AdminMessage id={"Apply catalog"} />
          </Button>
        }
      />
      <DialogContent className={DIALOG_WIDE}>
        <DialogHeader>
          <DialogTitle>
            <AdminMessage id={"Apply catalog changes"} />
          </DialogTitle>
          <DialogDescription>
            <AdminMessage
              id={
                "Paste a JSON or YAML catalog document. To edit an existing product, price key, meter or limit, include the expected_revision from the current catalog. A stale change is skipped and listed. Omitted records stay unchanged."
              }
            />
          </DialogDescription>
        </DialogHeader>
        <div className="grid gap-3">
          <Label htmlFor={adminId("catalog-application")}>
            <AdminMessage id={"Catalog document"} />
          </Label>
          <Textarea
            id={adminId("catalog-application")}
            className="max-h-80 min-h-48 font-mono text-xs"
            spellCheck={false}
            value={document}
            disabled={submitted !== undefined}
            onChange={(event) => {
              setDocument(event.target.value)
              setReviewed(false)
            }}
          />
          {reviewed && !submitted && (
            <p className="text-sm">
              <AdminMessage
                id={
                  "Review complete. Applying sends this exact document; this is not a database diff."
                }
              />
            </p>
          )}
          {message && (
            <p role="status" className="text-sm">
              {message}
            </p>
          )}
          {receipt && receipt.conflicts.length > 0 && (
            <CatalogConflicts conflicts={receipt.conflicts} />
          )}
          {receipt && (
            <pre
              aria-label={adminText("Batch receipt")}
              className="max-h-48 overflow-auto rounded-md border p-3 text-xs"
            >
              {JSON.stringify(receipt, null, 2)}
            </pre>
          )}
        </div>
        <DialogFooter>
          {canEdit && (
            <Button
              variant="outline"
              onClick={() => {
                setSubmitted(undefined)
                setReceipt(undefined)
                setReviewed(false)
                setCanEdit(false)
                setMessage("")
              }}
            >
              <AdminMessage id={"Edit batch"} />
            </Button>
          )}
          {receipt ? (
            <Button onClick={() => start()}>
              <AdminMessage id={"New batch"} />
            </Button>
          ) : submitted !== undefined ? (
            <Button
              disabled={apply.isPending || canEdit}
              onClick={() => void run()}
            >
              {apply.isPending ? "Applying…" : "Retry exact batch"}
            </Button>
          ) : reviewed ? (
            <Button disabled={!document.trim()} onClick={() => void run()}>
              <AdminMessage id={"Apply reviewed batch"} />
            </Button>
          ) : (
            <Button
              disabled={!document.trim()}
              onClick={() => setReviewed(true)}
            >
              <AdminMessage id={"Review batch"} />
            </Button>
          )}
        </DialogFooter>
      </DialogContent>
    </Dialog>
  )
}

function CatalogConflicts({ conflicts }: { conflicts: CatalogConflict[] }) {
  const { text: adminText } = useAdminUI()

  return (
    <ul
      aria-label={adminText("Skipped declarations")}
      className="grid gap-2 text-sm"
    >
      {conflicts.map((conflict) => (
        <li
          key={`${conflict.object}:${conflict.product_key ?? ""}:${conflict.key}`}
          className="rounded-md border p-2"
        >
          <p className="font-medium">
            {conflict.product_key
              ? `Price ${conflict.key} of product ${conflict.product_key}`
              : conflict.object === "entitlement_replacements"
                ? adminText("Entitlement replacements")
                : `${{ meter: "Meter", limit: "Limit", product: "Product", price: "Price", grant: "Grant" }[conflict.object]} ${conflict.key}`}
          </p>
          <p className="mt-1 text-xs text-muted-foreground">
            <AdminMessage id={"Expected revision"} />{" "}
            {conflict.expected_revision ?? adminText("Omitted")}
            {" · "}
            <AdminMessage id={"Current revision"} />{" "}
            {conflict.current_revision ?? adminText("Absent")}
          </p>
        </li>
      ))}
    </ul>
  )
}
