// Package rails forwards to internal/rails.
package rails

import (
	"github.com/open-rails/openrails/internal/db/models"
	corerails "github.com/open-rails/openrails/internal/rails"
)

// IsNMI reports whether the rail is the NMI gateway.
func IsNMI(rail models.Rail) bool { return corerails.IsNMI(rail) }

// SameRail reports whether two rail identifiers name the same rail.
func SameRail(a, b models.Rail) bool { return corerails.SameRail(a, b) }
