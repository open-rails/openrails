package merchants

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/config"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/jobargs"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/merchantdocs"
	"github.com/open-rails/openrails/internal/pagination"
	"github.com/open-rails/openrails/internal/rails"
	"github.com/open-rails/openrails/internal/secretset"
	"github.com/open-rails/openrails/internal/shared/apperr"
	"github.com/open-rails/openrails/internal/shared/normalize"
)

var (
	// ErrPSPNotFound: the merchant has no such PSP.
	ErrPSPNotFound = apperr.New(http.StatusNotFound, billing.CodeResourceNotFound, "merchants: PSP not found").WithParam("psp")
	// ErrPSPExists: the account is already a PSP, of this merchant or another.
	ErrPSPExists = apperr.New(http.StatusConflict, billing.CodePSPExists, "merchants: the account is already a PSP")
	// ErrPSPKeyTaken: another PSP holds the key.
	ErrPSPKeyTaken = apperr.New(http.StatusConflict, billing.CodePSPKeyTaken, "merchants: another PSP holds this key")
	// ErrPSPCredentialsRejected: the provider refused the credentials, or
	// answered that they are not in the PSP's declared environment.
	ErrPSPCredentialsRejected = apperr.New(http.StatusBadRequest, billing.CodePSPCredentialsRejected, "the provider rejected the credentials")
	// ErrStripeRawCardDataNotEnabled refuses attaching a neutral card vault to
	// a Stripe PSP whose account does not have raw card data API access enabled.
	ErrStripeRawCardDataNotEnabled = apperr.New(http.StatusConflict, billing.CodeStripeRawCardDataNotEnabled, "the Stripe account does not have raw card data API access enabled")
	// ErrPSPClaimUnproven refuses a merchant's first claim of an account whose
	// credentials do not prove control of it (SEC-33). The operator declares
	// such accounts instead.
	ErrPSPClaimUnproven = apperr.New(http.StatusForbidden, billing.CodePSPClaimRequiresProof, "provider account claims require credentials that prove control of the account, or operator declaration")
	// ErrRevisionMismatch refuses an edit naming a revision the document has
	// moved past.
	ErrRevisionMismatch = apperr.New(http.StatusConflict, billing.CodeRevisionMismatch, "the configuration changed since the revision the request names; read it again")
	// ErrPSPEnvironmentRefused: a PSP environment refused by the merchant's
	// live/test firewall or by a deployment wiring fake providers.
	ErrPSPEnvironmentRefused = apperr.New(http.StatusConflict, billing.CodePSPEnvironmentRefused, "PSP environment is refused for this merchant or deployment")
	// ErrConfigReadOnly refuses an edit of configuration read from a file.
	ErrConfigReadOnly = apperr.New(http.StatusConflict, billing.CodeMerchantConfigReadOnly, "the merchant's configuration is read from a file; change the file")
	// ErrPSPNotDeletable refuses deleting a PSP that has existing billing history.
	ErrPSPNotDeletable = apperr.New(http.StatusConflict, billing.CodeResourceConflict, "PSP has existing billing history and cannot be deleted; archive it instead.")
)

// ProbeLimitedError refuses a credential probe the provider's lockout of
// failed logins forbids for now.
type ProbeLimitedError struct {
	RetryAfter time.Duration
}

func (e *ProbeLimitedError) Error() string {
	return fmt.Sprintf("merchants: the provider refused this login within the hour, or it is being checked; check again in %s", e.RetryAfter.Round(time.Second))
}

// LastActivePSPError refuses to archive the only active PSP on a rail without
// AllowLast.
type LastActivePSPError struct {
	PSP billing.PSPID
}

func (e *LastActivePSPError) Error() string {
	return fmt.Sprintf("merchants: PSP %s is the only active PSP on its rail; pass allow_last to archive it and refuse new purchase on the rail", e.PSP)
}

// pspSettingKeys are the settings a PSP on rail takes through the API.
func pspSettingKeys(rail string) []string {
	d, ok := rails.Lookup(models.Rail(rail))
	if !ok || len(d.APISettingKeys) == 0 {
		return []string{}
	}
	return slices.Clone(d.APISettingKeys)
}

// RailDefinitions lists the rails a merchant can arm a PSP on, in registry
// order.
func RailDefinitions() []billing.RailDefinition {
	descriptors := rails.All()
	out := make([]billing.RailDefinition, 0, len(descriptors))
	for _, descriptor := range descriptors {
		if !descriptor.HasPSPs {
			continue
		}
		credentialKeys := rails.MerchantCredentialKeyNames(descriptor.Rail)
		if credentialKeys == nil {
			credentialKeys = []string{}
		}
		out = append(out, billing.RailDefinition{
			Rail:           billing.Rail(descriptor.Rail),
			DisplayName:    descriptor.DisplayName,
			AccountFields:  descriptor.AccountFields,
			Fields:         pspSettingKeys(string(descriptor.Rail)),
			CredentialKeys: credentialKeys,
			Environments:   normalize.Strings[billing.Environment](descriptor.Environments),
		})
	}
	return out
}

// ListPSPs returns one page of the merchant's PSPs, newest first. Credential
// values are never returned.
func (s *Service) ListPSPs(ctx context.Context, id billing.MerchantID, params billing.PSPListParams) (billing.ListPage[billing.PSP], error) {
	j, err := s.load(ctx, id)
	if err != nil {
		return billing.ListPage[billing.PSP]{}, err
	}
	var selected []PSPScope
	if params.IDs != nil {
		for _, want := range params.IDs {
			if p, ok := j.byID(want.UUID()); ok && !slices.ContainsFunc(selected, func(q PSPScope) bool { return q.ID == p.ID }) {
				selected = append(selected, p)
			}
		}
		slices.SortFunc(selected, newestFirst)
		return s.pspPage(ctx, id, j, billing.ListPage[PSPScope]{Items: selected})
	}
	limit, err := pagination.Limit(params.PageRequest)
	if err != nil {
		return billing.ListPage[billing.PSP]{}, err
	}
	afterAt, afterID, err := pagination.After(params.Cursor)
	if err != nil {
		return billing.ListPage[billing.PSP]{}, err
	}
	rail := ""
	if params.Rail != "" {
		rail = normalizeProviderSecretType(string(params.Rail))
		if !supportedRail(rail) {
			return billing.ListPage[billing.PSP]{}, apperr.Invalidf("unknown rail %q", params.Rail).WithParam("rail")
		}
	}
	for _, p := range slices.Backward(j.psps) {
		if (rail != "" && p.Rail != rail) || (params.Archived != nil && p.Archived != *params.Archived) {
			continue
		}
		if afterAt != nil && afterID != nil && !(p.CreatedAt.Before(*afterAt) || p.CreatedAt.Equal(*afterAt) && strings.Compare(p.ID.String(), afterID.String()) < 0) {
			continue
		}
		selected = append(selected, p)
	}
	slices.SortFunc(selected, newestFirst)
	if fetch := int(pagination.Fetch(limit)); len(selected) > fetch {
		selected = selected[:fetch]
	}
	return s.pspPage(ctx, id, j, pagination.Cut(selected, limit, func(p PSPScope) any {
		return pagination.TimeID{At: p.CreatedAt, ID: p.ID}
	}))
}

func newestFirst(a, b PSPScope) int {
	if c := b.CreatedAt.Compare(a.CreatedAt); c != 0 {
		return c
	}
	return strings.Compare(b.ID.String(), a.ID.String())
}

// pspPage answers a page of PSPs with their open obligations and deletability.
func (s *Service) pspPage(ctx context.Context, id billing.MerchantID, j joined, page billing.ListPage[PSPScope]) (billing.ListPage[billing.PSP], error) {
	ids := make([]uuid.UUID, 0, len(page.Items))
	for _, p := range page.Items {
		ids = append(ids, p.ID)
	}
	obligations, deletable, err := s.pspReadStats(ctx, id, ids)
	if err != nil {
		return billing.ListPage[billing.PSP]{}, err
	}
	out := billing.ListPage[billing.PSP]{Items: make([]billing.PSP, 0, len(page.Items)), HasMore: page.HasMore, Next: page.Next}
	now := s.now()
	for _, p := range page.Items {
		view := pspView(p, obligations[p.ID], now)
		view.Deletable = deletable[p.ID]
		view.CardStorageOptions = s.cardStorageOptions(j, p)
		out.Items = append(out.Items, view)
	}
	return out, nil
}

// GetPSP reads one PSP.
func (s *Service) GetPSP(ctx context.Context, id billing.MerchantID, pspID billing.PSPID) (billing.PSP, error) {
	if pspID.IsZero() {
		return billing.PSP{}, ErrPSPNotFound
	}
	j, err := s.load(ctx, id)
	if err != nil {
		return billing.PSP{}, err
	}
	scope, ok := j.byID(pspID.UUID())
	if !ok {
		return billing.PSP{}, ErrPSPNotFound
	}
	return s.pspWithObligations(ctx, id, j, scope)
}

