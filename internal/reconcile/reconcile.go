// Package reconcile compares local billing state against the payment rails as
// the source of truth and converges the drift. Fetchers are read-only by
// construction: query/report/list APIs only, never a rail mutation.
package reconcile

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/decline"
	"github.com/open-rails/openrails/internal/modules/invoices/observed"
	"github.com/open-rails/openrails/internal/shared/moneyutil"
)

// Provider identifies the payment rail a snapshot came from. Values match
// the rail names used elsewhere in OpenRails (models.Rail*).
type Provider string

const (
	ProviderNMI    Provider = "nmi"
	ProviderCCBill Provider = "ccbill"
	ProviderStripe Provider = "stripe"
	ProviderSolana Provider = "solana"
)

// SubscriptionStatus is the normalized cross-provider subscription state, the
// value the diff engine compares; RemoteSubscription.RawStatus keeps the
// provider's literal status for forensics.
type SubscriptionStatus string

const (
	SubscriptionStatusActive   SubscriptionStatus = "active"
	SubscriptionStatusCanceled SubscriptionStatus = "canceled"
	SubscriptionStatusExpired  SubscriptionStatus = "expired"
	SubscriptionStatusPastDue  SubscriptionStatus = "past_due"
	SubscriptionStatusUnknown  SubscriptionStatus = "unknown"
)

// LocalMaterializeStatus maps a remote roster status onto the local lifecycle.
// Deliberately partial: only a live remote subscription may be materialized. A
// remote `expired` (paid-through date passed) is a clock reading with no local
// status; when a pull proves the remote dead, the decider converges the
// existing row to ended (end_reason=dunning_exhausted) and never mints one.
func LocalMaterializeStatus(remote SubscriptionStatus) (models.SubscriptionStatus, bool) {
	switch remote {
	case SubscriptionStatusActive:
		return models.StatusActive, true
	case SubscriptionStatusPastDue:
		return models.StatusPastDue, true
	}
	return "", false
}

// TransactionType is the normalized cross-provider transaction kind.
type TransactionType string

const (
	TransactionTypeUnknown TransactionType = "unknown"
	TransactionTypeSale    TransactionType = "sale"
	// Settlement names a paid obligation, never a gateway money movement.
	TransactionTypeSettlement TransactionType = "settlement"
	TransactionTypeAuth       TransactionType = "auth"
	TransactionTypeRefund     TransactionType = "refund"
	TransactionTypeVoid       TransactionType = "void"
	TransactionTypeChargeback TransactionType = "chargeback"
	TransactionTypeDecline    TransactionType = "decline"
	// On-chain subscription lifecycle events (no money movement).
	TransactionTypeSubscribe TransactionType = "subscribe"
	TransactionTypeCancel    TransactionType = "cancel"
	TransactionTypeResume    TransactionType = "resume"
	TransactionTypeRevoke    TransactionType = "revoke"
)

// Capabilities declares which data classes a provider's fetcher can supply.
// The diff engine runs only the checks a provider can answer (no chargeback
// checks when Chargebacks=false).
type Capabilities struct {
	Subscriptions bool `json:"subscriptions"`
	Transactions  bool `json:"transactions"`
	Refunds       bool `json:"refunds"`
	Chargebacks   bool `json:"chargebacks"`
	Vault         bool `json:"vault"`
}

