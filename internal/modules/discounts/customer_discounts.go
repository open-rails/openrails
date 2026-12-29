package discounts

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/cardguard"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/pagination"
	"github.com/open-rails/openrails/internal/shared/apperr"
	"github.com/open-rails/openrails/internal/shared/uuidutil"
)

// AttachCustomerDiscount attaches an active discount (or claims an offer code)
// directly onto a customer so OpenRails automatically applies it on their next
// eligible checkout. Returns (view, created, err) where created is false on an
// idempotent replay of an existing active attachment for the same discount.
func (s *Service) AttachCustomerDiscount(ctx context.Context, customerID billing.CustomerID, p billing.CreateCustomerDiscountParams) (*billing.CustomerDiscount, bool, error) {
	if customerID.IsZero() {
		return nil, false, apperr.Invalidf("customer_id is required").WithParam("customer_id")
	}
	if field := cardguard.PANField(p); field != "" {
		return nil, false, apperr.New(http.StatusBadRequest, billing.CodeDiscountInvalid, "A card number is not allowed in discount fields.").WithParam(field)
	}
	hasDiscount := !p.DiscountID.IsZero()
	trimmedCode := strings.TrimSpace(p.Code)
	hasCode := trimmedCode != ""
	if hasDiscount == hasCode {
		return nil, false, apperr.Invalidf("provide either discount_id or code, not both").WithParam("discount_id")
	}
	if hasCode {
		return s.claimCustomerDiscount(ctx, customerID, trimmedCode, p.ExpiresAt)
	}
	return s.attachByDiscountID(ctx, customerID, p.DiscountID, p.ExpiresAt)
}

// ClaimCustomerDiscount claims a campaign offer code onto the customer's
// account for automatic application on their next eligible checkout.
func (s *Service) ClaimCustomerDiscount(ctx context.Context, customerID billing.CustomerID, p billing.ClaimDiscountParams) (*billing.CustomerDiscount, bool, error) {
	if customerID.IsZero() {
		return nil, false, apperr.Invalidf("customer_id is required").WithParam("customer_id")
	}
	if field := cardguard.PANField(p); field != "" {
		return nil, false, apperr.New(http.StatusBadRequest, billing.CodeDiscountInvalid, "A card number is not allowed in discount fields.").WithParam(field)
	}
	return s.claimCustomerDiscount(ctx, customerID, strings.TrimSpace(p.Code), nil)
}

func (s *Service) attachByDiscountID(ctx context.Context, customerID billing.CustomerID, discountID billing.DiscountID, rawExpiresAt *time.Time) (*billing.CustomerDiscount, bool, error) {
	mid, err := merchant.Require(ctx)
	if err != nil {
		return nil, false, err
	}
	now := s.now()
	var expiresAt *time.Time
	if rawExpiresAt != nil {
		t := rawExpiresAt.UTC().Truncate(time.Microsecond)
		if !t.After(now) {
			return nil, false, apperr.Invalidf("expires_at must be in the future").WithParam("expires_at")
		}
		expiresAt = &t
	}

	var (
		row         gen.BillingCustomerDiscount
		discountRow gen.BillingDiscount
		created     bool
	)
	err = s.db.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		q := s.db.NewWithPgxTx(tx).Gen(ctx)
		if err := db.EnsureCustomerRowQ(ctx, q, mid.UUID(), customerID.UUID()); err != nil {
			return err
		}
		// Strict lock hierarchy: draft checkout_session -> customer -> pinned open checkout_session -> discount.
		hasDraft := false
		if _, err := q.LockCheckoutDraft(ctx, gen.LockCheckoutDraftParams{
			MerchantID: mid.UUID(),
			CustomerID: customerID.UUID(),
		}); err == nil {
			hasDraft = true
		} else if !db.IsNotFound(err) {
			return err
		}
		if _, err := q.LockCustomerForSpend(ctx, gen.LockCustomerForSpendParams{MerchantID: mid.UUID(), ID: customerID.UUID()}); err != nil {
			return err
		}
		var err error
		row, discountRow, created, err = AttachByDiscountIDTx(ctx, q, mid.UUID(), customerID.UUID(), discountID.UUID(), expiresAt, hasDraft, false, now)
		return err
	})
	if err != nil {
		return nil, false, err
	}
	view, err := s.projectCustomerDiscount(ctx, s.db.Gen(ctx), mid.UUID(), row, discountRow, now)
	return view, created, err
}

