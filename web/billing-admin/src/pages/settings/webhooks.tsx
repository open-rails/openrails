import { AdminMessage, useAdminUI } from "#orba/ui-context"
import { useAdminServices } from "#orba/context"
import * as React from "react"
import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query"
import type { ColumnDef } from "@tanstack/react-table"
import { useSearchParams } from "#orba/router"

import { CursorPager } from "#orba/components/cursor-pager"
import { DataTable } from "#orba/components/data-table"
import { StatusBadge } from "#orba/components/status-badge"
import { Badge } from "#orba/components/ui/badge"
import { Button } from "#orba/components/ui/button"
import {
  Card,
  CardContent,
  CardDescription,
  CardHeader,
  CardTitle,
} from "#orba/components/ui/card"
import {
  Dialog,
  DialogContent,
  DialogDescription,
  DialogFooter,
  DialogHeader,
  DialogTitle,
} from "#orba/components/ui/dialog"
import { Input } from "#orba/components/ui/input"
import { Label } from "#orba/components/ui/label"
import { useConfirm } from "#orba/lib/confirm"
import {
  useMerchantConfig,
  useMerchantConfigEdits,
} from "#orba/lib/capabilities"
import { useCursorPages, useUrlCursor } from "#orba/lib/cursor-pages"
import { DIALOG_FORM, DIALOG_WIDE } from "#orba/lib/dialog-width"
import { errorText } from "#orba/lib/error-text"
import { formatDate, shortId } from "#orba/lib/format"
import type {
  CreateWebhookEndpointParams,
  UpdateWebhookEndpointParams,
  WebhookDelivery,
  WebhookEndpoint,
  WebhookEndpointWithSecret,
} from "@openrails/billing-ui/wire"
import { ReadOnlyNotice } from "./setting-fields"

type EndpointStatusFilter = "" | "enabled" | "disabled"
type DeliveryStatusFilter = "" | "pending" | "succeeded" | "failed"

// Canonical billing.HostEventType values accepted by outbound webhook subscriptions.
const HOST_EVENT_TYPES = [
  "balance.depleted",
  "balance.low",
  "checkout.session.completed",
  "checkout.session.created",
  "checkout.session.expired",
  "credit_grant.created",
  "credit_grant.expired",
  "credit_grant.revoked",
  "credit_note.created",
  "customer.created",
  "customer.erased",
  "customer.updated",
  "delinquency.cleared",
  "delinquency.entered",
  "delinquency.grace",
  "dispute.closed",
  "dispute.created",
  "dispute.updated",
  "incident.opened",
  "incident.resolved",
  "incident.updated",
  "invoice.created",
  "invoice.finalized",
  "invoice.marked_uncollectible",
  "invoice.paid",
  "invoice.payment_failed",
  "invoice.requires_action",
  "invoice.voided",
  "mandate.revoked",
  "payment.failed",
  "payment.refunded",
  "payment.settled",
  "payment_method.attached",
  "payment_method.detached",
  "payment_method.updated",
  "product.entitlements_changed",
  "psp.recovered",
  "psp.stale",
  "receivable.high",
  "subscription.canceled",
  "subscription.created",
  "subscription.ended",
  "subscription.past_due",
  "subscription.renewed",
  "subscription.resumed",
  "subscription.updated",
] as const

const GRACE_PERIOD_OPTIONS = [
  { label: "24 hours (default)", seconds: 86400 },
  { label: "1 hour", seconds: 3600 },
  { label: "72 hours", seconds: 259200 },
  { label: "7 days (maximum)", seconds: 604800 },
  { label: "Drop previous secret immediately", seconds: 0 },
]

interface RevealedSecret {
  title: string
  url: string
  secret: string
  version: number
  previousExpiresAt?: string
}

export function WebhooksSettingsPage() {
  return useMerchantConfig() ? <WebhooksSettingsView /> : null
}

