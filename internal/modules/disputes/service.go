// Package disputes records every case a processor reports about a charge
// (inquiries, chargebacks, preventions and issuer fraud warnings), keeps a
// charged-back card from being charged again, and evaluates the card
// networks' monitoring programs per PSP from the records, raising findings
// that alert.
package disputes

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jonboulle/clockwork"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/controls"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/destructive"
	"github.com/open-rails/openrails/internal/disputerules"
	"github.com/open-rails/openrails/internal/jobargs"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/modules/subscriptions"
	"github.com/open-rails/openrails/internal/shared/timeutil"
)

// Service records disputes, responds to them and evaluates the monitoring
// programs.
type Service struct {
	DB    *db.DB
	Clock clockwork.Clock
	// Limits are each PSP's declared dispute_ratio_limit, in basis points;
	// nil declares none.
	Limits func(ctx context.Context, psp uuid.UUID) (int64, bool)
	// Admissions, Postures and Lifecycle let protection steps run.
	// Without them, protection waits.
	Admissions *destructive.Admissions
	Postures   interface {
		Read(context.Context, uuid.UUID) (controls.Posture, error)
	}
	Lifecycle *subscriptions.SubscriptionLifecycleService
	Log       *slog.Logger
}

// New is a Service on database.
func New(database *db.DB, clock clockwork.Clock) *Service {
	return &Service{DB: database, Clock: timeutil.FirstClock(clock), Log: slog.New(slog.DiscardHandler)}
}

func (s *Service) now() time.Time { return s.Clock.Now() }

// Report is what a rail reports of one dispute case.
type Report struct {
	PSPID       uuid.UUID
	Rail        models.Rail
	ProviderRef string
	// Payment is the disputed charge; nil when the report matched none.
	Payment *gen.BillingPayment
	// Customer is whom a report matching no charge names; nil when it names
	// none. A charge's own customer wins.
	Customer *uuid.UUID
	Kind     billing.DisputeKind
	Status   billing.DisputeStatus
	// Network is the card network; "" takes the charge's card.
	Network        billing.CardNetwork
	ReasonCode     string
	ProviderReason string
	// Amount and Currency are what is disputed; zero and "" when the report
	// named no currency it could be matched in.
	Amount   int64
	Currency string
	// DisputedAt is when the case opened at the provider; At when this report
	// says what it says. Zero is now.
	DisputedAt time.Time
	At         time.Time
	// Pulled is a report a reconcile pull read, not a provider's notice.
	Pulled bool
	// SyncStatus is the record's provider verification standing; empty defaults
	// to verified (confirmed by a live notice or provider pull).
	SyncStatus models.SyncStatus
}

// Case is a dispute as recorded.
type Case struct {
	gen.BillingDispute
	// BecameChargeback is true when this report made the case a chargeback:
	// its first report as one, or the issuer's escalation of an inquiry.
	BecameChargeback bool
	// Noticed is true when a notice reported a case only a pull had found.
	Noticed bool
}

// ID is the case's typed id.
func (c Case) ID() billing.DisputeID { return billing.DisputeID(c.BillingDispute.ID) }

