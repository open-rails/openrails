package request

import (
	"encoding/json"
	"io"
	"net/http"

	"github.com/open-rails/openrails/internal/http/wireform"
)

// Stream writes a prepared binary or line-oriented response without buffering
// it into a JSON value. Set response headers before calling Stream.
func (r *Request) Stream(code int, src io.Reader) error {
	r.w.WriteHeader(code)
	_, err := io.Copy(r.w, src)
	return err
}

// Lines answers code with one JSON value per line (application/x-ndjson),
// each sent as soon as it is written; the first line fixes the status.
func (r *Request) Lines(code int) func(v any) {
	rc := http.NewResponseController(r.w)
	return func(v any) {
		if !r.wrote {
			r.wrote = true
			r.w.Header().Set("Content-Type", "application/x-ndjson")
			r.w.Header().Set("Cache-Control", "no-store")
			r.w.WriteHeader(code)
		}
		_ = json.NewEncoder(r.w).Encode(wireform.Of(v))
		_ = rc.Flush()
	}
}
