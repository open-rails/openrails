package service

import (
	"context"
	"errors"
	"maps"
	"net/http"
	"slices"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/merchants"
	"github.com/open-rails/openrails/internal/pagination"
	"github.com/open-rails/openrails/internal/railresolve"
	"github.com/open-rails/openrails/internal/reconcile"
	"github.com/open-rails/openrails/internal/shared/apperr"
)

// errPSPsUnwired answers when the runtime holds no PSP configuration.
var errPSPsUnwired = apperr.New(http.StatusServiceUnavailable, billing.CodeServiceUnavailable, "PSP configuration unavailable")

// errPSPID refuses a PSP path id that names none.
var errPSPID = apperr.Invalidf("invalid PSP id").WithParam("id")

// ListPSPs is one page of the merchant's PSPs, as GET /v1/psps
// answers it.
func (s *Service) ListPSPs(ctx context.Context, params billing.PSPListParams) (*billing.ListPage[billing.PSP], error) {
	ids, err := pagination.IDs("ids", params.IDs)
	if err != nil {
		return nil, err
	}
	params.IDs = ids
	return pspCall(s, ctx, func(ctx context.Context, psps *merchants.Service, mid billing.MerchantID) (*billing.ListPage[billing.PSP], error) {
		page, err := psps.ListPSPs(ctx, mid, params)
		if err != nil {
			return nil, err
		}
		return &page, s.viewPSPs(ctx, mid, page.Items)
	})
}

// GetPSP reads one of the merchant's PSPs.
func (s *Service) GetPSP(ctx context.Context, id billing.PSPID) (*billing.PSP, error) {
	if id.IsZero() {
		return nil, errPSPID
	}
	return pspCall(s, ctx, func(ctx context.Context, psps *merchants.Service, mid billing.MerchantID) (*billing.PSP, error) {
		p, err := psps.GetPSP(ctx, mid, id)
		return s.viewPSP(ctx, mid, p, err)
	})
}

// CreatePSP arms a PSP in the merchant's configuration (Vault), its
// credentials checked with the provider first.
func (s *Service) CreatePSP(ctx context.Context, params billing.CreatePSPParams) (*billing.PSP, error) {
	return pspCall(s, ctx, func(ctx context.Context, psps *merchants.Service, mid billing.MerchantID) (*billing.PSP, error) {
		p, err := psps.CreatePSP(ctx, mid, params)
		return s.viewPSP(ctx, mid, p, err)
	})
}

// UpdatePSP changes a PSP's settings, rotates its credentials or archives
// it.
func (s *Service) UpdatePSP(ctx context.Context, id billing.PSPID, params billing.UpdatePSPParams) (*billing.PSP, error) {
	if id.IsZero() {
		return nil, errPSPID
	}
	return pspCall(s, ctx, func(ctx context.Context, psps *merchants.Service, mid billing.MerchantID) (*billing.PSP, error) {
		p, err := psps.UpdatePSP(ctx, mid, id, params)
		return s.viewPSP(ctx, mid, p, err)
	})
}

// DeletePSP permanently deletes a PSP that has no tied billing history,
// removing both its Vault document and database row.
func (s *Service) DeletePSP(ctx context.Context, id billing.PSPID) error {
	if id.IsZero() {
		return errPSPID
	}
	_, err := pspCall(s, ctx, func(ctx context.Context, psps *merchants.Service, mid billing.MerchantID) (struct{}, error) {
		return struct{}{}, psps.DeletePSP(ctx, mid, id)
	})
	return err
}

// pspCall runs op on the merchant's PSP configuration, on its connection.
func pspCall[T any](s *Service, ctx context.Context, op func(context.Context, *merchants.Service, billing.MerchantID) (T, error)) (T, error) {
	var zero T
	if s.rt.Merchants == nil {
		return zero, errPSPsUnwired
	}
	ctx, release, err := s.pin(ctx)
	if err != nil {
		return zero, err
	}
	defer release()
	mid, err := merchant.Require(ctx)
	if err != nil {
		return zero, err
	}
	return op(ctx, s.rt.Merchants, mid)
}