// AttachByDiscountIDTx attaches discountID onto customerID inside the caller's
// transaction. The caller must already hold LockCheckoutDraft (if hasDraft)
// followed by LockCustomerForSpend for customerID so the strict lock hierarchy
// (draft -> customer -> pinned open checkout_session -> discount) is preserved.
// When extendExistingExpiry is true and an active non-expired attachment
// already exists and is not pinned to a checkout session, its expires_at is
// extended if the requested clamped expiry is later (or nil); otherwise an
// existing active attachment is preserved unchanged.
func AttachByDiscountIDTx(ctx context.Context, q *gen.Queries, merchantID, customerID, discountID uuid.UUID, rawExpiresAt *time.Time, hasDraft, extendExistingExpiry bool, now time.Time) (gen.BillingCustomerDiscount, gen.BillingDiscount, bool, error) {
	var (
		zeroRow      gen.BillingCustomerDiscount
		zeroDiscount gen.BillingDiscount
	)
	var pinnedSession *gen.BillingCheckoutSession
	if preExisting, err := q.GetActiveCustomerDiscountByDiscount(ctx, gen.GetActiveCustomerDiscountByDiscountParams{
		MerchantID: merchantID,
		CustomerID: customerID,
		DiscountID: discountID,
	}); err == nil && preExisting.CheckoutSessionID != nil {
		cs, cerr := q.LockCheckoutSession(ctx, gen.LockCheckoutSessionParams{
			MerchantID: merchantID,
			ID:         *preExisting.CheckoutSessionID,
		})
		if cerr != nil && !db.IsNotFound(cerr) {
			return zeroRow, zeroDiscount, false, cerr
		}
		if cerr == nil {
			pinnedSession = &cs
		}
	} else if err != nil && !db.IsNotFound(err) {
		return zeroRow, zeroDiscount, false, err
	}
	d, err := lockDiscountForRead(ctx, q, merchantID, discountID)
	if db.IsNotFound(err) {
		return zeroRow, zeroDiscount, false, ErrNotFound
	}
	if err != nil {
		return zeroRow, zeroDiscount, false, err
	}
	if d.Status != string(billing.DiscountStatusActive) {
		return zeroRow, zeroDiscount, false, apperr.New(http.StatusBadRequest, billing.CodeDiscountInvalid, "Cannot attach an archived discount.").WithParam("discount_id")
	}
	if d.RedeemBy != nil && !d.RedeemBy.After(now) {
		return zeroRow, zeroDiscount, false, apperr.New(http.StatusBadRequest, billing.CodeDiscountExpired, "Discount has expired.").WithParam("discount_id")
	}
	if err := q.ExpireLapsedCustomerDiscountsForDiscount(ctx, gen.ExpireLapsedCustomerDiscountsForDiscountParams{
		MerchantID: merchantID,
		CustomerID: customerID,
		DiscountID: d.ID,
		Now:        now,
	}); err != nil {
		return zeroRow, zeroDiscount, false, err
	}
	clampedExpiry := clampExpiresAt(rawExpiresAt, d.RedeemBy)
	if existing, err := q.GetActiveCustomerDiscountByDiscount(ctx, gen.GetActiveCustomerDiscountByDiscountParams{
		MerchantID: merchantID,
		CustomerID: customerID,
		DiscountID: d.ID,
	}); err == nil {
		if effectiveCustomerDiscountStatus(existing, d.RedeemBy, now) == billing.CustomerDiscountStatusExpired {
			if existing.CheckoutSessionID != nil && pinnedSession != nil && pinnedSession.ID == *existing.CheckoutSessionID && checkoutSessionBlocksMutation(*pinnedSession, now) {
				return zeroRow, zeroDiscount, false, apperr.New(http.StatusConflict, billing.CodeResourceConflict, "An expired customer discount is reserved on an active checkout session.").WithParam("checkout_session_id")
			}
			if _, err := q.ExpireCustomerDiscountByID(ctx, gen.ExpireCustomerDiscountByIDParams{
				MerchantID: merchantID,
				CustomerID: customerID,
				ID:         existing.ID,
				Now:        now,
			}); err != nil {
				return zeroRow, zeroDiscount, false, err
			}
		} else {
			if extendExistingExpiry && existing.CheckoutSessionID == nil && existing.ExpiresAt != nil &&
				(clampedExpiry == nil || clampedExpiry.After(*existing.ExpiresAt)) {
				updated, err := q.UpdateCustomerDiscountExpiry(ctx, gen.UpdateCustomerDiscountExpiryParams{
					MerchantID: merchantID,
					CustomerID: customerID,
					ID:         existing.ID,
					ExpiresAt:  clampedExpiry,
					Now:        now,
				})
				if err != nil {
					return zeroRow, zeroDiscount, false, err
				}
				return updated, d, false, nil
			}
			return existing, d, false, nil
		}
	} else if !db.IsNotFound(err) {
		return zeroRow, zeroDiscount, false, err
	}
	if err := checkAttachEligibility(ctx, q, merchantID, customerID, d, nil); err != nil {
		return zeroRow, zeroDiscount, false, err
	}
	inserted, err := q.CreateCustomerDiscount(ctx, gen.CreateCustomerDiscountParams{
		MerchantID: merchantID,
		ID:         uuidutil.NewV7(),
		CustomerID: customerID,
		DiscountID: d.ID,
		Source:     string(billing.CustomerDiscountSourceStaff),
		ExpiresAt:  clampedExpiry,
		Now:        now,
	})
	if err != nil {
		return zeroRow, zeroDiscount, false, err
	}
	if hasDraft {
		if err := q.ClearCheckoutDraftShippingCache(ctx, gen.ClearCheckoutDraftShippingCacheParams{
			MerchantID: merchantID,
			CustomerID: customerID,
			Now:        now,
		}); err != nil {
			return zeroRow, zeroDiscount, false, err
		}
	}
	return inserted, d, true, nil
}

