package discounts

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"regexp"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/ccoveille/go-safecast/v2"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jonboulle/clockwork"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/catalog"
	"github.com/open-rails/openrails/internal/cardguard"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/pagination"
	"github.com/open-rails/openrails/internal/shared/apperr"
	"github.com/open-rails/openrails/internal/shared/moneyutil"
	"github.com/open-rails/openrails/internal/shared/timeutil"
	"github.com/open-rails/openrails/internal/shared/uuidutil"
)

const (
	maxDiscountNameBytes = 200
	maxCodeBytes         = 64
	maxScopeIDs          = 100
	maxDurationCycles    = 1200
)

var codePattern = regexp.MustCompile(`^[A-Za-z0-9_-]+$`)

var (
	ErrNotFound                 = apperr.New(http.StatusNotFound, billing.CodeResourceNotFound, "Discount not found.").WithParam("discount")
	ErrCodeNotFound             = apperr.New(http.StatusNotFound, billing.CodeResourceNotFound, "Discount code not found.").WithParam("discount_code")
	ErrCustomerDiscountNotFound = apperr.New(http.StatusNotFound, billing.CodeResourceNotFound, "Customer discount not found.").WithParam("attachment_id")
	ErrCustomerDiscountRaced    = errors.New("discounts: customer discount attachment changed concurrently")
	ErrNotApplicable            = apperr.New(http.StatusBadRequest, billing.CodeDiscountNotApplicable, "The discount does not apply to this purchase.").WithParam("discount_code")
	ErrCodeAlreadyExists        = apperr.New(http.StatusConflict, billing.CodeDiscountCodeAlreadyExists, "A discount code with that code already exists.").WithParam("code")
)

// ReleaseReason explains why a reserved redemption was released back to the cap.
type ReleaseReason string

const (
	ReleaseSessionExpired   ReleaseReason = "session_expired"
	ReleaseSessionUpdated   ReleaseReason = "session_updated"
	ReleaseInvoiceVoided    ReleaseReason = "invoice_voided"
	ReleasePaymentAbandoned ReleaseReason = "payment_abandoned"
)

// Service manages reusable discounts, customer-facing promo codes, and
// redemption/subscription-discount lifecycles.
type Service struct {
	db    *db.DB
	clock clockwork.Clock
}

// NewService constructs a discounts service bound to database and clock.
func NewService(database *db.DB, clocks ...clockwork.Clock) *Service {
	return &Service{db: database, clock: timeutil.FirstClock(clocks...)}
}

func (s *Service) now() time.Time {
	return s.clock.Now().UTC().Truncate(time.Microsecond)
}

