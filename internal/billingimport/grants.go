package billingimport

import (
	"context"
	"fmt"
	"time"

	"github.com/google/uuid"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/modules/grants"
)

// grants lands each comp by its source id, from its start (else the book's
// as_of) to its end. A later book's window replaces it from now: the earlier
// grant is superseded and the new window granted from now, or, for a window
// that has ended by now, revoked. Naming only a source id and an end ends a
// comp an earlier book landed.
func (l *landing) grants(ctx context.Context) error {
	if len(l.book.AdminGrants) == 0 {
		return nil
	}
	reads, err := l.readNames(ctx)
	if err != nil {
		return err
	}
	sources := make([]string, 0, len(l.book.AdminGrants))
	for _, g := range l.book.AdminGrants {
		sources = append(sources, g.SourceID)
	}
	records, err := l.recordsOf(ctx, recordGrant, sources)
	if err != nil {
		return err
	}
	ledger := grants.New(l.q, l.merchant)
	seen := map[string]bool{}
	for _, g := range l.book.AdminGrants {
		if why := validSource(g.SourceID); why != "" {
			return fmt.Errorf("%w: admin_grants: %s", ErrInvalidDeclaredInput, why)
		}
		if seen[g.SourceID] {
			l.blocked(recordGrant, g.SourceID, billing.ImportReasonInvalid, "source_id is repeated in the book")
			continue
		}
		seen[g.SourceID] = true
		endOnly := g.Customer.IsZero() && g.Product.IsZero()
		var held *gen.BillingGrant
		if rec, ok := records[g.SourceID]; ok && rec.ObjectID != nil {
			current, err := l.q.GetGrant(ctx, gen.GetGrantParams{MerchantID: l.merchant, ID: *rec.ObjectID})
			if err != nil {
				return fmt.Errorf("read comp %s: %w", g.SourceID, err)
			}
			held = &current
		}
		switch {
		case endOnly && g.EndsAt == nil:
			l.blocked(recordGrant, g.SourceID, billing.ImportReasonInvalid, "name the comp's customer and product, or only its end")
			continue
		case endOnly && held == nil:
			// Nothing to end: no book landed this comp.
			l.res.Skipped = append(l.res.Skipped, g.SourceID)
			continue
		case endOnly:
			g.Customer, g.Product = billing.CustomerID(held.CustomerID), billing.ProductID(derefUUID(held.ProductID))
			if held.StartsAt != nil {
				g.StartsAt = *held.StartsAt
			}
		case g.Customer.IsZero() || g.Product.IsZero():
			l.blocked(recordGrant, g.SourceID, billing.ImportReasonInvalid, "customer and product are required")
			continue
		case !reads.product(g.Product.UUID()):
			l.blocked(recordGrant, g.SourceID, billing.ImportReasonUnknownProduct, "product not found")
			continue
		case held != nil && (held.CustomerID != g.Customer.UUID() || held.ProductID == nil || *held.ProductID != g.Product.UUID()):
			l.blocked(recordGrant, g.SourceID, billing.ImportReasonSourceMoved, "a comp's source_id cannot change its customer or product")
			continue
		}
		start := l.book.AsOf.UTC().Truncate(time.Microsecond)
		if !g.StartsAt.IsZero() {
			start = g.StartsAt.UTC().Truncate(time.Microsecond)
		}
		var end *time.Time
		if g.EndsAt != nil {
			at := g.EndsAt.UTC().Truncate(time.Microsecond)
			end = &at
		}
		empty := end != nil && !end.After(start)
		o := outcome{kind: recordGrant, source: g.SourceID, customer: g.Customer.UUID(), state: stateLanded}
		switch {
		case held == nil && empty:
			// A window that ends by its start grants nothing.
			l.res.Skipped = append(l.res.Skipped, g.SourceID)
			continue
		case held == nil:
			granted, _, err := ledger.GrantProduct(ctx, g.Customer.UUID(), g.Product.UUID(), compKey(g.SourceID, start, end), start, end, "import", grants.ReasonImport, nil)
			if err != nil {
				return fmt.Errorf("grant comp %s: %w", g.SourceID, err)
			}
			o.object = granted.ID
			l.imported(o)
			continue
		case held.SourceID != nil && *held.SourceID == compKey(g.SourceID, start, end):
			o.object = held.ID
			l.skipped(o)
			continue
		}
		terminated, err := l.q.IsGrantTerminated(ctx, gen.IsGrantTerminatedParams{MerchantID: l.merchant, GrantID: held.ID})
		if err != nil {
			return err
		}
		// A changed window applies from now: access already past stays as
		// the earlier window gave it.
		from := start
		if l.now.After(from) {
			from = l.now.UTC().Truncate(time.Microsecond)
		}
		o.object = held.ID
		if end != nil && !end.After(from) {
			if terminated {
				l.skipped(o)
				continue
			}
			if _, err := ledger.RevokeAsOf(ctx, held.ID, "import window ended", "import", l.now); err != nil {
				return fmt.Errorf("end comp %s: %w", g.SourceID, err)
			}
			if err := ledger.MaterializeGrant(ctx, *held); err != nil {
				return err
			}
			l.updated(o)
			continue
		}
		if !terminated {
			if _, err := ledger.SupersedeAsOf(ctx, held.ID, "import window changed", "import", l.now); err != nil {
				return fmt.Errorf("replace comp %s: %w", g.SourceID, err)
			}
		}
		// Keyed by the window the book declared, so its replay is a skip.
		granted, _, err := ledger.GrantProduct(ctx, g.Customer.UUID(), g.Product.UUID(), compKey(g.SourceID, start, end), from, end, "import", grants.ReasonImport, nil)
		if err != nil {
			return fmt.Errorf("grant comp %s: %w", g.SourceID, err)
		}
		o.object = granted.ID
		l.updated(o)
	}
	return nil
}

// compKey keys one window of a comp: a changed window is another grant.
func compKey(source string, start time.Time, end *time.Time) string {
	key := fmt.Sprintf("import:comp:%s:%d", source, start.UnixMicro())
	if end != nil {
		key += fmt.Sprintf(":%d", end.UnixMicro())
	}
	return key
}

// grantKey keys a purchase line's grant.
func grantKey(source string, product uuid.UUID) string {
	return "import:purchase:" + source + ":" + product.String()
}

func derefUUID(id *uuid.UUID) uuid.UUID {
	if id == nil {
		return uuid.Nil
	}
	return *id
}
