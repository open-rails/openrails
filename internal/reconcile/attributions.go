package reconcile

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/riverqueue/river"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/integrations/nmi"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/modules/invoices/observed"
	"github.com/open-rails/openrails/internal/modules/mandates"
	"github.com/open-rails/openrails/internal/modules/payments"
	"github.com/open-rails/openrails/internal/modules/payments/charge"
	"github.com/open-rails/openrails/internal/modules/subscriptions"
	"github.com/open-rails/openrails/internal/shared/moneyutil"
)

// FindingTransactionUnverified is a declared provider charge OpenRails
// recorded no payment for: its id is not the provider's, or the provider's
// record of it is missing, declined or held by no bill.
const FindingTransactionUnverified = "life.import.transaction_unverified"

const (
	// attributionIndexLag: a just-declared id the provider has not indexed
	// is asked for again until this has passed.
	attributionIndexLag = 48 * time.Hour
	attributionBatch    = 1000
)

func unverifiedTransactionSubject(transactionID string) string { return "transaction:" + transactionID }

// RecordUnverifiedTransaction keeps a declared charge as evidence: a finding,
// no payment.
func RecordUnverifiedTransaction(ctx context.Context, q *gen.Queries, merchantID, psp uuid.UUID, transactionID string, subscription *uuid.UUID, reason string) error {
	evidence := map[string]any{"psp_id": billing.PSPID(psp).String(), "transaction_id": transactionID, "reason": reason}
	if subscription != nil {
		evidence["subscription_id"] = billing.SubscriptionID(*subscription).String()
	}
	raw, _ := json.Marshal(evidence)
	action := "No payment was recorded for this declared charge (" + reason + "). Declare the provider's own transaction, or leave it as evidence."
	_, err := q.UpsertReconciliationFinding(ctx, gen.UpsertReconciliationFindingParams{MerchantID: merchantID,
		FindingType: FindingTransactionUnverified, SubjectKey: unverifiedTransactionSubject(transactionID), Severity: "medium",
		Status: "requires_review", RecommendedAction: &action, Evidence: raw})
	return err
}

// ChargeAttributions maps those of the PSP's provider transactions a declared
// book attributed to a subscription.
func (l *PGLocalStateLoader) ChargeAttributions(ctx context.Context, pspID uuid.UUID, transactionIDs []string) (map[string]uuid.UUID, error) {
	mid, err := merchant.Require(ctx)
	if err != nil {
		return nil, err
	}
	return chargeAttributions(ctx, l.DB.Gen(ctx), mid.UUID(), pspID, transactionIDs)
}

func chargeAttributions(ctx context.Context, q *gen.Queries, merchantID, pspID uuid.UUID, ids []string) (map[string]uuid.UUID, error) {
	out := map[string]uuid.UUID{}
	for len(ids) > 0 {
		n := min(len(ids), attributionBatch)
		rows, err := q.ListChargeAttributionsByTransaction(ctx, gen.ListChargeAttributionsByTransactionParams{MerchantID: merchantID, PspID: pspID, TransactionIds: ids[:n], RowLimit: int32(n)}) // #nosec G115 -- n <= attributionBatch
		if err != nil {
			return nil, err
		}
		for _, r := range rows {
			if r.SubscriptionID != nil {
				out[r.TransactionID] = *r.SubscriptionID
			}
		}
		ids = ids[n:]
	}
	return out, nil
}

// AttributionResult counts one read of attributions.
type AttributionResult struct{ Resolved, Unresolvable, Deferred int }

// AttributionPull reports whether a provider pull reads the PSP's charges.
// Such a PSP's attributions wait for the pull, which records and resolves
// them, until its watermark passes them.
type AttributionPull func(ctx context.Context, psp uuid.UUID, rail string) (bool, error)

// KindChargeAttributions reads the charge attributions one import declared.
const KindChargeAttributions = "openrails.charge_attributions"

// ChargeAttributionArgs names the attributions one import declared: its
// transaction ids, by PSP.
type ChargeAttributionArgs struct {
	MerchantID uuid.UUID              `json:"merchant_id"`
	Declared   []DeclaredAttributions `json:"declared"`
}

// DeclaredAttributions are one PSP's declared transaction ids.
type DeclaredAttributions struct {
	PSPID          uuid.UUID `json:"psp_id"`
	TransactionIDs []string  `json:"transaction_ids"`
}

func (ChargeAttributionArgs) Kind() string { return KindChargeAttributions }

