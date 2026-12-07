package netcheck // want package:"links network via .*"

import (
	_ "github.com/open-rails/openrails/internal/netbridge" // want "internal/modules must never import network"
	_ "github.com/open-rails/openrails/network"            // want "internal/modules must never import network"
)