// CreateDiscount validates and stores a reusable discount with immutable
// financial terms.
func (s *Service) CreateDiscount(ctx context.Context, p billing.CreateDiscountParams) (*billing.Discount, error) {
	mid, err := merchant.Require(ctx)
	if err != nil {
		return nil, err
	}
	if field := cardguard.PANField(p); field != "" {
		return nil, apperr.New(http.StatusBadRequest, billing.CodeDiscountInvalid, "A card number is not allowed in discount fields.").WithParam(field)
	}
	name, err := validateDiscountName(p.Name)
	if err != nil {
		return nil, err
	}

	var (
		percentBps *int32
		amount     *int64
		currency   *string
	)
	switch p.Kind {
	case billing.DiscountKindPercent:
		if p.PercentBps == nil || *p.PercentBps < 1 || *p.PercentBps > 10000 {
			return nil, apperr.New(http.StatusBadRequest, billing.CodeDiscountInvalid, "percent_bps must be between 1 and 10000 for a percent discount.").WithParam("percent_bps")
		}
		if p.Amount != nil || p.Currency != nil {
			return nil, apperr.New(http.StatusBadRequest, billing.CodeDiscountInvalid, "Percent discounts must not set amount or currency.").WithParam("kind")
		}
		v := int32(*p.PercentBps)
		percentBps = &v
	case billing.DiscountKindFixed:
		if p.PercentBps != nil {
			return nil, apperr.New(http.StatusBadRequest, billing.CodeDiscountInvalid, "Fixed discounts must not set percent_bps.").WithParam("percent_bps")
		}
		if p.Amount == nil || p.Currency == nil || strings.TrimSpace(string(*p.Currency)) == "" {
			return nil, apperr.New(http.StatusBadRequest, billing.CodeDiscountInvalid, "Fixed discounts require amount and currency.").WithParam("amount")
		}
		cur := moneyutil.NormalizeCurrency(string(*p.Currency))
		if err := moneyutil.ValidateCurrency(cur); err != nil {
			return nil, apperr.New(http.StatusBadRequest, billing.CodeDiscountInvalid, fmt.Sprintf("Unsupported currency %q.", *p.Currency)).WithParam("currency")
		}
		native, err := moneyutil.ParseMoney(cur, *p.Amount)
		if err != nil || native <= 0 {
			return nil, apperr.New(http.StatusBadRequest, billing.CodeDiscountInvalid, "Fixed discount amount must be a positive decimal in the discount currency.").WithParam("amount")
		}
		if info, ok := moneyutil.LookupCurrency(cur); ok && info.NativeShift() > 0 {
			if _, err := moneyutil.NativeToRailMinorExact(cur, native); err != nil {
				return nil, apperr.New(http.StatusBadRequest, billing.CodeDiscountInvalid, "Fixed discount amount must be a whole number of the currency's minor unit.").WithParam("amount")
			}
		}
		amount = &native
		currency = &cur
	case billing.DiscountKindFreeShipping:
		if p.PercentBps != nil {
			return nil, apperr.New(http.StatusBadRequest, billing.CodeDiscountInvalid, "Free shipping discounts must not set percent_bps.").WithParam("percent_bps")
		}
		if p.Amount != nil || p.Currency != nil {
			return nil, apperr.New(http.StatusBadRequest, billing.CodeDiscountInvalid, "Free shipping discounts must not set amount or currency.").WithParam("kind")
		}
		if p.Duration != billing.DiscountDurationOnce {
			return nil, apperr.New(http.StatusBadRequest, billing.CodeDiscountInvalid, "Free shipping discounts only support duration \"once\".").WithParam("duration")
		}
	default:
		return nil, apperr.New(http.StatusBadRequest, billing.CodeDiscountInvalid, "kind must be percent, fixed, or free_shipping.").WithParam("kind")
	}

	var durationCycles *int32
	switch p.Duration {
	case billing.DiscountDurationOnce, billing.DiscountDurationForever:
		if p.DurationCycles != nil {
			return nil, apperr.New(http.StatusBadRequest, billing.CodeDiscountInvalid, "duration_cycles is only valid when duration is repeating.").WithParam("duration_cycles")
		}
	case billing.DiscountDurationRepeating:
		if p.DurationCycles == nil || *p.DurationCycles < 1 || *p.DurationCycles > maxDurationCycles {
			return nil, apperr.New(http.StatusBadRequest, billing.CodeDiscountInvalid, "duration_cycles must be between 1 and 1200 for repeating discounts.").WithParam("duration_cycles")
		}
		v := int32(*p.DurationCycles)
		durationCycles = &v
	default:
		return nil, apperr.New(http.StatusBadRequest, billing.CodeDiscountInvalid, "duration must be once, repeating or forever.").WithParam("duration")
	}

	var (
		minSubtotal         *int64
		minSubtotalCurrency *string
	)
	if p.MinSubtotal != nil || p.MinSubtotalCurrency != nil {
		if p.MinSubtotal == nil || p.MinSubtotalCurrency == nil || strings.TrimSpace(string(*p.MinSubtotalCurrency)) == "" {
			return nil, apperr.New(http.StatusBadRequest, billing.CodeDiscountInvalid, "min_subtotal and min_subtotal_currency must be set together.").WithParam("min_subtotal")
		}
		cur := moneyutil.NormalizeCurrency(string(*p.MinSubtotalCurrency))
		if err := moneyutil.ValidateCurrency(cur); err != nil {
			return nil, apperr.New(http.StatusBadRequest, billing.CodeDiscountInvalid, fmt.Sprintf("Unsupported min_subtotal_currency %q.", *p.MinSubtotalCurrency)).WithParam("min_subtotal_currency")
		}
		if currency != nil && cur != *currency {
			return nil, apperr.New(http.StatusBadRequest, billing.CodeDiscountInvalid, "min_subtotal_currency must match the fixed discount currency.").WithParam("min_subtotal_currency")
		}
		native, err := moneyutil.ParseMoney(cur, *p.MinSubtotal)
		if err != nil || native <= 0 {
			return nil, apperr.New(http.StatusBadRequest, billing.CodeDiscountInvalid, "min_subtotal must be positive.").WithParam("min_subtotal")
		}
		minSubtotal = &native
		minSubtotalCurrency = &cur
	}

	maxRedemptions, maxPerCustomer, err := validateCaps(p.MaxRedemptions, p.MaxRedemptionsPerCustomer)
	if err != nil {
		return nil, err
	}
	var redeemBy *time.Time
	if p.RedeemBy != nil {
		t := p.RedeemBy.UTC().Truncate(time.Microsecond)
		redeemBy = &t
	}

	if len(p.AppliesToProductIDs) > maxScopeIDs {
		return nil, apperr.New(http.StatusBadRequest, billing.CodeDiscountInvalid, fmt.Sprintf("applies_to_product_ids accepts at most %d products.", maxScopeIDs)).WithParam("applies_to_product_ids")
	}
	if len(p.AppliesToPriceIDs) > maxScopeIDs {
		return nil, apperr.New(http.StatusBadRequest, billing.CodeDiscountInvalid, fmt.Sprintf("applies_to_price_ids accepts at most %d prices.", maxScopeIDs)).WithParam("applies_to_price_ids")
	}

	var productUUIDs []uuid.UUID
	seenProducts := make(map[uuid.UUID]struct{}, len(p.AppliesToProductIDs))
	for _, pid := range p.AppliesToProductIDs {
		if pid.IsZero() {
			return nil, apperr.New(http.StatusBadRequest, billing.CodeDiscountInvalid, "applies_to_product_ids contains an empty product id.").WithParam("applies_to_product_ids")
		}
		if _, dup := seenProducts[pid.UUID()]; !dup {
			seenProducts[pid.UUID()] = struct{}{}
			productUUIDs = append(productUUIDs, pid.UUID())
		}
	}

	var priceStrings []string
	seenPrices := make(map[string]struct{}, len(p.AppliesToPriceIDs))
	for _, pid := range p.AppliesToPriceIDs {
		if pid.IsZero() {
			return nil, apperr.New(http.StatusBadRequest, billing.CodeDiscountInvalid, "applies_to_price_ids contains an empty price id.").WithParam("applies_to_price_ids")
		}
		s := pid.String()
		if _, dup := seenPrices[s]; !dup {
			seenPrices[s] = struct{}{}
			priceStrings = append(priceStrings, s)
		}
	}

	var created gen.BillingDiscount
	err = s.db.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		q := s.db.NewWithPgxTx(tx).Gen(ctx)
		for _, prodID := range productUUIDs {
			if _, err := q.GetProductByID(ctx, gen.GetProductByIDParams{MerchantID: mid.UUID(), ID: prodID}); err != nil {
				if db.IsNotFound(err) {
					return apperr.New(http.StatusBadRequest, billing.CodeDiscountInvalid, "One or more products in applies_to_product_ids were not found.").WithParam("applies_to_product_ids")
				}
				return err
			}
		}
		var priceUUIDs []uuid.UUID
		if len(priceStrings) > 0 {
			resolved, err := db.ResolvePriceIDs(ctx, q, mid.UUID(), priceStrings)
			if err != nil {
				return err
			}
			if len(resolved) != len(priceStrings) {
				return apperr.New(http.StatusBadRequest, billing.CodeDiscountInvalid, "One or more prices in applies_to_price_ids were not found.").WithParam("applies_to_price_ids")
			}
			priceUUIDs = resolved
		}
		now := s.now()
		row, err := q.CreateDiscount(ctx, gen.CreateDiscountParams{
			MerchantID:                mid.UUID(),
			ID:                        uuidutil.NewV7(),
			Name:                      name,
			Kind:                      string(p.Kind),
			PercentBps:                percentBps,
			Amount:                    amount,
			Currency:                  currency,
			Duration:                  string(p.Duration),
			DurationCycles:            durationCycles,
			AppliesToProductIds:       productUUIDs,
			AppliesToPriceIds:         priceUUIDs,
			MinSubtotal:               minSubtotal,
			MinSubtotalCurrency:       minSubtotalCurrency,
			FirstTimeOnly:             p.FirstTimeOnly,
			MaxRedemptions:            maxRedemptions,
			MaxRedemptionsPerCustomer: maxPerCustomer,
			RedeemBy:                  redeemBy,
			Now:                       now,
		})
		if err != nil {
			return err
		}
		created = row
		return nil
	})
	if err != nil {
		return nil, err
	}
	return s.projectDiscount(ctx, s.db.Gen(ctx), created, 0)
}

// GetDiscount reads one discount by ID.
func (s *Service) GetDiscount(ctx context.Context, id billing.DiscountID) (*billing.Discount, error) {
	mid, err := merchant.Require(ctx)
	if err != nil {
		return nil, err
	}
	if id.IsZero() {
		return nil, ErrNotFound
	}
	q := s.db.Gen(ctx)
	row, err := q.GetDiscount(ctx, gen.GetDiscountParams{MerchantID: mid.UUID(), ID: id.UUID()})
	if db.IsNotFound(err) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	counts, err := discountRedeemedCounts(ctx, q, mid.UUID(), []uuid.UUID{row.ID})
	if err != nil {
		return nil, err
	}
	return s.projectDiscount(ctx, q, row, counts[row.ID])
}

// ListDiscounts lists the merchant's discounts newest first.
func (s *Service) ListDiscounts(ctx context.Context, p billing.DiscountListParams) (billing.ListPage[billing.Discount], error) {
	var page billing.ListPage[billing.Discount]
	mid, err := merchant.Require(ctx)
	if err != nil {
		return page, err
	}
	var status *string
	switch p.Status {
	case "":
	case billing.DiscountStatusActive, billing.DiscountStatusArchived:
		v := string(p.Status)
		status = &v
	default:
		return page, apperr.Invalidf("status must be active or archived").WithParam("status")
	}
	limit, err := pagination.Limit(p.PageRequest)
	if err != nil {
		return page, err
	}
	at, after, err := pagination.After(p.Cursor)
	if err != nil {
		return page, err
	}
	q := s.db.Gen(ctx)
	rows, err := q.ListDiscounts(ctx, gen.ListDiscountsParams{
		MerchantID:     mid.UUID(),
		Status:         status,
		AfterCreatedAt: at,
		AfterID:        after,
		RowLimit:       pagination.Fetch(limit),
	})
	if err != nil {
		return page, err
	}
	cut := pagination.Cut(rows, limit, func(r gen.BillingDiscount) any {
		return pagination.TimeID{At: r.CreatedAt, ID: r.ID}
	})
	if len(cut.Items) == 0 {
		return page, nil
	}
	ids := make([]uuid.UUID, 0, len(cut.Items))
	var priceIDs []uuid.UUID
	for _, r := range cut.Items {
		ids = append(ids, r.ID)
		priceIDs = append(priceIDs, r.AppliesToPriceIds...)
	}
	counts, err := discountRedeemedCounts(ctx, q, mid.UUID(), ids)
	if err != nil {
		return page, err
	}
	refs, err := db.PriceReferences(ctx, q, priceIDs)
	if err != nil {
		return page, err
	}
	page.HasMore = cut.HasMore
	page.Next = cut.Next
	page.Items = make([]billing.Discount, 0, len(cut.Items))
	for _, r := range cut.Items {
		view, err := formatDiscount(r, counts[r.ID], refs)
		if err != nil {
			return page, err
		}
		page.Items = append(page.Items, *view)
	}
	return page, nil
}

