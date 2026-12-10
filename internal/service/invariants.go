package service

import (
	"fmt"

	"github.com/open-rails/openrails/internal/app"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/modules/checkout"
	"github.com/open-rails/openrails/internal/modules/ledger"
)

func (s *Service) ledgerService() *ledger.Service {
	if s == nil || s.rt == nil {
		return nil
	}
	return s.rt.LedgerService
}

func (s *Service) collector() *checkout.Collector {
	if s == nil || s.rt == nil {
		return nil
	}
	return s.rt.Collector
}

func (s *Service) runtime() (*app.Runtime, error) {
	if s == nil || s.rt == nil {
		return nil, fmt.Errorf("billing service: not initialized")
	}
	return s.rt, nil
}

func (s *Service) requireCollector() (*checkout.Collector, error) {
	rt, err := s.runtime()
	if err != nil {
		return nil, err
	}
	if rt.Collector == nil {
		return nil, fmt.Errorf("billing service: not initialized")
	}
	return rt.Collector, nil
}

func (s *Service) requireDB() (*db.DB, error) {
	rt, err := s.runtime()
	if err != nil {
		return nil, err
	}
	if rt.DB == nil {
		return nil, fmt.Errorf("billing service: not initialized")
	}
	return rt.DB, nil
}
