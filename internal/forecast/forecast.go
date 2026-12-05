// Package forecast is what OpenRails would do for a merchant were its writes
// full, its rebills released and its destructive actions armed, computed
// without writing anything, with the provider operations waiting for its
// controls (a hold's incident releases or discards them).
//
// A forecast runs the passes' own selection and decision code. Each read runs
// in a transaction that never commits, in which the merchant's controls are
// set to what the forecast assumes, so the selection queries and gates read
// writes full, rebills released and destructive actions armed; what a
// decision would write it reports instead (an intent's terms, an end's
// effects, a message's fate).
package forecast

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"sort"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jonboulle/clockwork"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/catalog"
	"github.com/open-rails/openrails/internal/controls"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/incidents"
	"github.com/open-rails/openrails/internal/intents"
	"github.com/open-rails/openrails/internal/lifecycle"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/modules/checkout"
	"github.com/open-rails/openrails/internal/modules/collection"
	"github.com/open-rails/openrails/internal/modules/messages"
	"github.com/open-rails/openrails/internal/modules/payments"
	"github.com/open-rails/openrails/internal/modules/subscriptions"
	riverjobs "github.com/open-rails/openrails/internal/river"
	"github.com/open-rails/openrails/internal/shared/moneyutil"
)

// Forecaster computes forecasts.
type Forecaster struct {
	DB *db.DB
	// Dunning is the billing pass's due scan, as the fleet runs it.
	Dunning   *riverjobs.DunningWorker
	Money     *checkout.Collector
	Lifecycle *subscriptions.SubscriptionLifecycleService
	// Runner is the intent runner whose gates a queued operation meets.
	Runner   *intents.Runner
	Messages *messages.Service
	// Clock is the deployment's: what is due is due by it.
	Clock clockwork.Clock
	Log   *slog.Logger
}

func (f *Forecaster) now() time.Time { return f.Clock.Now() }

// assumed are the controls a forecast assumes.
var assumed = controls.Controls{Writes: controls.Full, DestructiveArmed: true, BookArmed: true}

// errDry rolls a forecast's transaction back.
var errDry = errors.New("forecast: never committed")

// dry runs fn in a transaction that never commits, the merchant's controls
// set there to what a forecast assumes. A row it locks is held only for fn.
func (f *Forecaster) dry(ctx context.Context, fn func(context.Context, *db.DB) error) error {
	mid, err := merchant.Require(ctx)
	if err != nil {
		return err
	}
	err = f.DB.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		q := gen.New(tx)
		if _, err := q.SetConfig(ctx, gen.SetConfigParams{Setting: "lock_timeout", Value: "2s", IsLocal: true}); err != nil {
			return err
		}
		if err := q.SetMerchantControls(ctx, gen.SetMerchantControlsParams{MerchantID: mid.UUID(), Writes: assumed.Writes.String(), RebillsHeld: assumed.RebillsHeld,
			DestructiveArmed: assumed.DestructiveArmed}); err != nil {
			return err
		}
		if err := fn(ctx, f.DB.NewWithPgxTx(tx)); err != nil {
			return err
		}
		return errDry
	})
	if errors.Is(err, errDry) {
		return nil
	}
	return err
}

// run is one forecast.
type run struct {
	// dues is when each due subscription came due, by id.
	dues    map[uuid.UUID]time.Time
	f       *Forecaster
	mid     uuid.UUID
	at      time.Time
	current controls.Controls
	items   []billing.ForecastItem
	methods map[uuid.UUID]*billing.ForecastPaymentMethod
	// money converts the items' amounts, keeping the first failure.
	money moneyutil.Wire
}

