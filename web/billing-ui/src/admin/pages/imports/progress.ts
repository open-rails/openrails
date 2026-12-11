import type { PSPImport } from "#orck/wire"

// ImportProgress is where an import's job is, read from the fields it keeps:
// the roster first, then history windows, then linking; Apply
// lands while its imported count grows.
export type ImportProgress =
  | { phase: "reading" }
  | { phase: "history"; through: string; percent?: number }
  | { phase: "linking" }
  | { phase: "landing" }
  | { phase: "pulled" }
  | { phase: "applied" }
  | { phase: "failed" }

export function importProgress(imp: PSPImport): ImportProgress {
  switch (imp.status) {
    case "applying":
      return { phase: "landing" }
    case "pulled":
    case "applied":
    case "failed":
      return { phase: imp.status }
  }
  if (!imp.pulled_at) return { phase: "reading" }
  const pulled = Date.parse(imp.pulled_at)
  const through = imp.history_through ? Date.parse(imp.history_through) : NaN
  if (!(through < pulled)) return { phase: "linking" }
  const since = imp.history_since ? Date.parse(imp.history_since) : NaN
  const percent =
    since < pulled
      ? Math.max(
          0,
          Math.min(
            100,
            Math.floor(((through - since) / (pulled - since)) * 100)
          )
        )
      : undefined
  return { phase: "history", through: imp.history_through!, percent }
}

// successor is the import that supersedes imp: the earliest later import
// of its PSP that pulled. Link and Apply refuse a superseded import.
export function successor(imp: PSPImport, imports: PSPImport[]) {
  return imports
    .filter(
      (i) =>
        i.psp === imp.psp &&
        i.created_at > imp.created_at &&
        (i.status === "pulled" || i.status === "applied")
    )
    .sort((a, b) => a.created_at.localeCompare(b.created_at))[0]
}

const BASE_RECORD_KINDS = ["customer", "subscription", "transaction"] as const

const RECORD_KIND_ORDER = [
  "customer",
  "subscription",
  "transaction",
  "payment_method",
  "grant",
  "purchase",
] as const

export function recordKindLabel(kind: string): string {
  switch (kind) {
    case "payment_method":
      return "payment method"
    default:
      return kind.replaceAll("_", " ")
  }
}

// importKinds returns every record kind reported in imp.counts (including book
// import kinds such as payment_method, grant, and purchase) together with the
// standard provider-import kinds.
export function importKinds(imp?: Pick<PSPImport, "counts">): string[] {
  const seen = new Set<string>(BASE_RECORD_KINDS)
  if (imp) {
    for (const c of imp.counts) {
      if (c.kind) seen.add(c.kind as string)
    }
  }
  const ordered: string[] = []
  for (const k of RECORD_KIND_ORDER) {
    if (seen.has(k)) {
      ordered.push(k)
      seen.delete(k)
    }
  }
  for (const k of Array.from(seen).sort()) {
    ordered.push(k)
  }
  return ordered
}

// recordCount is how many staged records are in state, of kind when set.
export function recordCount(
  imp: PSPImport,
  state: PSPImport["counts"][number]["status"],
  kind?: string
) {
  return imp.counts
    .filter((c) => c.status === state && (!kind || (c.kind as string) === kind))
    .reduce((sum, c) => sum + c.records, 0)
}

// defaultRecordsStatus picks the best initial filter when opening Review
// records: unmatched when unmatched rows exist, else "all" when records exist
// in other states so the table never opens blank on a completed import.
export function defaultRecordsStatus(
  imp?: PSPImport
): PSPImport["counts"][number]["status"] | "all" {
  if (!imp) return "unmatched"
  if (recordCount(imp, "unmatched") > 0) return "unmatched"
  const total = imp.counts.reduce((sum, c) => sum + c.records, 0)
  if (total > 0) return "all"
  return "unmatched"
}
