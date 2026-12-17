package nmi

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/controls"
	"github.com/open-rails/openrails/internal/holds"
	nmiint "github.com/open-rails/openrails/internal/integrations/nmi"
	"github.com/open-rails/openrails/internal/logx"
	"github.com/open-rails/openrails/internal/merchants"
	"github.com/open-rails/openrails/internal/reconcile"
)

func init() {
	reconcile.RegisterCredentialsRefusedMatcher(func(err error) bool {
		return errors.Is(err, nmiint.ErrCredentialsRejected) || errors.Is(err, nmiint.ErrEnvironmentMismatch)
	})
}

// ArmPull builds the read-only NMI fetcher and subscription prober for scope.
func (r *Rail) ArmPull(ctx context.Context, mid billing.MerchantID, scope merchants.PSPScope, opts reconcile.ArmOptions) reconcile.ArmedRail {
	if _, ok := opts.RequireSecret(ctx, "security_key"); !ok {
		return reconcile.ArmedRail{} // fail closed (logged): a declared account never falls back across planes
	}
	database := opts.DB
	if database == nil {
		database = r.deps.DB
	}
	logger := opts.Log
	if logger == nil {
		logger = r.deps.Log
	}
	if opts.Merchants == nil && r.merchants() == nil {
		return reconcile.ArmedRail{}
	}
	factory := &NMIFactory{Postures: controls.View{DB: database}, Proofs: NewPostureProofs(database), Log: logger}
	if clients := r.nmiClients(); clients != nil {
		factory.Gateway, factory.Transport = clients.Gateway, clients.transport()
	} else {
		factory.Transport = nmiint.DefaultTransport()
	}
	client, err := factory.Client(ctx, mid, scope)
	if err != nil {
		if opts.MarkUnavailable != nil {
			opts.MarkUnavailable(err)
		}
		// Fail closed: a declared account never falls back across planes.
		if h, ok := holds.AsPSPHeld(err); ok {
			holds.NotePSPHeld(ctx, logger, h)
			return reconcile.ArmedRail{}
		}
		if opts.WarnOnce != nil {
			opts.WarnOnce(ctx, "nmi-build", scope.ID.String(), err.Error(),
				"provider pull: rail not armed — NMI client build failed", logx.Err(err),
				"merchant_id", mid.String(), "rail", "nmi")
		}
		return reconcile.ArmedRail{}
	}
	return reconcile.ArmedRail{
		Fetcher:       NewFetcher(client),
		Prober:        &SubscriptionProber{Client: client},
		ClearWarnKeys: []string{"nmi-build"},
	}
}

// NewPSPReader constructs the batched NMI subscription/transaction/card reader.
func (r *Rail) NewPSPReader(req reconcile.ReaderRequest) reconcile.PSPReader {
	client, _ := nmiReader(req.Armed)
	if client == nil {
		return nil
	}
	reader := NewPSPReader(client, req.DB, &r.vaults, req.MerchantID, req.PSPID, req.Bootstrap, req.Now)
	if nmiR, ok := reader.(*nmiPSPReader); ok {
		nmiR.contacts = r.contacts()
		if !req.Bootstrap && req.ReuseCachedRoster && nmiR.rosterCache != nil {
			if cached, _, streamed, warm := nmiR.rosterCache.cachedSubsMeta(req.MerchantID, req.PSPID, nmiR.now()); warm {
				nmiR.subs = func(context.Context) (map[string]nmiint.V5Subscription, error) {
					return cached, nil
				}
				if streamed {
					nmiR.streamCards = true
				}
			}
		}
	}
	return reader
}

// StepHistory reads the PSP's next windows of NMI transaction history backward.
func (r *Rail) StepHistory(ctx context.Context, req reconcile.HistoryStepRequest) (time.Duration, error) {
	client, _ := nmiReader(req.Armed)
	if client == nil {
		return 0, nil
	}
	return StepHistory(ctx, req.DB, req.Lifecycle, client, req.MerchantID, req.PSPID, req.Now)
}

// StepVaultHydration streams the PSP's next pages of NMI customer vaults to
// hydrate missing card metadata under FillMissingOnly and link unambiguous
// vault cards onto live subscriptions.
func (r *Rail) StepVaultHydration(ctx context.Context, req reconcile.VaultHydrationRequest) (reconcile.VaultHydrationResult, error) {
	client, _ := nmiReader(req.Armed)
	if client == nil {
		return reconcile.VaultHydrationResult{}, nil
	}
	return StepVaultHydration(ctx, req.DB, client, req.MerchantID, req.PSPID, req.Cursor, req.Advisory, req.Now)
}

// StepResidualSweep executes one bounded Phase 3 post-history residual sweep
// step for an NMI PSP after Phase 2b transaction history completes.
func (r *Rail) StepResidualSweep(ctx context.Context, req reconcile.ResidualSweepRequest) (reconcile.ResidualSweepResult, error) {
	client, _ := nmiReader(req.Armed)
	if client == nil {
		return reconcile.ResidualSweepResult{}, nil
	}
	return StepResidualSweep(ctx, req.DB, client, req)
}

