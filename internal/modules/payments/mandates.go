// Mandates are stored-credential agreements: one agreement on one
// saved card, recurring for a subscription, unscheduled for collection on the
// customer's default card, or card_on_file for one-click reuse. A mandate holds the network
// lineage its storing transaction established, scoped to the gateway account
// that ran it. Charges cite a mandate, never references of their own. Every
// lookup is scoped by merchant and customer.
package payments

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/modules/payments/charge"
)

// Mandate end reasons.
const (
	MandateEndReplaced             = "replaced"
	MandateEndBrandChanged         = "brand_changed"
	MandateEndClosed               = "closed"
	MandateEndSubscriptionEnded    = "subscription_ended"
	MandateEndPaymentMethodRemoved = "payment_method_removed"
	// MandateEndDisputed: a charge on the card was charged back.
	MandateEndDisputed = "disputed"
)

// Statuses a mandate can charge or be re-consented from.
const (
	MandateStatusActive            = "active"
	MandateStatusRequiresReconsent = "requires_reconsent"
)

var (
	// ErrMandateMissing: no mandate covers the charge on this card and account.
	ErrMandateMissing = fmt.Errorf("no mandate covers this charge: %w", ErrAgreementRequired)
	// ErrMandateNotActive: the mandate exists but cannot authorize a charge now.
	ErrMandateNotActive = fmt.Errorf("mandate is not active: %w", ErrAgreementRequired)
	// ErrMandateChanged: the mandate a charge froze no longer matches its row.
	ErrMandateChanged = errors.New("mandate changed since the charge was accepted")
)

// MandateLineage is the mandate's references as a charge cites them.
func MandateLineage(m gen.BillingMandate) *charge.Mandate {
	out := &charge.Mandate{ID: m.ID, Kind: charge.Agreement(m.Kind)}
	if m.InitialTransactionID != nil {
		out.InitialTransactionID = *m.InitialTransactionID
	}
	if m.NetworkTransactionID != nil {
		out.NetworkTransactionID = *m.NetworkTransactionID
	}
	if m.TransactionLinkID != nil {
		out.TransactionLinkID = *m.TransactionLinkID
	}
	return out
}

// CitableMandateKinds are the mandates whose lineage a charge under a may cite: the
// same network sequence, or any on Stripe, whose off-session setup covers every
// later off-session use and which links merchant-initiated charges itself.
func CitableMandateKinds(rail string, a charge.Agreement) []string {
	if rail == "stripe" {
		return []string{string(charge.AgreementRecurring), string(charge.AgreementUnscheduled), string(charge.AgreementCardOnFile)}
	}
	if a.Sequence() == charge.AgreementRecurring {
		return []string{string(charge.AgreementRecurring)}
	}
	return []string{string(charge.AgreementUnscheduled), string(charge.AgreementCardOnFile)}
}

// MandateCites is the one rule for an agreement a charge cites: m's lineage backs a
// charge on its card through psp under one of kinds when it is active on that
// account and carries its storing transaction's references.
func MandateCites(m gen.BillingMandate, psp uuid.UUID, kinds []string) bool {
	return m.Status == MandateStatusActive && m.InitialTransactionID != nil && m.PspID == psp && slices.Contains(kinds, m.Kind)
}

// CiteMandate is the lineage a charge through psp under one of kinds cites among a
// card's agreements already read: the earliest that qualifies, nil when none
// does.
func CiteMandate(agreements []gen.BillingMandate, psp uuid.UUID, kinds []string) *charge.Mandate {
	var first *gen.BillingMandate
	for i := range agreements {
		m := &agreements[i]
		if !MandateCites(*m, psp, kinds) {
			continue
		}
		if first == nil || m.CreatedAt.Before(first.CreatedAt) || m.CreatedAt.Equal(first.CreatedAt) && bytes.Compare(m.ID[:], first.ID[:]) < 0 {
			first = m
		}
	}
	if first == nil {
		return nil
	}
	return MandateLineage(*first)
}

// CitableMandate is the lineage a charge under a on this customer's card, through
// psp, cites: nil when there is none and the charge is the storing transaction.
func CitableMandate(ctx context.Context, q *gen.Queries, merchantID, customerID, methodID, pspID uuid.UUID, rail string, a charge.Agreement) (*charge.Mandate, error) {
	if a == charge.AgreementNone {
		return nil, nil
	}
	return CitableMandateOf(ctx, q, merchantID, customerID, methodID, pspID, CitableMandateKinds(rail, a))
}

