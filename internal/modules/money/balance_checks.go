package money

import (
	"context"
	"slices"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/logx"
	"github.com/open-rails/openrails/internal/merchant"
)

// balanceChecks runs the balance checks usage syncs hand the replica once
// they commit, off their requests: a sync answers without reading the event
// store. One check runs at a time, at once when the replica is idle; under
// load the next takes every account handed in meanwhile, one check per
// merchant at most once a balanceCheckGap. A check that fails, or one the
// replica stops before, is its syncs' queued jobs'.
type balanceChecks struct {
	mu      sync.Mutex
	pending map[uuid.UUID]*pendingCheck
	running bool
	wake    chan struct{}
}

type pendingCheck struct {
	accounts []UsageAccount
	jobs     []int64
}

// balanceCheckGap is the least time between the starts of two checks.
const balanceCheckGap = time.Second

// balanceCheckBudget bounds one check of a replica's accounts.
const balanceCheckBudget = 30 * time.Second

// BalanceChecks has the service hand its usage syncs' balance checks to the
// replica and is the loop that runs them, until ctx ends.
func (s *MoneyService) BalanceChecks() func(context.Context) {
	c := &balanceChecks{pending: map[uuid.UUID]*pendingCheck{}, wake: make(chan struct{}, 1)}
	s.checks = c
	return func(ctx context.Context) {
		var last time.Time
		for {
			select {
			case <-ctx.Done():
				return
			case <-c.wake:
			}
			if wait := balanceCheckGap - time.Since(last); wait > 0 {
				select {
				case <-ctx.Done():
					return
				case <-time.After(wait):
				}
			}
			last = time.Now() //openrails:clock paces the replica's reads of the event store; decides nothing
			for merchantID, p := range c.take() {
				s.checkHanded(ctx, merchantID, p)
			}
			c.mu.Lock()
			c.running = false
			c.mu.Unlock()
		}
	}
}

// BalanceChecksIdle reports that no check handed to the replica waits or
// runs.
func (s *MoneyService) BalanceChecksIdle() bool {
	c := s.checks
	if c == nil {
		return true
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.pending) == 0 && !c.running
}

// hand adds a committed sync's accounts, and the job queued for them, to the
// next check.
func (c *balanceChecks) hand(args UsageBalancesArgs, job int64) {
	c.mu.Lock()
	p := c.pending[args.MerchantID]
	if p == nil {
		p = &pendingCheck{}
		c.pending[args.MerchantID] = p
	}
	p.accounts = append(p.accounts, args.Accounts...)
	if job != 0 {
		p.jobs = append(p.jobs, job)
	}
	c.mu.Unlock()
	select {
	case c.wake <- struct{}{}:
	default:
	}
}

func (c *balanceChecks) take() map[uuid.UUID]*pendingCheck {
	c.mu.Lock()
	defer c.mu.Unlock()
	out := c.pending
	c.pending, c.running = map[uuid.UUID]*pendingCheck{}, true
	return out
}

// checkHanded checks a merchant's handed accounts in a transaction of its
// own, then deletes the jobs queued for them; when the check fails they
// stay, and retry it.
func (s *MoneyService) checkHanded(ctx context.Context, merchantID uuid.UUID, p *pendingCheck) {
	ctx = merchant.WithID(ctx, billing.MerchantID(merchantID))
	slices.SortFunc(p.accounts, compareAccounts)
	args := UsageBalancesArgs{MerchantID: merchantID, Accounts: slices.Compact(p.accounts), Usage: true}
	check, cancel := context.WithTimeout(ctx, balanceCheckBudget)
	defer cancel()
	err := s.db.MerchantTx(check, func(ctx context.Context, tx pgx.Tx) error {
		return s.CheckUsageBalances(ctx, s.db.NewWithPgxTx(tx), args)
	})
	if err != nil {
		if s.db.Log != nil && ctx.Err() == nil {
			s.db.Log.WarnContext(ctx, "usage balances: the replica's check failed; its jobs retry it", "merchant_id", merchantID, logx.Err(err))
		}
		return
	}
	if len(p.jobs) == 0 {
		return
	}
	// A job a worker already took finishes its own check.
	_ = s.db.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		q := gen.New(tx)
		for _, job := range p.jobs {
			_ = db.DeleteRiverJobWith(ctx, q, job)
		}
		return nil
	})
}
