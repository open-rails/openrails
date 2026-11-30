package billingimport

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/reconcile"
	"github.com/open-rails/openrails/internal/shared/apperr"
)

// attributionReads collects the provider transactions an import declares to
// be read after it: one job reads them, by PSP.
type attributionReads struct {
	merchant uuid.UUID
	now      time.Time
	ids      map[uuid.UUID][]string
	// reported are the refs' reported outcomes, placed once the book lands.
	reported []reconcile.ReportedCharge
}

func newAttributionReads(merchant uuid.UUID, now time.Time) *attributionReads {
	return &attributionReads{merchant: merchant, now: now, ids: map[uuid.UUID][]string{}}
}

// add declares one transaction, of a subscription or of the customer alone,
// and the mandate it may anchor; a pending one is read.
func (r *attributionReads) add(ctx context.Context, q *gen.Queries, psp, customer uuid.UUID, subscription, mandate *uuid.UUID, transaction string, declared *time.Time) (gen.BillingProviderChargeAttribution, error) {
	if _, err := q.InsertChargeAttribution(ctx, gen.InsertChargeAttributionParams{MerchantID: r.merchant, PspID: psp, TransactionID: transaction,
		CustomerID: customer, SubscriptionID: subscription, MandateID: mandate, DeclaredAt: declared, Now: r.now}); err != nil {
		return gen.BillingProviderChargeAttribution{}, err
	}
	row, err := q.GetChargeAttribution(ctx, gen.GetChargeAttributionParams{MerchantID: r.merchant, PspID: psp, TransactionID: transaction})
	if err == nil && row.Status == "pending" && !slices.Contains(r.ids[psp], transaction) {
		r.ids[psp] = append(r.ids[psp], transaction)
	}
	return row, err
}

