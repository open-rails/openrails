package operator

import (
	"context"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/server/internal/controlplane"
)

// ProvisionMerchant idempotently provisions a merchant: the live merchant the
// name resolves to, or a new one claiming it, bound to a new merchant
// permission-group (parent root, owner req.OwnerUserID). It backs a hosted
// product's "registration is provisioning" flow.
func ProvisionMerchant(ctx context.Context, cp *controlplane.ControlPlane, req billing.ProvisionMerchantParams) (*billing.ProvisionMerchantResult, error) {
	m, created, err := cp.ProvisionMerchant(ctx, req)
	if err != nil {
		return nil, err
	}
	return &billing.ProvisionMerchantResult{
		MerchantID:       m.ID,
		Environment:      m.Environment,
		PairedMerchantID: m.PairedMerchantID,
		GroupID:          m.PermissionGroupID,
		Created:          created,
	}, nil
}