// RemoteSubscription is one subscription as the rail declares it.
type RemoteSubscription struct {
	// RailSubscriptionID is the rail-side subscription identifier
	// (NMI subscription_id, CCBill subscription id, Stripe sub_..., Solana
	// subscription PDA). Matches local subscriptions.rail_subscription_id.
	RailSubscriptionID string `json:"rail_subscription_id"`
	// Status is the normalized state; RawStatus preserves the provider's
	// literal status string (empty when the provider has no status field and
	// the status was inferred — see each fetcher's notes).
	Status    SubscriptionStatus `json:"status"`
	RawStatus string             `json:"raw_status,omitempty"`
	// CustomerID is the rail's customer/vault identifier when the
	// provider has one (NMI customer_vault_id, Stripe cus_..., Solana
	// subscriber wallet). Empty for CCBill (no vault concept exposed).
	CustomerID string `json:"customer_id,omitempty"`
	// Email / Username are identity fallbacks for materialization matching,
	// populated when the provider exposes them.
	Email    string `json:"email,omitempty"`
	Username string `json:"username,omitempty"`
	// PlanID is the rail-side plan/price identifier (NMI plan_id, Stripe
	// price id, Solana plan PDA). Maps to local prices via provider_links.
	PlanID string `json:"plan_id,omitempty"`
	// Items is how many prices the provider bills it as (Stripe's items), 0
	// when it states none. A subscription is held on one price: one billed
	// as several is placed on none.
	Items int `json:"items,omitempty"`
	// NextBillingAt / LastBilledAt are the rail's declared billing
	// timestamps, nil when unknown.
	NextBillingAt *time.Time `json:"next_billing_at,omitempty"`
	LastBilledAt  *time.Time `json:"last_billed_at,omitempty"`
	// PeriodStart is the provider's own current period start when it states
	// one (Stripe); a renewal adopts it rather than assuming the prior end.
	PeriodStart *time.Time `json:"period_start,omitempty"`
	// Paused reports a schedule the provider holds without billing (NMI
	// paused_subscription).
	Paused bool `json:"paused,omitempty"`
	// AmountCents is the recurring charge amount in rail minor units of
	// Currency. Zero when the provider does not denominate in fiat (Solana
	// on-chain amounts are mint base units and live in Raw instead).
	AmountCents int64  `json:"amount_cents"`
	Currency    string `json:"currency,omitempty"`
	// Amount is the verbatim major-unit decimal of a rail whose schedule read
	// names no currency (NMI); it is read in the local price's currency.
	Amount string `json:"amount,omitempty"`
	// IntervalDays / IntervalMonths are the recurring cadence the provider's
	// record states (NMI plan day_frequency / month_frequency); zero when
	// it states none.
	IntervalDays   int `json:"interval_days,omitempty"`
	IntervalMonths int `json:"interval_months,omitempty"`
	// BookID is the billing book that created the schedule, as the object
	// carries it; empty when it carries none. CreatedAt is when the provider
	// says it was made, zero when unknown.
	BookID    string    `json:"book_id,omitempty"`
	CreatedAt time.Time `json:"created_at,omitzero"`
	// StartedAt is the subscription's own start as the provider states it
	// (Stripe's start_date); nil when it states none. NMI's start_date is
	// its schedule's, which a signup before it precedes: it is CreatedAt.
	StartedAt *time.Time `json:"started_at,omitempty"`
	// CanceledAt and EndReason are the cancel the provider states for a
	// subscription it ended: when, and why in OpenRails' end_reason vocabulary
	// (user, dunning_exhausted, chargeback, ...). Nil and empty when it states
	// none or the subscription has not ended.
	CanceledAt *time.Time `json:"canceled_at,omitempty"`
	EndReason  string     `json:"end_reason,omitempty"`
	// Raw preserves the provider's record for forensics (original XML element,
	// CSV row, JSON object, or decoded account state).
	Raw json.RawMessage `json:"raw,omitempty"`
}

// ProviderBill is a finalized provider-side invoice attached to a remote
// transaction (such as a Stripe invoice). Implementations live in their owning
// rail package so core reconciliation does not depend on provider wire formats.
type ProviderBill interface {
	BillSubscriptionID() string
	Observe(ctx context.Context, d *db.DB, sub *models.Subscription) (observed.Bill, []*gen.BillingPayment, error)
	Record(ctx context.Context, d *db.DB, sub *models.Subscription, now time.Time) (observed.Result, error)
}

