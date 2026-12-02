package intents

import (
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/history"
)

func intentHistoryAttribution(in gen.BillingProviderIntent, executor string) history.Attribution {
	a := history.Attribution{Origin: in.Origin, Executor: executor, OperationID: &in.ID}
	if in.Actor != nil {
		a.Actor = *in.Actor
	}
	return a
}