function WebhooksSettingsView() {
  const { adminQueries, adminMutations, toast, toastApiError } =
    useAdminServices()
  const { text, id: adminId } = useAdminUI()
  const canEdit = useMerchantConfigEdits()
  const confirm = useConfirm()
  const queryClient = useQueryClient()

  const [params, setParams] = useSearchParams()
  const rawStatus = params.get("status") ?? ""
  const statusFilter: EndpointStatusFilter =
    rawStatus === "enabled" || rawStatus === "disabled" ? rawStatus : ""

  const paging = useUrlCursor(25)
  const endpointsQuery = useQuery(
    adminQueries.webhookEndpoints(
      statusFilter ? { status: statusFilter } : {},
      paging.size,
      paging.cursor
    )
  )

  const [selectedEndpointId, setSelectedEndpointId] = React.useState<
    string | null
  >(null)
  const [createOpen, setCreateOpen] = React.useState(false)
  const [editingEndpoint, setEditingEndpoint] =
    React.useState<WebhookEndpoint | null>(null)
  const [rotatingEndpoint, setRotatingEndpoint] =
    React.useState<WebhookEndpoint | null>(null)
  // Ephemeral in-memory state only — never persisted to storage or URL.
  const [revealedSecret, setRevealedSecret] =
    React.useState<RevealedSecret | null>(null)
  const [testingId, setTestingId] = React.useState<string | null>(null)

  React.useEffect(() => {
    return () => {
      setRevealedSecret(null)
    }
  }, [])

  const endpoints = React.useMemo(
    () => endpointsQuery.data?.data ?? [],
    [endpointsQuery.data?.data]
  )
  const selectedEndpoint = React.useMemo(
    () =>
      endpoints.find((ep) => ep.id === selectedEndpointId) ??
      endpoints[0] ??
      null,
    [endpoints, selectedEndpointId]
  )

  const updateEndpoint = useMutation(
    adminMutations.updateWebhookEndpoint(queryClient)
  )
  const deleteEndpoint = useMutation(
    adminMutations.deleteWebhookEndpoint(queryClient)
  )
  const testEndpoint = useMutation(
    adminMutations.testWebhookEndpoint(queryClient)
  )

  const [now] = React.useState(() => Date.now())

  const handleToggleEnabled = async (ep: WebhookEndpoint) => {
    const nextStatus = ep.status === "enabled" ? "disabled" : "enabled"
    try {
      await updateEndpoint.mutateAsync({
        id: ep.id,
        body: { status: nextStatus },
      })
      toast.success(
        nextStatus === "enabled"
          ? "Webhook endpoint enabled"
          : "Webhook endpoint disabled"
      )
    } catch (err) {
      toastApiError(err, "Update webhook endpoint")
    }
  }

  const handleDelete = async (ep: WebhookEndpoint) => {
    if (
      !(await confirm({
        title: "Delete webhook endpoint?",
        description: `Events will stop dispatching to ${ep.url} and its signing secret will be removed from Vault.`,
        confirmLabel: "Delete endpoint",
      }))
    ) {
      return
    }
    try {
      await deleteEndpoint.mutateAsync(ep.id)
      if (selectedEndpointId === ep.id) setSelectedEndpointId(null)
      toast.success("Webhook endpoint deleted")
    } catch (err) {
      toastApiError(err, "Delete webhook endpoint")
    }
  }

  const handleSendTest = async (ep: WebhookEndpoint) => {
    setTestingId(ep.id)
    try {
      await testEndpoint.mutateAsync(ep.id)
      setSelectedEndpointId(ep.id)
      toast.success("Test webhook delivery queued")
    } catch (err) {
      toastApiError(err, "Send test webhook")
    } finally {
      setTestingId(null)
    }
  }

  const columns: ColumnDef<WebhookEndpoint, unknown>[] = [
    {
      header: "Endpoint",
      cell: ({ row }) => {
        const ep = row.original
        const isSelected = selectedEndpoint?.id === ep.id
        return (
          <div className="grid max-w-sm gap-0.5">
            <div className="flex flex-wrap items-center gap-1.5">
              <span className="font-mono text-xs font-medium break-all">
                {ep.url}
              </span>
              {isSelected && (
                <Badge variant="secondary" className="text-[11px]">
                  <AdminMessage id="Selected" />
                </Badge>
              )}
            </div>
            {ep.description && (
              <span className="text-xs text-muted-foreground">
                {ep.description}
              </span>
            )}
          </div>
        )
      },
    },
    {
      header: "Events",
      cell: ({ row }) => {
        const types = row.original.event_types
        if (types.includes("*")) {
          return (
            <Badge variant="outline">
              <AdminMessage id="All events (*)" />
            </Badge>
          )
        }
        const shown = types.slice(0, 3)
        const extra = types.length - shown.length
        return (
          <div className="flex flex-wrap gap-1">
            {shown.map((t) => (
              <Badge key={t} variant="outline" className="font-mono text-[11px]">
                {t}
              </Badge>
            ))}
            {extra > 0 && (
              <Badge variant="secondary" className="text-[11px]">
                +{extra}
              </Badge>
            )}
          </div>
        )
      },
    },
    {
      header: "Signing secret",
      cell: ({ row }) => {
        const ep = row.original
        const overlapActive =
          Boolean(ep.previous_secret_expires_at) &&
          new Date(ep.previous_secret_expires_at!).getTime() > now
        return (
          <div className="grid gap-0.5 text-xs">
            <span className="font-mono">
              whsec_••••{ep.secret_hint}{" "}
              <span className="text-muted-foreground">v{ep.secret_version}</span>
            </span>
            {overlapActive && (
              <span className="text-[11px] text-muted-foreground">
                <AdminMessage id="Dual-key until " />
                {formatDate(ep.previous_secret_expires_at)}
              </span>
            )}
          </div>
        )
      },
    },
    {
      header: "Status",
      cell: ({ row }) => (
        <div className="flex flex-wrap items-center gap-1">
          <StatusBadge status={row.original.status} />
          {row.original.consecutive_failures > 0 && (
            <Badge
              variant="secondary"
              className="bg-failed-surface text-failed text-[11px]"
            >
              {row.original.consecutive_failures}{" "}
              {row.original.consecutive_failures === 1
                ? text("failure")
                : text("failures")}
            </Badge>
          )}
        </div>
      ),
    },
    {
      header: "Last delivery",
      cell: ({ row }) =>
        row.original.last_delivery_at
          ? formatDate(row.original.last_delivery_at)
          : "—",
    },
    {
      header: "Actions",
      cell: ({ row }) => {
        const ep = row.original
        const isSelected = selectedEndpoint?.id === ep.id
        return (
          <div className="flex flex-wrap items-center gap-1.5">
            <Button
              type="button"
              size="sm"
              variant={isSelected ? "secondary" : "outline"}
              onClick={() => setSelectedEndpointId(ep.id)}
            >
              <AdminMessage id="Deliveries" />
            </Button>
            {canEdit && (
              <>
                <Button
                  type="button"
                  size="sm"
                  variant="outline"
                  disabled={
                    ep.status !== "enabled" || testingId === ep.id
                  }
                  onClick={() => void handleSendTest(ep)}
                >
                  {testingId === ep.id ? text("Sending…") : text("Send test")}
                </Button>
                <Button
                  type="button"
                  size="sm"
                  variant="outline"
                  onClick={() => setRotatingEndpoint(ep)}
                >
                  <AdminMessage id="Rotate secret" />
                </Button>
                <Button
                  type="button"
                  size="sm"
                  variant="outline"
                  onClick={() => setEditingEndpoint(ep)}
                >
                  <AdminMessage id="Edit" />
                </Button>
                <Button
                  type="button"
                  size="sm"
                  variant="ghost"
                  disabled={updateEndpoint.isPending}
                  onClick={() => void handleToggleEnabled(ep)}
                >
                  <AdminMessage
                    id={ep.status === "enabled" ? "Disable" : "Enable"}
                  />
                </Button>
                <Button
                  type="button"
                  size="sm"
                  variant="ghost"
                  className="text-destructive"
                  disabled={deleteEndpoint.isPending}
                  onClick={() => void handleDelete(ep)}
                >
                  <AdminMessage id="Delete" />
                </Button>
              </>
            )}
          </div>
        )
      },
    },
  ]

  const onSecretMinted = (title: string, result: WebhookEndpointWithSecret) => {
    setRevealedSecret({
      title,
      url: result.url,
      secret: result.signing_secret,
      version: result.secret_version,
      previousExpiresAt: result.previous_secret_expires_at,
    })
  }

  return (
    <div className="flex flex-col gap-6">
      <div className="flex flex-wrap items-start justify-between gap-4">
        <div>
          <h1 className="text-2xl font-semibold tracking-tight">
            <AdminMessage id="Webhooks" />
          </h1>
          <p className="text-sm text-muted-foreground">
            <AdminMessage id="Outbound Standard Webhooks endpoints signed with Vault-backed secrets." />
          </p>
        </div>
        {canEdit && (
          <Button type="button" onClick={() => setCreateOpen(true)}>
            <AdminMessage id="Add endpoint" />
          </Button>
        )}
      </div>

      <ReadOnlyNotice />

      <div className="flex flex-wrap items-end gap-3">
        <div className="grid gap-1.5">
          <Label htmlFor={adminId("webhook-status-filter")}>
            <AdminMessage id="Status" />
          </Label>
          <select
            id={adminId("webhook-status-filter")}
            className="h-9 rounded-md border bg-background px-2 text-sm"
            value={statusFilter}
            onChange={(e) => {
              const p = new URLSearchParams(params)
              if (e.target.value) p.set("status", e.target.value)
              else p.delete("status")
              p.delete("cursor")
              setParams(p, { replace: true, state: { cursors: {} } })
            }}
          >
            <option value="">{text("All statuses")}</option>
            <option value="enabled">{text("Enabled")}</option>
            <option value="disabled">{text("Disabled")}</option>
          </select>
        </div>
      </div>

      {endpointsQuery.error ? (
        <p role="alert" className="text-sm text-destructive">
          {errorText(endpointsQuery.error).text}
        </p>
      ) : (
        <>
          <DataTable
            columns={columns}
            data={endpoints}
            loading={endpointsQuery.isPending}
            emptyMessage="No webhook endpoints configured."
          />
          <CursorPager
            pages={paging}
            rows={endpoints.length}
            nextCursor={endpointsQuery.data?.next_cursor}
            busy={endpointsQuery.isFetching}
          />
        </>
      )}

      {selectedEndpoint && (
        <WebhookDeliveriesPanel
          endpoint={selectedEndpoint}
          canEdit={canEdit}
        />
      )}

      {canEdit && (
        <>
          <CreateWebhookEndpointDialog
            open={createOpen}
            onOpenChange={setCreateOpen}
            onCreated={(created) => {
              setSelectedEndpointId(created.id)
              onSecretMinted("Webhook signing secret created", created)
            }}
          />
          <EditWebhookEndpointDialog
            endpoint={editingEndpoint}
            onClose={() => setEditingEndpoint(null)}
          />
          <RotateWebhookSecretDialog
            endpoint={rotatingEndpoint}
            onClose={() => setRotatingEndpoint(null)}
            onRotated={(rotated) =>
              onSecretMinted("New webhook signing secret", rotated)
            }
          />
        </>
      )}

      <OneTimeSecretDialog
        revealed={revealedSecret}
        onClose={() => setRevealedSecret(null)}
      />
    </div>
  )
}