// CreatePSP arms a new PSP in the merchant's configuration. Its credentials
// are checked with the provider first, and a merchant's first claim of an
// account must prove control of it. A create repeated after it took effect
// returns the PSP it made.
func (s *Service) CreatePSP(ctx context.Context, id billing.MerchantID, req billing.CreatePSPParams) (billing.PSP, error) {
	if !s.config.Writable() {
		return billing.PSP{}, ErrConfigReadOnly
	}
	rail := normalizeProviderSecretType(string(req.Rail))
	if !supportedRail(rail) {
		return billing.PSP{}, apperr.Invalidf("unknown rail %q", req.Rail).WithParam("rail")
	}
	key := strings.ToLower(strings.TrimSpace(req.Key))
	if !merchantdocs.KeyShape.MatchString(key) {
		return billing.PSP{}, apperr.Invalidf("key must be 1-63 lowercase letters, digits, - or _").WithParam("key")
	}
	environment, err := config.ResolvePSPEnvironment(key, rail, string(req.Environment))
	if err != nil {
		return billing.PSP{}, apperr.Invalidf("%v", err).WithParam("environment")
	}
	accountID, err := pspAccount(key, rail, req.PSPAccount)
	if err != nil {
		return billing.PSP{}, err
	}
	settings := apiSettings(named(req.TokenizationKey), named(req.PublishableKey))
	if err := validatePSPSettings(rail, settings, req.Credentials); err != nil {
		return billing.PSP{}, err
	}
	credentials, err := s.normalizeCredentials(ctx, rail, req.Credentials)
	if err != nil {
		return billing.PSP{}, err
	}
	doc := merchantdocs.PSP{Rail: rail, Environment: environment, AccountID: accountID, Custodian: req.CardVault, Settings: mergeSettings(nil, settings), Secrets: credentials}
	if _, err := applyCCBillSubaccounts(&doc, req.Subaccounts, true); err != nil {
		return billing.PSP{}, err
	}
	if key := webhookSecretKey(rail); key != "" {
		if val := strings.TrimSpace(credentials[key]); val != "" {
			ring := &secretset.Ring{}
			if _, err := ring.Rotate(val, s.now(), 0); err != nil {
				return billing.PSP{}, err
			}
			doc.WebhookSecretRing = ring
		}
	}
	set, err := s.config.Get(ctx, id)
	if err != nil {
		return billing.PSP{}, err
	}
	if err := s.validatePSPCustodian(ctx, id, rail, environment, req.CardVault); err != nil {
		return billing.PSP{}, err
	}
	if existing, ok := set.PSPs[key]; ok {
		if !samePSP(existing.Value, doc) {
			return billing.PSP{}, ErrPSPKeyTaken
		}
		psp, err := s.pspByKey(ctx, id, key)
		psp.ApplicationStatus = billing.ConfigurationApplied
		return psp, err
	}
	if err := s.refusePSPCustody(ctx, id, set.PSPs, key, doc); err != nil {
		return billing.PSP{}, err
	}
	// An identity this merchant declared under the same key (imported
	// history) is armed by its document; any other owner refuses.
	if why, err := s.merchantEnvironmentRefusal(ctx, id, rail, environment); err != nil {
		return billing.PSP{}, err
	} else if why != "" {
		return billing.PSP{}, fmt.Errorf("%w: %s", ErrPSPEnvironmentRefused, why)
	}
	if owner, found, err := s.ResolvePSPByIdentity(ctx, rail, environment, accountID); err != nil {
		return billing.PSP{}, err
	} else if found {
		row, ok, err := s.pspRowByID(ctx, id, owner.ID)
		if err != nil {
			return billing.PSP{}, err
		}
		if owner.MerchantID != id || !ok || !strings.EqualFold(row.Key, key) {
			return billing.PSP{}, fmt.Errorf("PSP %s:%s: %w", rail, accountID, ErrPSPExists)
		}
	} else if err := s.AssertPSPUnowned(ctx, gen.New(s.pool), id.UUID(), rail, environment, accountID); errors.Is(err, ErrPSPOwnedByAnotherMerchant) {
		return billing.PSP{}, fmt.Errorf("PSP %s:%s: %w", rail, accountID, ErrPSPExists)
	} else if err != nil {
		return billing.PSP{}, err
	}
	probed, err := s.probePaymentProviderCredentials(ctx, id, doc)
	if err != nil {
		return billing.PSP{}, err
	}
	if !probed && claimNeedsProof(rail) {
		return billing.PSP{}, ErrPSPClaimUnproven
	}
	if err := s.ensureCCBillWebhookToken(&doc); err != nil {
		return billing.PSP{}, err
	}
	saved, err := s.putNewPSP(ctx, id, key, doc)
	if errors.Is(err, merchantdocs.ErrRevisionMismatch) {
		return billing.PSP{}, ErrPSPKeyTaken
	}
	if err != nil {
		return billing.PSP{}, err
	}
	scope := PSPScope{ID: PspID(doc.Rail, doc.Environment, doc.AccountID), Key: key, Rail: doc.Rail, AccountID: doc.AccountID}
	return s.savedPSP(ctx, id, scope, doc, saved, probed, false, false, false), nil
}

// pspAccount is the account a PSP's rail names it by, refusing another
// rail's account fields.
func pspAccount(psp, rail string, account billing.PSPAccount) (string, error) {
	r := models.Rail(rail)
	takes := rails.AccountFields(r)
	fields := account.Fields()
	for _, name := range slices.Sorted(maps.Keys(fields)) {
		if strings.TrimSpace(fields[name]) != "" && !slices.Contains(takes, name) {
			return "", apperr.Invalidf("a %s PSP has no %s: its account is its %s", rail, name, strings.Join(takes, " and ")).WithParam(name)
		}
	}
	id := rails.Account(r, fields)
	if err := config.ValidatePSPAccount(psp, rail, id); err != nil {
		param := takes[0]
		for _, name := range takes {
			if strings.Contains(err.Error(), name) {
				param = name
				break
			}
		}
		return "", apperr.Invalidf("%v", err).WithParam(param)
	}
	return id, nil
}

// generateCCBillWebhookToken returns a cryptographically random 40-character
// URL-safe token for CCBill's inbound webhook URL path segment.
func generateCCBillWebhookToken() (string, error) {
	return secretset.GenerateToken(30)
}

// ensureCCBillWebhookToken seeds a newly generated webhook_token into doc's
// Secrets and WebhookSecretRing when doc is a CCBill PSP without an active
// webhook_token.
func (s *Service) ensureCCBillWebhookToken(doc *merchantdocs.PSP) error {
	if normalizeProviderSecretType(doc.Rail) != string(models.RailCCBill) {
		return nil
	}
	if strings.TrimSpace(doc.Secrets["webhook_token"]) != "" {
		return nil
	}
	tok, err := generateCCBillWebhookToken()
	if err != nil {
		return err
	}
	now := s.now()
	ring := resolveWebhookRing(*doc, now)
	if ring == nil {
		ring = &secretset.Ring{}
	}
	if _, err := ring.Rotate(tok, now, 0); err != nil {
		return err
	}
	if doc.Secrets == nil {
		doc.Secrets = map[string]string{}
	}
	doc.Secrets["webhook_token"] = tok
	doc.WebhookSecretRing = ring
	return nil
}

// samePSP reports whether a create repeats the document already held.
// For CCBill, an omitted webhook_token matches an already-held token because
// CreatePSP auto-generates one when the caller does not supply it.
func samePSP(existing, incoming merchantdocs.PSP) bool {
	if existing.Rail != incoming.Rail || existing.Environment != incoming.Environment ||
		existing.AccountID != incoming.AccountID || existing.Custodian != incoming.Custodian ||
		existing.Archived || fmt.Sprint(existing.Settings) != fmt.Sprint(incoming.Settings) {
		return false
	}
	if maps.Equal(existing.Secrets, incoming.Secrets) {
		return true
	}
	if existing.Rail == string(models.RailCCBill) &&
		strings.TrimSpace(incoming.Secrets["webhook_token"]) == "" &&
		strings.TrimSpace(existing.Secrets["webhook_token"]) != "" {
		stripped := maps.Clone(existing.Secrets)
		delete(stripped, "webhook_token")
		return maps.Equal(stripped, incoming.Secrets)
	}
	return false
}

// UpdatePSP changes a PSP's settings, updates a Solana PSP's treasury wallet
// address, rotates its credentials (checked with the provider before anything
// is written), clears stored credentials, or archives/restores it. With an
// expected revision a PSP changed since is refused; without one the change
// merges onto the latest revision.
// UpdatePSP dispatches an archive, restore, or in-place patch of a merchant's
// PSP configuration.
func (s *Service) UpdatePSP(ctx context.Context, id billing.MerchantID, pspID billing.PSPID, req billing.UpdatePSPParams) (billing.PSP, error) {
	if !s.config.Writable() {
		return billing.PSP{}, ErrConfigReadOnly
	}
	if req.ExpectedRevision != nil && *req.ExpectedRevision < 0 {
		return billing.PSP{}, apperr.Invalidf("expected_revision must not be negative").WithParam("expected_revision")
	}
	settings := apiSettings(req.TokenizationKey, req.PublishableKey)
	if req.Archived != nil {
		if req.Treasury != nil || len(settings) > 0 || req.Subaccounts != nil || len(req.Credentials) > 0 || len(req.ClearCredentials) > 0 || strings.TrimSpace(req.RevokeWebhookSecretID) != "" || req.CardVault != nil || req.TakesNewPayments != nil {
			return billing.PSP{}, apperr.Invalidf("archived goes alone in its request").WithParam("archived")
		}
		if *req.Archived {
			return s.ArchivePSP(ctx, id, pspID, req)
		}
		return s.RestorePSP(ctx, id, pspID, req)
	}
	return s.PatchPSP(ctx, id, pspID, req)
}

type pspUpdateOutcome struct {
	next              merchantdocs.PSP
	noop              bool
	probed            bool
	rotated           bool
	clearedValidation bool
	restored          bool
	treasuryChanged   bool
}

// ArchivePSP marks an active PSP archived (refusing the last active PSP on its
// rail unless req.AllowLast is set).
func (s *Service) ArchivePSP(ctx context.Context, id billing.MerchantID, pspID billing.PSPID, req billing.UpdatePSPParams) (billing.PSP, error) {
	unlock, err := s.database.LockPSPArchive(ctx, id)
	if err != nil {
		return billing.PSP{}, err
	}
	defer unlock()
	return s.runPSPUpdate(ctx, id, pspID, req, true, func(_ context.Context, j joined, scope PSPScope, held merchantdocs.Doc[merchantdocs.PSP], next merchantdocs.PSP, _ bool) (pspUpdateOutcome, error) {
		if next.Archived {
			if req.ExpectedRevision != nil && *req.ExpectedRevision != held.Revision {
				return pspUpdateOutcome{}, ErrRevisionMismatch
			}
			return pspUpdateOutcome{noop: true}, nil
		}
		if len(j.live(scope.Rail)) <= 1 && !req.AllowLast {
			return pspUpdateOutcome{}, &LastActivePSPError{PSP: billing.PSPID(scope.ID)}
		}
		next.Archived = true
		next.TakesNewPayments = false
		return pspUpdateOutcome{next: next}, nil
	})
}

// RestorePSP unarchives a previously archived PSP, restoring its webhook token
// and validating its environment/custody posture.
func (s *Service) RestorePSP(ctx context.Context, id billing.MerchantID, pspID billing.PSPID, req billing.UpdatePSPParams) (billing.PSP, error) {
	unlock, err := s.database.LockPSPArchive(ctx, id)
	if err != nil {
		return billing.PSP{}, err
	}
	defer unlock()
	return s.runPSPUpdate(ctx, id, pspID, req, true, func(ctx context.Context, j joined, scope PSPScope, held merchantdocs.Doc[merchantdocs.PSP], next merchantdocs.PSP, hasHeldDoc bool) (pspUpdateOutcome, error) {
		if !next.Archived {
			if req.ExpectedRevision != nil && *req.ExpectedRevision != held.Revision {
				return pspUpdateOutcome{}, ErrRevisionMismatch
			}
			return pspUpdateOutcome{noop: true}, nil
		}
		next.Archived = false
		next.TakesNewPayments = false
		if err := s.ensureCCBillWebhookToken(&next); err != nil {
			return pspUpdateOutcome{}, err
		}
		if err := s.checkRestorePSP(ctx, id, j, scope, next); err != nil {
			return pspUpdateOutcome{}, err
		}
		return pspUpdateOutcome{
			next:              next,
			clearedValidation: !hasHeldDoc,
			restored:          true,
		}, nil
	})
}

