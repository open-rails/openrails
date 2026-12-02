// Package subscriptionlog writes what a subscription write changed, in the
// writer's transaction: its change log (status, price, card and retry changes), its
// cancellations and the pending import end a decided cancel supersedes, its
// verification, the ownership claims it releases, the stored-card check it
// needs, the park it closes, its MRR (mrrhistory), its revenue schedules' end
// (books) and its ended renewals (renewals). Every writer of
// billing.subscriptions goes through Write; a merchant archive restore writes
// rows as archived and calls none of it.
package subscriptionlog

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/findings"
	"github.com/open-rails/openrails/internal/history"
	"github.com/open-rails/openrails/internal/modules/invoices/renewals"
	"github.com/open-rails/openrails/internal/modules/mrrhistory"
	"github.com/open-rails/openrails/internal/servicelog"
)

// Attribution is who changed a subscription and the decision that did.
type Attribution struct {
	history.Attribution
	// Decision names the change on its history rows; an insert's is created.
	Decision string
	// ProviderEnd is a cancel its provider decided: a read's or notice's end
	// (subscriptions.WithProviderRead), not OpenRails' dunning or a person's.
	ProviderEnd bool
	// PriceMigrationID is the migration whose move a price change is.
	PriceMigrationID *uuid.UUID
}

// By is the context's attribution with decision.
func By(ctx context.Context, decision string) Attribution {
	by := Attribution{Attribution: history.FromContext(ctx), Decision: decision}
	if id, ok := ctx.Value(priceMigrationKey{}).(uuid.UUID); ok {
		by.PriceMigrationID = &id
	}
	return by
}

type priceMigrationKey struct{}

// WithPriceMigration names the price migration whose move the writes under
// ctx make: their price changes are its applied moves.
func WithPriceMigration(ctx context.Context, id uuid.UUID) context.Context {
	return context.WithValue(ctx, priceMigrationKey{}, id)
}

// UnverifiedChannel prefixes the per-schema channel a subscription becoming
// unverified is announced on, "<merchant>:<subscription>".
const UnverifiedChannel = "openrails_unverified:"

// Write locks the rows ids name, runs write (a statement returning the rows
// it wrote, RETURNING *), and records each row's change against its image
// before; a row ids did not name is an insert. All in one transaction.
func Write(ctx context.Context, q *gen.Queries, merchantID uuid.UUID, ids []uuid.UUID, by Attribution,
	write func(q *gen.Queries) ([]gen.BillingSubscription, error)) (rows []gen.BillingSubscription, err error) {
	err = db.Atomic(ctx, q, func(q *gen.Queries) error {
		before := map[uuid.UUID]gen.BillingSubscription{}
		if len(ids) > 0 {
			locked, err := q.LockSubscriptionsForChange(ctx, gen.LockSubscriptionsForChangeParams{MerchantID: merchantID, Ids: sortedUnique(ids)})
			if err != nil {
				return fmt.Errorf("lock subscriptions: %w", err)
			}
			for _, s := range locked {
				before[s.ID] = s
			}
		}
		if rows, err = write(q); err != nil {
			return err
		}
		for i := range rows {
			var old *gen.BillingSubscription
			if s, ok := before[rows[i].ID]; ok {
				old = &s
			}
			if err := Changed(ctx, q, old, &rows[i], by); err != nil {
				return err
			}
		}
		return nil
	})
	return rows, err
}

// WriteIDs is Write for a statement that returns the ids of the rows it
// wrote: their rows are read back under the lock the write holds.
func WriteIDs(ctx context.Context, q *gen.Queries, merchantID uuid.UUID, ids []uuid.UUID, by Attribution,
	write func(q *gen.Queries) ([]uuid.UUID, error)) ([]gen.BillingSubscription, error) {
	return Write(ctx, q, merchantID, ids, by, func(q *gen.Queries) ([]gen.BillingSubscription, error) {
		wrote, err := write(q)
		if err != nil || len(wrote) == 0 {
			return nil, err
		}
		return q.LockSubscriptionsForChange(ctx, gen.LockSubscriptionsForChangeParams{MerchantID: merchantID, Ids: sortedUnique(wrote)})
	})
}

