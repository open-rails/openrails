package reconcile

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/blocks"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/findings"
	"github.com/open-rails/openrails/internal/integrations/nmi"
	"github.com/open-rails/openrails/internal/logx"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/modules/attempts"
	"github.com/open-rails/openrails/internal/modules/mrrhistory"
	"github.com/open-rails/openrails/internal/modules/subscriptions"
	"github.com/open-rails/openrails/internal/shared/uuidutil"
)

const (
	// nmiHistoryWindow is one history read: NMI's transaction search over a
	// month of last changes, paged a thousand at a time.
	nmiHistoryWindow = 30 * 24 * time.Hour
	// nmiHistoryRunWindows bounds the windows one run reads.
	nmiHistoryRunWindows = 12
)

const (
	// FindingHistoryUnplaced is a provider charge the history read placed on
	// no subscription of its vault's customer: recorded as the customer's
	// payment. One on a vault no customer holds is an orphan of the vault
	// (blocks.CustomerUnlinked).
	FindingHistoryUnplaced = "life.history.unplaced"
	// FindingHistoryUnknownSchedule is a schedule the provider charged on a
	// known customer's vault that OpenRails holds no subscription of and NMI's
	// record cannot land. One whose plan is unmapped is no finding: its
	// charges are orphans of the plan (blocks.PriceUnmapped).
	FindingHistoryUnknownSchedule = "life.history.unknown_schedule"
)

// nmiHistoryStep reads the PSP's next windows of NMI history back from its
// cursor and records them; the cursor moves only past a window read and
// recorded. It reads back until NMI answers nothing for historyQuiet before
// the earliest window holding a transaction, or to historyFloor.
func nmiHistoryStep(ctx context.Context, d *db.DB, lc *subscriptions.SubscriptionLifecycleService, client *nmi.NMIClient, merchantID, psp uuid.UUID, now time.Time) (time.Duration, error) {
	q := d.Gen(ctx)
	now = now.Truncate(time.Second)
	setMark := func(domain string, at time.Time) error {
		return q.UpsertPSPHistoryMark(ctx, gen.UpsertPSPHistoryMarkParams{MerchantID: merchantID, PspID: psp, EventDomain: domain, WatermarkAt: at})
	}
	cursor, started, err := historyMark(ctx, q, merchantID, psp, historyCursor)
	if err != nil {
		return 0, err
	}
	if !started {
		// The read begins now; what changes after is the daily read's, from
		// its transactions mark.
		cursor = now
		if err := setMark(historyRows, now); err != nil {
			return 0, err
		}
		if _, marked, err := transactionsMarkOf(ctx, q, merchantID, psp); err != nil {
			return 0, err
		} else if !marked {
			if err := q.UpsertPSPTransactionsMark(ctx, gen.UpsertPSPTransactionsMarkParams{MerchantID: merchantID, PspID: psp, WatermarkAt: now}); err != nil {
				return 0, err
			}
		}
	}
	for range nmiHistoryRunWindows {
		answered, _, err := historyMark(ctx, q, merchantID, psp, historyRows)
		if err != nil {
			return 0, err
		}
		floor := maxTime(historyFloor, answered.Add(-historyQuiet))
		if !cursor.After(floor) {
			return 0, nil
		}
		from := maxTime(cursor.Add(-nmiHistoryWindow), floor)
		filter := nmi.QueryFilter{StartDate: from.Format(nmi.QueryTimeFormat), EndDate: cursor.Add(-time.Second).Format(nmi.QueryTimeFormat)}
		var txns []nmi.QueryTransaction
		if err := client.PageTransactions(nmi.Bulk(ctx), filter, time.Time{}, func(page []nmi.QueryTransaction) error {
			txns = append(txns, page...)
			return nil
		}); err != nil {
			return 0, fmt.Errorf("nmi history [%s, %s): %w", from.Format(time.RFC3339), cursor.Format(time.RFC3339), err)
		}
		if err := recordNMIHistory(ctx, d, lc, client, merchantID, psp, txns, true, now); err != nil {
			return 0, err
		}
		if len(txns) > 0 {
			if err := setMark(historyRows, from); err != nil {
				return 0, err
			}
		}
		if err := setMark(historyCursor, from); err != nil {
			return 0, err
		}
		cursor = from
	}
	return time.Second, nil
}

