package billing

// CardVaultKind is a card vault's vendor.
type CardVaultKind string

const (
	CardVaultBasisTheory CardVaultKind = "basis_theory"
	CardVaultHyperSwitch CardVaultKind = "hyperswitch"
)

// CardVaultStatsKind names the kind of card vault a CardVaultStats row
// summarizes: a merchant-declared external vendor vault, the hosted platform
// vault, or a direct-card PSP's built-in self-scoped vault.
type CardVaultStatsKind string

const (
	CardVaultStatsBasisTheory CardVaultStatsKind = "basis_theory"
	CardVaultStatsHyperSwitch CardVaultStatsKind = "hyperswitch"
	CardVaultStatsPlatform    CardVaultStatsKind = "platform"
	CardVaultStatsNMI         CardVaultStatsKind = "nmi"
	CardVaultStatsStripe      CardVaultStatsKind = "stripe"
)

// CardVaultStats summarizes active vaulted cards and distinct customers held
// in one card vault: a merchant-declared external vault, the hosted platform
// vault when registered, or a direct-card PSP's built-in self-scoped vault.
type CardVaultStats struct {
	// Key is the merchant vault key for external or platform vaults (for
	// example "bt-live" or "platform"), or the PSP key for a built-in vault.
	Key string `json:"key"`
	// Kind is the vault vendor or direct-card PSP rail holding the cards.
	Kind CardVaultStatsKind `json:"kind"`
	// BuiltIn is true for a direct-card PSP's own self-scoped vault and false
	// for an external or hosted platform vault.
	BuiltIn bool `json:"built_in"`
	// PSPID names the owning PSP when BuiltIn is true; null otherwise.
	PSPID *PSPID `json:"psp_id"`
	// Rail names the owning PSP's rail when BuiltIn is true.
	Rail Rail `json:"rail,omitempty"`
	// Environment is the vault's or owning PSP's environment.
	Environment Environment `json:"environment"`
	// AccountID is the vault's account/tenant identifier or the owning PSP's
	// gateway/account identifier.
	AccountID string `json:"account_id"`
	// Archived reports whether the vault or its owning PSP is archived.
	Archived bool `json:"archived"`
	// PaymentMethodsCount is the number of active vaulted cards in this vault.
	PaymentMethodsCount int64 `json:"payment_methods_count"`
	// UniqueCustomersCount is the number of distinct customers with at least
	// one active vaulted card in this vault.
	UniqueCustomersCount int64 `json:"unique_customers_count"`
}

// CardVault is the merchant's declared card-vault account. Credentials report
// presence only. The hosted vault is not a merchant-owned declaration: a PSP
// selects it by naming PlatformCardVault.
type CardVault struct {
	// ApplicationStatus appears on edits, where Revision names the saved revision.
	ApplicationStatus ConfigurationApplicationStatus `json:"application_status,omitempty"`
	Key               string                         `json:"key"`
	Kind              CardVaultKind                  `json:"kind"`
	Environment       Environment                    `json:"environment"`
	AccountID         string                         `json:"account_id"`
	Settings          map[string]any                 `json:"settings"`
	Credentials       map[string]PSPCredential       `json:"credentials"`
	Archived          bool                           `json:"archived"`
	Revision          int64                          `json:"revision"`
}

// SetCardVaultParams creates or replaces one merchant-owned vault document.
// ExpectedRevision is zero for a new key; edits name the revision read. Kind,
// environment and account identity never change. Omitted settings/credentials
// retain their values; supplied credential values are written, never returned.
type SetCardVaultParams struct {
	ExpectedRevision int64             `json:"expected_revision"`
	Kind             CardVaultKind     `json:"kind"`
	Environment      Environment       `json:"environment"`
	AccountID        string            `json:"account_id"`
	Settings         map[string]any    `json:"settings,omitempty"`
	Credentials      map[string]string `json:"credentials,omitempty"`
}
