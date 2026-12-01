package guide

import (
	"context"

	"github.com/open-rails/openrails"
	"github.com/open-rails/openrails/billing"
)

// ApprovePSPProposals approves what a read of one PSP proposed, after review.
func ApprovePSPProposals(ctx context.Context, shop *openrails.Client, psp billing.PSPID, key string) error {
	// guide:proposals
	page, err := shop.ListProposals(ctx, billing.ProposalListParams{PSPID: psp})
	if err != nil {
		return err
	}
	ids := make([]billing.FindingID, 0, len(page.Items))
	for _, p := range page.Items {
		ids = append(ids, p.ID) // each carries its Change: what applying it does
	}
	_, err = shop.ApproveProposals(ctx, key, billing.ApproveProposalsParams{IDs: ids, Notes: "reviewed"})
	return err
	// guide:end
}