// Record writes what r reports, in d's transaction (one of its own when d
// holds none). A decided case stays decided; a chargeback stays one. A case
// that becomes a chargeback queues its PSP's monitor, its protection job and its
// customer's review.
func (s *Service) Record(ctx context.Context, d *db.DB, r Report) (Case, error) {
	mid, err := merchant.Require(ctx)
	if err != nil {
		return Case{}, err
	}
	if r.PSPID == uuid.Nil || strings.TrimSpace(r.ProviderRef) == "" {
		return Case{}, errors.New("dispute: PSP and provider reference are required")
	}
	now := s.now()
	at, disputedAt := orNow(r.At, now), orNow(r.DisputedAt, now)
	network := r.Network
	if network == "" && r.Payment != nil {
		network = disputerules.Network(models.DerefStr(r.Payment.CardBrand))
	}
	if network == "" {
		network = billing.NetworkUnknown
	}
	reason := disputerules.Classify(network, r.ReasonCode, r.ProviderReason)
	// Only a chargeback is won, lost or unreported; any other case ends closed.
	if r.Kind != billing.DisputeChargeback && (r.Status == billing.DisputeWon || r.Status == billing.DisputeLost || r.Status == billing.DisputeUnreported) {
		r.Status = billing.DisputeClosed
	}
	if r.Kind == billing.DisputePrevented {
		r.Status = billing.DisputeClosed
	}
	var out Case
	err = d.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		txDB := d.NewWithPgxTx(tx)
		q := txDB.Gen(ctx)
		syncStatus := models.NormalizeSyncStatus(string(r.SyncStatus))
		var syncCheckedAt *time.Time
		if syncStatus != models.SyncStatusUnverified {
			checkedAt := at.UTC()
			syncCheckedAt = &checkedAt
		}
		params := gen.InsertDisputeParams{
			MerchantID: mid.UUID(), PspID: r.PSPID, Rail: string(r.Rail), ProviderRef: strings.TrimSpace(r.ProviderRef),
			Kind: string(r.Kind), Network: string(network), Reason: string(reason),
			ReasonCode: nonEmpty(r.ReasonCode), ProviderReason: nonEmpty(r.ProviderReason),
			Status: string(r.Status), DisputedAt: disputedAt, ObservedVia: observedVia(r),
			SyncStatus: string(syncStatus), SyncCheckedAt: syncCheckedAt,
		}
		if r.Payment != nil {
			params.PaymentID, params.CustomerID = &r.Payment.ID, &r.Payment.CustomerID
		} else {
			params.CustomerID = r.Customer
		}
		if r.Amount > 0 && r.Currency != "" {
			params.Amount, params.Currency = &r.Amount, &r.Currency
		}
		// A case reported as a chargeback is one from when it opened.
		if r.Kind == billing.DisputeChargeback {
			params.ChargebackAt = &disputedAt
		}
		if closes(r.Status) {
			params.ClosedAt = &at
		}
		row, err := q.InsertDispute(ctx, params)
		switch {
		case err == nil:
			out = Case{BillingDispute: row, BecameChargeback: r.Kind == billing.DisputeChargeback}
			if err := recordDisputeEvent(ctx, q, billing.HostEventDisputeCreated, row, disputedAt, "dispute.created:"+row.ID.String()); err != nil {
				return err
			}
			if closes(billing.DisputeStatus(row.Status)) {
				if err := recordDisputeEvent(ctx, q, billing.HostEventDisputeClosed, row, at, "dispute.closed:"+row.ID.String()+":"+row.Status); err != nil {
					return err
				}
			}
		case errors.Is(err, pgx.ErrNoRows):
			existing, err := q.GetDisputeForUpdate(ctx, gen.GetDisputeForUpdateParams{MerchantID: mid.UUID(), PspID: r.PSPID, ProviderRef: params.ProviderRef})
			if err != nil {
				return fmt.Errorf("lock dispute %s: %w", params.ProviderRef, err)
			}
			if existing.Kind == string(billing.DisputeFraudWarning) {
				return fmt.Errorf("dispute %s: the PSP reported a fraud warning under the same reference", params.ProviderRef)
			}
			if out, err = s.update(ctx, q, existing, r, network, reason, at); err != nil {
				return err
			}
			if !closes(billing.DisputeStatus(existing.Status)) && closes(billing.DisputeStatus(out.Status)) {
				if err := recordDisputeEvent(ctx, q, billing.HostEventDisputeClosed, out.BillingDispute, at, "dispute.closed:"+out.BillingDispute.ID.String()+":"+out.Status); err != nil {
					return err
				}
			} else if disputeChanged(existing, out.BillingDispute) {
				if err := recordDisputeEvent(ctx, q, billing.HostEventDisputeUpdated, out.BillingDispute, at,
					"dispute.updated:"+out.BillingDispute.ID.String()+":"+out.Kind+":"+out.Status+":"+at.UTC().Format(time.RFC3339Nano)); err != nil {
					return err
				}
			}
		default:
			return fmt.Errorf("record dispute %s: %w", params.ProviderRef, err)
		}
		if !out.BecameChargeback {
			// A notice of a pulled chargeback no longer waits for arming.
			if out.Noticed && out.Kind == string(billing.DisputeChargeback) && out.RespondedAt == nil {
				return jobargs.QueueDisputeProtection(ctx, txDB, mid.UUID(), out.BillingDispute.ID)
			}
			return nil
		}
		note := ""
		if out.Status == string(billing.DisputeWon) {
			note = "It was won before OpenRails heard of it: nothing was blocked."
		}
		if err := raiseCustomerReview(ctx, txDB, out.BillingDispute, note); err != nil {
			return err
		}
		if err := jobargs.QueueDisputeProtection(ctx, txDB, mid.UUID(), out.BillingDispute.ID); err != nil {
			return err
		}
		return jobargs.QueueDisputeMonitor(ctx, txDB, mid.UUID(), r.PSPID)
	})
	return out, err
}

