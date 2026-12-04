package webhooks

import (
	"context"
	"fmt"

	"github.com/google/uuid"

	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/rails"
)

// AttachNMIChargeback books an unmatched case against the charge the operator
// identified and ends what it bought, as a matched provider notice does.
func (d *WebhookDispatcher) AttachNMIChargeback(ctx context.Context, disputeID uuid.UUID, paymentID uuid.UUID, actor, reason string) error {
	attacher, ok := rails.As[rails.ChargebackAttacher](d.Rails, models.RailNMI)
	if !ok {
		return fmt.Errorf("nmi chargeback attacher is not wired")
	}
	return attacher.AttachChargeback(ctx, d, disputeID, paymentID, actor, reason)
}
