package merchants

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"slices"
	"strings"

	"github.com/jackc/pgx/v5"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/config"
	"github.com/open-rails/openrails/internal/custodians"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/merchantdocs"
	"github.com/open-rails/openrails/internal/modules/payments/rails"
	"github.com/open-rails/openrails/internal/shared/apperr"
)

// A PSP stores the cards it takes where its custodian says: its own vault
// (""), a declared custodian, or the deployment's hosted vault
// (billing.PlatformCustodian). The hosted vault is a custodian like any
// other: the merchant's identity in it is the custodians row keyed platform,
// registered when a PSP first names it.

var (
	// ErrPlatformVaultUnavailable refuses a PSP storing its cards in the
	// hosted vault where the deployment has none, or the merchant's identity
	// in it names another tenant or money class.
	ErrPlatformVaultUnavailable = apperr.New(http.StatusConflict, billing.CodePlatformVaultUnavailable,
		"this deployment has no hosted vault for its posture; store the PSP's cards in its own vault or a declared custodian").WithParam("custodian")
	// ErrPlatformVaultMixedClass refuses live and test PSPs storing cards in
	// the hosted vault: one identity in it holds one money class.
	ErrPlatformVaultMixedClass = apperr.New(http.StatusConflict, billing.CodePlatformVaultMixedClass,
		"PSPs storing cards in the hosted vault mix live and test").WithParam("custodian")
	// ErrChargePSPUnknown refuses charge_psps naming no live card PSP.
	ErrChargePSPUnknown = apperr.New(http.StatusConflict, billing.CodeChargePSPUnknown,
		"charge_psps names a PSP that is not a live card PSP of the merchant").WithParam("settings.charge_psps")
)

// PlatformVaultAvailable reports whether the deployment has a hosted vault.
func (s *Service) PlatformVaultAvailable() bool { return s != nil && s.platformVault != nil }

// ChargePSPRefusal is why settings' charge PSPs cannot be served beside psps:
// one is not a live card PSP; nil when they can.
func ChargePSPRefusal(settings billing.MerchantSettings, psps map[string]merchantdocs.Doc[merchantdocs.PSP]) error {
	cards := liveCardPSPs(psps)
	for _, key := range settings.ChargePSPs {
		if _, ok := cards[key]; !ok {
			return fmt.Errorf("psp %s: %w", key, ErrChargePSPUnknown)
		}
	}
	return nil
}

// liveCardPSPs are the merchant's live PSPs whose rail charges saved cards.
func liveCardPSPs(psps map[string]merchantdocs.Doc[merchantdocs.PSP]) map[string]merchantdocs.PSP {
	out := map[string]merchantdocs.PSP{}
	for key, doc := range psps {
		if !doc.Value.Archived && storesCards(doc.Value.Rail) {
			out[key] = doc.Value
		}
	}
	return out
}

// storesCards reports whether a PSP on rail charges saved cards, and so
// stores the cards it takes.
func storesCards(rail string) bool {
	d, ok := rails.Lookup(models.Rail(rail))
	return ok && d.SupportsChargeSavedMethod
}

// platformCustodial are the live PSPs storing their cards in the hosted
// vault.
func platformCustodial(psps map[string]merchantdocs.Doc[merchantdocs.PSP]) map[string]merchantdocs.PSP {
	out := map[string]merchantdocs.PSP{}
	for key, doc := range psps {
		if !doc.Value.Archived && isPlatform(doc.Value.Custodian) {
			out[key] = doc.Value
		}
	}
	return out
}

func isPlatform(custodian string) bool {
	return strings.EqualFold(strings.TrimSpace(custodian), config.PlatformCustodianKey)
}

// platformReaches reports whether the hosted vault can hold p's cards: its
// proxy presents a card to p's rail, and p's own server does not take it.
func platformReaches(p merchantdocs.PSP) bool {
	proxy, _ := custodians.Get(models.CustodianBasisTheory)
	entry, err := config.CardEntry(p.Rail, p.Settings, false)
	return proxy.SupportsRail(models.Rail(p.Rail)) && err == nil && entry != config.CardEntryServer
}

// PlatformCustodyRefusal is why a deployment with vault (nil: none) cannot
// hold the cards of the PSPs in psps naming it; nil when it can.
func PlatformCustodyRefusal(vault *billing.CardVaultConfig, psps map[string]merchantdocs.Doc[merchantdocs.PSP]) error {
	held := platformCustodial(psps)
	if len(held) == 0 {
		return nil
	}
	if vault == nil {
		return ErrPlatformVaultUnavailable
	}
	for _, key := range slices.Sorted(maps.Keys(held)) {
		if !platformReaches(held[key]) {
			return apperr.Invalidf("psp %s: the hosted vault cannot present cards to its %s account", key, held[key].Rail).WithParam("custodian")
		}
	}
	if _, mixed := platformClass(held); mixed {
		return ErrPlatformVaultMixedClass
	}
	return nil
}

// platformClass is the money class the hosted vault holds for psps: the
// first's by key, and whether any other differs.
func platformClass(psps map[string]merchantdocs.PSP) (class string, mixed bool) {
	for _, key := range slices.Sorted(maps.Keys(psps)) {
		c := config.EnvironmentClass(psps[key].Rail, psps[key].Environment)
		if class == "" {
			class = c
		} else if c != class {
			mixed = true
		}
	}
	return class, mixed
}

