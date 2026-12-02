package admission

import (
	"context"
	"errors"

	"github.com/google/uuid"

	identity "github.com/open-rails/openrails/internal/billingidentity"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/modules/merchantconfig"
)

// BillingPolicyStore resolves a customer's policy for failed-usage grace.
type BillingPolicyStore struct {
	db *db.DB
}

func NewBillingPolicyStore(database *db.DB) *BillingPolicyStore {
	return &BillingPolicyStore{db: database}
}

func (s *BillingPolicyStore) Resolve(ctx context.Context, customer identity.CustomerID, tier string) (models.BillingPolicy, error) {
	mid, err := merchant.Require(ctx)
	if err != nil {
		return models.BillingPolicy{}, err
	}
	settings, err := merchantconfig.NewStore(s.db).Settings(ctx)
	if errors.Is(err, merchantconfig.ErrNoSettings) {
		return models.BillingPolicy{}, nil
	}
	if err != nil || len(settings.Policies) == 0 {
		return models.BillingPolicy{}, err
	}
	var assigned string
	err = s.db.RunInMerchantConn(ctx, func(ctx context.Context) error {
		rows, err := s.db.Gen(ctx).ListCustomerBillingPolicyAssignments(ctx,
			gen.ListCustomerBillingPolicyAssignmentsParams{MerchantID: mid.UUID(), CustomerIds: []uuid.UUID{customer.UUID()}, RowLimit: 1})
		if len(rows) > 0 {
			assigned = rows[0].PolicyName
		}
		return err
	})
	if err != nil {
		return models.BillingPolicy{}, err
	}
	_, policy, _, _ := settings.Policy(assigned, tier)
	return policy, nil
}
