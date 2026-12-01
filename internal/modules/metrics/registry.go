package metrics

import (
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/decline"
	"github.com/open-rails/openrails/internal/disputerules"
	"github.com/open-rails/openrails/internal/modules/solana/solanasubs"
	"github.com/open-rails/openrails/internal/reconcile"
)

// The registry is the single source of truth for the metrics vocabulary:
// it drives validation, SQL compilation, /schema, and the LLM context doc.
// SQL text comes ONLY from fragments declared here; client strings are bind
// parameters, never SQL.
//
// A funnel is one measure (attempts, purchases, rebills, payments) whose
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
	GroupOps      Group = "ops"      // operator signals: the ops view and findings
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
	FamPayments       Family = "payments"         // flow over billing.payments (purchased_at) and the processor fees in ledger_daily
	FamGrants         Family = "grants"           // flow over credit-purchase grant lots (created_at)
	FamUsage          Family = "usage"            // flow over the event store's usage history (day)
	FamUsageCharged   Family = "usage_charged"    // flow over usage history, one row per charge (day)
	FamLimitsReached  Family = "limits_reached"   // flow over limit windows (reached_at)
	FamSubsSnapshot   Family = "subs_snapshot"    // interval reconstruction over subscriptions
	FamEntitlSnapshot Family = "entitl_snapshot"  // interval reconstruction over product access and product keys
	FamRevenue        Family = "revenue"          // flow over ledger_daily: the general ledger's income-statement accounts
	FamCreditsSold    Family = "credits_sold"     // flow over ledger_daily: credit lots' money deferred as it was paid
	FamBalances       Family = "balances"         // an account's ledger_type_totals less its ledger_daily flows from t
	FamRunoff         Family = "runoff"           // live revenue_schedules' recognitions still to post, computed in Go
	FamDepletion      Family = "depletion"        // per-customer balance vs trailing-7d burn
	FamWebhookHealth  Family = "webhook_health"   // snapshot over webhook_health watermarks
	FamWebhookDaily   Family = "webhook_daily"    // flow over webhook_health_daily counter buckets
	FamAttempts       Family = "attempts"         // flow over payment_attempts (attempted_at)
	FamPurchases      Family = "purchases"        // flow over purchases, one per purchase_id (first attempt)
	FamFirstPayments  Family = "first_payments"   // first-purchase attempts, card testing left out (compileFirstPayments)
	FamBuyers         Family = "buyers"           // customers' checkouts, dated at their first attempt (compileBuyers)
	FamCardTesting    Family = "card_testing"     // customer-present card attempts, suspected card testers marked (compileCardTesting)
	FamRebillCycles   Family = "rebill_cycles"    // cohort over rebill_cycles (due_at: the period that came due)
	FamFindings       Family = "findings"         // snapshot over reconciliation_findings: open at t
	FamCheckouts      Family = "checkouts"        // flow over checkouts: invoices started for a customer to pay (created_at)
	FamSales          Family = "sales"            // flow over paid checkouts (completed_at)
	FamDisputes       Family = "disputes"         // flow over disputes (a chargeback when it became one, else disputed_at)
	FamFraudReports   Family = "fraud_reports"    // flow over fraud_reports (reported_at)
	FamNetwork        Family = "network"          // flow over network_activity_daily (day_at)
	FamNetworkPrior   Family = "network_prior"    // flow over network_activity_daily, each day counted a month later
	FamRisk           Family = "risk"             // at-risk MRR at t: risk episodes before t, state at or after the as-of instant
	FamRiskFlows      Family = "risk_flows"       // flow over closed mrr_risk_cases (closed_at)
	FamRiskMoves      Family = "risk_moves"       // flow over at-risk episodes entering (entered_at) and leaving (left_at)
	FamMRR            Family = "mrr"              // the movements before t; by product their lines, without a currency the customer-level logos
	FamMRRFlows       Family = "mrr_movements"    // flow over mrr_movements by kind (occurred_at)
	FamMRRBase        Family = "mrr_base"         // flow over the movements of the customers with MRR at each period's start: its opening base
	FamMRRTrailing    Family = "mrr_trailing"     // the opening base and its churn over the three months ending at each bucket's end
	FamExpansion      Family = "expansion"        // the opening base's expansion and contraction movements; by product their lines
	FamPlanMoves      Family = "plan_moves"       // subscriptions' moves between plans and the plans they held at each period's start, from the lines
	FamEntries        Family = "entries"          // new customers' movements; by plan or product the lines they entered with
	FamFirstUpgrade   Family = "first_upgrade"    // customers' first upgrades, from the lines and their movements' customers
	FamScheduled      Family = "scheduled_mrr"    // scheduled movements still ahead and scheduled changes priced now, by when they take effect
	FamCommitted      Family = "committed"        // the MRR at t of cancel decisions and downgrades pending at t
	FamUnconfirmed    Family = "unconfirmed"      // the MRR at t of subscriptions unverified at t (their status history)
	FamMembers        Family = "members"          // customers holding access at t, each in one state
	FamMemberMoves    Family = "member_moves"     // flow over customers' joins and leaves of holding access
	FamCohort         Family = "mrr_cohort"       // movements by cohort month and months since it
	FamCancellations  Family = "cancellations"    // flow over subscription_cancellations (decided_at)
	FamRenewalsDue    Family = "renewals_due"     // flow over live subscriptions' renewals still ahead (each cycle from current_period_ends_at)
	FamForecast       Family = "forecast"         // the same renewals at the rates of the months before the range, read after them (runForecast)
	FamUndated        Family = "undated_renewals" // live subscriptions whose next renewal no provider has dated, at the query's instant
	FamUnpriced       Family = "unpriced"         // flow over unpriced_purchases still without an amount (paid_at)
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

const (
	// A subscription's MRR is billing.price_mrr, the one MRR the subscription
	// rows and movements count; the coarse cycle labels never set a billing
	// boundary.
	priceMRRExpr     = `billing.price_mrr(pr, s.quantity)`
	billingCycleExpr = `billing.billing_cycle_label(COALESCE(pr.billing_interval_hours, pr.billing_interval_months * 730))`

	// A sale row has no refunded_payment_id; a reversal (refund, chargeback,
	// won dispute) names its sale and its reversal_kind. Settled rows count;
	// a pending or failed refund does not.
	settledRow     = `p.status IN ('succeeded','refunded')`
	reversalKindOf = `CASE WHEN p.fee THEN 'fee' WHEN p.refunded_payment_id IS NULL THEN '%s'
		WHEN p.reversal_kind = 'refund' THEN 'refund'
		WHEN p.reversal_kind = 'chargeback' THEN 'chargeback'
		ELSE 'dispute_won' END`
)

// Dimensions is the dimension registry.
var Dimensions = []Dimension{
	{Name: "time", Description: "bucket by the query grain (auto|day|week|month|quarter|year), on the calendar of the merchant's accounting timezone"},
	{Name: "currency", Description: "currency code; added implicitly when a money measure is grouped without a single-currency filter"},
	{Name: "rail", Description: "payment rail: nmi, ccbill, stripe or solana"},
	{Name: "psp", Description: "the PSP's id (psp_…), empty when none"},
	{Name: "account", Description: "the general-ledger account, as the books name it. On recognized_revenue the income-statement account: subscription_revenue | one_time_revenue | usage_revenue | breakage_revenue (revenue, adding) | refunds | chargebacks | revenue_adjustments | promotional_credit (contra revenue) | bad_debt (subtracting). On balance the balance-sheet account: deferred_revenue (paid service not yet delivered) | deferred_revenue_credit (prepaid credit, in money) | usage_receivable | allowance_doubtful (its share reserved as uncollectible) | unapplied_cash | customer_units (the units book's credit balances, per unit). On cash and payments the revenue account the payment's bill funds: subscription_revenue | one_time_revenue | usage_revenue (a usage invoice or a bill of credit only; empty on a fee)", Values: accountValues},
	{Name: "transfer_type", Description: "the general ledger's transfer type that moved the account: on recognized_revenue revenue_recognized (service earned) | credit_released (prepaid credit spent) | usage_accrued | usage_collected | credit_breakage (a lot lapsed) | credit_forfeited (revoked) | refund_recognized | chargeback_recognized | dispute_won | ... (docs/architecture/books.md)", Values: transferTypeValues},
	{Name: "product_id", Description: "product id (prod_<uuid>, the catalog's spelling)", Parse: typedDimValue(func(s string) (fmt.Stringer, error) { return billing.ParseProductID(s) })},
	{Name: "product_group", Description: "what a customer holds as one product: a tier group, whose tiers are one product (tier_group:<name>), else the product (prod_<uuid>)"},
	{Name: "price_id", Description: "immutable price id (product:price:v1)", Parse: typedDimValue(func(s string) (fmt.Stringer, error) { return billing.ParsePriceID(s) })},
	{Name: "billing_cycle", Description: "price cadence: hourly|daily|weekly|monthly|quarterly|semiannual|annual|one_time", Values: []string{"hourly", "daily", "weekly", "monthly", "quarterly", "semiannual", "annual", "one_time"}},
	{Name: "cancel_type", Description: "cancellation type recorded on the subscription (e.g. user, merchant, chargeback, failed_payment, expired)"},
	{Name: "reversed", Description: "whether a cancellation was later reversed (a resume): true | false", Values: []string{"true", "false"}},
	{Name: "movement", Description: "what moved MRR: new (from none: never having paid for a subscription, or a first currency while another has MRR) | expansion | contraction | churn (to none) | reactivation (from none after MRR, or with none after paying for an earlier subscription, its end known or not) | correction (a prune or its undo) | opening (MRR of a subscription whose start no source recorded, from its earliest evidence: the record opens there, it is not new and not in net new MRR); an import's at the dates of its subscriptions' history; on scheduled_mrr churn | contraction | expansion", Values: []string{"new", "expansion", "contraction", "churn", "reactivation", "correction", "opening"}},
	{Name: "plan", Description: "the plan a new customer began on: its price's product and price keys (product:price), a price's revisions one plan"},
	{Name: "from_plan", Description: "the plan a subscription held: its price's product and price keys (product:price), a price's revisions one plan; on plan_holders the plan it held as the period began"},
	{Name: "to_plan", Description: "the plan a subscription moved to (product:price)"},
	{Name: "plan_move", Description: "a move between plans: upgrade (the subscription's MRR rose) | downgrade (it fell)", Values: []string{"upgrade", "downgrade"}},
	{Name: "churn_type", Description: "why a customer churned: voluntary (their or the merchant's cancel) | chargeback | involuntary (a failed payment) | unknown (an end no one recorded a reason for)", Values: []string{"voluntary", "involuntary", "chargeback", "unknown"}},
	{Name: "cohort", Description: "the month (YYYY-MM, accounting timezone) a customer first had MRR"},
	{Name: "months_since_start", Description: "whole months since the cohort's month: 0 is the cohort's own month"},
	{Name: "basis", Description: "what cohort_retention counts: subscribers (customers with MRR; default) | mrr", Values: []string{"subscribers", "mrr"}},
	{Name: "customer", Description: "the customer id (usage and limit measures)", Parse: typedDimValue(func(s string) (fmt.Stringer, error) { return billing.ParseCustomerID(s) })},
	{Name: "invoker", Description: "the invoker that fired a usage event (usage measures; read from raw usage events, kept 90 days, so the range must start within them)"},
	{Name: "checkout_outcome", Description: "how a customer's checkout ended, dated at their first attempt: paid_first_try | paid_after_failure (an approval within 7 days of the first failure) | lost (none within 7 days: they gave up) | pending (failed under 7 days ago, nothing approved yet)", Values: checkoutOutcomes},
	{Name: "outcome", Description: "how a funnel's row ended; its values depend on the measure (dim_values): attempts approved | declined (the issuer said no) | refused (the merchant or its gateway refused it first) | error (it did not complete); purchases approved | recovered | failed | open; rebills approved | recovered | lost | open | unobserved; checkouts and checkout_customers paid | abandoned | open; usage succeeded | failed; disputes open | won | lost | closed | unreported; fraud_reports recorded | refunded | nothing_to_refund | disputed"},
	// Checkouts: from a checkout's creation to its payment, and who paid.
	{Name: "step", Description: "how far a checkout got as of the range end: created | opened (its payment form loaded) | submitted (its customer asked to pay) | paid", Values: checkoutSteps},
	{Name: "surface", Description: "where a checkout was paid: direct (the merchant's page, billing-ui or its own) | pay_url (the hosted payment page) | embedded (the payment page framed on the merchant's site)", Values: []string{"direct", "pay_url", "embedded"}},
	{Name: "origin", Description: "who started a checkout: customer (their own invoice) | merchant (an invoice the merchant created for them)", Values: []string{"customer", "merchant"}},
	{Name: "purchase_number", Description: "which paid purchase a checkout is for its customer: 1 (their first) | 2 | 3 | 4 | 5+", Values: []string{"1", "2", "3", "4", "5+"}},
	{Name: "country", Description: "the customer's ISO 3166-1 alpha-2 country: the billing address's, else the card's, else the IP's a Cloudflare proxy reported; empty when none. On cash, the country of the checkout that bought the subscription"},
	{Name: "country_source", Description: "which evidence gave country: billing_address | card | ip (empty when none)", Values: []string{"", "billing_address", "card", "ip"}},
	{Name: "language", Description: "the customer's preferred language as its ISO 639 subtag (en, pt), empty when none"},
	{Name: "attribution_source", Description: "where the merchant says the checkout came from (utm_source), empty when none"},
	{Name: "attribution_medium", Description: "the merchant's attribution medium (utm_medium), empty when none"},
	{Name: "attribution_campaign", Description: "the merchant's attribution campaign (utm_campaign), empty when none"},
	{Name: "attribution_referrer", Description: "the host of the referrer the merchant reported, empty when none"},
	{Name: "attribution_affiliate", Description: "the affiliate the merchant reported, empty when none"},
	{Name: "cash_kind", Description: "what moved the cash: payment | refund | chargeback | dispute_won (a won dispute's return) | fee (a processor fee the books read: Stripe's, on charges, refunds and disputes)", Values: []string{"payment", "refund", "chargeback", "dispute_won", "fee"}},
	{Name: "payment_kind", Description: "sale | refund | chargeback | dispute_won", Values: []string{"sale", "refund", "chargeback", "dispute_won"}},
	{Name: "charge", Description: "priced usage: charged (billed to the customer) | forgiven (failed usage the customer's grace absorbed)", Values: []string{"charged", "forgiven"}},
	{Name: "rate_card", Description: "metered event type (the usage's event_type; the key rate cards price)"},
	{Name: "card_brand", Description: "card brand on the payment (empty when not card-based)"},
	{Name: "token_type", Description: "credential form presented at charge time: network_token | pan_via_proxy (custodian-held FPAN via proxy) | psp_token (the PSP's own stored credential) | unknown (legacy/non-card); authorization_rate by token_type = the network-token uplift", Values: []string{"network_token", "pan_via_proxy", "psp_token", "unknown"}},
	{Name: "customer_type", Description: "who bought, when the checkout was created: new (a first purchase, never a subscriber) | returning (bought before, or subscribes now) | reactivated (subscribed before, to nothing now); on cash, the payment's own checkout's, empty for renewals", Values: []string{"", "new", "returning", "reactivated"}},
	{Name: "entitlement", Description: "entitlement key string (e.g. premium)"},
	{Name: "discount_code", Description: "discount code on the payment (empty = none)"},
	{Name: "limit", Description: "a declared usage limit's key (limit measures)"},
	{Name: "owner", Description: "who collects the subscription: engine (OpenRails) | nmi_schedule (NMI charges, OpenRails duns) | provider (Stripe Billing, CCBill) | none (no subscription)", Values: []string{"engine", "nmi_schedule", "provider", "none"}},
	{Name: "kind", Description: "what was charged; on attempts verify ($0 card verification) | initial | upgrade | rebill (a cycle's first try) | dunning_retry | customer_retry | collection (a usage invoice's); on cash, payments and disputes (the disputed charge) initial | renewal | unknown (imported or pre-instrumentation rows)"},
	{Name: "network", Description: "card network: visa | mastercard | amex | discover | jcb | diners | unionpay | other | unknown", Values: networkValues},
	{Name: "refund_reason", Description: "why a refund was made (empty on other rows): requested_by_customer | duplicate | fraudulent | fraud_warning (an issuer's fraud report) | dispute_prevention (an RDR resolution) | charged_after_cancel | other | unknown", Values: refundReasonValues},
	{Name: "dispute_kind", Description: "what a dispute case is: inquiry (nothing withdrawn) | chargeback | prevented (resolved before it was filed) | unknown", Values: []string{"inquiry", "chargeback", "prevented", "unknown"}},
	{Name: "dispute_reason", Description: "the reason family of a dispute's network code or provider reason", Values: disputeReasonValues},
	{Name: "card_entry", Description: "new (card entered in this checkout or card add) | saved", Values: []string{"new", "saved"}},
	{Name: "source", Description: "who sent the attempt: openrails | provider_schedule (the PSP's own schedule) | external", Values: []string{"openrails", "provider_schedule", "external"}},
	{Name: "observed_via", Description: "how OpenRails learned the answer: response | webhook | pull", Values: []string{"response", "webhook", "pull"}},
	{Name: "decline_cause", Description: "who or what refused it: customer | issuer (its discretion) | fraud (suspected) | merchant (or its gateway) | processing | unknown (empty on approvals)", Values: append([]string{""}, declineCauseValues()...)},
	{Name: "reason", Description: "decline reason from the one classifier (empty on approvals)", Values: append([]string{""}, declineReasonValues()...)},
	{Name: "response_code", Description: "the PSP's response code verbatim (group with limit for the top codes)"},
	{Name: "issuer_code", Description: "the issuer's raw answer (NMI processor_response_code); empty until enriched"},
	{Name: "avs_result", Description: "AVS result letter or check (empty when absent)"},
	{Name: "cvv_result", Description: "CVV result letter or check (empty when absent)"},
	{Name: "card_bin", Description: "card BIN (first 6-8 digits; empty until known): the issuing bank's range"},
	{Name: "advice_code", Description: "the PSP's advice on a refusal, verbatim (Stripe advice_code: do_not_try_again, confirm_card_data, try_again_later; empty otherwise)"},
	{Name: "network_advice_code", Description: "the card network's advice on a refusal, verbatim (Mastercard's Merchant Advice Code: 01 new card data, 02 try later, 03 do not try again, 21 payment canceled, 24-30 retry after; empty otherwise)"},
	{Name: "visa_category", Description: "Visa's category of a refused Visa card's issuer code: 1 never approve | 2 cannot approve now | 3 fix the data | 4 other (empty on approvals, without an issuer code or on another brand)", Values: []string{"", "1", "2", "3", "4"}},
	{Name: "network_transaction_id", Description: "whether a charge on a stored credential sent the network transaction id of its storing transaction: sent (Stripe links its own) | missing | none (no stored credential cited: a new card or the storing charge); on rebills the first attempt's, empty without one", Values: []string{"sent", "missing", "none"}},
	{Name: "first_outcome", Description: "a rebill cycle's first outcome: approved | declined | refused | error | missed | pending (nothing yet)", Values: []string{"approved", "declined", "refused", "error", "missed", "pending"}},
	{Name: "first_decline_cause", Description: "the decline cause of a cycle's failed first attempt (empty otherwise)", Values: append([]string{""}, declineCauseValues()...)},
	{Name: "first_failure_reason", Description: "the decline reason of a cycle's failed first attempt (empty otherwise)"},
	{Name: "miss_reason", Description: "why a cycle's rebill never happened (empty when it did)", Values: []string{"", "refused", "method_unusable", "not_attempted", "provider_skipped", "provider_stalled", "provider_reversed", "provider_unrecorded", "schedule_gone"}},
	{Name: "evidence", Description: "what a rebill cycle's outcome rests on: provider (the attempts a PSP answered) | host_reported (an attempt a host book reported, outcome and time only, that its provider's record has not confirmed: legacy records)", Values: []string{"provider", "host_reported"}},
	{Name: "recovered_by", Description: "what collected a cycle whose first outcome failed: dunning_retry | customer_retry | updated_card | late_provider_charge (empty otherwise)", Values: []string{"", "dunning_retry", "customer_retry", "updated_card", "late_provider_charge"}},
	{Name: "recovery_attempt", Description: "the attempt that collected a failed cycle, counting the first: 1 (a missed cycle's first attempt) | 2 | 3 | 4 | 5+ (empty otherwise)", Values: []string{"", "1", "2", "3", "4", "5+"}},
	{Name: "days_to_recover", Description: "whole days from a cycle's first failure to its collection (empty otherwise)"},
	// Findings: problems OpenRails found.
	{Name: "finding_type", Description: "finding type, e.g. life.provider_intent.stuck or pull.subscription.mismatch"},
	{Name: "finding_group", Description: "orphaned (payment without access) | freeloader (access without payment) | duplicate_coverage (the same coverage paid twice) | other", Values: []string{"orphaned", "freeloader", "duplicate_coverage", "other"}},
	{Name: "severity", Description: "finding severity", Values: []string{"critical", "high", "medium", "low"}},
	{Name: "finding_status", Description: "requires_review (needs a person; the console's bell counts these) | reconcile_required (OpenRails is repairing it)", Values: []string{"requires_review", "reconcile_required"}},
	{Name: "member_state", Description: "a member's one state at t, the first that holds: at_risk (dunning, delinquent, or a card expiring before the renewal) | leaving (a decided cancel) | unknown (a subscription its provider has not confirmed, or a first period that cannot be told) | new (a subscription's first period, first or returning) | stable (a later period) | no_subscription (grants, comps and one-off purchases)", Values: MemberStates},
	{Name: "risk_reason", Description: "why MRR is at risk: past_due | needs_payment_method | unverified (a read of its provider could not confirm it; awaiting the provider is no risk) | renewal_declined (the latest attempt a host reported at its current renewal was declined, nothing approving it since, until a provider read settles it: legacy records) | card_expiring (its card expires before the renewal; never before one its source only claims, an unverified provider-run subscription's) | delinquent (its customer, in its currency); card_expiring and delinquent are read now only; on at_risk_recovery_rate, the reason the case entered with", Values: riskReasonValues()},
}

