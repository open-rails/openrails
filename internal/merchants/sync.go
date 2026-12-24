package merchants

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"sort"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/config"
	"github.com/open-rails/openrails/internal/custodians"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/incidents"
	"github.com/open-rails/openrails/internal/merchantdocs"
	"github.com/open-rails/openrails/internal/modules/mrrhistory"
	"github.com/open-rails/openrails/internal/providerkit"
	"github.com/open-rails/openrails/internal/shippingproviders"
	"github.com/open-rails/openrails/internal/taxproviders"
)

// SyncConfig reconciles a freshly loaded configuration with the identities
// Postgres records, the cache's SyncFunc: it registers each document's PSP and
// custodian identity. A label that now declares another account moves to it
// (a new PSP is registered); the account it held keeps its records, and stays
// superseded until a document declares it again (moveLabels). It refuses an
// account another merchant or another label holds and a Solana network
// change, releases an archived PSP's fingerprint and fingerprints the rest. A
// document it cannot serve moves into Rejected and its previously served
// version keeps serving. Unchanged Vault versions skip the work.
func (s *Service) SyncConfig(ctx context.Context, id billing.MerchantID, previous, loaded merchantdocs.Set) (merchantdocs.Set, error) {
	if s == nil || s.pool == nil {
		return loaded, nil
	}
	if versioned(previous) && maps.Equal(previous.Revisions(), loaded.Revisions()) {
		loaded.Rejected, loaded.Undeclared = stillRefused(previous, loaded), previous.Undeclared
		return keepServed(previous, loaded), nil
	}
	set := loaded.Clone()
	if set.Rejected == nil {
		set.Rejected = map[string]string{}
	}
	rejectCodes := map[string]pspRejectionCode{}
	reject := func(path, why string) { set.Rejected[path] = why }
	rejectTyped := func(path, why string, code pspRejectionCode) {
		set.Rejected[path] = why
		if code != pspRejectNone {
			rejectCodes[path] = code
		}
	}
	err := s.pool.MerchantTx(ctx, id, func(ctx context.Context, tx pgx.Tx) error {
		q := gen.New(tx)
		merchantEnv := billing.MerchantEnvironmentLive
		if envRow, err := q.GetMerchantEnvironment(ctx, id.UUID()); err == nil {
			if normalized, nerr := billing.NormalizeMerchantEnvironment(billing.MerchantEnvironment(envRow.Environment)); nerr == nil {
				merchantEnv = normalized
			}
		} else if !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
		for _, key := range set.CustodianKeys() {
			c := set.Custodians[key].Value
			if err := validateCustodianDocument(key, c); err != nil {
				reject(merchantdocs.CustodianDoc(key), err.Error())
				continue
			}
			if err := s.AssertCustodianUnowned(ctx, q, id.UUID(), c.Kind, c.Environment, c.AccountID); errors.Is(err, ErrCustodianOwnedByAnotherMerchant) {
				reject(merchantdocs.CustodianDoc(key), "the custodian account belongs to another merchant")
				continue
			} else if err != nil {
				return err
			}
			if why, err := registerCustodian(ctx, tx, id, key, c); err != nil {
				return err
			} else if why != "" {
				reject(merchantdocs.CustodianDoc(key), why)
			}
		}
		var activeTaxKey string
		for _, key := range set.TaxProviderKeys() {
			tp := set.TaxProviders[key].Value
			if err := validateTaxProviderDocument(key, tp); err != nil {
				reject(merchantdocs.TaxProviderDoc(key), err.Error())
				continue
			}
			if tp.Active && !tp.Archived {
				if activeTaxKey != "" {
					reject(merchantdocs.TaxProviderDoc(key), fmt.Sprintf("tax provider %q is already active; only one tax provider may be active at a time", activeTaxKey))
					continue
				}
				activeTaxKey = key
			}
		}
		var activeShippingKey string
		for _, key := range set.ShippingProviderKeys() {
			sp := set.ShippingProviders[key].Value
			if err := validateShippingProviderDocument(key, sp); err != nil {
				reject(merchantdocs.ShippingProviderDoc(key), err.Error())
				continue
			}
			if sp.Active && !sp.Archived {
				if activeShippingKey != "" {
					reject(merchantdocs.ShippingProviderDoc(key), fmt.Sprintf("shipping provider %q is already active; only one shipping provider may be active at a time", activeShippingKey))
					continue
				}
				activeShippingKey = key
			}
		}
		if err := s.syncPlatformCustody(ctx, q, id, set, rejectTyped); err != nil {
			return err
		}
		rows, err := q.ListPSPsForMerchant(ctx, id.UUID())
		if err != nil {
			return err
		}
		deletions, err := q.ListPSPDeletions(ctx, id.UUID())
		if err != nil {
			return err
		}
		// A deleted PSP's document awaiting destruction never registers its
		// row again. Once the document is gone or replaced, the deletion is over.
		deleting := map[string]bool{}
		for _, d := range deletions {
			revision := set.RefusedRevisions[merchantdocs.PSPDoc(d.Key)]
			if doc, ok := set.PSPs[d.Key]; ok {
				revision = doc.Revision
			}
			if revision == d.Revision {
				deleting[d.Key] = true
				continue
			}
			if err := q.DeletePSPDeletion(ctx, gen.DeletePSPDeletionParams{MerchantID: id.UUID(), PspID: d.PspID}); err != nil {
				return err
			}
		}
		var declared []DeclaredCredential
		candidates := map[pspIdentity][]string{}
		for _, key := range set.PSPKeys() {
			if deleting[key] {
				continue
			}
			p := set.PSPs[key].Value
			if _, refused := set.Rejected[merchantdocs.PSPDoc(key)]; refused {
				continue
			}
			if err := validatePSPDocument(key, p, set); err != nil {
				reject(merchantdocs.PSPDoc(key), err.Error())
				continue
			}
			if why := s.environmentRefusal(p.Rail, p.Environment); why != "" {
				reject(merchantdocs.PSPDoc(key), why)
				continue
			}
			if err := config.ValidatePSPMerchantEnvironment(merchantEnv, p.Rail, p.Environment); err != nil {
				reject(merchantdocs.PSPDoc(key), err.Error())
				continue
			}
			// Refused before any label moves: an account another merchant
			// owns never costs this merchant's PSP its label.
			if err := s.AssertPSPUnowned(ctx, q, id.UUID(), p.Rail, p.Environment, p.AccountID); errors.Is(err, ErrPSPOwnedByAnotherMerchant) {
				rejectTyped(merchantdocs.PSPDoc(key), "the account belongs to another merchant's PSP", pspRejectOwnership)
				continue
			} else if err != nil {
				return err
			}
			identity := docIdentity(p)
			if identity.rail == "solana" {
				for _, row := range rows {
					if rowIdentity(row) == identity && row.Environment != p.Environment {
						reject(merchantdocs.PSPDoc(key), fmt.Sprintf("Solana account network is fixed at %s; cannot change it to %s", row.Environment, p.Environment))
						break
					}
				}
				if _, refused := set.Rejected[merchantdocs.PSPDoc(key)]; refused {
					continue
				}
			}
			candidates[docIdentity(p)] = append(candidates[docIdentity(p)], key)
		}
		labels := oneLabelPerAccount(rows, candidates, rejectTyped)
		accepted := slices.Sorted(maps.Values(labels))
		// Live registration can rebuild test-PSP MRR after an earlier PSP's sync state changes.
		if slices.ContainsFunc(rows, func(row gen.BillingPsp) bool { return !row.Live }) &&
			slices.ContainsFunc(accepted, func(key string) bool {
				p := set.PSPs[key].Value
				return docIdentity(p).class == config.ClassLive
			}) {
			if err := q.LockMRRHistoryCoverageShared(ctx, id.UUID()); err != nil {
				return err
			}
		}
		if err := moveLabels(ctx, s.Log, q, id, rows, labels, set.PSPs); err != nil {
			return err
		}
		for _, key := range accepted {
			p := set.PSPs[key].Value
			row, why, err := s.registerPSP(ctx, tx, id, key, p)
			if err != nil {
				return err
			}
			if why != "" {
				rejectTyped(merchantdocs.PSPDoc(key), why, pspRejectOwnership)
				continue
			}
			if p.Archived {
				if err := q.MarkPSPArchivedStale(ctx, gen.MarkPSPArchivedStaleParams{
					MerchantID: id.UUID(), PspID: row.ID, ArchivedAt: s.now().UTC(),
				}); err != nil {
					return err
				}
			}
			if err := s.reconcileWebhookEndpointBinding(ctx, q, id, row, p); err != nil {
				return err
			}
			if err := s.fingerprint(ctx, tx, id, row, p, previous); err != nil {
				return err
			}
			if s.fingerprints == nil && !p.Archived {
				declared = append(declared, DeclaredCredential{PSPID: row.ID, Rail: p.Rail, Credential: strings.TrimSpace(p.Secrets[AccountCredentialKey(p.Rail)])})
			}
		}
		if set.Undeclared, err = undeclaredBilling(ctx, q, id, rows, labels); err != nil {
			return err
		}
		if s.fingerprints == nil {
			sort.SliceStable(declared, func(a, b int) bool { return declared[a].PSPID.String() < declared[b].PSPID.String() })
			return ReconcileDeclaredDuplicates(ctx, q, id.UUID(), declared, s.now())
		}
		return nil
	})
	if err != nil {
		return previous, fmt.Errorf("merchants: reconcile configuration: %w", err)
	}
	if len(set.Rejected) == 0 {
		set.Rejected = nil
	}
	s.cache.setPSPRejections(id, rejectCodes)
	s.InvalidateCache(id)
	return keepServed(previous, set), nil
}

