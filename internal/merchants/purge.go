package merchants

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/eventstore"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/shared/uuidutil"
)

// DestructiveRunKindMerchantPurge is the merchant purge's kind in the general
// billing.maintenance_runs ledger (or#859 §5.1 — the same ledger --prune
// writes, so one query answers "what did this deployment destroy, and who
// asked for it").
const DestructiveRunKindMerchantPurge = "merchant_purge"

// merchantOwnedTables are the openrails.* tables that carry the persisted
// merchant_id column, IN PURGE ORDER: children before the rows they reference.
//
// The order is load-bearing, not cosmetic. prices→products, subscriptions→prices
// and invoice_attempts→payments are all RESTRICT or NO ACTION, so the previous alphabetical-ish order aborted the
// whole purge (SQLSTATE 23001) for any merchant that owned a product with a
// price — i.e. every real one. Nothing caught it because the only test seeded a
// single entitlement row.
//
// Kept in sync with queries/merchant_lifecycle.sql + the dispatch switches
// below (#334: each table has a STATIC generated count/purge query — no runtime
// SQL assembly). existingMerchantTables preserves this order.
var merchantOwnedTables = []string{
	"notification_events", "customer_messages", "usage_deliveries",
	"payment_attempts", "rebill_cycles", "payment_method_versions", "mandates",
	"solana_pay_receipts", "solana_pay_references",
	"operation_log", "provider_intents",
	"invoice_attempts", "product_access", "stripe_fee_reads", "stripe_payout_reads", "disputes", "fraud_reports", "payments", "customer_paid_totals", "network_activity_daily", "subscriptions",
	"money_settings", "payment_methods", "psp_customers",
	// The directory's copy of the merchant's customers and the tokens it
	// pushes them with.
	"customer_contacts", "provisioning_tokens",
	// money ledger (#512 hard cut): the single-entry money_blocks/money_transactions
	// tables are gone. The append-only ledger_transfers/grants/credit_grants are immutable
	// (REVOKE DELETE) and intentionally NOT row-purged here — which is also why a
	// merchant whose grants pin payments/products cannot be purged at all; see
	// ErrPurgeBlockedByRetainedHistory. Products, prices and their owner bindings are retained
	// with the tombstoned merchant; they can only be archived. The configuration
	// history (change_log) is append-only too and stays with them.
}

// countMerchantRows dispatches to the table's generated count query.
func countMerchantRows(ctx context.Context, q *gen.Queries, table string, id uuid.UUID) (int64, error) {
	switch table {
	case "notification_events":
		return q.CountMerchantNotificationEvents(ctx, id)
	case "customer_messages":
		return q.CountMerchantCustomerMessages(ctx, id)
	case "usage_deliveries":
		return q.CountMerchantUsageDeliveries(ctx, id)
	case "payment_methods":
		return q.CountMerchantRowsPaymentMethods(ctx, id)
	case "subscriptions":
		return q.CountMerchantRowsSubscriptions(ctx, id)
	case "product_access":
		return q.CountMerchantRowsProductAccess(ctx, id)
	case "payments":
		return q.CountMerchantRowsPayments(ctx, id)
	case "disputes":
		return q.CountMerchantRowsDisputes(ctx, id)
	case "stripe_fee_reads":
		return q.CountMerchantRowsStripeFeeReads(ctx, id)
	case "stripe_payout_reads":
		return q.CountMerchantRowsStripePayoutReads(ctx, id)
	case "fraud_reports":
		return q.CountMerchantRowsFraudReports(ctx, id)
	case "network_activity_daily":
		return q.CountMerchantRowsNetworkActivity(ctx, id)
	case "customer_paid_totals":
		return q.CountMerchantRowsCustomerPaidTotals(ctx, id)
	case "payment_attempts":
		return q.CountMerchantRowsPaymentAttempts(ctx, id)
	case "rebill_cycles":
		return q.CountMerchantRowsRebillCycles(ctx, id)
	case "payment_method_versions":
		return q.CountMerchantRowsPaymentMethodVersions(ctx, id)
	case "mandates":
		return q.CountMerchantRowsMandates(ctx, id)
	case "solana_pay_receipts":
		return q.CountMerchantRowsSolanaPayReceipts(ctx, id)
	case "solana_pay_references":
		return q.CountMerchantRowsSolanaPayReferences(ctx, id)
	case "psp_customers":
		return q.CountMerchantRowsRailCustomers(ctx, id)
	case "invoice_attempts":
		return q.CountMerchantRowsInvoiceAttempts(ctx, id)
	case "operation_log":
		return q.CountMerchantRowsOperationLog(ctx, id)
	case "provider_intents":
		return q.CountMerchantRowsProviderIntents(ctx, id)
	case "money_settings":
		return q.CountMerchantRowsMoneyAccounts(ctx, id)
	case "customer_contacts":
		return q.CountMerchantRowsCustomerContacts(ctx, id)
	case "provisioning_tokens":
		return q.CountMerchantRowsProvisioningTokens(ctx, id)
	default:
		return 0, fmt.Errorf("merchants: no count query for table %q", table)
	}
}

