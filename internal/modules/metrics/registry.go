package metrics

import (
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/decline"
	"github.com/open-rails/openrails/internal/disputerules"
	"github.com/open-rails/openrails/internal/incidents"
	"github.com/open-rails/openrails/internal/modules/mrrhistory"
	"github.com/open-rails/openrails/internal/modules/solana/solanasubs"
	"github.com/open-rails/openrails/internal/shared/cadence"
	"github.com/open-rails/openrails/internal/shared/moneyutil"
)

// The registry is the single source of truth for the metrics vocabulary:
// it drives validation, SQL compilation, /schema, and the LLM context doc.
// SQL text comes ONLY from fragments declared here; client strings are bind
// parameters, never SQL.
//
// A funnel is one measure (attempts, rebills, checkouts, payments) whose
// family exposes an outcome or kind dimension, and its rates are ratios over
// slices of it (NumSlice, DenSlice): a rate and the dimension it slices share
// one SQL expression, so they cannot disagree.

// Class is a measure's aggregation class.
type Class = billing.MetricsClass

const (
	ClassAdditive   Class = "additive"   // SUM/COUNT over the grain
	ClassDistinct   Class = "distinct"   // COUNT(DISTINCT ...) per group; non-additive across buckets
	ClassRatio      Class = "ratio"      // numerator/denominator aggregated first, divided per row
	ClassDifference Class = "difference" // Num minus Den, each aggregated first
	ClassProduct    Class = "product"    // Num times Den, each aggregated first
	ClassSnapshot   Class = "snapshot"   // point-in-time; never summed across buckets
	ClassMedian     Class = "median"     // the middle value per group; never summed
)

// Group is the view a measure belongs to.
type Group = billing.MetricsGroup

const (
	GroupBusiness Group = "business" // the health overview and reports
	GroupOps      Group = "ops"      // operator-only telemetry (requires root:metrics:read)
)

// Direction is which way a change is good news.
type Direction = billing.MetricsDirection

const (
	UpIsGood   Direction = "up_is_good"
	DownIsGood Direction = "down_is_good"
	Neutral    Direction = "neutral"
)

// Family is an internal source family: one SQL statement is issued per family
// involved in a query. Invisible to clients.
type Family string

const (
	FamPayments         Family = "payments"           // flow over billing.payments (occurred_at)
	FamUsage            Family = "usage"              // flow over the event store's usage history (day)
	FamUsageCharged     Family = "usage_charged"      // flow over usage history, one row per charge (day)
	FamSubsSnapshot     Family = "subs_snapshot"      // interval reconstruction over subscriptions
	FamRevenue          Family = "revenue"            // recognised revenue, folded in Go from the billing record (revenue.go)
	FamCreditsSold      Family = "credits_sold"       // flow over credit_grants (created_at): what paid grants cost
	FamBalances         Family = "balances"           // deferred revenue, credit money, credit held and owed at t, folded in Go (revenue.go)
	FamRunoff           Family = "runoff"             // what paid lines will still recognise, folded in Go (revenue.go)
	FamDepletion        Family = "depletion"          // per-customer balance vs trailing-7d burn
	FamWebhookHealth    Family = "webhook_health"     // snapshot over psp_sync_state webhook watermarks
	FamSignals          Family = "signals"            // flow over signal_counts' hourly counts
	FamAttempts         Family = "attempts"           // flow over payment_attempts (attempted_at)
	FamRebillCycles     Family = "rebill_cycles"      // cohort over renewals (due_at: the period that came due)
	FamIncidents        Family = "incidents"          // snapshot over incidents: open at t
	FamCheckouts        Family = "checkouts"          // flow over checkouts: purchases frozen for a customer (created_at)
	FamSales            Family = "sales"              // flow over paid checkouts (completed_at)
	FamDisputes         Family = "disputes"           // flow over disputes but fraud warnings (a chargeback when it became one, else disputed_at)
	FamFraudWarnings    Family = "fraud_warnings"     // flow over the fraud warnings in disputes (disputed_at)
	FamNetwork          Family = "network"            // flow over card sales, chargebacks and fraud warnings, by UTC day
	FamNetworkPrior     Family = "network_prior"      // the same, each fact counted a month later
	FamRisk             Family = "risk"               // at-risk MRR at t: its moves before t, state at or after the as-of instant
	FamRiskMoves        Family = "risk_moves"         // flow over at-risk MRR's moves (at)
	FamMRR              Family = "mrr"                // the movements before t; by product their lines, without a currency the customer-level logos
	FamMRRFlows         Family = "mrr_movements"      // flow over the movements by kind (occurred_at)
	FamMRRBase          Family = "mrr_base"           // flow over the movements of the customers with MRR at each period's start: its opening base
	FamMRRTrailing      Family = "mrr_trailing"       // the opening base and its churn over the three months ending at each bucket's end
	FamExpansion        Family = "expansion"          // the opening base's expansion and contraction movements; by product their lines
	FamPlanMoves        Family = "plan_moves"         // subscriptions' moves between plans and the plans they held at each period's start, from the lines
	FamEntries          Family = "entries"            // new customers' movements; by plan or product the lines they entered with
	FamScheduled        Family = "scheduled_mrr"      // scheduled movements still ahead and scheduled changes priced now, by when they take effect
	FamCommitted        Family = "committed"          // the MRR at t of cancel decisions and downgrades pending at t
	FamCommittedNRR     Family = "committed_nrr"      // customer-level cohort-to-end Committed MRR retention over [start, end)
	FamUnconfirmed      Family = "unconfirmed"        // the MRR at t of subscriptions unverified at t (their status history)
	FamMembers          Family = "members"            // customers holding access at t, each in one state
	FamMemberMoves      Family = "member_moves"       // flow over customers' joins and leaves of holding access
	FamCohort           Family = "mrr_cohort"         // movements by cohort month and months since it
	FamCancellations    Family = "cancellations"      // flow over cancel decisions (decided_at)
	FamRenewalsDue      Family = "renewals_due"       // flow over live subscriptions' renewals still ahead (each cycle from current_period_ends_at)
	FamForecast         Family = "forecast"           // the same renewals at the rates of the months before the range, read after them (runForecast)
	FamNewSalesForecast Family = "new_sales_forecast" // projected new sales cash extrapolated from daily initial-sale cash and linear trend (runNewSalesForecast)
	FamFirstPayments    Family = "first_payments"     // first-purchase attempts, card testing left out (compileFirstPayments)
	FamBuyers           Family = "buyers"             // customers' checkouts, dated at their first attempt (compileBuyers)
	FamCardTesting      Family = "card_testing"       // customer-present card attempts, suspected card testers marked (compileCardTesting)
)

// familySpec describes how a family's single statement is assembled.
type familySpec struct {
	Kind     string // "flow" | "snapshot" | "balance" | "depletion"
	From     string // FROM clause (base table + always-on joins), no WHERE
	TimeExpr string // flow: the event-time column (bucket + range predicate)
	// DimJoins: extra JOIN clauses required when a given dimension is used.
	DimJoins map[string]string
	// DimExprs: dimension name -> SQL expression valid in this family.
	DimExprs map[string]string
	// DimValues: a dimension's closed vocabulary in this family, where it
	// differs from the dimension's own (outcome, kind).
	DimValues map[string][]string
	// BaseWhere: family-invariant predicate (no params).
	BaseWhere string
	// With: optional CTE definitions (without leading WITH); supports @merchant.
	With string
	// Calendar: TimeExpr is the UTC midnight of a day (or month) a daily
	// rollup was kept for. It groups as that date in any zone: there is no
	// finer time to regroup.
	Calendar bool
	// AsOf: a flow takes only rows dated by the plan's as-of instant, so a
	// fact dated ahead (a scheduled movement) counts once its date comes.
	AsOf bool
	// Ahead: a flow takes only rows dated after the as-of instant: what is
	// still to happen.
	Ahead bool
	// Compile builds the SQL statement(s) for this family. Non-SQL families
	// (event store, revenue, forecast) leave Compile nil.
	Compile func(compileContext) ([]stmt, error)
}

// Slice restricts a funnel measure to the rows whose dimensions take the
// given values: registry constants, inlined as SQL literals.
type Slice map[string][]string

// Measure is one registry entry.
type Measure struct {
	Name        string
	Class       Class
	Family      Family
	Group       Group     // GroupBusiness when empty
	Direction   Direction // required on every public measure
	Thresholds  []billing.MetricsThreshold
	Description string // one line, token-lean (rides in LLM context)
	Formula     string // /schema formula text
	Unit        string // UnitMoney | "count" | "ratio" | "days" | "seconds"
	// Expr is the aggregate SQL expression (flow + snapshot families).
	Expr string
	// Agg builds a funnel measure's aggregate over the rows an extra
	// predicate admits ("" admits all); it sets Expr and lets rates slice it.
	Agg func(extra string) string
	// Dims are the allowed group-by/filter dimensions (besides time). A
	// sliced ratio without Dims takes its components' dimensions less the
	// sliced ones.
	Dims []string
	// Money marks currency-sensitive measures (implicit currency group-by).
	Money bool
	// Components of a ratio (Num / Den) or a difference (Num - Den):
	// resolved through the registry; may be internal-only measures.
	Num, Den string
	// NumSlice and DenSlice restrict a ratio's components to slices of their
	// funnel measures.
	NumSlice, DenSlice Slice
	// Internal measures are compiler components: not requestable, not in /schema.
	Internal bool
	// SnapshotAtPeriodStart: snapshot evaluated at bucket/range START instead of
	// bucket start/range END (used by churn's denominator).
	SnapshotAtPeriodStart bool
	// ByLine is a FamMRR measure's Expr over the movement lines, read when a
	// query groups or filters by product_id or psp: per subscription.
	ByLine string
	// ByCustomer is a FamMRR measure's Expr over the movements read when a
	// query neither groups nor filters by currency: each customer once.
	ByCustomer string
	// PerMonth is a rate over a period read as a monthly rate: the period's
	// rate p over m months (in the accounting timezone) is 1 - (1 - p)^(1/m).
	// Its period is the bucket's, or with Trailing the three months ending
	// at the bucket's end.
	PerMonth, Trailing bool
	// Prior leaves read the three months before the range, for every
	// bucket: what a forecast over the range assumes.
	Prior bool
	// Complement is a ratio read as 1 less it: a monthly rate's share kept.
	Complement bool
	// Program is the dispute monitoring program whose ratio the measure is.
	Program billing.DisputeProgram
	// Untimed measures take no time grouping (their own dimensions order them).
	Untimed bool
	// Per is a dimension a query groups the measure by or filters to one
	// value of: its sum across that dimension means nothing.
	Per string
	// PerProduct marks a measure counting customers: by product_id each
	// product's figure stands alone (a customer counts in each product it
	// holds), never summed across products.
	PerProduct bool
	// Change is a snapshot's change over a period from the business: the
	// additive measure whose sum over it is the level's movement, what
	// opened in the record left out. A figure's comparison reads it
	// (levelChanges).
	Change string

	// values: each allowed dimension's closed vocabulary on this measure
	// (nil: open), set by registry.
	values map[string][]string
}

// Dimension is one group-by/filter axis.
type Dimension struct {
	Name        string
	Description string
	Values      []string // closed vocabulary when non-nil (validated on filters)
	// Parse validates and canonicalizes one filter value (typed ids); nil
	// accepts any string.
	Parse func(string) (string, error)
}

// typedDimValue accepts exactly the typed id's wire spelling; the bare UUID
// or another kind's prefix is an invalid filter value.
func typedDimValue(parse func(string) (fmt.Stringer, error)) func(string) (string, error) {
	return func(raw string) (string, error) {
		id, err := parse(raw)
		if err != nil {
			return "", err
		}
		if id.String() == "" {
			return "", fmt.Errorf("empty id")
		}
		return id.String(), nil
	}
}

// billKindSQL is what a charge's bill was, from its invoice inv (payments.BillKind):
// initial (a sale, or a subscription's first bill or seat increase), renewal,
// or unknown; money held on a checkout session is a sale's.
func billKindSQL(p, inv string) string {
	return `CASE WHEN ` + p + `.checkout_session_id IS NOT NULL OR ` + inv + `.origin IN ('checkout', 'merchant')
		OR ` + inv + `.subscription_bill_kind IN ('initial', 'adjustment') THEN 'initial'
		WHEN ` + inv + `.subscription_bill_kind = 'renewal' THEN 'renewal' ELSE 'unknown' END`
}

const (
	// A charge has no reversal_kind and exists only once its money moved; a
	// reversal (refund, chargeback, won dispute) names its charge, its kind
	// and its status. Charges and settled reversals count; a pending or
	// failed refund does not.
	settledRow     = `(p.reversal_kind IS NULL OR p.status = 'succeeded')`
	reversalKindOf = `CASE WHEN p.refunded_payment_id IS NULL THEN '%s'
		WHEN p.reversal_kind = 'refund' THEN 'refund'
		WHEN p.reversal_kind = 'chargeback' THEN 'chargeback'
		ELSE 'dispute_reversal' END`
)

// billingCycleExpr is a price's analytics cadence bucket (cadence.CycleLabel).
var billingCycleExpr = cadence.CycleLabelSQL("COALESCE(pr.billing_interval_hours, pr.billing_interval_months * 730)")

