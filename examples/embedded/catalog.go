package main

import (
	"context"
	"io"

	"github.com/open-rails/openrails"
	"github.com/open-rails/openrails/catalog"
)

// applyCatalog is the site's catalog command (go run . catalog apply
// catalog.yaml): an operator changes what the site sells, like a deploy. It
// makes the merchant's catalog the file, prints what changed and fails when an
// object did not apply; applying the same file again changes nothing.
func applyCatalog(ctx context.Context, shop *openrails.Client, path string, out io.Writer) error {
	// guide:catalog-apply
	products, err := catalog.ReadFile(path)
	if err != nil {
		return err
	}
	receipt, err := shop.Catalog().Apply(ctx, products)
	if receipt != nil {
		if _, werr := io.WriteString(out, receipt.String()); werr != nil {
			return werr
		}
	}
	return err
	// guide:end
}