// pspIdentity is what a PSP is: its rail, money class and account. A label
// (its key) is only how the merchant's configuration names it.
type pspIdentity struct{ rail, class, account string }

func docIdentity(p merchantdocs.PSP) pspIdentity {
	return pspIdentity{normalizeProviderSecretType(p.Rail), config.EnvironmentClass(normalizeProviderSecretType(p.Rail), p.Environment), strings.TrimSpace(p.AccountID)}
}

func rowIdentity(row gen.BillingPsp) pspIdentity {
	return pspIdentity{row.Rail, config.EnvironmentClass(row.Rail, row.Environment), row.AccountID}
}

// oneLabelPerAccount keeps one label for each declared account: the label
// already holding it, else the first. Every other label declaring it is
// refused: an account is one PSP.
func oneLabelPerAccount(rows []gen.BillingPsp, candidates map[pspIdentity][]string, reject func(path, why string, code pspRejectionCode)) map[pspIdentity]string {
	held := map[pspIdentity]string{}
	for _, row := range rows {
		if row.SupersededAt == nil {
			held[rowIdentity(row)] = strings.ToLower(row.Key)
		}
	}
	labels := map[pspIdentity]string{}
	for identity, keys := range candidates {
		winner := keys[0]
		for _, key := range keys {
			if strings.EqualFold(key, held[identity]) {
				winner = key
			}
		}
		labels[identity] = winner
		for _, key := range keys {
			if key != winner {
				reject(merchantdocs.PSPDoc(key), fmt.Sprintf("%s account %s is already declared as psps/%s; an account is one PSP", identity.rail, identity.account, winner), pspRejectOwnership)
			}
		}
	}
	return labels
}