// purgeMerchantRows dispatches to the table's generated purge query.
func purgeMerchantRows(ctx context.Context, q *gen.Queries, table string, id uuid.UUID) error {
	switch table {
	case "notification_events":
		return q.PurgeMerchantNotificationEvents(ctx, id)
	case "customer_messages":
		return q.PurgeMerchantCustomerMessages(ctx, id)
	case "usage_deliveries":
		return q.PurgeMerchantUsageDeliveries(ctx, id)
	case "payment_methods":
		return q.PurgeMerchantRowsPaymentMethods(ctx, id)
	case "subscriptions":
		return q.PurgeMerchantRowsSubscriptions(ctx, id)
	case "product_access":
		return q.PurgeMerchantRowsProductAccess(ctx, id)
	case "payments":
		return q.PurgeMerchantRowsPayments(ctx, id)
	case "disputes":
		return q.PurgeMerchantRowsDisputes(ctx, id)
	case "stripe_fee_reads":
		return q.PurgeMerchantRowsStripeFeeReads(ctx, id)
	case "stripe_payout_reads":
		return q.PurgeMerchantRowsStripePayoutReads(ctx, id)
	case "fraud_reports":
		return q.PurgeMerchantRowsFraudReports(ctx, id)
	case "network_activity_daily":
		return q.PurgeMerchantRowsNetworkActivity(ctx, id)
	case "customer_paid_totals":
		return q.PurgeMerchantRowsCustomerPaidTotals(ctx, id)
	case "payment_attempts":
		return q.PurgeMerchantRowsPaymentAttempts(ctx, id)
	case "rebill_cycles":
		return q.PurgeMerchantRowsRebillCycles(ctx, id)
	case "payment_method_versions":
		return q.PurgeMerchantRowsPaymentMethodVersions(ctx, id)
	case "mandates":
		return q.PurgeMerchantRowsMandates(ctx, id)
	case "solana_pay_receipts":
		return q.PurgeMerchantRowsSolanaPayReceipts(ctx, id)
	case "solana_pay_references":
		return q.PurgeMerchantRowsSolanaPayReferences(ctx, id)
	case "psp_customers":
		return q.PurgeMerchantRowsRailCustomers(ctx, id)
	case "invoice_attempts":
		return q.PurgeMerchantRowsInvoiceAttempts(ctx, id)
	case "operation_log":
		return q.PurgeMerchantRowsOperationLog(ctx, id)
	case "provider_intents":
		return q.PurgeMerchantRowsProviderIntents(ctx, id)
	case "money_settings":
		return q.PurgeMerchantRowsMoneyAccounts(ctx, id)
	case "customer_contacts":
		return q.PurgeMerchantRowsCustomerContacts(ctx, id)
	case "provisioning_tokens":
		return q.PurgeMerchantRowsProvisioningTokens(ctx, id)
	default:
		return fmt.Errorf("merchants: no purge query for table %q", table)
	}
}

