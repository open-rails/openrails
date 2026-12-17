package subscriptions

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
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/jobargs"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/subscriptionlog"
)

// StampProviderRead records that a read of its provider settled the
// subscription at readAt (subscriptions.provider_read_at): an import no
// longer changes its end. Its import record is read, an end a book recorded while the row was live fills what the
// read's end does not say, and its customer's creation never follows what
// the read recorded. Call it in the read's transaction, after its decision
// applied.
func StampProviderRead(ctx context.Context, d *db.DB, merchantID, subscriptionID uuid.UUID, readAt time.Time) error {
	return runStampProviderRead(ctx, d, merchantID, subscriptionID, readAt, true)
}

// StampUnheldProviderRead records that a provider read checked a live
// subscription whose schedule the provider never held: provider_read_at and
// evidence-based started_at are stamped without marking its unresolved
// import_record as read, keeping any import.review (unreadable:absent) open.
func StampUnheldProviderRead(ctx context.Context, d *db.DB, merchantID, subscriptionID uuid.UUID, readAt time.Time) error {
	return runStampProviderRead(ctx, d, merchantID, subscriptionID, readAt, false)
}

func runStampProviderRead(ctx context.Context, d *db.DB, merchantID, subscriptionID uuid.UUID, readAt time.Time, markImportRead bool) error {
	if d == nil {
		return errors.New("stamp provider read: database handle is required")
	}
	if d.Pool() == nil {
		return stampProviderRead(ctx, d, merchantID, subscriptionID, readAt, markImportRead)
	}
	mctx := merchant.WithID(ctx, billing.MerchantID(merchantID))
	return d.MerchantTx(mctx, func(ctx context.Context, tx pgx.Tx) error {
		return stampProviderRead(ctx, d.NewWithPgxTx(tx), merchantID, subscriptionID, readAt, markImportRead)
	})
}

func stampProviderRead(ctx context.Context, txdb *db.DB, merchantID, subscriptionID uuid.UUID, readAt time.Time, markImportRead bool) error {
	q := txdb.Gen(ctx)
	cur, err := q.GetSubscriptionByID(ctx, gen.GetSubscriptionByIDParams{MerchantID: merchantID, ID: subscriptionID})
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		return err
	}
	if cur.CustomerID != uuid.Nil {
		if _, err := q.LockCustomerForSpend(ctx, gen.LockCustomerForSpendParams{
			ID:         cur.CustomerID,
			MerchantID: merchantID,
		}); err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
	}
	cur, err = q.GetSubscriptionByIDForUpdate(ctx, gen.GetSubscriptionByIDForUpdateParams{MerchantID: merchantID, ID: subscriptionID})
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		return err
	}
	readAtUTC := readAt.UTC().Truncate(time.Microsecond)
	if cur.ProviderReadAt != nil && cur.ProviderReadAt.UTC().Truncate(time.Microsecond).After(readAtUTC) {
		return nil
	}
	reprojNow := readAtUTC
	if cur.Status == string(models.StatusEnded) {
		var curReason *models.EndReason
		if cur.EndReason != nil && *cur.EndReason != "" {
			r := models.EndReason(*cur.EndReason)
			curReason = &r
		}
		appended, pendingFact, err := claimAndAppendPendingImportEnd(
			ctx,
			q,
			merchantID,
			subscriptionID,
			models.SubscriptionStatus(cur.Status),
			curReason,
			cur.CanceledAt,
			cur.EndedAt,
			readAtUTC,
		)
		if err != nil {
			return err
		}
		if appended && pendingFact.EffectiveAt.After(reprojNow) {
			reprojNow = pendingFact.EffectiveAt
		}
	}
	payload := map[string]any{
		"read_at": readAtUTC,
	}
	if cur.StartedAt != nil && !cur.StartedAt.IsZero() {
		payload["started_at"] = cur.StartedAt.UTC()
	}
	if err := subscriptionlog.AppendFact(ctx, q, subscriptionlog.FactParams{
		MerchantID:     merchantID,
		SubscriptionID: subscriptionID,
		FactType:       subscriptionlog.FactProviderReadSettled,
		EffectiveAt:    readAtUTC,
		ObservedAt:     readAtUTC,
		DedupeKey:      fmt.Sprintf("provider_read:%s:%s", subscriptionID, readAtUTC.Format(time.RFC3339Nano)),
		Source:         "provider",
		Payload:        payload,
	}); err != nil {
		return fmt.Errorf("append provider_read_settled fact for %s: %w", subscriptionID, err)
	}
	results, err := subscriptionlog.ReprojectInTx(
		ctx,
		txdb,
		merchantID,
		[]uuid.UUID{subscriptionID},
		reprojNow,
		subscriptionlog.WithSkipActions(),
		subscriptionlog.WithSkipVerification(),
	)
	if err != nil {
		return err
	}
	status := cur.Status
	if len(results) > 0 {
		row := results[0].Row
		status = row.Status
		lifecycleChanged := results[0].Changed && (row.Status != cur.Status ||
			row.CancelAtPeriodEnd != cur.CancelAtPeriodEnd ||
			!sameTimePtrMicro(row.CurrentPeriodEndsAt, cur.CurrentPeriodEndsAt) ||
			!sameTimePtrMicro(row.CanceledAt, cur.CanceledAt) ||
			!sameTimePtrMicro(row.EndedAt, cur.EndedAt))
		if lifecycleChanged && cur.CustomerID != uuid.Nil {
			if err := jobargs.QueueCustomerConverge(ctx, txdb, billing.MerchantID(merchantID), cur.CustomerID); err != nil {
				return fmt.Errorf("stamp provider read: queue customer converge %s: %w", subscriptionID, err)
			}
			beforeLive := models.SubscriptionStatus(cur.Status).Live() && !cur.CancelAtPeriodEnd
			afterStopped := row.Status == string(models.StatusEnded) || row.CancelAtPeriodEnd
			if beforeLive && afterStopped {
				if err := jobargs.QueueCustomerConvergeEmailSharers(ctx, txdb, billing.MerchantID(merchantID), cur.CustomerID); err != nil {
					return fmt.Errorf("stamp provider read: queue customer converge email sharers %s: %w", subscriptionID, err)
				}
			}
		}
	}
	if markImportRead {
		if _, err := q.ReadSubscriptionImportRecords(ctx, gen.ReadSubscriptionImportRecordsParams{
			MerchantID: merchantID,
			ID:         subscriptionID,
			Status:     status,
		}); err != nil {
			return err
		}
	}
	return dateCustomer(ctx, q, merchantID, subscriptionID)
}

// dateCustomer moves the subscription's customer's creation back to its
// first record, should what the read recorded precede it.
func dateCustomer(ctx context.Context, q *gen.Queries, merchantID, subscriptionID uuid.UUID) error {
	subs, err := q.ListSubscriptionsByIDs(ctx, gen.ListSubscriptionsByIDsParams{MerchantID: merchantID, Ids: []uuid.UUID{subscriptionID}})
	if err != nil || len(subs) == 0 {
		return err
	}
	rows, err := json.Marshal([]map[string]any{{"id": subs[0].CustomerID, "created_at": nil}})
	if err != nil {
		return err
	}
	return q.DateCustomers(ctx, gen.DateCustomersParams{MerchantID: merchantID, Rows: rows})
}
