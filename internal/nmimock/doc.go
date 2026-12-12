// Package nmimock is a stateful, deterministic NMI gateway for tests and test
// fixtures. It serves the surface OpenRails uses: v5
// customers, payments, plans and subscriptions; Direct Post
// /api/transact.php; and the Query API /api/query.php.
//
// Serve it over loopback (New; point Deps.ProviderEndpoints.NMIGatewayURL at URL)
// or in process (NewUnstarted, as an http.RoundTripper or http.Handler). Time
// comes only from Options.Clock. Only tests and test fixtures may import it.
//
// # Known differences from real NMI
//
//   - Cards: a Tokenize token names its card; any other token ending in four
//     digits is a visa with those last four, and DeclineLast4 declines sales
//     with 202. Tokens stay valid after use, except when adding a billing
//     entry. A card's AVS and CVV letters ride every answer for it.
//   - Declines: a card's code (SetDecline), responsetext (SetDeclineText,
//     else "DECLINE") and processor_response_code (SetIssuerCode) ride its
//     Direct Post sales, validations and schedule renewals; a seeded or edited
//     Sale names its own Declined, DeclineText and IssuerCode. A card declined "vault" is
//     refused when stored; type=validate approves funds declines 202 and 203.
//     A card stored by number must pass Luhn and carry an MMYY expiry; its
//     brand comes from its first digits and its cvv is not checked.
//   - Partial approvals: ApprovePartially approves at most an amount of a
//     sale and answers amount_authorized and partial_payment_balance. NMI
//     does not document which amount its reports give such a sale; here they
//     keep the requested amount and carry the balance. Sent
//     partial_payments=payment_in_full, it never settles; otherwise the
//     approved amount does.
//   - Duplicate checks: Options.DuplicateWindow matches brand, last four and
//     amount gateway-wide; dup_seconds the same within one vault.
//   - Query API filters: order_id, transaction_id, customer_vault_id,
//     subscription_id (comma list), action_type, start_date, end_date,
//     result_limit, page_number; others are ignored. start_date and end_date
//     select by last change: a sale's Changed (Settle, a refund or a void).
//     cc_bin defaults by brand; processor_response_code is "00" on approval, "51" behind 202 and "05"
//     behind other declines, unless the sale names its IssuerCode. The recurring report carries subscription id,
//     order, next charge date and plan id only. A refund is its own
//     transaction.
//   - Indexing lag: a sale is invisible to the Query API until Options.IndexLag
//     passes on the mock clock (or HideSales/Reveal); Options.VisibilityLag
//     (SetVisibilityLag) applies the same delay specifically to scheduled
//     renewals so v5 reads see the advanced NextBilling before query.php
//     surfaces the charge.
//   - v5 JSON carries only the fields OpenRails decodes. Cursors are decimal
//     offsets; errors use the {"type","error_code","message"} envelope with
//     400 or 404.
//   - Recurring engine, as NMI documents it: a live, unpaused schedule charges
//     its vault's card once per cycle on its next charge date. A decline fails
//     that cycle only, whatever the code (261 and 262 included): the date
//     advances (configurable via Options.AdvanceNextBillingOnDecline /
//     SetAdvanceNextBillingOnDecline), nothing is retried, and the schedule is
//     never stopped, paused or deleted by it. update_subscription
//     paused_subscription (true/false or 1/0) pauses and resumes it; a paused
//     schedule charges nothing, optionally rolling next_billing_date when
//     RollNextBillingWhenPaused is enabled, and resumed it bills from its next
//     date to come. delete_subscription and v5 DELETE make it Inactive:
//     readable by id as a tombstone, absent from the recurring report.
//     RunDueSchedules and BillSchedule also evaluate expired cards against
//     Vault.AccountUpdater (declining 223 unless AccountUpdater is true);
//     Options.EnforceCardExpiry enables the same check on RunDue and Direct
//     Post sales. SetOutage / Options.OutageUntil returns HTTP 503 across
//     transact.php, query.php and v5 until the mock clock passes the window.
//     Differences: charges happen only on RenewSchedule, RunDue,
//     RunDueSchedules or BillSchedule (on the mock clock), dated the schedule's
//     next billing time, so a forced early charge can postdate the clock; a
//     schedule more than one cycle behind charges each missed date in turn;
//     rebill_subscription charges the schedule amount without moving it, paused
//     or not (NMI does not document a rebill of a paused schedule).
//   - Automatic Card Updater: RunAccountUpdater runs it on demand (NMI's runs
//     on its own schedule) and returns the acu.summary event NMI would post;
//     a closed-account or contact-customer result pauses every live schedule
//     on the card's vault, or the one schedule named.
//   - Rate limits: none unless injected (RateLimitPayments, TooManyRequests).
//     Arrivals records every request on the wall clock, the clock pacing keeps.
//   - No other webhooks, batching or chargebacks; Settle settles one sale. A
//     settled or voided sale's report lists its settle or void action.
//     Currency is whatever the request names (USD for schedule charges).
//     Authentication is not checked.
package nmimock
