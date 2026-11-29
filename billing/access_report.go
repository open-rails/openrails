package billing

import (
	"time"

	"github.com/open-rails/openrails/catalog"
)

// AccessVerdict is what an access report concludes of one subscription that
// holds access: what its provider's read says against what OpenRails
// records, the provider winning for what it records.
type AccessVerdict string

const (
	// AccessCurrent: the provider confirms the access: an NMI schedule live
	// with its next charge ahead, a CCBill status read of 2, or 1 with its
	// date ahead, a Stripe subscription live with its period ahead, a payment
	// on chain (Solana) or recorded (a schedule OpenRails charges) covering
	// now.
	AccessCurrent AccessVerdict = "current"
	// AccessEnded: the provider ended it: its schedule is gone or canceled,
	// or OpenRails ended it there.
	AccessEnded AccessVerdict = "ended"
	// AccessConflict: the provider records less than OpenRails does (its
	// payments cover less), or still bills a subscription OpenRails canceled.
	AccessConflict AccessVerdict = "conflict"
	// AccessLegacyClaim: only OpenRails' record holds the access, such as an
	// import's paid-through no payment covers; the provider's read neither
	// confirms nor refutes it.
	AccessLegacyClaim AccessVerdict = "legacy_claim"
	// AccessUnread: its PSP was not read (no armed credentials, or the read
	// failed); nothing is concluded.
	AccessUnread AccessVerdict = "unread"
)

// AccessVerdicts are the verdicts, in the order a report lists them.
func AccessVerdicts() []AccessVerdict {
	return []AccessVerdict{AccessConflict, AccessEnded, AccessLegacyClaim, AccessUnread, AccessCurrent}
}

// AccessChange is what approving a line's proposal does.
type AccessChange string

const (
	// AccessChangeEnd ends the subscription its provider ended; its access
	// runs to AccessEndsAt.
	AccessChangeEnd AccessChange = "end"
	// AccessChangeShorten moves its paid-through (an ended one's end) to what
	// its provider's payments cover; access beyond AccessEndsAt ends.
	AccessChangeShorten AccessChange = "shorten"
)

// AccessSource is how a report learned what a subscription's provider says:
// by id from the provider, or from the payments recorded or on chain of a
// subscription OpenRails charges.
type AccessSource string

const (
	AccessSourceNMISchedule        AccessSource = "nmi_schedule"
	AccessSourceCCBillStatus       AccessSource = "ccbill_status"
	AccessSourceStripeSubscription AccessSource = "stripe_subscription"
	AccessSourceSolanaChain        AccessSource = "solana_chain"
	AccessSourceRecordedCharges    AccessSource = "recorded_charges"
	// AccessSourceNone: nothing was read.
	AccessSourceNone AccessSource = "none"
)

// AccessProviderStatus is the state a provider's read gives a subscription.
type AccessProviderStatus string

const (
	AccessProviderLive    AccessProviderStatus = "live"
	AccessProviderEnded   AccessProviderStatus = "ended"
	AccessProviderUnknown AccessProviderStatus = "unknown"
)

// AccessRecordSource is whose facts a subscription's record holds: an
// import's (a host's legacy book) or its provider's.
type AccessRecordSource string

const (
	AccessRecordImport   AccessRecordSource = "import"
	AccessRecordProvider AccessRecordSource = "provider"
)

// AccessReportStatus is how far a report has read.
type AccessReportStatus string

const (
	AccessReportRunning   AccessReportStatus = "running"
	AccessReportCompleted AccessReportStatus = "completed"
	AccessReportFailed    AccessReportStatus = "failed"
)

// AccessReport is the merchant's access reconcile report: every subscription
// live, unverified or canceled with access ahead at StartedAt, its provider
// read and sorted by the evidence. It changes nothing: what it would change
// is a proposal a person approves or denies through the pending actions.
// Starting another replaces it.
type AccessReport struct {
	Status      AccessReportStatus `json:"status"`
	RequestedBy string             `json:"requested_by"`
	StartedAt   time.Time          `json:"started_at"`
	CompletedAt *time.Time         `json:"completed_at"`
	Failure     *string            `json:"failure"`
	// Lines is how many subscriptions it has read so far.
	Lines  int                `json:"lines"`
	PSPs   []AccessReportPSP  `json:"psps"`
	Totals AccessReportTotals `json:"totals"`
}