// notCaptured builds the honest list. Some entries are quantified from the
// inventory itself so the sentence names a number the operator can check.
func notCaptured(counts map[string]int, secrets int) []string {
	out := []string{
		"ROW DATA. This inventory holds counts, not rows. Not one customer, subscription, " +
			"payment, entitlement, price or product row is copied anywhere by taking it.",
		fmt.Sprintf("CONFIGURATION. %d Vault configuration documents are listed by name; no credential is ever read or written out. "+
			"A purge deletes them from Vault, and nothing here can recreate them; a file holding the configuration stays the operator's.", secrets),
		"CATALOG IDENTITY. Default and creator catalog IDs and owner-subject bindings are retained with the tombstoned merchant; product/price purge does not reassign or erase this ownership metadata.",
		"THE APPEND-ONLY SPINE. ledger_transfers, ledger_accounts and the bank_accounts they name, grants, credit_grants, credit_grant_events, " +
			"subscription_status_transitions and the configuration history (change_log) are not purged (the app role holds no DELETE on them) " +
			"and are not captured here either. After a purge they outlive the control-plane rows " +
			"they referenced.",
	}
	if n := counts["payment_methods"]; n > 0 {
		out = append(out, fmt.Sprintf(
			"STORED PAYMENT METHODS (%d). The purge drops the LOCAL custody mirror only. The "+
				"instruments themselves stay at the PSP and are NOT revoked — after this you no longer "+
				"know which vault tokens exist to be revoked. Only the end user deletes their own "+
				"instrument; a purge must not be used as a way to.", n))
	}
	if n := counts["provider_intents"] + counts["operation_log"]; n > 0 {
		out = append(out, fmt.Sprintf(
			"THE PROVIDER-WRITE AUDIT TRAIL (%d rows across provider_intents and the operations history, operation_log). "+
				"The record of every external write this deployment attempted for the merchant is "+
				"destroyed with it, including intents queued but never fired.", n))
	}
	out = append(out,
		"PROVIDER-SIDE STATE. Subscriptions, plans, customer vaults and webhook endpoints at "+
			"NMI / Stripe / CCBill / Solana are untouched by a purge and unreachable afterwards: "+
			"the local rows naming them are gone, so nothing remains to reconcile against.",
		"THE RESTORE PATH. There is exactly one — Postgres point-in-time recovery, with the "+
			"merchant's Vault documents restored alongside it (docs/standalone.md#backup-and-restore). "+
			"If you do not have PITR configured and tested, a purge is final.")
	return out
}

// TakePurgeInventory records what a purge of this merchant would destroy and
// returns it. Purge requires the recorded inventory, so the operator has seen
// the blast radius; the inventory itself restores nothing.
func (s *Service) TakePurgeInventory(ctx context.Context, id billing.MerchantID) (billing.MerchantPurgeInventory, error) {
	m, err := s.merchantByID(ctx, id)
	if err != nil {
		return billing.MerchantPurgeInventory{}, err
	}

	tables, err := s.existingMerchantTables(ctx)
	if err != nil {
		return billing.MerchantPurgeInventory{}, err
	}
	counts, total, err := s.countMerchantOwnedRows(ctx, id, tables)
	if err != nil {
		return billing.MerchantPurgeInventory{}, err
	}

	// Enumerate the merchant's configuration documents (never values).
	documents := []string{}
	if plan, err := s.captureSecretCleanup(ctx, id); err != nil {
		return billing.MerchantPurgeInventory{}, fmt.Errorf("merchants: purge inventory enumerate configuration: %w", err)
	} else if plan != nil {
		documents = plan.Names
	}

	inv := billing.MerchantPurgeInventory{
		MerchantID:    id,
		Name:          m.Slug,
		RowCounts:     counts,
		TotalRows:     total,
		Documents:     documents,
		NotCaptured:   notCaptured(counts, len(documents)),
		ConfirmPhrase: PurgeConfirmPhrase(m.Slug),
	}

	manifestJSON, err := json.Marshal(map[string]any{
		"kind":          "purge_inventory",
		"is_backup":     false,
		"restores":      "nothing",
		"merchant_slug": inv.Name,
		"row_counts":    inv.RowCounts,
		"total_rows":    inv.TotalRows,
		"secret_names":  inv.Documents,
		"not_captured":  inv.NotCaptured,
		"restore_path": "Postgres point-in-time recovery + the merchant's configuration from its file or Vault " +
			"(docs/standalone.md#backup-and-restore). This inventory restores nothing.",
	})
	if err != nil {
		return billing.MerchantPurgeInventory{}, fmt.Errorf("merchants: marshal purge inventory: %w", err)
	}

	if err := s.pool.MerchantTx(ctx, id, func(ctx context.Context, tx pgx.Tx) error {
		runID, err := gen.New(tx).RecordPurgeInventory(ctx, gen.RecordPurgeInventoryParams{MerchantID: id.UUID(), Manifest: manifestJSON})
		inv.ID = billing.RunID(runID)
		return err
	}); err != nil {
		return billing.MerchantPurgeInventory{}, fmt.Errorf("merchants: record purge inventory: %w", err)
	}
	return inv, nil
}

