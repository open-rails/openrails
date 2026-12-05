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
		a.code = errorCode(body.Error.Code)
	}
	return res, nil
}

// errorCode is an endpoint's error code as OpenRails records it: at most 64
// of [a-z0-9_.-]; anything else is none, so no endpoint writes text of its
// choosing into an incident.
func errorCode(code string) string {
	if len(code) > 64 {
		return ""
	}
	for _, r := range code {
		if (r < 'a' || r > 'z') && (r < '0' || r > '9') && r != '_' && r != '.' && r != '-' {
			return ""
		}
	}
	return code
}

// classified is an endpoint's publisher whose failures carry what the
// endpoint answered (AnswerError); those a person must fix are
// ErrMisconfigured.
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
	if err == nil || errors.Is(err, notify.ErrInvalid) || errors.Is(err, notify.ErrConflict) {
		return err
	}
	return &AnswerError{Status: a.status, Code: a.code, misconfigured: errors.Is(err, httpx.ErrBlockedAddress) || misconfigured(*a), err: err}
}

// AnswerError is an endpoint's failure to take a call: its HTTP status and
// error code, when it answered.
type AnswerError struct {
	Status        int
	Code          string
	misconfigured bool
	err           error
}

func (e *AnswerError) Error() string { return e.err.Error() }

func (e *AnswerError) Unwrap() []error {
	if e.misconfigured {
		return []error{ErrMisconfigured, e.err}
	}
	return []error{e.err}
}

// misconfigured reports an answer only a person's fix changes: a refusal of
// OpenRails' credential (403, or 401 invalid_signature), a wrong route or
// method/media type (404, 405, 415), or a redirect (3xx, never followed). Any
// other answer, a User Intelligence receiver's stale_timestamp or
// malformed_batch among them, may pass.
func misconfigured(a answer) bool {
	return a.status == http.StatusForbidden ||
		a.status == http.StatusUnauthorized && a.code == "invalid_signature" ||
		a.status == http.StatusNotFound ||
		a.status == http.StatusMethodNotAllowed ||
		a.status == http.StatusUnsupportedMediaType ||
		a.status >= 300 && a.status < 400
}

// FailureDetail is what a person may read of a call's failure: what the
// endpoint answered, what is wrong with its entry, or httpx.FailureDetail's
// words for a transport error.
func FailureDetail(err error) string {
	var answered *AnswerError
	var entry *entryError
	switch {
	case errors.As(err, &answered) && answered.Status != 0:
		if answered.Code != "" {
			return fmt.Sprintf("the endpoint answered HTTP %d %s", answered.Status, answered.Code)
		}
		return fmt.Sprintf("the endpoint answered HTTP %d", answered.Status)
	case errors.As(err, &entry):
		return entry.Error()
	}
	return httpx.FailureDetail(err)
}
