package billing

import (
	"bytes"
	"encoding/json"
	"fmt"
	"reflect"

	"github.com/open-rails/openrails/internal/configdocument"
)

// MaxMerchantConfigurationBytes bounds a merchant configuration document.
const MaxMerchantConfigurationBytes = 1 << 20

// ParseMerchantConfigurationYAML reads one UpdateMerchantConfiguration
// document, YAML or JSON, bounded and without aliases, anchors, tags or
// duplicate fields. A field it does not take is dropped and named in
// ignored, each "path: why", for the caller to warn of; the HTTP API refuses
// one instead.
func ParseMerchantConfigurationYAML(raw []byte) (params *UpdateMerchantConfigurationParams, ignored []string, err error) {
	body, err := configdocument.YAMLToJSON(raw, MaxMerchantConfigurationBytes)
	if err != nil {
		return nil, nil, err
	}
	if err := configdocument.GuardJSON(body, MaxMerchantConfigurationBytes); err != nil {
		return nil, nil, err
	}
	body, dropped, err := configdocument.Walker{Tag: "json"}.StripJSON(body, reflect.TypeFor[UpdateMerchantConfigurationParams]())
	if err != nil {
		return nil, nil, err
	}
	for _, field := range dropped {
		ignored = append(ignored, field.Path+": "+field.Reason())
	}
	params, err = parseMerchantConfigurationJSON(body)
	return params, ignored, err
}

func parseMerchantConfigurationJSON(raw []byte) (*UpdateMerchantConfigurationParams, error) {
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	var params UpdateMerchantConfigurationParams
	if err := decoder.Decode(&params); err != nil {
		return nil, err
	}
	if params.ExpectedRevision != nil && *params.ExpectedRevision < 0 {
		return nil, fmt.Errorf("expected_revision must not be negative")
	}
	return &params, nil
}
