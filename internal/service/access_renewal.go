package service

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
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
	"github.com/open-rails/openrails/internal/controls"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/jobargs"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/modules/discounts"
	"github.com/open-rails/openrails/internal/modules/entitlements"
	"github.com/open-rails/openrails/internal/modules/idempotency"
	"github.com/open-rails/openrails/internal/notice"
	"github.com/open-rails/openrails/internal/notificationinbox"
	"github.com/open-rails/openrails/internal/shared/apperr"
	"github.com/open-rails/openrails/internal/shared/uuidutil"
)

// maxRenewalIdempotencyKeyBytes leaves room for "renewal:<key>:<customer-uuid>"
// inside billing.product_access.source_id's 255-byte CHECK bound.
const (
	maxRenewalIdempotencyKeyBytes = 200
	accessRenewalIdempotencyOp    = "entitlements.request_renewal"
)

type preparedRenewalItem struct {
	index             int
	customerID        billing.CustomerID
	graceEndsAt       time.Time
	discountID        billing.DiscountID
	discount          *gen.BillingDiscount
	discountExpiresAt *time.Time // nil: the customer's deadline
	price             *gen.BillingPrice
	discountedAmount  *int64
}

type accessRenewalReplay struct {
	Digest   string                              `json:"digest"`
	Response *billing.RequestAccessRenewalResult `json:"response"`
}

type accessRenewalDigestPayload struct {
	ProductID   string                    `json:"product_id"`
	GraceEndsAt string                    `json:"grace_ends_at"`
	Notify      bool                      `json:"notify"`
	Note        *string                   `json:"note,omitempty"`
	Items       []accessRenewalDigestItem `json:"items"`
}

type accessRenewalDigestItem struct {
	CustomerID        string  `json:"customer_id"`
	GraceEndsAt       *string `json:"grace_ends_at,omitempty"`
	DiscountID        string  `json:"discount_id,omitempty"`
	DiscountExpiresAt *string `json:"discount_expires_at,omitempty"`
	PriceID           string  `json:"price_id,omitempty"`
}

