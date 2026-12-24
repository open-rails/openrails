package ccbill

import (
	"context"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	ccbillint "github.com/open-rails/openrails/internal/integrations/ccbill"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/rails"
	"github.com/open-rails/openrails/internal/reconcile"
	"github.com/open-rails/openrails/internal/shared/moneyutil"
	"github.com/open-rails/openrails/internal/subscriptionlog"
)

// Fetcher pulls CCBill via DataLink batch exports: the ACTIVEMEMBERS roster,
// and REBILL/CANCELLATION/EXPIRE/REFUND/CHARGEBACK over [Since,Until), a day
// per export. A live account is Paced: one read is the roster (an empty
// window) or one day of transactions (TransactionsOnly).
type Fetcher struct {
	DataLink *ccbillint.DataLinkClient
}

// NewFetcher builds a fetcher over an existing DataLink client.
func NewFetcher(dl *ccbillint.DataLinkClient) *Fetcher {
	return &Fetcher{DataLink: dl}
}

func (f *Fetcher) Name() string { return string(reconcile.ProviderCCBill) }

// Paced reports whether the account's DataLink answers once an hour.
func (f *Fetcher) Paced() bool { return f.DataLink.Paced() }

// PacingInterval reports the minimum interval between DataLink requests on a
// paced account.
func (f *Fetcher) PacingInterval() time.Duration { return ccbillint.DataLinkInterval }

func (f *Fetcher) Capabilities() reconcile.Capabilities {
	return reconcile.Capabilities{
		Subscriptions: true,
		Transactions:  true,
		Refunds:       true,
		Chargebacks:   true,
		Vault:         false,
	}
}

func (f *Fetcher) Fetch(ctx context.Context, params reconcile.FetchParams) (*reconcile.RemoteSnapshot, error) {
	observedAt := reconcile.FetchObservedAt(params)
	snap := &reconcile.RemoteSnapshot{
		Provider:     reconcile.ProviderCCBill,
		FetchedAt:    observedAt,
		Capabilities: f.Capabilities(),
	}

	// Transaction-type exports need a window; default to the trailing 30 days
	// when the caller didn't bound the fetch.
	until := params.Until
	if until.IsZero() {
		until = observedAt
	}
	since := params.Since
	if since.IsZero() {
		since = until.Add(-30 * 24 * time.Hour)
	}
	if f.Paced() && !params.TransactionsOnly && since.Before(until) {
		return nil, fmt.Errorf("ccbill: a live account's DataLink answers once an hour, so its roster and its transactions are separate reads")
	}

	if !params.TransactionsOnly {
		active, err := f.DataLink.FetchActiveMembers(ctx)
		if err != nil {
			return nil, fmt.Errorf("ccbill activemembers export: %w", err)
		}
		for _, rec := range active {
			if params.SubscriptionID != "" && !rails.SameSubscription(string(reconcile.ProviderCCBill), rec.SubscriptionID, params.SubscriptionID) {
				continue
			}
			snap.Subscriptions = append(snap.Subscriptions, RemoteSubscription(rec))
		}
	}

	rows, err := f.DataLink.FetchTransactionExport(ctx, since, until, ccbillint.AllDataLinkTxnTypes)
	if err != nil {
		return nil, fmt.Errorf("ccbill transaction export: %w", err)
	}
	for _, row := range rows {
		if params.SubscriptionID != "" && !rails.SameSubscription(string(reconcile.ProviderCCBill), row.SubscriptionID(), params.SubscriptionID) {
			continue
		}
		switch row.TransactionType {
		case ccbillint.DataLinkTxnCancellation, ccbillint.DataLinkTxnExpire:
			snap.Subscriptions = append(snap.Subscriptions, normalizeTermination(row))
		case ccbillint.DataLinkTxnRebill, ccbillint.DataLinkTxnRefund, ccbillint.DataLinkTxnChargeback:
			snap.Transactions = append(snap.Transactions, RemoteTransaction(row))
		default:
			// Unknown events remain raw evidence, not evidence of a failed charge.
			snap.Transactions = append(snap.Transactions, reconcile.RemoteTransaction{
				SubscriptionID: row.SubscriptionID(),
				Type:           reconcile.TransactionTypeUnknown,
				Success:        false,
				Raw:            rowRaw(row),
			})
		}
	}

	return snap, nil
}

// Callback rebills are checked once DataLink has had this long to list them,
// and for this long after.
const (
	listingGrace  = 36 * time.Hour
	listingWindow = 30 * 24 * time.Hour
)

