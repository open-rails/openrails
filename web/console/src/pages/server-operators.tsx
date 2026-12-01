import { MembersAdmin, type AdminNavigation } from "@openrails/auth-ui/admin"
import { StepUpProvider, useStepUpGuard } from "@openrails/auth-ui"
import type { AuthClient } from "@openrails/auth-ui/client"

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

function ServerOperators({ auth, baseUrl, navigation }: ServerOperatorsPageProps) {
  const guard = useStepUpGuard()
  return (
    <section className="console-section">
      <h1>Server operators</h1>
      <p className="console-description">
        People who run this OpenRails server. They can open every merchant. A
        merchant's own team is under Team › People.
      </p>
      <MembersAdmin
        auth={auth}
        baseUrl={baseUrl}
        navigation={navigation}
        guard={guard}
        group="root"
        basePath="/admin/server/operators"
      />
    </section>
  )
}
