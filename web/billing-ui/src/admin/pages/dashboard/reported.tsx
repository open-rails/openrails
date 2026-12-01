// A figure resting on attempts a host reported (legacy records) that no
// provider read has confirmed says so, until a provider read replaces them.
import { useAdminUI } from "#orck/admin/ui-context"
import type { MetricsResult } from "#orck/admin/lib/api/metrics"
import { cn } from "#orck/admin/lib/utils"

// reportedOf is the most renewals any of a result's columns rests on
// reported attempts, of all it reads; none when no column does.
export function reportedOf(
  result?: MetricsResult
): { renewals: number; all: number } | undefined {
  let out: { renewals: number; all: number } | undefined
  for (const column of result?.columns ?? []) {
    const mark = column.reported
    if (mark && mark.renewals > 0 && (!out || mark.renewals > out.renewals))
      out = mark
  }
  return out
}

export function ReportedMark({
  result,
  className,
}: {
  result?: MetricsResult
  className?: string
}) {
  const { text } = useAdminUI()
  const mark = reportedOf(result)
  if (!mark) return null
  return (
    <span
      data-reported={`${mark.renewals}/${mark.all}`}
      className={cn(
        "shrink-0 rounded border border-dashed px-1 text-[0.625rem] leading-4 whitespace-nowrap text-muted-foreground",
        className
      )}
      title={`${mark.renewals} ${text("of")} ${mark.all} ${text("from legacy records, not yet confirmed by their provider")}`}
    >
      {text("Legacy records")}
    </span>
  )
}
