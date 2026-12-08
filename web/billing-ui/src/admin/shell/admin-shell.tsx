import {
  forwardRef,
  startTransition,
  useContext,
  useState,
  type ComponentProps,
  type CSSProperties,
  type MouseEvent,
  type ReactNode,
} from "react"
import { HugeiconsIcon, type IconSvgElement } from "@hugeicons/react"
import {
  Add01Icon,
  Settings01Icon,
  Tick02Icon,
  UnfoldMoreIcon,
} from "@hugeicons/core-free-icons"

import {
  appearanceStyle,
  type BillingAppearance,
} from "#orck/react"
import { AdminContext } from "../context"
import {
  findPairedMerchant,
  groupMerchantsByPair,
  isTestMerchant,
  merchantEnvironment,
} from "../lib/environment"
import { cn } from "../lib/utils"
import { preloadAdminPage, toAdminRelativePath } from "../routes"
import { AdminMessage, PortalContext, useAdminUI } from "../ui-context"
import { useAdminTheme } from "../theme"
import type { BillingAdminMerchant, BillingAdminNavigation } from "../types"
import {
  Breadcrumb,
  BreadcrumbItem,
  BreadcrumbLink,
  BreadcrumbList,
  BreadcrumbPage,
  BreadcrumbSeparator,
} from "../components/ui/breadcrumb"
import {
  DropdownMenu,
  DropdownMenuContent,
  DropdownMenuGroup,
  DropdownMenuItem,
  DropdownMenuLabel,
  DropdownMenuSeparator,
  DropdownMenuTrigger,
} from "../components/ui/dropdown-menu"
import { Separator } from "../components/ui/separator"
import {
  Sidebar,
  SidebarContent,
  SidebarGroup,
  SidebarGroupContent,
  SidebarGroupLabel,
  SidebarHeader,
  SidebarInset,
  SidebarMenu,
  SidebarMenuButton,
  SidebarMenuItem,
  SidebarMenuSub,
  SidebarMenuSubButton,
  SidebarMenuSubItem,
  SidebarProvider,
  SidebarRail,
  SidebarTrigger,
} from "../components/ui/sidebar"
import { Skeleton } from "../components/ui/skeleton"
import { TooltipProvider } from "../components/ui/tooltip"

/** One page in the shell's sidebar; href is the host's full path. */
export interface AdminNavItem {
  title: string
  href: string
  icon?: IconSvgElement
  items?: { title: string; href: string }[]
}

export interface AdminNavSection {
  label: string
  items: AdminNavItem[]
}

/** The signed-in person, shown in the profile menu. */
export interface AdminShellAccount {
  name: string
  detail?: string
  /** Their account settings page. */
  settingsHref?: string
  onSignOut(): void
}

/** Optional deployment-wide scope option offered in the top-left switcher. */
export interface AdminShellDeploymentScope {
  /** Whether the Deployment scope is currently active instead of a merchant. */
  active: boolean
  /** Subtitle shown under Deployment in the switcher. */
  detail?: string
  /** Invoked when the operator chooses Deployment in the switcher. */
  onSelect(): void
}

export interface AdminShellProps {
  /** The host's router: links and the active page follow it. */
  navigation: BillingAdminNavigation
  /** Optional server-wide Deployment scope (offered to root operators only). */
  deployment?: AdminShellDeploymentScope
  merchants?: BillingAdminMerchant[]
  merchant?: BillingAdminMerchant
  onMerchantChange?(merchant: BillingAdminMerchant): void
  /** The host's New merchant page; the switcher offers it. */
  newMerchantHref?: string
  sections: AdminNavSection[]
  /** The top bar's controls beside the profile menu, such as the bell. */
  actions?: ReactNode
  account?: AdminShellAccount
  /** The profile menu offers the other theme. */
  onThemeChange?(theme: "light" | "dark"): void
  /** What the shell shows is not known yet: its navigation is placeholders. */
  loading?: boolean
  appearance?: BillingAppearance
  className?: string
  style?: CSSProperties
  language?: string
  children: ReactNode
}