// countMerchantOwnedRows returns per-table counts and the total. Counts are
// deliberately unfiltered by deleted_at: a purge hard-deletes soft-deleted rows
// too, so they are part of the blast radius.
func (s *Service) countMerchantOwnedRows(ctx context.Context, id billing.MerchantID, tables []string) (map[string]int, int, error) {
	counts := make(map[string]int, len(tables))
	total := 0
	if err := s.pool.MerchantTx(ctx, id, func(ctx context.Context, tx pgx.Tx) error {
		q := gen.New(tx)
		for _, tbl := range tables {
			n, err := countMerchantRows(ctx, q, tbl, id.UUID())
			if err != nil {
				return fmt.Errorf("merchants: count %s: %w", tbl, err)
			}
			counts[tbl] = int(n)
			total += int(n)
		}
		return nil
	}); err != nil {
		return nil, 0, err
	}
	return counts, total, nil
}

// PurgeConfirmPhrase is the exact string PurgeMerchantParams.ConfirmPhrase must carry.
// Typing it is the point: the sentence states the true situation, so an operator
// cannot authorise a purge without asserting in their own keystrokes that no
// backup exists.
func PurgeConfirmPhrase(slug string) string {
	return fmt.Sprintf("purge merchant %s permanently, no backup exists", slug)
}

// ErrPurgeNotConfirmed: the typed confirmation was absent or wrong. Its message
// carries the true blast radius and the exact phrase required.
type ErrPurgeNotConfirmed struct {
	Slug      string
	TotalRows int
	Want      string
}

func (e *ErrPurgeNotConfirmed) Error() string {
	return fmt.Sprintf(
		"refusing to purge merchant %s: this destroys %d rows across every merchant-owned table and is NOT reversible — "+
			"the purge inventory is not a backup, and only Postgres PITR can bring the merchant back. "+
			"To proceed, take a fresh inventory and pass its ID, ConfirmPhrase=%q and ExpectRows=%d",
		e.Slug, e.TotalRows, e.Want, e.TotalRows)
}

// ErrPurgeRowCountMismatch: the typed row count disagrees with what the purge
// found. Nothing is written.
type ErrPurgeRowCountMismatch struct {
	Expected int
	Found    int
}

func (e *ErrPurgeRowCountMismatch) Error() string {
	return fmt.Sprintf("refusing to purge: ExpectRows says %d, this merchant holds %d. Take a fresh purge inventory and confirm the number it reports", e.Expected, e.Found)
}

// ErrPurgeInventoryStale: no inventory exists for the merchant's CURRENT row
// count. An inventory taken before the book changed proves the operator looked
// at a state that no longer exists.
type ErrPurgeInventoryStale struct {
	Slug      string
	TotalRows int
}

