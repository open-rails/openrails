import * as React from "react"
import { useQuery } from "@tanstack/react-query"

import { CursorPager } from "#orba/components/cursor-pager"
import {
  ConvertCreditToRefundDialog,
  DUPLICATE_RESOLUTION_STATUS_LABELS,
  DuplicateResolutionRowCard,
} from "#orba/components/duplicate-resolutions-card"
import { Button } from "#orba/components/ui/button"
import {
  Card,
  CardContent,
  CardDescription,
  CardHeader,
  CardTitle,
} from "#orba/components/ui/card"
import { Input } from "#orba/components/ui/input"
import { Label } from "#orba/components/ui/label"
import { Tabs, TabsList, TabsTrigger } from "#orba/components/ui/tabs"
import { useAdminServices } from "#orba/context"
import { useAdminArea, useAdminUpdates } from "#orba/lib/capabilities"
import { useUrlCursor } from "#orba/lib/cursor-pages"
import { errorText } from "#orba/lib/error-text"
import { useSearchParams } from "#orba/router"
import { useAdminUI } from "#orba/ui-context"
import type { DuplicateResolution } from "#orck/wire"

type StatusFilter = "" | DuplicateResolution["status"]

const STATUS_TABS: { value: StatusFilter; label: string }[] = [
  { value: "", label: "All" },
  { value: "credited", label: DUPLICATE_RESOLUTION_STATUS_LABELS.credited },
  {
    value: "partially_refunded",
    label: DUPLICATE_RESOLUTION_STATUS_LABELS.partially_refunded,
  },
  { value: "refunded", label: DUPLICATE_RESOLUTION_STATUS_LABELS.refunded },
]

function parseStatus(value: string | null): StatusFilter {
  if (
    value === "credited" ||
    value === "partially_refunded" ||
    value === "refunded"
  ) {
    return value
  }
  return ""
}

export function DuplicateResolutionsPage() {
  return useAdminArea() ? <DuplicateResolutions /> : null
}