// CitableMandateOf reads the card's agreements and returns the lineage CiteMandate picks,
// held under a shared lock that conflicts with ending it.
func CitableMandateOf(ctx context.Context, q *gen.Queries, merchantID, customerID, methodID, pspID uuid.UUID, kinds []string) (*charge.Mandate, error) {
	rows, err := q.ListLiveMandatesOfPaymentMethods(ctx, gen.ListLiveMandatesOfPaymentMethodsParams{MerchantID: merchantID, CustomerID: customerID, PaymentMethodIds: []uuid.UUID{methodID}})
	if err != nil {
		return nil, err
	}
	// Oldest first: the first that still qualifies once locked.
	for _, m := range rows {
		if !MandateCites(m, pspID, kinds) {
			continue
		}
		locked, err := q.GetMandateForShare(ctx, gen.GetMandateForShareParams{MerchantID: merchantID, ID: m.ID})
		if errors.Is(err, pgx.ErrNoRows) {
			continue
		}
		if err != nil {
			return nil, err
		}
		if MandateCites(locked, pspID, kinds) {
			return MandateLineage(locked), nil
		}
	}
	return nil, nil
}

// SubscriptionAgreement reads the customer's active recurring agreement on this card.
// Its source account and references are retained; the charging integration
// decides which destination accounts can use them.
func SubscriptionAgreement(ctx context.Context, q *gen.Queries, merchantID, customerID, subscriptionID, methodID uuid.UUID) (gen.BillingMandate, error) {
	m, err := q.GetLiveRecurringMandateForShare(ctx, gen.GetLiveRecurringMandateForShareParams{MerchantID: merchantID, SubscriptionID: subscriptionID})
	if errors.Is(err, pgx.ErrNoRows) {
		return m, ErrMandateMissing
	}
	if err != nil {
		return m, err
	}
	return m, validateAgreement(m, customerID, methodID)
}

// MandateForSubscription requires an agreement usable on the subscription's bound account.
func MandateForSubscription(ctx context.Context, q *gen.Queries, merchantID, customerID, subscriptionID, methodID, pspID uuid.UUID) (*charge.Mandate, error) {
	m, err := SubscriptionAgreement(ctx, q, merchantID, customerID, subscriptionID, methodID)
	if err != nil {
		return nil, err
	}
	if m.PspID != pspID {
		return nil, fmt.Errorf("%w: mandate %s is on another account", ErrMandateMissing, m.ID)
	}
	return MandateLineage(m), nil
}

// MandateForCollection is the active unscheduled mandate a collection on this card,
// through psp, charges under, read under a shared lock.
func MandateForCollection(ctx context.Context, q *gen.Queries, merchantID, customerID, methodID, pspID uuid.UUID) (*charge.Mandate, error) {
	m, err := q.GetLiveUnscheduledMandateForShare(ctx, gen.GetLiveUnscheduledMandateForShareParams{MerchantID: merchantID, CustomerID: customerID})
	return forCollection(m, err, customerID, methodID, pspID)
}

// ReadMandateForCollection is MandateForCollection without the lock: whether a collection
// could charge, as a read-only snapshot asks it.
func ReadMandateForCollection(ctx context.Context, q *gen.Queries, merchantID, customerID, methodID, pspID uuid.UUID) (*charge.Mandate, error) {
	m, err := q.GetLiveUnscheduledMandate(ctx, gen.GetLiveUnscheduledMandateParams{MerchantID: merchantID, CustomerID: customerID})
	return forCollection(m, err, customerID, methodID, pspID)
}

func forCollection(m gen.BillingMandate, err error, customerID, methodID, pspID uuid.UUID) (*charge.Mandate, error) {
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrMandateMissing
	}
	if err != nil {
		return nil, err
	}
	return chargeable(m, customerID, methodID, pspID)
}

// chargeable: a merchant-initiated charge runs only under an active mandate on
// the card it charges, with references from the account it charges through.
func chargeable(m gen.BillingMandate, customerID, methodID, pspID uuid.UUID) (*charge.Mandate, error) {
	if m.PspID != pspID {
		return nil, fmt.Errorf("%w: mandate %s is on another account", ErrMandateMissing, m.ID)
	}
	if err := validateAgreement(m, customerID, methodID); err != nil {
		return nil, err
	}
	return MandateLineage(m), nil
}

