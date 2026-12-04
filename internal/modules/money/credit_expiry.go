package money

import (
	"context"
	"time"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/merchant"
)

// ExpireWalletGrantsInTx settles the wallet grants that lapsed by at. The balance
// writer takes the customer lock before rereading and posting each balance.
func (s *MoneyService) ExpireWalletGrantsInTx(ctx context.Context, txDB *db.DB, customer billing.CustomerID, currency string, at time.Time) error {
	mid, err := merchant.Require(ctx)
	if err != nil {
		return err
	}
	svc := s.WithDatabase(txDB).at(at)
	_, err = svc.walletGrants(txDB.Gen(ctx), mid.UUID()).ExpireLapsed(ctx, customer.UUID(), currency)
	return err
}