// UpdateDiscount updates mutable operational fields on a discount or archives
// it; financial terms remain immutable.
func (s *Service) UpdateDiscount(ctx context.Context, id billing.DiscountID, p billing.UpdateDiscountParams) (*billing.Discount, error) {
	mid, err := merchant.Require(ctx)
	if err != nil {
		return nil, err
	}
	if id.IsZero() {
		return nil, ErrNotFound
	}
	if field := cardguard.PANField(p); field != "" {
		return nil, apperr.New(http.StatusBadRequest, billing.CodeDiscountInvalid, "A card number is not allowed in discount fields.").WithParam(field)
	}
	var updated gen.BillingDiscount
	err = s.db.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		q := s.db.NewWithPgxTx(tx).Gen(ctx)
		cur, err := q.LockDiscount(ctx, gen.LockDiscountParams{MerchantID: mid.UUID(), ID: id.UUID()})
		if db.IsNotFound(err) {
			return ErrNotFound
		}
		if err != nil {
			return err
		}
		name := cur.Name
		if p.Name != nil {
			validated, err := validateDiscountName(*p.Name)
			if err != nil {
				return err
			}
			name = validated
		}
		maxRedemptions := cur.MaxRedemptions
		if p.MaxRedemptions != nil {
			v, err := validateCap(p.MaxRedemptions, "max_redemptions")
			if err != nil {
				return err
			}
			maxRedemptions = v
		}
		maxPerCustomer := cur.MaxRedemptionsPerCustomer
		if p.MaxRedemptionsPerCustomer != nil {
			v, err := validateCap(p.MaxRedemptionsPerCustomer, "max_redemptions_per_customer")
			if err != nil {
				return err
			}
			maxPerCustomer = v
		}
		if maxRedemptions != nil && maxPerCustomer != nil && *maxPerCustomer > *maxRedemptions {
			return apperr.New(http.StatusBadRequest, billing.CodeDiscountInvalid, "max_redemptions_per_customer cannot exceed max_redemptions.").WithParam("max_redemptions_per_customer")
		}
		redeemBy := cur.RedeemBy
		if p.RedeemBy != nil {
			t := p.RedeemBy.UTC().Truncate(time.Microsecond)
			redeemBy = &t
		}
		status := cur.Status
		archivedAt := cur.ArchivedAt
		now := s.now()
		if p.Status != "" {
			switch p.Status {
			case billing.DiscountStatusArchived:
				status = string(billing.DiscountStatusArchived)
				if archivedAt == nil {
					t := now
					archivedAt = &t
				}
			case billing.DiscountStatusActive:
				if cur.Status == string(billing.DiscountStatusArchived) {
					return apperr.New(http.StatusBadRequest, billing.CodeDiscountInvalid, "An archived discount cannot be reactivated.").WithParam("status")
				}
			default:
				return apperr.New(http.StatusBadRequest, billing.CodeDiscountInvalid, "status must be active or archived.").WithParam("status")
			}
		}
		row, err := q.UpdateDiscount(ctx, gen.UpdateDiscountParams{
			MerchantID:                mid.UUID(),
			ID:                        id.UUID(),
			Name:                      name,
			MaxRedemptions:            maxRedemptions,
			MaxRedemptionsPerCustomer: maxPerCustomer,
			RedeemBy:                  redeemBy,
			Status:                    status,
			ArchivedAt:                archivedAt,
			Now:                       now,
		})
		if err != nil {
			return err
		}
		updated = row
		return nil
	})
	if err != nil {
		return nil, err
	}
	q := s.db.Gen(ctx)
	counts, err := discountRedeemedCounts(ctx, q, mid.UUID(), []uuid.UUID{updated.ID})
	if err != nil {
		return nil, err
	}
	return s.projectDiscount(ctx, q, updated, counts[updated.ID])
}

// CreateDiscountCode registers a customer-facing promo code pointing to an
// active discount.
func (s *Service) CreateDiscountCode(ctx context.Context, p billing.CreateDiscountCodeParams) (*billing.DiscountCode, error) {
	mid, err := merchant.Require(ctx)
	if err != nil {
		return nil, err
	}
	if field := cardguard.PANField(p); field != "" {
		return nil, apperr.New(http.StatusBadRequest, billing.CodeDiscountInvalid, "A card number is not allowed in discount code fields.").WithParam(field)
	}
	if p.DiscountID.IsZero() {
		return nil, ErrNotFound
	}
	code := strings.TrimSpace(p.Code)
	if len(code) < 1 || len(code) > maxCodeBytes || !codePattern.MatchString(code) {
		return nil, apperr.New(http.StatusBadRequest, billing.CodeDiscountInvalid, "code must be 1 to 64 ASCII letters, digits, underscores or hyphens.").WithParam("code")
	}
	maxRedemptions, maxPerCustomer, err := validateCaps(p.MaxRedemptions, p.MaxRedemptionsPerCustomer)
	if err != nil {
		return nil, err
	}
	var expiresAt *time.Time
	if p.ExpiresAt != nil {
		t := p.ExpiresAt.UTC().Truncate(time.Microsecond)
		expiresAt = &t
	}
	var customerID *uuid.UUID
	if p.CustomerID != nil {
		if p.CustomerID.IsZero() {
			return nil, apperr.New(http.StatusBadRequest, billing.CodeDiscountInvalid, "customer_id must not be zero.").WithParam("customer_id")
		}
		u := p.CustomerID.UUID()
		customerID = &u
	}

	var created gen.BillingDiscountCode
	err = s.db.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		q := s.db.NewWithPgxTx(tx).Gen(ctx)
		discount, err := q.GetDiscount(ctx, gen.GetDiscountParams{MerchantID: mid.UUID(), ID: p.DiscountID.UUID()})
		if db.IsNotFound(err) {
			return ErrNotFound
		}
		if err != nil {
			return err
		}
		if discount.Status != string(billing.DiscountStatusActive) {
			return apperr.New(http.StatusBadRequest, billing.CodeDiscountInvalid, "Cannot create a promo code for an archived discount.").WithParam("discount_id")
		}
		if customerID != nil {
			if err := db.EnsureCustomerRowQ(ctx, q, mid.UUID(), *customerID); err != nil {
				return err
			}
		}
		now := s.now()
		row, err := q.CreateDiscountCode(ctx, gen.CreateDiscountCodeParams{
			MerchantID:                mid.UUID(),
			ID:                        uuidutil.NewV7(),
			DiscountID:                discount.ID,
			Code:                      code,
			CustomerID:                customerID,
			MaxRedemptions:            maxRedemptions,
			MaxRedemptionsPerCustomer: maxPerCustomer,
			ExpiresAt:                 expiresAt,
			Now:                       now,
		})
		if err != nil {
			if constraint, ok := db.UniqueViolation(err); ok && constraint == "discount_codes_merchant_code_key" {
				return ErrCodeAlreadyExists
			}
			return err
		}
		created = row
		return nil
	})
	if err != nil {
		return nil, err
	}
	return formatDiscountCode(created, 0), nil
}

