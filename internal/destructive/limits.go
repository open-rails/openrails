package destructive

// Windows are a scope's fixed rolling-hour and rolling-day quotas.
type Windows struct{ Hour, Day int64 }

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

// DefaultLimits bounds external dispatch per activity. Business records do
// not change these limits.
var DefaultLimits = Limits{
	Merchant:          Windows{Hour: 20, Day: 50},
	Deployment:        Windows{Hour: 100, Day: 250},
	CleanupMerchant:   Windows{Hour: 100, Day: 500},
	CleanupDeployment: Windows{Hour: 500, Day: 2500},
	ChargeMerchant:    Windows{Hour: 100, Day: 1000},
	ChargeDeployment:  Windows{Hour: 500, Day: 5000},
	EmailMerchant:     Windows{Hour: 250, Day: 2500},
	EmailDeployment:   Windows{Hour: 1000, Day: 10000},
	ErasurePerHour:    100, ErasurePerDay: 1000,
}

// SetLimits replaces a's limits: a test seam, so a scenario trips or clears
// the breaker in a few actions. Production runs with DefaultLimits.
func (a *Admissions) SetLimits(l Limits) {
	if a != nil {
		a.policy.Store(&l)
	}
}
