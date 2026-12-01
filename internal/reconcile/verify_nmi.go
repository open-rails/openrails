package reconcile

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/integrations/nmi"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/modules/attempts"
	"github.com/open-rails/openrails/internal/modules/subscriptions"
	"github.com/open-rails/openrails/internal/shared/moneyutil"
)

// NMIReader is the merchant's armed NMI client and the PSP it reads.
func NMIReader(armed MerchantPullClients) (*nmi.NMIClient, uuid.UUID) {
	p, ok := armed.Probers[ProviderNMI].(*NMISubscriptionProber)
	if !ok || p.Client == nil {
		return nil, uuid.Nil
	}
	return p.Client, armed.Coverage[ProviderNMI].Binding.ID
}

// resolveNMIBatch reads unverified NMI schedules nmi.MaxQueryIDs at a time:
// one recurring report and one transaction query per batch, plus a v5 read
// only for a schedule the report no longer lists. Each row is then decided
// and applied from its own evidence.
func resolveNMIBatch(ctx context.Context, database *db.DB, lc *subscriptions.SubscriptionLifecycleService, client *nmi.NMIClient, psp uuid.UUID, subs []*models.Subscription, now time.Time) error {
	var errs error
	for len(subs) > 0 {
		n := min(len(subs), nmi.MaxQueryIDs)
		errs = errors.Join(errs, resolveNMIChunk(ctx, database, lc, client, psp, subs[:n], now))
		subs = subs[n:]
	}
	return errs
}

func resolveNMIChunk(ctx context.Context, database *db.DB, lc *subscriptions.SubscriptionLifecycleService, client *nmi.NMIClient, psp uuid.UUID, subs []*models.Subscription, now time.Time) error {
	claims, err := paidThroughClaims(ctx, database.Gen(ctx), subs)
	if err != nil {
		return err
	}
	var since time.Time
	for _, s := range subs {
		if s.CurrentPeriodEndsAt != nil {
			at := s.CurrentPeriodEndsAt.UTC().Add(-AlignmentSlack(s.CurrentPeriodStartsAt, s.CurrentPeriodEndsAt))
			if claim, ok := claims[s.ID]; ok {
				// A claimed paid-through is read from the claimed cycle.
				hours, months, err := cycleOf(ctx, database, s)
				if err != nil {
					return err
				}
				at = minTime(at, claimReadSince(claim.PaidThrough, cycleSpan(hours, months), now))
			}
			if since.IsZero() || at.Before(since) {
				since = at
			}
		}
	}
	snaps, errs := readNMISchedules(ctx, database, client, subs, since, now)
	if snaps == nil {
		return errs
	}
	return errors.Join(errs, applyVerified(ctx, database, lc, ProviderNMI, psp, subs, snaps, now, client))
}