/**
 * The admin's one shell: the merchant switcher top-left, the host's
 * navigation beneath it, a top bar with the breadcrumb, actions and the
 * profile menu, and the page. Pages render their content only.
 */
export function AdminShell(props: AdminShellProps) {
  const theme = useAdminTheme(props.appearance?.theme)
  const [portal, setPortal] = useState<HTMLDivElement | null>(null)
  const { navigation, sections } = props
  const active = activeHref(sections, navigation.pathname)
  const deploymentActive = !!props.deployment?.active
  const activeEnvironment =
    !deploymentActive && props.merchant
      ? merchantEnvironment(props.merchant)
      : undefined
  const testMode = activeEnvironment === "test"
  const pairedMerchant = !deploymentActive
    ? findPairedMerchant(props.merchant, props.merchants)
    : undefined
  return (
    <div
      lang={props.language ?? "en"}
      className={["orba", props.className].filter(Boolean).join(" ")}
      data-orba-theme={theme}
      data-admin-shell=""
      data-environment={activeEnvironment}
      aria-busy={props.loading || undefined}
      style={{ ...appearanceStyle(props.appearance, "orba"), ...props.style }}
    >
      <PortalContext.Provider value={portal}>
        <TooltipProvider>
          {/* Below 64rem the sidebar opens folded to icons. */}
          <SidebarProvider
            defaultOpen={
              typeof window === "undefined"
                ? true
                : (window.matchMedia?.("(min-width: 64rem)").matches ?? true)
            }
          >
            <Sidebar variant="inset" collapsible="icon">
              <SidebarHeader>
                {props.loading &&
                !props.merchant &&
                !props.deployment?.active ? (
                  <div className="flex h-12 items-center gap-2 p-2">
                    <Skeleton className="size-8 shrink-0 rounded-lg" />
                    <Skeleton className="h-4 flex-1" />
                  </div>
                ) : (
                  <MerchantSwitcher {...props} />
                )}
              </SidebarHeader>
              <SidebarContent>
                {props.loading && sections.length === 0 ? (
                  <NavSkeleton />
                ) : (
                  sections.map((section) => (
                    <SidebarGroup key={section.label}>
                      <SidebarGroupLabel>
                        <AdminMessage id={section.label} />
                      </SidebarGroupLabel>
                      <SidebarGroupContent>
                        <SidebarMenu>
                          {section.items.map((item) => (
                            <NavEntry
                              key={item.href}
                              item={item}
                              active={active}
                              navigation={navigation}
                            />
                          ))}
                        </SidebarMenu>
                      </SidebarGroupContent>
                    </SidebarGroup>
                  ))
                )}
              </SidebarContent>
              <SidebarRail />
            </Sidebar>
            <SidebarInset className="min-w-0">
              {testMode && (
                <TestModeBanner
                  pairedLive={pairedMerchant}
                  onSwitch={props.onMerchantChange}
                />
              )}
              <header className="flex h-14 shrink-0 items-center gap-2 border-b px-4">
                <SidebarTrigger className="-ml-1" />
                <Separator orientation="vertical" className="mr-2 h-4" />
                <Trail
                  sections={sections}
                  active={active}
                  navigation={navigation}
                />
                <div className="ml-auto flex items-center gap-2">
                  {!deploymentActive && props.merchant && (
                    <EnvironmentControl
                      merchant={props.merchant}
                      pairedMerchant={pairedMerchant}
                      onMerchantChange={props.onMerchantChange}
                    />
                  )}
                  {props.actions}
                  {props.account && (
                    <ProfileMenu
                      account={props.account}
                      theme={theme === "dark" ? "dark" : "light"}
                      onThemeChange={props.onThemeChange}
                      navigation={navigation}
                    />
                  )}
                </div>
              </header>
              {/* SidebarInset is the page's one main landmark. */}
              <div className="flex min-w-0 flex-1 flex-col p-4 md:p-8">
                <div className="@container/page mx-auto w-full max-w-7xl min-w-0">
                  {props.children}
                </div>
              </div>
            </SidebarInset>
          </SidebarProvider>
        </TooltipProvider>
      </PortalContext.Provider>
      <div ref={setPortal} />
    </div>
  )
}

