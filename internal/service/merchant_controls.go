package service

import (
	"context"
	"fmt"
	"net/http"
	"strings"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/billing/ops"
	"github.com/open-rails/openrails/catalog"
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
	return merchantControlsView(c), nil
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
	for _, f := range []struct {
		field catalog.Field[bool]
		to    **bool
		name  string
	}{{params.RebillsHeld, &change.RebillsHeld, "rebills_held"}, {params.DestructiveArmed, &change.DestructiveArmed, "destructive_armed"}} {
		if !f.field.Set {
			continue
		}
		if f.field.Null {
			return nil, apperr.Invalidf("%s is true or false", f.name).WithParam(f.name)
		}
		value := f.field.Value
		*f.to = &value
	}
	if params.CatalogSource.Set {
		source := params.CatalogSource.Value
		if params.CatalogSource.Null || source != billing.CatalogSourceFile && source != billing.CatalogSourceDashboard {
			return nil, apperr.Invalidf("catalog_source is file or dashboard").WithParam("catalog_source")
		}
		change.CatalogSource = &source
	}
	if change == (controls.Change{}) {
		return nil, apperr.Invalidf("name writes, rebills_held, destructive_armed or catalog_source")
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
	return merchantControlsView(after), nil
}

func (s *Service) controlsMerchant(ctx context.Context) (billing.MerchantID, error) {
	if s.rt == nil || s.rt.DB == nil {
		return billing.MerchantID{}, apperr.New(http.StatusServiceUnavailable, billing.CodeServiceUnavailable, "merchant controls are unavailable")
	}
	return merchant.Require(ctx)
}

func merchantControlsView(c controls.Controls) *ops.MerchantControls {
	out := &ops.MerchantControls{
		Writes: ops.ProviderWrites(c.Writes.String()), RebillsHeld: c.RebillsHeld, DestructiveArmed: c.DestructiveArmed,
		CatalogSource: c.CatalogSource, BookArmed: c.BookArmed, FirstPullCompletedAt: c.FirstPullCompletedAt,
	}
	if c.ChangedBy != "" {
		by, reason, at := c.ChangedBy, c.Reason, c.ChangedAt
		out.ChangedBy, out.Reason, out.ChangedAt = &by, &reason, &at
	}
	return out
}
