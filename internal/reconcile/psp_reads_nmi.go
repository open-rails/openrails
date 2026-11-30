package reconcile

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/integrations/nmi"
	"github.com/open-rails/openrails/internal/intents"
)

// nmiPSPReader reads NMI schedules for the queue. NMI batches one read used
// here: the transaction search by subscription_id, nmi.MaxQueryIDs schedules
// a request, paged. Three reads NMI forces one by one:
//   - a schedule's own record (v5 GET /subscriptions/{id}): its start date,
//     plan, amount, vault, and whether NMI deleted it. The recurring report
//     omits a deleted schedule and states no start or vault, and no NMI read
//     lists deleted ones.
//   - a vault's sales and cards (transaction search by customer_vault_id,
//     v5 GET /customers/{id}): each takes one vault. Sales are read only for
//     a schedule whose start is unknown, cards only for a vault OpenRails
//     stores a card on.
//   - a schedule's transactions alone when a batch cannot tell whose a
//     transaction is: NMI names no schedule on one, so a batch holds
//     schedules whose vaults differ and a transaction is the one's whose
//     vault it charged. A schedule with no known vault is searched alone, as
//     is a batch's schedule with no transaction when the batch held one on a
//     vault none of it names.
type nmiPSPReader struct {
	client *nmi.NMIClient
	db     *db.DB
}

func (*nmiPSPReader) Batch() int { return nmi.MaxQueryIDs }

// nmiRead is one schedule's read in progress.
type nmiRead struct {
	sub    *models.Subscription
	vault  string
	record nmi.V5Subscription
	txns   []nmi.QueryTransaction
	out    *PSPRead
}

func (r *nmiRead) schedule() string { return strings.TrimSpace(r.sub.RailSubscriptionID) }

// nmiReadCounts are one batch's NMI requests, by kind, as the batch logs them.
type nmiReadCounts struct{ records, searches, alone, vaultSales, vaultCards int }

func (n *nmiPSPReader) Read(ctx context.Context, subs []*models.Subscription, now time.Time) map[uuid.UUID]*PSPRead {
	// A bootstrap's reads yield to the account's live ones.
	ctx = nmi.Bulk(ctx)
	out := make(map[uuid.UUID]*PSPRead, len(subs))
	if len(subs) == 0 {
		return out
	}
	cards, err := vaultsOf(ctx, n.db, subs)
	reads := make([]*nmiRead, 0, len(subs))
	for _, sub := range subs {
		r := &nmiRead{sub: sub, vault: cards[sub.ID], out: &PSPRead{}}
		out[sub.ID] = r.out
		if err != nil {
			r.out.Err = err
			continue
		}
		reads = append(reads, r)
	}
	var counts nmiReadCounts
	var held []*nmiRead
	for _, r := range reads {
		counts.records++
		rec, found, err := n.client.GetSubscription(ctx, r.schedule())
		switch {
		case err != nil:
			r.out.Err = fmt.Errorf("nmi schedule read: %w", err)
			continue
		case strings.TrimSpace(rec.ID) == "":
			// E_NOT_FOUND: NMI never held it under this key.
			r.out.Unheld = true
			continue
		}
		r.record = rec
		if v := strings.TrimSpace(rec.CustomerVaultID); v != "" {
			r.vault = v
		}
		r.out.Terms = nmiTerms(rec, found, now)
		held = append(held, r)
	}
	n.readTransactions(ctx, held, &counts)
	for _, r := range held {
		if r.out.Err != nil {
			continue
		}
		snap := &RemoteSnapshot{Provider: ProviderNMI, FetchedAt: now,
			Coverage: SnapshotCoverage{SubscriptionsExhaustive: true}, Capabilities: Capabilities{Subscriptions: true, Transactions: true}}
		if r.out.Terms.Status != SubscriptionStatusExpired {
			snap.Subscriptions = []RemoteSubscription{*r.out.Terms}
		}
		for _, t := range r.txns {
			if err := qualifyNMITransaction(t); err != nil {
				r.out.Err = err
				break
			}
			for _, txn := range normalizeNMITransaction(t) {
				if txn.SubscriptionID == "" {
					txn.SubscriptionID = r.schedule()
				}
				txn.NextBillingAt = r.out.Terms.NextBillingAt
				snap.Transactions = append(snap.Transactions, txn)
			}
		}
		r.out.Snapshot = snap
	}
	n.readEarlierSales(ctx, held, &counts)
	n.readCards(ctx, held, &counts)
	n.db.Log.InfoContext(ctx, "psp reads: NMI batch", "schedules", len(subs), "records_read_alone", counts.records,
		"schedule_searches", counts.searches, "schedules_searched_alone", counts.alone, "vault_sale_searches", counts.vaultSales, "vault_card_reads", counts.vaultCards)
	return out
}

