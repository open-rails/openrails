package adaptercaller

import (
	_ "github.com/open-rails/openrails/internal/custodians"
	_ "github.com/open-rails/openrails/internal/custodians/vaulta"        // want `imports concrete adapter github.com/open-rails/openrails/internal/custodians/vaulta`
	_ "github.com/open-rails/openrails/internal/integrations/basistheory" // want `imports vendor integration github.com/open-rails/openrails/internal/integrations/basistheory`
	_ "github.com/open-rails/openrails/internal/integrations/ccbill"      // want `imports vendor integration github.com/open-rails/openrails/internal/integrations/ccbill`
	_ "github.com/open-rails/openrails/internal/integrations/fx"
	_ "github.com/open-rails/openrails/internal/integrations/hyperswitch"          // want `imports vendor integration github.com/open-rails/openrails/internal/integrations/hyperswitch`
	_ "github.com/open-rails/openrails/internal/integrations/nmi"                  // want `imports vendor integration github.com/open-rails/openrails/internal/integrations/nmi`
	_ "github.com/open-rails/openrails/internal/integrations/solana"               // want `imports vendor integration github.com/open-rails/openrails/internal/integrations/solana`
	_ "github.com/open-rails/openrails/internal/integrations/solana/subscriptions" // want `imports vendor integration github.com/open-rails/openrails/internal/integrations/solana/subscriptions`
	_ "github.com/open-rails/openrails/internal/integrations/stripeapi"            // want `imports vendor integration github.com/open-rails/openrails/internal/integrations/stripeapi`
	_ "github.com/open-rails/openrails/internal/rails"
	_ "github.com/open-rails/openrails/internal/rails/alpha" // want `imports concrete adapter github.com/open-rails/openrails/internal/rails/alpha`
)
