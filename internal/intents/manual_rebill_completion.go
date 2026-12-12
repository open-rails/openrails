package intents

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/decline"
	"github.com/open-rails/openrails/internal/modules/subscriptions"
	"github.com/open-rails/openrails/internal/shared/moneyutil"
)

const (
	RebillSubmittedAtKey = "submitted_at"
	rebillSubmittedAt    = RebillSubmittedAtKey

	RebillPreparationKey = "rebill_preparation"
	rebillPreparationKey = RebillPreparationKey
)

// RebillPlanSnapshot is the observed NMI plan captured during rebill
// preparation before any setup write.
type RebillPlanSnapshot struct {
	Object         string `json:"object"`
	ID             string `json:"id"`
	PlanName       string `json:"plan_name"`
	PlanAmount     string `json:"plan_amount"`
	PlanPayments   string `json:"plan_payments"`
	DayFrequency   string `json:"day_frequency"`
	MonthFrequency string `json:"month_frequency"`
	DayOfMonth     string `json:"day_of_month"`
}

// RebillPreparation holds observed provider preconditions captured once before
// any manual-rebill setup write. Currency is intentionally absent: NMI's
// subscription read has none.
type RebillPreparation struct {
	Binding         ReceiptBinding     `json:"binding"`
	SubscriptionID  string             `json:"subscription_id"`
	CustomerVaultID string             `json:"customer_vault_id"`
	Amount          string             `json:"amount"`
	NextBillingDate string             `json:"next_billing_date"`
	Plan            RebillPlanSnapshot `json:"plan"`
}

// ValidateRebillPreparation verifies that facts match the accepted manual
// rebill payload.
func ValidateRebillPreparation(p subscriptions.ManualRebillPayload, facts RebillPreparation) error {
	if facts.SubscriptionID != p.RailSubscriptionID || facts.CustomerVaultID != p.Instrument.RailCustomerRef || strings.TrimSpace(facts.NextBillingDate) == "" || strings.TrimSpace(facts.Plan.ID) == "" {
		return errors.New("provider subscription does not match the accepted recurring obligation")
	}
	declared := strings.TrimSpace(facts.Amount)
	if declared == "" {
		declared = strings.TrimSpace(facts.Plan.PlanAmount)
	}
	if minor, err := moneyutil.DecimalToRailMinor(p.Renewal.Currency, declared); err != nil || minor <= 0 {
		return fmt.Errorf("subscription %s has no exact positive amount in %s", facts.SubscriptionID, p.Renewal.Currency)
	}
	period := p.Renewal.PeriodEnd.Sub(p.Renewal.PeriodStart)
	if period <= 0 {
		return errors.New("provider recurring cadence does not match the accepted period")
	}
	dayFreqStr := strings.TrimSpace(facts.Plan.DayFrequency)
	monthFreqStr := strings.TrimSpace(facts.Plan.MonthFrequency)
	if p.Renewal.RecurringIntervalMonths != nil && *p.Renewal.RecurringIntervalMonths > 0 {
		monthFrequency, err := strconv.Atoi(monthFreqStr)
		if err != nil || monthFrequency != *p.Renewal.RecurringIntervalMonths || (dayFreqStr != "" && dayFreqStr != "0") {
			return errors.New("provider recurring cadence does not match the accepted calendar-month period")
		}
	} else {
		dayFrequency, err := strconv.Atoi(dayFreqStr)
		if err != nil || period%(24*time.Hour) != 0 || dayFrequency != int(period/(24*time.Hour)) || (monthFreqStr != "" && monthFreqStr != "0") {
			return errors.New("provider recurring cadence does not match the accepted fixed-day period")
		}
	}
	if facts.NextBillingDate != p.Renewal.PeriodEnd.UTC().Format("2006-01-02") {
		return errors.New("provider next billing date does not match the accepted renewal period")
	}
	count, err := strconv.Atoi(strings.TrimSpace(facts.Plan.PlanPayments))
	if err != nil || count < 0 {
		return errors.New("provider subscription has no qualified installment count")
	}
	return nil
}