// RemoteTransaction is one charge-level event as the rail declares it.
type RemoteTransaction struct {
	ObservedBill *observed.Bill `json:"-"`
	// PlacedInvoice is the cycle invoice a backfill placed the receipt on:
	// its attempt names it, so a replay binds it there.
	PlacedInvoice *uuid.UUID `json:"-"`
	// HistoricalRenewalInvoice and HistoricalRenewalPayment link a settled
	// pre-schedule renewal charge (SourceHistory with Kind == "renewal") so
	// BackfillSubscriptionPayments records its approved rebill attempt without
	// advancing current_period_ends_at past later periods.
	HistoricalRenewalInvoice *uuid.UUID `json:"-"`
	HistoricalRenewalPayment *uuid.UUID `json:"-"`
	// HistoricalRenewalDecline marks a pre-schedule decline after the
	// subscription's start day within attempt retention so Phase 2b records
	// historical declines symmetrically with approved historical renewals.
	HistoricalRenewalDecline bool `json:"-"`
	// CycleAlreadyPaid marks a declined receipt whose cycle invoice was already
	// paid; its PlacedInvoice links payment_attempts.invoice_id without
	// triggering a past_due transition.
	CycleAlreadyPaid               bool         `json:"-"`
	ProviderBill                   ProviderBill `json:"-"`
	NextBillingAt                  *time.Time   `json:"next_billing_at,omitempty"`
	BillPeriodStart, BillPeriodEnd *time.Time   `json:"-"`
	// PaymentMetadata annotates the payment a backfill records.
	PaymentMetadata map[string]any `json:"-"`
	// ScheduleProven marks schedule attribution confirmed by the provider.
	ScheduleProven bool `json:"-"`
	// HistoryOnly marks a charge belonging to a schedule the current read
	// already confirmed holds no live recurring billing (ended or paused).
	HistoryOnly bool `json:"-"`
	// TransactionID is the rail transaction identifier (NMI
	// transaction_id, CCBill transaction id, Stripe ch_/re_/dp_..., Solana tx
	// signature).
	TransactionID string `json:"transaction_id"`
	// OriginalTransactionID links a refund to its charge when the report proves it.
	OriginalTransactionID string `json:"original_transaction_id,omitempty"`
	// SubscriptionID links to the rail subscription when the provider
	// exposes the linkage; empty otherwise (see fetcher notes).
	SubscriptionID string `json:"subscription_id,omitempty"`
	// BookID is the billing book that created the transaction, as it carries
	// it; empty when it carries none.
	BookID string `json:"book_id,omitempty"`
	// OrderID, CustomerRef (the vault) and Email are the identity facts the
	// provider's record carries, when it carries them.
	OrderID     string          `json:"order_id,omitempty"`
	CustomerRef string          `json:"customer_ref,omitempty"`
	Email       string          `json:"email,omitempty"`
	Type        TransactionType `json:"type"`
	Success     bool            `json:"success"`
	// AmountCents is in rail minor units of Currency. Zero for Solana (base
	// units, preserved in Raw) and when the amount is not exact in Currency.
	// Currency is the billed currency the provider reported, never defaulted.
	AmountCents int64  `json:"amount_cents"`
	Currency    string `json:"currency,omitempty"`
	// Amount is a provider's major-unit decimal without a stated billed
	// currency. AccountingCurrency denominates Amount when the provider
	// supplies its accounting amount instead (CCBill DataLink).
	Amount             string    `json:"amount,omitempty"`
	AccountingCurrency string    `json:"accounting_currency,omitempty"`
	OccurredAt         time.Time `json:"occurred_at"`
	// DeclineReason carries the rail's failure/decline text for declined
	// attempts.
	DeclineReason string `json:"decline_reason,omitempty"`
	// DeclineCode is the rail's decline code verbatim (NMI response_code,
	// Stripe failure_code), stamped as payments.failure_code: a backfilled
	// decline without it reads failure_reason='unknown'.
	DeclineCode string `json:"decline_code,omitempty"`
	// Answer is the provider's full answer and card, when its read gives
	// them (NMI's Query API); attempts record it.
	Answer decline.Evidence `json:"-"`
	Raw    json.RawMessage  `json:"raw,omitempty"`
}