// Dimensions is the dimension registry.
var Dimensions = []Dimension{
	{Name: "time", Description: "bucket by the query grain (auto|hour|day|week|month|quarter|year), on the calendar of the merchant's accounting timezone"},
	{Name: "currency", Description: "currency code; added implicitly when a money measure is grouped without a single-currency filter"},
	{Name: "rail", Description: "payment rail: nmi, ccbill, stripe or solana"},
	{Name: "psp", Description: "the PSP's id (psp_…), empty when none"},
	{Name: "account", Description: "where the money sits. On recognized_revenue: subscription_revenue | one_time_revenue | usage_revenue (usage owed as it accrued, and credit spent at its grant's rate) | breakage_revenue (credit that lapsed) (revenue, adding) | refunds | chargebacks | revenue_adjustments (non-cash settlement, usage given back, owed written off, owed repaid from credit below its face) (contra revenue, subtracting). On balance: deferred_revenue (paid service not yet delivered) | deferred_revenue_credit (prepaid credit, in money) | usage_receivable (usage owed) | customer_units (credit held, per unit at face). On cash and payments the revenue account the payment's bill funds: subscription_revenue | one_time_revenue | usage_revenue (a usage invoice or a bill of credit only)", Values: accountValues},
	{Name: "product_id", Description: "product id (prod_<uuid>, the catalog's spelling)", Parse: typedDimValue(func(s string) (fmt.Stringer, error) { return billing.ParseProductID(s) })},
	{Name: "product_group", Description: "what a customer holds as one product: a tier group, whose tiers are one product (tier_group:<name>), else the product (prod_<uuid>)"},
	{Name: "price_id", Description: "immutable price id (product:price:v1)", Parse: typedDimValue(func(s string) (fmt.Stringer, error) { return billing.ParsePriceID(s) })},
	{Name: "billing_cycle", Description: "price cadence: hourly|daily|weekly|monthly|quarterly|semiannual|annual|one_time", Values: []string{"hourly", "daily", "weekly", "monthly", "quarterly", "semiannual", "annual", "one_time"}},
	{Name: "end_reason", Description: "why the subscription ended or is set to end (e.g. user, merchant, dunning_exhausted, unpaid_cutoff, provider_ended, chargeback, refund, upgrade, abandoned, unknown)"},
	{Name: "reversed", Description: "whether a cancellation was later reversed (a resume): true | false", Values: []string{"true", "false"}},
	{Name: "movement", Description: "what moved MRR: new (from none: never having paid for a subscription, or a first currency while another has MRR) | expansion | contraction | churn (to none) | reactivation (from none after MRR, or with none after paying for an earlier subscription, its end known or not) | correction (a prune); on scheduled_mrr churn | contraction | expansion", Values: []string{"new", "expansion", "contraction", "churn", "reactivation", "correction"}},
	{Name: "plan", Description: "the plan a new customer began on: its price's product and price keys (product:price), a price's revisions one plan, a provider's price on the terms of another of its product that one's plan (the same plan through another PSP)"},
	{Name: "from_plan", Description: "the plan a subscription held: its price's product and price keys (product:price), a price's revisions one plan, a provider's price on the terms of another of its product that one's plan"},
	{Name: "to_plan", Description: "the plan a subscription moved to (product:price)"},
	{Name: "plan_move", Description: "a move between plans: upgrade (the subscription's MRR rose) | downgrade (it fell)", Values: []string{"upgrade", "downgrade"}},
	{Name: "churn_type", Description: "why a customer churned: voluntary (their or the merchant's cancel) | chargeback | involuntary (a failed payment) | unknown (an end no one recorded a reason for)", Values: []string{"voluntary", "involuntary", "chargeback", "unknown"}},
	{Name: "cohort", Description: "the month (YYYY-MM, accounting timezone) a customer first had MRR"},
	{Name: "months_since_start", Description: "whole months since the cohort's month: 0 is the cohort's own month"},
	{Name: "basis", Description: "what cohort_retention counts: subscribers (customers with MRR; default) | mrr", Values: []string{"subscribers", "mrr"}},
	{Name: "customer", Description: "the customer id (usage measures)", Parse: typedDimValue(func(s string) (fmt.Stringer, error) { return billing.ParseCustomerID(s) })},
	{Name: "invoker", Description: "the invoker that fired a usage event (usage measures; read from raw usage events, kept 7 days by default, configurable via clickhouse.events_kept_days, so the range must start within them)"},
	{Name: "checkout_outcome", Description: "how a customer's checkout ended, dated at their first attempt: paid_first_try | paid_after_failure (an approval within 7 days of the first failure) | lost (none within 7 days: they gave up) | pending (failed under 7 days ago, nothing approved yet)", Values: checkoutOutcomes},
	{Name: "outcome", Description: "how a funnel's row ended; its values depend on the measure (dim_values): attempts approved | declined (the issuer said no) | refused (the merchant or its gateway refused it first) | error (it did not complete); rebills approved | recovered | lost | open; checkouts paid | abandoned | open; usage succeeded; disputes open | won | lost | closed | unreported; fraud_warnings pending | recorded | refunded | nothing_to_refund | disputed"},
	// Checkouts: from a checkout's creation to its payment, and who paid.
	{Name: "step", Description: "how far a checkout got as of the range end: created | opened (its payment form loaded) | submitted (its customer asked to pay) | paid", Values: checkoutSteps},
	{Name: "surface", Description: "where a checkout was paid: direct (the merchant's page, billing-ui or its own) | pay_url (the hosted payment page) | embedded (the payment page framed on the merchant's site)", Values: []string{"direct", "pay_url", "embedded"}},
	{Name: "origin", Description: "who started a checkout: customer | merchant", Values: []string{"customer", "merchant"}},
	{Name: "purchase_number", Description: "which paid purchase a checkout is for its customer: 1 (their first) | 2 | 3 | 4 | 5+", Values: []string{"1", "2", "3", "4", "5+"}},
	{Name: "country", Description: "the customer's ISO 3166-1 alpha-2 country: the billing address's, else the card's, else the IP's a Cloudflare proxy reported; empty when none. On cash, the country of the checkout that bought the subscription"},
	{Name: "country_source", Description: "which evidence gave country: billing_address | ip (empty when none)", Values: []string{"", "billing_address", "ip"}},
	{Name: "language", Description: "the customer's preferred language as its ISO 639 subtag (en, pt), empty when none"},
	{Name: "attribution_source", Description: "where the merchant says the checkout came from (utm_source), empty when none"},
	{Name: "attribution_medium", Description: "the merchant's attribution medium (utm_medium), empty when none"},
	{Name: "attribution_campaign", Description: "the merchant's attribution campaign (utm_campaign), empty when none"},
	{Name: "attribution_referrer", Description: "the host of the referrer the merchant reported, empty when none"},
	{Name: "attribution_affiliate", Description: "the affiliate the merchant reported, empty when none"},
	{Name: "cash_kind", Description: "what moved the cash: payment | refund | chargeback | dispute_reversal (issuer credit)", Values: []string{"payment", "refund", "chargeback", "dispute_reversal"}},
	{Name: "payment_kind", Description: "sale | refund | chargeback | dispute_reversal", Values: []string{"sale", "refund", "chargeback", "dispute_reversal"}},
	{Name: "event_type", Description: "metered event type (the usage's event_type)"},
	{Name: "card_brand", Description: "card brand on the payment (empty when not card-based)"},
	{Name: "token_type", Description: "credential form presented at charge time: network_token | pan_via_proxy (custodian-held FPAN via proxy) | psp_token (the PSP's own stored credential) | unknown (legacy/non-card); authorization_rate by token_type = the network-token uplift", Values: []string{"network_token", "pan_via_proxy", "psp_token", "unknown"}},
	{Name: "customer_type", Description: "who bought, when the checkout was created: new (a first purchase, never a subscriber) | returning (bought before, or subscribes now) | reactivated (subscribed before, to nothing now); on cash, the payment's own checkout's, empty for renewals", Values: []string{"", "new", "returning", "reactivated"}},
	{Name: "owner", Description: "who collects the subscription: engine (OpenRails) | nmi_schedule (NMI charges, OpenRails duns) | provider (Stripe Billing, CCBill) | none (no subscription)", Values: []string{"engine", "nmi_schedule", "provider", "none"}},
	{Name: "kind", Description: "what was charged; on attempts verify ($0 card verification) | initial | upgrade | rebill (a cycle's first try) | dunning_retry | customer_retry | collection (a usage invoice's); on cash, payments and disputes (the disputed charge) what its invoice billed: initial (a sale, or a subscription's first bill or seat increase) | renewal | unknown (a provider's bill no read dated)"},
	{Name: "network", Description: "card network: visa | mastercard | amex | discover | jcb | diners | unionpay | other | unknown", Values: networkValues},
	{Name: "refund_reason", Description: "why a refund was made (empty on other rows): requested_by_customer | duplicate | fraudulent | fraud_warning (an issuer's fraud report) | dispute_prevention (an RDR resolution) | charged_after_cancel | overpayment (what a payment brought beyond what was due) | other | unknown", Values: refundReasonValues},
	{Name: "dispute_kind", Description: "what a dispute case is: inquiry (nothing withdrawn) | chargeback | prevented (resolved before it was filed) | unknown", Values: []string{"inquiry", "chargeback", "prevented", "unknown"}},
	{Name: "dispute_reason", Description: "the reason family of a dispute's network code or provider reason", Values: disputeReasonValues},
	{Name: "card_entry", Description: "new (card entered in this checkout or card add) | saved", Values: []string{"new", "saved"}},
	{Name: "source", Description: "who sent the attempt: openrails | provider_schedule (the PSP's own schedule) | external", Values: []string{"openrails", "provider_schedule", "external"}},
	{Name: "observed_via", Description: "how OpenRails learned the answer: response | webhook | pull", Values: []string{"response", "webhook", "pull"}},
	{Name: "decline_cause", Description: "who or what refused it: customer | issuer (its discretion) | fraud (suspected) | merchant (or its gateway) | processing | unknown (empty on approvals)", Values: append([]string{""}, declineCauseValues()...)},
	{Name: "reason", Description: "decline reason from the one classifier (empty on approvals)", Values: append([]string{""}, declineReasonValues()...)},
	{Name: "response_code", Description: "the PSP's response code verbatim (group with limit for the top codes)"},
	{Name: "issuer_code", Description: "the issuer's raw answer (NMI processor_response_code); empty until enriched"},
	{Name: "avs_result", Description: "AVS result letter or check (attempts without a value are excluded when grouping)"},
	{Name: "cvv_result", Description: "CVV result letter or check (attempts without a value are excluded when grouping)"},
	{Name: "card_bin", Description: "card BIN (first 6-8 digits): the issuing bank's range (attempts without a BIN are excluded when grouping)"},
	{Name: "advice_code", Description: "the PSP's advice on a refusal, verbatim (Stripe advice_code: do_not_try_again, confirm_card_data, try_again_later; empty otherwise)"},
	{Name: "network_advice_code", Description: "the card network's advice on a refusal, verbatim (Mastercard's Merchant Advice Code: 01 new card data, 02 try later, 03 do not try again, 21 payment canceled, 24-30 retry after; empty otherwise)"},
	{Name: "visa_category", Description: "Visa's category of a refused Visa card's issuer code: 1 never approve | 2 cannot approve now | 3 fix the data | 4 other (empty on approvals, without an issuer code or on another brand)", Values: []string{"", "1", "2", "3", "4"}},
	{Name: "network_transaction_id", Description: "whether a charge on a stored credential sent the network transaction id of its storing transaction: sent (Stripe links its own) | missing | none (no stored credential cited: a new card or the storing charge); on rebills the first attempt's, empty without one", Values: []string{"sent", "missing", "none"}},
	{Name: "first_outcome", Description: "a rebill cycle's first outcome: approved | declined | refused | error | missed | pending (nothing yet)", Values: []string{"approved", "declined", "refused", "error", "missed", "pending"}},
	{Name: "first_decline_cause", Description: "the decline cause of a cycle's failed first attempt (empty otherwise)", Values: append([]string{""}, declineCauseValues()...)},
	{Name: "first_failure_reason", Description: "the decline reason of a cycle's failed first attempt (empty otherwise)"},
	{Name: "miss_reason", Description: "why a cycle's rebill never happened (empty when it did)", Values: []string{"", "refused", "method_unusable", "not_attempted", "provider_skipped", "provider_stalled", "provider_reversed", "provider_unrecorded", "schedule_gone"}},
	{Name: "recovered_by", Description: "what collected a cycle whose first outcome failed: dunning_retry | customer_retry | updated_card | late_provider_charge (empty otherwise)", Values: []string{"", "dunning_retry", "customer_retry", "updated_card", "late_provider_charge"}},
	{Name: "recovery_attempt", Description: "the attempt that collected a failed cycle, counting the first: 1 (a missed cycle's first attempt) | 2 | 3 | 4 | 5+ (empty otherwise)", Values: []string{"", "1", "2", "3", "4", "5+"}},
	{Name: "days_to_recover", Description: "whole days from a cycle's first failure to its collection (empty otherwise)"},
	{Name: "rebill_number", Description: "which renewal cycle this is for its subscription in due order: 1 (its first renewal) | 2 | 3 | 4 | 5+", Values: []string{"1", "2", "3", "4", "5+"}},
	// Incidents: problems OpenRails found.
	{Name: "incident_type", Description: "incident type, e.g. operation.unsettled or pull.subscription.mismatch"},
	{Name: "incident_group", Description: "orphaned (payment without access) | freeloader (access without payment) | duplicate_coverage (the same coverage paid twice) | other", Values: []string{"orphaned", "freeloader", "duplicate_coverage", "other"}},
	{Name: "severity", Description: "incident severity", Values: []string{"critical", "high", "medium", "low"}},
	{Name: "needs_person", Description: "true (a person is told) | false (OpenRails is repairing it)", Values: []string{"true", "false"}},
	{Name: "member_state", Description: "a member's one state at t, the first that holds: at_risk (dunning, delinquent, or a card expiring before the renewal) | leaving (a decided cancel) | unknown (a subscription its provider has not confirmed) | new (a customer's first subscription period) | returning (a returning customer's first period on a new subscription) | stable (a later period) | no_subscription (grants, comps and one-off purchases)", Values: MemberStates},
	{Name: "risk_reason", Description: "why MRR is at risk: past_due | needs_payment_method | unverified (a read of its provider could not confirm it; awaiting the provider is no risk) | card_expiring (its card expires before the renewal; never before one its source only claims, an unverified provider-run subscription's) | delinquent (its customer, in its currency); card_expiring and delinquent are read now only", Values: riskReasonValues()},
}

// A payment settles its whole invoice, not each line independently. Attribute
// it to a price only when every line names the same price. Multi-price and
// non-catalog bills remain unassigned rather than multiplying payment money.
const paymentPriceJoin = `LEFT JOIN LATERAL (
  SELECT min(l.price_id::text)::uuid AS price_id
  FROM (
    SELECT il.price_id FROM billing.invoice_lines il WHERE il.merchant_id=p.merchant_id AND il.invoice_id=p.invoice_id
    UNION ALL
    SELECT sl.price_id FROM billing.checkout_session_lines sl WHERE sl.merchant_id=p.merchant_id AND sl.checkout_session_id=p.checkout_session_id
  ) l
  HAVING count(*) = count(l.price_id) AND count(DISTINCT l.price_id)=1
) paid_line ON true
LEFT JOIN billing.prices pr ON pr.merchant_id=p.merchant_id AND pr.id=paid_line.price_id`

var (
	attemptOutcomes = attemptOutcomeValues()
	usageOutcomes   = []string{"succeeded"}
	networkValues   = []string{"visa", "mastercard", "amex", "discover", "jcb", "diners", "unionpay", "other", "unknown"}
	// Sales and other reversals have no reason: "".
	refundReasonValues  = []string{"", "requested_by_customer", "duplicate", "fraudulent", "fraud_warning", "dispute_prevention", "charged_after_cancel", "overpayment", "other", "unknown"}
	disputeReasonValues = []string{"fraud", "unrecognized", "not_received", "canceled_recurring", "not_as_described", "credit_not_processed", "duplicate", "processing_error", "authorization", "other", "unknown"}
)

// checkoutFacts projects a checkout's recorded reporting dimensions.
func checkoutFacts(o string) map[string]string {
	return map[string]string{
		"customer_type":         `COALESCE(` + o + `.customer_type, '')`,
		"country":               `COALESCE(` + o + `.billing_country, ` + o + `.ip_country, '')`,
		"country_source":        `CASE WHEN ` + o + `.billing_country IS NOT NULL THEN 'billing_address' WHEN ` + o + `.ip_country IS NOT NULL THEN 'ip' ELSE '' END`,
		"language":              `COALESCE(split_part(` + o + `.language, '-', 1), '')`,
		"attribution_source":    `COALESCE(` + o + `.attribution_source, '')`,
		"attribution_medium":    `COALESCE(` + o + `.attribution_medium, '')`,
		"attribution_campaign":  `COALESCE(` + o + `.attribution_campaign, '')`,
		"attribution_referrer":  `COALESCE(` + o + `.attribution_referrer, '')`,
		"attribution_affiliate": `COALESCE(` + o + `.attribution_affiliate, '')`,
	}
}

// checkoutRows are the checkout sessions as the funnel reads them: paid once
// complete, and expiring only while no payment is processing.
const checkoutRows = `(
	SELECT id, merchant_id, customer_id, origin, currency, total, created_at, completed_at,
		expired_at, CASE WHEN payment_status <> 'processing' THEN expires_at END AS expires_at,
		opened_at, submitted_at, embedded, pay_url_secret_hash, purchase_number, customer_type, billing_country,
		ip_country, language, attribution_source, attribution_medium, attribution_campaign,
		attribution_referrer, attribution_affiliate, invoice_id, status = 'complete' AS paid
	FROM billing.checkout_sessions WHERE status <> 'draft'
) o`

// checkoutOf selects the checkout a payment is reported under: the session it
// paid (its invoice, or money held on it), or the one that bought the
// subscription a renewal's invoice bills.
const checkoutOf = `LEFT JOIN billing.invoices paid_invoice ON paid_invoice.merchant_id = p.merchant_id AND paid_invoice.id = p.invoice_id
LEFT JOIN billing.checkout_sessions co ON co.merchant_id = p.merchant_id
	AND co.id = COALESCE(p.checkout_session_id, paid_invoice.checkout_session_id)`

// checkoutPriceJoin attributes a checkout to a price when every line names
// the same one, as payments do.
const checkoutPriceJoin = `LEFT JOIN LATERAL (
  SELECT min(sl.price_id::text)::uuid AS price_id
  FROM billing.checkout_session_lines sl
  WHERE sl.merchant_id=o.merchant_id AND sl.checkout_session_id=o.id
  HAVING count(DISTINCT sl.price_id)=1
) checkout_line ON true
LEFT JOIN billing.prices opr ON opr.merchant_id=o.merchant_id AND opr.id=checkout_line.price_id`

// A checkout's own dimensions, on checkouts and sales.
func checkoutDimExprs(extra map[string]string) map[string]string {
	out := checkoutFacts("o")
	for k, v := range map[string]string{
		"currency":        `o.currency`,
		"origin":          `o.origin`,
		"surface":         `CASE WHEN o.embedded THEN 'embedded' WHEN o.pay_url_secret_hash IS NOT NULL THEN 'pay_url' ELSE 'direct' END`,
		"purchase_number": `CASE WHEN o.purchase_number >= 5 THEN '5+' ELSE o.purchase_number::text END`,
		"product_id":      `COALESCE('prod_' || opr.product_id::text, '')`,
		"price_id":        `COALESCE(opr.public_id, '')`,
	} {
		out[k] = v
	}
	for k, v := range extra {
		out[k] = v
	}
	return out
}

// checkoutSteps is the funnel a checkout goes down, in order.
var checkoutSteps = []string{"created", "opened", "submitted", "paid"}

// A checkout's furthest step and outcome as of the range end: paid once
// completed, abandoned once closed or past its expiry, open otherwise.
const (
	checkoutStep = `CASE WHEN o.completed_at <= @to THEN 'paid' WHEN o.submitted_at <= @to THEN 'submitted'
		WHEN o.opened_at <= @to THEN 'opened' ELSE 'created' END`
	checkoutOutcome = `CASE WHEN o.completed_at <= @to THEN 'paid'
		WHEN COALESCE(o.expired_at, o.expires_at) <= @to THEN 'abandoned' ELSE 'open' END`
)

func checkoutJoins() map[string]string {
	return map[string]string{"product_id": checkoutPriceJoin, "price_id": checkoutPriceJoin}
}

// paymentJoins are the payments family's joins: the price a payment's invoice
// sold, and the checkout it is reported under.
func paymentJoins() map[string]string {
	out := map[string]string{"product_id": paymentPriceJoin, "price_id": paymentPriceJoin, "billing_cycle": paymentPriceJoin, "kind": checkoutOf}
	for d := range checkoutFacts("co") {
		out[d] = checkoutOf
	}
	return out
}

// paymentDimExprs are the payments family's dimensions, the checkout's facts
// among them.
func paymentDimExprs() map[string]string {
	out := checkoutFacts("co")
	for k, v := range map[string]string{
		"currency":      `p.currency`,
		"rail":          `p.rail`,
		"psp":           `COALESCE('psp_' || p.psp_id::text, '')`,
		"account":       paymentAccount,
		"product_id":    `COALESCE('prod_' || pr.product_id::text, '')`,
		"price_id":      `pr.public_id`,
		"billing_cycle": billingCycleExpr,
		"card_brand":    `COALESCE(p.card_brand, '')`,
		"token_type":    `COALESCE(p.token_type, 'unknown')`,
		"kind":          billKindSQL("p", "paid_invoice"),
		"cash_kind":     fmt.Sprintf(reversalKindOf, "payment"),
		"payment_kind":  fmt.Sprintf(reversalKindOf, "sale"),
		"network":       disputerules.NetworkSQL("p.card_brand"),
		"refund_reason": `COALESCE(p.refund_reason, '')`,
		// A renewal's payment bought nothing new: no customer type.
		"customer_type": `COALESCE(CASE WHEN co.invoice_id = paid_invoice.id OR p.checkout_session_id IS NOT NULL THEN co.customer_type END, '')`,
	} {
		out[k] = v
	}
	return out
}

// networkFacts is what the monitoring programs count, a row a fact, as the
// dispute monitor reads it (ListNetworkActivity): a settled card sale, a
// chargeback when it became one, a fraud warning when it was reported. at
// is the fact's instant; the range bounds each part on its own time index.
func networkFacts(alias string) string {
	return `(SELECT p.merchant_id, p.psp_id, p.rail, ` + disputerules.NetworkSQL("p.card_brand") + ` AS network, p.occurred_at AS at,
		1 AS sales, 0 AS chargebacks, 0 AS fraud_warnings
	FROM billing.payments p
	WHERE p.psp_id IS NOT NULL AND p.channel = 'rail' AND p.rail IN ('nmi', 'stripe', 'ccbill') AND p.deleted_at IS NULL
		AND p.reversal_kind IS NULL AND p.amount > 0
	UNION ALL
	SELECT d.merchant_id, d.psp_id, d.rail, d.network, d.chargeback_at, 0, 1, 0
	FROM billing.disputes d WHERE d.chargeback_at IS NOT NULL
	UNION ALL
	SELECT d.merchant_id, d.psp_id, d.rail, d.network, d.disputed_at, 0, 0, 1
	FROM billing.disputes d WHERE d.kind = 'fraud_warning') ` + alias
}

