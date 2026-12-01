// Package parking keeps the live provider subscriptions converge cannot land:
// an unmapped price, a customer linked to no one, a customer already holding
// the product. A park moves no money and cancels nothing; it raises a finding
// and waits. Fixing the cause wakes converge in the fixing transaction, and the
// park closes when the subscription lands by any path (a trigger on
// billing.subscriptions), so it lands exactly once. Park and Wake take the
// same advisory lock per cause: a park committed first is seen by the wake, a
// fix committed first is seen by the park.
package parking

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/findings"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/wakejobs"
)

const (
	FindingPriceUnmapped = "catalog.price.unmapped"
	FindingUnattributed  = "life.subscription.unattributed"
)

// ErrCauseFixed is a park whose cause was fixed between converge's read and
// the park: converge runs again instead.
var ErrCauseFixed = errors.New("park: its cause was fixed meanwhile; converge again")

// Subject is a live provider subscription converge cannot land, and why.
type Subject struct {
	PSPID           uuid.UUID
	Rail            string
	SubscriptionRef string
	Reason          billing.ParkReason
	PriceRef        string
	CustomerRef     string
	// HeldBy is the subscription a product_held customer already has.
	HeldBy *uuid.UUID
	// Unheld is a subscription no row holds: it parks only while none does,
	// and the backlog rule applies. While the PSP's import owns it (pulling,
	// or staging it unlanded) it parks without a finding, so a fix still
	// wakes it.
	Unheld   bool
	Evidence map[string]any
}

func (s Subject) cause() string {
	switch s.Reason {
	case billing.ParkPriceUnmapped:
		return s.PriceRef
	case billing.ParkCustomerUnlinked:
		return s.CustomerRef
	}
	return s.SubscriptionRef
}

// Result is what Park did. ImportOwned parks raise no finding.
type Result struct {
	ImportOwned bool
}

// Park records s under its cause's lock. A cause fixed meanwhile, or an
// unheld subscription a row now holds, is ErrCauseFixed.
func Park(ctx context.Context, d *db.DB, s Subject, now time.Time) (Result, error) {
	var res Result
	mid, err := merchant.Require(ctx)
	if err != nil {
		return res, err
	}
	if s.PSPID == uuid.Nil || s.Rail == "" || s.SubscriptionRef == "" || (s.Reason == billing.ParkPriceUnmapped && s.PriceRef == "") {
		return res, fmt.Errorf("park %q: incomplete subject", s.SubscriptionRef)
	}
	if s.Evidence == nil {
		s.Evidence = map[string]any{}
	}
	s.Evidence["reason"] = s.Reason
	evidence, err := json.Marshal(s.Evidence)
	if err != nil {
		return res, err
	}
	err = d.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		res = Result{}
		q := gen.New(tx)
		if err := q.LockParkCause(ctx, gen.LockParkCauseParams{MerchantID: mid.UUID(), PspID: s.PSPID, Reason: string(s.Reason), Ref: s.cause()}); err != nil {
			return err
		}
		if fixed, err := causeFixed(ctx, q, mid.UUID(), s); err != nil {
			return err
		} else if fixed {
			return ErrCauseFixed
		}
		if s.Unheld {
			// An import's Apply landed it meanwhile: converge it as held.
			if landed, err := q.SubscriptionLanded(ctx, gen.SubscriptionLandedParams{MerchantID: mid.UUID(), PspID: s.PSPID, SubscriptionRef: s.SubscriptionRef}); err != nil {
				return err
			} else if landed {
				return ErrCauseFixed
			}
			owned, err := importOwns(ctx, q, mid.UUID(), s)
			if err != nil {
				return err
			}
			res.ImportOwned = owned
		}
		prev, err := q.GetOpenPark(ctx, gen.GetOpenParkParams{MerchantID: mid.UUID(), PspID: s.PSPID, SubscriptionRef: s.SubscriptionRef})
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
		open := err == nil
		if _, err := q.OpenPark(ctx, gen.OpenParkParams{MerchantID: mid.UUID(), PspID: s.PSPID, Rail: s.Rail, SubscriptionRef: s.SubscriptionRef,
			Reason: string(s.Reason), PriceRef: nonEmpty(s.PriceRef), CustomerRef: nonEmpty(s.CustomerRef), ImportOwned: res.ImportOwned, Evidence: evidence, At: now}); err != nil {
			return err
		}
		if open && prev.Reason == string(billing.ParkPriceUnmapped) && (s.Reason != billing.ParkPriceUnmapped || deref(prev.PriceRef) != s.PriceRef) {
			if err := clearRecord(ctx, q, mid.UUID(), FindingPriceUnmapped, s.SubscriptionRef); err != nil {
				return err
			}
			if _, err := SyncPriceFinding(ctx, q, mid.UUID(), s.PSPID, deref(prev.PriceRef), false); err != nil {
				return err
			}
		}
		if s.Reason == billing.ParkPriceUnmapped || res.ImportOwned {
			// A customer cause or a missing plan raised before is settled.
			if err := clearRecord(ctx, q, mid.UUID(), FindingUnattributed, s.SubscriptionRef); err != nil {
				return err
			}
		}
		switch {
		case s.Reason == billing.ParkPriceUnmapped:
			// The parked subscription is a record of its price's finding, while
			// the import does not own it; the price is recounted either way.
			if res.ImportOwned {
				if err := clearRecord(ctx, q, mid.UUID(), FindingPriceUnmapped, s.SubscriptionRef); err != nil {
					return err
				}
			} else if err := parkOnPrice(ctx, q, mid.UUID(), s, evidence); err != nil {
				return err
			}
			_, err := SyncPriceFinding(ctx, q, mid.UUID(), s.PSPID, s.PriceRef, false)
			return err
		case res.ImportOwned:
			return nil
		default:
			return openUnattributed(ctx, q, mid.UUID(), s, evidence)
		}
	})
	return res, err
}