func (e *ErrPurgeInventoryStale) Error() string {
	return fmt.Sprintf(
		"refusing to purge merchant %s: no purge inventory matches its current %d rows. "+
			"Take a fresh inventory (TakePurgeInventory), read what it says is NOT captured, then purge. "+
			"The inventory is not a backup — it exists so the blast radius is seen, not so the data can come back",
		e.Slug, e.TotalRows)
}

// ErrPurgeBlockedByRetainedHistory: a row the purge tried to delete is pinned by
// a table the purge deliberately does not touch — most often the append-only
// grant log, which FK-references the payments and products it justifies.
//
// This is a refusal, not a partial purge: the whole transaction rolls back, so
// the merchant is untouched. It is the correct outcome. Removing the pin would
// mean deleting the append-only record that entitlements are derived from,
// which is not something a purge may do.
type ErrPurgeBlockedByRetainedHistory struct {
	Slug       string
	Constraint string
	Detail     string
}

func (e *ErrPurgeBlockedByRetainedHistory) Error() string {
	return fmt.Sprintf(
		"refusing to purge merchant %s: its retained history pins rows the purge would have to delete (constraint %q: %s). "+
			"NOTHING was deleted — the transaction rolled back. The append-only ledger, grant log and status-transition history are "+
			"never purged, and they reference the payments/products/prices they justify, so a merchant with real billing history "+
			"cannot be purged this way. Retire the merchant (status/archived) instead, or take the question to a real per-merchant "+
			"archive",
		e.Slug, e.Constraint, e.Detail)
}

