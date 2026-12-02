package db

import (
	"github.com/open-rails/openrails/internal/db/gen"
	delivery "github.com/open-rails/user-intelligence/delivery/postgres"
)

// MessageReceipts uses the same schema and query handle as the billing fact.
func MessageReceipts(q *gen.Queries) delivery.Store {
	return delivery.New(SchemaOf(q))
}