// RemotePaymentMethod is one stored payment method as the rail declares it.
type RemotePaymentMethod struct {
	// RailCustomerRef is the rail vault/customer identifier.
	RailCustomerRef string `json:"customer_vault_id"`
	// RailMethodRef names one card of a multi-card vault (NMI billing id).
	RailMethodRef string `json:"billing_id,omitempty"`
	// CardLast4 / CardExpiry (MMYY) are populated when the provider exposes
	// masked card data.
	CardLast4  string          `json:"card_last4,omitempty"`
	CardExpiry string          `json:"card_expiry,omitempty"`
	Email      string          `json:"email,omitempty"`
	Raw        json.RawMessage `json:"raw,omitempty"`
}

// UnreadableBill records one finalized provider invoice a fetch could not
// read or verify. The fetch skips it so one unreadable invoice never stalls
// the PSP's refresh; reconcile records it as pull.bill.unresolved instead.
type UnreadableBill struct {
	InvoiceID      string   `json:"invoice_id,omitempty"`
	SubscriptionID string   `json:"subscription_id,omitempty"`
	ChargeIDs      []string `json:"charge_ids,omitempty"`
	Reason         string   `json:"reason"`
}

// RemoteSnapshot is the normalized result of one fetch against one provider.
type RemoteSnapshot struct {
	// BillsRecorded marks already committed invoice/settlement observations.
	// Lifecycle-only evidence must never be written again as synthetic cash.
	BillsRecorded bool `json:"-"`
	// ReversalsOnly marks a reversals-lane read: its sales are context for
	// the reversals, never diffed as receipts.
	ReversalsOnly  bool                  `json:"-"`
	Provider       Provider              `json:"provider"`
	PspID          string                `json:"psp_id,omitempty"`
	FetchedAt      time.Time             `json:"fetched_at"`
	Subscriptions  []RemoteSubscription  `json:"subscriptions"`
	Transactions   []RemoteTransaction   `json:"transactions"`
	PaymentMethods []RemotePaymentMethod `json:"vault_entries"`
	// UnreadableBills are provider invoices the fetch could not read or verify.
	UnreadableBills []UnreadableBill `json:"-"`
	// Disputes are the dispute cases read, of every kind.
	Disputes     []json.RawMessage `json:"-"`
	Capabilities Capabilities      `json:"capabilities"`
	Coverage     SnapshotCoverage  `json:"coverage"`
}

// SnapshotCoverage says which provider domains were exhaustively covered by a
// fetch. Prune must use this contract rather than inferring completeness from
// non-empty arrays: transaction absence only means anything inside the exact
// covered window, and only after all provider pages have been read.
type SnapshotCoverage struct {
	SubscriptionsExhaustive       bool       `json:"subscriptions_exhaustive,omitempty"`
	TransactionsExhaustive        bool       `json:"transactions_exhaustive,omitempty"`
	TransactionsPaginatedComplete bool       `json:"transactions_paginated_complete,omitempty"`
	TransactionWindowSince        *time.Time `json:"transaction_window_since,omitempty"`
	TransactionWindowUntil        *time.Time `json:"transaction_window_until,omitempty"`
}

func (c SnapshotCoverage) CanPruneSubscriptions() bool {
	return c.SubscriptionsExhaustive
}

func (c SnapshotCoverage) CanPruneTransactions() bool {
	return c.TransactionsExhaustive &&
		c.TransactionsPaginatedComplete &&
		c.TransactionWindowSince != nil &&
		c.TransactionWindowUntil != nil
}

// FetchParams bounds a fetch. Since/Until constrain the transaction window
// (providers that cannot date-filter a data class document the behavior on
// their fetcher). SubscriptionID / CustomerID narrow the fetch to one
// subscription or customer where the provider supports server-side filtering;
// fetchers that cannot filter a class server-side return the full set and
// leave narrowing to the caller.
type FetchParams struct {
	Since time.Time
	Until time.Time
	// ObservedAt is the owning engine's clock at the provider-read boundary.
	// A zero value preserves the standalone fetcher's physical-clock default.
	ObservedAt     time.Time
	SubscriptionID string
	CustomerID     string
	// PspID is the OpenRails psps.id being pulled.
	// Fetchers do not usually need it for API calls, but it is carried for
	// evidence and for account-bound provider-pull wiring.
	PspID     string
	Rail      string
	AccountID string
	// Reversals reads only the window's refunds, voids and disputes: no
	// roster, vault, charges or bills. A fetcher that cannot narrow may read
	// more; the engine keeps only the reversals.
	Reversals bool
	// Scope narrows which optional discovery passes a RailFetcher executes
	// during the fetch. Zero runs the rail's default full fetch.
	Scope FetchScope
	// TransactionsOnly reads only the window's transactions, not the roster:
	// a paced read (Paced) takes them a request at a time.
	TransactionsOnly bool
	// Chain places the window in a refresh's chain of windows to its horizon.
	Chain Chain
}