func validateAgreement(m gen.BillingMandate, customerID, methodID uuid.UUID) error {
	if m.CustomerID != customerID || m.PaymentMethodID == nil || *m.PaymentMethodID != methodID {
		return fmt.Errorf("%w: mandate %s is on another customer or card", ErrMandateMissing, m.ID)
	}
	if m.Status != MandateStatusActive {
		return fmt.Errorf("%w: mandate %s is %s", ErrMandateNotActive, m.ID, m.Status)
	}
	if m.InitialTransactionID == nil {
		return fmt.Errorf("%w: mandate %s has no storing transaction", ErrMandateMissing, m.ID)
	}
	return nil
}

// RecheckMandate confirms, under a shared lock, that a lineage a charge froze is
// still its mandate's and the mandate is active. nil cites nothing.
func RecheckMandate(ctx context.Context, q *gen.Queries, merchantID uuid.UUID, cited *charge.Mandate) error {
	if cited == nil {
		return nil
	}
	m, err := q.GetMandateForShare(ctx, gen.GetMandateForShareParams{MerchantID: merchantID, ID: cited.ID})
	if errors.Is(err, pgx.ErrNoRows) {
		return fmt.Errorf("%w: mandate %s is gone", ErrMandateChanged, cited.ID)
	}
	if err != nil {
		return err
	}
	if m.Status != MandateStatusActive {
		return fmt.Errorf("%w: mandate %s is %s", ErrMandateNotActive, m.ID, m.Status)
	}
	if *MandateLineage(m) != *cited {
		return fmt.Errorf("%w: mandate %s", ErrMandateChanged, m.ID)
	}
	return nil
}

// MandateAgreement is one mandate to record.
type MandateAgreement struct {
	MerchantID, CustomerID, PaymentMethodID, PSPID uuid.UUID
	Rail                                           string
	Kind                                           charge.Agreement
	// SubscriptionID scopes a recurring mandate; an unscheduled one is the
	// customer's.
	SubscriptionID *uuid.UUID
	// Lineage is the cited mandate's references, or the storing transaction's;
	// nil when consent comes before any storing transaction.
	Lineage *charge.Mandate
	// AcceptedAt is when the customer consented; zero when no source
	// recorded it (an imported agreement), stored NULL.
	AcceptedAt time.Time
}

func (a MandateAgreement) insert() (gen.InsertMandateParams, error) {
	p := gen.InsertMandateParams{
		MerchantID: a.MerchantID, CustomerID: a.CustomerID, PaymentMethodID: a.PaymentMethodID, PspID: a.PSPID,
		Rail: a.Rail, Kind: string(a.Kind), SubscriptionID: a.SubscriptionID,
	}
	if !a.AcceptedAt.IsZero() {
		at := a.AcceptedAt.UTC()
		p.AcceptedAt = &at
	}
	if a.MerchantID == uuid.Nil || a.CustomerID == uuid.Nil || a.PaymentMethodID == uuid.Nil || a.PSPID == uuid.Nil || a.Rail == "" {
		return p, errors.New("mandate: merchant, customer, card, account and rail are required")
	}
	switch a.Kind {
	case charge.AgreementRecurring:
		if a.SubscriptionID == nil {
			return p, errors.New("mandate: a recurring agreement covers exactly one subscription")
		}
	case charge.AgreementUnscheduled, charge.AgreementCardOnFile:
		if a.SubscriptionID != nil {
			return p, fmt.Errorf("mandate: a %s agreement covers no subscription", a.Kind)
		}
	default:
		return p, fmt.Errorf("mandate: unknown agreement %q", a.Kind)
	}
	if l := a.Lineage; l != nil {
		p.InitialTransactionID = optional(l.InitialTransactionID)
		p.NetworkTransactionID = optional(l.NetworkTransactionID)
		p.TransactionLinkID = optional(l.TransactionLinkID)
		if p.InitialTransactionID == nil {
			return p, errors.New("mandate: a lineage needs its initial transaction id")
		}
	}
	return p, nil
}