// RequestAccessRenewal ends the free access p.Items' customers hold to
// p.ProductID at their deadline, in one transaction, optionally attaching a
// discount and queuing an access_renewal_required notice
// (billing.AccessRenewalOutcome is what each may answer). With p.DryRun it
// computes the same answer and writes nothing.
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
	if p.GraceEndsAt.IsZero() {
		return nil, apperr.Invalidf("grace_ends_at is required").WithParam("grace_ends_at")
	}
	graceEndsAt := p.GraceEndsAt.UTC().Truncate(time.Microsecond)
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
		if item.DiscountExpiresAt != nil && item.DiscountID.IsZero() {
			return nil, apperr.Invalidf("discount_expires_at requires discount_id").WithParam(param("discount_expires_at"))
		}
		if !item.DiscountID.IsZero() {
			discountIDSet[item.DiscountID.UUID()] = struct{}{}
		}
		if !item.PriceID.IsZero() {
			priceIDSet[item.PriceID.String()] = struct{}{}
		}
	}

	notify := true
	if p.Notify != nil {
		notify = *p.Notify
	}

	digest, err := accessRenewalRequestDigest(p.ProductID, graceEndsAt, notify, note, p.Items)
	if err != nil {
		return nil, err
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

	if !p.DryRun {
		if s.rt.Idempotency == nil {
			return nil, apperr.New(http.StatusServiceUnavailable, billing.CodeServiceUnavailable, "idempotency service unavailable")
		}
		// Fast-path replay check before time-sensitive validations so replaying
		// a completed key still returns its stored answer even after time moves
		// past grace_ends_at or discount expiry, and reusing a key with any
		// differing parameter immediately returns 422 idempotency_key_reused.
		if rec, err := s.rt.Idempotency.Get(ctx, accessRenewalIdempotencyOp, key); err != nil {
			return nil, fmt.Errorf("read idempotency key: %w", err)
		} else if rec != nil && rec.Status == idempotency.StatusSucceeded {
			return replayAccessRenewal(rec, digest)
		}
		// Access must not end while the email that says so is held.
		if notify {
			posture, err := (controls.View{DB: s.rt.DB}).Read(ctx, mid.UUID())
			if err != nil {
				return nil, fmt.Errorf("read merchant controls: %w", err)
			}
			if posture.ReadOnly() {
				return nil, apperr.New(http.StatusServiceUnavailable, billing.CodeProviderWritesDisabled,
					"the merchant's writes are readonly, which holds the email customers must get before their access ends: "+posture.Reason).WithParam("notify")
			}
		}
	}

	now := s.now().UTC().Truncate(time.Microsecond)
	earliest := now.Add(billing.MinAccessRenewalGrace)
	if graceEndsAt.Before(earliest) {
		return nil, apperr.Invalidf("grace_ends_at must be at least %d hours ahead", int(billing.MinAccessRenewalGrace.Hours())).WithParam("grace_ends_at")
	}
	for i, item := range p.Items {
		param := func(field string) string { return apperr.ItemParam(i, field) }
		if item.GraceEndsAt != nil {
			if item.GraceEndsAt.UTC().Truncate(time.Microsecond).Before(earliest) {
				return nil, apperr.Invalidf("grace_ends_at must be at least %d hours ahead", int(billing.MinAccessRenewalGrace.Hours())).WithParam(param("grace_ends_at"))
			}
		}
		if item.DiscountExpiresAt != nil {
			exp := item.DiscountExpiresAt.UTC().Truncate(time.Microsecond)
			if !exp.After(now) {
				return nil, apperr.Invalidf("discount_expires_at must be in the future").WithParam(param("discount_expires_at"))
			}
		}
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
			discountRow      *gen.BillingDiscount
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
			dCopy := d
			discountRow = &dCopy
			if item.DiscountExpiresAt != nil {
				exp := item.DiscountExpiresAt.UTC().Truncate(time.Microsecond)
				discountExp = &exp
			}
		}
		prepared[i] = preparedRenewalItem{
			index:             i,
			customerID:        item.CustomerID,
			graceEndsAt:       effectiveGrace,
			discountID:        item.DiscountID,
			discount:          discountRow,
			discountExpiresAt: discountExp,
			price:             resolvedPrice,
			discountedAmount:  discountedAmount,
		}
	}

	if p.DryRun {
		results := make([]billing.RequestAccessRenewalItemResult, len(prepared))
		for i, item := range prepared {
			res, err := s.previewAccessRenewalItem(ctx, q, mid, prod, productName, key, notify, item, now)
			if err != nil {
				return nil, err
			}
			results[i] = res
		}
		return &billing.RequestAccessRenewalResult{
			DryRun:      true,
			GraceEndsAt: graceEndsAt,
			Items:       results,
		}, nil
	}

	claim, rec, err := s.rt.Idempotency.Begin(ctx, accessRenewalIdempotencyOp, key)
	if err != nil {
		return nil, fmt.Errorf("claim idempotency key: %w", err)
	}
	if claim == nil {
		if rec != nil && rec.Status == idempotency.StatusSucceeded {
			return replayAccessRenewal(rec, digest)
		}
		return nil, apperr.New(http.StatusConflict, billing.CodeIdempotencyKeyInUse, "request with this Idempotency-Key is in progress").WithParam("Idempotency-Key")
	}

	work, stop := claim.Hold(ctx)
	res, err := s.applyAccessRenewalBatch(work, claim, digest, mid, prod, productName, graceEndsAt, key, staff.Subject, note, notify, prepared, now)
	stop()
	if err != nil {
		if errors.Is(err, idempotency.ErrClaimLost) || errors.Is(context.Cause(work), idempotency.ErrClaimLost) {
			return nil, apperr.New(http.StatusConflict, billing.CodeIdempotencyKeyInUse, "request with this Idempotency-Key lost its claim; retry").WithParam("Idempotency-Key")
		}
		_ = claim.Fail(ctx, err)
		return nil, err
	}
	return res, nil
}

// discountUntil is when the item's discount is claimable until, for a customer
// whose access ends at deadline.
func (i preparedRenewalItem) discountUntil(deadline time.Time) *time.Time {
	if i.discountExpiresAt != nil {
		return i.discountExpiresAt
	}
	return &deadline
}