// families declares each family's SQL skeleton inputs.
var families = map[Family]familySpec{
	// At-risk MRR's moves: what enters at risk less what leaves it. Without
	// risk_reason, those of reason any, so a subscription counts once; by it,
	// each status reason's.
	FamRiskMoves: {
		Kind:     "risk_moves",
		From:     `mrr_rk x`,
		TimeExpr: `x.at`,
		AsOf:     true,
		DimExprs: map[string]string{"currency": `x.currency`, "risk_reason": `x.reason`, "product_id": `'prod_' || x.product_id::text`, "product_group": productGroupKey("x")},
	},
	// MRR at t is the movements dated before it: a scheduled movement (a
	// cancellation at period end) counts once its date passes. By product it
	// is the lines; without a currency, customers count once. Each churn_type
	// sees every subscriber, so a rate by it divides by all.
	FamMRR: {
		Kind:     "mrr",
		From:     `mrr_mv m`,
		DimExprs: map[string]string{"currency": `m.currency`, "churn_type": `ct.churn_type`, "product_id": `'prod_' || l.product_id::text`, "psp": `'psp_' || s.psp_id::text`},
	},
	FamMRRFlows: {
		Kind:     "flow",
		From:     `mrr_mv m`,
		TimeExpr: `m.occurred_at`,
		DimExprs: map[string]string{"currency": `m.currency`, "movement": `m.kind`, "churn_type": movementChurnType, "product_id": `m.product`, "product_group": `m.product`},
		AsOf:     true,
	},
	// A period's opening base is the customers whose run of MRR began before
	// it: a movement is the base's unless its customer gained MRR from none
	// earlier in the period. By psp, the subscriptions on each PSP from the
	// movement lines.
	FamMRRBase: {
		Kind:     "mrr_base",
		From:     `mrr_mv m`,
		TimeExpr: `m.occurred_at`,
		DimExprs: map[string]string{"currency": `mv.currency`, "churn_type": `ct.churn_type`, "psp": `mv.psp`, "product_id": `mv.product`, "product_group": `mv.product`},
	},
	// The opening base's expansion and contraction (compileExpansion).
	FamExpansion: {
		Kind:      "expansion",
		TimeExpr:  `m.occurred_at`,
		DimExprs:  map[string]string{"currency": `x.currency`, "movement": `x.kind`, "product_id": `x.product`, "product_group": `x.product`},
		DimValues: map[string][]string{"movement": {"expansion", "contraction"}},
	},
	// Moves between plans and the plans held as each period began
	// (compilePlanMoves).
	FamPlanMoves: {
		Kind:     "plan_moves",
		DimExprs: map[string]string{"from_plan": `x.from_plan`, "to_plan": `x.to_plan`, "plan_move": `x.plan_move`},
	},
	// New customers and what they began on (compileEntries).
	FamEntries: {
		Kind:     "entries",
		TimeExpr: `m.occurred_at`,
		DimExprs: map[string]string{"currency": `x.currency`, "plan": `x.plan`, "product_id": `x.product`, "product_group": `x.product`},
	},
	// Each window is the three months ending at a bucket's end, labelled by
	// the bucket.
	FamMRRTrailing: {
		Kind:     "trailing",
		From:     `mrr_mv m`,
		DimExprs: map[string]string{"currency": `s.currency`, "product_id": `s.product`, "product_group": `s.product`},
	},
	FamScheduled: {
		Kind:      "scheduled",
		From:      `mrr_mv m`,
		DimExprs:  map[string]string{"currency": `x.currency`, "movement": `x.kind`, "product_id": `x.product`, "product_group": `x.product`},
		DimValues: map[string][]string{"movement": {"churn", "contraction", "expansion"}},
	},
	// What was scheduled by t to leave after it: each subscription with an
	// open cancel decision at its MRR at t, each pending downgrade by what it
	// takes away (compileCommitted).
	FamCommitted: {
		Kind:     "committed",
		DimExprs: map[string]string{"currency": `x.currency`},
	},
	// Customer-level cohort-to-end Committed MRR retention over [start, end),
	// including within-window reactivations (compileCommittedNRR).
	FamCommittedNRR: {
		Kind:     "committed_nrr",
		DimExprs: map[string]string{"currency": `cur.currency`},
	},
	FamUnconfirmed: {
		Kind:     "unconfirmed",
		DimExprs: map[string]string{"currency": `x.currency`},
	},
	// Each member's joins and leaves of holding access (compileMemberMoves).
	FamMemberMoves: {
		Kind: "member_moves",
	},
	FamMembers: {
		Kind:      "members",
		DimExprs:  map[string]string{"member_state": `grid.rank`},
		DimValues: map[string][]string{"member_state": MemberStates},
	},
	// A live subscription's next charge: its price for its seats, or the
	// scheduled change its renewal applies.
	FamRenewalsDue: {
		Kind:      "flow",
		With:      renewalsWith,
		From:      renewalsFrom,
		TimeExpr:  `d.due_at`,
		BaseWhere: renewalsWhere,
		Ahead:     true,
		DimExprs: map[string]string{
			"currency":      `COALESCE(np.currency, pr.currency)`,
			"rail":          `s.rail`,
			"psp":           `'psp_' || s.psp_id::text`,
			"product_id":    `'prod_' || COALESCE(np.product_id, pr.product_id)::text`,
			"product_group": productGroupOf("s.merchant_id", "COALESCE(np.product_id, pr.product_id)"),
			"price_id":      `COALESCE(np.public_id, pr.public_id)`,
		},
	},
	// The same renewals, each at what it is expected to bring: the rates of
	// the three months before the range ride in forecast_rates (runForecast).
	FamForecast: {
		Kind:      "flow",
		With:      renewalsWith,
		From:      renewalsFrom + "\n\t\tLEFT JOIN forecast_rates rt ON rt.currency = COALESCE(np.currency, pr.currency)",
		TimeExpr:  `d.due_at`,
		BaseWhere: renewalsWhere,
		Ahead:     true,
		DimExprs: map[string]string{
			"currency":      `COALESCE(np.currency, pr.currency)`,
			"product_id":    `'prod_' || COALESCE(np.product_id, pr.product_id)::text`,
			"product_group": productGroupOf("s.merchant_id", "COALESCE(np.product_id, pr.product_id)"),
		},
	},
	// Projected new sales cash extrapolated from daily initial-sale cash in the
	// three months before the range (runNewSalesForecast).
	FamNewSalesForecast: {
		Kind: "new_sales_forecast",
		DimExprs: map[string]string{
			"currency":      `p.currency`,
			"product_id":    `COALESCE('prod_' || pr.product_id::text, '')`,
			"product_group": `COALESCE(` + productGroupOf("p.merchant_id", "pr.product_id") + `, '')`,
		},
	},
	FamCohort: {
		Kind:     "cohort",
		From:     `mrr_mv m`,
		DimExprs: map[string]string{"currency": `m.currency`},
	},
	// A cancel decision of a paying subscription: its move into canceled,
	// dated by its source, else the earliest evidence; a resume reverses it.
	FamCancellations: {
		Kind: "flow",
		From: `mrr_ep_items sc
		JOIN billing.subscriptions s ON s.merchant_id = sc.merchant_id AND s.id = sc.subscription_id`,
		TimeExpr: `sc.decided_at`,
		DimJoins: map[string]string{
			"currency": `LEFT JOIN billing.prices pr ON pr.merchant_id = s.merchant_id AND pr.id = s.price_id`,
			"price_id": `LEFT JOIN billing.prices pr ON pr.merchant_id = s.merchant_id AND pr.id = s.price_id`,
		},
		DimExprs: map[string]string{
			"currency":   `COALESCE(pr.currency, '')`,
			"rail":       `s.rail`,
			"psp":        `COALESCE('psp_' || s.psp_id::text, '')`,
			"product_id": `'prod_' || s.product_id::text`,
			"price_id":   `COALESCE(pr.public_id, '')`,
			"end_reason": `COALESCE(sc.end_reason, 'unknown')`,
			"reversed":   `CASE WHEN sc.reversed_at IS NULL THEN 'false' ELSE 'true' END`,
		},
	},
	// At-risk MRR at a past t is its moves before t (reason any counts a
	// subscription once); at t from the as-of instant on, state says
	// (mrrhistory.RiskNowSQL), card_expiring and delinquent included.
	FamRisk: {
		Kind: "risk",
		From: `mrr_rk e`,
		DimExprs: map[string]string{
			"currency":    `x.currency`,
			"risk_reason": `x.reason`,
		},
	},
	FamCheckouts: {
		Kind:     "flow",
		From:     checkoutRows,
		TimeExpr: `o.created_at`,
		// Checkouts from their instrumentation, with something to pay.
		BaseWhere: `o.purchase_number IS NOT NULL AND o.total > 0`,
		DimJoins:  checkoutJoins(),
		DimExprs:  checkoutDimExprs(map[string]string{"step": checkoutStep, "outcome": checkoutOutcome}),
		DimValues: map[string][]string{"outcome": {"paid", "abandoned", "open"}},
	},
	FamSales: {
		Kind:      "flow",
		From:      checkoutRows,
		TimeExpr:  `o.completed_at`,
		BaseWhere: `o.paid AND o.purchase_number IS NOT NULL AND o.completed_at IS NOT NULL`,
		DimJoins:  checkoutJoins(),
		DimExprs:  checkoutDimExprs(nil),
	},
	FamPayments: {
		Kind:      "flow",
		From:      `billing.payments p`,
		TimeExpr:  `p.occurred_at`,
		BaseWhere: `NOT ` + moneyutil.ExcludedTestPSP("p.merchant_id", "p.psp_id"),
		DimJoins:  paymentJoins(),
		DimExprs:  paymentDimExprs(),
		DimValues: map[string][]string{"kind": {"initial", "renewal", "unknown"}, "account": paymentAccounts},
	},
	FamDisputes: {
		Kind:      "flow",
		From:      `billing.disputes d`,
		TimeExpr:  `COALESCE(d.chargeback_at, d.disputed_at)`,
		BaseWhere: `d.kind <> 'fraud_warning' AND NOT ` + moneyutil.ExcludedTestPSP("d.merchant_id", "d.psp_id"),
		DimJoins: map[string]string{
			"kind": `LEFT JOIN billing.payments dp ON dp.merchant_id = d.merchant_id AND dp.id = d.payment_id
				LEFT JOIN billing.invoices di ON di.merchant_id = dp.merchant_id AND di.id = dp.invoice_id`,
		},
		DimExprs: map[string]string{
			"currency":       `COALESCE(d.currency, '')`,
			"rail":           `d.rail`,
			"psp":            `'psp_' || d.psp_id::text`,
			"network":        `d.network`,
			"kind":           `CASE WHEN dp.id IS NULL THEN 'unknown' ELSE ` + billKindSQL("dp", "di") + ` END`,
			"dispute_kind":   `d.kind`,
			"dispute_reason": `d.reason`,
			"outcome":        `d.status`,
		},
		DimValues: map[string][]string{"kind": {"initial", "renewal", "unknown"}, "outcome": {"open", "won", "lost", "closed", "unreported"}},
	},
	FamFraudWarnings: {
		Kind:      "flow",
		From:      `billing.disputes fw`,
		TimeExpr:  `fw.disputed_at`,
		BaseWhere: `fw.kind = 'fraud_warning'`,
		DimExprs: map[string]string{
			"currency": `COALESCE(fw.currency, '')`,
			"rail":     `fw.rail`,
			"psp":      `'psp_' || fw.psp_id::text`,
			"network":  `fw.network`,
			"outcome":  `fw.response`,
		},
		DimValues: map[string][]string{"outcome": {"pending", "recorded", "refunded", "nothing_to_refund", "disputed"}},
	},
	// What the monitoring programs divide, per card PSP and network, by UTC
	// day as the dispute monitor counts it, read from the records.
	FamNetwork: {
		Kind:     "flow",
		From:     networkFacts("na"),
		TimeExpr: `na.at`,
		Calendar: true,
		DimExprs: map[string]string{
			"rail": `na.rail`,
			"psp":  `'psp_' || na.psp_id::text`,
		},
	},
	// The month before's, for a ratio over the previous month's sales. The
	// shifted day is no index's, so the read is first bounded to the days
	// that can shift into the range.
	FamNetworkPrior: {
		Kind:      "flow",
		From:      networkFacts("nap"),
		TimeExpr:  `(((nap.at AT TIME ZONE 'UTC') + interval '1 month') AT TIME ZONE 'UTC')`,
		BaseWhere: `nap.at >= @from - interval '768 hours' AND nap.at < @to`,
		Calendar:  true,
		DimExprs: map[string]string{
			"rail": `nap.rail`,
			"psp":  `'psp_' || nap.psp_id::text`,
		},
	},
	// Usage is the event store's history at intake's prices (usage.go), or
	// by invoker its raw events: each row once for what it charged and once
	// for what grace forgave, so charge splits one total. The expressions
	// name its columns.
	FamUsage: {
		Kind: "store",
		DimExprs: map[string]string{
			"currency":   `currency`,
			"customer":   `customer_id`,
			"invoker":    `invoker`,
			"outcome":    `outcome`,
			"event_type": `event_type`,
		},
		DimValues: map[string][]string{"outcome": usageOutcomes},
	},
	FamUsageCharged: {
		Kind: "store",
		DimExprs: map[string]string{
			"currency":   `currency`,
			"customer":   `customer_id`,
			"invoker":    `invoker`,
			"outcome":    `outcome`,
			"event_type": `event_type`,
		},
		DimValues: map[string][]string{"outcome": usageOutcomes},
	},
	FamSubsSnapshot: {
		Kind: "snapshot",
		From: `billing.subscriptions s LEFT JOIN billing.prices pr ON pr.merchant_id = s.merchant_id AND pr.id = s.price_id`,
		// Interval predicate: sub existed at t, from its start to its end.
		BaseWhere: `s.started_at <= edge.bucket AND (s.ended_at IS NULL OR s.ended_at > edge.bucket)`,
		DimJoins:  map[string]string{},
		DimExprs: map[string]string{
			"currency":      `COALESCE(pr.currency, '')`,
			"rail":          `s.rail`,
			"psp":           `COALESCE('psp_' || s.psp_id::text, '')`,
			"product_id":    `'prod_' || s.product_id::text`,
			"price_id":      `COALESCE(pr.public_id, '')`,
			"billing_cycle": billingCycleExpr,
		},
	},
	// Revenue recognised on read, signed by account: revenue adds, contra
	// revenue subtracts (revenue.go).
	FamRevenue: {
		Kind:      "revenue",
		DimValues: map[string][]string{"account": incomeAccounts},
	},
	// What a paid wallet grant cost (or an import declared it paid), as it was
	// made.
	FamCreditsSold: {
		Kind:      "flow",
		From:      `billing.credit_grants cl`,
		TimeExpr:  `cl.created_at`,
		BaseWhere: `cl.paid_amount > 0 AND cl.source <> 'commit_rollover' AND NOT ` + moneyutil.ExcludedTestGrant("cl.merchant_id", "cl.payment_id"),
		DimExprs: map[string]string{
			"currency":   `cl.paid_currency`,
			"product_id": `COALESCE('prod_' || cl.product_id::text, '')`,
		},
	},
	// The waterfall: what paid lines will still recognise (revenue.go).
	FamRunoff: {
		Kind:      "revenue",
		DimValues: map[string][]string{"account": {"subscription_revenue", "one_time_revenue"}},
	},
	// Balances at t (revenue.go).
	FamBalances: {
		Kind:      "revenue",
		DimValues: map[string][]string{"account": balanceAccounts},
	},
	FamDepletion: {
		Kind: "depletion",
	},
	FamWebhookHealth: {
		Kind: "snapshot",
		From: `billing.psp_sync_state wh
		LEFT JOIN billing.psps whp ON whp.merchant_id = wh.merchant_id AND whp.id = wh.psp_id
		LEFT JOIN billing.card_vaults whc ON whc.merchant_id = wh.merchant_id AND whc.id = wh.card_vault_id`,
		DimExprs: map[string]string{
			"rail": `COALESCE(whp.rail, whc.kind)`,
			"psp":  `COALESCE('psp_' || wh.psp_id::text, '')`,
		},
	},
	// A source's subject is psp_<id> or custodian:<id> (signals.PSP,
	// signals.Custodian).
	FamSignals: {
		Kind: "flow",
		From: `billing.signal_counts sg
		LEFT JOIN billing.psps sgp ON sgp.merchant_id = sg.merchant_id AND 'psp_' || sgp.id::text = sg.subject
		LEFT JOIN billing.card_vaults sgc ON sgc.merchant_id = sg.merchant_id AND 'custodian:' || sgc.id::text = sg.subject`,
		TimeExpr:  `sg.hour_at`,
		BaseWhere: `sg.signal IN ('webhook.rejected', 'webhook.drift')`,
		DimExprs: map[string]string{
			"rail": `COALESCE(sgp.rail, sgc.kind)`,
			"psp":  `CASE WHEN sgp.id IS NULL THEN '' ELSE sg.subject END`,
		},
	},
	FamAttempts: {
		Kind:     "flow",
		From:     `billing.payment_attempts a`,
		TimeExpr: `a.attempted_at`,
		DimExprs: map[string]string{
			"currency":               `COALESCE(a.currency, '')`,
			"rail":                   `a.rail`,
			"psp":                    `COALESCE('psp_' || a.psp_id::text, '')`,
			"owner":                  `a.owner`,
			"kind":                   `a.kind`,
			"card_entry":             `a.card_entry`,
			"source":                 `a.source`,
			"observed_via":           `a.observed_via`,
			"decline_cause":          `COALESCE(a.decline_cause, '')`,
			"reason":                 `COALESCE(a.reason, '')`,
			"response_code":          `COALESCE(a.response_code, '')`,
			"issuer_code":            `COALESCE(a.issuer_code, '')`,
			"avs_result":             `NULLIF(a.avs_result, '')`,
			"cvv_result":             `NULLIF(a.cvv_result, '')`,
			"card_brand":             `COALESCE(a.card_brand, '')`,
			"card_bin":               `NULLIF(a.card_bin, '')`,
			"token_type":             `COALESCE(a.token_type, 'unknown')`,
			"outcome":                `a.outcome`,
			"advice_code":            `COALESCE(a.advice_code, '')`,
			"network_advice_code":    `COALESCE(a.network_advice_code, '')`,
			"visa_category":          visaCategory("a"),
			"network_transaction_id": networkTransactionID("a"),
		},
		DimValues: map[string][]string{
			"kind":    {"verify", "initial", "upgrade", "rebill", "dunning_retry", "customer_retry", "collection"},
			"outcome": attemptOutcomes,
		},
	},
	FamFirstPayments: {
		Kind:     "first_payments",
		TimeExpr: `x.at`,
		DimExprs: map[string]string{
			"decline_cause": `x.cause`,
			"rail":          `x.rail`,
			"psp":           `'psp_' || x.psp_id::text`,
			"product_id":    `x.product`,
			"product_group": `x.product`,
		},
	},
	FamBuyers: {
		Kind:      "buyers",
		TimeExpr:  `x.at`,
		DimExprs:  map[string]string{"checkout_outcome": `x.outcome`, "psp": `COALESCE('psp_' || x.psp_id::text, '')`, "product_id": `x.product`, "product_group": `x.product`},
		DimValues: map[string][]string{"checkout_outcome": checkoutOutcomes},
	},
	FamCardTesting: {
		Kind:     "card_testing",
		TimeExpr: `x.at`,
		DimExprs: map[string]string{"psp": `COALESCE('psp_' || x.psp_id::text, '')`},
	},
	FamRebillCycles: {
		Kind:     "flow",
		With:     rebillCyclesWith,
		From:     rebillCyclesFrom,
		TimeExpr: `cy.due_at`,
		DimJoins: map[string]string{
			"rebill_number": rebillNumberJoin,
		},
		DimExprs: map[string]string{
			"currency":               `cy.currency`,
			"rail":                   `cy.rail`,
			"psp":                    `COALESCE('psp_' || cy.psp_id::text, '')`,
			"owner":                  `cy.owner`,
			"outcome":                rebillOutcome,
			"first_outcome":          `cy.first_outcome`,
			"first_decline_cause":    `COALESCE(cy.first_cause, '')`,
			"card_brand":             `COALESCE(cy.first_card_brand, '')`,
			"card_bin":               `NULLIF(cy.first_card_bin, '')`,
			"token_type":             `COALESCE(cy.first_token_type, 'unknown')`,
			"network_transaction_id": `COALESCE(cy.first_transaction_link, '')`,
			"first_failure_reason":   `COALESCE(cy.first_reason, '')`,
			"miss_reason":            `COALESCE(cy.miss_reason, '')`,
			"recovered_by":           `cy.recovered_by`,
			"product_id":             `COALESCE('prod_' || cy.product_id::text, '')`,
			"product_group":          `COALESCE(` + productGroupKey("cy") + `, '')`,
			"recovery_attempt": `CASE WHEN NOT cy.first_failed OR cy.won_ordinal IS NULL THEN ''
				WHEN cy.won_ordinal >= 5 THEN '5+' ELSE cy.won_ordinal::text END`,
			"days_to_recover": `CASE WHEN NOT cy.first_failed OR cy.won_at IS NULL THEN ''
				ELSE floor(EXTRACT(EPOCH FROM cy.won_at - COALESCE(cy.missed_at, cy.first_at)) / 86400)::bigint::text END`,
			"rebill_number": `CASE WHEN rnum.rebill_number >= 5 THEN '5+' ELSE rnum.rebill_number::text END`,
		},
		DimValues: map[string][]string{"outcome": {"approved", "recovered", "lost", "open"}, "network_transaction_id": {"", "sent", "missing", "none"}},
	},
	FamIncidents: {
		Kind: "snapshot",
		From: `billing.incidents f`,
		// Open at t: seen by t and unresolved then. An incident that reopened
		// counts from its first sighting. Deployment/ops-audience incident
		// types are excluded from merchant-facing incident counts.
		BaseWhere: merchantIncidentWhere(),
		DimExprs: map[string]string{
			"incident_type":  `f.type`,
			"incident_group": incidentGroup,
			"severity":       `f.severity`,
			"needs_person":   `CASE WHEN f.needs_person THEN 'true' ELSE 'false' END`,
		},
	},
}

