// Package catalogrev writes what a catalog write changes beside its rows: the
// merchant's catalog revision, once per transaction, a new price version's
// identity, and a product's tier group on its subscriptions. Every writer of
// the catalog tables calls it in its transaction.
package catalogrev

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/subscriptionlog"
)

// Authored advances the merchant's catalog revision for a catalog write, once
// per transaction, unless the transaction is the merchant's catalog batch (an
// application or a restore sets the revision itself). A writer that did not
// lock the merchant first may hold a catalog row already: rather than wait
// behind a merchant-first transaction holding it, it is refused with a
// retryable serialization failure.
func Authored(ctx context.Context, q *gen.Queries, merchantID uuid.UUID) error {
	settled, err := q.CatalogRevisionSettled(ctx, merchantID.String())
	if err != nil || settled {
		return err
	}
	if err := q.LockMerchantCatalogNowait(ctx, merchantID); err != nil {
		var pgErr *pgconn.PgError
		if errors.As(err, &pgErr) && pgErr.Code == "55P03" {
			return &pgconn.PgError{Severity: "ERROR", Code: "40001", Message: "concurrent catalog authoring; retry the transaction"}
		}
		return err
	}
	return q.AdvanceAuthoredCatalogRevision(ctx, merchantID)
}

// Write runs write, a statement changing catalog rows that answers how many
// it changed, and advances the merchant's catalog revision when it changed
// any, in one transaction.
func Write(ctx context.Context, q *gen.Queries, merchantID uuid.UUID, write func(q *gen.Queries) (int64, error)) (n int64, err error) {
	err = db.Atomic(ctx, q, func(q *gen.Queries) error {
		if n, err = write(q); err != nil || n == 0 {
			return err
		}
		return Authored(ctx, q, merchantID)
	})
	return n, err
}

// PriceIdentity is a new price version's revision, one past its key's last,
// and its public id: product key, price key and version, each escaped. ok is
// false when the product does not exist.
func PriceIdentity(ctx context.Context, q *gen.Queries, merchantID, productID uuid.UUID, key string) (revision int64, publicID string, ok bool, err error) {
	basis, err := q.GetPriceIdentityBasis(ctx, gen.GetPriceIdentityBasisParams{MerchantID: merchantID, ProductID: productID, Key: key})
	if errors.Is(err, pgx.ErrNoRows) {
		return 0, "", false, nil
	}
	if err != nil {
		return 0, "", false, err
	}
	return basis.Revision, PriceID(basis.ProductKey, key, basis.Revision), true, nil
}

// PriceID is the public id of a price at revision: its product's key, its key
// and its version, one past the revision.
func PriceID(productKey, key string, revision int64) string {
	return EscapeKey(productKey) + ":" + EscapeKey(key) + ":v" + strconv.FormatInt(revision+1, 10)
}

// EscapeKey percent-encodes every byte of key but A-Z, a-z, 0-9, '-', '.',
// '_' and '~', in uppercase hex.
func EscapeKey(key string) string {
	var b strings.Builder
	for i := 0; i < len(key); i++ {
		c := key[i]
		if 'A' <= c && c <= 'Z' || 'a' <= c && c <= 'z' || '0' <= c && c <= '9' || c == '-' || c == '.' || c == '_' || c == '~' {
			b.WriteByte(c)
			continue
		}
		fmt.Fprintf(&b, "%%%02X", c)
	}
	return b.String()
}

// TierGroupMoved checks and applies a product's tier group moving, in the
// transaction that wrote it while it holds the product's row: refused while a
// live subscription of the product has a plan change in flight, else every
// subscription of the product takes the new group.
func TierGroupMoved(ctx context.Context, q *gen.Queries, merchantID, productID uuid.UUID, group *string) error {
	blocked, err := q.ProductTierGroupBlocked(ctx, gen.ProductTierGroupBlockedParams{MerchantID: merchantID, ProductID: productID})
	if err != nil {
		return err
	}
	if blocked {
		return ErrTierGroupInFlight
	}
	ids, err := q.ListProductSubscriptionIDs(ctx, gen.ListProductSubscriptionIDsParams{MerchantID: merchantID, ProductID: productID})
	if err != nil {
		return err
	}
	if len(ids) > 0 {
		if _, err = subscriptionlog.Write(ctx, q, merchantID, ids, subscriptionlog.By(ctx, ""), func(q *gen.Queries) ([]gen.BillingSubscription, error) {
			return q.SetSubscriptionsTierGroup(ctx, gen.SetSubscriptionsTierGroupParams{MerchantID: merchantID, ProductID: productID, Ids: ids, TierGroup: group})
		}); err != nil {
			return err
		}
	}
	return q.SetSubscriptionItemsTierGroup(ctx, gen.SetSubscriptionItemsTierGroupParams{MerchantID: merchantID, ProductID: productID, TierGroup: group})
}

// ErrTierGroupInFlight refuses moving the tier group of a product a live
// subscription of which has a plan change in flight.
var ErrTierGroupInFlight = errors.New("product tier group cannot change while a live subscription has a plan change in flight")