// GetDiscountCode reads one promo code by ID.
func (s *Service) GetDiscountCode(ctx context.Context, id billing.DiscountCodeID) (*billing.DiscountCode, error) {
	mid, err := merchant.Require(ctx)
	if err != nil {
		return nil, err
	}
	if id.IsZero() {
		return nil, ErrCodeNotFound
	}
	q := s.db.Gen(ctx)
	row, err := q.GetDiscountCode(ctx, gen.GetDiscountCodeParams{MerchantID: mid.UUID(), ID: id.UUID()})
	if db.IsNotFound(err) {
		return nil, ErrCodeNotFound
	}
	if err != nil {
		return nil, err
	}
	counts, err := codeRedeemedCounts(ctx, q, mid.UUID(), []uuid.UUID{row.ID})
	if err != nil {
		return nil, err
	}
	return formatDiscountCode(row, counts[row.ID]), nil
}

// ListDiscountCodes lists promo codes newest first with optional filters.
func (s *Service) ListDiscountCodes(ctx context.Context, p billing.DiscountCodeListParams) (billing.ListPage[billing.DiscountCode], error) {
	var page billing.ListPage[billing.DiscountCode]
	mid, err := merchant.Require(ctx)
	if err != nil {
		return page, err
	}
	var discountID *uuid.UUID
	if !p.DiscountID.IsZero() {
		u := p.DiscountID.UUID()
		discountID = &u
	}
	var status *string
	switch p.Status {
	case "":
	case billing.DiscountCodeStatusActive, billing.DiscountCodeStatusInactive:
		v := string(p.Status)
		status = &v
	default:
		return page, apperr.Invalidf("status must be active or inactive").WithParam("status")
	}
	var code *string
	if trimmed := strings.TrimSpace(p.Code); trimmed != "" {
		code = &trimmed
	}
	limit, err := pagination.Limit(p.PageRequest)
	if err != nil {
		return page, err
	}
	at, after, err := pagination.After(p.Cursor)
	if err != nil {
		return page, err
	}
	q := s.db.Gen(ctx)
	rows, err := q.ListDiscountCodes(ctx, gen.ListDiscountCodesParams{
		MerchantID:     mid.UUID(),
		DiscountID:     discountID,
		Status:         status,
		Code:           code,
		AfterCreatedAt: at,
		AfterID:        after,
		RowLimit:       pagination.Fetch(limit),
	})
	if err != nil {
		return page, err
	}
	cut := pagination.Cut(rows, limit, func(r gen.BillingDiscountCode) any {
		return pagination.TimeID{At: r.CreatedAt, ID: r.ID}
	})
	if len(cut.Items) == 0 {
		return page, nil
	}
	ids := make([]uuid.UUID, 0, len(cut.Items))
	for _, r := range cut.Items {
		ids = append(ids, r.ID)
	}
	counts, err := codeRedeemedCounts(ctx, q, mid.UUID(), ids)
	if err != nil {
		return page, err
	}
	page.HasMore = cut.HasMore
	page.Next = cut.Next
	page.Items = make([]billing.DiscountCode, 0, len(cut.Items))
	for _, r := range cut.Items {
		page.Items = append(page.Items, *formatDiscountCode(r, counts[r.ID]))
	}
	return page, nil
}

// UpdateDiscountCode updates mutable fields on a promo code.
func (s *Service) UpdateDiscountCode(ctx context.Context, id billing.DiscountCodeID, p billing.UpdateDiscountCodeParams) (*billing.DiscountCode, error) {
	mid, err := merchant.Require(ctx)
	if err != nil {
		return nil, err
	}
	if id.IsZero() {
		return nil, ErrCodeNotFound
	}
	var updated gen.BillingDiscountCode
	err = s.db.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		q := s.db.NewWithPgxTx(tx).Gen(ctx)
		cur, err := q.LockDiscountCode(ctx, gen.LockDiscountCodeParams{MerchantID: mid.UUID(), ID: id.UUID()})
		if db.IsNotFound(err) {
			return ErrCodeNotFound
		}
		if err != nil {
			return err
		}
		status := cur.Status
		if p.Status != "" {
			switch p.Status {
			case billing.DiscountCodeStatusActive, billing.DiscountCodeStatusInactive:
				status = string(p.Status)
			default:
				return apperr.New(http.StatusBadRequest, billing.CodeDiscountInvalid, "status must be active or inactive.").WithParam("status")
			}
		}
		maxRedemptions := cur.MaxRedemptions
		if p.MaxRedemptions != nil {
			v, err := validateCap(p.MaxRedemptions, "max_redemptions")
			if err != nil {
				return err
			}
			maxRedemptions = v
		}
		maxPerCustomer := cur.MaxRedemptionsPerCustomer
		if p.MaxRedemptionsPerCustomer != nil {
			v, err := validateCap(p.MaxRedemptionsPerCustomer, "max_redemptions_per_customer")
			if err != nil {
				return err
			}
			maxPerCustomer = v
		}
		if maxRedemptions != nil && maxPerCustomer != nil && *maxPerCustomer > *maxRedemptions {
			return apperr.New(http.StatusBadRequest, billing.CodeDiscountInvalid, "max_redemptions_per_customer cannot exceed max_redemptions.").WithParam("max_redemptions_per_customer")
		}
		expiresAt := cur.ExpiresAt
		if p.ExpiresAt != nil {
			t := p.ExpiresAt.UTC().Truncate(time.Microsecond)
			expiresAt = &t
		}
		row, err := q.UpdateDiscountCode(ctx, gen.UpdateDiscountCodeParams{
			MerchantID:                mid.UUID(),
			ID:                        id.UUID(),
			Status:                    status,
			MaxRedemptions:            maxRedemptions,
			MaxRedemptionsPerCustomer: maxPerCustomer,
			ExpiresAt:                 expiresAt,
			Now:                       s.now(),
		})
		if err != nil {
			return err
		}
		updated = row
		return nil
	})
	if err != nil {
		return nil, err
	}
	q := s.db.Gen(ctx)
	counts, err := codeRedeemedCounts(ctx, q, mid.UUID(), []uuid.UUID{updated.ID})
	if err != nil {
		return nil, err
	}
	return formatDiscountCode(updated, counts[updated.ID]), nil
}

// PriceCandidate describes one quoted checkout line for discount evaluation.
type PriceCandidate struct {
	ProductID     uuid.UUID
	PriceID       uuid.UUID
	Amount        int64
	Recurring     bool
	ProviderOwned bool
	Credit        bool
	Shippable     bool
}

// Applied is a validated discount + optional code + optional customer
// attachment + computed line allocation ready for preview or atomic checkout
// reservation.
type Applied struct {
	Discount           gen.BillingDiscount
	Code               *gen.BillingDiscountCode
	CustomerDiscountID *uuid.UUID
	Allocation         Allocation
	Snapshot           models.DiscountSnapshot
}

// lockDiscountForRead acquires FOR SHARE on an uncapped discount (so concurrent
// checkouts and claims do not block one another while still serializing with
// UpdateDiscount's FOR UPDATE) and FOR UPDATE when max_redemptions is set.
func lockDiscountForRead(ctx context.Context, q *gen.Queries, merchantID, discountID uuid.UUID) (gen.BillingDiscount, error) {
	row, err := q.ShareLockUncappedDiscount(ctx, gen.ShareLockUncappedDiscountParams{
		MerchantID: merchantID,
		ID:         discountID,
	})
	if db.IsNotFound(err) {
		return q.LockDiscount(ctx, gen.LockDiscountParams{MerchantID: merchantID, ID: discountID})
	}
	return row, err
}

// lockDiscountCodeForRead acquires FOR SHARE on an uncapped discount code and
// FOR UPDATE when max_redemptions is set, skipping the initial share-lock probe
// when the caller's hint already shows a global cap.
func lockDiscountCodeForRead(ctx context.Context, q *gen.Queries, merchantID uuid.UUID, hint gen.BillingDiscountCode) (gen.BillingDiscountCode, error) {
	if hint.MaxRedemptions != nil {
		return q.LockDiscountCode(ctx, gen.LockDiscountCodeParams{MerchantID: merchantID, ID: hint.ID})
	}
	return lockDiscountCodeByIDForRead(ctx, q, merchantID, hint.ID)
}

