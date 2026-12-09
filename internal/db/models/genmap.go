package models

import (
	"encoding/json"
	"fmt"
	"math"

	"github.com/google/uuid"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/catalog"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/shared/normalize"
)

// Mapping helpers between sqlc row types (internal/db/gen) and these domain
// models; gen types never leak above the module layer.

// FromJSONB unmarshals a jsonb column into dst; empty/NULL is a no-op.
func FromJSONB[T any](b []byte, dst *T, col string) error {
	if len(b) == 0 {
		return nil
	}
	if err := json.Unmarshal(b, dst); err != nil {
		return fmt.Errorf("models: decode %s: %w", col, err)
	}
	return nil
}

// ToJSONB marshals m for a jsonb column; a nil or empty map becomes SQL NULL.
func ToJSONB[M ~map[string]V, V any](m M) ([]byte, error) {
	if m == nil {
		return nil, nil
	}
	return json.Marshal(m)
}

// PointerToJSONB preserves an absent optional object as SQL NULL.
func PointerToJSONB[T any](value *T) ([]byte, error) {
	if value == nil {
		return nil, nil
	}
	return json.Marshal(value)
}

func DerefStr(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}

func DerefInt64(v *int64) int64 {
	if v == nil {
		return 0
	}
	return *v
}

// DerefIntPtr converts a generated *int32 to the models' *int.
func DerefIntPtr(v *int32) *int {
	if v == nil {
		return nil
	}
	i := int(*v)
	return &i
}

func DerefUUID(u *uuid.UUID) uuid.UUID {
	if u == nil {
		return uuid.Nil
	}
	return *u
}

// SeatsOf is a seat count a query answers as zero when it has none.
func SeatsOf(v int32) *int {
	if v <= 0 {
		return nil
	}
	n := int(v)
	return &n
}

// IntPtrTo32 converts a models *int to a generated *int32, clamping an
// out-of-range value instead of wrapping.
func IntPtrTo32(v *int) *int32 {
	if v == nil {
		return nil
	}
	n := *v
	switch {
	case n > math.MaxInt32:
		n = math.MaxInt32
	case n < math.MinInt32:
		n = math.MinInt32
	}
	i := int32(n)
	return &i
}

func PaymentFromGen(p gen.BillingPayment) (*Payment, error) {
	m := &Payment{
		ID:                p.ID,
		CustomerID:        p.CustomerID,
		SubscriptionID:    p.SubscriptionID,
		InvoiceID:         p.InvoiceID,
		CheckoutSessionID: p.CheckoutSessionID,
		RefundedPaymentID: p.RefundedPaymentID,
		Channel:           Channel(p.Channel),
		TransactionID:     p.TransactionID,
		Amount:            p.Amount,
		Currency:          p.Currency,
		PspID:             p.PspID,
		CardBrand:         p.CardBrand,
		CardLast4:         p.CardLast4,
		ReversalKind:      p.ReversalKind,
		RefundReason:      p.RefundReason,
		TaxReversedAmount: p.TaxReversedAmount,
		PaymentMethodID:   p.PaymentMethodID,
		TokenType:         p.TokenType,
		OccurredAt:        p.OccurredAt,
		CreatedAt:         p.CreatedAt,
	}
	if p.Status != nil {
		m.Status = *p.Status
	}
	if err := FromJSONB(p.Metadata, &m.Metadata, "payments.metadata"); err != nil {
		return nil, err
	}
	if p.Rail != nil {
		m.Rail = Rail(*p.Rail)
	}
	return m, nil
}

func PaymentsFromGen(rows []gen.BillingPayment) ([]*Payment, error) {
	out := make([]*Payment, 0, len(rows))
	for _, r := range rows {
		m, err := PaymentFromGen(r)
		if err != nil {
			return nil, err
		}
		out = append(out, m)
	}
	return out, nil
}

