import { Link, useNavigate } from "react-router-dom"
import {
  groupMerchantsByPair,
  isTestMerchant,
  type BillingAdminMerchant,
} from "@openrails/billing-ui/admin"

export interface DeploymentMerchantsPageProps {
  merchants: BillingAdminMerchant[]
  root: boolean
  onOpenMerchant(id: string): void
}

export function DeploymentMerchantsPage({
  merchants,
  root,
  onOpenMerchant,
}: DeploymentMerchantsPageProps) {
  const navigate = useNavigate()
  if (!root) {
    return (
      <p className="console-empty">
        Only deployment operators can view merchants.
      </p>
    )
  }
  const orderedMerchants = groupMerchantsByPair(merchants).flatMap(
    (group) => group.items
  )
  return (
    <section
      className="console-section deploy-page"
      data-testid="deployment-merchants-page"
    >
      <header className="telemetry-header">
        <div>
          <h1>Merchants</h1>
          <p className="console-description">
            Merchants hosted on this OpenRails deployment. Open any merchant to
            manage its billing, catalog, payment providers, and team.
          </p>
        </div>
      </header>

      {orderedMerchants.length === 0 ? (
        <article className="telemetry-panel deploy-section">
          <h2>No merchants yet</h2>
          <p className="deploy-section-desc">
            Create your first merchant to configure payment providers, products,
            and billing, or configure deployment-wide settings first.
          </p>
          <div>
            <Link to="/setup/merchant" className="telemetry-btn">
              Create first merchant
            </Link>
          </div>
        </article>
      ) : (
        <article className="telemetry-panel">
          <div className="telemetry-table-wrap">
            <table className="telemetry-table">
              <thead>
                <tr>
                  <th>Merchant</th>
                  <th>Slug</th>
                  <th>Environment</th>
                  <th>Role</th>
                  <th className="telemetry-num">Action</th>
                </tr>
              </thead>
              <tbody>
                {orderedMerchants.map((item) => {
                  const testMode = isTestMerchant(item)
                  return (
                    <tr key={item.id}>
                      <td>
                        <strong>{item.display_name || item.slug}</strong>
                      </td>
                      <td>
                        <code>{item.slug}</code>
                      </td>
                      <td>
                        <span
                          data-environment={testMode ? "test" : "live"}
                          className={
                            testMode
                              ? "deploy-badge deploy-badge-test"
                              : "deploy-badge deploy-badge-live"
                          }
                        >
                          {testMode ? "Test" : "Live"}
                        </span>
                      </td>
                      <td>{item.role || "operator"}</td>
                      <td className="telemetry-num">
                        <button
                          type="button"
                          className="telemetry-btn"
                          onClick={() => {
                            onOpenMerchant(item.id)
                            void navigate("/")
                          }}
                        >
                          Open
                        </button>
                      </td>
                    </tr>
                  )
                })}
              </tbody>
            </table>
          </div>
        </article>
      )}
    </section>
  )
}
