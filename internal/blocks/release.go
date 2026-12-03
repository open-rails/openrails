package blocks

import (
	"context"
	"fmt"

	"github.com/google/uuid"

	"github.com/open-rails/openrails/internal/db/gen"
)

// ReleaseOrphans is the fix of an orphan cause (a price mapped, a customer
// linked), in the transaction q runs in: when its incident holds orphans to
// place they are placed again (openrails.orphans_place), and the incident
// closes with the last one placed. It takes no lock: a fix and a keep racing
// past each other are caught by PlaceOrphans. A price mapped also returns the
// import records blocked on it to their import's review.
func ReleaseOrphans(ctx context.Context, q *gen.Queries, merchantID uuid.UUID, cause Cause) error {
	psp, ok := cause.PSP()
	if !ok {
		return fmt.Errorf("release %s: no orphan cause", cause)
	}
	if cause.Kind() == KindPriceUnmapped {
		if _, err := q.UnblockImportRecordsOfPlan(ctx, gen.UnblockImportRecordsOfPlanParams{MerchantID: merchantID, PspID: psp, Plan: cause.ref(),
			Reason: UnmappedPlanReason(cause.ref())}); err != nil {
			return fmt.Errorf("release %s: import records: %w", cause, err)
		}
	}
	placeable, err := q.CausePlaceable(ctx, gen.CausePlaceableParams{MerchantID: merchantID, Type: cause.IncidentType(), PspID: psp, Cause: string(cause)})
	if err != nil || !placeable {
		return err
	}
	return queuePlace(ctx, q, merchantID, cause, 0)
}

// UnmappedPlanReason is why an import could not land a subscription whose
// plan no price maps; mapping the plan clears exactly this.
func UnmappedPlanReason(plan string) string {
	return fmt.Sprintf("plan %q is unmapped: map it, then link and apply again", plan)
}
