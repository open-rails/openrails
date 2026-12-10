package nmi

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/open-rails/openrails/internal/db/models"
	nmiint "github.com/open-rails/openrails/internal/integrations/nmi"
	"github.com/open-rails/openrails/internal/logx"
	"github.com/open-rails/openrails/internal/reconcile"
)

// verifyLookback is how far back a decision read looks for the attempts of a
// row no source dated: past a year's cycle, so its last attempt is seen.
const verifyLookback = 400 * 24 * time.Hour

// Verify reads up to nmiint.MaxQueryIDs schedules in two requests: the recurring
// report and one transaction search from the batch's earliest period end.
// Only a schedule the report omits has its own record read (v5), and only one
// whose sales the batch cannot place has them searched alone. A failure of
// either batch request reads nothing; anything else fails its row alone.
func (n *nmiPSPReader) Verify(ctx context.Context, subs []*models.Subscription, now time.Time) (map[uuid.UUID]*reconcile.PSPRead, error) {
	ctx = nmiint.Bulk(ctx)
	out := make(map[uuid.UUID]*reconcile.PSPRead, len(subs))
	if len(subs) == 0 {
		return out, nil
	}
	ids := make([]string, 0, len(subs))
	var since time.Time
	for _, s := range subs {
		ids = append(ids, s.RailSubscriptionID)
		at := now.Add(-verifyLookback)
		if s.CurrentPeriodEndsAt != nil {
			at = s.CurrentPeriodEndsAt.UTC().Add(-reconcile.AlignmentSlack(s.CurrentPeriodStartsAt, s.CurrentPeriodEndsAt))
		}
		if since.IsZero() || at.Before(since) {
			since = at
		}
	}
	var vaults map[uuid.UUID]string
	var vaultErr error
	if n.vaultLookup != nil {
		vaults, vaultErr = n.vaultLookup(ctx, subs)
	} else if n.db != nil {
		vaults, vaultErr = vaultsOf(ctx, n.db, subs)
	}
	if vaultErr != nil {
		for _, s := range subs {
			out[s.ID] = &reconcile.PSPRead{Err: vaultErr}
		}
		return out, nil
	}
	records, recordFailed, err := readSchedulesIsolatingXML(ctx, n.client, ids)
	if err != nil {
		return nil, err
	}
	healthyIDs := make([]string, 0, len(ids))
	for _, id := range ids {
		if recordFailed[id] == nil {
			healthyIDs = append(healthyIDs, id)
		}
	}
	var sales []nmiint.ScheduleSale
	var saleFailed map[string]error
	if len(healthyIDs) > 0 {
		sales, saleFailed, err = salesForSchedulesIsolatingXML(ctx, n.client, healthyIDs, since)
		if err != nil {
			return nil, err
		}
	}
	a := newAttribution(subs, vaults, records)
	for _, sale := range sales {
		a.add(sale)
	}
	for _, sub := range subs {
		if ctx.Err() != nil {
			return out, nil
		}
		read := &reconcile.PSPRead{}
		out[sub.ID] = read
		if err := recordFailed[sub.RailSubscriptionID]; err != nil {
			read.Err = err
			continue
		}
		if err := saleFailed[sub.RailSubscriptionID]; err != nil {
			read.Err = err
			continue
		}
		if read.Err = a.failed[sub.ID]; read.Err != nil {
			continue
		}
		txns := a.txns[sub.ID]
		if a.ambiguous[sub.ID] {
			// Another schedule of the batch shares its vault, or its vault is
			// unknown: its sales are searched by its own id.
			if txns, read.Err = scheduleSales(ctx, n.client, sub, vaults, records, since); read.Err != nil {
				if shouldAbortRead(ctx, read.Err) {
					return out, nil
				}
				continue
			}
		}
		snap := &reconcile.RemoteSnapshot{Provider: reconcile.ProviderNMI, FetchedAt: now, Transactions: txns,
			Coverage: reconcile.SnapshotCoverage{SubscriptionsExhaustive: true}, Capabilities: reconcile.Capabilities{Subscriptions: true, Transactions: true}}
		needsV5 := sub.CollectionPolicy != models.CollectionPolicyEngine &&
			((sub.ProviderTerms == nil && sub.PriceID != uuid.Nil) ||
				(sub.CurrentPeriodEndsAt == nil && len(txns) == 0))
		if rec, ok := records[sub.RailSubscriptionID]; ok && !needsV5 {
			snap.Subscriptions = []reconcile.RemoteSubscription{nmiRosterEntry(sub.RailSubscriptionID, rec.NextChargeDate, now)}
		} else {
			// NMI's XML recurring report omits paused_subscription, start_date,
			// and recurring terms, and omits deleted schedules without
			// distinguishing deletion tombstones from E_NOT_FOUND. Read the v5
			// record when absent from the report, when a priced schedule still
			// lacks accepted terms, or when an undated schedule has zero
			// transactions so delayed-start schedules carry start_date and settle.
			v5Rec, found, err := n.client.GetSubscription(ctx, sub.RailSubscriptionID)
			switch {
			case err != nil:
				read.Err = fmt.Errorf("nmi schedule read: %w", err)
				if shouldAbortRead(ctx, err) {
					return out, nil
				}
				continue
			case found:
				terms := nmiTerms(v5Rec, true, now)
				read.Terms = terms
				snap.Subscriptions = []reconcile.RemoteSubscription{*terms}
			case strings.TrimSpace(v5Rec.ID) == "":
				read.Unheld = true
				continue
			default:
				// NMI deletion tombstone: preserve its verbatim plan/start/vault
				// in billing.provider_schedules without altering the empty
				// snapshot that tells Decide the schedule is gone.
				if n.db != nil && reconcile.IsMirrorableSubscription(sub) && sub.PspID != uuid.Nil {
					if mErr := reconcile.MirrorProviderSchedule(ctx, n.db.Gen(ctx), sub.MerchantID, sub.PspID, reconcile.ProviderNMI, *nmiTerms(v5Rec, false, now), now, reconcile.ObservationSourceProbe, nil); mErr != nil && n.db.Log != nil {
						n.db.Log.WarnContext(ctx, "psp reads: mirroring NMI tombstone failed", "subscription_id", sub.ID, logx.Err(mErr))
					}
				}
			}
		}
		// Each sale carries the schedule's next date as its cycle evidence.
		if len(snap.Subscriptions) == 1 {
			for i := range snap.Transactions {
				snap.Transactions[i].NextBillingAt = snap.Subscriptions[0].NextBillingAt
			}
		}
		read.Snapshot = snap
	}
	return out, nil
}

