// Package server is standalone OpenRails: the engine (embedded.New)
// composed, like any host of the library, with its own AuthKit and the
// multi-merchant control plane, serving the standalone HTTP surface. The
// openrails binary (cmd/openrails) and hosted products build on it; a host
// embedding OpenRails for one merchant uses package openrails/embedded alone. It is
// its own module, released in lockstep with the root; install the binary from
// a release or the image, since its go.mod builds against the root's source.
//
// New migrates and mounts the server's AuthKit at its issuer's path and mounts
// the engine routes with AuthKit's Authenticator, each merchant's AuthKit
// group as its scope. The server fixes merchant roles (viewer, support,
// owner), the API-key prefix and audience, the resource's scopes, AuthKit's
// River schema, invitation-only local registration and, when unset, the
// engine's trusted proxies; a declared merchant's Issuer is refused. Deps.Auth
// with nil Postgres or Redis reuses the engine's, and nil Email reuses Deps.Email. Run serves Handler
// and the workers, Serve only the handler; a product with its own router
// mounts Routes and adds RiverJobs to its fleet before Start.
//
// No engine route registers a merchant, manages a team or mints a key: those
// are these Go methods and the server's AuthKit (teams, invitations and API
// keys live in the merchant's AuthKit group; a key acts at its merchant alone
// with one role, never beyond its minter's). A hosted product authenticates
// with AuthKit().Authenticator() and checks merchant permissions in
// MerchantScope. The server's own console is such a product: its New merchant
// (POST /admin/merchants) provisions for a root operator's session holding
// billing.RootMerchantsCreate, who owns the merchant.
//
// A merchant's UUID is its identity; its name is a lookup key, unique among
// live merchants. Naming governs renames: a renamed merchant answers only at
// its new name, and deleting it releases its name. MerchantCreation gates ProvisionMerchant for an owner: a verified
// email, FreeAllowance owned merchants, then a vaulted payment method
// (Deps.HasVaultedPaymentMethod); refusals are billing.ErrInvalidMerchantSlug,
// ErrMerchantSlugReserved, ErrMerchantCreationEmailUnverified,
// ErrMerchantCreationPaymentMethodRequired and ErrMerchantCreationRefused. A
// name already held answers that merchant with Created false: check the owner
// before treating it as a repair. Ownerless provisioning is an ungated
// operator act.
//
// DeleteMerchant is soft: it queues the deletion of the merchant's AuthKit
// group, which CompletePendingGroupDeletions carries out, and RestoreMerchant
// undoes it until then. PurgeMerchant is permanent: it needs
// MerchantPurgeInventory's id, row count and confirmation phrase typed back
// with the kill switch on, and a job then deletes the merchant's Vault
// configuration. ListUnusedMerchants lists merchants that never used OpenRails
// and DeleteUnusedMerchant deletes one with its AuthKit group at once. Nothing
// here revokes cards at a PSP or removes the ledger.
package server