// A payment settles its whole invoice, not each line independently. Attribute
// it to a price only when every line names the same price. Multi-price and
// non-catalog bills remain unassigned rather than multiplying payment money.
const paymentPriceJoin = `LEFT JOIN LATERAL (
  SELECT min(l.price_id::text)::uuid AS price_id
  FROM billing.invoice_lines l WHERE l.merchant_id=p.merchant_id AND l.invoice_id=p.invoice_id
  HAVING count(*) = count(l.price_id) AND count(DISTINCT l.price_id)=1
) paid_line ON true
LEFT JOIN billing.prices pr ON pr.merchant_id=p.merchant_id AND pr.id=paid_line.price_id`

var (
	attemptOutcomes = attemptOutcomeValues()
	usageOutcomes   = []string{"succeeded", "failed"}
	networkValues   = []string{"visa", "mastercard", "amex", "discover", "jcb", "diners", "unionpay", "other", "unknown"}
	// Sales and other reversals have no reason: "".
	refundReasonValues  = []string{"", "requested_by_customer", "duplicate", "fraudulent", "fraud_warning", "dispute_prevention", "charged_after_cancel", "other", "unknown"}
	disputeReasonValues = []string{"fraud", "unrecognized", "not_received", "canceled_recurring", "not_as_described", "credit_not_processed", "duplicate", "processing_error", "authorization", "other", "unknown"}
)

// A checkout's facts as dimensions of the invoice aliased o.
func checkoutFacts(o string) map[string]string {
	return map[string]string{
		"customer_type": `COALESCE(` + o + `.customer_type, '')`,
		"country":       `COALESCE(` + o + `.billing_country, ` + o + `.card_country, ` + o + `.ip_country, '')`,
		"country_source": `CASE WHEN ` + o + `.billing_country IS NOT NULL THEN 'billing_address' WHEN ` + o + `.card_country IS NOT NULL THEN 'card'
			WHEN ` + o + `.ip_country IS NOT NULL THEN 'ip' ELSE '' END`,
		"language":              `COALESCE(split_part(` + o + `.language, '-', 1), '')`,
		"attribution_source":    `COALESCE(` + o + `.attribution_source, '')`,
		"attribution_medium":    `COALESCE(` + o + `.attribution_medium, '')`,
		"attribution_campaign":  `COALESCE(` + o + `.attribution_campaign, '')`,
		"attribution_referrer":  `COALESCE(` + o + `.attribution_referrer, '')`,
		"attribution_affiliate": `COALESCE(` + o + `.attribution_affiliate, '')`,
	}
}

// checkoutOf is the checkout a payment's money is reported under: its own
// invoice when that is a checkout, else the checkout that bought the
// subscription its invoice bills.
const checkoutOf = `LEFT JOIN billing.invoices paid_invoice ON paid_invoice.merchant_id = p.merchant_id AND paid_invoice.id = p.invoice_id
LEFT JOIN billing.invoices co ON co.merchant_id = p.merchant_id
	AND co.id = COALESCE(paid_invoice.checkout_invoice_id, CASE WHEN paid_invoice.purchase_number IS NOT NULL THEN paid_invoice.id END)`

// checkoutPriceJoin attributes a checkout to a price when every line names
// the same one, as payments do.
const checkoutPriceJoin = `LEFT JOIN LATERAL (
  SELECT min(l.price_id::text)::uuid AS price_id
  FROM billing.invoice_lines l WHERE l.merchant_id=o.merchant_id AND l.invoice_id=o.id
  HAVING count(*) = count(l.price_id) AND count(DISTINCT l.price_id)=1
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
		WHEN COALESCE(o.canceled_at, o.expired_at, o.expires_at) <= @to THEN 'abandoned' ELSE 'open' END`
)

func checkoutJoins() map[string]string {
	return map[string]string{"product_id": checkoutPriceJoin, "price_id": checkoutPriceJoin}
}

// paymentJoins are the payments family's joins: the price a payment's invoice
// sold, and the checkout it is reported under.
func paymentJoins() map[string]string {
	out := map[string]string{"product_id": paymentPriceJoin, "price_id": paymentPriceJoin, "billing_cycle": paymentPriceJoin}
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
		"kind":          `COALESCE(p.attempt_kind, 'unknown')`,
		"discount_code": `COALESCE(p.discount_code, '')`,
		"cash_kind":     fmt.Sprintf(reversalKindOf, "payment"),
		"payment_kind":  fmt.Sprintf(reversalKindOf, "sale"),
		"network":       `billing.card_network(p.card_brand)`,
		"refund_reason": `COALESCE(p.refund_reason, '')`,
		// A renewal's payment bought nothing new: no customer type.
		"customer_type": `COALESCE(CASE WHEN co.id = paid_invoice.id THEN co.customer_type END, '')`,
	} {
		out[k] = v
	}
	return out
}

// riskProductJoins join an at-risk row's subscription for its product.
func riskProductJoins(alias string) map[string]string {
	join := `JOIN billing.subscription_mrr sm ON sm.merchant_id = ` + alias + `.merchant_id AND sm.subscription_id = ` + alias + `.subscription_id`
	return map[string]string{"product_id": join, "product_group": join}
}