// readNMISchedules reads up to nmi.MaxQueryIDs schedules: one recurring
// report and, from since, one transaction query, plus a v5 read only for a
// schedule the report no longer lists. Each read row gets its snapshot; a
// schedule NMI ended has an empty roster. A nil map is a batch read that
// failed.
func readNMISchedules(ctx context.Context, database *db.DB, client *nmi.NMIClient, subs []*models.Subscription, since, now time.Time) (map[uuid.UUID]*RemoteSnapshot, error) {
	ids := make([]string, 0, len(subs))
	for _, s := range subs {
		ids = append(ids, s.RailSubscriptionID)
	}
	records, err := client.ReadSchedules(ctx, ids)
	if err != nil {
		return nil, fmt.Errorf("nmi recurring report: %w", err)
	}
	var sales []nmi.ScheduleSale
	if !since.IsZero() {
		if sales, err = client.SalesForSchedules(ctx, ids, since); err != nil {
			return nil, fmt.Errorf("nmi transaction query: %w", err)
		}
	}
	vaults, err := vaultsOf(ctx, database, subs)
	if err != nil {
		return nil, err
	}
	a := newAttribution(subs, vaults, records)
	for _, sale := range sales {
		if err := a.add(sale); err != nil {
			return nil, err
		}
	}

	snaps := make(map[uuid.UUID]*RemoteSnapshot, len(subs))
	var errs error
	for _, sub := range subs {
		txns := a.txns[sub.ID]
		if a.ambiguous[sub.ID] {
			// Another schedule in the batch shares the vault, or its vault is
			// unknown: read this one alone, by its own schedule id, over the
			// same window.
			var err error
			if txns, err = scheduleSales(ctx, client, sub, vaults, records, since); err != nil {
				errs = errors.Join(errs, err)
				continue
			}
		}
		snap := &RemoteSnapshot{Provider: ProviderNMI, FetchedAt: now, Transactions: txns,
			Coverage:     SnapshotCoverage{SubscriptionsExhaustive: true},
			Capabilities: Capabilities{Subscriptions: true, Transactions: !since.IsZero()}}
		if rec, ok := records[sub.RailSubscriptionID]; ok {
			snap.Subscriptions = []RemoteSubscription{nmiRosterEntry(sub.RailSubscriptionID, rec.NextChargeDate, now)}
		} else {
			// Verify report absence with the v5 read. Only a deletion
			// tombstone proves NMI ended the schedule; E_NOT_FOUND says NMI
			// never held it under this key, which proves nothing of it.
			live, err := client.GetRecurringLiveness(ctx, sub.RailSubscriptionID)
			if err != nil {
				errs = errors.Join(errs, err)
				continue
			}
			switch {
			case live.Found:
				snap.Subscriptions = []RemoteSubscription{nmiRosterEntry(sub.RailSubscriptionID, live.NextChargeDate, now)}
			case !live.Deleted:
				snap.Coverage.SubscriptionsExhaustive, snap.Capabilities.Subscriptions = false, false
				errs = errors.Join(errs, recordProviderRecordAbsent(ctx, database.Gen(ctx), sub))
			}
		}
		// Each sale carries the schedule's next date as its cycle evidence.
		if len(snap.Subscriptions) == 1 {
			for i := range snap.Transactions {
				snap.Transactions[i].NextBillingAt = snap.Subscriptions[0].NextBillingAt
			}
		}
		snaps[sub.ID] = snap
	}
	return snaps, errs
}

// applyVerified decides every read row of one PSP, passes the batch's
// cancellations through the cancel gate once, and applies them. With NMI's
// client, the schedules read past NMIRebillDeadline then settle their cycles
// (settleNMICycles).
func applyVerified(ctx context.Context, database *db.DB, lc *subscriptions.SubscriptionLifecycleService, provider Provider, psp uuid.UUID, subs []*models.Subscription, snaps map[uuid.UUID]*RemoteSnapshot, now time.Time, nmiClient *nmi.NMIClient) error {
	if len(snaps) == 0 {
		return nil
	}
	mid, err := merchant.Require(ctx)
	if err != nil {
		return err
	}
	// A claimed paid-through is settled before the row is decided; a row
	// whose claim stands is decided as claimed, and adopts nothing. A
	// refuted claim's correction ends access: it passes the pass's cancel
	// gate with the pass's cancels.
	refuted, errs := planPaidThroughClaims(ctx, database, provider, subs, snaps, now, nmiClient)
	floor := EvidenceFloorFor(ctx, database, mid.UUID())
	cancels := len(refuted)
	for _, sub := range subs {
		if snap := snaps[sub.ID]; snap != nil {
			window, err := dunningWindowOf(ctx, database, sub)
			if err != nil {
				return fmt.Errorf("verify %s: %w", sub.ID, err)
			}
			if Decide(SubscriptionStateOf(sub), EvidenceBundle{Snapshot: snap, EvidenceFloor: floor}, now, window).Kind == TransitionCancel {
				cancels++
			} else if r, ok := ResumeDecision(SubscriptionStateOf(sub), snap, now); nmiClient != nil && ok && r.Kind == TransitionCancel && overdueNMICycle(sub, now) {
				cancels++ // a skipped cycle's cutoff, which settleNMICycles applies
			}
		}
	}
	ctx = GateCancelPass(ctx, database, mid, provider, psp, cancels)
	errs = errors.Join(errs, correctRefutedClaims(ctx, database, lc, refuted, now))
	var overdue []*models.Subscription
	for _, sub := range subs {
		snap := snaps[sub.ID]
		if snap == nil {
			continue
		}
		read := *sub // the row as read: its converge may move it
		res, err := ConvergeSubscriptionFromSnapshot(ctx, database.Log, database, lc, sub, snap, now, 0)
		if err != nil {
			errs = errors.Join(errs, fmt.Errorf("verify %s: %w", sub.ID, err))
			continue
		}
		database.Log.DebugContext(ctx, "verify: decided from the provider read", "subscription_id", sub.ID, "transition", res.Decision.Kind.String(), "reason", res.Decision.Reason, "applied", res.Applied)
		// A cycle without its price is no obligation OpenRails collects.
		if nmiClient != nil && read.PriceID != uuid.Nil && overdueNMICycle(&read, now) {
			overdue = append(overdue, &read)
		}
	}
	if len(overdue) > 0 {
		errs = errors.Join(errs, settleNMICycles(ctx, database, lc, nmiClient, overdue, snaps, now))
	}
	return errs
}

