import { customerLabel, type ContactLike } from "#orba/lib/format"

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
  const label = customerLabel(contact)
  if (!label)
    return (
      <span className="text-muted-foreground" data-customer-name="">
        No contact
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
    <span
      className="inline-block max-w-full truncate align-bottom"
      title={email ?? label}
      data-customer-name={label}
    >
      {label}
    </span>
  )
}