// candidate declares the charge a schedule's mandate would cite once NMI
// confirms it stored the card.
func (r *attributionReads) candidate(ctx context.Context, q *gen.Queries, f reconcile.DeclaredSubscriptionFact, mandate gen.BillingMandate, transaction string) error {
	if mandate.InitialTransactionID != nil {
		return nil
	}
	sub, err := q.GetSubscriptionByPSPSubID(ctx, gen.GetSubscriptionByPSPSubIDParams{MerchantID: r.merchant, PspID: f.PspID, Rail: f.Rail, RailSubscriptionID: f.RailSubscriptionID})
	if err != nil {
		return err
	}
	_, err = r.add(ctx, q, f.PspID, f.Customer, &sub.ID, &mandate.ID, transaction, nil)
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
// its source_id (its transaction id when it has none); the rest land.
func declareTransactionRefs(ctx context.Context, q *gen.Queries, psps *pspResolver, refs []billing.DeclaredTransactionRef, asOf time.Time, reads *attributionReads, res *Result) error {
	seen := map[string]bool{}
	for _, ref := range refs {
		id := ref.TransactionID
		if ref.Customer.IsZero() || !providerTransactionID(string(models.RailNMI), id) {
			return apperr.Invalidf("transaction ref requires customer and NMI's own transaction id (digits)").WithParam("transaction_refs")
		}
		if r := ref.Reported; r != nil {
			if r.Outcome != billing.AttemptApproved && r.Outcome != billing.AttemptDeclined {
				return apperr.Invalidf("transaction ref %s: reported outcome must be approved or declined", id).WithParam("transaction_refs")
			}
			if r.At.IsZero() || r.At.After(asOf) {
				return apperr.Invalidf("transaction ref %s: reported at is required and not after as_of", id).WithParam("transaction_refs")
			}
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
		held, err := heldByAnother(ctx, q, reads.merchant, psp, ref)
		if err != nil {
			return err
		}
		if held {
			if err := refuseTransactionRef(ctx, q, reads.merchant, psp, ref, "the transaction is already another customer's", res); err != nil {
				return err
			}
			continue
		}
		sub, reason, err := refSubscription(ctx, q, reads.merchant, psp, ref)
		if err != nil {
			return err
		}
		if reason != "" {
			if err := refuseTransactionRef(ctx, q, reads.merchant, psp, ref, reason, res); err != nil {
				return err
			}
			continue
		}
		if err := db.EnsureCustomerRowQ(ctx, q, reads.merchant, ref.Customer.UUID()); err != nil {
			return err
		}
		row, err := reads.add(ctx, q, psp, ref.Customer.UUID(), sub, nil, id, nil)
		if err != nil {
			return err
		}
		if sub != nil && row.Status != "resolved" && row.SubscriptionID != nil && *row.SubscriptionID != *sub {
			if err := refuseTransactionRef(ctx, q, reads.merchant, psp, ref, "the transaction is already declared on another subscription", res); err != nil {
				return err
			}
			continue
		}
		// A ref NMI's record already resolved has no report left to confirm.
		if r := ref.Reported; r != nil && row.Status != "resolved" {
			reads.reported = append(reads.reported, reconcile.ReportedCharge{PSPID: psp, CustomerID: ref.Customer.UUID(), SubscriptionID: sub,
				TransactionID: id, Approved: r.Outcome == billing.AttemptApproved, At: r.At.UTC()})
		}
		if ref.SourceID != "" {
			res.Imported = append(res.Imported, ref.SourceID)
		}
	}
	return nil
}

// refSubscription is the subscription a ref names: the customer's NMI
// subscription on the PSP with its rail_subscription_id, nil when it names
// none; reason says why the one it names cannot hold it.
func refSubscription(ctx context.Context, q *gen.Queries, merchant, psp uuid.UUID, ref billing.DeclaredTransactionRef) (*uuid.UUID, string, error) {
	named := strings.TrimSpace(ref.RailSubscriptionID)
	if named == "" {
		return nil, "", nil
	}
	sub, err := q.GetSubscriptionByPSPSubID(ctx, gen.GetSubscriptionByPSPSubIDParams{MerchantID: merchant, PspID: psp, Rail: string(models.RailNMI), RailSubscriptionID: named})
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		return nil, "rail_subscription_id names no NMI subscription of this PSP: declare the subscription", nil
	case err != nil:
		return nil, "", err
	case sub.CustomerID != ref.Customer.UUID():
		return nil, "rail_subscription_id names another customer's subscription", nil
	}
	return &sub.ID, "", nil
}

// heldByAnother reports whether the ref's transaction is already declared
// for, or recorded as a payment of, another customer.
func heldByAnother(ctx context.Context, q *gen.Queries, merchant, psp uuid.UUID, ref billing.DeclaredTransactionRef) (bool, error) {
	declared, err := q.GetChargeAttribution(ctx, gen.GetChargeAttributionParams{MerchantID: merchant, PspID: psp, TransactionID: ref.TransactionID})
	switch {
	case err == nil:
		return declared.CustomerID != ref.Customer.UUID(), nil
	case !errors.Is(err, pgx.ErrNoRows):
		return false, err
	}
	rail := string(models.RailNMI)
	paid, err := q.GetPaymentByPSPTransactionID(ctx, gen.GetPaymentByPSPTransactionIDParams{MerchantID: merchant, PspID: &psp, Channel: string(models.ChannelRail), Rail: &rail, TransactionID: ref.TransactionID})
	switch {
	case err == nil:
		return paid.CustomerID != ref.Customer.UUID(), nil
	case errors.Is(err, pgx.ErrNoRows):
		return false, nil
	}
	return false, err
}

// refuseTransactionRef blocks one ref and keeps it as a finding.
func refuseTransactionRef(ctx context.Context, q *gen.Queries, merchant, psp uuid.UUID, ref billing.DeclaredTransactionRef, reason string, res *Result) error {
	key := cmp.Or(ref.SourceID, ref.TransactionID)
	res.Blocked = append(res.Blocked, key)
	res.Reasons[key] = reason
	evidence, _ := json.Marshal(map[string]any{"source_id": ref.SourceID, "psp_id": billing.PSPID(psp).String(), "transaction_id": ref.TransactionID,
		"customer_id": ref.Customer.String(), "reason": reason})
	action := "Transaction ref " + key + " was not declared (" + reason + "). Fix the declared customer and import it again."
	_, err := q.UpsertReconciliationFinding(ctx, gen.UpsertReconciliationFindingParams{MerchantID: merchant,
		FindingType: FindingTransactionRefRefused, SubjectKey: "transaction:" + ref.TransactionID, Severity: "high", Status: "requires_review",
		RecommendedAction: &action, Evidence: evidence})
	return err
}
