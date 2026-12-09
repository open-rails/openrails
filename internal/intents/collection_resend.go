package intents

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/decline"
	"github.com/open-rails/openrails/internal/logx"
	"github.com/open-rails/openrails/internal/modules/payments"
	"github.com/open-rails/openrails/internal/modules/subscriptions"
	"github.com/open-rails/openrails/internal/rails"
)

// Stripe engine charges may retry the original idempotency key after a settle
// delay and within its documented retention window. NMI submissions only read
// receipts: empty Query API results do not prove nonexecution. ClockMargin
// widens read windows for clock skew between replicas and the gateway.
const (
	LostSubmissionSettle     = 5 * time.Minute
	MaxLostSubmissionResends = 2
	ClockMargin              = 2 * time.Minute
	resendArmedKey           = "resend_armed"
	duplicateRefusedKey      = "duplicate_refused_at"
	// SubmittedDBAtKey is stamped on the database's clock when the submission
	// fence commits; Stripe replay retention compares only against DB now().
	SubmittedDBAtKey = "submitted_db_at"
	// Stripe may prune idempotency keys after 24 hours. Include the existing
	// clock margin and provider-call hold rather than start a resend at expiry.
	stripeIdempotencyRetention = 24 * time.Hour
	stripeReplayWindow         = stripeIdempotencyRetention - ClockMargin - ProviderCallHold
)

func resentKey(attempt int) string { return fmt.Sprintf("resent_%d_at", attempt) }

// SubmissionHistory is the operation's submission fences: the original and
// each resend, with the time of the latest.
type SubmissionHistory struct {
	Resends int
	Armed   int
	First   time.Time
	Latest  time.Time
}

func LoadSubmissionHistory(in gen.BillingAction) (SubmissionHistory, error) {
	raw := EvidenceString(in, "submitted_at")
	if raw == "" {
		return SubmissionHistory{}, errors.New("operation has no submission fence")
	}
	latest, err := time.Parse(time.RFC3339Nano, raw)
	if err != nil {
		return SubmissionHistory{}, fmt.Errorf("submission fence is unreadable: %w", err)
	}
	h := SubmissionHistory{First: latest, Latest: latest, Armed: evidenceInt(in, resendArmedKey)}
	for n := 1; ; n++ {
		raw := EvidenceString(in, resentKey(n))
		if raw == "" {
			break
		}
		at, err := time.Parse(time.RFC3339Nano, raw)
		if err != nil {
			return SubmissionHistory{}, fmt.Errorf("resend fence is unreadable: %w", err)
		}
		h.Resends, h.Latest = n, at
	}
	return h, nil
}

// Settled reports whether an unresolved submission has passed the observation
// delay. It does not make absent provider records proof of nonexecution.
func (h SubmissionHistory) Settled(now time.Time) bool {
	return !now.Before(h.Latest.Add(LostSubmissionSettle))
}

// StripeReplaySafe bounds retransmission, not receipt reads. A request whose
// original key may have expired remains unresolved instead of creating another
// PaymentIntent from an empty provider lookup.
func (h SubmissionHistory) StripeReplaySafe(now time.Time) bool {
	return !h.First.IsZero() && !now.Before(h.First) && now.Before(h.First.Add(stripeReplayWindow))
}

// StripeReplaySafe reports whether the submitted Stripe operation is still
// inside Stripe's 24h idempotency key retention window on the database's clock.
// Comparing the DB-stamped submission fence against PostgreSQL now() prevents a
// replica with a skewed application clock from replaying a pruned key or
// releasing an operation before retention elapses.
func (s *Store) StripeReplaySafe(ctx context.Context, in gen.BillingAction) (bool, error) {
	return s.db.Gen(ctx).IsActionStripeReplaySafe(ctx, gen.IsActionStripeReplaySafeParams{
		ID:            in.ID,
		MerchantID:    in.MerchantID,
		WindowSeconds: stripeReplayWindow.Seconds(),
	})
}

// RecordDuplicateRefusal marks that NMI refused the charge as a duplicate of
// a recent one. Such an operation is never resent.
func (s *Store) RecordDuplicateRefusal(ctx context.Context, in gen.BillingAction, at time.Time) error {
	status, token, err := claimForRow(ctx, in)
	if err != nil {
		return err
	}
	_, err = s.recordProgressIfAbsentWithClaim(ctx, in.ID, status, token, duplicateRefusedKey, at.UTC().Format(time.RFC3339Nano))
	return err
}