// Changed records what one write changed: old is the row before it, nil for
// an insert; s is the row it wrote.
func Changed(ctx context.Context, q *gen.Queries, old, s *gen.BillingSubscription, by Attribution) error {
	if err := statusTransition(ctx, q, old, s, by); err != nil {
		return err
	}
	if err := billingChanges(ctx, q, old, s, by); err != nil {
		return err
	}
	if err := cancellation(ctx, q, old, s); err != nil {
		return err
	}
	if err := dropPendingImportEnd(ctx, q, old, s, by); err != nil {
		return err
	}
	if old == nil || old.Status != s.Status || !sameTime(old.DeletedAt, s.DeletedAt) {
		if err := verification(ctx, q, s); err != nil {
			return err
		}
	}
	if old != nil && (old.Status != s.Status || !sameTime(old.DeletedAt, s.DeletedAt)) && (s.Status == "canceled" || s.DeletedAt != nil) {
		if err := q.ReleaseOwnershipClaims(ctx, gen.ReleaseOwnershipClaimsParams{MerchantID: s.MerchantID, HolderType: "subscription", HolderIds: []uuid.UUID{s.ID}}); err != nil {
			return fmt.Errorf("release ownership claims of %s: %w", s.ID, err)
		}
	}
	if err := storedCardCheck(ctx, q, old, s); err != nil {
		return err
	}
	if old == nil {
		if err := closeLandedPark(ctx, q, s); err != nil {
			return err
		}
	}
	if err := mrrhistory.Track(ctx, q, old, s); err != nil {
		return err
	}
	if old == nil {
		return nil
	}
	if !sameTime(old.EndedAt, s.EndedAt) || !sameText(old.CancelType, s.CancelType) {
		if err := servicelog.EndSubscription(ctx, q, *s); err != nil {
			return err
		}
	}
	if old.Status != s.Status || !sameTime(old.DeletedAt, s.DeletedAt) {
		if err := renewals.VoidEnded(ctx, q, *s); err != nil {
			return err
		}
	}
	return nil
}

// statusTransition records a status or paid-period change, and an insert.
func statusTransition(ctx context.Context, q *gen.Queries, old, s *gen.BillingSubscription, by Attribution) error {
	p := change(s, "status", by)
	p.ToStatus, p.CancelType, p.ToCurrentPeriodEndsAt = &s.Status, s.CancelType, s.CurrentPeriodEndsAt
	switch {
	case old == nil:
		p.Decision = text("created")
	case old.Status != s.Status || !sameTime(old.CurrentPeriodEndsAt, s.CurrentPeriodEndsAt):
		p.FromStatus, p.FromCurrentPeriodEndsAt = &old.Status, old.CurrentPeriodEndsAt
	default:
		return nil
	}
	if err := q.InsertSubscriptionChange(ctx, p); err != nil {
		return fmt.Errorf("record status transition of %s: %w", s.ID, err)
	}
	return nil
}

