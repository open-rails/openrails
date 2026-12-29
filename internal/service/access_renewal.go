package service

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/open-rails/openrails/billing"
	catalogwire "github.com/open-rails/openrails/catalog"
	"github.com/open-rails/openrails/internal/billingauth"
	"github.com/open-rails/openrails/internal/billingfact"
	"github.com/open-rails/openrails/internal/cardguard"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/jobargs"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/modules/discounts"
	"github.com/open-rails/openrails/internal/modules/entitlements"
	"github.com/open-rails/openrails/internal/notice"
	"github.com/open-rails/openrails/internal/notificationinbox"
	"github.com/open-rails/openrails/internal/shared/apperr"
	"github.com/open-rails/openrails/internal/shared/uuidutil"
)

// maxRenewalIdempotencyKeyBytes leaves room for "renewal:<key>:<customer-uuid>"
// inside billing.product_access.source_id's 255-byte CHECK bound.
const maxRenewalIdempotencyKeyBytes = 200

type preparedRenewalItem struct {
	index             int
	customerID        billing.CustomerID
	graceEndsAt       time.Time
	discountID        billing.DiscountID
	discountExpiresAt *time.Time
	price             *gen.BillingPrice
	discountedAmount  *int64
}

// RequestAccessRenewal transitions up to billing.MaxBatchItems unique customers
// onto a finite grace period for p.ProductID ending at p.GraceEndsAt,
// optionally attaching a grandfathered discount and queuing an
// access_renewal_required notice. Customers already holding live paid ownership
// of p.ProductID (or its tier group) are skipped untouched. When p.DryRun is
// true, exact per-item outcomes are computed without mutating state or emitting
// notices.
func (s *Service) RequestAccessRenewal(ctx context.Context, idempotencyKey string, p billing.RequestAccessRenewalParams) (*billing.RequestAccessRenewalResult, error) {
	if s == nil || s.rt == nil || s.rt.DB == nil {
		return nil, errors.New("billing service unavailable")
	}
	if field := cardguard.PANField(p); field != "" {
		return nil, apperr.Invalidf("card numbers are not allowed").WithParam(field)
	}
	if p.ProductID.IsZero() {
		return nil, apperr.Invalidf("product_id is required").WithParam("product_id")
	}
	now := s.now().UTC().Truncate(time.Microsecond)
	if p.GraceEndsAt.IsZero() {
		return nil, apperr.Invalidf("grace_ends_at is required").WithParam("grace_ends_at")
	}
	graceEndsAt := p.GraceEndsAt.UTC().Truncate(time.Microsecond)
	if !graceEndsAt.After(now) {
		return nil, apperr.Invalidf("grace_ends_at must be in the future").WithParam("grace_ends_at")
	}
	var note *string
	if p.Note != nil {
		trimmed := strings.TrimSpace(*p.Note)
		if trimmed == "" || utf8.RuneCountInString(trimmed) > maxGrantNote {
			return nil, apperr.Invalidf("note must hold 1 to %d characters", maxGrantNote).WithParam("note")
		}
		note = &trimmed
	}
	if len(p.Items) == 0 || len(p.Items) > billing.MaxBatchItems {
		return nil, apperr.Invalidf("items must hold 1 to %d items", billing.MaxBatchItems).WithParam("items")
	}

	var key string
	if !p.DryRun || strings.TrimSpace(idempotencyKey) != "" {
		var err error
		key, err = RequireIdempotencyKey(idempotencyKey)
		if err != nil {
			return nil, err
		}
		if len(key) > maxRenewalIdempotencyKeyBytes {
			return nil, apperr.Invalidf("Idempotency-Key is at most %d bytes", maxRenewalIdempotencyKeyBytes).WithParam("Idempotency-Key")
		}
	}

	staff, ok := billingauth.StaffFromContext(ctx)
	if !ok {
		return nil, apperr.New(http.StatusUnauthorized, billing.CodeAuthenticationRequired, "missing admin identity")
	}

	seenCustomers := make(map[uuid.UUID]struct{}, len(p.Items))
	discountIDSet := make(map[uuid.UUID]struct{})
	priceIDSet := make(map[string]struct{})
	for i, item := range p.Items {
		param := func(field string) string { return apperr.ItemParam(i, field) }
		if item.CustomerID.IsZero() {
			return nil, apperr.Invalidf("customer_id is required").WithParam(param("customer_id"))
		}
		if _, dup := seenCustomers[item.CustomerID.UUID()]; dup {
			return nil, apperr.Invalidf("duplicate customer_id in items").WithParam(param("customer_id"))
		}
		seenCustomers[item.CustomerID.UUID()] = struct{}{}
		if item.GraceEndsAt != nil {
			override := item.GraceEndsAt.UTC().Truncate(time.Microsecond)
			if !override.After(now) {
				return nil, apperr.Invalidf("grace_ends_at must be in the future").WithParam(param("grace_ends_at"))
			}
		}
		if item.DiscountExpiresAt != nil {
			if item.DiscountID.IsZero() {
				return nil, apperr.Invalidf("discount_expires_at requires discount_id").WithParam(param("discount_expires_at"))
			}
			exp := item.DiscountExpiresAt.UTC().Truncate(time.Microsecond)
			if !exp.After(now) {
				return nil, apperr.Invalidf("discount_expires_at must be in the future").WithParam(param("discount_expires_at"))
			}
		}
		if !item.DiscountID.IsZero() {
			discountIDSet[item.DiscountID.UUID()] = struct{}{}
		}
		if !item.PriceID.IsZero() {
			priceIDSet[item.PriceID.String()] = struct{}{}
		}
	}

	ctx, release, err := s.pin(ctx)
	if err != nil {
		return nil, err
	}
	defer release()

	mid, err := merchant.Require(ctx)
	if err != nil {
		return nil, err
	}
	q := s.rt.DB.Gen(ctx)

	prod, err := q.GetProductByID(ctx, gen.GetProductByIDParams{MerchantID: mid.UUID(), ID: p.ProductID.UUID()})
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, apperr.New(http.StatusNotFound, billing.CodeResourceNotFound, "product not found").WithParam("product_id")
	}
	if err != nil {
		return nil, err
	}
	if prod.Archived {
		return nil, apperr.Invalidf("product is archived").WithParam("product_id")
	}
	productName := strings.TrimSpace(prod.DisplayName)
	if productName == "" {
		productName = prod.Key
	}

	// Load product prices to support single-price auto-resolution and scope checks.
	prodPrices, err := q.ListPricesByProduct(ctx, gen.ListPricesByProductParams{MerchantID: mid.UUID(), ProductID: prod.ID})
	if err != nil {
		return nil, err
	}
	var activeRecurring []gen.BillingPrice
	activeRecurringIDs := make(map[uuid.UUID]struct{})
	pricesByPublicID := make(map[string]gen.BillingPrice, len(prodPrices))
	for _, pr := range prodPrices {
		pricesByPublicID[pr.PublicID] = pr
		if isActiveEngineRecurringPrice(pr, now) {
			activeRecurring = append(activeRecurring, pr)
			activeRecurringIDs[pr.ID] = struct{}{}
		}
	}
	var autoPrice *gen.BillingPrice
	if len(activeRecurring) == 1 {
		pr := activeRecurring[0]
		autoPrice = &pr
	}

	// Resolve any explicit price_ids not belonging to this product so we can
	// distinguish 404 (not found) from 400 (belongs to another product).
	otherPrices := make(map[string]gen.BillingPrice)
	if len(priceIDSet) > 0 {
		var missing []string
		for pid := range priceIDSet {
			if _, ok := pricesByPublicID[pid]; !ok {
				missing = append(missing, pid)
			}
		}
		if len(missing) > 0 {
			resolvedUUIDs, err := db.ResolvePriceIDs(ctx, q, mid.UUID(), missing)
			if err != nil {
				return nil, err
			}
			if len(resolvedUUIDs) > 0 {
				rows, err := q.ListPricesByIDs(ctx, gen.ListPricesByIDsParams{MerchantID: mid.UUID(), Ids: resolvedUUIDs})
				if err != nil {
					return nil, err
				}
				for _, r := range rows {
					otherPrices[r.PublicID] = r
				}
			}
		}
	}

	// Preload all referenced discounts.
	discountsByID := make(map[uuid.UUID]gen.BillingDiscount, len(discountIDSet))
	if len(discountIDSet) > 0 {
		ids := make([]uuid.UUID, 0, len(discountIDSet))
		for id := range discountIDSet {
			ids = append(ids, id)
		}
		rows, err := q.ListDiscountsByIDs(ctx, gen.ListDiscountsByIDsParams{MerchantID: mid.UUID(), Ids: ids})
		if err != nil {
			return nil, err
		}
		for _, r := range rows {
			discountsByID[r.ID] = r
		}
	}

	// Pre-validate every item's price & discount before touching any customer.
	prepared := make([]preparedRenewalItem, len(p.Items))
	for i, item := range p.Items {
		param := func(field string) string { return apperr.ItemParam(i, field) }
		var resolvedPrice *gen.BillingPrice
		if !item.PriceID.IsZero() {
			pr, ok := pricesByPublicID[item.PriceID.String()]
			if !ok {
				if _, existsElsewhere := otherPrices[item.PriceID.String()]; existsElsewhere {
					return nil, apperr.Invalidf("price does not belong to product_id").WithParam(param("price_id"))
				}
				return nil, apperr.New(http.StatusNotFound, billing.CodeResourceNotFound, "price not found").WithParam(param("price_id"))
			}
			if pr.Archived {
				return nil, apperr.Invalidf("price is archived").WithParam(param("price_id"))
			}
			if !isActiveEngineRecurringPrice(pr, now) {
				return nil, apperr.Invalidf("price must be an active OpenRails-owned recurring price").WithParam(param("price_id"))
			}
			resolvedPrice = &pr
		} else {
			resolvedPrice = autoPrice
		}

		effectiveGrace := graceEndsAt
		if item.GraceEndsAt != nil {
			effectiveGrace = item.GraceEndsAt.UTC().Truncate(time.Microsecond)
		}

		var (
			discountedAmount *int64
			discountExp      *time.Time
		)
		if !item.DiscountID.IsZero() {
			d, ok := discountsByID[item.DiscountID.UUID()]
			if !ok {
				return nil, apperr.New(http.StatusNotFound, billing.CodeResourceNotFound, "discount not found").WithParam(param("discount_id"))
			}
			discountedAmount, err = validateRenewalDiscount(d, prod, resolvedPrice, activeRecurringIDs, now, param("discount_id"))
			if err != nil {
				return nil, err
			}
			exp := effectiveGrace
			if item.DiscountExpiresAt != nil {
				exp = item.DiscountExpiresAt.UTC().Truncate(time.Microsecond)
			}
			discountExp = &exp
		}
		prepared[i] = preparedRenewalItem{
			index:             i,
			customerID:        item.CustomerID,
			graceEndsAt:       effectiveGrace,
			discountID:        item.DiscountID,
			discountExpiresAt: discountExp,
			price:             resolvedPrice,
			discountedAmount:  discountedAmount,
		}
	}

	notify := true
	if p.Notify != nil {
		notify = *p.Notify
	}

	results := make([]billing.RequestAccessRenewalItemResult, len(prepared))
	for i, item := range prepared {
		if p.DryRun {
			res, err := s.previewAccessRenewalItem(ctx, q, mid, prod, productName, key, notify, item, now)
			if err != nil {
				return nil, err
			}
			results[i] = res
			continue
		}
		res, err := s.applyAccessRenewalItem(ctx, mid, prod, productName, key, staff.Subject, note, notify, item, now)
		if err != nil {
			return nil, err
		}
		results[i] = res
	}

	return &billing.RequestAccessRenewalResult{
		DryRun:      p.DryRun,
		GraceEndsAt: graceEndsAt,
		Items:       results,
	}, nil
}