// moveLabels frees each label the documents now give another account. A
// current PSP its documents declare under another label steps aside for it;
// one no document declares any more is superseded: it keeps every record and
// has no credentials until a document declares its account again. Each
// out-of-band move is told (keyMoved); an intentional Solana treasury edit
// recorded in billing.merchant_config_changes (source <> 'reload') at the
// loaded document's revision is logged without raising config.psp_key_moved.
func moveLabels(ctx context.Context, logger *slog.Logger, q *gen.Queries, id billing.MerchantID, rows []gen.BillingPsp, labels map[pspIdentity]string, docs map[string]merchantdocs.Doc[merchantdocs.PSP]) error {
	taken := map[string]pspIdentity{}
	for identity, key := range labels {
		taken[strings.ToLower(key)] = identity
	}
	for _, row := range rows {
		if row.SupersededAt != nil {
			continue
		}
		if key, ok := labels[rowIdentity(row)]; ok {
			if !strings.EqualFold(row.Key, key) {
				if _, err := q.RegisterPSP(ctx, gen.RegisterPSPParams{ID: row.ID, MerchantID: id.UUID(), Key: "~" + row.ID.String(), Rail: row.Rail, Environment: row.Environment, AccountID: row.AccountID}); err != nil {
					return err
				}
				// A "~" key stepped aside before, and was told then.
				if !strings.HasPrefix(row.Key, "~") {
					moved := fmt.Sprintf("%s account %s is now PSP key %s, no longer %s", row.Rail, row.AccountID, key, row.Key)
					if err := keyMoved(ctx, logger, q, id, row, moved, "declared_key", key); err != nil {
						return err
					}
				}
			}
			continue
		}
		next, ok := taken[strings.ToLower(row.Key)]
		if !ok {
			continue
		}
		superseded, err := q.SupersedePSP(ctx, gen.SupersedePSPParams{MerchantID: id.UUID(), ID: row.ID})
		if err != nil {
			return err
		}
		if superseded == 0 {
			continue
		}
		if doc, ok := docs[strings.ToLower(row.Key)]; ok && row.Rail == string(models.RailSolana) && doc.Revision > 0 {
			recorded, err := q.HasRecordedPSPTreasuryMove(ctx, gen.HasRecordedPSPTreasuryMoveParams{
				MerchantID:     id.UUID(),
				PspKey:         row.Key,
				Revision:       doc.Revision,
				BeforeTreasury: row.AccountID,
				AfterTreasury:  next.account,
			})
			if err != nil {
				return err
			}
			if recorded {
				if logger != nil {
					logger.InfoContext(ctx, "merchant config: rotated Solana PSP treasury", "merchant_id", id.String(), "psp", row.Key, "rail", row.Rail, "account_id", row.AccountID, "declared_account_id", next.account)
				}
				continue
			}
		}
		moved := fmt.Sprintf("PSP key %s now names %s account %s, no longer %s, which keeps its records and has no declared credentials until a document declares it again", row.Key, row.Rail, next.account, row.AccountID)
		if err := keyMoved(ctx, logger, q, id, row, moved, "declared_account_id", next.account); err != nil {
			return err
		}
	}
	return nil
}

