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
	"github.com/open-rails/openrails/internal/retention"
	"github.com/open-rails/openrails/internal/shared/uuidutil"
	"github.com/open-rails/openrails/internal/subscriptionlog"
)

// DestructiveRunKindMerchantPurge is the merchant purge's kind in the general
// billing.maintenance_runs ledger (the same ledger --prune writes, so one
// query answers "what did this deployment destroy, and who asked for it").
const DestructiveRunKindMerchantPurge = "merchant_purge"

// merchantOwnedTables lists the merchant-owned data in purge order.
// The customer_billing_contacts inventory key counts the customers' invoice
// billing contacts.
//
// The order is load-bearing, not cosmetic. prices→products and subscriptions→prices
// are RESTRICT or NO ACTION, so the previous alphabetical-ish order aborted the
// whole purge (SQLSTATE 23001) for any merchant that owned a product with a
// price — i.e. every real one. Nothing caught it because the only test seeded a
// single entitlement row.
//
// Kept in sync with queries/merchant_lifecycle.sql + the dispatch switches
// below (each table has a STATIC generated count/purge query — no runtime SQL
// assembly). existingMerchantTables preserves this order.
var merchantOwnedTables = []string{
	"payment_attempts", "mandates",
	"payment_collections", "actions",
	"product_access", "allowance_log", "allowance_balances", "customer_limits", "allowance_charge_checkpoints", "usage_rating_failures", "usage_rating_watermarks", "disputes", "payments", "duplicate_resolutions", "subscription_discounts", "subscription_items", "subscriptions",
	"customer_discounts", "checkout_session_tax_lines", "checkout_session_lines", "checkout_sessions",
	// receivables: their settings; what is owed stays.
	"receivables", "retired_credentials", "payment_methods", "psp_customers",
	// The notifier's contacts of the merchant's customers and its notice
	// destinations' circuits, the customers' billing contacts and keys, the
	// invoices' billing contacts, and imported roster contact facts.
	"customer_contacts",
	"notice_circuits",
	"customer_sessions",
	"customer_billing_contacts",
	"customer_keys",
	"customer_tax_details",
	"invoice_billing_contacts",
	"import_record_contacts",
	// The provider events and charges orphan records keep (their bodies;
	// the records stay with their findings).
	"kept_provider_facts",
	// eventlog_events: the customers' notification facts, cleared under the
	// stream lock, which billing takes last too; host facts expire.
	"eventlog_events",
	// The append-only wallet_transactions and wallet_grants (and the money
	// accounts' balances beside them) are immutable and intentionally NOT
	// row-purged here — which is also why a merchant whose wallet grants pin
	// payments/products cannot be purged at all; see
	// ErrPurgeBlockedByRetainedHistory. Products, prices and their owner bindings are retained
	// with the tombstoned merchant; they can only be archived. The configuration
	// history (merchant_config_changes) is append-only too and stays with them.
}

