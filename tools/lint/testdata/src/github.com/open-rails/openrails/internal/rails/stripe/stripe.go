package stripe

import (
	_ "github.com/open-rails/openrails/internal/integrations/nmi" // want `imports vendor integration github.com/open-rails/openrails/internal/integrations/nmi`
	_ "github.com/open-rails/openrails/internal/integrations/stripeapi"
)

const allowedStripeURL = "https://api.stripe.com/v1/charges"