// keyMoved tells of a load moving row's key: a warning, and an item for the
// key in the merchant's one config.psp_key_moved incident, its evidence the
// latest move. Replicas declaring different accounts under a key move it on
// each load; until a person resolves it, that stays the one open incident.
func keyMoved(ctx context.Context, logger *slog.Logger, q *gen.Queries, id billing.MerchantID, row gen.BillingPsp, moved, field, declared string) error {
	logger.WarnContext(ctx, "merchant config: a load moved a PSP key", "merchant_id", id.String(), "psp", row.Key, "rail", row.Rail, "account_id", row.AccountID, field, declared)
	evidence, err := json.Marshal(map[string]string{"key": row.Key, "rail": row.Rail, "account_id": row.AccountID, field: declared})
	if err != nil {
		return err
	}
	_, err = incidents.Raise(ctx, q, incidents.Incident{Merchant: id.UUID(), Type: incidents.ConfigPSPKeyMoved, Evidence: evidence,
		Action: moved + ". Check that this is the account meant and that every process loading the configuration declares it, then resolve this."},
		incidents.Item{Key: merchantdocs.PSPDoc(strings.ToLower(row.Key)), Body: evidence})
	return err
}

// undeclaredBilling names each account of the merchant no document declares
// that still holds what needs its own credentials: cards in its vault and
// subscriptions renewing on it. Solana renewals are signed by the deployment
// cranker and never require merchant-declared credentials to renew draining
// subscriptions. Only historical payments on an account is ordinary: a refund
// of one fails on its own with the reason.
func undeclaredBilling(ctx context.Context, q *gen.Queries, id billing.MerchantID, rows []gen.BillingPsp, labels map[pspIdentity]string) (map[string]string, error) {
	var out map[string]string
	for _, row := range rows {
		if _, declared := labels[rowIdentity(row)]; declared {
			continue
		}
		if row.Rail == string(models.RailSolana) {
			continue
		}
		held, err := q.PSPHeldBilling(ctx, gen.PSPHeldBillingParams{MerchantID: id.UUID(), PspID: row.ID})
		if err != nil {
			return nil, err
		}
		if held.VaultedMethods+held.ProviderSubscriptions+held.EngineSubscriptions == 0 {
			continue
		}
		if out == nil {
			out = map[string]string{}
		}
		out[merchantdocs.UndeclaredAccount(row.Rail, row.AccountID)] = undeclaredHolding(row, held)
	}
	return out, nil
}