func (ChargeAttributionArgs) InsertOpts() river.InsertOpts { return river.InsertOpts{Queue: "billing"} }

// PendingChargeAttributions are the declared attributions still waiting on a
// provider read, oldest due first.
func PendingChargeAttributions(ctx context.Context, q *gen.Queries, merchantID uuid.UUID, declared []DeclaredAttributions) ([]gen.BillingProviderChargeAttribution, error) {
	var out []gen.BillingProviderChargeAttribution
	for _, d := range declared {
		for ids := d.TransactionIDs; len(ids) > 0; {
			n := min(len(ids), attributionBatch)
			rows, err := q.ListChargeAttributionsByTransaction(ctx, gen.ListChargeAttributionsByTransactionParams{MerchantID: merchantID, PspID: d.PSPID, TransactionIds: ids[:n], RowLimit: int32(n)}) // #nosec G115 -- n <= attributionBatch
			if err != nil {
				return nil, err
			}
			for _, r := range rows {
				if r.Status == "pending" && r.NextAttemptAt != nil {
					out = append(out, r)
				}
			}
			ids = ids[n:]
		}
	}
	slices.SortFunc(out, func(a, b gen.BillingProviderChargeAttribution) int { return a.NextAttemptAt.Compare(*b.NextAttemptAt) })
	return out, nil
}

// ResolveChargeAttributions reads rows, one merchant's due attributions, from
// their provider, nmi.MaxQueryIDs per read, and records each approved charge
// on its declared subscription through the same writer a pull uses: settled
// history before the accepted schedule, or the cycle it settles. A missing,
// declined or unplaceable charge records no payment and becomes a finding.
// Another rail's charge is left to a provider pull that reads it, and becomes
// a finding once that pull has read past it, or at once when none does. A
// failed read defers the PSP's rows with backoff.
func ResolveChargeAttributions(ctx context.Context, database *db.DB, merchantID uuid.UUID, rows []gen.BillingProviderChargeAttribution, reader func(context.Context, uuid.UUID) (*nmi.NMIClient, error), pulled AttributionPull, now time.Time) (AttributionResult, error) {
	var res AttributionResult
	q := database.Gen(ctx)
	psps, err := q.ListPSPsForMerchant(ctx, merchantID)
	if err != nil {
		return res, err
	}
	rails := map[uuid.UUID]string{}
	for _, p := range psps {
		rails[p.ID] = p.Rail
	}
	byPSP := map[uuid.UUID][]gen.BillingProviderChargeAttribution{}
	var order []uuid.UUID
	for _, r := range rows {
		if _, ok := byPSP[r.PspID]; !ok {
			order = append(order, r.PspID)
		}
		byPSP[r.PspID] = append(byPSP[r.PspID], r)
	}
	for _, psp := range order {
		pending := byPSP[psp]
		if rail := rails[psp]; rail != string(models.RailNMI) {
			if err := awaitPull(ctx, q, merchantID, psp, rail, pending, pulled, now, &res); err != nil {
				return res, err
			}
			continue
		}
		client, err := reader(ctx, psp)
		if err != nil || client == nil {
			if err := deferAttributions(ctx, q, pending, now.Add(attributionBackoff(pending[0].Attempts)), now, &res); err != nil {
				return res, err
			}
			continue
		}
		schedules := cachedSchedules(client)
		for len(pending) > 0 {
			n := min(len(pending), nmi.MaxQueryIDs)
			ids := make([]string, n)
			for i, r := range pending[:n] {
				ids[i] = r.TransactionID
			}
			report, err := client.TransactionReport(ctx, nmi.QueryFilter{TransactionID: strings.Join(ids, ",")})
			if err != nil {
				// The provider refused or failed: defer the rest of this PSP.
				if err := deferAttributions(ctx, q, pending, now.Add(attributionBackoff(pending[0].Attempts)), now, &res); err != nil {
					return res, err
				}
				break
			}
			if err := resolveAttributions(ctx, database, pending[:n], report, schedules, now, &res); err != nil {
				return res, err
			}
			pending = pending[n:]
		}
	}
	return res, nil
}

// attributionUnpricedWait is how long a charge of a subscription whose price
// is unknown waits for the price.
const attributionUnpricedWait = 7 * 24 * time.Hour

func attributionBackoff(attempts int32) time.Duration {
	wait := 15 * time.Minute << min(attempts, 6)
	return min(wait, 24*time.Hour)
}

