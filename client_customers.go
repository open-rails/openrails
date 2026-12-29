package openrails

import (
	"context"
	"iter"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/sdktransport"
)

// Entitlements is what customers may use: the content gate and comps.
type Entitlements struct{ c *Client }

// Entitlements is the handle's entitlement operations.
func (c *Client) Entitlements() Entitlements { return Entitlements{c} }

// Check is the content gate: which of params.Entitlements the customer
// holds, the keys it holds under params.Prefixes, at params.At (zero: now),
// and with params.Tenure each key's elapsed access. A remote APIKey handle
// answers a current exact-key check from its entitlement cache when every
// key is allowed there (EntitlementCheckCacheOptions), unless Uncached.
func (g Entitlements) Check(ctx context.Context, params billing.CheckEntitlementsParams) (*billing.EntitlementCheck, error) {
	if g.c != nil && g.c.transport == nil {
		return g.c.checkEntitlements(ctx, params, !g.c.uncached)
	}
	return call[*billing.EntitlementCheck](ctx, g.c, sdktransport.RouteCheck, nil, "", params)
}

// List lists the keys customers hold at params.At: those params.CustomerIDs
// names, or the holders of the one key params.Entitlements names.
func (g Entitlements) List(ctx context.Context, params billing.EntitlementListParams) iter.Seq2[billing.CustomerEntitlement, error] {
	return paged[billing.EntitlementListParams, billing.CustomerEntitlement](ctx, g.c, "GET /v1/entitlements", &params, &params.Cursor)
}

// CreateGrant grants one product free to one customer. Pass WithIdempotencyKey
// (required) so retries replay the same grant.
func (g Entitlements) CreateGrant(ctx context.Context, params billing.CreateEntitlementGrantParams, opts ...CallOption) (*billing.EntitlementGrant, error) {
	key := resolveCallOptions(opts).idempotencyKey
	return call[*billing.EntitlementGrant](ctx, g.c, "POST /v1/entitlement-grants", nil, key, params)
}

// Grant grants products free (comps and trials), across customers, all or
// none. Pass WithIdempotencyKey (required) so retries replay the same grants.
func (g Entitlements) Grant(ctx context.Context, grants []billing.CreateEntitlementGrantParams, opts ...CallOption) ([]billing.EntitlementGrant, error) {
	key := resolveCallOptions(opts).idempotencyKey
	out, err := call[billing.CreateEntitlementGrantBatchResult](ctx, g.c, "POST /v1/entitlement-grants/batch", nil, key, billing.CreateEntitlementGrantBatchParams{Items: grants})
	return out.Items, err
}

// RequestRenewal asks up to billing.MaxBatchItems customers who hold
// params.ProductID free to subscribe: their access ends at each item's
// GraceEndsAt (defaulting to params.GraceEndsAt), at least
// billing.MinAccessRenewalGrace ahead, optionally with a discount attached, and
// they are told by an access_renewal_required notice and a reminder 48 hours
// before. Customers who paid, hold a staff grant or hold no free access are
// skipped, and a later deadline an earlier request promised is kept
// (billing.AccessRenewalOutcome). DryRun previews the same answer, CutGrants
// included. Pass WithIdempotencyKey (required unless DryRun) so retries replay
// safely.
func (g Entitlements) RequestRenewal(ctx context.Context, params billing.RequestAccessRenewalParams, opts ...CallOption) (*billing.RequestAccessRenewalResult, error) {
	key := resolveCallOptions(opts).idempotencyKey
	return call[*billing.RequestAccessRenewalResult](ctx, g.c, "POST /v1/entitlement-grants/request-renewal", nil, key, params)
}

// Revoke ends a grant; one not yet started is removed. Again changes nothing.
func (g Entitlements) Revoke(ctx context.Context, id billing.EntitlementGrantID, params billing.RevokeEntitlementGrantParams) (*billing.DeleteResult, error) {
	return call[*billing.DeleteResult](ctx, g.c, "POST /v1/entitlement-grants/{id}/revoke", []string{id.String()}, "", params)
}

// ListGrants lists grants, newest first: the one to revoke.
func (g Entitlements) ListGrants(ctx context.Context, params billing.EntitlementGrantListParams) iter.Seq2[billing.EntitlementGrant, error] {
	return paged[billing.EntitlementGrantListParams, billing.EntitlementGrant](ctx, g.c, "GET /v1/entitlement-grants", &params, &params.Cursor)
}

