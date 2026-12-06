package service

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"

	"github.com/ccoveille/go-safecast/v2"
	"github.com/jackc/pgx/v5"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/history"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/modules/tax"
	"github.com/open-rails/openrails/internal/pagination"
	"github.com/open-rails/openrails/internal/shared/apperr"
	"github.com/open-rails/openrails/internal/shared/uuidutil"
)

var (
	errTaxRateNotFound = apperr.New(http.StatusNotFound, billing.CodeResourceNotFound, "Tax rate not found.")
	errTaxRateConflict = apperr.New(http.StatusConflict, billing.CodeTaxRateConflict, "An active tax rate already exists for that country, state, postal_code_prefix, and tax_type.")
)

// CreateTaxRate creates a manual merchant tax rate and logs the change.
func (s *Service) CreateTaxRate(ctx context.Context, p billing.CreateTaxRateParams) (*billing.TaxRate, error) {
	norm, err := tax.ValidateCreateTaxRate(p)
	if err != nil {
		return nil, err
	}
	ratePPM, err := safecast.Convert[int32](norm.RatePPM)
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
	var created gen.BillingTaxRate
	err = s.rt.DB.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		q := s.rt.DB.NewWithPgxTx(tx).Gen(ctx)
		now := s.now()
		row, err := q.CreateTaxRate(ctx, gen.CreateTaxRateParams{
			MerchantID:       mid.UUID(),
			ID:               uuidutil.NewV7(),
			DisplayName:      norm.DisplayName,
			Jurisdiction:     norm.Jurisdiction,
			Country:          norm.Country,
			State:            norm.State,
			PostalCodePrefix: norm.PostalCodePrefix,
			TaxType:          string(norm.TaxType),
			RatePpm:          ratePPM,
			Inclusive:        norm.Inclusive,
			Active:           norm.Active,
			Now:              now,
		})
		if err != nil {
			if constraint, ok := db.UniqueViolation(err); ok && constraint == "tax_rates_active_scope_key" {
				return errTaxRateConflict
			}
			return err
		}
		fields := map[string]history.FieldChange{
			"display_name": {After: taxRateJSON(row.DisplayName)},
			"country":      {After: taxRateJSON(row.Country)},
			"tax_type":     {After: taxRateJSON(row.TaxType)},
			"rate_ppm":     {After: taxRateJSON(row.RatePpm)},
			"inclusive":    {After: taxRateJSON(row.Inclusive)},
			"active":       {After: taxRateJSON(row.Active)},
		}
		if row.Jurisdiction != nil {
			fields["jurisdiction"] = history.FieldChange{After: taxRateJSON(*row.Jurisdiction)}
		}
		if row.State != nil {
			fields["state"] = history.FieldChange{After: taxRateJSON(*row.State)}
		}
		if row.PostalCodePrefix != nil {
			fields["postal_code_prefix"] = history.FieldChange{After: taxRateJSON(*row.PostalCodePrefix)}
		}
		if err := history.Record(ctx, q, mid.UUID(), history.ProvenanceAt(ctx, now), history.Entry{
			ObjectType: billing.LogObjectTaxRate,
			ObjectID:   billing.TaxRateID(row.ID).String(),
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
	out := tax.WireTaxRate(created)
	return &out, nil
}

// GetTaxRate reads one merchant tax rate by ID.
func (s *Service) GetTaxRate(ctx context.Context, id billing.TaxRateID) (*billing.TaxRate, error) {
	if id.IsZero() {
		return nil, errTaxRateNotFound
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
	row, err := s.rt.DB.Gen(ctx).GetTaxRate(ctx, gen.GetTaxRateParams{MerchantID: mid.UUID(), ID: id.UUID()})
	if db.IsNotFound(err) {
		return nil, errTaxRateNotFound
	}
	if err != nil {
		return nil, err
	}
	out := tax.WireTaxRate(row)
	return &out, nil
}

// ListTaxRates lists the merchant's manual tax rates, newest first.
func (s *Service) ListTaxRates(ctx context.Context, p billing.TaxRateListParams) (billing.ListPage[billing.TaxRate], error) {
	ctx, release, err := s.pin(ctx)
	if err != nil {
		return billing.ListPage[billing.TaxRate]{}, err
	}
	defer release()
	mid, err := merchant.Require(ctx)
	if err != nil {
		return billing.ListPage[billing.TaxRate]{}, err
	}
	limit, err := pagination.Limit(p.PageRequest)
	if err != nil {
		return billing.ListPage[billing.TaxRate]{}, err
	}
	afterAt, afterID, err := pagination.After(p.Cursor)
	if err != nil {
		return billing.ListPage[billing.TaxRate]{}, err
	}
	var country *string
	if c := strings.ToUpper(strings.TrimSpace(p.Country)); c != "" {
		if len(c) != 2 || c[0] < 'A' || c[0] > 'Z' || c[1] < 'A' || c[1] > 'Z' {
			return billing.ListPage[billing.TaxRate]{}, apperr.Invalidf("country must be a 2-letter ISO 3166-1 alpha-2 code").WithParam("country")
		}
		country = &c
	}
	rows, err := s.rt.DB.Gen(ctx).ListTaxRatesPage(ctx, gen.ListTaxRatesPageParams{
		MerchantID:     mid.UUID(),
		Country:        country,
		Active:         p.Active,
		AfterCreatedAt: afterAt,
		AfterID:        afterID,
		RowLimit:       pagination.Fetch(limit),
	})
	if err != nil {
		return billing.ListPage[billing.TaxRate]{}, err
	}
	cut := pagination.Cut(rows, limit, func(r gen.BillingTaxRate) any { return pagination.TimeID{At: r.CreatedAt, ID: r.ID} })
	items := make([]billing.TaxRate, len(cut.Items))
	for i, r := range cut.Items {
		items[i] = tax.WireTaxRate(r)
	}
	return billing.ListPage[billing.TaxRate]{Items: items, HasMore: cut.HasMore, Next: cut.Next}, nil
}

// UpdateTaxRate updates mutable fields (display_name, active) on a manual tax rate.
func (s *Service) UpdateTaxRate(ctx context.Context, id billing.TaxRateID, p billing.UpdateTaxRateParams) (*billing.TaxRate, error) {
	if id.IsZero() {
		return nil, errTaxRateNotFound
	}
	displayName, active, err := tax.ValidateUpdateTaxRate(p)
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
	var updated gen.BillingTaxRate
	err = s.rt.DB.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		q := s.rt.DB.NewWithPgxTx(tx).Gen(ctx)
		before, err := q.GetTaxRate(ctx, gen.GetTaxRateParams{MerchantID: mid.UUID(), ID: id.UUID()})
		if db.IsNotFound(err) {
			return errTaxRateNotFound
		}
		if err != nil {
			return err
		}
		now := s.now()
		row, err := q.UpdateTaxRate(ctx, gen.UpdateTaxRateParams{
			MerchantID:  mid.UUID(),
			ID:          id.UUID(),
			DisplayName: displayName,
			Active:      active,
			Now:         now,
		})
		if db.IsNotFound(err) {
			return errTaxRateNotFound
		}
		if err != nil {
			if constraint, ok := db.UniqueViolation(err); ok && constraint == "tax_rates_active_scope_key" {
				return errTaxRateConflict
			}
			return err
		}
		fields := map[string]history.FieldChange{}
		if before.DisplayName != row.DisplayName {
			fields["display_name"] = history.FieldChange{Before: taxRateJSON(before.DisplayName), After: taxRateJSON(row.DisplayName)}
		}
		if before.Active != row.Active {
			fields["active"] = history.FieldChange{Before: taxRateJSON(before.Active), After: taxRateJSON(row.Active)}
		}
		if len(fields) > 0 {
			if err := history.Record(ctx, q, mid.UUID(), history.ProvenanceAt(ctx, now), history.Entry{
				ObjectType: billing.LogObjectTaxRate,
				ObjectID:   billing.TaxRateID(row.ID).String(),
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
	out := tax.WireTaxRate(updated)
	return &out, nil
}

func taxRateJSON(v any) json.RawMessage {
	b, _ := json.Marshal(v)
	return b
}
