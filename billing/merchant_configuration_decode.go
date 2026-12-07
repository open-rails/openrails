package billing

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"strings"

	"github.com/open-rails/openrails/internal/configdocument"
)

// MaxMerchantConfigurationBytes bounds a merchant configuration document.
const MaxMerchantConfigurationBytes = 1 << 20

// ParseMerchantConfigurationYAML reads one UpdateMerchantConfiguration
// document, YAML or JSON, bounded and without aliases, anchors, tags,
// duplicate fields or unknown fields.
func ParseMerchantConfigurationYAML(raw []byte) (*UpdateMerchantConfigurationParams, error) {
	body, err := configdocument.YAMLToJSON(raw, MaxMerchantConfigurationBytes)
	if err != nil {
		return nil, err
	}
	return parseMerchantConfigurationJSON(body)
}

func parseMerchantConfigurationJSON(raw []byte) (*UpdateMerchantConfigurationParams, error) {
	if err := configdocument.GuardJSON(raw, MaxMerchantConfigurationBytes); err != nil {
		return nil, err
	}
	// An operator's document naming a field it does not take is refused,
	// naming the field and the one it nearly spells or what replaced it.
	w := configdocument.Walker{Tag: "json", Removed: map[string]string{"currencies": "renamed pricing_units"}}
	if _, unknown, err := w.StripJSON(raw, reflect.TypeFor[UpdateMerchantConfigurationParams]()); err != nil {
		return nil, err
	} else if len(unknown) > 0 {
		parts := make([]string, 0, len(unknown))
		for _, field := range unknown {
			if field.Replaced != "" {
				parts = append(parts, fmt.Sprintf("%s: %s", field.Path, field.Reason()))
				continue
			}
			part := fmt.Sprintf("unknown field %q", field.Path)
			if field.Meant != "" {
				part += fmt.Sprintf("; did you mean %q?", field.Meant)
			}
			parts = append(parts, part)
		}
		return nil, errors.New(strings.Join(parts, "; "))
	}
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