// scheduleSales are one schedule's sales since, read by its own id.
func scheduleSales(ctx context.Context, client *nmi.NMIClient, sub *models.Subscription, vaults map[uuid.UUID]string, records map[string]nmi.ScheduleRecord, since time.Time) ([]RemoteTransaction, error) {
	if since.IsZero() {
		return nil, nil
	}
	sales, err := client.SalesForSchedules(ctx, []string{sub.RailSubscriptionID}, since)
	if err != nil {
		return nil, fmt.Errorf("nmi transaction query of %s: %w", sub.RailSubscriptionID, err)
	}
	one := newAttribution([]*models.Subscription{sub}, vaults, records)
	for _, sale := range sales {
		if err := one.add(sale); err != nil {
			return nil, err
		}
	}
	return one.txns[sub.ID], nil
}

func nmiRosterEntry(id string, next time.Time, now time.Time) RemoteSubscription {
	entry := RemoteSubscription{RailSubscriptionID: id, Status: SubscriptionStatusUnknown}
	if !next.IsZero() {
		n := next
		entry.NextBillingAt = &n
		entry.Status = SubscriptionStatusActive
		if next.Before(now.Truncate(24 * time.Hour)) {
			entry.Status = SubscriptionStatusPastDue
		}
	}
	return entry
}

// attribution assigns sales to the rows they paid. NMI's transaction report
// usually names no schedule, so a sale is attributed by its vault, then its
// order reference; a sale two rows could claim marks them for a single read.
type attribution struct {
	byRail    map[string]*models.Subscription
	byVault   map[string][]*models.Subscription
	byOrder   map[string][]*models.Subscription
	txns      map[uuid.UUID][]RemoteTransaction
	ambiguous map[uuid.UUID]bool
	only      *models.Subscription
}

func newAttribution(subs []*models.Subscription, vaults map[uuid.UUID]string, records map[string]nmi.ScheduleRecord) *attribution {
	a := &attribution{byRail: map[string]*models.Subscription{}, byVault: map[string][]*models.Subscription{}, byOrder: map[string][]*models.Subscription{},
		txns: map[uuid.UUID][]RemoteTransaction{}, ambiguous: map[uuid.UUID]bool{}}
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

func (a *attribution) add(sale nmi.ScheduleSale) error {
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
		return nil
	}
	transaction, err := remoteSale(sale.SaleAction, target.RailSubscriptionID)
	if err != nil {
		return err
	}
	a.txns[target.ID] = append(a.txns[target.ID], transaction)
	return nil
}

// remoteSale is one sale action of NMI's transaction report as a snapshot
// transaction of the schedule railSubID.
func remoteSale(sale nmi.SaleAction, railSubID string) (RemoteTransaction, error) {
	if err := moneyutil.RequireFiatCurrency(sale.Currency); err != nil {
		return RemoteTransaction{}, err
	}
	if sale.At.IsZero() {
		return RemoteTransaction{}, errors.New("NMI sale has no readable action time")
	}
	amount, err := moneyutil.DecimalToRailMinor(sale.Currency, sale.Amount)
	if err != nil {
		return RemoteTransaction{}, err
	}
	t := RemoteTransaction{TransactionID: sale.TransactionID, SubscriptionID: railSubID, Type: TransactionTypeSale, Success: sale.Success,
		AmountCents: int64(amount), Currency: sale.Currency, OccurredAt: sale.At, Answer: sale.Evidence, CustomerRef: sale.Vault}
	if !sale.Success {
		t.Type, t.DeclineReason, t.DeclineCode = TransactionTypeDecline, sale.Evidence.Text, sale.Evidence.Code
	}
	return t, nil
}

