package payments

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/rivertype"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/custodians"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/hostevents"
	"github.com/open-rails/openrails/internal/retention"
	"github.com/open-rails/openrails/internal/subscriptionlog"
)

// Method statuses. A method is chargeable only while active; the others are
// final.
const (
	// CardStatusRequiresAction is a card being saved: the customer completes the
	// bank's authentication first. It is never charged.
	CardStatusRequiresAction = "requires_action"
	CardStatusActive         = "active"
	CardStatusClosed         = "closed"
	CardStatusReplaced       = "replaced"
	CardStatusRemoved        = "removed"
)

// CardSource is who reported a change to a stored card.
type CardSource string

const (
	SourceCustomerEdit       CardSource = "customer_edit"
	SourceStripeUpdater      CardSource = "stripe_updater"
	SourceNMIACU             CardSource = "nmi_acu"
	SourceBasisTheoryUpdater CardSource = "basis_theory_updater"
	SourceHyperswitchUpdater CardSource = "hyperswitch_updater"
	SourceNetworkToken       CardSource = "network_token"
	// SourceProviderRead: OpenRails read the holder and found the card changed.
	SourceProviderRead CardSource = "provider_read"
)

// CardChange is what an event changed on a stored card.
type CardChange string

const (
	// CardUpdated: a new number, expiry, holder handle or network token under
	// the same brand. Billing continues under the same agreements.
	CardUpdated CardChange = "updated"
	// CardBrandChanged: reissued under another brand. No network lineage
	// survives, so the card's mandates wait for the customer's consent.
	CardBrandChanged CardChange = "brand_changed"
	// CardClosed: the bank closed the account. Final; its mandates end.
	CardClosed CardChange = "closed"
	// CardContactCardholder: the issuer asks for the cardholder. The card
	// keeps billing; the customer is prompted.
	CardContactCardholder CardChange = "contact_cardholder"
	// CardGone: its vault no longer holds the card. Final (removed); its
	// mandates end.
	CardGone CardChange = "gone"
)

// NeedsCustomer reports a change only the customer can resolve.
func (c CardChange) NeedsCustomer() bool {
	return c == CardBrandChanged || c == CardClosed || c == CardContactCardholder || c == CardGone
}

// CardAdvice is an issuer's report about a card that carries no new card.
type CardAdvice string

const (
	AdviceClosed CardAdvice = "closed"
	// AdviceContactCardholder is a processor's contact-cardholder answer.
	// Mastercard's updater means a closed account by it (ABU CONTACT), so it
	// is normalized to closed on a Mastercard card.
	AdviceContactCardholder CardAdvice = "contact_cardholder"
	// AdviceGone is a vault's word that it no longer holds the card (its
	// token deleted or expired): nothing can charge it again.
	AdviceGone CardAdvice = "gone"
)

// Card is a stored card as its holder reports it. An empty field was not
// reported and keeps what the method holds.
type Card struct {
	models.Card
	Fingerprint                                         string
	RailCustomerRef, RailMethodRef                      string
	NetworkTokenID, NetworkTokenStatus, NetworkTokenPAR string
}

// CardEvent is one report about a stored card: what its holder now holds, or
// an advice. A report of what the card already holds changes nothing, so a
// replayed notice is harmless.
type CardEvent struct {
	MerchantID, PaymentMethodID uuid.UUID
	Source                      CardSource
	Card                        Card
	Advice                      CardAdvice
	At                          time.Time
}

// CardLifecycle is what ApplyCardLifecycle did.
type CardLifecycle struct {
	// Method is the method as it stands after the event.
	Method gen.BillingPaymentMethod
	// Change is what the event changed; empty when the card already held it
	// or the method's status is final.
	Change CardChange
	// Reissued: the card's number, expiry or holder handle changed, so
	// billing waiting on the old card can resume.
	Reissued bool
	// Subscriptions are the live subscriptions the card paid before the event,
	// its own and those following it as the customer's default; populated when
	// Change is non-empty.
	Subscriptions []uuid.UUID
}