func (s *Service) update(ctx context.Context, q *gen.Queries, existing gen.BillingDispute, r Report, network billing.CardNetwork, reason billing.DisputeReason, at time.Time) (Case, error) {
	syncStatus := models.NormalizeSyncStatus(string(r.SyncStatus))
	var syncCheckedAt *time.Time
	if syncStatus != models.SyncStatusUnverified {
		checkedAt := at.UTC()
		syncCheckedAt = &checkedAt
	}
	next := gen.UpdateDisputeParams{
		MerchantID: existing.MerchantID, ID: existing.ID, Kind: existing.Kind, Network: existing.Network, Reason: existing.Reason,
		ReasonCode: existing.ReasonCode, ProviderReason: existing.ProviderReason, Amount: existing.Amount, Currency: existing.Currency,
		Status: existing.Status, ChargebackAt: existing.ChargebackAt, ClosedAt: existing.ClosedAt,
		ReversalPaymentID: existing.ReversalPaymentID, RecoveryPaymentID: existing.RecoveryPaymentID,
		ObservedVia: existing.ObservedVia, SyncStatus: string(syncStatus), SyncCheckedAt: syncCheckedAt,
	}
	// A notice of a case a pull found makes it a notice's.
	if !r.Pulled {
		next.ObservedVia = observedVia(r)
	}
	became, escalated := false, false
	if advances(billing.DisputeKind(existing.Kind), r.Kind) {
		escalated = true
		next.Kind = string(r.Kind)
		if r.Kind == billing.DisputeChargeback {
			next.ChargebackAt, became = &at, true
		}
	}
	if network != billing.NetworkUnknown {
		next.Network = string(network)
	}
	if reason != billing.DisputeUnknownReason {
		next.Reason = string(reason)
	}
	if v := nonEmpty(r.ReasonCode); v != nil {
		next.ReasonCode = v
	}
	if v := nonEmpty(r.ProviderReason); v != nil {
		next.ProviderReason = v
	}
	if r.Amount > 0 && r.Currency != "" {
		next.Amount, next.Currency = &r.Amount, &r.Currency
	}
	// A decided case stays decided against a late notice from before the
	// decision; only a new stage, an inquiry escalated, or a provider pull
	// verifying a dirty record reopens or corrects it.
	decided := closes(billing.DisputeStatus(existing.Status))
	dirtyPull := r.Pulled && models.NormalizeSyncStatus(existing.SyncStatus) != models.SyncStatusVerified
	if r.Status != "" && string(r.Kind) == next.Kind && (!decided || escalated || dirtyPull) {
		if next.Kind == string(billing.DisputeChargeback) || (r.Status != billing.DisputeWon && r.Status != billing.DisputeLost && r.Status != billing.DisputeUnreported) {
			next.Status = string(r.Status)
		}
	}
	switch {
	case !closes(billing.DisputeStatus(next.Status)):
		next.ClosedAt = nil
	case next.ClosedAt == nil:
		next.ClosedAt = &at
	}
	row, err := q.UpdateDispute(ctx, next)
	if err != nil {
		return Case{}, fmt.Errorf("update dispute %s: %w", existing.ProviderRef, err)
	}
	// A case recorded before its charge takes the charge once it is recorded
	// (its event kept, blocks.ChargeUnknown): a chargeback's customer review
	// and protection follow then.
	if existing.PaymentID == nil && r.Payment != nil {
		amount, currency := r.Payment.Amount, r.Payment.Currency
		if row.Amount != nil && row.Currency != nil {
			amount, currency = *row.Amount, *row.Currency
		}
		if row, err = q.AttachDisputePayment(ctx, gen.AttachDisputePaymentParams{MerchantID: row.MerchantID, ID: row.ID, PaymentID: r.Payment.ID,
			CustomerID: r.Payment.CustomerID, Amount: amount, Currency: currency, Network: row.Network, Reason: row.Reason}); err != nil {
			return Case{}, fmt.Errorf("attach dispute %s to its charge: %w", existing.ProviderRef, err)
		}
		became = became || row.Kind == string(billing.DisputeChargeback)
	}
	return Case{BillingDispute: row, BecameChargeback: became, Noticed: existing.ObservedVia == "pull" && row.ObservedVia == "notice"}, nil
}

// Link names the payments that took the case's money back (reversal) and
// returned it (recovery); nil leaves each as it is.
func (s *Service) Link(ctx context.Context, d *db.DB, c Case, reversal, recovery *uuid.UUID) error {
	if reversal == nil && recovery == nil {
		return nil
	}
	if err := d.Gen(ctx).LinkDisputePayments(ctx, gen.LinkDisputePaymentsParams{MerchantID: c.MerchantID, ID: c.BillingDispute.ID,
		ReversalPaymentID: reversal, RecoveryPaymentID: recovery}); err != nil {
		return fmt.Errorf("link dispute %s: %w", c.ProviderRef, err)
	}
	return nil
}

// advances reports whether a report of kind moves a case of kind from on:
// an unknown case takes any known kind, an inquiry escalates to a chargeback
// or is prevented; a chargeback and a prevented case keep their kind against
// a stale notice.
func advances(from, kind billing.DisputeKind) bool {
	switch {
	case kind == "" || kind == billing.DisputeUnknownKind || kind == from:
		return false
	case from == billing.DisputeUnknownKind:
		return true
	case from == billing.DisputeInquiry:
		return kind == billing.DisputeChargeback || kind == billing.DisputePrevented
	}
	return false
}

func observedVia(r Report) string {
	if r.Pulled {
		return "pull"
	}
	return "notice"
}

func closes(s billing.DisputeStatus) bool {
	return s == billing.DisputeWon || s == billing.DisputeLost || s == billing.DisputeClosed
}

func orNow(t, now time.Time) time.Time {
	if t.IsZero() {
		return now
	}
	return t.UTC().Truncate(time.Microsecond)
}

func nonEmpty(s string) *string {
	if s = strings.TrimSpace(s); s == "" {
		return nil
	}
	return &s
}
