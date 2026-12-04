package allowances

import (
	"fmt"
	"net/http"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/catalog"
	"github.com/open-rails/openrails/internal/shared/apperr"
)

// Measure is what one money rate card reads of u: whether the card counts u
// at all (its meter reads u's event type and its filter admits u), the
// meter's quantity, and the matrix cell u falls in ("" without a matrix). A
// matrix with no cell for u's value refuses u.
func Measure(m Meter, card catalog.MeteredPrice, u Usage) (int64, string, bool, error) {
	if m.EventType != u.EventType || !m.Admits(card.Filter, u.event()) {
		return 0, "", false, nil
	}
	q, err := quantity(m, u)
	if err != nil || q == 0 {
		return 0, "", false, err
	}
	cell := ""
	if card.Pricing.PerUnit != nil && card.Pricing.PerUnit.Matrix != nil {
		matrix := card.Pricing.PerUnit.Matrix
		value, field := u.event().Text(m.Property(matrix.Dimension))
		if _, ok := matrix.Cells[value]; !ok {
			return 0, "", false, &apperr.Error{Status: http.StatusUnprocessableEntity, Code: billing.CodeUsageNotPriced, Param: "usage." + field,
				Message: fmt.Sprintf("meter %q has no price for %s %q", card.Meter, matrix.Dimension, value)}
		}
		cell = value
	}
	return q, cell, true, nil
}
