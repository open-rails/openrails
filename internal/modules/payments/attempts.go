// Payment attempts record every authorization a PSP answered: the $0 card
// verification, sales, rebills and retries, approved or not, classified by
// internal/decline. It is written in the transaction that retains the answer.
package payments

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/catalog"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/decline"
	"github.com/open-rails/openrails/internal/hostevents"
	"github.com/open-rails/openrails/internal/modules/payments/charge"
	"github.com/open-rails/openrails/internal/retention"
	"github.com/open-rails/openrails/internal/shared/uuidutil"
)

// AttemptKind is what an attempt tries to do.
type AttemptKind string

const (
	// AttemptKindVerify is the $0 card verification at card save or replacement.
	AttemptKindVerify  AttemptKind = "verify"
	AttemptKindInitial AttemptKind = "initial"
	AttemptKindUpgrade AttemptKind = "upgrade"
	// AttemptKindRebill is a renewal's first attempt, whoever sent it.
	AttemptKindRebill        AttemptKind = "rebill"
	AttemptKindDunningRetry  AttemptKind = "dunning_retry"
	AttemptKindCustomerRetry AttemptKind = "customer_retry"
	AttemptKindCollection    AttemptKind = "collection"
)

// CollectionOwner is who collects the subscription an attempt is for.
type CollectionOwner string

const (
	OwnerEngine      CollectionOwner = "engine"
	OwnerNMISchedule CollectionOwner = "nmi_schedule"
	OwnerProvider    CollectionOwner = "provider"
	OwnerNone        CollectionOwner = "none"
)

// OwnerOf is the owner of a subscription's collection.
func OwnerOf(policy models.CollectionPolicy) CollectionOwner {
	switch policy {
	case models.CollectionPolicyEngine:
		return OwnerEngine
	case models.CollectionPolicyNMISchedule:
		return OwnerNMISchedule
	case models.CollectionPolicyProvider:
		return OwnerProvider
	}
	return OwnerNone
}

// CardSave is the purchase target of a card saved without a purchase.
const CardSave = "card_save"

// purchaseGap ends a purchase that went quiet.
const purchaseGap = time.Hour

// Attempt is one answered authorization.
type Attempt struct {
	MerchantID, CustomerID, PSPID uuid.UUID
	Rail                          string
	Kind                          AttemptKind
	// Owner defaults to none.
	Owner CollectionOwner
	// NewCard: the card was entered in this checkout or card add. A charge in
	// the purchase that verified its card is new without saying so.
	NewCard bool
	// ProviderSchedule: the PSP charged on its own schedule.
	ProviderSchedule bool
	// ObservedVia is how OpenRails learned the answer: "" (the PSP's reply to
	// our request), "webhook" or "pull".
	ObservedVia string
	Approved    bool
	// Answer is the PSP's code, AVS/CVV letters, text and card (Rail is set
	// here): the card the request carried, or the PSP's transaction report
	// when a read supplied it. A card brand or last four it lacks comes from the
	// payment method.
	Answer        decline.Evidence
	TransactionID string
	// Amount is in micros; a verification has 0 and no currency.
	Amount   int64
	Currency string
	At       time.Time
	// Target groups a buyer's new-card attempts into one purchase: a price id,
	// or CardSave. Empty for rebills.
	Target                                               string
	SubscriptionID, PaymentMethodID, PaymentID, ActionID *uuid.UUID
	// InvoiceID is the invoice the attempt tried to pay.
	InvoiceID *uuid.UUID
	// CheckoutSessionID is the purchase the attempt tried to pay.
	CheckoutSessionID *uuid.UUID
	// Step keys an operation's attempts that carry no transaction id.
	Step      string
	TokenType string
	// Renewal is the renewal a rebill, dunning or customer retry attempts.
	Renewal *RenewalAttempt
	// Sent is the mandate whose lineage the attempt referenced, nil for a
	// storing transaction or a purchase.
	Sent *charge.Mandate
	// ClientNetwork is the keyed hash of the network the customer attempted
	// from (abuse.FailureLedger.Network), empty when none was present.
	ClientNetwork string
	// FailoverGroupID links attempts belonging to one cascading failover chain.
	FailoverGroupID *uuid.UUID
	// AttemptIndex is the zero-based position within FailoverGroupID.
	AttemptIndex int
	// FailoverFromAttemptID references the prior attempt in FailoverGroupID.
	FailoverFromAttemptID *uuid.UUID
	// OutcomeCertainty classifies whether the outcome is definitive,
	// pre_dispatch_refused, or unknown. Empty defaults to definitive.
	OutcomeCertainty billing.AttemptCertainty
	// IntermediateFailover suppresses hostevents.PaymentFailed because another
	// failover hop will immediately follow.
	IntermediateFailover bool
}