// Forecast is everything OpenRails would do for the context's merchant at at
// with its writes full, its rebills released and its destructive actions
// armed. It writes nothing.
func (f *Forecaster) Forecast(ctx context.Context, at time.Time) (billing.Forecast, error) {
	mid, err := merchant.Require(ctx)
	if err != nil {
		return billing.Forecast{}, err
	}
	if at.IsZero() {
		at = f.now()
	}
	current, err := controls.Load(ctx, f.DB.Gen(ctx), mid.UUID())
	if err != nil {
		return billing.Forecast{}, err
	}
	r := &run{f: f, mid: mid.UUID(), at: at.UTC().Truncate(time.Microsecond), current: current, methods: map[uuid.UUID]*billing.ForecastPaymentMethod{}}
	for _, step := range []func(context.Context) error{r.due, r.overdue, r.usage, r.queued} {
		if err := step(ctx); err != nil {
			return billing.Forecast{}, err
		}
	}
	order := map[billing.ForecastCategory]int{}
	for i, c := range billing.ForecastCategories() {
		order[c] = i
	}
	sort.SliceStable(r.items, func(i, j int) bool {
		a, b := r.items[i], r.items[j]
		if order[a.Category] != order[b.Category] {
			return order[a.Category] < order[b.Category]
		}
		return a.At.Before(b.At)
	})
	if r.money.Err != nil {
		return billing.Forecast{}, r.money.Err
	}
	sums, err := totals(r.items)
	if err != nil {
		return billing.Forecast{}, err
	}
	out := billing.Forecast{At: r.at, Items: r.items, Totals: sums,
		Controls: billing.ForecastControls{Writes: current.Writes.String(), RebillsHeld: current.RebillsHeld, DestructiveArmed: current.DestructiveArmed, BookArmed: current.BookArmed}}
	if out.Items == nil {
		out.Items = []billing.ForecastItem{}
	}
	return out, nil
}

// totals counts each category's items that would happen; charges per
// currency, with their amount.
func totals(items []billing.ForecastItem) ([]billing.ForecastTotal, error) {
	counts := map[billing.ForecastCategory]int{}
	type totalAccum struct {
		count  int
		amount int64
	}
	charged := map[catalog.Currency]*totalAccum{}
	for _, it := range items {
		if it.Held != nil {
			continue
		}
		if it.Category == billing.ForecastCharge && it.Currency != nil && it.Amount != nil {
			t := charged[*it.Currency]
			if t == nil {
				t = &totalAccum{}
				charged[*it.Currency] = t
			}
			t.count++
			n, err := moneyutil.ParseMoney(string(*it.Currency), *it.Amount)
			if err != nil {
				return nil, err
			}
			t.amount += n
			continue
		}
		counts[it.Category]++
	}
	out := []billing.ForecastTotal{}
	currencies := make([]catalog.Currency, 0, len(charged))
	for c := range charged {
		currencies = append(currencies, c)
	}
	slices.Sort(currencies)
	for _, c := range currencies {
		cur := c
		amt, err := moneyutil.FormatMoney(charged[c].amount, string(c))
		if err != nil {
			return nil, err
		}
		out = append(out, billing.ForecastTotal{Category: billing.ForecastCharge, Count: charged[c].count, Currency: &cur, Amount: &amt})
	}
	for _, c := range billing.ForecastCategories() {
		if n := counts[c]; n > 0 {
			out = append(out, billing.ForecastTotal{Category: c, Count: n})
		}
	}
	return out, nil
}

// due is the billing pass's due scan: renewals, retries, NMI recoveries and
// the ends of waits that are over.
func (r *run) due(ctx context.Context) error {
	if r.f.Dunning == nil {
		return nil
	}
	rails, includeEngine := r.f.Dunning.DueScope()
	var cursor *subscriptions.DueDunningCursor
	for {
		var page []models.Subscription
		var next subscriptions.DueDunningCursor
		if err := r.f.dry(ctx, func(ctx context.Context, d *db.DB) error {
			var err error
			page, next, err = subscriptions.NewSubscriptionRepo(d).ListDueDunningSubscriptions(ctx, rails, r.at, includeEngine, cursor)
			return err
		}); err != nil {
			return fmt.Errorf("forecast: due subscriptions: %w", err)
		}
		for i := range page {
			sub := &page[i]
			if err := r.f.dry(ctx, func(ctx context.Context, d *db.DB) error { return r.dueOne(ctx, d, sub) }); err != nil {
				r.held(billing.ForecastCharge, "due", sub, "the forecast could not read it: "+err.Error())
			}
		}
		if len(page) < subscriptions.DueDunningBatch {
			return nil
		}
		cursor = &next
	}
}

