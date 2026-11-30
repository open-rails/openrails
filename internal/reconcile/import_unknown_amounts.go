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
	"github.com/open-rails/openrails/internal/failures"
	"github.com/open-rails/openrails/internal/integrations/nmi"
	"github.com/open-rails/openrails/internal/modules/subscriptions"
	"github.com/open-rails/openrails/internal/psphold"
	"github.com/open-rails/openrails/internal/shared/moneyutil"
)

// A subscription an import landed without its price or start waits for
// them: the book's own facts never stand in. The import queues one recovery
// read of the provider's record (NMI's schedule: its plan and start date);
// a later book stating them fills them in too. Either restates its MRR
// history from its start.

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

// NMIScheduleReader reads one PSP's NMI schedules.
type NMIScheduleReader func(ctx context.Context, psp uuid.UUID) (*nmi.NMIClient, error)

// RecoverUnknowns reads what the named subscriptions' sources did not record
// from their providers' records, merchant-scoped. An NMI schedule gives its
// start date and, through the plan it bills, its price: the PSP's provider
// price mirroring that plan, when it bills that price's amount for the
// subscription's product. What a read cannot give stays unknown, its finding
// saying why. A PSP held (psphold) leaves its rows waiting and is returned;
// failed reads are returned as one error, a count per cause, for a retry.
func RecoverUnknowns(ctx context.Context, database *db.DB, merchantID uuid.UUID, ids []uuid.UUID, reader NMIScheduleReader, now time.Time) ([]*psphold.Held, error) {
	q := database.Gen(ctx)
	rows, err := q.ListSubscriptionUnknowns(ctx, gen.ListSubscriptionUnknownsParams{MerchantID: merchantID, Ids: ids})
	if err != nil || len(rows) == 0 {
		return nil, err
	}
	clients := map[uuid.UUID]*nmi.NMIClient{}
	unreadable := map[uuid.UUID]error{}
	held := map[uuid.UUID]*psphold.Held{}
	failed := failures.New("subscriptions")
	for _, r := range rows {
		if r.Rail != string(models.RailNMI) || r.RailSubscriptionID == nil || InferredSchedule(*r.RailSubscriptionID) {
			// Not read yet on this rail, or no schedule NMI holds: the
			// finding says what states it.
			continue
		}
		id := billing.SubscriptionID(r.ID).String()
		if held[r.PspID] != nil {
			continue
		}
		client, ok := clients[r.PspID]
		if !ok {
			if err := unreadable[r.PspID]; err != nil {
				failed.Add(id, err)
				continue
			}
			if client, err = reader(ctx, r.PspID); err != nil {
				if h, ok := psphold.As(err); ok {
					held[r.PspID] = h
					continue
				}
				unreadable[r.PspID] = fmt.Errorf("nmi client: %w", err)
				failed.Add(id, unreadable[r.PspID])
				continue
			}
			clients[r.PspID] = client
		}
		// A deleted schedule's tombstone keeps its plan and start.
		schedule, _, err := client.GetSubscription(ctx, *r.RailSubscriptionID)
		if err != nil {
			failed.Add(id, fmt.Errorf("nmi schedule read: %w", err))
			continue
		}
		if strings.TrimSpace(schedule.ID) == "" {
			failed.Add(id, noteRecovery(ctx, q, merchantID, r, "NMI holds no schedule "+*r.RailSubscriptionID))
			continue
		}
		// NMI's start date is its schedule's: the subscription's start only
		// when NMI holds no earlier sale of its customer, else a bound.
		var start, seen, bound *time.Time
		var earlier *nmi.CycleTransaction
		if r.StartedAt == nil {
			if at, err := schedule.Start(); err == nil {
				if earlier, err = saleBefore(ctx, client, schedule, at); err != nil {
					failed.Add(id, fmt.Errorf("nmi sales read: %w", err))
					continue
				}
				if earlier == nil {
					start = &at
				} else {
					bound = &at
				}
			}
		}
		endReason := ""
		if r.LastSeenAt != nil {
			if seen, endReason, err = nmiScheduleLastCharge(ctx, client, r, schedule); err != nil {
				failed.Add(id, err)
				continue
			}
		}
		var price *models.Price
		reason := ""
		if r.PriceID == nil {
			price, reason, err = nmiSchedulePrice(ctx, q, merchantID, r, schedule)
			if err != nil {
				failed.Add(id, fmt.Errorf("plan price: %w", err))
				continue
			}
		}
		err = database.RunInTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
			refused, err := FillSubscriptionUnknowns(ctx, database.NewWithPgxTx(tx), r.ID, price, start, nil, now, nil)
			if err != nil {
				return err
			}
			if refused != "" {
				reason = refused
			}
			if bound != nil {
				if err := boundStart(ctx, database.NewWithPgxTx(tx), merchantID, r, *bound, *earlier, now); err != nil {
					return err
				}
			}
			if seen != nil {
				// NMI records when it last charged the schedule, not when it
				// ended: its end stays unknown, live until at least then.
				if _, err := database.NewWithPgxTx(tx).Gen(ctx).RaiseSubscriptionLastSeen(ctx, gen.RaiseSubscriptionLastSeenParams{SeenAt: seen.UTC(), Now: now,
					MerchantID: merchantID, ID: r.ID}); err != nil {
					return err
				}
				endReason = "NMI records no charge of it after the latest evidence it was live, nor when the schedule ended"
				if seen.After(*r.LastSeenAt) {
					endReason, r.LastSeenAt = "NMI records its last approved charge, not when the schedule ended", seen
				}
			}
			if endReason != "" {
				if err := noteEndRecovery(ctx, database.NewWithPgxTx(tx).Gen(ctx), merchantID, r, endReason); err != nil {
					return err
				}
			}
			if reason != "" {
				return noteRecovery(ctx, database.NewWithPgxTx(tx).Gen(ctx), merchantID, r, reason)
			}
			return nil
		})
		if err != nil {
			failed.Add(id, fmt.Errorf("record: %w", err))
		}
	}
	holds := make([]*psphold.Held, 0, len(held))
	for _, h := range held {
		holds = append(holds, h)
	}
	return holds, failed.Err()
}

