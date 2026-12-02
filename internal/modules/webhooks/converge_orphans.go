package webhooks

import (
	"context"
	"encoding/json"
	"maps"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/open-rails/openrails/internal/blocks"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/findings"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/modules/catalog/providerobjects"
	"github.com/open-rails/openrails/internal/modules/payments/rails"
)

// unplaced is a live provider subscription converge cannot land, and what it
// bills.
type unplaced struct {
	psp  uuid.UUID
	rail string
	// ref is the provider subscription; price and customer what it bills.
	ref, price, customer string
	// unheld: no row holds it, so the PSP's import may hold it instead.
	unheld bool
	facts  map[string]any
}

func (u unplaced) subject() string {
	return blocks.OrphanSubject(blocks.OrphanSubscription, rails.SubscriptionKey(u.rail, u.ref))
}

func (u unplaced) evidence() map[string]any {
	out := maps.Clone(u.facts)
	if out == nil {
		out = map[string]any{}
	}
	out["subscription"], out["price"], out["customer"] = u.ref, u.price, u.customer
	return out
}

// keep keeps a live provider subscription converge cannot land as an orphan
// of cause; its finding alerts once per episode. The job completes: the
// record waits for its cause, whose fix converges it again. One the PSP's
// import holds is the import's until its Apply, failure or deletion hands it
// over, so its orphan records leave. A cause fixed meanwhile, or an import
// landing it meanwhile, is blocks.ErrCauseFixed: converge runs again.
func (u unplaced) keep(ctx context.Context, database *db.DB, cause blocks.Cause) error {
	mid, err := merchant.Require(ctx)
	if err != nil {
		return err
	}
	held := false
	err = database.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		q := gen.New(tx)
		if u.unheld {
			key := rails.SubscriptionKey(u.rail, u.ref)
			if known, err := q.ProviderSubscriptionKnown(ctx, gen.ProviderSubscriptionKnownParams{MerchantID: mid.UUID(), PspID: u.psp, Ref: key}); err != nil {
				return err
			} else if known {
				return blocks.ErrCauseFixed
			}
			if held, err = blocks.ImportHolds(ctx, q, mid.UUID(), u.psp, u.ref); err != nil || held {
				if err != nil {
					return err
				}
				return forgetIn(ctx, q, mid.UUID(), u.psp, u.subject())
			}
		}
		severity := ""
		if cause.Kind() == blocks.KindPriceUnmapped {
			severity = findings.SeverityHigh
		}
		return blocks.Keep(ctx, q, mid.UUID(), blocks.Orphan{Cause: cause, Kind: blocks.OrphanSubscription, Ref: rails.SubscriptionKey(u.rail, u.ref),
			Rail: u.rail, Facts: u.evidence(), Severity: severity})
	})
	if err != nil {
		return err
	}
	log := database.Log.With("rail", u.rail, "subscription_reference", u.ref, "cause", cause)
	if held {
		log.InfoContext(ctx, "converge: the PSP's import holds a subscription it cannot land; the import's review lists it")
		return nil
	}
	log.WarnContext(ctx, "converge: a live provider subscription it cannot land waits on its cause")
	return nil
}

// unattributed raises life.subscription.unattributed for an unheld
// subscription naming no plan or no customer (reason), or clears it while
// the PSP's import holds the subscription.
func (u unplaced) unattributed(ctx context.Context, database *db.DB, reason string) error {
	mid, err := merchant.Require(ctx)
	if err != nil {
		return err
	}
	evidence := u.evidence()
	evidence["reason"] = reason
	raw, err := json.Marshal(evidence)
	if err != nil {
		return err
	}
	return database.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		q := gen.New(tx)
		if held, err := blocks.ImportHolds(ctx, q, mid.UUID(), u.psp, u.ref); err != nil || held {
			if err != nil {
				return err
			}
			return forgetIn(ctx, q, mid.UUID(), u.psp, u.subject())
		}
		action := "These provider subscriptions name no plan or no customer, so nothing maps or links them: give each a plan and a customer at the provider (its next event lands it), or cancel it there."
		row, err := findings.Raise(ctx, q, findings.Observation{MerchantID: mid.UUID(), FindingType: blocks.FindingUnattributed, CauseKey: reason,
			SubjectKey: u.subject(), Status: findings.StatusRequiresReview, RecommendedAction: &action, Evidence: raw, PspID: &u.psp})
		if err != nil {
			return err
		}
		// One record per subscription: it leaves the orphan findings.
		_, err = blocks.ClearOrphan(ctx, q, mid.UUID(), u.psp, u.subject(), row.ID)
		return err
	})
}

// forget clears a provider subscription from the findings that held it
// unplaced: converge holds it now, or the provider ended it.
func forget(ctx context.Context, database *db.DB, rail, ref string) error {
	mid, err := merchant.Require(ctx)
	if err != nil {
		return err
	}
	psp, err := db.RequirePSPID(ctx)
	if err != nil {
		return err
	}
	subject := blocks.OrphanSubject(blocks.OrphanSubscription, rails.SubscriptionKey(rail, ref))
	return database.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		return forgetIn(ctx, gen.New(tx), mid.UUID(), psp, subject)
	})
}

func forgetIn(ctx context.Context, q *gen.Queries, mid, psp uuid.UUID, subject string) error {
	_, err := blocks.ClearOrphan(ctx, q, mid, psp, subject, uuid.Nil)
	return err
}

// heldByImport reports whether the PSP's import holds an unheld provider
// subscription, in a transaction that clears its unplaced records when it
// does: a hand-off in flight is waited for, so its records are not cleared
// after it keeps them.
func heldByImport(ctx context.Context, database *db.DB, psp uuid.UUID, rail, ref string) (bool, error) {
	mid, err := merchant.Require(ctx)
	if err != nil {
		return false, err
	}
	held := false
	err = database.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		q := gen.New(tx)
		if held, err = blocks.ImportHolds(ctx, q, mid.UUID(), psp, ref); err != nil || !held {
			return err
		}
		return forgetIn(ctx, q, mid.UUID(), psp, blocks.OrphanSubject(blocks.OrphanSubscription, rails.SubscriptionKey(rail, ref)))
	})
	return held, err
}

// observePrice records the provider price an unmapped subscription bills
// when it was never observed, so its finding's price is listed with its
// terms. stated is the copy a subscription carries (NMI), recorded when the
// provider no longer has the price.
func observePrice(ctx context.Context, objects *providerobjects.Observer, ref string, stated *providerobjects.Object) error {
	if objects == nil || objects.Merchants == nil || ref == "" {
		return nil
	}
	mid, err := merchant.Require(ctx)
	if err != nil {
		return err
	}
	pspID, err := db.RequirePSPID(ctx)
	if err != nil {
		return err
	}
	scope, found, err := objects.Merchants.PSPScopeByID(ctx, mid, pspID)
	if err != nil || !found {
		return err
	}
	if obj, err := objects.Get(ctx, scope, providerobjects.Price, ref); err != nil || obj != nil {
		return err
	}
	_, err = objects.ObserveByID(ctx, scope, providerobjects.Price, ref, stated, providerobjects.ViaRead)
	return err
}
