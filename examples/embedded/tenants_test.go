package main

import (
	"fmt"

	"github.com/open-rails/openrails/billing"
)

// One AuthKit with several user bases: every tenant signs in at issuer, so
// each merchant names the tenants whose users are its customers.
func Example_tenants() {
	var shop, studio billing.MerchantDocument // each merchant's document, parsed as newBilling does
	const (
		retail    = "0193d7a0-5c1e-7b3a-9f10-2a6b4c8d0e01" // AuthKit tenant ids (iam.TenantID)
		wholesale = "0193d7a0-5c1e-7b3a-9f10-2a6b4c8d0e02"
		artists   = "0193d7a0-5c1e-7b3a-9f10-2a6b4c8d0e03"
	)
	// guide:embedded-tenants
	merchants := []billing.MerchantDeclaration{
		{MerchantDocument: shop, Issuer: issuer, Tenants: []string{retail, wholesale}}, // two user bases buy from the shop
		{MerchantDocument: studio, Issuer: issuer, Tenants: []string{artists}},         // a third from the studio; any other tenant reaches neither
	}
	// guide:end
	fmt.Println(len(merchants))
	// Output: 2
}