// awaitPull settles attributions on a PSP OpenRails does not read by id. Its
// provider pull records the charges it reads, resolving their attributions;
// one the pull has read past without recording, or one no pull reads, is a
// finding. A pull that cannot be told defers the rows.
func awaitPull(ctx context.Context, q *gen.Queries, merchantID, psp uuid.UUID, rail string, rows []gen.BillingProviderChargeAttribution, pulled AttributionPull, now time.Time, res *AttributionResult) error {
	read, err := false, error(nil)
	if pulled != nil {
		read, err = pulled(ctx, psp, rail)
	}
	if err != nil {
		return deferAttributions(ctx, q, rows, now.Add(attributionBackoff(rows[0].Attempts)), now, res)
	}
	var through *time.Time
	if read {
		at, err := q.GetPSPRefreshWatermark(ctx, gen.GetPSPRefreshWatermarkParams{MerchantID: merchantID, PspID: psp})
		switch {
		case errors.Is(err, pgx.ErrNoRows):
		case err != nil:
			return err
		default:
			through = &at
		}
	}
	var waiting []gen.BillingProviderChargeAttribution
	for _, r := range rows {
		occurred := r.CreatedAt
		if r.DeclaredAt != nil {
			occurred = *r.DeclaredAt
		}
		reason := "no provider pull reads " + cmp.Or(rail, "this PSP's") + " charges"
		if read {
			if through == nil || !through.After(occurred) {
				waiting = append(waiting, r)
				continue
			}
			reason = "the provider pull read past it without recording it"
		}
		if err := unresolvableAttribution(ctx, q, r, reason, now, res); err != nil {
			return err
		}
	}
	if len(waiting) == 0 {
		return nil
	}
	return deferAttributions(ctx, q, waiting, now.Add(attributionBackoff(waiting[0].Attempts)), now, res)
}

// unresolvableAttribution closes an attribution that records no payment and
// keeps its charge as a finding.
func unresolvableAttribution(ctx context.Context, q *gen.Queries, r gen.BillingProviderChargeAttribution, reason string, now time.Time, res *AttributionResult) error {
	if _, err := q.MarkChargeAttributionUnresolvable(ctx, gen.MarkChargeAttributionUnresolvableParams{MerchantID: r.MerchantID, PspID: r.PspID, TransactionID: r.TransactionID, Reason: reason, Now: now}); err != nil {
		return err
	}
	res.Unresolvable++
	return RecordUnverifiedTransaction(ctx, q, r.MerchantID, r.PspID, r.TransactionID, r.SubscriptionID, reason)
}

func deferAttributions(ctx context.Context, q *gen.Queries, rows []gen.BillingProviderChargeAttribution, next, now time.Time, res *AttributionResult) error {
	for _, r := range rows {
		if _, err := q.DeferChargeAttribution(ctx, gen.DeferChargeAttributionParams{MerchantID: r.MerchantID, PspID: r.PspID, TransactionID: r.TransactionID, NextAttemptAt: next, Now: now}); err != nil {
			return err
		}
		res.Deferred++
	}
	return nil
}