// renewalItemResult is what plan answers for customer.
func renewalItemResult(customer billing.CustomerID, plan entitlements.RenewalPlan) billing.RequestAccessRenewalItemResult {
	out := billing.RequestAccessRenewalItemResult{CustomerID: customer, Outcome: plan.Outcome, CutGrants: make([]billing.AccessRenewalCutGrant, len(plan.Cut))}
	if !plan.Deadline.IsZero() {
		deadline := plan.Deadline.UTC()
		out.GraceEndsAt = &deadline
	}
	if plan.Grant != nil {
		id := billing.EntitlementGrantID(*plan.Grant)
		out.GrantID = &id
	}
	for i, g := range plan.Cut {
		out.CutGrants[i] = billing.AccessRenewalCutGrant{GrantID: billing.EntitlementGrantID(g.ID), Reason: billing.GrantReason(models.DerefStr(g.GrantReason)), Note: g.Note, EndsAt: g.EndsAt}
	}
	return out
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
	sourceID := ""
	if key != "" {
		sourceID = entitlements.RenewalSourceID(key, item.customerID.UUID())
	}
	plan, err := entitlements.PlanRenewalFor(ctx, q, item.customerID.UUID(), prod, item.graceEndsAt, sourceID, now)
	if err != nil {
		return billing.RequestAccessRenewalItemResult{}, retagRenewalItemError(err, item.index, "customer_id")
	}
	out := renewalItemResult(item.customerID, plan)
	if plan.Outcome == billing.AccessRenewalOutcomeGraceKept {
		if !notify {
			return out, nil
		}
		erased, err := isCustomerErased(ctx, q, mid.UUID(), item.customerID.UUID())
		if err != nil || erased {
			return out, err
		}
		if key != "" {
			factID := renewalNoticeFactID(plan.Deadline, item.customerID.UUID(), prod.ID, key)
			exists, err := q.NotificationFactExists(ctx, gen.NotificationFactExistsParams{
				MerchantID: mid.UUID(),
				ID:         billingfact.EventID(factID),
			})
			if err != nil || exists {
				return out, err
			}
		}
		open, err := notificationinbox.OpenAccessRenewals(ctx, q, item.customerID.UUID(), prod.ID)
		if err != nil {
			return out, err
		}
		out.NoticeQueued = !hasOpenRenewalNoticeForDeadline(open, plan.Deadline)
		return out, nil
	}
	if plan.Outcome != billing.AccessRenewalOutcomeScheduled {
		return out, nil
	}

	var effectiveDiscountExp *time.Time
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
		if item.discount != nil {
			effectiveDiscountExp = discounts.ClampExpiresAt(item.discountUntil(plan.Deadline), item.discount.RedeemBy)
		}
	}

	if notify {
		erased, err := isCustomerErased(ctx, q, mid.UUID(), item.customerID.UUID())
		if err != nil || erased {
			return out, err
		}
		alreadyForKey := false
		if key != "" {
			factID := renewalNoticeFactID(plan.Deadline, item.customerID.UUID(), prod.ID, key)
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
			noticeData := buildAccessRenewalNoticeData(prod, productName, plan.Deadline, item.price, item.discountedAmount, item.discount, effectiveDiscountExp)
			open, err := notificationinbox.OpenAccessRenewals(ctx, q, item.customerID.UUID(), prod.ID)
			if err != nil {
				return out, err
			}
			out.NoticeQueued = !slices.ContainsFunc(open, func(a notificationinbox.AccessRenewal) bool {
				return a.Ref.Kind == notice.AccessRenewalRequired && a.Shows(noticeData)
			})
		}
	}

	return out, nil
}

