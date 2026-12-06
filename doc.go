// Package openrails is the thin OpenRails Go client SDK. A Client is a handle
// on one merchant with every merchant-scoped operation (Catalog, Entitlements,
// Customers, Subscriptions, Checkouts, Invoices, Payments, UsageSessions,
// Usage, Merchant, WebhookEndpoints, and Events).
//
// NewRemote(baseURL, opts) connects to a standalone or hosted OpenRails server
// over HTTP, holding a credential per merchant: Remote.Merchant(id) returns a
// merchant's handle. NewGate builds an in-process usage admission gate over any
// merchant handle, and Uncached derives a handle that bypasses read and
// entitlement caches.
//
// Hosts embedding the full OpenRails engine in-process (PostgreSQL, River,
// HTTP route mounts, migrations, and transaction-bound handles) use package
// github.com/open-rails/openrails/embedded, whose Engine.Merchant(id) returns
// the same *openrails.Client handle.
//
// Request, response, and identifier types, errors, and codes live in package
// billing.
package openrails
