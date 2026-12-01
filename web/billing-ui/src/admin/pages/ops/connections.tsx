import { AdminMessage, useAdminUI } from "#orck/admin/ui-context"
import { useAdminServices } from "#orck/admin/context"
import { useQuery } from "@tanstack/react-query"
import { Link } from "#orck/admin/router"

import { Badge } from "#orck/admin/components/ui/badge"
import {
  Table,
  TableBody,
  TableCell,
  TableHead,
  TableHeader,
  TableRow,
} from "#orck/admin/components/ui/table"
import { useMerchantConfig } from "#orck/admin/lib/capabilities"
import { errorText } from "#orck/admin/lib/error-text"
import { formatDate, timeAgo } from "#orck/admin/lib/format"
import {
  pspAccount,
  pspStatus,
  railName,
  toneClass,
  type Tone,
} from "#orck/admin/lib/psp-words"
import type { Connection } from "#orck/client/generated/wire"

export function ConnectionsPage() {
  return useMerchantConfig() ? <Connections /> : null
}

// state is a connection in a sentence: connected, or what holds it and why.
function state(c: Connection): { label: string; detail?: string; tone: Tone } {
  const p = c.psp
  const f = p.freshness
  switch (p.status) {
    case "not_configured":
      return {
        label: "Credentials missing: reads and payments are held",
        detail: pspStatus(p).reason,
        tone: "held",
      }
    case "credentials_rejected":
      return {
        label: "Credentials rejected: reads and payments are held",
        detail: p.status_reason ?? undefined,
        tone: "held",
      }
  }
  switch (f.cause) {
    case "unreachable":
      return {
        label: "Provider not answering",
        detail: `Since ${formatDate(f.failing_since)}. Reads retry on their own.`,
        tone: "held",
      }
    case "credentials_refused":
      return {
        label: "Credentials rejected on the last read",
        detail: `Since ${formatDate(f.failing_since)}.`,
        tone: "held",
      }
    case "not_configured":
      return { label: "Credentials missing: reads are held", tone: "held" }
    case "catching_up":
      return {
        label: "Catching up",
        detail: `Reading what happened since ${formatDate(f.known_through)}.`,
        tone: "muted",
      }
    case "imported":
      return {
        label: "Imported, never read",
        detail: "Its credentials let OpenRails read the provider.",
        tone: "held",
      }
    case "webhooks_silent":
      return {
        label: "Webhooks silent",
        detail:
          "Reads work but no webhook arrives: register the webhook endpoint at the provider again.",
        tone: "held",
      }
  }
  if (p.status === "draining")
    return {
      label: "Connected, draining",
      detail: `Archived; ${p.open_obligations} open subscriptions and operations still use it.`,
      tone: "muted",
    }
  return { label: "Connected", tone: "settled" }
}

// Connections is each payment account's link to its provider: whether it is
// connected, how its webhooks arrive, and how far its provider has been read.
function Connections() {
  const { text } = useAdminUI()
  const { adminQueries } = useAdminServices()
  const { data, isPending, error } = useQuery(adminQueries.connections())
  const rows = data?.data ?? []
  return (
    <div className="flex flex-col gap-4">
      <div>
        <h1 className="text-2xl font-semibold tracking-tight">
          <AdminMessage id="Connections" />
        </h1>
        <p className="text-sm text-muted-foreground">
          <AdminMessage id="Each payment account's link to its provider: whether it is connected, the webhooks it sends, and how far OpenRails has read it. What needs a person is an issue." />
        </p>
      </div>
      <div className="overflow-x-auto rounded-md border">
        <Table>
          <TableHeader>
            <TableRow className="hover:bg-transparent">
              {["Payment account", "Connection", "Webhooks", "Provider reads", ""].map(
                (h, i) => (
                  <TableHead key={i} className="text-muted-foreground">
                    {h && text(h)}
                  </TableHead>
                )
              )}
            </TableRow>
          </TableHeader>
          <TableBody>
            {error ? (
              <TableRow>
                <TableCell colSpan={5} className="text-destructive">
                  {text(errorText(error).text)}
                </TableCell>
              </TableRow>
            ) : isPending ? (
              <TableRow>
                <TableCell colSpan={5}>
                  <AdminMessage id="Loading…" />
                </TableCell>
              </TableRow>
            ) : !rows.length ? (
              <TableRow>
                <TableCell colSpan={5} className="text-muted-foreground">
                  <AdminMessage id="No payment account yet: add one in Settings › PSPs." />
                </TableCell>
              </TableRow>
            ) : (
              rows.map((c) => <ConnectionRow key={c.psp.id} connection={c} />)
            )}
          </TableBody>
        </Table>
      </div>
    </div>
  )
}

function ConnectionRow({ connection: c }: { connection: Connection }) {
  const { text } = useAdminUI()
  const p = c.psp
  const f = p.freshness
  const s = state(c)
  const account = pspAccount(p)
  return (
    <TableRow data-connection={p.key}>
      <TableCell className="py-3">
        <span className="block font-medium">{p.key}</span>
        <span
          className="block text-xs text-muted-foreground"
          title={account.full}
        >
          {railName(p.rail)} · {account.text}
        </span>
      </TableCell>
      <TableCell className="max-w-80 py-3 whitespace-normal">
        <Badge
          variant="secondary"
          className={toneClass[s.tone]}
          data-testid="connection-state"
        >
          {text(s.label)}
        </Badge>
        {s.detail && (
          <span className="mt-1 block text-xs text-muted-foreground">
            {text(s.detail)}
          </span>
        )}
      </TableCell>
      <TableCell className="py-3 text-sm" data-testid="connection-webhooks">
        {c.webhooks.last_received_at ? (
          <span title={formatDate(c.webhooks.last_received_at)}>
            {text("Last received ")}
            {timeAgo(c.webhooks.last_received_at)}
          </span>
        ) : (
          <span className="text-muted-foreground">
            <AdminMessage id="None received yet" />
          </span>
        )}
        {c.webhooks.errors > 0 && (
          <span className="block text-xs text-held">
            {c.webhooks.errors}
            {text(" refused or out of step since ")}
            {new Date(c.webhooks.errors_since).toLocaleDateString()}
          </span>
        )}
      </TableCell>
      <TableCell className="py-3 text-sm" data-testid="connection-reads">
        {f.last_read_at ? (
          <span title={formatDate(f.last_read_at)}>
            {text("Last read ")}
            {timeAgo(f.last_read_at)}
          </span>
        ) : (
          <span className="text-muted-foreground">
            <AdminMessage id="Never read" />
          </span>
        )}
        <span className="block text-xs text-muted-foreground">
          {f.current
            ? text("Up to date")
            : f.known_through
              ? `${text("Complete through ")}${formatDate(f.known_through)}`
              : text("Nothing read yet")}
        </span>
        {c.reads.queued > 0 && (
          <span className="block text-xs">
            {c.reads.queued.toLocaleString()}
            {text(" subscriptions waiting for a read")}
          </span>
        )}
      </TableCell>
      <TableCell className="py-3 text-right whitespace-nowrap">
        <Link
          className="text-sm underline"
          to={`/data/provider-imports?${new URLSearchParams({ psp: p.id })}`}
        >
          <AdminMessage id="Provider imports" />
        </Link>
      </TableCell>
    </TableRow>
  )
}