func (s *Service) previewAccessRenewalItem(
	ctx context.Context,
	q *gen.Queries,
	mid billing.MerchantID,
	prod gen.BillingProduct,
	productName string,
	key string,
	notify bool,
	item preparedRenewalItem,
	now time.Time,
) (billing.RequestAccessRenewalItemResult, error) {
	out := billing.RequestAccessRenewalItemResult{CustomerID: item.customerID}
	paid, err := q.CustomerHasLivePaidProductOwnership(ctx, gen.CustomerHasLivePaidProductOwnershipParams{
		MerchantID: mid.UUID(),
		CustomerID: item.customerID.UUID(),
		ProductID:  prod.ID,
		TierGroup:  prod.TierGroup,
		Now:        now,
	})
	if err != nil {
		return out, err
	}
	if paid {
		out.Outcome = billing.AccessRenewalOutcomeSkippedPaid
		return out, nil
	}

	sourceID := ""
	if key != "" {
		sourceID = renewalGrantSourceID(key, item.customerID.UUID())
	}
	grace, err := entitlements.PreviewRenewalGrace(ctx, q, mid.UUID(), item.customerID.UUID(), prod.ID, item.graceEndsAt, sourceID, now)
	if err != nil {
		return out, retagRenewalItemError(err, item.index, "customer_id")
	}
	effGrace := item.graceEndsAt
	out.Outcome = billing.AccessRenewalOutcomeScheduled
	out.GraceEndsAt = &effGrace
	out.ShortenedGrants = grace.ShortenedGrants
	if grace.GrantID != nil {
		gid := billing.EntitlementGrantID(*grace.GrantID)
		out.GrantID = &gid
	}

	if !item.discountID.IsZero() {
		existingID, wouldAttach, err := discounts.PreviewAttachByDiscountID(ctx, q, mid.UUID(), item.customerID.UUID(), item.discountID.UUID(), now)
		if err != nil {
			return out, retagRenewalItemError(err, item.index, "discount_id")
		}
		if existingID != nil {
			cdid := billing.CustomerDiscountID(*existingID)
			out.CustomerDiscountID = &cdid
		}
		out.DiscountAttached = wouldAttach
	}

	if notify {
		erased := false
		if cust, err := q.GetCustomer(ctx, gen.GetCustomerParams{MerchantID: mid.UUID(), ID: item.customerID.UUID()}); err == nil {
			erased = cust.ErasedAt != nil
		} else if !errors.Is(err, pgx.ErrNoRows) {
			return out, err
		}
		if !erased {
			alreadyForKey := false
			if key != "" {
				factID := renewalNoticeFactID(item.graceEndsAt, item.customerID.UUID(), prod.ID, key)
				exists, err := q.NotificationFactExists(ctx, gen.NotificationFactExistsParams{
					MerchantID: mid.UUID(),
					ID:         billingfact.EventID(factID),
				})
				if err != nil {
					return out, err
				}
				alreadyForKey = exists
			}
			if !alreadyForKey {
				noticeData := buildAccessRenewalNoticeData(prod, productName, item.graceEndsAt, item.price, item.discountedAmount)
				wouldChange, err := notificationinbox.WouldChange(ctx, q, item.customerID.UUID(), notice.AccessRenewalRequired, noticeData)
				if err != nil {
					return out, err
				}
				out.NoticeQueued = wouldChange
			}
		}
	}

	return out, nil
}

