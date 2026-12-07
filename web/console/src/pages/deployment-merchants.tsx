import { Link, useNavigate } from "react-router-dom"
import type { BillingAdminMerchant } from "@openrails/billing-ui/admin"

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
        Only deployment operators can view and create merchants.
      </p>
    )
  }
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
        <div className="telemetry-controls">
          <Link
            to="/merchants/new"
            className="deploy-btn-primary deploy-link-btn"
          >
            Add a merchant
          </Link>
        </div>
      </header>

      {merchants.length === 0 ? (
        <article className="telemetry-panel deploy-section">
          <h2>No merchants yet</h2>
          <p className="deploy-section-desc">
            You can configure deployment-wide settings first or add your first
            merchant whenever you are ready.
          </p>
          <div className="deploy-form-actions">
            <Link
              to="/merchants/new"
              className="deploy-btn-primary deploy-link-btn"
            >
              Add a merchant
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
                  <th>Role</th>
                  <th className="telemetry-num">Action</th>
                </tr>
              </thead>
              <tbody>
                {merchants.map((item) => (
                  <tr key={item.id}>
                    <td>
                      <strong>{item.display_name || item.slug}</strong>
                    </td>
                    <td>
                      <code>{item.slug}</code>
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
                ))}
              </tbody>
            </table>
          </div>
        </article>
      )}
    </section>
  )
}