// undeclaredHolding says what an undeclared account holds and how to fix it.
func undeclaredHolding(row gen.BillingPsp, held gen.PSPHeldBillingRow) string {
	why := fmt.Sprintf("%s account %s has no declared credentials but holds %d cards in its vault, %d subscriptions it bills itself and %d subscriptions OpenRails renews on it; declare the account's credentials under any PSP key",
		row.Rail, row.AccountID, held.VaultedMethods, held.ProviderSubscriptions, held.EngineSubscriptions)
	if held.ProviderSubscriptions > 0 {
		why += ". The provider keeps charging the subscriptions it bills, but their renewals are not recorded and cancels and refunds cannot reach it"
	}
	return why
}

// versioned reports a set whose every document carries a Vault version: a
// file's documents carry none, so an unchanged revision says nothing there.
func versioned(set merchantdocs.Set) bool {
	revisions := set.Revisions()
	if len(revisions) == 0 {
		return false
	}
	for _, revision := range revisions {
		if revision <= 0 {
			return false
		}
	}
	return true
}

// stillRefused is what a load that changed no served revision refuses: what
// the source itself refused (a document that does not decode, new ones
// included), and the earlier refusals of documents still served. A refused
// document the source no longer holds is refused no more.
func stillRefused(previous, loaded merchantdocs.Set) map[string]string {
	out := maps.Clone(loaded.Rejected)
	if out == nil {
		out = map[string]string{}
	}
	served := loaded.Revisions()
	for name, why := range previous.Rejected {
		if _, refused := out[name]; refused {
			continue
		}
		if _, ok := served[name]; !ok && isDocument(name) {
			continue
		}
		out[name] = why
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// isDocument reports whether a refused name is a whole document, not part of
// one (merchantconfig.UnitsDoc).
func isDocument(name string) bool {
	if _, ok := merchantdocs.ParseTaxProviderDoc(name); ok {
		return true
	}
	if _, ok := merchantdocs.ParseShippingProviderDoc(name); ok {
		return true
	}
	psp, custodian := merchantdocs.ParseDoc(name)
	return name == merchantdocs.MerchantDoc || name == merchantdocs.MessagesDoc || psp != "" || custodian != ""
}

// keepServed puts back the previously served version of each rejected
// document.
func keepServed(previous, set merchantdocs.Set) merchantdocs.Set {
	for path := range set.Rejected {
		if tpKey, ok := merchantdocs.ParseTaxProviderDoc(path); ok {
			if doc, ok := previous.TaxProviders[tpKey]; ok {
				set.TaxProviders[tpKey] = doc
			} else {
				delete(set.TaxProviders, tpKey)
			}
			continue
		}
		if spKey, ok := merchantdocs.ParseShippingProviderDoc(path); ok {
			if doc, ok := previous.ShippingProviders[spKey]; ok {
				set.ShippingProviders[spKey] = doc
			} else {
				delete(set.ShippingProviders, spKey)
			}
			continue
		}
		psp, custodian := merchantdocs.ParseDoc(path)
		switch {
		case path == merchantdocs.MerchantDoc:
			set.Merchant, set.HasMerchant = previous.Merchant, previous.HasMerchant
		case path == merchantdocs.MessagesDoc:
			set.Messages, set.HasMessages = previous.Messages, previous.HasMessages
		case psp != "":
			if doc, ok := previous.PSPs[psp]; ok {
				set.PSPs[psp] = doc
			} else {
				delete(set.PSPs, psp)
			}
		case custodian != "":
			if doc, ok := previous.Custodians[custodian]; ok {
				set.Custodians[custodian] = doc
			} else {
				delete(set.Custodians, custodian)
			}
		}
	}
	return set
}

// registerCustodian records a custodian document's identity; why says why it
// cannot be served. A replica declaring it at the same time may register it
// first.
func registerCustodian(ctx context.Context, tx pgx.Tx, id billing.MerchantID, key string, c merchantdocs.Custodian) (string, error) {
	err := inSavepoint(ctx, tx, func(q *gen.Queries) error {
		_, err := q.RegisterCustodian(ctx, gen.RegisterCustodianParams{
			MerchantID: id.UUID(), Key: key, Kind: custodians.Normalize(c.Kind), Environment: c.Environment, AccountID: strings.TrimSpace(c.AccountID),
		})
		return err
	})
	var pgErr *pgconn.PgError
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		return "the custodian account belongs to another merchant", nil
	case errors.As(err, &pgErr) && pgErr.Code == "23505":
		// As in registerPSP: what a replica declaring it at the same time
		// registered serves when it is this declaration.
		row, err := gen.New(tx).GetCustodianByKey(ctx, gen.GetCustodianByKeyParams{MerchantID: id.UUID(), Key: key})
		switch {
		case err == nil && row.Kind == custodians.Normalize(c.Kind) && models.DerefStr(row.Environment) == c.Environment && models.DerefStr(row.AccountID) == strings.TrimSpace(c.AccountID):
			return "", nil
		case err != nil && !errors.Is(err, pgx.ErrNoRows):
			return "", err
		}
		return "another custodian account of this merchant holds the key", nil
	}
	return "", err
}

// inSavepoint runs fn in a savepoint: a refused statement is rolled back alone
// and leaves tx usable.
func inSavepoint(ctx context.Context, tx pgx.Tx, fn func(*gen.Queries) error) error {
	sp, err := tx.Begin(ctx)
	if err != nil {
		return err
	}
	if err := fn(gen.New(sp)); err != nil {
		_ = sp.Rollback(ctx)
		return err
	}
	return sp.Commit(ctx)
}

// registerPSP records a PSP document's identity, current under its key, with
// its own card vault. A replica declaring it at the same time may register it
// first: what that one registered serves when it is this declaration.
func (s *Service) registerPSP(ctx context.Context, tx pgx.Tx, id billing.MerchantID, key string, p merchantdocs.PSP) (gen.BillingPsp, string, error) {
	pspID, rail, environment, account := PSPNaturalKey(p.Rail, p.Environment, p.AccountID)
	var row gen.BillingPsp
	err := inSavepoint(ctx, tx, func(q *gen.Queries) error {
		var err error
		row, err = q.RegisterPSP(ctx, gen.RegisterPSPParams{ID: pspID, MerchantID: id.UUID(), Key: key, Rail: rail, Environment: environment, AccountID: account})
		if err != nil {
			return err
		}
		if row.Live {
			if err := mrrhistory.RebuildTestPSPCustomersMRR(ctx, q, id.UUID()); err != nil {
				return err
			}
		}
		return q.EnsurePSPVault(ctx, gen.EnsurePSPVaultParams{MerchantID: id.UUID(), PspID: row.ID})
	})
	var pgErr *pgconn.PgError
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		// The upsert also guards the network in case another reload registered
		// this account after our preflight. Roll back any label moves on that race.
		if rail == "solana" {
			existing, lookupErr := gen.New(tx).GetPSP(ctx, gen.GetPSPParams{MerchantID: id.UUID(), ID: pspID})
			if lookupErr == nil && existing.Environment != environment {
				return gen.BillingPsp{}, "", fmt.Errorf("Solana account network is fixed at %s; cannot change it to %s", existing.Environment, environment)
			}
			if lookupErr != nil && !errors.Is(lookupErr, pgx.ErrNoRows) {
				return gen.BillingPsp{}, "", lookupErr
			}
		}
		return gen.BillingPsp{}, "the account belongs to another merchant's PSP", nil
	case errors.As(err, &pgErr) && pgErr.Code == "23505":
		// Raised once the transaction holding the key committed, such as
		// another replica's registering this PSP: look up by natural identity
		// (rail, live, account_id) since consolidated rows keep their original id.
		q := gen.New(tx)
		owner, ownerErr := q.ResolvePSPOwnerByRailIdentity(ctx, gen.ResolvePSPOwnerByRailIdentityParams{
			Rail:      rail,
			Live:      config.LiveEnvironment(rail, environment),
			AccountID: account,
		})
		switch {
		case ownerErr == nil && owner.MerchantID == id.UUID():
			row, err = q.GetPSP(ctx, gen.GetPSPParams{MerchantID: id.UUID(), ID: owner.ID})
			if err == nil && row.SupersededAt == nil && strings.EqualFold(row.Key, key) && row.Rail == rail && row.Environment == environment && row.AccountID == account {
				return row, "", nil
			}
			if err != nil && !errors.Is(err, pgx.ErrNoRows) {
				return gen.BillingPsp{}, "", err
			}
		case ownerErr != nil && !errors.Is(ownerErr, pgx.ErrNoRows):
			return gen.BillingPsp{}, "", ownerErr
		}
		return gen.BillingPsp{}, "another current PSP of this merchant holds the key", nil
	case err != nil:
		return gen.BillingPsp{}, "", err
	}
	return row, "", nil
}