// Customers is the merchant's customers: their accounts and credit.
type Customers struct{ c *Client }

// Customers is the handle's customer operations.
func (c *Client) Customers() Customers { return Customers{c} }

// List lists the merchant's customers, newest first.
func (g Customers) List(ctx context.Context, params billing.CustomerListParams) iter.Seq2[billing.Customer, error] {
	return paged[billing.CustomerListParams, billing.Customer](ctx, g.c, "GET /v1/customers", &params, &params.Cursor)
}

// Get reads a customer: key, contact, settings, default card and, per
// currency, balance and payment summary.
func (g Customers) Get(ctx context.Context, id billing.CustomerID) (*billing.Customer, error) {
	return call[*billing.Customer](ctx, g.c, "GET /v1/customers/{customer_id}", []string{id.String()}, "", nil)
}

// Create makes one customer OpenRails has not billed yet and returns its
// customer record.
func (g Customers) Create(ctx context.Context, params billing.CreateCustomerParams) (*billing.Customer, error) {
	return call[*billing.Customer](ctx, g.c, "POST /v1/customers", nil, "", params)
}

// Ensure makes the customers OpenRails has not billed yet, so they are
// listed and read like any other. Again changes nothing.
func (g Customers) Ensure(ctx context.Context, ids []billing.CustomerID) error {
	_, err := call[billing.EnsureCustomersResult](ctx, g.c, "POST /v1/customers/batch", nil, "", billing.EnsureCustomersParams{CustomerIDs: ids})
	return err
}

// Update changes the key and settings params names, making a customer not
// billed yet.
func (g Customers) Update(ctx context.Context, id billing.CustomerID, params billing.UpdateCustomerParams) (*billing.CustomerSettingsResult, error) {
	return call[*billing.CustomerSettingsResult](ctx, g.c, "PATCH /v1/customers/{customer_id}", []string{id.String()}, "", params)
}

// Delete is the customer's account deletion: its live subscriptions are
// canceled as an account deletion, then its personal data is erased. Its
// billing records stay. Optional params supply verified emails for matching
// import records. Continue a host purge only after CustomerErasureCommitted.
func (g Customers) Delete(ctx context.Context, id billing.CustomerID, params ...billing.DeleteCustomerParams) (*billing.CustomerErasureResult, error) {
	var body any
	var evidence billing.DeleteCustomerParams
	for _, p := range params {
		evidence.Emails = append(evidence.Emails, p.Emails...)
	}
	if len(evidence.Emails) > 0 {
		body = evidence
	}
	return call[*billing.CustomerErasureResult](ctx, g.c, "DELETE /v1/customers/{customer_id}", []string{id.String()}, "", body)
}

// CreateSession mints a short-lived opaque browser session (csess_) scoped
// strictly to /v1/me/* routes for one existing customer. ClientSecret is
// returned only once.
func (g Customers) CreateSession(ctx context.Context, params billing.CreateCustomerSessionParams) (*billing.CustomerSession, error) {
	return call[*billing.CustomerSession](ctx, g.c, "POST /v1/customer-sessions", nil, "", params)
}

// RevokeSession immediately revokes an active customer session so its bearer
// secret is rejected on subsequent /v1/me/* calls.
func (g Customers) RevokeSession(ctx context.Context, id billing.CustomerSessionID) (*billing.DeleteResult, error) {
	return call[*billing.DeleteResult](ctx, g.c, "DELETE /v1/customer-sessions/{id}", []string{id.String()}, "", nil)
}

// ListAddresses lists a customer's saved addresses in creation order.
func (g Customers) ListAddresses(ctx context.Context, id billing.CustomerID) iter.Seq2[billing.CustomerAddress, error] {
	return func(yield func(billing.CustomerAddress, error) bool) {
		page, err := call[billing.ListPage[billing.CustomerAddress]](ctx, g.c, "GET /v1/customers/{customer_id}/addresses", []string{id.String()}, "", nil)
		if err != nil {
			yield(billing.CustomerAddress{}, err)
			return
		}
		for _, item := range page.Items {
			if !yield(item, nil) {
				return
			}
		}
	}
}

