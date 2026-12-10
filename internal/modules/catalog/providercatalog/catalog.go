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
	"time"

	"github.com/google/uuid"
	"github.com/jonboulle/clockwork"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/logx"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/merchants"
	"github.com/open-rails/openrails/internal/railresolve"
	"github.com/open-rails/openrails/internal/rails"
	"github.com/open-rails/openrails/internal/shared/apperr"
	"github.com/open-rails/openrails/internal/shared/timeutil"
)

// Price is a plan or price as its provider states it: an NMI plan, a Stripe
// price.
type Price = rails.CatalogPrice

// ErrNoCatalog is a PSP whose rail has no catalog to read (CCBill).
var ErrNoCatalog = rails.ErrNoCatalog

// Reader reads one PSP's catalog with read-only clients.
type Reader = rails.CatalogReader

// Catalogs reads the merchants' PSP catalogs for the merchant in ctx.
type Catalogs struct {
	DB        *db.DB
	Merchants *merchants.Service
	Rails     *rails.Registry
	Clock     clockwork.Clock
	Log       *slog.Logger
	// Changed hears of each merchant whose bindings a read flagged, so the
	// process's read caches drop what they hold for it.
	Changed func(billing.MerchantID)
}

// Now is the catalogs' clock: a caller takes it before reading the provider
// and flags what it read at that instant.
func (c *Catalogs) Now() time.Time { return timeutil.FirstClock(c.Clock).Now() }

// Reader builds read-only clients from the PSP's credentials.
func (c *Catalogs) Reader(ctx context.Context, psp merchants.PSPScope) (Reader, error) {
	if psp.Archived {
		return nil, fmt.Errorf("provider catalog PSP %s: %w: %w", psp.ID, railresolve.ErrPSPArchived, railresolve.ErrRailNotArmed)
	}
	mid, err := merchant.Require(ctx)
	if err != nil {
		return nil, err
	}
	if c.Merchants == nil {
		return nil, errors.New("provider catalog: merchant configuration is not wired")
	}
	provider, ok := rails.As[rails.CatalogReaderProvider](c.Rails, models.Rail(psp.Rail))
	if !ok {
		return nil, ErrNoCatalog
	}
	return provider.NewCatalogReader(ctx, rails.PSPTarget{
		MerchantID:  mid,
		ID:          psp.ID,
		Key:         psp.Key,
		Rail:        models.Rail(psp.Rail),
		Environment: psp.Environment,
		AccountID:   psp.AccountID,
		Declared:    psp.Declared,
		Settings:    psp.Settings,
	})
}

// Sighting is what one read of the provider saw of a plan or price, as of the
// instant the read began.
type Sighting struct {
	Price Price
	At    time.Time
}

// Flag keeps the bindings of a sighted plan or price on psp true to it:
// retired from the first read that saw it so, until one sees it sold. An
// older sighting never overwrites a newer one. flagged: a binding took it,
// which its caller announces once committed (Announce).
func Flag(ctx context.Context, q *gen.Queries, merchantID, psp uuid.UUID, s Sighting) (flagged bool, err error) {
	if s.Price.Ref == "" {
		return false, nil
	}
	n, err := q.FlagBoundProviderRef(ctx, gen.FlagBoundProviderRefParams{MerchantID: merchantID, PspID: psp, Ref: s.Price.Ref, Retired: s.Price.Retired, SeenAt: s.At.UTC()})
	return n > 0, err
}

// Announce tells the process a committed Flag changed merchant's bindings:
// a price's Provider.Retired reads them.
func (c *Catalogs) Announce(merchant billing.MerchantID) {
	if c.Changed != nil {
		c.Changed(merchant)
	}
}

// MissingRetires reports whether the provider answering it has no such plan
// or price is evidence it is gone. Stripe's resource_missing is: the key was
// proven to be the PSP's account before it was armed. NMI's E_NOT_FOUND is
// not: it answers the same for a plan another account's key never held, so
// only a pull whose roster is plausible (Refresh) takes it as gone.
func MissingRetires(psp merchants.PSPScope) bool {
	d, ok := rails.Lookup(models.Rail(psp.Rail))
	return !ok || d.CatalogMissingRetires
}

// Read reads one plan or price of psp by id and flags its bindings with what
// it saw. found is false when the provider answers it has none; the price is
// then retired, and flagged so where MissingRetires.
func (c *Catalogs) Read(ctx context.Context, reader Reader, psp merchants.PSPScope, ref string) (Price, bool, error) {
	return c.read(ctx, reader, psp, ref, MissingRetires(psp))
}

func (c *Catalogs) read(ctx context.Context, reader Reader, psp merchants.PSPScope, ref string, missingRetires bool) (Price, bool, error) {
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
		if !missingRetires {
			return p, false, nil
		}
	}
	flagged, err := Flag(ctx, c.DB.Gen(ctx), mid.UUID(), psp.ID, Sighting{Price: p, At: at})
	if flagged {
		c.Announce(mid)
	}
	return p, found, err
}

// Refresh reads every plan or price a live provider price of psp binds and
// flags its binding. Its caller has read a plausible roster with the same
// key, so a plan the provider answers it has none of is gone. One that cannot
// be read is logged and left for the next read; it fails nothing.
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
	unread := apperr.NewTally("bound provider objects")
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
		if _, _, err := c.read(ctx, reader, psp, b.Ref, true); err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			unread.Add(b.Ref, err)
		}
	}
	return nil
}
