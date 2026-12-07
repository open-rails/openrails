package adaptercaller

import (
	_ "github.com/open-rails/openrails/internal/custodians/vaulta"
	_ "github.com/open-rails/openrails/internal/integrations/basistheory"
	_ "github.com/open-rails/openrails/internal/integrations/ccbill"
	_ "github.com/open-rails/openrails/internal/integrations/hyperswitch"
	_ "github.com/open-rails/openrails/internal/integrations/nmi"
	_ "github.com/open-rails/openrails/internal/integrations/solana"
	_ "github.com/open-rails/openrails/internal/integrations/stripeapi"
	_ "github.com/open-rails/openrails/internal/rails/alpha"
)

const (
	testStripe = "https://api.stripe.com/v1/invoices"
	testNMI    = "https://secure.nmi.com/api/query.php"
	testCCBill = "https://datalink.ccbill.com/data/main"
)
