//go:build integration

package critical_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"reflect"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails"
	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/embedded"
	internalengine "github.com/open-rails/openrails/internal/engine"
	"github.com/open-rails/openrails/internal/http/routes"
	"github.com/open-rails/openrails/internal/http/wireform"
)

// The routes the Go client has no operation for are driven by their catalog
// Name, over HTTP: an in-process handle through the engine's in-memory
// mount, a remote one over its server. Their handlers run as a request
// runs them.

var routesByName = func() map[string]routes.Route {
	out := map[string]routes.Route{}
	for _, r := range routes.Catalog() {
		if r.Name == "" {
			continue
		}
		if _, dup := out[r.Name]; dup {
			panic("two routes are named " + r.Name)
		}
		out[r.Name] = r
	}
	return out
}()

// invoke calls the route named name through h. args are the route's, in
// order: its Idempotency-Key when it reads one, its path wildcards (strings
// or Stringers), its body (a batch's items alone) and its query. Out is its
// answer (a batch's items alone).
func invoke[Out any](ctx context.Context, h *openrails.Client, name string, args ...any) (Out, error) {
	var out Out
	r, path, in := routeRequest(name, args)
	if batched(r) && reflect.TypeOf(out) != nil && reflect.TypeOf(out).Kind() == reflect.Slice {
		var page struct{ Items Out }
		err := internalengine.Send(ctx, h, r.Method+" "+path, nil, idempotencyKey(r, args), in, &page)
		return page.Items, err
	}
	err := internalengine.Send(ctx, h, r.Method+" "+path, nil, idempotencyKey(r, args), in, &out)
	return out, err
}

// invokeErr is invoke for a route that answers no body.
func invokeErr(ctx context.Context, h *openrails.Client, name string, args ...any) error {
	r, path, in := routeRequest(name, args)
	return internalengine.Send(ctx, h, r.Method+" "+path, nil, idempotencyKey(r, args), in, nil)
}

// routeRequest is the route name names, its path filled with args'
// wildcards and query, and its body.
func routeRequest(name string, args []any) (routes.Route, string, any) {
	r, ok := routesByName[name]
	if !ok {
		panic("no route is named " + name)
	}
	if r.IdempotencyKey {
		args = args[1:]
	}
	segments := strings.Split(r.Path, "/")
	for i, segment := range segments {
		if strings.HasPrefix(segment, "{") {
			segments[i] = url.PathEscape(fmt.Sprint(args[0]))
			args = args[1:]
		}
	}
	path := strings.Join(segments, "/")
	var body any
	if r.Request != nil {
		body, args = args[0], args[1:]
		if batched(r) {
			batch := reflect.New(reflect.TypeOf(r.Request)).Elem()
			batch.Field(0).Set(reflect.ValueOf(body))
			body = batch.Interface()
		}
	}
	if r.Query != nil {
		q, err := wireform.Encode(args[0])
		if err != nil {
			panic(err)
		}
		if len(q) > 0 {
			path += "?" + q.Encode()
		}
	}
	return r, path, body
}

func idempotencyKey(r routes.Route, args []any) string {
	if !r.IdempotencyKey {
		return ""
	}
	return args[0].(string)
}

// batched reports a route whose body is a batch, {"items": [...]}.
func batched(r routes.Route) bool {
	t := reflect.TypeOf(r.Request)
	return t != nil && t.Kind() == reflect.Struct && strings.HasSuffix(t.Name(), "BatchParams") && t.NumField() == 1
}

// exportArchive writes h's merchant's billing archive to dst.
func exportArchive(ctx context.Context, h *openrails.Client, dst io.Writer) error {
	return internalengine.ExportArchive(ctx, h, dst)
}

// importArchive restores src into h's merchant.
func importArchive(ctx context.Context, h *openrails.Client, src io.Reader) (*billing.BillingArchiveImport, error) {
	return internalengine.ImportArchive(ctx, h, src)
}

// withTx is h joining the host transaction tx.
func withTx(t *testing.T, h *openrails.Client, tx pgx.Tx) *openrails.Client {
	t.Helper()
	out, err := embedded.WithTx(h, tx)
	require.NoError(t, err)
	return out
}

// admitCaptured admits p and, admitted, captures its stated usage at once.
func admitCaptured(ctx context.Context, g *openrails.Gate, p billing.AdmitParams) (*openrails.Ticket, error) {
	ticket, err := g.Admit(ctx, p)
	if err != nil || !ticket.Allowed() {
		return ticket, err
	}
	return ticket, ticket.Capture(ctx, nil)
}

// queryMetricsBatch is POST /v1/metrics/batch through h: answer hears each line.
func queryMetricsBatch(ctx context.Context, h *openrails.Client, params billing.QueryMetricsBatchParams, answer func(billing.MetricsBatchAnswer) error) error {
	body, err := json.Marshal(params)
	if err != nil {
		return err
	}
	header := http.Header{"Content-Type": {"application/json"}, "Accept": {"application/x-ndjson"}}
	return internalengine.Stream(ctx, h, http.MethodPost, "/v1/metrics/batch", bytes.NewReader(body), header, func(resp *http.Response) error {
		decoder := json.NewDecoder(resp.Body)
		decoder.UseNumber()
		for {
			var line billing.MetricsBatchAnswer
			if err := decoder.Decode(&line); err == io.EOF {
				return nil
			} else if err != nil {
				return err
			}
			if err := answer(line); err != nil {
				return err
			}
		}
	})
}