// AccessReportPSP is one PSP's part of a report. Unread is why none of its
// subscriptions was read ("unknown: no provider read"), null when they were.
type AccessReportPSP struct {
	PSPID         PSPID   `json:"psp_id"`
	Rail          Rail    `json:"rail"`
	Subscriptions int     `json:"subscriptions"`
	Unread        *string `json:"unread"`
}

// AccessReportTotals count a report's lines: per verdict, the MRR the
// provider confirms (current) and the MRR it does not (legacy_claim,
// unread), the subscriptions its proposals would end, the ones whose access
// they would shorten, and how many of either would lose access at once.
type AccessReportTotals struct {
	Verdicts       []AccessVerdictTotal `json:"verdicts"`
	ConfirmedMRR   []AccessAmount       `json:"confirmed_mrr"`
	UnconfirmedMRR []AccessAmount       `json:"unconfirmed_mrr"`
	Ends           int                  `json:"ends"`
	Shortened      int                  `json:"shortened"`
	AccessLostNow  int                  `json:"access_lost_now"`
}

// AccessVerdictTotal is one verdict's lines and their MRR per currency.
type AccessVerdictTotal struct {
	Verdict AccessVerdict  `json:"verdict"`
	Count   int            `json:"count"`
	MRR     []AccessAmount `json:"mrr"`
}

// AccessAmount is an amount in one currency.
type AccessAmount struct {
	Amount   int64            `json:"amount,string"`
	Currency catalog.Currency `json:"currency"`
}

// AccessReportLine is one subscription of a report: what OpenRails records,
// what its provider says, the verdict and why, and the change a person would
// approve with its proposal.
type AccessReportLine struct {
	SubscriptionID SubscriptionID    `json:"subscription_id"`
	CustomerID     CustomerID        `json:"customer_id"`
	PSPID          PSPID             `json:"psp_id"`
	Rail           Rail              `json:"rail"`
	Verdict        AccessVerdict     `json:"verdict"`
	Reason         string            `json:"reason"`
	Recorded       AccessRecorded    `json:"recorded"`
	Provider       AccessProvider    `json:"provider"`
	MRR            *int64            `json:"mrr,string"`
	Currency       *catalog.Currency `json:"currency"`
	Change         *AccessChange     `json:"change"`
	AccessEndsAt   *time.Time        `json:"access_ends_at"`
	Proposal       *FindingID        `json:"proposal"`
}

// AccessRecorded is what OpenRails records of a subscription: for one an
// import landed, what its source said. AccessThrough is when its access ends
// as recorded (its paid period, an ended one's end); PaidThroughClaim is a
// source's paid-through no payment covers, EndClaim a source's end its
// provider has not confirmed.
type AccessRecorded struct {
	Status           SubscriptionStatus `json:"status"`
	Source           AccessRecordSource `json:"source"`
	AccessThrough    *time.Time         `json:"access_through"`
	PaidThroughClaim *time.Time         `json:"paid_through_claim"`
	EndClaim         *time.Time         `json:"end_claim"`
	ProviderEndedAt  *time.Time         `json:"provider_ended_at"`
	LastCharge       *AccessCharge      `json:"last_charge"`
}

// AccessProvider is what a subscription's provider says, as the report read
// it at ReadAt by Source: ObjectID is the provider's object, NextChargeAt the
// schedule's next charge and PaidThrough what its payments cover.
type AccessProvider struct {
	Source       AccessSource         `json:"source"`
	ObjectID     *string              `json:"object_id"`
	ReadAt       *time.Time           `json:"read_at"`
	Status       AccessProviderStatus `json:"status"`
	RawStatus    *string              `json:"raw_status"`
	NextChargeAt *time.Time           `json:"next_charge_at"`
	PaidThrough  *time.Time           `json:"paid_through"`
	LastCharge   *AccessCharge        `json:"last_charge"`
}

// AccessCharge is one approved charge: the provider's transaction, when and
// how much.
type AccessCharge struct {
	TransactionID string            `json:"transaction_id"`
	At            time.Time         `json:"at"`
	Amount        *int64            `json:"amount,string"`
	Currency      *catalog.Currency `json:"currency"`
}

// AccessReportLineListParams pages a report's lines in subscription order;
// Verdict and PSPID narrow them.
type AccessReportLineListParams struct {
	PageRequest
	Verdict AccessVerdict `form:"verdict"`
	PSPID   PSPID         `form:"psp_id"`
}
