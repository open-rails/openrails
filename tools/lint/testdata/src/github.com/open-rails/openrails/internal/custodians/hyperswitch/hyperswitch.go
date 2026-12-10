package hyperswitch

import (
	_ "github.com/open-rails/openrails/internal/custodians/basistheory" // want `imports concrete adapter github.com/open-rails/openrails/internal/custodians/basistheory`
	_ "github.com/open-rails/openrails/internal/integrations/nmi"
	_ "github.com/open-rails/openrails/internal/integrations/stripeapi" // want `imports vendor integration github.com/open-rails/openrails/internal/integrations/stripeapi`
)