// lockDiscountCodeByIDForRead acquires FOR SHARE on an uncapped discount code
// and FOR UPDATE when max_redemptions is set.
func lockDiscountCodeByIDForRead(ctx context.Context, q *gen.Queries, merchantID, codeID uuid.UUID) (gen.BillingDiscountCode, error) {
	row, err := q.ShareLockUncappedDiscountCode(ctx, gen.ShareLockUncappedDiscountCodeParams{
		MerchantID: merchantID,
		ID:         codeID,
	})
	if db.IsNotFound(err) {
		return q.LockDiscountCode(ctx, gen.LockDiscountCodeParams{MerchantID: merchantID, ID: codeID})
	}
	return row, err
}

// ValidateAndPrice validates a promo code against a customer and set of priced
// lines. When lock is true (caller holds LockCustomerForSpend for customerID),
// locks are acquired in deterministic order (discounts before discount_codes):
// FOR UPDATE for globally capped rows (max_redemptions IS NOT NULL) and FOR
// SHARE for uncapped rows so concurrent checkouts do not serialize on uncapped
// discounts while still serializing with admin updates. Per-customer caps and
// first_time_only serialize under the caller's customer spend lock.
func ValidateAndPrice(ctx context.Context, q *gen.Queries, merchantID, customerID uuid.UUID, rawCode, currency string, lines []PriceCandidate, now time.Time, lock bool) (*Applied, error) {
	trimmed := strings.TrimSpace(rawCode)
	if trimmed == "" {
		return nil, nil
	}
	if len(trimmed) > maxCodeBytes || !codePattern.MatchString(trimmed) {
		return nil, ErrCodeNotFound
	}
	codeRow, err := q.GetDiscountCodeByNormalized(ctx, gen.GetDiscountCodeByNormalizedParams{
		MerchantID: merchantID,
		Code:       trimmed,
	})
	if db.IsNotFound(err) {
		return nil, ErrCodeNotFound
	}
	if err != nil {
		return nil, err
	}

	var discountRow gen.BillingDiscount
	if lock {
		// Deterministic lock ordering: discounts before discount_codes.
		discountRow, err = lockDiscountForRead(ctx, q, merchantID, codeRow.DiscountID)
		if err != nil {
			return nil, err
		}
		codeRow, err = lockDiscountCodeForRead(ctx, q, merchantID, codeRow)
		if err != nil {
			return nil, err
		}
	} else {
		discountRow, err = q.GetDiscount(ctx, gen.GetDiscountParams{MerchantID: merchantID, ID: codeRow.DiscountID})
		if err != nil {
			return nil, err
		}
	}

	return validateDiscountForPurchase(ctx, q, merchantID, customerID, discountRow, &codeRow, currency, lines, now)
}

func validateDiscountForPurchase(ctx context.Context, q *gen.Queries, merchantID, customerID uuid.UUID, discountRow gen.BillingDiscount, codeRow *gen.BillingDiscountCode, currency string, lines []PriceCandidate, now time.Time) (*Applied, error) {
	if discountRow.Status != string(billing.DiscountStatusActive) {
		return nil, apperr.New(http.StatusBadRequest, billing.CodeDiscountInvalid, "Discount is archived.").WithParam("discount_code")
	}
	if codeRow != nil {
		if codeRow.Status != string(billing.DiscountCodeStatusActive) {
			return nil, apperr.New(http.StatusBadRequest, billing.CodeDiscountInvalid, "Discount code is inactive.").WithParam("discount_code")
		}
		if codeRow.ExpiresAt != nil && !codeRow.ExpiresAt.After(now) {
			return nil, apperr.New(http.StatusBadRequest, billing.CodeDiscountExpired, "Discount code has expired.").WithParam("discount_code")
		}
		if codeRow.CustomerID != nil && *codeRow.CustomerID != customerID {
			return nil, apperr.New(http.StatusBadRequest, billing.CodeDiscountNotApplicable, "Discount code is restricted to another customer.").WithParam("discount_code")
		}
	}
	if discountRow.RedeemBy != nil && !discountRow.RedeemBy.After(now) {
		return nil, apperr.New(http.StatusBadRequest, billing.CodeDiscountExpired, "Discount has expired.").WithParam("discount_code")
	}
	if discountRow.FirstTimeOnly && customerID != uuid.Nil {
		hasPrior, err := q.CustomerHasPriorPaidPurchase(ctx, gen.CustomerHasPriorPaidPurchaseParams{
			MerchantID: merchantID,
			CustomerID: customerID,
		})
		if err != nil {
			return nil, err
		}
		if hasPrior {
			return nil, apperr.New(http.StatusBadRequest, billing.CodeDiscountNotApplicable, "Discount is limited to first-time customers.").WithParam("discount_code")
		}
	}

	targets := make([]LineTarget, len(lines))
	var subtotal int64
	for i, l := range lines {
		targets[i] = LineTarget{ProductID: l.ProductID, PriceID: l.PriceID, Amount: l.Amount}
		subtotal += l.Amount
	}

	if discountRow.MinSubtotalCurrency != nil && !strings.EqualFold(*discountRow.MinSubtotalCurrency, currency) {
		return nil, apperr.New(http.StatusBadRequest, billing.CodeDiscountNotApplicable, "Discount minimum subtotal currency does not match checkout currency.").WithParam("discount_code")
	}
	if discountRow.MinSubtotal != nil && subtotal < *discountRow.MinSubtotal {
		return nil, apperr.New(http.StatusBadRequest, billing.CodeDiscountNotApplicable, "Checkout subtotal does not meet the discount minimum.").WithParam("discount_code")
	}

	terms := Terms{
		Kind:                billing.DiscountKind(discountRow.Kind),
		Amount:              discountRow.Amount,
		Currency:            discountRow.Currency,
		AppliesToProductIDs: discountRow.AppliesToProductIds,
		AppliesToPriceIDs:   discountRow.AppliesToPriceIds,
	}
	if discountRow.PercentBps != nil {
		bps := int(*discountRow.PercentBps)
		terms.PercentBps = &bps
	}
	alloc, err := Allocate(currency, targets, terms)
	if err != nil {
		return nil, err
	}

	if terms.Kind == billing.DiscountKindFreeShipping {
		hasEligibleShippable := false
		for i, l := range lines {
			if alloc.Eligible[i] && l.Shippable {
				hasEligibleShippable = true
				break
			}
		}
		if !hasEligibleShippable {
			return nil, apperr.New(http.StatusBadRequest, billing.CodeDiscountNotApplicable, "Free shipping discounts require at least one shippable item.").WithParam("discount_code")
		}
	}

	eligibleRecurring := 0
	for i, l := range lines {
		if !alloc.Eligible[i] {
			continue
		}
		if l.Recurring {
			eligibleRecurring++
			if l.ProviderOwned {
				return nil, apperr.New(http.StatusBadRequest, billing.CodeDiscountNotApplicable, "Discounts are not supported on provider-owned recurring subscriptions; use an engine-owned recurring price.").WithParam("discount_code")
			}
		}
	}
	if billing.DiscountKind(discountRow.Kind) == billing.DiscountKindFixed &&
		discountRow.Duration != string(billing.DiscountDurationOnce) &&
		eligibleRecurring > 1 {
		return nil, apperr.New(http.StatusBadRequest, billing.CodeDiscountNotApplicable, "Fixed repeating or forever discounts cannot be applied to a checkout with multiple eligible recurring subscriptions.").WithParam("discount_code")
	}
	for i, l := range lines {
		if alloc.Total == 0 || (alloc.LineDiscounts[i] > 0 && l.Amount-alloc.LineDiscounts[i] == 0) {
			if l.Recurring {
				return nil, apperr.New(http.StatusBadRequest, billing.CodeDiscountNotApplicable, "A 100% discount cannot be applied to a recurring subscription checkout.").WithParam("discount_code")
			}
			if l.Credit {
				return nil, apperr.New(http.StatusBadRequest, billing.CodeDiscountNotApplicable, "A 100% discount cannot be applied to a credit purchase.").WithParam("discount_code")
			}
		}
	}

	var codeIDPtr *uuid.UUID
	if codeRow != nil {
		id := codeRow.ID
		codeIDPtr = &id
	}
	live, err := q.CountLiveDiscountRedemptions(ctx, gen.CountLiveDiscountRedemptionsParams{
		MerchantID:     merchantID,
		DiscountID:     discountRow.ID,
		DiscountCodeID: codeIDPtr,
		CustomerID:     customerID,
	})
	if err != nil {
		return nil, err
	}
	if discountRow.FirstTimeOnly && customerID != uuid.Nil && live.DiscountCustomer >= 1 {
		return nil, apperr.New(http.StatusBadRequest, billing.CodeDiscountNotApplicable, "Discount is limited to first-time customers.").WithParam("discount_code")
	}
	if discountRow.MaxRedemptions != nil && live.DiscountGlobal >= int64(*discountRow.MaxRedemptions) {
		return nil, apperr.New(http.StatusConflict, billing.CodeDiscountExhausted, "Discount redemption limit has been reached.").WithParam("discount_code")
	}
	if discountRow.MaxRedemptionsPerCustomer != nil && live.DiscountCustomer >= int64(*discountRow.MaxRedemptionsPerCustomer) {
		return nil, apperr.New(http.StatusConflict, billing.CodeDiscountExhausted, "Customer redemption limit for this discount has been reached.").WithParam("discount_code")
	}
	if codeRow != nil {
		if codeRow.MaxRedemptions != nil && live.CodeGlobal >= int64(*codeRow.MaxRedemptions) {
			return nil, apperr.New(http.StatusConflict, billing.CodeDiscountExhausted, "Discount code redemption limit has been reached.").WithParam("discount_code")
		}
		if codeRow.MaxRedemptionsPerCustomer != nil && live.CodeCustomer >= int64(*codeRow.MaxRedemptionsPerCustomer) {
			return nil, apperr.New(http.StatusConflict, billing.CodeDiscountExhausted, "Customer redemption limit for this discount code has been reached.").WithParam("discount_code")
		}
	}

	var codeCopy *gen.BillingDiscountCode
	if codeRow != nil {
		c := *codeRow
		codeCopy = &c
	}
	return &Applied{
		Discount:   discountRow,
		Code:       codeCopy,
		Allocation: alloc,
		Snapshot:   SnapshotFromRows(discountRow, codeCopy),
	}, nil
}

