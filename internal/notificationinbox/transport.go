package notificationinbox

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/open-rails/helpers/notify"

	"github.com/open-rails/openrails/internal/config"
	"github.com/open-rails/openrails/internal/shared/httpx"
)

// endpointClient reaches notice endpoints through config.EndpointPolicy: no
// proxy, each connection's resolved address checked after DNS, so a name
// cannot point it at a private or metadata address. The publisher follows
// no redirect. Each answer's status is noted (recorder).
func endpointClient() *http.Client {
	c := config.EndpointPolicy.Client(15 * time.Second)
	c.Transport = recorder{c.Transport}
	return c
}

// answer is what an endpoint answered one call: its status and error code.
type answer struct {
	status int
	code   string
}

type answerKey struct{}

// recorder notes the endpoint's answer in the request's context, for
// classified to read once the publisher returns.
type recorder struct{ base http.RoundTripper }

func (r recorder) RoundTrip(req *http.Request) (*http.Response, error) {
	res, err := r.base.RoundTrip(req)
	a, _ := req.Context().Value(answerKey{}).(*answer)
	if err != nil || a == nil {
		return res, err
	}
	a.status = res.StatusCode
	if res.StatusCode >= 400 {
		raw, _ := io.ReadAll(io.LimitReader(res.Body, 64<<10))
		_ = res.Body.Close()
		res.Body = io.NopCloser(bytes.NewReader(raw))
		var body struct {
			Error struct {
				Code string `json:"code"`
			} `json:"error"`
		}
		_ = json.Unmarshal(raw, &body)
		a.code = body.Error.Code
	}
	return res, nil
}

// classified is an endpoint's publisher whose failures that a person must
// fix are ErrBroken.
type classified struct{ notify.Publisher }

func (p classified) Publish(ctx context.Context, batch []notify.Publication, tx ...pgx.Tx) error {
	return classify(ctx, func(ctx context.Context) error { return p.Publisher.Publish(ctx, batch, tx...) })
}

func (p classified) Withdraw(ctx context.Context, batch []notify.Withdrawal, tx ...pgx.Tx) error {
	return classify(ctx, func(ctx context.Context) error { return p.Publisher.Withdraw(ctx, batch, tx...) })
}

func classify(ctx context.Context, call func(context.Context) error) error {
	a := &answer{}
	err := call(context.WithValue(ctx, answerKey{}, a))
	switch {
	case err == nil, errors.Is(err, notify.ErrInvalid), errors.Is(err, notify.ErrConflict):
		return err
	case errors.Is(err, httpx.ErrBlockedAddress), broken(*a):
		return fmt.Errorf("%w: %w", ErrBroken, err)
	}
	return err
}

// broken reports an answer only a person's fix changes: a 4xx but a
// timeout's or a rate limit's, or a receiver reporting itself misconfigured.
func broken(a answer) bool {
	switch {
	case a.status >= 400 && a.status < 500:
		return a.status != http.StatusRequestTimeout && a.status != http.StatusTooManyRequests
	case a.status == http.StatusInternalServerError:
		return a.code == "misconfigured"
	}
	return false
}
