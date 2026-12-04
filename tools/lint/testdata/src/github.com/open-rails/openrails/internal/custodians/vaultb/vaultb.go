package vaultb

import (
	_ "github.com/open-rails/openrails/internal/custodians"
	_ "github.com/open-rails/openrails/internal/custodians/vaulta" // want `imports concrete adapter github.com/open-rails/openrails/internal/custodians/vaulta`
)