// LoadRebillPreparation loads and validates the captured rebill preparation
// snapshot from an operation's durable evidence.
func LoadRebillPreparation(in gen.BillingAction) (RebillPreparation, bool, error) {
	var all map[string]json.RawMessage
	if len(in.ResultEvidence) == 0 {
		return RebillPreparation{}, false, nil
	}
	if err := json.Unmarshal(in.ResultEvidence, &all); err != nil {
		return RebillPreparation{}, false, err
	}
	raw, ok := all[RebillPreparationKey]
	if !ok {
		return RebillPreparation{}, false, nil
	}
	var facts RebillPreparation
	if err := json.Unmarshal(raw, &facts); err != nil {
		return facts, true, err
	}
	binding, err := collectionBinding(in)
	if err != nil {
		return facts, true, err
	}
	if facts.Binding != binding {
		return facts, true, errors.New("provider preparation belongs to another accepted operation")
	}
	p, err := subscriptions.DecodeManualRebillPayload(in)
	if err != nil {
		return facts, true, err
	}
	if err := ValidateRebillPreparation(p, facts); err != nil {
		return facts, true, err
	}
	return facts, true, nil
}

func loadRebillPreparation(in gen.BillingAction) (RebillPreparation, bool, error) {
	return LoadRebillPreparation(in)
}

// nmiUncertainResponseCode mirrors nmi.UncertainResponseCode for processor
// communication/duplicate codes that do not prove a decline.
func nmiUncertainResponseCode(code int) bool {
	switch code {
	case 420, 421, 430:
		return true
	default:
		return false
	}
}

const rebillDeclineKey = "rebill_decline"

type rebillDecline struct {
	Binding           receiptBinding `json:"binding"`
	ResponseCode      int            `json:"response_code"`
	ProviderReference string         `json:"provider_reference"`
	IssuerCode        string         `json:"issuer_code,omitempty"`
	IssuerText        string         `json:"issuer_text,omitempty"`
	CardBIN           string         `json:"card_bin,omitempty"`
	ResponseText      string         `json:"response_text,omitempty"`
	DeclinedAt        *time.Time     `json:"declined_at,omitempty"`
}

// RecurringDecline is an NMI refusal of an accepted recurring charge: NMI's
// code and response text, its transaction, and the issuer's answer the Query
// API reported (empty when that read failed).
type RecurringDecline struct {
	ResponseCode int
	// Text is the gateway's response text; empty takes the Query API's.
	Text      string
	Reference string
	Issuer    decline.Evidence
	// At is when the charge was declined: when NMI answered, or the time an
	// order read reports.
	At time.Time
}

// Evidence is the refusal as the classifier reads it.
func (d RecurringDecline) Evidence() decline.Evidence {
	return decline.Evidence{Rail: string(models.RailNMI), Code: strconv.Itoa(d.ResponseCode), Text: d.text(), IssuerCode: d.Issuer.IssuerCode, IssuerText: d.Issuer.IssuerText, CardBIN: d.Issuer.CardBIN}
}

func (d RecurringDecline) text() string {
	if t := strings.TrimSpace(d.Text); t != "" {
		return t
	}
	return strings.TrimSpace(d.Issuer.Text)
}

func (f rebillDecline) decline() RecurringDecline {
	d := RecurringDecline{ResponseCode: f.ResponseCode, Text: f.ResponseText, Reference: f.ProviderReference, Issuer: decline.Evidence{IssuerCode: f.IssuerCode, IssuerText: f.IssuerText, CardBIN: f.CardBIN}}
	if f.DeclinedAt != nil {
		d.At = f.DeclinedAt.UTC()
	}
	return d
}

