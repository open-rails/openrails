package billingimport

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/findings"
	"github.com/open-rails/openrails/internal/reconcile"
	"github.com/open-rails/openrails/internal/shared/apperr"
)

// attributionReads collects the provider transactions an import declares to
// be read after it: one job reads them, by PSP.
type attributionReads struct {
	merchant uuid.UUID
	now      time.Time
	ids      map[uuid.UUID][]string
	read     map[uuid.UUID]map[string]bool
}

func newAttributionReads(merchant uuid.UUID, now time.Time) *attributionReads {
	return &attributionReads{merchant: merchant, now: now, ids: map[uuid.UUID][]string{}, read: map[uuid.UUID]map[string]bool{}}
}

// pending reads a pending declaration once.
func (r *attributionReads) pending(row gen.BillingProviderChargeAttribution) {
	if row.Status != "pending" || r.read[row.PspID][row.TransactionID] {
		return
	}
	if r.read[row.PspID] == nil {
		r.read[row.PspID] = map[string]bool{}
	}
	r.read[row.PspID][row.TransactionID] = true
	r.ids[row.PspID] = append(r.ids[row.PspID], row.TransactionID)
}

// add declares one transaction, of a subscription or of the customer alone,
// and the mandate it may anchor; a pending one is read.
func (r *attributionReads) add(ctx context.Context, q *gen.Queries, psp, customer uuid.UUID, subscription, mandate *uuid.UUID, transaction string, declared *time.Time) (gen.BillingProviderChargeAttribution, error) {
	if _, err := q.InsertChargeAttribution(ctx, gen.InsertChargeAttributionParams{MerchantID: r.merchant, PspID: psp, TransactionID: transaction,
		CustomerID: customer, SubscriptionID: subscription, MandateID: mandate, DeclaredAt: declared, Now: r.now}); err != nil {
		return gen.BillingProviderChargeAttribution{}, err
	}
	row, err := q.GetChargeAttribution(ctx, gen.GetChargeAttributionParams{MerchantID: r.merchant, PspID: psp, TransactionID: transaction})
	if err == nil {
		r.pending(row)
	}
	return row, err
}

// candidate declares the charge a schedule's mandate would cite once NMI
// confirms it stored the card.
func (r *attributionReads) candidate(ctx context.Context, q *gen.Queries, f reconcile.DeclaredSubscriptionFact, sub gen.BillingSubscription, mandate gen.BillingMandate, transaction string) error {
	if mandate.InitialTransactionID != nil {
		return nil
	}
	_, err := r.add(ctx, q, f.PspID, f.Customer, &sub.ID, &mandate.ID, transaction, nil)
	return err
}

// attributed declares the book's approved charges without an amount, each
// of the subscription the book attaches it to: read from the provider after
// the import, whose record wins where it names another.
func (r *attributionReads) attributed(ctx context.Context, q *gen.Queries, facts []reconcile.DeclaredSubscriptionFact, charges []DeclaredTransaction) error {
	byRail := map[string]reconcile.DeclaredSubscriptionFact{}
	for _, f := range facts {
		byRail[f.RailSubscriptionID] = f
	}
	for _, t := range charges {
		f := byRail[t.RailSubscriptionID]
		sub, err := q.GetSubscriptionByPSPSubID(ctx, gen.GetSubscriptionByPSPSubIDParams{MerchantID: r.merchant, PspID: f.PspID, Rail: f.Rail, RailSubscriptionID: f.RailSubscriptionID})
		if errors.Is(err, pgx.ErrNoRows) {
			if err := reconcile.RecordUnverifiedTransaction(ctx, q, r.merchant, f.PspID, t.TransactionID, nil, "its subscription was not imported"); err != nil {
				return err
			}
			continue
		}
		if err != nil {
			return err
		}
		rail := sub.Rail
		if _, err := q.GetPaymentByPSPTransactionID(ctx, gen.GetPaymentByPSPTransactionIDParams{MerchantID: r.merchant, PspID: &sub.PspID,
			Channel: string(models.ChannelRail), Rail: &rail, TransactionID: t.TransactionID}); err == nil {
			continue // already recorded
		} else if !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
		var declared *time.Time
		if !t.OccurredAt.IsZero() {
			at := t.OccurredAt.UTC()
			declared = &at
		}
		row, err := r.add(ctx, q, sub.PspID, sub.CustomerID, &sub.ID, nil, t.TransactionID, declared)
		if err != nil {
			return err
		}
		if row.SubscriptionID == nil || *row.SubscriptionID != sub.ID {
			if err := reconcile.RecordUnverifiedTransaction(ctx, q, r.merchant, sub.PspID, t.TransactionID, &sub.ID, "the transaction is already attributed to another subscription"); err != nil {
				return err
			}
		}
	}
	return nil
}