func (s *Service) applyAccessRenewalBatch(
	ctx context.Context,
	claim *idempotency.Claim,
	digest string,
	mid billing.MerchantID,
	prod gen.BillingProduct,
	productName string,
	graceEndsAt time.Time,
	key, actor string,
	note *string,
	notify bool,
	prepared []preparedRenewalItem,
	now time.Time,
) (*billing.RequestAccessRenewalResult, error) {
	// Acquire all locks in strict global hierarchy across the entire batch to
	// avoid deadlocks with concurrent batches, checkout, or discount endpoints:
	//   1. LockCheckoutDraft (sorted customer UUID, items with discount)
	//   2. LockAccessTimeline = LockCustomerForSpend + advisory timeline lock (sorted customer UUID)
	//   3. LockCheckoutSession on any pinned open sessions (sorted session UUID)
	//   4. LockDiscountsForRead (sorted discount UUID, matching AttachByDiscountIDTx lock strength)
	//   5. Per-item mutations (product_access + customer_discounts)
	//   6. Notice facts (locks eventlog_streams last)
	//   7. River converge jobs + CompleteInTx
	byCustomer := slices.Clone(prepared)
	slices.SortFunc(byCustomer, func(a, b preparedRenewalItem) int {
		au, bu := a.customerID.UUID(), b.customerID.UUID()
		return bytes.Compare(au[:], bu[:])
	})

	var res *billing.RequestAccessRenewalResult
	err := s.rt.DB.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		txDB := s.rt.DB.NewWithPgxTx(tx)
		q := txDB.Gen(ctx)

		// Phase 1: lock checkout drafts for customers receiving discounts.
		hasDraft := make(map[uuid.UUID]bool, len(byCustomer))
		for _, item := range byCustomer {
			if item.discountID.IsZero() {
				continue
			}
			if _, err := q.LockCheckoutDraft(ctx, gen.LockCheckoutDraftParams{
				MerchantID: mid.UUID(),
				CustomerID: item.customerID.UUID(),
			}); err == nil {
				hasDraft[item.customerID.UUID()] = true
			} else if !db.IsNotFound(err) {
				return err
			}
		}

		// Phase 2: lock customer spend mutex + access timeline in sorted customer UUID order.
		for _, item := range byCustomer {
			// A customer OpenRails has no row of holds nothing to end.
			if err := entitlements.LockAccessTimeline(ctx, tx, item.customerID.String(), prod.ID); err != nil && !db.IsNotFound(err) {
				return err
			}
		}

		// Phase 3: lock any pinned open checkout sessions in sorted session UUID order.
		var pinnedSessionIDs []uuid.UUID
		for _, item := range byCustomer {
			if item.discountID.IsZero() {
				continue
			}
			preExisting, err := q.GetActiveCustomerDiscountByDiscount(ctx, gen.GetActiveCustomerDiscountByDiscountParams{
				MerchantID: mid.UUID(),
				CustomerID: item.customerID.UUID(),
				DiscountID: item.discountID.UUID(),
			})
			if err == nil && preExisting.CheckoutSessionID != nil {
				pinnedSessionIDs = append(pinnedSessionIDs, *preExisting.CheckoutSessionID)
			} else if err != nil && !db.IsNotFound(err) {
				return err
			}
		}
		if len(pinnedSessionIDs) > 0 {
			slices.SortFunc(pinnedSessionIDs, func(a, b uuid.UUID) int {
				return bytes.Compare(a[:], b[:])
			})
			pinnedSessionIDs = slices.Compact(pinnedSessionIDs)
			for _, sid := range pinnedSessionIDs {
				if _, err := q.LockCheckoutSession(ctx, gen.LockCheckoutSessionParams{
					MerchantID: mid.UUID(),
					ID:         sid,
				}); err != nil && !db.IsNotFound(err) {
					return err
				}
			}
		}

		// Phase 4: lock all referenced discounts in sorted discount UUID order.
		var discountIDs []uuid.UUID
		for _, item := range byCustomer {
			if !item.discountID.IsZero() {
				discountIDs = append(discountIDs, item.discountID.UUID())
			}
		}
		if len(discountIDs) > 0 {
			if _, err := discounts.LockDiscountsForRead(ctx, q, mid.UUID(), discountIDs); err != nil {
				return err
			}
		}

		// Phase 5: apply grant bounding/creation and discount attachment in request order.
		type noticeSpec struct {
			item              preparedRenewalItem
			deadline          time.Time
			discountedAmount  *int64
			discount          *gen.BillingDiscount
			discountExpiresAt *time.Time
			onlyIfUnnotified  bool
		}
		results := make([]billing.RequestAccessRenewalItemResult, len(prepared))
		noticeQueue := make([]noticeSpec, 0, len(prepared))
		mutatedCustomers := make([]uuid.UUID, 0, len(prepared))

		for _, item := range prepared {
			sourceID := entitlements.RenewalSourceID(key, item.customerID.UUID())
			plan, err := entitlements.PlanRenewalFor(ctx, q, item.customerID.UUID(), prod, item.graceEndsAt, sourceID, now)
			if err != nil {
				return retagRenewalItemError(err, item.index, "customer_id")
			}
			out := renewalItemResult(item.customerID, plan)
			if plan.Outcome == billing.AccessRenewalOutcomeGraceKept {
				results[item.index] = out
				if notify {
					discAmt, discRow, discExp, err := keptGraceDiscount(ctx, q, mid.UUID(), item, now)
					if err != nil {
						return err
					}
					noticeQueue = append(noticeQueue, noticeSpec{
						item:              item,
						deadline:          plan.Deadline,
						discountedAmount:  discAmt,
						discount:          discRow,
						discountExpiresAt: discExp,
						onlyIfUnnotified:  true,
					})
				}
				continue
			}
			if plan.Outcome != billing.AccessRenewalOutcomeScheduled {
				results[item.index] = out
				continue
			}
			granted, changed, err := entitlements.ApplyRenewal(ctx, q, item.customerID.UUID(), prod, plan, sourceID, actor, note, now)
			if err != nil {
				return err
			}
			grantID := billing.EntitlementGrantID(granted)
			out.GrantID = &grantID
			if changed {
				mutatedCustomers = append(mutatedCustomers, item.customerID.UUID())
			}

			var (
				attachedDiscount *gen.BillingDiscount
				effectiveDiscExp *time.Time
				discountedAmount *int64
			)
			if !item.discountID.IsZero() {
				cdRow, dRow, attached, err := discounts.AttachByDiscountIDTx(ctx, q, mid.UUID(), item.customerID.UUID(), item.discountID.UUID(), item.discountUntil(plan.Deadline), hasDraft[item.customerID.UUID()], true, now)
				if err != nil {
					return retagRenewalItemError(err, item.index, "discount_id")
				}
				cdid := billing.CustomerDiscountID(cdRow.ID)
				out.CustomerDiscountID = &cdid
				out.DiscountAttached = attached
				dCopy := dRow
				attachedDiscount = &dCopy
				effectiveDiscExp = discounts.ClampExpiresAt(cdRow.ExpiresAt, dRow.RedeemBy)
				discountedAmount = item.discountedAmount
			}

			results[item.index] = out
			noticeQueue = append(noticeQueue, noticeSpec{
				item:              item,
				deadline:          plan.Deadline,
				discountedAmount:  discountedAmount,
				discount:          attachedDiscount,
				discountExpiresAt: effectiveDiscExp,
			})
		}

		// Phase 6: record notices last so eventlog_streams is locked after all
		// customer, access, checkout, and discount locks.
		for _, ns := range noticeQueue {
			if !notify {
				// An earlier wave's notice must not go on showing another deadline.
				if err := entitlements.ResolveOutlastedRenewals(ctx, q, mid.UUID(), []uuid.UUID{ns.item.customerID.UUID()}, now); err != nil {
					return err
				}
				continue
			}
			cust, err := q.GetCustomer(ctx, gen.GetCustomerParams{MerchantID: mid.UUID(), ID: ns.item.customerID.UUID()})
			if err != nil {
				return err
			}
			if cust.ErasedAt != nil {
				continue
			}
			if ns.onlyIfUnnotified {
				open, err := notificationinbox.OpenAccessRenewals(ctx, q, ns.item.customerID.UUID(), prod.ID)
				if err != nil {
					return err
				}
				if hasOpenRenewalNoticeForDeadline(open, ns.deadline) {
					continue
				}
			}
			factID := renewalNoticeFactID(ns.deadline, ns.item.customerID.UUID(), prod.ID, key)
			queued, err := recordAccessRenewalNoticeTx(ctx, q, mid.UUID(), ns.item.customerID.UUID(), prod, productName, ns.deadline, factID, ns.item.price, ns.discountedAmount, ns.discount, ns.discountExpiresAt, now)
			if err != nil {
				return err
			}
			results[ns.item.index].NoticeQueued = queued
		}

		// Phase 7: enqueue customer converge jobs for mutated customers.
		for _, cid := range mutatedCustomers {
			if err := jobargs.QueueCustomerConverge(ctx, txDB, mid, cid); err != nil {
				return err
			}
		}

		// Phase 8: atomically complete the idempotency record inside the same tx.
		batchRes := &billing.RequestAccessRenewalResult{
			DryRun:      false,
			GraceEndsAt: graceEndsAt,
			Items:       results,
		}
		stored, err := json.Marshal(accessRenewalReplay{Digest: digest, Response: batchRes})
		if err != nil {
			return err
		}
		if err := claim.CompleteInTx(ctx, tx, stored); err != nil {
			return err
		}
		res = batchRes
		return nil
	})
	if err != nil {
		return nil, err
	}
	return res, nil
}