func (s *Service) applyAccessRenewalItem(
	ctx context.Context,
	mid billing.MerchantID,
	prod gen.BillingProduct,
	productName string,
	key, actor string,
	note *string,
	notify bool,
	item preparedRenewalItem,
	now time.Time,
) (billing.RequestAccessRenewalItemResult, error) {
	out := billing.RequestAccessRenewalItemResult{CustomerID: item.customerID}
	sourceID := renewalGrantSourceID(key, item.customerID.UUID())
	factID := renewalNoticeFactID(item.graceEndsAt, item.customerID.UUID(), prod.ID, key)

	err := s.rt.DB.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		txDB := s.rt.DB.NewWithPgxTx(tx)
		q := txDB.Gen(ctx)

		if err := db.EnsureCustomerRowQ(ctx, q, mid.UUID(), item.customerID.UUID()); err != nil {
			return err
		}

		// Preserve strict lock hierarchy:
		// draft checkout_session -> customer -> access timeline -> pinned open checkout_session -> discount -> eventlog.
		hasDraft := false
		if !item.discountID.IsZero() {
			if _, err := q.LockCheckoutDraft(ctx, gen.LockCheckoutDraftParams{
				MerchantID: mid.UUID(),
				CustomerID: item.customerID.UUID(),
			}); err == nil {
				hasDraft = true
			} else if !db.IsNotFound(err) {
				return err
			}
		}
		if err := entitlements.LockAccessTimeline(ctx, tx, item.customerID.String(), prod.ID); err != nil {
			return err
		}

		paid, err := q.CustomerHasLivePaidProductOwnership(ctx, gen.CustomerHasLivePaidProductOwnershipParams{
			MerchantID: mid.UUID(),
			CustomerID: item.customerID.UUID(),
			ProductID:  prod.ID,
			TierGroup:  prod.TierGroup,
			Now:        now,
		})
		if err != nil {
			return err
		}
		if paid {
			out.Outcome = billing.AccessRenewalOutcomeSkippedPaid
			return nil
		}

		grace, err := entitlements.ScheduleRenewalGraceTx(ctx, q, mid.UUID(), item.customerID.UUID(), prod.ID, item.graceEndsAt, sourceID, actor, note, now)
		if err != nil {
			return retagRenewalItemError(err, item.index, "customer_id")
		}
		effGrace := item.graceEndsAt
		out.Outcome = billing.AccessRenewalOutcomeScheduled
		out.GraceEndsAt = &effGrace
		out.ShortenedGrants = grace.ShortenedGrants
		if grace.GrantID != nil {
			gid := billing.EntitlementGrantID(*grace.GrantID)
			out.GrantID = &gid
		}

		if !item.discountID.IsZero() {
			cdRow, _, attached, err := discounts.AttachByDiscountIDTx(ctx, q, mid.UUID(), item.customerID.UUID(), item.discountID.UUID(), item.discountExpiresAt, hasDraft, true, now)
			if err != nil {
				return retagRenewalItemError(err, item.index, "discount_id")
			}
			cdid := billing.CustomerDiscountID(cdRow.ID)
			out.CustomerDiscountID = &cdid
			out.DiscountAttached = attached
		}

		if notify {
			cust, err := q.GetCustomer(ctx, gen.GetCustomerParams{MerchantID: mid.UUID(), ID: item.customerID.UUID()})
			if err != nil {
				return err
			}
			if cust.ErasedAt == nil {
				queued, err := recordAccessRenewalNoticeTx(ctx, q, mid.UUID(), item.customerID.UUID(), prod, productName, item.graceEndsAt, factID, item.price, item.discountedAmount, now)
				if err != nil {
					return err
				}
				out.NoticeQueued = queued
			}
		}

		if grace.Mutated {
			if err := jobargs.QueueCustomerConverge(ctx, txDB, mid, item.customerID.UUID()); err != nil {
				return err
			}
		}
		return nil
	})
	return out, err
}