// RecordNetworkTransactionID records the scheme network transaction ID on a
// card from its first approved customer-initiated charge. Write-once: a card
// that already has one is unchanged, and an empty id is a no-op.
func RecordNetworkTransactionID(ctx context.Context, q *gen.Queries, merchantID, paymentMethodID uuid.UUID, networkTransactionID string, now time.Time) error {
	ntid := strings.TrimSpace(networkTransactionID)
	if ntid == "" || merchantID == uuid.Nil || paymentMethodID == uuid.Nil {
		return nil
	}
	if now.IsZero() {
		now = time.Now().UTC() //openrails:clock fallback only when caller has no recorded instant
	}
	_, err := q.SetPaymentMethodNetworkTransactionID(ctx, gen.SetPaymentMethodNetworkTransactionIDParams{
		MerchantID:           merchantID,
		ID:                   paymentMethodID,
		NetworkTransactionID: ntid,
		Now:                  now.UTC(),
	})
	return err
}

// CreateMandate records a new active mandate.
func CreateMandate(ctx context.Context, q *gen.Queries, a MandateAgreement) (gen.BillingMandate, error) {
	p, err := a.insert()
	if err != nil {
		return gen.BillingMandate{}, err
	}
	m, err := q.InsertMandate(ctx, p)
	if err != nil {
		return gen.BillingMandate{}, err
	}
	if a.Lineage != nil && strings.TrimSpace(a.Lineage.NetworkTransactionID) != "" {
		if err := RecordNetworkTransactionID(ctx, q, a.MerchantID, a.PaymentMethodID, a.Lineage.NetworkTransactionID, a.AcceptedAt); err != nil {
			return gen.BillingMandate{}, err
		}
	}
	return m, nil
}

// ReplaceMandate makes a the live mandate of its scope: an equivalent live one (same
// card, account and lineage) stands; any other ends as replaced first.
func ReplaceMandate(ctx context.Context, q *gen.Queries, a MandateAgreement, now time.Time) (gen.BillingMandate, error) {
	p, err := a.insert()
	if err != nil {
		return gen.BillingMandate{}, err
	}
	live, found, err := liveInScope(ctx, q, a)
	if err != nil {
		return gen.BillingMandate{}, err
	}
	if found {
		if live.Status == MandateStatusActive && live.PaymentMethodID != nil && *live.PaymentMethodID == a.PaymentMethodID && live.PspID == a.PSPID && sameLineage(live, a.Lineage) {
			return live, nil
		}
		reason := MandateEndReplaced
		if live.Status == MandateStatusRequiresReconsent {
			reason = MandateEndBrandChanged
		}
		if _, err := q.EndMandate(ctx, gen.EndMandateParams{MerchantID: a.MerchantID, ID: live.ID, Reason: reason, Now: now.UTC()}); err != nil {
			return gen.BillingMandate{}, err
		}
	}
	m, err := q.InsertMandate(ctx, p)
	if err != nil {
		return gen.BillingMandate{}, err
	}
	if a.Lineage != nil && strings.TrimSpace(a.Lineage.NetworkTransactionID) != "" {
		if err := RecordNetworkTransactionID(ctx, q, a.MerchantID, a.PaymentMethodID, a.Lineage.NetworkTransactionID, now); err != nil {
			return gen.BillingMandate{}, err
		}
	}
	return m, nil
}

func liveInScope(ctx context.Context, q *gen.Queries, a MandateAgreement) (gen.BillingMandate, bool, error) {
	var m gen.BillingMandate
	var err error
	switch a.Kind {
	case charge.AgreementRecurring:
		m, err = q.GetLiveRecurringMandateForShare(ctx, gen.GetLiveRecurringMandateForShareParams{MerchantID: a.MerchantID, SubscriptionID: *a.SubscriptionID})
	case charge.AgreementUnscheduled:
		m, err = q.GetLiveUnscheduledMandateForShare(ctx, gen.GetLiveUnscheduledMandateForShareParams{MerchantID: a.MerchantID, CustomerID: a.CustomerID})
	default:
		m, err = q.GetLiveCardOnFileMandate(ctx, gen.GetLiveCardOnFileMandateParams{MerchantID: a.MerchantID, PaymentMethodID: a.PaymentMethodID, PspID: a.PSPID})
	}
	if errors.Is(err, pgx.ErrNoRows) {
		return m, false, nil
	}
	if err == nil && m.CustomerID != a.CustomerID {
		return m, false, fmt.Errorf("mandate %s belongs to another customer", m.ID)
	}
	return m, err == nil, err
}