// PatchPSP edits an active PSP's settings, credentials, subaccounts, treasury,
// or card vault, probing credentials at most once across CAS retries.
func (s *Service) PatchPSP(ctx context.Context, id billing.MerchantID, pspID billing.PSPID, req billing.UpdatePSPParams) (billing.PSP, error) {
	settings := apiSettings(req.TokenizationKey, req.PublishableKey)
	probed, probedOnce := false, false
	return s.runPSPUpdate(ctx, id, pspID, req, false, func(ctx context.Context, j joined, scope PSPScope, held merchantdocs.Doc[merchantdocs.PSP], next merchantdocs.PSP, _ bool) (pspUpdateOutcome, error) {
		if next.Archived {
			return pspUpdateOutcome{}, apperr.Invalidf("an archived PSP cannot be edited; restore it first")
		}
		treasuryChanged := false
		newTreasury, changed, err := validateTreasuryUpdate(scope.Key, scope.Rail, next.AccountID, req.Treasury)
		if err != nil {
			return pspUpdateOutcome{}, err
		}
		if changed {
			next.AccountID = newTreasury
			if err := s.checkTreasuryMove(ctx, id, j.set.PSPs, scope.Key, next); err != nil {
				return pspUpdateOutcome{}, err
			}
			treasuryChanged = true
		}
		clearKeys, err := normalizeClearCredentials(scope.Rail, req.ClearCredentials)
		if err != nil {
			return pspUpdateOutcome{}, err
		}
		if err := validatePSPSettings(scope.Rail, settings, req.Credentials); err != nil {
			return pspUpdateOutcome{}, err
		}
		credentials, err := s.normalizeCredentials(ctx, scope.Rail, req.Credentials)
		if err != nil {
			return pspUpdateOutcome{}, err
		}
		for _, key := range clearKeys {
			if _, both := credentials[key]; both {
				return pspUpdateOutcome{}, apperr.Invalidf("credential %q cannot be both set and cleared in the same request", key).WithParam("clear_credentials")
			}
		}
		if webhookKey := webhookSecretKey(scope.Rail); webhookKey != "" && strings.TrimSpace(req.RevokeWebhookSecretID) != "" && slices.Contains(clearKeys, webhookKey) {
			return pspUpdateOutcome{}, apperr.Invalidf("cannot revoke a retiring webhook secret while clearing %s", webhookKey).WithParam("revoke_webhook_secret_id")
		}
		rotated, err := s.applyCredentials(&next, credentials, req.RevokeWebhookSecretID)
		if err != nil {
			return pspUpdateOutcome{}, err
		}
		clearedAccount, clearedValidation := clearCredentials(&next, clearKeys)
		if scope.Rail == string(models.RailCCBill) {
			dlUser := strings.TrimSpace(next.Secrets["datalink_username"])
			dlPass := strings.TrimSpace(next.Secrets["datalink_password"])
			if (dlUser == "") != (dlPass == "") {
				param := "credentials"
				if len(clearKeys) > 0 {
					param = "clear_credentials"
				}
				return pspUpdateOutcome{}, apperr.Invalidf("ccbill datalink_username and datalink_password must be set or cleared together").WithParam(param)
			}
			if !slices.Contains(clearKeys, "webhook_token") {
				if err := s.ensureCCBillWebhookToken(&next); err != nil {
					return pspUpdateOutcome{}, err
				}
			}
		}
		next.Settings = mergeSettings(next.Settings, settings)
		defaultSaltCleared, err := applyCCBillSubaccounts(&next, req.Subaccounts, false)
		if err != nil {
			return pspUpdateOutcome{}, err
		}
		if defaultSaltCleared {
			clearedAccount = true
		}
		if req.CardVault != nil {
			if err := s.validatePSPCustodian(ctx, id, scope.Rail, next.Environment, *req.CardVault); err != nil {
				return pspUpdateOutcome{}, err
			}
			next.Custodian = *req.CardVault
			if err := s.refusePSPCustody(ctx, id, j.set.PSPs, strings.ToLower(scope.Key), next); err != nil {
				return pspUpdateOutcome{}, err
			}
		}
		if err := validateTakesNewPayments(next, clearedAccount, req.TakesNewPayments); err != nil {
			return pspUpdateOutcome{}, err
		}
		if clearedAccount || len(missingPaymentCredentials(next)) > 0 {
			next.TakesNewPayments = false
		} else if req.TakesNewPayments != nil {
			next.TakesNewPayments = *req.TakesNewPayments
		}
		cardVaultAttached := req.CardVault != nil && *req.CardVault != "" && *req.CardVault != held.Value.Custodian
		if (len(credentials) > 0 || treasuryChanged || cardVaultAttached) && !probedOnce {
			if probed, err = s.probePaymentProviderCredentials(ctx, id, next); err != nil {
				return pspUpdateOutcome{}, err
			}
			probedOnce = true
		}
		return pspUpdateOutcome{
			next:              next,
			probed:            probed,
			rotated:           rotated,
			clearedValidation: clearedValidation,
			treasuryChanged:   treasuryChanged,
		}, nil
	})
}

func (s *Service) runPSPUpdate(
	ctx context.Context,
	id billing.MerchantID,
	pspID billing.PSPID,
	req billing.UpdatePSPParams,
	forceReload bool,
	mutate func(ctx context.Context, j joined, scope PSPScope, held merchantdocs.Doc[merchantdocs.PSP], next merchantdocs.PSP, hasHeldDoc bool) (pspUpdateOutcome, error),
) (billing.PSP, error) {
	// PSP edits share this lock and race each other only by CAS; a deletion
	// holds it alone, so no edit lands after its decision.
	unlock, err := s.database.LockMerchantConfiguration(ctx, id, true)
	if err != nil {
		return billing.PSP{}, err
	}
	defer unlock()
	terms := req
	terms.ExpectedRevision = nil
	ctx, finishEdit, err := s.config.BeginEdit(ctx, struct {
		ID      billing.PSPID
		Request billing.UpdatePSPParams
	}{pspID, terms})
	if err != nil {
		return billing.PSP{}, err
	}
	defer finishEdit()
	for attempt := 0; ; attempt++ {
		read := s.config.Get
		if forceReload || req.Archived != nil || attempt > 0 {
			read = s.config.Reload
		}
		set, err := read(ctx, id)
		if err != nil {
			return billing.PSP{}, err
		}
		j, err := s.join(ctx, id, set)
		if err != nil {
			return billing.PSP{}, err
		}
		scope, ok := j.byID(pspID.UUID())
		if !ok {
			return billing.PSP{}, ErrPSPNotFound
		}
		key := strings.ToLower(scope.Key)
		next, held, cas, hasHeldDoc, err := resolvePSPUpdateDoc(scope, j.set.PSPs, req, func() ([]string, error) {
			return s.observedCCBillSubaccounts(ctx, id, scope.ID)
		})
		if err != nil {
			return billing.PSP{}, err
		}
		outcome, err := mutate(ctx, j, scope, held, next, hasHeldDoc)
		if err != nil {
			return billing.PSP{}, err
		}
		if outcome.noop {
			psp, err := s.pspWithObligations(ctx, id, j, scope)
			psp.ApplicationStatus = billing.ConfigurationApplied
			return psp, err
		}
		var saved merchantdocs.WriteResult
		if hasHeldDoc {
			saved, err = s.config.PutPSP(ctx, id, key, outcome.next, cas)
		} else {
			saved, err = s.putNewPSP(ctx, id, key, outcome.next)
		}
		if errors.Is(err, merchantdocs.ErrRevisionMismatch) {
			if req.ExpectedRevision != nil || attempt >= 2 {
				return billing.PSP{}, ErrRevisionMismatch
			}
			continue
		}
		if err != nil {
			return billing.PSP{}, err
		}
		if hasHeldDoc && saved.Status == billing.ConfigurationRefused {
			refusal := s.pspWriteRefusal(id, key, outcome.next)
			s.rollbackRejectedPSP(ctx, id, pspID, key, held.Value, saved.Revision)
			if refusal != nil {
				return billing.PSP{}, refusal
			}
		}
		if outcome.treasuryChanged {
			scope.ID = PspID(outcome.next.Rail, outcome.next.Environment, outcome.next.AccountID)
			scope.AccountID = outcome.next.AccountID
		}
		return s.savedPSP(ctx, id, scope, outcome.next, saved, outcome.probed, outcome.rotated, outcome.clearedValidation, outcome.restored), nil
	}
}

// DeletePSP permanently deletes a PSP that has no tied billing history: its
// database row plus operational scaffolding, then its Vault document (when one
// belongs to it). The row deletion commits first with a record of the document
// revision it decided on, so a deleted PSP is never registered again from that
// document, and a retry finishes destroying the document after a failure.
// Merchant settings references must first be removed. A PSP with billing
// history must be archived.
func (s *Service) DeletePSP(ctx context.Context, id billing.MerchantID, pspID billing.PSPID) error {
	if !s.config.Writable() {
		return ErrConfigReadOnly
	}
	if pspID.IsZero() {
		return ErrPSPNotFound
	}
	unlock, err := s.database.LockMerchantConfiguration(ctx, id, false)
	if err != nil {
		return err
	}
	defer unlock()
	ctx, finishEdit, err := s.config.BeginEdit(ctx, struct {
		Delete billing.PSPID
	}{pspID})
	if err != nil {
		return err
	}
	defer finishEdit()
	set, err := s.config.Reload(ctx, id)
	if err != nil {
		return err
	}
	j, err := s.join(ctx, id, set)
	if err != nil {
		return err
	}
	scope, ok := j.byID(pspID.UUID())
	if !ok {
		return s.resumePSPDeletion(ctx, id, pspID, set)
	}
	key := strings.ToLower(scope.Key)
	held, ownsVaultDoc := ownsPSPVaultDoc(scope, set.PSPs)
	if ownsVaultDoc {
		if path := pspSettingsReference(set.Merchant.Value.MerchantSettings, key); path != "" {
			return apperr.Conflictf("PSP %q is referenced by %s; remove the reference before deleting it", key, path)
		}
	}
	deletable, err := s.pspDeletable(ctx, id, pspID.UUID())
	if err != nil {
		return err
	}
	if !deletable {
		return ErrPSPNotDeletable
	}
	var revision int64
	if ownsVaultDoc {
		revision = held.Revision
	}
	if err := s.deletePSPRow(ctx, id, pspID.UUID(), key, revision); err != nil {
		return err
	}
	s.InvalidateCache(id)
	if !ownsVaultDoc {
		if _, reloadErr := s.config.Reload(ctx, id); reloadErr != nil && s.Log != nil {
			s.Log.WarnContext(ctx, "merchants: reload after deleting undeclared PSP row failed", "merchant_id", id.String(), "psp_id", pspID.String(), "err", reloadErr)
		}
		return nil
	}
	return s.destroyDeletedPSP(ctx, id, pspID, key, revision)
}