// readSchedulesIsolatingXML reads recurring records for ids in one batch,
// bisecting on deterministic *xml.SyntaxError so one corrupt schedule never
// fails healthy schedules or marks the whole PSP unread.
func readSchedulesIsolatingXML(ctx context.Context, client *nmiint.NMIClient, ids []string) (map[string]nmiint.ScheduleRecord, map[string]error, error) {
	records := make(map[string]nmiint.ScheduleRecord, len(ids))
	failed := map[string]error{}
	if len(ids) == 0 {
		return records, failed, nil
	}
	queue := [][]string{ids}
	bisected := false
	for len(queue) > 0 {
		chunk := queue[0]
		queue = queue[1:]
		if err := ctx.Err(); err != nil {
			return nil, nil, err
		}
		got, err := client.ReadSchedules(ctx, chunk)
		if err != nil {
			if shouldAbortScheduleRead(ctx, err) {
				return nil, nil, fmt.Errorf("nmi recurring report: %w", err)
			}
			if isXMLSyntaxError(err) {
				if len(chunk) > 1 {
					bisected = true
					mid := len(chunk) / 2
					queue = append([][]string{chunk[:mid], chunk[mid:]}, queue...)
					continue
				}
				failed[chunk[0]] = fmt.Errorf("nmi recurring report: %w", err)
				continue
			}
			if !bisected {
				return nil, nil, fmt.Errorf("nmi recurring report: %w", err)
			}
			wrapped := fmt.Errorf("nmi recurring report: %w", err)
			for _, id := range chunk {
				failed[id] = wrapped
			}
			continue
		}
		for k, v := range got {
			records[k] = v
		}
	}
	return records, failed, nil
}