// FetchScope narrows what a RailFetcher enumerates during a fetch. The zero
// value performs the rail's default full fetch.
type FetchScope uint8

const (
	// FetchScopeSkipPlanDiscovery skips per-plan subscription enumeration on
	// rails that discover external subscriptions by plan (for example, leaving
	// enumeration for the final window of a multi-window refresh or avoiding it
	// during single-subscription probes).
	FetchScopeSkipPlanDiscovery FetchScope = 1 << iota
)

// Has reports whether s includes flag.
func (s FetchScope) Has(flag FetchScope) bool {
	return s&flag != 0
}

// Chain places a window in the chain of windows a refresh reads to its
// horizon, one job run each, its watermark advanced as each completes. NMI
// selects transactions by last change, so a link lists the transactions last
// changed in it, each with every action: a cursor, never an absence proof. A
// transaction is listed by the link holding its last change when that link
// is read; one changed after is read by a later link or the end.
type Chain int

const (
	// Unchained is a window read alone (prune, a probe): the actions dated
	// in it.
	Unchained Chain = iota
	// ChainLink ends before the horizon, at Until.
	ChainLink
	// ChainEnd reaches the horizon. NMI reads it through now, keeping every
	// action dated up to Until, so it also holds every action dated in it.
	ChainEnd
)

// isReversal is a refund, void or dispute: money going back, which no
// deadline probe backstops.
// Evidence is the provider's answer as an attempt records it: the full
// answer when the read gave one, else its code and text.
func (t *RemoteTransaction) Evidence(rail string) decline.Evidence {
	e := t.Answer
	e.Rail = rail
	if strings.TrimSpace(e.Code) == "" {
		e.Code = strings.TrimSpace(t.DeclineCode)
	}
	if strings.TrimSpace(e.Text) == "" {
		e.Text = strings.TrimSpace(t.DeclineReason)
	}
	return e
}

// dunningAnswer is what dunning reads of a seen decline, as of OpenRails' own
// retries: the code, its text and the issuer's code.
func (t *RemoteTransaction) dunningAnswer(rail string) decline.Evidence {
	e := t.Evidence(rail)
	return decline.Evidence{Rail: e.Rail, Code: e.Code, Text: e.Text, IssuerCode: e.IssuerCode}
}

func (t *RemoteTransaction) isReversal() bool {
	switch t.Type {
	case TransactionTypeRefund, TransactionTypeVoid, TransactionTypeChargeback:
		return true
	}
	return false
}

// FetchObservedAt returns the observation timestamp for params, defaulting to
// the current UTC clock when unset.
func FetchObservedAt(params FetchParams) time.Time {
	if !params.ObservedAt.IsZero() {
		return params.ObservedAt.UTC()
	}
	return time.Now().UTC() //openrails:clock standalone default; reconcile passes the observation time
}

// RailFetcher pulls a provider's declared state into a RemoteSnapshot.
// Implementations MUST be read-only: query/report/list APIs only, never a
// mutation.
type RailFetcher interface {
	Name() string
	Capabilities() Capabilities
	Fetch(ctx context.Context, params FetchParams) (*RemoteSnapshot, error)
}

type keyedFetcher struct {
	RailFetcher
	key string
}

func (k keyedFetcher) Paced() bool                   { return Paced(k.RailFetcher) }
func (k keyedFetcher) PacingInterval() time.Duration { return PacingInterval(k.RailFetcher) }