// billingChanges records a change of the subscription's price, of its own
// card and of its retry schedule.
func billingChanges(ctx context.Context, q *gen.Queries, old, s *gen.BillingSubscription, by Attribution) error {
	if old == nil {
		return nil
	}
	if s.PriceID != nil && !sameID(old.PriceID, s.PriceID) {
		p := change(s, "price", by)
		p.FromPriceID, p.ToPriceID, p.PriceMigrationID = old.PriceID, s.PriceID, by.PriceMigrationID
		if err := q.InsertSubscriptionChange(ctx, p); err != nil {
			return fmt.Errorf("record price change of %s: %w", s.ID, err)
		}
	}
	if !sameID(old.PaymentMethodID, s.PaymentMethodID) {
		p := change(s, "card_selection", by)
		p.FromPaymentMethodID, p.ToPaymentMethodID = old.PaymentMethodID, s.PaymentMethodID
		if err := q.InsertSubscriptionChange(ctx, p); err != nil {
			return fmt.Errorf("record card selection of %s: %w", s.ID, err)
		}
	}
	if !sameTime(old.NextRetryAt, s.NextRetryAt) || !sameTime(old.LastRetryAt, s.LastRetryAt) || !sameInt(old.RetryAttempts, s.RetryAttempts) ||
		old.TransientRetries != s.TransientRetries || !sameTime(old.GraceEndsAt, s.GraceEndsAt) {
		p := change(s, "retry_schedule", by)
		p.FromNextRetryAt, p.ToNextRetryAt = old.NextRetryAt, s.NextRetryAt
		p.FromLastRetryAt, p.ToLastRetryAt = old.LastRetryAt, s.LastRetryAt
		p.FromRetryAttempts, p.ToRetryAttempts = old.RetryAttempts, s.RetryAttempts
		p.FromTransientRetries, p.ToTransientRetries = &old.TransientRetries, &s.TransientRetries
		p.FromGraceEndsAt, p.ToGraceEndsAt = old.GraceEndsAt, s.GraceEndsAt
		if err := q.InsertSubscriptionChange(ctx, p); err != nil {
			return fmt.Errorf("record retry schedule of %s: %w", s.ID, err)
		}
	}
	return nil
}

// change is a change of kind that the write of s made, dated by its writer.
func change(s *gen.BillingSubscription, kind string, by Attribution) gen.InsertSubscriptionChangeParams {
	return gen.InsertSubscriptionChangeParams{MerchantID: s.MerchantID, SubscriptionID: s.ID, Kind: kind, OccurredAt: s.UpdatedAt,
		Decision: text(by.Decision), Origin: text(by.Origin), Actor: text(by.Actor), Executor: text(by.Executor), OperationID: by.OperationID}
}

// cancellation opens a cancel decision when a subscription becomes
// canceled, and reverses the open one when it leaves canceled. An inserted
// row canceled is a decision when it says when it was decided or ends later.
func cancellation(ctx context.Context, q *gen.Queries, old, s *gen.BillingSubscription) error {
	open := func(at time.Time) error {
		if err := q.OpenSubscriptionCancellation(ctx, gen.OpenSubscriptionCancellationParams{MerchantID: s.MerchantID, SubscriptionID: s.ID, CancelType: s.CancelType, DecidedAt: at}); err != nil {
			return fmt.Errorf("record cancellation of %s: %w", s.ID, err)
		}
		return nil
	}
	switch {
	case old == nil:
		if s.Status == "canceled" && s.DeletedAt == nil && (s.CanceledAt != nil || s.EndedAt != nil && s.EndedAt.After(s.UpdatedAt)) {
			at := s.UpdatedAt
			if s.CanceledAt != nil {
				at = *s.CanceledAt
			}
			return open(at)
		}
	case old.Status == s.Status:
	case s.Status == "canceled":
		return open(s.UpdatedAt)
	case old.Status == "canceled":
		if err := q.ReverseSubscriptionCancellation(ctx, gen.ReverseSubscriptionCancellationParams{MerchantID: s.MerchantID, SubscriptionID: s.ID, ReversedAt: s.UpdatedAt}); err != nil {
			return fmt.Errorf("reverse cancellation of %s: %w", s.ID, err)
		}
	}
	return nil
}

// dropPendingImportEnd drops the end a book left pending on a subscription
// once a cancel that says why decides it by any path but its provider's
// (a chargeback, a refund, a staff or member cancel, dunning): the book's end
// is the weakest evidence. Its provider's own end takes it in the same write
// (subscriptions.SubscriptionRepo.UpdateAt).
func dropPendingImportEnd(ctx context.Context, q *gen.Queries, old, s *gen.BillingSubscription, by Attribution) error {
	if old == nil || by.ProviderEnd || s.Status != "canceled" || s.CancelType == nil || !models.CancelType(*s.CancelType).Reasoned() {
		return nil
	}
	if old.Status == s.Status && sameText(old.CancelType, s.CancelType) {
		return nil
	}
	if err := q.DropPendingImportEnd(ctx, gen.DropPendingImportEndParams{MerchantID: s.MerchantID, SubscriptionID: s.ID}); err != nil {
		return fmt.Errorf("drop the pending import end of %s: %w", s.ID, err)
	}
	return nil
}