function WebhookDeliveriesPanel({
  endpoint,
  canEdit,
}: {
  endpoint: WebhookEndpoint
  canEdit: boolean
}) {
  const { adminQueries, adminMutations, toast, toastApiError } =
    useAdminServices()
  const { text, id: adminId } = useAdminUI()
  const queryClient = useQueryClient()

  const [status, setStatus] = React.useState<DeliveryStatusFilter>("")
  const [eventTypeDraft, setEventTypeDraft] = React.useState("")
  const [eventTypeFilter, setEventTypeFilter] = React.useState("")
  const [replayingId, setReplayingId] = React.useState<string | null>(null)

  const filterKey = `${endpoint.id}:${status}:${eventTypeFilter}`
  const paging = useCursorPages(filterKey, 25)

  const deliveriesQuery = useQuery(
    adminQueries.webhookDeliveries(
      endpoint.id,
      {
        status: status || undefined,
        event_type: eventTypeFilter || undefined,
      },
      paging.size,
      paging.cursor
    )
  )

  const replayMutation = useMutation(
    adminMutations.replayWebhookDelivery(queryClient)
  )

  const handleReplay = async (delivery: WebhookDelivery) => {
    setReplayingId(delivery.id)
    try {
      await replayMutation.mutateAsync({
        endpointId: endpoint.id,
        deliveryId: delivery.id,
      })
      toast.success("Delivery replay queued")
    } catch (err) {
      toastApiError(err, "Replay webhook delivery")
    } finally {
      setReplayingId(null)
    }
  }

  const columns: ColumnDef<WebhookDelivery, unknown>[] = [
    {
      header: "Event",
      cell: ({ row }) => (
        <div className="grid gap-0.5">
          <div className="flex flex-wrap items-center gap-1.5">
            <span className="font-mono text-xs font-medium">
              {row.original.event_type}
            </span>
            {row.original.is_test && (
              <Badge variant="outline" className="text-[11px]">
                <AdminMessage id="Test" />
              </Badge>
            )}
          </div>
          <span className="font-mono text-[11px] text-muted-foreground">
            {shortId(row.original.event_id, 18)}
          </span>
        </div>
      ),
    },
    {
      header: "Status",
      cell: ({ row }) => <StatusBadge status={row.original.status} />,
    },
    {
      header: "HTTP",
      cell: ({ row }) =>
        row.original.last_status_code != null ? (
          <Badge variant="secondary" className="font-mono tabular-nums">
            {row.original.last_status_code}
          </Badge>
        ) : (
          <span className="text-muted-foreground">—</span>
        ),
    },
    {
      header: "Attempts",
      cell: ({ row }) => (
        <span className="tabular-nums">{row.original.attempts}</span>
      ),
    },
    {
      header: "Last attempt / detail",
      cell: ({ row }) => {
        const d = row.original
        return (
          <div className="grid max-w-md gap-0.5 text-xs">
            <span className="whitespace-nowrap">
              {formatDate(d.delivered_at ?? d.last_attempt_at ?? d.created_at)}
            </span>
            {d.last_error_detail && (
              <span className="break-words text-destructive">
                {d.last_error_detail}
              </span>
            )}
            {d.last_response_excerpt && (
              <span className="truncate font-mono text-[11px] text-muted-foreground">
                {d.last_response_excerpt}
              </span>
            )}
            {d.next_retry_at && d.status === "pending" && (
              <span className="text-[11px] text-muted-foreground">
                <AdminMessage id="Next retry: " />
                {formatDate(d.next_retry_at)}
              </span>
            )}
          </div>
        )
      },
    },
    ...(canEdit
      ? [
          {
            header: "Actions",
            cell: ({ row }) => (
              <Button
                type="button"
                size="sm"
                variant="outline"
                disabled={
                  endpoint.status !== "enabled" ||
                  replayingId === row.original.id
                }
                onClick={() => void handleReplay(row.original)}
              >
                {replayingId === row.original.id
                  ? text("Queuing…")
                  : text("Replay")}
              </Button>
            ),
          } satisfies ColumnDef<WebhookDelivery, unknown>,
        ]
      : []),
  ]

  return (
    <Card>
      <CardHeader className="flex flex-row flex-wrap items-start justify-between gap-4">
        <div className="grid gap-1">
          <CardTitle>
            <AdminMessage id="Delivery log" />
          </CardTitle>
          <CardDescription className="font-mono text-xs break-all">
            {endpoint.url}
          </CardDescription>
        </div>
        <Button
          type="button"
          size="sm"
          variant="outline"
          disabled={deliveriesQuery.isFetching}
          onClick={() => void deliveriesQuery.refetch()}
        >
          <AdminMessage id="Refresh" />
        </Button>
      </CardHeader>
      <CardContent className="flex flex-col gap-4">
        <form
          className="flex flex-wrap items-end gap-3"
          onSubmit={(e) => {
            e.preventDefault()
            setEventTypeFilter(eventTypeDraft.trim())
          }}
        >
          <div className="grid gap-1.5">
            <Label htmlFor={adminId("delivery-status-filter")}>
              <AdminMessage id="Status" />
            </Label>
            <select
              id={adminId("delivery-status-filter")}
              className="h-9 rounded-md border bg-background px-2 text-sm"
              value={status}
              onChange={(e) =>
                setStatus(e.target.value as DeliveryStatusFilter)
              }
            >
              <option value="">{text("All statuses")}</option>
              <option value="pending">{text("Pending")}</option>
              <option value="succeeded">{text("Succeeded")}</option>
              <option value="failed">{text("Failed")}</option>
            </select>
          </div>
          <div className="grid gap-1.5">
            <Label htmlFor={adminId("delivery-event-filter")}>
              <AdminMessage id="Event type" />
            </Label>
            <Input
              id={adminId("delivery-event-filter")}
              value={eventTypeDraft}
              onChange={(e) => setEventTypeDraft(e.target.value)}
              placeholder="invoice.paid"
              className="w-56 font-mono text-xs"
            />
          </div>
          <Button type="submit" size="sm" variant="outline">
            <AdminMessage id="Apply filters" />
          </Button>
          {(status || eventTypeFilter) && (
            <Button
              type="button"
              size="sm"
              variant="ghost"
              onClick={() => {
                setStatus("")
                setEventTypeDraft("")
                setEventTypeFilter("")
              }}
            >
              <AdminMessage id="Clear filters" />
            </Button>
          )}
        </form>

        {deliveriesQuery.error ? (
          <p role="alert" className="text-sm text-destructive">
            {errorText(deliveriesQuery.error).text}
          </p>
        ) : (
          <>
            <DataTable
              columns={columns}
              data={deliveriesQuery.data?.data ?? []}
              loading={deliveriesQuery.isPending}
              emptyMessage="No deliveries recorded for this endpoint."
            />
            <CursorPager
              pages={paging}
              rows={deliveriesQuery.data?.data?.length ?? 0}
              nextCursor={deliveriesQuery.data?.next_cursor}
              busy={deliveriesQuery.isFetching}
            />
          </>
        )}
      </CardContent>
    </Card>
  )
}

