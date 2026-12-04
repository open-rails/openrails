package pspimport

import (
	"context"
	"fmt"
	"slices"

	"github.com/google/uuid"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/billingimport"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/rails"
)

// AdoptionIDExtractor extracts a provider subscription ID from a rail-specific
// subscription object handed to AdoptNMISubscription.
type AdoptionIDExtractor interface {
	AdoptionSubscriptionID(sub any) (string, error)
}

// AdoptSubscription lands one live provider subscription OpenRails does not
// hold through the book on price, as a one-subscription book. Its start,
// period and history are read from the provider afterwards, beside any
// subscription of the product the customer holds.
func (im *Importer) AdoptSubscription(ctx context.Context, pspID uuid.UUID, rail, railSubscriptionID string, customer uuid.UUID, price *models.Price) error {
	mid, err := merchant.Require(ctx)
	if err != nil {
		return err
	}
	if price == nil {
		return fmt.Errorf("adopt %s subscription %s: no price for its plan", rail, railSubscriptionID)
	}
	psp := billing.PSPID(pspID)
	source := rail + "-adoption:" + railSubscriptionID
	declared := billing.DeclaredSubscription{SourceID: source, Customer: billing.CustomerID(customer), Price: price.PublicID, Rail: billing.Rail(rail), RailSubscriptionID: railSubscriptionID,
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
	return fmt.Errorf("adopt %s subscription %s: %s", rail, railSubscriptionID, res.Reasons[source])
}

// AdoptNMISubscription lands one live NMI subscription OpenRails does not
// hold, arriving by webhook, through the book.
func (im *Importer) AdoptNMISubscription(ctx context.Context, pspID uuid.UUID, sub any, customer uuid.UUID, price *models.Price) error {
	var id string
	if extractor, ok := rails.As[AdoptionIDExtractor](im.Rails, models.RailNMI); ok {
		var err error
		if id, err = extractor.AdoptionSubscriptionID(sub); err != nil {
			return err
		}
	} else if s, ok := sub.(string); ok {
		id = s
	} else {
		return fmt.Errorf("adopt NMI subscription: no NMI rail registered to read %T", sub)
	}
	return im.AdoptSubscription(ctx, pspID, string(models.RailNMI), id, customer, price)
}
