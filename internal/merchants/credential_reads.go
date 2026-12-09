package merchants

import (
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/open-rails/openrails/internal/merchantdocs"
	"github.com/open-rails/openrails/internal/secretset"
)

// ErrSecretNotFound means the merchant's configuration holds no such
// credential. It is terminal for that credential: never retry it, and never
// read it as "verification disabled".
var ErrSecretNotFound = errors.New("merchants: merchant secret not found")

// ErrConfigUnavailable is an operational failure reading the
// merchant's configuration (Vault unreachable, sealed or refusing): retry;
// never cancel, delete or skip a signature check over it.
var ErrConfigUnavailable = merchantdocs.ErrUnavailable

// PSPScope is one PSP: its identity joined with its document.
type PSPScope struct {
	ID          uuid.UUID
	Rail        string
	Environment string
	AccountID   string
	// Key is the merchant's name for the PSP: the payment-provider vocabulary
	// catalog links and purchase use.
	Key      string
	Settings map[string]any
	// Archived PSPs take no new work and drain: an archived document, an
	// identity its key no longer names, or one no document names.
	Archived bool
	// Superseded: its label names another account now.
	Superseded bool
	// TakesNewPayments: routing may send new checkouts to it.
	TakesNewPayments bool
	// Custodian is the key of the custodian holding the instruments charged
	// through this PSP, CustodianID its identity; "" and nil mean the
	// PSP holds its own.
	Custodian   string
	CustodianID *uuid.UUID
	// DuplicateAccount: another live PSP already declares this gateway
	// account; no credential of this one is read.
	DuplicateAccount bool
	// Declared: a document names this account, so it has credentials. An
	// undeclared one keeps its records and fails anything needing them.
	Declared          bool
	Revision          int64
	CreatedAt         time.Time
	UpdatedAt         time.Time
	ValidatedAt       *time.Time
	WebhookEndpointID string
	// WebhookSecretRing holds the PSP's rotating webhook signing secret or
	// token (Current + unexpired Retiring entries).
	WebhookSecretRing *secretset.Ring
	secrets           map[string]string
}

// WebhookRing returns the PSP's rotating webhook secret ring, or nil when the
// PSP duplicates another's account or holds no webhook secret.
func (s PSPScope) WebhookRing() *secretset.Ring {
	if s.DuplicateAccount {
		return nil
	}
	return s.WebhookSecretRing
}

// ErrUndeclared is why an operation needing an undeclared PSP's credentials
// fails.
func (s PSPScope) ErrUndeclared() error {
	return fmt.Errorf("%s account %s has no declared credentials", s.Rail, s.AccountID)
}

// Secret is the value of credential key, "" when the document holds none or
// the PSP duplicates another's account.
func (s PSPScope) Secret(key string) string {
	if s.DuplicateAccount {
		return ""
	}
	return strings.TrimSpace(s.secrets[NormalizeCredentialVersionKey(key)])
}

// HasSecret reports whether the document holds credential key.
func (s PSPScope) HasSecret(key string) bool {
	return strings.TrimSpace(s.secrets[NormalizeCredentialVersionKey(key)]) != ""
}

// BoolSetting reports the boolean value of PSP setting key (false when unset
// or not a bool).
func (s PSPScope) BoolSetting(key string) bool {
	v, _ := s.Settings[key].(bool)
	return v
}

// NormalizeCredentialVersionKey is the canonical form of a credential key:
// lowercase, trimmed.
func NormalizeCredentialVersionKey(key string) string {
	return strings.ToLower(strings.TrimSpace(key))
}