// nmiCharge is one transaction of the history and where it belongs.
type nmiCharge struct {
	raw      nmi.QueryTransaction
	txns     []RemoteTransaction
	customer uuid.UUID
	sub      uuid.UUID
	// candidates are the customer's subscriptions whose lives span it.
	candidates []gen.ListCustomerPSPSubscriptionsRow
}

// recordNMIHistory places each transaction NMI holds (skipRecorded leaves
// out what OpenRails has recorded) by NMI's attachment rule: the schedule it
// names, else the one subscription of its vault's customer whose life spans
// it, else the one a
// report filtered by each candidate's schedule ties it to, else its
// customer's payment with a finding. A schedule it names that OpenRails does
// not hold, on a known customer's vault, is a finding naming its charges;
// one on a vault no customer holds is recorded nowhere. A renewal charge it
// records renews its live subscription (renewFromRecordedCharges).
func recordNMIHistory(ctx context.Context, d *db.DB, lc *subscriptions.SubscriptionLifecycleService, client *nmi.NMIClient, merchantID, psp uuid.UUID, raw []nmi.QueryTransaction, skipRecorded bool, now time.Time) error {
	q := d.Gen(ctx)
	byID := map[string]*nmiCharge{}
	var order []string
	for _, t := range raw {
		id := strings.TrimSpace(t.TransactionID)
		if id == "" || qualifyNMITransaction(t) != nil {
			continue
		}
		txns := normalizeNMITransaction(t)
		if len(txns) == 0 {
			continue
		}
		if _, seen := byID[id]; !seen {
			order = append(order, id)
		}
		byID[id] = &nmiCharge{raw: t, txns: txns}
	}
	if err := deferOperationCharges(ctx, q, merchantID, byID); err != nil {
		return err
	}
	order = slices.DeleteFunc(order, func(id string) bool { return byID[id] == nil })
	// The history skips what is recorded; the daily read places it again, as
	// a void or refund changes a recorded transaction (recording is
	// idempotent).
	for start := 0; skipRecorded && start < len(order); start += 1000 {
		ids := order[start:min(start+1000, len(order))]
		recorded, err := q.ListRecordedPSPTransactions(ctx, gen.ListRecordedPSPTransactionsParams{MerchantID: merchantID, PspID: psp, TransactionIds: ids})
		if err != nil {
			return err
		}
		for _, id := range recorded {
			delete(byID, id)
		}
	}
	if len(byID) == 0 {
		return nil
	}
	unknown, unknownCustomer, err := placeNMICharges(ctx, q, client, merchantID, psp, byID, order)
	if err != nil {
		return err
	}
	bySub := map[uuid.UUID][]RemoteTransaction{}
	repo := subscriptions.NewSubscriptionRepo(d)
	for _, id := range order {
		c := byID[id]
		if c == nil || unknown[strings.TrimSpace(c.raw.SubscriptionID)] != nil {
			continue
		}
		switch {
		case c.sub != uuid.Nil:
			bySub[c.sub] = append(bySub[c.sub], c.txns...)
		case c.customer != uuid.Nil:
			if err := recordUnplacedCharge(ctx, d, merchantID, psp, c, now); err != nil {
				return err
			}
		case c.raw.Vault() != "":
			// No customer holds its vault: it is placed once one does.
			if err := keepCharge(ctx, d, merchantID, blocks.CustomerUnlinked(psp, c.raw.Vault()), c.raw); err != nil {
				return err
			}
		default:
			if err := noteHistory(ctx, q, merchantID, psp, FindingHistoryUnplaced, "transaction:"+id, map[string]any{"transaction_id": id},
				"NMI holds this charge on no vault: it is recorded nowhere."); err != nil {
				return err
			}
		}
	}
	// A schedule NMI charged on a known customer's vault that OpenRails
	// holds no subscription of lands from NMI's own record, its charges
	// with it; one whose plan is unmapped keeps its charges until it is
	// mapped; one NMI's record cannot land otherwise is a finding naming them.
	for schedule, ids := range unknown {
		var charges []RemoteTransaction
		for _, id := range ids {
			charges = append(charges, byID[id].txns...)
		}
		sub, why, plan, err := landNMISchedule(ctx, d, client, merchantID, psp, unknownCustomer[schedule], schedule, charges, now)
		if err != nil {
			return err
		}
		if sub != uuid.Nil {
			bySub[sub] = append(bySub[sub], charges...)
			continue
		}
		if plan != "" {
			for _, id := range ids {
				if err := keepCharge(ctx, d, merchantID, blocks.PriceUnmapped(psp, plan), byID[id].raw); err != nil {
					return err
				}
			}
			continue
		}
		if err := noteHistory(ctx, q, merchantID, psp, FindingHistoryUnknownSchedule, "nmi_schedule:"+schedule,
			map[string]any{"rail_subscription_id": schedule, "customer_id": billing.CustomerID(unknownCustomer[schedule]).String(), "transaction_ids": ids, "provider": why},
			"NMI charged schedule "+schedule+" on this customer's vault, and OpenRails holds no subscription of it ("+why+"): its charges are not recorded."); err != nil {
			return err
		}
	}
	var settled []uuid.UUID
	for sub, txns := range bySub {
		current, err := repo.GetByID(ctx, sub)
		if err != nil {
			return err
		}
		if current.PriceID == uuid.Nil {
			continue // its charges wait for its price, as its finding says
		}
		var unresolved *UnresolvedReceiptError
		if _, err := backfillSubscriptionPayments(ctx, d, current, txns, now, historyLookback); err != nil && !errors.As(err, &unresolved) {
			return fmt.Errorf("record history of %s: %w", billing.SubscriptionID(sub), err)
		}
		if err := recordScheduleAttempts(attempts.ObservedVia(ctx, "pull"), d.Gen(ctx), current, txns); err != nil {
			return err
		}
		if err := renewFromRecordedCharges(ctx, d, lc, sub, txns, now); err != nil {
			return fmt.Errorf("renew %s from its charges: %w", billing.SubscriptionID(sub), err)
		}
		settled = append(settled, sub)
	}
	if len(settled) == 0 {
		return nil
	}
	// The charges it recorded are paid periods: their MRR history is written.
	return d.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		return mrrhistory.Restate(ctx, d.NewWithPgxTx(tx).Gen(ctx), merchantID, settled, now)
	})
}