// RenewalAttempt is the subscription's paid period that came due at DueAt. Its
// attempts are the renewal; it bills its first stated amount, else the
// subscription's price.
type RenewalAttempt struct {
	SubscriptionID uuid.UUID
	DueAt          time.Time
}

// RebillKind is a renewal charge's kind: the customer paying now, the
// renewal's first try, or a later scheduled retry.
func RebillKind(customer bool, failures int) AttemptKind {
	switch {
	case customer:
		return AttemptKindCustomerRetry
	case failures == 0:
		return AttemptKindRebill
	}
	return AttemptKindDunningRetry
}

type observedKey struct{}

// ObservedVia marks work under ctx as triggered by a webhook or a pull, for
// the provider answers it records.
func ObservedVia(ctx context.Context, via string) context.Context {
	return context.WithValue(ctx, observedKey{}, via)
}

// ObservedFrom is ctx's mark, else fallback.
func ObservedFrom(ctx context.Context, fallback string) string {
	if via, ok := ctx.Value(observedKey{}).(string); ok && via != "" {
		return via
	}
	return fallback
}

var (
	last4Shape = regexp.MustCompile(`^[0-9]{4}$`)
	binShape   = regexp.MustCompile(`^[0-9]{6,8}$`)
)

// RecordAttempt writes an attempt once: a replay with the same transaction id, or the
// same operation step, is a no-op. A host's report of the same transaction
// gives way to it.
func RecordAttempt(ctx context.Context, q *gen.Queries, a Attempt) error {
	_, err := InsertAttempt(ctx, q, a)
	return err
}

