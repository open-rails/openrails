package ccbill

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/config"
	"github.com/open-rails/openrails/internal/db/models"
	ccbillint "github.com/open-rails/openrails/internal/integrations/ccbill"
	"github.com/open-rails/openrails/internal/pspimport"
	"github.com/open-rails/openrails/internal/rails"
)

// NewImportSource builds a read-only CCBill DataLink import source for target.
func (r *Rail) NewImportSource(ctx context.Context, target rails.PSPTarget, opts rails.ImportSourceOptions) (rails.ImportSource, error) {
	acc := strings.TrimSpace(target.AccountID)
	if err := config.ValidateRailAccountID(models.RailCCBill, acc); err != nil {
		return nil, pspimport.NotReadable(fmt.Errorf("CCBill account %q: %w", target.AccountID, err))
	}
	subaccounts, defaultSubacc, err := config.CCBillSubaccounts(target.Settings)
	if err != nil {
		return nil, pspimport.NotReadable(fmt.Errorf("CCBill account %q: %w", target.AccountID, err))
	}
	username, err := r.pspSecret(ctx, target, "datalink_username")
	if err != nil {
		return nil, err
	}
	password, err := r.pspSecret(ctx, target, "datalink_password")
	if err != nil {
		return nil, err
	}
	dl := ccbillint.NewDataLinkClient(r.deps.Log, &config.CCBillConfig{
		ClientAccNum:      acc,
		Subaccounts:       subaccounts,
		DefaultSubaccount: defaultSubacc,
		DataLinkUsername:  username,
		DataLinkPassword:  password,
		Sandbox:           target.Environment == config.EnvironmentSandbox,
	})
	dl.ReadOnly, dl.Pacing = true, r.deps.DataLinkPacing
	if r.deps.DataLinkURL != "" {
		dl.BaseURL, dl.LoopbackFixture = r.deps.DataLinkURL, true
	}
	if opts.WireClient != nil {
		wire, ok := opts.WireClient.(func(*ccbillint.DataLinkClient))
		if !ok {
			return nil, fmt.Errorf("ccbill: NewImportSource WireClient has type %T, want func(*ccbill.DataLinkClient)", opts.WireClient)
		}
		if wire != nil {
			wire(dl)
		}
	}
	return &importSource{dl: dl}, nil
}

// RequiresPlausibleRoster reports false for CCBill.
func (r *Rail) RequiresPlausibleRoster() bool { return false }

// IsCredentialsRejected reports whether err is a CCBill DataLink auth error.
func (r *Rail) IsCredentialsRejected(err error) bool {
	return errors.Is(err, ccbillint.ErrDataLinkAuth)
}

// NormalizeTransactionID canonicalizes a CCBill transaction identifier by
// stripping leading zeros while keeping an all-zero value intact.
func (r *Rail) NormalizeTransactionID(id string) string {
	return ccbillint.TransactionID(id)
}

// ImportAccountingCurrency reports the accounting currency DataLink exports use.
func (r *Rail) ImportAccountingCurrency() string {
	return ccbillint.DataLinkAccountingCurrency
}

// importSource reads a CCBill account through DataLink: the ACTIVEMEMBERS
// roster (username, email, signup and rebill dates) and, a day at a time, the
// signups, rebills, cancellations and expiries of the history. A member who
// left is staged from its signup and its end; one whose signup predates the
// history stays unread. CCBill keeps no vault to stage and no catalog to
// read: its terms are the provider price the merchant declares.
type importSource struct {
	dl *ccbillint.DataLinkClient
}

func ccbillDate(s string) (time.Time, bool) {
	t, err := ccbillint.ParseTime(s)
	return t, err == nil
}

func (s *importSource) Roster(ctx context.Context) ([]rails.ImportRecord, error) {
	members, err := s.dl.FetchActiveMembers(ctx)
	if err != nil {
		return nil, fmt.Errorf("ccbill active members: %w", err)
	}
	out := make([]rails.ImportRecord, 0, len(members))
	for _, m := range members {
		f := rails.ImportFacts{}
		f.Add(pspimport.FactSubscriptionRef, m.SubscriptionID)
		f.Add(pspimport.FactUsername, m.Username)
		f.Add(pspimport.FactEmail, m.Email)
		data := pspimport.SubscriptionData{StartedAt: m.StartedAt, NextBillingAt: m.NextBillingAt, Subaccount: strings.TrimSpace(m.Subaccount)}
		data.Evidence, _ = json.Marshal(map[string]any{"source": "ccbill_psp_import", "record": m})
		if data.NextBillingAt == nil && m.ExpiresAt != nil {
			// Canceled with access left: it ends at its expiry.
			end := ccbillint.DayEnd(*m.ExpiresAt)
			data.NextBillingAt, data.Ended, data.EndedAt = &end, true, &end
		}
		remote := RemoteSubscription(m)
		remote.Raw = nil
		data.Remote = &remote
		out = append(out, rails.ImportRecord{Kind: billing.PSPImportSubscription, Ref: m.SubscriptionID, OccurredAt: data.StartedAt, Facts: f, Data: data})
	}
	return out, nil
}