// StoredCardRefreshArgs is the River job that asks a stored card's holder for
// its current card. Only holders that must be asked (a Basis Theory vault)
// have one; a holder that updates its cards in place never does.
type StoredCardRefreshArgs struct {
	MerchantID      uuid.UUID `json:"merchant_id" river:"unique"`
	PaymentMethodID uuid.UUID `json:"payment_method_id" river:"unique"`
	// Declined: a charge declined as an expired or reissued card. A refresh
	// that finds no new card then asks the customer for one.
	Declined bool `json:"declined" river:"unique"`
	// Card and CheckedAt are the card as queued (ReissueKey of the card
	// charged, or found due) and its last check. A card reissued or checked
	// since needs no second request.
	Card      string     `json:"card,omitempty"`
	CheckedAt *time.Time `json:"checked_at,omitempty"`
	// After is the refresh of the card that was running when this decline
	// queued its own: it may have asked before the decline committed.
	After int64 `json:"after,omitempty" river:"unique"`
}

// StoredCardRefreshFor queues a refresh of method as it stands, or of the
// handle a declined charge used.
func StoredCardRefreshFor(method gen.BillingPaymentMethod, declined bool, chargedRef string) StoredCardRefreshArgs {
	charged := method
	if chargedRef != "" {
		charged.RailMethodRef = &chargedRef
	}
	return StoredCardRefreshArgs{MerchantID: method.MerchantID, PaymentMethodID: method.ID, Declined: declined, Card: ReissueKey(charged), CheckedAt: method.AccountUpdaterCheckedAt}
}

// Moot reports a refresh overtaken since it was queued: the card was
// reissued (any of its reissue facts changed) or checked again.
func (a StoredCardRefreshArgs) Moot(method gen.BillingPaymentMethod) (reissued, checked bool) {
	if a.Card != "" && a.Card != ReissueKey(method) {
		return true, false
	}
	now := method.AccountUpdaterCheckedAt
	return false, now != nil && (a.CheckedAt == nil || now.UnixMicro() != a.CheckedAt.UnixMicro())
}

// ReissueKey names the facts a reissue changes (observe's reissued): the
// holder's handles, number, fingerprint and expiry. An expiry-only update
// keeps the handle but not the key.
func ReissueKey(m gen.BillingPaymentMethod) string {
	exp := func(v *int16) string {
		if v == nil {
			return ""
		}
		return fmt.Sprint(*v)
	}
	return strings.Join([]string{models.DerefStr(m.RailCustomerRef), models.DerefStr(m.RailMethodRef), models.DerefStr(m.CardLast4),
		models.DerefStr(m.Fingerprint), exp(m.CardExpMonth), exp(m.CardExpYear)}, "|")
}

// AsksForUpdates reports a card whose holder must be asked whether it was
// reissued: a Basis Theory vault charged by the card's own number, for the
// Visa and Mastercard cards its Account Updater covers. Every other holder
// updates its cards in place. Whether the vault is armed is configuration,
// read where the request is made.
func AsksForUpdates(m gen.BillingPaymentMethod) bool {
	network := CardNetwork(models.DerefStr(m.CardBrand))
	custodian, ok := custodians.Of(m.Custodian)
	return ok && custodian.AsksForUpdates() && models.DerefStr(m.RailMethodRef) != "" &&
		(network == "visa" || network == "mastercard")
}

// KindStoredCardRefresh is StoredCardRefreshArgs' River kind.
const KindStoredCardRefresh = "openrails.stored_card_refresh"

// StoredCardRefreshAttempts bounds the tries before a declined card's customer
// is asked anyway: an unreachable holder never keeps a customer from hearing.
const StoredCardRefreshAttempts = 4

func (StoredCardRefreshArgs) Kind() string { return KindStoredCardRefresh }

// InsertOpts collapses one card's queued refreshes; a finished one does not
// block the next.
func (StoredCardRefreshArgs) InsertOpts() river.InsertOpts {
	return river.InsertOpts{Queue: "billing", MaxAttempts: StoredCardRefreshAttempts, UniqueOpts: river.UniqueOpts{ByArgs: true, ByState: []rivertype.JobState{
		rivertype.JobStateAvailable, rivertype.JobStatePending, rivertype.JobStateRunning, rivertype.JobStateRetryable, rivertype.JobStateScheduled,
	}}}
}