func PriceFromGen(p gen.BillingPrice) (*Price, error) {
	m := &Price{Revision: p.Revision, PublicID: billing.PriceID(p.PublicID),
		ID:                   p.ID,
		MerchantID:           p.MerchantID,
		ProductID:            p.ProductID,
		Archived:             p.Archived,
		Currency:             DerefStr(p.Currency),
		AccessDurationHours:  DerefIntPtr(p.AccessDurationHours),
		BillingIntervalHours: DerefIntPtr(p.BillingIntervalHours),
		Key:                  p.Key,
		ProviderOwned:        p.ProviderOwned,
		ProviderPSPID:        p.ProviderPspID, BillingIntervalMonths: DerefIntPtr(p.BillingIntervalMonths), ProviderAccessDefault: p.ProviderAccessDefault,
		SellVia:   normalize.Strings[catalog.SellVia](p.SellVia),
		CreatedAt: p.CreatedAt,
		UpdatedAt: p.UpdatedAt,
	}
	if p.Kind == string(catalog.PriceMetered) {
		m.Metered = &MeteredPrice{Meter: DerefStr(p.MeterKey)}
		if err := FromJSONB(p.MeteredTerms, &m.Metered.MeteredTerms, "prices.metered_terms"); err != nil {
			return nil, err
		}
	} else if p.Amount != nil {
		m.Amount = *p.Amount
	}
	if err := FromJSONB(p.ProviderSnapshot, &m.ProviderSnapshot, "prices.provider_snapshot"); err != nil {
		return nil, err
	}
	if err := FromJSONB(p.CustomerAmount, &m.CustomerAmount, "prices.customer_amount"); err != nil {
		return nil, err
	}
	if err := FromJSONB(p.Quantity, &m.Quantity, "prices.quantity"); err != nil {
		return nil, err
	}
	return m, nil
}

func ProductFromGen(p gen.BillingProduct) (*Product, error) {
	m := &Product{Revision: p.Revision,
		ID:                   p.ID,
		MerchantID:           p.MerchantID,
		Key:                  p.Key,
		DisplayName:          p.DisplayName,
		Description:          DerefStr(p.Description),
		TierGroup:            p.TierGroup,
		TierRank:             int(p.TierRank),
		Ownership:            catalog.Ownership(DerefStr(p.Ownership)),
		TaxCode:              p.TaxCode,
		ShippingProfile:      p.ShippingProfile,
		Archived:             p.Archived,
		CreatedAt:            p.CreatedAt,
		UpdatedAt:            p.UpdatedAt,
		Entitlements:         p.Entitlements,
		RequiredEntitlements: p.RequiredEntitlements,
	}
	if err := FromJSONB(p.CreditGrant, &m.CreditGrant, "products.credit_grant"); err != nil {
		return nil, err
	}
	if err := FromJSONB(p.ShippingSpec, &m.ShippingSpec, "products.shipping_spec"); err != nil {
		return nil, err
	}
	return m, nil
}

func ProductsFromGen(rows []gen.BillingProduct) ([]*Product, error) {
	out := make([]*Product, 0, len(rows))
	for _, r := range rows {
		m, err := ProductFromGen(r)
		if err != nil {
			return nil, err
		}
		out = append(out, m)
	}
	return out, nil
}

