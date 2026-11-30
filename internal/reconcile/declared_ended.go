package reconcile

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/modules/subscriptions"
)

// endedLane lands a book's new ended subscriptions that nothing else in the
// book touches, all at once: written as their source ended them, with no
// charge in the book, no product held for a schedule that may still bill,
// and a provider id no other fact names. Each takes the writes the per-fact
// path gives it, in the same order on its row; one a unique key refuses goes
// back to that path.
type endedLane struct {
	facts []endedFact
	// named counts the book's facts by provider id; charged are the
	// subscriptions its transactions name.
	named   map[providerKey]int
	charged map[string]bool
}

type endedFact struct {
	i                      int
	f                      *DeclaredSubscriptionFact
	price                  gen.BillingPrice
	periodStart, periodEnd *time.Time
	claimed, priced        bool
	row                    gen.CreateSubscriptionParams
}

// takes reports whether a new fact's row lands in the lane.
func (l *endedLane) takes(f *DeclaredSubscriptionFact, held bool, unproven string) bool {
	return f.End != nil && !held && f.AcceptedSchedule == nil && unproven == "" &&
		l.named[providerKeyOf(f)] == 1 && !l.charged[f.RailSubscriptionID]
}

func (l *endedLane) add(e endedFact) { l.facts = append(l.facts, e) }

// endedRow is a canceled row as ImportEndedSubscriptions reads it.
type endedRow struct {
	Ord                           int        `json:"ord"`
	ID                            uuid.UUID  `json:"id"`
	CustomerID                    uuid.UUID  `json:"customer_id"`
	ProductID                     uuid.UUID  `json:"product_id"`
	PriceID                       *uuid.UUID `json:"price_id"`
	AccessDurationHoursSnapshot   *int32     `json:"access_duration_hours_snapshot"`
	ProviderAccessDefaultSnapshot bool       `json:"provider_access_default_snapshot"`
	StartedAt                     time.Time  `json:"started_at"`
	EndedAt                       *time.Time `json:"ended_at"`
	CurrentPeriodStartsAt         *time.Time `json:"current_period_starts_at"`
	CurrentPeriodEndsAt           *time.Time `json:"current_period_ends_at"`
	Rail                          string     `json:"rail"`
	RailSubscriptionID            string     `json:"rail_subscription_id"`
	CancelFeedback                *string    `json:"cancel_feedback"`
	CancelType                    *string    `json:"cancel_type"`
	CanceledAt                    *time.Time `json:"canceled_at"`
	CreatedAt                     time.Time  `json:"created_at"`
	UpdatedAt                     time.Time  `json:"updated_at"`
	PspID                         uuid.UUID  `json:"psp_id"`
	CollectionPolicy              string     `json:"collection_policy"`
	FactsAuthority                string     `json:"facts_authority"`
	EndKnown                      bool       `json:"end_known"`
}

// micros is t as the database stores it: whole microseconds.
func micros(t time.Time) time.Time { return t.Truncate(time.Microsecond) }

func microsPtr(t *time.Time) *time.Time {
	if t == nil {
		return nil
	}
	at := micros(*t)
	return &at
}

func endedRowOf(ord int, p gen.CreateSubscriptionParams) endedRow {
	return endedRow{Ord: ord, ID: p.ID, CustomerID: p.CustomerID, ProductID: p.ProductID, PriceID: p.PriceID,
		AccessDurationHoursSnapshot: p.AccessDurationHoursSnapshot, ProviderAccessDefaultSnapshot: p.ProviderAccessDefaultSnapshot,
		StartedAt: micros(p.StartedAt), EndedAt: microsPtr(p.EndedAt), CurrentPeriodStartsAt: microsPtr(p.CurrentPeriodStartsAt),
		CurrentPeriodEndsAt: microsPtr(p.CurrentPeriodEndsAt), Rail: p.Rail, RailSubscriptionID: p.RailSubscriptionID,
		CancelFeedback: p.CancelFeedback, CancelType: p.CancelType, CanceledAt: microsPtr(p.CanceledAt),
		CreatedAt: micros(p.CreatedAt), UpdatedAt: micros(p.UpdatedAt), PspID: p.PspID, CollectionPolicy: p.CollectionPolicy,
		FactsAuthority: p.FactsAuthority, EndKnown: !p.EndUnknown}
}