// Reserve inserts a 'reserved' discount redemption for a newly frozen checkout
// session inside the caller's transaction, and atomically binds any
// customer-attached discount to the session.
func Reserve(ctx context.Context, q *gen.Queries, merchantID, checkoutSessionID, customerID uuid.UUID, currency string, applied *Applied, now time.Time) error {
	if applied == nil {
		return nil
	}
	var codeID *uuid.UUID
	if applied.Code != nil {
		id := applied.Code.ID
		codeID = &id
	}
	_, err := q.ReserveDiscountRedemption(ctx, gen.ReserveDiscountRedemptionParams{
		MerchantID:        merchantID,
		ID:                uuidutil.NewV7(),
		DiscountID:        applied.Discount.ID,
		DiscountCodeID:    codeID,
		CustomerID:        customerID,
		CheckoutSessionID: checkoutSessionID,
		Currency:          currency,
		DiscountAmount:    applied.Allocation.DiscountAmount,
		Now:               now,
	})
	if err != nil {
		return err
	}
	if applied.CustomerDiscountID != nil {
		n, err := q.ReserveCustomerDiscountForCheckout(ctx, gen.ReserveCustomerDiscountForCheckoutParams{
			MerchantID:        merchantID,
			ID:                *applied.CustomerDiscountID,
			CustomerID:        customerID,
			CheckoutSessionID: checkoutSessionID,
			Now:               now,
		})
		if err != nil {
			return err
		}
		if n != 1 {
			return ErrCustomerDiscountRaced
		}
	}
	return nil
}

// ReleaseForCheckout releases any reserved redemption and customer-attached
// discount held by a checkout session. Redeemed records are terminal and
// unaffected.
func ReleaseForCheckout(ctx context.Context, q *gen.Queries, merchantID, checkoutSessionID uuid.UUID, reason ReleaseReason, now time.Time) error {
	if _, err := q.ReleaseCheckoutDiscountRedemption(ctx, gen.ReleaseCheckoutDiscountRedemptionParams{
		MerchantID:        merchantID,
		CheckoutSessionID: checkoutSessionID,
		ReleaseReason:     string(reason),
		Now:               now,
	}); err != nil {
		return err
	}
	_, err := q.ReleaseCheckoutCustomerDiscount(ctx, gen.ReleaseCheckoutCustomerDiscountParams{
		MerchantID:        merchantID,
		CheckoutSessionID: checkoutSessionID,
		Now:               now,
	})
	return err
}

// ReleaseForInvoice releases any reserved redemption held by a voided invoice.
func ReleaseForInvoice(ctx context.Context, q *gen.Queries, merchantID, invoiceID uuid.UUID, reason ReleaseReason, now time.Time) error {
	_, err := q.ReleaseInvoiceDiscountRedemption(ctx, gen.ReleaseInvoiceDiscountRedemptionParams{
		MerchantID:    merchantID,
		InvoiceID:     invoiceID,
		ReleaseReason: string(reason),
		Now:           now,
	})
	return err
}

// RedeemForCheckout transitions a checkout's reserved redemption (and any
// bound customer-attached discount) to terminal 'redeemed' status with its
// invoice (and optional subscription) attached. If a late payment settled an
// expired checkout whose reservation was previously released, a fresh terminal
// 'redeemed' row is recorded.
func RedeemForCheckout(ctx context.Context, q *gen.Queries, row gen.BillingCheckoutSession, invoiceID uuid.UUID, subscriptionID *uuid.UUID, now time.Time) error {
	if row.DiscountID == nil {
		return nil
	}
	n, err := q.RedeemCheckoutDiscountRedemption(ctx, gen.RedeemCheckoutDiscountRedemptionParams{
		MerchantID:        row.MerchantID,
		CheckoutSessionID: row.ID,
		InvoiceID:         invoiceID,
		SubscriptionID:    subscriptionID,
		Now:               now,
	})
	if err != nil {
		return err
	}
	if n == 0 {
		if row.CustomerID == nil {
			return fmt.Errorf("discounts: checkout session %s has no customer_id at redemption", row.ID)
		}
		if err := q.InsertRedeemedCheckoutDiscountRedemption(ctx, gen.InsertRedeemedCheckoutDiscountRedemptionParams{
			MerchantID:        row.MerchantID,
			ID:                uuidutil.NewV7(),
			DiscountID:        *row.DiscountID,
			DiscountCodeID:    row.DiscountCodeID,
			CustomerID:        *row.CustomerID,
			CheckoutSessionID: row.ID,
			InvoiceID:         invoiceID,
			SubscriptionID:    subscriptionID,
			Currency:          models.DerefStr(row.Currency),
			DiscountAmount:    models.DerefInt64(row.DiscountAmount),
			Now:               now,
		}); err != nil {
			return err
		}
	}
	cn, err := q.RedeemCheckoutCustomerDiscount(ctx, gen.RedeemCheckoutCustomerDiscountParams{
		MerchantID:        row.MerchantID,
		CheckoutSessionID: row.ID,
		InvoiceID:         invoiceID,
		Now:               now,
	})
	if err != nil {
		return err
	}
	if cn == 0 && row.CustomerID != nil {
		_, err = q.RedeemUnpinnedCheckoutCustomerDiscount(ctx, gen.RedeemUnpinnedCheckoutCustomerDiscountParams{
			MerchantID:        row.MerchantID,
			CustomerID:        *row.CustomerID,
			DiscountID:        *row.DiscountID,
			DiscountCodeID:    row.DiscountCodeID,
			CheckoutSessionID: row.ID,
			InvoiceID:         invoiceID,
			Now:               now,
		})
	}
	return err
}