func SubscriptionFromGen(s gen.BillingSubscription) (*Subscription, error) {
	m := &Subscription{
		AccessDurationHoursSnapshot: DerefIntPtr(s.AccessDurationHoursSnapshot), ProviderAccessDefaultSnapshot: s.ProviderAccessDefaultSnapshot,
		ID:                    s.ID,
		MerchantID:            s.MerchantID,
		CustomerID:            s.CustomerID,
		ProductID:             s.ProductID,
		PriceID:               DerefUUID(s.PriceID),
		Quantity:              DerefIntPtr(s.Quantity),
		Status:                SubscriptionStatus(s.Status),
		SyncStatus:            SyncStatus(s.SyncStatus),
		CancelAtPeriodEnd:     s.CancelAtPeriodEnd,
		StartedAt:             s.StartedAt,
		EndedAt:               s.EndedAt,
		CurrentPeriodStartsAt: s.CurrentPeriodStartsAt,
		CurrentPeriodEndsAt:   s.CurrentPeriodEndsAt,
		CalendarAnchorAt:      s.CalendarAnchorAt,
		Rail:                  Rail(s.Rail),
		RailSubscriptionID:    DerefStr(s.RailSubscriptionID),
		CollectionPolicy:      CollectionPolicy(s.CollectionPolicy),
		PspID:                 s.PspID,
		PaymentMethodID:       s.PaymentMethodID,
		CanceledAt:            s.CanceledAt,
		DeletionScheduledAt:   s.DeletionScheduledAt,
		ProviderEndedAt:       s.ProviderEndedAt,
		ProviderReadAt:        s.ProviderReadAt,
		ProviderOrderRef:      DerefStr(s.ProviderOrderRef),
		CreatedAt:             s.CreatedAt,
		UpdatedAt:             s.UpdatedAt,
		RowVersion:            s.RowVersion,
	}
	if s.SubStatus != nil {
		ss := SubscriptionSubStatus(*s.SubStatus)
		m.SubStatus = &ss
	}
	if s.CancelType != nil {
		ct := CancelType(*s.CancelType)
		m.CancelType = &ct
	}
	if err := FromJSONB(s.TierChangeReceipt, &m.TierChangeReceipt, "subscriptions.tier_change_receipt"); err != nil {
		return nil, err
	}
	if s.TermsSource != nil {
		// Its CHECK sets every terms column or none.
		m.ProviderTerms = &ProviderTerms{Source: *s.TermsSource, PriceID: *s.TermsPriceID, Amount: *s.TermsAmount, Currency: *s.TermsCurrency,
			Hours: int(*s.TermsCadenceHours), Months: int(*s.TermsCadenceMonths)}
	}
	if s.PendingPriceID != nil {
		// Its CHECK sets every pending column or none, but the seats.
		m.Pending = &ScheduledChange{FromPriceID: *s.PendingFromPriceID, PriceID: *s.PendingPriceID, Quantity: DerefIntPtr(s.PendingQuantity),
			EffectiveAt: *s.PendingEffectiveAt, Source: billing.ScheduledChangeChange, CreatedAt: *s.PendingAt}
	}
	m.RememberLifecycle()
	return m, nil
}

func SubscriptionsFromGen(rows []gen.BillingSubscription) ([]*Subscription, error) {
	out := make([]*Subscription, 0, len(rows))
	for _, r := range rows {
		m, err := SubscriptionFromGen(r)
		if err != nil {
			return nil, err
		}
		out = append(out, m)
	}
	return out, nil
}

func PaymentMethodFromGen(p gen.BillingPaymentMethod) (*PaymentMethod, error) {
	m := &PaymentMethod{
		ID:              p.ID,
		CustomerID:      p.CustomerID,
		Rail:            Rail(p.Rail),
		PspID:           p.PspID,
		RailCustomerRef: DerefStr(p.RailCustomerRef),
		RailMethodRef:   DerefStr(p.RailMethodRef),

		Card:      CardFromColumns(p.CardBrand, p.CardLast4, p.CardExpMonth, p.CardExpYear),
		CreatedAt: p.CreatedAt,
		UpdatedAt: p.UpdatedAt,

		Custodian:            p.Custodian,
		CustodianID:          p.CardVaultID,
		Fingerprint:          DerefStr(p.Fingerprint),
		NetworkTokenID:       DerefStr(p.NetworkTokenID),
		NetworkTokenStatus:   DerefStr(p.NetworkTokenStatus),
		NetworkTokenPAR:      DerefStr(p.NetworkTokenPar),
		NetworkTransactionID: DerefStr(p.NetworkTransactionID),
		ChargeVia:            p.ChargeVia,

		Status:              p.Status,
		SyncStatus:          NormalizeSyncStatus(p.SyncStatus),
		SyncCheckedAt:       p.SyncCheckedAt,
		ReplacedByID:        p.ReplacedByID,
		SetupRef:            DerefStr(p.SetupRef),
		Capture:             p.Capture,
		ContactCardholderAt: p.ContactCardholderAt,
		ErasureOperationID:  p.ErasureOperationID,
		ErasedAt:            p.ErasedAt,
		ErasedBy:            DerefStr(p.ErasedBy),
		ErasureReason:       DerefStr(p.ErasureReason),
		RetentionDueAt:      p.RetentionDueAt,
		VaultEnvironment:    DerefStr(p.VaultEnvironment),
	}
	details, err := BillingDetailsFromColumn(p.BillingDetails)
	if err != nil {
		return nil, err
	}
	m.BillingDetails = details
	return m, nil
}