const within = (pathname: string, href: string) =>
  pathname === href || pathname.startsWith(href.replace(/\/$/, "") + "/")

// activeHref is the page the location is on: the longest href holding it.
function activeHref(sections: AdminNavSection[], pathname: string) {
  let best: string | undefined
  for (const section of sections)
    for (const item of section.items)
      for (const href of [item.href, ...(item.items ?? []).map((i) => i.href)])
        if (within(pathname, href) && href.length > (best?.length ?? -1))
          best = href
  return best
}

const ShellLink = forwardRef<
  HTMLAnchorElement,
  Omit<ComponentProps<"a">, "href"> & {
    href: string
    navigation: BillingAdminNavigation
  }
>(function ShellLink(
  { href, navigation, onClick, onMouseEnter, onFocus, children, ...props },
  ref
) {
  const admin = useContext(AdminContext)
  const preload = () => {
    if (!admin) return
    const target = toAdminRelativePath(href, admin.basePath)
    if (target) preloadAdminPage(target)
  }
  const open = (event: MouseEvent<HTMLAnchorElement>) => {
    onClick?.(event)
    if (
      event.defaultPrevented ||
      event.metaKey ||
      event.ctrlKey ||
      event.shiftKey ||
      event.altKey ||
      event.button !== 0
    )
      return
    event.preventDefault()
    startTransition(() => {
      navigation.navigate(href)
    })
  }
  return (
    <a
      ref={ref}
      href={href}
      {...props}
      onClick={open}
      onMouseEnter={(event) => {
        onMouseEnter?.(event)
        preload()
      }}
      onFocus={(event) => {
        onFocus?.(event)
        preload()
      }}
    >
      {children}
    </a>
  )
})

function NavEntry({
  item,
  active,
  navigation,
}: {
  item: AdminNavItem
  active?: string
  navigation: BillingAdminNavigation
}) {
  const { text } = useAdminUI()
  const open =
    item.href === active || item.items?.some((sub) => sub.href === active)
  return (
    <SidebarMenuItem>
      <SidebarMenuButton
        isActive={open}
        tooltip={text(item.title)}
        render={
          <ShellLink href={item.href} navigation={navigation}>
            {item.icon && <HugeiconsIcon icon={item.icon} />}
            <span>
              <AdminMessage id={item.title} />
            </span>
          </ShellLink>
        }
      />
      {item.items && item.items.length > 1 && open && (
        <SidebarMenuSub>
          {item.items.map((sub) => (
            <SidebarMenuSubItem key={sub.href}>
              <SidebarMenuSubButton
                isActive={sub.href === active}
                render={
                  <ShellLink href={sub.href} navigation={navigation}>
                    <span>
                      <AdminMessage id={sub.title} />
                    </span>
                  </ShellLink>
                }
              />
            </SidebarMenuSubItem>
          ))}
        </SidebarMenuSub>
      )}
    </SidebarMenuItem>
  )
}

const NAV_WIDTHS = ["70%", "55%", "65%", "50%", "60%", "45%"]

function NavSkeleton() {
  return (
    <SidebarGroup>
      <SidebarMenu>
        {NAV_WIDTHS.map((width, i) => (
          <SidebarMenuItem key={i}>
            <div className="flex h-8 items-center gap-2 px-2">
              <Skeleton className="size-4 shrink-0" />
              <Skeleton className="h-4" style={{ width }} />
            </div>
          </SidebarMenuItem>
        ))}
      </SidebarMenu>
    </SidebarGroup>
  )
}

