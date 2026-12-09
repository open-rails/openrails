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
	"github.com/open-rails/openrails/internal/incidents"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/rails"
)

// UnplacedSubscription is a live provider subscription converge cannot land,
// and what it bills.
type UnplacedSubscription struct {
	PSP  uuid.UUID
	Rail string
	// Ref is the provider subscription; Price and Customer what it bills.
	Ref, Price, Customer string
	// Unheld: no row holds it, so the PSP's import may hold it instead.
	Unheld bool
	Facts  map[string]any
}

func (u UnplacedSubscription) subject() string {
	return blocks.OrphanSubject(blocks.OrphanSubscription, rails.SubscriptionKey(u.Rail, u.Ref))
}

func (u UnplacedSubscription) evidence() map[string]any {
	out := maps.Clone(u.Facts)
	if out == nil {
		out = map[string]any{}
	}
	out["subscription"], out["price"], out["customer"] = u.Ref, u.Price, u.Customer
	return out
}

// Keep keeps a live provider subscription converge cannot land as an orphan
// of cause; its finding alerts once per episode. The job completes: the
// record waits for its cause, whose fix converges it again. One the PSP's
// import holds is the import's until its Apply, failure or deletion hands it
// over, so its orphan records leave. A cause fixed meanwhile, or an import
// landing it meanwhile, is blocks.ErrCauseFixed: converge runs again.
func (u UnplacedSubscription) Keep(ctx context.Context, database *db.DB, cause blocks.Cause) error {
	mid, err := merchant.Require(ctx)
	if err != nil {
		return err
	}
	held := false
	err = database.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		q := gen.New(tx)
		if u.Unheld {
			key := rails.SubscriptionKey(u.Rail, u.Ref)
			if known, err := q.ProviderSubscriptionKnown(ctx, gen.ProviderSubscriptionKnownParams{MerchantID: mid.UUID(), PspID: u.PSP, Ref: key}); err != nil {
				return err
			} else if known {
				return blocks.ErrCauseFixed
			}
			if held, err = blocks.ImportHolds(ctx, q, mid.UUID(), u.PSP, u.Ref); err != nil || held {
				if err != nil {
					return err
				}
				return forgetIn(ctx, q, mid.UUID(), u.PSP, u.subject())
			}
		}
		severity := ""
		if cause.Kind() == blocks.KindPriceUnmapped {
			severity = string(incidents.High)
		}
		return blocks.Keep(ctx, q, mid.UUID(), blocks.Orphan{Cause: cause, Kind: blocks.OrphanSubscription, Ref: rails.SubscriptionKey(u.Rail, u.Ref),
			Rail: u.Rail, Facts: u.evidence(), Severity: severity})
	})
	if err != nil {
		return err
	}
	log := database.Log.With("rail", u.Rail, "subscription_reference", u.Ref, "cause", cause)
	if held {
		log.InfoContext(ctx, "converge: the PSP's import holds a subscription it cannot land; the import's review lists it")
		return nil
	}
	log.WarnContext(ctx, "converge: a live provider subscription it cannot land waits on its cause")
	return nil
}

// Unattributed raises orphan.unattributed for an unheld
// subscription naming no plan or no customer (reason), or clears it while
// the PSP's import holds the subscription.
func (u UnplacedSubscription) Unattributed(ctx context.Context, database *db.DB, reason string) error {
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
		if held, err := blocks.ImportHolds(ctx, q, mid.UUID(), u.PSP, u.Ref); err != nil || held {
			if err != nil {
				return err
			}
			return forgetIn(ctx, q, mid.UUID(), u.PSP, u.subject())
		}
		action := unattributedAction(reason)
		row, err := incidents.Raise(ctx, q, incidents.Incident{Merchant: mid.UUID(), Type: blocks.Unattributed, Subject: reason,
			Action: action, Evidence: raw, PSP: &u.PSP}, incidents.Item{Key: u.subject(), Body: raw})
		if err != nil {
			return err
		}
		// One item per subscription: it leaves the orphan incidents.
		_, err = blocks.ClearOrphan(ctx, q, mid.UUID(), u.PSP, u.subject(), row.ID)
		return err
	})
}

func unattributedAction(reason string) string {
	switch reason {
	case "awaiting_host_customer":
		return "Waiting for the host application to create a customer record for this email; OpenRails will link it automatically on the next roster sync."
	case "ambiguous_email":
		return "Multiple customers match this subscription's email, so OpenRails cannot link it automatically: attach the subscription's vault to the right customer or resolve the duplicate email."
	default:
		return "These provider subscriptions name no plan or no customer, or bill several prices, so nothing maps or links them: give each one plan and a customer at the provider (its next event lands it), or cancel it there."
	}
}

// ForgetUnplacedSubscription clears a provider subscription from the findings
// that held it unplaced: converge holds it now, or the provider ended it.
func ForgetUnplacedSubscription(ctx context.Context, database *db.DB, rail, ref string) error {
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

// ForgetUnplacedInTx clears a provider subscription orphan inside an existing
// transaction.
func ForgetUnplacedInTx(ctx context.Context, q *gen.Queries, mid, psp uuid.UUID, subject string) error {
	return forgetIn(ctx, q, mid, psp, subject)
}

func forgetIn(ctx context.Context, q *gen.Queries, mid, psp uuid.UUID, subject string) error {
	_, err := blocks.ClearOrphan(ctx, q, mid, psp, subject, uuid.Nil)
	return err
}

// HeldByImport reports whether the PSP's import holds an unheld provider
// subscription, in a transaction that clears its unplaced records when it
// does: a hand-off in flight is waited for, so its records are not cleared
// after it keeps them.
func HeldByImport(ctx context.Context, database *db.DB, psp uuid.UUID, rail, ref string) (bool, error) {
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