// reconcileWebhookEndpointBinding clears billing.psps.webhook_endpoint_id
// inside SyncConfig's transaction (before followStripeWebhooks queues managed
// webhook reconciliation) whenever a rail's primary webhook secret is absent
// from the current document. Non-empty secret rotations are unbound on the
// write path (RecordConfigWrite / afterWrite) so another replica reloading a
// managed StripeWebhookPublication from a stale cached document never wipes
// the published webhook_endpoint_id.
func (s *Service) reconcileWebhookEndpointBinding(ctx context.Context, q *gen.Queries, id billing.MerchantID, row gen.BillingPsp, p merchantdocs.PSP) error {
	if row.WebhookEndpointID == nil {
		return nil
	}
	webhookKey := webhookSecretKey(p.Rail)
	if webhookKey == "" {
		return nil
	}
	if strings.TrimSpace(p.Secrets[webhookKey]) != "" {
		return nil
	}
	return q.SetPSPWebhookEndpoint(ctx, gen.SetPSPWebhookEndpointParams{MerchantID: id.UUID(), ID: row.ID})
}

// unbindRotatedWebhookEndpoint clears billing.psps.webhook_endpoint_id when an
// operator/API PutPSP replaces a rail's primary webhook signing secret. It runs
// inside RecordConfigWrite (before Reload/SyncConfig/followStripeWebhooks) using
// the fresh pre-write document from Vault rather than a replica's local cache.
func unbindRotatedWebhookEndpoint(ctx context.Context, q *gen.Queries, id billing.MerchantID, before merchantdocs.Set, next merchantdocs.PSP) error {
	webhookKey := webhookSecretKey(next.Rail)
	if webhookKey == "" {
		return nil
	}
	cur := strings.TrimSpace(next.Secrets[webhookKey])
	want := docIdentity(next)
	rotated := false
	for _, prevDoc := range before.PSPs {
		if docIdentity(prevDoc.Value) == want {
			if prev := strings.TrimSpace(prevDoc.Value.Secrets[webhookKey]); prev != "" && prev != cur {
				rotated = true
			}
			break
		}
	}
	if !rotated {
		return nil
	}
	owner, err := q.ResolvePSPOwnerByRailIdentity(ctx, gen.ResolvePSPOwnerByRailIdentityParams{
		Rail:      next.Rail,
		Live:      config.LiveEnvironment(next.Rail, next.Environment),
		AccountID: next.AccountID,
	})
	if errors.Is(err, pgx.ErrNoRows) || (err == nil && owner.MerchantID != id.UUID()) {
		return nil
	}
	if err != nil {
		return err
	}
	return q.SetPSPWebhookEndpoint(ctx, gen.SetPSPWebhookEndpointParams{
		MerchantID: id.UUID(),
		ID:         owner.ID,
	})
}