// vaultsOf maps each row to the NMI vault its stored card lives in.
func vaultsOf(ctx context.Context, database *db.DB, subs []*models.Subscription) (map[uuid.UUID]string, error) {
	mid, err := merchant.Require(ctx)
	if err != nil {
		return nil, err
	}
	ids := make([]uuid.UUID, 0, len(subs))
	for _, s := range subs {
		ids = append(ids, s.ID)
	}
	rows, err := database.Gen(ctx).ListSubscriptionVaultRefs(ctx, gen.ListSubscriptionVaultRefsParams{MerchantID: mid.UUID(), Ids: ids})
	if err != nil {
		return nil, fmt.Errorf("verify: load vaults: %w", err)
	}
	out := map[uuid.UUID]string{}
	for _, row := range rows {
		out[row.ID] = strings.TrimSpace(models.DerefStr(row.RailCustomerRef))
	}
	return out, nil
}

// Bulk is the manual refresh read of each NMI PSP of the merchant holding
// more than BulkThreshold unverified rows: one paged roster read and one paged
// transaction read by date range. Each transaction page's charges are
// recorded as payments and checkpointed, so a crashed pass resumes at the next
// page; rows are then decided from their recorded charges. Rows the bulk read
// cannot attribute fall back to batched reads.
func (v *Verifier) Bulk(ctx context.Context, mid billing.MerchantID) error {
	v.init()
	v.mu.Lock()
	if _, running := v.bulking[mid]; running {
		v.mu.Unlock()
		return nil // the running bulk read covers the account
	}
	v.bulking[mid] = map[uuid.UUID]struct{}{}
	v.mu.Unlock()
	defer v.endBulk(mid)
	return v.bulkRead(ctx, mid)
}

func (v *Verifier) bulkRead(ctx context.Context, mid billing.MerchantID) error {
	return v.DB.RunInMerchantConn(merchant.WithID(ctx, mid), func(ctx context.Context) error {
		counts, err := v.DB.Gen(ctx).CountUnverifiedNMISubscriptionsByPSP(ctx, mid.UUID())
		if err != nil {
			return fmt.Errorf("verify: count unverified: %w", err)
		}
		var errs error
		for _, c := range counts {
			if c.Rows > int64(v.BulkThreshold) {
				errs = errors.Join(errs, v.bulkReadPSP(ctx, mid, c.PspID))
			}
		}
		return errs
	})
}