func sameLineage(m gen.BillingMandate, l *charge.Mandate) bool {
	if l == nil {
		return m.InitialTransactionID == nil
	}
	got := MandateLineage(m)
	got.ID, got.Kind = uuid.Nil, ""
	want := *l
	want.ID, want.Kind = uuid.Nil, ""
	return *got == want
}

// StoredMandate records what an approved customer-present charge in the unscheduled
// sequence established on a card: its card_on_file consent (always save), and,
// when the card is the customer's default, no collection mandate is live and
// collection is not revoked, that agreement too. A charge that cited a
// lineage records only what has none yet.
type StoredMandate struct {
	MerchantID, CustomerID, PaymentMethodID, PSPID uuid.UUID
	Rail                                           string
	// Lineage is the cited mandate's, or the storing transaction's references.
	Lineage    charge.Mandate
	AcceptedAt time.Time
}

// RecordStoredMandate applies StoredMandate.
func RecordStoredMandate(ctx context.Context, q *gen.Queries, s StoredMandate) error {
	lineage := s.Lineage
	lineage.ID, lineage.Kind = uuid.Nil, ""
	if strings.TrimSpace(lineage.InitialTransactionID) == "" {
		return errors.New("mandate: a stored card needs its initial transaction id")
	}
	onFile := MandateAgreement{MerchantID: s.MerchantID, CustomerID: s.CustomerID, PaymentMethodID: s.PaymentMethodID, PSPID: s.PSPID, Rail: s.Rail, Kind: charge.AgreementCardOnFile, Lineage: &lineage, AcceptedAt: s.AcceptedAt}
	if err := fillMandate(ctx, q, onFile); err != nil {
		return err
	}
	// The collection agreement shares the card's standing lineage.
	if live, found, err := liveInScope(ctx, q, onFile); err != nil {
		return err
	} else if found && live.InitialTransactionID != nil {
		standing := MandateLineage(live)
		standing.ID, standing.Kind = uuid.Nil, ""
		onFile.Lineage = standing
	}
	// Shared: a revocation committing meanwhile is seen, and none can commit
	// before this agreement does.
	customer, err := q.GetCustomerCollectionForShare(ctx, gen.GetCustomerCollectionForShareParams{MerchantID: s.MerchantID, CustomerID: s.CustomerID})
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	// A revoked collection waits for the default to be set again.
	if customer.DefaultPaymentMethodID == nil || *customer.DefaultPaymentMethodID != s.PaymentMethodID || customer.CollectionRevokedAt != nil {
		return nil
	}
	collection := onFile
	collection.Kind = charge.AgreementUnscheduled
	return fillMandate(ctx, q, collection)
}

// fillMandate creates a's scope's mandate when none is live, or gives a live one
// without references its lineage. A live one with references stands, unless
// it waits for consent: the customer's storing charge is that consent, and
// replaces it.
func fillMandate(ctx context.Context, q *gen.Queries, a MandateAgreement) error {
	live, found, err := liveInScope(ctx, q, a)
	if err != nil {
		return err
	}
	if (!found || live.Status == MandateStatusRequiresReconsent) && a.AcceptedAt.IsZero() {
		return errors.New("mandate: a consent given now has its instant")
	}
	if found && live.Status == MandateStatusRequiresReconsent {
		if _, err := q.EndMandate(ctx, gen.EndMandateParams{MerchantID: a.MerchantID, ID: live.ID, Reason: MandateEndBrandChanged, Now: a.AcceptedAt.UTC()}); err != nil {
			return err
		}
		found = false
	}
	if !found {
		_, err := CreateMandate(ctx, q, a)
		return err
	}
	if live.InitialTransactionID != nil || live.PaymentMethodID == nil || *live.PaymentMethodID != a.PaymentMethodID || live.PspID != a.PSPID {
		return nil
	}
	_, err = q.SetMandateLineage(ctx, gen.SetMandateLineageParams{
		MerchantID: a.MerchantID, ID: live.ID, InitialTransactionID: a.Lineage.InitialTransactionID,
		NetworkTransactionID: optional(a.Lineage.NetworkTransactionID), TransactionLinkID: optional(a.Lineage.TransactionLinkID),
	})
	if err != nil {
		return err
	}
	if strings.TrimSpace(a.Lineage.NetworkTransactionID) != "" {
		return RecordNetworkTransactionID(ctx, q, a.MerchantID, a.PaymentMethodID, a.Lineage.NetworkTransactionID, a.AcceptedAt)
	}
	return nil
}