// dueOne is the pass's step for one due subscription, as PlanDue decides it.
func (r *run) dueOne(ctx context.Context, d *db.DB, sub *models.Subscription) error {
	c, ok, err := subscriptions.CaseFor(ctx, d, sub)
	if err != nil {
		return err
	}
	if r.dues == nil {
		r.dues = map[uuid.UUID]time.Time{}
	}
	r.dues[sub.ID] = subscriptions.DueInstant(sub, c, ok)
	step, err := r.f.Dunning.PlanDue(ctx, d, sub, false, r.at)
	if err != nil {
		return err
	}
	switch step.Kind {
	case riverjobs.DueEnd:
		return r.end(ctx, d, sub, step.End)
	case riverjobs.DueAskPastGrace:
		r.change(sub, r.dueAt(sub), "unverified", "its grace ended with no word from its provider: OpenRails asks the provider, access kept", r.passBlockers(billing.ForecastChange))
	case riverjobs.DueStale:
		r.change(sub, r.dueAt(sub), "unverified", "its missed rebill is older than its dunning window: the charge is skipped and its provider is asked, access kept", r.passBlockers(billing.ForecastChange))
	case riverjobs.DueUnusableMethod:
		r.change(sub, r.dueAt(sub), "unverified", "its stored card cannot be charged (OpenRails' card data, not a decline): its provider is asked, access kept", r.passBlockers(billing.ForecastChange))
	case riverjobs.DueUnknownCycle:
		r.held(billing.ForecastCharge, "nmi_recovery", sub, "its price has no billing cycle: OpenRails refuses to guess one")
	case riverjobs.DueSkip:
		kind := "nmi_recovery"
		if sub.CollectionPolicy == models.CollectionPolicyEngine {
			kind = "engine_renewal"
		}
		r.held(billing.ForecastCharge, kind, sub, step.Reason)
	case riverjobs.DueEngineCollection:
		return r.engineCollection(ctx, d, sub)
	case riverjobs.DueManualRebill:
		return r.manualRebill(ctx, d, sub)
	}
	return nil
}

func (r *run) engineCollection(ctx context.Context, d *db.DB, observed *models.Subscription) error {
	sub, err := subscriptions.NewSubscriptionRepo(d).GetByIDForUpdate(ctx, observed.ID)
	if err != nil {
		return err
	}
	kind, reason := "engine_renewal", "renewal of its next period"
	if sub.Status == models.StatusPastDue {
		kind, reason = "engine_retry", "dunning retry of its unpaid renewal"
	}
	quote, err := r.f.Money.QuoteDueSubscriptionCollection(ctx, d, sub, r.at)
	switch {
	case errors.Is(err, checkout.ErrEngineCollectionNotDue):
		return nil
	case errors.Is(err, subscriptions.ErrRenewalHeldByUpgrade):
		r.held(billing.ForecastCharge, kind, sub, "an upgrade of this customer's tier group owns the membership")
		return nil
	case errors.Is(err, checkout.ErrEngineMethodUnusable):
		r.change(sub, r.dueAt(sub), "awaiting_method", "its card cannot be charged: the renewal becomes an invoice the customer pays with a usable card", r.passBlockers(billing.ForecastCharge))
		return nil
	case err != nil:
		r.held(billing.ForecastCharge, kind, sub, err.Error())
		return nil
	}
	r.charge(ctx, d, sub, kind, fmt.Sprintf("%s (attempt %d)", reason, quote.Attempt+1), r.dueAt(sub), quote)
	return nil
}