func (v *Verifier) bulkReadPSP(ctx context.Context, mid billing.MerchantID, psp uuid.UUID) error {
	now := v.Clock.Now().UTC()
	armed, provider, ok := v.Builder.BuildPSP(ctx, mid, psp)
	client, _ := NMIReader(armed)
	if !ok || provider != ProviderNMI || client == nil {
		return fmt.Errorf("verify: NMI PSP %s is not armed; its rows stay unverified", psp)
	}
	subs, err := listUnverifiedNMI(ctx, v.DB, mid, psp)
	if err != nil {
		return err
	}
	v.cover(mid, subs)
	v.Log.InfoContext(ctx, "verify: bulk read of the account's unverified rows", "merchant_id", mid.String(), "rows", len(subs))
	if len(subs) == 0 {
		return clearCheckpoint(ctx, v.DB, mid, psp)
	}
	roster, err := readNMIRoster(ctx, client)
	if err != nil {
		return fmt.Errorf("nmi roster: %w", err)
	}
	live := map[string][]string{} // vault -> live schedules
	nextBilling := map[string]*time.Time{}
	for _, s := range roster {
		live[strings.TrimSpace(s.CustomerVaultID)] = append(live[strings.TrimSpace(s.CustomerVaultID)], s.ID)
		if next, err := s.NextBilling(); err == nil {
			nextBilling[s.ID] = &next
		}
	}
	byRail := map[string]*models.Subscription{}
	byID := map[uuid.UUID]*models.Subscription{}
	since := now.Add(-3 * 365 * 24 * time.Hour)
	earliest := now
	for _, s := range subs {
		byRail[s.RailSubscriptionID] = s
		byID[s.ID] = s
		if s.CurrentPeriodEndsAt != nil {
			earliest = minTime(earliest, s.CurrentPeriodEndsAt.UTC().Add(-AlignmentSlack(s.CurrentPeriodStartsAt, s.CurrentPeriodEndsAt)))
		}
	}
	since = maxTime(since, earliest)
	cp, err := loadCheckpoint(ctx, v.DB, mid, psp, since, now)
	if err != nil {
		return err
	}
	q := v.DB.Gen(ctx)
	for page := cp.next; ; page++ {
		// The durable checkpoint stores a one-based ordinal; NMI Query
		// page_number is zero-based. Preserve the stored ordinal convention.
		sales, n, err := client.SalesPage(ctx, cp.since, page-1)
		if err != nil {
			return fmt.Errorf("nmi transaction page %d: %w", page, err)
		}
		perSub := map[*models.Subscription][]RemoteTransaction{}
		ids := make([]string, 0, len(sales))
		for _, sale := range sales {
			ids = append(ids, sale.TransactionID)
		}
		attributed, err := chargeAttributions(ctx, q, mid.UUID(), psp, ids)
		if err != nil {
			return err
		}
		for _, sale := range sales {
			id := sale.SubscriptionID
			if id == "" {
				if schedules := live[sale.VaultID]; len(schedules) == 1 {
					id = schedules[0]
				}
			}
			sub := byRail[id]
			if declared, ok := byID[attributed[sale.TransactionID]]; ok {
				sub = declared
			}
			if sub != nil {
				transaction, err := remoteSale(sale.SaleAction, sub.RailSubscriptionID)
				if err != nil {
					return err
				}
				transaction.NextBillingAt = nextBilling[sub.RailSubscriptionID]
				perSub[sub] = append(perSub[sub], transaction)
			}
		}
		for sub, txns := range perSub {
			if _, err := backfillSubscriptionPayments(ctx, v.DB, sub, txns, now, defaultBackfillLookback); err != nil {
				return err
			}
			if err := refundChargesAfterCancel(ctx, v.DB, sub, txns, now); err != nil {
				return err
			}
			if err := recordScheduleAttempts(attempts.ObservedVia(ctx, "pull"), q, sub, txns); err != nil {
				return err
			}
		}
		if err := saveCheckpoint(ctx, v.DB, mid, psp, page+1); err != nil {
			return err
		}
		if n < nmi.QueryPageLimit {
			break
		}
	}

	charges, err := recordedCharges(ctx, v.DB, mid, subs, cp.since)
	if err != nil {
		return err
	}
	rosterByID := map[string]nmi.V5Subscription{}
	for _, s := range roster {
		rosterByID[s.ID] = s
	}
	cov := armed.Coverage[ProviderNMI]
	localLive, err := q.CountLiveLinkedSubscriptionsForPSP(ctx, gen.CountLiveLinkedSubscriptionsForPSPParams{MerchantID: mid.UUID(), PspID: psp})
	if err != nil {
		return err
	}
	tripped, _ := RosterBreaker{}.Implausible(ProviderNMI, len(roster), int(localLive))
	exhaustive := len(roster) > 0 && cov.Complete() && !tripped
	snaps := map[uuid.UUID]*RemoteSnapshot{}
	var fallback []*models.Subscription
	for _, sub := range subs {
		entry, listed := rosterByID[sub.RailSubscriptionID]
		// The per-id read settles a schedule the roster omits (a deleted one
		// and one NMI never held look alike there) and one whose charges
		// could be a sibling's on its vault.
		if !listed || len(live[strings.TrimSpace(entry.CustomerVaultID)]) > 1 {
			fallback = append(fallback, sub)
			continue
		}
		next, _ := parseNMIV5Date(entry.NextBillingDate)
		snaps[sub.ID] = &RemoteSnapshot{Provider: ProviderNMI, FetchedAt: now, Transactions: charges[sub.ID],
			Subscriptions: []RemoteSubscription{nmiRosterEntry(sub.RailSubscriptionID, next, now)},
			Coverage:      SnapshotCoverage{SubscriptionsExhaustive: exhaustive},
			Capabilities:  Capabilities{Subscriptions: true, Transactions: true}}
	}
	lc := v.lifecycle()
	errs := applyVerified(ctx, v.DB, lc, ProviderNMI, psp, subs, snaps, now, client)
	errs = errors.Join(errs, resolveNMIBatch(ctx, v.DB, lc, client, psp, fallback, now))
	recordReads(ctx, v.DB, mid, subs, now, errs)
	recordPSPReads(ctx, v.DB, mid.UUID(), psp, now, errs)
	if errs != nil {
		return errs
	}
	return clearCheckpoint(ctx, v.DB, mid, psp)
}