function EventTypePicker({
  allEvents,
  onAllEventsChange,
  selectedEvents,
  onSelectedEventsChange,
}: {
  allEvents: boolean
  onAllEventsChange: (next: boolean) => void
  selectedEvents: string[]
  onSelectedEventsChange: (next: string[]) => void
}) {
  const { text } = useAdminUI()
  const [filter, setFilter] = React.useState("")

  const filtered = React.useMemo(() => {
    const q = filter.trim().toLowerCase()
    return q
      ? HOST_EVENT_TYPES.filter((t) => t.toLowerCase().includes(q))
      : [...HOST_EVENT_TYPES]
  }, [filter])

  const selectedSet = React.useMemo(
    () => new Set(selectedEvents),
    [selectedEvents]
  )

  const toggle = (eventType: string) => {
    if (selectedSet.has(eventType)) {
      onSelectedEventsChange(selectedEvents.filter((t) => t !== eventType))
    } else {
      onSelectedEventsChange([...selectedEvents, eventType])
    }
  }

  const scopeName = React.useId()

  return (
    <div className="grid gap-2">
      <div className="flex flex-wrap gap-4 text-sm">
        <label className="flex items-center gap-2">
          <input
            type="radio"
            name={scopeName}
            checked={allEvents}
            onChange={() => onAllEventsChange(true)}
          />
          <AdminMessage id="All events (*)" />
        </label>
        <label className="flex items-center gap-2">
          <input
            type="radio"
            name={scopeName}
            checked={!allEvents}
            onChange={() => onAllEventsChange(false)}
          />
          <AdminMessage id="Select specific events" />
        </label>
      </div>

      {!allEvents && (
        <div className="grid gap-2 rounded-md border p-3">
          <Input
            value={filter}
            onChange={(e) => setFilter(e.target.value)}
            placeholder={text("Filter event types…")}
            className="h-8 text-xs"
          />
          <div className="grid max-h-48 gap-1.5 overflow-y-auto sm:grid-cols-2">
            {filtered.map((eventType) => (
              <label
                key={eventType}
                className="flex items-center gap-2 font-mono text-xs"
              >
                <input
                  type="checkbox"
                  checked={selectedSet.has(eventType)}
                  onChange={() => toggle(eventType)}
                />
                <span>{eventType}</span>
              </label>
            ))}
          </div>
          <p className="text-xs text-muted-foreground">
            {selectedEvents.length}{" "}
            {selectedEvents.length === 1
              ? text("event selected")
              : text("events selected")}
          </p>
        </div>
      )}
    </div>
  )
}

