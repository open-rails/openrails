package reconcile

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"time"

	"github.com/google/uuid"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/merchants"
	"github.com/open-rails/openrails/internal/modules/subscriptions"
	"github.com/open-rails/openrails/internal/rails"
)

// ArmedRail holds the read-only pull clients armed by a rail's FetcherProvider
// for one merchant PSP.
type ArmedRail struct {
	Fetcher RailFetcher
	Prober  SubscriptionProber
	// ClearWarnKeys lists warnOnce categories cleared once the PSP arms.
	ClearWarnKeys []string
}

// ArmOptions carries per-pass collaborators, logging/secret helpers, and
// optional test seams from MerchantFetcherBuilder into a rail's
// FetcherProvider.
type ArmOptions struct {
	DB        *db.DB
	Merchants *merchants.Service
	Log       *slog.Logger

	// RequireSecret loads one scoped PSP secret. On missing secret it notes the
	// holds.PSPHeld; on backend error it marks the rail unavailable and logs once.
	RequireSecret func(ctx context.Context, key string) (string, bool)
	// WarnOnce logs an unarmed state once per (what, merchant, subject) state.
	WarnOnce func(ctx context.Context, what, subject, state, msg string, args ...any)
	// WarnScopeError logs a PSP/secret resolution error once per rail.
	WarnScopeError func(ctx context.Context, err error)
	// MarkUnavailable records that the rail could not arm due to config
	// unavailability.
	MarkUnavailable func(err error)

	// WireClient carries an optional rail-specific test seam callback (e.g.,
	// func(*ccbill.DataLinkClient)).
	WireClient any
}

// FetcherProvider arms one merchant PSP's read-only pull clients (RailFetcher
// and optional SubscriptionProber). Concrete rail adapters in internal/rails/*
// implement this interface and are discovered via rails.WithCapability /
// rails.As.
type FetcherProvider interface {
	rails.Rail
	// ArmPull builds the read-only fetcher and/or prober for scope. A rail that
	// cannot arm (missing secret, missing DB, invalid account id) logs via opts
	// and returns a zero ArmedRail.
	ArmPull(ctx context.Context, mid billing.MerchantID, scope merchants.PSPScope, opts ArmOptions) ArmedRail
}

// PacingInterval returns the minimum interval between read requests for a
// paced RailFetcher, or zero when f is not paced.
func PacingInterval(f RailFetcher) time.Duration {
	if p, ok := f.(interface{ PacingInterval() time.Duration }); ok {
		return p.PacingInterval()
	}
	return 0
}

// PacedWait reports how long err waits for a paced provider's next request
// slot, when err is a pacing hold.
func PacedWait(err error) (time.Duration, bool) {
	var p interface{ PacedWait() time.Duration }
	if err == nil || !errors.As(err, &p) {
		return 0, false
	}
	return max(p.PacedWait(), time.Second), true
}

// ReaderRequest supplies the armed pull clients and run-scoped collaborators
// needed to construct a batch PSPReader.
type ReaderRequest struct {
	Armed      MerchantPullClients
	DB         *db.DB
	MerchantID uuid.UUID
	PSPID      uuid.UUID
	Bootstrap  bool
	// ReuseCachedRoster allows a non-bootstrap tail pass (such as the final
	// rows of an import drain after a bootstrap pass cached the roster) to
	// reuse an already-warm roster cache without initiating a cold full-roster
	// page.
	ReuseCachedRoster bool
	Now               func() time.Time
}

// ReaderProvider builds a batch PSPReader for a rail (such as NMI's batched
// subscription/transaction/card reader). Rails without a batch reader rely on
// the generic SubscriptionProber fallback in Verifier.
type ReaderProvider interface {
	rails.Rail
	NewPSPReader(req ReaderRequest) PSPReader
}

// HistoryStepRequest carries the armed pull clients and collaborators for one
// backward transaction-history step on a PSP.
type HistoryStepRequest struct {
	Armed      MerchantPullClients
	DB         *db.DB
	Lifecycle  *subscriptions.SubscriptionLifecycleService
	MerchantID uuid.UUID
	PSPID      uuid.UUID
	Now        time.Time
}