// Purge performs the gated purge of a merchant. It is one-way.
//
// Four refusals stand in front of it, in order:
//
//   - a typed confirmation phrase naming the merchant and stating that no backup
//     exists (PurgeConfirmPhrase).
//   - a typed row count that must equal the true blast radius.
//   - the destructive-action gate: the instance kill switch and per-merchant
//     policy that hold a mass cancellation. An unwired gate denies.
//   - the purge inventory the operator read, whose recorded counts still match.
//
// One transaction then deletes the merchant-owned rows, tombstones the
// directory row, records a merchant_purge maintenance run and, when Vault holds
// the merchant's configuration, queues the job that deletes it; River retries
// that job until the merchant's subtree is empty. With an event store it also
// queues the job that deletes the merchant's usage there, retried until the
// store takes it. Purging an already purged merchant returns
// billing.ErrMerchantNotFound.
func (s *Service) Purge(ctx context.Context, id billing.MerchantID, params billing.PurgeMerchantParams) (billing.MerchantPurge, error) {
	m, err := s.merchantByID(ctx, id)
	if err != nil {
		return billing.MerchantPurge{}, err
	}

	// Resolve which merchant-owned tables actually exist BEFORE opening the tx: a
	// statement error inside a Postgres tx aborts the whole tx (SQLSTATE 25P02),
	// so we must not issue a DELETE against a missing table.
	tables, err := s.existingMerchantTables(ctx)
	if err != nil {
		return billing.MerchantPurge{}, err
	}

	// The true blast radius, measured before any confirmation is judged, so every
	// refusal below can state it.
	counts, total, err := s.countMerchantOwnedRows(ctx, id, tables)
	if err != nil {
		return billing.MerchantPurge{}, err
	}

	want := PurgeConfirmPhrase(m.Slug)
	if params.ConfirmPhrase != want {
		return billing.MerchantPurge{}, &ErrPurgeNotConfirmed{Slug: m.Slug, TotalRows: total, Want: want}
	}
	if params.ExpectRows != total {
		return billing.MerchantPurge{}, &ErrPurgeRowCountMismatch{Expected: params.ExpectRows, Found: total}
	}

	// The gate is the last read-only wall: every refusal an operator can still
	// act on states the true blast radius.
	if allowed, reason := s.destructive.AllowDestructive(ctx, id.UUID()); !allowed {
		return billing.MerchantPurge{}, fmt.Errorf("merchants: refusing to purge merchant %s: %s", m.Slug, reason)
	}

	actor := strings.TrimSpace(params.Actor)
	if actor == "" {
		return billing.MerchantPurge{}, errors.New("merchants: a purge names its actor")
	}
	cleanupPlan, err := s.captureSecretCleanup(ctx, id)
	if err != nil {
		return billing.MerchantPurge{}, err
	}
	if cleanupPlan != nil && s.jobs == nil {
		return billing.MerchantPurge{}, fmt.Errorf("merchants: refusing to purge merchant %s: no job queue for its Vault cleanup", m.Slug)
	}
	store, err := s.postUsage(ctx, id)
	if err != nil {
		return billing.MerchantPurge{}, fmt.Errorf("merchants: refusing to purge merchant %s: %w", m.Slug, err)
	}
	if store != nil && s.jobs == nil {
		return billing.MerchantPurge{}, fmt.Errorf("merchants: refusing to purge merchant %s: no job queue for its event store deletion", m.Slug)
	}
	runID := uuidutil.NewV7()
	expected := int64(total)
	note := fmt.Sprintf("merchant purge %s (%d rows) — one-way; restore path is PITR only", m.Slug, total)
	proof := map[string]any{
		"kind":       "merchant_purge",
		"is_backup":  false,
		"row_counts": counts,
		"total_rows": total,
	}
	if cleanupPlan != nil {
		proof["secret_cleanup"] = cleanupPlan
	}
	inventoryProof, err := json.Marshal(proof)
	if err != nil {
		return billing.MerchantPurge{}, fmt.Errorf("merchants: marshal purge proof: %w", err)
	}

	if err := s.pool.MerchantTx(ctx, id, func(ctx context.Context, tx pgx.Tx) error {
		if _, err := gen.New(tx).LockLiveMerchantForSecretWrite(ctx, id.UUID()); err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return billing.ErrMerchantNotFound
			}
			return err
		}
		// inventory-before-purge: an inventory for the merchant's CURRENT row
		// count. A stale one proves nothing about what is about to be destroyed.
		countsJSON, err := json.Marshal(counts)
		if err != nil {
			return fmt.Errorf("merchants: marshal current purge counts: %w", err)
		}
		txq := gen.New(tx)
		matching, err := txq.CountMatchingPurgeInventories(ctx, gen.CountMatchingPurgeInventoriesParams{
			ID: params.InventoryID.UUID(), MerchantID: id.UUID(), TotalRows: int64(total), RowCounts: countsJSON,
		})
		if err != nil {
			return fmt.Errorf("merchants: check inventory-before-purge: %w", err)
		}
		if matching == 0 {
			return &ErrPurgeInventoryStale{Slug: m.Slug, TotalRows: total}
		}

		if _, err := txq.CreateDestructiveRun(ctx, gen.CreateDestructiveRunParams{
			ID: runID, MerchantID: id.UUID(), Kind: DestructiveRunKindMerchantPurge,
			Actor: actor, Coverage: inventoryProof,
			ExpectedRows: &expected, Note: &note,
		}); err != nil {
			return fmt.Errorf("merchants: open destructive run: %w", err)
		}

		for _, tbl := range tables {
			if err := purgeMerchantRows(ctx, txq, tbl, id.UUID()); err != nil {
				return fmt.Errorf("merchants: purge %s: %w", tbl, err)
			}
		}

		// Tombstone the directory row.
		if _, err := txq.SoftDeletePlatformMerchant(ctx, id.UUID()); err != nil {
			return fmt.Errorf("merchants: tombstone merchant: %w", err)
		}

		completionCounts := make(map[string]any, len(counts)+1)
		for table, count := range counts {
			completionCounts[table] = count
		}
		completionCounts["database_purged"] = true
		affected, _ := json.Marshal(completionCounts)
		if err := txq.MarkMerchantDatabasePurged(ctx, gen.MarkMerchantDatabasePurgedParams{MerchantID: id.UUID(), ID: runID, Affected: affected}); err != nil {
			return err
		}
		// The event store's copy of the merchant's usage goes after the
		// commit; the job retries it until the store takes it.
		if store != nil {
			if _, err := s.jobs.InsertRiverJobTx(ctx, tx, UsagePurgeArgs{MerchantID: id.UUID()}, nil); err != nil {
				return err
			}
		}
		if cleanupPlan != nil {
			_, err := s.jobs.InsertRiverJobTx(ctx, tx, SecretCleanupArgs{MerchantID: id.UUID(), RunID: runID}, nil)
			return err
		}
		if _, err := txq.FinishDestructiveRun(ctx, gen.FinishDestructiveRunParams{
			MerchantID: id.UUID(), ID: runID, Status: "completed",
			Now: time.Now().UTC(), Affected: affected,
		}); err != nil {
			return fmt.Errorf("merchants: close destructive run %s: %w", runID, err)
		}
		return nil
	}); err != nil {
		var pgErr *pgconn.PgError
		if errors.As(err, &pgErr) && (pgErr.Code == "23503" || pgErr.Code == "23001") {
			return billing.MerchantPurge{}, &ErrPurgeBlockedByRetainedHistory{Slug: m.Slug, Constraint: pgErr.ConstraintName, Detail: pgErr.Detail}
		}
		return billing.MerchantPurge{}, err
	}

	if s.config != nil {
		s.config.Forget(id)
	}
	s.changed(id)
	// The event store forgets the merchant's usage; what posted stays. A
	// deletion the store does not take now is the queued job's to retry.
	if store != nil {
		_ = store.DeleteMerchant(merchant.WithID(ctx, id))
	}
	return billing.MerchantPurge{RunID: billing.RunID(runID), Rows: total, CleanupQueued: cleanupPlan != nil}, nil
}