// nmiTerms is NMI's record of a schedule: ended when NMI deleted it (its
// tombstone keeps its plan and start).
func nmiTerms(rec nmi.V5Subscription, live bool, now time.Time) *RemoteSubscription {
	t := RemoteSubscription{RailSubscriptionID: strings.TrimSpace(rec.ID), Status: SubscriptionStatusExpired, RawStatus: strings.TrimSpace(rec.DelayedCondition),
		CustomerID: strings.TrimSpace(rec.CustomerVaultID), Amount: rec.DeclaredAmount(), Paused: rec.Paused()}
	if rec.Plan != nil {
		t.PlanID = strings.TrimSpace(rec.Plan.ID)
		t.IntervalDays, _ = strconv.Atoi(strings.TrimSpace(rec.Plan.DayFrequency))
		t.IntervalMonths, _ = strconv.Atoi(strings.TrimSpace(rec.Plan.MonthFrequency))
	}
	if at, err := rec.Start(); err == nil {
		t.StartedAt = &at
	}
	if live {
		next, _ := rec.NextBilling()
		entry := nmiRosterEntry(t.RailSubscriptionID, next, now)
		t.Status, t.NextBillingAt = entry.Status, entry.NextBillingAt
	}
	return &t
}

// readTransactions reads every transaction of each schedule's history.
func (n *nmiPSPReader) readTransactions(ctx context.Context, reads []*nmiRead, counts *nmiReadCounts) {
	refs := make([]nmiScheduleRef, len(reads))
	for i, r := range reads {
		refs[i] = nmiScheduleRef{ID: r.schedule(), Vault: r.vault}
	}
	txns, failed := searchSchedules(ctx, n.client, refs, func(string) time.Time { return historyFloor }, counts)
	for _, r := range reads {
		if err := failed[r.schedule()]; err != nil {
			r.out.Err = fmt.Errorf("nmi transaction search: %w", err)
		}
		r.txns = txns[r.schedule()]
	}
}

// nmiScheduleRef is a schedule and the vault it charges, "" when unknown.
type nmiScheduleRef struct{ ID, Vault string }

// searchSchedules reads each schedule's transactions changed since its
// since: one search for up to nmi.MaxQueryIDs schedules whose vaults differ,
// as NMI names no schedule on a transaction and a transaction is the one's
// whose vault it charged. A schedule with no known vault is searched alone,
// as is a batch's schedule with no transaction when the batch held one on a
// vault none of it names.
func searchSchedules(ctx context.Context, client *nmi.NMIClient, refs []nmiScheduleRef, since func(string) time.Time, counts *nmiReadCounts) (map[string][]nmi.QueryTransaction, map[string]error) {
	out := map[string][]nmi.QueryTransaction{}
	failed := map[string]error{}
	type batch struct {
		ids    []string
		vaults map[string]string // vault -> schedule
	}
	var batches []*batch
	var alone []string
	for _, ref := range refs {
		if ref.Vault == "" {
			alone = append(alone, ref.ID)
			continue
		}
		var into *batch
		for _, b := range batches {
			if _, taken := b.vaults[ref.Vault]; len(b.ids) < nmi.MaxQueryIDs && !taken {
				into = b
				break
			}
		}
		if into == nil {
			into = &batch{vaults: map[string]string{}}
			batches = append(batches, into)
		}
		into.ids, into.vaults[ref.Vault] = append(into.ids, ref.ID), ref.ID
	}
	for _, b := range batches {
		from := time.Time{}
		named := map[string]bool{}
		for _, id := range b.ids {
			named[id] = true
			if s := since(id); from.IsZero() || s.Before(from) {
				from = s
			}
		}
		counts.searches++
		txns, err := client.ScheduleTransactions(ctx, b.ids, from)
		if err != nil {
			for _, id := range b.ids {
				failed[id] = err
			}
			continue
		}
		unplaced := false
		for _, t := range txns {
			switch id := strings.TrimSpace(t.SubscriptionID); {
			case named[id]:
				out[id] = append(out[id], t)
			case b.vaults[t.Vault()] != "":
				out[b.vaults[t.Vault()]] = append(out[b.vaults[t.Vault()]], t)
			default:
				unplaced = true
			}
		}
		if unplaced {
			for _, id := range b.ids {
				if len(out[id]) == 0 {
					alone = append(alone, id)
				}
			}
		}
	}
	for _, id := range alone {
		counts.alone++
		txns, err := client.ScheduleTransactions(ctx, []string{id}, since(id))
		if err != nil {
			failed[id] = err
			continue
		}
		out[id] = txns
	}
	return out, failed
}