func recordAccessRenewalNoticeTx(
	ctx context.Context,
	q *gen.Queries,
	merchantID, customerID uuid.UUID,
	prod gen.BillingProduct,
	productName string,
	graceEndsAt time.Time,
	factID uuid.UUID,
	resolvedPrice *gen.BillingPrice,
	discountedAmount *int64,
	now time.Time,
) (bool, error) {
	exists, err := q.NotificationFactExists(ctx, gen.NotificationFactExistsParams{
		MerchantID: merchantID,
		ID:         billingfact.EventID(factID),
	})
	if err != nil || exists {
		return false, err
	}
	noticeData := buildAccessRenewalNoticeData(prod, productName, graceEndsAt, resolvedPrice, discountedAmount)
	open, err := notificationinbox.Open(ctx, q, customerID, notice.Product(prod.ID, notice.AccessRenewalRequired))
	if err != nil {
		return false, err
	}
	if open {
		return notificationinbox.UpdateIfChanged(ctx, q, customerID, notice.AccessRenewalRequired, noticeData, now)
	}
	raw, err := json.Marshal(noticeData)
	if err != nil {
		return false, err
	}
	recordedAt, err := billingfact.Record(ctx, q, billingfact.Fact{
		ID:         factID,
		MerchantID: merchantID,
		CustomerID: customerID,
		EventType:  string(models.NotificationAccessRenewalRequired),
		Data:       raw,
		CreatedAt:  now,
	})
	return !recordedAt.IsZero(), err
}

