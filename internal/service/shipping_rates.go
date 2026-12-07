package service

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"

	"github.com/ccoveille/go-safecast/v2"
	"github.com/jackc/pgx/v5"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/currency"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/history"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/modules/shipping"
	"github.com/open-rails/openrails/internal/pagination"
	"github.com/open-rails/openrails/internal/shared/apperr"
	"github.com/open-rails/openrails/internal/shared/moneyutil"
	"github.com/open-rails/openrails/internal/shared/uuidutil"
)

var (
	errShippingRateNotFound = apperr.New(http.StatusNotFound, billing.CodeResourceNotFound, "Shipping rate not found.")
	errShippingRateConflict = apperr.New(http.StatusConflict, billing.CodeShippingRateConflict, "An active shipping rate already exists for that code, shipping_profile, currency, country, state, and postal_code_prefix.")
)

func optionalInt32Ptr(v *int) (*int32, error) {
	if v == nil {
		return nil, nil
	}
	c, err := safecast.Convert[int32](*v)
	if err != nil {
		return nil, err
	}
	return &c, nil
}

// CreateShippingRate creates an immutable manual shipping zone rate and logs the change.
func (s *Service) CreateShippingRate(ctx context.Context, p billing.CreateShippingRateParams) (*billing.ShippingRate, error) {
	norm, err := shipping.ValidateCreateShippingRate(p)
	if err != nil {
		return nil, err
	}
	handlingMin, err := optionalInt32Ptr(norm.HandlingDaysMin)
	if err != nil {
		return nil, err
	}
	handlingMax, err := optionalInt32Ptr(norm.HandlingDaysMax)
	if err != nil {
		return nil, err
	}
	transitMin, err := optionalInt32Ptr(norm.TransitDaysMin)
	if err != nil {
		return nil, err
	}
	transitMax, err := optionalInt32Ptr(norm.TransitDaysMax)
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
	var created gen.BillingShippingRate
	err = s.rt.DB.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		q := s.rt.DB.NewWithPgxTx(tx).Gen(ctx)
		now := s.now()
		row, err := q.CreateShippingRate(ctx, gen.CreateShippingRateParams{
			MerchantID:          mid.UUID(),
			ID:                  uuidutil.NewV7(),
			Code:                norm.Code,
			DisplayName:         norm.DisplayName,
			Description:         norm.Description,
			ShippingProfile:     norm.ShippingProfile,
			Currency:            norm.Currency,
			Country:             norm.Country,
			State:               norm.State,
			PostalCodePrefix:    norm.PostalCodePrefix,
			BaseAmount:          norm.BaseAmount,
			PerExtraUnitAmount:  norm.PerExtraUnitAmount,
			FreeThresholdAmount: norm.FreeThresholdAmount,
			HandlingDaysMin:     handlingMin,
			HandlingDaysMax:     handlingMax,
			TransitDaysMin:      transitMin,
			TransitDaysMax:      transitMax,
			Active:              norm.Active,
			Now:                 now,
		})
		if err != nil {
			if constraint, ok := db.UniqueViolation(err); ok && constraint == "shipping_rates_active_scope_key" {
				return errShippingRateConflict
			}
			return err
		}
		fields := map[string]history.FieldChange{
			"code":                  {After: shippingRateJSON(row.Code)},
			"display_name":          {After: shippingRateJSON(row.DisplayName)},
			"currency":              {After: shippingRateJSON(row.Currency)},
			"country":               {After: shippingRateJSON(row.Country)},
			"base_amount":           {After: shippingRateJSON(row.BaseAmount)},
			"per_extra_unit_amount": {After: shippingRateJSON(row.PerExtraUnitAmount)},
			"active":                {After: shippingRateJSON(row.Active)},
		}
		if row.Description != nil {
			fields["description"] = history.FieldChange{After: shippingRateJSON(*row.Description)}
		}
		if row.ShippingProfile != nil {
			fields["shipping_profile"] = history.FieldChange{After: shippingRateJSON(*row.ShippingProfile)}
		}
		if row.State != nil {
			fields["state"] = history.FieldChange{After: shippingRateJSON(*row.State)}
		}
		if row.PostalCodePrefix != nil {
			fields["postal_code_prefix"] = history.FieldChange{After: shippingRateJSON(*row.PostalCodePrefix)}
		}
		if row.FreeThresholdAmount != nil {
			fields["free_threshold_amount"] = history.FieldChange{After: shippingRateJSON(*row.FreeThresholdAmount)}
		}
		if row.HandlingDaysMin != nil {
			fields["handling_days_min"] = history.FieldChange{After: shippingRateJSON(*row.HandlingDaysMin)}
		}
		if row.HandlingDaysMax != nil {
			fields["handling_days_max"] = history.FieldChange{After: shippingRateJSON(*row.HandlingDaysMax)}
		}
		if row.TransitDaysMin != nil {
			fields["transit_days_min"] = history.FieldChange{After: shippingRateJSON(*row.TransitDaysMin)}
		}
		if row.TransitDaysMax != nil {
			fields["transit_days_max"] = history.FieldChange{After: shippingRateJSON(*row.TransitDaysMax)}
		}
		if err := history.Record(ctx, q, mid.UUID(), history.ProvenanceAt(ctx, now), history.Entry{
			ObjectType: billing.LogObjectShippingRate,
			ObjectID:   billing.ShippingRateID(row.ID).String(),
			Action:     billing.LogActionCreate,
			Changes:    history.Fields{Version: history.Version, Fields: fields},
		}); err != nil {
			return err
		}
		created = row
		return nil
	})
	if err != nil {
		return nil, err
	}
	out, err := shipping.WireShippingRate(created)
	if err != nil {
		return nil, err
	}
	return &out, nil
}