// fingerprint keeps the PSP's account-credential fingerprint current: none
// while archived or without a credential, recomputed when the credential changed.
func (s *Service) fingerprint(ctx context.Context, tx pgx.Tx, id billing.MerchantID, row gen.BillingPsp, p merchantdocs.PSP, previous merchantdocs.Set) error {
	q := gen.New(tx)
	accountKey := AccountCredentialKey(p.Rail)
	if accountKey == "" {
		return nil
	}
	if p.Archived {
		if err := q.ClearPSPCredentialFingerprint(ctx, gen.ClearPSPCredentialFingerprintParams{MerchantID: id.UUID(), ID: row.ID}); err != nil {
			return err
		}
		_, err := incidents.ClearSubject(ctx, q, id.UUID(), incidents.ConfigInvalid, DuplicateAccount, row.ID.String())
		return err
	}
	if s.fingerprints == nil {
		return nil
	}
	credential := strings.TrimSpace(p.Secrets[accountKey])
	if credential == "" {
		if err := q.ClearPSPCredentialFingerprint(ctx, gen.ClearPSPCredentialFingerprintParams{MerchantID: id.UUID(), ID: row.ID}); err != nil {
			return err
		}
		_, err := incidents.ClearSubject(ctx, q, id.UUID(), incidents.ConfigInvalid, DuplicateAccount, row.ID.String())
		return err
	}
	before := ""
	for _, doc := range previous.PSPs {
		if doc.Value.Rail == p.Rail && doc.Value.Environment == p.Environment && doc.Value.AccountID == p.AccountID {
			before = strings.TrimSpace(doc.Value.Secrets[accountKey])
		}
	}
	if before == credential && row.CredentialFingerprint != nil && row.CredentialDuplicateAt == nil {
		return nil
	}
	_, err := recordCredentialFingerprint(ctx, tx, id.UUID(), row.ID, s.fingerprints.Fingerprint(p.Rail, p.Environment, credential), s.now())
	return err
}

