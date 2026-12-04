package models

// BillingPolicy is the billing policy a customer is under, or one level's
// terms: what it sets, any of them; a term left nil defers.
//
// Every quantity is measured from the double-entry ledger, never from invoices
// (presentation artifacts) and never from merchant-supplied numbers. The
// merchant declares the policy; OpenRails measures and enforces.
type BillingPolicy struct {
	// OutstandingCapAmount is the credit line on unpaid arrears of a customer
	// without its own credit limit; what it owes is taken from it. Nil defers
	// to the merchant's usage terms; zero allows none.
	OutstandingCapAmount *int64 `json:"outstanding_cap_amount,omitempty"`

	// BadSpendWindows are wasted/failed-spend grace windows for the direct
	// customer: at most Limit of wasted spend is forgiven per window, and overage
	// is charged at report time.
	BadSpendWindows []BudgetWindowPolicy `json:"bad_spend_windows,omitempty"`

	// CollectionThresholdAmount is when the customer's accrued arrears are
	// invoiced. Overrides its currency's usage_billing collection_threshold;
	// nil defers to it.
	CollectionThresholdAmount *int64 `json:"collection_threshold_amount,omitempty"`

	// DelinquencyGraceDays / DelinquencyAmountFloor override the merchant's
	// arrears_grace_days / its currency's delinquency_floor; nil defers to
	// them. DelinquencyAmountFloor is in PolicyCurrency and applies to debt in
	// it.
	DelinquencyGraceDays   *int   `json:"delinquency_grace_days,omitempty"`
	DelinquencyAmountFloor *int64 `json:"delinquency_amount_floor,omitempty"`

	// PolicyCurrency is the currency of the policy's amounts.
	PolicyCurrency string `json:"policy_currency,omitempty"`
}

// Over is p with the terms level sets in their place.
func (p BillingPolicy) Over(level BillingPolicy) BillingPolicy {
	if level.OutstandingCapAmount != nil {
		p.OutstandingCapAmount = level.OutstandingCapAmount
	}
	if level.BadSpendWindows != nil {
		p.BadSpendWindows = level.BadSpendWindows
	}
	if level.CollectionThresholdAmount != nil {
		p.CollectionThresholdAmount = level.CollectionThresholdAmount
	}
	if level.DelinquencyGraceDays != nil {
		p.DelinquencyGraceDays = level.DelinquencyGraceDays
	}
	if level.DelinquencyAmountFloor != nil {
		p.DelinquencyAmountFloor = level.DelinquencyAmountFloor
	}
	return p
}
