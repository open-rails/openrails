package allowances

import (
	"github.com/open-rails/openrails/catalog"
	"github.com/open-rails/openrails/internal/metering"
)

// Measure is what one money rate card reads of u: whether the card counts u
// at all (its meter reads u's event type and its filter admits u), the
// meter's quantity, and the matrix cell u falls in ("" without a matrix). A
// matrix with no cell for u's value refuses u.
func Measure(m Meter, card catalog.MeteredPrice, u Usage) (int64, string, bool, error) {
	return metering.Measure(m, card, u)
}