func (r *run) manualRebill(ctx context.Context, d *db.DB, observed *models.Subscription) error {
	sub, err := subscriptions.NewSubscriptionRepo(d).GetByIDForUpdate(ctx, observed.ID)
	if err != nil {
		return err
	}
	quote, err := intents.QuoteScheduledRebill(db.WithPSPID(ctx, sub.PspID), d, sub, r.at)
	switch {
	case errors.Is(err, intents.ErrRebillNotRetryable):
		return nil
	case errors.Is(err, payments.ErrAgreementRequired):
		r.change(sub, r.dueAt(sub), "awaiting_method", "its card's agreement does not cover recovery charges: it waits for a card the customer agrees to", r.passBlockers(billing.ForecastCharge))
		return nil
	case err != nil:
		r.held(billing.ForecastCharge, "nmi_recovery", sub, err.Error())
		return nil
	}
	r.charge(ctx, d, sub, "nmi_recovery", fmt.Sprintf("recovery of NMI's declined rebill (attempt %d)", quote.Attempt+1), r.dueAt(sub), quote)
	return nil
}

// end is a due end as EndDue would decide it: the end, the provider stop it
// queues and the messages it sends, or the record it waits for.
func (r *run) end(ctx context.Context, d *db.DB, sub *models.Subscription, e subscriptions.DueEnd) error {
	preview, err := r.f.Lifecycle.PreviewDueEnd(ctx, d, sub, e, r.at)
	if err != nil {
		return err
	}
	kind, reason := endKind(e)
	blockers := r.passBlockers(billing.ForecastEnd)
	if preview.Held.Reason != "" {
		item := r.item(billing.ForecastEnd, kind, reason, r.dueAt(sub), sub)
		item.Held = ptr("it waits for a read of its provider: " + preview.Held.Reason)
		item.Blockers = blockers
		r.items = append(r.items, item)
		return nil
	}
	if !preview.Applies {
		return nil
	}
	item := r.item(billing.ForecastEnd, kind, reason, r.dueAt(sub), sub)
	item.Blockers = blockers
	r.items = append(r.items, item)
	for _, effect := range preview.Effects {
		if _, ok := effect.(lifecycle.QueueProviderCancel); !ok || r.f.Dunning.DeferDelete == nil {
			continue
		}
		intentType, ok := intents.ProviderCancelType(&preview.After)
		if !ok {
			continue
		}
		due, queues := subscriptions.ProviderStopDue(&preview.After, r.at)
		if !queues {
			continue
		}
		stop := r.item(billing.ForecastProviderWrite, intentType, "terminal lifecycle outcome; the provider schedule must stop billing", due, &preview.After)
		stop.Blockers = r.systemWriteBlockers(ctx, intentType, string(preview.After.Rail))
		r.items = append(r.items, stop)
	}
	return r.messages(ctx, &preview.After, preview.Notices, blockers)
}

// messages are the notices a decision queues, each with what its send job
// would do with it.
func (r *run) messages(ctx context.Context, sub *models.Subscription, notices []*models.NotificationEvent, blockers []billing.PendingActionBlocker) error {
	for _, n := range notices {
		item := r.item(billing.ForecastMessage, string(n.EventType), "a message to the customer", r.at, sub)
		item.Blockers = blockers
		if r.f.Messages != nil {
			skip, err := r.f.Messages.Fate(ctx, r.mid, n.CustomerID, string(n.EventType), n.Data)
			if err != nil {
				return err
			}
			if skip != "" {
				why := "not sent: " + skip
				item.Held = &why
			}
		}
		r.items = append(r.items, item)
	}
	return nil
}

