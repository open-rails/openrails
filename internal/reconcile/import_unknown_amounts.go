package reconcile

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jonboulle/clockwork"
	"github.com/riverqueue/river"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/modules/subscriptions"
	"github.com/open-rails/openrails/internal/shared/moneyutil"
)

// A subscription an import landed without its price or start waits for
// them: the book's own facts never stand in. The import queues a read of the
// provider's record (an NMI schedule's plan, start date and charges, read in
// batches: psp_reads); a later book stating them fills them in too. Either
// restates its MRR history from its start.

const (
	// FindingPriceUnknown is an imported subscription whose price its
	// source did not record: it adds no MRR and is not decided until the
	// price is known.
	FindingPriceUnknown = "life.import.price_unknown"
	// FindingStartUnknown is an imported subscription whose start its source
	// did not record: its MRR opens at the earliest evidence the import held.
	FindingStartUnknown = "life.import.start_unknown"
	// FindingEndUnknown is an imported subscription its source recorded as
	// ended without a date: it adds no MRR and no churn until it is dated.
	FindingEndUnknown = "life.import.end_unknown"
)

// KindImportRecovery reads what an import's subscriptions did not know from
// their providers.
const KindImportRecovery = "openrails.import_recovery"

// ImportRecoveryArgs names the subscriptions one import landed without their
// price or start, and the sales it landed without their amount.
type ImportRecoveryArgs struct {
	MerchantID    uuid.UUID   `json:"merchant_id"`
	Subscriptions []uuid.UUID `json:"subscriptions,omitempty"`
	Purchases     []uuid.UUID `json:"purchases,omitempty"`
}

func (ImportRecoveryArgs) Kind() string { return KindImportRecovery }

func (ImportRecoveryArgs) InsertOpts() river.InsertOpts { return river.InsertOpts{Queue: "billing"} }

func unknownSubject(id uuid.UUID) string { return "subscription:" + id.String() }

// recordImportUnknowns keeps a finding for each fact the import landed
// unknown. A declared receipt of a subscription without its price is named:
// no bill holds it until the price is known, and a later import records it.
func recordImportUnknowns(ctx context.Context, q *gen.Queries, sub *models.Subscription, f *DeclaredSubscriptionFact, txns []RemoteTransaction) error {
	findings, err := importUnknownFindings(sub, f, txns)
	if err != nil {
		return err
	}
	for _, n := range findings {
		if _, err := q.UpsertReconciliationFinding(ctx, gen.UpsertReconciliationFindingParams{MerchantID: sub.MerchantID,
			FindingType: n.FindingType, SubjectKey: n.SubjectKey, Severity: n.Severity, Status: n.Status,
			RecommendedAction: &n.RecommendedAction, Evidence: n.Evidence}); err != nil {
			return err
		}
	}
	return nil
}

// newFinding is a PSP-less finding of a subscription, as
// InsertNewSubscriptionFindings reads it.
type newFinding struct {
	Ord               int             `json:"ord"`
	FindingType       string          `json:"finding_type"`
	SubjectKey        string          `json:"subject_key"`
	Severity          string          `json:"severity"`
	Status            string          `json:"status"`
	RecommendedAction string          `json:"recommended_action"`
	Evidence          json.RawMessage `json:"evidence"`
}

