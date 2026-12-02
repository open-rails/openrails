package money

import (
	"context"
	"time"

	identity "github.com/open-rails/openrails/internal/billingidentity"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/merchant"
)

// ExpireCreditLotsInTx settles the credit lots that lapsed by at. The balance
// writer takes the customer lock before rereading and posting each balance.
func (s *MoneyService) ExpireCreditLotsInTx(ctx context.Context, txDB *db.DB, customer identity.CustomerID, currency string, at time.Time) error {
	mid, err := merchant.Require(ctx)
	if err != nil {
		return err
	}
	svc := s.WithDatabase(txDB).at(instant(at))
	_, err = svc.creditLots(txDB.Gen(ctx), mid.UUID()).ExpireLapsed(ctx, customer.UUID(), currency)
	return err
}