func renewalGrantSourceID(key string, customerID uuid.UUID) string {
	return "renewal:" + key + ":" + customerID.String()
}

func renewalNoticeFactID(graceEndsAt time.Time, customerID, productID uuid.UUID, key string) uuid.UUID {
	return uuidutil.DerivedV7(graceEndsAt, customerID, uuidutil.Name("access-renewal", productID.String(), key))
}

func isActiveEngineRecurringPrice(pr gen.BillingPrice, now time.Time) bool {
	if pr.Archived || pr.DeletedAt != nil || pr.ProviderOwned || pr.Kind != "fixed" {
		return false
	}
	if pr.Amount == nil || *pr.Amount <= 0 || pr.Currency == nil || strings.TrimSpace(*pr.Currency) == "" {
		return false
	}
	hasInterval := (pr.BillingIntervalMonths != nil && *pr.BillingIntervalMonths > 0) ||
		(pr.BillingIntervalHours != nil && *pr.BillingIntervalHours > 0)
	if !hasInterval {
		return false
	}
	if pr.EffectiveFrom != nil && pr.EffectiveFrom.After(now) {
		return false
	}
	if pr.EffectiveUntil != nil && !pr.EffectiveUntil.After(now) {
		return false
	}
	return true
}

func validateRenewalDiscount(d gen.BillingDiscount, prod gen.BillingProduct, resolvedPrice *gen.BillingPrice, activeRecurringIDs map[uuid.UUID]struct{}, now time.Time, param string) (*int64, error) {
	if d.Status != string(billing.DiscountStatusActive) {
		return nil, apperr.New(http.StatusBadRequest, billing.CodeDiscountInvalid, "Cannot attach an archived discount.").WithParam(param)
	}
	if d.RedeemBy != nil && !d.RedeemBy.After(now) {
		return nil, apperr.New(http.StatusBadRequest, billing.CodeDiscountExpired, "Discount has expired.").WithParam(param)
	}
	scoped := len(d.AppliesToProductIds) > 0 || len(d.AppliesToPriceIds) > 0
	if resolvedPrice != nil {
		if scoped && !slices.Contains(d.AppliesToProductIds, prod.ID) && !slices.Contains(d.AppliesToPriceIds, resolvedPrice.ID) {
			return nil, apperr.New(http.StatusBadRequest, billing.CodeDiscountNotApplicable, "Discount does not apply to this product or price.").WithParam(param)
		}
		terms := discounts.Terms{
			Kind:                billing.DiscountKind(d.Kind),
			Amount:              d.Amount,
			Currency:            d.Currency,
			AppliesToProductIDs: d.AppliesToProductIds,
			AppliesToPriceIDs:   d.AppliesToPriceIds,
		}
		if d.PercentBps != nil {
			bps := int(*d.PercentBps)
			terms.PercentBps = &bps
		}
		alloc, err := discounts.Allocate(*resolvedPrice.Currency, []discounts.LineTarget{{
			ProductID: prod.ID,
			PriceID:   resolvedPrice.ID,
			Amount:    *resolvedPrice.Amount,
		}}, terms)
		if err != nil {
			var ae *apperr.Error
			if errors.As(err, &ae) {
				return nil, apperr.New(ae.Status, ae.Code, ae.Message).WithParam(param)
			}
			return nil, err
		}
		if alloc.Total == 0 && d.Duration == string(billing.DiscountDurationForever) {
			return nil, apperr.New(http.StatusBadRequest, billing.CodeDiscountNotApplicable, "A forever 100% discount cannot be applied to a recurring subscription.").WithParam(param)
		}
		if alloc.DiscountAmount > 0 {
			total := alloc.Total
			return &total, nil
		}
		return nil, nil
	}
	if scoped && !slices.Contains(d.AppliesToProductIds, prod.ID) {
		matchesProductPrice := false
		for _, pid := range d.AppliesToPriceIds {
			if _, ok := activeRecurringIDs[pid]; ok {
				matchesProductPrice = true
				break
			}
		}
		if !matchesProductPrice {
			return nil, apperr.New(http.StatusBadRequest, billing.CodeDiscountNotApplicable, "Discount does not apply to this product.").WithParam(param)
		}
	}
	return nil, nil
}

