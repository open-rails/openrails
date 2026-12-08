package operator

import (
	"context"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/server/internal/controlplane"
)

// ListMerchantsForSubject returns the active merchants where the AuthKit
// subject signed in as a customer: the "which merchants do I buy from" list a
// hosted customer portal needs.
func ListMerchantsForSubject(ctx context.Context, cp *controlplane.ControlPlane, subject string) ([]billing.MerchantRef, error) {
	rows, err := cp.ListMerchantsForSubject(ctx, subject)
	if err != nil {
		return nil, err
	}
	out := make([]billing.MerchantRef, 0, len(rows))
	for _, r := range rows {
		out = append(out, billing.MerchantRef{
			ID:               r.ID,
			Slug:             r.Slug,
			Environment:      r.Environment,
			PairedMerchantID: r.PairedMerchantID,
			DisplayName:      r.DisplayName,
		})
	}
	return out, nil
}
