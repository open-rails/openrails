import { StatusBadge } from "#orck/admin/components/status-badge"
import { Badge } from "#orck/admin/components/ui/badge"
import { formatDate } from "#orck/admin/lib/format"
import { AdminMessage } from "#orck/admin/ui-context"
import type { Incident } from "#orck/client/generated/wire"

// IncidentBadges is where an incident stands: its state, whether a person
// is needed or OpenRails is repairing it, its episode, and who took it.
export function IncidentBadges({ incident: f }: { incident: Incident }) {
  return (
    <div className="flex flex-wrap gap-1">
      <StatusBadge status={f.state} />
      {f.state === "open" && (
        <Badge variant="secondary" data-needs-person={f.needs_person}>
          <AdminMessage id={f.needs_person ? "Needs a person" : "Repairing"} />
        </Badge>
      )}
      {f.deployment && (
        <Badge variant="secondary">
          <AdminMessage id={"Deployment"} />
        </Badge>
      )}
      {f.episode > 1 && (
        <Badge variant="secondary">
          <AdminMessage id={"Episode "} />
          {f.episode}
        </Badge>
      )}
      {f.acknowledged_at && (
        <Badge variant="secondary">
          <AdminMessage id={"Acknowledged"} />
        </Badge>
      )}
      {f.snoozed_until && (
        <Badge variant="secondary">
          <AdminMessage id={"Snoozed until "} />
          {formatDate(f.snoozed_until)}
        </Badge>
      )}
    </div>
  )
}