// HistoryWindow is one DataLink export's day: a live account answers one an
// hour, so each day commits apart and a pull waiting for its slot resumes there.
func (s *importSource) HistoryWindow() time.Duration { return 24 * time.Hour }

// historyTypes are read together: one request a day whichever are asked.
var historyTypes = []ccbillint.DataLinkTxnType{
	ccbillint.DataLinkTxnNew,
	ccbillint.DataLinkTxnRebill,
	ccbillint.DataLinkTxnCancellation,
	ccbillint.DataLinkTxnExpire,
}

func (s *importSource) History(ctx context.Context, since, until time.Time, _ bool) ([]rails.ImportRecord, error) {
	rows, err := s.dl.FetchTransactionExport(ctx, since, until, historyTypes)
	if err != nil {
		return nil, fmt.Errorf("ccbill history: %w", err)
	}
	var out []rails.ImportRecord
	for _, row := range rows {
		sub := row.SubscriptionID()
		if sub == "" {
			continue
		}
		switch row.TransactionType {
		case ccbillint.DataLinkTxnNew:
			out = append(out, ccbillSignup(row))
		case ccbillint.DataLinkTxnCancellation, ccbillint.DataLinkTxnExpire:
			if rec, ok := ccbillEnd(row); ok {
				out = append(out, rec)
			}
		case ccbillint.DataLinkTxnRebill:
			if row.TransactionID() == "" {
				continue
			}
			at, _ := ccbillDate(row.Timestamp())
			f := rails.ImportFacts{}
			f.Add(pspimport.FactSubscriptionRef, sub)
			// DataLink's amount is a USD accounting amount, not the billed one.
			remote := RemoteTransaction(row)
			out = append(out, rails.ImportRecord{
				Kind:            billing.PSPImportTransaction,
				Ref:             row.TransactionID(),
				SubscriptionRef: sub,
				OccurredAt:      at,
				Facts:           f,
				Data: pspimport.TransactionData{
					TransactionID: row.TransactionID(),
					Type:          "sale",
					Success:       true,
					Decimal:       row.Amount(),
					OccurredAt:    at,
					Remote:        &remote,
				},
			})
		}
	}
	return out, nil
}

// ccbillSignup fills a member's record from its signup: when it started,
// who it is, and the recurring terms it signed up for.
func ccbillSignup(row ccbillint.DataLinkExportRow) rails.ImportRecord {
	signup, _ := row.Signup()
	f := rails.ImportFacts{}
	f.Add(pspimport.FactSubscriptionRef, row.SubscriptionID())
	f.Add(pspimport.FactUsername, signup.Username)
	f.Add(pspimport.FactEmail, signup.Email)
	data := map[string]any{}
	if subacc := strings.TrimSpace(row.Subaccount()); subacc != "" {
		data["subaccount"] = subacc
	}
	at, ok := ccbillDate(row.Timestamp())
	if ok {
		data["started_at"] = at
	}
	if signup.RecurringAmount != "" && signup.RecurringDays > 0 {
		data["stated"] = pspimport.StatedTerms{Decimal: signup.RecurringAmount, IntervalHours: signup.RecurringDays * 24}
	}
	return rails.ImportRecord{Kind: billing.PSPImportSubscription, Ref: row.SubscriptionID(), OccurredAt: at, Facts: f, Data: data, Merge: true}
}

// ccbillEnd fills a member's record from a cancellation or an expiry: its
// paid time ends on the expire date, and a cancel date dates the decision.
// The cancel is the member's only when CCBill dates it before the expire
// date (a failed rebill's cancel falls on it); otherwise the reason stays
// unknown. False for a row that dates no expiry.
func ccbillEnd(row ccbillint.DataLinkExportRow) (rails.ImportRecord, bool) {
	expires, ok := ccbillDate(row.ExpireDate())
	if !ok {
		return rails.ImportRecord{}, false
	}
	end := ccbillint.DayEnd(expires)
	data := map[string]any{"ended": true, "ended_at": end}
	if subacc := strings.TrimSpace(row.Subaccount()); subacc != "" {
		data["subaccount"] = subacc
	}
	if canceled, ok := ccbillDate(row.CancelDate()); ok {
		data["canceled_at"] = canceled
		if canceled.UTC().Truncate(24 * time.Hour).Before(expires.UTC().Truncate(24 * time.Hour)) {
			data["end_kind"] = "user_canceled"
		}
	}
	f := rails.ImportFacts{}
	f.Add(pspimport.FactSubscriptionRef, row.SubscriptionID())
	return rails.ImportRecord{Kind: billing.PSPImportSubscription, Ref: row.SubscriptionID(), Facts: f, Data: data, Merge: true}, true
}

var _ rails.WindowedImportSource = (*importSource)(nil)
