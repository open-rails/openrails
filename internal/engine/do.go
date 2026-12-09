package engine

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strconv"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/api"
	"github.com/open-rails/openrails/internal/archivewire"
	"github.com/open-rails/openrails/internal/billingauth"
	"github.com/open-rails/openrails/internal/history"
	"github.com/open-rails/openrails/internal/http/handlers"
	httproutes "github.com/open-rails/openrails/internal/http/routes"
	"github.com/open-rails/openrails/internal/logx"
	"github.com/open-rails/openrails/internal/sdktransport"
	"github.com/open-rails/openrails/internal/service"
)

// Call is one in-process operation: the route it is, and who calls it.
type Call struct {
	// Route is the route's key: "POST /v1/subscriptions/{id}/cancel".
	Route    string
	Merchant billing.MerchantID
	// Invoker is the person the host acts for; nil is the host's own work.
	Invoker *billingauth.Invoker
	// Tx is the host transaction the operation joins; nil pins a
	// connection of the engine's pool.
	Tx pgx.Tx
	// Items is what the call spends of the route's operation limit.
	Items int64
}

// Do runs op as c.Route's operation for the host: the route's gate after
// authentication (the merchant live, its rules, its operation limit and
// the event store), the merchant's connection, then op with a service of
// the engine. Only the caller's cancellation and deadline reach it. A
// refusal is a *billing.StatusError, as the route answers it over HTTP.
func (e *Engine) Do(ctx context.Context, c Call, op func(context.Context, *service.Service) error) error {
	if err := e.CheckOpen(); err != nil {
		return err
	}
	ctx, route, err := e.hostGate().Admit(detached{ctx}, c.Route, c.Merchant, c.Invoker, c.Items, c.Tx)
	if err != nil {
		var refused *api.APIError
		if errors.As(err, &refused) {
			return statusError(ctx, refused)
		}
		return answer(ctx, e.Log, err)
	}
	if c.Tx == nil && !route.NoConn {
		var release func()
		if ctx, release, err = e.App.Runtime.DB.WithMerchantConn(ctx); err != nil {
			return answer(ctx, e.Log, fmt.Errorf("merchant db connection setup failed: %w", err))
		}
		defer release()
	}
	svc, err := service.New(e.Log, e.App.Runtime)
	if err != nil {
		return answer(ctx, e.Log, err)
	}
	return answer(ctx, e.Log, op(ctx, svc))
}

func (e *Engine) hostGate() *httproutes.HostGate {
	e.gateOnce.Do(func() { e.gate = httproutes.NewHostGate(e.App.Runtime) })
	return e.gate
}

// answer is err as an operation's caller sees it: a refusal as the route
// answers it, the caller's own cancellation as billing.ErrUnreachable, and
// any other failure as internal_error, logged against its request id.
func answer(ctx context.Context, log *slog.Logger, err error) error {
	if err == nil {
		return nil
	}
	var status *billing.StatusError
	if errors.As(err, &status) && status.Status >= 500 {
		return err
	}
	requestID := history.RequestIDFrom(ctx)
	if ctxErr := ctx.Err(); ctxErr != nil && errors.Is(err, ctxErr) {
		return fmt.Errorf("%w: %w", billing.ErrUnreachable, err)
	}
	refusal := handlers.Refusal(err)
	if refusal == nil {
		log.ErrorContext(ctx, "openrails: in-process operation failed", logx.Err(err), "request_id", requestID)
		refusal = api.Coded(billing.CodeInternalError, "")
	}
	return statusError(ctx, refusal)
}

// statusError is refusal as the route answers it: its details as the client
// decodes them from the wire, so metadata holds JSON values in either mode.
func statusError(ctx context.Context, refusal *api.APIError) error {
	out := &billing.StatusError{Status: refusal.HTTPStatus, ErrorDetails: billing.ErrorDetails{
		Type: refusal.Type, Code: refusal.Code, Message: refusal.Message, RequestID: history.RequestIDFrom(ctx), Param: refusal.Param,
		Metadata: refusal.Metadata, Invoice: refusal.Invoice, CheckoutSession: refusal.CheckoutSession, CatalogReceipt: refusal.CatalogReceipt,
	}}
	if raw, err := json.Marshal(out.ErrorDetails); err == nil {
		var wire billing.ErrorDetails
		decoder := json.NewDecoder(bytes.NewReader(raw))
		decoder.UseNumber() // as the remote client decodes
		if decoder.Decode(&wire) == nil {
			out.ErrorDetails = wire
		}
	}
	if refusal.RetryAfter > 0 {
		out.RetryAfter = strconv.FormatInt(int64((refusal.RetryAfter+time.Second-1)/time.Second), 10)
	}
	return out
}

// detached keeps only the caller's cancellation and deadline: no host
// context value (session, auth caches, a pinned connection) reaches the
// engine.
type detached struct{ context.Context }

func (detached) Value(any) any { return nil }

// Send makes one route call through a root-package handle over HTTP: a
// remote handle's own, an in-process one's through the engine's in-memory
// mount. Operator tooling and the critical suite reach the routes the Go
// client has no operation for with it.
func Send(ctx context.Context, handle any, route string, args []string, idempotencyKey string, in, out any) error {
	c, err := httpHandle(handle)
	if err != nil {
		return err
	}
	return sdktransport.SendHTTP(ctx, c, route, args, idempotencyKey, in, out)
}

// Stream is Send for a body that is not one JSON value: consume reads a
// 2xx response; any other is its refusal.
func Stream(ctx context.Context, handle any, method, path string, body io.Reader, header http.Header, consume func(*http.Response) error) error {
	c, err := httpHandle(handle)
	if err != nil {
		return err
	}
	return sdktransport.StreamHTTP(ctx, c, method, path, body, header, consume)
}

const billingArchivePath = "/v1/billing-archive"

// ExportArchive writes handle's merchant's billing archive to dst, verified
// by its integrity footer. dst may hold incomplete bytes after an error.
func ExportArchive(ctx context.Context, handle any, dst io.Writer) error {
	if dst == nil {
		return errors.New("openrails: archive writer is required")
	}
	return Stream(ctx, handle, http.MethodGet, billingArchivePath, nil, http.Header{"Accept": {"application/x-ndjson"}}, func(resp *http.Response) error {
		if _, err := archivewire.CopyVerified(dst, resp.Body); err != nil {
			return fmt.Errorf("%w: incomplete or invalid billing archive: %w", billing.ErrUnreachable, err)
		}
		return nil
	})
}

// ImportArchive restores src into handle's merchant, empty, atomically. A
// lost response can be retried with the same archive.
func ImportArchive(ctx context.Context, handle any, src io.Reader) (*billing.BillingArchiveImport, error) {
	if src == nil {
		return nil, errors.New("openrails: archive reader is required")
	}
	var out billing.BillingArchiveImport
	err := Stream(ctx, handle, http.MethodPost, billingArchivePath, src, http.Header{"Content-Type": {"application/x-ndjson"}}, func(resp *http.Response) error {
		raw, err := io.ReadAll(io.LimitReader(resp.Body, (1<<20)+1))
		switch {
		case err != nil:
			return fmt.Errorf("%w: read archive receipt: %w", billing.ErrUnreachable, err)
		case len(raw) > 1<<20:
			return fmt.Errorf("%w: archive receipt exceeds 1 MiB", billing.ErrUnreachable)
		}
		if err := json.Unmarshal(raw, &out); err != nil {
			return fmt.Errorf("%w: decode archive receipt: %w", billing.ErrUnreachable, err)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return &out, nil
}