// ErrAccountUpdateRefused is a holder's definitive refusal of one card's
// update request; repeating it changes nothing.
var ErrAccountUpdateRefused = errors.New("account update refused")

// ErrAccountUpdaterUnauthorized is a holder refusing the merchant's
// credentials: no card of that vault can be checked until an operator fixes them.
var ErrAccountUpdaterUnauthorized = errors.New("account updater credentials refused")

// AccountUpdaters arms the account updater of a stored card's holder. ok is
// false for a holder that updates its cards in place, an unarmed vault or a
// card network the updater does not cover.
type AccountUpdaters interface {
	AccountUpdater(ctx context.Context, method gen.BillingPaymentMethod) (AccountUpdater, bool, error)
}

// NetworkTokens provisions a stored card's network token at its vault, under
// the idempotency key key; ok is false when the vault provisions none.
type NetworkTokens interface {
	NetworkToken(ctx context.Context, method gen.BillingPaymentMethod, key string) (card Card, ok bool, err error)
}

// AccountUpdater asks a holder for one stored card's current card. A repeated
// key returns the first answer.
type AccountUpdater interface {
	Update(ctx context.Context, key string) (AccountUpdate, error)
}

// AccountUpdate is a holder's answer: its verbatim result code and either the
// reissued card (RailMethodRef is the holder's new handle) or an advice.
// Neither means no change.
type AccountUpdate struct {
	ResultCode string
	NoUpdate   bool
	Card       Card
	Advice     CardAdvice
}

// Empty reports an answer that changes nothing.
func (u AccountUpdate) Empty() bool { return u.Advice == "" && u.Card == (Card{}) }