// ConfirmCallbackRebills stamps the callback rebills snap lists under their
// subscription, resolves the unconfirmed-charge findings they confirm, and
// answers a finding for each callback rebill received between 30 days and 36
// hours ago, before the read reached 36 hours past it, that no read has listed.
func (f *Fetcher) ConfirmCallbackRebills(ctx context.Context, database *db.DB, store *reconcile.PGStore, pspID uuid.UUID, snap *reconcile.RemoteSnapshot, readThrough, now time.Time) ([]reconcile.Finding, error) {
	mid, err := merchant.Require(ctx)
	if err != nil {
		return nil, err
	}
	q := database.Gen(ctx)
	var keys, listings []string
	for _, t := range snap.Transactions {
		key, sub := ccbillint.TransactionID(t.TransactionID), rails.SubscriptionKey(string(reconcile.ProviderCCBill), strings.TrimSpace(t.SubscriptionID))
		if t.Type == reconcile.TransactionTypeSale && key != "" && sub != "" {
			keys, listings = append(keys, key), append(listings, key+":"+sub)
		}
	}
	if len(keys) > 0 {
		if err := q.StampListedRebills(ctx, gen.StampListedRebillsParams{MerchantID: mid.UUID(), PspID: pspID, Keys: keys, Listings: listings, ListedAt: now}); err != nil {
			return nil, fmt.Errorf("stamp listed rebills: %w", err)
		}
	}
	confirmed, err := q.ReconcileListConfirmedUnconfirmedCharges(ctx, gen.ReconcileListConfirmedUnconfirmedChargesParams{MerchantID: mid.UUID(), PspID: pspID})
	if err != nil {
		return nil, err
	}
	for _, id := range confirmed {
		if err := store.MarkFindingVanished(ctx, id); err != nil {
			return nil, fmt.Errorf("resolve confirmed charge %s: %w", id, err)
		}
	}
	if readThrough.IsZero() || readThrough.After(now) {
		readThrough = now
	}
	rows, err := q.ReconcileListUnconfirmedCallbackRebills(ctx, gen.ReconcileListUnconfirmedCallbackRebillsParams{MerchantID: mid.UUID(), PspID: pspID,
		ReceivedFrom: now.Add(-listingWindow), ReceivedBefore: readThrough.Add(-listingGrace)})
	if err != nil {
		return nil, err
	}
	out := make([]reconcile.Finding, 0, len(rows))
	for _, p := range rows {
		local := map[string]any{"payment_id": p.ID.String(), "customer_id": p.CustomerID.String(), "transaction_id": p.TransactionID,
			"amount": strconv.FormatInt(p.Amount, 10), "currency": p.Currency, "received_at": p.CreatedAt.UTC(), "callback_timestamp": p.OccurredAt.UTC()}
		if p.SubscriptionID != nil {
			local["subscription_id"] = p.SubscriptionID.String()
		}
		if p.RailSubscriptionID != nil {
			local["rail_subscription_id"] = *p.RailSubscriptionID
		}
		remote := map[string]any{"source": "ccbill_datalink_export", "read_through": readThrough.UTC()}
		out = append(out, reconcile.Finding{
			Provider:          reconcile.ProviderCCBill,
			Type:              reconcile.FindingChargeUnconfirmed,
			SubjectKey:        p.TransactionID,
			Severity:          reconcile.SeverityHigh,
			Status:            reconcile.FindingStatusRequiresReview,
			RequiresAdmin:     true,
			RecommendedAction: "no CCBill DataLink read lists this rebill under its subscription, recorded from an unsigned callback; check the transaction, its subscription and amount in CCBill's admin before trusting the payment and the period it paid for",
			LocalEvidence:     local,
			RemoteEvidence:    remote,
		})
	}
	return out, nil
}

// ApplySnapshotHistory applies what the read's DataLink export rows state of
// subscriptions an import left without a price, a start or an end's reason, and
// caches any subaccount observed in ACTIVEMEMBERS or transaction export rows.
func (f *Fetcher) ApplySnapshotHistory(ctx context.Context, database *db.DB, merchantID, pspID uuid.UUID, snap *reconcile.RemoteSnapshot, now time.Time) error {
	rows := snapshotRows(snap)
	persistSnapshotSubaccounts(ctx, database, merchantID, pspID, snap, rows, now)
	return ApplyHistory(ctx, database, merchantID, pspID, rows, now)
}

