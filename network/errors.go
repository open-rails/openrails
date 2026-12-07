package network

import "errors"

var (
	// ErrInvalid indicates malformed or out-of-range input.
	ErrInvalid = errors.New("network: invalid input")
	// ErrNotFound indicates the requested profile, address, payment method, or link does not exist.
	ErrNotFound = errors.New("network: not found")
	// ErrConflict indicates a state or uniqueness conflict.
	ErrConflict = errors.New("network: conflict")
	// ErrProfileUnclaimed indicates an operation (such as saved addresses or
	// saved payment methods) requires a claimed profile.
	ErrProfileUnclaimed = errors.New("network: profile is unclaimed")
	// ErrProfileDeleting indicates the profile is currently undergoing deletion.
	ErrProfileDeleting = errors.New("network: profile is deleting")
	// ErrProfileDeleted indicates the profile has been deleted.
	ErrProfileDeleted = errors.New("network: profile is deleted")
	// ErrAddressLimitReached indicates the profile already holds MaxAddressesPerProfile addresses.
	ErrAddressLimitReached = errors.New("network: address limit reached")
	// ErrDuplicatePaymentMethod indicates the vault token reference is already saved in the namespace.
	ErrDuplicatePaymentMethod = errors.New("network: duplicate payment method")
	// ErrPaymentMethodNotActive indicates the payment method is removing or removed.
	ErrPaymentMethodNotActive = errors.New("network: payment method is not active")
	// ErrVaultRequired indicates a vault operation was attempted without a configured VaultProvider.
	ErrVaultRequired = errors.New("network: vault provider is required")
	// ErrTermsNotAccepted indicates the actor has not accepted the required terms version.
	ErrTermsNotAccepted = errors.New("network: terms not accepted")
)