// salesForSchedulesIsolatingXML reads schedule sales for ids in one batch,
// bisecting on deterministic *xml.SyntaxError so one corrupt schedule never
// fails healthy schedules or marks the whole PSP unread.
func salesForSchedulesIsolatingXML(ctx context.Context, client *nmiint.NMIClient, ids []string, since time.Time) ([]nmiint.ScheduleSale, map[string]error, error) {
	var sales []nmiint.ScheduleSale
	failed := map[string]error{}
	if len(ids) == 0 {
		return sales, failed, nil
	}
	queue := [][]string{ids}
	bisected := false
	for len(queue) > 0 {
		chunk := queue[0]
		queue = queue[1:]
		if err := ctx.Err(); err != nil {
			return nil, nil, err
		}
		got, err := client.SalesForSchedules(ctx, chunk, since)
		if err != nil {
			if shouldAbortScheduleRead(ctx, err) {
				return nil, nil, fmt.Errorf("nmi transaction query: %w", err)
			}
			if isXMLSyntaxError(err) {
				if len(chunk) > 1 {
					bisected = true
					mid := len(chunk) / 2
					queue = append([][]string{chunk[:mid], chunk[mid:]}, queue...)
					continue
				}
				failed[chunk[0]] = fmt.Errorf("nmi transaction query: %w", err)
				continue
			}
			if !bisected {
				return nil, nil, fmt.Errorf("nmi transaction query: %w", err)
			}
			wrapped := fmt.Errorf("nmi transaction query: %w", err)
			for _, id := range chunk {
				failed[id] = wrapped
			}
			continue
		}
		sales = append(sales, got...)
	}
	return sales, failed, nil
}

// scheduleSales are one schedule's sales since, read by its own id.
func scheduleSales(ctx context.Context, client *nmiint.NMIClient, sub *models.Subscription, vaults map[uuid.UUID]string, records map[string]nmiint.ScheduleRecord, since time.Time) ([]reconcile.RemoteTransaction, error) {
	sales, err := client.SalesForSchedules(ctx, []string{sub.RailSubscriptionID}, since)
	if err != nil {
		return nil, fmt.Errorf("nmi transaction query of %s: %w", sub.RailSubscriptionID, err)
	}
	one := newAttribution([]*models.Subscription{sub}, vaults, records)
	for _, sale := range sales {
		one.add(sale)
	}
	return one.txns[sub.ID], one.failed[sub.ID]
}

// attribution assigns sales to the rows they paid. NMI's transaction report
// usually names no schedule, so a sale is attributed by its vault, then its
// order reference; a sale two rows could claim marks them for a read alone.
type attribution struct {
	byRail    map[string]*models.Subscription
	byVault   map[string][]*models.Subscription
	byOrder   map[string][]*models.Subscription
	txns      map[uuid.UUID][]reconcile.RemoteTransaction
	ambiguous map[uuid.UUID]bool
	// failed is a row whose sale cannot be read: it fails alone.
	failed map[uuid.UUID]error
	only   *models.Subscription
}

func newAttribution(subs []*models.Subscription, vaults map[uuid.UUID]string, records map[string]nmiint.ScheduleRecord) *attribution {
	a := &attribution{byRail: map[string]*models.Subscription{}, byVault: map[string][]*models.Subscription{}, byOrder: map[string][]*models.Subscription{},
		txns: map[uuid.UUID][]reconcile.RemoteTransaction{}, ambiguous: map[uuid.UUID]bool{}, failed: map[uuid.UUID]error{}}
	for _, s := range subs {
		a.byRail[s.RailSubscriptionID] = s
		if v := vaults[s.ID]; v != "" {
			a.byVault[v] = append(a.byVault[v], s)
		} else if len(subs) > 1 {
			a.ambiguous[s.ID] = true // no known vault: read it by its own schedule id
		}
		a.byOrder[s.ID.String()] = append(a.byOrder[s.ID.String()], s)
		if o := records[s.RailSubscriptionID].OrderID; o != "" && o != s.ID.String() {
			a.byOrder[o] = append(a.byOrder[o], s)
		}
	}
	if len(subs) == 1 {
		a.only = subs[0]
	}
	return a
}

func (a *attribution) add(sale nmiint.ScheduleSale) {
	var target *models.Subscription
	switch vault := a.byVault[sale.VaultID]; {
	case a.byRail[sale.SubscriptionID] != nil:
		target = a.byRail[sale.SubscriptionID]
	case a.only != nil:
		target = a.only
	case len(vault) == 1:
		target = vault[0]
	case len(a.byOrder[sale.OrderID]) == 1 && sale.OrderID != "":
		target = a.byOrder[sale.OrderID][0]
	default:
		for _, s := range vault {
			a.ambiguous[s.ID] = true
		}
		return
	}
	transaction, err := remoteSale(sale.SaleAction, target.RailSubscriptionID)
	if err != nil {
		if a.failed[target.ID] == nil {
			a.failed[target.ID] = fmt.Errorf("nmi sale %s: %w", sale.TransactionID, err)
		}
		return
	}
	a.txns[target.ID] = append(a.txns[target.ID], transaction)
}