// ReadNewTransactions reads NMI's transactions changed since the PSP's daily mark.
func (r *Rail) ReadNewTransactions(ctx context.Context, req reconcile.TransactionsReadRequest) error {
	client, _ := nmiReader(req.Armed)
	if client == nil {
		return nil
	}
	return ReadNewTransactions(ctx, req.DB, req.Lifecycle, client, req.MerchantID, req.PSPID, req.Now)
}

// ReadTransactionsWindow reads NMI's transactions changed in [From, To).
func (r *Rail) ReadTransactionsWindow(ctx context.Context, req reconcile.TransactionsWindowRequest) error {
	client, _ := nmiReader(req.Armed)
	if client == nil {
		return nil
	}
	return ReadTransactionsWindow(ctx, req.DB, req.Lifecycle, client, req.MerchantID, req.PSPID, req.From, req.To, req.Now)
}

// PlaceTransactions places NMI charges kept as orphans once their blocking cause releases.
func (r *Rail) PlaceTransactions(ctx context.Context, req reconcile.PlaceTransactionsRequest) error {
	client, _ := nmiReader(req.Armed)
	if client == nil {
		return fmt.Errorf("place nmi charges of %s: no NMI reader", req.PSPID)
	}
	txns := make([]nmiint.QueryTransaction, 0, len(req.Raw))
	for _, raw := range req.Raw {
		var t nmiint.QueryTransaction
		if err := json.Unmarshal(raw, &t); err != nil {
			return err
		}
		txns = append(txns, t)
	}
	return recordNMIHistory(ctx, req.DB, req.Lifecycle, client, req.MerchantID, req.PSPID, txns, true, nil, req.Now)
}

// ReadCharge reads the current standing of one NMI transaction back at NMI.
func (r *Rail) ReadCharge(ctx context.Context, armed reconcile.MerchantPullClients, transactionID string, paidAt time.Time) (reconcile.ChargeStanding, error) {
	client, _ := nmiReader(armed)
	if client == nil {
		return reconcile.ChargeStanding{}, reconcile.ErrUnreadable
	}
	txns, err := client.TransactionsByID(ctx, []string{transactionID})
	if err != nil {
		return reconcile.ChargeStanding{}, err
	}
	t, ok := txns[transactionID]
	if !ok {
		return reconcile.ChargeStanding{}, nil
	}
	sale, approved := t.Authorization()
	out := reconcile.ChargeStanding{Settled: approved && sale.Succeeded(), Reversed: t.Reversed()}
	if out.Settled && !out.Reversed {
		// A refund is a transaction of its own, naming the sale. Try the
		// vault/order-scoped fast path first; ReadRefundTransactions falls
		// back to an unfiltered refund scan when the fast path finds none.
		refunds, err := client.ReadRefundTransactions(ctx, transactionID, paidAt, nmiint.RefundScope{
			CustomerVaultID: t.Vault(),
			OrderID:         strings.TrimSpace(t.OrderID),
		})
		if err != nil {
			return reconcile.ChargeStanding{}, err
		}
		out.Reversed = len(refunds) > 0
	}
	return out, nil
}

var (
	_ reconcile.FetcherProvider        = (*Rail)(nil)
	_ reconcile.ReaderProvider         = (*Rail)(nil)
	_ reconcile.HistoryProvider        = (*Rail)(nil)
	_ reconcile.VaultHydrationProvider = (*Rail)(nil)
	_ reconcile.ResidualSweepProvider  = (*Rail)(nil)
	_ reconcile.TransactionsProvider   = (*Rail)(nil)
	_ reconcile.TransactionPlacer      = (*Rail)(nil)
	_ reconcile.ChargeReader           = (*Rail)(nil)
	_ reconcile.RosterAbsenceConfirmer = (*Fetcher)(nil)
	_ reconcile.PaymentMethodConfirmer = (*Fetcher)(nil)
	_ reconcile.TransactionByIDReader  = (*Fetcher)(nil)
	_ reconcile.OperationReader        = (*Fetcher)(nil)
	_ reconcile.RefundDiffer           = (*Fetcher)(nil)
	_ reconcile.UsagePaymentRecoverer  = (*Fetcher)(nil)
	_ reconcile.ReversalLinker         = (*Fetcher)(nil)
)

// IsUsageInvoiceReceipt reports whether an NMI pulled transaction is a
// succeeded usage-invoice sale that should be qualified through the canonical
// usage-payment writer before subscription diffing.
func (*Fetcher) IsUsageInvoiceReceipt(t reconcile.RemoteTransaction) bool {
	if t.Type != reconcile.TransactionTypeSale || !t.Success {
		return false
	}
	var raw struct {
		OrderDescription string `json:"order_description"`
	}
	return json.Unmarshal(t.Raw, &raw) == nil && strings.HasPrefix(raw.OrderDescription, "invoice")
}

// SupportsBackfillReversalLinking reports that NMI links pulled refunds and
// chargebacks to local charges during subscription payment backfill.
func (*Fetcher) SupportsBackfillReversalLinking() bool { return true }