// resumePSPDeletion finishes a deletion whose row is gone but whose document
// may remain; with none pending the PSP is not found.
func (s *Service) resumePSPDeletion(ctx context.Context, id billing.MerchantID, pspID billing.PSPID, set merchantdocs.Set) error {
	var deletion gen.BillingPspDeletion
	err := s.database.RunInMerchantConn(merchant.WithID(ctx, id), func(ctx context.Context) error {
		var err error
		deletion, err = s.database.Gen(ctx).GetPSPDeletion(ctx, gen.GetPSPDeletionParams{MerchantID: id.UUID(), PspID: pspID.UUID()})
		return err
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrPSPNotFound
	}
	if err != nil {
		return err
	}
	_, held := set.PSPs[deletion.Key]
	_, refused := set.RefusedRevisions[merchantdocs.PSPDoc(deletion.Key)]
	if !held && !refused {
		return s.forgetPSPDeletion(ctx, id, pspID)
	}
	return s.destroyDeletedPSP(ctx, id, pspID, deletion.Key, deletion.Revision)
}

// destroyDeletedPSP destroys the document of a deleted PSP at the revision its
// deletion decided on. A document changed since is refused, never destroyed.
func (s *Service) destroyDeletedPSP(ctx context.Context, id billing.MerchantID, pspID billing.PSPID, key string, revision int64) error {
	if _, err := s.config.DeletePSP(ctx, id, key, revision); err != nil {
		if errors.Is(err, merchantdocs.ErrRevisionMismatch) {
			return ErrRevisionMismatch
		}
		return err
	}
	return s.forgetPSPDeletion(ctx, id, pspID)
}

func (s *Service) forgetPSPDeletion(ctx context.Context, id billing.MerchantID, pspID billing.PSPID) error {
	return s.database.RunInMerchantConn(merchant.WithID(ctx, id), func(ctx context.Context) error {
		return s.database.Gen(ctx).DeletePSPDeletion(ctx, gen.DeletePSPDeletionParams{MerchantID: id.UUID(), PspID: pspID.UUID()})
	})
}

func pspSettingsReference(settings billing.MerchantSettings, key string) string {
	matchesKey := func(k string) bool { return strings.EqualFold(strings.TrimSpace(k), key) }
	if failover := settings.PaymentFailover; failover != nil {
		if slices.ContainsFunc(failover.FailoverPSPKeys, matchesKey) {
			return "payment_failover.failover_psp_keys"
		}
		for i, rule := range failover.Rules {
			if slices.ContainsFunc(rule.FailoverPSPKeys, matchesKey) {
				return fmt.Sprintf("payment_failover.rules[%d].failover_psp_keys", i)
			}
		}
	}
	if checkout := settings.Checkout; checkout != nil {
		for _, fallback := range slices.Sorted(maps.Keys(checkout.Fallbacks)) {
			path := "checkout.fallbacks." + fallback
			if matchesKey(fallback) {
				return path
			}
			if slices.ContainsFunc(checkout.Fallbacks[fallback].For, matchesKey) {
				return path + ".for"
			}
		}
	}
	if settings.PSPRouting != nil {
		for i, rule := range *settings.PSPRouting {
			if slices.ContainsFunc(rule.Prefer, matchesKey) {
				return fmt.Sprintf("psp_routing[%d].prefer", i)
			}
		}
	}
	return ""
}

// deletePSPRow deletes the PSP's row and scaffolding. A revision records the
// document the deletion decided on, in the same transaction.
func (s *Service) deletePSPRow(ctx context.Context, id billing.MerchantID, pspID uuid.UUID, key string, revision int64) error {
	return s.pool.MerchantTx(ctx, id, func(ctx context.Context, tx pgx.Tx) error {
		q := gen.New(tx)
		if _, err := q.LockPSPForDelete(ctx, gen.LockPSPForDeleteParams{MerchantID: id.UUID(), ID: pspID}); err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return ErrPSPNotFound
			}
			return err
		}
		rows, err := q.ListPSPsDeletable(ctx, gen.ListPSPsDeletableParams{MerchantID: id.UUID(), PspIds: []uuid.UUID{pspID}})
		if err != nil {
			return err
		}
		if len(rows) == 0 || !rows[0].Deletable {
			return ErrPSPNotDeletable
		}
		if err := q.DeletePSPSyncState(ctx, gen.DeletePSPSyncStateParams{MerchantID: id.UUID(), PspID: pspID}); err != nil {
			return err
		}
		if err := q.DeletePSPReadsForPSP(ctx, gen.DeletePSPReadsForPSPParams{MerchantID: id.UUID(), PspID: pspID}); err != nil {
			return err
		}
		if err := q.DeleteProviderSchedulesForPSP(ctx, gen.DeleteProviderSchedulesForPSPParams{MerchantID: id.UUID(), PspID: pspID}); err != nil {
			return err
		}
		if err := q.DeletePSPIncidents(ctx, gen.DeletePSPIncidentsParams{MerchantID: id.UUID(), PspID: pspID}); err != nil {
			return err
		}
		if err := q.DeletePSPCardVaults(ctx, gen.DeletePSPCardVaultsParams{MerchantID: id.UUID(), PspID: pspID}); err != nil {
			return mapDeletePSPFKConflict(err)
		}
		if _, err := q.DeletePSP(ctx, gen.DeletePSPParams{MerchantID: id.UUID(), ID: pspID}); err != nil {
			return mapDeletePSPFKConflict(err)
		}
		if revision == 0 {
			return nil
		}
		return q.InsertPSPDeletion(ctx, gen.InsertPSPDeletionParams{MerchantID: id.UUID(), PspID: pspID, Key: key, Revision: revision})
	})
}

func mapDeletePSPFKConflict(err error) error {
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) && (pgErr.Code == "23503" || pgErr.Code == "23001") {
		return ErrPSPNotDeletable
	}
	return err
}

// ownsPSPVaultDoc reports whether the Vault document at psps/<key> belongs to
// scope. Superseded rows or rows without a matching Vault revision do not own
// the key's Vault document and must never delete it.
func ownsPSPVaultDoc(scope PSPScope, psps map[string]merchantdocs.Doc[merchantdocs.PSP]) (merchantdocs.Doc[merchantdocs.PSP], bool) {
	if !scope.Declared || scope.Superseded || scope.Revision <= 0 {
		return merchantdocs.Doc[merchantdocs.PSP]{}, false
	}
	held, ok := psps[strings.ToLower(scope.Key)]
	if !ok || held.Revision != scope.Revision {
		return merchantdocs.Doc[merchantdocs.PSP]{}, false
	}
	return held, true
}

// resolvePSPUpdateDoc picks the Vault document and CAS revision for UpdatePSP.
// When a non-superseded PSP row has no Vault document yet (e.g. imported
// history or after a secret-store reset), unarchiving synthesizes its document
// at CAS 0 so restore can recreate it in Vault for credential entry.
func resolvePSPUpdateDoc(scope PSPScope, psps map[string]merchantdocs.Doc[merchantdocs.PSP], req billing.UpdatePSPParams, lookupCCBillSubaccounts func() ([]string, error)) (next merchantdocs.PSP, held merchantdocs.Doc[merchantdocs.PSP], cas int64, hasHeldDoc bool, err error) {
	key := strings.ToLower(scope.Key)
	doc, hasDoc := psps[key]
	if hasDoc && scope.Revision > 0 && doc.Revision == scope.Revision {
		cas = doc.Revision
		if req.ExpectedRevision != nil {
			cas = *req.ExpectedRevision
		}
		return clonePSP(doc.Value), doc, cas, true, nil
	}
	if scope.Superseded || req.Archived == nil || *req.Archived {
		return merchantdocs.PSP{}, merchantdocs.Doc[merchantdocs.PSP]{}, 0, false, ErrPSPNotFound
	}
	if hasDoc {
		return merchantdocs.PSP{}, merchantdocs.Doc[merchantdocs.PSP]{}, 0, false, ErrPSPKeyTaken
	}
	if !merchantdocs.KeyShape.MatchString(key) {
		return merchantdocs.PSP{}, merchantdocs.Doc[merchantdocs.PSP]{}, 0, false, ErrPSPNotFound
	}
	if req.ExpectedRevision != nil && *req.ExpectedRevision != 0 {
		return merchantdocs.PSP{}, merchantdocs.Doc[merchantdocs.PSP]{}, 0, false, ErrRevisionMismatch
	}
	synthesized := merchantdocs.PSP{
		Rail:             scope.Rail,
		Environment:      scope.Environment,
		AccountID:        scope.AccountID,
		Archived:         true,
		TakesNewPayments: false,
	}
	if normalizeProviderSecretType(scope.Rail) == string(models.RailCCBill) {
		var observed []string
		if lookupCCBillSubaccounts != nil {
			observed, err = lookupCCBillSubaccounts()
			if err != nil {
				return merchantdocs.PSP{}, merchantdocs.Doc[merchantdocs.PSP]{}, 0, false, err
			}
		}
		subaccounts := synthesizedCCBillSubaccounts(observed)
		synthesized.Settings = map[string]any{
			config.CCBillSubaccountsKey:       subaccounts,
			config.CCBillDefaultSubaccountKey: subaccounts[0],
		}
	}
	return synthesized, merchantdocs.Doc[merchantdocs.PSP]{}, 0, false, nil
}