func listUnverifiedNMI(ctx context.Context, database *db.DB, mid billing.MerchantID, psp uuid.UUID) ([]*models.Subscription, error) {
	ids, err := database.Gen(ctx).ListUnverifiedSubscriptionIDsForPSP(ctx, gen.ListUnverifiedSubscriptionIDsForPSPParams{MerchantID: mid.UUID(), PspID: psp})
	if err != nil {
		return nil, fmt.Errorf("verify: list unverified nmi rows: %w", err)
	}
	return loadUnverified(ctx, database, mid, ids)
}

// recordedCharges is each row's recorded charges (payments) and declines
// (payment attempts) since, the evidence a bulk pass decides from.
func recordedCharges(ctx context.Context, database *db.DB, mid billing.MerchantID, subs []*models.Subscription, since time.Time) (map[uuid.UUID][]RemoteTransaction, error) {
	ids := make([]uuid.UUID, 0, len(subs))
	rail := map[uuid.UUID]string{}
	for _, s := range subs {
		ids = append(ids, s.ID)
		rail[s.ID] = s.RailSubscriptionID
	}
	rows, err := database.Gen(ctx).ListRecordedSubscriptionCharges(ctx, gen.ListRecordedSubscriptionChargesParams{MerchantID: mid.UUID(), SubscriptionIds: ids, Since: since})
	if err != nil {
		return nil, fmt.Errorf("verify: load recorded charges: %w", err)
	}
	out := map[uuid.UUID][]RemoteTransaction{}
	for _, row := range rows {
		if row.SubscriptionID == nil {
			continue
		}
		sub := *row.SubscriptionID
		t := RemoteTransaction{TransactionID: row.TransactionID, SubscriptionID: rail[sub], Type: TransactionTypeSale, Success: row.Status == "succeeded",
			AmountCents: row.Amount / 10_000, Currency: row.Currency, OccurredAt: row.OccurredAt.UTC()}
		if !t.Success {
			t.Type, t.DeclineCode = TransactionTypeDecline, row.ResponseCode
		}
		out[sub] = append(out[sub], t)
	}
	return out, nil
}

type bulkCheckpoint struct {
	since time.Time
	next  int
}

// loadCheckpoint resumes an interrupted bulk read, or starts a new one.
func loadCheckpoint(ctx context.Context, database *db.DB, mid billing.MerchantID, psp uuid.UUID, since, until time.Time) (bulkCheckpoint, error) {
	row, err := database.Gen(ctx).StartNMIBulkCheckpoint(ctx, gen.StartNMIBulkCheckpointParams{MerchantID: mid.UUID(), PspID: psp, WindowStartsAt: since, WindowEndsAt: until})
	if err != nil {
		return bulkCheckpoint{since: since, next: 1}, fmt.Errorf("verify: bulk checkpoint: %w", err)
	}
	return bulkCheckpoint{since: row.WindowStartsAt, next: int(row.NextPage)}, nil
}

func saveCheckpoint(ctx context.Context, database *db.DB, mid billing.MerchantID, psp uuid.UUID, next int) error {
	return database.Gen(ctx).SetNMIBulkCheckpointPage(ctx, gen.SetNMIBulkCheckpointPageParams{MerchantID: mid.UUID(), PspID: psp, NextPage: int64(next)})
}

func clearCheckpoint(ctx context.Context, database *db.DB, mid billing.MerchantID, psp uuid.UUID) error {
	return database.Gen(ctx).DeleteNMIBulkCheckpoint(ctx, gen.DeleteNMIBulkCheckpointParams{MerchantID: mid.UUID(), PspID: psp})
}

func minTime(a, b time.Time) time.Time {
	if a.Before(b) {
		return a
	}
	return b
}

func maxTime(a, b time.Time) time.Time {
	if a.After(b) {
		return a
	}
	return b
}