// SetMandateLineage gives a mandate made before its storing transaction that
// transaction's references.
func SetMandateLineage(ctx context.Context, q *gen.Queries, merchantID, mandateID uuid.UUID, lineage charge.Mandate) error {
	n, err := q.SetMandateLineage(ctx, gen.SetMandateLineageParams{
		MerchantID: merchantID, ID: mandateID, InitialTransactionID: lineage.InitialTransactionID,
		NetworkTransactionID: optional(lineage.NetworkTransactionID), TransactionLinkID: optional(lineage.TransactionLinkID),
	})
	if err != nil {
		return err
	}
	if n != 1 {
		return fmt.Errorf("%w: mandate %s already has references or ended", ErrMandateChanged, mandateID)
	}
	return nil
}

// RequireMandateReconsent holds a card's active mandates for the customer's fresh
// consent: an account updater reissued it under another brand, so no network
// lineage survives. Merchant-initiated charges under them are refused.
func RequireMandateReconsent(ctx context.Context, q *gen.Queries, merchantID, methodID uuid.UUID, now time.Time) error {
	_, err := q.RequireMandatesReconsent(ctx, gen.RequireMandatesReconsentParams{MerchantID: merchantID, PaymentMethodID: methodID, Now: now.UTC()})
	return err
}

// MandatesAwaitingConsent are a card's mandates waiting for the customer's consent,
// locked for their replacement.
func MandatesAwaitingConsent(ctx context.Context, q *gen.Queries, merchantID, methodID uuid.UUID) ([]gen.BillingMandate, error) {
	return q.ListMandatesAwaitingConsent(ctx, gen.ListMandatesAwaitingConsentParams{MerchantID: merchantID, PaymentMethodID: methodID})
}

// ReconsentMandate replaces a mandate waiting for consent with an active one in the
// same scope, citing the lineage the customer's verification established.
func ReconsentMandate(ctx context.Context, q *gen.Queries, m gen.BillingMandate, lineage charge.Mandate, now time.Time) (gen.BillingMandate, error) {
	if m.Status != MandateStatusRequiresReconsent || m.PaymentMethodID == nil {
		return gen.BillingMandate{}, fmt.Errorf("%w: mandate %s is not waiting for consent", ErrMandateChanged, m.ID)
	}
	lineage.ID, lineage.Kind = uuid.Nil, ""
	a := MandateAgreement{MerchantID: m.MerchantID, CustomerID: m.CustomerID, PaymentMethodID: *m.PaymentMethodID, PSPID: m.PspID, Rail: m.Rail,
		Kind: charge.Agreement(m.Kind), SubscriptionID: m.SubscriptionID, Lineage: &lineage, AcceptedAt: now}
	return ReplaceMandate(ctx, q, a, now)
}

// ReuseMandate is the customer's consent to reuse a card for one-click buys, on the
// account psp: an existing live consent stands; a new one cites the card's
// standing unscheduled lineage there, or none until its next storing charge.
func ReuseMandate(ctx context.Context, q *gen.Queries, merchantID, customerID, methodID, pspID uuid.UUID, rail string, now time.Time) error {
	if _, found, err := liveInScope(ctx, q, MandateAgreement{MerchantID: merchantID, CustomerID: customerID, PaymentMethodID: methodID, PSPID: pspID, Kind: charge.AgreementCardOnFile}); err != nil || found {
		return err
	}
	lineage, err := CitableMandate(ctx, q, merchantID, customerID, methodID, pspID, rail, charge.AgreementCardOnFile)
	if err != nil {
		return err
	}
	if lineage != nil {
		lineage.ID, lineage.Kind = uuid.Nil, ""
	}
	_, err = CreateMandate(ctx, q, MandateAgreement{MerchantID: merchantID, CustomerID: customerID, PaymentMethodID: methodID, PSPID: pspID, Rail: rail,
		Kind: charge.AgreementCardOnFile, Lineage: lineage, AcceptedAt: now})
	return err
}

// RevokeMandateReuse withdraws a card's one-click reuse.
func RevokeMandateReuse(ctx context.Context, q *gen.Queries, merchantID, methodID uuid.UUID, now time.Time) error {
	_, err := q.RevokeCardOnFileMandates(ctx, gen.RevokeCardOnFileMandatesParams{MerchantID: merchantID, PaymentMethodID: methodID, Now: now.UTC()})
	return err
}

