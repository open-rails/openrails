package merchantdocs

import (
	"maps"
	"strings"
	"time"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/config"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/rails"
)

// Declared is the configuration a file declares for merchant id. Each PSP and
// custodian is in its declared environment.
// loaded is when the file was read.
func Declared(id billing.MerchantID, m billing.MerchantDocument, loaded time.Time) Set {
	set := Set{}.Clone()
	merchant := Merchant{
		DisplayName:      strings.TrimSpace(m.DisplayName),
		MerchantSettings: m.MerchantSettings,
	}
	if n := m.Notifications; n != nil {
		merchant.Notifications = &billing.NotificationsConfig{URL: strings.TrimSpace(n.URL), Producer: strings.TrimSpace(n.Producer),
			Secrets: billing.NotificationsSecrets{SigningSecret: strings.TrimSpace(n.Secrets.SigningSecret)}}
		for _, e := range n.Issuers {
			merchant.Notifications.Issuers = append(merchant.Notifications.Issuers, billing.NotificationsIssuer{Issuer: strings.TrimSpace(e.Issuer),
				URL: strings.TrimSpace(e.URL), Producer: strings.TrimSpace(e.Producer), Secrets: billing.NotificationsSecrets{SigningSecret: strings.TrimSpace(e.Secrets.SigningSecret)}})
		}
		for _, op := range n.Operators {
			merchant.Notifications.Operators = append(merchant.Notifications.Operators, strings.TrimSpace(op))
		}
	}
	if n := m.EventNotices; n != nil {
		merchant.EventNotices = &billing.EventNoticesConfig{URL: strings.TrimSpace(n.URL),
			Secrets: billing.NotificationsSecrets{SigningSecret: strings.TrimSpace(n.Secrets.SigningSecret)}}
	}
	set.Merchant, set.HasMerchant = Doc[Merchant]{Value: merchant, UpdatedAt: loaded}, true
	if m.Messages != nil {
		set.Messages, set.HasMessages = Doc[billing.MessageSettings]{Value: *m.Messages, UpdatedAt: loaded}, true
	}
	for key, p := range m.PSPs {
		key = strings.ToLower(strings.TrimSpace(key))
		account := strings.TrimSpace(p.AccountID)
		rail := strings.ToLower(strings.TrimSpace(string(p.Rail)))
		doc := PSP{
			Rail: rail, Environment: DefaultEnvironment(rail, string(p.Environment)), AccountID: account,
			Archived: p.Archived, TakesNewPayments: p.NewPayments(), Custodian: strings.ToLower(strings.TrimSpace(p.CardVault)),
			Settings: maps.Clone(p.Settings), Secrets: normalizedSecrets(p.Secrets),
		}
		set.PSPs[key] = Doc[PSP]{Value: doc, UpdatedAt: loaded}
	}
	for key, c := range m.CardVaults {
		key = strings.ToLower(strings.TrimSpace(key))
		set.Custodians[key] = Doc[Custodian]{Value: Custodian{
			Kind: strings.ToLower(strings.TrimSpace(string(c.Kind))), Environment: DeclaredCustodianEnvironment(string(c.Environment)), AccountID: strings.TrimSpace(c.AccountID),
			Archived: c.Archived, Settings: maps.Clone(c.Settings), Secrets: normalizedSecrets(c.Secrets),
		}, UpdatedAt: loaded}
	}
	for key, tp := range m.TaxProviders {
		key = strings.ToLower(strings.TrimSpace(key))
		set.TaxProviders[key] = Doc[TaxProvider]{Value: TaxProvider{
			Kind: strings.ToLower(strings.TrimSpace(string(tp.Kind))), Environment: DeclaredCustodianEnvironment(string(tp.Environment)),
			Active: tp.Active, Archived: tp.Archived, Settings: maps.Clone(tp.Settings), Secrets: normalizedSecrets(tp.Secrets),
		}, UpdatedAt: loaded}
	}
	for key, sp := range m.ShippingProviders {
		key = strings.ToLower(strings.TrimSpace(key))
		set.ShippingProviders[key] = Doc[ShippingProvider]{Value: ShippingProvider{
			Kind: strings.ToLower(strings.TrimSpace(string(sp.Kind))), Environment: DeclaredCustodianEnvironment(string(sp.Environment)),
			Active: sp.Active, Archived: sp.Archived, Settings: maps.Clone(sp.Settings), Secrets: normalizedSecrets(sp.Secrets),
		}, UpdatedAt: loaded}
	}
	return set
}

// DeclaredCustodianEnvironment is a declared custodian's money class: live
// when omitted.
func DeclaredCustodianEnvironment(environment string) string {
	if environment = strings.ToLower(strings.TrimSpace(environment)); environment != "" {
		return environment
	}
	return config.ClassLive
}

// DefaultEnvironment is a PSP document's environment: the rail's real-money
// one when the document names none.
func DefaultEnvironment(rail, environment string) string {
	if environment = strings.TrimSpace(environment); environment != "" {
		return environment
	}
	return rails.DefaultEnvironment(models.Rail(strings.ToLower(strings.TrimSpace(rail))))
}

func normalizedSecrets(in map[string]string) map[string]string {
	if len(in) == 0 {
		return nil
	}
	out := make(map[string]string, len(in))
	for k, v := range in {
		out[strings.ToLower(strings.TrimSpace(k))] = strings.TrimSpace(v)
	}
	return out
}
