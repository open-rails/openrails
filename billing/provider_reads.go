package billing

import "time"

// ProviderRead is how far OpenRails has read one PSP at its provider, as the
// console's Data › Provider imports shows it: the catch-up of the
// subscriptions imports landed, and the daily read of its new transactions.
// Readable is false for a rail OpenRails does not read yet (only NMI is);
// its catch-up and daily read are then empty.
type ProviderRead struct {
	PSP       PSP               `json:"psp"`
	Readable  bool              `json:"readable"`
	CatchUp   ProviderCatchUp   `json:"catch_up"`
	DailyRead ProviderDailyRead `json:"daily_read"`
}

// ProviderCatchUp is the one-time read of what imports landed: Read of
// Total imported subscriptions have been read at the provider.
type ProviderCatchUp struct {
	Read  int64 `json:"read"`
	Total int64 `json:"total"`
	// Queued counts the subscriptions whose reads wait, a person's Read now
	// included and a verification, read at its own pace, not; NextAt is when
	// the next is due, null when none waits.
	Queued int64      `json:"queued"`
	NextAt *time.Time `json:"next_at"`
	// FinishesAt is when the catch-up ends at the pace of the last hour; null
	// when nothing is left or none was read in that hour.
	FinishesAt *time.Time `json:"finishes_at"`
}

// ProviderDailyRead is the read of the provider's new transactions each day.
type ProviderDailyRead struct {
	// Through is the instant they are read through; null before the first
	// read.
	Through *time.Time `json:"through"`
	// Transactions is how many the latest read answered; null when it has
	// only begun.
	Transactions *int64 `json:"transactions"`
	// NextAt is when it reads next.
	NextAt *time.Time `json:"next_at"`
}

// CreateProviderReadParams asks a PSP's provider for something now, the console's
// Read now: its subscriptions named by id, those of the customers named, or
// its transactions in [From, To) again. A read writes nothing to the
// provider, and anything beyond money facts it finds is proposed, as the
// daily read's is. The whole account is read again by CreatePSPImport.
type CreateProviderReadParams struct {
	PSP           PSPID            `json:"psp"`
	Subscriptions []SubscriptionID `json:"subscriptions,omitempty"`
	Customers     []CustomerID     `json:"customers,omitempty"`
	From          *time.Time       `json:"from,omitempty"`
	To            *time.Time       `json:"to,omitempty"`
}

// ProviderReadRequest is what a Read now queued: how many subscriptions, and
// the window, if any.
type ProviderReadRequest struct {
	Subscriptions int        `json:"subscriptions"`
	From          *time.Time `json:"from"`
	To            *time.Time `json:"to"`
}