// refusePSPCustody refuses a PSP document storing its cards in the hosted
// vault where the deployment cannot: beside the merchant's other PSPs, and
// against the merchant's identity in it.
func (s *Service) refusePSPCustody(ctx context.Context, id billing.MerchantID, psps map[string]merchantdocs.Doc[merchantdocs.PSP], key string, doc merchantdocs.PSP) error {
	if doc.Archived || !isPlatform(doc.Custodian) {
		return nil
	}
	next := maps.Clone(psps)
	if next == nil {
		next = map[string]merchantdocs.Doc[merchantdocs.PSP]{}
	}
	next[key] = merchantdocs.Doc[merchantdocs.PSP]{Value: doc}
	if err := PlatformCustodyRefusal(s.platformVault, next); err != nil {
		return err
	}
	class := config.EnvironmentClass(doc.Rail, doc.Environment)
	return s.database.RunInMerchantConn(merchant.WithID(ctx, id), func(ctx context.Context) error {
		return s.platformIdentityRefusal(ctx, s.database.Gen(ctx), id, class)
	})
}

// platformIdentityRefusal refuses when the merchant's identity in the hosted
// vault names another tenant or money class than class.
func (s *Service) platformIdentityRefusal(ctx context.Context, q *gen.Queries, id billing.MerchantID, class string) error {
	row, err := q.GetCustodianByKey(ctx, gen.GetCustodianByKeyParams{MerchantID: id.UUID(), Key: config.PlatformCustodianKey})
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	if row.Kind != models.CustodianPlatform || row.Environment != class || row.AccountID != config.PlatformCustodianAccountID(s.platformVault, id.UUID()) {
		return fmt.Errorf("the merchant's hosted-vault identity is %s (%s); its cards stay in that vault: %w", row.AccountID, row.Environment, ErrPlatformVaultUnavailable)
	}
	return nil
}

// syncPlatformCustody serves the PSPs storing their cards in the hosted vault
// only where the deployment can, refusing the others' documents, and records
// the merchant's identity in it.
func (s *Service) syncPlatformCustody(ctx context.Context, q *gen.Queries, id billing.MerchantID, set merchantdocs.Set, reject func(path, why string)) error {
	held := platformCustodial(set.PSPs)
	if len(held) == 0 {
		return nil
	}
	served := map[string]merchantdocs.PSP{}
	for _, key := range slices.Sorted(maps.Keys(held)) {
		switch {
		case s.platformVault == nil:
			reject(merchantdocs.PSPDoc(key), ErrPlatformVaultUnavailable.Message)
		case !platformReaches(held[key]):
			reject(merchantdocs.PSPDoc(key), fmt.Sprintf("the hosted vault cannot present cards to its %s account", held[key].Rail))
		default:
			served[key] = held[key]
		}
	}
	if len(served) == 0 {
		return nil
	}
	class, _ := platformClass(served)
	row, err := q.GetCustodianByKey(ctx, gen.GetCustodianByKeyParams{MerchantID: id.UUID(), Key: config.PlatformCustodianKey})
	switch {
	case errors.Is(err, pgx.ErrNoRows):
	case err != nil:
		return err
	default:
		class = row.Environment
	}
	identity := config.PlatformCustodianAccountID(s.platformVault, id.UUID())
	for _, key := range slices.Sorted(maps.Keys(served)) {
		p := served[key]
		if c := config.EnvironmentClass(p.Rail, p.Environment); c != class {
			reject(merchantdocs.PSPDoc(key), fmt.Sprintf("the merchant's hosted vault holds %s cards; this PSP is %s: %s", class, c, ErrPlatformVaultMixedClass.Message))
			delete(served, key)
		} else if err == nil && (row.Kind != models.CustodianPlatform || row.AccountID != identity) {
			reject(merchantdocs.PSPDoc(key), fmt.Sprintf("the merchant's hosted-vault identity is %s; its cards stay in that vault", row.AccountID))
			delete(served, key)
		}
	}
	if len(served) == 0 {
		return nil
	}
	_, err = q.RegisterCustodian(ctx, gen.RegisterCustodianParams{
		MerchantID: id.UUID(), Key: config.PlatformCustodianKey, Kind: models.CustodianPlatform,
		Environment: class, AccountID: identity,
	})
	return err
}

// cardStorageOptions are where a PSP may store the cards it takes, as
// billing.PSP.CardStorageOptions lists them; nil when its rail stores none.
func (s *Service) cardStorageOptions(j joined, p PSPScope) []string {
	if !storesCards(p.Rail) {
		return nil
	}
	out := []string{""}
	entry, err := config.CardEntry(p.Rail, p.Settings, false)
	if err != nil || entry == config.CardEntryServer {
		return out
	}
	class := config.EnvironmentClass(p.Rail, p.Environment)
	var platform *CustodianScope
	for i, c := range j.custodians {
		if c.Kind == models.CustodianPlatform {
			platform = &j.custodians[i]
			continue
		}
		d, ok := custodians.Get(c.Kind)
		if c.Archived || c.Environment != class || !ok || !d.SupportsRail(models.Rail(p.Rail)) {
			continue
		}
		out = append(out, c.Key)
	}
	slices.Sort(out[1:])
	proxy, _ := custodians.Get(models.CustodianBasisTheory)
	if s.platformVault != nil && proxy.SupportsRail(models.Rail(p.Rail)) && (platform == nil || platform.Environment == class && !platform.Archived) {
		out = append(out, billing.PlatformCustodian)
	}
	return out
}
