package nmimock

import (
	"fmt"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/open-rails/openrails/internal/shared/calendarutil"
)

// Card is what a browser tokenizes and a vault stores.
type Card struct {
	Brand, Last4 string
	// Decline is the issuer's answer: "" approves, an NMI response_code such
	// as "202" declines, and "vault" refuses storing the card.
	Decline string
	// AVS and CVV are the verification letters every answer for this card
	// carries (avsresponse, cvvresponse); CVV "N" is a security-code mismatch.
	AVS, CVV string
	// BIN is the card's first six digits; empty derives one from Brand.
	BIN string
	// NetworkToken: the network token stands in for the card number, and the
	// Query API reports network_token_used on its charges.
	NetworkToken bool
	// Exp is the MMYY a card stored by number was given; empty reads as 1235.
	Exp string
	// VaultsDeclined: a declined sale that asked to save this card vaults it
	// anyway and answers its customer_vault_id.
	VaultsDeclined bool
}

// Vault is a Customer Vault record: its priority-1 billing entry, then Extra.
type Vault struct {
	ID, BillingID string
	// Book is the merchant-defined field 20 the vault carries: the billing
	// book that created it.
	Book  string
	Card  Card
	Extra []Billing
	// NoBrand omits card_type from reads, as some live accounts do.
	NoBrand bool
	// AccountUpdater models card-network Account Updater: scheduled renewals
	// (and Direct Post sales when EnforceCardExpiry is enabled) still approve
	// when the stored Card.Exp is in the past, unless Card.Decline is set.
	AccountUpdater bool
	// Email and the names are the billing entry's; ShippingID names the
	// shipping entry (NMI generates one when empty).
	Email, FirstName, LastName, ShippingID string
	// Created is when the vault was stored.
	Created time.Time
}

// Billing is a further billing entry (card) in a vault.
type Billing struct {
	ID   string
	Card Card
}

// Plan is a Recurring Plan. Months, when set, is the cadence; otherwise Days
// (30 when zero).
type Plan struct {
	ID, Name, Amount string
	Days, Months     int
}

// Schedule is an NMI recurring subscription. A deleted schedule stays
// readable as a tombstone (delayed_condition=inactive) and leaves lists.
type Schedule struct {
	ID, Vault, Plan, Amount string
	// Book is the merchant-defined field 20 the schedule carries. Created is
	// when it was made (start_date); zero means now.
	Book    string
	Created time.Time
	Order   string
	// Email is the schedule's billing email; empty reads the vault's.
	Email string
	// Days or Months is the cadence (Days 30 when both are zero).
	Days, Months int
	// CalendarAnchor is the original provider billing day, retained when a
	// shorter month clamps NextBilling. Zero preserves legacy fixture behavior.
	CalendarAnchor  time.Time
	NextBilling     time.Time
	Deleted, Paused bool
	// Custom is a custom-amount schedule: its plan shows an empty plan_name.
	Custom bool
	// UnstatedPayments is a schedule whose plan states no plan_payments.
	UnstatedPayments bool
	// AdvanceNextBillingOnDecline overrides Mock's setting for this schedule
	// when non-nil: true advances NextBilling on a declined renewal.
	AdvanceNextBillingOnDecline *bool
	// RollNextBillingWhenPaused rolls NextBilling forward by one cycle on due
	// dates even while Paused, without charging the card.
	RollNextBillingWhenPaused bool
}

// Sale is a sale NMI processed, approved or declined.
type Sale struct {
	TransactionID, OrderID, Vault, BillingID string
	// Book is the merchant-defined field 20 the transaction carries.
	Book             string
	OrderDescription string
	// Condition overrides the Query API transaction state for pending/error fixtures.
	Condition string
	// Amount is the wire decimal ("9.99").
	Amount, Currency string
	Card             Card
	// InitiatedBy, Indicator (stored_credential_indicator) and Initial
	// (initial_transaction_id) are the request's credential-on-file fields.
	InitiatedBy, Indicator, Initial string
	ScheduleID                      string
	// Declined is the response_code of a declined sale; "" when approved.
	Declined string
	// PartialBalance is what a partial approval left unpaid; Amount stays
	// the amount requested. HeldInFull: the request sent
	// partial_payments=payment_in_full, so the sale never settles.
	PartialBalance string
	HeldInFull     bool
	// IssuerCode replaces the processor_response_code the Query API reports
	// behind a decline (05, or 51 behind 202).
	IssuerCode string
	// DeclineText is a decline's responsetext; empty is "DECLINE".
	DeclineText   string
	RefundedCents int64
	RefundIDs     []string
	// Voided sales never settle: no money moved.
	Voided bool
	At     time.Time
	// Changed is the transaction's last change (a settlement, refund or
	// void); zero is At. The Query API's start_date and end_date select by it.
	// SettledAt and VoidedAt date the settle and void actions it reports.
	Changed             time.Time
	SettledAt, VoidedAt time.Time
	// Hidden keeps the sale out of the Query API until Reveal.
	Hidden bool
	// Scheduled marks a sale produced by NMI's recurring schedule engine.
	Scheduled bool
}