// PreviewAttachByDiscountID evaluates what AttachByDiscountIDTx would do for
// customerID and discountID without mutating state: returns the existing active
// attachment ID when already attached (wouldAttach=false), or (nil, true, nil)
// when a new attachment would be created.
func PreviewAttachByDiscountID(ctx context.Context, q *gen.Queries, merchantID, customerID, discountID uuid.UUID, now time.Time) (*uuid.UUID, bool, error) {
	d, err := q.GetDiscount(ctx, gen.GetDiscountParams{MerchantID: merchantID, ID: discountID})
	if db.IsNotFound(err) {
		return nil, false, ErrNotFound
	}
	if err != nil {
		return nil, false, err
	}
	if d.Status != string(billing.DiscountStatusActive) {
		return nil, false, apperr.New(http.StatusBadRequest, billing.CodeDiscountInvalid, "Cannot attach an archived discount.").WithParam("discount_id")
	}
	if d.RedeemBy != nil && !d.RedeemBy.After(now) {
		return nil, false, apperr.New(http.StatusBadRequest, billing.CodeDiscountExpired, "Discount has expired.").WithParam("discount_id")
	}
	if existing, err := q.GetActiveCustomerDiscountByDiscount(ctx, gen.GetActiveCustomerDiscountByDiscountParams{
		MerchantID: merchantID,
		CustomerID: customerID,
		DiscountID: d.ID,
	}); err == nil {
		if effectiveCustomerDiscountStatus(existing, d.RedeemBy, now) == billing.CustomerDiscountStatusExpired {
			if existing.CheckoutSessionID != nil {
				if cs, cerr := q.GetCheckoutSession(ctx, gen.GetCheckoutSessionParams{MerchantID: merchantID, ID: *existing.CheckoutSessionID}); cerr == nil && checkoutSessionBlocksMutation(cs, now) {
					return nil, false, apperr.New(http.StatusConflict, billing.CodeResourceConflict, "An expired customer discount is reserved on an active checkout session.").WithParam("checkout_session_id")
				} else if cerr != nil && !db.IsNotFound(cerr) {
					return nil, false, cerr
				}
			}
		} else {
			id := existing.ID
			return &id, false, nil
		}
	} else if !db.IsNotFound(err) {
		return nil, false, err
	}
	if err := checkAttachEligibility(ctx, q, merchantID, customerID, d, nil); err != nil {
		return nil, false, err
	}
	return nil, true, nil
}

