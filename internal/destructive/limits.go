package destructive

// Quota is a window's limit: Floor, rising by one per Per customers active in
// the scope (a live paid subscription or a payment in the last 30 days).
type Quota struct{ Floor, Per int64 }

func (q Quota) at(active int64) int64 { return max(q.Floor, ceil(active, q.Per)) }

// required is how many active customers lift q to n.
func (q Quota) required(n int64) int64 { return (n-1)*q.Per + 1 }

// Windows are a scope's rolling-hour and rolling-day quotas.
type Windows struct{ Hour, Day Quota }

// Limits are the external-write breaker's merchant and deployment quotas and
// the contact-erasure budget floors. A logical write spends one unit at its
// first send admission. Every send checks open holds before dispatch. An open
// trip ends when its windows roll back under quota or an operator resets it.
type Limits struct {
	Merchant, Deployment               Windows
	CleanupMerchant, CleanupDeployment Windows
	ChargeMerchant, ChargeDeployment   Windows
	EmailMerchant, EmailDeployment     Windows
	ErasurePerHour, ErasurePerDay      int64
}

// DefaultLimits are the limits every deployment runs with. An ordinary bad
// day, a price change's wave of cancels included, stays under them.
var DefaultLimits = Limits{
	Merchant:          Windows{Hour: Quota{Floor: 20, Per: 50}, Day: Quota{Floor: 50, Per: 20}},
	Deployment:        Windows{Hour: Quota{Floor: 100, Per: 100}, Day: Quota{Floor: 250, Per: 40}},
	CleanupMerchant:   Windows{Hour: Quota{Floor: 100, Per: 25}, Day: Quota{Floor: 500, Per: 5}},
	CleanupDeployment: Windows{Hour: Quota{Floor: 500, Per: 50}, Day: Quota{Floor: 2500, Per: 10}},
	ChargeMerchant:    Windows{Hour: Quota{Floor: 100, Per: 5}, Day: Quota{Floor: 1000, Per: 1}},
	ChargeDeployment:  Windows{Hour: Quota{Floor: 500, Per: 10}, Day: Quota{Floor: 5000, Per: 2}},
	EmailMerchant:     Windows{Hour: Quota{Floor: 250, Per: 2}, Day: Quota{Floor: 2500, Per: 1}},
	EmailDeployment:   Windows{Hour: Quota{Floor: 1000, Per: 4}, Day: Quota{Floor: 10000, Per: 2}},
	ErasurePerHour:    100, ErasurePerDay: 1000,
}

// SetLimits replaces a's limits: a test seam, so a scenario trips or clears
// the breaker in a few actions. Production runs with DefaultLimits.
func (a *Admissions) SetLimits(l Limits) {
	if a != nil {
		a.policy.Store(&l)
	}
}
