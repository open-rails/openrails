package stripe

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/open-rails/openrails/internal/logx"
	"github.com/open-rails/openrails/internal/merchants"
	"github.com/open-rails/openrails/internal/modules/catalog/providercatalog"
	"github.com/open-rails/openrails/internal/rails"
	"github.com/open-rails/openrails/internal/reconcile"
)

// NewCatalogReader constructs a write-blocked Stripe catalog reader for target.
func (r *Rail) NewCatalogReader(ctx context.Context, target rails.PSPTarget) (rails.CatalogReader, error) {
	if r.deps.StripeClients == nil {
		return nil, errors.New("provider catalog: stripe clients are not wired")
	}
	key, err := r.pspSecret(ctx, target, "secret_key")
	if err != nil {
		if errors.Is(err, merchants.ErrSecretNotFound) {
			return nil, fmt.Errorf("secret secret_key: %w", err)
		}
		return nil, fmt.Errorf("secret secret_key: %w", err)
	}
	return newCatalogReader(r.deps.Log, key, r.deps.StripeClients.ReadOnlyClient(30*time.Second)), nil
}

// MissingRetires reports true for Stripe: resource_missing proves retirement
// because the key is bound to the PSP's account before arming.
func (r *Rail) MissingRetires() bool { return true }

type catalogReader struct {
	fetcher *reconcile.StripeFetcher
	Log     *slog.Logger
}

func newCatalogReader(logger *slog.Logger, secretKey string, client *http.Client) catalogReader {
	fetcher := reconcile.NewStripeFetcher(secretKey)
	fetcher.HTTPClient = client
	return catalogReader{fetcher: fetcher, Log: logger}
}

// Prices lists products and prices, active ones and then inactive ones
// (Stripe lists only active prices unless asked): a price is retired when it
// or its product is inactive. Prices created inline on a subscription are
// never listed. One it cannot read is skipped, not the catalog.
func (r catalogReader) Prices(ctx context.Context) ([]rails.CatalogPrice, error) {
	var prices []rails.CatalogPrice
	inactive := map[string]bool{}
	for _, path := range []string{"/v1/products", "/v1/prices"} {
		for _, active := range []string{"true", "false"} {
			raws, err := r.fetcher.StripeList(ctx, path, time.Time{}, time.Time{}, "", url.Values{"active": {active}})
			if err != nil {
				return nil, fmt.Errorf("stripe %s: %w", strings.TrimPrefix(path, "/v1/"), err)
			}
			for _, raw := range raws {
				if path == "/v1/products" {
					if id, live, ok := providercatalog.StripeProduct(raw); ok {
						inactive[id] = !live
					}
					continue
				}
				p, err := providercatalog.StripePrice(raw)
				if err != nil {
					logx.Or(r.Log).WarnContext(ctx, "provider catalog: skipped an unreadable Stripe price", logx.Err(err))
					continue
				}
				prices = append(prices, p)
			}
		}
	}
	// A price seen active, then inactive (Stripe moved it between the two
	// reads), is the later, inactive one.
	at := map[string]int{}
	out := prices[:0]
	for _, p := range prices {
		p.Retired = p.Retired || inactive[p.ProductRef]
		if i, ok := at[p.Ref]; ok {
			out[i].Retired = out[i].Retired || p.Retired
			continue
		}
		at[p.Ref] = len(out)
		out = append(out, p)
	}
	return out, nil
}

// Price reads a price and its product by id: an archived or deleted product
// retires its prices.
func (r catalogReader) Price(ctx context.Context, ref string) (rails.CatalogPrice, bool, error) {
	raw, found, err := r.fetcher.StripeGet(ctx, "/v1/prices/"+url.PathEscape(ref))
	if err != nil || !found {
		return rails.CatalogPrice{}, false, err
	}
	p, err := providercatalog.StripePrice(raw)
	if err != nil {
		return rails.CatalogPrice{}, false, err
	}
	if p.ProductRef != "" && !p.Retired {
		raw, found, err := r.fetcher.StripeGet(ctx, "/v1/products/"+url.PathEscape(p.ProductRef))
		if err != nil {
			return rails.CatalogPrice{}, false, err
		}
		live := false
		if found {
			var ok bool
			if _, live, ok = providercatalog.StripeProduct(raw); !ok {
				return rails.CatalogPrice{}, false, fmt.Errorf("stripe product %s is unreadable", p.ProductRef)
			}
		}
		p.Retired = !live
	}
	return p, true, nil
}