// A renewal the engine owns is missed when nothing attempted it by its
// deadline after the period ended and none is in flight: the due pass admits
// one within minutes, and a Solana one's pull runs PullMargin after the
// boundary. Read as of the query, never recorded.
const (
	EngineRenewalDeadline = time.Hour
	SolanaRenewalDeadline = solanasubs.PullMargin + EngineRenewalDeadline
)

// rebillCyclesWith scans payment_attempts and renewal_missed changes once for
// the query's merchant and due window, collapsing first-attempt, stated
// currency, and winning-attempt (with its ordinal) facts in a single windowed
// pass instead of repeated per-cycle LATERAL probes and nested counts.
var rebillCyclesWith = `rebill_attempts AS (
		SELECT x.merchant_id, x.subscription_id, x.renewal_due_at AS due_at,
			any_value(x.psp_id) FILTER (WHERE x.rn = 1) AS first_psp_id,
			any_value(x.rail) FILTER (WHERE x.rn = 1) AS first_rail,
			any_value(x.owner) FILTER (WHERE x.rn = 1) AS first_owner,
			any_value(x.outcome) FILTER (WHERE x.rn = 1) AS first_outcome,
			any_value(x.decline_cause) FILTER (WHERE x.rn = 1) AS first_cause,
			any_value(x.reason) FILTER (WHERE x.rn = 1) AS first_reason,
			any_value(x.attempted_at) FILTER (WHERE x.rn = 1) AS first_at,
			any_value(x.card_brand) FILTER (WHERE x.rn = 1) AS first_card_brand,
			any_value(x.card_bin) FILTER (WHERE x.rn = 1) AS first_card_bin,
			any_value(x.token_type) FILTER (WHERE x.rn = 1) AS first_token_type,
			any_value(x.transaction_link) FILTER (WHERE x.rn = 1) AS first_transaction_link,
			any_value(x.currency) FILTER (WHERE x.rn = x.cur_rn) AS cur_currency,
			any_value(x.id) FILTER (WHERE x.rn = x.won_rn) AS won_id,
			any_value(x.kind) FILTER (WHERE x.rn = x.won_rn) AS won_kind,
			any_value(x.source) FILTER (WHERE x.rn = x.won_rn) AS won_source,
			any_value(x.attempted_at) FILTER (WHERE x.rn = x.won_rn) AS won_at,
			any_value(x.payment_method_id) FILTER (WHERE x.rn = x.won_rn) AS won_payment_method_id,
			any_value(x.amount) FILTER (WHERE x.rn = x.won_rn) AS won_amount,
			any_value(x.payment_id) FILTER (WHERE x.rn = x.won_rn) AS won_payment_id,
			min(x.won_rn)::bigint AS won_ordinal
		FROM (
			SELECT r.*,
				min(r.rn) FILTER (WHERE r.currency IS NOT NULL) OVER (PARTITION BY r.subscription_id, r.renewal_due_at) AS cur_rn,
				min(r.rn) FILTER (WHERE r.outcome = 'approved') OVER (PARTITION BY r.subscription_id, r.renewal_due_at) AS won_rn
			FROM (
				SELECT a.merchant_id, a.subscription_id, a.renewal_due_at, a.id, a.psp_id, a.rail, a.owner,
					a.outcome, a.decline_cause, a.reason, a.attempted_at, a.card_brand, a.card_bin,
					a.token_type, a.amount, a.currency, a.kind, a.source, a.payment_method_id, a.payment_id,
					` + networkTransactionID("a") + ` AS transaction_link,
					row_number() OVER (PARTITION BY a.subscription_id, a.renewal_due_at ORDER BY a.attempted_at, a.id) AS rn
				FROM billing.payment_attempts a
				WHERE a.merchant_id = @merchant AND a.renewal_due_at IS NOT NULL
					AND a.renewal_due_at >= @from AND a.renewal_due_at < @to
					AND a.attempted_at <= @to
			) r
		) x
		GROUP BY x.merchant_id, x.subscription_id, x.renewal_due_at
	), rebill_missed AS (
		SELECT c.merchant_id, c.subscription_id, c.from_current_period_ends_at AS due_at,
			c.occurred_at AS missed_at, c.decision AS miss_reason
		FROM billing.subscription_changes c
		WHERE c.merchant_id = @merchant AND c.kind = 'renewal_missed'
			AND c.from_current_period_ends_at >= @from AND c.from_current_period_ends_at < @to
			AND c.occurred_at <= @to
	)`

// rebillCycles are the renewals: each subscription's attempted or missed
// dues, and the engine renewals missed as of @to (nothing attempted them). A
// renewal's currency is its first attempt's stated one, else its provider
// terms' in force at its due, else its price's.
var rebillCycles = fmt.Sprintf(`(SELECT d.merchant_id, d.subscription_id,
		COALESCE(pa.first_psp_id, s.psp_id) AS psp_id, COALESCE(pa.first_rail, s.rail) AS rail,
		COALESCE(pa.first_owner, s.collection_policy) AS owner, d.due_at,
		COALESCE(pa.cur_currency, wp.currency, v.from_currency, s.terms_currency, pr.currency) AS currency,
		m.missed_at, m.miss_reason,
		pa.first_outcome AS first_attempt_outcome, pa.first_cause, pa.first_reason, pa.first_at,
		pa.first_card_brand, pa.first_card_bin, pa.first_token_type, pa.first_transaction_link,
		pa.won_id, pa.won_kind, pa.won_source, pa.won_at, pa.won_payment_method_id, pa.won_ordinal,
		CASE WHEN pa.won_id IS NOT NULL THEN COALESCE(wp.amount, NULLIF(pa.won_amount, 0), s.terms_amount, pr.amount * GREATEST(COALESCE(s.quantity, 1), 1), 0)::bigint END AS won_amount,
		CASE WHEN s.deleted_at IS NULL THEN s.canceled_at END AS canceled_at,
		CASE WHEN s.deleted_at IS NULL THEN s.product_id END AS product_id
		FROM rebill_attempts pa
		FULL JOIN rebill_missed m ON m.subscription_id = pa.subscription_id AND m.due_at = pa.due_at
		CROSS JOIN LATERAL (SELECT COALESCE(pa.merchant_id, m.merchant_id) AS merchant_id,
			COALESCE(pa.subscription_id, m.subscription_id) AS subscription_id,
			COALESCE(pa.due_at, m.due_at) AS due_at) d
		JOIN billing.subscriptions s ON s.merchant_id = d.merchant_id AND s.id = d.subscription_id
		LEFT JOIN billing.prices pr ON pr.merchant_id = s.merchant_id AND pr.id = s.price_id
		LEFT JOIN billing.payments wp ON wp.merchant_id = d.merchant_id AND wp.id = pa.won_payment_id
		LEFT JOIN LATERAL (SELECT c.from_currency FROM billing.subscription_changes c
			WHERE pa.cur_currency IS NULL AND c.merchant_id = d.merchant_id AND c.subscription_id = d.subscription_id
				AND c.kind = 'terms' AND c.to_due_at > d.due_at
			ORDER BY c.to_due_at, c.id LIMIT 1) v ON true
	UNION ALL
	SELECT s.merchant_id, s.id, s.psp_id, s.rail,
		'engine'::text, s.current_period_ends_at, pr.currency, s.current_period_ends_at + %[1]s,
		CASE WHEN s.status = 'past_due'
				AND (EXISTS (SELECT 1 FROM billing.invoices i
					WHERE i.merchant_id = s.merchant_id AND i.subscription_id = s.id
						AND i.origin = 'subscription' AND i.subscription_bill_kind = 'renewal'
						AND i.collection_owner = 'engine' AND i.period_starts_at = s.current_period_ends_at
						AND i.status = 'open' AND i.dunning_wait = 'payment_method')
					OR NOT EXISTS (SELECT 1 FROM billing.invoices i
						WHERE i.merchant_id = s.merchant_id AND i.subscription_id = s.id
							AND i.origin = 'subscription' AND i.subscription_bill_kind = 'renewal'
							AND i.collection_owner = 'engine' AND i.period_starts_at = s.current_period_ends_at
							AND i.status = 'open'))
			THEN 'method_unusable'
			WHEN EXISTS (SELECT 1 FROM billing.incident_items fs JOIN billing.incidents n ON n.id = fs.incident_id
				WHERE fs.merchant_id = s.merchant_id AND fs.type = 'renewal.stalled' AND fs.key = s.id::text
				AND fs.cleared_at IS NULL AND n.subject = 'refused') THEN 'refused'
			ELSE 'not_attempted' END::text,
		NULL::text, NULL::text, NULL::text, NULL::timestamptz,
		NULL::text, NULL::text, NULL::text, NULL::text,
		NULL::uuid, NULL::text, NULL::text, NULL::timestamptz, NULL::uuid, NULL::bigint, NULL::bigint,
		s.canceled_at, s.product_id
		FROM billing.subscriptions s
		JOIN billing.prices pr ON pr.merchant_id = s.merchant_id AND pr.id = s.price_id
		WHERE s.merchant_id = @merchant
		AND s.current_period_ends_at >= @from AND s.current_period_ends_at < @to
		AND s.collection_policy = 'engine' AND NOT s.cancel_at_period_end
		AND (s.status = 'active'
			OR (s.status = 'past_due'
				AND (EXISTS (SELECT 1 FROM billing.invoices i
					WHERE i.merchant_id = s.merchant_id AND i.subscription_id = s.id
						AND i.origin = 'subscription' AND i.subscription_bill_kind = 'renewal'
						AND i.collection_owner = 'engine' AND i.period_starts_at = s.current_period_ends_at
						AND i.status = 'open' AND i.dunning_wait = 'payment_method')
					OR NOT EXISTS (SELECT 1 FROM billing.invoices i
						WHERE i.merchant_id = s.merchant_id AND i.subscription_id = s.id
							AND i.origin = 'subscription' AND i.subscription_bill_kind = 'renewal'
							AND i.collection_owner = 'engine' AND i.period_starts_at = s.current_period_ends_at
							AND i.status = 'open'))))
		AND s.deleted_at IS NULL
		AND s.current_period_ends_at + %[1]s <= @to
		AND NOT EXISTS (SELECT 1 FROM billing.payment_attempts a
			WHERE a.merchant_id = s.merchant_id AND a.subscription_id = s.id AND a.renewal_due_at = s.current_period_ends_at)
		AND NOT EXISTS (SELECT 1 FROM billing.actions i
			WHERE i.merchant_id = s.merchant_id AND i.subscription_id = s.id
			AND i.intent_type IN ('subscription_collection', 'solana_pull')
			AND i.status IN ('pending', 'in_flight', 'unknown_needs_verify', 'failed_retryable')))`,
	fmt.Sprintf("CASE WHEN s.rail = 'solana' THEN interval '%d seconds' ELSE interval '%d seconds' END",
		int(SolanaRenewalDeadline.Seconds()), int(EngineRenewalDeadline.Seconds())))

// Each renewal with its first attempt, the attempt that collected it and
// when it closes: collected, the subscription canceled, or 15 days past due
// (the dunning window is at most 14). ListRenewals derives the same facts. A
// renewal due after its stale PSP's known-through is left out: nobody could
// see it.
var rebillCyclesFrom = `(SELECT c.merchant_id, c.subscription_id, c.psp_id, c.rail, c.owner, c.due_at, c.currency, c.missed_at, c.miss_reason,
		c.first_attempt_outcome, c.first_cause, c.first_reason, c.first_at,
		c.first_card_brand, c.first_card_bin, c.first_token_type, c.first_transaction_link,
		c.won_at, c.won_ordinal, c.won_amount,
		(c.missed_at IS NOT NULL OR COALESCE(c.first_attempt_outcome <> 'approved', false)) AS first_failed,
		CASE WHEN c.missed_at IS NOT NULL THEN 'missed'
			WHEN c.first_attempt_outcome IS NULL THEN 'pending'
			ELSE c.first_attempt_outcome END AS first_outcome,
		LEAST(c.won_at, CASE WHEN c.canceled_at IS NOT NULL THEN GREATEST(c.canceled_at, c.due_at) END, c.due_at + interval '360 hours') AS closed_at,
		CASE WHEN c.won_id IS NULL OR NOT (c.missed_at IS NOT NULL OR COALESCE(c.first_attempt_outcome <> 'approved', false)) THEN ''
			WHEN c.won_source = 'provider_schedule' THEN 'late_provider_charge'
			WHEN EXISTS (SELECT 1 FROM billing.payment_methods u
				WHERE u.merchant_id = c.merchant_id AND u.id = c.won_payment_method_id
				AND u.card_changed_at >= COALESCE(c.missed_at, c.first_at) AND u.card_changed_at <= c.won_at) THEN 'updated_card'
			WHEN c.won_kind = 'customer_retry' THEN 'customer_retry'
			ELSE 'dunning_retry' END AS recovered_by,
		c.product_id
	FROM ` + rebillCycles + ` c
	WHERE NOT ` + pastKnownThrough("c.merchant_id", "c.psp_id", "c.due_at") + `) cy`

// rebillOutcome is a renewal as of the range end: approved when its first
// try collected it, recovered when a later one did, lost when it closed
// uncollected, open otherwise.
const rebillOutcome = `CASE WHEN cy.won_at <= @to AND NOT cy.first_failed THEN 'approved'
	WHEN cy.won_at <= @to THEN 'recovered'
	WHEN cy.closed_at <= @to THEN 'lost'
	ELSE 'open' END`

// rebillNumberJoin computes a renewal's due-order ordinal for its subscription
// across all earlier distinct dues in payment_attempts and recorded
// renewal_missed changes, capped at 4 because rebill_number buckets 5 and
// above as "5+". Joined lazily only when rebill_number is grouped or filtered.
const rebillNumberJoin = `LEFT JOIN LATERAL (
	SELECT (1 + count(*))::bigint AS rebill_number
	FROM (
		SELECT a.renewal_due_at AS due_at
		FROM billing.payment_attempts a
		WHERE a.merchant_id = cy.merchant_id
			AND a.subscription_id = cy.subscription_id
			AND a.renewal_due_at IS NOT NULL
			AND a.renewal_due_at < cy.due_at
		UNION
		SELECT c.from_current_period_ends_at AS due_at
		FROM billing.subscription_changes c
		WHERE c.merchant_id = cy.merchant_id
			AND c.subscription_id = cy.subscription_id
			AND c.kind = 'renewal_missed'
			AND c.from_current_period_ends_at < cy.due_at
		LIMIT 4
	) earlier
) rnum ON true`

