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
	"github.com/open-rails/openrails/internal/integrations/nmi"
	"github.com/open-rails/openrails/internal/modules/subscriptions"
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
	// did not record: it counts from the earliest evidence the import held.
	FindingStartUnknown = "life.import.start_unknown"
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
	if f.PriceID == uuid.Nil {
		var receipts []string
		for _, t := range txns {
			if t.SubscriptionID == f.RailSubscriptionID && t.TransactionID != "" {
				receipts = append(receipts, t.TransactionID)
			}
		}
		if err := upsertUnknownFinding(ctx, q, sub, FindingPriceUnknown, map[string]any{"product_id": billing.ProductID(sub.ProductID).String(), "receipts": receipts},
			"Its source did not record this subscription's price: it adds no MRR and is not decided until the price is known. OpenRails reads an NMI schedule's plan; otherwise map the provider's plan to a price or declare the price in a later import, which also records the receipts named here."); err != nil {
			return err
		}
	}
	if f.StartUnknown {
		return upsertUnknownFinding(ctx, q, sub, FindingStartUnknown, map[string]any{"counted_from": sub.StartedAt.UTC().Format(time.RFC3339)},
			"Its source did not record when this subscription started: it counts from the earliest evidence the import held (counted_from) until its provider's record or a later import states the start.")
	}
	return nil
}

func upsertUnknownFinding(ctx context.Context, q *gen.Queries, sub *models.Subscription, kind string, fields map[string]any, action string) error {
	fields["subscription_id"] = billing.SubscriptionID(sub.ID).String()
	fields["psp_id"] = billing.PSPID(sub.PspID).String()
	fields["rail"], fields["rail_subscription_id"] = string(sub.Rail), sub.RailSubscriptionID
	evidence, err := json.Marshal(fields)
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
	var start *time.Time
	if !existing.StartKnown && !f.StartUnknown {
		at := f.StartedAt.UTC()
		start = &at
	}
	if price == nil && start == nil {
		return "", nil
	}
	return FillSubscriptionUnknowns(ctx, database, existing.ID, price, start, now, nil)
}

// FillSubscriptionUnknowns sets a subscription's price or start where its
// source left them unknown, in d's transaction, and restates its MRR history
// from its start. A price of another product is refused with the reason.
func FillSubscriptionUnknowns(ctx context.Context, d *db.DB, id uuid.UUID, price *models.Price, start *time.Time, now time.Time, clock clockwork.Clock) (string, error) {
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
	if start != nil && sub.StartUnknown {
		n, err := q.RecoverSubscriptionStart(ctx, gen.RecoverSubscriptionStartParams{MerchantID: sub.MerchantID, ID: sub.ID, StartedAt: start.UTC(), Now: now})
		if err != nil {
			return "", err
		}
		if n > 0 {
			if _, err := q.ResolveStandingFinding(ctx, gen.ResolveStandingFindingParams{MerchantID: sub.MerchantID, FindingType: FindingStartUnknown, SubjectKey: unknownSubject(sub.ID)}); err != nil {
				return "", err
			}
			changed = true
		}
	}
	if changed && sub.PriceID != uuid.Nil {
		return "", q.RestateMRRHistory(ctx, gen.RestateMRRHistoryParams{MerchantID: sub.MerchantID, SubscriptionIds: []uuid.UUID{sub.ID}, AsOf: now})
	}
	return "", nil
}

// NMIScheduleReader reads one PSP's NMI schedules.
type NMIScheduleReader func(ctx context.Context, psp uuid.UUID) (*nmi.NMIClient, error)

// RecoverUnknowns reads what the named subscriptions' sources did not record
// from their providers' records, merchant-scoped. An NMI schedule gives its
// start date and, through the plan it bills, its price: the PSP's provider
// price mirroring that plan, when it bills that price's amount for the
// subscription's product. What a read cannot give stays unknown, its finding
// saying why. A failed read is returned for a retry.
func RecoverUnknowns(ctx context.Context, database *db.DB, merchantID uuid.UUID, ids []uuid.UUID, reader NMIScheduleReader, now time.Time) error {
	q := database.Gen(ctx)
	rows, err := q.ListSubscriptionUnknowns(ctx, gen.ListSubscriptionUnknownsParams{MerchantID: merchantID, Ids: ids})
	if err != nil || len(rows) == 0 {
		return err
	}
	clients := map[uuid.UUID]*nmi.NMIClient{}
	var errs error
	for _, r := range rows {
		if r.Rail != string(models.RailNMI) || r.RailSubscriptionID == nil {
			// Not read yet on this rail: the finding says what states it.
			continue
		}
		client, ok := clients[r.PspID]
		if !ok {
			if client, err = reader(ctx, r.PspID); err != nil {
				errs = errors.Join(errs, err)
				continue
			}
			clients[r.PspID] = client
		}
		// A deleted schedule's tombstone keeps its plan and start.
		schedule, _, err := client.GetSubscription(ctx, *r.RailSubscriptionID)
		if err != nil {
			errs = errors.Join(errs, fmt.Errorf("nmi schedule %s: %w", *r.RailSubscriptionID, err))
			continue
		}
		if strings.TrimSpace(schedule.ID) == "" {
			errs = errors.Join(errs, noteRecovery(ctx, q, merchantID, r, "NMI holds no schedule "+*r.RailSubscriptionID))
			continue
		}
		var start *time.Time
		if !r.StartKnown {
			if at, err := schedule.Start(); err == nil {
				start = &at
			}
		}
		var price *models.Price
		reason := ""
		if r.PriceID == nil {
			price, reason, err = nmiSchedulePrice(ctx, q, merchantID, r, schedule)
			if err != nil {
				errs = errors.Join(errs, err)
				continue
			}
		}
		err = database.RunInTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
			refused, err := FillSubscriptionUnknowns(ctx, database.NewWithPgxTx(tx), r.ID, price, start, now, nil)
			if err != nil {
				return err
			}
			if refused != "" {
				reason = refused
			}
			if reason != "" {
				return noteRecovery(ctx, database.NewWithPgxTx(tx).Gen(ctx), merchantID, r, reason)
			}
			return nil
		})
		if err != nil {
			errs = errors.Join(errs, fmt.Errorf("recover %s: %w", billing.SubscriptionID(r.ID), err))
		}
	}
	return errs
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