func (s *Service) claimCustomerDiscount(ctx context.Context, customerID billing.CustomerID, trimmedCode string, overrideExpiresAt *time.Time) (*billing.CustomerDiscount, bool, error) {
	mid, err := merchant.Require(ctx)
	if err != nil {
		return nil, false, err
	}
	if len(trimmedCode) < 1 || len(trimmedCode) > maxCodeBytes || !codePattern.MatchString(trimmedCode) {
		return nil, false, ErrCodeNotFound
	}
	now := s.now()
	var overrideExp *time.Time
	if overrideExpiresAt != nil {
		t := overrideExpiresAt.UTC().Truncate(time.Microsecond)
		if !t.After(now) {
			return nil, false, apperr.Invalidf("expires_at must be in the future").WithParam("expires_at")
		}
		overrideExp = &t
	}

	var (
		row         gen.BillingCustomerDiscount
		discountRow gen.BillingDiscount
		created     bool
	)
	err = s.db.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		q := s.db.NewWithPgxTx(tx).Gen(ctx)
		if err := db.EnsureCustomerRowQ(ctx, q, mid.UUID(), customerID.UUID()); err != nil {
			return err
		}
		// Strict lock hierarchy: draft checkout_session -> customer -> pinned open checkout_session -> discount -> discount_code.
		hasDraft := false
		if _, err := q.LockCheckoutDraft(ctx, gen.LockCheckoutDraftParams{
			MerchantID: mid.UUID(),
			CustomerID: customerID.UUID(),
		}); err == nil {
			hasDraft = true
		} else if !db.IsNotFound(err) {
			return err
		}
		if _, err := q.LockCustomerForSpend(ctx, gen.LockCustomerForSpendParams{MerchantID: mid.UUID(), ID: customerID.UUID()}); err != nil {
			return err
		}
		codeRow, err := q.GetDiscountCodeByNormalized(ctx, gen.GetDiscountCodeByNormalizedParams{
			MerchantID: mid.UUID(),
			Code:       trimmedCode,
		})
		if db.IsNotFound(err) {
			return ErrCodeNotFound
		}
		if err != nil {
			return err
		}
		var pinnedSession *gen.BillingCheckoutSession
		if preExisting, err := q.GetActiveCustomerDiscountByDiscount(ctx, gen.GetActiveCustomerDiscountByDiscountParams{
			MerchantID: mid.UUID(),
			CustomerID: customerID.UUID(),
			DiscountID: codeRow.DiscountID,
		}); err == nil && preExisting.CheckoutSessionID != nil {
			cs, cerr := q.LockCheckoutSession(ctx, gen.LockCheckoutSessionParams{
				MerchantID: mid.UUID(),
				ID:         *preExisting.CheckoutSessionID,
			})
			if cerr != nil && !db.IsNotFound(cerr) {
				return cerr
			}
			if cerr == nil {
				pinnedSession = &cs
			}
		} else if err != nil && !db.IsNotFound(err) {
			return err
		}
		d, err := lockDiscountForRead(ctx, q, mid.UUID(), codeRow.DiscountID)
		if err != nil {
			return err
		}
		codeRow, err = lockDiscountCodeForRead(ctx, q, mid.UUID(), codeRow)
		if err != nil {
			return err
		}
		discountRow = d
		if d.Status != string(billing.DiscountStatusActive) {
			return apperr.New(http.StatusBadRequest, billing.CodeDiscountInvalid, "Discount is archived.").WithParam("code")
		}
		if codeRow.Status != string(billing.DiscountCodeStatusActive) {
			return apperr.New(http.StatusBadRequest, billing.CodeDiscountInvalid, "Discount code is inactive.").WithParam("code")
		}
		if d.RedeemBy != nil && !d.RedeemBy.After(now) {
			return apperr.New(http.StatusBadRequest, billing.CodeDiscountExpired, "Discount has expired.").WithParam("code")
		}
		if codeRow.ExpiresAt != nil && !codeRow.ExpiresAt.After(now) {
			return apperr.New(http.StatusBadRequest, billing.CodeDiscountExpired, "Discount code has expired.").WithParam("code")
		}
		if codeRow.CustomerID != nil && *codeRow.CustomerID != customerID.UUID() {
			return apperr.New(http.StatusBadRequest, billing.CodeDiscountNotApplicable, "Discount code is restricted to another customer.").WithParam("code")
		}
		if err := q.ExpireLapsedCustomerDiscountsForDiscount(ctx, gen.ExpireLapsedCustomerDiscountsForDiscountParams{
			MerchantID: mid.UUID(),
			CustomerID: customerID.UUID(),
			DiscountID: d.ID,
			Now:        now,
		}); err != nil {
			return err
		}
		if existing, err := q.GetActiveCustomerDiscountByDiscount(ctx, gen.GetActiveCustomerDiscountByDiscountParams{
			MerchantID: mid.UUID(),
			CustomerID: customerID.UUID(),
			DiscountID: d.ID,
		}); err == nil {
			if effectiveCustomerDiscountStatus(existing, d.RedeemBy, now) == billing.CustomerDiscountStatusExpired {
				if existing.CheckoutSessionID != nil && pinnedSession != nil && pinnedSession.ID == *existing.CheckoutSessionID && checkoutSessionBlocksMutation(*pinnedSession, now) {
					return apperr.New(http.StatusConflict, billing.CodeResourceConflict, "An expired customer discount is reserved on an active checkout session.").WithParam("checkout_session_id")
				}
				if _, err := q.ExpireCustomerDiscountByID(ctx, gen.ExpireCustomerDiscountByIDParams{
					MerchantID: mid.UUID(),
					CustomerID: customerID.UUID(),
					ID:         existing.ID,
					Now:        now,
				}); err != nil {
					return err
				}
			} else {
				row = existing
				created = false
				return nil
			}
		} else if !db.IsNotFound(err) {
			return err
		}
		if err := checkAttachEligibility(ctx, q, mid.UUID(), customerID.UUID(), d, &codeRow); err != nil {
			return err
		}
		expiresAt := clampExpiresAt(clampExpiresAt(codeRow.ExpiresAt, overrideExp), d.RedeemBy)
		claimedVia := codeRow.Code
		codeID := codeRow.ID
		inserted, err := q.CreateCustomerDiscount(ctx, gen.CreateCustomerDiscountParams{
			MerchantID:     mid.UUID(),
			ID:             uuidutil.NewV7(),
			CustomerID:     customerID.UUID(),
			DiscountID:     d.ID,
			DiscountCodeID: &codeID,
			Source:         string(billing.CustomerDiscountSourceClaimLink),
			ClaimedVia:     &claimedVia,
			ExpiresAt:      expiresAt,
			Now:            now,
		})
		if err != nil {
			return err
		}
		if hasDraft {
			if err := q.ClearCheckoutDraftShippingCache(ctx, gen.ClearCheckoutDraftShippingCacheParams{
				MerchantID: mid.UUID(),
				CustomerID: customerID.UUID(),
				Now:        now,
			}); err != nil {
				return err
			}
		}
		row = inserted
		created = true
		return nil
	})
	if err != nil {
		return nil, false, err
	}
	view, err := s.projectCustomerDiscount(ctx, s.db.Gen(ctx), mid.UUID(), row, discountRow, now)
	return view, created, err
}