// Trail is where the page sits: its sidebar entry and sub-page.
function Trail({
  sections,
  active,
  navigation,
}: {
  sections: AdminNavSection[]
  active?: string
  navigation: BillingAdminNavigation
}) {
  const item = sections
    .flatMap((section) => section.items)
    .find(
      (entry) =>
        entry.href === active || entry.items?.some((sub) => sub.href === active)
    )
  if (!item) return null
  const sub = item.items?.find(
    (entry) => entry.href === active && entry.href !== item.href
  )
  const deeper = active !== navigation.pathname
  return (
    <Breadcrumb>
      <BreadcrumbList>
        <BreadcrumbItem>
          {sub || deeper ? (
            <BreadcrumbLink
              render={
                <ShellLink href={item.href} navigation={navigation}>
                  <AdminMessage id={item.title} />
                </ShellLink>
              }
            />
          ) : (
            <BreadcrumbPage>
              <AdminMessage id={item.title} />
            </BreadcrumbPage>
          )}
        </BreadcrumbItem>
        {sub && (
          <>
            <BreadcrumbSeparator />
            <BreadcrumbItem>
              <BreadcrumbPage>
                <AdminMessage id={sub.title} />
              </BreadcrumbPage>
            </BreadcrumbItem>
          </>
        )}
      </BreadcrumbList>
    </Breadcrumb>
  )
}

function TestModeBanner({
  pairedLive,
  onSwitch,
}: {
  pairedLive?: BillingAdminMerchant
  onSwitch?(merchant: BillingAdminMerchant): void
}) {
  return (
    <div
      role="status"
      data-test-mode-banner=""
      className="flex flex-wrap items-center justify-between gap-2 border-b border-amber-500/40 bg-amber-500/15 px-4 py-1.5 text-xs font-medium text-amber-950 dark:border-amber-400/30 dark:bg-amber-500/20 dark:text-amber-100"
    >
      <div className="flex items-center gap-2">
        <span
          data-test-mode-badge=""
          className="inline-flex items-center gap-1.5 rounded-full bg-amber-500 px-2 py-0.5 text-[11px] font-semibold tracking-wide text-amber-950 uppercase"
        >
          <AdminMessage id={"Test mode"} />
        </span>
        <span>
          <AdminMessage
            id={
              "Viewing test data. No real money moves in this environment."
            }
          />
        </span>
      </div>
      {pairedLive && onSwitch && (
        <button
          type="button"
          data-switch-to-live=""
          onClick={() => onSwitch(pairedLive)}
          className="rounded px-2 py-0.5 text-xs font-semibold text-amber-950 underline underline-offset-4 hover:bg-amber-500/20 dark:text-amber-100"
        >
          <AdminMessage id={"Switch to live"} />
        </button>
      )}
    </div>
  )
}

