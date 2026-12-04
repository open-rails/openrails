package checkout

import (
	"context"

	"github.com/google/uuid"
	"github.com/jonboulle/clockwork"

	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/intents"
	"github.com/open-rails/openrails/internal/modules/ledger"
)

func init() { ledger.RefundOverpaid = intents.RefundOverpayment }

// refundOverpaid returns to the payer, in d's transaction, what a usage
// invoice payment brought beyond what was due: refunded through its rail,
// recorded for staff where no rail can refund it, never credit. What the
// rail's minor unit cannot express stays as the charge's rounding.
func refundOverpaid(ctx context.Context, d *db.DB, paymentID uuid.UUID, excess int64, clock clockwork.Clock) error {
	return intents.RefundOverpayment(ctx, d, paymentID, paymentID, excess, clock)
}