func checkAttachEligibility(ctx context.Context, q *gen.Queries, merchantID, customerID uuid.UUID, d gen.BillingDiscount, code *gen.BillingDiscountCode) error {
	param := "discount_id"
	var codeID *uuid.UUID
	if code != nil {
		param = "code"
		id := code.ID
		codeID = &id
	}
	if d.FirstTimeOnly {
		hasPrior, err := q.CustomerHasPriorPaidPurchase(ctx, gen.CustomerHasPriorPaidPurchaseParams{
			MerchantID: merchantID,
			CustomerID: customerID,
		})
		if err != nil {
			return err
		}
		if hasPrior {
			return apperr.New(http.StatusBadRequest, billing.CodeDiscountNotApplicable, "Discount is limited to first-time customers.").WithParam(param)
		}
	}
	live, err := q.CountLiveDiscountRedemptions(ctx, gen.CountLiveDiscountRedemptionsParams{
		MerchantID:     merchantID,
		DiscountID:     d.ID,
		DiscountCodeID: codeID,
		CustomerID:     customerID,
	})
	if err != nil {
		return err
	}
	if d.FirstTimeOnly && live.DiscountCustomer >= 1 {
		return apperr.New(http.StatusBadRequest, billing.CodeDiscountNotApplicable, "Discount is limited to first-time customers.").WithParam(param)
	}
	if d.MaxRedemptions != nil && live.DiscountGlobal >= int64(*d.MaxRedemptions) {
		return apperr.New(http.StatusConflict, billing.CodeDiscountExhausted, "Discount redemption limit has been reached.").WithParam(param)
	}
	if d.MaxRedemptionsPerCustomer != nil && live.DiscountCustomer >= int64(*d.MaxRedemptionsPerCustomer) {
		return apperr.New(http.StatusConflict, billing.CodeDiscountExhausted, "Customer redemption limit for this discount has been reached.").WithParam(param)
	}
	if code != nil {
		if code.MaxRedemptions != nil && live.CodeGlobal >= int64(*code.MaxRedemptions) {
			return apperr.New(http.StatusConflict, billing.CodeDiscountExhausted, "Discount code redemption limit has been reached.").WithParam(param)
		}
		if code.MaxRedemptionsPerCustomer != nil && live.CodeCustomer >= int64(*code.MaxRedemptionsPerCustomer) {
			return apperr.New(http.StatusConflict, billing.CodeDiscountExhausted, "Customer redemption limit for this discount code has been reached.").WithParam(param)
		}
	}
	return nil
}

// ListCustomerDiscounts lists a customer's attached discounts newest first.
func (s *Service) ListCustomerDiscounts(ctx context.Context, customerID billing.CustomerID, p billing.CustomerDiscountListParams) (billing.ListPage[billing.CustomerDiscount], error) {
	var page billing.ListPage[billing.CustomerDiscount]
	mid, err := merchant.Require(ctx)
	if err != nil {
		return page, err
	}
	if customerID.IsZero() {
		return page, apperr.Invalidf("customer_id is required").WithParam("customer_id")
	}
	var status *string
	switch p.Status {
	case "":
	case billing.CustomerDiscountStatusActive,
		billing.CustomerDiscountStatusRedeemed,
		billing.CustomerDiscountStatusExpired,
		billing.CustomerDiscountStatusRevoked:
		v := string(p.Status)
		status = &v
	default:
		return page, apperr.Invalidf("status must be active, redeemed, expired, or revoked").WithParam("status")
	}
	limit, err := pagination.Limit(p.PageRequest)
	if err != nil {
		return page, err
	}
	at, after, err := pagination.After(p.Cursor)
	if err != nil {
		return page, err
	}
	now := s.now()
	q := s.db.Gen(ctx)
	rows, err := q.ListCustomerDiscounts(ctx, gen.ListCustomerDiscountsParams{
		MerchantID:     mid.UUID(),
		CustomerID:     customerID.UUID(),
		Status:         status,
		Now:            now,
		AfterCreatedAt: at,
		AfterID:        after,
		RowLimit:       pagination.Fetch(limit),
	})
	if err != nil {
		return page, err
	}
	cut := pagination.Cut(rows, limit, func(r gen.BillingCustomerDiscount) any {
		return pagination.TimeID{At: r.CreatedAt, ID: r.ID}
	})
	if len(cut.Items) == 0 {
		return page, nil
	}
	discountIDs := make([]uuid.UUID, 0, len(cut.Items))
	seen := make(map[uuid.UUID]struct{}, len(cut.Items))
	for _, r := range cut.Items {
		if _, dup := seen[r.DiscountID]; !dup {
			seen[r.DiscountID] = struct{}{}
			discountIDs = append(discountIDs, r.DiscountID)
		}
	}
	dRows, err := q.ListDiscountsByIDs(ctx, gen.ListDiscountsByIDsParams{MerchantID: mid.UUID(), Ids: discountIDs})
	if err != nil {
		return page, err
	}
	byDiscount := make(map[uuid.UUID]gen.BillingDiscount, len(dRows))
	var priceIDs []uuid.UUID
	for _, d := range dRows {
		byDiscount[d.ID] = d
		priceIDs = append(priceIDs, d.AppliesToPriceIds...)
	}
	counts, err := discountRedeemedCounts(ctx, q, mid.UUID(), discountIDs)
	if err != nil {
		return page, err
	}
	refs, err := db.PriceReferences(ctx, q, priceIDs)
	if err != nil {
		return page, err
	}
	page.HasMore = cut.HasMore
	page.Next = cut.Next
	page.Items = make([]billing.CustomerDiscount, 0, len(cut.Items))
	for _, r := range cut.Items {
		var (
			dView    *billing.Discount
			redeemBy *time.Time
		)
		if d, ok := byDiscount[r.DiscountID]; ok {
			redeemBy = d.RedeemBy
			dView, err = formatDiscount(d, counts[d.ID], refs)
			if err != nil {
				return page, err
			}
		}
		page.Items = append(page.Items, *formatCustomerDiscount(r, dView, redeemBy, now))
	}
	return page, nil
}