// deferOperationCharges drops from byID each charge whose order id names an
// unresolved operation of the merchant (ListUnresolvedOperationOrders): that
// operation's completion books it, and a read booking it first as another
// payment would leave the completion colliding with it.
func deferOperationCharges(ctx context.Context, q *gen.Queries, merchantID uuid.UUID, byID map[string]*nmiCharge) error {
	refs := map[uuid.UUID][]string{}
	for id, c := range byID {
		if ref, ok := operationOrderRef(c.raw.OrderID); ok {
			refs[ref] = append(refs[ref], id)
		}
	}
	if len(refs) == 0 {
		return nil
	}
	live, err := q.ListUnresolvedOperationOrders(ctx, gen.ListUnresolvedOperationOrdersParams{MerchantID: merchantID, Refs: slices.Collect(maps.Keys(refs))})
	if err != nil {
		return fmt.Errorf("read the operations NMI orders name: %w", err)
	}
	for _, ref := range live {
		for _, id := range refs[ref] {
			delete(byID, id)
		}
	}
	return nil
}

// operationOrderRef is the operation reference an NMI order id carries: an
// operation's id, an enrollment's ("upgs-" id), a test run's (id_e2e_…) or a
// renewal's obligation reference.
func operationOrderRef(order string) (uuid.UUID, bool) {
	order = strings.TrimPrefix(strings.TrimSpace(order), "upgs-")
	if len(order) < 36 {
		return uuid.Nil, false
	}
	id, err := uuid.Parse(order[:36])
	return id, err == nil
}