// readEarlierSales reads, once per vault, the sales of each schedule whose
// subscription's start is unknown, for an approved one before the day its
// schedule began.
func (n *nmiPSPReader) readEarlierSales(ctx context.Context, reads []*nmiRead, counts *nmiReadCounts) {
	sales := map[string][]nmi.CycleTransaction{}
	failed := map[string]error{}
	for _, r := range reads {
		vault := strings.TrimSpace(r.record.CustomerVaultID)
		if r.out.Err != nil || r.sub.StartedAt != nil || r.out.Terms.StartedAt == nil || vault == "" {
			continue
		}
		txns, read := sales[vault]
		if !read && failed[vault] == nil {
			counts.vaultSales++
			var err error
			if txns, err = n.client.ReadCycleTransactions(ctx, nmi.CycleScope{VaultID: vault}, historyFloor); err != nil {
				failed[vault] = err
			} else {
				sales[vault] = txns
			}
		}
		if err := failed[vault]; err != nil {
			r.out.Err = fmt.Errorf("nmi vault sales: %w", err)
			continue
		}
		day := r.out.Terms.StartedAt.UTC().Truncate(24 * time.Hour)
		for _, t := range txns {
			if t.Approved && t.Action == "sale" && !t.At.IsZero() && t.At.Before(day) {
				r.out.Earlier = &RemoteTransaction{TransactionID: t.TransactionID, Type: TransactionTypeSale, Success: true, OccurredAt: t.At, CustomerRef: vault}
				break
			}
		}
	}
}

// readCards reads each schedule's vault once: for the cards OpenRails
// stores on it, as NMI now holds them, and for the card a subscription that
// names none bills (the vault's primary entry). NMI's customer read takes one
// vault.
func (n *nmiPSPReader) readCards(ctx context.Context, reads []*nmiRead, counts *nmiReadCounts) {
	type vaultRead struct {
		customer nmi.V5Customer
		found    bool
		err      error
	}
	done := map[string]*vaultRead{}
	read := func(vault string) *vaultRead {
		if v := done[vault]; v != nil {
			return v
		}
		v := &vaultRead{}
		done[vault] = v
		counts.vaultCards++
		v.customer, v.found, v.err = n.client.GetCustomer(ctx, vault)
		if v.err != nil {
			v.err = fmt.Errorf("nmi vault read: %w", v.err)
		}
		return v
	}
	for _, r := range reads {
		if r.out.Err != nil || r.vault == "" {
			continue
		}
		methods, err := n.db.Gen(ctx).ListVaultPaymentMethods(ctx, gen.ListVaultPaymentMethodsParams{MerchantID: r.sub.MerchantID, PspID: r.sub.PspID, RailCustomerRef: r.vault})
		if err != nil {
			r.out.Err = err
			continue
		}
		if len(methods) == 0 && r.sub.PaymentMethodID != nil {
			continue
		}
		v := read(r.vault)
		if v.err != nil {
			r.out.Err = v.err
			continue
		}
		if !v.found {
			continue
		}
		for _, m := range methods {
			if card, err := intents.NMIVaultCard(v.customer, models.DerefStr(m.RailMethodRef)); err == nil {
				r.out.Cards = append(r.out.Cards, PSPCard{PaymentMethodID: m.ID, Card: card})
			}
		}
		if r.sub.PaymentMethodID == nil {
			if primary := v.customer.PrimaryBilling(); primary != nil {
				if card, err := intents.NMIVaultCard(v.customer, primary.ID); err == nil {
					r.out.Billed = &PSPBilledCard{CustomerRef: r.vault, MethodRef: strings.TrimSpace(primary.ID), Card: card}
				}
			}
		}
	}
}
