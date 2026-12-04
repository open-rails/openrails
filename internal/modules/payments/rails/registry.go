package rails

import (
	"time"

	"github.com/open-rails/openrails/internal/db/models"
	corerails "github.com/open-rails/openrails/internal/rails"
)

type (
	CancelMode      = corerails.CancelMode
	CredentialKey   = corerails.CredentialKey
	Descriptor      = corerails.Descriptor
	NewSubscription = corerails.NewSubscription
)

const (
	CancelModeReversible     = corerails.CancelModeReversible
	CancelModeDestructive    = corerails.CancelModeDestructive
	CancelModeExternalPortal = corerails.CancelModeExternalPortal

	NewSubscriptionNone        = corerails.NewSubscriptionNone
	NewSubscriptionEngine      = corerails.NewSubscriptionEngine
	NewSubscriptionOnChainPlan = corerails.NewSubscriptionOnChainPlan
	NewSubscriptionHostedForm  = corerails.NewSubscriptionHostedForm
)

func Lookup(rail models.Rail) (Descriptor, bool)                 { return corerails.Lookup(rail) }
func All() []Descriptor                                          { return corerails.All() }
func Environments(rail models.Rail) []string                     { return corerails.Environments(rail) }
func DefaultEnvironment(rail models.Rail) string                 { return corerails.DefaultEnvironment(rail) }
func LiveEnvironment(rail models.Rail, environment string) bool  { return corerails.LiveEnvironment(rail, environment) }
func Fields(rail models.Rail) []string                           { return corerails.Fields(rail) }
func AccountFields(rail models.Rail) []string                    { return corerails.AccountFields(rail) }
func Account(rail models.Rail, fields map[string]string) string  { return corerails.Account(rail, fields) }
func AccountParts(rail models.Rail, account string) map[string]string {
	return corerails.AccountParts(rail, account)
}
func HasRemoteCustomer(rail models.Rail) bool                    { return corerails.HasRemoteCustomer(rail) }
func SupportsPSPs(rail models.Rail) bool                         { return corerails.SupportsPSPs(rail) }
func CanSellNew(rail models.Rail, recurring bool) bool           { return corerails.CanSellNew(rail, recurring) }
func SellsOnLocalTerms(rail models.Rail) bool                    { return corerails.SellsOnLocalTerms(rail) }
func SupportsServerCardEntry(rail models.Rail) bool              { return corerails.SupportsServerCardEntry(rail) }
func NewSubscriptionFor(rail models.Rail) NewSubscription        { return corerails.NewSubscriptionFor(rail) }
func SupportsPaymentMethodCRUD(rail models.Rail) bool            { return corerails.SupportsPaymentMethodCRUD(rail) }
func AutoBilled(rail models.Rail, sub *models.Subscription) bool { return corerails.AutoBilled(rail, sub) }
func RemoteDeleteOnTerminalCancel(rail models.Rail) bool {
	return corerails.RemoteDeleteOnTerminalCancel(rail)
}
func CancelModeFor(sub *models.Subscription, now time.Time) CancelMode {
	return corerails.CancelModeFor(sub, now)
}
func CancelPortalURL(rail models.Rail) string                { return corerails.CancelPortalURL(rail) }
func DisplayName(rail models.Rail) string                    { return corerails.DisplayName(rail) }
func CredentialKeys(rail models.Rail) []CredentialKey        { return corerails.CredentialKeys(rail) }
func MerchantCredentialKeyNames(rail models.Rail) []string   { return corerails.MerchantCredentialKeyNames(rail) }
func CredentialKeyFor(rail models.Rail, key string) (CredentialKey, bool) {
	return corerails.CredentialKeyFor(rail, key)
}