// RevokeCustomerDiscount revokes an active discount attachment for a customer.
func (s *Service) RevokeCustomerDiscount(ctx context.Context, customerID billing.CustomerID, attachmentID billing.CustomerDiscountID) (*billing.DeleteResult, error) {
	mid, err := merchant.Require(ctx)
	if err != nil {
		return nil, err
	}
	if customerID.IsZero() {
		return nil, apperr.Invalidf("customer_id is required").WithParam("customer_id")
	}
	if attachmentID.IsZero() {
		return nil, ErrCustomerDiscountNotFound
	}
	now := s.now()
	err = s.db.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		q := s.db.NewWithPgxTx(tx).Gen(ctx)
		// Strict lock hierarchy: draft checkout_session -> customer -> pinned open checkout_session -> customer_discounts.
		hasDraft := false
		if _, err := q.LockCheckoutDraft(ctx, gen.LockCheckoutDraftParams{
			MerchantID: mid.UUID(),
			CustomerID: customerID.UUID(),
		}); err == nil {
			hasDraft = true
		} else if !db.IsNotFound(err) {
			return err
		}
		if _, err := q.LockCustomerForSpend(ctx, gen.LockCustomerForSpendParams{MerchantID: mid.UUID(), ID: customerID.UUID()}); err != nil {
			if db.IsNotFound(err) {
				return ErrCustomerDiscountNotFound
			}
			return err
		}
		pre, err := q.GetCustomerDiscount(ctx, gen.GetCustomerDiscountParams{
			MerchantID: mid.UUID(),
			CustomerID: customerID.UUID(),
			ID:         attachmentID.UUID(),
		})
		if db.IsNotFound(err) {
			return ErrCustomerDiscountNotFound
		}
		if err != nil {
			return err
		}
		var pinnedSession *gen.BillingCheckoutSession
		if pre.CheckoutSessionID != nil {
			cs, cerr := q.LockCheckoutSession(ctx, gen.LockCheckoutSessionParams{
				MerchantID: mid.UUID(),
				ID:         *pre.CheckoutSessionID,
			})
			if cerr != nil && !db.IsNotFound(cerr) {
				return cerr
			}
			if cerr == nil {
				pinnedSession = &cs
			}
		}
		cur, err := q.LockCustomerDiscount(ctx, gen.LockCustomerDiscountParams{
			MerchantID: mid.UUID(),
			CustomerID: customerID.UUID(),
			ID:         attachmentID.UUID(),
		})
		if db.IsNotFound(err) {
			return ErrCustomerDiscountNotFound
		}
		if err != nil {
			return err
		}
		var redeemBy *time.Time
		if d, derr := q.GetDiscount(ctx, gen.GetDiscountParams{MerchantID: mid.UUID(), ID: cur.DiscountID}); derr == nil {
			redeemBy = d.RedeemBy
		} else if !db.IsNotFound(derr) {
			return derr
		}
		switch effectiveCustomerDiscountStatus(cur, redeemBy, now) {
		case billing.CustomerDiscountStatusRevoked:
			return nil
		case billing.CustomerDiscountStatusRedeemed:
			return apperr.New(http.StatusConflict, billing.CodeResourceConflict, "A redeemed customer discount cannot be revoked.").WithParam("attachment_id")
		case billing.CustomerDiscountStatusExpired:
			return apperr.New(http.StatusConflict, billing.CodeResourceConflict, "An expired customer discount cannot be revoked.").WithParam("attachment_id")
		}
		if cur.CheckoutSessionID != nil && pinnedSession != nil && pinnedSession.ID == *cur.CheckoutSessionID && checkoutSessionBlocksMutation(*pinnedSession, now) {
			return apperr.New(http.StatusConflict, billing.CodeResourceConflict, "Customer discount is reserved on an active checkout session.").WithParam("checkout_session_id")
		}
		if _, err := q.RevokeCustomerDiscount(ctx, gen.RevokeCustomerDiscountParams{
			MerchantID: mid.UUID(),
			CustomerID: customerID.UUID(),
			ID:         attachmentID.UUID(),
			Now:        now,
		}); err != nil {
			return err
		}
		if hasDraft {
			if err := q.ClearCheckoutDraftShippingCache(ctx, gen.ClearCheckoutDraftShippingCacheParams{
				MerchantID: mid.UUID(),
				CustomerID: customerID.UUID(),
				Now:        now,
			}); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return &billing.DeleteResult{Deleted: true}, nil
}

// SelectCustomerDiscount deterministically picks the best eligible active
// customer-attached discount for a checkout when no explicit discount code was
// supplied. Ineligible, expired, or exhausted attachments are skipped cleanly
// rather than failing checkout.
//
// Ranking among eligible attachments:
//  1. Highest monetary Allocation.DiscountAmount
//  2. free_shipping ahead of zero-amount discounts
//  3. Soonest expires_at (non-null before null)
//  4. Oldest created_at, then smallest UUID
//
// When lock is true (caller holds LockCustomerForSpend for customerID), locks
// are acquired in strict deterministic order: customer_discounts (by id ASC) ->
// discounts (by id ASC) -> discount_codes (by id ASC), using FOR SHARE on
// uncapped rows and FOR UPDATE on globally capped rows.
func SelectCustomerDiscount(ctx context.Context, q *gen.Queries, merchantID, customerID uuid.UUID, currency string, lines []PriceCandidate, now time.Time, lock bool) (*Applied, error) {
	if customerID == uuid.Nil || len(lines) == 0 || currency == "" {
		return nil, nil
	}
	var (
		attachments []gen.BillingCustomerDiscount
		err         error
	)
	if lock {
		attachments, err = q.LockEligibleActiveCustomerDiscounts(ctx, gen.LockEligibleActiveCustomerDiscountsParams{
			MerchantID: merchantID,
			CustomerID: customerID,
			Now:        now,
		})
	} else {
		attachments, err = q.ListEligibleActiveCustomerDiscounts(ctx, gen.ListEligibleActiveCustomerDiscountsParams{
			MerchantID: merchantID,
			CustomerID: customerID,
			Now:        now,
		})
	}
	if err != nil || len(attachments) == 0 {
		return nil, err
	}

	discountIDs := make([]uuid.UUID, 0, len(attachments))
	seenDiscounts := make(map[uuid.UUID]struct{}, len(attachments))
	var codeIDs []uuid.UUID
	seenCodes := make(map[uuid.UUID]struct{})
	for _, a := range attachments {
		if _, dup := seenDiscounts[a.DiscountID]; !dup {
			seenDiscounts[a.DiscountID] = struct{}{}
			discountIDs = append(discountIDs, a.DiscountID)
		}
		if a.DiscountCodeID != nil {
			if _, dup := seenCodes[*a.DiscountCodeID]; !dup {
				seenCodes[*a.DiscountCodeID] = struct{}{}
				codeIDs = append(codeIDs, *a.DiscountCodeID)
			}
		}
	}

	var dRows []gen.BillingDiscount
	if lock {
		dRows, err = lockDiscountsForRead(ctx, q, merchantID, discountIDs)
	} else {
		dRows, err = q.ListDiscountsByIDs(ctx, gen.ListDiscountsByIDsParams{MerchantID: merchantID, Ids: discountIDs})
	}
	if err != nil {
		return nil, err
	}
	byDiscount := make(map[uuid.UUID]gen.BillingDiscount, len(dRows))
	for _, d := range dRows {
		byDiscount[d.ID] = d
	}

	byCode := make(map[uuid.UUID]gen.BillingDiscountCode, len(codeIDs))
	if len(codeIDs) > 0 {
		var cRows []gen.BillingDiscountCode
		if lock {
			cRows, err = lockDiscountCodesForRead(ctx, q, merchantID, codeIDs)
		} else {
			cRows, err = q.ListDiscountCodesByIDs(ctx, gen.ListDiscountCodesByIDsParams{MerchantID: merchantID, Ids: codeIDs})
		}
		if err != nil {
			return nil, err
		}
		for _, c := range cRows {
			byCode[c.ID] = c
		}
	}

	// Evaluate in stable creation order.
	slices.SortFunc(attachments, func(a, b gen.BillingCustomerDiscount) int {
		if !a.CreatedAt.Equal(b.CreatedAt) {
			if a.CreatedAt.Before(b.CreatedAt) {
				return -1
			}
			return 1
		}
		return bytes.Compare(a.ID[:], b.ID[:])
	})

	type scored struct {
		attachment gen.BillingCustomerDiscount
		applied    *Applied
	}
	var best *scored
	for _, a := range attachments {
		d, ok := byDiscount[a.DiscountID]
		if !ok {
			continue
		}
		var codePtr *gen.BillingDiscountCode
		if a.DiscountCodeID != nil {
			c, ok := byCode[*a.DiscountCodeID]
			if !ok {
				continue
			}
			codePtr = &c
		}
		applied, derr := validateDiscountForPurchase(ctx, q, merchantID, customerID, d, codePtr, currency, lines, now)
		if derr != nil {
			var ae *apperr.Error
			if errors.As(derr, &ae) {
				continue
			}
			return nil, derr
		}
		id := a.ID
		applied.CustomerDiscountID = &id
		cand := scored{attachment: a, applied: applied}
		if best == nil || betterCustomerDiscount(cand.attachment, cand.applied, best.attachment, best.applied) {
			best = &cand
		}
	}
	if best == nil {
		return nil, nil
	}
	return best.applied, nil
}

func sortedUniqueIDs(ids []uuid.UUID) []uuid.UUID {
	sorted := slices.Clone(ids)
	slices.SortFunc(sorted, func(a, b uuid.UUID) int {
		return bytes.Compare(a[:], b[:])
	})
	return slices.Compact(sorted)
}

// LockDiscountsForRead locks each discount strictly in ascending UUID order
// (FOR SHARE when uncapped, FOR UPDATE when capped) so multi-customer batch
// transactions acquire discount locks after all customer and checkout locks
// without lock-order inversion.
func LockDiscountsForRead(ctx context.Context, q *gen.Queries, merchantID uuid.UUID, ids []uuid.UUID) ([]gen.BillingDiscount, error) {
	return lockDiscountsForRead(ctx, q, merchantID, ids)
}

// lockDiscountsForRead locks each discount strictly in ascending UUID order
// (FOR SHARE when uncapped, FOR UPDATE when capped) so mixed capped/uncapped
// sets never invert lock order.
func lockDiscountsForRead(ctx context.Context, q *gen.Queries, merchantID uuid.UUID, ids []uuid.UUID) ([]gen.BillingDiscount, error) {
	ordered := sortedUniqueIDs(ids)
	out := make([]gen.BillingDiscount, 0, len(ordered))
	for _, id := range ordered {
		d, err := lockDiscountForRead(ctx, q, merchantID, id)
		if db.IsNotFound(err) {
			continue
		}
		if err != nil {
			return nil, err
		}
		out = append(out, d)
	}
	return out, nil
}

// lockDiscountCodesForRead locks each discount code strictly in ascending UUID
// order (FOR SHARE when uncapped, FOR UPDATE when capped) so mixed
// capped/uncapped sets never invert lock order.
func lockDiscountCodesForRead(ctx context.Context, q *gen.Queries, merchantID uuid.UUID, ids []uuid.UUID) ([]gen.BillingDiscountCode, error) {
	ordered := sortedUniqueIDs(ids)
	out := make([]gen.BillingDiscountCode, 0, len(ordered))
	for _, id := range ordered {
		c, err := lockDiscountCodeByIDForRead(ctx, q, merchantID, id)
		if db.IsNotFound(err) {
			continue
		}
		if err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, nil
}

func betterCustomerDiscount(a gen.BillingCustomerDiscount, ap *Applied, b gen.BillingCustomerDiscount, bp *Applied) bool {
	if ap.Allocation.DiscountAmount != bp.Allocation.DiscountAmount {
		return ap.Allocation.DiscountAmount > bp.Allocation.DiscountAmount
	}
	aFree := ap.Discount.Kind == string(billing.DiscountKindFreeShipping)
	bFree := bp.Discount.Kind == string(billing.DiscountKindFreeShipping)
	if aFree != bFree {
		return aFree
	}
	// Prefer soonest expiry (use-it-or-lose-it).
	if a.ExpiresAt != nil || b.ExpiresAt != nil {
		if a.ExpiresAt != nil && b.ExpiresAt == nil {
			return true
		}
		if a.ExpiresAt == nil && b.ExpiresAt != nil {
			return false
		}
		if !a.ExpiresAt.Equal(*b.ExpiresAt) {
			return a.ExpiresAt.Before(*b.ExpiresAt)
		}
	}
	if !a.CreatedAt.Equal(b.CreatedAt) {
		return a.CreatedAt.Before(b.CreatedAt)
	}
	return bytes.Compare(a.ID[:], b.ID[:]) < 0
}

// ClampExpiresAt returns the earlier of a and b (treating nil as unbounded).
func ClampExpiresAt(a, b *time.Time) *time.Time {
	return clampExpiresAt(a, b)
}

func clampExpiresAt(a, b *time.Time) *time.Time {
	if a == nil {
		return b
	}
	if b == nil {
		return a
	}
	if b.Before(*a) {
		return b
	}
	return a
}

func checkoutSessionBlocksMutation(cs gen.BillingCheckoutSession, now time.Time) bool {
	if cs.Status != string(billing.CheckoutSessionOpen) {
		return false
	}
	return cs.ExpiresAt.After(now) || cs.PaymentStatus == string(billing.PaymentIntentProcessing)
}

func effectiveCustomerDiscountStatus(r gen.BillingCustomerDiscount, redeemBy *time.Time, now time.Time) billing.CustomerDiscountStatus {
	if r.Status == string(billing.CustomerDiscountStatusActive) {
		if (r.ExpiresAt != nil && !r.ExpiresAt.After(now)) || (redeemBy != nil && !redeemBy.After(now)) {
			return billing.CustomerDiscountStatusExpired
		}
	}
	return billing.CustomerDiscountStatus(r.Status)
}

func (s *Service) projectCustomerDiscount(ctx context.Context, q *gen.Queries, merchantID uuid.UUID, r gen.BillingCustomerDiscount, d gen.BillingDiscount, now time.Time) (*billing.CustomerDiscount, error) {
	counts, err := discountRedeemedCounts(ctx, q, merchantID, []uuid.UUID{d.ID})
	if err != nil {
		return nil, err
	}
	dView, err := s.projectDiscount(ctx, q, d, counts[d.ID])
	if err != nil {
		return nil, err
	}
	return formatCustomerDiscount(r, dView, d.RedeemBy, now), nil
}

func formatCustomerDiscount(r gen.BillingCustomerDiscount, d *billing.Discount, redeemBy *time.Time, now time.Time) *billing.CustomerDiscount {
	out := &billing.CustomerDiscount{
		ID:         billing.CustomerDiscountID(r.ID),
		CustomerID: billing.CustomerID(r.CustomerID),
		DiscountID: billing.DiscountID(r.DiscountID),
		Discount:   d,
		Status:     effectiveCustomerDiscountStatus(r, redeemBy, now),
		Source:     billing.CustomerDiscountSource(r.Source),
		ClaimedVia: r.ClaimedVia,
		ExpiresAt:  r.ExpiresAt,
		RedeemedAt: r.RedeemedAt,
		RevokedAt:  r.RevokedAt,
		CreatedAt:  r.CreatedAt,
		UpdatedAt:  r.UpdatedAt,
	}
	if r.DiscountCodeID != nil {
		id := billing.DiscountCodeID(*r.DiscountCodeID)
		out.DiscountCodeID = &id
	}
	if r.CheckoutSessionID != nil {
		id := billing.CheckoutSessionID(*r.CheckoutSessionID)
		out.CheckoutSessionID = &id
	}
	if r.InvoiceID != nil {
		id := billing.InvoiceID(*r.InvoiceID)
		out.InvoiceID = &id
	}
	return out
}
