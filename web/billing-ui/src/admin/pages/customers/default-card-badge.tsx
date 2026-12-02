import { AdminMessage } from "#orck/admin/ui-context"
import { Badge } from "#orck/admin/components/ui/badge"

// The customer's default card: it pays their usage invoices and every
// subscription without a card of its own.
export function DefaultCardBadge() {
  return (
    <Badge variant="secondary" className="mt-1 mr-1">
      <AdminMessage id={"Default"} />
    </Badge>
  )
}
