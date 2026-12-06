package service

import (
	"context"
	"errors"
	"fmt"
	"math"
	"net/http"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/billingauth"
	"github.com/open-rails/openrails/internal/cardguard"
	"github.com/open-rails/openrails/internal/catalogrules"
	"github.com/open-rails/openrails/internal/catalogrules/syntax"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/modules/entitlements"
	"github.com/open-rails/openrails/internal/modules/productaccess"
	"github.com/open-rails/openrails/internal/pagination"
	"github.com/open-rails/openrails/internal/shared/apperr"
	"github.com/open-rails/openrails/internal/shared/uuidutil"
)

// RequireIdempotencyKey is a write's Idempotency-Key, trimmed: 1 to 255
// bytes, never card data. Every keyed write checks its key with it.
func RequireIdempotencyKey(key string) (string, error) {
	key, err := requestKey(key)
	if err == nil && cardguard.ContainsPAN(key) {
		err = apperr.Invalidf("Idempotency-Key must not contain card data").WithParam("Idempotency-Key")
	}
	return key, err
}

// RequireIdempotencyKeyQuery is a GET collection read's idempotency_key query
// parameter, trimmed: 1 to 255 bytes, never card data.
func RequireIdempotencyKeyQuery(key string) (string, error) {
	key = strings.TrimSpace(key)
	switch {
	case key == "":
		return "", apperr.New(http.StatusBadRequest, billing.CodeIdempotencyKeyRequired, "The operation needs an idempotency_key query parameter.").WithParam("idempotency_key")
	case len(key) > 255:
		return "", apperr.Invalidf("idempotency_key is 1 to 255 bytes").WithParam("idempotency_key")
	case cardguard.ContainsPAN(key):
		return "", apperr.Invalidf("idempotency_key must not contain card data").WithParam("idempotency_key")
	}
	return key, nil
}

// requestKey is a key's length rule alone: a strict admission's request id.
func requestKey(key string) (string, error) {
	key = strings.TrimSpace(key)
	switch {
	case key == "":
		return "", apperr.New(http.StatusBadRequest, billing.CodeIdempotencyKeyRequired, "The operation needs an Idempotency-Key header.")
	case len(key) > 255:
		return "", apperr.Invalidf("Idempotency-Key is 1 to 255 bytes").WithParam("Idempotency-Key")
	}
	return key, nil
}

// CheckEntitlements is the content gate: which of p.Entitlements the
// customer holds and the keys it holds under each prefix, at p.At (zero:
// now), with each key's tenure when p.Tenure asks.
func (s *Service) CheckEntitlements(ctx context.Context, p billing.CheckEntitlementsParams) (*billing.EntitlementCheck, error) {
	if p.CustomerID.IsZero() {
		return nil, apperr.Invalidf("valid customer_id required").WithParam("customer_id")
	}
	ctx, release, err := s.pin(ctx)
	if err != nil {
		return nil, err
	}
	defer release()
	out, err := s.rt.EntitlementService.Check(ctx, p.CustomerID.UUID(), p)
	if err != nil || !p.Tenure {
		return &out, err
	}
	if len(p.Entitlements) == 0 {
		out.Tenure = map[string]int64{}
		return &out, nil
	}
	tenure, err := s.AccessTenure(ctx, p.CustomerID, billing.GetAccessTenureParams{Entitlements: p.Entitlements, At: p.At})
	if err != nil {
		return nil, err
	}
	out.Tenure = tenure.Seconds
	return &out, nil
}