// importUnknownFindings are the findings recordImportUnknowns keeps.
func importUnknownFindings(sub *models.Subscription, f *DeclaredSubscriptionFact, txns []RemoteTransaction) ([]newFinding, error) {
	var out []newFinding
	add := func(kind string, fields map[string]any, action string) error {
		evidence, err := unknownEvidence(sub, fields)
		if err != nil {
			return err
		}
		out = append(out, newFinding{FindingType: kind, SubjectKey: unknownSubject(sub.ID), Severity: string(SeverityMedium),
			Status: string(FindingStatusRequiresReview), RecommendedAction: action, Evidence: evidence})
		return nil
	}
	if f.PriceID == uuid.Nil {
		var receipts []string
		for _, t := range txns {
			if t.SubscriptionID == f.RailSubscriptionID && t.TransactionID != "" {
				receipts = append(receipts, t.TransactionID)
			}
		}
		if err := add(FindingPriceUnknown, map[string]any{"product_id": billing.ProductID(sub.ProductID).String(), "receipts": receipts},
			"Its source did not record this subscription's price: it adds no MRR and is not decided until the price is known. OpenRails reads an NMI schedule's plan; otherwise map the provider's plan to a price or declare the price in a later import, which also records the receipts named here."); err != nil {
			return nil, err
		}
	}
	if sub.StartedAt == nil && sub.FirstSeenAt != nil {
		if err := add(FindingStartUnknown, map[string]any{"first_seen": sub.FirstSeenAt.UTC().Format(time.RFC3339)}, startUnknownAction); err != nil {
			return nil, err
		}
	}
	if sub.LastSeenAt != nil {
		if err := add(FindingEndUnknown, map[string]any{"last_seen": sub.LastSeenAt.UTC().Format(time.RFC3339)},
			"Its source recorded that this subscription ended, not when: its end is stored as unknown. It grants nothing and adds no MRR and no churn; the latest evidence that it was live is last_seen. A later import, or a provider that records ends (CCBill's expiry), dates it; NMI's charges only raise last_seen."); err != nil {
			return nil, err
		}
	}
	return out, nil
}

const startUnknownAction = "Its source did not record when this subscription started: its start is stored as unknown. Its MRR enters as opening MRR at the earliest evidence the import held (first_seen), never as new MRR or a new subscriber, until its provider's record or a later import states the start."

// unknownEvidence is an unknown finding's evidence: fields and the
// subscription they are of.
func unknownEvidence(sub *models.Subscription, fields map[string]any) ([]byte, error) {
	fields["subscription_id"] = billing.SubscriptionID(sub.ID).String()
	fields["psp_id"] = billing.PSPID(sub.PspID).String()
	fields["rail"], fields["rail_subscription_id"] = string(sub.Rail), sub.RailSubscriptionID
	return json.Marshal(fields)
}

func upsertUnknownFinding(ctx context.Context, q *gen.Queries, sub *models.Subscription, kind string, fields map[string]any, action string) error {
	evidence, err := unknownEvidence(sub, fields)
	if err != nil {
		return err
	}
	_, err = q.UpsertReconciliationFinding(ctx, gen.UpsertReconciliationFindingParams{MerchantID: sub.MerchantID,
		FindingType: kind, SubjectKey: unknownSubject(sub.ID), Severity: string(SeverityMedium), Status: string(FindingStatusRequiresReview),
		RecommendedAction: &action, Evidence: evidence})
	return err
}

// fillDeclaredUnknowns fills an existing row's unknown price or start from a
// later book that states them; reason says why the book's price cannot.
func fillDeclaredUnknowns(ctx context.Context, database *db.DB, existing gen.BillingSubscription, f *DeclaredSubscriptionFact, priced bool, now time.Time) (string, error) {
	var price *models.Price
	if existing.PriceID == nil && priced {
		row, err := database.Gen(ctx).GetPriceByID(ctx, gen.GetPriceByIDParams{MerchantID: existing.MerchantID, ID: f.PriceID})
		if err != nil {
			return "", err
		}
		if price, err = models.PriceFromGen(row); err != nil {
			return "", err
		}
	}
	var start, end *time.Time
	if existing.StartedAt == nil && !f.StartedAt.IsZero() {
		at := f.StartedAt.UTC()
		start = &at
	}
	if existing.LastSeenAt != nil && f.End != nil && !f.End.At.IsZero() {
		at := f.End.At.UTC()
		end = &at
	}
	if price == nil && start == nil && end == nil {
		return "", nil
	}
	return FillSubscriptionUnknowns(ctx, database, existing.ID, price, start, end, now, nil)
}

