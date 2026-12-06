// Package embedded runs the full OpenRails billing engine in the host
// process.
//
// New(ctx, cfg, deps) prepares OpenRails' schema in PostgreSQL and constructs
// an Engine with Start, Close, Ready, Probes, Routes, CustomerRoutes,
// PublicConfig, CustomerConfig, CheckoutPage, ResolveCustomer, BookStatus, and
// ArmBook. Engine.Merchant(id) returns an *openrails.Client backed directly by
// OpenRails' in-process services; WithTx and ActingFor derive transaction-bound
// and person-attributed *openrails.Client handles from an embedded client.
//
// Hosts talking to a standalone or hosted OpenRails server over HTTP only need
// the thin root package github.com/open-rails/openrails.
package embedded