// overdue is the billing pass's overdue renewals: provider-billed rows whose
// paid period ended before their rail's deadline, whose provider OpenRails
// asks.
func (r *run) overdue(ctx context.Context) error {
	if r.f.Dunning == nil {
		return nil
	}
	return r.f.dry(ctx, func(ctx context.Context, d *db.DB) error {
		return r.f.Dunning.PlanOverdueRenewals(ctx, d, r.mid, r.at, func(row gen.ListOverdueRenewalsRow) error {
			sub, err := subscriptions.NewSubscriptionRepo(d).GetByID(ctx, row.ID)
			if err != nil {
				return err
			}
			r.change(sub, *row.CurrentPeriodEndsAt, "unverified", "its renewal is overdue: OpenRails asks its provider, access kept", r.passBlockers(billing.ForecastChange))
			return nil
		})
	})
}

// usage is the usage pass's due collections: open usage invoices, and
// merchant invoices charged automatically, it would charge.
func (r *run) usage(ctx context.Context) error {
	if r.f.Money == nil {
		return nil
	}
	params := gen.ListDueUsageCollectionsParams{Now: r.at, MerchantID: &r.mid, RowLimit: 200}
	for {
		var page []gen.ListDueUsageCollectionsRow
		if err := r.f.dry(ctx, func(ctx context.Context, d *db.DB) error {
			var err error
			page, err = d.Gen(ctx).ListDueUsageCollections(ctx, params)
			return err
		}); err != nil {
			return fmt.Errorf("forecast: due usage collections: %w", err)
		}
		for _, row := range page {
			if err := r.f.dry(ctx, func(ctx context.Context, d *db.DB) error {
				quote, err := r.f.Money.QuoteDueUsageCollection(ctx, d, row.CustomerID, row.ID, r.at)
				if err != nil || quote == nil {
					return err
				}
				customer := billing.CustomerID(row.CustomerID)
				amount, err := moneyutil.FormatMoney(quote.Amount, quote.Currency)
				if err != nil {
					return err
				}
				currency := catalog.Currency(quote.Currency)
				kind, reason := "usage_collection", "scheduled collection of usage invoice "
				if row.Origin == string(billing.InvoiceOriginMerchant) {
					kind, reason = "invoice_collection", "scheduled collection of invoice "
				}
				item := billing.ForecastItem{Category: billing.ForecastCharge, Kind: kind, Reason: reason + billing.InvoiceID(row.ID).String(),
					At: row.NextCollectionAttemptAt.UTC(), CustomerID: &customer, Amount: &amount, Currency: &currency, Blockers: r.usageBlockers()}
				if quote.Waits != "" {
					item.Held = &quote.Waits
				} else {
					psp, rail := billing.PSPID(quote.PSPID), billing.Rail(quote.Rail)
					item.PSPID, item.Rail = &psp, &rail
					item.PaymentMethod = r.method(ctx, d, quote.PaymentMethodID)
				}
				r.items = append(r.items, item)
				return nil
			}); err != nil {
				return fmt.Errorf("forecast: usage invoice %s: %w", row.ID, err)
			}
		}
		if len(page) < int(params.RowLimit) {
			return nil
		}
		last := page[len(page)-1]
		params.AfterAt, params.AfterMerchantID, params.AfterID = &last.NextCollectionAttemptAt, &last.MerchantID, &last.ID
	}
}