// countMerchantRows dispatches to the table's generated count query.
func countMerchantRows(ctx context.Context, q *gen.Queries, table string, id uuid.UUID) (int64, error) {
	switch table {
	case "eventlog_events":
		return q.CountMerchantNotificationFacts(ctx, id)
	case "retired_credentials":
		return q.CountMerchantRowsRetiredCredentials(ctx, id)
	case "payment_methods":
		return q.CountMerchantRowsPaymentMethods(ctx, id)
	case "duplicate_resolutions":
		return q.CountMerchantRowsDuplicateResolutions(ctx, id)
	case "subscription_discounts":
		return q.CountMerchantRowsSubscriptionDiscounts(ctx, id)
	case "subscription_items":
		return q.CountMerchantRowsSubscriptionItems(ctx, id)
	case "subscriptions":
		return q.CountMerchantRowsSubscriptions(ctx, id)
	case "customer_discounts":
		return q.CountMerchantRowsCustomerDiscounts(ctx, id)
	case "checkout_session_tax_lines":
		return q.CountMerchantRowsCheckoutSessionTaxLines(ctx, id)
	case "checkout_session_lines":
		return q.CountMerchantRowsCheckoutSessionLines(ctx, id)
	case "checkout_sessions":
		return q.CountMerchantRowsCheckoutSessions(ctx, id)
	case "product_access":
		return q.CountMerchantRowsProductAccess(ctx, id)
	case "payments":
		return q.CountMerchantRowsPayments(ctx, id)
	case "disputes":
		return q.CountMerchantRowsDisputes(ctx, id)
	case "allowance_log":
		return q.CountMerchantRowsAllowanceLog(ctx, id)
	case "allowance_balances":
		return q.CountMerchantRowsAllowanceBalances(ctx, id)
	case "customer_limits":
		return q.CountMerchantRowsCustomerLimits(ctx, id)
	case "allowance_charge_checkpoints":
		return q.CountMerchantRowsChargeCheckpoints(ctx, id)
	case "usage_rating_failures":
		return q.CountMerchantRowsUsageRatingFailures(ctx, id)
	case "usage_rating_watermarks":
		return q.CountMerchantRowsUsageRatingWatermarks(ctx, id)
	case "payment_attempts":
		return q.CountMerchantRowsPaymentAttempts(ctx, id)
	case "mandates":
		return q.CountMerchantRowsMandates(ctx, id)
	case "psp_customers":
		return q.CountMerchantRowsRailCustomers(ctx, id)
	case "payment_collections":
		return q.CountMerchantRowsPaymentCollections(ctx, id)
	case "actions":
		return q.CountMerchantRowsActions(ctx, id)
	case "receivables":
		return q.CountMerchantRowsReceivables(ctx, id)
	case "customer_contacts":
		return q.CountMerchantRowsNotifierContacts(ctx, id)
	case "notice_circuits":
		return q.CountMerchantRowsNoticeCircuits(ctx, id)
	case "customer_sessions":
		return q.CountMerchantRowsCustomerSessions(ctx, id)
	case "customer_billing_contacts":
		return q.CountMerchantRowsCustomerBillingContacts(ctx, id)
	case "customer_keys":
		return q.CountMerchantRowsCustomerKeys(ctx, id)
	case "customer_tax_details":
		return q.CountMerchantRowsCustomerTaxDetails(ctx, id)
	case "invoice_billing_contacts":
		return q.CountMerchantRowsInvoiceBillingContacts(ctx, id)
	case "import_record_contacts":
		return q.CountMerchantRowsImportRecordContacts(ctx, id)
	case "kept_provider_facts":
		return q.CountMerchantKeptProviderFacts(ctx, id)
	default:
		return 0, fmt.Errorf("merchants: no count query for table %q", table)
	}
}

