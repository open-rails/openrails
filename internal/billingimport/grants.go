package billingimport

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/modules/entitlements"
)

const maxImportGrantNote = 1000

// grants lands each comp by its source id, from its start (else the book's
// as_of, or the held comp's start when re-declared live without one) to its
// end. A later book's window replaces it from now: the earlier window (and any
// remainder a paid pass moved) ends now and the new one is granted from now,
// or, for a window that has ended by now, none is and the comp's record is
// ended. Naming only a source id and an end ends a comp an earlier book landed.
// The window a comp holds, declared again, lands nothing, whatever ended its
// access since; once a book ended the comp, a window declared again is granted
// from now.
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
	access := entitlements.NewAccess(l.q, l.merchant, func() time.Time { return l.now })
	seen := map[string]bool{}
	for i, g := range l.book.AdminGrants {
		if why := validSource(g.SourceID); why != "" {
			return fmt.Errorf("%w: admin_grants[%d]: %s", ErrInvalidDeclaredInput, i, why)
		}
		if seen[g.SourceID] {
			l.blocked(recordGrant, g.SourceID, billing.ImportReasonInvalid, "source_id is repeated in the book")
			continue
		}
		seen[g.SourceID] = true
		endOnly := g.Customer.IsZero() && g.Product.IsZero()
		var held *gen.BillingProductAccess
		var heldWindow compWindow
		heldEnded := false
		if rec, ok := records[g.SourceID]; ok && rec.ObjectID != nil {
			current, err := l.q.GetProductAccessRecord(ctx, gen.GetProductAccessRecordParams{MerchantID: l.merchant, ID: *rec.ObjectID})
			if err != nil {
				return fmt.Errorf("read comp %s: %w", g.SourceID, err)
			}
			if heldWindow, ok = parseCompKey(g.SourceID, current.SourceID); !ok {
				return fmt.Errorf("comp %s: window %s is not keyed as its comp", g.SourceID, current.ID)
			}
			held, heldEnded = &current, rec.State == stateEnded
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
			g.Customer, g.Product = billing.CustomerID(held.CustomerID), billing.ProductID(held.ProductID)
			g.StartsAt = heldWindow.start
		case g.Customer.IsZero() || g.Product.IsZero():
			l.blocked(recordGrant, g.SourceID, billing.ImportReasonInvalid, "customer and product are required")
			continue
		case !reads.product(g.Product.UUID()):
			l.blocked(recordGrant, g.SourceID, billing.ImportReasonUnknownProduct, "product not found")
			continue
		case held != nil && (held.CustomerID != g.Customer.UUID() || held.ProductID != g.Product.UUID()):
			l.blocked(recordGrant, g.SourceID, billing.ImportReasonSourceMoved, "a comp's source_id cannot change its customer or product")
			continue
		}
		var note *string
		if trimmed := strings.TrimSpace(g.Note); trimmed != "" {
			if utf8.RuneCountInString(trimmed) > maxImportGrantNote {
				return fmt.Errorf("%w: admin_grants[%d]: note must be at most %d characters", ErrInvalidDeclaredInput, i, maxImportGrantNote)
			}
			note = &trimmed
		}
		window := compWindow{start: l.book.AsOf.UTC().Truncate(time.Microsecond)}
		switch {
		case !g.StartsAt.IsZero():
			window.start = g.StartsAt.UTC().Truncate(time.Microsecond)
		case held != nil && !heldEnded:
			window.start = heldWindow.start
		}
		if g.EndsAt != nil {
			at := g.EndsAt.UTC().Truncate(time.Microsecond)
			window.end = &at
		}
		start, end := window.start, window.end
		empty := end != nil && !end.After(start)
		o := outcome{kind: recordGrant, source: g.SourceID, customer: g.Customer.UUID(), state: stateLanded}
		switch {
		case held == nil && empty:
			// A window that ends by its start grants nothing.
			l.res.Skipped = append(l.res.Skipped, g.SourceID)
			continue
		case held == nil:
			granted, _, err := access.GrantProduct(ctx, g.Customer.UUID(), g.Product.UUID(), window.key(g.SourceID), start, end, "import", models.GrantReasonImport, note)
			if err != nil {
				return fmt.Errorf("grant comp %s: %w", g.SourceID, err)
			}
			o.object = granted.ID
			l.imported(o)
			continue
		case !heldEnded && window.same(heldWindow):
			o.object = held.ID
			if !endOnly && !sameStringPtr(note, held.Note) {
				if err := l.q.UpdateProductAccessNote(ctx, gen.UpdateProductAccessNoteParams{
					MerchantID: l.merchant,
					ID:         held.ID,
					Note:       note,
					Now:        l.now,
				}); err != nil {
					return fmt.Errorf("update comp note %s: %w", g.SourceID, err)
				}
				l.updated(o)
				continue
			}
			l.skipped(o)
			continue
		}
		// A changed window applies from now: access already past stays as
		// the earlier window gave it.
		from := start
		if l.now.After(from) {
			from = l.now
		}
		o.object = held.ID
		bounded, err := access.Bound(ctx, held.ID, l.now)
		if err != nil {
			return fmt.Errorf("end comp %s: %w", g.SourceID, err)
		}
		if end != nil && !end.After(from) {
			o.state = stateEnded
			if !bounded {
				l.skipped(o)
				continue
			}
			l.updated(o)
			continue
		}
		// The comp's next grant: its key is the comp's own, never one an
		// earlier grant holds.
		nextNote := note
		if endOnly && nextNote == nil {
			nextNote = held.Note
		}
		window.n = heldWindow.n + 1
		granted, _, err := access.GrantProduct(ctx, g.Customer.UUID(), g.Product.UUID(), window.key(g.SourceID), from, end, "import", models.GrantReasonImport, nextNote)
		if err != nil {
			return fmt.Errorf("grant comp %s: %w", g.SourceID, err)
		}
		o.object = granted.ID
		l.updated(o)
	}
	return nil
}

