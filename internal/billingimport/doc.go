// Package billingimport lands a host's book (billing.DeclaredBilling, POST
// /v1/merchant/billing-import, Client.ImportBilling) and a roster import's
// linked records: what a provider cannot state. A book is a delta keyed by
// source ids, posted as often as the host likes; import_records keeps each
// source id's outcome and what it landed as.
//
// A book writes local state only, in one merchant-scoped transaction, and
// never money, a provider intent or a cancel. A new subscription lands
// unverified (awaiting_provider) with no start or period, its member keeping
// its product from landing (an open-ended renewal-grace window), or canceled
// as its source ended it, keeping access until a future end. A read of its
// provider settles it and stamps subscriptions.provider_read_at. A later
// book creates what is new and updates what it owns: why a subscription ended,
// the customer's feedback and the cancel's date, and an end on any unverified
// row, read or not; comps and card and customer links. It never changes a fact
// a read established: an end of a subscription a read holds live (active,
// past_due or awaiting_method) is kept for when a read ends it, the subscription
// is read again, and an import.subscription.conflict finding names it. Every
// result reason starts with a stable billing.ImportReason.
package billingimport
