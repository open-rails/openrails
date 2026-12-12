import {
  ApiKeysAdmin,
  MembersAdmin,
  RemoteApplicationsAdmin,
  type GroupAdminAccess,
  type AdminNavigation,
} from "@openrails/auth-ui/admin"
import { StepUpProvider, useStepUpGuard } from "@openrails/auth-ui"
import { Link, Route, Routes, useLocation } from "react-router-dom"
import type { AuthClient } from "@openrails/auth-ui/client"
import { Redirect } from "@/lib/redirect"
import {
  MERCHANT_MEMBERS_MESSAGES,
  TeamRoleLabelNormalizer,
} from "@/lib/team-members"

interface AccessPageProps {
  auth: AuthClient
  baseUrl: string
  navigation: AdminNavigation
  group: string
  access: GroupAdminAccess
}

// The merchant's team: its people, each holding one preset role, and its
// keys. AuthKit's group administration, loaded with this page.
export function AccessPage(props: AccessPageProps) {
  return (
    <StepUpProvider>
      <Access {...props} />
    </StepUpProvider>
  )
}

function Access({ auth, baseUrl, navigation, group, access }: AccessPageProps) {
  const guard = useStepUpGuard()
  const location = useLocation()
  if (access.status === "loading")
    return (
      <p role="status" className="console-empty">
        Loading access permissions…
      </p>
    )
  if (access.status === "error")
    return (
      <div role="alert" className="console-empty">
        Access permissions could not be loaded.{" "}
        <button type="button" onClick={access.reload}>
          Try again
        </button>
      </div>
    )
  const sections = [
    {
      key: "members",
      label: "People",
      visible: access.members.read || access.invite,
    },
    { key: "keys", label: "API keys", visible: access.credentials.read },
    {
      key: "applications",
      label: "Signing keys",
      visible: access.credentials.read,
    },
  ].filter((section) => section.visible)
  if (!sections.length)
    return (
      <p className="console-empty">
        You do not have access to this merchant's people or keys.
      </p>
    )
  const props = { auth, baseUrl, navigation, group, guard }
  const onMembersList =
    (location.pathname === "/access/members" ||
      location.pathname === "/access/members/") &&
    access.invite
  return (
    <section className="console-section">
      <div className="console-section-header">
        <h1>Team</h1>
        {onMembersList && (
          <Link className="telemetry-btn" to="/access/members/invitations">
            Invite member
          </Link>
        )}
      </div>
      <TeamRoleLabelNormalizer>
        <Routes>
          <Route index element={<Redirect to={sections[0].key} />} />
          <Route
            path="members/*"
            element={
              sections.some((s) => s.key === "members") ? (
                <MembersAdmin
                  {...props}
                  basePath="/admin/access/members"
                  messages={MERCHANT_MEMBERS_MESSAGES}
                />
              ) : (
                <p>No access to people.</p>
              )
            }
          />
          <Route
            path="keys/*"
            element={
              access.credentials.read ? (
                <ApiKeysAdmin {...props} basePath="/admin/access/keys" />
              ) : (
                <p>No access to API keys.</p>
              )
            }
          />
          <Route
            path="applications/*"
            element={
              access.credentials.read ? (
                <RemoteApplicationsAdmin
                  {...props}
                  basePath="/admin/access/applications"
                  scope="openrails:self"
                />
              ) : (
                <p>No access to signing keys.</p>
              )
            }
          />
          <Route path="*" element={<p>That access page does not exist.</p>} />
        </Routes>
      </TeamRoleLabelNormalizer>
    </section>
  )
}