// resolveAttributions records one read's transactions: each approved
// charge on the subscription its book declared, else the one NMI's record
// names, else as the customer's payment with no access; and each mandate a
// charge would anchor, once NMI's record shows it stored the card.
func resolveAttributions(ctx context.Context, database *db.DB, rows []gen.BillingProviderChargeAttribution, report nmi.TransactionReport, schedules scheduleReader, now time.Time, res *AttributionResult) error {
	found := map[string]nmi.QueryTransaction{}
	for _, t := range report.Transactions {
		found[strings.TrimSpace(t.TransactionID)] = t
	}
	q := database.Gen(ctx)
	for _, r := range rows {
		anchorSettled := false
		unresolvable := func(reason string) error {
			if r.MandateID != nil && !anchorSettled {
				if err := refuseMandateAnchor(ctx, q, r, reason); err != nil {
					return err
				}
			}
			return unresolvableAttribution(ctx, q, r, reason, now, res)
		}
		t, ok := found[r.TransactionID]
		if !ok {
			if r.DeclaredAt != nil && now.Sub(*r.DeclaredAt) < attributionIndexLag || r.DeclaredAt == nil && now.Sub(r.CreatedAt) < attributionIndexLag {
				if err := deferAttributions(ctx, q, []gen.BillingProviderChargeAttribution{r}, now.Add(time.Hour), now, res); err != nil {
					return err
				}
				continue
			}
			if err := unresolvable("the provider has no transaction with this id"); err != nil {
				return err
			}
			continue
		}
		if err := qualifyNMITransaction(t); err != nil {
			if err := unresolvable("the provider's record is unreadable: " + err.Error()); err != nil {
				return err
			}
			continue
		}
		sale := chargeAction(t)
		reason := ""
		switch {
		case sale == nil:
			reason = "the provider's transaction is not a sale"
		case sale.Type == TransactionTypeVoid:
			reason = "the provider voided this sale"
		case !sale.Success:
			reason = "the provider declined this charge"
		case !sale.positive():
			reason = "the provider's sale has no amount"
		}
		if reason != "" {
			if err := unresolvable(reason); err != nil {
				return err
			}
			continue
		}
		sub, why, err := attributedSubscription(ctx, database, r, t, schedules)
		if err != nil {
			return err
		}
		if why != "" {
			if err := unresolvable(why); err != nil {
				return err
			}
			continue
		}
		// A subscription whose price its source did not know places its
		// charge once the import's recovery read or a later book prices it.
		if sub != nil && sub.PriceID == uuid.Nil {
			declared := r.CreatedAt
			if r.DeclaredAt != nil {
				declared = *r.DeclaredAt
			}
			if now.Sub(declared) < attributionUnpricedWait {
				if err := deferAttributions(ctx, q, []gen.BillingProviderChargeAttribution{r}, now.Add(attributionBackoff(r.Attempts)), now, res); err != nil {
					return err
				}
				continue
			}
			if err := unresolvable("its subscription's price is still unknown: declare it, and the charge with it, in a later import"); err != nil {
				return err
			}
			continue
		}
		if r.MandateID != nil {
			if err := settleMandateAnchor(ctx, q, r, t, sale); err != nil {
				return err
			}
			anchorSettled = true
		}
		var placed *uuid.UUID
		if sub == nil {
			// No imported subscription holds it: the customer's payment.
			if err := recordCustomerPayment(ctx, database, r, sale, now); err != nil {
				if errors.Is(err, observed.ErrConflict) || db.IsUniqueViolation(err) {
					if err := unresolvable("the provider transaction is already recorded with other facts"); err != nil {
						return err
					}
					continue
				}
				return fmt.Errorf("record the customer's charge %s: %w", r.TransactionID, err)
			}
		} else {
			sale.SubscriptionID = sub.RailSubscriptionID
			_, err = backfillSubscriptionPayments(ctx, database, sub, []RemoteTransaction{*sale}, now, declaredImportLookback)
			var unplaced *UnresolvedReceiptError
			if errors.As(err, &unplaced) {
				if err := unresolvable("no accepted bill holds it: " + unplaced.Err.Error()); err != nil {
					return err
				}
				continue
			}
			if err != nil {
				return fmt.Errorf("record attributed charge %s: %w", r.TransactionID, err)
			}
			placed = &sub.ID
		}
		rail := string(models.RailNMI)
		payment, err := q.GetPaymentByPSPTransactionID(ctx, gen.GetPaymentByPSPTransactionIDParams{MerchantID: r.MerchantID, PspID: &r.PspID, Channel: string(models.ChannelRail), Rail: &rail, TransactionID: r.TransactionID})
		switch {
		case errors.Is(err, pgx.ErrNoRows):
			if err := unresolvableAttribution(ctx, q, r, "no payment could be recorded for it", now, res); err != nil {
				return err
			}
		case err != nil:
			return err
		case payment.CustomerID != r.CustomerID:
			if err := unresolvableAttribution(ctx, q, r, "the provider transaction is another customer's payment", now, res); err != nil {
				return err
			}
		default:
			if _, err := q.ResolveChargeAttribution(ctx, gen.ResolveChargeAttributionParams{MerchantID: r.MerchantID, PspID: r.PspID, TransactionID: r.TransactionID,
				PaymentID: payment.ID, SubscriptionID: placed, Now: now}); err != nil {
				return err
			}
			res.Resolved++
		}
	}
	return nil
}

// scheduleReader reads NMI's recurring record of schedules by id.
type scheduleReader func(ctx context.Context, ids []string) (map[string]nmi.ScheduleRecord, error)

