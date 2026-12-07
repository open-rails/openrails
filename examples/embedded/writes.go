package main

import (
	"context"
	"fmt"
	"io"

	"github.com/open-rails/openrails"
	"github.com/open-rails/openrails/billing/ops"
	"github.com/open-rails/openrails/catalog"
)

// turnOnWrites is the site's writes command (go run . writes full REASON): a
// new merchant is readonly and sends nothing to its PSPs until an operator
// turns writes on, once. Starting the site never does.
func turnOnWrites(ctx context.Context, shop *openrails.Client, reason string, out io.Writer) error {
	// guide:merchant-writes
	controls, err := shop.Merchant().UpdateControls(ctx, ops.UpdateMerchantControlsParams{
		Writes: catalog.Value(ops.ProviderWritesFull), // OpenRails may charge, refund and cancel at the PSPs
		Reason: reason,                                // recorded in the merchant's configuration history
	})
	if err != nil {
		return err
	}
	_, err = fmt.Fprintf(out, "writes %s, destructive armed %t\n", controls.Writes, controls.DestructiveArmed)
	return err
	// guide:end
}