// incidentGroup sorts open incidents into what they mean for the merchant.
var incidentGroup = `CASE WHEN f.type IN (` + quoted([]string{
	incidents.AccessMissing,
	incidents.DriftUnlinkedSchedule,
}) + `) OR (f.type = '` + incidents.DriftStillBillingCanceled + `' AND COALESCE(f.evidence->'local'->>'has_active_access', 'false') <> 'true') THEN 'orphaned'
	WHEN f.type IN (` + quoted([]string{
	incidents.AccessUnjustified,
	incidents.AccessRefunded,
}) + `) OR (f.type = '` + incidents.DriftProviderEnded + `' AND COALESCE(f.evidence->'local'->>'has_active_access', 'true') = 'true') THEN 'freeloader'
	WHEN f.type IN (` + quoted([]string{incidents.DriftDuplicateBilling}) + `) THEN 'duplicate_coverage'
	ELSE 'other' END`

// merchantIncidentOpsExclusion returns the SQL predicate excluding
// deployment/ops-audience incident types from merchant-facing incident counts,
// or empty string if none.
func merchantIncidentOpsExclusion() string {
	if ops := incidents.OpsTypes(); len(ops) > 0 {
		return `f.type NOT IN (` + quoted(ops) + `)`
	}
	return ""
}

// merchantIncidentWhere restricts open-incident counts to merchant-audience
// incidents open at edge.bucket.
func merchantIncidentWhere() string {
	base := `f.created_at <= edge.bucket AND (f.resolved_at IS NULL OR f.resolved_at > edge.bucket)`
	if excl := merchantIncidentOpsExclusion(); excl != "" {
		base += ` AND ` + excl
	}
	return base
}

func quoted(values []string) string {
	out := make([]string, len(values))
	for i, v := range values {
		if strings.ContainsRune(v, '\'') {
			panic(fmt.Sprintf("metrics: %q cannot be a SQL literal", v))
		}
		out[i] = "'" + v + "'"
	}
	return strings.Join(out, ", ")
}

// Dimension sets.
var (
	attemptDims = []string{"currency", "rail", "psp", "owner", "kind", "card_entry", "source", "observed_via", "decline_cause", "reason", "response_code", "issuer_code", "avs_result", "cvv_result", "card_brand", "card_bin", "token_type", "advice_code", "network_advice_code", "visa_category", "network_transaction_id"}
	cycleDims   = []string{"currency", "rail", "psp", "owner", "first_outcome", "first_decline_cause", "first_failure_reason", "miss_reason", "recovered_by", "recovery_attempt", "days_to_recover", "rebill_number", "card_brand", "card_bin", "token_type", "network_transaction_id", "product_id", "product_group"}
	cashDims    = append([]string{"currency", "rail", "psp", "account", "product_id", "price_id", "billing_cycle", "card_brand", "network", "kind"}, checkoutFactDims...)
	disputeDims = []string{"currency", "rail", "psp", "network", "kind", "dispute_kind", "dispute_reason", "outcome"}
	networkDims = []string{"rail", "psp"}
	// A checkout's facts, on checkouts, sales and the cash they brought.
	checkoutFactDims = []string{"customer_type", "country", "country_source", "language", "attribution_source", "attribution_medium", "attribution_campaign", "attribution_referrer", "attribution_affiliate"}
	checkoutDims     = append([]string{"currency", "origin", "surface", "purchase_number", "product_id", "price_id"}, checkoutFactDims...)
	usageDims        = []string{"currency", "customer", "invoker", "outcome", "event_type"}
	creditsSoldDims  = []string{"currency", "product_id"}
	webhookDims      = []string{"rail", "psp"}
	// What a sale and its reversals both carry.
	reversalRateDims = []string{"currency", "rail", "psp", "account", "product_id", "price_id", "billing_cycle", "card_brand", "network"}
)

// with is dims and more, copied.
func with(dims []string, more ...string) []string {
	return append(slices.Clone(dims), more...)
}

// verificationPressure is an unverified subscription past its paid-through
// date at t.
const verificationPressure = `s.collection_policy <> 'engine' AND s.status <> 'ended' AND (s.provider_read_at IS NULL OR EXISTS (SELECT 1 FROM billing.psp_reads r WHERE r.merchant_id = s.merchant_id AND r.subscription_id = s.id AND 'unverified' = ANY(r.reasons))) AND s.deleted_at IS NULL AND s.current_period_ends_at < edge.bucket`

// trailingBase is a window's opening base: the customers with MRR at its
// start less those a correction took out in it.
const trailingBase = `(s.subs + COALESCE(SUM(ev.logo_delta) FILTER (WHERE ev.kind = 'correction'), 0))::bigint`

// decidedBefore is a trailing window's churn whose cancel was decided before
// the window began: it was scheduled then, so a forecast made then took its
// renewal off as scheduled.
const decidedBefore = `COALESCE(ev.decided_at < w.starts_at, false)`

// renewalsWith hoists live price migration moves for the merchant into a single
// precomputed CTE so renewalsFrom does not re-evaluate MigrationMoveOfS per
// (item x future_cycle).
var renewalsWith = `renewal_migration_moves AS MATERIALIZED ` + mrrhistory.MigrationMovesSQL("@merchant")

// renewalsFrom is each renewal still ahead of a live subscription's recurring
// items: at its period's end and every cycle after it until the range's end
// (@to), its primary price's cycle as mrrhistory.PriceCycle reads it, d.k
// counting them from 0, each item with the scheduled change, scheduled
// removal, or primary price migration move in force at it.
var renewalsFrom = `billing.subscriptions s
		JOIN mrr_now sm ON sm.subscription_id = s.id
		JOIN billing.prices ppr ON ppr.merchant_id = s.merchant_id AND ppr.id = s.price_id
		JOIN billing.subscription_items si ON si.merchant_id = s.merchant_id AND si.subscription_id = s.id AND si.removed_at IS NULL AND si.price_id IS NOT NULL
		JOIN billing.prices pr ON pr.merchant_id = si.merchant_id AND pr.id = si.price_id
		LEFT JOIN billing.provider_schedules ps ON ps.merchant_id = s.merchant_id AND ps.psp_id = s.psp_id AND ps.rail_subscription_key = s.rail_subscription_key AND ps.status = 'active'
		CROSS JOIN LATERAL (SELECT COALESCE(
			CASE WHEN s.current_period_ends_at > @as_of THEN s.current_period_ends_at END,
			CASE WHEN s.terms_due_at > @as_of THEN s.terms_due_at END,
			CASE WHEN ps.next_billing_at > @as_of THEN ps.next_billing_at END,
			CASE WHEN sm.ends_at > @as_of THEN sm.ends_at END
		) AS due_at) nd
		CROSS JOIN LATERAL ` + mrrhistory.PriceCycleSQL("ppr") + ` cy
		CROSS JOIN LATERAL generate_series(0, CASE
			WHEN cy.months > 0 THEN floor(EXTRACT(EPOCH FROM @to - nd.due_at) / (cy.months * 2419200))::integer
			WHEN cy.hours > 0 THEN floor(EXTRACT(EPOCH FROM @to - nd.due_at) / (cy.hours * 3600))::integer
			ELSE 0 END) AS g(k)
		CROSS JOIN LATERAL (SELECT g.k, CASE WHEN cy.months > 0 THEN ((nd.due_at AT TIME ZONE 'UTC') + make_interval(months => cy.months * g.k)) AT TIME ZONE 'UTC'
			ELSE nd.due_at + make_interval(hours => COALESCE(cy.hours, 0) * g.k) END AS due_at) d
		LEFT JOIN LATERAL (SELECT si.pending_price_id AS price_id, si.pending_quantity AS quantity, si.pending_remove AS removed WHERE si.pending_effective_at <= d.due_at) sc ON true
		LEFT JOIN renewal_migration_moves mv ON si.is_primary AND mv.subscription_id = s.id AND mv.effective_at <= d.due_at
		LEFT JOIN billing.prices np ON np.merchant_id = si.merchant_id AND np.id = COALESCE(sc.price_id, mv.price_id)`

// monthSeconds is a month's seconds, 30.4375 days: a forecast's month.
const monthSeconds = "2629800.0"

// renewalsWhere admits a non-past-due subscription adding MRR with a renewal
// due or scheduled end after the query's instant and whose MRR has not ended by it.
var renewalsWhere = `s.deleted_at IS NULL AND s.status <> 'past_due' AND sm.mrr > 0 AND nd.due_at > @as_of AND (sm.ends_at IS NULL OR sm.ends_at > @as_of)
		AND NOT ` + moneyutil.ExcludedTestPSP("s.merchant_id", "s.psp_id")

// renewalNet is what a renewal item will charge as scheduled: none at or after
// a scheduled subscription end or item removal, else a scheduled change's or
// migration move's price and seats where it applies.
const renewalNet = `CASE WHEN (sm.ends_at IS NOT NULL AND d.due_at >= sm.ends_at) OR COALESCE(sc.removed, false) THEN 0
		ELSE COALESCE(np.amount, pr.amount) * CASE WHEN np.id IS NOT NULL AND np.quantity IS NULL THEN 1 ELSE greatest(COALESCE(sc.quantity, mv.quantity, si.quantity), 1) END END`

// UnitMoney marks a measure whose cells are MoneyCell values: exact native
// units of the row's currency (the registry scale, not always millionths).
const UnitMoney = "money"

// depletionRiskDays: a customer is at depletion risk when their prepaid balance
// covers <= this many days of their trailing-7d average burn.
const depletionRiskDays = 7

// count is COUNT(*) over the rows admits (all when empty) and extra narrow.
func count(admits string) func(string) string {
	return func(extra string) string {
		if where := both(admits, extra); where != "" {
			return `COUNT(*) FILTER (WHERE ` + where + `)`
		}
		return `COUNT(*)`
	}
}

// distinct counts the distinct values over the rows admits and extra narrow.
func distinct(value, admits string) func(string) string {
	return func(extra string) string {
		if where := both(admits, extra); where != "" {
			return `COUNT(DISTINCT ` + value + `) FILTER (WHERE ` + where + `)`
		}
		return `COUNT(DISTINCT ` + value + `)`
	}
}

// sum is the bigint sum of value over the rows admits and extra narrow.
func sum(value, admits string) func(string) string {
	return func(extra string) string {
		if where := both(admits, extra); where != "" {
			return `COALESCE(SUM(` + value + `) FILTER (WHERE ` + where + `), 0)::bigint`
		}
		return `COALESCE(SUM(` + value + `), 0)::bigint`
	}
}

func both(a, b string) string {
	switch {
	case a == "":
		return b
	case b == "":
		return a
	}
	return "(" + a + ") AND (" + b + ")"
}

// Measures is the measure registry: the declared measures completed by
// registry (sliced ratio components are internal measures).
var Measures = registry(declared)

