package pspimport

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/google/uuid"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/blocks"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/incidents"
	"github.com/open-rails/openrails/internal/jobargs"
	"github.com/open-rails/openrails/internal/modules/payments/rails"
)

// handOffPage is how many staged subscriptions a hand-off reads at a time.
const handOffPage = 500

// handOff gives what the import's review queue still holds to its orphans,
// in d's transaction: applied, failed or deleted, the import holds nothing
// (blocks.ImportHolds). Each live subscription it staged and could not land
// for a cause someone fixes is kept as an orphan of that cause, as it staged
// it: blocked on its unmapped plan, or linked to no customer; one whose cause
// no longer holds is converged. What a person left linked, or in conflict,
// stays the import's to apply or resolve. Nothing is read from the provider
// here. A plan-less rail's subscriptions (CCBill) wait for their price to be
// picked in the import.
func (im *Importer) handOff(ctx context.Context, d *db.DB, row gen.BillingImport) error {
	if !planned[railOf(row)] {
		return nil
	}
	q, psp, rail := d.Gen(ctx), pspOf(row), railOf(row)
	after := uuid.Nil
	for {
		page, err := q.ListPSPImportUnlandedSubscriptions(ctx, gen.ListPSPImportUnlandedSubscriptionsParams{MerchantID: row.MerchantID, ImportID: row.ID, AfterID: after, RowLimit: handOffPage})
		if err != nil {
			return err
		}
		for _, r := range page {
			if err := im.handOne(ctx, d, q, row, psp, rail, r); err != nil {
				return fmt.Errorf("hand off %s: %w", refOf(r), err)
			}
		}
		if len(page) < handOffPage {
			return nil
		}
		after = page[len(page)-1].ID
	}
}

func (im *Importer) handOne(ctx context.Context, d *db.DB, q *gen.Queries, row gen.BillingImport, psp uuid.UUID, rail string, r gen.BillingImportRecord) error {
	var data SubscriptionData
	if err := json.Unmarshal(r.Data, &data); err != nil {
		return err
	}
	ref, customer := refOf(r), deref(r.CustomerRef)
	if ref == "" || data.Plan == "" || data.Ended || data.Inferred {
		return nil
	}
	mapped, err := q.ProviderPriceMapped(ctx, gen.ProviderPriceMappedParams{MerchantID: row.MerchantID, PspID: psp, Ref: data.Plan})
	if err != nil {
		return err
	}
	o := blocks.Orphan{Kind: blocks.OrphanSubscription, Ref: rails.SubscriptionKey(rail, ref), Rail: rail,
		Facts: map[string]any{"subscription": ref, "price": data.Plan, "customer": customer, "import": row.ID}}
	if data.PlanTerms != nil {
		o.Facts["terms"] = data.PlanTerms
	}
	switch billing.PSPImportRecordState(r.State) {
	case billing.PSPImportBlocked, billing.PSPImportUnmatched:
	default:
		return nil
	}
	switch {
	case !mapped:
		o.Cause, o.Severity = blocks.PriceUnmapped(psp, data.Plan), string(incidents.High)
	case r.State == string(billing.PSPImportUnmatched) && customer != "":
		o.Cause = blocks.CustomerUnlinked(psp, customer)
	default:
		return nil
	}
	err = blocks.Keep(ctx, q, row.MerchantID, o)
	if !errors.Is(err, blocks.ErrCauseFixed) {
		return err
	}
	// Mapped and linked: converge lands it.
	err = jobargs.EnqueueWake(ctx, jobargs.WakeTx{DB: d}, jobargs.SubscriptionConvergeArgs{MerchantID: row.MerchantID, PSPID: psp, Rail: rail, SubscriptionReference: ref}, 0)
	if errors.Is(err, db.ErrNoRiverProducer) {
		return nil
	}
	return err
}
