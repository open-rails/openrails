// Package rails defines the Layer-0 rail descriptor, capability interfaces, and
// runtime registry shared across OpenRails.
//
// Static facts of a rail (environments, account fields, credential slots,
// cancellation semantics, browser profiles, subscription-id normalization) live
// in Descriptor and are exposed through DefaultStatic() without deployment
// wiring. Runtime-wired provider capabilities (posture verification, live
// credential probing, catalog reading, PSP imports, webhook ingestion) are
// implemented by concrete adapters under internal/rails/<provider> and composed
// into a single Registry at runtime startup.
package rails
