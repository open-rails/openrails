package service

import (
	"context"
	"time"

	"github.com/google/uuid"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/modules/delinquency"
)

func (s *Service) delinquencyService() *delinquency.Service {
	if s == nil || s.rt == nil || s.rt.DB == nil {
		return nil
	}
	return delinquency.NewService(s.rt.DB, s.rt.Clock)
}

// overdue is a usage invoice still owed past its due date.
func overdue(o *billing.Invoice, now time.Time) bool {
	return o.Usage != nil && o.Status == billing.InvoiceOpen && o.Usage.AmountDue.Sign() > 0 && o.Usage.DueAt.Before(now)
}

// markDelinquent marks each overdue usage invoice whose customer is delinquent
// in its currency: grace has run out and new usage is refused.
func (s *Service) markDelinquent(ctx context.Context, views ...*billing.Invoice) error {
	now := s.now()
	var customers []uuid.UUID
	seen := map[uuid.UUID]bool{}
	for _, o := range views {
		if o != nil && overdue(o, now) && !seen[o.CustomerID.UUID()] {
			seen[o.CustomerID.UUID()] = true
			customers = append(customers, o.CustomerID.UUID())
		}
	}
	if len(customers) == 0 {
		return nil
	}
	statuses, err := delinquency.Read(ctx, s.rt.DB, customers, now)
	if err != nil {
		return err
	}
	for _, o := range views {
		if o != nil && overdue(o, now) {
			o.Usage.Delinquent = statuses[delinquency.Key{CustomerID: o.CustomerID.UUID(), Currency: string(o.Currency)}].State == delinquency.StateDelinquent
		}
	}
	return nil
}

// markDelinquentPage marks a page of invoices.
func (s *Service) markDelinquentPage(ctx context.Context, page []billing.Invoice) error {
	views := make([]*billing.Invoice, len(page))
	for i := range page {
		views[i] = &page[i]
	}
	return s.markDelinquent(ctx, views...)
}
