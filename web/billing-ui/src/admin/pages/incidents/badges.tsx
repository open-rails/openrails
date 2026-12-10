import { StatusBadge } from "#orba/components/status-badge"
import { Badge } from "#orba/components/ui/badge"
import { formatDate } from "#orba/lib/format"
import type { Incident } from "#orck/wire"

import { driftBadgeLabel } from "./model"

// IncidentBadges is where an incident stands: its state, drift classification,
// whether a person is needed or OpenRails is repairing it, its episode, and
// who took it.
export function IncidentBadges({
  incident: f,
  detail = false,
}: {
  incident: Incident
  detail?: boolean
}) {
  const driftLabel = driftBadgeLabel(f.type)
  return (
    <div className="flex flex-wrap gap-1">
      <StatusBadge status={f.status} />
      {driftLabel && (
        <Badge
          variant="outline"
          data-testid="incident-drift-badge"
          data-drift-type={f.type}
        >
          {driftLabel}
        </Badge>
      )}
      {f.status === "open" && (
        <Badge variant="secondary" data-needs-person={f.needs_person}>
          {f.needs_person ? "Needs a person" : "Repairing"}
        </Badge>
      )}
      {f.deployment && <Badge variant="secondary">Deployment</Badge>}
      {f.episode > 1 && <Badge variant="secondary">Episode {f.episode}</Badge>}
      {f.acknowledged_at && (
        <Badge
          variant="secondary"
          className={detail ? "bg-settled-surface text-settled" : undefined}
          data-testid="incident-acknowledged-badge"
          title={
            f.acknowledged_by
              ? `${f.acknowledged_by} · ${formatDate(f.acknowledged_at)}`
              : formatDate(f.acknowledged_at)
          }
        >
          {detail ? "Acknowledged (in progress)" : "Acknowledged"}
        </Badge>
      )}
      {f.snoozed_until && (
        <Badge variant="secondary">
          Snoozed until {formatDate(f.snoozed_until)}
        </Badge>
      )}
    </div>
  )
}