var declared = []Measure{
	// --- cash and payments ------------------------------------------------------
	{Name: "cash", Class: ClassAdditive, Family: FamPayments, Money: true, Unit: UnitMoney, Direction: UpIsGood,
		Description: "Net cash collected after refunds and chargebacks, gross of processor fees. Payments and won disputes add; refunds and chargebacks subtract (cash basis, as opposed to accrual recognised revenue).",
		Formula:     "SUM(signed amount) over settled payments and their reversals",
		Agg:         sum(`p.amount`, settledRow),
		Dims:        with(cashDims, "cash_kind", "refund_reason")},
	{Name: "payments", Class: ClassAdditive, Family: FamPayments, Unit: "count", Direction: Neutral,
		Description: "Settled payments and reversals (sales, refunds, chargebacks, and won disputes).",
		Formula:     "COUNT(settled payments and reversals)",
		Agg:         count(settledRow),
		Dims:        with(cashDims, "token_type", "payment_kind", "refund_reason")},
	{Name: "refund_rate", Class: ClassRatio, Unit: "ratio", Direction: DownIsGood,
		Num: "payments", NumSlice: Slice{"payment_kind": {"refund"}}, Den: "payments", DenSlice: Slice{"payment_kind": {"sale"}},
		Description: "Refunds as a share of settled sales by count in the same period.",
		Formula:     "payments(refund) / payments(sale)",
		Dims:        reversalRateDims},
	{Name: "chargeback_rate", Class: ClassRatio, Unit: "ratio", Direction: DownIsGood,
		Num: "payments", NumSlice: Slice{"payment_kind": {"chargeback"}}, Den: "payments", DenSlice: Slice{"payment_kind": {"sale"}},
		Description: "Chargebacks as a share of settled sales by count in the same period. Card network programs (Visa VAMP and Mastercard ECM) use separate program formulas.",
		Formula:     "payments(chargeback) / payments(sale)",
		Dims:        reversalRateDims},
	// --- checkouts: from opening a checkout to paying it, and who buys --------------
	{Name: "checkouts", Class: ClassAdditive, Family: FamCheckouts, Unit: "count", Direction: Neutral,
		Description: "Payable checkouts created in the period, split by furthest step reached (created, opened, submitted, paid) or outcome (paid, abandoned, open).",
		Formula:     "COUNT(checkouts)",
		Agg:         count(""),
		Dims:        with(checkoutDims, "step", "outcome")},
	{Name: "checkout_conversion_rate", Class: ClassRatio, Unit: "ratio", Direction: UpIsGood,
		Num: "checkouts", NumSlice: Slice{"outcome": {"paid"}},
		Den: "checkouts", DenSlice: Slice{"outcome": {"paid", "abandoned"}, "step": {"opened", "submitted", "paid"}},
		Description: "Share of customers who loaded the payment form and completed payment (excluding still-open sessions).",
		Formula:     "checkouts(paid) / checkouts(paid, abandoned; opened, submitted, paid)"},
	{Name: "sales", Class: ClassAdditive, Family: FamSales, Unit: "count", Direction: UpIsGood,
		Description: "Completed checkouts paid in the period, dated when paid; split by purchase number to separate first-time and repeat purchases.",
		Formula:     "COUNT(paid checkouts)",
		Agg:         count(""),
		Dims:        checkoutDims},
	{Name: "sales_customers", Class: ClassDistinct, Family: FamSales, Unit: "count", Direction: UpIsGood,
		Description: "Unique customers who completed a purchase in the period; split by purchase number to separate first-time and returning buyers.",
		Formula:     "COUNT(DISTINCT customers) over paid checkouts",
		Agg:         distinct(`o.customer_id`, ""),
		Dims:        checkoutDims},
	{Name: "vamp_count", Class: ClassAdditive, Family: FamNetwork, Unit: "count", Internal: true,
		Expr: `COALESCE(SUM(na.chargebacks + na.fraud_warnings) FILTER (WHERE na.network = 'visa'), 0)::bigint`, Dims: networkDims},
	{Name: "vamp_sales", Class: ClassAdditive, Family: FamNetwork, Unit: "count", Internal: true,
		Expr: `COALESCE(SUM(na.sales) FILTER (WHERE na.network = 'visa'), 0)::bigint`, Dims: networkDims},
	{Name: "vamp_ratio", Class: ClassRatio, Unit: "ratio", Direction: DownIsGood, Num: "vamp_count", Den: "vamp_sales",
		Description: "Visa VAMP monitoring ratio: Visa chargebacks plus issuer fraud warnings divided by settled Visa sales in the same period.",
		Formula:     "(visa chargebacks + visa fraud warnings) / visa sales",
		Thresholds:  disputerules.ProgramLines(billing.ProgramVisaVAMP), Program: billing.ProgramVisaVAMP,
		Dims: networkDims},
	{Name: "ecm_count", Class: ClassAdditive, Family: FamNetwork, Unit: "count", Internal: true,
		Expr: `COALESCE(SUM(na.chargebacks) FILTER (WHERE na.network = 'mastercard'), 0)::bigint`, Dims: networkDims},
	{Name: "ecm_prior_sales", Class: ClassAdditive, Family: FamNetworkPrior, Unit: "count", Internal: true,
		Expr: `COALESCE(SUM(nap.sales) FILTER (WHERE nap.network = 'mastercard'), 0)::bigint`, Dims: networkDims},
	{Name: "ecm_ratio", Class: ClassRatio, Unit: "ratio", Direction: DownIsGood, Num: "ecm_count", Den: "ecm_prior_sales",
		Description: "Mastercard Excessive Chargeback monitoring ratio: Mastercard chargebacks divided by settled Mastercard sales from the prior month.",
		Formula:     "mastercard chargebacks / mastercard sales a month earlier",
		Thresholds:  disputerules.ProgramLines(billing.ProgramMastercardECP), Program: billing.ProgramMastercardECP,
		Dims: networkDims},
	{Name: "disputes", Class: ClassAdditive, Family: FamDisputes, Unit: "count", Direction: DownIsGood,
		Description: "Provider dispute cases opened in the period, split by dispute kind (inquiry, chargeback, prevented), reason, outcome, or charge type (initial vs renewal).",
		Formula:     "COUNT(disputes opened in the bucket)",
		Agg:         count(""),
		Dims:        disputeDims},
	{Name: "fraud_warnings", Class: ClassAdditive, Family: FamFraudWarnings, Unit: "count", Direction: DownIsGood,
		Description: "Issuer fraud reports (Visa TC40, Mastercard SAFE) passed on by a payment rail (such as Stripe early fraud warnings), split by action taken.",
		Formula:     "COUNT(fraud warnings in the bucket)",
		Agg:         count(""),
		Dims:        []string{"currency", "rail", "psp", "network", "outcome"}},
	// --- subscriptions ------------------------------------------------------------
	{Name: "mrr", Class: ClassSnapshot, Family: FamMRR, Money: true, Unit: UnitMoney, Direction: UpIsGood, Change: "net_new_mrr",
		Description: "Monthly recurring revenue from active subscriptions at the end of the period (each subscription's price normalised to a month times its seats, including cancels at period end until access ends).",
		Formula:     "SUM(MRR movements before t); by product, SUM(its movement lines before t)",
		Expr:        `m.delta`, ByLine: `l.delta`,
		Dims: []string{"currency", "product_id", "product_group"}},
	{Name: "subscribers", Class: ClassSnapshot, Family: FamMRR, Unit: "count", Direction: UpIsGood,
		Description: "Unique customers with active monthly recurring revenue at the end of the period. Split by product, a customer holding two products counts in each.",
		Formula:     "SUM(customers gaining MRR from none - customers losing all of it, before t)",
		Expr:        `m.logo_delta`, ByLine: `l.subscriber_delta`, ByCustomer: `m.customer_logo_delta`,
		Dims: []string{"currency", "product_id", "product_group"}, PerProduct: true},
	{Name: "mrr_at_period_start", Class: ClassSnapshot, Family: FamMRR, Money: true, Unit: UnitMoney, Internal: true,
		SnapshotAtPeriodStart: true, Expr: `m.delta`, Dims: []string{"currency", "product_id", "product_group"}},
	{Name: "subscribers_at_period_start", Class: ClassSnapshot, Family: FamMRR, Unit: "count", Internal: true,
		SnapshotAtPeriodStart: true, Expr: `m.logo_delta`, ByLine: `l.subscriber_delta`, Dims: []string{"currency", "churn_type", "psp", "product_id", "product_group"}},
	{Name: "net_new_mrr", Class: ClassAdditive, Family: FamMRRFlows, Money: true, Unit: UnitMoney, Direction: UpIsGood,
		Description: "Net MRR change from business activity in the period: new, expansion, and reactivation MRR minus contraction and churn (excluding data corrections).",
		Formula:     "SUM(MRR movements of kind new, expansion, reactivation, contraction, churn)",
		Expr:        `COALESCE(SUM(m.delta) FILTER (WHERE m.kind IN ('new', 'expansion', 'reactivation', 'contraction', 'churn')), 0)::bigint`,
		Dims:        []string{"currency", "product_id", "product_group"}},
	{Name: "mrr_movements", Class: ClassAdditive, Family: FamMRRFlows, Money: true, Unit: UnitMoney, Direction: UpIsGood,
		Description: "MRR changes in the period broken down by movement type: new, expansion, contraction, churn, reactivation, and data corrections.",
		Formula:     "SUM(MRR movements)",
		Expr:        `COALESCE(SUM(m.delta), 0)::bigint`,
		Dims:        []string{"currency", "movement", "product_id", "product_group"}},
	{Name: "subscriber_movements", Class: ClassAdditive, Family: FamMRRFlows, Unit: "count", Direction: UpIsGood,
		Description: "Changes in paying subscribers in the period by movement type: new, reactivation, churn (negative), and corrections.",
		Formula:     "SUM(customers gaining MRR from none - customers losing all of it)",
		Expr:        `COALESCE(SUM(m.logo_delta), 0)::bigint`,
		Dims:        []string{"currency", "movement", "product_id", "product_group"}, PerProduct: true},
	{Name: "subscribers_gained", Class: ClassAdditive, Family: FamMRRFlows, Unit: "count", Direction: UpIsGood,
		Description: "Customers who started paying recurring revenue in the period, including reactivations.",
		Formula:     "SUM(new and reactivated subscribers)",
		Expr:        `COALESCE(SUM(m.logo_delta) FILTER (WHERE m.kind IN ('new', 'reactivation')), 0)::bigint`,
		Dims:        []string{"currency", "product_id", "product_group"}, PerProduct: true},
	{Name: "subscribers_lost", Class: ClassAdditive, Family: FamMRRFlows, Unit: "count", Direction: DownIsGood,
		Description: "Customers who lost all monthly recurring revenue in the period, dated when MRR ended; split by churn reason (voluntary, involuntary, chargeback, or unknown).",
		Formula:     "SUM(churned subscribers)",
		Expr:        `COALESCE(-SUM(m.logo_delta) FILTER (WHERE m.kind = 'churn'), 0)::bigint`,
		Dims:        []string{"currency", "churn_type", "product_id", "product_group"}, PerProduct: true},
	{Name: "subscriber_net_change", Class: ClassAdditive, Family: FamMRRFlows, Unit: "count", Direction: UpIsGood,
		Description: "Net change in paying subscribers over the period, including data corrections.",
		Formula:     "SUM(subscriber movements)",
		Expr:        `COALESCE(SUM(m.logo_delta), 0)::bigint`,
		Dims:        []string{"currency", "product_id", "product_group"}, PerProduct: true},
	{Name: "scheduled_mrr", Class: ClassAdditive, Family: FamScheduled, Money: true, Unit: UnitMoney, Direction: Neutral,
		Description: "Scheduled future MRR changes by effective date: pending cancellations at period end, downgrades, and upgrades.",
		Formula:     "SUM(scheduled movements still ahead + scheduled changes priced now, effective in the bucket)",
		Expr:        `COALESCE(SUM(x.amount), 0)::bigint`,
		Dims:        []string{"currency", "movement", "product_id", "product_group"}},
	{Name: "committed_loss", Class: ClassSnapshot, Family: FamCommitted, Money: true, Unit: UnitMoney, Internal: true, Dims: []string{"currency"}},
	{Name: "cmrr", Class: ClassDifference, Money: true, Unit: UnitMoney, Direction: UpIsGood, Num: "mrr", Den: "committed_loss",
		Description: "Committed MRR: current MRR minus cancellations and downgrades already scheduled to take effect later (facts only, excluding projected churn).",
		Formula:     "mrr - (MRR at t of subscriptions with an open cancel decision + MRR the pending downgrades take away)",
		Dims:        []string{"currency"}},
	{Name: "committed_nrr_base", Class: ClassAdditive, Family: FamCommittedNRR, Money: true, Unit: UnitMoney, Internal: true, Dims: []string{"currency"}},
	{Name: "committed_nrr_retained", Class: ClassAdditive, Family: FamCommittedNRR, Money: true, Unit: UnitMoney, Internal: true, Dims: []string{"currency"}},
	{Name: "committed_nrr", Class: ClassRatio, Money: true, Unit: "ratio", Direction: UpIsGood, Num: "committed_nrr_retained", Den: "committed_nrr_base",
		Description: "Committed net revenue retention: share of opening Committed MRR retained by the same customer cohort at window end, reflecting scheduled cancels and downgrades immediately and counting within-window reactivations (daily/weekly time series use a rolling 30-day window).",
		Formula:     "SUM(COALESCE(cmrr_end, 0)) / SUM(cmrr_start) over all customers with cmrr_start > 0 at window start (rolling 30 days on day/hour/week grains, period window on month/quarter/year grains and headlines)",
		Dims:        []string{"currency"}},
	{Name: "unconfirmed_mrr", Class: ClassSnapshot, Family: FamUnconfirmed, Money: true, Unit: UnitMoney, Group: GroupOps, Direction: DownIsGood,
		Description: "MRR from subscriptions whose status has not yet been confirmed by their payment provider.",
		Formula:     "SUM(MRR at t of subscriptions unverified at t)",
		Dims:        []string{"currency"}},
	{Name: "renewals_due", Class: ClassAdditive, Family: FamRenewalsDue, Money: true, Unit: UnitMoney, Direction: UpIsGood,
		Description: "Total upcoming renewal charges due from active subscriptions at their current prices, before scheduled or expected losses.",
		Formula:     "SUM(price amount × seats) over each renewal of a live subscription in the range",
		Expr:        `COALESCE(SUM(pr.amount * greatest(si.quantity, 1)), 0)::bigint`,
		Dims:        []string{"currency", "rail", "psp", "product_id", "product_group", "price_id"}},
	{Name: "scheduled_renewal_loss", Class: ClassAdditive, Family: FamRenewalsDue, Money: true, Unit: UnitMoney, Direction: DownIsGood,
		Description: "Upcoming renewal revenue already removed by scheduled cancellations and downgrades.",
		Formula:     "SUM(amount of renewals at or after a scheduled end) + SUM(current - scheduled amount at renewals a scheduled change applies to)",
		Expr:        `COALESCE(SUM(pr.amount * greatest(si.quantity, 1) - ` + renewalNet + `), 0)::bigint`,
		Dims:        []string{"currency", "rail", "psp", "product_id", "product_group", "price_id"}},
	{Name: "prior_base", Class: ClassSnapshot, Family: FamMRRTrailing, Unit: "count", Internal: true, Prior: true,
		Expr: trailingBase + ` + COALESCE(SUM(ev.logo_delta) FILTER (WHERE ev.kind = 'churn' AND ` + decidedBefore + `), 0)::bigint`, Dims: []string{"currency", "product_id", "product_group"}},
	{Name: "prior_voluntary_churned", Class: ClassSnapshot, Family: FamMRRTrailing, Unit: "count", Internal: true, Prior: true,
		Expr: `COUNT(ev.kind) FILTER (WHERE ev.kind = 'churn' AND ev.voluntary AND NOT ` + decidedBefore + `)`, Dims: []string{"currency", "product_id", "product_group"}},
	{Name: "prior_involuntary_churned", Class: ClassSnapshot, Family: FamMRRTrailing, Unit: "count", Internal: true, Prior: true,
		Expr: `COUNT(ev.kind) FILTER (WHERE ev.kind = 'churn' AND NOT ev.voluntary AND ev.cause = 'expired' AND NOT ` + decidedBefore + `)`, Dims: []string{"currency", "product_id", "product_group"}},
	{Name: "expected_cancel_rate", Class: ClassRatio, Unit: "ratio", Direction: DownIsGood, Num: "prior_voluntary_churned", Den: "prior_base", PerMonth: true, Prior: true,
		Description: "Monthly voluntary cancellation rate assumed by the renewal forecast, measured over the prior three months (excluding already-scheduled cancels).",
		Formula:     "1 - (1 - voluntarily churned customers of the base not decided before the window / (customers with MRR at the window's start - those pruned in it - those churned in it on a cancel decided before it))^(1 / months in the window), the window the three months before the range",
		Dims:        []string{"currency", "product_id", "product_group"}},
	{Name: "expected_involuntary_rate", Class: ClassRatio, Unit: "ratio", Direction: DownIsGood, Num: "prior_involuntary_churned", Den: "prior_base", PerMonth: true, Prior: true,
		Description: "Monthly failed-payment churn rate assumed by the renewal forecast when recent renewal outcome history is unavailable.",
		Formula:     "1 - (1 - customers of the base lost to a failed payment in the window / the base)^(1 / months in the window), the window and base expected_cancel_rate's",
		Dims:        []string{"currency", "product_id", "product_group"}},
	{Name: "expected_rebill_rate", Class: ClassRatio, Unit: "ratio", Direction: UpIsGood, Prior: true,
		Num: "rebills", NumSlice: Slice{"outcome": {"approved", "recovered"}}, Den: "rebills", DenSlice: Slice{"outcome": {"approved", "recovered", "lost", "open"}},
		Description: "Share of renewals assumed to succeed by the renewal forecast, based on renewals due in the prior three months.",
		Formula:     "rebills(approved, recovered) / rebills(approved, recovered, lost, open), due in the three months before the range",
		Dims:        []string{"currency", "rail", "psp", "owner", "product_id", "product_group"}},
	{Name: "expected_renewal_revenue", Class: ClassAdditive, Family: FamForecast, Money: true, Unit: UnitMoney, Direction: UpIsGood,
		Description: "Projected cash from existing subscribers' upcoming renewals (excluding new sales), after scheduled cancellations, downgrades, and expected churn based on the prior three months.",
		Formula:     "SUM over renewals of (amount after scheduled changes) × (1 - expected_cancel_rate)^(months until it) × paid^(its number), paid = expected_rebill_rate, else 1 - expected_involuntary_rate",
		// No renewal is a known zero; a renewal without its rates, unknown.
		Expr: `CASE WHEN count(*) = 0 THEN 0 ELSE round(SUM(` + renewalNet + ` * power(1 - rt.cancel, EXTRACT(EPOCH FROM d.due_at - @as_of) / ` + monthSeconds + `) * power(rt.paid, d.k + 1))::numeric)::bigint END`,
		Dims: []string{"currency", "product_id", "product_group"}},
	{Name: "expected_renewals", Class: ClassAdditive, Family: FamForecast, Unit: "count", Direction: UpIsGood,
		Description: "Projected number of upcoming renewals expected to be paid over the forward horizon, after scheduled cancellations and expected churn based on the prior three months.",
		Formula:     "SUM over primary renewal cycles of 1 × (1 - expected_cancel_rate)^(months until it) × paid^(its number) for renewals not removed by scheduled cancellations",
		Expr:        `CASE WHEN count(*) = 0 THEN 0 ELSE round(SUM(CASE WHEN si.is_primary AND (` + renewalNet + `) > 0 THEN 1 ELSE 0 END * power(1 - rt.cancel, EXTRACT(EPOCH FROM d.due_at - @as_of) / ` + monthSeconds + `) * power(rt.paid, d.k + 1))::numeric)::bigint END`,
		Dims:        []string{"currency", "product_id", "product_group"}},
	{Name: "renewals_expected_due", Class: ClassDifference, Money: true, Unit: UnitMoney, Internal: true, Num: "renewals_due", Den: "scheduled_renewal_loss",
		Dims: []string{"currency", "product_id", "product_group"}},
	{Name: "expected_renewal_loss", Class: ClassDifference, Money: true, Unit: UnitMoney, Direction: DownIsGood, Num: "renewals_expected_due", Den: "expected_renewal_revenue",
		Description: "Projected renewal revenue lost to expected cancellations and failed payments, after scheduled changes are already removed.",
		Formula:     "renewals_due - scheduled_renewal_loss - expected_renewal_revenue",
		Dims:        []string{"currency", "product_id", "product_group"}},
	{Name: "expected_new_sales", Class: ClassAdditive, Family: FamNewSalesForecast, Money: true, Unit: UnitMoney, Direction: UpIsGood,
		Description: "Projected new sales cash over the forward horizon (excluding renewals), extrapolated from the daily new-sales rate and linear trend of the prior three months.",
		Formula:     "SUM over each day t in the range of max(0, intercept + slope × t), fitted by ordinary least squares over daily initial-sale cash in the three months before the range",
		Dims:        []string{"currency", "product_id", "product_group"}},
	{Name: "expected_new_sales_count", Class: ClassAdditive, Family: FamNewSalesForecast, Unit: "count", Direction: UpIsGood,
		Description: "Projected number of new sales over the forward horizon (excluding renewals), extrapolated from the daily initial-sale count and linear trend of the prior three months.",
		Formula:     "SUM over each day t in the range of max(0, intercept + slope × t), fitted by ordinary least squares over daily initial-sale count in the three months before the range",
		Dims:        []string{"currency", "product_id", "product_group"}},
	{Name: "expected_new_sales_daily_rate", Class: ClassAdditive, Family: FamNewSalesForecast, Money: true, Unit: UnitMoney, Direction: UpIsGood,
		Description: "Current daily new-sales run rate fitted from the prior three months, used to project expected new sales.",
		Formula:     "max(0, intercept + slope × (days - 1)) over daily initial-sale cash in the three months before the range",
		Dims:        []string{"currency", "product_id", "product_group"}},
	{Name: "expected_new_sales_trend", Class: ClassAdditive, Family: FamNewSalesForecast, Money: true, Unit: "ratio", Direction: UpIsGood,
		Description: "30-day linear growth or decline trend in daily new sales fitted over the prior three months.",
		Formula:     "(30 × slope) / mean daily initial-sale cash in the three months before the range",
		Dims:        []string{"currency", "product_id", "product_group"}},
	{Name: "cancellations", Class: ClassAdditive, Family: FamCancellations, Unit: "count", Direction: DownIsGood,
		Description: "Cancellation decisions on paying subscriptions (immediate or at period end), dated when decided; split by who canceled and whether the cancellation was later reversed.",
		Formula:     "COUNT(paying subscriptions moved into canceled)",
		Expr:        `COUNT(*)`,
		Dims:        []string{"currency", "rail", "psp", "product_id", "price_id", "end_reason", "reversed"}},
	{Name: "churned_subscribers", Class: ClassAdditive, Family: FamMRRBase, Unit: "count", Internal: true,
		Expr: `COALESCE(SUM(mv.churned) FILTER (WHERE mv.churned > 0 @churn_type), 0)::bigint`, Dims: []string{"currency", "churn_type", "psp", "product_id", "product_group"}},
	{Name: "base_pruned", Class: ClassAdditive, Family: FamMRRBase, Unit: "count", Internal: true,
		Expr: `COALESCE(SUM(mv.pruned), 0)::bigint`, Dims: []string{"currency", "churn_type", "psp", "product_id", "product_group"}},
	{Name: "churn_base", Class: ClassDifference, Unit: "count", Internal: true,
		Num: "subscribers_at_period_start", Den: "base_pruned", Dims: []string{"currency", "churn_type", "psp", "product_id", "product_group"}},
	{Name: "subscriber_churn_rate", Class: ClassRatio, Unit: "ratio", Direction: DownIsGood, Num: "churned_subscribers", Den: "churn_base", PerMonth: true,
		Description: "Share of starting paying subscribers who ended the period with zero MRR (excluding those who reactivated within the period), normalised to a monthly rate. Split by churn reason to separate voluntary cancellations from failed-payment churn.",
		Formula:     "1 - (1 - opening-base customers ending at zero MRR on churn / (customers with MRR at period start - those pruned in it))^(1 / months in the period); by psp, customers with MRR on the PSP",
		Dims:        []string{"currency", "churn_type", "psp", "product_id", "product_group"}, PerProduct: true},
	{Name: "trailing_base", Class: ClassSnapshot, Family: FamMRRTrailing, Unit: "count", Internal: true,
		Expr: trailingBase, Dims: []string{"currency"}},
	{Name: "trailing_churned", Class: ClassSnapshot, Family: FamMRRTrailing, Unit: "count", Internal: true,
		Expr: `COUNT(ev.kind) FILTER (WHERE ev.kind = 'churn')`, Dims: []string{"currency"}},
	{Name: "trailing_churn_rate", Class: ClassRatio, Unit: "ratio", Internal: true, Num: "trailing_churned", Den: "trailing_base", PerMonth: true, Trailing: true,
		Dims: []string{"currency"}},
	{Name: "base_mrr_drop", Class: ClassAdditive, Family: FamMRRBase, Money: true, Unit: UnitMoney, Internal: true,
		Expr: `COALESCE(SUM(mv.dropped_capped), 0)::bigint`, Dims: []string{"currency", "product_id", "product_group"}},
	{Name: "base_mrr_lost", Class: ClassAdditive, Family: FamMRRBase, Money: true, Unit: UnitMoney, Internal: true,
		Expr: `COALESCE(SUM(mv.lost_capped), 0)::bigint`, Dims: []string{"currency", "product_id", "product_group"}},
	{Name: "base_mrr_corrected", Class: ClassAdditive, Family: FamMRRBase, Money: true, Unit: UnitMoney, Internal: true,
		Expr: `COALESCE(SUM(mv.corrected), 0)::bigint`, Dims: []string{"currency", "product_id", "product_group"}},
	{Name: "retention_base", Class: ClassDifference, Money: true, Unit: UnitMoney, Internal: true,
		Num: "mrr_at_period_start", Den: "base_mrr_corrected", Dims: []string{"currency", "product_id", "product_group"}},
	{Name: "nrr_retained", Class: ClassDifference, Money: true, Unit: UnitMoney, Internal: true,
		Num: "retention_base", Den: "base_mrr_drop", Dims: []string{"currency", "product_id", "product_group"}},
	{Name: "grr_retained", Class: ClassDifference, Money: true, Unit: UnitMoney, Internal: true,
		Num: "retention_base", Den: "base_mrr_lost", Dims: []string{"currency", "product_id", "product_group"}},
	{Name: "nrr", Class: ClassRatio, Money: true, Unit: "ratio", Direction: UpIsGood, Num: "nrr_retained", Den: "retention_base",
		Description: "Net revenue retention: share of starting MRR retained from existing customers at period end after expansion, contraction, churn, and within-period reactivations (can exceed 100% when upgrades outweigh churn).",
		Formula:     "SUM(end MRR of opening-base customers) / base MRR, base MRR = MRR at start less the base's corrections",
		Dims:        []string{"currency", "product_id", "product_group"}},
	{Name: "grr", Class: ClassRatio, Money: true, Unit: "ratio", Direction: UpIsGood, Num: "grr_retained", Den: "retention_base",
		Description: "Gross revenue retention: share of starting MRR retained from existing customers at period end before expansion (capped at 100% per customer).",
		Formula:     "SUM(LEAST(end MRR, base MRR) of opening-base customers) / base MRR",
		Dims:        []string{"currency", "product_id", "product_group"}},
	{Name: "net_expansion_mrr", Class: ClassAdditive, Family: FamExpansion, Money: true, Unit: UnitMoney, Direction: UpIsGood,
		Description: "Net MRR added or given up by existing paying customers without leaving (plan upgrades, downgrades, seat changes, and price changes). Excludes new customers, reactivations, and churn.",
		Formula:     "SUM(expansion + contraction movements of the customers with MRR at the period's start); by product, of each customer's holding of it",
		Expr:        `COALESCE(SUM(x.delta), 0)::bigint`,
		Dims:        []string{"currency", "movement", "product_id", "product_group"}},
	{Name: "plan_moves", Class: ClassAdditive, Family: FamPlanMoves, Unit: "count", Direction: Neutral,
		Description: "Existing subscriptions that switched to a different plan during the period, split by starting plan, destination plan, and upgrade vs downgrade.",
		Formula:     "COUNT(first moves to another plan of the subscriptions holding a plan at the period's start)",
		Expr:        `COALESCE(xm.moves, 0)::bigint`,
		Dims:        []string{"from_plan", "to_plan", "plan_move"}},
	{Name: "plan_base", Class: ClassAdditive, Family: FamPlanMoves, Unit: "count", Internal: true,
		Expr: `COALESCE(hh.holders, 0)::bigint`, Dims: []string{"from_plan", "to_plan", "plan_move"}},
	{Name: "plan_move_rate", Class: ClassRatio, Unit: "ratio", Direction: Neutral, Num: "plan_moves", Den: "plan_base", Per: "from_plan",
		Description: "Share of starting subscriptions on each plan that switched to another plan during the period.",
		Formula:     "plan_moves / subscriptions holding from_plan at period start, per from_plan",
		Dims:        []string{"from_plan", "to_plan", "plan_move"}},
	{Name: "entries", Class: ClassAdditive, Family: FamEntries, Unit: "count", Direction: UpIsGood,
		Description: "New paying customers in the period (excluding reactivations), split by the plan or product they started on.",
		Formula:     "COUNT(new movements); by plan or product, those with a line entering it",
		Expr:        `COUNT(DISTINCT x.movement)::bigint`,
		Dims:        []string{"currency", "plan", "product_id", "product_group"}},
	{Name: "entry_mrr", Class: ClassAdditive, Family: FamEntries, Money: true, Unit: UnitMoney, Internal: true,
		Expr: `COALESCE(SUM(x.mrr), 0)::bigint`,
		Dims: []string{"currency", "plan", "product_id", "product_group"}},
	{Name: "entry_arpa", Class: ClassRatio, Money: true, Unit: UnitMoney, Direction: UpIsGood, Num: "entry_mrr", Den: "entries",
		Description: "Average starting MRR per new paying customer in the period (excluding reactivations).",
		Formula:     "SUM(new customers' starting MRR) / entries",
		Dims:        []string{"currency", "plan", "product_id", "product_group"}},
	{Name: "arpa", Class: ClassRatio, Money: true, Unit: UnitMoney, Direction: UpIsGood, Num: "mrr", Den: "subscribers",
		Description: "Average monthly recurring revenue per paying customer.",
		Formula:     "mrr / subscribers",
		Dims:        []string{"currency"}},
	{Name: "ltv", Class: ClassRatio, Money: true, Unit: UnitMoney, Direction: UpIsGood, Num: "arpa", Den: "trailing_churn_rate",
		Description: "Estimated customer lifetime value based on average MRR per customer divided by the trailing 3-month monthly churn rate.",
		Formula:     "arpa / monthly subscriber churn over the trailing 3 months",
		Dims:        []string{"currency"}},
	{Name: "cohort_value", Class: ClassAdditive, Family: FamCohort, Unit: "count", Internal: true,
		Dims: []string{"currency", "cohort", "months_since_start", "basis", "product_id", "product_group"}},
	{Name: "cohort_cash", Class: ClassAdditive, Family: FamCohort, Money: true, Unit: UnitMoney, Internal: true,
		Dims: []string{"currency", "cohort", "months_since_start", "product_id", "product_group"}},
	{Name: "cohort_size", Class: ClassAdditive, Family: FamCohort, Unit: "count", Internal: true,
		Dims: []string{"currency", "cohort", "months_since_start", "basis", "product_id", "product_group"}},
	{Name: "cohort_members", Class: ClassAdditive, Family: FamCohort, Unit: "count", Direction: Neutral, Untimed: true,
		Description: "Number of customers who started paying in each cohort month.",
		Formula:     "COUNT(DISTINCT customers whose first MRR movement falls in the cohort month)",
		Dims:        []string{"currency", "cohort", "months_since_start", "basis", "product_id", "product_group"}, PerProduct: true},
	{Name: "cohort_retention", Class: ClassRatio, Money: true, Unit: "ratio", Direction: UpIsGood, Untimed: true, Num: "cohort_value", Den: "cohort_size",
		Description: "Groups customers by the month they first started paying and shows what percentage remain active 1, 2, 3+ months later. Customers measures the share of original subscribers still paying; MRR measures the share of their original monthly recurring revenue still retained (which can exceed 100% when customers upgrade to higher tiers).",
		Formula:     "subscribers: cohort members with MRR at the end of month k / members acquired; mrr: cohort MRR at the end of month k / initial MRR of cohort starters",
		Dims:        []string{"currency", "cohort", "months_since_start", "basis", "product_id", "product_group"}, PerProduct: true},
	{Name: "cohort_ltv", Class: ClassRatio, Money: true, Unit: UnitMoney, Direction: UpIsGood, Untimed: true, Num: "cohort_cash", Den: "cohort_size",
		Description: "Groups customers by the month they first started paying and shows the cumulative net cash collected per customer after 0, 1, 2+ months.",
		Formula:     "cumulative net cash collected from cohort members through month k / cohort members acquired",
		Dims:        []string{"currency", "cohort", "months_since_start", "product_id", "product_group"}, PerProduct: true},
	{Name: "mrr_at_risk", Class: ClassSnapshot, Family: FamRisk, Money: true, Unit: UnitMoney, Direction: DownIsGood, Change: "net_new_mrr_at_risk",
		Description: "MRR from active subscriptions at risk due to failed renewals (past due or needing a new payment method), delinquent accounts, or cards expiring before the next renewal.",
		Formula:     "SUM(MRR of the at-risk episodes open at t); now, SUM(MRR of the subscriptions state puts at risk)",
		Expr:        `x.amount`,
		Dims:        []string{"currency", "risk_reason", "product_id", "product_group"}},
	{Name: "subscribers_at_risk", Class: ClassSnapshot, Family: FamRisk, Unit: "count", Direction: DownIsGood,
		Description: "Unique paying customers with active subscriptions at risk due to failed renewals (past due or needing a new payment method), delinquent accounts, or cards expiring before the next renewal.",
		Formula:     "COUNT(DISTINCT customers with at-risk MRR at t); now, COUNT(DISTINCT customers state puts at risk)",
		Dims:        []string{"currency", "risk_reason", "product_id", "product_group"}},
	{Name: "net_new_mrr_at_risk", Class: ClassAdditive, Family: FamRiskMoves, Money: true, Unit: UnitMoney, Direction: DownIsGood,
		Description: "Net change in at-risk MRR during the period as subscriptions enter or leave past-due status (excluding expiring cards and delinquent flags, which are point-in-time only).",
		Formula:     "SUM(MRR at entry of the episodes entering in the bucket) - SUM(MRR at entry of those leaving in it)",
		Expr:        `COALESCE(SUM(x.amount), 0)::bigint`,
		Dims:        []string{"currency", "risk_reason", "product_id", "product_group"}},
	// --- payment health: one measure per funnel, its rates slice it ---------------
	{Name: "attempts", Class: ClassAdditive, Family: FamAttempts, Unit: "count", Direction: Neutral,
		Description: "Card authorization attempts sent to a payment provider (verifications, initial sales, renewals, and retries), split by outcome and decline cause.",
		Formula:     "COUNT(payment attempts)",
		Agg:         count(""),
		Dims:        with(attemptDims, "outcome")},
	{Name: "authorization_rate", Class: ClassRatio, Unit: "ratio", Direction: UpIsGood,
		Num: "attempts", NumSlice: Slice{"outcome": {"approved"}}, Den: "attempts", DenSlice: Slice{"outcome": {"approved", "declined"}},
		Description: "Share of issuer-answered card attempts that were approved (excluding merchant refusals and processing errors).",
		Formula:     "attempts(approved) / attempts(approved, declined)"},
	{Name: "issuer_discretion_decline_rate", Class: ClassRatio, Unit: "ratio", Direction: DownIsGood,
		Num: "attempts", NumSlice: Slice{"outcome": {"declined"}, "decline_cause": {"issuer", "fraud"}}, Den: "attempts", DenSlice: Slice{"outcome": {"approved", "declined"}},
		Description: "Share of issuer-answered card attempts declined at the card bank's discretion (such as do not honor, generic decline, or suspected fraud).",
		Formula:     "attempts(declined: issuer, fraud) / attempts(approved, declined)"},
	{Name: "processing_error_rate", Class: ClassRatio, Unit: "ratio", Direction: DownIsGood,
		Num: "attempts", NumSlice: Slice{"outcome": {"error"}}, Den: "attempts", DenSlice: Slice{"outcome": {"approved", "declined", "refused", "error"}},
		Description: "Share of payment attempts that failed due to provider, network, or processing errors (excluded from authorization rate).",
		Formula:     "attempts(error) / attempts(approved, declined, refused, error)"},
	{Name: "merchant_refusal_rate", Class: ClassRatio, Unit: "ratio", Direction: DownIsGood,
		Num: "attempts", NumSlice: Slice{"outcome": {"refused"}}, Den: "attempts", DenSlice: Slice{"outcome": {"approved", "declined", "refused", "error"}},
		Description: "Share of payment attempts blocked by merchant or gateway rules before reaching the card issuer (excluded from authorization rate).",
		Formula:     "attempts(refused) / attempts(approved, declined, refused, error)"},
	{Name: "failed_first_payments", Class: ClassAdditive, Family: FamFirstPayments, Unit: "count", Direction: DownIsGood,
		Description: "First-purchase card attempts that did not succeed, split by decline cause (excluding suspected card testers).",
		Formula:     "COUNT(first-purchase attempts not approved, card testing left out)",
		Agg:         count("NOT x.ok"),
		Dims:        []string{"decline_cause", "rail", "psp", "product_id", "product_group"}},
	{Name: "buyers", Class: ClassAdditive, Family: FamBuyers, Unit: "count", Direction: Neutral, PerProduct: true,
		Description: "Real customers who attempted a first purchase (excluding suspected card testers), split by whether they paid on the first try, paid after retrying within 7 days, gave up, or are still pending.",
		Formula:     "COUNT(checkouts started in the bucket)",
		Agg:         count(""),
		Dims:        []string{"checkout_outcome", "psp", "product_id", "product_group"}},
	{Name: "checkout_loss_rate", Class: ClassRatio, Unit: "ratio", Direction: DownIsGood, PerProduct: true,
		Num: "buyers", NumSlice: Slice{"checkout_outcome": {"lost"}},
		Den: "buyers", DenSlice: Slice{"checkout_outcome": {"paid_first_try", "paid_after_failure", "lost"}},
		Description: "Share of real buyers whose first payment failed and who did not complete a purchase within 7 days.",
		Formula:     "buyers(lost) / buyers(paid_first_try, paid_after_failure, lost)"},
	{Name: "card_testers", Class: ClassDistinct, Family: FamCardTesting, Unit: "count", Direction: DownIsGood,
		Description: "Accounts flagged for suspected card testing (rapid multi-card declines or shared-network decline spikes); their attempts are excluded from buyer metrics.",
		Formula:     "COUNT(DISTINCT accounts) over suspected card-testing attempts",
		Agg:         distinct(`x.customer_id`, "x.tester"),
		Dims:        []string{"psp"}},
	{Name: "rebills", Class: ClassAdditive, Family: FamRebillCycles, Unit: "count", Direction: Neutral,
		Description: "Subscription renewal cycles by due date, split by outcome (paid on first try, recovered via dunning, lost, or still open in dunning).",
		Formula:     "COUNT(rebill cycles)",
		Agg:         count(""),
		Dims:        with(cycleDims, "outcome")},
	{Name: "first_try_rebill_approval_rate", Class: ClassRatio, Unit: "ratio", Direction: UpIsGood,
		Num: "rebills", NumSlice: Slice{"first_outcome": {"approved"}}, Den: "rebills", DenSlice: Slice{"first_outcome": {"approved", "declined", "refused", "error"}},
		Description: "Share of attempted subscription renewals approved on the first try.",
		Formula:     "rebills(first_outcome approved) / rebills(first_outcome approved, declined, refused, error)"},
	{Name: "rebill_rate", Class: ClassRatio, Unit: "ratio", Direction: UpIsGood,
		Num: "rebills", NumSlice: Slice{"outcome": {"approved", "recovered"}}, Den: "rebills", DenSlice: Slice{"outcome": {"approved", "recovered", "lost", "open"}},
		Description: "Share of due subscription renewals collected (either on the first try or after dunning retries, keeping open dunning cycles in the denominator).",
		Formula:     "rebills(approved, recovered) / rebills(approved, recovered, lost, open)"},
	{Name: "dunning_recovery_rate", Class: ClassRatio, Unit: "ratio", Direction: UpIsGood,
		Num: "rebills", NumSlice: Slice{"outcome": {"recovered"}},
		Den: "rebills", DenSlice: Slice{"outcome": {"recovered", "lost", "open"}, "first_outcome": {"declined", "refused", "error", "missed"}},
		Description: "Share of failed or missed renewals subsequently collected by dunning retries, card updates, or late provider charges.",
		Formula:     "rebills(recovered) / rebills(recovered, lost, open with first_outcome declined, refused, error or missed)",
		Dims:        cycleDims},
	{Name: "recovered_subscriptions", Class: ClassDistinct, Family: FamRebillCycles, Unit: "count", Direction: UpIsGood,
		Description: "Unique subscriptions saved by dunning recovery in the period, split by recovery channel (automatic retry, customer retry, card update, or late provider charge).",
		Formula:     "COUNT(DISTINCT subscription_id) over recovered rebill cycles",
		Agg:         distinct(`cy.subscription_id`, `cy.won_at <= @to AND cy.first_failed`),
		Dims:        cycleDims},
	{Name: "recovered_revenue", Class: ClassAdditive, Family: FamRebillCycles, Money: true, Unit: UnitMoney, Direction: UpIsGood,
		Description: "Settled revenue saved by dunning recovery from renewals that failed or were missed on the first try and were later collected.",
		Formula:     "SUM(settled amount) over recovered rebill cycles",
		Agg:         sum(`cy.won_amount`, `cy.won_at <= @to AND cy.first_failed`),
		Dims:        cycleDims},
	{Name: "credits_sold", Class: ClassAdditive, Family: FamCreditsSold, Money: true, Unit: UnitMoney, Direction: UpIsGood,
		Description: "Cash paid for prepaid credit grants (deferred until credits are spent or expire, not recognised as revenue on sale).",
		Formula:     "SUM(paid_amount) of paid wallet grants, as each was made",
		Expr:        `COALESCE(SUM(cl.paid_amount), 0)::bigint`,
		Dims:        creditsSoldDims},
	{Name: "usage_charged", Class: ClassAdditive, Family: FamUsageCharged, Money: true, Unit: UnitMoney, Direction: UpIsGood,
		Description: "Priced metered usage accrued in the period after volume-tier discounts.",
		Formula:     "SUM(charged amount) of usage history",
		Agg:         sum(`uc.amount`, ""),
		Dims:        usageDims},
	{Name: "usage_units", Class: ClassAdditive, Family: FamUsage, Unit: "count", Direction: UpIsGood,
		Description: "Total settled metered usage requests recorded in the period.",
		Formula:     "SUM(requests) of usage history's event rows",
		Expr:        `COALESCE(SUM(ud.requests) FILTER (WHERE ud.meter_key = ''), 0)::bigint`,
		Dims:        usageDims},
	{Name: "active_customers", Class: ClassDistinct, Family: FamUsage, Unit: "count", Direction: UpIsGood,
		Description: "Unique customers with recorded metered usage during the period.",
		Formula:     "COUNT(DISTINCT customers) over usage history",
		Expr:        `COUNT(DISTINCT ud.customer_id)`,
		Dims:        []string{"currency", "event_type"}},
	// --- revenue on the accrual basis, and balances, computed on read ----------------
	{Name: "recognized_revenue", Class: ClassAdditive, Family: FamRevenue, Money: true, Unit: UnitMoney, Direction: UpIsGood,
		Description: "Net revenue earned on the accrual basis as service is delivered, usage accrues, or prepaid credit is spent or expires (after refunds, chargebacks, and adjustments).",
		Formula:     "SUM(recognitions of paid lines, wallet grants and usage owed dated in the range)",
		Dims:        []string{"currency", "account", "product_id"}},
	{Name: "scheduled_revenue", Class: ClassAdditive, Family: FamRunoff, Money: true, Unit: UnitMoney, Direction: Neutral,
		Description: "Paid deferred revenue scheduled to be recognised in upcoming months as remaining service periods are delivered.",
		Formula:     "SUM(recognitions still to come of paid lines)",
		Dims:        []string{"currency", "account", "product_id"}},
	{Name: "balance", Class: ClassSnapshot, Family: FamBalances, Money: true, Unit: UnitMoney, Direction: Neutral, Per: "account",
		Description: "Point-in-time balance by accounting category: deferred revenue (paid service not yet delivered), prepaid credit liability, usage receivable, and customer credit units.",
		Formula:     "deferred_revenue: paid lines' money less what they recognised by t; deferred_revenue_credit: open grants' remaining units at their rate; usage_receivable and customer_units: the balances less what moved from t",
		Dims:        []string{"currency", "account"}},
	{Name: "customers_at_depletion_risk", Class: ClassSnapshot, Family: FamDepletion, Unit: "count", Direction: DownIsGood,
		Description: "Customers whose prepaid credit balance covers 7 days or less at their trailing 7-day usage rate.",
		Formula:     "COUNT(customers with balance / (7d burn / 7) <= 7 days)",
		Dims:        []string{}},
	// --- incidents (merchant-audience, GroupBusiness) ----------------------------
	// open_incidents scopes strictly to merchant-audience incidents via
	// merchantIncidentWhere() and powers the 4 merchant incident gauge tiles on
	// /ops/incidents for merchant staff.
	{Name: "open_incidents", Class: ClassSnapshot, Family: FamIncidents, Unit: "count", Direction: DownIsGood,
		Description: "Open merchant-facing billing issues (such as payment without access, access without payment, or duplicate coverage), split by whether staff review is needed.",
		Formula:     "COUNT(merchant-audience incidents open at t)",
		Expr:        `COUNT(f.id)`,
		Dims:        []string{"incident_type", "incident_group", "severity", "needs_person"}},
	// --- ops: operator-only telemetry (requires root:metrics:read) ---------------
	{Name: "verification_pressure", Class: ClassSnapshot, Family: FamSubsSnapshot, Unit: "count", Group: GroupOps, Direction: DownIsGood,
		Description: "subscriptions awaiting provider verification past their paid-through date at t; its age trending up means verification (pull, probe, converge) is down",
		Formula:     "COUNT(unverified subscriptions past paid-through at t)",
		Expr:        `COUNT(s.id) FILTER (WHERE ` + verificationPressure + `)`,
		Dims:        webhookDims},
	{Name: "verification_pressure_age_seconds", Class: ClassSnapshot, Family: FamSubsSnapshot, Unit: "seconds", Group: GroupOps, Direction: DownIsGood,
		Description: "seconds the oldest unverified subscription is past its paid-through date at t (0 when none)",
		Formula:     "MAX(t - paid-through) over unverified subscriptions past it",
		Expr:        `COALESCE(MAX(EXTRACT(EPOCH FROM (edge.bucket - s.current_period_ends_at))) FILTER (WHERE ` + verificationPressure + `), 0)::float8`,
		Dims:        webhookDims},
	{Name: "webhook_silence_age_seconds", Class: ClassSnapshot, Family: FamWebhookHealth, Unit: "seconds", Group: GroupOps, Direction: DownIsGood,
		Description: "seconds since the last signature-VERIFIED inbound webhook per PSP at t (since tracking began when none was ever accepted); rejects never advance it",
		Formula:     "t - the last accepted webhook (or the PSP's creation), per PSP",
		Expr:        `MAX(GREATEST(EXTRACT(EPOCH FROM (edge.bucket - COALESCE(wh.last_webhook_at, wh.created_at))), 0))::float8`,
		Dims:        webhookDims},
	{Name: "webhook_rejects", Class: ClassAdditive, Family: FamSignals, Unit: "count", Group: GroupOps, Direction: DownIsGood,
		Description: "inbound webhooks that FAILED verification (bad signature / disallowed source), by hour — a spike means webhooks arrive but the signing secret is wrong",
		Formula:     "SUM(webhook.rejected counts)",
		Expr:        `COALESCE(SUM(sg.count) FILTER (WHERE sg.signal = 'webhook.rejected'), 0)::bigint`,
		Dims:        webhookDims},
	{Name: "webhook_drift_events", Class: ClassAdditive, Family: FamSignals, Unit: "count", Group: GroupOps, Direction: DownIsGood,
		Description: "provider-state corrections that arrived by PULL with no webhook accepted since the previous pull (partial webhook breakage), by hour",
		Formula:     "SUM(webhook.drift counts)",
		Expr:        `COALESCE(SUM(sg.count) FILTER (WHERE sg.signal = 'webhook.drift'), 0)::bigint`,
		Dims:        webhookDims},
	{Name: "net_new_members", Class: ClassAdditive, Family: FamMemberMoves, Unit: "count", Direction: UpIsGood,
		Description: "Net change in customers with active access during the period (new members minus members whose access ended), optionally split by member state or product.",
		Formula:     "COUNT(runs of holding access starting in the bucket) - COUNT(runs ending in it); by member_state, entries into the state less leaves of it",
		Dims:        []string{"member_state", "product_id", "product_group"}, PerProduct: true},
	{Name: "members", Class: ClassSnapshot, Family: FamMembers, Unit: "count", Direction: UpIsGood, Change: "net_new_members",
		Description: "Unique customers holding active access at the end of the period (from a subscription, grace period, grant, comp, or purchase), optionally split by member state (at risk, leaving, unknown, new, returning, stable, or no subscription).",
		Formula:     "COUNT(customers with a live access window at t), each in its first state; by product_id, each product's holders",
		Dims:        []string{"member_state", "product_id", "product_group"}, PerProduct: true},
}