// DuplicateRefusedAt is when NMI refused the operation as a duplicate.
func DuplicateRefusedAt(in gen.BillingAction) (time.Time, bool) {
	at, err := time.Parse(time.RFC3339Nano, EvidenceString(in, duplicateRefusedKey))
	return at, err == nil
}

// ArmLostSubmissionResend arms one Stripe replay of the original idempotency
// key after its retention and observation checks.
func (s *Store) ArmLostSubmissionResend(ctx context.Context, in gen.BillingAction, attempt int) error {
	if in.Rail != "stripe" {
		return errors.New("only Stripe engine payments support idempotent resubmission")
	}
	if attempt < 1 || attempt > MaxLostSubmissionResends {
		return errors.New("resend attempt is outside the cap")
	}
	token, err := ClaimTokenForRow(ctx, in)
	if err != nil {
		return err
	}
	n, err := s.db.Gen(ctx).ArmActionResend(ctx, gen.ArmActionResendParams{
		ID:            in.ID,
		MerchantID:    in.MerchantID,
		Attempt:       int32(attempt),
		ClaimToken:    token,
		WindowSeconds: stripeReplayWindow.Seconds(),
	})
	if err != nil {
		return err
	}
	if n != 1 {
		return fmt.Errorf("resend arming rejected a changed or completed operation: %w", ErrClaimLost)
	}
	return nil
}

// BeginLostSubmissionResend is the fence for one armed resend. Only its
// writer may send; a crash after it counts toward the cap. The proof it mints
// stays bound to the operation's original fence and to this claim.
func (s *Store) BeginLostSubmissionResend(ctx context.Context, in gen.BillingAction, attempt int, now time.Time) (CollectionNonexecutionProof, bool, error) {
	if in.Rail != "stripe" || (in.IntentType != subscriptions.TypeSubscriptionCollection && in.IntentType != TypeInvoiceCollection) {
		return CollectionNonexecutionProof{}, false, errors.New("only Stripe engine collections resend lost submissions")
	}
	if attempt < 1 || attempt > MaxLostSubmissionResends || evidenceInt(in, resendArmedKey) != attempt {
		return CollectionNonexecutionProof{}, false, errors.New("resend is not armed")
	}
	binding, err := collectionBinding(in)
	if err != nil {
		return CollectionNonexecutionProof{}, false, err
	}
	status, token, err := claimForRow(ctx, in)
	if err != nil {
		return CollectionNonexecutionProof{}, false, err
	}
	first, err := s.recordProgressIfAbsentWithClaim(ctx, in.ID, status, token, resentKey(attempt), now.UTC().Format(time.RFC3339Nano))
	if err != nil || !first {
		return CollectionNonexecutionProof{}, false, err
	}
	return CollectionNonexecutionProof{binding: binding, submittedAt: EvidenceString(in, "submitted_at"), claim: token}, true, nil
}

// BeginLostSaleResend is the claim-fenced resend fence for an armed Stripe card
// sale resend. Only its writer may send; a crash after it counts toward the cap.
func (s *Store) BeginLostSaleResend(ctx context.Context, in gen.BillingAction, attempt int, now time.Time) (bool, error) {
	if in.Rail != "stripe" || in.IntentType != payments.TypeCardSale {
		return false, errors.New("only Stripe card sales resend lost submissions")
	}
	if attempt < 1 || attempt > MaxLostSubmissionResends || evidenceInt(in, resendArmedKey) != attempt {
		return false, errors.New("resend is not armed")
	}
	status, token, err := claimForRow(ctx, in)
	if err != nil {
		return false, err
	}
	return s.recordProgressIfAbsentWithClaim(ctx, in.ID, status, token, resentKey(attempt), now.UTC().Format(time.RFC3339Nano))
}

