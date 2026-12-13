//go:build integration

package reconcile

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/incidents"
	"github.com/open-rails/openrails/internal/merchant"
)

func TestUnknownOrchestrationPropagatesRaiseErrors(t *testing.T) {
	now := time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC)
	ctx, database, rawPool, schema, mid := setupMirrorTestDB(t)
	pspID := uuid.New()
	custID := uuid.New()
	subID := uuid.New()

	mctx := merchant.WithID(ctx, mid)
	require.NoError(t, database.RunInMerchantConn(mctx, func(ctx context.Context) error {
		return database.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
			if _, err := tx.Exec(ctx, `INSERT INTO `+schema+`.psps (merchant_id, id, key, rail, account_id, environment) VALUES ($1, $2, 'nmi-1', 'nmi', 'gw-1', 'test')`, mid.UUID(), pspID); err != nil {
				return err
			}
			if _, err := tx.Exec(ctx, `INSERT INTO `+schema+`.customers (merchant_id, id) VALUES ($1, $2)`, mid.UUID(), custID); err != nil {
				return err
			}
			return nil
		})
	}))

	canceledCtx, cancel := context.WithCancel(mctx)
	cancel()

	sub := &models.Subscription{
		ID:                 subID,
		MerchantID:         mid.UUID(),
		CustomerID:         custID,
		PspID:              pspID,
		Rail:               models.RailNMI,
		RailSubscriptionID: "sched_prop_1",
	}
	rev := RemoteTransaction{
		TransactionID: "txn_rev_prop",
		Type:          TransactionTypeRefund,
		Success:       true,
		Amount:        "-10.00",
		Currency:      "USD",
		OccurredAt:    now,
	}

	err := recordUnlinkedReversalFinding(canceledCtx, database.Gen(canceledCtx), sub, rev, "original_sale_not_found")
	require.Error(t, err, "recordUnlinkedReversalFinding must return incidents.Raise errors")

	err = recordEvidenceStaleFinding(canceledCtx, database.Gen(canceledCtx), mid, ProviderNMI, subID.String(), "stale_end")
	require.Error(t, err, "recordEvidenceStaleFinding must return incidents.Raise errors")

	// BackfillSubscriptionPayments with canceled context must NOT fabricate pull.bill.unresolved.
	sale := RemoteTransaction{
		TransactionID: "txn_canceled_sale",
		Type:          TransactionTypeSale,
		Success:       true,
		Amount:        "10.00",
		Currency:      "USD",
		OccurredAt:    now,
	}
	_, berr := BackfillSubscriptionPayments(canceledCtx, database, sub, []RemoteTransaction{sale}, now, HistoryLookback)
	require.Error(t, berr)
	var unresolved *UnresolvedReceiptError
	require.False(t, errors.As(berr, &unresolved), "context cancellation must not be wrapped into UnresolvedReceiptError")

	var unresolvedCount int
	require.NoError(t, rawPool.QueryRow(t.Context(),
		`SELECT count(*) FROM `+schema+`.incidents WHERE merchant_id = $1 AND type = $2`,
		mid.UUID(), incidents.PullBillUnresolved).Scan(&unresolvedCount))
	require.Zero(t, unresolvedCount)
}
