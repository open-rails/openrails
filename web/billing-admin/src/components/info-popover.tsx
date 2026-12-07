import * as React from "react"
import { HugeiconsIcon } from "@hugeicons/react"
import { InformationCircleIcon } from "@hugeicons/core-free-icons"

import {
  Popover,
  PopoverContent,
  PopoverTrigger,
} from "#orba/components/ui/popover"
import { useAdminUI } from "#orba/ui-context"

/**
 * Click-to-toggle plain-English help popover attached to a field label.
 * Explicitly renders a non-submitting button (`type="button"`) so it never
 * submits a parent form and remains accessible via keyboard and touch.
 */
export function InfoPopover({
  label,
  children,
}: {
  label: string
  children: React.ReactNode
}) {
  const { text } = useAdminUI()

  return (
    <Popover>
      <PopoverTrigger
        type="button"
        className="-m-1 inline-flex size-6 shrink-0 items-center justify-center rounded-full text-muted-foreground transition-colors hover:text-foreground focus-visible:ring-2 focus-visible:ring-ring focus-visible:outline-none"
      >
        <HugeiconsIcon
          icon={InformationCircleIcon}
          className="size-3.5"
          aria-hidden="true"
        />
        <span className="sr-only">{`${text("About")} ${label}`}</span>
      </PopoverTrigger>
      <PopoverContent className="w-80 space-y-1.5 leading-relaxed">
        {children}
      </PopoverContent>
    </Popover>
  )
}
