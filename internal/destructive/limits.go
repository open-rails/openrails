package destructive

import "github.com/open-rails/openrails/internal/retention"

// Quota is a window's limit: Floor, rising by one per Per customers active in
// the scope (a live paid subscription or a payment in the last 30 days).
type Quota struct{ Floor, Per int64 }

func (q Quota) at(active int64) int64 { return max(q.Floor, ceil(active, q.Per)) }

// required is how many active customers lift q to n.
func (q Quota) required(n int64) int64 { return (n-1)*q.Per + 1 }

// Windows are a scope's rolling-hour and rolling-day quotas.
type Windows struct{ Hour, Day Quota }

// Limits are the breaker's quotas on destructive actions, per merchant and
// per deployment, and the erasure budget. A deployment quota is
// never under twice the largest merchant's, so one merchant spending its whole
// quota cannot trip every other merchant; one that is reset and spends it again
// within the window brings the deployment to its quota, and root is alerted at
// the next action anywhere. Decline cleanups have quotas of their
// own. Contact erasures keep their own budget per merchant; past it they wait
// rather than fail.
//
// Every destructive action counts once, whoever asks: a customer's own
// cancel or card removal; a staff, host or automation command (refunds,
// cancellations, payment-method removal, access and credit revocation,
// write-offs, changes that archive or remove a catalog object's billable,
// access or routing terms); and an irreversible provider write no admitted
// action owns. A command is admitted once and spends one unit per item it
// affects (a catalog or configuration change's objects, each approved
// cancel); the irreversible provider writes it causes are not counted again,
// but are held while their scope is tripped. A price migration is no
// destructive command. A batch counts each of its commands; replays and
// proven no-ops spend nothing.
// Past a quota the action is refused (429) and the scope trips: a critical
// finding alerts staff, every new destructive action in the scope is
// refused and queued irreversible provider writes are held. The trip holds
// for TripHold from the trip, whatever the windows do meanwhile, then ends by
// itself; a person may reset it sooner (the merchant's configuration manager
// for a merchant, root for the deployment), which restarts the windows.
type Limits struct {
	Merchant, Deployment               Windows
	CleanupMerchant, CleanupDeployment Windows
	ErasurePerHour, ErasurePerDay      int64
	// CardRetentionPerDay is the rolling 24-hour per-merchant cap on automated
	// dead-card vault retention erasures, separate from Merchant/Deployment.
	CardRetentionPerDay int64
}

// DefaultLimits are the limits every deployment runs with. An ordinary bad
// day, a price change's wave of cancels included, stays under them.
var DefaultLimits = Limits{
	Merchant:            Windows{Hour: Quota{Floor: 20, Per: 50}, Day: Quota{Floor: 50, Per: 20}},
	Deployment:          Windows{Hour: Quota{Floor: 100, Per: 100}, Day: Quota{Floor: 250, Per: 40}},
	CleanupMerchant:     Windows{Hour: Quota{Floor: 100, Per: 25}, Day: Quota{Floor: 500, Per: 5}},
	CleanupDeployment:   Windows{Hour: Quota{Floor: 500, Per: 50}, Day: Quota{Floor: 2500, Per: 10}},
	ErasurePerHour:      100,
	ErasurePerDay:       1000,
	CardRetentionPerDay: retention.CardRetentionDailyCap,
}

// CardRetentionDailyLimit returns the active per-merchant daily cap for
// automated vault dead-card retention erasures.
func (a *Admissions) CardRetentionDailyLimit() int64 {
	if a == nil {
		return retention.CardRetentionDailyCap
	}
	if n := a.limitsNow().CardRetentionPerDay; n > 0 {
		return n
	}
	return retention.CardRetentionDailyCap
}

// SetLimits replaces a's limits: a test seam, so a scenario trips or clears
// the breaker in a few actions. Production runs with DefaultLimits.
func (a *Admissions) SetLimits(l Limits) {
	if a != nil {
		a.policy.Store(&l)
	}
}
