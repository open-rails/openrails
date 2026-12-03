package main

import (
	"context"
	"fmt"
	"io"

	"github.com/open-rails/openrails"
	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/catalog"
)

// turnOnWrites is the site's writes command (go run . writes full REASON): a
// new merchant is readonly, its rebills held, and sends nothing to its PSPs
// until an operator turns writes on, once. Starting the site never does.
func turnOnWrites(ctx context.Context, shop *openrails.Client, reason string, out io.Writer) error {
	// guide:merchant-writes
	controls, err := shop.Merchant().UpdateControls(ctx, billing.UpdateMerchantControlsParams{
		Writes:      catalog.Value(billing.ProviderWritesFull), // OpenRails may charge, refund and cancel at the PSPs
		RebillsHeld: catalog.Value(false),                      // renewals and retries run
		Reason:      reason,                                    // recorded in the merchant's configuration history
	})
	if err != nil {
		return err
	}
	_, err = fmt.Fprintf(out, "writes %s, rebills held %t\n", controls.Writes, controls.RebillsHeld)
	return err
	// guide:end
}
