import * as React from "react"
import { useMutation, useQueryClient } from "@tanstack/react-query"

import { Button } from "#orba/components/ui/button"
import { useAdminServices } from "#orba/context"
import { useAccess, useCatalogWrites } from "#orba/lib/capabilities"
import { Link } from "#orba/router"
import type { Incident } from "#orck/wire"

import {
  ActionButtonWithTooltip,
  AskedDialog,
  useActionGrant,
  useIncidentUpdates,
  type Asked,
} from "./action-dialog"
import {
  actionDoes,
  actionLabel,
  holdActions,
  kept,
  personReset,
  unmappedPrice,
} from "./model"

// IncidentControls is what a person does with the incident as a whole:
// acknowledge, snooze, a hold's release or discard, dismiss with why, or
// resolve. Kept provider facts are decided item by item, or placed by fixing
// their cause (an unmapped price is mapped in the catalog). A hold lifts when
// its cause clears, but for a breaker trip or an erasure hold, which a person
// resolves.
export function IncidentControls({
  incident: f,
  hideDismiss = false,
}: {
  incident: Incident
  hideDismiss?: boolean
}) {
  const { adminMutations, toast, toastApiError } = useAdminServices()
  const queryClient = useQueryClient()
  const canUpdate = useIncidentUpdates(f)
  const catalogWrites = useCatalogWrites()
  const resets = useAccess()?.hold_resets
  const may = useActionGrant()
  const acknowledge = useMutation(
    adminMutations.acknowledgeIncident(queryClient)
  )
  const snooze = useMutation(adminMutations.snoozeIncident(queryClient))
  const [asked, setAsked] = React.useState<Asked | null>(null)
  const open = f.status === "open"
  const busy = acknowledge.isPending || snooze.isPending
  const run = async (
    work: () => Promise<unknown>,
    done: string,
    failed: string
  ) => {
    try {
      await work()
      toast.success(done)
    } catch (err) {
      toastApiError(err, failed)
    }
  }
  const price = unmappedPrice(f)
  const held = holdActions(f).filter(may)
  const hold = Boolean(f.hold) && !personReset(f)
  // A breaker trip or an erasure hold is reset only by a signed-in person
  // holding its scope's reset authority (GET /v1/access hold_resets).
  const resettable =
    f.type === "hold.erasures"
      ? resets?.merchant_erasures
      : f.deployment
        ? resets?.deployment_breaker
        : resets?.merchant_breaker
  const resolvable =
    canUpdate &&
    (!personReset(f) || (Boolean(resettable) && !f.hold_opened_by_caller)) &&
    !kept(f) &&
    !hold &&
    f.status !== "resolved"
  const dismissible =
    canUpdate && open && !kept(f) && !f.hold && !hideDismiss

  return (
    <div
      className="flex flex-wrap items-center justify-end gap-2"
      data-testid="incident-controls"
    >
      {canUpdate && open && !f.acknowledged_at && (
        <ActionButtonWithTooltip
          hint="Marks this ticket as seen/in progress while keeping it open"
          button={
            <Button
              variant="outline"
              size="sm"
              disabled={busy}
              onClick={() =>
                void run(
                  () => acknowledge.mutateAsync(f.id),
                  "Acknowledged",
                  "Acknowledge"
                )
              }
            >
              Acknowledge
            </Button>
          }
        />
      )}
      {canUpdate && open && (
        <ActionButtonWithTooltip
          hint={
            f.snoozed_until
              ? "Returns this ticket to the active queue immediately"
              : "Hides for 24h, then returns automatically"
          }
          button={
            <Button
              variant="outline"
              size="sm"
              disabled={busy}
              onClick={() => {
                const until = f.snoozed_until
                  ? null
                  : new Date(Date.now() + 24 * 60 * 60 * 1000).toISOString()
                void run(
                  () => snooze.mutateAsync({ id: f.id, until }),
                  until ? "Snoozed for a day" : "Woken",
                  "Snooze"
                )
              }}
            >
              {f.snoozed_until ? "Wake" : "Snooze a day"}
            </Button>
          }
        />
      )}
      {price && catalogWrites && (
        <Link
          className="text-sm underline"
          to={`/catalog?${new URLSearchParams({
            map: price,
            ...(f.psp_id ? { psp: f.psp_id } : {}),
          })}`}
        >
          Map in catalog
        </Link>
      )}
      {hold && open && (
        <span className="text-xs text-muted-foreground">
          Lifts when its cause clears
        </span>
      )}
      {held.map((action) => {
        const does = actionDoes(action, f.type)
        return (
          <ActionButtonWithTooltip
            key={action}
            hint={does || undefined}
            button={
              <Button
                size="sm"
                variant={action === "release_held" ? "default" : "outline"}
                onClick={() => setAsked({ kind: "action", action })}
              >
                {actionLabel(action, f.type)}
              </Button>
            }
          />
        )
      })}
      {dismissible && (
        <ActionButtonWithTooltip
          hint="Not an issue / false positive — suppresses future alerts for this item"
          button={
            <Button
              variant="outline"
              size="sm"
              onClick={() => setAsked({ kind: "dismiss" })}
            >
              Dismiss
            </Button>
          }
        />
      )}
      {resolvable && (
        <ActionButtonWithTooltip
          hint="Fixed — will reopen if detected again"
          button={
            <Button
              variant="outline"
              size="sm"
              onClick={() => setAsked({ kind: "resolve" })}
            >
              Resolve
            </Button>
          }
        />
      )}
      {asked && (
        <AskedDialog
          incident={f}
          asked={asked}
          onClose={() => setAsked(null)}
        />
      )}
    </div>
  )
}