func (s *Service) viewPSP(ctx context.Context, mid billing.MerchantID, p billing.PSP, err error) (*billing.PSP, error) {
	if err != nil {
		return nil, err
	}
	if p.ApplicationStatus == billing.ConfigurationPending || p.ApplicationStatus == billing.ConfigurationRefused {
		p.Status, p.StatusReason = s.pspStatus(p)
		return &p, nil
	}
	one := []billing.PSP{p}
	if err := s.viewPSPs(ctx, mid, one); err != nil {
		if p.ApplicationStatus == "" {
			return nil, err
		}
		s.rt.Log.WarnContext(ctx, "merchant config: enriching saved PSP view failed", "merchant_id", mid.String(), "psp_id", p.ID.String(), "err", err)
		p.Status, p.StatusReason = s.pspStatus(p)
		return &p, nil
	}
	return &one[0], nil
}

// viewPSPs sets each PSP's Armed as the payment page decides it, its
// known-through and its status.
func (s *Service) viewPSPs(ctx context.Context, mid billing.MerchantID, psps []billing.PSP) error {
	ids := make([]billing.PSPID, 0, len(psps))
	for _, p := range psps {
		ids = append(ids, p.ID)
	}
	armed, err := s.rt.Merchants.ArmedPSPs(ctx, mid, ids, PSPArmed(s.rt.RailConfigs))
	if err != nil {
		return err
	}
	now := s.now()
	fresh, _, err := reconcile.PSPFreshness(ctx, s.rt.DB.Gen(ctx), mid.UUID(), nil, now)
	if err != nil {
		return err
	}
	for i := range psps {
		psps[i].Armed = armed[psps[i].ID]
		f, ok := fresh[psps[i].ID.UUID()]
		if !ok {
			f = reconcile.PSPFreshnessOf(gen.ListPSPFreshnessRow{}, now)
		}
		psps[i].Freshness = f
		psps[i].Status, psps[i].StatusReason = s.pspStatus(psps[i])
	}
	return nil
}

// pspStatus is what the PSP's configuration lets it do: archived once archived
// (historical-only; reads and writes are paused regardless of open
// obligations); not configured while a credential it needs is not set (its
// name the reason) or its configuration does not resolve; credentials
// rejected when its provider's check, or its last read, refused them; else
// active.
func (s *Service) pspStatus(p billing.PSP) (billing.PSPStatus, *string) {
	if p.Archived {
		return billing.PSPStatusArchived, nil
	}
	for _, name := range slices.Sorted(maps.Keys(p.Credentials)) {
		if c := p.Credentials[name]; c.Required && !c.Configured {
			return billing.PSPStatusNotConfigured, &name
		}
	}
	if why, refused := s.rt.PSPPostureRefusal(p.ID.UUID()); refused {
		return billing.PSPStatusCredentialsRejected, &why
	}
	if p.Freshness.Cause == billing.PSPCredentialsRefused {
		why := "the provider refused them on its last read"
		return billing.PSPStatusCredentialsRejected, &why
	}
	if p.Rail == billing.RailCCBill && !ccbillDefaultSaltConfigured(p.Subaccounts) {
		why := "salt"
		return billing.PSPStatusNotConfigured, &why
	}
	if !p.Armed {
		why := "its settings do not resolve"
		return billing.PSPStatusNotConfigured, &why
	}
	return billing.PSPStatusActive, nil
}

func ccbillDefaultSaltConfigured(subaccounts []billing.CCBillSubaccount) bool {
	for _, sub := range subaccounts {
		if sub.Default {
			return sub.SaltConfigured
		}
	}
	return false
}

// PSPArmed reports whether a declared account resolves with its full
// credential shape, the question PSP routing asks before charging.
// Resolution errors fail closed.
func PSPArmed(rails railresolve.Source) func(context.Context, merchants.PSPScope) (bool, error) {
	return func(ctx context.Context, scope merchants.PSPScope) (bool, error) {
		if rails == nil {
			return false, nil
		}
		cfg, err := rails.RailConfig(ctx, scope.Rail, scope.AccountID)
		if err != nil {
			if errors.Is(err, railresolve.ErrRailNotArmed) {
				return false, nil
			}
			return false, err
		}
		if cfg.Rail == models.RailCCBill && cfg.CCBill.DefaultSalt() == "" {
			return false, nil
		}
		return true, nil
	}
}
