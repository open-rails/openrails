package pspimport

import (
	"context"
	"fmt"
	"slices"

	"github.com/google/uuid"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/billingimport"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/integrations/nmi"
	"github.com/open-rails/openrails/internal/merchant"
)

// AdoptNMISubscription lands one live NMI subscription OpenRails does not
// hold, arriving by webhook, through the book: on price (the price converge
// resolved its plan to), as a one-subscription book. Its start, period and
// history are read from NMI afterwards, as an import's are, beside any
// subscription of the product the customer holds. The caller proved customer
// the vault's one owner.
func (im *Importer) AdoptNMISubscription(ctx context.Context, pspID uuid.UUID, sub nmi.V5Subscription, customer uuid.UUID, price *models.Price) error {
	mid, err := merchant.Require(ctx)
	if err != nil {
		return err
	}
	if price == nil {
		return fmt.Errorf("adopt NMI subscription %s: no price for its plan", sub.ID)
	}
	psp := billing.PSPID(pspID)
	source := "nmi-adoption:" + sub.ID
	declared := billing.DeclaredSubscription{SourceID: source, Customer: billing.CustomerID(customer), Price: price.PublicID, Rail: "nmi", RailSubscriptionID: sub.ID,
		PSP: billing.PSPRef{ID: &psp}}
	res, err := billingimport.Import(ctx, im.Log, billingimport.Options{DB: im.DB, Rails: im.Rails, MerchantID: mid, Clock: im.Clock, Book: billing.DeclaredBilling{
		AsOf: im.now(), DefaultPSP: billing.PSPRef{ID: &psp}, Customers: []billing.DeclaredCustomer{{Customer: billing.CustomerID(customer)}},
		Subscriptions: []billing.DeclaredSubscription{declared},
	}})
	if err != nil {
		return err
	}
	if !slices.Contains(res.Blocked, source) {
		return nil
	}
	return fmt.Errorf("adopt NMI subscription %s: %s", sub.ID, res.Reasons[source])
}