// HistoryProvider reads one PSP's transaction history backward in bounded
// windows after its import's subscription reads drain.
type HistoryProvider interface {
	rails.Rail
	StepHistory(ctx context.Context, req HistoryStepRequest) (time.Duration, error)
}

// VaultHydrationRequest carries the armed pull clients and cursor state for
// one bounded streaming customer-vault card hydration step on a PSP.
type VaultHydrationRequest struct {
	Armed      MerchantPullClients
	DB         *db.DB
	MerchantID uuid.UUID
	PSPID      uuid.UUID
	Cursor     string
	Advisory   bool
	Now        time.Time
}

// VaultHydrationResult summarizes one bounded streaming customer-vault
// hydration step.
type VaultHydrationResult struct {
	NextCursor          string
	HasMore             bool
	Pages               int
	VaultsSeen          int
	MethodsHydrated     int
	SubscriptionsLinked int
}

// VaultHydrationProvider streams customer vault records page-by-page to
// hydrate missing payment method metadata under FillMissingOnly and link
// unambiguous vault cards onto live subscriptions with bounded memory.
type VaultHydrationProvider interface {
	rails.Rail
	StepVaultHydration(ctx context.Context, req VaultHydrationRequest) (VaultHydrationResult, error)
}

// ResidualSweepRequest carries the armed pull clients, pagination cursor, and
// pre-verified readiness/breaker state for one bounded Phase 3 post-history
// residual sweep step on a PSP.
type ResidualSweepRequest struct {
	Armed             MerchantPullClients
	DB                *db.DB
	MerchantID        uuid.UUID
	PSPID             uuid.UUID
	AfterID           uuid.UUID
	Advisory          bool
	ReadinessVerified bool
	BreakerVerified   bool
	PSPActive         bool
	Now               time.Time
}

// ResidualSweepResult summarizes one bounded Phase 3 post-history residual
// sweep step, including per-guard refusal counts and circuit-breaker / readiness
// status.
type ResidualSweepResult struct {
	LastID                uuid.UUID
	HasMore               bool
	Batches               int
	Probed                int
	FoundLive             int
	FoundTombstone        int
	NotFound              int
	SoftDeleted           int
	SoftDeletedIDs        []uuid.UUID
	WouldSoftDelete       int
	SkippedGuard1         int
	SkippedGuard2         int
	SkippedGuard3         int
	SkippedGuard4         int
	SkippedGuard5         int
	SkippedGuard6         int
	ProbeErrors           int
	NotReady              bool
	NotReadyReason        string
	NotReadyRetryable     bool
	CircuitBreakerTripped bool
	CircuitBreakerReason  string
}

// ResidualSweepProvider probes unread legacy-imported canceled subscriptions
// with zero recorded billing evidence after Phase 2b history completes,
// hydrating real schedules and evaluating the 6-point certainty guard on
// definitive provider 404 responses.
type ResidualSweepProvider interface {
	rails.Rail
	StepResidualSweep(ctx context.Context, req ResidualSweepRequest) (ResidualSweepResult, error)
}

// TransactionsReadRequest carries the armed pull clients and collaborators for
// reading a PSP's newly changed transactions forward from its watermark.
type TransactionsReadRequest struct {
	Armed      MerchantPullClients
	DB         *db.DB
	Lifecycle  *subscriptions.SubscriptionLifecycleService
	MerchantID uuid.UUID
	PSPID      uuid.UUID
	Now        time.Time
}

// TransactionsWindowRequest carries the armed pull clients and collaborators
// for re-reading one explicit [From, To) window of a PSP's transactions.
type TransactionsWindowRequest struct {
	Armed      MerchantPullClients
	DB         *db.DB
	Lifecycle  *subscriptions.SubscriptionLifecycleService
	MerchantID uuid.UUID
	PSPID      uuid.UUID
	From       time.Time
	To         time.Time
	Now        time.Time
}

// TransactionsProvider reads a PSP's newly changed transactions on the daily
// pass and supports explicit window re-reads.
type TransactionsProvider interface {
	rails.Rail
	ReadNewTransactions(ctx context.Context, req TransactionsReadRequest) error
	ReadTransactionsWindow(ctx context.Context, req TransactionsWindowRequest) error
}