func (r *attributionReads) declared() []reconcile.DeclaredAttributions {
	out := make([]reconcile.DeclaredAttributions, 0, len(r.ids))
	for _, psp := range slices.SortedFunc(maps.Keys(r.ids), func(a, b uuid.UUID) int { return strings.Compare(a.String(), b.String()) }) {
		out = append(out, reconcile.DeclaredAttributions{PSPID: psp, TransactionIDs: r.ids[psp]})
	}
	return out
}

// FindingTransactionRefRefused is a book's transaction ref OpenRails did
// not declare: another customer's transaction.
const FindingTransactionRefRefused = "life.import.transaction_ref_refused"

// declareTransactionRefs declares the book's transactions known only by id:
// each of the subscription the ref names, else the customer's, until NMI's
// record ties it to a schedule. A ref of another customer's transaction, or
// naming a subscription that is not the customer's, is refused alone, under
// its source_id (its transaction id when it has none); the rest land. Each
// ref is decided on what the book's other refs do not change, so what they
// read is read once for all of them and what they declare is written at once.
func declareTransactionRefs(ctx context.Context, q *gen.Queries, psps *pspResolver, refs []billing.DeclaredTransactionRef, reads *attributionReads, res *Result) error {
	type declared struct {
		ref billing.DeclaredTransactionRef
		psp uuid.UUID
		sub *uuid.UUID
	}
	all := make([]declared, 0, len(refs))
	seen := map[string]bool{}
	byPSP := map[uuid.UUID][]string{}
	for _, ref := range refs {
		id := ref.TransactionID
		if ref.Customer.IsZero() || !providerTransactionID(string(models.RailNMI), id) {
			return apperr.Invalidf("transaction ref requires customer and NMI's own transaction id (digits)").WithParam("transaction_refs")
		}
		psp, err := psps.resolve(ref.PSP, string(models.RailNMI), "transaction ref "+id)
		if err != nil {
			return err
		}
		if key := psp.String() + "\x1f" + id; seen[key] {
			return apperr.Invalidf("transaction ref %s is declared twice", id).WithParam("transaction_refs")
		} else {
			seen[key] = true
		}
		all = append(all, declared{ref: ref, psp: psp})
		byPSP[psp] = append(byPSP[psp], id)
	}
	if len(all) == 0 {
		return nil
	}
	known, err := refHolders(ctx, q, reads.merchant, byPSP)
	if err != nil {
		return err
	}
	keys := make([]subKey, 0, len(all))
	for _, d := range all {
		keys = append(keys, subKey{d.psp, string(models.RailNMI), strings.TrimSpace(d.ref.RailSubscriptionID)})
	}
	subs, err := subscriptionsByRef(ctx, q, reads.merchant, keys)
	if err != nil {
		return err
	}
	var accepted []declared
	for _, d := range all {
		if holder, ok := known[refKey{d.psp, d.ref.TransactionID}]; ok && holder != d.ref.Customer.UUID() {
			if err := refuseTransactionRef(ctx, q, reads.merchant, d.psp, d.ref, "the transaction is already another customer's", res); err != nil {
				return err
			}
			continue
		}
		var reason string
		if named := strings.TrimSpace(d.ref.RailSubscriptionID); named != "" {
			sub, ok := subs[subKey{d.psp, string(models.RailNMI), named}]
			switch {
			case !ok:
				reason = "rail_subscription_id names no NMI subscription of this PSP: declare the subscription"
			case sub.CustomerID != d.ref.Customer.UUID():
				reason = "rail_subscription_id names another customer's subscription"
			default:
				d.sub = &sub.ID
			}
		}
		if reason != "" {
			if err := refuseTransactionRef(ctx, q, reads.merchant, d.psp, d.ref, reason, res); err != nil {
				return err
			}
			continue
		}
		accepted = append(accepted, d)
	}
	if len(accepted) == 0 {
		return nil
	}
	customers := make([]uuid.UUID, 0, len(accepted))
	for _, d := range accepted {
		customers = append(customers, d.ref.Customer.UUID())
	}
	slices.SortFunc(customers, func(a, b uuid.UUID) int { return bytes.Compare(a[:], b[:]) })
	if err := q.EnsureCustomerRows(ctx, gen.EnsureCustomerRowsParams{MerchantID: reads.merchant, Ids: slices.Compact(customers)}); err != nil {
		return err
	}
	declaredBy := map[uuid.UUID][]declared{}
	for _, d := range accepted {
		declaredBy[d.psp] = append(declaredBy[d.psp], d)
	}
	rows := map[refKey]gen.BillingProviderChargeAttribution{}
	for _, psp := range slices.SortedFunc(maps.Keys(declaredBy), func(a, b uuid.UUID) int { return strings.Compare(a.String(), b.String()) }) {
		ds := declaredBy[psp]
		arg := gen.DeclareChargeAttributionsParams{MerchantID: reads.merchant, PspID: psp, Now: reads.now}
		for _, d := range ds {
			sub := uuid.Nil
			if d.sub != nil {
				sub = *d.sub
			}
			arg.TransactionIds = append(arg.TransactionIds, d.ref.TransactionID)
			arg.CustomerIds = append(arg.CustomerIds, d.ref.Customer.UUID())
			arg.SubscriptionIds = append(arg.SubscriptionIds, sub)
		}
		if err := q.DeclareChargeAttributions(ctx, arg); err != nil {
			return err
		}
		stored, err := q.ListChargeAttributionsByTransaction(ctx, gen.ListChargeAttributionsByTransactionParams{MerchantID: reads.merchant, PspID: psp,
			TransactionIds: arg.TransactionIds, RowLimit: int32(len(arg.TransactionIds))})
		if err != nil {
			return err
		}
		for _, row := range stored {
			rows[refKey{psp, row.TransactionID}] = row
		}
	}
	for _, d := range accepted {
		row, ok := rows[refKey{d.psp, d.ref.TransactionID}]
		if !ok {
			return fmt.Errorf("transaction ref %s: its declaration was not stored", d.ref.TransactionID)
		}
		reads.pending(row)
		if d.sub != nil && row.Status != "resolved" && row.SubscriptionID != nil && *row.SubscriptionID != *d.sub {
			if err := refuseTransactionRef(ctx, q, reads.merchant, d.psp, d.ref, "the transaction is already declared on another subscription", res); err != nil {
				return err
			}
			continue
		}
		if d.ref.SourceID != "" {
			res.Imported = append(res.Imported, d.ref.SourceID)
		}
	}
	return nil
}

