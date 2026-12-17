package handlers

import (
	"github.com/open-rails/openrails/internal/api"
	httprequest "github.com/open-rails/openrails/internal/http/request"
	"github.com/open-rails/openrails/internal/service"
)

// writeRefusal answers a typed refusal (service.RefusalOf) by its status and
// code. Any other error is an internal failure: a stable message, the cause
// logged against the request id, never raw driver text.
func writeRefusal(r *httprequest.Request, err error, internalMessage string) {
	if out := service.RefusalOf(err); out != nil {
		r.APIError(out)
		return
	}
	r.InternalError(internalMessage, err)
}

// Refusal is err as the API answers it, the same over HTTP and in process.
// Nil is an internal failure.
func Refusal(err error) *api.APIError {
	return service.RefusalOf(err)
}
