package payments

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/open-rails/openrails/internal/blocks"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/modules/payments/rails"
)

// UpsertRailCustomer links a user to a person-level remote customer object on
// the PSP pinned on ctx.
func UpsertRailCustomer(ctx context.Context, database *db.DB, userID, rail, customerID string) error {
	if database == nil {
		return fmt.Errorf("rail customer database not initialized")
	}
	userID = strings.TrimSpace(userID)
	rail = strings.TrimSpace(rail)
	customerID = strings.TrimSpace(customerID)
	if userID == "" || rail == "" || customerID == "" {
		return fmt.Errorf("invalid rail customer args")
	}
	// Only rails with a person-level remote customer object (Stripe cus_*)
	// get a psp_customers row. NMI vaults are per-card, CCBill keys on
	// subscription_id, Solana on the wallet; their handles live on
	// payment_methods and subscriptions.
	if !railHasRemoteCustomer(rail) {
		return nil
	}
	// The mapping is per PSP: an unresolved PSP would overwrite a sibling
	// account's mapping.
	pspID, err := db.RequirePSPID(ctx)
	if err != nil {
		return fmt.Errorf("upsert rail customer %s/%s: %w", rail, customerID, err)
	}
	// The customer row the mapping references.
	customerRowID, err := db.EnsureCustomerID(ctx, database.Qx(ctx), uuid.Nil, userID)
	if err != nil {
		return err
	}
	return LinkPSPCustomer(ctx, database, customerRowID, pspID, customerID, time.Now().UTC()) //openrails:clock audit timestamp
}

// LinkPSPCustomer links a PSP's remote customer to a customer, replacing the
// one it mapped there, and releases the orphans waiting for it, in one
// transaction (a savepoint within the caller's). Two links of one pair at
// once both succeed: the insert waits out the other's and claims nothing. A
// remote customer another customer holds is ErrPSPCustomerTaken.
func LinkPSPCustomer(ctx context.Context, database *db.DB, customerID, pspID uuid.UUID, remoteRef string, at time.Time) error {
	mid, err := merchant.Require(ctx)
	if err != nil {
		return err
	}
	return database.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		q := database.NewWithPgxTx(tx).Gen(ctx)
		claimed, err := q.ClaimPSPCustomer(ctx, gen.ClaimPSPCustomerParams{MerchantID: mid.UUID(), CustomerID: customerID, PspID: pspID, RemoteCustomerRef: remoteRef, At: at})
		if err != nil {
			return err
		}
		if claimed == 0 {
			// A statement of its own: it sees the link a concurrent insert
			// committed while the claim waited.
			_, err := q.RelinkPSPCustomer(ctx, gen.RelinkPSPCustomerParams{MerchantID: mid.UUID(), CustomerID: customerID, PspID: pspID, RemoteCustomerRef: remoteRef, At: at})
			if err == nil {
				_, err = q.GetPSPCustomerRef(ctx, gen.GetPSPCustomerRefParams{MerchantID: mid.UUID(), CustomerID: customerID, PspID: pspID})
			}
			if errors.Is(err, pgx.ErrNoRows) || db.IsUniqueViolation(err) {
				return fmt.Errorf("link %s: %w", remoteRef, ErrPSPCustomerTaken)
			}
			if err != nil {
				return err
			}
		}
		return blocks.ReleaseOrphans(ctx, q, mid.UUID(), blocks.CustomerUnlinked(pspID, remoteRef))
	})
}

// ErrPSPCustomerTaken is a remote customer another customer holds at the PSP.
var ErrPSPCustomerTaken = errors.New("the PSP's customer object is linked to another customer")

// ClaimPSPCustomer is LinkPSPCustomer insert-if-absent: it links nothing when
// the customer already maps a customer object on the PSP or another customer
// holds remoteRef, and reports whether it linked. database must be
// transaction-scoped.
func ClaimPSPCustomer(ctx context.Context, database *db.DB, customerID, pspID uuid.UUID, remoteRef string, at time.Time) (bool, error) {
	mid, err := merchant.Require(ctx)
	if err != nil {
		return false, err
	}
	claimed, err := database.Gen(ctx).ClaimPSPCustomer(ctx, gen.ClaimPSPCustomerParams{MerchantID: mid.UUID(), CustomerID: customerID, PspID: pspID, RemoteCustomerRef: remoteRef, At: at})
	if err != nil || claimed == 0 {
		return false, err
	}
	err = blocks.ReleaseOrphans(ctx, database.Gen(ctx), mid.UUID(), blocks.CustomerUnlinked(pspID, remoteRef))
	return err == nil, err
}

