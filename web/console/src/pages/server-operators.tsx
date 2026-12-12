import { MembersAdmin, type AdminNavigation } from "@openrails/auth-ui/admin"
import { StepUpProvider, useStepUpGuard } from "@openrails/auth-ui"
import type { AuthClient } from "@openrails/auth-ui/client"
import { Link, useLocation } from "react-router-dom"
import {
  DEPLOYMENT_MEMBERS_MESSAGES,
  TeamRoleLabelNormalizer,
} from "@/lib/team-members"

// The server's own people: root's members, who open every merchant. Apart
// from any merchant's team, so no merchant's admin grants server-wide
// access. Where email is not configured an invitation is not sent, and the
// page shows its link to hand over privately: whoever uses it first gets its
// role.
interface ServerOperatorsPageProps {
  auth: AuthClient
  baseUrl: string
  navigation: AdminNavigation
}

export function ServerOperatorsPage(props: ServerOperatorsPageProps) {
  return (
    <StepUpProvider>
      <ServerOperators {...props} />
    </StepUpProvider>
  )
}

function ServerOperators({
  auth,
  baseUrl,
  navigation,
}: ServerOperatorsPageProps) {
  const guard = useStepUpGuard()
  const location = useLocation()
  const onOperatorsList =
    location.pathname === "/deployment/operators" ||
    location.pathname === "/deployment/operators/"
  return (
    <section className="console-section">
      <div className="console-section-header">
        <div>
          <h1>Operators</h1>
          <p className="console-description">
            People who run this OpenRails deployment. They can open every
            merchant and manage deployment settings. A merchant&apos;s own team
            is under that merchant&apos;s Team › People.
          </p>
        </div>
        {onOperatorsList && (
          <Link
            className="telemetry-btn"
            to="/deployment/operators/invitations"
          >
            Invite member
          </Link>
        )}
      </div>
      <TeamRoleLabelNormalizer>
        <MembersAdmin
          auth={auth}
          baseUrl={baseUrl}
          navigation={navigation}
          guard={guard}
          group="root"
          basePath="/admin/deployment/operators"
          messages={DEPLOYMENT_MEMBERS_MESSAGES}
        />
      </TeamRoleLabelNormalizer>
    </section>
  )
}
