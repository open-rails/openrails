// Package providercatalog reads a PSP's own catalog live and read-only:
// Stripe prices (and the products that retire them) and NMI plans. OpenRails
// keeps none of it. A provider price's binding keeps only whether the
// provider still sells the plan or price it binds (Flag), set by whichever
// read last saw it. Nothing here writes to a provider.
package providercatalog

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jonboulle/clockwork"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/catalog"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/failures"
	"github.com/open-rails/openrails/internal/integrations/stripeapi"
	"github.com/open-rails/openrails/internal/logx"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/merchants"
	"github.com/open-rails/openrails/internal/railresolve"
	"github.com/open-rails/openrails/internal/shared/timeutil"
)

// Price is a plan or price as its provider states it: an NMI plan, a Stripe
// price. Subscriptions carry one as they state their plan (an import stages
// it, an orphan record keeps it), so it is also JSON.
type Price struct {
	Ref string `json:"ref"`
	// ProductRef is a Stripe price's product.
	ProductRef string `json:"product_ref,omitempty"`
	Name       string `json:"name,omitempty"`
	// Amount is the decimal major-unit amount the provider states, "" when
	// it states no fixed one. Currency is "" where the provider names none
	// (NMI).
	Amount   string `json:"amount,omitempty"`
	Currency string `json:"currency,omitempty"`
	// At most one interval is set.
	IntervalHours  int `json:"interval_hours,omitempty"`
	IntervalMonths int `json:"interval_months,omitempty"`
	// Retired: the provider no longer sells it (inactive, gone, or its
	// Stripe product is). It keeps resolving and billing.
	Retired bool `json:"retired,omitempty"`
}

// Stated is the price as a subscription states it: its terms, not whether
// its provider still sells it.
func (p Price) Stated() Price {
	p.Retired = false
	return p
}

// Terms are the price's terms as the wire states them.
func (p Price) Terms() *billing.ProviderCatalogTerms {
	t := &billing.ProviderCatalogTerms{}
	if p.Amount != "" {
		t.StatedAmount = new(p.Amount)
	}
	if p.Currency != "" {
		t.Currency = new(catalog.Currency(p.Currency))
	}
	if p.IntervalHours > 0 {
		t.BillingIntervalHours = new(p.IntervalHours)
	}
	if p.IntervalMonths > 0 {
		t.BillingIntervalMonths = new(p.IntervalMonths)
	}
	return t
}

// ErrNoCatalog is a PSP whose rail has no catalog to read (CCBill).
var ErrNoCatalog = errors.New("the PSP's rail has no catalog to read")

// Reader reads one PSP's catalog with read-only clients.
type Reader interface {
	// Prices are every price the provider lists, inactive ones included.
	Prices(ctx context.Context) ([]Price, error)
	// Price reads one by id; found is false only when the provider answers
	// it has none.
	Price(ctx context.Context, ref string) (Price, bool, error)
}

// Catalogs reads the merchants' PSP catalogs for the merchant in ctx.
type Catalogs struct {
	DB        *db.DB
	Merchants *merchants.Service
	// NMI builds NMI clients; Reader makes them read-only.
	NMI *railresolve.NMIFactory
	// Stripe builds write-blocked Stripe clients.
	Stripe *stripeapi.Factory
	Clock  clockwork.Clock
	Log    *slog.Logger
}

// Now is the catalogs' clock: a caller takes it before reading the provider
// and flags what it read at that instant.
func (c *Catalogs) Now() time.Time { return timeutil.FirstClock(c.Clock).Now().UTC() }

// Reader builds read-only clients from the PSP's credentials.
func (c *Catalogs) Reader(ctx context.Context, psp merchants.PSPScope) (Reader, error) {
	mid, err := merchant.Require(ctx)
	if err != nil {
		return nil, err
	}
	if c.Merchants == nil {
		return nil, errors.New("provider catalog: merchant configuration is not wired")
	}
	switch psp.Rail {
	case "nmi":
		if c.NMI == nil {
			return nil, errors.New("provider catalog: nmi clients are not wired")
		}
		client, err := c.NMI.Client(ctx, c.Merchants.Secrets(), mid, psp)
		if err != nil {
			return nil, err
		}
		client.ReadOnly = true
		return nmiReader{client: client}, nil
	case "stripe":
		if c.Stripe == nil {
			return nil, errors.New("provider catalog: stripe clients are not wired")
		}
		ref, err := psp.SecretRef("secret_key")
		if err != nil {
			return nil, err
		}
		sec, err := merchants.ReadSecretRef(ctx, c.Merchants.Secrets(), mid, ref)
		if err != nil {
			return nil, fmt.Errorf("secret secret_key: %w", err)
		}
		key := strings.TrimSpace(sec.Value)
		if key == "" {
			return nil, errors.New("secret secret_key is empty")
		}
		return newStripeReader(c.Log, key, c.Stripe.ReadOnlyClient(30*time.Second)), nil
	}
	return nil, ErrNoCatalog
}

// Flag keeps the bindings of p's plan or price on psp true to what a read at
// at saw: retired from the first read that saw it so, until one sees it sold.
func Flag(ctx context.Context, q *gen.Queries, merchantID, psp uuid.UUID, p Price, at time.Time) error {
	if p.Ref == "" {
		return nil
	}
	_, err := q.FlagBoundProviderRef(ctx, gen.FlagBoundProviderRefParams{MerchantID: merchantID, PspID: psp, Ref: p.Ref, Retired: p.Retired, SeenAt: at.UTC()})
	return err
}

// Read reads one plan or price of psp by id and flags its bindings with what
// it saw; one the provider has none of is retired. found is false then.
func (c *Catalogs) Read(ctx context.Context, reader Reader, psp merchants.PSPScope, ref string) (Price, bool, error) {
	mid, err := merchant.Require(ctx)
	if err != nil {
		return Price{}, false, err
	}
	at := c.Now()
	p, found, err := reader.Price(ctx, ref)
	if err != nil {
		return Price{}, false, err
	}
	if !found {
		p = Price{Ref: ref, Retired: true}
	}
	return p, found, Flag(ctx, c.DB.Gen(ctx), mid.UUID(), psp.ID, p, at)
}

// Refresh reads every plan or price a live provider price of psp binds and
// flags its binding. One that cannot be read is logged and left for the next
// read; it fails nothing.
func (c *Catalogs) Refresh(ctx context.Context, reader Reader, psp merchants.PSPScope) error {
	mid, err := merchant.Require(ctx)
	if err != nil {
		return err
	}
	bound, err := c.DB.Gen(ctx).ListPSPBoundRefs(ctx, gen.ListPSPBoundRefsParams{MerchantID: mid.UUID(), PspID: psp.ID})
	if err != nil {
		return err
	}
	// One line for the objects not read, with a count and an example each.
	unread := failures.New("bound provider objects")
	defer func() {
		if err := unread.Err(); err != nil {
			c.Log.WarnContext(ctx, "provider catalog: a bound plan or price was not read; left for the next read", logx.Err(err), "psp", psp.Key)
		}
	}()
	seen := map[string]bool{}
	for _, b := range bound {
		if seen[b.Ref] {
			continue
		}
		seen[b.Ref] = true
		if _, _, err := c.Read(ctx, reader, psp, b.Ref); err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			unread.Add(b.Ref, err)
		}
	}
	return nil
}