// Deferred names the measures later phases build; naming one is refused as
// planned.
var Deferred = []string{
	"revenue_nrr",
}

// Caveats are documented limitations surfaced verbatim in /schema.
var Caveats = []string{
	"money is gross of processor fees on every rail: OpenRails records no fees",
	"recognized_revenue, scheduled_revenue and balance are computed on read from paid invoice lines, payments, wallet grants and their wallet transactions; a past month reads the same once later activity lands. A balance movement is dated when it happened, usage owed as it accrued",
	"money never sums across currencies; when a money measure is grouped without a single-currency filter, 'currency' is added as an implicit group-by dimension",
	"cash is signed: refunds and chargebacks are negative, a won dispute's return positive; its total is net cash. recognized_revenue is signed by account the same way; its total is net revenue",
	"MRR measures read the MRR movements as of the query, cached for 10 minutes: a cancellation at period end is a movement dated at its end, counted once it passes; netted per customer and currency per transaction. At-risk MRR now reads state; its past reads cases of the subscriptions' own status, so card_expiring and delinquent have no history",
	"a level's series (a snapshot: mrr, members, balance, at-risk MRR) reads each bucket as it ends, the range's end for the last and never after the query's instant, so its last point is its figure; without a time grouping it reads the range's end. A rate's opening base reads each bucket's start",
	"token_type exists from its instrumentation onward: NULL/legacy rows read 'unknown' and are excluded from token_type-filtered analyses; kind on payments exists from instrumentation onward; older and imported rows read 'unknown'. Declines are measured on attempts, not payments: Stripe- and CCBill-owned renewals are recorded as their providers report them",
	"attempts and rebill cycles begin at their instrumentation: earlier history lives in payments and the provider. Cycles are dated by their due date; their outcome is as of the range end: a cycle past its 15-day dunning window is lost. A renewal its provider collects is a cycle once an attempt or a miss records it",
	"time buckets zero-fill: a bucket present with zeros means genuinely zero activity, not missing data",
	"checkouts and sales count checkouts from their instrumentation (a purchase number set), dated by creation and payment; a zero-total checkout is a sale but not a checkout. Step and outcome are as of the range end; a checkout past its expiry is abandoned. Unpaid checkouts that never reached a payment attempt are kept 90 days. Attribution is the merchant's, unverified; country and language are the customer's, never their address",
}

