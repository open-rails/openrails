import * as React from "react"
import { HugeiconsIcon } from "@hugeicons/react"
import { Add01Icon } from "@hugeicons/core-free-icons"
import { useForm } from "@tanstack/react-form"
import { useMutation, useQueryClient } from "@tanstack/react-query"

import { FormField } from "#orba/components/form-field"
import { FormFieldErrors } from "#orba/components/form-field-errors"
import { Button } from "#orba/components/ui/button"
import {
  Dialog,
  DialogContent,
  DialogDescription,
  DialogFooter,
  DialogHeader,
  DialogTitle,
  DialogTrigger,
} from "#orba/components/ui/dialog"
import { Input } from "#orba/components/ui/input"
import { useAdminServices } from "#orba/context"
import { DIALOG_FORM } from "#orba/lib/dialog-width"
import { useAdminUI } from "#orba/ui-context"
import type { Product } from "#orck/wire"

const tierRankError = ({ value }: { value: string }) =>
  Number.isInteger(Number(value)) ? undefined : "Enter a whole number"

function productFormValues(product?: Product) {
  return {
    key: product?.key ?? "",
    name: product?.display_name ?? "",
    description: product?.description ?? "",
    tierGroup: product?.tier_group ?? "",
    tierRank: String(product?.tier_rank ?? 0),
    entitlements: (product?.entitlements ?? []).join(","),
  }
}

