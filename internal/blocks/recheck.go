package blocks

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/incidents"
	"github.com/open-rails/openrails/internal/merchant"
)

// PlaceOrphans releases each open orphan cause that no longer holds: a fix
// and a keep that raced past each other. It also prunes no-money-movement
// kept NMI transaction items on unlinked vaults and downgrades transaction-only
// unlinked-vault incidents to background low severity so historical backfill
// cannot drown out actionable incidents. Its cost is the open causes. A cause
// whose truth cannot be read stays: no evidence, no release.
func PlaceOrphans(ctx context.Context, d *db.DB) error {
	var errs []error
	if err := pruneUnlinkedNoMoneyTransactions(ctx, d); err != nil {
		errs = append(errs, err)
	}
	if err := reclassifyTransactionOnlyUnlinkedOrphans(ctx, d); err != nil {
		errs = append(errs, err)
	}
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
				if err != nil {
					return err
				}
				if in && cause.Kind() == KindCustomerUnlinked {
					if psp, ok := cause.PSP(); ok {
						linked, lerr := linkCustomerFromProviderSchedules(ctx, q, f.MerchantID, psp, cause.Ref())
						if lerr != nil {
							return lerr
						}
						if linked {
							in = false
						}
					}
				}
				if in {
					return nil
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

// pruneUnlinkedNoMoneyTransactions clears open NMI kept transaction items on
// unlinked vaults whose stored transaction moved no money (e.g. declined sales),
// resolving any incident left with no open items.
func pruneUnlinkedNoMoneyTransactions(ctx context.Context, d *db.DB) error {
	var errs []error
	afterIncident := uuid.Nil
	afterKey := ""
	for {
		page, err := d.GenDirectory().ListUnlinkedNoMoneyTransactionOrphans(ctx, gen.ListUnlinkedNoMoneyTransactionOrphansParams{
			AfterIncidentID: afterIncident, AfterKey: afterKey, RowLimit: pruneItemsPage,
		})
		if err != nil {
			return errors.Join(append(errs, fmt.Errorf("list no-money orphan transactions: %w", err))...)
		}
		if len(page) == 0 {
			return errors.Join(errs...)
		}
		byMerchant := map[uuid.UUID][]gen.BillingIncidentItem{}
		var order []uuid.UUID
		for _, r := range page {
			if r.MerchantID == nil {
				continue
			}
			mid := *r.MerchantID
			if _, seen := byMerchant[mid]; !seen {
				order = append(order, mid)
			}
			byMerchant[mid] = append(byMerchant[mid], r)
		}
		for _, mid := range order {
			items := byMerchant[mid]
			err := d.MerchantTx(merchant.WithID(ctx, billing.MerchantID(mid)), func(ctx context.Context, tx pgx.Tx) error {
				q := d.NewWithPgxTx(tx).Gen(ctx)
				if _, err := incidents.ClearItems(ctx, q, mid, items); err != nil {
					return err
				}
				for _, r := range items {
					if err := q.RedactKeptFacts(ctx, gen.RedactKeptFactsParams{IncidentID: r.IncidentID, Key: r.Key}); err != nil {
						return err
					}
				}
				return nil
			})
			if err != nil {
				errs = append(errs, fmt.Errorf("merchant %s prune no-money orphan transactions: %w", mid, err))
			}
		}
		if len(page) < pruneItemsPage {
			return errors.Join(errs...)
		}
		last := page[len(page)-1]
		afterIncident, afterKey = last.IncidentID, last.Key
	}
}

// reclassifyTransactionOnlyUnlinkedOrphans downgrades open customer.unlinked
// orphan.unplaced incidents that hold only kept transaction items (no live
// subscription, price, event, or placement_error) to low severity and
// needs_person = false.
func reclassifyTransactionOnlyUnlinkedOrphans(ctx context.Context, d *db.DB) error {
	var errs []error
	after := uuid.Nil
	for {
		page, err := d.GenDirectory().ListHighTransactionOnlyUnlinkedOrphans(ctx, gen.ListHighTransactionOnlyUnlinkedOrphansParams{
			AfterID: after, RowLimit: incidentsPage,
		})
		if err != nil {
			return errors.Join(append(errs, fmt.Errorf("list transaction-only unlinked orphans: %w", err))...)
		}
		if len(page) == 0 {
			return errors.Join(errs...)
		}
		byMerchant := map[uuid.UUID][]uuid.UUID{}
		var order []uuid.UUID
		for _, row := range page {
			if _, seen := byMerchant[row.MerchantID]; !seen {
				order = append(order, row.MerchantID)
			}
			byMerchant[row.MerchantID] = append(byMerchant[row.MerchantID], row.ID)
		}
		for _, mid := range order {
			ids := byMerchant[mid]
			err := d.MerchantTx(merchant.WithID(ctx, billing.MerchantID(mid)), func(ctx context.Context, tx pgx.Tx) error {
				_, err := incidents.DowngradeBackgroundOrphans(ctx, d.NewWithPgxTx(tx).Gen(ctx), mid, ids)
				return err
			})
			if err != nil {
				errs = append(errs, fmt.Errorf("merchant %s downgrade transaction-only unlinked orphans: %w", mid, err))
			}
		}
		if len(page) < incidentsPage {
			return errors.Join(errs...)
		}
		after = page[len(page)-1].ID
	}
}

// incidentsPage is one page of the open cause incidents.
const (
	incidentsPage  = 200
	pruneItemsPage = 500
)

// linkCustomerFromProviderSchedules resolves an unlinked provider customer
// reference (e.g. an NMI vault) when billing.provider_schedules.remote_customer_ref
// uniquely maps via billing.subscriptions to a single non-deleted customer_id.
// When found, it claims billing.psp_customers if the customer has no primary
// vault on the PSP yet; when the customer already holds a different primary
// remote_customer_ref in billing.psp_customers (multi-vault customer), the
// secondary vault still resolves so OrphanPlaceWorker can place its kept facts
// via ListPSPVaultCustomers without violating psp_customers's 1:1 unique key.
func linkCustomerFromProviderSchedules(ctx context.Context, q *gen.Queries, merchantID, pspID uuid.UUID, ref string) (bool, error) {
	customerID, err := q.ResolveProviderScheduleVaultCustomer(ctx, gen.ResolveProviderScheduleVaultCustomerParams{
		MerchantID: merchantID,
		PspID:      pspID,
		Ref:        ref,
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("lookup provider schedule customer for %s: %w", ref, err)
	}
	claimed, err := q.ClaimPSPCustomer(ctx, gen.ClaimPSPCustomerParams{
		MerchantID:        merchantID,
		CustomerID:        customerID,
		PspID:             pspID,
		RemoteCustomerRef: ref,
		At:                time.Now().UTC(),
	})
	if err != nil {
		return false, fmt.Errorf("claim psp customer %s -> %s: %w", ref, customerID, err)
	}
	if claimed > 0 {
		return true, nil
	}
	if _, err := q.GetPSPCustomerRef(ctx, gen.GetPSPCustomerRefParams{
		MerchantID: merchantID,
		CustomerID: customerID,
		PspID:      pspID,
	}); err == nil {
		return true, nil
	} else if !errors.Is(err, pgx.ErrNoRows) {
		return false, fmt.Errorf("lookup primary psp customer ref for %s: %w", customerID, err)
	}
	return false, nil
}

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
		if err != nil || linked {
			return err != nil || !linked, err
		}
		cid, rerr := q.ResolveProviderScheduleVaultCustomer(ctx, gen.ResolveProviderScheduleVaultCustomerParams{
			MerchantID: mid, PspID: psp, Ref: cause.ref(),
		})
		if errors.Is(rerr, pgx.ErrNoRows) {
			return true, nil
		}
		if rerr != nil {
			return true, rerr
		}
		if _, gerr := q.GetPSPCustomerRef(ctx, gen.GetPSPCustomerRefParams{
			MerchantID: mid, CustomerID: cid, PspID: psp,
		}); gerr == nil {
			return false, nil
		} else if !errors.Is(gerr, pgx.ErrNoRows) {
			return true, gerr
		}
		return true, nil
	case KindChargeUnknown:
		known, err := q.ProviderChargeKnown(ctx, gen.ProviderChargeKnownParams{MerchantID: mid, PspID: psp, Ref: cause.ref()})
		return err != nil || !known, err
	case KindSubscriptionUnknown:
		known, err := q.ProviderSubscriptionKnown(ctx, gen.ProviderSubscriptionKnownParams{MerchantID: mid, PspID: psp, Ref: cause.ref()})
		return err != nil || !known, err
	}
	return true, nil
}
