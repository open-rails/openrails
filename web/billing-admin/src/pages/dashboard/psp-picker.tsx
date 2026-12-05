import { AdminMessage, useAdminUI } from "#orba/ui-context"
// Top-toolbar PSP filter for the dashboard: every PSP or one narrowed PSP,
// kept in the URL (?psp=<id>) without mutating saved widget configs.
// Shown only when the merchant has more than one PSP.
import {
  Select,
  SelectContent,
  SelectItem,
  SelectSeparator,
  SelectTrigger,
  SelectValue,
} from "#orba/components/ui/select"

import { useDashboardPSP } from "./use-range"

// PSPChoice is a PSP offered by the dashboard's toolbar filter.
export interface PSPChoice {
  psp_id: string
  key: string
}

const ALL = "all"

export function PSPPicker({ psps }: { psps: PSPChoice[] }) {
  const { text: adminText } = useAdminUI()
  const [psp, setPSP] = useDashboardPSP()
  if (psps.length <= 1) return null
  const value = psp && psps.some((p) => p.psp_id === psp) ? psp : ALL
  return (
    <Select
      items={[
        { value: ALL, label: adminText("All PSPs") },
        ...psps.map((p) => ({ value: p.psp_id, label: p.key })),
      ]}
      value={value}
      onValueChange={(next) => setPSP(next && next !== ALL ? next : undefined)}
    >
      <SelectTrigger
        size="sm"
        className="w-[150px]"
        aria-label={adminText("PSP")}
        data-psp-picker
      >
        <SelectValue />
      </SelectTrigger>
      <SelectContent>
        <SelectItem value={ALL}>
          <AdminMessage id={"All PSPs"} />
        </SelectItem>
        <SelectSeparator />
        {psps.map((p) => (
          <SelectItem
            key={p.psp_id}
            value={p.psp_id}
            data-psp-option={p.psp_id}
          >
            {p.key}
          </SelectItem>
        ))}
      </SelectContent>
    </Select>
  )
}