func persistSnapshotSubaccounts(ctx context.Context, database *db.DB, merchantID, pspID uuid.UUID, snap *reconcile.RemoteSnapshot, rows []ccbillint.DataLinkExportRow, now time.Time) {
	if database == nil || snap == nil {
		return
	}
	bySubID := map[string]string{}
	for _, s := range snap.Subscriptions {
		ref := strings.TrimSpace(s.RailSubscriptionID)
		subacc := strings.TrimSpace(s.PlanID)
		if ref != "" && subacc != "" && strings.Trim(subacc, "0123456789") == "" {
			bySubID[ref] = subacc
		}
	}
	for _, row := range rows {
		// A reversal must agree with the sale's scope. It cannot establish it.
		if row.TransactionType == ccbillint.DataLinkTxnRefund || row.TransactionType == ccbillint.DataLinkTxnChargeback {
			continue
		}
		ref := strings.TrimSpace(row.SubscriptionID())
		subacc := strings.TrimSpace(row.Subaccount())
		if ref != "" && subacc != "" && strings.Trim(subacc, "0123456789") == "" {
			bySubID[ref] = subacc
		}
	}
	if len(bySubID) == 0 {
		return
	}
	q := database.Gen(ctx)
	for ref, subacc := range bySubID {
		row, err := q.GetSubscriptionByPSPSubID(ctx, gen.GetSubscriptionByPSPSubIDParams{
			MerchantID:         merchantID,
			PspID:              pspID,
			Rail:               string(models.RailCCBill),
			RailSubscriptionID: ref,
		})
		if err != nil {
			continue
		}
		_, _ = subscriptionlog.SetCCBillSubacc(ctx, q, gen.SetSubscriptionCCBillSubaccParams{
			MerchantID: merchantID,
			ID:         row.ID,
			Subacc:     subacc,
			Now:        now,
		})
	}
}

// RemoteSubscription is one ACTIVEMEMBERS row as a pull reads it.
func RemoteSubscription(rec ccbillint.CCBillRecord) reconcile.RemoteSubscription {
	sub := reconcile.RemoteSubscription{
		RailSubscriptionID: rec.SubscriptionID,
		Status:             reconcile.SubscriptionStatusActive,
		RawStatus:          strings.TrimSpace(rec.Status),
		Email:              strings.TrimSpace(rec.Email),
		Username:           strings.TrimSpace(rec.Username),
		PlanID:             rec.Subaccount,
		NextBillingAt:      activeMemberPaidThrough(rec),
		Raw: reconcile.RawJSON(map[string]any{
			"source": "ccbill_activemembers",
			"record": rec,
		}),
	}
	if amt := strings.TrimSpace(rec.RecurringAmount); amt != "" {
		sub.Amount = amt
		if minor, err := moneyutil.DecimalToRailMinor(ccbillint.DataLinkAccountingCurrency, amt); err == nil && minor > 0 {
			sub.AmountCents = int64(minor)
			sub.Currency = ccbillint.DataLinkAccountingCurrency
		}
	}
	if rec.RecurringPeriodDays > 0 {
		sub.IntervalDays = rec.RecurringPeriodDays
	}
	if !rec.StartedAt.IsZero() {
		started := rec.StartedAt.UTC()
		sub.StartedAt = &started
	}
	if !ccbillint.IsDataLinkActiveStatus(rec.Status) {
		sub.Status = reconcile.SubscriptionStatusUnknown
	}
	return sub
}

// normalizeTermination is a CANCELLATION or EXPIRE export row.
func normalizeTermination(row ccbillint.DataLinkExportRow) reconcile.RemoteSubscription {
	end := rowEnd(row)
	sub := reconcile.RemoteSubscription{
		RailSubscriptionID: row.SubscriptionID(),
		Status:             reconcile.SubscriptionStatusCanceled,
		RawStatus:          string(row.TransactionType),
		Raw:                rowRaw(row),
		EndReason:          string(end.Reason),
		CanceledAt:         end.CanceledAt,
	}
	if row.TransactionType == ccbillint.DataLinkTxnExpire {
		sub.Status = reconcile.SubscriptionStatusExpired
		return sub
	}
	sub.NextBillingAt = end.PaidThrough
	return sub
}

// rowEnd decides a CANCELLATION or EXPIRE row's end from its cancel and
// expire dates.
func rowEnd(row ccbillint.DataLinkExportRow) endDecision {
	facts := endFacts{Ended: row.TransactionType == ccbillint.DataLinkTxnExpire}
	if canceled, err := ccbillint.ParseTime(row.CancelDate()); err == nil {
		facts.CanceledOn = &canceled
	}
	if expires, err := ccbillint.ParseDate(row.ExpireDate()); err == nil {
		paid := ccbillint.DayEnd(expires)
		facts.ExpiresOn = &paid
	} else if expires, err := ccbillint.ParseInstant(row.ExpireDate()); err == nil {
		facts.ExpiresOn = &expires
	}
	return decideEnd(facts)
}

// statusEnd decides the end a status read of a subscription that no longer
// rebills states.
func statusEnd(status ccbillint.SubscriptionStatusResult) endDecision {
	facts := endFacts{Ended: status.RawStatus != statusNotRebilling, PaidTimeLeft: status.RawStatus == statusNotRebilling}
	if canceled, ok := status.CanceledOn(); ok {
		facts.CanceledOn = &canceled
	}
	if expires, ok := status.ExpiresOn(); ok {
		facts.ExpiresOn = &expires
	}
	refunds, _ := status.Count(ccbillint.StatusRefunds)
	voids, _ := status.Count(ccbillint.StatusVoids)
	facts.Reversed = refunds > 0 || voids > 0
	return decideEnd(facts)
}