// ValidateManualRebillTerminal is the archive/reload boundary for this exact
// kind. Unsupported or contradictory evidence refuses export and restore;
// callers cannot silently drop a retained field to make the record portable.
func ValidateManualRebillTerminal(in gen.BillingAction) error {
	if _, err := subscriptions.DecodeManualRebillPayload(in); err != nil {
		return err
	}
	_, paid, err := LoadCollectedReceipt(in)
	if err != nil {
		return err
	}
	if _, _, err := loadRebillPreparation(in); err != nil {
		return err
	}
	refusal, declined, err := loadRebillDecline(in)
	if err != nil {
		return err
	}
	if in.Status == StatusSucceeded {
		if !paid {
			return errors.New("succeeded rebill has no qualified receipt")
		}
		return nil
	}
	if paid {
		return errors.New("collected rebill has an incompatible terminal state")
	}
	if in.Status != StatusFailedTerminal && in.Status != StatusExpired && in.Status != StatusSuperseded && in.Status != StatusDiscarded {
		return errors.New("rebill archive is not terminal")
	}
	if in.Status == StatusFailedTerminal && declined {
		var projection struct {
			Declined     bool `json:"declined"`
			ResponseCode int  `json:"response_code"`
		}
		if err := json.Unmarshal(in.ResultEvidence, &projection); err != nil {
			return err
		}
		if !projection.Declined || projection.ResponseCode != refusal.ResponseCode {
			return errors.New("rebill refusal projection contradicts retained facts")
		}
	}
	if in.Status == StatusFailedTerminal && !declined {
		var evidence struct {
			NotExecuted bool `json:"not_executed"`
		}
		if err := json.Unmarshal(in.ResultEvidence, &evidence); err != nil {
			return err
		}
		if !evidence.NotExecuted || EvidenceString(in, rebillSubmittedAt) != "" {
			return errors.New("failed rebill has no qualified refusal or pre-submission release")
		}
	}
	if (in.Status == StatusExpired || in.Status == StatusSuperseded || in.Status == StatusDiscarded) && EvidenceString(in, rebillSubmittedAt) != "" {
		return errors.New("submitted rebill cannot be an expired, superseded, or discarded archive")
	}
	return nil
}

func loadRebillDecline(in gen.BillingAction) (rebillDecline, bool, error) {
	var all map[string]json.RawMessage
	if len(in.ResultEvidence) == 0 {
		return rebillDecline{}, false, nil
	}
	if err := json.Unmarshal(in.ResultEvidence, &all); err != nil {
		return rebillDecline{}, false, err
	}
	raw, found := all[rebillDeclineKey]
	if !found {
		return rebillDecline{}, false, nil
	}
	var fact rebillDecline
	if err := json.Unmarshal(raw, &fact); err != nil {
		return fact, true, err
	}
	binding, err := collectionBinding(in)
	if err != nil {
		return fact, true, err
	}
	if (in.IntentType != subscriptions.TypeManualRebill && in.IntentType != subscriptions.TypeSubscriptionCollection) || fact.Binding != binding || (fact.ResponseCode <= 0 || nmiUncertainResponseCode(fact.ResponseCode)) {
		return fact, true, errors.New("rebill refusal is not bound to accepted terms")
	}
	return fact, true, nil
}

// LoadRecurringDecline exposes only bound, positive refusal facts.
func LoadRecurringDecline(in gen.BillingAction) (RecurringDecline, bool, error) {
	fact, found, err := loadRebillDecline(in)
	return fact.decline(), found, err
}

func (s *Store) RetainRecurringDecline(ctx context.Context, in gen.BillingAction, refusal RecurringDecline) error {
	binding, err := collectionBinding(in)
	if err != nil {
		return err
	}
	if refusal.ResponseCode <= 0 || nmiUncertainResponseCode(refusal.ResponseCode) {
		return errors.New("ambiguous response cannot be retained as a decline")
	}
	fact := rebillDecline{Binding: binding, ResponseCode: refusal.ResponseCode, ProviderReference: refusal.Reference,
		IssuerCode: refusal.Issuer.IssuerCode, IssuerText: refusal.Issuer.IssuerText, CardBIN: refusal.Issuer.CardBIN, ResponseText: refusal.text()}
	if !refusal.At.IsZero() {
		at := refusal.At.UTC()
		fact.DeclinedAt = &at
	}
	token, err := ClaimTokenForRow(ctx, in)
	if err != nil {
		return err
	}
	raw, err := json.Marshal(fact)
	if err != nil {
		return err
	}
	ctx, cancel := LedgerWriteContext(ctx)
	defer cancel()
	n, err := s.db.Gen(ctx).RetainActionRebillDecline(ctx, gen.RetainActionRebillDeclineParams{ID: in.ID, MerchantID: in.MerchantID, PspID: *in.PspID, Payload: in.Payload, ClaimToken: token, Decline: raw})
	if err != nil {
		return err
	}
	if n != 1 {
		return fmt.Errorf("rebill refusal custody rejected a changed or terminal operation: %w", ErrClaimLost)
	}
	return nil
}