// queued is the merchant's provider operations already queued: what each
// would do at the runner's gates with the controls open.
func (r *run) queued(ctx context.Context) error {
	after := uuid.Nil
	for {
		rows, err := r.f.DB.Gen(ctx).ListPendingActions(ctx, gen.ListPendingActionsParams{MerchantID: r.mid, AfterID: after, RowLimit: 500})
		if err != nil {
			return fmt.Errorf("forecast: queued operations: %w", err)
		}
		views := make([]billing.ForecastItem, len(rows))
		methods := make([]*billing.ForecastPaymentMethod, len(rows))
		if err := r.f.dry(ctx, func(ctx context.Context, d *db.DB) error {
			for i, row := range rows {
				if row.Status == intents.StatusInFlight {
					continue
				}
				var err error
				if views[i], err = queuedItem(ctx, d, row, r.current); err != nil {
					return fmt.Errorf("operation %s: %w", row.ID, err)
				}
				t, err := termsOf(ctx, d, row)
				if err != nil {
					return fmt.Errorf("operation %s: %w", row.ID, err)
				}
				methods[i] = r.method(ctx, d, t.method)
				if t.wallet != "" {
					methods[i] = &billing.ForecastPaymentMethod{Wallet: &t.wallet}
				}
			}
			return nil
		}); err != nil {
			return fmt.Errorf("forecast: queued operations: %w", err)
		}
		for i, row := range rows {
			if row.Status != intents.StatusInFlight {
				r.queuedOne(ctx, row, views[i], methods[i])
			}
		}
		if len(rows) < 500 {
			return nil
		}
		after = rows[len(rows)-1].ID
	}
}

func (r *run) queuedOne(ctx context.Context, row gen.BillingProviderIntent, item billing.ForecastItem, method *billing.ForecastPaymentMethod) {
	item.Kind, item.Reason, item.At, item.PaymentMethod = row.IntentType, row.IntentType, row.NextAttemptAt.UTC(), method
	if row.OriginReason != nil {
		item.Reason = *row.OriginReason
	}
	rail := billing.Rail(row.Rail)
	item.Rail = &rail
	switch {
	case row.Status == intents.StatusUnknownNeedsVerify && intents.Submitted(row):
		item.Held = ptr("its attempt may have reached the provider: it is read back there, never sent again")
	case row.NextAttemptAt.After(r.at) && row.LastFailureReason == nil:
		// A held one is due at its next look; one never tried, at its time.
		item.Held = ptr("not due until " + row.NextAttemptAt.UTC().Format(time.RFC3339))
	case r.f.Runner != nil:
		// As it would run with every control released.
		switch hold := r.f.Runner.Preview(ctx, row, controls.Controls{Writes: controls.Full, DestructiveArmed: true, BookArmed: true}); {
		case hold.Superseded:
			item.Held = ptr("no longer applies: " + hold.Reason)
		case !hold.Until.IsZero():
			item.Held = ptr("not due until " + hold.Until.UTC().Format(time.RFC3339) + ": " + hold.Reason)
		case hold.Reason != "":
			item.Held = ptr(hold.Reason)
		}
	}
	r.items = append(r.items, item)
}

// charge is a quoted charge of sub.
func (r *run) charge(ctx context.Context, d *db.DB, sub *models.Subscription, kind, reason string, at time.Time, quote subscriptions.RenewalQuote) {
	item := r.item(billing.ForecastCharge, kind, reason, at, sub)
	amount, currency := r.money.Amount(quote.Terms.Amount, quote.Terms.Currency), catalog.Currency(quote.Terms.Currency)
	psp, rail := billing.PSPID(quote.PSPID), billing.Rail(quote.Rail)
	item.Amount, item.Currency, item.PSPID, item.Rail = &amount, &currency, &psp, &rail
	item.PaymentMethod = r.method(ctx, d, quote.PaymentMethodID)
	item.Blockers = r.passBlockers(billing.ForecastCharge)
	r.items = append(r.items, item)
}

func (r *run) change(sub *models.Subscription, at time.Time, kind, reason string, blockers []billing.PendingActionBlocker) {
	item := r.item(billing.ForecastChange, kind, reason, at, sub)
	item.Blockers = blockers
	r.items = append(r.items, item)
}

// held is an item the pass would leave as it is, and why.
func (r *run) held(category billing.ForecastCategory, kind string, sub *models.Subscription, why string) {
	item := r.item(category, kind, why, r.dueAt(sub), sub)
	item.Held = &why
	r.items = append(r.items, item)
}

