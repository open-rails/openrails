package billing

// CardVaultKind is a card vault's vendor.
type CardVaultKind string

const (
	CardVaultBasisTheory CardVaultKind = "basis_theory"
	CardVaultHyperSwitch CardVaultKind = "hyperswitch"
)

// CardVault is the merchant's declared card-vault account. Credentials report
// presence only. The hosted vault is not a merchant-owned declaration: a PSP
// selects it by naming PlatformCardVault.
type CardVault struct {
	Key         string                   `json:"key"`
	Kind        CardVaultKind            `json:"kind"`
	Environment Environment              `json:"environment"`
	AccountID   string                   `json:"account_id"`
	Settings    map[string]any           `json:"settings"`
	Credentials map[string]PSPCredential `json:"credentials"`
	Archived    bool                     `json:"archived"`
	Revision    int64                    `json:"revision"`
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
