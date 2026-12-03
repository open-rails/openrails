package blocks

import (
	"context"
	"errors"
	"fmt"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/merchant"
)

// PlaceOrphans releases each open orphan cause that no longer holds: a fix
// and a keep that raced past each other. Its cost is the open causes. A
// cause whose truth cannot be read stays: no evidence, no release.
func PlaceOrphans(ctx context.Context, d *db.DB) error {
	var errs []error
	after := uuid.Nil
	for {
		page, err := d.GenDirectory().ListOpenCauseIncidents(ctx, gen.ListOpenCauseIncidentsParams{Types: OrphanIncidentTypes(), AfterID: after, RowLimit: incidentsPage})
		if err != nil {
			return errors.Join(append(errs, fmt.Errorf("open orphan causes: %w", err))...)
		}
		for _, f := range page {
			cause, err := Parse(f.Subject)
			if err != nil {
				errs = append(errs, err)
				continue
			}
			err = d.MerchantTx(merchant.WithID(ctx, billing.MerchantID(f.MerchantID)), func(ctx context.Context, tx pgx.Tx) error {
				q := d.NewWithPgxTx(tx).Gen(ctx)
				in, err := InForce(ctx, q, f.MerchantID, cause)
				if err != nil || in {
					return err
				}
				return ReleaseOrphans(ctx, q, f.MerchantID, cause)
			})
			if err != nil {
				errs = append(errs, fmt.Errorf("merchant %s orphans of %s: %w", f.MerchantID, cause, err))
			}
		}
		if len(page) < incidentsPage {
			return errors.Join(errs...)
		}
		after = page[len(page)-1].ID
	}
}

// incidentsPage is one page of the open cause incidents.
const incidentsPage = 200

// InForce reports whether cause still keeps the merchant's orphans unplaced,
// read where its truth lives.
func InForce(ctx context.Context, q *gen.Queries, mid uuid.UUID, cause Cause) (bool, error) {
	psp, _ := cause.PSP()
	switch cause.Kind() {
	case KindPriceUnmapped:
		mapped, err := q.ProviderPriceMapped(ctx, gen.ProviderPriceMappedParams{MerchantID: mid, PspID: psp, Ref: cause.ref()})
		return err != nil || !mapped, err
	case KindCustomerUnlinked:
		linked, err := q.ProviderCustomerLinked(ctx, gen.ProviderCustomerLinkedParams{MerchantID: mid, PspID: psp, Ref: cause.ref()})
		return err != nil || !linked, err
	case KindChargeUnknown:
		known, err := q.ProviderChargeKnown(ctx, gen.ProviderChargeKnownParams{MerchantID: mid, PspID: psp, Ref: cause.ref()})
		return err != nil || !known, err
	case KindSubscriptionUnknown:
		known, err := q.ProviderSubscriptionKnown(ctx, gen.ProviderSubscriptionKnownParams{MerchantID: mid, PspID: psp, Ref: cause.ref()})
		return err != nil || !known, err
	}
	return true, nil
}