func (s *Service) observedCCBillSubaccounts(ctx context.Context, id billing.MerchantID, pspID uuid.UUID) ([]string, error) {
	var subaccounts []string
	err := s.pool.MerchantTx(ctx, id, func(ctx context.Context, tx pgx.Tx) error {
		var err error
		subaccounts, err = gen.New(tx).ListSubscriptionCCBillSubaccsForPSP(ctx, gen.ListSubscriptionCCBillSubaccsForPSPParams{
			MerchantID: id.UUID(),
			PspID:      pspID,
		})
		return err
	})
	return subaccounts, err
}

func synthesizedCCBillSubaccounts(observed []string) []string {
	seen := map[string]struct{}{}
	for _, raw := range observed {
		s := strings.TrimSpace(raw)
		if s == "" || config.ValidateCCBillSubaccount(s) != nil {
			continue
		}
		seen[s] = struct{}{}
	}
	if len(seen) == 0 {
		return []string{"0000"}
	}
	return slices.Sorted(maps.Keys(seen))
}

// checkRestorePSP verifies every active-PSP uniqueness and safety invariant
// before restoring an archived PSP.
func (s *Service) checkRestorePSP(ctx context.Context, id billing.MerchantID, j joined, scope PSPScope, next merchantdocs.PSP) error {
	key := strings.ToLower(scope.Key)
	if err := validatePSPDocument(key, next, j.set); err != nil {
		return apperr.Invalidf("%v", err)
	}
	if err := s.validatePSPCustodian(ctx, id, next.Rail, next.Environment, next.Custodian); err != nil {
		return err
	}
	if err := s.refusePSPCustody(ctx, id, j.set.PSPs, key, next); err != nil {
		return err
	}
	if why, err := s.merchantEnvironmentRefusal(ctx, id, next.Rail, next.Environment); err != nil {
		return err
	} else if why != "" {
		return fmt.Errorf("%w: %s", ErrPSPEnvironmentRefused, why)
	}
	if err := refuseDuplicateDeclaredIdentity(j.set.PSPs, key, next); err != nil {
		return err
	}
	want := docIdentity(next)
	for _, other := range j.psps {
		if other.ID != scope.ID && !other.Archived &&
			normalizeProviderSecretType(other.Rail) == want.rail &&
			config.EnvironmentClass(other.Rail, other.Environment) == want.class &&
			strings.TrimSpace(other.AccountID) == want.account {
			return fmt.Errorf("PSP %s:%s: %w", next.Rail, next.AccountID, ErrPSPExists)
		}
	}
	if accountKey := AccountCredentialKey(next.Rail); accountKey != "" {
		if cred := strings.TrimSpace(next.Secrets[accountKey]); cred != "" {
			for otherKey, otherDoc := range j.set.PSPs {
				if strings.EqualFold(otherKey, key) || otherDoc.Value.Archived {
					continue
				}
				if normalizeProviderSecretType(otherDoc.Value.Rail) == want.rail &&
					otherDoc.Value.Environment == next.Environment &&
					strings.TrimSpace(otherDoc.Value.Secrets[accountKey]) == cred {
					return fmt.Errorf("PSP %s:%s: %w", next.Rail, next.AccountID, ErrPSPExists)
				}
			}
		}
	}
	if owner, found, err := s.ResolvePSPByIdentity(ctx, next.Rail, next.Environment, next.AccountID); err != nil {
		return err
	} else if found {
		row, ok, err := s.pspRowByID(ctx, id, owner.ID)
		if err != nil {
			return err
		}
		if owner.MerchantID != id || !ok || !strings.EqualFold(row.Key, scope.Key) {
			return fmt.Errorf("PSP %s:%s: %w", next.Rail, next.AccountID, ErrPSPExists)
		}
	}
	live := config.LiveEnvironment(next.Rail, next.Environment)
	q := gen.New(s.pool)
	if other, found, err := resolvePSPOwner(ctx, q, want.rail, !live, want.account); err != nil {
		return err
	} else if found {
		sameOrPaired, err := s.sameOrPairedMerchant(ctx, q, id.UUID(), other.MerchantID.UUID())
		if err != nil {
			return err
		}
		if !sameOrPaired {
			held, err := s.holdsOtherClass(ctx, other)
			if err != nil {
				return err
			}
			if held {
				return fmt.Errorf("PSP %s:%s: %w", next.Rail, next.AccountID, ErrPSPExists)
			}
		}
	}
	return nil
}

func (s *Service) putNewPSP(ctx context.Context, id billing.MerchantID, key string, doc merchantdocs.PSP) (merchantdocs.WriteResult, error) {
	var refusal error
	saved, err := s.config.PutNewPSP(ctx, id, key, doc, func() {
		refusal = s.pspWriteRefusal(id, key, doc)
	})
	if err != nil {
		return saved, err
	}
	return saved, refusal
}

func (s *Service) pspWriteRefusal(id billing.MerchantID, key string, next merchantdocs.PSP) error {
	// The rollback reloads configuration and clears the recorded reason.
	why := s.cache.getPSPRejection(id, merchantdocs.PSPDoc(key))
	switch why {
	case pspRejectOwnership:
		return fmt.Errorf("PSP %s:%s: %w", next.Rail, next.AccountID, ErrPSPExists)
	case pspRejectPlatformVaultMixedClass:
		return ErrPlatformVaultMixedClass
	case pspRejectPlatformVaultUnavailable:
		return ErrPlatformVaultUnavailable
	default:
		return nil
	}
}

// rollbackRejectedPSP restores the previously served document.
func (s *Service) rollbackRejectedPSP(ctx context.Context, id billing.MerchantID, pspID billing.PSPID, key string, previous merchantdocs.PSP, refusedRev int64) {
	rbCtx, finish, err := s.config.BeginEdit(ctx, struct {
		Rollback billing.PSPID
		Revision int64
	}{pspID, refusedRev})
	if err != nil {
		if s.Log != nil {
			s.Log.WarnContext(ctx, "merchants: failed to begin rollback for rejected PSP document write", "merchant_id", id.String(), "psp", key, "refused_revision", refusedRev, "err", err)
		}
		return
	}
	defer finish()
	if _, err := s.config.PutPSP(rbCtx, id, key, previous, refusedRev); err != nil && s.Log != nil {
		s.Log.WarnContext(ctx, "merchants: failed to roll back rejected PSP document write", "merchant_id", id.String(), "psp", key, "refused_revision", refusedRev, "err", err)
	}
}

// validateTreasuryUpdate checks an UpdatePSP Treasury value: only Solana PSPs
// accept a treasury, and it must be a valid Solana address. It returns the
// canonical address and whether it differs from current.
func validateTreasuryUpdate(key, rail, current string, treasury *string) (string, bool, error) {
	if treasury == nil {
		return current, false, nil
	}
	if rail != string(models.RailSolana) {
		return "", false, apperr.Invalidf("a %s PSP has no treasury", rail).WithParam("treasury")
	}
	next, err := pspAccount(key, rail, billing.PSPAccount{Treasury: *treasury})
	if err != nil {
		return "", false, err
	}
	return next, next != strings.TrimSpace(current), nil
}

// checkTreasuryMove refuses a Solana treasury change before mutating Vault
// when another merchant, another PSP label of this merchant, or a different
// Solana network on this merchant already owns the target address.
func (s *Service) checkTreasuryMove(ctx context.Context, id billing.MerchantID, psps map[string]merchantdocs.Doc[merchantdocs.PSP], key string, candidate merchantdocs.PSP) error {
	if err := refuseDuplicateDeclaredIdentity(psps, key, candidate); err != nil {
		return err
	}
	if owner, found, err := s.ResolvePSPByIdentity(ctx, candidate.Rail, candidate.Environment, candidate.AccountID); err != nil {
		return err
	} else if found {
		if owner.MerchantID != id {
			return fmt.Errorf("PSP %s:%s: %w", candidate.Rail, candidate.AccountID, ErrPSPExists)
		}
		row, ok, err := s.pspRowByID(ctx, id, owner.ID)
		if err != nil {
			return err
		}
		if !ok || !strings.EqualFold(row.Key, key) {
			return fmt.Errorf("PSP %s:%s: %w", candidate.Rail, candidate.AccountID, ErrPSPExists)
		}
		if row.Environment != candidate.Environment {
			return apperr.Invalidf("Solana account network is fixed at %s; cannot change it to %s", row.Environment, candidate.Environment).WithParam("treasury")
		}
		return nil
	}
	if err := s.AssertPSPUnowned(ctx, gen.New(s.pool), id.UUID(), candidate.Rail, candidate.Environment, candidate.AccountID); errors.Is(err, ErrPSPOwnedByAnotherMerchant) {
		return fmt.Errorf("PSP %s:%s: %w", candidate.Rail, candidate.AccountID, ErrPSPExists)
	} else if err != nil {
		return err
	}
	return nil
}

// refuseDuplicateDeclaredIdentity refuses changing key to an account identity
// that another PSP document of the same merchant already declares.
func refuseDuplicateDeclaredIdentity(psps map[string]merchantdocs.Doc[merchantdocs.PSP], key string, candidate merchantdocs.PSP) error {
	want := docIdentity(candidate)
	for otherKey, otherDoc := range psps {
		if !strings.EqualFold(otherKey, key) && docIdentity(otherDoc.Value) == want {
			return fmt.Errorf("PSP %s:%s: %w", candidate.Rail, candidate.AccountID, ErrPSPExists)
		}
	}
	return nil
}

