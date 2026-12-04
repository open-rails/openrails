// Package customerkey is the merchant's own key for a customer: what a key
// may be, and the customers the merchant's keys name. A key is never a
// UUID, so a reference holding an id or a key is never ambiguous.
package customerkey

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/google/uuid"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db/gen"
)

// Check refuses what no key can be: a key is 1 to billing.MaxCustomerKeyBytes
// bytes of printable UTF-8 without surrounding spaces, and never a UUID in any
// spelling, nor "." or "..", which no path segment carries.
func Check(key string) error {
	switch {
	case key == "":
		return errors.New("key must not be empty")
	case len(key) > billing.MaxCustomerKeyBytes:
		return fmt.Errorf("key exceeds %d bytes", billing.MaxCustomerKeyBytes)
	case !utf8.ValidString(key) || strings.ContainsFunc(key, func(r rune) bool { return !unicode.IsPrint(r) }):
		return errors.New("key must be printable text")
	case strings.TrimSpace(key) != key:
		return errors.New("key must not start or end with a space")
	case key == "." || key == "..":
		return errors.New(`key must not be "." or ".."`)
	}
	if _, err := uuid.Parse(key); err == nil {
		return errors.New("key must not be a UUID: name the customer by its id instead")
	}
	return nil
}

// Ref reads a reference to a customer, its id or its key: a UUID is an id,
// anything else a key. A UUID that is no customer id is an error.
func Ref(ref string) (id billing.CustomerID, key string, err error) {
	if _, err := uuid.Parse(ref); err != nil {
		return billing.CustomerID{}, ref, Check(ref)
	}
	id, err = billing.ParseCustomerID(ref)
	return id, "", err
}

// Resolve is the merchant's customers holding keys, by key, in one read; a
// key none holds is absent.
func Resolve(ctx context.Context, q *gen.Queries, merchant uuid.UUID, keys []string) (map[string]billing.CustomerID, error) {
	out := make(map[string]billing.CustomerID, len(keys))
	if len(keys) == 0 {
		return out, nil
	}
	unique := slices.Compact(slices.Sorted(slices.Values(keys)))
	rows, err := q.ListCustomerIDsByKey(ctx, gen.ListCustomerIDsByKeyParams{MerchantID: merchant, Keys: unique})
	if err != nil {
		return nil, err
	}
	for _, row := range rows {
		out[row.Key] = billing.CustomerID(row.ID)
	}
	return out, nil
}