func buildAccessRenewalNoticeData(prod gen.BillingProduct, productName string, graceEndsAt time.Time, resolvedPrice *gen.BillingPrice, discountedAmount *int64) models.NotificationData {
	endsAt := graceEndsAt.UTC()
	data := models.NotificationData{
		ProductID:      billing.ProductID(prod.ID),
		ProductName:    productName,
		EndedAt:        &endsAt,
		RecoveryAction: billing.NotificationRecoveryResubscribe,
	}
	if resolvedPrice != nil && resolvedPrice.Amount != nil && resolvedPrice.Currency != nil {
		data.Currency = catalogwire.Currency(*resolvedPrice.Currency)
		if resolvedPrice.BillingIntervalMonths != nil {
			m := int(*resolvedPrice.BillingIntervalMonths)
			data.BillingIntervalMonths = &m
		}
		if resolvedPrice.BillingIntervalHours != nil {
			h := int(*resolvedPrice.BillingIntervalHours)
			data.BillingIntervalHours = &h
		}
		if discountedAmount != nil && *discountedAmount < *resolvedPrice.Amount {
			amt := *discountedAmount
			old := *resolvedPrice.Amount
			data.Amount = &amt
			data.OldAmount = &old
		} else {
			amt := *resolvedPrice.Amount
			data.Amount = &amt
		}
	}
	return data
}

func retagRenewalItemError(err error, index int, fallbackField string) error {
	var ae *apperr.Error
	if !errors.As(err, &ae) {
		return err
	}
	field := ae.Param
	if field == "" {
		field = fallbackField
	}
	return apperr.New(ae.Status, ae.Code, ae.Message).WithParam(apperr.ItemParam(index, field))
}