// applyCredentials writes rotated credentials into p. A changed webhook
// signing secret or token demotes the outgoing one into p.WebhookSecretRing
// with a 24h expiry. revokeSecretID revokes one retiring entry early.
func (s *Service) applyCredentials(p *merchantdocs.PSP, credentials map[string]string, revokeSecretID string) (bool, error) {
	if p.Secrets == nil {
		p.Secrets = map[string]string{}
	}
	now := s.now()
	rotated := false
	key := webhookSecretKey(p.Rail)
	if key != "" {
		ring := resolveWebhookRing(*p, now)
		if nextVal, ok := credentials[key]; ok {
			nextVal = strings.TrimSpace(nextVal)
			if nextVal != "" {
				if ring == nil {
					ring = &secretset.Ring{}
				}
				curVal := ""
				if ring.Current != nil {
					curVal = strings.TrimSpace(ring.Current.Value)
				} else {
					curVal = strings.TrimSpace(p.Secrets[key])
				}
				switch {
				case curVal == "":
					if _, err := ring.Rotate(nextVal, now, 0); err != nil {
						return false, err
					}
				case curVal != nextVal:
					rotated = true
					if _, err := ring.Rotate(nextVal, now, webhookSecretOverlap); err != nil {
						return false, err
					}
				default:
					// Idempotent write with the same current secret keeps retiring entries intact.
					ring.Prune(now)
				}
			}
		} else if ring != nil {
			ring.Prune(now)
		}
		if revokeID := strings.TrimSpace(revokeSecretID); revokeID != "" {
			if ring != nil && ring.Current != nil && ring.Current.ID == revokeID {
				return false, apperr.Invalidf("cannot revoke the current webhook secret; rotate or clear it instead").WithParam("revoke_webhook_secret_id")
			}
			if ring == nil || !ring.Revoke(revokeID, now) {
				return false, apperr.New(http.StatusNotFound, billing.CodeResourceNotFound, "retiring webhook secret not found").WithParam("revoke_webhook_secret_id")
			}
		}
		if ring != nil && !ring.IsEmpty() {
			p.WebhookSecretRing = ring
		} else {
			p.WebhookSecretRing = nil
		}
	} else if strings.TrimSpace(revokeSecretID) != "" {
		return false, apperr.Invalidf("a %s PSP has no rotating webhook secret", p.Rail).WithParam("revoke_webhook_secret_id")
	}
	for k, v := range credentials {
		if trimmed := strings.TrimSpace(v); trimmed != "" {
			p.Secrets[k] = trimmed
		}
	}
	if len(p.Secrets) == 0 {
		p.Secrets = nil
	}
	return rotated, nil
}

// clearCredentials removes the named credential slots from p. Clearing the
// rail's primary webhook secret also clears the entire rotating webhook secret
// ring so a cleared webhook secret never keeps verifying through overlap.
// clearedAccount reports whether a required non-webhook account credential
// (security_key, secret_key, salt) was cleared.
func clearCredentials(p *merchantdocs.PSP, clearKeys []string) (clearedAccount, clearedValidation bool) {
	if len(clearKeys) == 0 {
		return false, false
	}
	webhookKey := webhookSecretKey(p.Rail)
	desc, hasDesc := rails.Lookup(models.Rail(p.Rail))
	for _, key := range clearKeys {
		delete(p.Secrets, key)
		if webhookKey != "" && key == webhookKey {
			p.WebhookSecretRing = nil
			p.RetiringWebhookSecrets = nil
		}
		if spec, ok := rails.CredentialKeyFor(models.Rail(p.Rail), key); ok && spec.Required && key != webhookKey {
			clearedAccount = true
		}
		if hasDesc && slices.Contains(desc.ValidationCredentialKeys, key) {
			clearedValidation = true
		}
	}
	if len(p.Secrets) == 0 {
		p.Secrets = nil
	}
	if len(p.Settings) == 0 {
		p.Settings = nil
	}
	return clearedAccount, clearedValidation
}

// missingPaymentCredentials returns the required payment credential or account
// slots absent from p that are needed to take new payments on its rail
// (security_key on NMI, secret_key on Stripe, salt on CCBill, treasury on
// Solana). Webhook signing secrets are excluded so async webhook setup never
// blocks direct payments.
func missingPaymentCredentials(p merchantdocs.PSP) []string {
	r := models.Rail(normalizeProviderSecretType(p.Rail))
	if r == models.RailSolana {
		if strings.TrimSpace(p.AccountID) == "" {
			return []string{"treasury"}
		}
		return nil
	}
	if r == models.RailCCBill {
		_, defaultSubacc, err := config.CCBillSubaccounts(p.Settings)
		if err != nil || defaultSubacc == "" {
			return []string{"subaccounts"}
		}
		if strings.TrimSpace(p.Secrets[rails.CCBillSubaccountSaltKey(defaultSubacc)]) == "" {
			return []string{"salt"}
		}
		return nil
	}
	d, ok := rails.Lookup(r)
	if !ok {
		return nil
	}
	var missing []string
	for _, k := range d.CredentialKeys {
		if !k.MerchantWritable || !k.Required {
			continue
		}
		if d.WebhookSecretKey != "" && k.Name == d.WebhookSecretKey {
			continue
		}
		if strings.TrimSpace(p.Secrets[k.Name]) == "" {
			missing = append(missing, k.Name)
		}
	}
	return missing
}

// validateTakesNewPayments refuses turning takes_new_payments ON while the PSP
// is archived, clearing a required account credential, or missing a required
// payment credential/account field for its rail.
func validateTakesNewPayments(p merchantdocs.PSP, clearedAccount bool, takesNewPayments *bool) error {
	if takesNewPayments == nil || !*takesNewPayments {
		return nil
	}
	if p.Archived {
		return apperr.Invalidf("takes_new_payments cannot be enabled on an archived PSP").WithParam("takes_new_payments")
	}
	if clearedAccount {
		return apperr.Invalidf("takes_new_payments cannot be enabled while clearing a required account credential").WithParam("takes_new_payments")
	}
	if missing := missingPaymentCredentials(p); len(missing) > 0 {
		return apperr.Invalidf("takes_new_payments requires %s to be configured", strings.Join(missing, ", ")).WithParam("takes_new_payments")
	}
	return nil
}

// afterWrite records what a write proved, wakes catch-up when an archived PSP
// is unarchived, and answers the PSP as written. Managed webhook endpoint
// unbinding runs synchronously before followStripeWebhooks fires (in
// RecordConfigWrite for secret rotations and in SyncConfig when the secret is
// cleared); rotatedWebhook remains a fallback when no recorder is wired.
func (s *Service) savedPSP(ctx context.Context, id billing.MerchantID, scope PSPScope, next merchantdocs.PSP, saved merchantdocs.WriteResult, probed, rotatedWebhook, clearedValidation, restored bool) billing.PSP {
	scope.applyDocument(merchantdocs.Doc[merchantdocs.PSP]{Value: next, Revision: saved.Revision})
	if saved.Status == billing.ConfigurationApplied {
		psp, err := s.afterWrite(ctx, id, scope.ID, saved, probed, rotatedWebhook, clearedValidation, restored)
		if err == nil {
			psp.ApplicationStatus = saved.Status
			return psp
		}
		s.Log.WarnContext(ctx, "merchant config: enriching saved PSP failed", "merchant_id", id.String(), "psp", scope.Key, "err", err)
	}
	psp := pspView(scope, 0, s.now())
	psp.ApplicationStatus = saved.Status
	return psp
}

func (s *Service) afterWrite(ctx context.Context, id billing.MerchantID, pspID uuid.UUID, saved merchantdocs.WriteResult, probed, rotatedWebhook, clearedValidation, restored bool) (billing.PSP, error) {
	j, err := s.join(ctx, id, saved.Set)
	if err != nil {
		return billing.PSP{}, err
	}
	scope, ok := j.byID(pspID)
	if !ok || scope.Revision != saved.Revision {
		return billing.PSP{}, ErrPSPNotFound
	}
	if probed || clearedValidation || (rotatedWebhook && scope.WebhookEndpointID != "") {
		if err := s.database.RunInMerchantConn(merchant.WithID(ctx, id), func(ctx context.Context) error {
			q := s.database.Gen(ctx)
			if probed {
				now := s.now()
				if err := q.SetPSPCredentialsValidated(ctx, gen.SetPSPCredentialsValidatedParams{MerchantID: id.UUID(), ID: scope.ID, ValidatedAt: &now}); err != nil {
					return err
				}
				scope.ValidatedAt = &now
			} else if clearedValidation {
				if err := q.SetPSPCredentialsValidated(ctx, gen.SetPSPCredentialsValidatedParams{MerchantID: id.UUID(), ID: scope.ID}); err != nil {
					return err
				}
				scope.ValidatedAt = nil
			}
			if rotatedWebhook && scope.WebhookEndpointID != "" {
				scope.WebhookEndpointID = ""
				if err := q.SetPSPWebhookEndpoint(ctx, gen.SetPSPWebhookEndpointParams{MerchantID: id.UUID(), ID: scope.ID}); err != nil {
					return err
				}
			}
			return nil
		}); err != nil {
			return billing.PSP{}, err
		}
		s.InvalidateCache(id)
	}
	if restored && s.jobs != nil && s.jobs.RiverProducerBound() {
		if err := s.enqueueRestoreCatchUp(ctx, id, scope); err != nil && s.Log != nil {
			s.Log.WarnContext(ctx, "merchants: enqueue catch-up after PSP unarchive failed; scheduled catch-up will recover",
				"merchant_id", id.String(), "psp_id", scope.ID, "err", err)
		}
	}
	return s.pspWithObligations(ctx, id, j, scope)
}

// enqueueRestoreCatchUp queues catch-up, due reads, transaction sync, and any
// incomplete history backfill for a newly unarchived PSP.
func (s *Service) enqueueRestoreCatchUp(ctx context.Context, id billing.MerchantID, scope PSPScope) error {
	return s.jobs.MerchantTx(merchant.WithID(ctx, id), func(ctx context.Context, tx pgx.Tx) error {
		txdb := s.jobs.NewWithPgxTx(tx)
		q := txdb.Gen(ctx)
		if _, err := txdb.InsertRiverJobTx(ctx, tx, jobargs.PSPCatchUpArgs{MerchantID: id.UUID(), PSPID: scope.ID}, nil); err != nil && !errors.Is(err, db.ErrNoRiverProducer) {
			return err
		}
		if dueAt, err := q.NextPSPReadDue(ctx, gen.NextPSPReadDueParams{MerchantID: id.UUID(), PspID: scope.ID}); err == nil && !dueAt.After(s.now()) {
			if err := jobargs.WakePSPReads(ctx, q, id.UUID(), scope.ID); err != nil && !errors.Is(err, db.ErrNoRiverProducer) {
				return err
			}
		} else if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
		switch models.Rail(scope.Rail) {
		case models.RailNMI:
			if _, err := txdb.InsertRiverJobTx(ctx, tx, jobargs.PSPTransactionsArgs{MerchantID: id.UUID(), PSPID: scope.ID}, nil); err != nil && !errors.Is(err, db.ErrNoRiverProducer) {
				return err
			}
			incomplete, err := jobargs.IncompleteHistoryMark(ctx, q, id.UUID(), scope.ID)
			if err != nil {
				return err
			}
			if incomplete {
				if _, err := txdb.InsertRiverJobTx(ctx, tx, jobargs.PSPHistoryArgs{MerchantID: id.UUID(), PSPID: scope.ID}, nil); err != nil && !errors.Is(err, db.ErrNoRiverProducer) {
					return err
				}
			}
			incompleteVault, err := jobargs.IncompleteVaultHydration(ctx, q, id.UUID(), scope.ID)
			if err != nil {
				return err
			}
			if incompleteVault {
				if _, err := txdb.InsertRiverJobTx(ctx, tx, jobargs.PSPVaultHydrationArgs{MerchantID: id.UUID(), PSPID: scope.ID}, nil); err != nil && !errors.Is(err, db.ErrNoRiverProducer) {
					return err
				}
			}
			incompleteResidual, err := jobargs.IncompleteResidualSweep(ctx, q, id.UUID(), scope.ID)
			if err != nil {
				return err
			}
			if incompleteResidual {
				if _, err := txdb.InsertRiverJobTx(ctx, tx, jobargs.PSPResidualSweepArgs{MerchantID: id.UUID(), PSPID: scope.ID}, nil); err != nil && !errors.Is(err, db.ErrNoRiverProducer) {
					return err
				}
			}
		case models.RailCCBill:
			incomplete, err := jobargs.IncompleteHistoryMark(ctx, q, id.UUID(), scope.ID)
			if err != nil {
				return err
			}
			if incomplete {
				if _, err := txdb.InsertRiverJobTx(ctx, tx, jobargs.CCBillHistoryArgs{MerchantID: id.UUID(), PSPID: scope.ID}, nil); err != nil && !errors.Is(err, db.ErrNoRiverProducer) {
					return err
				}
			}
		}
		return nil
	})
}

