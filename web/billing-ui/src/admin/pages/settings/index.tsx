import { useAdminContext } from "#orba/context"
import { Navigate, useSearchParams } from "#orba/router"
import {
  Tabs,
  TabsContent,
  TabsList,
  TabsTrigger,
} from "#orba/components/ui/tabs"
import { settingsTab, useMerchantConfig } from "#orba/lib/capabilities"
import { MerchantSettingsTab } from "./merchant-settings"
import { RefusedRevisionNotice } from "./setting-fields"
import { PSPsTab } from "./psps-tab"
import { UsageBillingTab, useUsageBillingShown } from "./usage-billing"

// Base UI marks a tab's orientation with data-orientation, which tabs.tsx's
// data-horizontal indicator rules never match, so the indicator is placed here.
const LINE_TAB =
  "h-8 flex-none px-0 after:inset-x-0 after:bottom-0 after:h-0.5 after:bg-primary pointer-coarse:h-10"

export function SettingsPage() {
  const [params] = useSearchParams()
  if (params.get("tab") === "psps")
    return <Navigate to="/settings/psps" replace />
  return <SettingsPageView />
}

function SettingsPageView() {
  // The tab lives in the URL so a settings page can be linked to, and so the
  // back button steps through tabs the way it looks like it should.
  const [params, setParams] = useSearchParams()
  const config = useMerchantConfig()
  const hosted = useAdminContext().host.settingsTabs ?? []
  const usage = useUsageBillingShown()
  const values = [...(usage ? ["usage"] : []), ...hosted.map((h) => h.value)]
  const first = settingsTab(null, config, values)
  const tab = settingsTab(params.get("tab"), config, values)
  if (!config && !hosted.length)
    return (
      <p className="text-sm text-muted-foreground">
        Settings are the merchant's configuration; your role does not include
        it.
      </p>
    )

  const showTabs = usage || hosted.length > 0

  return (
    <div className="flex flex-col gap-4">
      <h1 className="text-2xl font-semibold tracking-tight">General</h1>
      {config && <RefusedRevisionNotice />}
      <Tabs
        value={tab}
        onValueChange={(next) => {
          const updated = new URLSearchParams(params)
          if (!next || next === first) updated.delete("tab")
          else updated.set("tab", next)
          setParams(updated)
        }}
        className="flex flex-col gap-4"
      >
        {showTabs && (
          <div className="overflow-x-auto">
            <TabsList
              variant="line"
              className="w-max min-w-full justify-start gap-6 rounded-none p-0"
            >
              {config && (
                <TabsTrigger value="merchant" className={LINE_TAB}>
                  Merchant
                </TabsTrigger>
              )}
              {usage && (
                <TabsTrigger value="usage" className={LINE_TAB}>
                  Usage billing
                </TabsTrigger>
              )}
              {hosted.map((h) => (
                <TabsTrigger key={h.value} value={h.value} className={LINE_TAB}>
                  {h.title}
                </TabsTrigger>
              ))}
            </TabsList>
          </div>
        )}
        {config && (
          <TabsContent value="merchant">
            <MerchantSettingsTab />
          </TabsContent>
        )}
        {usage && (
          <TabsContent value="usage">
            <UsageBillingTab />
          </TabsContent>
        )}
        {hosted.map((h) => (
          <TabsContent key={h.value} value={h.value}>
            {h.element}
          </TabsContent>
        ))}
      </Tabs>
    </div>
  )
}

export function PSPSettingsPage() {
  return useMerchantConfig() ? <PSPsTab /> : null
}