// placeNMICharges identifies a charge by its stated schedule, the sole
// subscription spanning it on its customer's vault, or a filtered report
// that ties it to a candidate. Callers decide what to record.
func placeNMICharges(ctx context.Context, q *gen.Queries, client *nmi.NMIClient, merchantID, psp uuid.UUID, byID map[string]*nmiCharge, order []string) (map[string][]string, map[string]uuid.UUID, error) {
	var named, vaults []string
	for _, c := range byID {
		if s := strings.TrimSpace(c.raw.SubscriptionID); s != "" {
			named = append(named, s)
		}
		if v := c.raw.Vault(); v != "" {
			vaults = append(vaults, v)
		}
	}
	subOf := map[string]uuid.UUID{}
	if len(named) > 0 {
		rows, err := q.ListPSPSubscriptionsByRailID(ctx, gen.ListPSPSubscriptionsByRailIDParams{MerchantID: merchantID, PspID: psp, RailIds: named})
		if err != nil {
			return nil, nil, err
		}
		for _, r := range rows {
			subOf[r.RailSubscriptionID] = r.ID
		}
	}
	customerOf := map[string]uuid.UUID{}
	var customers []uuid.UUID
	if len(vaults) > 0 {
		rows, err := q.ListPSPVaultCustomers(ctx, gen.ListPSPVaultCustomersParams{MerchantID: merchantID, PspID: psp, Vaults: vaults})
		if err != nil {
			return nil, nil, err
		}
		for _, r := range rows {
			if _, held := customerOf[r.Vault]; !held {
				customerOf[r.Vault] = r.CustomerID
				customers = append(customers, r.CustomerID)
			}
		}
	}
	subsOf := map[uuid.UUID][]gen.ListCustomerPSPSubscriptionsRow{}
	if len(customers) > 0 {
		rows, err := q.ListCustomerPSPSubscriptions(ctx, gen.ListCustomerPSPSubscriptionsParams{MerchantID: merchantID, PspID: psp, CustomerIds: customers})
		if err != nil {
			return nil, nil, err
		}
		for _, r := range rows {
			subsOf[r.CustomerID] = append(subsOf[r.CustomerID], r)
		}
	}
	unknown := map[string][]string{} // schedule -> its charges, on a known customer's vault
	unknownCustomer := map[string]uuid.UUID{}
	var ambiguous []*nmiCharge
	for _, id := range order {
		c := byID[id]
		if c == nil {
			continue
		}
		c.customer = customerOf[c.raw.Vault()]
		schedule := strings.TrimSpace(c.raw.SubscriptionID)
		switch {
		case schedule != "" && subOf[schedule] != uuid.Nil:
			c.sub = subOf[schedule]
		case schedule != "" && c.customer != uuid.Nil:
			unknown[schedule], unknownCustomer[schedule] = append(unknown[schedule], id), c.customer
		case c.customer != uuid.Nil:
			action, _ := c.raw.Authorization()
			chargedAt, _ := action.At()
			for _, s := range subsOf[c.customer] {
				if spans(s, chargedAt) {
					c.candidates = append(c.candidates, s)
				}
			}
			switch len(c.candidates) {
			case 1:
				c.sub = c.candidates[0].ID
			case 0:
			default:
				ambiguous = append(ambiguous, c)
			}
		}
	}
	if err := tieByFilteredReport(ctx, client, ambiguous); err != nil {
		return nil, nil, err
	}
	return unknown, unknownCustomer, nil
}

