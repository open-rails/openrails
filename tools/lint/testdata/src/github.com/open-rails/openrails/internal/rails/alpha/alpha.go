package alpha

import (
	_ "github.com/open-rails/openrails/internal/custodians/vaulta" // want `imports concrete adapter github.com/open-rails/openrails/internal/custodians/vaulta`
	_ "github.com/open-rails/openrails/internal/rails"
	_ "github.com/open-rails/openrails/internal/rails/beta" // want `imports concrete adapter github.com/open-rails/openrails/internal/rails/beta`
)