// verification keeps an unverified subscription waiting for its read, and
// announces one that starts waiting.
func verification(ctx context.Context, q *gen.Queries, s *gen.BillingSubscription) error {
	if s.Status != "unverified" || s.DeletedAt != nil {
		return q.ForgetSubscriptionUnverified(ctx, gen.ForgetSubscriptionUnverifiedParams{MerchantID: s.MerchantID, SubscriptionID: s.ID})
	}
	n, err := q.TrackSubscriptionUnverified(ctx, gen.TrackSubscriptionUnverifiedParams{MerchantID: s.MerchantID, SubscriptionID: s.ID, UnverifiedAt: s.UpdatedAt})
	if err != nil || n == 0 {
		return err
	}
	return db.Notify(ctx, q, UnverifiedChannel, s.MerchantID.String()+":"+s.ID.String())
}

// storedCardCheck makes the card a live subscription renews on due for a
// check when its renewal, status, card or deletion changed.
func storedCardCheck(ctx context.Context, q *gen.Queries, old, s *gen.BillingSubscription) error {
	if s.DeletedAt != nil || s.CurrentPeriodEndsAt == nil || (s.Status != "active" && s.Status != "past_due" && s.Status != "awaiting_method") {
		return nil
	}
	if old != nil && sameTime(old.CurrentPeriodEndsAt, s.CurrentPeriodEndsAt) && old.Status == s.Status &&
		sameID(old.PaymentMethodID, s.PaymentMethodID) && sameTime(old.DeletedAt, s.DeletedAt) {
		return nil
	}
	card, err := Card(ctx, q, *s)
	if err != nil || card == nil {
		return err
	}
	return q.MarkStoredCardCheck(ctx, gen.MarkStoredCardCheckParams{MerchantID: s.MerchantID, PaymentMethodID: *card})
}

// Card is the card a subscription renews on: its own, else, engine-collected
// on NMI or Stripe, its customer's default card in its price's currency.
func Card(ctx context.Context, q *gen.Queries, s gen.BillingSubscription) (*uuid.UUID, error) {
	if s.PaymentMethodID != nil {
		return s.PaymentMethodID, nil
	}
	if s.PriceID == nil || (s.Rail != "nmi" && s.Rail != "stripe") || (s.CollectionPolicy != "engine" && s.CollectionPolicy != "nmi_schedule") {
		return nil, nil
	}
	card, err := q.GetSubscriptionDefaultCard(ctx, gen.GetSubscriptionDefaultCardParams{MerchantID: s.MerchantID, CustomerID: s.CustomerID, PriceID: *s.PriceID})
	if db.IsNotFound(err) {
		return nil, nil
	}
	return card, err
}

// closeLandedPark releases the park of a provider subscription that landed,
// and its records on its park's findings.
func closeLandedPark(ctx context.Context, q *gen.Queries, s *gen.BillingSubscription) error {
	if s.RailSubscriptionKey == nil || s.DeletedAt != nil {
		return nil
	}
	refs, err := q.ReleaseLandedParks(ctx, gen.ReleaseLandedParksParams{MerchantID: s.MerchantID, PspID: s.PspID, RailSubscriptionKey: *s.RailSubscriptionKey})
	if err != nil || len(refs) == 0 {
		return err
	}
	_, err = findings.ClearWith(ctx, q, s.MerchantID, func(q *gen.Queries) ([]gen.BillingOperatorFindingRecord, error) {
		return q.ListLandedParkSubjects(ctx, gen.ListLandedParkSubjectsParams{MerchantID: s.MerchantID, PspID: s.PspID, SubscriptionRefs: refs})
	})
	return err
}

