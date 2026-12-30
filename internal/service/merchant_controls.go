package service

import (
	"context"
	"fmt"
	"net/http"
	"strings"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/billing/ops"
	"github.com/open-rails/openrails/internal/billingauth"
	"github.com/open-rails/openrails/internal/controls"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/shared/apperr"
)

// MerchantControls reads the merchant's operator controls, live.
func (s *Service) MerchantControls(ctx context.Context) (*ops.MerchantControls, error) {
	mid, err := s.controlsMerchant(ctx)
	if err != nil {
		return nil, err
	}
	c, err := controls.View{DB: s.rt.DB}.Get(ctx, mid.UUID())
	if err != nil {
		return nil, fmt.Errorf("read merchant controls: %w", err)
	}
	return s.merchantControlsView(ctx, mid, c), nil
}

// UpdateMerchantControls changes the controls params names at once and
// records the change, with its reason, as the staff member the context
// admitted; a control already at its value records nothing.
func (s *Service) UpdateMerchantControls(ctx context.Context, params ops.UpdateMerchantControlsParams) (*ops.MerchantControls, error) {
	reason := strings.TrimSpace(params.Reason)
	if reason == "" || len(reason) > 2000 {
		return nil, apperr.Invalidf("reason is required (at most 2000 bytes)").WithParam("reason")
	}
	var change controls.Change
	if params.Writes.Set {
		mode, ok := controls.ParseMode(string(params.Writes.Value))
		if params.Writes.Null || !ok {
			return nil, apperr.Invalidf("writes is full, limited or readonly").WithParam("writes")
		}
		change.Writes = &mode
	}
	if params.DestructiveArmed.Set {
		if params.DestructiveArmed.Null {
			return nil, apperr.Invalidf("destructive_armed is true or false").WithParam("destructive_armed")
		}
		value := params.DestructiveArmed.Value
		change.DestructiveArmed = &value
	}
	if params.CatalogSource.Set {
		source := params.CatalogSource.Value
		if params.CatalogSource.Null || source != billing.CatalogSourceFile && source != billing.CatalogSourceDashboard {
			return nil, apperr.Invalidf("catalog_source is file or dashboard").WithParam("catalog_source")
		}
		change.CatalogSource = &source
	}
	if change == (controls.Change{}) {
		return nil, apperr.Invalidf("name writes, destructive_armed or catalog_source")
	}
	mid, err := s.controlsMerchant(ctx)
	if err != nil {
		return nil, err
	}
	actor := "unknown"
	if staff, ok := billingauth.StaffFromContext(ctx); ok {
		actor = billingauth.InvokerKey(staff.Identity)
	}
	after, _, err := controls.Apply(ctx, s.rt.DB, mid, change, actor, reason, s.now())
	if err != nil {
		return nil, fmt.Errorf("change merchant controls: %w", err)
	}
	return s.merchantControlsView(ctx, mid, after), nil
}

func (s *Service) controlsMerchant(ctx context.Context) (billing.MerchantID, error) {
	if s.rt == nil || s.rt.DB == nil {
		return billing.MerchantID{}, apperr.New(http.StatusServiceUnavailable, billing.CodeServiceUnavailable, "merchant controls are unavailable")
	}
	return merchant.Require(ctx)
}

func (s *Service) merchantControlsView(ctx context.Context, mid billing.MerchantID, c controls.Controls) *ops.MerchantControls {
	out := &ops.MerchantControls{
		Writes: ops.ProviderWrites(c.Writes.String()), DestructiveArmed: c.DestructiveArmed,
		CatalogSource: c.CatalogSource, BookArmed: c.BookArmed, FirstPullCompletedAt: c.FirstPullCompletedAt,
	}
	if c.ChangedBy != "" {
		by, reason, at := c.ChangedBy, c.Reason, c.ChangedAt
		out.ChangedBy, out.Reason, out.ChangedAt = &by, &reason, &at
	}
	if s.rt != nil {
		if count, err := s.rt.HeldMailCount(ctx, mid); err == nil {
			out.HeldMailCount = count
		} else if s.Log != nil {
			s.Log.WarnContext(ctx, "controls: count held mail failed", "merchant_id", mid.String(), "error", err)
		}
	}
	return out
}
