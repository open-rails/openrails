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

const (
	badStripe   = "https://api.stripe.com/v1/invoices"                     // want `contains raw vendor API URL literal "api.stripe.com"`
	badNMI      = "https://secure.nmi.com/api/query.php"                   // want `contains raw vendor API URL literal "secure.nmi.com"`
	badCCBill   = "https://datalink.ccbill.com/data/main"                  // want `contains raw vendor API URL literal "datalink.ccbill.com"`
	badNMIAlias = "https://secure.networkmerchants.com/api/transact.php"   // want `contains raw vendor API URL literal "secure.networkmerchants.com"`
	badFlexForm = "https://sandbox-api.ccbill.com/wap-frontflex/flexforms" // want `contains raw vendor API URL literal "api.ccbill.com"`
	okURL       = "https://example.com/v1/health"
)