// FillSubscriptionUnknowns sets a subscription's price, start or end where
// its source left them unknown, in d's transaction, and restates its MRR
// history from its start. A price of another product is refused with the
// reason, as is an end before the latest evidence it was live or its
// cancel's decision. A start after the evidence that it had begun is not its
// start (a schedule's, say): its finding keeps both.
func FillSubscriptionUnknowns(ctx context.Context, d *db.DB, id uuid.UUID, price *models.Price, start, end *time.Time, now time.Time, clock clockwork.Clock) (string, error) {
	sub, err := subscriptions.NewSubscriptionRepo(d).GetByIDForUpdate(ctx, id)
	if err != nil {
		return "", err
	}
	q := d.Gen(ctx)
	changed := false
	if price != nil && sub.PriceID == uuid.Nil {
		switch {
		case price.ProductID != sub.ProductID:
			return fmt.Sprintf("price %s is of another product than the subscription grants", price.PublicID), nil
		case !price.ProviderOwned:
			return fmt.Sprintf("price %s is OpenRails' own; a provider-run subscription bills a provider price", price.PublicID), nil
		}
		if clock == nil {
			clock = clockwork.NewFakeClockAt(now)
		}
		if err := subscriptions.AdoptProviderPrice(ctx, d, sub, price, now, clock); err != nil {
			return "", fmt.Errorf("adopt the price: %w", err)
		}
		if _, err := q.ResolveStandingFinding(ctx, gen.ResolveStandingFindingParams{MerchantID: sub.MerchantID, FindingType: FindingPriceUnknown, SubjectKey: unknownSubject(sub.ID)}); err != nil {
			return "", err
		}
		changed = true
	}
	if start != nil && sub.StartedAt == nil {
		n, err := q.RecoverSubscriptionStart(ctx, gen.RecoverSubscriptionStartParams{MerchantID: sub.MerchantID, ID: sub.ID, StartedAt: start.UTC(), Now: now})
		if err != nil {
			return "", err
		}
		if n == 0 && sub.FirstSeenAt != nil {
			if err := upsertUnknownFinding(ctx, q, sub, FindingStartUnknown, map[string]any{
				"first_seen": sub.FirstSeenAt.UTC().Format(time.RFC3339), "provider_start": start.UTC().Format(time.RFC3339),
				"provider": "the stated start is after the evidence that it had begun: not its start"}, startUnknownAction); err != nil {
				return "", err
			}
		}
		if n > 0 {
			if _, err := q.ResolveStandingFinding(ctx, gen.ResolveStandingFindingParams{MerchantID: sub.MerchantID, FindingType: FindingStartUnknown, SubjectKey: unknownSubject(sub.ID)}); err != nil {
				return "", err
			}
			changed = true
		}
	}
	if end != nil && sub.LastSeenAt != nil {
		n, err := q.RecoverSubscriptionEnd(ctx, gen.RecoverSubscriptionEndParams{EndedAt: end.UTC(), Now: now, MerchantID: sub.MerchantID, ID: sub.ID})
		if err != nil {
			return "", err
		}
		if n == 0 {
			return fmt.Sprintf("the end %s is before the latest evidence it was live or its cancel's decision", end.UTC().Format(time.RFC3339)), nil
		}
		if _, err := q.ResolveStandingFinding(ctx, gen.ResolveStandingFindingParams{MerchantID: sub.MerchantID, FindingType: FindingEndUnknown, SubjectKey: unknownSubject(sub.ID)}); err != nil {
			return "", err
		}
		changed = true
	}
	if changed && sub.PriceID != uuid.Nil {
		return "", q.RestateMRRHistory(ctx, gen.RestateMRRHistoryParams{MerchantID: sub.MerchantID, SubscriptionIds: []uuid.UUID{sub.ID}, AsOf: now})
	}
	return "", nil
}

// InferredSchedulePrefix names a schedule an import read from its sales: no
// NMI id is spelled so, so nothing at NMI is ever looked up or acted on by it.
const InferredSchedulePrefix = "inferred:"

// InferredSchedule reports a schedule an import read from its sales.
func InferredSchedule(ref string) bool { return strings.HasPrefix(ref, InferredSchedulePrefix) }