// Close ends the subscription's open park, if any, and settles its finding
// (a plan-less schedule's has no park). q must be the transaction converge's
// verdict commits in.
func Close(ctx context.Context, q *gen.Queries, pspID uuid.UUID, subscriptionRef string, by billing.ParkRelease, now time.Time) error {
	mid, err := merchant.Require(ctx)
	if err != nil {
		return err
	}
	row, err := q.CloseOpenPark(ctx, gen.CloseOpenParkParams{MerchantID: mid.UUID(), PspID: pspID, SubscriptionRef: subscriptionRef, ReleasedBy: string(by), At: now})
	if errors.Is(err, pgx.ErrNoRows) {
		return clearRecord(ctx, q, mid.UUID(), FindingUnattributed, subscriptionRef)
	}
	if err != nil {
		return err
	}
	if row.Reason == string(billing.ParkPriceUnmapped) {
		if err := clearRecord(ctx, q, mid.UUID(), FindingPriceUnmapped, subscriptionRef); err != nil {
			return err
		}
		_, err = SyncPriceFinding(ctx, q, mid.UUID(), pspID, deref(row.PriceRef), false)
		return err
	}
	return clearRecord(ctx, q, mid.UUID(), FindingUnattributed, subscriptionRef)
}

// wakePage bounds one read of the parks a fix wakes.
const wakePage = 500

