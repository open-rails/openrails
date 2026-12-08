import { AdminMessage } from "#orba/ui-context"
import { Badge } from "#orba/components/ui/badge"

// The customer's default card: it pays their usage invoices and every
// subscription without a card of its own.
export function DefaultCardBadge() {
  return (
    <Badge variant="secondary" className="mt-1 mr-1">
      <AdminMessage id={"Default"} />
    </Badge>
  )
}