export function EnvironmentToggle({
  merchant,
  pairedMerchant,
  onMerchantChange,
}: {
  merchant: BillingAdminMerchant
  pairedMerchant: BillingAdminMerchant
  onMerchantChange(merchant: BillingAdminMerchant): void
}) {
  const { text } = useAdminUI()
  const testMode = isTestMerchant(merchant)
  const liveMerchant = testMode ? pairedMerchant : merchant
  const testMerchant = testMode ? merchant : pairedMerchant
  return (
    <div
      role="group"
      aria-label={text("Environment")}
      data-environment-toggle=""
      className="inline-flex items-center rounded-lg border border-border bg-muted p-0.5 text-xs font-medium"
    >
      <button
        type="button"
        aria-pressed={!testMode}
        data-environment-option="live"
        onClick={() => {
          if (testMode) onMerchantChange(liveMerchant)
        }}
        className={cn(
          "inline-flex items-center gap-1.5 rounded-md px-2.5 py-1 transition-colors",
          !testMode
            ? "bg-card text-foreground shadow-xs"
            : "text-muted-foreground hover:text-foreground"
        )}
      >
        <span
          aria-hidden="true"
          className={cn(
            "size-1.5 rounded-full",
            !testMode ? "bg-settled" : "bg-muted-foreground/40"
          )}
        />
        <AdminMessage id={"Live"} />
      </button>
      <button
        type="button"
        aria-pressed={testMode}
        data-environment-option="test"
        onClick={() => {
          if (!testMode) onMerchantChange(testMerchant)
        }}
        className={cn(
          "inline-flex items-center gap-1.5 rounded-md px-2.5 py-1 transition-colors",
          testMode
            ? "bg-amber-500 text-amber-950 shadow-xs"
            : "text-muted-foreground hover:text-foreground"
        )}
      >
        <span
          aria-hidden="true"
          className={cn(
            "size-1.5 rounded-full",
            testMode ? "bg-amber-950" : "bg-amber-500/70"
          )}
        />
        <AdminMessage id={"Test"} />
      </button>
    </div>
  )
}

function EnvironmentControl({
  merchant,
  pairedMerchant,
  onMerchantChange,
}: {
  merchant: BillingAdminMerchant
  pairedMerchant?: BillingAdminMerchant
  onMerchantChange?(merchant: BillingAdminMerchant): void
}) {
  if (pairedMerchant && onMerchantChange) {
    return (
      <EnvironmentToggle
        merchant={merchant}
        pairedMerchant={pairedMerchant}
        onMerchantChange={onMerchantChange}
      />
    )
  }
  if (isTestMerchant(merchant)) {
    return (
      <span
        data-test-mode-header-badge=""
        className="inline-flex items-center gap-1.5 rounded-full border border-amber-500/40 bg-amber-500/15 px-2.5 py-0.5 text-xs font-semibold text-amber-950 dark:border-amber-400/30 dark:bg-amber-500/20 dark:text-amber-100"
      >
        <span
          aria-hidden="true"
          className="size-1.5 rounded-full bg-amber-500"
        />
        <AdminMessage id={"Test mode"} />
      </span>
    )
  }
  return null
}