// ApplyCardLifecycle is the one writer of a stored card's facts and standing
// for every source. Inside the caller's transaction it locks the method,
// applies the event and counts it in the method's version:
//   - a same-brand reissue updates the card and keeps its mandates;
//   - another brand updates the card and holds its mandates for reconsent;
//   - a closed account closes the method and ends its mandates; a closed card
//     parks the subscriptions it pays and never cancels them;
//   - a contact-cardholder advice flags the method and keeps it billing;
//   - a vault that no longer holds the card removes it and ends its
//     mandates, cancelling nothing.
//
// A card change also stamps card_changed_at. A method whose
// status is final takes no further events.
func ApplyCardLifecycle(ctx context.Context, q *gen.Queries, ev CardEvent) (CardLifecycle, error) {
	if ev.MerchantID == uuid.Nil || ev.PaymentMethodID == uuid.Nil || ev.Source == "" || ev.At.IsZero() {
		return CardLifecycle{}, errors.New("card lifecycle: merchant, method, source and time are required")
	}
	at := ev.At.UTC()
	m, err := q.GetPaymentMethodForUpdate(ctx, gen.GetPaymentMethodForUpdateParams{MerchantID: ev.MerchantID, ID: ev.PaymentMethodID})
	if err != nil {
		return CardLifecycle{}, err
	}
	out := CardLifecycle{Method: m}
	if m.Status != CardStatusActive {
		return out, nil
	}
	next := m
	switch ev.Advice {
	case AdviceClosed:
		out.Change = CardClosed
	case AdviceContactCardholder:
		out.Change = CardContactCardholder
		if CardNetwork(models.DerefStr(m.CardBrand)) == "mastercard" {
			out.Change = CardClosed
		} else if m.ContactCardholderAt != nil {
			return out, nil
		}
	case AdviceGone:
		out.Change = CardGone
	case "":
		next, out.Change, out.Reissued = observe(m, ev.Card)
		if out.Change == "" {
			return out, nil
		}
	default:
		return out, fmt.Errorf("card lifecycle: unknown advice %q", ev.Advice)
	}
	subs, err := q.ListLiveSubscriptionsOnMethod(ctx, gen.ListLiveSubscriptionsOnMethodParams{
		MerchantID:      ev.MerchantID,
		PaymentMethodID: m.ID,
	})
	if err != nil {
		return out, err
	}
	out.Subscriptions = subs
	switch out.Change {
	case CardClosed:
		next.Status = CardStatusClosed
		if next.Custodian != models.CustodianStripe {
			due := at.Add(retention.ClosedCardRetention)
			next.RetentionDueAt = earlierRetentionDue(next.RetentionDueAt, due)
		}
		if _, err := EndMandatesForPaymentMethod(ctx, q, ev.MerchantID, m.ID, MandateEndClosed, at); err != nil {
			return out, err
		}
	case CardGone:
		next.Status = CardStatusRemoved
		next.RetentionDueAt = nil
		if _, err := EndMandatesForPaymentMethod(ctx, q, ev.MerchantID, m.ID, MandateEndPaymentMethodRemoved, at); err != nil {
			return out, err
		}
	case CardContactCardholder:
		next.ContactCardholderAt = &at
	case CardBrandChanged:
		if err := RequireMandateReconsent(ctx, q, ev.MerchantID, m.ID, at); err != nil {
			return out, err
		}
		fallthrough
	case CardUpdated:
		next.CardChangedAt = &at
		if out.Reissued || out.Change == CardBrandChanged {
			next.ContactCardholderAt = nil
		}
		if next.Custodian != models.CustodianStripe {
			expDue := cardExpiryRetentionDue(next.CardExpYear, next.CardExpMonth)
			if out.Reissued || out.Change == CardBrandChanged {
				next.RetentionDueAt = expDue
			} else if next.RetentionDueAt == nil && expDue != nil {
				next.RetentionDueAt = expDue
			}
		}
	}
	n, err := q.SetPaymentMethodCard(ctx, gen.SetPaymentMethodCardParams{
		MerchantID: ev.MerchantID, ID: m.ID,
		RailCustomerRef: next.RailCustomerRef, RailMethodRef: next.RailMethodRef,
		CardBrand: next.CardBrand, CardLast4: next.CardLast4, CardExpMonth: next.CardExpMonth, CardExpYear: next.CardExpYear,
		Fingerprint: next.Fingerprint, NetworkTokenID: next.NetworkTokenID, NetworkTokenStatus: next.NetworkTokenStatus, NetworkTokenPar: next.NetworkTokenPar,
		Status: next.Status, ContactCardholderAt: next.ContactCardholderAt,
		CardChangedAt: next.CardChangedAt, RetentionDueAt: next.RetentionDueAt, UpdatedAt: at,
	})
	if err != nil {
		return out, err
	}
	if n != 1 {
		return out, ErrPaymentMethodNotFound
	}
	if (out.Change == CardUpdated || out.Change == CardBrandChanged) && m.Custodian != models.CustodianStripe {
		if err := recordSupersededHandle(ctx, q, m, next, at); err != nil {
			return out, err
		}
	}
	if out.Change == CardGone {
		if _, err := q.MarkPaymentMethodErased(ctx, gen.MarkPaymentMethodErasedParams{
			MerchantID:    ev.MerchantID,
			ID:            m.ID,
			ErasedBy:      string(ErasureByProvider),
			ErasureReason: string(ErasureReasonProviderDetached),
			Now:           at,
		}); err != nil {
			return out, err
		}
		erasedBy := string(ErasureByProvider)
		erasureReason := string(ErasureReasonProviderDetached)
		next.ErasureOperationID = nil
		next.ErasedAt = &at
		next.ErasedBy = &erasedBy
		next.ErasureReason = &erasureReason
	}
	if next.Status != "active" {
		if err := subscriptionlog.ReleaseInactiveDefault(ctx, q, ev.MerchantID, m.ID); err != nil {
			return out, err
		}
	}
	next.UpdatedAt, next.Version = at, m.Version+1
	out.Method = next
	pmEv := billing.PaymentMethodHostEvent{
		PaymentMethodID: billing.PaymentMethodID(next.ID),
		CustomerID:      billing.CustomerID(next.CustomerID),
		Rail:            billing.Rail(next.Rail),
		Status:          next.Status,
		CardBrand:       models.DerefStr(next.CardBrand),
		CardLast4:       models.DerefStr(next.CardLast4),
		CardExpMonth:    next.CardExpMonth,
		CardExpYear:     next.CardExpYear,
		Change:          string(out.Change),
	}
	if out.Change == CardGone {
		if err := hostevents.RecordPaymentMethod(ctx, q, ev.MerchantID, billing.HostEventPaymentMethodDetached, pmEv, at, "payment_method.detached:"+next.ID.String()); err != nil {
			return out, err
		}
	} else {
		if err := hostevents.RecordPaymentMethod(ctx, q, ev.MerchantID, billing.HostEventPaymentMethodUpdated, pmEv, at, "payment_method.updated:"+next.ID.String()+":"+strconv.FormatInt(int64(next.Version), 10)); err != nil {
			return out, err
		}
	}
	return out, nil
}