// saleBefore is an approved sale NMI holds of the schedule's customer before
// the day its schedule starts, nil when none: a signup before the schedule.
func saleBefore(ctx context.Context, client *nmi.NMIClient, schedule nmi.V5Subscription, start time.Time) (*nmi.CycleTransaction, error) {
	vault := strings.TrimSpace(schedule.CustomerVaultID)
	if vault == "" {
		return nil, nil
	}
	txns, err := client.ReadCycleTransactions(ctx, nmi.CycleScope{VaultID: vault}, historyFloor)
	if err != nil {
		return nil, err
	}
	day := start.UTC().Truncate(24 * time.Hour)
	for _, t := range txns {
		if t.Approved && t.Action == "sale" && !t.At.IsZero() && t.At.Before(day) {
			return &t, nil
		}
	}
	return nil, nil
}

// boundStart records that the subscription had begun by its schedule's
// start, which an earlier sale of its customer shows is not its own: its
// bound moves no later, its MRR history restated from it, and its finding
// names both.
func boundStart(ctx context.Context, d *db.DB, merchantID uuid.UUID, r gen.ListSubscriptionUnknownsRow, at time.Time, earlier nmi.CycleTransaction, now time.Time) error {
	q := d.Gen(ctx)
	n, err := q.BoundSubscriptionStart(ctx, gen.BoundSubscriptionStartParams{MerchantID: merchantID, ID: r.ID, At: at.UTC(), Now: now})
	if err != nil {
		return err
	}
	if n > 0 && r.PriceID != nil {
		if err := q.RestateMRRHistory(ctx, gen.RestateMRRHistoryParams{MerchantID: merchantID, SubscriptionIds: []uuid.UUID{r.ID}, AsOf: now}); err != nil {
			return err
		}
	}
	sub := &models.Subscription{ID: r.ID, MerchantID: merchantID, PspID: r.PspID, ProductID: r.ProductID, Rail: models.Rail(r.Rail)}
	if r.RailSubscriptionID != nil {
		sub.RailSubscriptionID = *r.RailSubscriptionID
	}
	first := r.FirstSeenAt
	if first == nil || at.Before(*first) {
		first = &at
	}
	return upsertUnknownFinding(ctx, q, sub, FindingStartUnknown, map[string]any{
		"first_seen": first.UTC().Format(time.RFC3339), "provider_start": at.UTC().Format(time.RFC3339),
		"earlier_sale": map[string]any{"transaction_id": earlier.TransactionID, "at": earlier.At.UTC().Format(time.RFC3339)},
		"provider":     "its schedule's start, after an earlier sale of its customer: not its start"}, startUnknownAction)
}