// AccessTenure is the customer's elapsed access to each key, in whole
// seconds, as of p.At (zero: now; never the future).
func (s *Service) AccessTenure(ctx context.Context, customer billing.CustomerID, p billing.GetAccessTenureParams) (*billing.AccessTenure, error) {
	keys := p.Entitlements
	if len(keys) == 0 || len(keys) > billing.MaxEntitlementChecks {
		return nil, apperr.Invalidf("entitlement must name 1 to %d keys", billing.MaxEntitlementChecks).WithParam("entitlement")
	}
	keys, err := syntax.NormalizeEntitlements(keys)
	if err != nil {
		return nil, apperr.Invalidf("%s", err.Error()).WithParam("entitlement")
	}
	at, now := p.At.UTC(), s.now()
	if at.IsZero() {
		at = now
	} else if at.After(now) {
		return nil, apperr.Invalidf("at must not be in the future").WithParam("at")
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
	rows, err := s.rt.DB.Gen(ctx).GetAccessTenure(ctx, gen.GetAccessTenureParams{MerchantID: mid.UUID(), CustomerID: customer.UUID(), Entitlements: keys, AtTime: at})
	if err != nil {
		return nil, fmt.Errorf("read access tenure: %w", err)
	}
	out := &billing.AccessTenure{AsOf: at.UTC(), Seconds: make(map[string]int64, len(keys))}
	for _, row := range rows {
		out.Seconds[row.Entitlement] = row.Seconds
	}
	return out, nil
}

// entitlementCursor is the last row of a page of held keys.
type entitlementCursor struct {
	Customer uuid.UUID `json:"c"`
	Key      string    `json:"k"`
}

// ListEntitlements is one page of the keys customers hold at p.At (zero:
// now), by customer then key: of the customers p.CustomerIDs names, or the
// holders of the one key p.Entitlements names.
func (s *Service) ListEntitlements(ctx context.Context, p billing.EntitlementListParams) (billing.ListPage[billing.CustomerEntitlement], error) {
	var out billing.ListPage[billing.CustomerEntitlement]
	customers, err := pagination.IDs("customer_id", p.CustomerIDs)
	if err != nil {
		return out, err
	}
	limit, err := pagination.Limit(p.PageRequest)
	if err != nil {
		return out, err
	}
	var after entitlementCursor
	if _, err := pagination.Decode(p.Cursor, &after); err != nil {
		return out, err
	}
	ctx, release, err := s.pin(ctx)
	if err != nil {
		return out, err
	}
	defer release()
	rows, more, err := s.rt.EntitlementService.List(ctx, entitlements.Query{
		Customers: uuidutil.Of(customers), Keys: p.Entitlements, Prefix: p.Prefix, At: p.At.UTC(),
		After: entitlements.Held{Customer: after.Customer, Key: after.Key}, Limit: limit,
	})
	if err != nil {
		return out, err
	}
	out.Items = make([]billing.CustomerEntitlement, len(rows))
	for i, row := range rows {
		out.Items[i] = billing.CustomerEntitlement{CustomerID: billing.CustomerID(row.Customer), Entitlement: row.Key, Quantity: row.Seats}
	}
	if more {
		last := rows[len(rows)-1]
		out.HasMore = true
		out.Next = pagination.Encode(entitlementCursor{Customer: last.Customer, Key: last.Key})
	}
	return out, nil
}

// maxGrantHours is the longest hours value a time.Duration holds.
const maxGrantHours = math.MaxInt64 / int64(time.Hour)

// maxGrantNote bounds the note kept with a free grant.
const maxGrantNote = 1000

// CreateProductAccess grants one product free to one customer under key,
// reporting any validation param without a batch prefix.
func (s *Service) CreateProductAccess(ctx context.Context, key string, item billing.CreateEntitlementGrantParams) (*billing.EntitlementGrant, error) {
	granted, err := s.GrantProductAccess(ctx, key, []billing.CreateEntitlementGrantParams{item})
	if err != nil {
		return nil, apperr.StripSingleItemParam(err)
	}
	return &granted[0], nil
}

// GrantProductAccess grants products free across any customers, all or none
// under key, attributed to the admitted staff member.
func (s *Service) GrantProductAccess(ctx context.Context, key string, items []billing.CreateEntitlementGrantParams) ([]billing.EntitlementGrant, error) {
	if len(items) == 0 || len(items) > billing.MaxBatchItems {
		return nil, apperr.Invalidf("items must hold 1 to %d items", billing.MaxBatchItems).WithParam("items")
	}
	key, err := RequireIdempotencyKey(key)
	if err != nil {
		return nil, err
	}
	// Each grant's source id is the key and its index, at most 255 bytes.
	if len(key) > 200 {
		return nil, apperr.Invalidf("Idempotency-Key is at most 200 bytes").WithParam("Idempotency-Key")
	}
	staff, ok := billingauth.StaffFromContext(ctx)
	if !ok {
		return nil, apperr.New(http.StatusUnauthorized, billing.CodeAuthenticationRequired, "missing admin identity")
	}
	now := s.now()
	batch := make([]productaccess.Grant, len(items))
	for i, item := range items {
		param := func(field string) string { return apperr.ItemParam(i, field) }
		switch {
		case item.CustomerID.IsZero():
			return nil, apperr.Invalidf("customer_id is required").WithParam(param("customer_id"))
		case item.ProductID.IsZero():
			return nil, apperr.Invalidf("product_id is required").WithParam(param("product_id"))
		case item.Hours != nil && item.EndsAt != nil:
			return nil, apperr.Invalidf("hours and ends_at are mutually exclusive").WithParam(param("hours"))
		case item.Hours != nil && (*item.Hours <= 0 || int64(*item.Hours) > maxGrantHours):
			return nil, apperr.Invalidf("hours must be between 1 and %d", maxGrantHours).WithParam(param("hours"))
		case item.EndsAt != nil && !item.EndsAt.After(now):
			return nil, apperr.Invalidf("ends_at must be in the future").WithParam(param("ends_at"))
		case item.Note != nil && (utf8.RuneCountInString(*item.Note) > maxGrantNote || strings.TrimSpace(*item.Note) == ""):
			return nil, apperr.Invalidf("note must hold 1 to %d characters", maxGrantNote).WithParam(param("note"))
		}
		reason := models.GrantReasonStaff
		switch item.Reason {
		case "":
		case billing.GrantReasonComp, billing.GrantReasonStaff, billing.GrantReasonImport:
			reason = models.GrantReason(item.Reason)
		default:
			return nil, apperr.Invalidf("reason must be comp, staff or import").WithParam(param("reason"))
		}
		batch[i] = productaccess.Grant{
			CustomerID: item.CustomerID.UUID(), ProductID: item.ProductID.UUID(), Hours: item.Hours,
			Reason: reason, Note: item.Note, Actor: staff.Subject,
		}
		if item.EndsAt != nil {
			end := item.EndsAt.UTC()
			batch[i].EndsAt = &end
		}
	}
	svc, err := s.productAccess()
	if err != nil {
		return nil, err
	}
	ctx, release, err := s.pin(ctx)
	if err != nil {
		return nil, err
	}
	defer release()
	granted, err := svc.GrantProducts(ctx, key, batch)
	if err != nil {
		return nil, err
	}
	out := make([]billing.EntitlementGrant, len(granted))
	for i, row := range granted {
		out[i] = productAccessGrant(row, now)
	}
	return out, nil
}

// RevokeProductAccess revokes a grant for p.Reason; one not yet started is
// removed. Revoking again changes nothing.
func (s *Service) RevokeProductAccess(ctx context.Context, id billing.EntitlementGrantID, p billing.RevokeEntitlementGrantParams) error {
	if id.IsZero() {
		return apperr.Invalidf("invalid product access id").WithParam("id")
	}
	reason := strings.TrimSpace(p.Reason)
	if reason == "" || utf8.RuneCountInString(reason) > 500 {
		return apperr.Invalidf("reason is required (at most 500 characters)").WithParam("reason")
	}
	svc, err := s.productAccess()
	if err != nil {
		return err
	}
	ctx, release, err := s.pin(ctx)
	if err != nil {
		return err
	}
	defer release()
	found, err := svc.RevokeProductAccess(ctx, id.UUID(), models.AccessRevokeReason(reason))
	switch {
	case err != nil:
		return err
	case !found:
		return apperr.New(http.StatusNotFound, billing.CodeResourceNotFound, "product access not found")
	}
	return nil
}

// ListProductAccess is one page of grants, newest first: of the customers
// and products p names, live ones with p.LiveOnly, or those p.IDs names.
func (s *Service) ListProductAccess(ctx context.Context, p billing.EntitlementGrantListParams) (billing.ListPage[billing.EntitlementGrant], error) {
	var out billing.ListPage[billing.EntitlementGrant]
	ids, err := pagination.IDs("ids", p.IDs)
	if err != nil {
		return out, err
	}
	customers, err := pagination.IDs("customer_id", p.CustomerIDs)
	if err != nil {
		return out, err
	}
	products, err := pagination.IDs("product_id", p.ProductIDs)
	if err != nil {
		return out, err
	}
	svc, err := s.productAccess()
	if err != nil {
		return out, err
	}
	ctx, release, err := s.pin(ctx)
	if err != nil {
		return out, err
	}
	defer release()
	now := s.now()
	if ids != nil {
		rows, err := svc.ListByIDs(ctx, uuidutil.Of(ids))
		if err != nil {
			return out, err
		}
		out.Items = make([]billing.EntitlementGrant, len(rows))
		for i, row := range rows {
			out.Items[i] = productAccessGrant(row, now)
		}
		return out, nil
	}
	limit, err := pagination.Limit(p.PageRequest)
	if err != nil {
		return out, err
	}
	var after uuid.UUID
	started, err := pagination.Decode(p.Cursor, &after)
	if err != nil {
		return out, err
	}
	var afterID *uuid.UUID
	if started {
		afterID = &after
	}
	filter := productaccess.Filter{Customers: uuidutil.Of(customers), Products: uuidutil.Of(products), LiveOnly: p.LiveOnly}
	rows, more, err := svc.ListPage(ctx, filter, afterID, limit)
	if err != nil {
		return out, err
	}
	out.Items = make([]billing.EntitlementGrant, len(rows))
	for i, row := range rows {
		out.Items[i] = productAccessGrant(row, now)
	}
	if more {
		out.HasMore = true
		out.Next = pagination.Encode(rows[len(rows)-1].ID)
	}
	return out, nil
}

func (s *Service) productAccess() (*productaccess.Service, error) {
	if s.rt.ProductAccessService == nil {
		return nil, errors.New("product access service unavailable")
	}
	return s.rt.ProductAccessService, nil
}

// productAccessGrant is a product-access window on the wire.
func productAccessGrant(row gen.ListProductAccessPageRow, now time.Time) billing.EntitlementGrant {
	out := billing.EntitlementGrant{
		ID: billing.EntitlementGrantID(row.ID), CustomerID: billing.CustomerID(row.CustomerID),
		ProductID: billing.ProductID(row.ProductID), ProductKey: row.ProductKey, ProductName: row.ProductName,
		SourceType: billing.EntitlementGrantSourceType(row.SourceType), SourceID: catalogrules.SourceRef(row.SourceType, row.SourceID, row.PaymentID),
		StartsAt: row.StartsAt, EndsAt: row.EndsAt, RevokedAt: row.RevokedAt, RevokeReason: row.RevokeReason,
		CreatedAt: row.CreatedAt, UpdatedAt: row.UpdatedAt, Quantity: models.DerefIntPtr(row.Quantity),
	}
	if row.PaymentID != nil {
		pid := billing.PaymentID(*row.PaymentID)
		out.PaymentID = &pid
	}
	if row.SourceType == string(models.AccessSourceGrant) {
		if row.GrantReason != nil {
			reason := billing.GrantReason(*row.GrantReason)
			out.GrantReason = &reason
		}
		out.GrantedBy, out.Note = row.Actor, row.Note
	}
	switch {
	case row.RevokedAt != nil:
		out.Status = "revoked"
	case row.StartsAt.After(now):
		out.Status = "scheduled"
	case row.EndsAt != nil && !row.EndsAt.After(now):
		out.Status = "expired"
	default:
		out.Status = "active"
	}
	return out
}

// utc is t in UTC, nil for none.
func utc(t *time.Time) *time.Time {
	if t == nil {
		return nil
	}
	u := t.UTC()
	return &u
}