// existingMerchantTables returns the subset of merchantOwnedTables that actually
// exist in the billing schema, so inventory/purge tolerate a partial schema
// without aborting a transaction on a missing table. The names are intersected
// against a fixed allow-list, never user input.
func (s *Service) existingMerchantTables(ctx context.Context) ([]string, error) {
	rows, err := s.pool.Query(ctx, `
		SELECT table_name FROM information_schema.tables
		 WHERE table_schema = $1 AND table_name = ANY($2)
	`, s.pool.Schema(), merchantOwnedTables)
	if err != nil {
		return nil, fmt.Errorf("merchants: list existing merchant tables: %w", err)
	}
	defer rows.Close()
	present := make(map[string]bool)
	for rows.Next() {
		var n string
		if err := rows.Scan(&n); err != nil {
			return nil, err
		}
		present[n] = true
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	// Preserve the canonical order from merchantOwnedTables.
	out := make([]string, 0, len(present))
	for _, t := range merchantOwnedTables {
		if present[t] {
			out = append(out, t)
		}
	}
	return out, nil
}

// postUsage posts the merchant's usage and running charges the ledger has
// not taken, whose money the purge keeps, and answers the event store its
// usage is deleted from.
func (s *Service) postUsage(ctx context.Context, id billing.MerchantID) (*eventstore.Store, error) {
	var store *eventstore.Store
	err := s.pool.MerchantTx(ctx, id, func(ctx context.Context, tx pgx.Tx) error {
		q := gen.New(tx)
		store = db.EventStoreOf(q)
		rows, err := q.ListMerchantUsagePending(ctx, id.UUID())
		if err != nil || len(rows) == 0 {
			return err
		}
		usage := db.UsageLedgerOf(q)
		if usage == nil {
			return errors.New("no usage ledger is bound: its pending usage and running charges cannot post")
		}
		now := time.Now().UTC()
		for _, r := range rows {
			if _, err := usage.PostUsage(ctx, q, id.UUID(), r.CustomerID, r.Currency, time.Time{}, now, now, "purge"); err != nil {
				return fmt.Errorf("post usage of customer %s: %w", r.CustomerID, err)
			}
		}
		return nil
	})
	return store, err
}