export function ProductDialog({ product }: { product?: Product }) {
  const { toast, toastApiError, adminMutations } = useAdminServices()
  const { id: adminId } = useAdminUI()

  const [open, setOpen] = React.useState(false)
  const queryClient = useQueryClient()
  const createProduct = useMutation(adminMutations.createProduct(queryClient))
  const updateProduct = useMutation(adminMutations.updateProduct(queryClient))
  const form = useForm({
    defaultValues: productFormValues(product),
    onSubmit: async ({ value }) => {
      const entitlements = value.entitlements
        .split(",")
        .map((item) => item.trim())
        .filter(Boolean)

      try {
        if (product) {
          await updateProduct.mutateAsync({
            id: product.id,
            product: {
              display_name: value.name,
              description: value.description,
              tier_group: value.tierGroup || null,
              tier_rank: Number(value.tierRank) || 0,
              entitlements,
              expected_revision: product.revision,
            },
          })
          toast.success("Product updated")
        } else {
          await createProduct.mutateAsync({
            key: value.key,
            display_name: value.name,
            description: value.description,
            tier_group: value.tierGroup || undefined,
            tier_rank: Number(value.tierRank) || 0,
            entitlements,
          })
          toast.success("Product created")
        }
        form.reset(value)
        setOpen(false)
      } catch (err) {
        toastApiError(err, product ? "Update product" : "Create product")
      }
    },
  })

  const handleOpenChange = (next: boolean) => {
    if (next) form.reset(productFormValues(product))
    setOpen(next)
  }

  return (
    <Dialog open={open} onOpenChange={handleOpenChange}>
      <DialogTrigger
        render={
          product ? (
            <Button variant="ghost" size="xs">
              Edit
            </Button>
          ) : (
            <Button size="sm">
              <HugeiconsIcon icon={Add01Icon} className="size-4" /> Product
            </Button>
          )
        }
      />
      <DialogContent className={DIALOG_FORM}>
        <DialogHeader>
          <DialogTitle>{product ? "Edit product" : "New product"}</DialogTitle>
          <DialogDescription>
            A product is the thing a customer gets. You set what it costs
            afterwards, by adding a price to it.
          </DialogDescription>
        </DialogHeader>
        <form
          onSubmit={(event) => {
            event.preventDefault()
            event.stopPropagation()
            void form.handleSubmit()
          }}
          className="grid gap-4"
        >
          <div className="grid gap-3">
            {!product && (
              <form.Field
                name="key"
                validators={{
                  onBlur: ({ value }) =>
                    value.trim() ? undefined : "Enter a product key",
                }}
              >
                {(field) => (
                  <FormField
                    label="Key"
                    id="p-key"
                    hint="A short name you use in your own code. It cannot be changed later."
                  >
                    <Input
                      id={adminId("p-key")}
                      value={field.state.value}
                      onBlur={field.handleBlur}
                      onChange={(event) =>
                        field.handleChange(event.target.value)
                      }
                      placeholder="premium-monthly"
                      aria-invalid={field.state.meta.errors.length > 0}
                    />
                    <FormFieldErrors errors={field.state.meta.errors} />
                  </FormField>
                )}
              </form.Field>
            )}
            <form.Field
              name="name"
              validators={{
                onBlur: ({ value }) =>
                  value.trim() ? undefined : "Enter a display name",
              }}
            >
              {(field) => (
                <FormField
                  label="Display name"
                  id="p-name"
                  hint="What customers see on purchase and invoices."
                >
                  <Input
                    id={adminId("p-name")}
                    value={field.state.value}
                    onBlur={field.handleBlur}
                    onChange={(event) => field.handleChange(event.target.value)}
                    aria-invalid={field.state.meta.errors.length > 0}
                  />
                  <FormFieldErrors errors={field.state.meta.errors} />
                </FormField>
              )}
            </form.Field>
            <form.Field name="description">
              {(field) => (
                <FormField label="Description" id="p-desc">
                  <Input
                    id={adminId("p-desc")}
                    value={field.state.value}
                    onBlur={field.handleBlur}
                    onChange={(event) => field.handleChange(event.target.value)}
                  />
                </FormField>
              )}
            </form.Field>
            <div className="grid grid-cols-2 gap-3">
              <form.Field name="tierGroup">
                {(field) => (
                  <FormField
                    label="Tier group"
                    id="p-tg"
                    hint="Products in one group are upgrades of each other. Leave empty if this stands alone."
                  >
                    <Input
                      id={adminId("p-tg")}
                      value={field.state.value}
                      onBlur={field.handleBlur}
                      onChange={(event) =>
                        field.handleChange(event.target.value)
                      }
                    />
                  </FormField>
                )}
              </form.Field>
              <form.Field
                name="tierRank"
                validators={{ onChange: tierRankError }}
              >
                {(field) => (
                  <FormField
                    label="Tier rank"
                    id="p-tr"
                    hint="Higher rank means a higher tier in the group."
                  >
                    <Input
                      id={adminId("p-tr")}
                      type="number"
                      step={1}
                      value={field.state.value}
                      onBlur={field.handleBlur}
                      onChange={(event) =>
                        field.handleChange(event.target.value)
                      }
                      aria-invalid={field.state.meta.errors.length > 0}
                    />
                    <FormFieldErrors errors={field.state.meta.errors} />
                  </FormField>
                )}
              </form.Field>
            </div>
            <form.Field name="entitlements">
              {(field) => (
                <FormField
                  label="Entitlements"
                  id="p-ents"
                  hint="The access names your product checks. Separate several with commas."
                >
                  <Input
                    id={adminId("p-ents")}
                    value={field.state.value}
                    onBlur={field.handleBlur}
                    onChange={(event) => field.handleChange(event.target.value)}
                    placeholder="premium, downloads"
                  />
                </FormField>
              )}
            </form.Field>
          </div>
          <DialogFooter>
            <form.Subscribe
              selector={(state) =>
                [
                  state.values.key,
                  state.values.name,
                  state.isSubmitting,
                ] as const
              }
            >
              {([key, name, isSubmitting]) => (
                <>
                  <Button
                    type="button"
                    variant="outline"
                    disabled={isSubmitting}
                    onClick={() => setOpen(false)}
                  >
                    Cancel
                  </Button>
                  <Button
                    type="submit"
                    disabled={
                      isSubmitting || !name.trim() || (!product && !key.trim())
                    }
                  >
                    {isSubmitting ? "Saving…" : "Save product"}
                  </Button>
                </>
              )}
            </form.Subscribe>
          </DialogFooter>
        </form>
      </DialogContent>
    </Dialog>
  )
}