func text(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}

func sameTime(a, b *time.Time) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	return a.Equal(*b)
}

func sameText(a, b *string) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	return *a == *b
}

func sameID(a, b *uuid.UUID) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	return *a == *b
}

func sameInt(a, b *int32) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	return *a == *b
}

func sortedUnique(ids []uuid.UUID) []uuid.UUID {
	out := slices.Clone(ids)
	slices.SortFunc(out, func(a, b uuid.UUID) int { return strings.Compare(a.String(), b.String()) })
	return slices.Compact(out)
}

// AccessShortened records that a read of its provider ended access a book
// supplied the subscription earlier: from the book's end (nil: open-ended)
// to the read's, at at.
func AccessShortened(ctx context.Context, q *gen.Queries, merchantID, subscriptionID uuid.UUID, from *time.Time, to, at time.Time, by Attribution) error {
	if err := q.InsertSubscriptionChange(ctx, gen.InsertSubscriptionChangeParams{MerchantID: merchantID, SubscriptionID: subscriptionID, Kind: "access",
		OccurredAt: at, Decision: text(by.Decision), FromGraceEndsAt: from, ToGraceEndsAt: &to,
		Origin: text(by.Origin), Actor: text(by.Actor), Executor: text(by.Executor), OperationID: by.OperationID}); err != nil {
		return fmt.Errorf("record access shortened of %s: %w", subscriptionID, err)
	}
	return nil
}

// CardVersion records a new version of a card as a change of every live
// subscription renewing on it, attributed to by (else to source).
func CardVersion(ctx context.Context, q *gen.Queries, merchantID, customerID, methodID, versionID uuid.UUID, kind, source string, by Attribution) error {
	origin, executor := by.Origin, by.Executor
	if origin == "" {
		origin = source
	}
	if executor == "" {
		executor = source
	}
	return q.RecordCardVersionChanges(ctx, gen.RecordCardVersionChangesParams{MerchantID: merchantID, CustomerID: customerID, PaymentMethodID: methodID,
		VersionID: versionID, Kind: kind, Origin: text(origin), Actor: text(by.Actor), Executor: text(executor), OperationID: by.OperationID})
}

// DefaultCardChanged records a customer's default card in a currency moving
// from one card to another as a change of every live subscription following
// it, and makes the new default due for a check.
func DefaultCardChanged(ctx context.Context, q *gen.Queries, merchantID, customerID uuid.UUID, currency string, from, to *uuid.UUID, by Attribution) error {
	if sameID(from, to) {
		return nil
	}
	if err := q.RecordDefaultCardChanges(ctx, gen.RecordDefaultCardChangesParams{MerchantID: merchantID, CustomerID: customerID, Currency: currency,
		FromPaymentMethodID: from, ToPaymentMethodID: to, Origin: text(by.Origin), Actor: text(by.Actor), Executor: text(by.Executor), OperationID: by.OperationID}); err != nil {
		return fmt.Errorf("record default card change: %w", err)
	}
	if to == nil {
		return nil
	}
	return q.MarkStoredCardCheck(ctx, gen.MarkStoredCardCheckParams{MerchantID: merchantID, PaymentMethodID: *to})
}

// ReleaseInactiveDefault clears the card from every currency it is a
// customer's default in once it is no longer active. Every writer that moves
// a card out of active calls it in the same transaction.
func ReleaseInactiveDefault(ctx context.Context, q *gen.Queries, merchantID, methodID uuid.UUID) error {
	released, err := q.ReleaseInactiveDefaults(ctx, gen.ReleaseInactiveDefaultsParams{MerchantID: merchantID, PaymentMethodID: methodID})
	if err != nil {
		return fmt.Errorf("release inactive default card %s: %w", methodID, err)
	}
	for _, r := range released {
		if err := DefaultCardChanged(ctx, q, merchantID, r.CustomerID, r.Currency, &methodID, nil, Attribution{}); err != nil {
			return err
		}
	}
	return nil
}
