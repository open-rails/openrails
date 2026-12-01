import { useAdminUI } from "#orck/admin/ui-context"
import { customerLabel, type ContactLike } from "#orck/admin/lib/format"

// CustomerName names a customer by its contact (customerLabel), its email
// beside a username; a customer whose contact holds neither reads as such,
// never as its id.
export function CustomerName({
  contact,
  detail = false,
}: {
  contact?: ContactLike
  // detail shows the email under the username instead of on hover.
  detail?: boolean
}) {
  const { text } = useAdminUI()
  const label = customerLabel(contact)
  if (!label)
    return (
      <span className="text-muted-foreground" data-customer-name="">
        {text("No contact")}
      </span>
    )
  const email = contact?.username && contact.email ? contact.email : undefined
  if (detail && email)
    return (
      <span className="flex min-w-0 flex-col" data-customer-name={label}>
        <span className="truncate font-medium">{label}</span>
        <span className="truncate text-xs text-muted-foreground">{email}</span>
      </span>
    )
  return (
    <span className="truncate" title={email} data-customer-name={label}>
      {label}
    </span>
  )
}