// CreateAddress saves a new postal/shipping address for a customer.
func (g Customers) CreateAddress(ctx context.Context, id billing.CustomerID, params billing.CreateCustomerAddressParams) (*billing.CustomerAddress, error) {
	return call[*billing.CustomerAddress](ctx, g.c, "POST /v1/customers/{customer_id}/addresses", []string{id.String()}, "", params)
}

// GetAddress reads one saved address of a customer.
func (g Customers) GetAddress(ctx context.Context, id billing.CustomerID, addressID billing.AddressID) (*billing.CustomerAddress, error) {
	return call[*billing.CustomerAddress](ctx, g.c, "GET /v1/customers/{customer_id}/addresses/{address_id}", []string{id.String(), addressID.String()}, "", nil)
}

// UpdateAddress updates a saved address of a customer.
func (g Customers) UpdateAddress(ctx context.Context, id billing.CustomerID, addressID billing.AddressID, params billing.UpdateCustomerAddressParams) (*billing.CustomerAddress, error) {
	return call[*billing.CustomerAddress](ctx, g.c, "PATCH /v1/customers/{customer_id}/addresses/{address_id}", []string{id.String(), addressID.String()}, "", params)
}

// DeleteAddress deletes a saved address of a customer. Deleting the default
// address clears the customer's default_address_id pointer.
func (g Customers) DeleteAddress(ctx context.Context, id billing.CustomerID, addressID billing.AddressID) (*billing.DeleteResult, error) {
	return call[*billing.DeleteResult](ctx, g.c, "DELETE /v1/customers/{customer_id}/addresses/{address_id}", []string{id.String(), addressID.String()}, "", nil)
}

// CreateDiscount attaches an active discount (or claims an offer code) onto a
// customer for automatic application on their next eligible checkout.
func (g Customers) CreateDiscount(ctx context.Context, id billing.CustomerID, params billing.CreateCustomerDiscountParams) (*billing.CustomerDiscount, error) {
	return call[*billing.CustomerDiscount](ctx, g.c, "POST /v1/customers/{customer_id}/discounts", []string{id.String()}, "", params)
}

// ApplyDiscount claims a campaign offer code onto a customer for automatic
// application on their next eligible checkout.
func (g Customers) ApplyDiscount(ctx context.Context, id billing.CustomerID, params billing.ClaimDiscountParams) (*billing.CustomerDiscount, error) {
	return call[*billing.CustomerDiscount](ctx, g.c, "POST /v1/customers/{customer_id}/discounts", []string{id.String()}, "", billing.CreateCustomerDiscountParams{Code: params.Code})
}

// ListDiscounts lists a customer's attached discounts, newest first.
func (g Customers) ListDiscounts(ctx context.Context, id billing.CustomerID, params billing.CustomerDiscountListParams) iter.Seq2[billing.CustomerDiscount, error] {
	return pages(&params.Cursor, func() (billing.ListPage[billing.CustomerDiscount], error) {
		return call[billing.ListPage[billing.CustomerDiscount]](ctx, g.c, "GET /v1/customers/{customer_id}/discounts", []string{id.String()}, "", params)
	})
}

// RevokeDiscount revokes an active customer-attached discount.
func (g Customers) RevokeDiscount(ctx context.Context, id billing.CustomerID, attachmentID billing.CustomerDiscountID) (*billing.DeleteResult, error) {
	return call[*billing.DeleteResult](ctx, g.c, "DELETE /v1/customers/{customer_id}/discounts/{attachment_id}", []string{id.String(), attachmentID.String()}, "", nil)
}

// CreatePriceOverride creates a bi-temporal per-customer negotiated metered
// rate override without cloning catalog products.
func (g Customers) CreatePriceOverride(ctx context.Context, id billing.CustomerID, params billing.CreateCustomerPriceOverrideParams) (*billing.CustomerPriceOverride, error) {
	return call[*billing.CustomerPriceOverride](ctx, g.c, "POST /v1/customers/{customer_id}/price-overrides", []string{id.String()}, "", params)
}

// ListPriceOverrides lists a customer's metered price overrides, newest first.
func (g Customers) ListPriceOverrides(ctx context.Context, id billing.CustomerID, params billing.CustomerPriceOverrideListParams) iter.Seq2[billing.CustomerPriceOverride, error] {
	return pages(&params.Cursor, func() (billing.ListPage[billing.CustomerPriceOverride], error) {
		return call[billing.ListPage[billing.CustomerPriceOverride]](ctx, g.c, "GET /v1/customers/{customer_id}/price-overrides", []string{id.String()}, "", params)
	})
}