// MerchantSwitcher is the shell's top-left scope picker: either Deployment
// (when offered to root operators) or a merchant, the others to switch to,
// and New merchant.
function MerchantSwitcher({
  deployment,
  merchants = [],
  merchant,
  onMerchantChange,
  newMerchantHref,
  navigation,
}: AdminShellProps) {
  const { text } = useAdminUI()
  const deploymentActive = !!deployment?.active
  const testMode = !deploymentActive && isTestMerchant(merchant)
  const deploymentLabel = text("Deployment")
  const deploymentDetail = deployment?.detail ?? text("Server-wide")
  const label = deploymentActive
    ? deploymentLabel
    : merchant?.display_name || merchant?.slug || "Billing"
  const role = deploymentActive
    ? deploymentDetail
    : merchant?.role || "Merchant console"
  const initials = merchant?.slug.slice(0, 2) || "µ"
  const groups = groupMerchantsByPair(merchants)
  const showEnvironmentBadges = merchants.some(
    (item) => item.environment === "live" || item.environment === "test"
  )
  const switches = !!deployment || merchants.length > 1 || !!newMerchantHref
  const face = (
    <>
      <span
        className={cn(
          "flex aspect-square size-8 shrink-0 items-center justify-center rounded-lg text-xs font-semibold uppercase",
          testMode
            ? "bg-amber-500 text-amber-950"
            : "bg-primary text-primary-foreground"
        )}
      >
        {deploymentActive ? (
          <HugeiconsIcon icon={Settings01Icon} className="size-4" />
        ) : (
          initials
        )}
      </span>
      <span className="grid min-w-0 flex-1 text-left leading-tight">
        <span className="flex min-w-0 items-center gap-1.5">
          <span className="truncate text-sm font-medium">{label}</span>
          {testMode && (
            <span className="shrink-0 rounded-full bg-amber-500/20 px-1.5 py-0.5 text-[10px] font-semibold tracking-wide text-amber-900 uppercase dark:text-amber-200">
              <AdminMessage id={"Test"} />
            </span>
          )}
        </span>
        <span
          className={
            deploymentActive
              ? "truncate text-xs text-muted-foreground"
              : "truncate text-xs text-muted-foreground capitalize"
          }
        >
          {role}
        </span>
      </span>
    </>
  )
  // With nothing to switch to it names the merchant only.
  if (!switches)
    return (
      <SidebarMenu>
        <SidebarMenuItem>
          <div className="flex h-12 items-center gap-2 p-2 text-sm">{face}</div>
        </SidebarMenuItem>
      </SidebarMenu>
    )
  const renderMerchantItem = (item: BillingAdminMerchant) => {
    const itemTest = isTestMerchant(item)
    const showBadge = showEnvironmentBadges || itemTest
    return (
      <DropdownMenuItem
        key={item.id}
        data-merchant-id={item.id}
        data-environment={item.environment}
        onClick={() => onMerchantChange?.(item)}
        className="gap-2 py-2"
      >
        <span
          className={cn(
            "flex size-7 shrink-0 items-center justify-center rounded-md text-[10px] font-semibold uppercase",
            itemTest
              ? "bg-amber-500/20 text-amber-900 dark:text-amber-200"
              : "bg-muted"
          )}
        >
          {item.slug.slice(0, 2)}
        </span>
        <span className="grid min-w-0 flex-1 leading-tight">
          <span className="truncate text-sm">
            {item.display_name || item.slug}
          </span>
          {item.role && (
            <span className="truncate text-xs text-muted-foreground capitalize">
              {item.role}
            </span>
          )}
        </span>
        {showBadge && (
          <span
            className={cn(
              "shrink-0 rounded-full px-1.5 py-0.5 text-[10px] font-semibold tracking-wide uppercase",
              itemTest
                ? "bg-amber-500/20 text-amber-900 dark:text-amber-200"
                : "bg-settled-surface text-settled"
            )}
          >
            <AdminMessage id={itemTest ? "Test" : "Live"} />
          </span>
        )}
        {!deploymentActive && item.id === merchant?.id && (
          <HugeiconsIcon
            icon={Tick02Icon}
            className="size-4 shrink-0 text-primary"
          />
        )}
      </DropdownMenuItem>
    )
  }
  return (
    <SidebarMenu>
      <SidebarMenuItem>
        <DropdownMenu>
          <DropdownMenuTrigger
            render={
              <SidebarMenuButton
                size="lg"
                tooltip={label}
                aria-label={
                  deploymentActive ? deploymentLabel : text("Merchant")
                }
                data-scope={deploymentActive ? "deployment" : "merchant"}
                className="data-open:bg-sidebar-accent"
              >
                {face}
                <HugeiconsIcon
                  icon={UnfoldMoreIcon}
                  className="ml-auto size-4 shrink-0"
                />
              </SidebarMenuButton>
            }
          />
          <DropdownMenuContent side="bottom" align="start" className="min-w-60">
            {deployment && (
              <>
                <DropdownMenuGroup>
                  <DropdownMenuLabel className="text-xs text-muted-foreground">
                    <AdminMessage id={"Scope"} />
                  </DropdownMenuLabel>
                  <DropdownMenuItem
                    onClick={() => deployment.onSelect()}
                    className="gap-2 py-2"
                  >
                    <span className="flex size-7 shrink-0 items-center justify-center rounded-md bg-muted">
                      <HugeiconsIcon icon={Settings01Icon} className="size-4" />
                    </span>
                    <span className="grid min-w-0 flex-1 leading-tight">
                      <span className="truncate text-sm">
                        {deploymentLabel}
                      </span>
                      <span className="truncate text-xs text-muted-foreground">
                        {deploymentDetail}
                      </span>
                    </span>
                    {deploymentActive && (
                      <HugeiconsIcon
                        icon={Tick02Icon}
                        className="ml-auto size-4 shrink-0 text-primary"
                      />
                    )}
                  </DropdownMenuItem>
                </DropdownMenuGroup>
                <DropdownMenuSeparator />
              </>
            )}
            <DropdownMenuGroup>
              <DropdownMenuLabel className="text-xs text-muted-foreground">
                <AdminMessage id={"Merchants"} />
              </DropdownMenuLabel>
              {groups.length > 0 ? (
                groups.map((group, index) => (
                  <div
                    key={group.key}
                    data-merchant-pair={
                      group.items.length > 1 ? group.slug : undefined
                    }
                    className={
                      index > 0 && groups.some((g) => g.items.length > 1)
                        ? "mt-1 border-t border-border/60 pt-1"
                        : undefined
                    }
                  >
                    {group.items.map(renderMerchantItem)}
                  </div>
                ))
              ) : (
                <div className="px-2 py-1.5 text-xs text-muted-foreground">
                  <AdminMessage id={"No merchants yet"} />
                </div>
              )}
            </DropdownMenuGroup>
            {newMerchantHref && (
              <>
                <DropdownMenuSeparator />
                <DropdownMenuItem
                  onClick={() => navigation.navigate(newMerchantHref)}
                  className="gap-2 py-2"
                >
                  <span className="flex size-7 shrink-0 items-center justify-center rounded-md border border-dashed border-border">
                    <HugeiconsIcon icon={Add01Icon} className="size-4" />
                  </span>
                  <AdminMessage id={"New merchant"} />
                </DropdownMenuItem>
              </>
            )}
          </DropdownMenuContent>
        </DropdownMenu>
      </SidebarMenuItem>
    </SidebarMenu>
  )
}