// landNMISchedule lands a schedule NMI charged on a known customer's vault
// from NMI's own record, read by id: NMI lists no deleted schedule. One it
// cannot land answers why, and its plan when that is unmapped.
func landNMISchedule(ctx context.Context, d *db.DB, client *nmi.NMIClient, merchantID, psp, customer uuid.UUID, schedule string, charges []RemoteTransaction, now time.Time) (uuid.UUID, string, string, error) {
	rec, live, err := client.GetSubscription(nmi.Bulk(ctx), schedule)
	if err != nil {
		return uuid.Nil, "", "", fmt.Errorf("nmi schedule %s: %w", schedule, err)
	}
	if strings.TrimSpace(rec.ID) == "" {
		return uuid.Nil, "NMI holds no schedule " + schedule + " under this key", "", nil
	}
	sub, why, err := landNMIRecord(ctx, d, merchantID, psp, customer, rec, live, charges, now)
	if plan := strings.TrimSpace(nmiTerms(rec, live, now).PlanID); err == nil && sub == uuid.Nil && plan != "" && why == unmappedPlanReason(plan, psp) {
		return sub, why, plan, nil
	}
	return sub, why, "", err
}

// keepCharge keeps an NMI charge the history cannot place as an orphan of
// cause, whose release places it again (PlaceTransactions). A cause fixed
// meanwhile leaves it to the next read.
func keepCharge(ctx context.Context, d *db.DB, merchantID uuid.UUID, cause blocks.Cause, raw nmi.QueryTransaction) error {
	// Kept as its ids, amounts and actions: no cardholder's email.
	raw.Email = ""
	err := d.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		return blocks.Keep(ctx, d.NewWithPgxTx(tx).Gen(ctx), merchantID, blocks.Orphan{Cause: cause, Kind: blocks.OrphanTransaction,
			Ref: strings.TrimSpace(raw.TransactionID), Rail: string(models.RailNMI), Facts: map[string]any{"transaction": raw, "vault": raw.Vault()}})
	})
	if errors.Is(err, blocks.ErrCauseFixed) {
		d.Log.InfoContext(ctx, "psp history: a charge's cause was fixed as it was read; the next read places it", "transaction_id", raw.TransactionID, "cause", cause)
		return nil
	}
	return err
}

// PlaceTransactions places NMI charges kept as orphans (blocks.OrphanTransaction)
// again, as the history places what it reads: their cause was released.
func (v *Verifier) PlaceTransactions(ctx context.Context, mid billing.MerchantID, psp uuid.UUID, raw []json.RawMessage) error {
	v.init()
	return v.DB.RunInMerchantConn(merchant.WithID(ctx, mid), func(ctx context.Context) error {
		armed, provider, arming := v.Builder.ArmPSP(ctx, mid, psp)
		switch {
		case arming == PSPArmingUnavailable:
			return fmt.Errorf("place nmi charges of %s: %w", psp, ErrPSPConfigUnavailable)
		case arming != PSPArmed || provider != ProviderNMI:
			return fmt.Errorf("place nmi charges of %s: the PSP is not armed", psp)
		}
		client, _ := NMIReader(armed)
		if client == nil {
			return fmt.Errorf("place nmi charges of %s: no NMI reader", psp)
		}
		txns := make([]nmi.QueryTransaction, 0, len(raw))
		for _, r := range raw {
			var t nmi.QueryTransaction
			if err := json.Unmarshal(r, &t); err != nil {
				return err
			}
			txns = append(txns, t)
		}
		return recordNMIHistory(ctx, v.DB, v.lifecycle(), client, mid.UUID(), psp, txns, true, v.Clock.Now().UTC().Truncate(time.Second))
	})
}