// GetShippingRate reads one manual shipping rate by ID.
func (s *Service) GetShippingRate(ctx context.Context, id billing.ShippingRateID) (*billing.ShippingRate, error) {
	if id.IsZero() {
		return nil, errShippingRateNotFound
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
	row, err := s.rt.DB.Gen(ctx).GetShippingRate(ctx, gen.GetShippingRateParams{MerchantID: mid.UUID(), ID: id.UUID()})
	if db.IsNotFound(err) {
		return nil, errShippingRateNotFound
	}
	if err != nil {
		return nil, err
	}
	out, err := shipping.WireShippingRate(row)
	if err != nil {
		return nil, err
	}
	return &out, nil
}

// ListShippingRates lists the merchant's manual shipping rates, newest first.
func (s *Service) ListShippingRates(ctx context.Context, p billing.ShippingRateListParams) (billing.ListPage[billing.ShippingRate], error) {
	ctx, release, err := s.pin(ctx)
	if err != nil {
		return billing.ListPage[billing.ShippingRate]{}, err
	}
	defer release()
	mid, err := merchant.Require(ctx)
	if err != nil {
		return billing.ListPage[billing.ShippingRate]{}, err
	}
	limit, err := pagination.Limit(p.PageRequest)
	if err != nil {
		return billing.ListPage[billing.ShippingRate]{}, err
	}
	afterAt, afterID, err := pagination.After(p.Cursor)
	if err != nil {
		return billing.ListPage[billing.ShippingRate]{}, err
	}
	var country *string
	if c := strings.ToUpper(strings.TrimSpace(p.Country)); c != "" {
		if c != "*" && (len(c) != 2 || c[0] < 'A' || c[0] > 'Z' || c[1] < 'A' || c[1] > 'Z') {
			return billing.ListPage[billing.ShippingRate]{}, apperr.Invalidf("country must be '*' or a 2-letter ISO 3166-1 alpha-2 code").WithParam("country")
		}
		country = &c
	}
	var cur *string
	if rawCur := strings.TrimSpace(string(p.Currency)); rawCur != "" {
		c := moneyutil.NormalizeCurrency(rawCur)
		if currency.IsUnitCode(c) {
			return billing.ListPage[billing.ShippingRate]{}, apperr.New(http.StatusBadRequest, billing.CodeMerchantUnitUnsupported, "currency must be a registered ISO currency").WithParam("currency")
		}
		if err := moneyutil.ValidateCurrency(c); err != nil {
			return billing.ListPage[billing.ShippingRate]{}, apperr.New(http.StatusBadRequest, billing.CodeCurrencyUnsupported, err.Error()).WithParam("currency")
		}
		cur = &c
	}
	var code *string
	if c := strings.TrimSpace(p.Code); c != "" {
		if len(c) > 64 {
			return billing.ListPage[billing.ShippingRate]{}, apperr.Invalidf("code must be at most 64 bytes").WithParam("code")
		}
		code = &c
	}
	var profile *string
	if sp := strings.TrimSpace(p.ShippingProfile); sp != "" {
		normProfile, err := shipping.NormalizeShippingProfile(&sp, "shipping_profile")
		if err != nil {
			return billing.ListPage[billing.ShippingRate]{}, err
		}
		profile = normProfile
	}
	rows, err := s.rt.DB.Gen(ctx).ListShippingRatesPage(ctx, gen.ListShippingRatesPageParams{
		MerchantID:      mid.UUID(),
		Country:         country,
		Currency:        cur,
		Code:            code,
		ShippingProfile: profile,
		Active:          p.Active,
		AfterCreatedAt:  afterAt,
		AfterID:         afterID,
		RowLimit:        pagination.Fetch(limit),
	})
	if err != nil {
		return billing.ListPage[billing.ShippingRate]{}, err
	}
	cut := pagination.Cut(rows, limit, func(r gen.BillingShippingRate) any { return pagination.TimeID{At: r.CreatedAt, ID: r.ID} })
	items := make([]billing.ShippingRate, len(cut.Items))
	for i, r := range cut.Items {
		wire, err := shipping.WireShippingRate(r)
		if err != nil {
			return billing.ListPage[billing.ShippingRate]{}, err
		}
		items[i] = wire
	}
	return billing.ListPage[billing.ShippingRate]{Items: items, HasMore: cut.HasMore, Next: cut.Next}, nil
}

// UpdateShippingRate updates mutable fields (display_name, description, active)
// on a manual shipping rate.
func (s *Service) UpdateShippingRate(ctx context.Context, id billing.ShippingRateID, p billing.UpdateShippingRateParams) (*billing.ShippingRate, error) {
	if id.IsZero() {
		return nil, errShippingRateNotFound
	}
	upd, err := shipping.ValidateUpdateShippingRate(p)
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
	var updated gen.BillingShippingRate
	err = s.rt.DB.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		q := s.rt.DB.NewWithPgxTx(tx).Gen(ctx)
		before, err := q.GetShippingRate(ctx, gen.GetShippingRateParams{MerchantID: mid.UUID(), ID: id.UUID()})
		if db.IsNotFound(err) {
			return errShippingRateNotFound
		}
		if err != nil {
			return err
		}
		now := s.now()
		row, err := q.UpdateShippingRate(ctx, gen.UpdateShippingRateParams{
			MerchantID:     mid.UUID(),
			ID:             id.UUID(),
			DisplayName:    upd.DisplayName,
			Description:    upd.Description,
			SetDescription: upd.SetDescription,
			Active:         upd.Active,
			Now:            now,
		})
		if db.IsNotFound(err) {
			return errShippingRateNotFound
		}
		if err != nil {
			if constraint, ok := db.UniqueViolation(err); ok && constraint == "shipping_rates_active_scope_key" {
				return errShippingRateConflict
			}
			return err
		}
		fields := map[string]history.FieldChange{}
		if before.DisplayName != row.DisplayName {
			fields["display_name"] = history.FieldChange{Before: shippingRateJSON(before.DisplayName), After: shippingRateJSON(row.DisplayName)}
		}
		if !equalStringPtr(before.Description, row.Description) {
			fc := history.FieldChange{}
			if before.Description != nil {
				fc.Before = shippingRateJSON(*before.Description)
			}
			if row.Description != nil {
				fc.After = shippingRateJSON(*row.Description)
			}
			fields["description"] = fc
		}
		if before.Active != row.Active {
			fields["active"] = history.FieldChange{Before: shippingRateJSON(before.Active), After: shippingRateJSON(row.Active)}
		}
		if len(fields) > 0 {
			if err := history.Record(ctx, q, mid.UUID(), history.ProvenanceAt(ctx, now), history.Entry{
				ObjectType: billing.LogObjectShippingRate,
				ObjectID:   billing.ShippingRateID(row.ID).String(),
				Action:     billing.LogActionUpdate,
				Changes:    history.Fields{Version: history.Version, Fields: fields},
			}); err != nil {
				return err
			}
		}
		updated = row
		return nil
	})
	if err != nil {
		return nil, err
	}
	out, err := shipping.WireShippingRate(updated)
	if err != nil {
		return nil, err
	}
	return &out, nil
}

func equalStringPtr(a, b *string) bool {
	if a == nil && b == nil {
		return true
	}
	if a == nil || b == nil {
		return false
	}
	return *a == *b
}

func shippingRateJSON(v any) json.RawMessage {
	b, _ := json.Marshal(v)
	return b
}
