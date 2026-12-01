import { AdminMessage } from "#orck/admin/ui-context"
import { useAdminServices } from "#orck/admin/context"
import { useQuery } from "@tanstack/react-query"

import { useNavigate } from "#orck/admin/router"
import { Button } from "#orck/admin/components/ui/button"
import {
  Card,
  CardAction,
  CardDescription,
  CardHeader,
  CardTitle,
} from "#orck/admin/components/ui/card"
import { useMerchantConfig } from "#orck/admin/lib/capabilities"

// PaymentSetup is the merchant's setup step while none of its PSPs is armed:
// until one is, no customer can pay. Where Vault holds the configuration it
// leads to the PSPs page; read from a file, it says what to declare there.
// Once one is armed but none takes new payments, it says to turn one on; then
// a merchant whose writes are still read-only is told so.
export function PaymentSetup() {
  const { adminQueries } = useAdminServices()
  const readable = useMerchantConfig()
  const navigate = useNavigate()
  const psps = useQuery({ ...adminQueries.psps(), enabled: readable })
  const controls = useQuery({
    ...adminQueries.merchantControls(),
    enabled: readable,
  })
  const config = useQuery(adminQueries.config())
  if (!readable || !psps.data || !config.data) return null
  const readOnly = controls.data?.writes === "readonly"
  const edits = !!config.data.capabilities.features?.merchant_config_edits
  const armed = psps.data.data.filter((psp) => psp.armed && !psp.archived)
  if (armed.length > 0 && !armed.some((psp) => psp.takes_new_payments))
    return <NewPaymentsSetup edits={edits} />
  if (armed.length > 0) return readOnly ? <WritesSetup /> : null
  return (
    <Card data-setup="psp">
      <CardHeader>
        <CardTitle className="text-base font-semibold">
          <AdminMessage id={"Connect a payment provider to take payments"} />
        </CardTitle>
        <CardDescription>
          <AdminMessage id={"No PSP is armed, so no customer can pay yet. "} />
          {edits ? (
            <AdminMessage
              id={
                "Add one with its credentials: OpenRails checks them with the provider before it arms it."
              }
            />
          ) : (
            <>
              <AdminMessage
                id={
                  "This merchant's configuration is read from a file: declare a PSP in it under "
                }
              />
              <code className="whitespace-nowrap">psps.&lt;key&gt;</code>
              <AdminMessage
                id={
                  " (its rail, environment, account and secrets), then restart the server."
                }
              />
            </>
          )}
          {readOnly && (
            <>
              {" "}
              <AdminMessage
                id={
                  "This merchant is read-only until its provider writes are turned on: OpenRails sends nothing to a provider, armed or not."
                }
              />
            </>
          )}
        </CardDescription>
        {edits && (
          <CardAction>
            <Button size="sm" onClick={() => navigate("/settings?tab=psps")}>
              <AdminMessage id={"Connect a payment provider"} />
            </Button>
          </CardAction>
        )}
      </CardHeader>
    </Card>
  )
}

// NewPaymentsSetup is the step while every armed PSP is off for new
// payments: a PSP starts off, so no new checkout can pay until one is on.
function NewPaymentsSetup({ edits }: { edits: boolean }) {
  const navigate = useNavigate()
  return (
    <Card data-setup="new-payments">
      <CardHeader>
        <CardTitle className="text-base font-semibold">
          <AdminMessage id={"Turn on a payment provider for new payments"} />
        </CardTitle>
        <CardDescription>
          <AdminMessage
            id={
              "Every PSP is off for new payments, so no new checkout can pay yet. "
            }
          />
          {edits ? (
            <AdminMessage
              id={"Turn on Takes new payments for one in Settings › PSPs."}
            />
          ) : (
            <>
              <AdminMessage
                id={
                  "This merchant's configuration is read from a file: remove "
                }
              />
              <code className="whitespace-nowrap">
                takes_new_payments: false
              </code>
              <AdminMessage
                id={" from a PSP there, then restart the server."}
              />
            </>
          )}
        </CardDescription>
        {edits && (
          <CardAction>
            <Button size="sm" onClick={() => navigate("/settings?tab=psps")}>
              <AdminMessage id={"Open PSPs"} />
            </Button>
          </CardAction>
        )}
      </CardHeader>
    </Card>
  )
}

// WritesSetup is the step after a PSP arms while the merchant is read-only:
// no payment, refund or cancellation reaches a provider until writes are
// turned on.
function WritesSetup() {
  const navigate = useNavigate()
  return (
    <Card data-setup="writes">
      <CardHeader>
        <CardTitle className="text-base font-semibold">
          <AdminMessage id={"Turn on provider writes to take payments"} />
        </CardTitle>
        <CardDescription>
          <AdminMessage
            id={
              "This merchant is read-only: OpenRails reads its providers and sends them nothing, so no customer can pay yet."
            }
          />
        </CardDescription>
        <CardAction>
          <Button size="sm" onClick={() => navigate("/settings?tab=psps")}>
            <AdminMessage id={"Review provider writes"} />
          </Button>
        </CardAction>
      </CardHeader>
    </Card>
  )
}
