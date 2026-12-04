package nmi

import (
	"context"
	"time"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/controls"
	"github.com/open-rails/openrails/internal/logx"
	"github.com/open-rails/openrails/internal/merchants"
	"github.com/open-rails/openrails/internal/psphold"
	"github.com/open-rails/openrails/internal/railresolve"
	"github.com/open-rails/openrails/internal/reconcile"
)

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
	merch := opts.Merchants
	if merch == nil {
		merch = r.merchants()
	}
	if merch == nil {
		return reconcile.ArmedRail{}
	}
	factory := &railresolve.NMIFactory{Postures: controls.View{DB: database}, Log: logger}
	if clients := r.nmiClients(); clients != nil {
		factory.Gateway, factory.Transport = clients.Gateway, clients.Transport
	}
	client, err := factory.Client(ctx, merch.Secrets(), mid, scope)
	if err != nil {
		if opts.MarkUnavailable != nil {
			opts.MarkUnavailable(err)
		}
		// Fail closed: a declared account never falls back across planes.
		if h, ok := psphold.As(err); ok {
			psphold.Note(ctx, logger, h)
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
		Fetcher:       reconcile.NewNMIFetcher(client),
		Prober:        &reconcile.NMISubscriptionProber{Client: client},
		ClearWarnKeys: []string{"nmi-build"},
	}
}

// NewPSPReader constructs the batched NMI subscription/transaction/card reader.
func (r *Rail) NewPSPReader(req reconcile.ReaderRequest) reconcile.PSPReader {
	client, _ := reconcile.NMIReader(req.Armed)
	if client == nil {
		return nil
	}
	return reconcile.NewNMIPSPReader(client, req.DB, &r.vaults, req.MerchantID, req.PSPID, req.Bootstrap, req.Now)
}

// StepHistory reads the PSP's next windows of NMI transaction history backward.
func (r *Rail) StepHistory(ctx context.Context, req reconcile.HistoryStepRequest) (time.Duration, error) {
	client, _ := reconcile.NMIReader(req.Armed)
	if client == nil {
		return 0, nil
	}
	return reconcile.StepNMIHistory(ctx, req.DB, req.Lifecycle, client, req.MerchantID, req.PSPID, req.Now)
}

// ReadNewTransactions reads NMI's transactions changed since the PSP's daily mark.
func (r *Rail) ReadNewTransactions(ctx context.Context, req reconcile.TransactionsReadRequest) error {
	client, _ := reconcile.NMIReader(req.Armed)
	if client == nil {
		return nil
	}
	return reconcile.ReadNMINewTransactions(ctx, req.DB, req.Lifecycle, client, req.MerchantID, req.PSPID, req.Now)
}

// ReadTransactionsWindow reads NMI's transactions changed in [From, To).
func (r *Rail) ReadTransactionsWindow(ctx context.Context, req reconcile.TransactionsWindowRequest) error {
	client, _ := reconcile.NMIReader(req.Armed)
	if client == nil {
		return nil
	}
	return reconcile.ReadNMITransactionsWindow(ctx, req.DB, req.Lifecycle, client, req.MerchantID, req.PSPID, req.From, req.To, req.Now)
}

// ReadCharge reads the current standing of one NMI transaction back at NMI.
func (r *Rail) ReadCharge(ctx context.Context, armed reconcile.MerchantPullClients, transactionID string, paidAt time.Time) (reconcile.ChargeStanding, error) {
	client, _ := reconcile.NMIReader(armed)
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
		// A refund is a transaction of its own, naming the sale.
		refunds, err := client.ReadRefundTransactions(ctx, transactionID, paidAt)
		if err != nil {
			return reconcile.ChargeStanding{}, err
		}
		out.Reversed = len(refunds) > 0
	}
	return out, nil
}

var (
	_ reconcile.FetcherProvider      = (*Rail)(nil)
	_ reconcile.ReaderProvider       = (*Rail)(nil)
	_ reconcile.HistoryProvider      = (*Rail)(nil)
	_ reconcile.TransactionsProvider = (*Rail)(nil)
	_ reconcile.ChargeReader         = (*Rail)(nil)
)