// purgeMerchantRows dispatches to the table's generated purge query.
func purgeMerchantRows(ctx context.Context, q *gen.Queries, table string, id uuid.UUID, expected int) error {
	switch table {
	case "eventlog_events":
		if err := q.LockEventLogStream(ctx, id); err != nil {
			return err
		}
		return q.PurgeMerchantNotificationFacts(ctx, id)
	case "retired_credentials":
		return q.PurgeMerchantRowsRetiredCredentials(ctx, id)
	case "payment_methods":
		return q.PurgeMerchantRowsPaymentMethods(ctx, id)
	case "duplicate_resolutions":
		return q.PurgeMerchantRowsDuplicateResolutions(ctx, id)
	case "subscription_discounts":
		return q.PurgeMerchantRowsSubscriptionDiscounts(ctx, id)
	case "subscription_items":
		return q.PurgeMerchantRowsSubscriptionItems(ctx, id)
	case "subscriptions":
		return subscriptionlog.PurgeMerchant(ctx, q, id)
	case "customer_discounts":
		return q.PurgeMerchantRowsCustomerDiscounts(ctx, id)
	case "checkout_session_tax_lines":
		if err := q.LockMerchantCheckoutSessionsForPurge(ctx, id); err != nil {
			return err
		}
		deleted, err := q.PurgeMerchantRowsCheckoutSessionTaxLines(ctx, id)
		if err != nil {
			return err
		}
		return checkCheckoutPurgeCount(deleted, expected)
	case "checkout_session_lines":
		if err := q.LockMerchantCheckoutSessionsForPurge(ctx, id); err != nil {
			return err
		}
		deleted, err := q.PurgeMerchantRowsCheckoutSessionLines(ctx, id)
		if err != nil {
			return err
		}
		return checkCheckoutPurgeCount(deleted, expected)
	case "checkout_sessions":
		deleted, err := q.PurgeMerchantRowsCheckoutSessions(ctx, id)
		if err != nil {
			return err
		}
		scrubbed, err := q.ScrubMerchantCheckoutSessions(ctx, id)
		if err != nil {
			return err
		}
		return checkCheckoutPurgeCount(deleted+scrubbed, expected)
	case "product_access":
		return q.PurgeMerchantRowsProductAccess(ctx, id)
	case "payments":
		return q.PurgeMerchantRowsPayments(ctx, id)
	case "disputes":
		return q.PurgeMerchantRowsDisputes(ctx, id)
	case "allowance_log":
		return q.PurgeMerchantRowsAllowanceLog(ctx, id)
	case "allowance_balances":
		return q.PurgeMerchantRowsAllowanceBalances(ctx, id)
	case "customer_limits":
		return q.PurgeMerchantRowsCustomerLimits(ctx, id)
	case "allowance_charge_checkpoints":
		return q.PurgeMerchantRowsChargeCheckpoints(ctx, id)
	case "usage_rating_failures":
		return q.PurgeMerchantRowsUsageRatingFailures(ctx, id)
	case "usage_rating_watermarks":
		return q.PurgeMerchantRowsUsageRatingWatermarks(ctx, id)
	case "payment_attempts":
		return q.PurgeMerchantRowsPaymentAttempts(ctx, id)
	case "mandates":
		return q.PurgeMerchantRowsMandates(ctx, id)
	case "psp_customers":
		return q.PurgeMerchantRowsRailCustomers(ctx, id)
	case "payment_collections":
		return q.PurgeMerchantRowsPaymentCollections(ctx, id)
	case "actions":
		return q.PurgeMerchantRowsActions(ctx, id)
	case "receivables":
		return q.PurgeMerchantRowsReceivables(ctx, id)
	case "customer_contacts":
		return q.PurgeMerchantRowsNotifierContacts(ctx, id)
	case "notice_circuits":
		return q.PurgeMerchantRowsNoticeCircuits(ctx, id)
	case "customer_sessions":
		return q.PurgeMerchantRowsCustomerSessions(ctx, id)
	case "customer_billing_contacts":
		return q.PurgeMerchantRowsCustomerBillingContacts(ctx, id)
	case "customer_keys":
		return q.PurgeMerchantRowsCustomerKeys(ctx, id)
	case "customer_tax_details":
		return q.PurgeMerchantRowsCustomerTaxDetails(ctx, id)
	case "invoice_billing_contacts":
		return q.PurgeMerchantRowsInvoiceBillingContacts(ctx, id)
	case "import_record_contacts":
		return q.PurgeMerchantRowsImportRecordContacts(ctx, id)
	case "kept_provider_facts":
		return q.PurgeMerchantKeptProviderFacts(ctx, id)
	default:
		return fmt.Errorf("merchants: no purge query for table %q", table)
	}
}