function CreateWebhookEndpointDialog({
  open,
  onOpenChange,
  onCreated,
}: {
  open: boolean
  onOpenChange: (open: boolean) => void
  onCreated: (created: WebhookEndpointWithSecret) => void
}) {
  const busyRef = React.useRef(false)
  return (
    <Dialog
      open={open}
      onOpenChange={(next) => {
        if (!next && !busyRef.current) onOpenChange(false)
      }}
    >
      {open && (
        <CreateWebhookEndpointDialogContent
          busyRef={busyRef}
          onClose={() => onOpenChange(false)}
          onCreated={onCreated}
        />
      )}
    </Dialog>
  )
}

function CreateWebhookEndpointDialogContent({
  busyRef,
  onClose,
  onCreated,
}: {
  busyRef: React.MutableRefObject<boolean>
  onClose: () => void
  onCreated: (created: WebhookEndpointWithSecret) => void
}) {
  const { adminMutations, toast } = useAdminServices()
  const { id: adminId, text } = useAdminUI()
  const queryClient = useQueryClient()
  const mutation = useMutation(adminMutations.createWebhookEndpoint(queryClient))

  const [url, setUrl] = React.useState("")
  const [description, setDescription] = React.useState("")
  const [allEvents, setAllEvents] = React.useState(true)
  const [selectedEvents, setSelectedEvents] = React.useState<string[]>([])
  const [error, setError] = React.useState<string | null>(null)

  const handleSubmit = async (e: React.FormEvent) => {
    e.preventDefault()
    if (busyRef.current || mutation.isPending) return
    setError(null)

    const trimmedUrl = url.trim()
    if (!trimmedUrl) {
      setError("Enter a webhook URL.")
      return
    }
    const eventTypes = allEvents ? ["*"] : selectedEvents
    if (eventTypes.length === 0) {
      setError("Select at least one event type or choose All events (*).")
      return
    }

    const body: CreateWebhookEndpointParams = {
      url: trimmedUrl,
      event_types: eventTypes,
      ...(description.trim() ? { description: description.trim() } : {}),
    }

    busyRef.current = true
    try {
      const created = await mutation.mutateAsync(body)
      // Immediately clear the one-time signing_secret from TanStack mutation state.
      mutation.reset()
      toast.success("Webhook endpoint created")
      onClose()
      onCreated(created)
    } catch (err) {
      setError(errorText(err).text)
    } finally {
      busyRef.current = false
    }
  }

  return (
    <DialogContent className={DIALOG_WIDE}>
      <DialogHeader>
        <DialogTitle>
          <AdminMessage id="Add webhook endpoint" />
        </DialogTitle>
        <DialogDescription>
          <AdminMessage id="Register an HTTPS endpoint to receive signed Standard Webhooks events. The signing secret is shown once upon creation." />
        </DialogDescription>
      </DialogHeader>
      <form onSubmit={handleSubmit} className="grid gap-4">
        <div className="grid gap-1.5">
          <Label htmlFor={adminId("create-webhook-url")}>
            <AdminMessage id="Endpoint URL" />
          </Label>
          <Input
            id={adminId("create-webhook-url")}
            type="url"
            value={url}
            onChange={(e) => setUrl(e.target.value)}
            placeholder="https://api.example.com/webhooks/openrails"
            required
          />
        </div>
        <div className="grid gap-1.5">
          <Label htmlFor={adminId("create-webhook-description")}>
            <AdminMessage id="Description (optional)" />
          </Label>
          <Input
            id={adminId("create-webhook-description")}
            value={description}
            onChange={(e) => setDescription(e.target.value)}
            placeholder={text("Production billing fulfillment")}
          />
        </div>
        <div className="grid gap-1.5">
          <Label>
            <AdminMessage id="Subscribed events" />
          </Label>
          <EventTypePicker
            allEvents={allEvents}
            onAllEventsChange={setAllEvents}
            selectedEvents={selectedEvents}
            onSelectedEventsChange={setSelectedEvents}
          />
        </div>
        {error && (
          <p role="alert" className="text-sm text-destructive">
            {error}
          </p>
        )}
        <DialogFooter>
          <Button
            type="button"
            variant="outline"
            disabled={mutation.isPending}
            onClick={onClose}
          >
            <AdminMessage id="Cancel" />
          </Button>
          <Button type="submit" disabled={mutation.isPending}>
            {mutation.isPending ? text("Creating…") : text("Create endpoint")}
          </Button>
        </DialogFooter>
      </form>
    </DialogContent>
  )
}