// AttachSubscriptionDiscount freezes a repeating or forever discount onto a
// newly created engine-owned subscription. The initial checkout counts as cycle
// 1, so repeating discounts with duration_cycles == 1 are recorded exhausted
// immediately.
func AttachSubscriptionDiscount(ctx context.Context, q *gen.Queries, merchantID, subscriptionID uuid.UUID, invoice gen.BillingInvoice, now time.Time) error {
	if invoice.DiscountID == nil || len(invoice.DiscountSnapshot) == 0 {
		return nil
	}
	var snap models.DiscountSnapshot
	if err := json.Unmarshal(invoice.DiscountSnapshot, &snap); err != nil {
		return fmt.Errorf("decode invoice discount snapshot: %w", err)
	}
	if snap.Duration != string(billing.DiscountDurationRepeating) && snap.Duration != string(billing.DiscountDurationForever) {
		return nil
	}
	var percentBps *int32
	if snap.PercentBps != nil {
		v, err := safecast.Convert[int32](*snap.PercentBps)
		if err != nil {
			return fmt.Errorf("convert discount percent_bps: %w", err)
		}
		percentBps = &v
	}
	var durationCycles *int32
	if snap.DurationCycles != nil {
		v, err := safecast.Convert[int32](*snap.DurationCycles)
		if err != nil {
			return fmt.Errorf("convert discount duration_cycles: %w", err)
		}
		durationCycles = &v
	}
	status := string(billing.SubscriptionDiscountActive)
	var exhaustedAt *time.Time
	if snap.Duration == string(billing.DiscountDurationRepeating) && durationCycles != nil && *durationCycles <= 1 {
		status = string(billing.SubscriptionDiscountExhausted)
		t := now
		exhaustedAt = &t
	}
	_, err := q.CreateSubscriptionDiscount(ctx, gen.CreateSubscriptionDiscountParams{
		MerchantID:     merchantID,
		ID:             uuidutil.NewV7(),
		SubscriptionID: subscriptionID,
		DiscountID:     *invoice.DiscountID,
		DiscountCodeID: invoice.DiscountCodeID,
		Name:           snap.Name,
		Kind:           snap.Kind,
		PercentBps:     percentBps,
		Amount:         snap.Amount,
		Currency:       snap.Currency,
		Duration:       snap.Duration,
		DurationCycles: durationCycles,
		CyclesApplied:  1,
		Status:         status,
		ExhaustedAt:    exhaustedAt,
		Now:            now,
	})
	return err
}

// AdvanceSubscriptionDiscountCycle increments cycles_applied on an active
// subscription discount when a discounted renewal invoice settles, marking it
// exhausted once cycles_applied reaches duration_cycles.
func AdvanceSubscriptionDiscountCycle(ctx context.Context, q *gen.Queries, merchantID, subscriptionID, discountID uuid.UUID, now time.Time) error {
	_, err := q.AdvanceSubscriptionDiscountCycle(ctx, gen.AdvanceSubscriptionDiscountCycleParams{
		MerchantID:     merchantID,
		SubscriptionID: subscriptionID,
		DiscountID:     discountID,
		Now:            now,
	})
	return err
}

// SnapshotFromRows builds the native-unit stored snapshot from discount and
// optional discount code rows.
func SnapshotFromRows(d gen.BillingDiscount, code *gen.BillingDiscountCode) models.DiscountSnapshot {
	snap := models.DiscountSnapshot{
		DiscountID: d.ID,
		Name:       d.Name,
		Kind:       d.Kind,
		Amount:     d.Amount,
		Currency:   d.Currency,
		Duration:   d.Duration,
	}
	if d.PercentBps != nil {
		v := int(*d.PercentBps)
		snap.PercentBps = &v
	}
	if d.DurationCycles != nil {
		v := int(*d.DurationCycles)
		snap.DurationCycles = &v
	}
	if code != nil {
		id := code.ID
		c := code.Code
		snap.DiscountCodeID = &id
		snap.Code = &c
	}
	return snap
}

// SnapshotFromSubscriptionDiscount builds a native-unit snapshot for a renewal
// invoice from a frozen subscription_discounts row.
func SnapshotFromSubscriptionDiscount(sd gen.BillingSubscriptionDiscount, code *string) models.DiscountSnapshot {
	snap := models.DiscountSnapshot{
		DiscountID:     sd.DiscountID,
		DiscountCodeID: sd.DiscountCodeID,
		Code:           code,
		Name:           sd.Name,
		Kind:           sd.Kind,
		Amount:         sd.Amount,
		Currency:       sd.Currency,
		Duration:       sd.Duration,
	}
	if sd.PercentBps != nil {
		v := int(*sd.PercentBps)
		snap.PercentBps = &v
	}
	if sd.DurationCycles != nil {
		v := int(*sd.DurationCycles)
		snap.DurationCycles = &v
	}
	return snap
}

// SnapshotForIDs loads a checkout session's discount and optional code rows and
// returns its native-unit DiscountSnapshot.
func SnapshotForIDs(ctx context.Context, q *gen.Queries, merchantID uuid.UUID, discountID, codeID *uuid.UUID) (*models.DiscountSnapshot, error) {
	if discountID == nil {
		return nil, nil
	}
	d, err := q.GetDiscount(ctx, gen.GetDiscountParams{MerchantID: merchantID, ID: *discountID})
	if err != nil {
		return nil, err
	}
	var c *gen.BillingDiscountCode
	if codeID != nil {
		row, err := q.GetDiscountCode(ctx, gen.GetDiscountCodeParams{MerchantID: merchantID, ID: *codeID})
		if err != nil {
			return nil, err
		}
		c = &row
	}
	snap := SnapshotFromRows(d, c)
	return &snap, nil
}

// SnapshotsForCheckouts batch-loads snapshots for a page of checkout sessions.
func SnapshotsForCheckouts(ctx context.Context, q *gen.Queries, merchantID uuid.UUID, rows []gen.BillingCheckoutSession) (map[uuid.UUID]*models.DiscountSnapshot, error) {
	out := make(map[uuid.UUID]*models.DiscountSnapshot)
	var discountIDs, codeIDs []uuid.UUID
	for _, r := range rows {
		if r.DiscountID != nil {
			discountIDs = append(discountIDs, *r.DiscountID)
		}
		if r.DiscountCodeID != nil {
			codeIDs = append(codeIDs, *r.DiscountCodeID)
		}
	}
	if len(discountIDs) == 0 {
		return out, nil
	}
	dRows, err := q.ListDiscountsByIDs(ctx, gen.ListDiscountsByIDsParams{MerchantID: merchantID, Ids: discountIDs})
	if err != nil {
		return nil, err
	}
	byDiscount := make(map[uuid.UUID]gen.BillingDiscount, len(dRows))
	for _, d := range dRows {
		byDiscount[d.ID] = d
	}
	byCode := make(map[uuid.UUID]gen.BillingDiscountCode, len(codeIDs))
	if len(codeIDs) > 0 {
		cRows, err := q.ListDiscountCodesByIDs(ctx, gen.ListDiscountCodesByIDsParams{MerchantID: merchantID, Ids: codeIDs})
		if err != nil {
			return nil, err
		}
		for _, c := range cRows {
			byCode[c.ID] = c
		}
	}
	for _, r := range rows {
		if r.DiscountID == nil {
			continue
		}
		d, ok := byDiscount[*r.DiscountID]
		if !ok {
			continue
		}
		var codePtr *gen.BillingDiscountCode
		if r.DiscountCodeID != nil {
			if c, ok := byCode[*r.DiscountCodeID]; ok {
				codePtr = &c
			}
		}
		snap := SnapshotFromRows(d, codePtr)
		out[r.ID] = &snap
	}
	return out, nil
}

