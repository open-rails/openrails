package db

import (
	"context"

	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/sqlschema"
)

// Notify sends payload on prefix + the OpenRails schema q runs against,
// delivered when q's transaction commits.
func Notify(ctx context.Context, q *gen.Queries, prefix, payload string) error {
	return q.Notify(ctx, gen.NotifyParams{Channel: prefix + SchemaOf(q), Payload: payload})
}

// SchemaOf is the OpenRails schema q's statements run against.
func SchemaOf(q *gen.Queries) string {
	if q == nil {
		return sqlschema.Authored
	}
	switch h := q.DBTX().(type) {
	case schemaTx:
		return h.rw.schema()
	case schemaDBTX:
		return h.rw.schema()
	case pooledDBTX:
		if h.schema != "" {
			return h.schema
		}
	}
	return sqlschema.Authored
}
