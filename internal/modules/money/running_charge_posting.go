package money

import (
	"context"
	"time"

	"github.com/google/uuid"

	"github.com/open-rails/openrails/internal/db/gen"
)

// A running charge reaches the balance in the usage postings
// (usage_posting.go): the one at its period's end through that end, and the
// ones before a usage invoice is issued early, a wallet grant it draws is
// expired, revoked or refunded, or a merchant is purged, through their
// instant. Each adds to its line on the period's usage invoice, from its last
// posting to that instant or its stop. A stop posts nothing; until a posting
// takes it, a balance read adds the accrual from the charge's row.

// runningChargeOwedSource is the usage invoice line of what running charges
// leave owed.
const runningChargeOwedSource = "running_charge"

// ledgerPosting is what a posting's balance write runs under: accrual is held
// as of accruedAsOf, the grants live just before liveAt are drawn, and every
// leg names the usage invoice.
type ledgerPosting struct {
	accruedAsOf, liveAt time.Time
	invoice             uuid.UUID
	// owed splits what the posting leaves owed, each share dated.
	owed []owedShare
}

// owedShare is one part of what a posting leaves owed, one owed accrual: its
// usage invoice line kind (metered:<meter>, running_charge), its weight, when
// its charges began (its key's) and when it is dated.
type owedShare struct {
	source   string
	weight   int64
	from, at time.Time
}

func (s *MoneyService) accruedAsOf() *time.Time {
	if s.posting == nil {
		return nil
	}
	return &s.posting.accruedAsOf
}

func (s *MoneyService) grantsLiveAt() *time.Time {
	if s.posting == nil {
		return nil
	}
	t := s.posting.liveAt.Add(-time.Microsecond)
	return &t
}

// settleRunningCharges posts everything the customer's usage and running
// charges cost through now, in the caller's transaction: before a wallet grant
// is revoked, so the grant funds what came before. Grants that lapsed are
// expired first, each after what came before its lapse.
func (s *MoneyService) settleRunningCharges(ctx context.Context, q *gen.Queries, merchantID, customer uuid.UUID, currency string) error {
	_, err := s.walletGrants(q, merchantID).SettleRunningCharges(ctx, customer, currency, s.now())
	return err
}