// endFacts is what CCBill and OpenRails know of a membership's end.
type endFacts struct {
	// Ended: CCBill says the paid time ran out (an Expiration, an EXPIRE row,
	// a status read of 0). Otherwise it stopped the renewal.
	Ended bool
	// CanceledOn and ExpiresOn are CCBill's cancel date and stated paid-through.
	CanceledOn, ExpiresOn *time.Time
	// FailedRebill: CCBill states the renewal failed.
	FailedRebill bool
	// PaidTimeLeft: CCBill states the renewal stopped with paid time left (a
	// status read of 1).
	PaidTimeLeft bool
	// Reversed: a refund or void returned the paid time.
	Reversed bool
	// PaidThrough is OpenRails' own paid-through, read when CCBill states none.
	PaidThrough *time.Time
}

// endDecision is how a CCBill end applies.
type endDecision struct {
	Reason models.EndReason
	// Immediate: access ends now, not at the paid-through.
	Immediate bool
	// PaidThrough is when the paid time ends; nil when neither CCBill nor
	// OpenRails knows.
	PaidThrough *time.Time
	CanceledAt  *time.Time
}

// decideEnd is the one reason rule for every CCBill source. CCBill
// documents no member reason, so none is read as one: a cancel is the
// member's only when CCBill dates it before the paid time ran out (or its
// status read says so), dunning_exhausted only when CCBill states a failed
// rebill, and anything else is unknown, restorable by CCBill's next rebill.
// A failed rebill that stopped the renewal ends access now: CCBill could not
// collect.
func decideEnd(f endFacts) endDecision {
	end := endDecision{Reason: models.EndReasonUnknown, PaidThrough: f.ExpiresOn, CanceledAt: f.CanceledOn}
	if end.PaidThrough == nil {
		end.PaidThrough = f.PaidThrough
	}
	switch {
	case f.FailedRebill:
		end.Reason, end.Immediate = models.EndReasonDunningExhausted, !f.Ended
	case f.PaidTimeLeft:
		end.Reason = models.EndReasonUser
	case f.Reversed:
	case f.CanceledOn != nil && end.PaidThrough != nil && ccbillDay(*f.CanceledOn).Before(ccbillDay(*end.PaidThrough)):
		end.Reason = models.EndReasonUser
	}
	return end
}

// statusNotRebilling is a status read's subscriptionStatus for an active
// subscription with no further rebill.
const statusNotRebilling = "1"

// RemoteTransaction is one rebill, refund or chargeback export row.
func RemoteTransaction(row ccbillint.DataLinkExportRow) reconcile.RemoteTransaction {
	txn := reconcile.RemoteTransaction{
		TransactionID:  row.TransactionID(),
		SubscriptionID: row.SubscriptionID(),
		Success:        true,
		Raw:            rowRaw(row),
	}
	switch row.TransactionType {
	case ccbillint.DataLinkTxnRefund:
		txn.Type = reconcile.TransactionTypeRefund
	case ccbillint.DataLinkTxnChargeback:
		txn.Type = reconcile.TransactionTypeChargeback
	default:
		txn.Type = reconcile.TransactionTypeSale
	}
	if amount := row.Amount(); amount != "" {
		txn.SetAmount(amount)
		txn.AccountingCurrency = ccbillint.DataLinkAccountingCurrency
	}
	if ts, err := ccbillint.ParseTime(row.Timestamp()); err == nil {
		txn.OccurredAt = ts
	}
	return txn
}

// snapshotRows are the DataLink export rows a CCBill read holds.
func snapshotRows(snap *reconcile.RemoteSnapshot) []ccbillint.DataLinkExportRow {
	var out []ccbillint.DataLinkExportRow
	add := func(raw []byte) {
		var r struct {
			Source string   `json:"source"`
			Type   string   `json:"type"`
			Fields []string `json:"fields"`
		}
		if json.Unmarshal(raw, &r) == nil && r.Source == "ccbill_datalink_export" && len(r.Fields) > 0 {
			out = append(out, ccbillint.DataLinkExportRow{TransactionType: ccbillint.DataLinkTxnType(r.Type), Fields: r.Fields})
		}
	}
	for _, t := range snap.Transactions {
		add(t.Raw)
	}
	for _, s := range snap.Subscriptions {
		add(s.Raw)
	}
	return out
}

func rowRaw(row ccbillint.DataLinkExportRow) []byte {
	return reconcile.RawJSON(map[string]any{
		"source": "ccbill_datalink_export",
		"type":   string(row.TransactionType),
		"fields": row.Fields,
	})
}