// cachedSchedules reads each schedule once per pass, nmi.MaxQueryIDs a
// request.
func cachedSchedules(client *nmi.NMIClient) scheduleReader {
	seen := map[string]nmi.ScheduleRecord{}
	read := map[string]bool{}
	return func(ctx context.Context, ids []string) (map[string]nmi.ScheduleRecord, error) {
		var missing []string
		for _, id := range ids {
			if !read[id] {
				missing = append(missing, id)
			}
		}
		for len(missing) > 0 {
			n := min(len(missing), nmi.MaxQueryIDs)
			records, err := client.ReadSchedules(ctx, missing[:n])
			if err != nil {
				return nil, err
			}
			for _, id := range missing[:n] {
				read[id] = true
				if rec, ok := records[id]; ok {
					seen[id] = rec
				}
			}
			missing = missing[n:]
		}
		out := make(map[string]nmi.ScheduleRecord, len(ids))
		for _, id := range ids {
			if rec, ok := seen[id]; ok {
				out[id] = rec
			}
		}
		return out, nil
	}
}

// attributedSubscription is the subscription a charge belongs to: among the
// customer's on the PSP, the schedule whose order id the charge carries (NMI
// names no schedule on a charge; a rebill inherits the order id its schedule
// was signed up with), which wins over the book's; else the one its book
// declared; else the customer's one subscription billing its vault; nil for
// none. why says a declared subscription of another account.
func attributedSubscription(ctx context.Context, database *db.DB, r gen.BillingProviderChargeAttribution, t nmi.QueryTransaction, schedules scheduleReader) (*models.Subscription, string, error) {
	repo := subscriptions.NewSubscriptionRepo(database)
	var declared *models.Subscription
	if r.SubscriptionID != nil {
		sub, err := repo.GetByID(ctx, *r.SubscriptionID)
		if err != nil {
			return nil, "", err
		}
		if sub.PspID != r.PspID || sub.CustomerID != r.CustomerID {
			return nil, "the declared subscription belongs to another account", nil
		}
		declared = sub
	}
	q := database.Gen(ctx)
	if order := strings.TrimSpace(t.OrderID); order != "" {
		rows, err := q.ListCustomerNMISchedules(ctx, gen.ListCustomerNMISchedulesParams{MerchantID: r.MerchantID, CustomerID: r.CustomerID, PspID: r.PspID})
		if err != nil {
			return nil, "", err
		}
		ids := make([]string, 0, len(rows))
		for _, row := range rows {
			if row.ID.String() == order {
				sub, err := repo.GetByID(ctx, row.ID)
				return sub, "", err
			}
			if row.RailSubscriptionID != nil {
				ids = append(ids, *row.RailSubscriptionID)
			}
		}
		if len(ids) > 0 && schedules != nil {
			records, err := schedules(ctx, ids)
			if err != nil {
				return nil, "", err
			}
			var match *uuid.UUID
			for _, row := range rows {
				if row.RailSubscriptionID == nil || strings.TrimSpace(records[*row.RailSubscriptionID].OrderID) != order {
					continue
				}
				if match != nil {
					match = nil
					break
				}
				id := row.ID
				match = &id
			}
			if match != nil {
				sub, err := repo.GetByID(ctx, *match)
				return sub, "", err
			}
		}
	}
	// The provider names none: the book's attachment stands.
	if declared != nil {
		return declared, "", nil
	}
	vault := t.Vault()
	if vault == "" {
		return nil, "", nil
	}
	ids, err := q.ListCustomerSubscriptionsOnVault(ctx, gen.ListCustomerSubscriptionsOnVaultParams{MerchantID: r.MerchantID, CustomerID: r.CustomerID, PspID: r.PspID, Vault: vault})
	if err != nil || len(ids) != 1 {
		return nil, "", err
	}
	sub, err := repo.GetByID(ctx, ids[0])
	return sub, "", err
}

// customerPaymentSource is a charge known by id that no subscription holds:
// the import's historical payment of its customer.
const customerPaymentSource = "import_payment"