// InsertAttempt is RecordAttempt, reporting whether it wrote the attempt: false for a
// replay.
func InsertAttempt(ctx context.Context, q *gen.Queries, a Attempt) (bool, error) {
	if q == nil || a.MerchantID == uuid.Nil || a.CustomerID == uuid.Nil || a.PSPID == uuid.Nil || a.Kind == "" || a.At.IsZero() {
		return false, errors.New("attempt: merchant, customer, PSP, kind and time are required")
	}
	rail := strings.ToLower(strings.TrimSpace(a.Rail))
	a.Answer.Rail = rail
	row := gen.InsertPaymentAttemptParams{
		ID: uuidutil.NewV7(), MerchantID: a.MerchantID, CustomerID: a.CustomerID, PspID: a.PSPID, Rail: rail,
		Kind: string(a.Kind), Owner: string(OwnerNone), CardEntry: "saved", Source: "openrails", ObservedVia: "response",
		Amount: a.Amount, Currency: optional(strings.ToUpper(a.Currency)), AttemptedAt: a.At.UTC(),
		SubscriptionID: a.SubscriptionID, PaymentMethodID: a.PaymentMethodID, PaymentID: a.PaymentID,
		ActionID: a.ActionID, Step: a.Step, InvoiceID: a.InvoiceID, CheckoutSessionID: a.CheckoutSessionID,
		TransactionID: optional(a.TransactionID), ResponseText: optional(truncate(a.Answer.Text, 128)),
		ClientNetwork:   optional(a.ClientNetwork),
		FailoverGroupID: a.FailoverGroupID, AttemptIndex: int16(max(a.AttemptIndex, 0)), // #nosec G115 -- small hop ordinal
		FailoverFromAttemptID: a.FailoverFromAttemptID, OutcomeCertainty: optional(string(a.OutcomeCertainty)),
	}
	if row.FailoverFromAttemptID == nil && row.AttemptIndex > 0 && row.FailoverGroupID != nil {
		if prevID, err := q.GetLatestPaymentAttemptIDByFailoverGroup(ctx, gen.GetLatestPaymentAttemptIDByFailoverGroupParams{
			MerchantID:      a.MerchantID,
			FailoverGroupID: *row.FailoverGroupID,
		}); err == nil && prevID != uuid.Nil {
			row.FailoverFromAttemptID = &prevID
		} else if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return false, err
		}
	}
	c := cardOf(a.Answer)
	row.CardBin, row.CardBrand, row.CardLast4, row.AvsResult, row.CvvResult, row.IssuerCode, row.IssuerText = c.bin, c.brand, c.last4, c.avs, c.cvv, c.issuerCode, c.issuerText
	if a.Owner != "" {
		row.Owner = string(a.Owner)
	}
	if a.Sent != nil {
		row.MandateID = &a.Sent.ID
		// Stripe sends the network references of cards it stored itself.
		if rail != "stripe" {
			row.SentInitialTransactionID = optional(a.Sent.InitialTransactionID)
		}
	}
	if a.NewCard {
		row.CardEntry = "new"
	}
	if a.ProviderSchedule {
		row.Source = "provider_schedule"
	}
	if a.ObservedVia != "" {
		row.ObservedVia = a.ObservedVia
	}
	if err := cardFromMethod(ctx, q, a, &row); err != nil {
		return false, err
	}
	if a.Answer.NetworkToken {
		a.TokenType = "network_token"
	}
	switch a.TokenType {
	case "network_token", "pan_via_proxy", "psp_token":
		row.TokenType = &a.TokenType
	}
	if a.Approved {
		row.Outcome = string(billing.AttemptApproved)
		row.ResponseCode = optional(a.Answer.Code)
	} else {
		verdict := decline.ClassifyEvidence(a.Answer)
		reason, action, cause := string(verdict.Reason), verdict.Action.String(), string(verdict.Cause)
		row.Outcome, row.DeclineCause, row.Reason, row.Action = string(verdict.Outcome()), &cause, &reason, &action
		row.ResponseCode = optional(verdict.Code)
		row.AdviceCode, row.NetworkAdviceCode = optional(truncate(a.Answer.Advice, 32)), optional(truncate(a.Answer.NetworkAdvice, 8))
	}
	if a.Renewal != nil {
		if row.Owner == string(OwnerNone) {
			return false, errors.New("attempt: a rebill needs its owner")
		}
		due := a.Renewal.DueAt.UTC()
		row.RenewalDueAt, row.SubscriptionID = &due, &a.Renewal.SubscriptionID
		// A provider that retries its own declines (Stripe, CCBill): its first
		// charge of the renewal is the rebill, the rest are its retries.
		if a.ProviderSchedule && a.Kind == AttemptKindRebill && a.Owner == OwnerProvider {
			tried, err := q.RenewalHasAttempt(ctx, gen.RenewalHasAttemptParams{MerchantID: a.MerchantID, SubscriptionID: a.Renewal.SubscriptionID, DueAt: due})
			if err != nil {
				return false, err
			}
			if tried {
				row.Kind = string(AttemptKindDunningRetry)
			}
		}
	}
	if a.Target != "" {
		purchase, err := purchaseFor(ctx, q, a)
		if err != nil {
			return false, err
		}
		row.PurchaseID, row.PurchaseTarget = &purchase, &a.Target
		if !a.NewCard && a.Kind != AttemptKindVerify && a.PaymentMethodID != nil {
			verified, err := q.PurchaseVerifiedPaymentMethod(ctx, gen.PurchaseVerifiedPaymentMethodParams{
				MerchantID: a.MerchantID, CustomerID: a.CustomerID, PurchaseTarget: a.Target, PurchaseID: purchase, PaymentMethodID: *a.PaymentMethodID,
			})
			if err != nil {
				return false, err
			}
			if verified {
				row.CardEntry = "new"
			}
		}
	}
	n, err := q.InsertPaymentAttempt(ctx, row)
	if err != nil || n != 1 {
		return n == 1, err
	}
	if !a.Approved && a.PaymentMethodID != nil && row.Reason != nil && decline.IsCompromisedCardReason(billing.DeclineReason(*row.Reason)) {
		if _, err := q.SchedulePaymentMethodRetentionEarlier(ctx, gen.SchedulePaymentMethodRetentionEarlierParams{
			MerchantID: a.MerchantID,
			ID:         *a.PaymentMethodID,
			DueAt:      row.AttemptedAt.Add(retention.CompromisedCardRetention),
		}); err != nil {
			return false, fmt.Errorf("attempt: schedule compromised card retention: %w", err)
		}
	}
	if !a.Approved && a.Kind != AttemptKindVerify && !a.IntermediateFailover {
		payload := hostevents.PaymentFailed{
			PaymentAttemptID:  billing.PaymentAttemptID(row.ID),
			CustomerID:        billing.CustomerID(row.CustomerID),
			InvoiceID:         (*billing.InvoiceID)(row.InvoiceID),
			SubscriptionID:    (*billing.SubscriptionID)(row.SubscriptionID),
			CheckoutSessionID: (*billing.CheckoutSessionID)(row.CheckoutSessionID),
		}
		var amount *int64
		var cur *string
		if row.Amount > 0 && row.Currency != nil && *row.Currency != "" {
			amt, c := row.Amount, *row.Currency
			amount, cur = &amt, &c
			payload.Amount = &amt
			payload.Currency = catalog.Currency(c)
		}
		if row.DeclineCause != nil {
			payload.DeclineCause = billing.DeclineCause(*row.DeclineCause)
		}
		if row.Reason != nil {
			payload.Reason = billing.DeclineReason(*row.Reason)
		}
		raw, err := json.Marshal(payload)
		if err != nil {
			return false, err
		}
		if err := hostevents.Record(ctx, q, hostevents.Fact{
			MerchantID:  row.MerchantID,
			EventType:   string(billing.HostEventPaymentFailed),
			SubjectType: "payment_attempt",
			SubjectID:   row.ID,
			Amount:      amount,
			Currency:    cur,
			OccurredAt:  row.AttemptedAt,
			Data:        raw,
			DedupeKey:   "payment.failed:" + row.ID.String(),
		}); err != nil {
			return false, fmt.Errorf("attempt: payment.failed: %w", err)
		}
	}
	return true, nil
}

