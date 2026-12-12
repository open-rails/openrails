package billingimport

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/modules/entitlements"
	"github.com/open-rails/openrails/internal/rails"
)

// TransactionIDNormalizer is optionally implemented by rails whose provider
// transaction IDs have a canonical spelling (such as CCBill stripping leading
// zeros).
type TransactionIDNormalizer interface {
	NormalizeTransactionID(id string) string
}

// providerTransactionID: NMI and CCBill issue digits-only transaction ids, so
// anything else (a host's synthetic id) is not the provider's record.
func providerTransactionID(rail, id string) bool {
	switch strings.ToLower(strings.TrimSpace(rail)) {
	case string(models.RailNMI), string(models.RailCCBill):
	default:
		return strings.TrimSpace(id) == id && id != ""
	}
	if id == "" || len(id) > 64 {
		return false
	}
	for _, r := range id {
		if r < '0' || r > '9' {
			return false
		}
	}
	return true
}

// purchases lands each one-off sale once per source id: the access its lines
// grant from when it was paid. Its payment is read from its provider by the
// transaction id it records; the book states no amount.
func (l *landing) purchases(ctx context.Context) error {
	if len(l.book.Purchases) == 0 {
		return nil
	}
	reads, err := l.readNames(ctx)
	if err != nil {
		return err
	}
	sources := make([]string, 0, len(l.book.Purchases))
	for _, p := range l.book.Purchases {
		sources = append(sources, p.SourceID)
	}
	records, err := l.recordsOf(ctx, recordPurchase, sources)
	if err != nil {
		return err
	}
	access := entitlements.NewAccess(l.q, l.merchant, func() time.Time { return l.now })
	seen := map[string]bool{}
	for idx, p := range l.book.Purchases {
		if reason := validSource(p.SourceID); reason != "" {
			return fmt.Errorf("%w: purchases[%d]: %s", ErrInvalidDeclaredInput, idx, reason)
		}
		psp, err := l.psps.resolve(p.PSP, string(p.Rail), "purchase "+p.SourceID)
		if err != nil {
			return err
		}
		code, why := billing.ImportReasonInvalid, ""
		switch {
		case seen[p.SourceID]:
			why = "source_id is repeated in the book"
		case p.Customer.IsZero():
			why = "customer is required"
		case !providerTransactionID(string(p.Rail), p.TransactionID):
			why = fmt.Sprintf("transaction_id %q is not a %s transaction id", p.TransactionID, p.Rail)
		case p.PaidAt.IsZero():
			why = "paid_at is required"
		case len(p.Lines) == 0:
			why = "a purchase has at least one line"
		}
		for _, line := range p.Lines {
			switch {
			case why != "":
			case line.Product.IsZero() || !reads.product(line.Product.UUID()):
				code, why = billing.ImportReasonUnknownProduct, "a line names no product of the merchant"
			case line.AccessEndsAt != nil && !line.AccessEndsAt.After(p.PaidAt):
				why = "a line's access_ends_at is not after paid_at"
			}
		}
		if why != "" {
			seen[p.SourceID] = true
			l.blocked(recordPurchase, p.SourceID, code, why)
			continue
		}
		seen[p.SourceID] = true
		ref := p.TransactionID
		if norm, ok := rails.As[TransactionIDNormalizer](l.rails, models.Rail(l.psps.byID[psp].Rail)); ok {
			ref = norm.NormalizeTransactionID(ref)
		}
		o := outcome{kind: recordPurchase, source: p.SourceID, psp: psp, providerRef: ref, customer: p.Customer.UUID(), state: stateLanded}
		if rec, ok := records[p.SourceID]; ok && rec.ObjectID != nil {
			o.object = *rec.ObjectID
			for _, line := range p.Lines {
				grant, err := l.q.GetProductAccessByIdempotencyKey(ctx, gen.GetProductAccessByIdempotencyKeyParams{
					MerchantID: l.merchant, IdempotencyKey: grantKey(p.SourceID, line.Product.UUID()),
				})
				missing := errors.Is(err, pgx.ErrNoRows)
				if err != nil && !missing {
					return fmt.Errorf("read purchase %s grant: %w", p.SourceID, err)
				}
				end, requested := line.AccessEndsAt, grant.RequestedEndsAt
				if missing || (end == nil) != (requested == nil) || (end != nil && !end.UTC().Truncate(time.Microsecond).Equal(*requested)) {
					o.reason = reason(billing.ImportReasonTermsKept, "a landed purchase keeps the lines it landed with")
				}
			}
			l.skipped(o)
			continue
		}
		paid := p.PaidAt.UTC().Truncate(time.Microsecond)
		for i, line := range p.Lines {
			var end *time.Time
			if line.AccessEndsAt != nil {
				at := line.AccessEndsAt.UTC().Truncate(time.Microsecond)
				end = &at
			}
			g, _, err := access.GrantProduct(ctx, p.Customer.UUID(), line.Product.UUID(), grantKey(p.SourceID, line.Product.UUID()), paid, end, "import", models.GrantReasonImport, nil)
			if err != nil {
				return fmt.Errorf("grant purchase %s: %w", p.SourceID, err)
			}
			if i == 0 {
				o.object = g.ID
			}
		}
		l.imported(o)
	}
	return nil
}
