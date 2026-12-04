package ledger

import (
	"context"
	"fmt"
	"net/http"

	"github.com/google/uuid"
	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/catalogrules"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/shared/apperr"
)

func CheckCatalogMeterAllowanceCounts(ctx context.Context, q *gen.Queries, merchantID uuid.UUID, meter catalogrules.Meter) error {
	if catalogrules.BillingSupported(meter.Aggregation) {
		return nil
	}
	counted, err := q.ListCatalogAllowancesUsingMeters(ctx, gen.ListCatalogAllowancesUsingMetersParams{MerchantID: merchantID, MeterKeys: []string{meter.Key}})
	if err != nil {
		return err
	}
	if len(counted) > 0 {
		return apperr.New(http.StatusConflict, billing.CodeMeterInUse, fmt.Sprintf("allowance %q counts meter %q; its aggregation must remain sum or count", counted[0], meter.Key))
	}
	return nil
}