func sameStringPtr(a, b *string) bool {
	if a == nil || b == nil {
		return a == b
	}
	return *a == *b
}

// compWindow is a comp's declared window, landed as its grant n (from 0).
type compWindow struct {
	start time.Time
	end   *time.Time
	n     int
}

// same reports whether w and v declare one window.
func (w compWindow) same(v compWindow) bool {
	if w.end == nil || v.end == nil {
		return w.end == v.end && w.start.Equal(v.start)
	}
	return w.start.Equal(v.start) && w.end.Equal(*v.end)
}

// sourceDigest hashes an import source id into a fixed-length hex token so
// product_access.source_id always stays well within its 255-byte limit.
func sourceDigest(source string) string {
	sum := sha256.Sum256([]byte(source))
	return hex.EncodeToString(sum[:])
}

// key keys grant n of the comp source: its window, and n from the second
// grant on, so a window declared again after its grant ended is granted again.
func (w compWindow) key(source string) string {
	key := fmt.Sprintf("import:comp:%s:%d", sourceDigest(source), w.start.UnixMicro())
	if w.end != nil {
		key += fmt.Sprintf(":%d", w.end.UnixMicro())
	}
	if w.n > 0 {
		key += fmt.Sprintf("#%d", w.n)
	}
	return key
}

// parseCompKey reads back the window and grant number a comp's key names.
func parseCompKey(source, key string) (compWindow, bool) {
	var w compWindow
	rest, ok := strings.CutPrefix(key, "import:comp:"+sourceDigest(source)+":")
	if !ok {
		return w, false
	}
	if body, n, numbered := strings.Cut(rest, "#"); numbered {
		count, err := strconv.Atoi(n)
		if err != nil || count < 1 {
			return w, false
		}
		rest, w.n = body, count
	}
	startText, endText, bounded := strings.Cut(rest, ":")
	start, err := strconv.ParseInt(startText, 10, 64)
	if err != nil {
		return w, false
	}
	w.start = time.UnixMicro(start).UTC()
	if bounded {
		end, err := strconv.ParseInt(endText, 10, 64)
		if err != nil {
			return w, false
		}
		at := time.UnixMicro(end).UTC()
		w.end = &at
	}
	return w, true
}

// grantKey keys a purchase line's grant; the imported_purchase SQL fragment
// knows a purchase by its prefix.
func grantKey(source string, product uuid.UUID) string {
	return "import:purchase:" + sourceDigest(source) + ":" + product.String()
}

func derefUUID(id *uuid.UUID) uuid.UUID {
	if id == nil {
		return uuid.Nil
	}
	return *id
}
