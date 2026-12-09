// Package ccbill builds CCBill FlexForm URLs and speaks DataLink. CCBill is a
// reserved gateway (rail and PSP key both ccbill) that owns the card vault and
// the rebill schedule; OpenRails never sees card data. A PSP's account is
// client_accnum ("999999") with a configured subaccounts list (each optionally
// holding a FlexForm salt under secrets["salt.<subacc>"], with one marked
// default_subaccount) and an optional account-level (All) DataLink
// username/password pair, which enables merchant-initiated cancels and the
// provider pull. DataLink refuses an export
// range over 24 hours, so every export is read a day at a time, and answers a
// live account once every 60 minutes: a live client takes the account's slot
// (Pacing, kept in the abuse state) before each request or fails with
// PacedError, which callers treat as "not yet"; test mode is not paced. The
// subscription-management actions are not DataLink exports: a credential
// probe is a status read of a synthetic subscription id no account holds:
// CCBill validates account setup and login before evaluating subscriptionId,
// answering -2, -3, or -4 only to a login it authenticated and -1 to one it
// refused, so it never takes the slot. CCBill locks a login out for an hour
// after three failed ones (-12), so two refused probes of a login (account and
// username) hold its probes an hour, across merchants and money classes
// (psp_probe_limited); no answer, a 5xx or a -7 counts nothing. Whether -2,
// -3, or -4 binds the login to the account is unconfirmed; one current PSP
// holding an account bounds what a probe can claim.
//
// CCBill documents the shape of its times but not their zone. DataLink rows,
// webhook timestamps and subscription-management dates are read as UTC
// (ParseTime); a date-only field (a REBILL or EXPIRE row's timestamp, a
// rebill, renewal or expiry date) is a day, and a paid-through date runs to
// its end (DayEnd). DataLink's startTime and endTime are sent in MST. A
// renewal callback's cycle runs from its renewalDate to its nextRenewalDate;
// without a renewalDate the charge's UTC day may be a day either side of
// CCBill's own, so a cycle a day off its price's is that price's, due a
// cycle before the next date but never after the charge's UTC day. Its next
// date moved a cycle on re-anchors the accepted terms; a cycle of another
// length raises life.schedule.off_cadence (observed.checkCadence).
//
// Sales: a price links a FlexForm (flex_id, recurring_billing_option_id)
// whose pricing must equal the catalog's; renewals are checked within 2%. A
// FlexForm sells subscriptions only. Paying an invoice on CCBill redirects to a
// signed FlexForm carrying the attempt as reservationId and the customer's
// verified email and username (else 400 customer_email_required). Only the
// NewSaleSuccess webhook naming the attempt completes the invoice; a sale the
// invoice no longer takes is booked for refund (life.invoice.late_payment,
// consistency.ledger.unbooked) or refused (ccbill_sale_unhonored); a sale no
// attempt issued is refused (ccbill_new_subscription_unsupported). Upgrades
// redirect with originalSubscriptionId and apply on UpgradeSuccess; there are
// no downgrades and no resume after a cancel.
//
// Webhooks have no HMAC: a delivery is admitted from CCBill's published
// ranges (internal/shared/iputil), or from the deployment's sandbox allowlist
// for a sandbox account only, and its clientAccnum/clientSubacc must match the
// PSP. eventType comes from the query and must agree with the body. A merchant
// with no armed CCBill PSP answers 5xx so CCBill redelivers. Webhooks mirror
// the subscription through the lifecycle machine: BillingDateChange never
// moves the paid period, UserReactivation resumes only inside one
// (life.ccbill.reactivation_unapplied), and a roster absence is not evidence.
// A pull reads CCBill the same way: a CANCELLATION row, or a status read
// answering 1, only stops rebilling and keeps the paid period, through
// CCBill's expire date when that is later; an EXPIRE row ends it.
// Subscription ids match with leading zeros ignored; the first CCBill read
// rewrites the stored id to CCBill's spelling. Transaction ids are kept as
// numbers (TransactionID): callbacks pad them with a zero, DataLink does not.
//
// DataLink's refundTransaction refunds a subscription's initial transaction
// (the amount sent, never more) and cancels and expires the subscription; it
// names no transaction. OpenRails refunds through it only a subscription's
// one charge, whole: a sale held for refund (its payment names the
// subscription, SaleSubscriptionKey) or a staff refund of a one-charge
// subscription. Any other is ErrRefundUnsupported (400 refund_unsupported),
// refunded in CCBill's admin. The refund is a durable intent (refund, rail=ccbill):
// a status read must show the one sale (no rebill, refund, void or
// chargeback), then refundTransaction, then a status read confirms the refund
// and cancel. Only 1 is success and only a documented refusal code a refusal;
// -7, any other answer or a timeout is decided by a status read, never
// resent, and an operator may release or confirm it. A refusal, or a refund
// the read never shows, raises the sale's ledger repair. CCBill's Refund
// webhook, keyed by transaction id, timestamp and amount, books every refund
// once: it completes the refund OpenRails queued (matched by subscription and
// amount when it names no recorded charge), any other follows
// provider_refund_access, and either clears the sale's repair; a refund CCBill
// shows that no notice books within a day raises it. Cancels are durable
// intents running DataLink cancelSubscription after a status read. An imported charge with no
// amount is recorded by the pull when it reads that rebill, else raises
// life.import.transaction_unverified.
package ccbill