func PaymentMethodsFromGen(rows []gen.BillingPaymentMethod) ([]*PaymentMethod, error) {
	out := make([]*PaymentMethod, 0, len(rows))
	for _, r := range rows {
		m, err := PaymentMethodFromGen(r)
		if err != nil {
			return nil, err
		}
		out = append(out, m)
	}
	return out, nil
}

// CollectionFromGen is a payment collection row as a domain Collection.
func CollectionFromGen(c gen.BillingPaymentCollection) (*Collection, error) {
	amount := c.Amount
	currency := c.Currency
	m := &Collection{
		ID:                c.ID,
		CustomerID:        c.CustomerID,
		InvoiceID:         c.InvoiceID,
		CheckoutSessionID: c.CheckoutSessionID,
		IntentType:        c.CollectionType,
		Rail:              Rail(c.Rail),
		Status:            c.Status,
		Amount:            &amount,
		Currency:          &currency,
		ExpiresAt:         c.ExpiresAt,
		Reference:         c.Reference,
		TransactionID:     c.TransactionID,
		PaymentID:         c.PaymentID,
		PspID:             c.PspID,
		CreatedAt:         c.CreatedAt,
		UpdatedAt:         c.UpdatedAt,
	}
	if err := FromJSONB(c.RailState, &m.RailState, "payment_collections.rail_state"); err != nil {
		return nil, err
	}
	if err := m.ValidateTerms(); err != nil {
		return nil, err
	}
	return m, nil
}

// DisputeFromGen converts a sqlc billing.disputes row to a domain Dispute.
func DisputeFromGen(d gen.BillingDispute) *Dispute {
	return &Dispute{
		MerchantID:        d.MerchantID,
		ID:                d.ID,
		PspID:             d.PspID,
		Rail:              Rail(d.Rail),
		ProviderRef:       d.ProviderRef,
		CustomerID:        d.CustomerID,
		PaymentID:         d.PaymentID,
		Kind:              billing.DisputeKind(d.Kind),
		Network:           billing.CardNetwork(d.Network),
		Reason:            billing.DisputeReason(d.Reason),
		ReasonCode:        DerefStr(d.ReasonCode),
		ProviderReason:    DerefStr(d.ProviderReason),
		Amount:            d.Amount,
		Currency:          d.Currency,
		Status:            billing.DisputeStatus(d.Status),
		SyncStatus:        NormalizeSyncStatus(d.SyncStatus),
		SyncCheckedAt:     d.SyncCheckedAt,
		DisputedAt:        d.DisputedAt,
		ChargebackAt:      d.ChargebackAt,
		ClosedAt:          d.ClosedAt,
		ReversalPaymentID: d.ReversalPaymentID,
		RecoveryPaymentID: d.RecoveryPaymentID,
		AbsorbedRefundRef: DerefStr(d.AbsorbedRefundRef),
		ObservedVia:       d.ObservedVia,
		Actionable:        d.Actionable,
		Response:          d.Response,
		EndedAt:           d.EndedAt,
		RespondedAt:       d.RespondedAt,
		CreatedAt:         d.CreatedAt,
		UpdatedAt:         d.UpdatedAt,
	}
}

// DisputesFromGen converts a slice of sqlc billing.disputes rows.
func DisputesFromGen(rows []gen.BillingDispute) []*Dispute {
	out := make([]*Dispute, 0, len(rows))
	for _, r := range rows {
		out = append(out, DisputeFromGen(r))
	}
	return out
}