func validateDiscountName(raw string) (string, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" || len(trimmed) > maxDiscountNameBytes || strings.ContainsRune(trimmed, 0) || !utf8.ValidString(trimmed) {
		return "", apperr.New(http.StatusBadRequest, billing.CodeDiscountInvalid, "Name must be 1 to 200 valid UTF-8 bytes without NUL characters.").WithParam("name")
	}
	return trimmed, nil
}

func validateCap(v *int, param string) (*int32, error) {
	if v == nil {
		return nil, nil
	}
	if *v <= 0 || *v > math.MaxInt32 {
		return nil, apperr.New(http.StatusBadRequest, billing.CodeDiscountInvalid, fmt.Sprintf("%s must be between 1 and %d.", param, math.MaxInt32)).WithParam(param)
	}
	out := int32(*v)
	return &out, nil
}

func validateCaps(maxGlobal, maxPerCustomer *int) (*int32, *int32, error) {
	g, err := validateCap(maxGlobal, "max_redemptions")
	if err != nil {
		return nil, nil, err
	}
	c, err := validateCap(maxPerCustomer, "max_redemptions_per_customer")
	if err != nil {
		return nil, nil, err
	}
	if g != nil && c != nil && *c > *g {
		return nil, nil, apperr.New(http.StatusBadRequest, billing.CodeDiscountInvalid, "max_redemptions_per_customer cannot exceed max_redemptions.").WithParam("max_redemptions_per_customer")
	}
	return g, c, nil
}

func discountRedeemedCounts(ctx context.Context, q *gen.Queries, merchantID uuid.UUID, ids []uuid.UUID) (map[uuid.UUID]int, error) {
	out := make(map[uuid.UUID]int, len(ids))
	if len(ids) == 0 {
		return out, nil
	}
	rows, err := q.CountDiscountRedeemedByIDs(ctx, gen.CountDiscountRedeemedByIDsParams{MerchantID: merchantID, DiscountIds: ids})
	if err != nil {
		return nil, err
	}
	for _, r := range rows {
		out[r.DiscountID] = int(r.RedeemedCount)
	}
	return out, nil
}

func codeRedeemedCounts(ctx context.Context, q *gen.Queries, merchantID uuid.UUID, ids []uuid.UUID) (map[uuid.UUID]int, error) {
	out := make(map[uuid.UUID]int, len(ids))
	if len(ids) == 0 {
		return out, nil
	}
	rows, err := q.CountDiscountCodeRedeemedByIDs(ctx, gen.CountDiscountCodeRedeemedByIDsParams{MerchantID: merchantID, CodeIds: ids})
	if err != nil {
		return nil, err
	}
	for _, r := range rows {
		out[r.DiscountCodeID] = int(r.RedeemedCount)
	}
	return out, nil
}

func (s *Service) projectDiscount(ctx context.Context, q *gen.Queries, r gen.BillingDiscount, redeemed int) (*billing.Discount, error) {
	refs, err := db.PriceReferences(ctx, q, r.AppliesToPriceIds)
	if err != nil {
		return nil, err
	}
	return formatDiscount(r, redeemed, refs)
}

func formatDiscount(r gen.BillingDiscount, redeemed int, refs map[uuid.UUID]billing.PriceID) (*billing.Discount, error) {
	var money moneyutil.Wire
	out := &billing.Discount{
		ID:            billing.DiscountID(r.ID),
		Name:          r.Name,
		Kind:          billing.DiscountKind(r.Kind),
		Duration:      billing.DiscountDuration(r.Duration),
		FirstTimeOnly: r.FirstTimeOnly,
		TimesRedeemed: redeemed,
		RedeemBy:      r.RedeemBy,
		Status:        billing.DiscountStatus(r.Status),
		CreatedAt:     r.CreatedAt,
		UpdatedAt:     r.UpdatedAt,
		ArchivedAt:    r.ArchivedAt,
	}
	if r.PercentBps != nil {
		v := int(*r.PercentBps)
		out.PercentBps = &v
	}
	if r.Amount != nil && r.Currency != nil {
		amt := money.Amount(*r.Amount, *r.Currency)
		cur := catalog.Currency(*r.Currency)
		out.Amount = &amt
		out.Currency = &cur
	}
	if r.DurationCycles != nil {
		v := int(*r.DurationCycles)
		out.DurationCycles = &v
	}
	if len(r.AppliesToProductIds) > 0 {
		out.AppliesToProductIDs = make([]billing.ProductID, len(r.AppliesToProductIds))
		for i, id := range r.AppliesToProductIds {
			out.AppliesToProductIDs[i] = billing.ProductID(id)
		}
	}
	if len(r.AppliesToPriceIds) > 0 {
		out.AppliesToPriceIDs = make([]billing.PriceID, 0, len(r.AppliesToPriceIds))
		for _, id := range r.AppliesToPriceIds {
			if ref, ok := refs[id]; ok {
				out.AppliesToPriceIDs = append(out.AppliesToPriceIDs, ref)
			}
		}
	}
	if r.MinSubtotal != nil && r.MinSubtotalCurrency != nil {
		amt := money.Amount(*r.MinSubtotal, *r.MinSubtotalCurrency)
		cur := catalog.Currency(*r.MinSubtotalCurrency)
		out.MinSubtotal = &amt
		out.MinSubtotalCurrency = &cur
	}
	if r.MaxRedemptions != nil {
		v := int(*r.MaxRedemptions)
		out.MaxRedemptions = &v
	}
	if r.MaxRedemptionsPerCustomer != nil {
		v := int(*r.MaxRedemptionsPerCustomer)
		out.MaxRedemptionsPerCustomer = &v
	}
	return out, money.Err
}

func formatDiscountCode(r gen.BillingDiscountCode, redeemed int) *billing.DiscountCode {
	out := &billing.DiscountCode{
		ID:            billing.DiscountCodeID(r.ID),
		DiscountID:    billing.DiscountID(r.DiscountID),
		Code:          r.Code,
		TimesRedeemed: redeemed,
		ExpiresAt:     r.ExpiresAt,
		Status:        billing.DiscountCodeStatus(r.Status),
		CreatedAt:     r.CreatedAt,
		UpdatedAt:     r.UpdatedAt,
	}
	if r.CustomerID != nil {
		cid := billing.CustomerID(*r.CustomerID)
		out.CustomerID = &cid
	}
	if r.MaxRedemptions != nil {
		v := int(*r.MaxRedemptions)
		out.MaxRedemptions = &v
	}
	if r.MaxRedemptionsPerCustomer != nil {
		v := int(*r.MaxRedemptionsPerCustomer)
		out.MaxRedemptionsPerCustomer = &v
	}
	return out
}

// ValidateDraftCode verifies a code string's syntax before storing on a draft.
func ValidateDraftCode(code string) (string, error) {
	trimmed := strings.TrimSpace(code)
	if trimmed == "" {
		return "", nil
	}
	if len(trimmed) > maxCodeBytes || !codePattern.MatchString(trimmed) {
		return "", ErrCodeNotFound
	}
	return trimmed, nil
}

// IsNotFound reports whether err is a discount or discount code not-found error.
func IsNotFound(err error) bool {
	return errors.Is(err, ErrNotFound) || errors.Is(err, ErrCodeNotFound)
}