// Approved reports whether the sale moved money.
func (s Sale) Approved() bool { return s.Declined == "" }

func (s Sale) declineText() string { return declineText(s.DeclineText) }

func declineText(text string) string {
	if text != "" {
		return text
	}
	return "DECLINE"
}

func (s Sale) changed() time.Time {
	if s.Changed.After(s.At) {
		return s.Changed
	}
	return s.At
}

// Validation is a Direct Post type=validate card verification.
type Validation struct {
	TransactionID, Vault, BillingID string
	Card                            Card
	Approved                        bool
	Form                            url.Values
	At                              time.Time
}

// Call is one journaled mutation: a v5 resource path ("/subscriptions/x")
// or "transact.php" with its form.
type Call struct {
	Method, Path string
	Form         url.Values
	Body         []byte
}

// LedgerEntry is money an approved sale moved and its refunds.
type LedgerEntry struct {
	TransactionID, OrderID, Vault string
	Last4                         string
	Cents, RefundedCents          int64
}

type refund struct {
	ID    string
	Sale  *Sale
	Cents int64
	At    time.Time
}

type recentCharge struct {
	card   Card
	amount string
	at     time.Time
}

func (v *Vault) cardFor(billingID string) (*Card, bool) {
	if billingID == "" || billingID == v.BillingID {
		return &v.Card, true
	}
	for i := range v.Extra {
		if v.Extra[i].ID == billingID {
			return &v.Extra[i].Card, true
		}
	}
	return nil, false
}

// removeBilling promotes the next entry when the primary goes and refuses
// to empty a vault, as NMI does.
func (v *Vault) removeBilling(billingID string) bool {
	if billingID == v.BillingID {
		if len(v.Extra) == 0 {
			return false
		}
		v.BillingID, v.Card, v.Extra = v.Extra[0].ID, v.Extra[0].Card, v.Extra[1:]
		return true
	}
	for i := range v.Extra {
		if v.Extra[i].ID == billingID {
			v.Extra = append(v.Extra[:i], v.Extra[i+1:]...)
			return true
		}
	}
	return false
}

func (v *Vault) clone() Vault {
	c := *v
	c.Extra = append([]Billing(nil), v.Extra...)
	return c
}

// advance is the schedule's next regular billing date after at.
func (s *Schedule) advance(at time.Time) time.Time {
	if s.Months > 0 {
		if !s.CalendarAnchor.IsZero() {
			months := (at.Year()-s.CalendarAnchor.Year())*12 + int(at.Month()-s.CalendarAnchor.Month())
			return calendarutil.AddMonths(s.CalendarAnchor, (months/s.Months+1)*s.Months)
		}
		return at.AddDate(0, s.Months, 0)
	}
	days := s.Days
	if days <= 0 {
		days = 30
	}
	return at.AddDate(0, 0, days)
}

func (s *Sale) clone() Sale {
	c := *s
	c.RefundIDs = append([]string(nil), s.RefundIDs...)
	return c
}

func decimalCents(cents int64) string {
	return fmt.Sprintf("%d.%02d", cents/100, cents%100)
}

// centsOf parses a wire decimal; malformed amounts are a caller bug.
func centsOf(amount string) int64 {
	whole, fraction, _ := strings.Cut(amount, ".")
	if len(fraction) > 2 {
		panic("nmimock: amount has fractional cents: " + amount)
	}
	units, err := strconv.ParseInt(whole, 10, 64)
	if err != nil || units < 0 {
		panic("nmimock: invalid amount: " + amount)
	}
	minor, err := strconv.ParseInt(fraction+strings.Repeat("0", 2-len(fraction)), 10, 64)
	if err != nil {
		panic("nmimock: invalid amount: " + amount)
	}
	return units*100 + minor
}

func itoa(n int) string { return strconv.Itoa(n) }

// cardExpired reports whether an MMYY expiry is strictly in the past at at.
// Cards stay valid through the last instant of their expiry month in UTC.
// Empty or non-MMYY values (such as legacy "--") are treated as unexpired.
func cardExpired(exp string, at time.Time) bool {
	if len(exp) != 4 {
		return false
	}
	mm, err1 := strconv.Atoi(exp[:2])
	yy, err2 := strconv.Atoi(exp[2:])
	if err1 != nil || err2 != nil || mm < 1 || mm > 12 {
		return false
	}
	expiryEnd := time.Date(2000+yy, time.Month(mm)+1, 1, 0, 0, 0, 0, time.UTC)
	return !at.UTC().Before(expiryEnd)
}
