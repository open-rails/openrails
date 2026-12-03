package messages

import (
	"fmt"
	"maps"
	"slices"

	"github.com/open-rails/openrails/billing"
)

// Check validates a merchant's messages document: each event type it names
// is one a message can be about.
func Check(s billing.MessageSettings) error {
	for _, kind := range slices.Sorted(maps.Keys(s.Events)) {
		if !Known(kind) {
			return fmt.Errorf("events.%s: not an event type a message can be about", kind)
		}
	}
	return nil
}