// observe merges what a holder reports into the method and names the change.
func observe(m gen.BillingPaymentMethod, c Card) (gen.BillingPaymentMethod, CardChange, bool) {
	next := m
	set := func(dst **string, v string) bool {
		v = strings.TrimSpace(v)
		if v == "" || models.DerefStr(*dst) == v {
			return false
		}
		*dst = &v
		return true
	}
	brandChanged := false
	if brand := strings.TrimSpace(c.Brand); brand != "" {
		was := models.DerefStr(m.CardBrand)
		brandChanged = BrandChanged(was, brand)
		// The same network spelled another way keeps the stored spelling.
		if brandChanged || CardNetwork(was) == "" || CardNetwork(was) != CardNetwork(brand) {
			set(&next.CardBrand, brand)
		}
	}
	reissued := false
	if c.Last4 != "" && set(&next.CardLast4, c.Last4) {
		reissued = true
	}
	if set(&next.Fingerprint, c.Fingerprint) {
		reissued = true
	}
	if c.ExpMonth >= 1 && c.ExpMonth <= 12 && c.ExpYear >= 2000 && c.ExpYear <= 2199 {
		month, year := int16(c.ExpMonth), int16(c.ExpYear)
		if m.CardExpMonth == nil || m.CardExpYear == nil || *m.CardExpMonth != month || *m.CardExpYear != year {
			next.CardExpMonth, next.CardExpYear = &month, &year
			reissued = true
		}
	}
	if set(&next.RailCustomerRef, c.RailCustomerRef) {
		reissued = true
	}
	if set(&next.RailMethodRef, c.RailMethodRef) {
		reissued = true
	}
	token := set(&next.NetworkTokenID, c.NetworkTokenID)
	token = set(&next.NetworkTokenStatus, c.NetworkTokenStatus) || token
	token = set(&next.NetworkTokenPar, c.NetworkTokenPAR) || token
	switch {
	case brandChanged:
		return next, CardBrandChanged, true
	case reissued || token || models.DerefStr(next.CardBrand) != models.DerefStr(m.CardBrand):
		return next, CardUpdated, reissued
	}
	return m, "", false
}

// BrandChanged reports whether a reissue moved a card to another brand. A
// brand either side does not name, or does not recognize, never counts:
// voiding a card's agreements on a misread spelling would stop its billing.
func BrandChanged(from, to string) bool {
	a, b := CardNetwork(from), CardNetwork(to)
	return a != "" && b != "" && a != b
}

// CardNetwork names a brand's card network; "" when unrecognized.
func CardNetwork(brand string) string {
	var key strings.Builder
	for _, r := range strings.ToLower(brand) {
		if r >= 'a' && r <= 'z' {
			key.WriteRune(r)
		}
	}
	switch key.String() {
	case "visa":
		return "visa"
	case "mastercard", "mc":
		return "mastercard"
	case "amex", "americanexpress":
		return "amex"
	case "discover":
		return "discover"
	case "diners", "dinersclub":
		return "diners"
	case "jcb":
		return "jcb"
	case "unionpay", "cup", "chinaunionpay":
		return "unionpay"
	}
	return ""
}

// Chargeable reports whether a method can be charged now: active.
func Chargeable(m gen.BillingPaymentMethod) bool {
	return m.Status == CardStatusActive
}
