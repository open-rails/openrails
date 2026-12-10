package ccbill

import (
	"fmt"
	"slices"
	"strings"

	"github.com/open-rails/openrails/billing"
)

type RESTClient struct {
	config *billing.CCBillPSP
}

func NewRESTClient(cfg *billing.CCBillPSP) *RESTClient {
	return &RESTClient{
		config: requireConfig(cfg),
	}
}

// ValidateWebhookAuth pins an inbound callback to the ctx merchant's armed
// CCBill account and verifies clientSubacc is one of its configured subaccounts.
// Source-IP authentication is the CCBill rail's AllowSource at ingress; this is
// the per-merchant half.
func (c *RESTClient) ValidateWebhookAuth(clientAccnum, clientSubacc string) error {
	if clientAccnum != c.config.ClientAccnum {
		return fmt.Errorf("webhook clientAccnum mismatch: got %s, expected %s", clientAccnum, c.config.ClientAccnum)
	}
	clientSubacc = strings.TrimSpace(clientSubacc)
	if clientSubacc == "" || !slices.Contains(c.config.Subaccounts, clientSubacc) {
		return fmt.Errorf("webhook clientSubacc %q is not configured for account %s", clientSubacc, c.config.ClientAccnum)
	}
	return nil
}