// landNMIRecord lands NMI's record of a schedule on customer: its start, the
// PSP's price mapping its plan, its terms and state. A live one is
// materialized with its access; a deleted one lands ended at its last
// approved charge, why unknown. Without a mapped price it lands nowhere: the
// reason is answered.
func landNMIRecord(ctx context.Context, d *db.DB, merchantID, psp, customer uuid.UUID, rec nmi.V5Subscription, live bool, charges []RemoteTransaction, now time.Time) (uuid.UUID, string, error) {
	schedule := strings.TrimSpace(rec.ID)
	terms := nmiTerms(rec, live, now)
	price, why, err := providerPrice(ctx, d.Gen(ctx), &models.Subscription{MerchantID: merchantID, PspID: psp, Rail: models.RailNMI}, terms)
	if err != nil || price == nil {
		return uuid.Nil, why, err
	}
	var first, last *time.Time
	for _, t := range charges {
		if t.Success && t.Type == TransactionTypeSale {
			at := t.OccurredAt.UTC()
			if first == nil || at.Before(*first) {
				first = &at
			}
			if last == nil || at.After(*last) {
				last = &at
			}
		}
	}
	// Without NMI's start, its earliest approved charge dates it.
	start := terms.StartedAt
	if start == nil {
		if first == nil {
			return uuid.Nil, "NMI's record states no start and no approved charge dates it", nil
		}
		start = first
	}
	var id uuid.UUID
	if live {
		status := models.StatusActive
		if terms.Status == SubscriptionStatusPastDue {
			status = models.StatusPastDue
		}
		res, err := (&PGLocalWriter{DB: d, Now: func() time.Time { return now }}).MaterializeSubscription(ctx, MaterializeSubscriptionAction{Provider: ProviderNMI, PspID: psp,
			Rail: string(models.RailNMI), RailSubscriptionID: schedule, CustomerID: customer, PriceID: price.ID, ProductID: price.ProductID, Status: status,
			PeriodEndsAt: terms.NextBillingAt, StartedAt: *start, StartStated: terms.StartedAt != nil})
		if err != nil {
			return uuid.Nil, "", fmt.Errorf("land NMI schedule %s: %w", schedule, err)
		}
		id = res.SubscriptionID
	} else {
		// NMI states no end of a deleted schedule: it ends at its last
		// approved charge, else its start, why unknown.
		end := start
		if last != nil && last.After(*start) {
			end = last
		}
		unknownEnd := models.CancelTypeUnknown
		sub := &models.Subscription{ID: uuidutil.NewV7(), CustomerID: customer, ProductID: price.ProductID, PriceID: price.ID, PspID: psp, Rail: models.RailNMI,
			RailSubscriptionID: schedule, Status: models.StatusCanceled, CollectionPolicy: models.CollectionPolicyNMISchedule,
			StartedAt: start, EndedAt: end, CancelType: &unknownEnd, CreatedAt: now, UpdatedAt: now}
		if err := d.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
			return subscriptions.NewSubscriptionRepo(d.NewWithPgxTx(tx)).Create(ctx, sub)
		}); err != nil {
			return uuid.Nil, "", fmt.Errorf("land NMI schedule %s: %w", schedule, err)
		}
		id = sub.ID
	}
	if id == uuid.Nil {
		return uuid.Nil, "it is already landed", nil
	}
	if live {
		// Its terms are NMI's, accepted as the read accepts them.
		landed, err := subscriptions.NewSubscriptionRepo(d).GetByID(ctx, id)
		if err != nil {
			return uuid.Nil, "", fmt.Errorf("load NMI schedule %s: %w", schedule, err)
		}
		if err := (&PGLocalWriter{DB: d, Now: func() time.Time { return now }}).AcceptReadSchedule(ctx, landed, terms); err != nil {
			return uuid.Nil, "", fmt.Errorf("provider terms: %w", err)
		}
		if err := d.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
			return readRecurringAgreement(ctx, d.NewWithPgxTx(tx), id, charges, now)
		}); err != nil {
			d.Log.WarnContext(ctx, "psp history: the schedule's recurring agreement was not recorded", "subscription_id", id, logx.Err(err))
		}
	}
	return id, "", nil
}

// spans reports whether the subscription's life spans at: from its start to
// its end; an unknown bound spans.
func spans(s gen.ListCustomerPSPSubscriptionsRow, at time.Time) bool {
	if begin := s.StartedAt; begin != nil && at.Before(begin.Add(-boundarySlack)) {
		return false
	}
	return s.EndedAt == nil || !at.After(s.EndedAt.Add(boundarySlack))
}

