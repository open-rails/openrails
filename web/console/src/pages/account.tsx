import { AccountSecurity, StepUpProvider } from "@openrails/auth-ui"

// The operator's own sign-in security, AuthKit's.
export function AccountPage() {
  return (
    <StepUpProvider>
      <section className="console-section">
        <h1>Account security</h1>
        <AccountSecurity
          sections={["password", "twoFactor", "signInKeys", "sessions"]}
        />
      </section>
    </StepUpProvider>
  )
}