// validatePSPDocument checks a PSP document as the file parser checks a
// declaration.
func validatePSPDocument(key string, p merchantdocs.PSP, set merchantdocs.Set) error {
	rail := normalizeProviderSecretType(p.Rail)
	if _, err := config.NormalizePSPDeclaration(key, billing.PSPConfig{Rail: billing.Rail(rail), Environment: billing.Environment(p.Environment), AccountID: p.AccountID,
		CardVault: p.Custodian, Settings: p.Settings, Secrets: p.Secrets, RetiringWebhookSecrets: p.RetiringWebhookSecrets}); err != nil {
		return err
	}
	custodian := strings.ToLower(strings.TrimSpace(p.Custodian))
	if rail == string(models.RailStripe) {
		if err := config.ValidateStripeSecretKeyEnvironment(p.Environment, p.Secrets["secret_key"]); err != nil {
			return err
		}
		if raw, ok := p.Settings["publishable_key"]; ok {
			value, _ := raw.(string)
			if err := config.ValidateStripePublishableKeyEnvironment(p.Environment, value); err != nil {
				return fmt.Errorf("publishable_key: %w", err)
			}
		}
	}
	if rail == string(models.RailCCBill) {
		dlUser := strings.TrimSpace(p.Secrets["datalink_username"])
		dlPass := strings.TrimSpace(p.Secrets["datalink_password"])
		if (dlUser == "") != (dlPass == "") {
			return fmt.Errorf("datalink_username and datalink_password must be set together")
		}
	}
	if custodian != "" && custodian != config.PlatformCustodianKey {
		held, ok := set.Custodians[custodian]
		if !ok {
			return fmt.Errorf("custodian %q is not declared (declared: %s)", custodian, strings.Join(set.CustodianKeys(), ", "))
		}
		if class := config.EnvironmentClass(p.Rail, p.Environment); held.Value.Environment != class {
			return fmt.Errorf("custodian %q is %s, the PSP's %s environment is %s: declare the custodian's environment", custodian, held.Value.Environment, p.Environment, class)
		}
		d, err := custodians.Require(held.Value.Kind)
		if err != nil {
			return err
		}
		if !d.SupportsRail(models.Rail(rail)) {
			return fmt.Errorf("custodian %q (%s) can only be charged through %s", custodian, d.Kind, d.RailNames())
		}
	}
	return nil
}

// validateCustodianDocument checks a custodian document as the file parser
// checks a declaration.
func validateCustodianDocument(key string, c merchantdocs.Custodian) error {
	if normalizeCustodianEnvironment(c.Environment) != c.Environment {
		return fmt.Errorf("environment must be live or test")
	}
	return config.ValidateCustodianEntry(config.CustodianEntry{
		Key: key, Kind: custodians.Normalize(c.Kind), AccountID: strings.TrimSpace(c.AccountID),
		Settings: c.Settings, Archived: c.Archived, SecretKeys: slices.Sorted(maps.Keys(c.Secrets)),
	})
}

func validateTaxProviderDocument(key string, tp merchantdocs.TaxProvider) error {
	return taxproviders.ValidateDocument(key, providerkit.ProviderDocument(tp))
}

func validateShippingProviderDocument(key string, sp merchantdocs.ShippingProvider) error {
	return shippingproviders.ValidateDocument(key, providerkit.ProviderDocument(sp))
}