// boundStart records that the subscription had begun by its provider's
// start, which an earlier sale of its customer shows is not its own: its
// bound moves no later, its MRR history restated from it, and its finding
// names both.
func boundStart(ctx context.Context, d *db.DB, sub *models.Subscription, at time.Time, earlier RemoteTransaction, now time.Time) error {
	q := d.Gen(ctx)
	n, err := q.BoundSubscriptionStart(ctx, gen.BoundSubscriptionStartParams{MerchantID: sub.MerchantID, ID: sub.ID, At: at.UTC(), Now: now})
	if err != nil {
		return err
	}
	if n > 0 && sub.PriceID != uuid.Nil {
		if err := q.RestateMRRHistory(ctx, gen.RestateMRRHistoryParams{MerchantID: sub.MerchantID, SubscriptionIds: []uuid.UUID{sub.ID}, AsOf: now}); err != nil {
			return err
		}
	}
	first := sub.FirstSeenAt
	if first == nil || at.Before(*first) {
		first = &at
	}
	return upsertUnknownFinding(ctx, q, sub, FindingStartUnknown, map[string]any{
		"first_seen": first.UTC().Format(time.RFC3339), "provider_start": at.UTC().Format(time.RFC3339),
		"earlier_sale": map[string]any{"transaction_id": earlier.TransactionID, "at": earlier.OccurredAt.UTC().Format(time.RFC3339)},
		"provider":     "its provider's start, after an earlier sale of its customer: not its start"}, startUnknownAction)
}

// noteEndRecovery records on an undated end's finding why its provider's
// record did not date it.
func noteEndRecovery(ctx context.Context, q *gen.Queries, sub *models.Subscription, reason string) error {
	fields := map[string]any{"provider": reason}
	if sub.LastSeenAt != nil {
		fields["last_seen"] = sub.LastSeenAt.UTC().Format(time.RFC3339)
	}
	return upsertUnknownFinding(ctx, q, sub, FindingEndUnknown, fields,
		"Its source recorded that this subscription ended, not when, and its provider's record does not date it ("+reason+"): it adds no MRR and no churn until a later import dates the end.")
}

// providerPrice is the price the provider's record of a subscription bills:
// the PSP's provider price bound to its plan, when the record bills that
// price's amount for the subscription's product; the reason when it does
// not.
func providerPrice(ctx context.Context, q *gen.Queries, sub *models.Subscription, terms *RemoteSubscription) (*models.Price, string, error) {
	plan := strings.TrimSpace(terms.PlanID)
	if plan == "" {
		return nil, "the provider's record names no plan", nil
	}
	row, err := q.GetPriceByNMIPlan(ctx, gen.GetPriceByNMIPlanParams{MerchantID: sub.MerchantID, PspID: sub.PspID, Rail: string(sub.Rail), PlanID: plan})
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, fmt.Sprintf("the provider's plan %s maps to no price of this PSP: map it", plan), nil
	} else if err != nil {
		return nil, "", err
	}
	price, err := models.PriceFromGen(row)
	if err != nil {
		return nil, "", err
	}
	billed, stated := terms.AmountCents, terms.Currency != ""
	if !stated && terms.Amount != "" {
		minor, err := moneyutil.DecimalToRailMinor(price.Currency, terms.Amount)
		billed, stated = int64(minor), err == nil && minor > 0
	} else if stated && !strings.EqualFold(terms.Currency, price.Currency) {
		stated = false
	}
	if !stated {
		return nil, fmt.Sprintf("the provider's record states no amount in %s", price.Currency), nil
	}
	if native, err := moneyutil.RailMinorToNative(price.Currency, moneyutil.Cents(billed)); err != nil || native != price.Amount {
		return nil, fmt.Sprintf("the provider bills %s on plan %s, whose price %s is %s", moneyutil.FormatAmount(native, price.Currency), plan, price.PublicID, moneyutil.FormatAmount(price.Amount, price.Currency)), nil
	}
	return price, "", nil
}

// noteRecovery records on a subscription's open unknown price finding why
// its provider's record did not give it.
func noteRecovery(ctx context.Context, q *gen.Queries, sub *models.Subscription, reason string) error {
	if sub.PriceID != uuid.Nil {
		return nil
	}
	return upsertUnknownFinding(ctx, q, sub, FindingPriceUnknown, map[string]any{"product_id": billing.ProductID(sub.ProductID).String(), "provider": reason},
		"Its source did not record this subscription's price, and its provider's record did not give it ("+reason+"): it adds no MRR and is not decided until the price is known. Map the provider's plan to a price, or declare the price in a later import.")
}
