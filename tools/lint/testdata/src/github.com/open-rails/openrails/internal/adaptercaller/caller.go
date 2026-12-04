package adaptercaller

import (
	_ "github.com/open-rails/openrails/internal/custodians"
	_ "github.com/open-rails/openrails/internal/custodians/vaulta" // want `imports concrete adapter github.com/open-rails/openrails/internal/custodians/vaulta`
	_ "github.com/open-rails/openrails/internal/rails"
	_ "github.com/open-rails/openrails/internal/rails/alpha" // want `imports concrete adapter github.com/open-rails/openrails/internal/rails/alpha`
)