// Wake queues converge, in d's transaction, for every open park the fixed
// cause names: price_unmapped parks on a price or plan ref, customer_unlinked
// parks on a provider customer. The park stays open until its subscription
// lands. d must be transaction-scoped.
func Wake(ctx context.Context, d *db.DB, pspID uuid.UUID, reason billing.ParkReason, ref string) (int, error) {
	mid, err := merchant.Require(ctx)
	if err != nil {
		return 0, err
	}
	if ref == "" {
		return 0, nil
	}
	if !d.RiverProducerBound() {
		// A host tool without a job queue: the next provider event wakes it.
		d.Log.DebugContext(ctx, "park wake skipped: no River producer is bound", "psp_id", pspID, "reason", reason, "ref", ref)
		return 0, nil
	}
	q := d.Gen(ctx)
	if err := q.LockParkCause(ctx, gen.LockParkCauseParams{MerchantID: mid.UUID(), PspID: pspID, Reason: string(reason), Ref: ref}); err != nil {
		return 0, err
	}
	woken, after := 0, ""
	for {
		type park struct{ ref, rail string }
		var page []park
		switch reason {
		case billing.ParkPriceUnmapped:
			rows, err := q.ListOpenParksByPrice(ctx, gen.ListOpenParksByPriceParams{MerchantID: mid.UUID(), PspID: pspID, PriceRef: ref, After: after, RowLimit: wakePage})
			if err != nil {
				return woken, err
			}
			for _, r := range rows {
				page = append(page, park{r.SubscriptionRef, r.Rail})
			}
		case billing.ParkCustomerUnlinked:
			rows, err := q.ListOpenParksByCustomer(ctx, gen.ListOpenParksByCustomerParams{MerchantID: mid.UUID(), PspID: pspID, CustomerRef: ref, After: after, RowLimit: wakePage})
			if err != nil {
				return woken, err
			}
			for _, r := range rows {
				page = append(page, park{r.SubscriptionRef, r.Rail})
			}
		default:
			return 0, fmt.Errorf("wake: %s parks wake by hand", reason)
		}
		for _, p := range page {
			if err := wakejobs.Enqueue(ctx, wakejobs.Tx{DB: d}, wakejobs.SubscriptionConvergeArgs{MerchantID: mid.UUID(), PSPID: pspID, Rail: p.rail, SubscriptionReference: p.ref}, 0); err != nil {
				return woken, fmt.Errorf("wake park %s: %w", p.ref, err)
			}
			woken++
		}
		if len(page) < wakePage {
			return woken, nil
		}
		after = page[len(page)-1].ref
	}
}

// WakeImportOwned queues converge, in d's transaction, for every open park
// the PSP's import owns: once that import fails or is deleted, converge
// decides again who owns each, and raises the findings no import holds back.
// d must be transaction-scoped.
func WakeImportOwned(ctx context.Context, d *db.DB, pspID uuid.UUID) (int, error) {
	mid, err := merchant.Require(ctx)
	if err != nil {
		return 0, err
	}
	if !d.RiverProducerBound() {
		d.Log.WarnContext(ctx, "import-owned park wake skipped: no River producer is bound", "psp_id", pspID)
		return 0, nil
	}
	q := d.Gen(ctx)
	woken, after := 0, ""
	for {
		rows, err := q.ListOpenImportOwnedParks(ctx, gen.ListOpenImportOwnedParksParams{MerchantID: mid.UUID(), PspID: pspID, After: after, RowLimit: wakePage})
		if err != nil {
			return woken, err
		}
		for _, r := range rows {
			if err := wakejobs.Enqueue(ctx, wakejobs.Tx{DB: d}, wakejobs.SubscriptionConvergeArgs{MerchantID: mid.UUID(), PSPID: pspID, Rail: r.Rail, SubscriptionReference: r.SubscriptionRef}, 0); err != nil {
				return woken, fmt.Errorf("wake park %s: %w", r.SubscriptionRef, err)
			}
			woken++
		}
		if len(rows) < wakePage {
			return woken, nil
		}
		after = rows[len(rows)-1].SubscriptionRef
	}
}

// causeFixed re-reads the cause under its lock.
func causeFixed(ctx context.Context, q *gen.Queries, mid uuid.UUID, s Subject) (bool, error) {
	switch s.Reason {
	case billing.ParkPriceUnmapped:
		return q.ProviderRefMapped(ctx, gen.ProviderRefMappedParams{MerchantID: mid, PspID: s.PSPID, Ref: s.PriceRef})
	case billing.ParkCustomerUnlinked:
		if s.CustomerRef == "" {
			return false, nil
		}
		if s.Rail == "stripe" {
			_, err := q.GetPSPCustomerByRef(ctx, gen.GetPSPCustomerByRefParams{MerchantID: mid, PspID: s.PSPID, RemoteCustomerRef: s.CustomerRef})
			if errors.Is(err, pgx.ErrNoRows) {
				return false, nil
			}
			return err == nil, err
		}
		owners, err := q.ListVaultOwners(ctx, gen.ListVaultOwnersParams{MerchantID: mid, PspID: s.PSPID, Vault: s.CustomerRef})
		return len(owners) == 1, err
	}
	return false, nil
}