// UnwrapFetcher returns the underlying RailFetcher if f is wrapped in a
// builder-scoped key wrapper or another wrapper implementing Unwrap.
func UnwrapFetcher(f RailFetcher) RailFetcher {
	for {
		switch u := f.(type) {
		case keyedFetcher:
			f = u.RailFetcher
		case interface{ Unwrap() RailFetcher }:
			f = u.Unwrap()
		default:
			return f
		}
	}
}

// Paced reports whether f's provider answers its account one request at a
// time (a live CCBill account's DataLink, an hour apart): its roster and
// each day of transactions are separate reads, and a read that waits for its
// slot fails with a pacing hold.
func Paced(f RailFetcher) bool {
	p, ok := f.(interface{ Paced() bool })
	return ok && p.Paced()
}

// RawJSON marshals v into a json.RawMessage for the Raw forensics fields,
// falling back to a JSON-encoded error note rather than failing the fetch.
func RawJSON(v any) json.RawMessage {
	b, err := json.Marshal(v)
	if err != nil {
		b, _ = json.Marshal(map[string]string{"raw_encode_error": err.Error()})
	}
	return b
}

// SetAmount records a provider's major-unit decimal: exact in Currency when
// the provider names one, verbatim until a matched record names it otherwise.
func (t *RemoteTransaction) SetAmount(amount string) {
	if strings.TrimSpace(t.Currency) == "" {
		t.Amount = strings.TrimSpace(amount)
		return
	}
	if minor, err := moneyutil.DecimalToRailMinor(t.Currency, amount); err == nil {
		t.AmountCents = int64(minor)
	}
}

// MinorIn is the amount in rail minor units of currency, the currency the
// transaction is recorded in: Currency when the provider named one, else the
// matched local record's. A verbatim amount not exact there is an error.
func (t *RemoteTransaction) MinorIn(currency string) (moneyutil.Cents, error) {
	if t.AccountingCurrency != "" && !strings.EqualFold(currency, t.AccountingCurrency) {
		return 0, fmt.Errorf("provider reports an accounting amount in %s without a billed amount in %s", t.AccountingCurrency, currency)
	}
	if t.Amount == "" {
		return moneyutil.Cents(t.AmountCents), nil
	}
	return moneyutil.DecimalToRailMinor(currency, t.Amount)
}

func (t *RemoteTransaction) minorIn(currency string) (moneyutil.Cents, error) {
	return t.MinorIn(currency)
}

// nativeIn is minorIn in native units of currency.
func (t *RemoteTransaction) nativeIn(currency string) (int64, error) {
	minor, err := t.minorIn(currency)
	if err != nil {
		return 0, err
	}
	return moneyutil.RailMinorToNative(currency, minor)
}

func (t *RemoteTransaction) recordCurrencyProvenance(metadata map[string]any, inherited bool, from string) {
	if inherited {
		metadata["currency_provenance"] = from
	}
	if t.AccountingCurrency != "" {
		metadata["accounting_currency"] = t.AccountingCurrency
	}
}

// positive reports a positive amount. A verbatim decimal's sign needs no
// currency: it is positive when unsigned with a non-zero digit.
func (t *RemoteTransaction) positive() bool {
	if t.Amount != "" {
		return !strings.HasPrefix(t.Amount, "-") && strings.ContainsAny(t.Amount, "123456789")
	}
	return t.AmountCents > 0
}

// formatAmount names the amount for findings and timelines.
func (t *RemoteTransaction) formatAmount() string {
	if t.Amount != "" {
		if t.AccountingCurrency != "" {
			return fmt.Sprintf("%s %s (accounting amount)", t.Amount, t.AccountingCurrency)
		}
		return fmt.Sprintf("%s (no currency reported)", t.Amount)
	}
	if native, err := moneyutil.RailMinorToNative(t.Currency, moneyutil.Cents(t.AmountCents)); err == nil {
		return moneyutil.FormatAmount(native, t.Currency)
	}
	return fmt.Sprintf("%d minor units of %q", t.AmountCents, t.Currency)
}