// card is an answer's card and issuer columns, as stored.
type card struct {
	bin, brand, last4, avs, cvv, issuerCode, issuerText *string
}

func cardOf(e decline.Evidence) card {
	c := card{
		brand: optional(strings.ToLower(e.CardBrand)), avs: optional(e.AVS), cvv: optional(e.CVV),
		issuerCode: optional(truncate(e.IssuerCode, 32)), issuerText: optional(truncate(e.IssuerText, 128)),
	}
	if binShape.MatchString(e.CardBIN) {
		c.bin = &e.CardBIN
	}
	if last4Shape.MatchString(e.CardLast4) {
		c.last4 = &e.CardLast4
	}
	return c
}

// cardFromMethod fills a brand or last four the answer lacked from the
// payment method row.
func cardFromMethod(ctx context.Context, q *gen.Queries, a Attempt, row *gen.InsertPaymentAttemptParams) error {
	if a.PaymentMethodID == nil || (row.CardBrand != nil && row.CardLast4 != nil) {
		return nil
	}
	pm, err := q.GetPaymentMethodByID(ctx, gen.GetPaymentMethodByIDParams{MerchantID: a.MerchantID, ID: *a.PaymentMethodID})
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	if row.CardBrand == nil && pm.CardBrand != nil {
		row.CardBrand = optional(strings.ToLower(*pm.CardBrand))
	}
	if row.CardLast4 == nil {
		row.CardLast4 = pm.CardLast4
	}
	return nil
}

// purchaseFor continues the buyer's open purchase on this target, or opens a
// new one. A purchase ends when its target is approved or it goes quiet.
func purchaseFor(ctx context.Context, q *gen.Queries, a Attempt) (uuid.UUID, error) {
	last, err := q.LatestPaymentCollectionAttempt(ctx, gen.LatestPaymentCollectionAttemptParams{
		MerchantID: a.MerchantID, CustomerID: a.CustomerID, PurchaseTarget: a.Target, Since: a.At.Add(-purchaseGap),
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return uuidutil.NewV7(), nil
	}
	if err != nil {
		return uuid.Nil, err
	}
	if last.Outcome == string(billing.AttemptApproved) && closes(AttemptKind(last.Kind), a.Target) {
		return uuidutil.NewV7(), nil
	}
	return last.PurchaseID, nil
}

// closes reports whether an approval of kind completes the target.
func closes(kind AttemptKind, target string) bool {
	if target == CardSave {
		return kind == AttemptKindVerify
	}
	return kind == AttemptKindInitial || kind == AttemptKindUpgrade
}

func optional(s string) *string {
	if s = strings.TrimSpace(s); s == "" {
		return nil
	}
	return &s
}

func truncate(s string, n int) string {
	s = strings.TrimSpace(s)
	for len(s) > n || !utf8.ValidString(s) {
		s = strings.ToValidUTF8(s, "")
		if len(s) > n {
			s = s[:n]
		}
	}
	return s
}
