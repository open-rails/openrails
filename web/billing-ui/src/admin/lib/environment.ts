import type { QueryClient } from "@tanstack/react-query"
import type { BillingAdminMerchant, MerchantEnvironment } from "../types"

export interface MerchantPairGroup {
  key: string
  label: string
  slug: string
  live?: BillingAdminMerchant
  test?: BillingAdminMerchant
  items: BillingAdminMerchant[]
}

export interface MerchantSwitcherEntry {
  key: string
  label: string
  slug: string
  role?: string
  target: BillingAdminMerchant
  active: boolean
  testOnly: boolean
  paired: boolean
}

export function merchantEnvironment(
  merchant?: Pick<BillingAdminMerchant, "environment">
): MerchantEnvironment {
  return merchant?.environment === "test" ? "test" : "live"
}

export function isTestMerchant(
  merchant?: Pick<BillingAdminMerchant, "environment">
): boolean {
  return merchantEnvironment(merchant) === "test"
}

/**
 * Returns the accessible live/test twin of `merchant` when `paired_merchant_id`
 * resolves to an opposite-environment merchant in `merchants`.
 */
export function findPairedMerchant(
  merchant: BillingAdminMerchant | undefined,
  merchants: readonly BillingAdminMerchant[] | undefined
): BillingAdminMerchant | undefined {
  if (!merchant?.paired_merchant_id || !merchants?.length) return undefined
  const paired = merchants.find(
    (candidate) => candidate.id === merchant.paired_merchant_id
  )
  if (!paired || paired.id === merchant.id) return undefined
  if (merchantEnvironment(paired) === merchantEnvironment(merchant))
    return undefined
  return paired
}

/**
 * Groups paired live/test books together (live first, test second) while
 * keeping unpaired merchants in their original order.
 */
export function groupMerchantsByPair(
  merchants: readonly BillingAdminMerchant[]
): MerchantPairGroup[] {
  const seen = new Set<string>()
  const groups: MerchantPairGroup[] = []
  for (const item of merchants) {
    if (seen.has(item.id)) continue
    seen.add(item.id)
    const paired = findPairedMerchant(item, merchants)
    if (paired && !seen.has(paired.id)) {
      seen.add(paired.id)
      const live = merchantEnvironment(item) === "live" ? item : paired
      const test = merchantEnvironment(item) === "test" ? item : paired
      groups.push({
        key: live.id,
        label: live.display_name || test.display_name || live.slug,
        slug: live.slug,
        live,
        test,
        items: [live, test],
      })
      continue
    }
    const env = merchantEnvironment(item)
    groups.push({
      key: item.id,
      label: item.display_name || item.slug,
      slug: item.slug,
      live: env === "live" ? item : undefined,
      test: env === "test" ? item : undefined,
      items: [item],
    })
  }
  return groups
}

/**
 * Collapses paired live/test books into a single entry for the top-left
 * merchant switcher. Switching between live and test happens via the header
 * Live/Test toggle rather than duplicating merchants in the dropdown.
 */
export function switcherMerchantEntries(
  merchants: readonly BillingAdminMerchant[],
  activeMerchant?: BillingAdminMerchant,
  deploymentActive = false
): MerchantSwitcherEntry[] {
  return groupMerchantsByPair(merchants).map((group) => {
    const activeBook = !deploymentActive
      ? group.items.find((item) => item.id === activeMerchant?.id)
      : undefined
    const primary = group.live ?? group.test!
    return {
      key: group.key,
      label: group.label,
      slug: group.slug,
      role: activeBook?.role ?? primary.role,
      target: activeBook ?? primary,
      active: Boolean(activeBook),
      testOnly: !group.live && Boolean(group.test),
      paired: Boolean(group.live && group.test),
    }
  })
}

/**
 * Resolves the active merchant: explicit saved ID first, otherwise preferring
 * a live book over a test book before falling back to the first entry.
 */
export function selectDefaultMerchant(
  merchants: readonly BillingAdminMerchant[] | undefined,
  selectedId?: string
): BillingAdminMerchant | undefined {
  if (!merchants?.length) return undefined
  if (selectedId) {
    const matched = merchants.find((item) => item.id === selectedId)
    if (matched) return matched
  }
  return (
    merchants.find((item) => merchantEnvironment(item) === "live") ??
    merchants[0]
  )
}

/**
 * Cancels and removes all cached queries under `prevRoot` when switching to a
 * different merchant query root (such as live <-> test).
 */
export function evictMerchantQueries(
  queryClient: Pick<QueryClient, "cancelQueries" | "removeQueries">,
  prevRoot: readonly string[] | null | undefined,
  nextRoot: readonly string[]
): boolean {
  if (!prevRoot || prevRoot.length === 0) return false
  const same =
    prevRoot.length === nextRoot.length &&
    prevRoot.every((part, index) => part === nextRoot[index])
  if (same) return false
  void queryClient.cancelQueries({ queryKey: prevRoot })
  queryClient.removeQueries({ queryKey: prevRoot })
  return true
}