// tieByFilteredReport places each ambiguous charge on the candidate whose
// schedule ties it (tieCharges).
func tieByFilteredReport(ctx context.Context, client *nmi.NMIClient, charges []*nmiCharge) error {
	candidates := map[string][]string{}
	byTxn := map[string]*nmiCharge{}
	subOf := map[string]uuid.UUID{}
	for _, c := range charges {
		id := strings.TrimSpace(c.raw.TransactionID)
		byTxn[id] = c
		for _, s := range c.candidates {
			if s.RailSubscriptionID != nil && *s.RailSubscriptionID != "" {
				candidates[id] = append(candidates[id], *s.RailSubscriptionID)
				subOf[*s.RailSubscriptionID] = s.ID
			}
		}
	}
	ties, err := tieCharges(ctx, client, candidates)
	for id, schedule := range ties {
		byTxn[id].sub = subOf[schedule]
	}
	return err
}

// tieCharges is NMI's attachment rule for a charge that names no schedule
// among candidate schedules (by charge): the one whose transaction report
// filtered by it returns the charge. One report per candidate schedule,
// nmi.MaxQueryIDs charges at a time; a charge no report returns is absent.
func tieCharges(ctx context.Context, client *nmi.NMIClient, candidates map[string][]string) (map[string]string, error) {
	bySchedule := map[string][]string{}
	for charge, schedules := range candidates {
		for _, s := range schedules {
			bySchedule[s] = append(bySchedule[s], charge)
		}
	}
	ties := map[string]string{}
	for schedule, charges := range bySchedule {
		for len(charges) > 0 {
			n := min(len(charges), nmi.MaxQueryIDs)
			report, err := client.TransactionReport(nmi.Bulk(ctx), nmi.QueryFilter{TransactionID: strings.Join(charges[:n], ","), SubscriptionID: schedule})
			if err != nil {
				return ties, fmt.Errorf("nmi filtered report of %s: %w", schedule, err)
			}
			for _, t := range report.Transactions {
				id := strings.TrimSpace(t.TransactionID)
				if _, asked := candidates[id]; asked && ties[id] == "" {
					ties[id] = schedule
				}
			}
			charges = charges[n:]
		}
	}
	return ties, nil
}

// recordUnplacedCharge records an approved sale no subscription holds as its
// customer's payment, with a finding, in one transaction; a decline or
// reversal of it is only the finding.
func recordUnplacedCharge(ctx context.Context, d *db.DB, merchantID, psp uuid.UUID, c *nmiCharge, now time.Time) error {
	id := strings.TrimSpace(c.raw.TransactionID)
	return d.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		txdb := d.NewWithPgxTx(tx)
		for i := range c.txns {
			t := &c.txns[i]
			if t.Success && t.Type == TransactionTypeSale {
				if err := recordCustomerPayment(ctx, txdb, merchantID, psp, c.customer, id, t, nil, now); err != nil {
					return fmt.Errorf("record %s as a customer payment: %w", id, err)
				}
			}
		}
		return noteHistory(ctx, txdb.Gen(ctx), merchantID, psp, FindingHistoryUnplaced, "transaction:"+id,
			map[string]any{"transaction_id": id, "customer_id": billing.CustomerID(c.customer).String(), "vault": c.raw.Vault()},
			"NMI holds this charge on the customer's vault and no subscription of theirs it can be placed on: an approved one is recorded as the customer's payment.")
	})
}

func noteHistory(ctx context.Context, q *gen.Queries, merchantID, psp uuid.UUID, kind, subject string, evidence map[string]any, action string) error {
	evidence["psp_id"] = billing.PSPID(psp).String()
	raw, err := json.Marshal(evidence)
	if err != nil {
		return err
	}
	_, err = findings.Raise(ctx, q, findings.Observation{MerchantID: merchantID, FindingType: kind, SubjectKey: subject,
		Status: string(FindingStatusRequiresReview), RecommendedAction: &action, Evidence: raw})
	return err
}