// refKey is a provider id of one PSP.
type refKey struct {
	psp uuid.UUID
	id  string
}

// refHolders is the customer each of the PSPs' transactions is already
// declared for, else recorded as a payment of.
func refHolders(ctx context.Context, q *gen.Queries, merchant uuid.UUID, byPSP map[uuid.UUID][]string) (map[refKey]uuid.UUID, error) {
	out := map[refKey]uuid.UUID{}
	for psp, ids := range byPSP {
		paid, err := q.ListPaymentCustomersByPSPTransactionIDs(ctx, gen.ListPaymentCustomersByPSPTransactionIDsParams{MerchantID: merchant, PspID: psp,
			Channel: string(models.ChannelRail), Rail: string(models.RailNMI), TransactionIds: ids})
		if err != nil {
			return nil, err
		}
		for _, p := range paid {
			out[refKey{psp, p.TransactionID}] = p.CustomerID
		}
		declared, err := q.ListChargeAttributionsByTransaction(ctx, gen.ListChargeAttributionsByTransactionParams{MerchantID: merchant, PspID: psp,
			TransactionIds: ids, RowLimit: int32(len(ids))})
		if err != nil {
			return nil, err
		}
		for _, a := range declared {
			out[refKey{psp, a.TransactionID}] = a.CustomerID
		}
	}
	return out, nil
}

// subKey is a provider subscription id of one PSP's rail, as named.
type subKey struct {
	psp        uuid.UUID
	rail, name string
}

// subscriptionsByRef reads the subscriptions keys name, each by its key.
func subscriptionsByRef(ctx context.Context, q *gen.Queries, merchant uuid.UUID, keys []subKey) (map[subKey]gen.BillingSubscription, error) {
	arg := gen.ListSubscriptionsByPSPSubIDsParams{MerchantID: merchant}
	asked := map[subKey]bool{}
	for _, k := range keys {
		if k.name == "" || asked[k] {
			continue
		}
		asked[k] = true
		arg.PspIds, arg.Rails, arg.Refs = append(arg.PspIds, k.psp), append(arg.Rails, k.rail), append(arg.Refs, k.name)
	}
	out := map[subKey]gen.BillingSubscription{}
	if len(arg.Refs) == 0 {
		return out, nil
	}
	found, err := q.ListSubscriptionsByPSPSubIDs(ctx, arg)
	if err != nil {
		return nil, err
	}
	for _, f := range found {
		out[subKey{f.AskedPspID, f.AskedRail, f.AskedRef}] = f.BillingSubscription
	}
	return out, nil
}

// refuseTransactionRef blocks one ref and keeps it as a finding.
func refuseTransactionRef(ctx context.Context, q *gen.Queries, merchant, psp uuid.UUID, ref billing.DeclaredTransactionRef, reason string, res *Result) error {
	key := cmp.Or(ref.SourceID, ref.TransactionID)
	res.Blocked = append(res.Blocked, key)
	res.Reasons[key] = reason
	evidence, _ := json.Marshal(map[string]any{"source_id": ref.SourceID, "psp_id": billing.PSPID(psp).String(), "transaction_id": ref.TransactionID,
		"customer_id": ref.Customer.String(), "reason": reason})
	action := "Transaction ref " + key + " was not declared (" + reason + "). Fix the declared customer and import it again."
	_, err := findings.Raise(ctx, q, findings.Observation{MerchantID: merchant,
		FindingType: FindingTransactionRefRefused, SubjectKey: "transaction:" + ref.TransactionID, Status: "requires_review",
		RecommendedAction: &action, Evidence: evidence})
	return err
}
