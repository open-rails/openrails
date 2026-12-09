import {
  useCallback,
  useState,
  type Dispatch,
  type SetStateAction,
} from "react"
import type {
  DeploymentConfigurationState,
  DeploymentDrafts,
  DeploymentMutationSection,
  UpdateDeploymentConfigurationParams,
} from "../../lib/deployment-config"

export type SettingsTab = "configuration" | "history" | "export"

export type DraftsSetter = Dispatch<SetStateAction<DeploymentDrafts>>

export type PatchRunner = (
  section: DeploymentMutationSection,
  params: UpdateDeploymentConfigurationParams,
  successMessage: string
) => Promise<boolean>

export interface SharedSectionProps {
  state: DeploymentConfigurationState
  canEdit: boolean
  busySection: DeploymentMutationSection | null
}

export function formatTimestamp(iso?: string): string {
  if (!iso) return "—"
  const parsed = new Date(iso)
  if (Number.isNaN(parsed.getTime())) return iso
  return parsed.toLocaleString()
}

export function downloadYamlFile(content: string, clean: boolean) {
  const blob = new Blob([content], { type: "text/yaml;charset=utf-8" })
  const url = URL.createObjectURL(blob)
  const link = document.createElement("a")
  link.href = url
  link.download = clean
    ? "deployment-config-clean.yaml"
    : "deployment-config.yaml"
  document.body.appendChild(link)
  link.click()
  link.remove()
  window.setTimeout(() => URL.revokeObjectURL(url), 1000)
}

export function useCopyFeedback() {
  const [copiedKey, setCopiedKey] = useState<string | null>(null)

  const copyText = useCallback(async (key: string, text: string) => {
    if (!text) return
    try {
      await navigator.clipboard.writeText(text)
      setCopiedKey(key)
      window.setTimeout(() => {
        setCopiedKey((current) => (current === key ? null : current))
      }, 2000)
    } catch {
      // Clipboard may be unavailable in restricted contexts.
    }
  }, [])

  return { copiedKey, copyText }
}