func checkCheckoutPurgeCount(affected int64, expected int) error {
	if affected != int64(expected) {
		return fmt.Errorf("checkout inventory changed from %d rows to %d; take a fresh purge inventory", expected, affected)
	}
	return nil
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
		"THE APPEND-ONLY SPINE. credit_transactions, credit_balances, credit_grants, credit_notes, credit_note_lines, shipping_rates, invoice_tax_lines, usage_event_corrections, usage_backfill_jobs, receivables' amounts due, " +
			"subscription_changes, subscription_facts, provider_schedule_observations and the configuration history (merchant_config_changes) are not purged (the app role holds no DELETE on them) " +
			"and are not captured here either. After a purge they outlive the control-plane rows " +
			"they referenced.",
	}
	if n := counts["payment_methods"]; n > 0 {
		out = append(out, fmt.Sprintf(
			"STORED PAYMENT METHODS (%d). Platform-held credentials (platform vault) must be "+
				"confirmed erased before the purge deletes rows; merchant-owned vaults (such as the "+
				"merchant's own NMI, Stripe, Basis Theory, or HyperSwitch accounts) are left untouched "+
				"at the provider and only their local custody rows are dropped.", n))
	}
	if n := counts["checkout_sessions"]; n > 0 {
		out = append(out, fmt.Sprintf(
			"CHECKOUTS (%d sessions, %d lines to delete). The purge deletes unreferenced sessions and their lines, "+
				"and clears personal checkout data from sessions kept with invoice history.", n, counts["checkout_session_lines"]))
	}
	if actions, colls := counts["actions"], counts["payment_collections"]; actions+colls > 0 {
		out = append(out, fmt.Sprintf(
			"THE ACTION AND COLLECTION AUDIT TRAIL (%d actions rows, %d payment_collections rows). "+
				"The record of every external write and checkout/invoice collection this deployment attempted for the merchant is "+
				"destroyed with it, including actions queued but never fired.", actions, colls))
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

// countMerchantOwnedRows counts the rows each table's purge operation changes.
// Tables that are hard-deleted include their soft-deleted rows.
func (s *Service) countMerchantOwnedRows(ctx context.Context, id billing.MerchantID, tables []string) (map[string]int, int, error) {
	var (
		counts map[string]int
		total  int
	)
	if err := s.pool.MerchantTx(ctx, id, func(ctx context.Context, tx pgx.Tx) error {
		var err error
		counts, total, err = countMerchantOwnedRowsTx(ctx, gen.New(tx), id, tables)
		return err
	}); err != nil {
		return nil, 0, err
	}
	return counts, total, nil
}

func countMerchantOwnedRowsTx(ctx context.Context, q *gen.Queries, id billing.MerchantID, tables []string) (map[string]int, int, error) {
	counts := make(map[string]int, len(tables))
	total := 0
	for _, tbl := range tables {
		n, err := countMerchantRows(ctx, q, tbl, id.UUID())
		if err != nil {
			return nil, 0, fmt.Errorf("merchants: count %s: %w", tbl, err)
		}
		counts[tbl] = int(n)
		total += int(n)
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
		"refusing to purge merchant %s: this deletes or scrubs %d rows and is NOT reversible — "+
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
// wallet transactions or wallet grants, which FK-reference the payments and
// products they justify.
//
// This is a refusal, not a partial purge: the whole transaction rolls back, so
// the merchant is untouched. It is the correct outcome. Removing the pin would
// mean deleting append-only money records, which is not something a purge
// may do.
type ErrPurgeBlockedByRetainedHistory struct {
	Slug       string
	Constraint string
	Detail     string
}

func (e *ErrPurgeBlockedByRetainedHistory) Error() string {
	return fmt.Sprintf(
		"refusing to purge merchant %s: its retained history pins rows the purge would have to delete (constraint %q: %s). "+
			"NOTHING was deleted — the transaction rolled back. The append-only wallet transactions, wallet grants and status-transition history are "+
			"never purged, and they reference the payments/products/prices they justify, so a merchant with real billing history "+
			"cannot be purged this way. Retire the merchant (status/archived) instead, or take the question to a real per-merchant "+
			"archive",
		e.Slug, e.Constraint, e.Detail)
}

// ErrPurgeBlockedByPlatformCredentials: the merchant still holds unerased
// credentials in the deployment's platform vault. Purge queues erasure for
// them and refuses to delete local rows until every platform-held credential
// is confirmed erased; merchant-owned vaults stay untouched.
type ErrPurgeBlockedByPlatformCredentials struct {
	Slug      string
	Remaining int64
	Queued    int
}

func (e *ErrPurgeBlockedByPlatformCredentials) Error() string {
	return fmt.Sprintf(
		"refusing to purge merchant %s: %d platform-held card credential(s) are still unerased (queued %d erasure(s)). "+
			"Wait for the durable erasure operations to confirm, take a fresh purge inventory, and re-run purge; "+
			"merchant-owned vaults are left untouched",
		e.Slug, e.Remaining, e.Queued)
}

func (s *Service) countUnerasedPlatformCredentials(ctx context.Context, id billing.MerchantID) (int64, error) {
	var n int64
	err := s.pool.MerchantTx(ctx, id, func(ctx context.Context, tx pgx.Tx) error {
		var err error
		n, err = gen.New(tx).CountMerchantUnerasedPlatformCredentials(ctx, id.UUID())
		return err
	})
	return n, err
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
	_, total, err := s.countMerchantOwnedRows(ctx, id, tables)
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
	remainingPlatform, err := s.countUnerasedPlatformCredentials(ctx, id)
	if err != nil {
		return billing.MerchantPurge{}, fmt.Errorf("merchants: count platform credentials: %w", err)
	}
	if remainingPlatform > 0 {
		var queued int
		if s.platformEraser != nil {
			var eraseErr error
			queued, eraseErr = s.platformEraser(ctx, id)
			if eraseErr != nil {
				return billing.MerchantPurge{}, fmt.Errorf("merchants: erase platform credentials for %s: %w", m.Slug, eraseErr)
			}
			remainingPlatform, err = s.countUnerasedPlatformCredentials(ctx, id)
			if err != nil {
				return billing.MerchantPurge{}, fmt.Errorf("merchants: recount platform credentials: %w", err)
			}
		}
		if remainingPlatform > 0 {
			return billing.MerchantPurge{}, &ErrPurgeBlockedByPlatformCredentials{
				Slug:      m.Slug,
				Remaining: remainingPlatform,
				Queued:    queued,
			}
		}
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

	if err := s.pool.MerchantTx(ctx, id, func(ctx context.Context, tx pgx.Tx) error {
		txq := gen.New(tx)
		if _, err := txq.LockLiveMerchantForSecretWrite(ctx, id.UUID()); err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return billing.ErrMerchantNotFound
			}
			return err
		}
		if remaining, err := txq.CountMerchantUnerasedPlatformCredentials(ctx, id.UUID()); err != nil {
			return fmt.Errorf("merchants: recheck platform credentials: %w", err)
		} else if remaining > 0 {
			return &ErrPurgeBlockedByPlatformCredentials{Slug: m.Slug, Remaining: remaining}
		}
		// Recount under the merchant lock so concurrent writes or usage
		// posting cannot slip past inventory verification.
		counts, lockedTotal, err := countMerchantOwnedRowsTx(ctx, txq, id, tables)
		if err != nil {
			return err
		}
		if params.ExpectRows != lockedTotal {
			return &ErrPurgeRowCountMismatch{Expected: params.ExpectRows, Found: lockedTotal}
		}
		// inventory-before-purge: an inventory for the merchant's CURRENT row
		// count. A stale one proves nothing about what is about to be destroyed.
		countsJSON, err := json.Marshal(counts)
		if err != nil {
			return fmt.Errorf("merchants: marshal current purge counts: %w", err)
		}
		matching, err := txq.CountMatchingPurgeInventories(ctx, gen.CountMatchingPurgeInventoriesParams{
			ID: params.InventoryID.UUID(), MerchantID: id.UUID(), TotalRows: int64(lockedTotal), RowCounts: countsJSON,
		})
		if err != nil {
			return fmt.Errorf("merchants: check inventory-before-purge: %w", err)
		}
		if matching == 0 {
			return &ErrPurgeInventoryStale{Slug: m.Slug, TotalRows: lockedTotal}
		}

		expected := int64(lockedTotal)
		note := fmt.Sprintf("merchant purge %s (%d rows) — one-way; restore path is PITR only", m.Slug, lockedTotal)
		proof := map[string]any{
			"kind":       "merchant_purge",
			"is_backup":  false,
			"row_counts": counts,
			"total_rows": lockedTotal,
		}
		if cleanupPlan != nil {
			proof["secret_cleanup"] = cleanupPlan
		}
		inventoryProof, err := json.Marshal(proof)
		if err != nil {
			return fmt.Errorf("merchants: marshal purge proof: %w", err)
		}

		if _, err := txq.CreateDestructiveRun(ctx, gen.CreateDestructiveRunParams{
			ID: runID, MerchantID: id.UUID(), Kind: DestructiveRunKindMerchantPurge,
			Actor: actor, Coverage: inventoryProof,
			ExpectedRows: &expected, Note: &note,
		}); err != nil {
			return fmt.Errorf("merchants: open destructive run: %w", err)
		}

		for _, tbl := range tables {
			if err := purgeMerchantRows(ctx, txq, tbl, id.UUID(), counts[tbl]); err != nil {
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
		total = lockedTotal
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
	if err := s.retired(ctx, id); err != nil && s.Log != nil {
		s.Log.WarnContext(ctx, "merchants: post-purge retirement hook failed", "merchant_id", id.String(), "error", err)
	}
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
	`, s.pool.Schema(), append([]string{"customers", "invoices", "import_records", "incident_items"}, merchantOwnedTables...))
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
	present["customer_limits"] = present["customers"]
	present["customer_billing_contacts"] = present["customers"]
	present["customer_keys"] = present["customers"]
	present["customer_tax_details"] = present["customers"]
	present["invoice_billing_contacts"] = present["invoices"]
	present["import_record_contacts"] = present["import_records"]
	present["kept_provider_facts"] = present["incident_items"]
	// Preserve the canonical order from merchantOwnedTables.
	out := make([]string, 0, len(present))
	for _, t := range merchantOwnedTables {
		if present[t] {
			out = append(out, t)
		}
	}
	return out, nil
}

// postUsage posts the merchant's usage and running charges the balances have
// not taken, whose money the purge keeps, issues each customer's draft usage
// invoice, and answers the event store its usage is deleted from. Usage that
// cannot post refuses the purge, which would delete it unbilled: a total past
// what OpenRails counts names every such account (usage.total_overflow).
func (s *Service) postUsage(ctx context.Context, id billing.MerchantID) (*eventstore.Store, error) {
	var store *eventstore.Store
	err := s.pool.MerchantTx(ctx, id, func(ctx context.Context, tx pgx.Tx) error {
		q := gen.New(tx)
		store = db.EventStoreOf(q)
		rows, err := q.ListMerchantUsagePostings(ctx, id.UUID())
		if err != nil || len(rows) == 0 {
			return err
		}
		usage := db.UsageLedgerOf(q)
		if usage == nil {
			return errors.New("no usage ledger is bound: its pending usage and running charges cannot post")
		}
		now := time.Now().UTC()
		var overflowed []string
		for _, r := range rows {
			_, err := usage.PostUsage(ctx, q, id.UUID(), r.CustomerID, r.Currency, time.Time{}, now, now, true)
			switch {
			case errors.Is(err, db.ErrUsageTotalOverflow):
				overflowed = append(overflowed, fmt.Sprintf("%s (%s)", r.CustomerID, r.Currency))
			case err != nil:
				return fmt.Errorf("post usage of customer %s: %w", r.CustomerID, err)
			}
		}
		if len(overflowed) > 0 {
			return fmt.Errorf("usage past what OpenRails counts cannot post, and a purge would delete it from the event store unbilled: customers %s "+
				"(a usage.total_overflow incident names each period); bill those periods another way, then purge once each is %d days past its start "+
				"(retention.UsageReadWindow), when postings no longer read it", strings.Join(overflowed, ", "), int64(retention.UsageReadWindow/retention.Day))
		}
		return nil
	})
	return store, err
}