// EndMandatesForPaymentMethod ends every live mandate on a card; a zero now is the
// database's time.
func EndMandatesForPaymentMethod(ctx context.Context, q *gen.Queries, merchantID, methodID uuid.UUID, reason string, now time.Time) ([]gen.BillingMandate, error) {
	p := gen.EndPaymentMethodMandatesParams{MerchantID: merchantID, PaymentMethodID: methodID, Reason: reason}
	if !now.IsZero() {
		at := now.UTC()
		p.Now = &at
	}
	return q.EndPaymentMethodMandates(ctx, p)
}

// EndMandatesForSubscription ends a subscription's live recurring mandate, if any.
func EndMandatesForSubscription(ctx context.Context, q *gen.Queries, merchantID, subscriptionID uuid.UUID, reason string, now time.Time) error {
	m, err := q.GetLiveRecurringMandateForShare(ctx, gen.GetLiveRecurringMandateForShareParams{MerchantID: merchantID, SubscriptionID: subscriptionID})
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	_, err = q.EndMandate(ctx, gen.EndMandateParams{MerchantID: merchantID, ID: m.ID, Reason: reason, Now: now.UTC()})
	return err
}

// MandatesForPaymentMethods is the agreements on each card, newest first: those
// that can still authorize a charge, or with ended included every one.
func MandatesForPaymentMethods(ctx context.Context, q *gen.Queries, merchantID uuid.UUID, methodIDs []uuid.UUID, ended bool) (map[uuid.UUID][]gen.BillingMandate, error) {
	out := make(map[uuid.UUID][]gen.BillingMandate, len(methodIDs))
	if len(methodIDs) == 0 {
		return out, nil
	}
	rows, err := q.ListPaymentMethodMandates(ctx, gen.ListPaymentMethodMandatesParams{MerchantID: merchantID, PaymentMethodIds: methodIDs, LiveOnly: !ended})
	if err != nil {
		return nil, err
	}
	for _, m := range rows {
		if m.PaymentMethodID != nil {
			out[*m.PaymentMethodID] = append(out[*m.PaymentMethodID], m)
		}
	}
	return out, nil
}

// MandatesForSubscriptions is the agreement each subscription renews under, by
// subscription; one without a live recurring mandate is absent.
func MandatesForSubscriptions(ctx context.Context, q *gen.Queries, merchantID uuid.UUID, subscriptionIDs []uuid.UUID) (map[uuid.UUID]uuid.UUID, error) {
	out := make(map[uuid.UUID]uuid.UUID, len(subscriptionIDs))
	if len(subscriptionIDs) == 0 {
		return out, nil
	}
	rows, err := q.ListSubscriptionMandates(ctx, gen.ListSubscriptionMandatesParams{MerchantID: merchantID, SubscriptionIds: subscriptionIDs, RowLimit: int32(len(subscriptionIDs))}) // #nosec G115 -- a page of subscriptions
	if err != nil {
		return nil, err
	}
	for _, row := range rows {
		out[row.SubscriptionID] = row.ID
	}
	return out, nil
}

// MandateView is a mandate as the API shows it.
func MandateView(m gen.BillingMandate) billing.Mandate {
	out := billing.Mandate{
		ID: billing.MandateID(m.ID), CustomerID: billing.CustomerID(m.CustomerID), PSPID: billing.PSPID(m.PspID),
		Kind: billing.MandateKind(m.Kind), Status: billing.MandateStatus(m.Status), EndedAt: m.EndedAt,
		CardBrand: m.CardBrand, InitialTransactionID: m.InitialTransactionID, NetworkTransactionID: m.NetworkTransactionID,
		TransactionLinkID: m.TransactionLinkID, AcceptedAt: m.AcceptedAt, CreatedAt: m.CreatedAt,
	}
	if m.PaymentMethodID != nil {
		id := billing.PaymentMethodID(*m.PaymentMethodID)
		out.PaymentMethodID = &id
	}
	if m.SubscriptionID != nil {
		id := billing.SubscriptionID(*m.SubscriptionID)
		out.SubscriptionID = &id
	}
	if m.EndReason != nil {
		reason := billing.MandateEndReason(*m.EndReason)
		out.EndReason = &reason
	}
	if m.StoringAttemptID != nil {
		id := billing.PaymentAttemptID(*m.StoringAttemptID)
		out.StoringAttemptID = &id
	}
	return out
}