function EditWebhookEndpointDialog({
  endpoint,
  onClose,
}: {
  endpoint: WebhookEndpoint | null
  onClose: () => void
}) {
  const busyRef = React.useRef(false)
  return (
    <Dialog
      open={endpoint !== null}
      onOpenChange={(open) => {
        if (!open && !busyRef.current) onClose()
      }}
    >
      {endpoint && (
        <EditWebhookEndpointDialogContent
          key={`${endpoint.id}:${endpoint.updated_at}`}
          endpoint={endpoint}
          busyRef={busyRef}
          onClose={onClose}
        />
      )}
    </Dialog>
  )
}

function EditWebhookEndpointDialogContent({
  endpoint,
  busyRef,
  onClose,
}: {
  endpoint: WebhookEndpoint
  busyRef: React.MutableRefObject<boolean>
  onClose: () => void
}) {
  const { adminMutations, toast } = useAdminServices()
  const { id: adminId, text } = useAdminUI()
  const queryClient = useQueryClient()
  const mutation = useMutation(adminMutations.updateWebhookEndpoint(queryClient))

  const isAllInitial = endpoint.event_types.includes("*")
  const [url, setUrl] = React.useState(endpoint.url)
  const [description, setDescription] = React.useState(
    endpoint.description ?? ""
  )
  const [status, setStatus] = React.useState<"enabled" | "disabled">(
    endpoint.status
  )
  const [allEvents, setAllEvents] = React.useState(isAllInitial)
  const [selectedEvents, setSelectedEvents] = React.useState<string[]>(() =>
    isAllInitial ? [] : [...endpoint.event_types]
  )
  const [error, setError] = React.useState<string | null>(null)

  const handleSubmit = async (e: React.FormEvent) => {
    e.preventDefault()
    if (busyRef.current || mutation.isPending) return
    setError(null)

    const trimmedUrl = url.trim()
    if (!trimmedUrl) {
      setError("Enter a webhook URL.")
      return
    }
    const eventTypes = allEvents ? ["*"] : selectedEvents
    if (eventTypes.length === 0) {
      setError("Select at least one event type or choose All events (*).")
      return
    }

    const body: UpdateWebhookEndpointParams = {
      url: trimmedUrl,
      description: description.trim(),
      status,
      event_types: eventTypes,
    }

    busyRef.current = true
    try {
      await mutation.mutateAsync({ id: endpoint.id, body })
      toast.success("Webhook endpoint updated")
      onClose()
    } catch (err) {
      setError(errorText(err).text)
    } finally {
      busyRef.current = false
    }
  }

  return (
    <DialogContent className={DIALOG_WIDE}>
      <DialogHeader>
        <DialogTitle>
          <AdminMessage id="Edit webhook endpoint" />
        </DialogTitle>
        <DialogDescription>
          <AdminMessage id="Update URL, description, status, or subscribed event types." />
        </DialogDescription>
      </DialogHeader>
      <form onSubmit={handleSubmit} className="grid gap-4">
        <div className="grid gap-1.5">
          <Label htmlFor={adminId("edit-webhook-url")}>
            <AdminMessage id="Endpoint URL" />
          </Label>
          <Input
            id={adminId("edit-webhook-url")}
            type="url"
            value={url}
            onChange={(e) => setUrl(e.target.value)}
            required
          />
        </div>
        <div className="grid gap-3 sm:grid-cols-2">
          <div className="grid gap-1.5">
            <Label htmlFor={adminId("edit-webhook-description")}>
              <AdminMessage id="Description" />
            </Label>
            <Input
              id={adminId("edit-webhook-description")}
              value={description}
              onChange={(e) => setDescription(e.target.value)}
            />
          </div>
          <div className="grid gap-1.5">
            <Label htmlFor={adminId("edit-webhook-status")}>
              <AdminMessage id="Status" />
            </Label>
            <select
              id={adminId("edit-webhook-status")}
              className="h-9 rounded-md border bg-background px-2 text-sm"
              value={status}
              onChange={(e) =>
                setStatus(e.target.value as "enabled" | "disabled")
              }
            >
              <option value="enabled">{text("Enabled")}</option>
              <option value="disabled">{text("Disabled")}</option>
            </select>
          </div>
        </div>
        <div className="grid gap-1.5">
          <Label>
            <AdminMessage id="Subscribed events" />
          </Label>
          <EventTypePicker
            allEvents={allEvents}
            onAllEventsChange={setAllEvents}
            selectedEvents={selectedEvents}
            onSelectedEventsChange={setSelectedEvents}
          />
        </div>
        {error && (
          <p role="alert" className="text-sm text-destructive">
            {error}
          </p>
        )}
        <DialogFooter>
          <Button
            type="button"
            variant="outline"
            disabled={mutation.isPending}
            onClick={onClose}
          >
            <AdminMessage id="Cancel" />
          </Button>
          <Button type="submit" disabled={mutation.isPending}>
            {mutation.isPending ? text("Saving…") : text("Save changes")}
          </Button>
        </DialogFooter>
      </form>
    </DialogContent>
  )
}

