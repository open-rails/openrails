package billing

import (
	"time"

	"github.com/open-rails/openrails/catalog"
)

// MaxSharedCardCustomers is how many of a shared card's customers its group
// names.
const MaxSharedCardCustomers = 25

// SharedCardListParams pages the cards two or more customers hold, newest
// shared subscription first. CustomerID keeps the cards that customer is one
// of.
type SharedCardListParams struct {
	PageRequest
	CustomerID CustomerID `form:"customer_id"`
}

// SharedCardMatch is how a group's cards are known to be one card.
type SharedCardMatch string

const (
	// SharedCardMatchFingerprint: the card's fingerprint at its custodian.
	SharedCardMatchFingerprint SharedCardMatch = "fingerprint"
	// SharedCardMatchCardDetails: its brand, last four and expiry, for a card
	// stored without a fingerprint (NMI).
	SharedCardMatchCardDetails SharedCardMatch = "card_details"
)

// SharedCard is one card that two or more customers hold on file, each with a
// live subscription: separate accounts that may be one person paying twice
// without knowing it. It is a view, not a finding: nothing is raised or done.
type SharedCard struct {
	// Card is the card as its most recently updated copy states it.
	Card  CardDetails     `json:"card"`
	Match SharedCardMatch `json:"match"`
	// CustomerCount is how many customers hold the card with a live
	// subscription; Customers names the MaxSharedCardCustomers most recently
	// subscribed of them, newest first.
	CustomerCount int                  `json:"customer_count"`
	Customers     []SharedCardCustomer `json:"customers"`
}

// SharedCardCustomer is one customer holding a shared card.
type SharedCardCustomer struct {
	ID CustomerID `json:"id"`
	// Contact is the customer's directory contact; null when the directory
	// holds none or could not answer.
	Contact       *CustomerContact         `json:"contact"`
	Subscriptions []SharedCardSubscription `json:"subscriptions"`
}

// SharedCardSubscription is a live subscription of a customer holding a
// shared card.
type SharedCardSubscription struct {
	ID          SubscriptionID     `json:"id"`
	Status      SubscriptionStatus `json:"status"`
	ProductID   ProductID          `json:"product_id"`
	ProductName string             `json:"product_name"`
	// Amount is what it bills a cycle in Currency: its provider's stated
	// amount, else its price's for its seats; null when neither states one.
	Amount   *int64            `json:"amount,string"`
	Currency *catalog.Currency `json:"currency"`
	// StartedAt is null when its source recorded no start.
	StartedAt *time.Time `json:"started_at"`
}