// ChargeReader reads the current standing of one charge back at its provider
// before an incident action executes.
type ChargeReader interface {
	rails.Rail
	ReadCharge(ctx context.Context, armed MerchantPullClients, transactionID string, paidAt time.Time) (ChargeStanding, error)
}

// PlaceTransactionsRequest carries kept orphan provider charges to be placed
// again once their blocking cause is released.
type PlaceTransactionsRequest struct {
	Armed      MerchantPullClients
	DB         *db.DB
	Lifecycle  *subscriptions.SubscriptionLifecycleService
	MerchantID uuid.UUID
	PSPID      uuid.UUID
	Raw        []json.RawMessage
	Now        time.Time
}

// TransactionPlacer places kept orphan provider charges onto local
// subscriptions once their blocking cause is released.
type TransactionPlacer interface {
	rails.Rail
	PlaceTransactions(ctx context.Context, req PlaceTransactionsRequest) error
}

// RosterAbsenceConfirmer re-reads one subscription omitted from an exhaustive
// roster to distinguish provider-confirmed deletion from an unheld key.
type RosterAbsenceConfirmer interface {
	ConfirmRosterAbsence(ctx context.Context, railSubscriptionID string) (found, deleted bool, err error)
}

// PaymentMethodConfirmer re-reads one customer vault to confirm payment-method
// drift before raising a finding.
type PaymentMethodConfirmer interface {
	ConfirmPaymentMethods(ctx context.Context, railCustomerRef string) ([]RemotePaymentMethod, error)
}

// TransactionByIDReader reads specific provider transactions by ID for receipt
// replay.
type TransactionByIDReader interface {
	TransactionsByID(ctx context.Context, ids []string) (map[string]RemoteTransaction, error)
}

// RefundDiffer applies rail-specific refund matching and validation rules.
type RefundDiffer interface {
	DiffRefund(t *RemoteTransaction, local map[string]*LocalPayment, now time.Time) (Finding, bool)
}

// PaymentAliasResolver links local PaymentIntent records to pulled charges and
// flags conflicting allocations.
type PaymentAliasResolver interface {
	ResolvePaymentAliases(snap *RemoteSnapshot, local map[string]*LocalPayment) map[string]bool
}

// CallbackRebillConfirmer confirms unsigned callback rebills against pulled
// provider exports and reports unconfirmed callbacks.
type CallbackRebillConfirmer interface {
	ConfirmCallbackRebills(ctx context.Context, database *db.DB, store *PGStore, pspID uuid.UUID, snap *RemoteSnapshot, readThrough, now time.Time) ([]Finding, error)
}

// SnapshotHistoryApplier recovers unknown subscription facts from a pulled
// snapshot's export rows after an enforcing pass completes.
type SnapshotHistoryApplier interface {
	ApplySnapshotHistory(ctx context.Context, database *db.DB, merchantID, pspID uuid.UUID, snap *RemoteSnapshot, now time.Time) error
}

// EnrichedSchedule holds the mirror-ready view of a RemoteSubscription after
// rail-specific raw payload enrichment.
type EnrichedSchedule struct {
	RemoteSubscription
	HasExplicitZeroAmount bool
	ObservationStartedAt  *time.Time
}

// ScheduleEnricher extracts rail-specific schedule terms and normalized mirror
// status from a RemoteSubscription's raw provider payload.
type ScheduleEnricher interface {
	EnrichSchedule(rs RemoteSubscription, observedAt time.Time) EnrichedSchedule
	MirrorScheduleStatus(rs EnrichedSchedule) (ProviderScheduleStatus, bool)
}

// UsagePaymentRecoverer identifies pulled transactions that represent
// usage-invoice receipts requiring qualification through the canonical
// usage-payment writer before subscription diffing.
type UsagePaymentRecoverer interface {
	IsUsageInvoiceReceipt(t RemoteTransaction) bool
}

// ReversalLinker reports whether a rail links pulled refunds and chargebacks
// to local charges during subscription payment backfill.
type ReversalLinker interface {
	SupportsBackfillReversalLinking() bool
}