function RotateWebhookSecretDialog({
  endpoint,
  onClose,
  onRotated,
}: {
  endpoint: WebhookEndpoint | null
  onClose: () => void
  onRotated: (rotated: WebhookEndpointWithSecret) => void
}) {
  const busyRef = React.useRef(false)
  return (
    <Dialog
      open={endpoint !== null}
      onOpenChange={(open) => {
        if (!open && !busyRef.current) onClose()
      }}
    >
      {endpoint && (
        <RotateWebhookSecretDialogContent
          key={`${endpoint.id}:${endpoint.secret_version}`}
          endpoint={endpoint}
          busyRef={busyRef}
          onClose={onClose}
          onRotated={onRotated}
        />
      )}
    </Dialog>
  )
}

function RotateWebhookSecretDialogContent({
  endpoint,
  busyRef,
  onClose,
  onRotated,
}: {
  endpoint: WebhookEndpoint
  busyRef: React.MutableRefObject<boolean>
  onClose: () => void
  onRotated: (rotated: WebhookEndpointWithSecret) => void
}) {
  const { adminMutations, toast } = useAdminServices()
  const { id: adminId, text } = useAdminUI()
  const queryClient = useQueryClient()
  const mutation = useMutation(adminMutations.rotateWebhookSecret(queryClient))

  const [graceSeconds, setGraceSeconds] = React.useState("86400")
  const [error, setError] = React.useState<string | null>(null)

  const handleSubmit = async (e: React.FormEvent) => {
    e.preventDefault()
    if (busyRef.current || mutation.isPending) return
    setError(null)
    busyRef.current = true
    try {
      const rotated = await mutation.mutateAsync({
        id: endpoint.id,
        body: { grace_period_seconds: Number(graceSeconds) },
      })
      mutation.reset()
      toast.success("Signing secret rotated")
      onClose()
      onRotated(rotated)
    } catch (err) {
      setError(errorText(err).text)
    } finally {
      busyRef.current = false
    }
  }

  return (
    <DialogContent className={DIALOG_FORM}>
      <DialogHeader>
        <DialogTitle>
          <AdminMessage id="Rotate signing secret" />
        </DialogTitle>
        <DialogDescription>
          {`${text("Mint a new signing secret for")} ${endpoint.url}. ${text("During the grace period, deliveries are signed with both secrets.")}`}
        </DialogDescription>
      </DialogHeader>
      <form onSubmit={handleSubmit} className="grid gap-4">
        <div className="grid gap-1.5">
          <Label htmlFor={adminId("rotate-grace-period")}>
            <AdminMessage id="Previous secret grace period" />
          </Label>
          <select
            id={adminId("rotate-grace-period")}
            className="h-9 rounded-md border bg-background px-2 text-sm"
            value={graceSeconds}
            onChange={(e) => setGraceSeconds(e.target.value)}
          >
            {GRACE_PERIOD_OPTIONS.map((opt) => (
              <option key={opt.seconds} value={String(opt.seconds)}>
                {text(opt.label)}
              </option>
            ))}
          </select>
        </div>
        {error && (
          <p role="alert" className="text-sm text-destructive">
            {error}
          </p>
        )}
        <DialogFooter>
          <Button
            type="button"
            variant="outline"
            disabled={mutation.isPending}
            onClick={onClose}
          >
            <AdminMessage id="Cancel" />
          </Button>
          <Button type="submit" disabled={mutation.isPending}>
            {mutation.isPending ? text("Rotating…") : text("Rotate secret")}
          </Button>
        </DialogFooter>
      </form>
    </DialogContent>
  )
}