// registry completes the declared measures: a funnel measure's Expr from its
// Agg, each sliced ratio's components as internal measures, every measure's
// dimension values. It checks the whole registry, so a bad entry fails at
// start, never in a query.
func registry(declared []Measure) []Measure {
	out := slices.Clone(declared)
	index := map[string]int{}
	for i := range out {
		m := &out[i]
		if _, dup := index[m.Name]; dup {
			panic("metrics: measure " + m.Name + " declared twice")
		}
		index[m.Name] = i
		if m.Agg != nil {
			m.Expr = m.Agg("")
		}
		if m.Group == "" {
			m.Group = GroupBusiness
		}
		if !m.Internal && m.Direction == "" {
			panic("metrics: measure " + m.Name + " declares no direction")
		}
	}
	for i := range out {
		m := &out[i]
		if m.Change == "" {
			continue
		}
		c, ok := index[m.Change]
		if !ok || m.Class != ClassSnapshot || out[c].Class != ClassAdditive || out[c].Internal || out[c].Unit != m.Unit || out[c].Money != m.Money {
			panic("metrics: measure " + m.Name + " names " + m.Change + ", no additive measure of its unit, as its change")
		}
	}
	var parts []Measure
	for i := range out {
		m := &out[i]
		if !m.composite() {
			continue
		}
		num, okNum := index[m.Num]
		den, okDen := index[m.Den]
		if !okNum || !okDen {
			panic("metrics: measure " + m.Name + " names a missing component")
		}
		base := slices.Clone(out[num].Dims)
		base = slices.DeleteFunc(base, func(d string) bool { return !out[den].allowsDim(d) })
		if m.NumSlice != nil {
			parts = append(parts, slicePart(m.Name+"__num", out[num], m.NumSlice, m.Prior))
			m.Num = m.Name + "__num"
		}
		if m.DenSlice != nil {
			parts = append(parts, slicePart(m.Name+"__den", out[den], m.DenSlice, m.Prior))
			m.Den = m.Name + "__den"
		}
		if m.Dims == nil {
			m.Dims = slices.DeleteFunc(base, func(d string) bool { return m.NumSlice[d] != nil || m.DenSlice[d] != nil })
		}
		for _, d := range m.Dims {
			if !slices.Contains(base, d) {
				panic("metrics: measure " + m.Name + " allows " + d + ", which a component lacks")
			}
		}
	}
	out = append(out, parts...)
	for _, m := range out {
		if kind := families[m.Family].Kind; m.Prior && !m.composite() && kind != "flow" && kind != "trailing" {
			panic("metrics: measure " + m.Name + " reads the months before the range from a " + kind + " family")
		}
	}
	byName := map[string]*Measure{}
	for i := range out {
		byName[out[i].Name] = &out[i]
	}
	for i := range out {
		m := &out[i]
		fam := m.Family
		for leaf := m; leaf.composite(); leaf = byName[leaf.Num] {
			fam = byName[leaf.Num].Family
		}
		spec := families[fam]
		m.values = map[string][]string{}
		for _, d := range m.Dims {
			dim, ok := dimensionByName[d]
			if !ok {
				panic("metrics: measure " + m.Name + " allows unknown dimension " + d)
			}
			if v, ok := spec.DimValues[d]; ok {
				m.values[d] = v
			} else {
				m.values[d] = dim.Values
			}
		}
	}
	return out
}

// slicePart is the internal measure counting base over one slice, over the
// three months before the range when prior.
func slicePart(name string, base Measure, s Slice, prior bool) Measure {
	if base.Agg == nil {
		panic("metrics: " + name + " slices " + base.Name + ", which declares no Agg")
	}
	spec := families[base.Family]
	dims := make([]string, 0, len(s))
	for d := range s {
		dims = append(dims, d)
	}
	slices.Sort(dims)
	preds := make([]string, 0, len(dims))
	for _, d := range dims {
		expr, ok := spec.DimExprs[d]
		if !ok || !base.allowsDim(d) {
			panic("metrics: " + name + " slices " + base.Name + " by " + d + ", which it lacks")
		}
		if _, joined := spec.DimJoins[d]; joined {
			panic("metrics: " + name + " slices by " + d + ", which needs a join")
		}
		vocabulary, ok := spec.DimValues[d]
		if !ok {
			vocabulary = dimensionByName[d].Values
		}
		for _, v := range s[d] {
			if vocabulary != nil && !slices.Contains(vocabulary, v) {
				panic(fmt.Sprintf("metrics: %s slices %s by %s=%q, not one of its values", name, base.Name, d, v))
			}
		}
		preds = append(preds, "("+expr+") IN ("+quoted(s[d])+")")
	}
	return Measure{Name: name, Class: ClassAdditive, Family: base.Family, Group: base.Group, Unit: base.Unit, Money: base.Money,
		Expr: base.Agg(strings.Join(preds, " AND ")), Dims: base.Dims, Internal: true, Prior: prior}
}

// --- lookups -----------------------------------------------------------------

var measureByName = func() map[string]*Measure {
	m := make(map[string]*Measure, len(Measures))
	for i := range Measures {
		m[Measures[i].Name] = &Measures[i]
	}
	return m
}()

var dimensionByName = func() map[string]*Dimension {
	m := make(map[string]*Dimension, len(Dimensions))
	for i := range Dimensions {
		m[Dimensions[i].Name] = &Dimensions[i]
	}
	return m
}()

// PublicMeasureNames lists requestable (non-internal) measures.
func PublicMeasureNames() []string {
	out := make([]string, 0, len(Measures))
	for i := range Measures {
		if !Measures[i].Internal {
			out = append(out, Measures[i].Name)
		}
	}
	return out
}

// DimensionNames lists all dimensions (including time).
func DimensionNames() []string {
	out := make([]string, 0, len(Dimensions))
	for i := range Dimensions {
		out = append(out, Dimensions[i].Name)
	}
	return out
}

func (m *Measure) allowsDim(dim string) bool {
	return slices.Contains(m.Dims, dim)
}

// valuesOf is dim's closed vocabulary on m; nil is open.
func (m *Measure) valuesOf(dim string) []string {
	return m.values[dim]
}

// Values is a dimension's closed vocabulary on the measure, in its order;
// nil when open.
func (m *Measure) Values(dim string) []string {
	return m.valuesOf(dim)
}

// composite reports whether the measure is computed from two others.
func (m *Measure) composite() bool {
	return m.Class == ClassRatio || m.Class == ClassDifference || m.Class == ClassProduct
}

// prior reports a measure any of whose components reads the three months
// before the range.
func (m *Measure) prior() bool {
	for _, leaf := range m.components() {
		if leaf.Prior {
			return true
		}
	}
	return false
}

// forecast reports a measure any of whose components is a forecast, read at
// the rates of the three months before the range.
func (m *Measure) forecast() bool {
	for _, leaf := range m.components() {
		if leaf.Family == FamForecast || leaf.Family == FamNewSalesForecast {
			return true
		}
	}
	return false
}

// components returns the leaf measures a measure needs computed (itself for
// a leaf; its components' leaves for a ratio or a difference).
// utcDays reports a measure any of whose components reads a rollup kept per
// UTC date (a Calendar family).
func (m *Measure) utcDays() bool {
	for _, leaf := range m.components() {
		if families[leaf.Family].Calendar {
			return true
		}
	}
	return false
}

func (m *Measure) components() []*Measure {
	if !m.composite() {
		return []*Measure{m}
	}
	num, den := measureByName[m.Num], measureByName[m.Den]
	var out []*Measure
	out = append(out, num.components()...)
	out = append(out, den.components()...)
	return out
}

// riskReasonValues are the risk_reason dimension's values.
func riskReasonValues() []string {
	var out []string
	for _, r := range billing.MRRRiskReasons() {
		out = append(out, string(r))
	}
	return out
}

// declineReasonValues are the reason dimension's values.
// visaCategory is Visa's category of a declined Visa row's issuer code.
func visaCategory(alias string) string {
	in := func(codes []string) string { return "('" + strings.Join(codes, "', '") + "')" }
	codes := decline.VisaCategoryCodes()
	return fmt.Sprintf(`CASE WHEN %[1]s.outcome = 'approved' OR %[1]s.card_brand IS DISTINCT FROM 'visa' OR %[1]s.issuer_code IS NULL THEN ''
		WHEN upper(btrim(%[1]s.issuer_code)) IN %[2]s THEN '1' WHEN upper(btrim(%[1]s.issuer_code)) IN %[3]s THEN '2'
		WHEN upper(btrim(%[1]s.issuer_code)) IN %[4]s THEN '3' ELSE '4' END`, alias, in(codes[1]), in(codes[2]), in(codes[3]))
}

// networkTransactionID is whether a row's stored-credential charge cited
// its storing transaction: an initial transaction id sent, or a Stripe card
// Stripe stored and links itself.
func networkTransactionID(alias string) string {
	return fmt.Sprintf(`CASE WHEN %[1]s.mandate_id IS NULL THEN 'none'
		WHEN %[1]s.sent_initial_transaction_id IS NOT NULL OR %[1]s.rail = 'stripe' THEN 'sent' ELSE 'missing' END`, alias)
}

func attemptOutcomeValues() []string {
	var out []string
	for _, o := range billing.AttemptOutcomes() {
		out = append(out, string(o))
	}
	return out
}

func declineCauseValues() []string {
	var out []string
	for _, c := range billing.DeclineCauses() {
		out = append(out, string(c))
	}
	return out
}

func declineReasonValues() []string {
	var out []string
	for _, r := range billing.DeclineReasons() {
		out = append(out, string(r))
	}
	slices.Sort(out)
	return out
}