// GetPriceOverride reads one customer price override.
func (g Customers) GetPriceOverride(ctx context.Context, id billing.CustomerID, overrideID billing.CustomerPriceOverrideID) (*billing.CustomerPriceOverride, error) {
	return call[*billing.CustomerPriceOverride](ctx, g.c, "GET /v1/customers/{customer_id}/price-overrides/{id}", []string{id.String(), overrideID.String()}, "", nil)
}

// SupersedePriceOverride retires an active customer price override and
// optionally creates an atomic replacement linked via superseded_by.
func (g Customers) SupersedePriceOverride(ctx context.Context, id billing.CustomerID, overrideID billing.CustomerPriceOverrideID, params billing.SupersedeCustomerPriceOverrideParams) (*billing.CustomerPriceOverride, error) {
	return call[*billing.CustomerPriceOverride](ctx, g.c, "POST /v1/customers/{customer_id}/price-overrides/{id}/supersede", []string{id.String(), overrideID.String()}, "", params)
}

// CreateCreditGrant grants prepaid credit to one customer. SourceID makes its
// retry answer the same grant.
func (g Customers) CreateCreditGrant(ctx context.Context, params billing.CreateCreditGrantParams) (*billing.CreditGrant, error) {
	return call[*billing.CreditGrant](ctx, g.c, "POST /v1/credit-grants", nil, "", params)
}

// Credit grants prepaid credit across customers, all or none: top-ups the
// host sells itself. A grant's SourceID makes its retry answer it again.
func (g Customers) Credit(ctx context.Context, grants []billing.CreateCreditGrantParams) ([]billing.CreditGrant, error) {
	out, err := call[billing.CreateCreditGrantBatchResult](ctx, g.c, "POST /v1/credit-grants/batch", nil, "", billing.CreateCreditGrantBatchParams{Items: grants})
	return out.Items, err
}

// GetCreditGrant reads one credit grant.
func (g Customers) GetCreditGrant(ctx context.Context, id billing.CreditGrantID) (*billing.CreditGrant, error) {
	return call[*billing.CreditGrant](ctx, g.c, "GET /v1/credit-grants/{id}", []string{id.String()}, "", nil)
}

// ListCreditGrants lists credit grants, newest first.
func (g Customers) ListCreditGrants(ctx context.Context, params billing.CreditGrantListParams) iter.Seq2[billing.CreditGrant, error] {
	return paged[billing.CreditGrantListParams, billing.CreditGrant](ctx, g.c, "GET /v1/credit-grants", &params, &params.Cursor)
}

// GetCreditBalance reads a customer's credit balance in params.Currency.
func (g Customers) GetCreditBalance(ctx context.Context, id billing.CustomerID, params billing.GetCreditBalanceParams) (*billing.CreditBalance, error) {
	return call[*billing.CreditBalance](ctx, g.c, "GET /v1/customers/{customer_id}/credit-balance", []string{id.String()}, "", params)
}

// ListCreditTransactions lists a customer's credit transactions in one
// currency, newest first.
func (g Customers) ListCreditTransactions(ctx context.Context, id billing.CustomerID, params billing.CreditTransactionListParams) iter.Seq2[billing.CreditTransaction, error] {
	return pages(&params.Cursor, func() (billing.ListPage[billing.CreditTransaction], error) {
		return call[billing.ListPage[billing.CreditTransaction]](ctx, g.c, "GET /v1/customers/{customer_id}/credit-transactions", []string{id.String()}, "", params)
	})
}

// CreateToken mints an access token for params.CustomerID as the merchant's
// customer, for the host's frontend to send to the customer routes
// (billing-ui): it signs an assertion with the credential's Assertion key
// and redeems it at its TokenURL. A remote handle's only: an in-process host
// mints with its own AuthKit. A refusal carries the token endpoint's status
// and OAuth error.
func (g Customers) CreateToken(ctx context.Context, params billing.CustomerTokenParams) (*billing.CustomerToken, error) {
	return g.c.customerToken(ctx, params)
}