// importOwns applies the backlog rule: the PSP's latest import that has not
// failed is still pulling, or staged the subscription and has not landed it.
// With no such import, nothing owns it.
func importOwns(ctx context.Context, q *gen.Queries, mid uuid.UUID, s Subject) (bool, error) {
	row, err := q.GetParkBacklog(ctx, gen.GetParkBacklogParams{MerchantID: mid, PspID: s.PSPID, SubscriptionRef: s.SubscriptionRef})
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if row.Status == string(billing.PSPImportPulling) {
		return true, nil
	}
	switch billing.PSPImportRecordState(row.StagedState) {
	case "", billing.PSPImportLanded, billing.PSPImportAwaitingRead, billing.PSPImportRead, billing.PSPImportUnresolved:
		return false, nil
	}
	return true, nil
}

// ImportOwns is the backlog rule read outside a park.
func ImportOwns(ctx context.Context, q *gen.Queries, pspID uuid.UUID, subscriptionRef string) (bool, error) {
	mid, err := merchant.Require(ctx)
	if err != nil {
		return false, err
	}
	return importOwns(ctx, q, mid.UUID(), Subject{PSPID: pspID, SubscriptionRef: subscriptionRef})
}

// SyncPlanless keeps life.subscription.unattributed true to an unheld
// subscription that names no plan. No price can map it and no fix wakes a
// park, so nothing parks: the finding names the subscription once the PSP's
// import no longer owns it (the backlog rule), and resolves while one does.
// It returns the finding it raised.
func SyncPlanless(ctx context.Context, d *db.DB, s Subject) (*gen.BillingReconciliationFinding, error) {
	mid, err := merchant.Require(ctx)
	if err != nil {
		return nil, err
	}
	if s.PSPID == uuid.Nil || s.Rail == "" || s.SubscriptionRef == "" {
		return nil, fmt.Errorf("plan-less finding %q: incomplete subject", s.SubscriptionRef)
	}
	if s.Evidence == nil {
		s.Evidence = map[string]any{}
	}
	s.Evidence["reason"] = "plan_missing"
	evidence, err := json.Marshal(s.Evidence)
	if err != nil {
		return nil, err
	}
	var raised *gen.BillingReconciliationFinding
	err = d.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		raised = nil
		q := gen.New(tx)
		if owned, err := importOwns(ctx, q, mid.UUID(), s); err != nil || owned {
			if err != nil {
				return err
			}
			return clearRecord(ctx, q, mid.UUID(), FindingUnattributed, s.SubscriptionRef)
		}
		action := "These provider subscriptions name no plan, so no price maps them and they cannot land: give each a plan at the provider (its next event lands or parks it), or cancel it there."
		row, err := findings.Raise(ctx, q, findings.Observation{MerchantID: mid.UUID(), FindingType: FindingUnattributed, CauseKey: "plan_missing",
			SubjectKey: s.SubscriptionRef, Status: "requires_review", RecommendedAction: &action, Evidence: evidence, PspID: &s.PSPID})
		raised = &row
		return err
	})
	return raised, err
}