func replayAccessRenewal(rec *idempotency.Record, digest string) (*billing.RequestAccessRenewalResult, error) {
	var stored accessRenewalReplay
	if err := json.Unmarshal(rec.Result, &stored); err != nil {
		return nil, fmt.Errorf("read idempotency key: %w", err)
	}
	if stored.Digest != digest {
		return nil, apperr.New(http.StatusUnprocessableEntity, billing.CodeIdempotencyKeyReused, "the Idempotency-Key was first sent with different parameters").WithParam("Idempotency-Key")
	}
	if stored.Response == nil {
		return nil, errors.New("idempotency record holds no answer")
	}
	return stored.Response, nil
}

func accessRenewalRequestDigest(productID billing.ProductID, graceEndsAt time.Time, notify bool, note *string, items []billing.RequestAccessRenewalItem) (string, error) {
	normItems := make([]accessRenewalDigestItem, len(items))
	for i, item := range items {
		di := accessRenewalDigestItem{
			CustomerID: item.CustomerID.String(),
		}
		if item.GraceEndsAt != nil {
			s := item.GraceEndsAt.UTC().Truncate(time.Microsecond).Format(time.RFC3339Nano)
			di.GraceEndsAt = &s
		}
		if !item.DiscountID.IsZero() {
			di.DiscountID = item.DiscountID.String()
		}
		if item.DiscountExpiresAt != nil {
			s := item.DiscountExpiresAt.UTC().Truncate(time.Microsecond).Format(time.RFC3339Nano)
			di.DiscountExpiresAt = &s
		}
		if !item.PriceID.IsZero() {
			di.PriceID = item.PriceID.String()
		}
		normItems[i] = di
	}
	raw, err := json.Marshal(accessRenewalDigestPayload{
		ProductID:   productID.String(),
		GraceEndsAt: graceEndsAt.UTC().Truncate(time.Microsecond).Format(time.RFC3339Nano),
		Notify:      notify,
		Note:        note,
		Items:       normItems,
	})
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:]), nil
}