// ProfileMenu is the signed-in person's: their account, the theme and
// signing out.
function ProfileMenu({
  account,
  theme,
  onThemeChange,
  navigation,
}: {
  account: AdminShellAccount
  theme: "light" | "dark"
  onThemeChange?(theme: "light" | "dark"): void
  navigation: BillingAdminNavigation
}) {
  const { text } = useAdminUI()
  const initials = account.name.slice(0, 2)
  return (
    <DropdownMenu>
      <DropdownMenuTrigger
        aria-label={text("Account")}
        className="flex size-8 shrink-0 items-center justify-center rounded-full bg-muted text-xs font-semibold uppercase hover:bg-accent"
      >
        {initials}
      </DropdownMenuTrigger>
      <DropdownMenuContent side="bottom" align="end" className="min-w-56">
        <DropdownMenuGroup>
          <DropdownMenuLabel className="grid leading-tight">
            <span className="truncate text-sm font-medium text-foreground">
              {account.name}
            </span>
            {account.detail && (
              <span className="truncate text-xs text-muted-foreground">
                {account.detail}
              </span>
            )}
          </DropdownMenuLabel>
        </DropdownMenuGroup>
        <DropdownMenuSeparator />
        {account.settingsHref && (
          <DropdownMenuItem
            onClick={() => navigation.navigate(account.settingsHref!)}
          >
            <AdminMessage id={"Account settings"} />
          </DropdownMenuItem>
        )}
        {onThemeChange && (
          <DropdownMenuItem
            onClick={() => onThemeChange(theme === "dark" ? "light" : "dark")}
          >
            <AdminMessage
              id={theme === "dark" ? "Light theme" : "Dark theme"}
            />
          </DropdownMenuItem>
        )}
        <DropdownMenuSeparator />
        <DropdownMenuItem onClick={account.onSignOut}>
          <AdminMessage id={"Sign out"} />
        </DropdownMenuItem>
      </DropdownMenuContent>
    </DropdownMenu>
  )
}