// families declares each family's SQL skeleton inputs.
var families = map[Family]familySpec{
	// At-risk MRR's moves: each risk episode's MRR as it entered, less it as it
	// left. Without risk_reason, each case's episodes of reason any, so a
	// subscription counts once; by it, each status reason's (compileRiskMoves).
	FamRiskMoves: {
		Kind: "risk_moves",
		From: `(SELECT e.merchant_id, e.subscription_id, e.currency, e.reason, e.entered_at AS at, e.mrr_at_entry AS amount FROM billing.mrr_risk_episodes e
		UNION ALL
		SELECT e.merchant_id, e.subscription_id, e.currency, e.reason, e.left_at, -e.mrr_at_entry FROM billing.mrr_risk_episodes e WHERE e.left_at IS NOT NULL) x`,
		TimeExpr: `x.at`,
		AsOf:     true,
		DimJoins: riskProductJoins("x"),
		DimExprs: map[string]string{"currency": `x.currency`, "risk_reason": `x.reason`, "product_id": `'prod_' || sm.product_id::text`, "product_group": productGroupKey("sm")},
	},
	// MRR at t is the movements dated before it: a scheduled movement (a
	// cancellation at period end) counts once its date passes. By product it
	// is the lines; without a currency, customers count once. Each churn_type
	// sees every subscriber, so a rate by it divides by all.
	FamMRR: {
		Kind:     "mrr",
		From:     `billing.mrr_movements m`,
		DimExprs: map[string]string{"currency": `m.currency`, "churn_type": `ct.churn_type`, "product_id": `'prod_' || l.product_id::text`, "psp": `'psp_' || s.psp_id::text`},
	},
	FamMRRFlows: {
		Kind:     "flow",
		From:     `billing.mrr_movements m`,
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
		From:     `billing.mrr_movements m`,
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
	// Customers' first upgrades (compileFirstUpgrade).
	FamFirstUpgrade: {
		Kind:     "first_upgrade",
		DimExprs: map[string]string{"product_id": `pk.product`, "product_group": `pk.product`},
	},
	// Each window is the three months ending at a bucket's end, labelled by
	// the bucket.
	FamMRRTrailing: {
		Kind:     "trailing",
		From:     `billing.mrr_movements m`,
		DimExprs: map[string]string{"currency": `s.currency`, "product_id": `s.product`, "product_group": `s.product`},
	},
	FamScheduled: {
		Kind:      "scheduled",
		From:      `billing.mrr_movements m`,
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
	// The live subscriptions whose renewal is undated, counted at the
	// query's instant when it falls in the range.
	FamUndated: {
		Kind:      "flow",
		From:      `billing.subscriptions s JOIN billing.subscription_mrr sm ON sm.merchant_id = s.merchant_id AND sm.subscription_id = s.id`,
		TimeExpr:  `@as_of`,
		BaseWhere: `s.deleted_at IS NULL AND sm.mrr > 0 AND (sm.ends_at IS NULL OR sm.ends_at > @as_of) AND ` + renewalUndated,
		DimExprs: map[string]string{
			"currency":      `sm.currency`,
			"rail":          `s.rail`,
			"psp":           `'psp_' || s.psp_id::text`,
			"product_id":    `'prod_' || sm.product_id::text`,
			"product_group": productGroupKey("sm"),
		},
	},
	FamCohort: {
		Kind:     "cohort",
		From:     `billing.mrr_movements m`,
		DimExprs: map[string]string{"currency": `m.currency`},
	},
	// A cancel decision is a subscription's move into canceled, dated by its
	// writer's clock or its source (an undated one is in no range); a resume
	// reverses it.
	FamCancellations: {
		Kind: "flow",
		From: `billing.subscription_cancellations sc
		JOIN billing.subscriptions s ON s.merchant_id = sc.merchant_id AND s.id = sc.subscription_id`,
		TimeExpr: `sc.decided_at`,
		DimJoins: map[string]string{
			"currency": `LEFT JOIN billing.prices pr ON pr.merchant_id = s.merchant_id AND pr.id = s.price_id`,
			"price_id": `LEFT JOIN billing.prices pr ON pr.merchant_id = s.merchant_id AND pr.id = s.price_id`,
		},
		DimExprs: map[string]string{
			"currency":    `COALESCE(pr.currency, '')`,
			"rail":        `s.rail`,
			"psp":         `COALESCE('psp_' || s.psp_id::text, '')`,
			"product_id":  `'prod_' || s.product_id::text`,
			"price_id":    `COALESCE(pr.public_id, '')`,
			"cancel_type": `COALESCE(sc.cancel_type, 'unknown')`,
			"reversed":    `CASE WHEN sc.reversed_at IS NULL THEN 'false' ELSE 'true' END`,
		},
	},
	// At-risk MRR at a past t is its episodes open at t (reason any counts a
	// subscription once); at t from the as-of instant on, state says
	// (billing.mrr_risk_now), card_expiring and delinquent included.
	FamRisk: {
		Kind: "risk",
		From: `billing.mrr_risk_episodes e`,
		DimExprs: map[string]string{
			"currency":    `x.currency`,
			"risk_reason": `x.reason`,
		},
	},
	FamRiskFlows: {
		Kind:      "flow",
		From:      `billing.mrr_risk_cases c`,
		TimeExpr:  `c.closed_at`,
		BaseWhere: `c.outcome IN ('recovered', 'churned')`,
		DimJoins:  riskProductJoins("c"),
		DimExprs: map[string]string{
			"currency":      `c.currency`,
			"risk_reason":   `c.entry_reason`,
			"product_id":    `'prod_' || sm.product_id::text`,
			"product_group": productGroupKey("sm"),
		},
		AsOf: true,
	},
	FamCheckouts: {
		Kind:     "flow",
		From:     `billing.invoices o`,
		TimeExpr: `o.created_at`,
		// Checkouts from their instrumentation, with something to pay.
		BaseWhere: `o.purchase_number IS NOT NULL AND o.total > 0`,
		DimJoins:  checkoutJoins(),
		DimExprs:  checkoutDimExprs(map[string]string{"step": checkoutStep, "outcome": checkoutOutcome}),
		DimValues: map[string][]string{"outcome": {"paid", "abandoned", "open"}},
	},
	FamSales: {
		Kind:      "flow",
		From:      `billing.invoices o`,
		TimeExpr:  `o.completed_at`,
		BaseWhere: `o.purchase_number IS NOT NULL AND o.status = 'complete'`,
		DimJoins:  checkoutJoins(),
		DimExprs:  checkoutDimExprs(nil),
	},
	FamPayments: {
		Kind:      "flow",
		From:      paymentsFrom,
		TimeExpr:  `p.purchased_at`,
		DimJoins:  paymentJoins(),
		DimExprs:  paymentDimExprs(),
		DimValues: map[string][]string{"kind": {"initial", "renewal", "unknown"}, "account": paymentAccounts},
	},
	FamDisputes: {
		Kind:     "flow",
		From:     `billing.disputes d`,
		TimeExpr: `COALESCE(d.chargeback_at, d.disputed_at)`,
		DimJoins: map[string]string{
			"kind": `LEFT JOIN billing.payments dp ON dp.merchant_id = d.merchant_id AND dp.id = d.payment_id`,
		},
		DimExprs: map[string]string{
			"currency":       `COALESCE(d.currency, '')`,
			"rail":           `d.rail`,
			"psp":            `'psp_' || d.psp_id::text`,
			"network":        `d.network`,
			"kind":           `COALESCE(dp.attempt_kind, 'unknown')`,
			"dispute_kind":   `d.kind`,
			"dispute_reason": `d.reason`,
			"outcome":        `d.status`,
		},
		DimValues: map[string][]string{"kind": {"initial", "renewal", "unknown"}, "outcome": {"open", "won", "lost", "closed", "unreported"}},
	},
	// Imported sales whose source recorded no amount, still without one.
	FamUnpriced: {
		Kind:      "flow",
		From:      `billing.unpriced_purchases up`,
		TimeExpr:  `up.paid_at`,
		BaseWhere: `up.payment_id IS NULL`,
		DimExprs: map[string]string{
			"currency": `up.currency`,
			"rail":     `up.rail`,
			"psp":      `'psp_' || up.psp_id::text`,
		},
	},
	FamFraudReports: {
		Kind:     "flow",
		From:     `billing.fraud_reports fr`,
		TimeExpr: `fr.reported_at`,
		DimExprs: map[string]string{
			"currency": `fr.currency`,
			"rail":     `fr.rail`,
			"psp":      `'psp_' || fr.psp_id::text`,
			"network":  `fr.network`,
			"outcome":  `fr.action`,
		},
		DimValues: map[string][]string{"outcome": {"pending", "recorded", "refunded", "nothing_to_refund", "disputed"}},
	},
	// What the monitoring programs divide, per card PSP, network and day.
	FamNetwork: {
		Kind:     "flow",
		From:     `billing.network_activity_daily na`,
		TimeExpr: `na.day_at`,
		Calendar: true,
		DimExprs: map[string]string{
			"rail": `na.rail`,
			"psp":  `'psp_' || na.psp_id::text`,
		},
	},
	// The month before's, for a ratio over the previous month's sales.
	FamNetworkPrior: {
		Kind:     "flow",
		From:     `billing.network_activity_daily nap`,
		TimeExpr: `(((nap.day_at AT TIME ZONE 'UTC') + interval '1 month') AT TIME ZONE 'UTC')`,
		Calendar: true,
		DimExprs: map[string]string{
			"rail": `nap.rail`,
			"psp":  `'psp_' || nap.psp_id::text`,
		},
	},
	FamGrants: {
		Kind:     "flow",
		From:     `billing.credit_grants g`,
		TimeExpr: `g.created_at`,
		DimExprs: map[string]string{
			"currency":   `g.unit`,
			"product_id": `COALESCE('prod_' || g.product_id::text, '')`,
			"customer":   `g.customer_id::text`,
		},
		BaseWhere: `g.funding_source IN ('purchase', 'recurring')`,
	},
	// Usage is the event store's history at intake's prices (usage.go), or
	// by invoker its raw events: each row once for what it charged and once
	// for what grace forgave, so charge splits one total. The expressions
	// name its columns.
	FamUsage: {
		Kind: "store",
		DimExprs: map[string]string{
			"currency":  `currency`,
			"customer":  `customer_id`,
			"invoker":   `invoker`,
			"outcome":   `outcome`,
			"rate_card": `event_type`,
		},
		DimValues: map[string][]string{"outcome": usageOutcomes},
	},
	FamUsageCharged: {
		Kind: "store",
		DimExprs: map[string]string{
			"currency":  `currency`,
			"customer":  `customer_id`,
			"invoker":   `invoker`,
			"outcome":   `outcome`,
			"rate_card": `event_type`,
			"charge":    `charge`,
		},
		DimValues: map[string][]string{"outcome": usageOutcomes},
	},
	FamLimitsReached: {
		Kind:     "flow",
		From:     `billing.limit_windows lw`,
		TimeExpr: `lw.reached_at`,
		DimExprs: map[string]string{
			"limit":    `lw.limit_key`,
			"customer": `lw.customer_id::text`,
		},
		// Spend windows are policy, not declared limits.
		BaseWhere: `lw.reached_at IS NOT NULL AND lw.limit_key NOT LIKE 'spend:%'`,
	},
	FamSubsSnapshot: {
		Kind: "snapshot",
		From: `billing.subscriptions s LEFT JOIN billing.prices pr ON pr.merchant_id = s.merchant_id AND pr.id = s.price_id`,
		// Interval predicate: sub existed at t.
		// Known to exist from its start or first evidence, until its end or,
		// undated, its last evidence.
		BaseWhere: `COALESCE(s.started_at, s.first_seen_at) <= edge.bucket AND (COALESCE(s.ended_at, s.last_seen_at) IS NULL OR COALESCE(s.ended_at, s.last_seen_at) > edge.bucket)`,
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
	FamEntitlSnapshot: {
		Kind: "snapshot",
		From: `billing.product_access e
		JOIN billing.product_entitlements pe ON pe.merchant_id = e.merchant_id AND pe.product_id = e.product_id`,
		BaseWhere: `e.starts_at <= edge.bucket AND (e.ends_at IS NULL OR e.ends_at > edge.bucket)
		  AND (e.revoked_at IS NULL OR e.revoked_at > edge.bucket) AND e.deleted_at IS NULL
		  AND pe.added_at <= edge.bucket AND (pe.removed_at IS NULL OR pe.removed_at > edge.bucket)`,
		DimExprs: map[string]string{
			"entitlement": `pe.entitlement`,
			"product_id":  `'prod_' || e.product_id::text`,
		},
	},
	// Revenue at the general ledger's income-statement accounts, signed as
	// their balances sit: revenue adds, contra revenue and bad debt subtract.
	FamRevenue: {
		Kind:      "flow",
		From:      `billing.ledger_daily ld`,
		TimeExpr:  `ld.bucket_at`,
		BaseWhere: `ld.book = 'general' AND ld.account_type IN (` + quoted(incomeAccounts) + `)`,
		DimExprs: map[string]string{
			"currency":      `ld.currency`,
			"account":       `ld.account_type`,
			"transfer_type": `ld.transfer_type`,
			"product_id":    `COALESCE('prod_' || ld.product_id::text, '')`,
		},
		DimValues: map[string][]string{"account": incomeAccounts},
	},
	// A credit lot's price deferred as its payment applied it (or as an
	// import declared it paid).
	FamCreditsSold: {
		Kind:      "flow",
		From:      `billing.ledger_daily ld`,
		TimeExpr:  `ld.bucket_at`,
		BaseWhere: `ld.book = 'general' AND ld.account_type = 'deferred_revenue_credit' AND ld.transfer_type IN ('cash_applied', 'opening_balance')`,
		DimExprs: map[string]string{
			"currency":   `ld.currency`,
			"product_id": `COALESCE('prod_' || ld.product_id::text, '')`,
		},
	},
	// The waterfall: what the live schedules will recognise (runRunoff).
	FamRunoff: {
		Kind:      "runoff",
		DimValues: map[string][]string{"account": {"subscription_revenue", "one_time_revenue"}},
	},
	// x is ledger_type_totals or ledger_daily (compileLedgerBalance).
	FamBalances: {
		Kind:      "ledger_balance",
		DimExprs:  map[string]string{"currency": `x.currency`, "account": `x.account_type`},
		DimValues: map[string][]string{"account": balanceAccounts},
	},
	FamDepletion: {
		Kind: "depletion",
	},
	FamWebhookHealth: {
		Kind: "snapshot",
		From: `billing.webhook_health wh
		LEFT JOIN billing.psps whp ON whp.merchant_id = wh.merchant_id AND whp.id = wh.psp_id
		LEFT JOIN billing.custodians whc ON whc.merchant_id = wh.merchant_id AND whc.id = wh.custodian_id`,
		DimExprs: map[string]string{
			"rail": `COALESCE(whp.rail, whc.kind)`,
			"psp":  `COALESCE('psp_' || wh.psp_id::text, '')`,
		},
	},
	FamWebhookDaily: {
		Kind: "flow",
		From: `billing.webhook_health_daily whd
		LEFT JOIN billing.psps whp ON whp.merchant_id = whd.merchant_id AND whp.id = whd.psp_id
		LEFT JOIN billing.custodians whc ON whc.merchant_id = whd.merchant_id AND whc.id = whd.custodian_id`,
		TimeExpr: `whd.day_at`,
		Calendar: true,
		DimExprs: map[string]string{
			"rail": `COALESCE(whp.rail, whc.kind)`,
			"psp":  `COALESCE('psp_' || whd.psp_id::text, '')`,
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
			"avs_result":             `COALESCE(a.avs_result, '')`,
			"cvv_result":             `COALESCE(a.cvv_result, '')`,
			"card_brand":             `COALESCE(a.card_brand, '')`,
			"card_bin":               `COALESCE(a.card_bin, '')`,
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
	FamPurchases: {
		Kind:     "flow",
		From:     purchasesFrom,
		TimeExpr: `ck.started_at`,
		DimExprs: map[string]string{
			"currency":   `ck.currency`,
			"rail":       `ck.rail`,
			"psp":        `COALESCE('psp_' || ck.psp_id::text, '')`,
			"owner":      `ck.owner`,
			"card_entry": `CASE WHEN ck.new_card THEN 'new' ELSE 'saved' END`,
			"outcome":    purchaseOutcome,
		},
		DimValues: map[string][]string{"outcome": {"approved", "recovered", "failed", "open"}},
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
		DimExprs:  map[string]string{"checkout_outcome": `x.outcome`, "product_id": `x.product`, "product_group": `x.product`},
		DimValues: map[string][]string{"checkout_outcome": checkoutOutcomes},
	},
	FamCardTesting: {
		Kind:     "card_testing",
		TimeExpr: `x.at`,
	},
	FamRebillCycles: {
		Kind:     "flow",
		From:     rebillCyclesFrom,
		TimeExpr: `cy.due_at`,
		DimExprs: map[string]string{
			"currency":               `cy.currency`,
			"rail":                   `cy.rail`,
			"psp":                    `COALESCE('psp_' || cy.psp_id::text, '')`,
			"owner":                  `cy.owner`,
			"evidence":               `CASE WHEN cy.reported THEN 'host_reported' ELSE 'provider' END`,
			"outcome":                rebillOutcome,
			"first_outcome":          `cy.first_outcome`,
			"first_decline_cause":    `COALESCE(cy.first_cause, '')`,
			"card_brand":             `COALESCE(cy.first_card_brand, '')`,
			"card_bin":               `COALESCE(cy.first_card_bin, '')`,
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
		},
		DimValues: map[string][]string{"outcome": {"approved", "recovered", "lost", "open", "unobserved"}, "network_transaction_id": {"", "sent", "missing", "none"}},
	},
	FamFindings: {
		Kind: "snapshot",
		From: `billing.reconciliation_findings f`,
		// Open at t: seen by t and unresolved then. A finding that reopened
		// counts from its first sighting.
		BaseWhere: `f.created_at <= edge.bucket AND ((f.resolved_at IS NULL AND f.status IN ('requires_review','reconcile_required')) OR f.resolved_at > edge.bucket)`,
		DimExprs: map[string]string{
			"finding_type":   `f.finding_type`,
			"finding_group":  findingGroup,
			"severity":       `f.severity`,
			"finding_status": `CASE WHEN f.status IN ('reconcile_required','auto_fixed') THEN 'reconcile_required' ELSE 'requires_review' END`,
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

// rebillCycles are the recorded cycles and the engine renewals missed as of
// @to (a cycle row exists only once attempted).
var rebillCycles = fmt.Sprintf(`(SELECT c.merchant_id, c.id, c.subscription_id, c.psp_id, c.rail, c.owner, c.due_at, c.currency, c.missed_at, c.miss_reason
		FROM billing.rebill_cycles c
	UNION ALL
	SELECT s.merchant_id, md5('renewal:' || s.id::text || ':' || extract(epoch FROM s.current_period_ends_at)::text)::uuid, s.id, s.psp_id, s.rail,
		'engine'::text, s.current_period_ends_at, pr.currency, s.current_period_ends_at + %[1]s,
		CASE WHEN s.status = 'awaiting_method' THEN 'method_unusable'
			WHEN EXISTS (SELECT 1 FROM billing.reconciliation_findings f
				WHERE f.merchant_id = s.merchant_id AND f.finding_type = 'life.due_pass.refused' AND f.subject_key = s.id::text
				AND f.status IN ('reconcile_required', 'requires_review')) THEN 'refused'
			ELSE 'not_attempted' END::text
		FROM billing.subscriptions s
		JOIN billing.prices pr ON pr.merchant_id = s.merchant_id AND pr.id = s.price_id
		WHERE s.collection_policy = 'engine' AND s.status IN ('active', 'awaiting_method') AND s.deleted_at IS NULL
		AND s.current_period_ends_at + %[1]s <= @to
		AND NOT EXISTS (SELECT 1 FROM billing.rebill_cycles c
			WHERE c.merchant_id = s.merchant_id AND c.subscription_id = s.id AND c.due_at = s.current_period_ends_at)
		AND NOT EXISTS (SELECT 1 FROM billing.provider_intents i
			WHERE i.merchant_id = s.merchant_id AND i.subscription_id = s.id
			AND i.intent_type IN ('subscription_collection', 'solana_pull')
			AND i.status IN ('pending', 'in_flight', 'unknown_needs_verify', 'failed_retryable')))`,
	fmt.Sprintf("CASE WHEN s.rail = 'solana' THEN interval '%d seconds' ELSE interval '%d seconds' END",
		int(SolanaRenewalDeadline.Seconds()), int(EngineRenewalDeadline.Seconds())))

// Each rebill cycle with its first attempt, the attempt that collected it and
// when it closes: collected, the subscription canceled, or 15 days past due
// (the dunning window is at most 14). A cycle is observed once an attempt or
// a miss is recorded for it; an engine renewal always is (its miss is
// OpenRails' own). ListRenewals derives the same facts. A cycle due after its
// stale PSP's known-through is left out: nobody could see it.
var rebillCyclesFrom = `(SELECT c.merchant_id, c.id, c.psp_id, c.rail, c.owner, c.due_at, c.currency, c.missed_at, c.miss_reason,
		f.outcome AS first_attempt_outcome, f.decline_cause AS first_cause, f.reason AS first_reason, f.attempted_at AS first_at,
		f.card_brand AS first_card_brand, f.card_bin AS first_card_bin, f.token_type AS first_token_type, f.transaction_link AS first_transaction_link,
		w.attempted_at AS won_at, w.ordinal AS won_ordinal,
		EXISTS (SELECT 1 FROM billing.reported_attempts r WHERE r.merchant_id = c.merchant_id AND r.cycle_id = c.id) AS reported,
		(c.missed_at IS NOT NULL OR COALESCE(f.outcome <> 'approved', false)) AS first_failed,
		(c.owner = 'engine' OR c.missed_at IS NOT NULL OR f.outcome IS NOT NULL) AS observed,
		CASE WHEN c.missed_at IS NOT NULL THEN 'missed'
			WHEN f.outcome IS NULL THEN 'pending'
			ELSE f.outcome END AS first_outcome,
		LEAST(w.attempted_at, CASE WHEN s.canceled_at IS NOT NULL THEN GREATEST(s.canceled_at, c.due_at) END, c.due_at + interval '15 days') AS closed_at,
		CASE WHEN w.id IS NULL OR NOT (c.missed_at IS NOT NULL OR COALESCE(f.outcome <> 'approved', false)) THEN ''
			WHEN w.source = 'provider_schedule' THEN 'late_provider_charge'
			WHEN EXISTS (SELECT 1 FROM billing.payment_method_versions u
				WHERE u.merchant_id = c.merchant_id AND u.payment_method_id = w.payment_method_id
				AND u.kind IN ('updated', 'brand_changed')
				AND u.effective_at >= COALESCE(c.missed_at, f.attempted_at) AND u.effective_at <= w.attempted_at) THEN 'updated_card'
			WHEN w.kind = 'customer_retry' THEN 'customer_retry'
			ELSE 'dunning_retry' END AS recovered_by,
		s.product_id
	FROM ` + rebillCycles + ` c
	LEFT JOIN LATERAL (SELECT a.outcome, a.decline_cause, a.reason, a.attempted_at, a.card_brand, a.card_bin, a.token_type,
			` + networkTransactionID("a") + ` AS transaction_link FROM ` + cycleAttempts + ` a
		WHERE a.merchant_id = c.merchant_id AND a.cycle_id = c.id ORDER BY a.attempted_at, a.id LIMIT 1) f ON true
	LEFT JOIN LATERAL (SELECT a.id, a.kind, a.source, a.attempted_at, a.payment_method_id,
			(SELECT count(*) FROM ` + cycleAttempts + ` b
				WHERE b.merchant_id = c.merchant_id AND b.cycle_id = c.id AND (b.attempted_at, b.id) <= (a.attempted_at, a.id)) AS ordinal
		FROM ` + cycleAttempts + ` a
		WHERE a.merchant_id = c.merchant_id AND a.cycle_id = c.id AND a.outcome = 'approved'
		ORDER BY a.attempted_at, a.id LIMIT 1) w ON true
	LEFT JOIN billing.subscriptions s ON s.merchant_id = c.merchant_id AND s.id = c.subscription_id AND s.deleted_at IS NULL
	WHERE NOT ` + pastKnownThrough("c.merchant_id", "c.psp_id", "c.due_at") + `) cy`

// cycleAttempts are each cycle's attempts: those a PSP answered, and those a
// host reported (outcome and time only) that no provider record replaced.
const cycleAttempts = `(SELECT a.merchant_id, a.cycle_id, a.id, a.outcome, a.decline_cause, a.reason, a.attempted_at, a.card_brand, a.card_bin,
		a.token_type, a.kind, a.source, a.payment_method_id, a.mandate_id, a.sent_initial_transaction_id, a.rail
	FROM billing.payment_attempts a WHERE a.cycle_id IS NOT NULL
	UNION ALL
	SELECT r.merchant_id, r.cycle_id, r.id, r.outcome, CASE WHEN r.outcome = 'declined' THEN 'unknown' END, NULL::text, r.reported_at, NULL::text, NULL::text,
		NULL::text, 'rebill'::text, 'external'::text, NULL::uuid, NULL::uuid, NULL::text, r.rail
	FROM billing.reported_attempts r)`

// rebillOutcome is a cycle as of the range end: approved when its first try
// collected it, recovered when a later one did, unobserved when its provider
// collects it and nothing records how it ended, lost when it closed
// uncollected, open otherwise.
const rebillOutcome = `CASE WHEN cy.won_at <= @to AND NOT cy.first_failed THEN 'approved'
	WHEN cy.won_at <= @to THEN 'recovered'
	WHEN NOT cy.observed THEN 'unobserved'
	WHEN cy.closed_at <= @to THEN 'lost'
	ELSE 'open' END`

// A purchase is one buyer's attempts on one target (purchase_id). It is
// approved when its target is: a verification for a card save, an initial or
// upgrade charge for a purchase.
const purchasesFrom = `(SELECT a.merchant_id, a.purchase_id,
		MIN(a.attempted_at) AS started_at, MAX(a.attempted_at) AS last_at, COUNT(*) AS attempts,
		bool_or(a.outcome = 'approved' AND CASE WHEN a.purchase_target = 'card_save' THEN a.kind = 'verify' ELSE a.kind IN ('initial', 'upgrade') END) AS approved,
		bool_or(a.outcome <> 'approved') AS had_failure,
		bool_or(a.card_entry = 'new') AS new_card,
		(array_agg(a.rail ORDER BY a.attempted_at, a.id))[1] AS rail,
		(array_agg(a.psp_id ORDER BY a.attempted_at, a.id))[1] AS psp_id,
		(array_agg(a.owner ORDER BY a.attempted_at, a.id))[1] AS owner,
		COALESCE((array_agg(a.currency ORDER BY a.attempted_at, a.id) FILTER (WHERE a.currency IS NOT NULL))[1], '') AS currency
	FROM billing.payment_attempts a
	WHERE a.purchase_id IS NOT NULL
	GROUP BY a.merchant_id, a.purchase_id) ck`

// purchaseOutcome: approved at the first try, recovered after a failure,
// failed when quiet for an hour before the range end without an approval,
// open otherwise.
const purchaseOutcome = `CASE WHEN ck.approved AND NOT ck.had_failure THEN 'approved'
	WHEN ck.approved THEN 'recovered'
	WHEN ck.last_at < @to - interval '1 hour' THEN 'failed'
	ELSE 'open' END`

// findingGroup sorts open findings into what they mean for the merchant.
var findingGroup = `CASE WHEN f.finding_type IN (` + quoted(reconcile.OrphanedFindingTypes) + `) THEN 'orphaned'
	WHEN f.finding_type IN (` + quoted(reconcile.FreeloaderFindingTypes) + `) THEN 'freeloader'
	WHEN f.finding_type IN (` + quoted(reconcile.DuplicateCoverageFindingTypes) + `) THEN 'duplicate_coverage'
	ELSE 'other' END`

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
	attemptDims  = []string{"currency", "rail", "psp", "owner", "kind", "card_entry", "source", "observed_via", "decline_cause", "reason", "response_code", "issuer_code", "avs_result", "cvv_result", "card_brand", "card_bin", "token_type", "advice_code", "network_advice_code", "visa_category", "network_transaction_id"}
	purchaseDims = []string{"currency", "rail", "psp", "owner", "card_entry"}
	cycleDims    = []string{"currency", "rail", "psp", "owner", "evidence", "first_outcome", "first_decline_cause", "first_failure_reason", "miss_reason", "recovered_by", "recovery_attempt", "days_to_recover", "card_brand", "card_bin", "token_type", "network_transaction_id", "product_id", "product_group"}
	cashDims     = append([]string{"currency", "rail", "psp", "account", "product_id", "price_id", "billing_cycle", "card_brand", "network", "kind", "discount_code"}, checkoutFactDims...)
	disputeDims  = []string{"currency", "rail", "psp", "network", "kind", "dispute_kind", "dispute_reason", "outcome"}
	networkDims  = []string{"rail", "psp"}
	// A checkout's facts, on checkouts, sales and the cash they brought.
	checkoutFactDims = []string{"customer_type", "country", "country_source", "language", "attribution_source", "attribution_medium", "attribution_campaign", "attribution_referrer", "attribution_affiliate"}
	checkoutDims     = append([]string{"currency", "origin", "surface", "purchase_number", "product_id", "price_id"}, checkoutFactDims...)
	usageDims        = []string{"currency", "customer", "invoker", "outcome", "rate_card"}
	creditDims       = []string{"currency", "product_id", "customer"}
	booksDims        = []string{"currency", "product_id"}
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
const verificationPressure = `s.status = 'unverified' AND s.deleted_at IS NULL AND s.current_period_ends_at < edge.bucket`

// trailingBase is a window's opening base: the customers with MRR at its
// start less those a correction took out in it.
const trailingBase = `(s.subs + COALESCE(SUM(ev.logo_delta) FILTER (WHERE ev.kind = 'correction'), 0))::bigint`

// decidedBefore is a trailing window's churn whose cancel was decided before
// the window began: it was scheduled then, so a forecast made then took its
// renewal off as scheduled.
const decidedBefore = `COALESCE(ev.decided_at < w.starts_at, false)`

// renewalsFrom is each renewal still ahead of a live subscription: at its
// period's end and every cycle after it until the range's end (@to), its
// price's cycle as billing.price_mrr reads it, d.k counting them from 0,
// each with the scheduled change in force at it.
const renewalsFrom = `billing.subscriptions s
		JOIN billing.subscription_mrr sm ON sm.merchant_id = s.merchant_id AND sm.subscription_id = s.id
		JOIN billing.prices pr ON pr.merchant_id = s.merchant_id AND pr.id = s.price_id
		CROSS JOIN LATERAL (
			SELECT COALESCE(NULLIF(mo.n, 0), CASE ho.n WHEN 720 THEN 1 WHEN 2160 THEN 3 WHEN 4320 THEN 6 WHEN 8760 THEN 12 END) AS months, ho.n AS hours
			FROM (SELECT CASE WHEN pr.provider_snapshot ? 'provider_billing_interval_months'
			        THEN substring(pr.provider_snapshot->>'provider_billing_interval_months' FROM '^[0-9]{1,4}$')::integer
			        ELSE pr.billing_interval_months END AS n) mo,
			     (SELECT CASE WHEN pr.provider_snapshot ? 'provider_billing_interval_hours'
			        THEN substring(pr.provider_snapshot->>'provider_billing_interval_hours' FROM '^[0-9]{1,9}$')::integer
			        ELSE pr.billing_interval_hours END AS n) ho) cy
		CROSS JOIN LATERAL generate_series(0, CASE
			WHEN cy.months > 0 THEN floor(EXTRACT(EPOCH FROM @to - s.current_period_ends_at) / (cy.months * 2419200))::integer
			WHEN cy.hours > 0 THEN floor(EXTRACT(EPOCH FROM @to - s.current_period_ends_at) / (cy.hours * 3600))::integer
			ELSE 0 END) AS g(k)
		CROSS JOIN LATERAL (SELECT g.k, s.current_period_ends_at + CASE WHEN cy.months > 0 THEN make_interval(months => cy.months * g.k)
			ELSE make_interval(hours => COALESCE(cy.hours, 0) * g.k) END AS due_at) d
		LEFT JOIN billing.scheduled_changes sc ON sc.merchant_id = s.merchant_id AND sc.subscription_id = s.id
			AND sc.status = 'scheduled' AND sc.effective_at <= d.due_at
		LEFT JOIN billing.prices np ON np.merchant_id = sc.merchant_id AND np.id = sc.price_id`

// monthSeconds is a month's seconds, 30.4375 days: a forecast's month.
const monthSeconds = "2629800.0"

// renewalUndated is a live subscription whose next renewal no one has
// dated: one its provider runs that it has not confirmed (unverified: its
// period end is a source's claim, past or far off), or one with no period
// end. A provider's schedule dates it once read.
const renewalUndated = `(s.current_period_ends_at IS NULL OR (s.collection_policy IN ('nmi_schedule', 'provider') AND s.status = 'unverified'))`

// renewalsWhere admits a subscription adding MRR whose dated period ends
// after the query's instant and whose MRR has not ended by it.
const renewalsWhere = `s.deleted_at IS NULL AND sm.mrr > 0 AND s.current_period_ends_at > @as_of AND (sm.ends_at IS NULL OR sm.ends_at > @as_of)
		AND NOT ` + renewalUndated

// renewalNet is what a renewal will charge as scheduled: none at or after a
// scheduled end, a scheduled change's price and seats where it applies.
const renewalNet = `CASE WHEN sm.ends_at IS NOT NULL AND d.due_at >= sm.ends_at THEN 0
		ELSE COALESCE(np.amount, pr.amount) * greatest(COALESCE(sc.quantity, s.quantity), 1) END`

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
		Description: "cash income: money received less money returned and processor fees, signed by cash_kind: payment and dispute_won add, refund, chargeback and fee subtract; the total is net cash. The cash basis of revenue (recognized_revenue is the accrual basis), by account as the payment's bill funds it",
		Formula:     "SUM(signed amount) over settled payments, their reversals and the processor fees the books read",
		Agg:         sum(`p.amount`, `(`+settledRow+`) OR p.fee`),
		Dims:        with(cashDims, "cash_kind", "refund_reason")},
	{Name: "payments", Class: ClassAdditive, Family: FamPayments, Unit: "count", Direction: Neutral,
		Description: "settled payments and reversals, by payment_kind: sale, refund, chargeback, dispute_won",
		Formula:     "COUNT(settled payments and reversals)",
		Agg:         count(settledRow),
		Dims:        with(cashDims, "token_type", "payment_kind", "refund_reason")},
	{Name: "refund_rate", Class: ClassRatio, Unit: "ratio", Direction: DownIsGood,
		Num: "payments", NumSlice: Slice{"payment_kind": {"refund"}}, Den: "payments", DenSlice: Slice{"payment_kind": {"sale"}},
		Description: "refunds / settled sales, by count, in the same bucket",
		Formula:     "payments(refund) / payments(sale)",
		Dims:        reversalRateDims},
	{Name: "chargeback_rate", Class: ClassRatio, Unit: "ratio", Direction: DownIsGood,
		Num: "payments", NumSlice: Slice{"payment_kind": {"chargeback"}}, Den: "payments", DenSlice: Slice{"payment_kind": {"sale"}},
		Description: "chargebacks / settled sales, by count, in the same bucket; group by psp and network for each PSP's on each network. The networks' programs divide otherwise: vamp_ratio and ecm_ratio",
		Formula:     "payments(chargeback) / payments(sale)",
		Dims:        reversalRateDims},
	// --- checkouts: from opening a checkout to paying it, and who buys --------------
	{Name: "checkouts", Class: ClassAdditive, Family: FamCheckouts, Unit: "count", Direction: Neutral,
		Description: "checkouts (invoices OpenRails started for a customer to pay, with a total) created in the bucket, by the step they reached (created, opened, submitted, paid) and their outcome as of the range end (paid, abandoned, open)",
		Formula:     "COUNT(checkouts)",
		Agg:         count(""),
		Dims:        with(checkoutDims, "step", "outcome")},
	{Name: "checkout_value", Class: ClassAdditive, Family: FamCheckouts, Money: true, Unit: UnitMoney, Direction: Neutral,
		Description: "the totals of checkouts created in the bucket; by outcome, the value paid, abandoned or still open",
		Formula:     "SUM(total) of checkouts",
		Agg:         sum(`o.total`, ""),
		Dims:        with(checkoutDims, "step", "outcome")},
	{Name: "checkout_conversion_rate", Class: ClassRatio, Unit: "ratio", Direction: UpIsGood,
		Num: "checkouts", NumSlice: Slice{"outcome": {"paid"}},
		Den: "checkouts", DenSlice: Slice{"outcome": {"paid", "abandoned"}, "step": {"opened", "submitted", "paid"}},
		Description: "paid / settled checkouts whose payment form loaded: of the customers who saw it, the share who paid",
		Formula:     "checkouts(paid) / checkouts(paid, abandoned; opened, submitted, paid)"},
	{Name: "checkout_submission_rate", Class: ClassRatio, Unit: "ratio", Direction: UpIsGood,
		Num: "checkouts", NumSlice: Slice{"outcome": {"paid", "abandoned"}, "step": {"submitted", "paid"}},
		Den: "checkouts", DenSlice: Slice{"outcome": {"paid", "abandoned"}, "step": {"opened", "submitted", "paid"}},
		Description: "settled checkouts whose customer asked to pay / those whose payment form loaded; 1 - this is opened and left",
		Formula:     "checkouts(paid, abandoned; submitted, paid) / checkouts(paid, abandoned; opened, submitted, paid)"},
	{Name: "checkout_customers", Class: ClassDistinct, Family: FamCheckouts, Unit: "count", Direction: Neutral,
		Description: "distinct customers with a checkout created in the bucket; by outcome, those who paid one or left one",
		Formula:     "COUNT(DISTINCT customers) over checkouts",
		Agg:         distinct(`o.customer_id`, ""),
		Dims:        with(checkoutDims, "step", "outcome")},
	{Name: "customer_conversion_rate", Class: ClassRatio, Unit: "ratio", Direction: UpIsGood,
		Num: "checkout_customers", NumSlice: Slice{"outcome": {"paid"}},
		Den: "checkout_customers", DenSlice: Slice{"outcome": {"paid", "abandoned"}, "step": {"opened", "submitted", "paid"}},
		Description: "customers who paid a checkout / customers with a settled checkout whose payment form loaded: conversion per customer, whatever they retried",
		Formula:     "checkout_customers(paid) / checkout_customers(paid, abandoned; opened, submitted, paid)"},
	{Name: "sales", Class: ClassAdditive, Family: FamSales, Unit: "count", Direction: UpIsGood,
		Description: "checkouts paid in the bucket, dated when paid; by purchase_number, first and repeat purchases",
		Formula:     "COUNT(paid checkouts)",
		Agg:         count(""),
		Dims:        checkoutDims},
	{Name: "sales_customers", Class: ClassDistinct, Family: FamSales, Unit: "count", Direction: UpIsGood,
		Description: "distinct customers with a sale in the bucket; by purchase_number, first-time and returning buyers",
		Formula:     "COUNT(DISTINCT customers) over paid checkouts",
		Agg:         distinct(`o.customer_id`, ""),
		Dims:        checkoutDims},
	{Name: "repeat_purchase_rate", Class: ClassRatio, Unit: "ratio", Direction: UpIsGood,
		Num: "sales_customers", NumSlice: Slice{"purchase_number": {"2", "3", "4", "5+"}}, Den: "sales_customers",
		Description: "customers whose sale in the bucket was not their first purchase / customers with a sale",
		Formula:     "sales_customers(purchase_number 2+) / sales_customers"},
	{Name: "vamp_count", Class: ClassAdditive, Family: FamNetwork, Unit: "count", Internal: true,
		Expr: `COALESCE(SUM(na.chargebacks + na.fraud_reports) FILTER (WHERE na.network = 'visa'), 0)::bigint`, Dims: networkDims},
	{Name: "vamp_sales", Class: ClassAdditive, Family: FamNetwork, Unit: "count", Internal: true,
		Expr: `COALESCE(SUM(na.sales) FILTER (WHERE na.network = 'visa'), 0)::bigint`, Dims: networkDims},
	{Name: "vamp_ratio", Class: ClassRatio, Unit: "ratio", Direction: DownIsGood, Num: "vamp_count", Den: "vamp_sales",
		Description: "Visa's VAMP ratio as the dispute monitor counts it: Visa chargebacks and fraud reports / settled Visa sales, in the same bucket (use grain month); its lines are VAMP's levels",
		Formula:     "(visa chargebacks + visa fraud reports) / visa sales",
		Thresholds:  disputerules.ProgramLines(billing.ProgramVisaVAMP), Program: billing.ProgramVisaVAMP,
		Dims: networkDims},
	{Name: "ecm_count", Class: ClassAdditive, Family: FamNetwork, Unit: "count", Internal: true,
		Expr: `COALESCE(SUM(na.chargebacks) FILTER (WHERE na.network = 'mastercard'), 0)::bigint`, Dims: networkDims},
	{Name: "ecm_prior_sales", Class: ClassAdditive, Family: FamNetworkPrior, Unit: "count", Internal: true,
		Expr: `COALESCE(SUM(nap.sales) FILTER (WHERE nap.network = 'mastercard'), 0)::bigint`, Dims: networkDims},
	{Name: "ecm_ratio", Class: ClassRatio, Unit: "ratio", Direction: DownIsGood, Num: "ecm_count", Den: "ecm_prior_sales",
		Description: "Mastercard's excessive chargeback ratio as the dispute monitor counts it: Mastercard chargebacks / settled Mastercard sales of the month before (use grain month); its lines are its levels",
		Formula:     "mastercard chargebacks / mastercard sales a month earlier",
		Thresholds:  disputerules.ProgramLines(billing.ProgramMastercardECP), Program: billing.ProgramMastercardECP,
		Dims: networkDims},
	{Name: "disputes", Class: ClassAdditive, Family: FamDisputes, Unit: "count", Direction: DownIsGood,
		Description: "provider dispute cases opened in the bucket, by dispute_kind (inquiry, chargeback, prevented), dispute_reason, outcome and kind (the disputed charge: initial or renewal)",
		Formula:     "COUNT(disputes opened in the bucket)",
		Agg:         count(""),
		Dims:        disputeDims},
	{Name: "dispute_win_rate", Class: ClassRatio, Unit: "ratio", Direction: UpIsGood,
		Num: "disputes", NumSlice: Slice{"outcome": {"won"}}, Den: "disputes", DenSlice: Slice{"outcome": {"won", "lost"}},
		Description: "disputes won / disputes decided (won or lost), by when they opened; NMI and CCBill report no outcome",
		Formula:     "disputes(won) / disputes(won, lost)"},
	{Name: "fraud_reports", Class: ClassAdditive, Family: FamFraudReports, Unit: "count", Direction: DownIsGood,
		Description: "issuer fraud reports (Visa TC40, Mastercard SAFE) a rail passed on, by outcome: what OpenRails did (recorded, refunded, nothing_to_refund, disputed); Stripe passes them on as early fraud warnings",
		Formula:     "COUNT(fraud reports in the bucket)",
		Agg:         count(""),
		Dims:        []string{"currency", "rail", "psp", "network", "outcome"}},
	// --- subscriptions ------------------------------------------------------------
	{Name: "mrr", Class: ClassSnapshot, Family: FamMRR, Money: true, Unit: UnitMoney, Direction: UpIsGood, Change: "net_new_mrr",
		Description: "monthly recurring revenue at t: each subscription's price normalised to a month times its seats (trials count none, a cancel at period end until its end), from the MRR movements; by product_id, each product's. A subscription whose price is unknown adds none: unpriced_subscriptions counts them",
		Formula:     "SUM(MRR movements before t); by product, SUM(its movement lines before t)",
		Expr:        `m.delta`, ByLine: `l.delta`,
		Dims: []string{"currency", "product_id", "product_group"}},
	{Name: "subscribers", Class: ClassSnapshot, Family: FamMRR, Unit: "count", Direction: UpIsGood,
		Description: "customers with MRR at t: without a currency each customer once, by currency those with MRR in it; by product_id or product_group, each product's customers with MRR on it (a customer on two counts in each), filtered to products, those with MRR on any",
		Formula:     "SUM(customers gaining MRR from none - customers losing all of it, before t)",
		Expr:        `m.logo_delta`, ByLine: `l.subscriber_delta`, ByCustomer: `m.customer_logo_delta`,
		Dims: []string{"currency", "product_id", "product_group"}, PerProduct: true},
	{Name: "mrr_at_period_start", Class: ClassSnapshot, Family: FamMRR, Money: true, Unit: UnitMoney, Internal: true,
		SnapshotAtPeriodStart: true, Expr: `m.delta`, Dims: []string{"currency", "product_id", "product_group"}},
	{Name: "subscribers_at_period_start", Class: ClassSnapshot, Family: FamMRR, Unit: "count", Internal: true,
		SnapshotAtPeriodStart: true, Expr: `m.logo_delta`, ByLine: `l.subscriber_delta`, Dims: []string{"currency", "churn_type", "psp", "product_id", "product_group"}},
	{Name: "net_new_mrr", Class: ClassAdditive, Family: FamMRRFlows, Money: true, Unit: UnitMoney, Direction: UpIsGood,
		Description: "MRR's change in the bucket from the business: new, expansion and reactivation less contraction and churn. An opening (a subscription whose start no source recorded, entering at its evidence) and a correction change no business: a level's change over a period is this, its percentage this over the level at the period's end less it",
		Formula:     "SUM(MRR movements of kind new, expansion, reactivation, contraction, churn)",
		Expr:        `COALESCE(SUM(m.delta) FILTER (WHERE m.kind IN ('new', 'expansion', 'reactivation', 'contraction', 'churn')), 0)::bigint`,
		Dims:        []string{"currency", "product_id", "product_group"}},
	{Name: "mrr_movements", Class: ClassAdditive, Family: FamMRRFlows, Money: true, Unit: UnitMoney, Direction: UpIsGood,
		Description: "MRR change in the bucket by movement: new, expansion, contraction, churn, reactivation, correction (a prune or its undo), opening (a subscription whose start no source recorded, entering at its earliest evidence); its total less opening is net new MRR",
		Formula:     "SUM(MRR movements)",
		Expr:        `COALESCE(SUM(m.delta), 0)::bigint`,
		Dims:        []string{"currency", "movement", "product_id", "product_group"}},
	{Name: "subscriber_movements", Class: ClassAdditive, Family: FamMRRFlows, Unit: "count", Direction: UpIsGood,
		Description: "change in customers with MRR in the bucket by movement: new (from none: never having paid for a subscription, or a first currency while another has MRR), reactivation (from none after MRR, or with none after paying for an earlier subscription), churn (negative), correction, opening (a customer whose subscription's start no source recorded, entering at its earliest evidence: no gain); its total less opening is net new subscribers. By product_id or product_group each product's own: a customer new to one product while holding another is new on it, a move between products churn on one and new on the other; filtered to products, a customer's MRR on them",
		Formula:     "SUM(customers gaining MRR from none - customers losing all of it)",
		Expr:        `COALESCE(SUM(m.logo_delta), 0)::bigint`,
		Dims:        []string{"currency", "movement", "product_id", "product_group"}, PerProduct: true},
	{Name: "subscribers_gained", Class: ClassAdditive, Family: FamMRRFlows, Unit: "count", Direction: UpIsGood,
		Description: "customers gaining MRR from none, including reactivations",
		Formula:     "SUM(new and reactivated subscribers)",
		Expr:        `COALESCE(SUM(m.logo_delta) FILTER (WHERE m.kind IN ('new', 'reactivation')), 0)::bigint`,
		Dims:        []string{"currency", "product_id", "product_group"}, PerProduct: true},
	{Name: "subscribers_lost", Class: ClassAdditive, Family: FamMRRFlows, Unit: "count", Direction: DownIsGood,
		Description: "customers losing all of their MRR, on the day it went to none; by churn_type, why (involuntary: a failed payment)",
		Formula:     "SUM(churned subscribers)",
		Expr:        `COALESCE(-SUM(m.logo_delta) FILTER (WHERE m.kind = 'churn'), 0)::bigint`,
		Dims:        []string{"currency", "churn_type", "product_id", "product_group"}, PerProduct: true},
	{Name: "subscriber_net_change", Class: ClassAdditive, Family: FamMRRFlows, Unit: "count", Direction: UpIsGood,
		Description: "net change in customers with MRR, including corrections and excluding openings with an unknown start",
		Formula:     "SUM(subscriber movements except openings)",
		Expr:        `COALESCE(SUM(m.logo_delta) FILTER (WHERE m.kind <> 'opening'), 0)::bigint`,
		Dims:        []string{"currency", "product_id", "product_group"}, PerProduct: true},
	{Name: "scheduled_mrr", Class: ClassAdditive, Family: FamScheduled, Money: true, Unit: UnitMoney, Direction: Neutral,
		Description: "MRR still scheduled to change, by when it takes effect and movement: churn (a cancel at period end, whatever MRR the customer keeps) and contraction (negative) or expansion (a scheduled change at a renewal, priced now)",
		Formula:     "SUM(scheduled movements still ahead + scheduled changes priced now, effective in the bucket)",
		Expr:        `COALESCE(SUM(x.amount), 0)::bigint`,
		Dims:        []string{"currency", "movement", "product_id", "product_group"}},
	{Name: "committed_loss", Class: ClassSnapshot, Family: FamCommitted, Money: true, Unit: UnitMoney, Internal: true, Dims: []string{"currency"}},
	{Name: "cmrr", Class: ClassDifference, Money: true, Unit: UnitMoney, Direction: UpIsGood, Num: "mrr", Den: "committed_loss",
		Description: "committed MRR at t: mrr less what was scheduled by t to leave after it: each subscription with a cancel decision made before t and not reversed by then, at its MRR at t, and each downgrade scheduled by then and neither applied nor canceled, by how far it lowers its subscription's MRR (the target priced at the read, at the change's seats). Facts only, no expected churn; a series reads what was committed as known at each point",
		Formula:     "mrr - (MRR at t of subscriptions with an open cancel decision + MRR the pending downgrades take away)",
		Dims:        []string{"currency"}},
	{Name: "unconfirmed_mrr", Class: ClassSnapshot, Family: FamUnconfirmed, Money: true, Unit: UnitMoney, Direction: DownIsGood,
		Description: "MRR at t of the subscriptions unverified at t, awaiting their provider or unconfirmed by a read: what OpenRails cannot confirm, not at risk (mrr_at_risk counts risk_reason unverified only once a read could not confirm it). From each one's status history; before its first recorded status a subscription reads that status",
		Formula:     "SUM(MRR at t of subscriptions unverified at t)",
		Dims:        []string{"currency"}},
	{Name: "renewals_due", Class: ClassAdditive, Family: FamRenewalsDue, Money: true, Unit: UnitMoney, Direction: UpIsGood,
		Description: "what existing subscribers' renewals in the range would charge at their current price, after the query's instant: each live subscription adding MRR whose dated period ends after it, at its period's end (a provider-run one's as its read schedule reports it) and each cycle after, its price's amount times its seats, before scheduled cancels and changes (scheduled_renewal_loss) and expected ones (expected_renewal_loss); a renewal no one has dated is in undated_renewals instead, never guessed; read with range.next",
		Formula:     "SUM(price amount × seats) over each renewal of a live subscription in the range",
		Expr:        `COALESCE(SUM(pr.amount * greatest(s.quantity, 1)), 0)::bigint`,
		Dims:        []string{"currency", "rail", "psp", "product_id", "product_group", "price_id"}},
	{Name: "scheduled_renewal_loss", Class: ClassAdditive, Family: FamRenewalsDue, Money: true, Unit: UnitMoney, Direction: DownIsGood,
		Description: "what cancels and changes already scheduled take off renewals_due: a renewal at or after a scheduled end in full, one a scheduled change applies to by its current amount less the change's (an upgrade subtracts); read with range.next",
		Formula:     "SUM(amount of renewals at or after a scheduled end) + SUM(current - scheduled amount at renewals a scheduled change applies to)",
		Expr:        `COALESCE(SUM(pr.amount * greatest(s.quantity, 1) - ` + renewalNet + `), 0)::bigint`,
		Dims:        []string{"currency", "rail", "psp", "product_id", "product_group", "price_id"}},
	{Name: "prior_base", Class: ClassSnapshot, Family: FamMRRTrailing, Unit: "count", Internal: true, Prior: true,
		Expr: trailingBase + ` + COALESCE(SUM(ev.logo_delta) FILTER (WHERE ev.kind = 'churn' AND ` + decidedBefore + `), 0)::bigint`, Dims: []string{"currency", "product_id", "product_group"}},
	{Name: "prior_voluntary_churned", Class: ClassSnapshot, Family: FamMRRTrailing, Unit: "count", Internal: true, Prior: true,
		Expr: `COUNT(ev.kind) FILTER (WHERE ev.kind = 'churn' AND ev.voluntary AND NOT ` + decidedBefore + `)`, Dims: []string{"currency", "product_id", "product_group"}},
	{Name: "prior_involuntary_churned", Class: ClassSnapshot, Family: FamMRRTrailing, Unit: "count", Internal: true, Prior: true,
		Expr: `COUNT(ev.kind) FILTER (WHERE ev.kind = 'churn' AND NOT ev.voluntary AND ev.cause = 'expired' AND NOT ` + decidedBefore + `)`, Dims: []string{"currency", "product_id", "product_group"}},
	{Name: "expected_cancel_rate", Class: ClassRatio, Unit: "ratio", Direction: DownIsGood, Num: "prior_voluntary_churned", Den: "prior_base", PerMonth: true, Prior: true,
		Description: "the monthly rate expected_renewal_revenue assumes subscribers with no cancel scheduled cancel at: voluntary churn (subscriber_churn_rate with churn_type voluntary) over the three months before the range, read as a monthly rate, its customers whose cancel was already decided when those months began left out of the churned and of the base (the forecast takes their renewals off as scheduled); the result's column names those months (period)",
		Formula:     "1 - (1 - voluntarily churned customers of the base not decided before the window / (customers with MRR at the window's start - those pruned in it - those churned in it on a cancel decided before it))^(1 / months in the window), the window the three months before the range",
		Dims:        []string{"currency", "product_id", "product_group"}},
	{Name: "expected_involuntary_rate", Class: ClassRatio, Unit: "ratio", Direction: DownIsGood, Num: "prior_involuntary_churned", Den: "prior_base", PerMonth: true, Prior: true,
		Description: "the monthly rate expected_renewal_revenue assumes renewals fail at when no renewal outcome is known (expected_rebill_rate null): involuntary churn (a failed payment) over the three months before the range, of the same base as expected_cancel_rate, read as a monthly rate; the result's column names those months (period)",
		Formula:     "1 - (1 - customers of the base lost to a failed payment in the window / the base)^(1 / months in the window), the window and base expected_cancel_rate's",
		Dims:        []string{"currency", "product_id", "product_group"}},
	{Name: "expected_rebill_rate", Class: ClassRatio, Unit: "ratio", Direction: UpIsGood, Prior: true,
		Num: "rebills", NumSlice: Slice{"outcome": {"approved", "recovered"}}, Den: "rebills", DenSlice: Slice{"outcome": {"approved", "recovered", "lost"}},
		Description: "the share of renewals expected_renewal_revenue assumes are paid: rebill_rate (collected after retries / closed renewals, unobserved ones left out; renewals a host reported count, the column's reported says how many) over renewals due in the three months before the range, each as of the window's end; null when none of them was observed, and the forecast then reads expected_involuntary_rate; the result's column names those months (period)",
		Formula:     "rebills(approved, recovered) / rebills(approved, recovered, lost), due in the three months before the range",
		Dims:        []string{"currency", "rail", "psp", "owner", "product_id", "product_group"}},
	{Name: "expected_renewal_revenue", Class: ClassAdditive, Family: FamForecast, Money: true, Unit: UnitMoney, Direction: UpIsGood,
		Description: "the cash existing subscribers' renewals in the range are expected to bring, new sales left out: renewals_due less scheduled_renewal_loss, each renewal kept at (1 - expected_cancel_rate) to the power of the months until it and paid at expected_rebill_rate (else 1 - expected_involuntary_rate) to the power of its number (the first 1); and estimated_renewals_due, an undated subscription's MRR renewing at each month's middle at the same rates; null without a rate's history. Not a standard measure: its assumptions are those, so show them beside it",
		Formula:     "SUM over renewals of (amount after scheduled changes) × (1 - expected_cancel_rate)^(months until it) × paid^(its number), paid = expected_rebill_rate, else 1 - expected_involuntary_rate",
		// No renewal is a known zero; a renewal without its rates, unknown.
		Expr: `CASE WHEN count(*) = 0 THEN 0 ELSE round(SUM(` + renewalNet + ` * power(1 - rt.cancel, EXTRACT(EPOCH FROM d.due_at - @as_of) / ` + monthSeconds + `) * power(rt.paid, d.k + 1))::numeric)::bigint END`,
		Dims: []string{"currency", "product_id", "product_group"}},
	{Name: "undated_renewals", Class: ClassAdditive, Family: FamUndated, Unit: "count", Direction: Neutral,
		Description: "live subscriptions whose next renewal no one has dated at the query's instant, counted when it falls in the range: one its provider runs that it has not confirmed (unverified: its period end is a source's claim, past or far off), or one with no period end. renewals_due leaves them out until a read of the provider dates the renewal; estimated_renewals_due counts them from their MRR; by psp, the PSP to read",
		Formula:     "COUNT(live subscriptions adding MRR, provider-run and unverified or without a period end)",
		Expr:        `COUNT(*)`,
		Dims:        []string{"currency", "rail", "psp", "product_id", "product_group"}},
	{Name: "undated_renewal_mrr", Class: ClassAdditive, Family: FamUndated, Money: true, Unit: UnitMoney, Direction: Neutral,
		Description: "the MRR of undated_renewals' subscriptions: what renews on a date only their provider can tell",
		Formula:     "SUM(MRR of undated_renewals)",
		Expr:        `COALESCE(SUM(sm.mrr), 0)::bigint`,
		Dims:        []string{"currency", "rail", "psp", "product_id", "product_group"}},
	{Name: "estimated_renewals_due", Class: ClassAdditive, Family: FamUndated, Money: true, Unit: UnitMoney, Direction: UpIsGood,
		Description: "what undated_renewals' subscriptions are expected to be due over the rest of the range, from their price: each one's MRR × the range's days from the query's instant / 30.4375, whatever its plan length; no date is guessed. The forecast counts it beside renewals_due; a provider read dates them and moves them there",
		Formula:     "SUM(MRR of undated_renewals) × days from the query's instant to the range's end / 30.4375",
		Expr:        `round(COALESCE(SUM(sm.mrr), 0) * greatest(EXTRACT(EPOCH FROM @to - greatest(@from, @as_of)), 0) / ` + monthSeconds + `)::bigint`,
		Dims:        []string{"currency", "rail", "psp", "product_id", "product_group"}},
	{Name: "estimated_renewals_less", Class: ClassAdditive, Family: FamUndated, Money: true, Unit: UnitMoney, Internal: true,
		Expr: `-round(COALESCE(SUM(sm.mrr), 0) * greatest(EXTRACT(EPOCH FROM @to - greatest(@from, @as_of)), 0) / ` + monthSeconds + `)::bigint`,
		Dims: []string{"currency", "rail", "psp", "product_id", "product_group"}},
	{Name: "renewals_all_due", Class: ClassDifference, Money: true, Unit: UnitMoney, Internal: true, Num: "renewals_due", Den: "estimated_renewals_less",
		Dims: []string{"currency", "product_id", "product_group"}},
	{Name: "renewals_expected_due", Class: ClassDifference, Money: true, Unit: UnitMoney, Internal: true, Num: "renewals_all_due", Den: "scheduled_renewal_loss",
		Dims: []string{"currency", "product_id", "product_group"}},
	{Name: "expected_renewal_loss", Class: ClassDifference, Money: true, Unit: UnitMoney, Direction: DownIsGood, Num: "renewals_expected_due", Den: "expected_renewal_revenue",
		Description: "what expected cancels and failed payments take off the renewals in the range once scheduled_renewal_loss is out: renewals_due + estimated_renewals_due - scheduled_renewal_loss - expected_renewal_revenue; null with it",
		Formula:     "renewals_due + estimated_renewals_due - scheduled_renewal_loss - expected_renewal_revenue",
		Dims:        []string{"currency", "product_id", "product_group"}},
	{Name: "cancellations", Class: ClassAdditive, Family: FamCancellations, Unit: "count", Direction: DownIsGood,
		Description: "cancel decisions, at period end or at once, dated when they were made, by cancel_type and reversed (a resume took it back since); one whose date no source recorded (an import's) counts in no range",
		Formula:     "COUNT(subscriptions moved into canceled)",
		Expr:        `COUNT(*)`,
		Dims:        []string{"currency", "rail", "psp", "product_id", "price_id", "cancel_type", "reversed"}},
	{Name: "churned_subscribers", Class: ClassAdditive, Family: FamMRRBase, Unit: "count", Internal: true,
		Expr: `COALESCE(-SUM(mv.logo_delta) FILTER (WHERE mv.kind = 'churn' @churn_type), 0)::bigint`, Dims: []string{"currency", "churn_type", "psp", "product_id", "product_group"}},
	{Name: "base_pruned", Class: ClassAdditive, Family: FamMRRBase, Unit: "count", Internal: true,
		Expr: `COALESCE(-SUM(mv.logo_delta) FILTER (WHERE mv.kind = 'correction'), 0)::bigint`, Dims: []string{"currency", "churn_type", "psp", "product_id", "product_group"}},
	{Name: "churn_base", Class: ClassDifference, Unit: "count", Internal: true,
		Num: "subscribers_at_period_start", Den: "base_pruned", Dims: []string{"currency", "churn_type", "psp", "product_id", "product_group"}},
	{Name: "subscriber_churn_rate", Class: ClassRatio, Unit: "ratio", Direction: DownIsGood, Num: "churned_subscribers", Den: "churn_base", PerMonth: true,
		Description: "the period's own churn as a monthly rate: of the customers with MRR at its start, less those a prune took out in it (neither churned nor retained), the share whose MRR went to none in it; a period of m months in the accounting timezone with rate p reads 1 - (1 - p)^(1/m), a calendar month as counted; by churn_type, each type alone. By psp it counts subscriptions: of those with MRR on the PSP at the period's start, the share whose MRR there went to none in it, a cancel its movement replaces (on any PSP) being churn on neither; so the PSPs' rates do not sum to the overall rate, which counts customers. By product_id or product_group, each product's customers apart (a move to another product is churn on the first); filtered to products, customers with MRR on them",
		Formula:     "1 - (1 - churned customers of the opening base / (customers with MRR at period start - those pruned in it))^(1 / months in the period); by psp, subscriptions on the PSP for customers",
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
		Expr: `COALESCE(-SUM(mv.delta) FILTER (WHERE mv.kind = 'correction'), 0)::bigint`, Dims: []string{"currency", "product_id", "product_group"}},
	{Name: "retention_base", Class: ClassDifference, Money: true, Unit: UnitMoney, Internal: true,
		Num: "mrr_at_period_start", Den: "base_mrr_corrected", Dims: []string{"currency", "product_id", "product_group"}},
	{Name: "nrr_retained", Class: ClassDifference, Money: true, Unit: UnitMoney, Internal: true,
		Num: "retention_base", Den: "base_mrr_drop", Dims: []string{"currency", "product_id", "product_group"}},
	{Name: "grr_retained", Class: ClassDifference, Money: true, Unit: UnitMoney, Internal: true,
		Num: "retention_base", Den: "base_mrr_lost", Dims: []string{"currency", "product_id", "product_group"}},
	{Name: "nrr", Class: ClassRatio, Money: true, Unit: "ratio", Direction: UpIsGood, Num: "nrr_retained", Den: "retention_base",
		Description: "net revenue retention over the period: of the customers with MRR at its start, their MRR then plus their expansion and less their contraction and churn in it, / their MRR then; a customer's loss is at most its MRR at the start (an opening in the period added MRR that was never the base's); a correction (a prune or its undo) is neither churn nor retained and leaves the base; monthly NRR is grain month",
		Formula:     "(base MRR + expansion - contraction - churn of the opening base, each customer's net loss at most its MRR at start) / base MRR, base MRR = MRR at start less the base's corrections",
		Dims:        []string{"currency", "product_id", "product_group"}},
	{Name: "grr", Class: ClassRatio, Money: true, Unit: "ratio", Direction: UpIsGood, Num: "grr_retained", Den: "retention_base",
		Description: "gross revenue retention: nrr without expansion, at most 100%",
		Formula:     "(base MRR - contraction - churn of the opening base, each customer's loss at most its MRR at start) / base MRR",
		Dims:        []string{"currency", "product_id", "product_group"}},
	{Name: "net_expansion_mrr", Class: ClassAdditive, Family: FamExpansion, Money: true, Unit: UnitMoney, Direction: UpIsGood,
		Description: "the MRR existing customers added or gave up without leaving: of the customers with MRR at the period's start, their expansion less their contraction in it (upgrades and downgrades between prices and products, seat changes, a price change to their subscriptions, a product added or dropped while others stay); negative when downgrades outweigh upgrades. New customers, reactivations, churn and openings are none of it: a downgrade and then a cancel is contraction, then churn. By movement, expansion and contraction (negative) apart. As nrr reads products: filtered to products, a customer's MRR on them; by product_id or product_group, each customer's holding of each, a move between products churn on one and new on the other, so none of either's expansion",
		Formula:     "SUM(expansion + contraction movements of the customers with MRR at the period's start); by product, of each customer's holding of it",
		Expr:        `COALESCE(SUM(x.delta), 0)::bigint`,
		Dims:        []string{"currency", "movement", "product_id", "product_group"}},
	{Name: "net_expansion_rate", Class: ClassRatio, Money: true, Unit: "ratio", Direction: UpIsGood, Num: "net_expansion_mrr", Den: "retention_base",
		Description: "net_expansion_mrr over the opening base's MRR at the period's start (less its corrections, nrr's base): the part of nrr that is not churn, so nrr = 1 + net_expansion_rate - the base's churned MRR / base MRR while no customer loses more than it had; negative when downgrades outweigh upgrades",
		Formula:     "(expansion - contraction of the opening base) / base MRR, base MRR = MRR at start less the base's corrections",
		Dims:        []string{"currency", "product_id", "product_group"}},
	{Name: "plan_moves", Class: ClassAdditive, Family: FamPlanMoves, Unit: "count", Direction: Neutral,
		Description: "subscriptions that moved to another plan in the period, by from_plan, to_plan and plan_move: of those holding a plan as it began (plan_holders), each's first move in it, in place (a change of price or product) or replaced in one transaction (an engine upgrade). A new subscription's move, a cancel, a move at an equal MRR and a subscription whose start no source recorded are none; a move between products counts like one between a product's prices",
		Formula:     "COUNT(first moves to another plan of the subscriptions holding a plan at the period's start)",
		Expr:        `COALESCE(xm.moves, 0)::bigint`,
		Dims:        []string{"from_plan", "to_plan", "plan_move"}},
	{Name: "plan_holders", Class: ClassAdditive, Family: FamPlanMoves, Unit: "count", Direction: Neutral,
		Description: "subscriptions adding MRR as the period began, by the plan they held (from_plan): the base plan_move_rate divides by; a subscription whose start no source recorded is in none",
		Formula:     "COUNT(subscriptions adding MRR at the period's start, by plan)",
		Expr:        `COALESCE(hh.holders, 0)::bigint`,
		Dims:        []string{"from_plan"}},
	{Name: "plan_base", Class: ClassAdditive, Family: FamPlanMoves, Unit: "count", Internal: true,
		Expr: `COALESCE(hh.holders, 0)::bigint`, Dims: []string{"from_plan", "to_plan", "plan_move"}},
	{Name: "plan_move_rate", Class: ClassRatio, Unit: "ratio", Direction: Neutral, Num: "plan_moves", Den: "plan_base", Per: "from_plan",
		Description: "the share of the subscriptions holding from_plan as the period began that moved to another plan in it; by to_plan each destination's, by plan_move upgrades and downgrades apart: by from_plan and to_plan it is the plan movement matrix",
		Formula:     "plan_moves / plan_holders, per from_plan",
		Dims:        []string{"from_plan", "to_plan", "plan_move"}},
	{Name: "entries", Class: ClassAdditive, Family: FamEntries, Unit: "count", Direction: UpIsGood,
		Description: "customers new in the period (their first MRR in the currency: a reactivation and an opening, a subscription whose start no source recorded, are none), by the plan they began on: a customer beginning on two plans counts on each; the entry plan mix is it by plan. By product_id or product_group as members read them: a customer new to a product while holding another is new on it; filtered to products, new to them",
		Formula:     "COUNT(new movements); by plan or product, those with a line entering it",
		Expr:        `COUNT(DISTINCT x.movement)::bigint`,
		Dims:        []string{"currency", "plan", "product_id", "product_group"}},
	{Name: "entry_mrr", Class: ClassAdditive, Family: FamEntries, Money: true, Unit: UnitMoney, Direction: UpIsGood,
		Description: "the MRR new customers began with in the period; by plan or product, what they began on it",
		Formula:     "SUM(new movements); by plan or product, SUM(their lines entering it)",
		Expr:        `COALESCE(SUM(x.mrr), 0)::bigint`,
		Dims:        []string{"currency", "plan", "product_id", "product_group"}},
	{Name: "entry_arpa", Class: ClassRatio, Money: true, Unit: UnitMoney, Direction: UpIsGood, Num: "entry_mrr", Den: "entries",
		Description: "average MRR a new customer began with in the period (entry_mrr / entries); by plan, of those beginning on it",
		Formula:     "entry_mrr / entries",
		Dims:        []string{"currency", "plan", "product_id", "product_group"}},
	{Name: "first_upgrade_days", Class: ClassMedian, Family: FamFirstUpgrade, Unit: "days", Direction: Neutral,
		Description: "the median days from when a customer first had MRR to its first upgrade (a move to another plan at a higher MRR, as plan_moves reads one, of any subscription of theirs), of the customers whose first upgrade fell in the period; a customer whose MRR includes an opening (a start no source recorded) and a subscription of unknown start are in none; unknown when no customer's first upgrade fell in it. Filtered to products, their subscriptions alone (a move out of them is none); by product_id or product_group, each customer's holding of each",
		Formula:     "MEDIAN(first upgrade - first MRR, in days) over customers whose first upgrade is in the period",
		Expr:        `percentile_cont(0.5) WITHIN GROUP (ORDER BY y.days)`,
		Dims:        []string{"product_id", "product_group"}},
	{Name: "arpa", Class: ClassRatio, Money: true, Unit: UnitMoney, Direction: UpIsGood, Num: "mrr", Den: "subscribers",
		Description: "average MRR per customer with MRR at t",
		Formula:     "mrr / subscribers",
		Dims:        []string{"currency"}},
	{Name: "ltv", Class: ClassRatio, Money: true, Unit: UnitMoney, Direction: UpIsGood, Num: "arpa", Den: "trailing_churn_rate",
		Description: "lifetime value, revenue only: arpa / the monthly subscriber churn rate over the trailing three months ending at the bucket's end (the range's end without time), at every grain",
		Formula:     "arpa / monthly subscriber churn over the trailing 3 months",
		Dims:        []string{"currency"}},
	{Name: "cohort_value", Class: ClassAdditive, Family: FamCohort, Unit: "count", Internal: true,
		Dims: []string{"currency", "cohort", "months_since_start", "basis", "product_id", "product_group"}},
	{Name: "cohort_size", Class: ClassAdditive, Family: FamCohort, Unit: "count", Internal: true,
		Dims: []string{"currency", "cohort", "months_since_start", "basis", "product_id", "product_group"}},
	{Name: "cohort_retention", Class: ClassRatio, Money: true, Unit: "ratio", Direction: UpIsGood, Untimed: true, Num: "cohort_value", Den: "cohort_size",
		Description: "each cohort (the customers who first had MRR in a month) at the end of each month since, by cohort and months_since_start; basis subscribers (default): its members with MRR / the members it acquired, at most 100%; basis mrr: their MRR / their MRR at the end of month 0, above 100% with expansion. No time grouping: the range picks the cohorts. By product_id or product_group, each product's own cohorts: a customer's first MRR on it",
		Formula:     "subscribers: cohort members with MRR at the end of month k / members acquired; mrr: cohort MRR at the end of month k / at the end of month 0",
		Dims:        []string{"currency", "cohort", "months_since_start", "basis", "product_id", "product_group"}, PerProduct: true},
	{Name: "mrr_at_risk", Class: ClassSnapshot, Family: FamRisk, Money: true, Unit: UnitMoney, Direction: DownIsGood, Change: "net_new_mrr_at_risk",
		Description: "MRR of subscriptions at risk at t, by risk_reason; without it, or filtered to several reasons, each subscription counts once whatever its reasons (the overview's tile is dunning and card_expiring: unverified is unconfirmed_mrr's). Now (t at or after the query's instant) it reads state: past_due, needs_payment_method, unverified (a read could not confirm it), renewal_declined (legacy records; the column's reported counts them), card_expiring and delinquent; a past t reads the at-risk cases, which keep the subscription's own status reasons. What awaits a stale PSP is no risk: the result's freshness counts it as awaiting",
		Formula:     "SUM(MRR of the at-risk episodes open at t); now, SUM(MRR of the subscriptions state puts at risk)",
		Expr:        `x.amount`,
		Dims:        []string{"currency", "risk_reason", "product_id", "product_group"}},
	{Name: "net_new_mrr_at_risk", Class: ClassAdditive, Family: FamRiskMoves, Money: true, Unit: UnitMoney, Direction: DownIsGood,
		Description: "at-risk MRR's change in the bucket: the MRR of subscriptions entering risk less that of those leaving it (recovered, churned or superseded), from the at-risk cases' episodes; by or filtered to risk_reason, each status reason's. card_expiring and delinquent are read now only and move nothing here, and a subscription an import brought at risk entered no case: no change. mrr_at_risk's change over a period is this",
		Formula:     "SUM(MRR at entry of the episodes entering in the bucket) - SUM(MRR at entry of those leaving in it)",
		Expr:        `COALESCE(SUM(x.amount), 0)::bigint`,
		Dims:        []string{"currency", "risk_reason", "product_id", "product_group"}},
	{Name: "at_risk_recovered_mrr", Class: ClassAdditive, Family: FamRiskFlows, Money: true, Unit: UnitMoney, Internal: true,
		Expr: `COALESCE(SUM(c.mrr_at_exit) FILTER (WHERE c.outcome = 'recovered'), 0)::bigint`, Dims: []string{"currency", "risk_reason", "product_id", "product_group"}},
	{Name: "at_risk_closed_mrr", Class: ClassAdditive, Family: FamRiskFlows, Money: true, Unit: UnitMoney, Internal: true,
		Expr: `COALESCE(SUM(c.mrr_at_exit), 0)::bigint`, Dims: []string{"currency", "risk_reason", "product_id", "product_group"}},
	{Name: "at_risk_recovery_rate", Class: ClassRatio, Money: true, Unit: "ratio", Direction: UpIsGood, Num: "at_risk_recovered_mrr", Den: "at_risk_closed_mrr",
		Description: "recovered MRR over recovered and churned MRR of the at-risk cases closed in the bucket, by risk_reason the case entered with; cases follow the subscription's own status (past_due, needs_payment_method, unverified)",
		Formula:     "SUM(recovered MRR) / SUM(recovered + churned MRR) of closed cases",
		Dims:        []string{"currency", "risk_reason", "product_id", "product_group"}},
	// --- payment health: one measure per funnel, its rates slice it ---------------
	{Name: "attempts", Class: ClassAdditive, Family: FamAttempts, Unit: "count", Direction: Neutral,
		Description: "authorizations a PSP answered (card verifications, sales, rebills and retries), by outcome (approved, declined, refused, error) and decline_cause; the decline mix is attempts by decline_cause with outcome declined",
		Formula:     "COUNT(payment attempts)",
		Agg:         count(""),
		Dims:        with(attemptDims, "outcome")},
	{Name: "authorization_rate", Class: ClassRatio, Unit: "ratio", Direction: UpIsGood,
		Num: "attempts", NumSlice: Slice{"outcome": {"approved"}}, Den: "attempts", DenSlice: Slice{"outcome": {"approved", "declined"}},
		Description: "approved / authorizations the issuer answered; refusals by the merchant or its gateway and errors are left out. kind=rebill is each renewal's first try, kind in (initial, rebill) Visa's first attempts",
		Formula:     "attempts(approved) / attempts(approved, declined)"},
	{Name: "issuer_discretion_decline_rate", Class: ClassRatio, Unit: "ratio", Direction: DownIsGood,
		Num: "attempts", NumSlice: Slice{"outcome": {"declined"}, "decline_cause": {"issuer", "fraud"}}, Den: "attempts", DenSlice: Slice{"outcome": {"approved", "declined"}},
		Description: "declines at the issuer's discretion (do not honor, generic, not permitted, restricted, suspected fraud) / authorizations the issuer answered",
		Formula:     "attempts(declined: issuer, fraud) / attempts(approved, declined)"},
	{Name: "purchases", Class: ClassAdditive, Family: FamPurchases, Unit: "count", Direction: Neutral,
		Description: "purchases (a buyer's attempts on one invoice or card save) started in the bucket, by outcome as of the range end: approved at the first try, recovered after a failure, failed (no approval and quiet for an hour), open",
		Formula:     "COUNT(purchases)",
		Agg:         count(""),
		Dims:        with(purchaseDims, "outcome")},
	{Name: "failed_first_payments", Class: ClassAdditive, Family: FamFirstPayments, Unit: "count", Direction: DownIsGood,
		Description: "first purchases' card attempts (a customer's charge to start a subscription or buy, kind initial) that did not go through, by decline_cause; a suspected card tester's (card_testers) are left out. Product: the subscription's, its price's, else its invoice's first line's",
		Formula:     "COUNT(first-purchase attempts not approved, card testing left out)",
		Agg:         count("NOT x.ok"),
		Dims:        []string{"decline_cause", "rail", "psp", "product_id", "product_group"}},
	{Name: "buyers", Class: ClassAdditive, Family: FamBuyers, Unit: "count", Direction: Neutral, PerProduct: true,
		Description: "customers who tried to buy, each counted at their first attempt: a first-purchase attempt with none of theirs in the 7 days before starts their checkout; by checkout_outcome, paid at the first try, paid after a failure (an approval within 7 days of the first failure), lost (none within 7 days: they gave up) or pending. A suspected card tester's attempts are left out (card_testers). By product, each product's checkouts apart",
		Formula:     "COUNT(checkouts started in the bucket)",
		Agg:         count(""),
		Dims:        []string{"checkout_outcome", "product_id", "product_group"}},
	{Name: "checkout_loss_rate", Class: ClassRatio, Unit: "ratio", Direction: DownIsGood, PerProduct: true,
		Num: "buyers", NumSlice: Slice{"checkout_outcome": {"lost"}},
		Den: "buyers", DenSlice: Slice{"checkout_outcome": {"paid_first_try", "paid_after_failure", "lost"}},
		Description: "customers lost at checkout / customers whose checkout has ended (paid at the first try, after a failure, or lost): the share who tried to buy, failed and gave up; one still pending counts in neither",
		Formula:     "buyers(lost) / buyers(paid_first_try, paid_after_failure, lost)"},
	{Name: "card_testers", Class: ClassDistinct, Family: FamCardTesting, Unit: "count", Direction: DownIsGood,
		Description: "accounts suspected of card testing with a card attempt (a first purchase or a card added) in the bucket: on a UTC day, 3 distinct cards declined in 15 minutes, 6 declines in 15 minutes or 10 in the day (the card-testing ledger's captcha and blocks), declines from 3 client networks, or declines from a client network 3 accounts declined from that day. Their attempts that day are card testing, in no customer figure",
		Formula:     "COUNT(DISTINCT accounts) over suspected card-testing attempts",
		Agg:         distinct(`x.customer_id`, "x.tester")},
	{Name: "card_test_attempts", Class: ClassAdditive, Family: FamCardTesting, Unit: "count", Direction: DownIsGood,
		Description: "card attempts (first purchases and cards added) by suspected card testers on the days they were (card_testers)",
		Formula:     "COUNT(suspected card-testing attempts)",
		Agg:         count("x.tester")},
	{Name: "card_trying_customers", Class: ClassDistinct, Family: FamCardTesting, Unit: "count", Direction: Neutral,
		Description: "customers trying cards in the bucket: accounts with a card attempt (a first purchase or a card added) that were no suspected card tester that day",
		Formula:     "COUNT(DISTINCT accounts) over card attempts, card testing left out",
		Agg:         distinct(`x.customer_id`, "NOT x.tester")},
	{Name: "card_trying_attempts", Class: ClassAdditive, Family: FamCardTesting, Unit: "count", Direction: Neutral,
		Description: "card attempts (first purchases and cards added) by customers that were no suspected card tester that day",
		Formula:     "COUNT(card attempts, card testing left out)",
		Agg:         count("NOT x.tester")},
	{Name: "rebills", Class: ClassAdditive, Family: FamRebillCycles, Unit: "count", Direction: Neutral,
		Description: "rebill cycles by the period that came due, attempted or missed; by outcome as of the range end: approved (the first try collected), recovered (collected after a failed or missed first try), lost (closed uncollected after a failed or missed try), open (in dunning), unobserved (its provider collects it and no attempt or miss is recorded: no rate counts it)",
		Formula:     "COUNT(rebill cycles)",
		Agg:         count(""),
		Dims:        with(cycleDims, "outcome")},
	{Name: "first_try_rebill_approval_rate", Class: ClassRatio, Unit: "ratio", Direction: UpIsGood,
		Num: "rebills", NumSlice: Slice{"first_outcome": {"approved"}}, Den: "rebills", DenSlice: Slice{"first_outcome": {"approved", "declined", "refused", "error"}},
		Description: "renewals whose first attempt was approved / renewals with a first attempt, by the period that came due; a missed renewal is rebills by miss_reason",
		Formula:     "rebills(first_outcome approved) / rebills(first_outcome approved, declined, refused, error)"},
	{Name: "rebill_rate", Class: ClassRatio, Unit: "ratio", Direction: UpIsGood,
		Num: "rebills", NumSlice: Slice{"outcome": {"approved", "recovered"}}, Den: "rebills", DenSlice: Slice{"outcome": {"approved", "recovered", "lost"}},
		Description: "collected / closed rebill cycles: the share of renewals that came due and were paid; unobserved renewals are left out",
		Formula:     "rebills(approved, recovered) / rebills(approved, recovered, lost)"},
	{Name: "dunning_recovery_rate", Class: ClassRatio, Unit: "ratio", Direction: UpIsGood,
		Num: "rebills", NumSlice: Slice{"outcome": {"recovered"}},
		Den: "rebills", DenSlice: Slice{"outcome": {"recovered", "lost"}, "first_outcome": {"declined", "refused", "error", "missed"}},
		Description: "collected / closed cycles whose first rebill failed or was missed",
		Formula:     "rebills(recovered) / rebills(recovered, lost with first_outcome declined, refused, error or missed)",
		Dims:        cycleDims},
	{Name: "credits_sold", Class: ClassAdditive, Family: FamCreditsSold, Money: true, Unit: UnitMoney, Direction: UpIsGood,
		Description: "money paid for prepaid credit lots (cash in, in the currency paid), deferred until spent or lapsed; NOT recognized revenue until then",
		Formula:     "SUM(credit lots' money deferred into deferred_revenue_credit as paid)",
		Expr:        `COALESCE(SUM(ld.credits - ld.debits), 0)::bigint`,
		Dims:        booksDims},
	{Name: "credit_topups", Class: ClassAdditive, Family: FamGrants, Unit: "count", Internal: true,
		Expr: `COUNT(*)`,
		Dims: creditDims},
	{Name: "repeat_topups", Class: ClassAdditive, Family: FamGrants, Unit: "count", Internal: true,
		Expr: `COALESCE(SUM(CASE WHEN EXISTS (
			SELECT 1 FROM billing.credit_grants g2
			WHERE g2.merchant_id = g.merchant_id AND g2.customer_id = g.customer_id
			  AND g2.funding_source IN ('purchase', 'recurring')
			  AND g2.created_at < g.created_at
		) THEN 1 ELSE 0 END), 0)::bigint`,
		Dims: creditDims},
	{Name: "repeat_topup_rate", Class: ClassRatio, Unit: "ratio", Direction: UpIsGood, Num: "repeat_topups", Den: "credit_topups",
		Description: "share of credit purchases in the bucket made by customers with an earlier credit purchase",
		Formula:     "repeat top-ups / all top-ups",
		Dims:        []string{"currency", "product_id"}},
	{Name: "usage_charged", Class: ClassAdditive, Family: FamUsageCharged, Money: true, Unit: UnitMoney, Direction: UpIsGood,
		Description: "priced usage from usage history, by charge: charged (the price intake took less volume-tier discounts, and failed usage charged) or forgiven (failed usage the customer's grace absorbed, or usage in a merchant's unit its lots could not take when it posted, moved out of charged); cash-in is credits_sold",
		Formula:     "SUM(charged amount) + SUM(forgiven amount) of usage history",
		Agg:         sum(`uc.amount`, ""),
		Dims:        with(usageDims, "charge")},
	{Name: "usage_units", Class: ClassAdditive, Family: FamUsage, Unit: "count", Direction: UpIsGood,
		Description: "count of settled usage items (raw volume; per-dimension token counts live host-side)",
		Formula:     "SUM(requests) of usage history's event rows",
		Expr:        `COALESCE(SUM(ud.requests) FILTER (WHERE ud.meter_key = ''), 0)::bigint`,
		Dims:        usageDims},
	{Name: "active_customers", Class: ClassDistinct, Family: FamUsage, Unit: "count", Direction: UpIsGood,
		Description: "distinct customers with any usage in the bucket (the API platform's WAU/MAU)",
		Formula:     "COUNT(DISTINCT customers) over usage history",
		Expr:        `COUNT(DISTINCT ud.customer_id)`,
		Dims:        []string{"currency", "rate_card"}},
	{Name: "limits_reached", Class: ClassAdditive, Family: FamLimitsReached, Unit: "count", Direction: Neutral,
		Description: "limit windows that reached capacity, dated when they first did",
		Formula:     "COUNT(limit windows by reached_at)",
		Expr:        `COUNT(*)`,
		Dims:        []string{"limit", "customer"}},
	// --- books: revenue on the accrual basis, and balances ----------------------------
	{Name: "recognized_revenue", Class: ClassAdditive, Family: FamRevenue, Money: true, Unit: UnitMoney, Direction: UpIsGood,
		Description: "revenue on the accrual basis, as the general ledger recognises it, signed by account: subscription, one-time, usage and breakage revenue add; refunds, chargebacks, revenue adjustments, promotional credit and bad debt subtract; the total is net revenue. Dated when it takes effect: a month's recognition in the month it earns; by transfer_type, expiry (credit_breakage) and forfeit (credit_forfeited) apart. cash is the cash basis",
		Formula:     "SUM(credits - debits) of the income-statement accounts' flows",
		Expr:        `COALESCE(SUM(ld.credits - ld.debits), 0)::bigint`,
		Dims:        []string{"currency", "account", "transfer_type", "product_id"}},
	{Name: "scheduled_revenue", Class: ClassAdditive, Family: FamRunoff, Money: true, Unit: UnitMoney, Direction: Neutral,
		Description: "deferred revenue the live revenue schedules will recognise, dated as each recognition will post (a month's on its last instant, the rest at the service's end), if nothing reverses it: the forward waterfall of balance's deferred_revenue, read with range.next. Prepaid credit has none: it is released as it is spent",
		Formula:     "SUM(recognitions still to post of live revenue schedules)",
		Dims:        []string{"currency", "account", "product_id"}},
	{Name: "balance", Class: ClassSnapshot, Family: FamBalances, Money: true, Unit: UnitMoney, Direction: Neutral, Per: "account",
		Description: "an account's balance at t, on its normal side, by account: deferred_revenue (paid service not yet delivered), deferred_revenue_credit (prepaid credit, in money), usage_receivable (usage owed), allowance_doubtful (its share reserved as uncollectible), unapplied_cash, and the units book's customer_units (credit held, per unit at face); group or filter it by account",
		Formula:     "account total less its flows from t",
		Dims:        []string{"currency", "account"}},
	{Name: "customers_at_depletion_risk", Class: ClassSnapshot, Family: FamDepletion, Unit: "count", Direction: DownIsGood,
		Description: "customers whose prepaid balance at t covers <= 7 days of their trailing-7d burn (in any currency)",
		Formula:     "COUNT(customers with balance / (7d burn / 7) <= 7 days)",
		Dims:        []string{}},
	// --- ops: operator signals, off the business overview ------------------------------
	{Name: "open_findings", Class: ClassSnapshot, Family: FamFindings, Unit: "count", Group: GroupOps, Direction: DownIsGood,
		Description: "findings open at t: problems OpenRails found that need a person or that it is repairing (finding_status), by finding_group: orphaned (payment without access; nonzero after a full sweep means the billing state machine is failing), freeloader (access without payment), duplicate_coverage, other",
		Formula:     "COUNT(findings open at t)",
		Expr:        `COUNT(f.id)`,
		Dims:        []string{"finding_type", "finding_group", "severity", "finding_status"}},
	{Name: "unpriced_subscriptions", Class: ClassSnapshot, Family: FamSubsSnapshot, Unit: "count", Direction: DownIsGood,
		Description: "subscriptions at t whose price their source (an import) did not record: mrr leaves them out, never at zero, until their provider's record or a later import states the price",
		Formula:     "COUNT(subscriptions at t with no price)",
		Expr:        `COUNT(s.id) FILTER (WHERE s.price_id IS NULL AND s.deleted_at IS NULL)`,
		Dims:        []string{"rail", "psp", "product_id"}},
	{Name: "unpriced_purchases", Class: ClassAdditive, Family: FamUnpriced, Unit: "count", Direction: DownIsGood,
		Description: "imported one-off sales in the bucket whose source recorded no amount, dated when paid: their access is granted, and cash and recognized revenue leave them out until a later import states the amount",
		Formula:     "COUNT(imported sales without an amount)",
		Agg:         count(""),
		Dims:        []string{"currency", "rail", "psp"}},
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
		Expr:        `MAX(GREATEST(EXTRACT(EPOCH FROM (edge.bucket - COALESCE(wh.last_accepted_at, wh.created_at))), 0))::float8`,
		Dims:        webhookDims},
	{Name: "webhook_rejects", Class: ClassAdditive, Family: FamWebhookDaily, Unit: "count", Group: GroupOps, Direction: DownIsGood,
		Description: "inbound webhooks that FAILED verification (bad signature / disallowed source), UTC-day buckets — a spike means webhooks arrive but the signing secret is wrong",
		Formula:     "SUM(daily rejected counters)",
		Expr:        `COALESCE(SUM(whd.rejected), 0)::bigint`,
		Dims:        webhookDims},
	{Name: "webhook_drift_events", Class: ClassAdditive, Family: FamWebhookDaily, Unit: "count", Group: GroupOps, Direction: DownIsGood,
		Description: "provider-state corrections that arrived by PULL with no webhook accepted since the previous pull (partial webhook breakage), UTC-day buckets",
		Formula:     "SUM(daily drift counters)",
		Expr:        `COALESCE(SUM(whd.drift), 0)::bigint`,
		Dims:        webhookDims},
	{Name: "net_new_members", Class: ClassAdditive, Family: FamMemberMoves, Unit: "count", Direction: UpIsGood,
		Description: "members' change in the bucket: customers who began holding access less those who stopped; by product_id, each product's (a move from one product to another is a leave of the first and a join of the second), filtered to products, holding any of them. A customer whose access opens on windows that are none of their own start (one whose start no source recorded, at its evidence, or a renewal grace, which continues a paid period the record does not hold) opens there, no join: members' change over a period is this, its percentage this over members at the period's end less it. By member_state, customers who entered the state less those who left it: a move between states is a leave of one and an entry into the next, an opening enters no state",
		Formula:     "COUNT(runs of holding access starting in the bucket, openings left out) - COUNT(runs ending in it); by member_state, entries into the state less leaves of it",
		Dims:        []string{"member_state", "product_id", "product_group"}, PerProduct: true},
	{Name: "members", Class: ClassSnapshot, Family: FamMembers, Unit: "count", Direction: UpIsGood, Change: "net_new_members",
		Description: "customers holding access at t (a live window of a product granting a key: a subscription period or its renewal grace, a grant or a purchase), each once; by product_id, each product's holders apart (a customer holding two products counts in each, its state from that product's windows and subscriptions), filtered to products, those holding any of them; by member_state, the first that holds: at_risk (a subscription of theirs past_due or awaiting_method, a renewing one whose card expires by the end of its period (not one unverified on its provider's schedule: that end is its source's claim) or whose renewal legacy records report declined, or the customer delinquent); leaving (access running on a subscription whose cancel is decided); unknown (a subscription unverified: not yet read from its provider, or a read could not confirm it; or a first period that cannot be told, or may not be first: its subscription's start or period start, or an earlier one's start, was not recorded); new (the first period of a subscription, their first or after earlier access); stable (any later period, none of the above); no_subscription (grants, comps and one-off purchases only). Each t reads the windows, the subscriptions' status history (before its first record a subscription reads that status, a cancel from its decision when recorded), their cards' versions and delinquency (its current episode only); t after the query's instant reads it",
		Formula:     "COUNT(customers with a live access window at t), each in its first state; by product_id, each product's holders",
		Dims:        []string{"member_state", "product_id", "product_group"}, PerProduct: true},
	{Name: "entitled_customers", Class: ClassSnapshot, Family: FamEntitlSnapshot, Unit: "count", Group: GroupOps, Direction: UpIsGood,
		Description: "distinct customers holding a live entitlement at t: a key of a product they hold (includes timed/comped access, not just subscribers); an imported comp whose start its source did not record counts from when it was recorded",
		Formula:     "COUNT(DISTINCT customers) with an entitlement at t",
		Expr:        `COUNT(DISTINCT e.customer_id)`,
		Dims:        []string{"entitlement", "product_id"}},
}

// Deferred names the measures later phases build (MRR movements, retention,
// the books, trials); naming one is refused as planned.
var Deferred = []string{
	"trials", "trial_conversion_rate", "revenue_nrr",
}

// Caveats are documented limitations surfaced verbatim in /schema.
var Caveats = []string{
	"money is gross of processor fees but for cash's fee kind: the fees the books read (Stripe's, on charges, refunds and disputes; NMI's and CCBill's are not read)",
	"recognized_revenue, credits_sold and balance read the general ledger, which starts when the merchant's first payment was booked; earlier money appears once the books' rebuild books it. Their flows are kept by quarter hour, so an RFC 3339 range reads whole quarter hours",
	"money never sums across currencies; when a money measure is grouped without a single-currency filter, 'currency' is added as an implicit group-by dimension",
	"cash is signed: refunds, chargebacks and fees are negative, a won dispute's return positive; its total is net cash. recognized_revenue is signed by account the same way; its total is net revenue",
	"MRR measures read the MRR movements as of the query, cached for 60 seconds: a cancellation at period end is a movement dated at its end, counted once it passes; netted per customer and currency per transaction. At-risk MRR now reads state; its past reads cases of the subscriptions' own status, so card_expiring and delinquent have no history",
	"snapshot series evaluate at each bucket's START instant (UTC); without a time grouping they evaluate at the range end (balance measures: strictly-before semantics)",
	"token_type exists from its instrumentation onward: NULL/legacy rows read 'unknown' and are excluded from token_type-filtered analyses; kind on payments exists from instrumentation onward; older and imported rows read 'unknown'. Declines are measured on attempts, not payments: Stripe- and CCBill-owned renewals are recorded as their providers report them",
	"attempts, purchases and rebill cycles begin at their instrumentation: earlier history lives in payments and the provider. Purchases and cycles are dated by their first attempt and due date; their outcome is as of the range end: a purchase quiet for an hour has failed, a cycle past its 15-day dunning window is lost, unless its provider collects it and nothing records an attempt or a miss: then it is unobserved, in no rate",
	"limits_reached counts each window of a declared limit once, when settled and held usage first took it to capacity; a rate or lifetime limit's one window counts its first time only. A window that reached capacity is kept 61 days past its end",
	"time buckets zero-fill: a bucket present with zeros means genuinely zero activity, not missing data",
	"checkouts and sales count checkouts from their instrumentation (a purchase number set), dated by creation and payment; a zero-total checkout is a sale but not a checkout. Step and outcome are as of the range end; a checkout past its expiry is abandoned. Unpaid checkouts that never reached a payment attempt are kept 397 days, so checkout measures reach back 13 months. Attribution is the merchant's, unverified; country and language are the customer's, never their address",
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
		if leaf.Family == FamForecast {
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