// recordAccessRenewalNoticeTx tells the customer their deadline unless their
// notice already shows it. A later wave's deadline is a new notice, emailed
// like the first, and withdraws the one of the deadline before.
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
	discount *gen.BillingDiscount,
	discountExpiresAt *time.Time,
	now time.Time,
) (bool, error) {
	exists, err := q.NotificationFactExists(ctx, gen.NotificationFactExistsParams{
		MerchantID: merchantID,
		ID:         billingfact.EventID(factID),
	})
	if err != nil || exists {
		return false, err
	}
	noticeData := buildAccessRenewalNoticeData(prod, productName, graceEndsAt, resolvedPrice, discountedAmount, discount, discountExpiresAt)
	open, err := notificationinbox.OpenAccessRenewals(ctx, q, customerID, prod.ID)
	if err != nil {
		return false, err
	}
	var stale []notice.Ref
	for _, a := range open {
		if a.Ref.Kind == notice.AccessRenewalRequired && a.Shows(noticeData) {
			return false, nil
		}
		stale = append(stale, a.Ref)
	}
	if err := notificationinbox.Resolve(ctx, q, customerID, now, stale...); err != nil {
		return false, err
	}
	noticeData.NoticeID = factID.String()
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
	if d.Duration == string(billing.DiscountDurationForever) &&
		d.Kind == string(billing.DiscountKindPercent) &&
		d.PercentBps != nil && *d.PercentBps >= 10000 {
		return nil, apperr.New(http.StatusBadRequest, billing.CodeDiscountNotApplicable, "A forever 100% discount cannot be applied to a recurring subscription.").WithParam(param)
	}
	scoped := len(d.AppliesToProductIds) > 0 || len(d.AppliesToPriceIds) > 0
	if resolvedPrice != nil {
		if scoped && !slices.Contains(d.AppliesToProductIds, prod.ID) && !slices.Contains(d.AppliesToPriceIds, resolvedPrice.ID) {
			return nil, apperr.New(http.StatusBadRequest, billing.CodeDiscountNotApplicable, "Discount does not apply to this product or price.").WithParam(param)
		}
		if err := discounts.CheckMinimum(d, *resolvedPrice.Currency, *resolvedPrice.Amount); err != nil {
			return nil, retagDiscountError(err, param)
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
			return nil, retagDiscountError(err, param)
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

func retagDiscountError(err error, param string) error {
	var ae *apperr.Error
	if errors.As(err, &ae) {
		return apperr.New(ae.Status, ae.Code, ae.Message).WithParam(param)
	}
	return err
}

func buildAccessRenewalNoticeData(
	prod gen.BillingProduct,
	productName string,
	graceEndsAt time.Time,
	resolvedPrice *gen.BillingPrice,
	discountedAmount *int64,
	discount *gen.BillingDiscount,
	discountExpiresAt *time.Time,
) models.NotificationData {
	endsAt := graceEndsAt.UTC()
	data := models.NotificationData{
		ProductID:      billing.ProductID(prod.ID),
		ProductName:    productName,
		EndedAt:        &endsAt,
		RecoveryAction: billing.NotificationRecoveryResubscribe,
	}
	if discount != nil {
		data.DiscountID = billing.DiscountID(discount.ID)
		data.DiscountDuration, data.DiscountDurationCycles = billing.DiscountDuration(discount.Duration), models.DerefIntPtr(discount.DurationCycles)
		if discountExpiresAt != nil {
			exp := discountExpiresAt.UTC()
			data.DiscountExpiresAt = &exp
		}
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

func isCustomerErased(ctx context.Context, q *gen.Queries, merchantID, customerID uuid.UUID) (bool, error) {
	cust, err := q.GetCustomer(ctx, gen.GetCustomerParams{MerchantID: merchantID, ID: customerID})
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return cust.ErasedAt != nil, nil
}

func hasOpenRenewalNoticeForDeadline(open []notificationinbox.AccessRenewal, deadline time.Time) bool {
	return slices.ContainsFunc(open, func(a notificationinbox.AccessRenewal) bool {
		return a.Ref.Kind == notice.AccessRenewalRequired && a.Ref.EndsAt.Equal(deadline)
	})
}

// keptGraceDiscount resolves whether item's named discount is already active
// and unexpired on customer, so a kept-grace notice never quotes an unattached
// offer from the later wave.
func keptGraceDiscount(ctx context.Context, q *gen.Queries, merchantID uuid.UUID, item preparedRenewalItem, now time.Time) (*int64, *gen.BillingDiscount, *time.Time, error) {
	if item.discountID.IsZero() || item.discount == nil {
		return nil, nil, nil, nil
	}
	cd, err := q.GetActiveCustomerDiscountByDiscount(ctx, gen.GetActiveCustomerDiscountByDiscountParams{
		MerchantID: merchantID,
		CustomerID: item.customerID.UUID(),
		DiscountID: item.discountID.UUID(),
	})
	if db.IsNotFound(err) {
		return nil, nil, nil, nil
	}
	if err != nil {
		return nil, nil, nil, err
	}
	if cd.Status != string(billing.CustomerDiscountStatusActive) || (cd.ExpiresAt != nil && !cd.ExpiresAt.After(now)) {
		return nil, nil, nil, nil
	}
	return item.discountedAmount, item.discount, discounts.ClampExpiresAt(cd.ExpiresAt, item.discount.RedeemBy), nil
}

func retagRenewalItemError(err error, index int, fallbackField string) error {
	var ae *apperr.Error
	if !errors.As(err, &ae) {
		return err
	}
	if errors.Is(err, entitlements.ErrGrantedWindowRemoved) {
		return apperr.New(ae.Status, ae.Code, ae.Message).WithParam("Idempotency-Key")
	}
	if ae.Code == billing.CodeIdempotencyKeyReused || ae.Code == billing.CodeIdempotencyKeyInUse {
		if ae.Param == "" {
			return apperr.New(ae.Status, ae.Code, ae.Message).WithParam("Idempotency-Key")
		}
		return err
	}
	field := ae.Param
	if field == "" {
		field = fallbackField
	} else if field == "discount" {
		field = "discount_id"
	}
	return apperr.New(ae.Status, ae.Code, ae.Message).WithParam(apperr.ItemParam(index, field))
}