function OneTimeSecretDialog({
  revealed,
  onClose,
}: {
  revealed: RevealedSecret | null
  onClose: () => void
}) {
  return (
    <Dialog
      open={revealed !== null}
      onOpenChange={(open) => {
        if (!open) onClose()
      }}
    >
      {revealed && (
        <OneTimeSecretDialogContent
          key={`${revealed.url}:${revealed.version}:${revealed.secret.slice(-4)}`}
          revealed={revealed}
          onClose={onClose}
        />
      )}
    </Dialog>
  )
}

function OneTimeSecretDialogContent({
  revealed,
  onClose,
}: {
  revealed: RevealedSecret
  onClose: () => void
}) {
  const { text } = useAdminUI()
  const [copied, setCopied] = React.useState(false)

  const handleCopy = async () => {
    try {
      await navigator.clipboard.writeText(revealed.secret)
      setCopied(true)
    } catch {
      setCopied(false)
    }
  }

  return (
    <DialogContent className={DIALOG_FORM} data-testid="webhook-secret-dialog">
      <DialogHeader>
        <DialogTitle>{text(revealed.title)}</DialogTitle>
        <DialogDescription>
          <AdminMessage id="Copy this signing secret now. For security, it is stored in Vault and will never be shown again." />
        </DialogDescription>
      </DialogHeader>
      <div className="grid gap-3">
        <p className="font-mono text-xs break-all text-muted-foreground">
          {revealed.url} · v{revealed.version}
        </p>
        <div className="flex items-center gap-2 rounded-md border bg-muted p-3">
          <code
            className="min-w-0 flex-1 font-mono text-xs break-all select-all"
            data-testid="webhook-signing-secret"
          >
            {revealed.secret}
          </code>
          <Button
            type="button"
            size="sm"
            variant="outline"
            onClick={() => void handleCopy()}
          >
            {copied ? text("Copied") : text("Copy")}
          </Button>
        </div>
        {revealed.previousExpiresAt && (
          <p className="text-xs text-muted-foreground">
            <AdminMessage id="The previous signing secret remains valid until " />
            {formatDate(revealed.previousExpiresAt)}.
          </p>
        )}
      </div>
      <DialogFooter>
        <Button type="button" onClick={onClose}>
          <AdminMessage id="I have saved this secret" />
        </Button>
      </DialogFooter>
    </DialogContent>
  )
}