// BeginLostInitialMembershipResend is the claim-fenced resend fence for an armed
// Stripe initial membership or engine upgrade resend. The proof it mints carries
// this claim's token so a stale fence holder cannot close a newer resend.
func (s *Store) BeginLostInitialMembershipResend(ctx context.Context, in gen.BillingAction, attempt int, now time.Time) (InitialMembershipNonexecutionProof, bool, error) {
	if in.Rail != "stripe" || in.IntentType != subscriptions.TypeInitialMembership {
		return InitialMembershipNonexecutionProof{}, false, errors.New("only Stripe initial memberships resend lost submissions")
	}
	if attempt < 1 || attempt > MaxLostSubmissionResends || evidenceInt(in, resendArmedKey) != attempt {
		return InitialMembershipNonexecutionProof{}, false, errors.New("resend is not armed")
	}
	binding, err := collectionBinding(in)
	if err != nil {
		return InitialMembershipNonexecutionProof{}, false, err
	}
	status, token, err := claimForRow(ctx, in)
	if err != nil {
		return InitialMembershipNonexecutionProof{}, false, err
	}
	first, err := s.recordProgressIfAbsentWithClaim(ctx, in.ID, status, token, resentKey(attempt), now.UTC().Format(time.RFC3339Nano))
	if err != nil || !first {
		return InitialMembershipNonexecutionProof{}, false, err
	}
	return InitialMembershipNonexecutionProof{binding: binding, claim: token}, true, nil
}

// ReadNMIOrderAttempts reads this attempt's transactions under the
// obligation's shared order from its accepted account.
func ReadNMIOrderAttempts(ctx context.Context, in gen.BillingAction, railReg *rails.Registry) (rails.OrderAttempts, error) {
	p, err := decodeCollectedTerms(in)
	if err != nil {
		return rails.OrderAttempts{}, err
	}
	target, err := intentPSPTarget(in)
	if err != nil {
		return rails.OrderAttempts{}, err
	}
	checkout, ok := rails.As[rails.CardCheckoutAdapter](railReg, target.Rail)
	if !ok {
		return rails.OrderAttempts{}, errors.New("card checkout adapter is not configured")
	}
	return checkout.ReadOrderAttempts(
		ctx, target, p.OrderReference, subscriptions.SubscriptionCollectionDescription(in.ID),
		p.AmountMinor, p.Currency, p.Instrument.RailCustomerRef, p.Instrument.RailMethodRef, p.Instrument.Proxied(),
	)
}

// CustomerIssuerRead bounds the issuer read of a decline a customer waits on;
// other reads take the client's own timeout.
const CustomerIssuerRead = 2 * time.Second

// ReadNMIIssuerAnswer is the issuer's answer to a declined transaction of the
// operation's accepted account, read from the Query API; empty when the read
// fails, which leaves NMI's own code to classify the decline. customer: the
// customer is waiting, so the read gives up after CustomerIssuerRead.
func ReadNMIIssuerAnswer(ctx context.Context, logger *slog.Logger, in gen.BillingAction, railReg *rails.Registry, transactionID string, customer bool) decline.Evidence {
	target, err := intentPSPTarget(in)
	if err != nil {
		logger.WarnContext(ctx, "NMI decline classified without the issuer's answer", "transaction_id", transactionID, logx.Err(err))
		return decline.Evidence{}
	}
	checkout, ok := rails.As[rails.CardCheckoutAdapter](railReg, target.Rail)
	if !ok {
		logger.WarnContext(ctx, "NMI decline classified without the issuer's answer", "transaction_id", transactionID)
		return decline.Evidence{}
	}
	return checkout.ReadIssuerAnswer(ctx, target, transactionID, customer)
}

// ReadNMIVaultTransactions reads every transaction on the operation's frozen
// vault since since, of any order and outcome.
func ReadNMIVaultTransactions(ctx context.Context, in gen.BillingAction, railReg *rails.Registry, since time.Time) ([]rails.VaultTransaction, error) {
	p, err := decodeCollectedTerms(in)
	if err != nil {
		return nil, err
	}
	if p.Instrument.Proxied() || p.Instrument.RailCustomerRef == "" {
		return nil, errors.New("operation has no NMI vault to read")
	}
	target, err := intentPSPTarget(in)
	if err != nil {
		return nil, err
	}
	checkout, ok := rails.As[rails.CardCheckoutAdapter](railReg, target.Rail)
	if !ok {
		return nil, errors.New("card checkout adapter is not configured")
	}
	return checkout.ReadVaultTransactions(ctx, target, p.Instrument.RailCustomerRef, since)
}

func evidenceInt(in gen.BillingAction, key string) int {
	var evidence map[string]json.RawMessage
	if json.Unmarshal(in.ResultEvidence, &evidence) != nil {
		return 0
	}
	var value int
	_ = json.Unmarshal(evidence[key], &value)
	return value
}