// recordCustomerPayment records an approved charge as its customer's
// payment, with no subscription and no access, as a historical payment is:
// one transaction, taking the import's locks in its order.
func recordCustomerPayment(ctx context.Context, database *db.DB, r gen.BillingProviderChargeAttribution, sale *RemoteTransaction, now time.Time) error {
	currency := moneyutil.NormalizeCurrency(sale.Currency)
	amount, err := sale.nativeIn(currency)
	if err != nil {
		return err
	}
	at := sale.OccurredAt.UTC()
	return database.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		d := database.NewWithPgxTx(tx)
		q := d.Gen(ctx)
		if _, err := q.LockCustomerForSpend(ctx, gen.LockCustomerForSpendParams{MerchantID: r.MerchantID, ID: r.CustomerID}); err != nil {
			return err
		}
		if err := q.LockProviderBillIdentity(ctx, gen.LockProviderBillIdentityParams{MerchantID: r.MerchantID.String(), PspID: r.PspID.String(), SourceKind: customerPaymentSource, SourceKey: r.TransactionID}); err != nil {
			return err
		}
		rail := string(models.RailNMI)
		if _, err := q.GetPaymentByPSPTransactionID(ctx, gen.GetPaymentByPSPTransactionIDParams{MerchantID: r.MerchantID, PspID: &r.PspID, Channel: string(models.ChannelRail), Rail: &rail, TransactionID: r.TransactionID}); err == nil {
			return nil
		} else if !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
		_, err := observed.Record(ctx, d, observed.Bill{
			PSPID: r.PspID, CustomerID: r.CustomerID, Owner: observed.OwnerProvider, Kind: "purchase",
			SourceKind: customerPaymentSource, SourceKey: r.TransactionID, ProviderReference: r.TransactionID,
			Currency: currency, Total: amount, DueAt: at,
			Lines: []observed.Line{{Description: "Historical payment", Source: customerPaymentSource, UnitAmount: amount, Amount: amount}},
			Payment: &models.Payment{CustomerID: r.CustomerID, Channel: models.ChannelRail, Rail: models.RailNMI,
				TransactionID: r.TransactionID, Amount: amount, ListAmount: amount, Currency: currency,
				Status: payments.PaymentStatusSucceededValue, MoneyMovement: models.MoneyMovementRail, PurchasedAt: at, CreatedAt: at},
			Settled: true, SettlementSource: "cash",
		}, now)
		return err
	})
}

// settleMandateAnchor lets a mandate cite the charge the source says stored
// its card once NMI's record shows it did: an approved sale on the card's
// vault that NMI's recurring engine did not make.
func settleMandateAnchor(ctx context.Context, q *gen.Queries, r gen.BillingProviderChargeAttribution, t nmi.QueryTransaction, sale *RemoteTransaction) error {
	m, err := q.GetMandate(ctx, gen.GetMandateParams{MerchantID: r.MerchantID, ID: *r.MandateID})
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil || m.InitialTransactionID != nil {
		return err
	}
	vault := ""
	if m.PaymentMethodID != nil {
		pm, err := q.GetPaymentMethodByID(ctx, gen.GetPaymentMethodByIDParams{MerchantID: r.MerchantID, ID: *m.PaymentMethodID})
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
		vault = models.DerefStr(pm.RailCustomerRef)
	}
	switch {
	case vault == "" || t.Vault() != vault:
		return refuseMandateAnchor(ctx, q, r, "the provider's record of it charged another card")
	case nmiRecurringTransaction(sale):
		return refuseMandateAnchor(ctx, q, r, "NMI's recurring engine made it: a renewal, not the customer's signup")
	}
	return mandates.SetLineage(ctx, q, r.MerchantID, m.ID, charge.Mandate{InitialTransactionID: r.TransactionID})
}

// refuseMandateAnchor keeps a mandate the provider did not confirm uncited:
// its schedule cannot be retried until a confirmed agreement is declared.
func refuseMandateAnchor(ctx context.Context, q *gen.Queries, r gen.BillingProviderChargeAttribution, reason string) error {
	evidence, _ := json.Marshal(map[string]any{"psp_id": billing.PSPID(r.PspID).String(), "transaction_id": r.TransactionID, "reason": reason})
	action := fmt.Sprintf("the import named NMI transaction %s as the card's recurring agreement, but %s; OpenRails cannot retry the schedule's declines until a confirmed agreement is declared", r.TransactionID, reason)
	_, err := q.UpsertReconciliationFinding(ctx, gen.UpsertReconciliationFindingParams{MerchantID: r.MerchantID, FindingType: FindingAnchorUnconfirmed,
		SubjectKey: "mandate:" + r.MandateID.String(), Severity: "high", Status: "requires_review", RecommendedAction: &action, Evidence: evidence})
	return err
}

// FindingAnchorUnconfirmed is an imported recurring agreement NMI did not
// confirm: the charge named as its storing sale is not one.
const FindingAnchorUnconfirmed = "life.import.anchor_unconfirmed"
