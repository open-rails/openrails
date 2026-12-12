/* eslint-disable react-refresh/only-export-components */
import { useEffect, useRef, type ReactNode } from "react"
import type { AdminMessageBundle } from "@openrails/auth-ui/admin"

export const MERCHANT_MEMBERS_MESSAGES: AdminMessageBundle = {
  admin: {
    errors: {
      last_owner: "This merchant keeps at least one owner.",
    },
    members: {
      description: "People who hold a role in this merchant.",
      lastOwner: "This merchant keeps at least one owner.",
      removeDescription: "They lose their role in this merchant at once.",
    },
  },
}

export const DEPLOYMENT_MEMBERS_MESSAGES: AdminMessageBundle = {
  admin: {
    errors: {
      last_owner: "This deployment keeps at least one owner.",
    },
    members: {
      description: "People who hold an operator role in this deployment.",
      lastOwner: "This deployment keeps at least one owner.",
      removeDescription: "They lose their role in this deployment at once.",
    },
  },
}

// humanizeRoleLabel turns hyphenated role slugs rendered by auth-ui
// (e.g. "Billing-manager") into clean spaced labels ("Billing manager").
export function humanizeRoleLabel(label: string): string {
  const trimmed = label.trim()
  if (!trimmed || !trimmed.includes("-")) return label
  const normalized = trimmed.replaceAll("-", " ")
  return normalized.charAt(0).toUpperCase() + normalized.slice(1)
}

function normalizeRoleLabelsInDom(root: HTMLElement) {
  for (const option of root.querySelectorAll("option")) {
    if (!option.value.includes(":")) continue
    const text = option.textContent ?? ""
    const next = humanizeRoleLabel(text)
    if (next !== text) option.textContent = next
  }
  for (const badge of root.querySelectorAll("td [data-slot='badge']")) {
    const text = badge.textContent ?? ""
    if (/^[A-Z][a-z0-9]+(?:-[a-z0-9]+)+$/.test(text.trim())) {
      const next = humanizeRoleLabel(text)
      if (next !== text) badge.textContent = next
    }
  }
}

export function TeamRoleLabelNormalizer({ children }: { children: ReactNode }) {
  const ref = useRef<HTMLDivElement>(null)
  useEffect(() => {
    const el = ref.current
    if (!el) return
    normalizeRoleLabelsInDom(el)
    const observer = new MutationObserver(() => normalizeRoleLabelsInDom(el))
    observer.observe(el, {
      childList: true,
      subtree: true,
      characterData: true,
    })
    return () => observer.disconnect()
  }, [])
  return <div ref={ref}>{children}</div>
}
