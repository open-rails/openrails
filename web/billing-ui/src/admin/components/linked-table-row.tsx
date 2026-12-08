// A table row that behaves like the link inside it: the whole row is a target,
// and the primary cell's link stays for keyboard and assistive navigation.
import * as React from "react"
import { useNavigate } from "#orba/router"

import { TableRow } from "#orba/components/ui/table"
import { isInteractiveTarget } from "#orba/lib/dom"
import { cn } from "#orba/lib/utils"

export function LinkedTableRow({
  to,
  className,
  children,
  ...props
}: React.ComponentProps<typeof TableRow> & { to: string }) {
  const navigate = useNavigate()
  const follow = (target: EventTarget | null) => {
    if (isInteractiveTarget(target)) return
    navigate(to)
  }
  return (
    <TableRow
      role="link"
      tabIndex={0}
      onClick={(event) => follow(event.target)}
      onKeyDown={(event) => {
        if (event.key !== "Enter") return
        follow(event.target)
      }}
      className={cn(
        "cursor-pointer focus-visible:bg-muted/50 focus-visible:outline-2 focus-visible:-outline-offset-2 focus-visible:outline-ring",
        className
      )}
      {...props}
    >
      {children}
    </TableRow>
  )
}