// railHasRemoteCustomer reports whether a rail has a card-independent remote
// customer object worth a psp_customers row.
func railHasRemoteCustomer(rail string) bool {
	return rails.HasRemoteCustomer(models.Rail(rail))
}

// GetRailCustomerID resolves a customer's most recent remote customer ref on
// rail (portal/collection read without a pinned PSP).
func GetRailCustomerID(ctx context.Context, database *db.DB, userID, rail string) (string, error) {
	if database == nil {
		return "", fmt.Errorf("rail customer database not initialized")
	}
	userID = strings.TrimSpace(userID)
	rail = strings.TrimSpace(rail)
	if userID == "" || rail == "" {
		return "", fmt.Errorf("invalid rail customer args")
	}
	tsid, err := db.ResolveCustomerID(userID)
	if err != nil {
		return "", err
	}
	tid, err := merchant.Require(ctx)
	if err != nil {
		return "", err
	}
	// Rail-scoped, not PSP-scoped: this is the portal/collection read, whose
	// callers legitimately hold no PSP. The query orders by recency so two
	// accounts on one rail resolve deterministically instead of arbitrarily.
	return database.Gen(ctx).GetPSPCustomerRefForRail(ctx, gen.GetPSPCustomerRefForRailParams{
		MerchantID: tid.UUID(), CustomerID: tsid, Rail: rail,
	})
}

// GetRailAccountIDForPSP returns the exact PSP-owned remote customer id for a
// payable merchant subject on the PSP pinned on ctx: what a charge on that
// account names, and what webhook repair paths use when an event omits the
// former customer id but the local payment-method evidence still identifies
// the subject.
func GetRailAccountIDForPSP(ctx context.Context, database *db.DB, customerID uuid.UUID, rail string) (string, error) {
	if database == nil {
		return "", fmt.Errorf("rail customer database not initialized")
	}
	rail = strings.TrimSpace(rail)
	if customerID == uuid.Nil || rail == "" {
		return "", fmt.Errorf("invalid rail customer args")
	}
	pspID, err := db.RequirePSPID(ctx)
	if err != nil {
		return "", fmt.Errorf("resolve rail customer %s for PSP: %w", rail, err)
	}
	merchantID, err := merchant.Require(ctx)
	if err != nil {
		return "", err
	}
	return database.Gen(ctx).GetPSPCustomerRef(ctx, gen.GetPSPCustomerRefParams{
		MerchantID: merchantID.UUID(), CustomerID: customerID, PspID: pspID,
	})
}

// GetUserIDByRailCustomerID resolves the platform user from a rail customer
// id, for webhooks that carry the customer id but no user_id metadata. A remote
// customer id is unique only within the account that minted it, so the lookup
// is scoped to the PSP the webhook plane pinned on ctx.
func GetUserIDByRailCustomerID(ctx context.Context, database *db.DB, rail, customerID string) (string, error) {
	if database == nil {
		return "", fmt.Errorf("rail customer database not initialized")
	}
	rail = strings.TrimSpace(rail)
	customerID = strings.TrimSpace(customerID)
	if rail == "" || customerID == "" {
		return "", fmt.Errorf("invalid rail customer args")
	}
	pspID, err := db.RequirePSPID(ctx)
	if err != nil {
		return "", fmt.Errorf("reverse rail customer %s/%s: %w", rail, customerID, err)
	}
	tid, err := merchant.Require(ctx)
	if err != nil {
		return "", err
	}
	return database.Gen(ctx).GetPSPCustomerByRef(ctx, gen.GetPSPCustomerByRefParams{
		MerchantID: tid.UUID(), PspID: pspID, RemoteCustomerRef: customerID,
	})
}