// SyncPriceFinding keeps catalog.price.unmapped true to one provider price:
// high while parks the import does not own name it; medium when raise (a
// webhook first observed it active and unmapped) or when it is already open;
// resolved once the price is mapped, or retired with no parks. It takes the
// price's park lock, so q must be a transaction's. It returns the finding it
// wrote.
func SyncPriceFinding(ctx context.Context, q *gen.Queries, mid, pspID uuid.UUID, ref string, raise bool) (*gen.BillingReconciliationFinding, error) {
	if ref == "" {
		return nil, nil
	}
	if err := q.LockParkCause(ctx, gen.LockParkCauseParams{MerchantID: mid, PspID: pspID, Reason: string(billing.ParkPriceUnmapped), Ref: ref}); err != nil {
		return nil, err
	}
	mapped, err := q.ProviderRefMapped(ctx, gen.ProviderRefMappedParams{MerchantID: mid, PspID: pspID, Ref: ref})
	if err != nil {
		return nil, err
	}
	if mapped {
		return nil, resolveCause(ctx, q, mid, pspID, FindingPriceUnmapped, ref)
	}
	parked, err := q.CountOpenParksByPrice(ctx, gen.CountOpenParksByPriceParams{MerchantID: mid, PspID: pspID, PriceRef: ref})
	if err != nil {
		return nil, err
	}
	retired := false
	if obj, err := q.GetProviderCatalogObject(ctx, gen.GetProviderCatalogObjectParams{MerchantID: mid, PspID: pspID, Kind: "price", Ref: ref}); err == nil {
		retired = obj.Retired
	} else if !errors.Is(err, pgx.ErrNoRows) {
		return nil, err
	}
	open := false
	if f, err := q.GetProviderFinding(ctx, gen.GetProviderFindingParams{MerchantID: mid, FindingType: FindingPriceUnmapped, PspID: pspID, CauseKey: ref}); err == nil {
		open = f.ResolvedAt == nil
	} else if !errors.Is(err, pgx.ErrNoRows) {
		return nil, err
	}
	severity, action := "medium", fmt.Sprintf("Provider price %s maps to no price: map it with a provider price, or ignore this finding if it is not ours.", ref)
	switch {
	case parked > 0:
		severity = "high"
		action = fmt.Sprintf("%d live provider subscriptions bill price %s, which maps to no price, and are parked: map it with a provider price and they land, or ignore this finding if it is not ours.", parked, ref)
	case retired:
		return nil, resolveCause(ctx, q, mid, pspID, FindingPriceUnmapped, ref)
	case !raise && !open:
		return nil, nil
	}
	evidence, err := json.Marshal(map[string]any{"price_ref": ref, "parked": parked, "retired": retired})
	if err != nil {
		return nil, err
	}
	row, err := findings.Raise(ctx, q, findings.Observation{MerchantID: mid, FindingType: FindingPriceUnmapped, CauseKey: ref, SubjectKey: priceSubject(ref),
		Status: "requires_review", Severity: severity, RecommendedAction: &action, Evidence: evidence, PspID: &pspID})
	if err != nil {
		return nil, err
	}
	return &row, nil
}

// parkOnPrice records a subscription parked on an unmapped price as a record
// of the price's finding.
func parkOnPrice(ctx context.Context, q *gen.Queries, mid uuid.UUID, s Subject, evidence []byte) error {
	action := fmt.Sprintf("Live provider subscriptions bill price %s, which maps to no price, and are parked: map it with a provider price and they land.", s.PriceRef)
	_, err := findings.Raise(ctx, q, findings.Observation{MerchantID: mid, FindingType: FindingPriceUnmapped, CauseKey: s.PriceRef, SubjectKey: s.SubscriptionRef,
		Status: "requires_review", RecommendedAction: &action, Evidence: evidence, PspID: &s.PSPID})
	return err
}

// openUnattributed records a parked subscription on its reason's finding: one
// for customers linked to no one, one for customers who hold its product.
func openUnattributed(ctx context.Context, q *gen.Queries, mid uuid.UUID, s Subject, evidence []byte) error {
	action := "These provider subscriptions bill customers linked to no customer: link each (a PSP import's link, or the customer's checkout) and the subscription lands."
	if s.Reason == billing.ParkProductHeld {
		action = "These provider subscriptions bill customers who already hold their product through another subscription: cancel one of each pair at the provider; the next event converges it."
	}
	_, err := findings.Raise(ctx, q, findings.Observation{MerchantID: mid, FindingType: FindingUnattributed, CauseKey: string(s.Reason), SubjectKey: s.SubscriptionRef,
		Status: "requires_review", RecommendedAction: &action, Evidence: evidence, PspID: &s.PSPID})
	return err
}

// priceSubject is the record an unmapped price raised with no parks names:
// the price itself.
func priceSubject(ref string) string { return "price:" + ref }

// clearRecord clears a subscription from the findings of a type that hold it.
func clearRecord(ctx context.Context, q *gen.Queries, mid uuid.UUID, findingType, subscriptionRef string) error {
	_, err := findings.Clear(ctx, q, mid, findingType, subscriptionRef)
	return err
}

// resolveCause closes the finding of a cause on a PSP with its records.
func resolveCause(ctx context.Context, q *gen.Queries, mid, pspID uuid.UUID, findingType, cause string) error {
	_, err := findings.CloseWith(ctx, q, mid, func(q *gen.Queries) ([]uuid.UUID, error) {
		return q.AutoResolveProviderFinding(ctx, gen.AutoResolveProviderFindingParams{MerchantID: mid, FindingType: findingType, PspID: pspID, CauseKey: cause})
	})
	return err
}

func nonEmpty(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}

func deref(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}