func (r *run) item(category billing.ForecastCategory, kind, reason string, at time.Time, sub *models.Subscription) billing.ForecastItem {
	customer, id := billing.CustomerID(sub.CustomerID), billing.SubscriptionID(sub.ID)
	item := billing.ForecastItem{Category: category, Kind: kind, Reason: reason, At: at.UTC(), CustomerID: &customer, SubscriptionID: &id, Blockers: []billing.PendingActionBlocker{}}
	if sub.PspID != uuid.Nil {
		psp := billing.PSPID(sub.PspID)
		item.PSPID = &psp
	}
	if sub.Rail != "" {
		rail := billing.Rail(sub.Rail)
		item.Rail = &rail
	}
	return item
}

// method is the card a charge would use.
func (r *run) method(ctx context.Context, d *db.DB, id uuid.UUID) *billing.ForecastPaymentMethod {
	if id == uuid.Nil {
		return nil
	}
	if m, ok := r.methods[id]; ok {
		return m
	}
	row, err := d.Gen(ctx).GetPaymentMethodByID(ctx, gen.GetPaymentMethodByIDParams{MerchantID: r.mid, ID: id})
	if err != nil {
		return nil
	}
	pm := billing.PaymentMethodID(id)
	out := &billing.ForecastPaymentMethod{ID: &pm, Brand: row.CardBrand, Last4: row.CardLast4}
	r.methods[id] = out
	return out
}

// passBlockers are the controls that hold what the billing pass decides of a
// category now: readonly observes only; limited queues charges parked and
// holds ends; held rebills select no charge; disarmed actions hold ends.
func (r *run) passBlockers(category billing.ForecastCategory) []billing.PendingActionBlocker {
	var held []string
	switch p := r.current.Posture(); {
	case p.ReadOnly():
		held = append(held, incidents.ControlReadonly)
	case p.Limited() && category != billing.ForecastChange:
		held = append(held, incidents.ControlLimited)
	}
	if category == billing.ForecastCharge && r.current.RebillsHeld {
		held = append(held, incidents.ControlRebills)
	}
	if category == billing.ForecastEnd && !r.current.DestructiveArmed {
		held = append(held, incidents.ControlDisarmed)
	}
	return blockersOf(held)
}

// systemWriteBlockers are the controls that hold a system operation of
// intentType on rail now.
func (r *run) systemWriteBlockers(ctx context.Context, intentType, rail string) []billing.PendingActionBlocker {
	return Blockers(ctx, gen.BillingProviderIntent{IntentType: intentType, Rail: rail, Origin: string(intents.OriginSystem)}, r.current)
}

// usageBlockers: the usage pass queues no collection below full writes, nor
// while rebills are held.
func (r *run) usageBlockers() []billing.PendingActionBlocker {
	out := []billing.PendingActionBlocker{}
	switch p := r.current.Posture(); {
	case p.ReadOnly():
		out = append(out, billing.BlockerReadonly)
	case p.Limited():
		out = append(out, billing.BlockerLimited)
	}
	if r.current.RebillsHeld {
		out = append(out, billing.BlockerRebillsHeld)
	}
	return out
}

// dueAt is when the pass found sub due.
func (r *run) dueAt(sub *models.Subscription) time.Time {
	if at, ok := r.dues[sub.ID]; ok {
		return at
	}
	return subscriptions.DueInstant(sub, collection.Case{}, false)
}

func endKind(e subscriptions.DueEnd) (kind, reason string) {
	switch e {
	case subscriptions.EndAwaitingMethod:
		return "awaiting_method_expired", "its wait for a new card outlived its dunning window"
	case subscriptions.EndAdviceDeferred:
		return "issuer_deferred", "the issuer deferred every retry past its next renewal"
	case subscriptions.EndPolicySpent:
		return "policy_spent", "the merchant's current dunning policy allows no more retries"
	}
	return "held_outcome", "its held terminal outcome applies once destructive actions are armed"
}

func ptr[T any](v T) *T { return &v }