// pspRowByID reads one PSP identity row.
func (s *Service) pspRowByID(ctx context.Context, id billing.MerchantID, pspID uuid.UUID) (gen.BillingPsp, bool, error) {
	var row gen.BillingPsp
	err := s.database.RunInMerchantConn(merchant.WithID(ctx, id), func(ctx context.Context) error {
		var err error
		row, err = s.database.Gen(ctx).GetPSP(ctx, gen.GetPSPParams{MerchantID: id.UUID(), ID: pspID})
		return err
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return gen.BillingPsp{}, false, nil
	}
	return row, err == nil, err
}

func (s *Service) pspByKey(ctx context.Context, id billing.MerchantID, key string) (billing.PSP, error) {
	scope, j, err := s.pspScopeByKeyAny(ctx, id, key)
	if err != nil {
		return billing.PSP{}, err
	}
	return s.pspWithObligations(ctx, id, j, scope)
}

// pspScopeByKeyAny is the PSP its document's key currently names, archived or
// not.
func (s *Service) pspScopeByKeyAny(ctx context.Context, id billing.MerchantID, key string) (PSPScope, joined, error) {
	j, err := s.load(ctx, id)
	if err != nil {
		return PSPScope{}, joined{}, err
	}
	held, ok := j.set.PSPs[strings.ToLower(key)]
	if !ok {
		return PSPScope{}, joined{}, ErrPSPNotFound
	}
	for _, p := range j.psps {
		if strings.EqualFold(p.Key, key) && p.Revision == held.Revision && p.Revision != 0 {
			return p, j, nil
		}
	}
	return PSPScope{}, joined{}, ErrPSPNotFound
}

// MerchantDocumentRefused refuses an edit of the merchant document while its
// newest revision is refused: only a configuration update naming that
// revision replaces it, never an edit that merges into the served one.
// metadata.refused_revision is it.
func MerchantDocumentRefused(revision int64) error {
	return apperr.New(http.StatusConflict, billing.CodeRevisionMismatch, fmt.Sprintf("the merchant document's revision %d failed its checks and is not served; a configuration update naming expected_revision %d replaces it", revision, revision)).
		WithMetadata(map[string]any{"refused_revision": revision})
}

// RevisionMismatch refuses an edit naming a revision obj moved past;
// metadata.revision is the current one.
func RevisionMismatch(obj string, expected, current int64) error {
	return apperr.New(http.StatusConflict, billing.CodeRevisionMismatch, fmt.Sprintf("%s is at revision %d, not %d: it changed since it was read", obj, current, expected)).
		WithMetadata(map[string]any{"revision": current})
}

func clonePSP(p merchantdocs.PSP) merchantdocs.PSP {
	p.Settings = maps.Clone(p.Settings)
	p.Secrets = maps.Clone(p.Secrets)
	p.RetiringWebhookSecrets = slices.Clone(p.RetiringWebhookSecrets)
	p.WebhookSecretRing = p.WebhookSecretRing.Clone()
	return p
}

// normalizeClearCredentials canonicalizes credential slot names requested to be
// cleared against the rail's registry, refusing unknown and operator-only slots.
func normalizeClearCredentials(rail string, in []string) ([]string, error) {
	if len(in) == 0 {
		return nil, nil
	}
	seen := make(map[string]struct{}, len(in))
	out := make([]string, 0, len(in))
	for _, key := range in {
		if rail == string(models.RailCCBill) && strings.EqualFold(strings.TrimSpace(key), "salt") {
			return nil, apperr.Invalidf("CCBill subaccount salts are managed under subaccounts, not clear_credentials").WithParam("clear_credentials")
		}
		normalized, err := NormalizePSPSecretKey(rail, key)
		if err != nil {
			var ae *apperr.Error
			if errors.As(err, &ae) {
				return nil, ae.WithParam("clear_credentials")
			}
			return nil, apperr.Invalidf("%v", err).WithParam("clear_credentials")
		}
		if rail == string(models.RailCCBill) && (normalized == "salt" || func() bool { _, ok := rails.ParseCCBillSubaccountSaltKey(normalized); return ok }()) {
			return nil, apperr.Invalidf("CCBill subaccount salts are managed under subaccounts, not clear_credentials").WithParam("clear_credentials")
		}
		if k, ok := rails.CredentialKeyFor(models.Rail(rail), normalized); !ok || !k.MerchantWritable {
			return nil, apperr.Invalidf("credential %q is managed by the operator, not over the API", normalized).WithParam("clear_credentials")
		}
		if _, dup := seen[normalized]; dup {
			continue
		}
		seen[normalized] = struct{}{}
		out = append(out, normalized)
	}
	return out, nil
}

// normalizeCredentials canonicalizes supplied credential keys against the
// rail's registry, refusing operator-only slots and malformed values.
func (s *Service) normalizeCredentials(ctx context.Context, rail string, in map[string]string) (map[string]string, error) {
	out := make(map[string]string, len(in))
	for key, value := range in {
		if rail == string(models.RailCCBill) && strings.EqualFold(strings.TrimSpace(key), "salt") {
			return nil, apperr.Invalidf("CCBill subaccount salts are managed under subaccounts, not credentials").WithParam("credentials")
		}
		normalized, err := NormalizePSPSecretKey(rail, key)
		if err != nil {
			return nil, err
		}
		if rail == string(models.RailCCBill) && (normalized == "salt" || func() bool { _, ok := rails.ParseCCBillSubaccountSaltKey(normalized); return ok }()) {
			return nil, apperr.Invalidf("CCBill subaccount salts are managed under subaccounts, not credentials").WithParam("credentials")
		}
		if k, ok := rails.CredentialKeyFor(models.Rail(rail), normalized); !ok || !k.MerchantWritable {
			return nil, apperr.Invalidf("credential %q is set by the operator, not over the API", normalized).WithParam("credentials")
		}
		value = strings.TrimSpace(value)
		if err := validateCredentialValue(rail, normalized, value); err != nil {
			return nil, apperr.Invalidf("credential %q: %v", normalized, err).WithParam("credentials")
		}
		out[normalized] = value
	}
	return out, nil
}

// applyCCBillSubaccounts validates and applies CCBill subaccounts and their
// optional per-subaccount salts onto doc. Returns defaultSaltCleared=true when
// an update cleared the default subaccount's salt or switched the default to a
// subaccount without a configured salt.
func applyCCBillSubaccounts(doc *merchantdocs.PSP, params []billing.CCBillSubaccountParams, isCreate bool) (bool, error) {
	if doc.Rail != string(models.RailCCBill) {
		if len(params) > 0 {
			return false, apperr.Invalidf("a %s PSP has no subaccounts", doc.Rail).WithParam("subaccounts")
		}
		return false, nil
	}
	if !isCreate && params == nil {
		return false, nil
	}
	if len(params) == 0 {
		return false, apperr.Invalidf("subaccounts is required (at least one CCBill subaccount)").WithParam("subaccounts")
	}
	_, prevDefault, _ := config.CCBillSubaccounts(doc.Settings)
	prevDefaultHadSalt := prevDefault != "" && strings.TrimSpace(doc.Secrets[rails.CCBillSubaccountSaltKey(prevDefault)]) != ""

	seen := make(map[string]struct{}, len(params))
	subaccounts := make([]string, 0, len(params))
	var defaultSubacc string
	defaultCount := 0
	for _, item := range params {
		subacc := strings.TrimSpace(item.Subaccount)
		if err := config.ValidateCCBillSubaccount(subacc); err != nil {
			return false, apperr.Invalidf("%v", err).WithParam("subaccounts")
		}
		if _, dup := seen[subacc]; dup {
			return false, apperr.Invalidf("duplicate CCBill subaccount %q", subacc).WithParam("subaccounts")
		}
		seen[subacc] = struct{}{}
		if item.Salt != nil && item.ClearSalt {
			return false, apperr.Invalidf("subaccount %q salt cannot be both set and cleared", subacc).WithParam("subaccounts")
		}
		if item.Salt != nil && strings.TrimSpace(*item.Salt) == "" {
			return false, apperr.Invalidf("subaccount %q salt cannot be empty; use clear_salt to remove it", subacc).WithParam("subaccounts")
		}
		subaccounts = append(subaccounts, subacc)
		if item.Default {
			defaultCount++
			defaultSubacc = subacc
		}
	}
	switch {
	case defaultCount > 1:
		return false, apperr.Invalidf("at most one CCBill subaccount may be marked default").WithParam("subaccounts")
	case defaultCount == 0:
		if len(subaccounts) == 1 {
			defaultSubacc = subaccounts[0]
		} else {
			return false, apperr.Invalidf("exactly one CCBill subaccount must be marked default").WithParam("subaccounts")
		}
	}

	if doc.Settings == nil {
		doc.Settings = map[string]any{}
	}
	doc.Settings[config.CCBillSubaccountsKey] = subaccounts
	doc.Settings[config.CCBillDefaultSubaccountKey] = defaultSubacc

	if doc.Secrets == nil {
		doc.Secrets = map[string]string{}
	}
	// Prune salts for removed subaccounts.
	for k := range doc.Secrets {
		if oldSub, ok := rails.ParseCCBillSubaccountSaltKey(k); ok {
			if _, kept := seen[oldSub]; !kept {
				delete(doc.Secrets, k)
			}
		}
	}
	explicitlyClearedDefault := false
	for _, item := range params {
		subacc := strings.TrimSpace(item.Subaccount)
		saltKey := rails.CCBillSubaccountSaltKey(subacc)
		switch {
		case item.ClearSalt:
			delete(doc.Secrets, saltKey)
			if subacc == defaultSubacc {
				explicitlyClearedDefault = true
			}
		case item.Salt != nil:
			doc.Secrets[saltKey] = strings.TrimSpace(*item.Salt)
		}
	}
	if len(doc.Secrets) == 0 {
		doc.Secrets = nil
	}
	nextDefaultHasSalt := strings.TrimSpace(doc.Secrets[rails.CCBillSubaccountSaltKey(defaultSubacc)]) != ""
	defaultSaltCleared := !nextDefaultHasSalt && (explicitlyClearedDefault || prevDefaultHadSalt)
	return defaultSaltCleared, nil
}

// claimNeedsProof lists rails whose inbound events route by account id.
func claimNeedsProof(rail string) bool {
	d, ok := rails.Lookup(models.Rail(rail))
	return ok && d.ClaimNeedsProof
}

// apiSettings are the public settings an API create or update names; on an
// update an empty string removes a string setting.
func apiSettings(tokenizationKey, publishableKey *string) map[string]any {
	out := map[string]any{}
	for key, value := range map[string]*string{"tokenization_key": tokenizationKey, "publishable_key": publishableKey} {
		if value != nil {
			out[key] = strings.TrimSpace(*value)
		}
	}
	return out
}

// named is a create's field: nil when it is empty.
func named(value string) *string {
	if strings.TrimSpace(value) == "" {
		return nil
	}
	return &value
}

// validatePSPSettings accepts the rail's API fields only, and never a
// credential stored as one.
func validatePSPSettings(rail string, settings map[string]any, credentials map[string]string) error {
	allowed := pspSettingKeys(rail)
	for key, raw := range settings {
		if !slices.Contains(allowed, key) {
			return apperr.Invalidf("a %s PSP has no %s", rail, key).WithParam(key)
		}
		if raw == nil {
			continue
		}
		value, ok := raw.(string)
		if !ok {
			return apperr.Invalidf("%s must be a string", key).WithParam(key)
		}
		if key == "publishable_key" && value != "" && !strings.HasPrefix(value, "pk_") {
			return apperr.Invalidf("publishable_key must be a Stripe pk_ key").WithParam(key)
		}
		for _, secret := range credentials {
			if value != "" && value == secret {
				return apperr.Invalidf("a credential cannot be stored as %s", key).WithParam(key)
			}
		}
	}
	return nil
}

// mergeSettings overlays a write's settings on the stored ones; a null or
// empty string removes the key.
func mergeSettings(stored map[string]any, write map[string]any) map[string]any {
	out := make(map[string]any, len(stored)+len(write))
	maps.Copy(out, stored)
	for key, value := range write {
		if text, ok := value.(string); value == nil || (ok && strings.TrimSpace(text) == "") {
			delete(out, key)
			continue
		}
		out[key] = value
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

func (s *Service) pspWithObligations(ctx context.Context, id billing.MerchantID, j joined, scope PSPScope) (billing.PSP, error) {
	page, err := s.pspPage(ctx, id, j, billing.ListPage[PSPScope]{Items: []PSPScope{scope}})
	if err != nil {
		return billing.PSP{}, err
	}
	return page.Items[0], nil
}

func (s *Service) pspReadStats(ctx context.Context, id billing.MerchantID, pspIDs []uuid.UUID) (map[uuid.UUID]int64, map[uuid.UUID]bool, error) {
	obligations := make(map[uuid.UUID]int64, len(pspIDs))
	deletable := make(map[uuid.UUID]bool, len(pspIDs))
	if len(pspIDs) == 0 {
		return obligations, deletable, nil
	}
	err := s.pool.MerchantTx(ctx, id, func(ctx context.Context, tx pgx.Tx) error {
		q := gen.New(tx)
		obsRows, err := q.CountPSPOpenObligations(ctx, gen.CountPSPOpenObligationsParams{MerchantID: id.UUID(), PspIds: pspIDs})
		if err != nil {
			return err
		}
		for _, row := range obsRows {
			obligations[row.PspID] = row.OpenObligations
		}
		delRows, err := q.ListPSPsDeletable(ctx, gen.ListPSPsDeletableParams{MerchantID: id.UUID(), PspIds: pspIDs})
		if err != nil {
			return err
		}
		for _, row := range delRows {
			deletable[row.PspID] = row.Deletable
		}
		return nil
	})
	return obligations, deletable, err
}

func (s *Service) pspDeletable(ctx context.Context, id billing.MerchantID, pspID uuid.UUID) (bool, error) {
	var out bool
	err := s.pool.MerchantTx(ctx, id, func(ctx context.Context, tx pgx.Tx) error {
		rows, err := gen.New(tx).ListPSPsDeletable(ctx, gen.ListPSPsDeletableParams{MerchantID: id.UUID(), PspIds: []uuid.UUID{pspID}})
		if err != nil {
			return err
		}
		if len(rows) > 0 {
			out = rows[0].Deletable
		}
		return nil
	})
	return out, err
}

// pspView is the API view of a PSP: credential slots by state, never by value,
// except for CCBill inbound webhook URL tokens in WebhookSecretRing.
func pspView(scope PSPScope, openObligations int64, now time.Time) billing.PSP {
	configured := map[string]struct{}{}
	for _, key := range pspCredentialKeys(scope.Rail) {
		if scope.HasSecret(key) {
			configured[key] = struct{}{}
		}
	}
	validatedAt := scope.ValidatedAt
	if !pspValidationCredentialsConfigured(scope.Rail, configured) {
		validatedAt = nil
	}
	credentials := make(map[string]billing.PSPCredential)
	for _, key := range pspCredentialKeys(scope.Rail) {
		_, ok := configured[key]
		spec, _ := rails.CredentialKeyFor(models.Rail(scope.Rail), key)
		credential := billing.PSPCredential{Configured: ok, Required: spec.Required}
		if ok {
			credential.ValidatedAt = credentialValidatedAt(scope.Rail, key, validatedAt)
		}
		credentials[key] = credential
	}
	var webhookRing *billing.SecretRing
	if models.Rail(scope.Rail) == models.RailCCBill {
		var summary billing.SecretRing
		if ring := scope.WebhookRing(); ring != nil {
			summary = ring.SummaryWithValues(now)
		}
		if summary.Current == nil {
			if tok := scope.Secret("webhook_token"); tok != "" {
				createdAt := scope.UpdatedAt
				if createdAt.IsZero() {
					createdAt = scope.CreatedAt
				}
				summary.Current = &billing.SecretEntry{
					ID:        secretset.DeterministicEntryID(scope.Rail+":"+scope.AccountID+":current", tok),
					Value:     tok,
					Hint:      secretset.MaskHint(tok),
					CreatedAt: createdAt.UTC(),
				}
			}
		}
		if summary.Current != nil || len(summary.Retiring) > 0 {
			webhookRing = &summary
		}
	} else if ring := scope.WebhookRing(); ring != nil {
		summary := ring.Summary(now)
		if summary.Current != nil || len(summary.Retiring) > 0 {
			webhookRing = &summary
		}
	}
	return billing.PSP{
		ID:                billing.PSPID(scope.ID),
		Key:               scope.Key,
		Rail:              billing.Rail(scope.Rail),
		Environment:       billing.Environment(scope.Environment),
		Archived:          scope.Archived,
		TakesNewPayments:  scope.TakesNewPayments,
		OpenObligations:   openObligations,
		PSPFields:         pspFields(scope),
		Credentials:       credentials,
		WebhookSecretRing: webhookRing,
		Revision:          scope.Revision,
		CreatedAt:         scope.CreatedAt,
		UpdatedAt:         scope.UpdatedAt,
	}
}

// pspFields are the PSP's own fields as the API spells them.
func pspFields(scope PSPScope) billing.PSPFields {
	text := func(key string) string {
		value, _ := scope.Settings[key].(string)
		return value
	}
	account := rails.AccountParts(models.Rail(scope.Rail), scope.AccountID)
	fields := billing.PSPFields{
		PSPAccount: billing.PSPAccount{GatewayID: account["gateway_id"], AccountID: account["account_id"],
			ClientAccnum: account["client_accnum"], Treasury: account["treasury"]},
		CardVault: scope.Custodian, TokenizationKey: text("tokenization_key"), TokenizationURL: text("tokenization_url"),
		PublishableKey: text("publishable_key"),
	}
	if scope.Rail == string(models.RailCCBill) {
		if subaccounts, defaultSubacc, err := config.CCBillSubaccounts(scope.Settings); err == nil {
			out := make([]billing.CCBillSubaccount, 0, len(subaccounts))
			for _, subacc := range subaccounts {
				out = append(out, billing.CCBillSubaccount{
					Subaccount:     subacc,
					Default:        subacc == defaultSubacc,
					SaltConfigured: scope.HasSecret(rails.CCBillSubaccountSaltKey(subacc)),
				})
			}
			fields.Subaccounts = out
		}
	}
	return fields
}

// pspValidationCredentialsConfigured reports whether the credentials the
// provider check reads are all present.
func pspValidationCredentialsConfigured(rail string, configured map[string]struct{}) bool {
	d, ok := rails.Lookup(models.Rail(rail))
	if !ok || len(d.ValidationCredentialKeys) == 0 {
		return false
	}
	for _, key := range d.ValidationCredentialKeys {
		if _, ok := configured[key]; !ok {
			return false
		}
	}
	return true
}

// supportedRail is registry-backed: the rail takes PSPs.
func supportedRail(rail string) bool {
	return rails.SupportsPSPs(models.Rail(rail))
}

// pspCredentialKeys returns the MERCHANT-visible credential slots
// (registry-backed). Operator-only secrets (solana private_key) are
// deliberately absent from the merchant credential view.
func pspCredentialKeys(rail string) []string {
	return rails.MerchantCredentialKeyNames(models.Rail(rail))
}

func credentialValidatedAt(rail, key string, validatedAt *time.Time) *time.Time {
	if validatedAt == nil {
		return nil
	}
	d, ok := rails.Lookup(models.Rail(rail))
	if !ok || !slices.Contains(d.ValidationCredentialKeys, key) {
		return nil
	}
	return validatedAt
}