// land writes the lane's rows and what each takes, and returns the facts it
// gave back to the per-fact path, in the book's order.
func (l *endedLane) land(ctx context.Context, logger *slog.Logger, database *db.DB, merchantID uuid.UUID, authority FactsAuthority, asOf time.Time,
	txns []RemoteTransaction, book *DeclaredBook, claims *EndClaims, out map[string]DeclaredOutcome) ([]int, error) {
	if len(l.facts) == 0 {
		return nil, nil
	}
	q := database.Gen(ctx)
	rows := make([]endedRow, len(l.facts))
	for k := range l.facts {
		e := &l.facts[k]
		e.row = declaredCanceledRow(merchantID, e.f, e.price, e.periodStart, e.periodEnd, authority, asOf)
		rows[k] = endedRowOf(k, e.row)
	}
	raw, err := json.Marshal(rows)
	if err != nil {
		return nil, err
	}
	// The rows and their unknown starts land in one savepoint, as each does
	// alone; a refused statement gives every fact back.
	landed := map[uuid.UUID]bool{}
	err = database.RunInTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		txq := db.NewWithPgxTx(logger, tx).Gen(ctx)
		ids, err := txq.ImportEndedSubscriptions(ctx, gen.ImportEndedSubscriptionsParams{MerchantID: merchantID, Rows: raw})
		if err != nil {
			return err
		}
		var unknown []uuid.UUID
		for _, id := range ids {
			landed[id] = true
		}
		for _, e := range l.facts {
			if landed[e.row.ID] && e.f.StartUnknown {
				unknown = append(unknown, e.row.ID)
			}
		}
		if len(unknown) == 0 {
			return nil
		}
		return txq.MarkSubscriptionsStartUnknown(ctx, gen.MarkSubscriptionsStartUnknownParams{MerchantID: merchantID, Ids: unknown})
	})
	if err != nil {
		var pgErr interface{ SQLState() string }
		if !errors.As(err, &pgErr) {
			return nil, fmt.Errorf("declared import: land the ended subscriptions: %w", err)
		}
		landed = map[uuid.UUID]bool{}
	}
	var retry []int
	var evidence []stampRow
	var linked, methods, derived []uuid.UUID
	var derivedAt []time.Time
	var ids []uuid.UUID
	for _, e := range l.facts {
		if !landed[e.row.ID] {
			retry = append(retry, e.i)
			continue
		}
		ids = append(ids, e.row.ID)
		if f := e.f; len(f.Evidence) > 0 || f.DunningRetries > 0 || f.DunningLastRetryAt != nil {
			row := stampRow{ID: e.row.ID, RetryAttempts: int64(f.DunningRetries), LastRetryAt: microsPtr(f.DunningLastRetryAt)}
			if raw := nilIfEmptyBytes(f.Evidence); raw != nil {
				text := string(raw)
				row.GatewayResponse = &text
			}
			evidence = append(evidence, row)
		}
		if pm := e.f.PaymentMethodID; pm != nil && *pm != uuid.Nil {
			linked, methods = append(linked, e.row.ID), append(methods, *pm)
		}
		if e.periodStart != nil {
			derived, derivedAt = append(derived, e.row.ID), append(derivedAt, *e.periodStart)
		}
	}
	if len(ids) == 0 {
		return retry, nil
	}
	if len(evidence) > 0 {
		raw, err := json.Marshal(evidence)
		if err != nil {
			return nil, err
		}
		if err := q.StampImportedSubscriptionsEvidence(ctx, gen.StampImportedSubscriptionsEvidenceParams{MerchantID: merchantID, Rows: raw}); err != nil {
			return nil, fmt.Errorf("declared import: stamp the ended subscriptions' evidence: %w", err)
		}
	}
	if len(linked) > 0 {
		if err := q.LinkImportedSubscriptionsPaymentMethods(ctx, gen.LinkImportedSubscriptionsPaymentMethodsParams{MerchantID: merchantID, Ids: linked, PaymentMethodIds: methods}); err != nil {
			return nil, fmt.Errorf("declared import: link the ended subscriptions' payment methods: %w", err)
		}
	}
	subs, err := subscriptions.NewSubscriptionRepo(database).ListByIDs(ctx, ids)
	if err != nil {
		return nil, fmt.Errorf("declared import: load the ended subscriptions: %w", err)
	}
	byID := make(map[uuid.UUID]*models.Subscription, len(subs))
	for _, sub := range subs {
		byID[sub.ID] = sub
	}
	var findings []newFinding
	claimed := gen.RecordEndClaimsParams{MerchantID: merchantID, ClaimedAt: claims.asOf, DueAt: claims.asOf}
	for _, e := range l.facts {
		if !landed[e.row.ID] {
			continue
		}
		f, sub := e.f, byID[e.row.ID]
		if sub == nil {
			return nil, fmt.Errorf("declared import: load %s: %w", e.row.ID, pgx.ErrNoRows)
		}
		book.create(sub)
		if !e.priced || f.StartUnknown || f.EndUnknown {
			unknowns, err := importUnknownFindings(sub, f, txns)
			if err != nil {
				return nil, fmt.Errorf("declared import: record what %s does not know: %w", f.SourceID, err)
			}
			findings = append(findings, unknowns...)
		}
		if e.claimed {
			claimed.SubscriptionIds = append(claimed.SubscriptionIds, sub.ID)
			claimed.PspIds = append(claimed.PspIds, sub.PspID)
			claimed.Kinds = append(claimed.Kinds, string(f.End.Reason))
			claimed.EndedAts = append(claimed.EndedAts, f.End.At.UTC())
		}
		o := DeclaredOutcome{Code: DeclaredImported, SubscriptionID: sub.ID}
		if !f.EndUnknown {
			end := f.End.At.UTC()
			o.ServiceEndedAt = &end
		}
		out[f.SourceID] = o
	}
	if len(findings) > 0 {
		for k := range findings {
			findings[k].Ord = k
		}
		raw, err := json.Marshal(findings)
		if err != nil {
			return nil, err
		}
		if err := q.InsertNewSubscriptionFindings(ctx, gen.InsertNewSubscriptionFindingsParams{MerchantID: merchantID, Rows: raw}); err != nil {
			return nil, fmt.Errorf("declared import: record what the ended subscriptions do not know: %w", err)
		}
	}
	if len(claimed.SubscriptionIds) > 0 {
		if err := q.RecordEndClaims(ctx, claimed); err != nil {
			return nil, fmt.Errorf("declared import: record the ended subscriptions' end claims: %w", err)
		}
	}
	if len(derived) > 0 {
		if err := q.MarkSubscriptionsPeriodStartDerived(ctx, gen.MarkSubscriptionsPeriodStartDerivedParams{MerchantID: merchantID, Ids: derived, PeriodStartsAts: derivedAt}); err != nil {
			return nil, fmt.Errorf("declared import: mark the ended subscriptions' derived periods: %w", err)
		}
	}
	return retry, nil
}

// stampRow is one row's StampImportedSubscriptionEvidence; its payload is
// the JSON text the row is given.
type stampRow struct {
	ID              uuid.UUID  `json:"id"`
	GatewayResponse *string    `json:"gateway_response"`
	RetryAttempts   int64      `json:"retry_attempts"`
	LastRetryAt     *time.Time `json:"last_retry_at"`
}