// nmiScheduleLastCharge is NMI's latest approved charge of an ended
// schedule: evidence it was live then. NMI records no end of a deleted
// schedule, so it dates none. Without a charge, reason says why.
func nmiScheduleLastCharge(ctx context.Context, client *nmi.NMIClient, r gen.ListSubscriptionUnknownsRow, schedule nmi.V5Subscription) (*time.Time, string, error) {
	known := r.FirstSeenAt
	if r.StartedAt != nil {
		known = r.StartedAt
	}
	since := known.Add(-claimSlack)
	if at, err := schedule.Start(); err == nil && at.Before(since) {
		since = at.Add(-claimSlack)
	}
	txns, err := client.ReadCycleTransactions(ctx, nmi.CycleScope{ScheduleID: *r.RailSubscriptionID}, since)
	if err != nil {
		return nil, "", fmt.Errorf("nmi charges read: %w", err)
	}
	var last time.Time
	for _, t := range txns {
		if t.Approved && !t.Reversed && t.Action == "sale" && t.At.After(last) {
			last = t.At
		}
	}
	if last.IsZero() {
		return nil, "NMI records no approved charge of schedule " + *r.RailSubscriptionID + ", nor when it ended", nil
	}
	at := last.UTC()
	return &at, "", nil
}

// noteEndRecovery records on an undated end's finding why its provider's
// record did not date it.
func noteEndRecovery(ctx context.Context, q *gen.Queries, merchantID uuid.UUID, r gen.ListSubscriptionUnknownsRow, reason string) error {
	sub := &models.Subscription{ID: r.ID, MerchantID: merchantID, PspID: r.PspID, ProductID: r.ProductID, Rail: models.Rail(r.Rail), StartedAt: r.StartedAt}
	if r.RailSubscriptionID != nil {
		sub.RailSubscriptionID = *r.RailSubscriptionID
	}
	fields := map[string]any{"provider": reason}
	if r.LastSeenAt != nil {
		fields["last_seen"] = r.LastSeenAt.UTC().Format(time.RFC3339)
	}
	return upsertUnknownFinding(ctx, q, sub, FindingEndUnknown, fields,
		"Its source recorded that this subscription ended, not when, and its provider's record does not date it ("+reason+"): it adds no MRR and no churn until a later import dates the end.")
}

// nmiSchedulePrice is the provider price an NMI schedule bills: the PSP's
// price mirroring its plan, when the schedule bills that price's amount; the
// reason when it does not.
func nmiSchedulePrice(ctx context.Context, q *gen.Queries, merchantID uuid.UUID, r gen.ListSubscriptionUnknownsRow, schedule nmi.V5Subscription) (*models.Price, string, error) {
	if schedule.Plan == nil || strings.TrimSpace(schedule.Plan.ID) == "" {
		return nil, "NMI's schedule names no plan", nil
	}
	plan := strings.TrimSpace(schedule.Plan.ID)
	row, err := q.GetPriceByNMIPlan(ctx, gen.GetPriceByNMIPlanParams{MerchantID: merchantID, PspID: r.PspID, Rail: string(models.RailNMI), PlanID: plan})
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, fmt.Sprintf("NMI's plan %s maps to no price of this PSP: map it", plan), nil
	} else if err != nil {
		return nil, "", err
	}
	price, err := models.PriceFromGen(row)
	if err != nil {
		return nil, "", err
	}
	minor, err := nmi.SubscriptionAmountMinor(schedule, price.Currency)
	if err != nil {
		return nil, fmt.Sprintf("NMI's schedule states no amount in %s", price.Currency), nil
	}
	if native, err := moneyutil.RailMinorToNative(price.Currency, minor); err != nil || native != price.Amount {
		return nil, fmt.Sprintf("NMI bills %s on plan %s, whose price %s is %s", schedule.DeclaredAmount(), plan, price.PublicID, moneyutil.FormatAmount(price.Amount, price.Currency)), nil
	}
	return price, "", nil
}

// noteRecovery records on a subscription's open unknown findings why its
// provider's record did not fill them in.
func noteRecovery(ctx context.Context, q *gen.Queries, merchantID uuid.UUID, r gen.ListSubscriptionUnknownsRow, reason string) error {
	sub := &models.Subscription{ID: r.ID, MerchantID: merchantID, PspID: r.PspID, ProductID: r.ProductID, Rail: models.Rail(r.Rail), StartedAt: r.StartedAt}
	if r.RailSubscriptionID != nil {
		sub.RailSubscriptionID = *r.RailSubscriptionID
	}
	if r.PriceID == nil {
		if err := upsertUnknownFinding(ctx, q, sub, FindingPriceUnknown, map[string]any{"product_id": billing.ProductID(r.ProductID).String(), "provider": reason},
			"Its source did not record this subscription's price, and its provider's record did not give it ("+reason+"): it adds no MRR and is not decided until the price is known. Map the provider's plan to a price, or declare the price in a later import."); err != nil {
			return err
		}
	}
	return nil
}
