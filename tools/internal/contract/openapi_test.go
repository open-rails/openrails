package contract

import (
	"encoding/json"
	"os"
	"reflect"
	"slices"
	"testing"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/http/routes"
)

func TestOpenAPIErrorSchemaAndRouteSemantics(t *testing.T) {
	m, err := newModel(os.DirFS("../../.."), routes.Catalog())
	if err != nil {
		t.Fatalf("newModel: %v", err)
	}
	raw, err := m.openAPI()
	if err != nil {
		t.Fatalf("openAPI: %v", err)
	}
	var doc struct {
		Components struct {
			Schemas map[string]struct {
				Properties map[string]any `json:"properties"`
			} `json:"schemas"`
		} `json:"components"`
		Paths map[string]map[string]struct {
			Parameters []struct {
				Name string `json:"name"`
				In   string `json:"in"`
			} `json:"parameters"`
		} `json:"paths"`
	}
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatalf("unmarshal openapi: %v", err)
	}

	// components.schemas.Error must carry every JSON field of billing.ErrorDetails.
	errSchema, ok := doc.Components.Schemas["Error"]
	if !ok {
		t.Fatalf("components.schemas.Error missing")
	}
	var wantFields []string
	for _, f := range fieldsOf(reflect.TypeFor[billing.ErrorDetails]()) {
		wantFields = append(wantFields, f.name)
	}
	var gotFields []string
	for name := range errSchema.Properties {
		gotFields = append(gotFields, name)
	}
	slices.Sort(wantFields)
	slices.Sort(gotFields)
	if !slices.Equal(gotFields, wantFields) {
		t.Fatalf("Error properties = %v, want %v", gotFields, wantFields)
	}

	// GET .../payment-intent routes read ?idempotency_key= query parameter, never Idempotency-Key header.
	for _, path := range []string{
		"/v1/me/invoices/{id}/payment-intent",
		"/v1/invoices/{id}/payment-intent",
		"/v1/me/checkout-sessions/{id}/payment-intent",
		"/v1/checkout-sessions/{id}/payment-intent",
	} {
		op, ok := doc.Paths[path]["get"]
		if !ok {
			t.Fatalf("missing GET %s", path)
		}
		hasQuery := false
		for _, p := range op.Parameters {
			if p.Name == "Idempotency-Key" && p.In == "header" {
				t.Errorf("GET %s must not declare Idempotency-Key header", path)
			}
			if p.Name == "idempotency_key" && p.In == "query" {
				hasQuery = true
			}
		}
		if !hasQuery {
			t.Errorf("GET %s must declare idempotency_key query parameter", path)
		}
	}

	// Hard-cut mandates routes exist; legacy agreements routes do not.
	if _, ok := doc.Paths["/v1/me/mandates"]["get"]; !ok {
		t.Errorf("missing GET /v1/me/mandates")
	}
	if _, ok := doc.Paths["/v1/me/mandates/{id}/reconsent"]["post"]; !ok {
		t.Errorf("missing POST /v1/me/mandates/{id}/reconsent")
	}
	if _, ok := doc.Paths["/v1/me/mandates/{id}/revoke"]["post"]; !ok {
		t.Errorf("missing POST /v1/me/mandates/{id}/revoke")
	}
	if _, ok := doc.Paths["/v1/me/agreements"]; ok {
		t.Errorf("legacy /v1/me/agreements route must not exist")
	}
	if _, ok := doc.Paths["/v1/me/agreements/{id}/revoke"]; ok {
		t.Errorf("legacy /v1/me/agreements/{id}/revoke route must not exist")
	}
}