function DuplicateResolutions() {
  const { id: adminId } = useAdminUI()
  const { adminQueries } = useAdminServices()
  const canUpdate = useAdminUpdates()
  const [params, setParams] = useSearchParams()
  const status = parseStatus(params.get("status"))
  const lookupId = (params.get("id") ?? "").trim()
  const [draft, setDraft] = React.useState<{ base: string; value: string }>({
    base: lookupId,
    value: lookupId,
  })
  const draftId = draft.base === lookupId ? draft.value : lookupId
  const [selected, setSelected] = React.useState<DuplicateResolution | null>(
    null
  )
  const pages = useUrlCursor(50)

  const setStatus = (next: StatusFilter) => {
    const p = new URLSearchParams(params)
    if (next) p.set("status", next)
    else p.delete("status")
    p.delete("cursor")
    setParams(p)
  }

  const submitLookup = (event: React.FormEvent) => {
    event.preventDefault()
    const next = draftId.trim()
    setDraft({ base: next, value: next })
    const p = new URLSearchParams(params)
    if (next) p.set("id", next)
    else p.delete("id")
    setParams(p)
  }

  const clearLookup = () => {
    setDraft({ base: "", value: "" })
    const p = new URLSearchParams(params)
    p.delete("id")
    setParams(p)
  }

  const lookup = useQuery({
    ...adminQueries.duplicateResolution(lookupId),
    enabled: Boolean(lookupId),
    retry: false,
  })

  const list = useQuery(
    adminQueries.duplicateResolutions({
      status: status || undefined,
      limit: pages.size,
      cursor: pages.cursor || undefined,
    })
  )

  const items = list.data?.data ?? []

  return (
    <div className="grid gap-6" data-testid="duplicate-resolutions-page">
      <header className="grid gap-1">
        <h1 className="text-xl font-semibold tracking-tight">
          Duplicate billing resolutions
        </h1>
        <p className="text-sm text-muted-foreground">
          Same-currency prepaid credits issued for duplicate billing overlap.
          Look up a resolution ID from a customer reply or browse the queue to
          convert unspent credit into card refunds for eligible 180-day charges.
        </p>
      </header>

      <Card data-testid="duplicate-resolution-lookup-card">
        <CardHeader className="pb-2">
          <CardTitle className="text-sm">Look up by resolution ID</CardTitle>
          <CardDescription>
            Paste the <span className="font-mono">dupr_…</span> identifier from
            a customer email reply to inspect live spendable credit and convert
            eligible 180-day charges to card refunds.
          </CardDescription>
        </CardHeader>
        <CardContent className="grid gap-3">
          <form
            className="flex flex-wrap items-end gap-2"
            onSubmit={submitLookup}
            data-testid="duplicate-resolution-lookup-form"
          >
            <div className="grid min-w-[260px] flex-1 gap-1.5">
              <Label htmlFor={adminId("dupr-lookup-id")}>Resolution ID</Label>
              <Input
                id={adminId("dupr-lookup-id")}
                value={draftId}
                onChange={(event) =>
                  setDraft({ base: lookupId, value: event.target.value })
                }
                placeholder="dupr_…"
                autoComplete="off"
                spellCheck={false}
                className="font-mono"
                data-testid="duplicate-resolution-lookup-input"
              />
            </div>
            <Button type="submit" disabled={!draftId.trim()}>
              Look up
            </Button>
            {lookupId && (
              <Button type="button" variant="outline" onClick={clearLookup}>
                Clear
              </Button>
            )}
          </form>

          {lookupId && (
            <div data-testid="duplicate-resolution-lookup-result">
              {lookup.isPending ? (
                <p className="text-sm text-muted-foreground">
                  Looking up <span className="font-mono">{lookupId}</span>…
                </p>
              ) : lookup.isError ? (
                <p className="text-sm text-destructive" role="alert">
                  {errorText(lookup.error).text}
                </p>
              ) : lookup.data ? (
                <DuplicateResolutionRowCard
                  resolution={lookup.data}
                  canUpdate={canUpdate}
                  onConvert={setSelected}
                />
              ) : null}
            </div>
          )}
        </CardContent>
      </Card>

      <Card data-testid="duplicate-resolutions-queue-card">
        <CardHeader className="flex flex-wrap items-center justify-between gap-3 pb-3">
          <div>
            <CardTitle className="text-sm">Resolution queue</CardTitle>
            <CardDescription>
              All recorded duplicate billing credit resolutions for this
              merchant.
            </CardDescription>
          </div>
          <Tabs
            value={status}
            onValueChange={(next) => setStatus(parseStatus(next))}
          >
            <TabsList>
              {STATUS_TABS.map((tab) => (
                <TabsTrigger key={tab.value || "all"} value={tab.value}>
                  {tab.label}
                </TabsTrigger>
              ))}
            </TabsList>
          </Tabs>
        </CardHeader>
        <CardContent className="grid gap-3">
          {list.isPending ? (
            <p className="text-sm text-muted-foreground">Loading…</p>
          ) : list.isError ? (
            <p className="text-sm text-destructive" role="alert">
              {errorText(list.error).text}
            </p>
          ) : items.length === 0 ? (
            <p className="text-sm text-muted-foreground">
              No duplicate billing resolutions found.
            </p>
          ) : (
            items.map((res) => (
              <DuplicateResolutionRowCard
                key={res.id}
                resolution={res}
                canUpdate={canUpdate}
                onConvert={setSelected}
              />
            ))
          )}
          <CursorPager
            pages={pages}
            rows={items.length}
            nextCursor={list.data?.next_cursor}
            busy={list.isFetching}
          />
        </CardContent>
      </Card>

      {selected && (
        <ConvertCreditToRefundDialog
          resolution={selected}
          onClose={() => setSelected(null)}
        />
      )}
    </div>
  )
}
