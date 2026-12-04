package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"reflect"
	"slices"
	"time"

	vaultapi "github.com/hashicorp/vault/api"

	"github.com/jackc/pgx/v5"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/custodians"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/destructive"
	"github.com/open-rails/openrails/internal/identity"
	"github.com/open-rails/openrails/internal/incidents"
	"github.com/open-rails/openrails/internal/logx"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/merchantdocs"
	"github.com/open-rails/openrails/internal/merchants"
	"github.com/open-rails/openrails/internal/modules/merchantconfig"
	"github.com/open-rails/openrails/internal/modules/messages"
	"github.com/open-rails/openrails/internal/notificationinbox"
	"github.com/open-rails/openrails/internal/retry"
	"github.com/open-rails/openrails/internal/vaultconn"
)

// wireMerchantConfig opens Vault, builds every merchant's configuration (in
// Vault when a KV mount is named, else from files) and the merchants service
// over it, and binds the settings reader every database handle reads through.
// Login and loads run later: nothing here waits on Vault.
func (r *Runtime) wireMerchantConfig(ctx context.Context, borrowed *vaultapi.Client, custodianTransports custodians.Transports) error {
	conn, err := vaultconn.Open(ctx, r.Log, r.Config, borrowed)
	if err != nil {
		return err
	}
	r.Vault = conn
	var source merchantdocs.Source = merchantdocs.NewFileSource()
	if conn.KV != nil {
		if source, err = merchantdocs.NewVaultSource(r.Log, conn.KV, r.Config.Vault.ScopePrefix); err != nil {
			// vault.scope_prefix is malformed, so Vault is unusable
			// (vaultconn.Open): the default prefix is never read.
			source, _ = merchantdocs.NewVaultSource(r.Log, conn.KV, "")
		}
	}
	cache := merchantdocs.NewCache(r.Log, source)
	r.MerchantConfig = cache
	svc, err := merchants.NewService(r.Log, r.DB.DataPool(), cache, r.Config)
	if err != nil {
		return err
	}
	svc.WithPlatformVaultStore(conn.PlatformKV)
	svc.WithCustodianTransports(custodianTransports)
	// The merchant purge answers to the merchant's destructive arming, which
	// holds a mass cancellation, and queues its Vault cleanup with itself.
	svc.WithDestructivePolicy(destructive.New(r.DB)).WithJobs(r.DB)
	svc.WithClock(r.Clock).WithRails(r.Rails).WithCustodians(r.Custodians)
	cache.SetSync(func(ctx context.Context, id billing.MerchantID, previous, loaded merchantdocs.Set) (merchantdocs.Set, error) {
		set, err := r.syncMerchantConfig(ctx, id, previous, loaded)
		if err == nil {
			set = checkMessages(previous, set)
			r.followPSPPosture(id, previous, set)
			r.followPaymentDomain(id, previous, set)
			r.followStripeWebhooks(id, previous, set)
			r.recordRefusedDocuments(ctx, id, previous, set)
			r.followNoticeCircuits(ctx, id, set)
			r.followNotifierContacts(ctx, id, previous, set)
			if err := svc.RecordConfigLoad(ctx, id, previous, set); err != nil && ctx.Err() == nil {
				r.Log.WarnContext(ctx, "merchant config: recording what the load changed failed; a later load records it", logx.Err(err), "merchant_id", id.String())
			}
		}
		return set, err
	})
	cache.SetRecord(svc.RecordConfigWrite)
	cache.SetAnnounce(merchantdocs.Announcer(r.DB))
	r.DB.SetMerchantConfig(svc)
	r.ArmMerchantsService(svc)
	r.ArmSolanaRecurringServices(conn.SolanaTransit)
	return nil
}

// EnsureMerchantsService readies merchant configuration for a one-off tool
// that needs it now. With Vault holding it, it waits (bounded by ctx, else
// 30s) for Vault login and the credential fingerprint key, and starts the
// listener that reloads a merchant another replica edited. In a serving
// process (ServeMerchantsService) it never waits: the background readies it.
func (r *Runtime) EnsureMerchantsService(ctx context.Context) error {
	if r == nil || r.Merchants == nil || r.MerchantConfig == nil {
		return errors.New("initialize merchant services: merchant configuration is not wired")
	}
	r.configMu.Lock()
	defer r.configMu.Unlock()
	if r.configReady || r.configServing {
		return nil
	}
	if err := r.readyMerchantConfig(ctx); err != nil {
		return err
	}
	r.configReady = true
	return nil
}

// ServeMerchantsService is EnsureMerchantsService for a serving process:
// Vault unreachable never fails it. Merchant configuration then answers
// unavailable, the refusal is reported (Refusals), and a background task
// retries with capped backoff until Vault answers.
func (r *Runtime) ServeMerchantsService(ctx context.Context) error {
	if r == nil || r.Merchants == nil || r.MerchantConfig == nil {
		return errors.New("initialize merchant services: merchant configuration is not wired")
	}
	r.configMu.Lock()
	defer r.configMu.Unlock()
	if r.configReady || r.configServing {
		return nil
	}
	wait, cancel := context.WithTimeout(ctx, serveAwait)
	err := r.readyMerchantConfig(wait)
	cancel()
	if err == nil {
		r.configReady = true
		return nil
	}
	r.configServing = true
	const subject = "vault.merchant_configuration"
	r.MerchantConfig.Hold(err)
	r.Refuse(subject, fmt.Errorf("%w; merchant configuration answers unavailable until Vault answers", err))
	r.Go("merchant configuration", func(ctx context.Context) {
		if retry.Forever(ctx, func(ctx context.Context) error {
			if err := r.Vault.State(); err != nil {
				return err
			}
			return r.readyMerchantConfig(ctx)
		}, nil) != nil {
			return
		}
		r.configMu.Lock()
		r.configReady = true
		r.configMu.Unlock()
		r.MerchantConfig.Release()
		r.Unrefuse(subject)
	})
	return nil
}

// readyMerchantConfig arms the Vault-held configuration: the fingerprint key
// for the admission gate and duplicate detection, and the edit listener.
// Nothing to do for a file.
func (r *Runtime) readyMerchantConfig(ctx context.Context) error {
	vault, ok := r.MerchantConfig.Source().(*merchantdocs.VaultSource)
	if !ok {
		return nil
	}
	if _, ok := ctx.Deadline(); !ok {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, awaitTimeout)
		defer cancel()
	}
	if err := r.Vault.State(); err != nil {
		return fmt.Errorf("initialize merchant services: Vault holds merchant configuration and cannot be used: %w", err)
	}
	key, err := vault.FingerprintKey(ctx)
	if err != nil {
		return fmt.Errorf("initialize merchant services: Vault holds merchant configuration and is unreachable: %w", err)
	}
	if err := r.MerchantConfig.SetDestructiveAdmissions(r.DestructiveAdmissions, key); err != nil {
		return fmt.Errorf("initialize configuration admission: %w", err)
	}
	fingerprints, err := merchants.NewCredentialFingerprinter(key)
	if err != nil {
		return err
	}
	r.Merchants.WithCredentialFingerprinter(fingerprints)
	if r.DB.Pool() != nil {
		r.Go("merchant config notifications", func(ctx context.Context) {
			r.MerchantConfig.Listen(ctx, r.DB, r.DB.DataPool().Schema())
		})
	}
	return nil
}

// syncMerchantConfig is the cache's reconciliation: identities first, then the
// merchant document, whose settings must validate.
func (r *Runtime) syncMerchantConfig(ctx context.Context, id billing.MerchantID, previous, loaded merchantdocs.Set) (merchantdocs.Set, error) {
	set, err := r.Merchants.SyncConfig(ctx, id, previous, loaded)
	if err != nil {
		return set, err
	}
	if previous.HasMerchant && set.HasMerchant && previous.Merchant.Revision == set.Merchant.Revision && reflect.DeepEqual(previous.Merchant.Value, set.Merchant.Value) {
		return set, nil
	}
	reject := func(why string) merchantdocs.Set {
		if set.Rejected == nil {
			set.Rejected = map[string]string{}
		}
		set.Rejected["merchant"] = why
		set.Merchant, set.HasMerchant = previous.Merchant, previous.HasMerchant
		return set
	}
	mctx := merchant.WithID(ctx, id)
	// A unit something counts keeps the declaration it is counted in: a
	// document that removes or rescales one serves its previous declaration
	// of it, at the scale the units book recorded, with a finding.
	var inUse []string
	var counted map[string]int
	if err := r.DB.MerchantTx(mctx, func(ctx context.Context, tx pgx.Tx) error {
		var err error
		if inUse, err = merchantconfig.UnitsInUse(ctx, gen.New(tx), id.UUID()); err != nil {
			return err
		}
		counted, err = merchantconfig.CountedScales(ctx, gen.New(tx), id.UUID())
		return err
	}); err != nil {
		return previous, err
	}
	var served []billing.MerchantCurrency
	if previous.HasMerchant {
		served = previous.Merchant.Value.Currencies
	}
	if why := merchantconfig.KeepCountedUnits(inUse, counted, served, &set.Merchant.Value.MerchantSettings); why != "" {
		if set.Rejected == nil {
			set.Rejected = map[string]string{}
		}
		set.Rejected[merchantconfig.UnitsDoc] = why
	}
	doc := set.Merchant.Value
	settings, err := merchantconfig.Normalize(doc.DisplayName, doc.MerchantSettings)
	if err != nil {
		return reject("settings: " + err.Error()), nil
	}
	zoneKnown := true
	err = r.DB.MerchantTx(mctx, func(ctx context.Context, tx pgx.Tx) error {
		q := gen.New(tx)
		if err := recordDanglingPolicies(ctx, r.Log, q, id, settings); err != nil {
			return err
		}
		var err error
		zoneKnown, err = recordAccountingZone(ctx, r.Log, q, id, settings.Config.AccountingTimezone)
		if err != nil {
			return err
		}
		return settings.PublishTierRules(ctx, q, id.UUID(), set.Merchant.Revision)
	})
	if err != nil {
		return previous, err
	}
	if !zoneKnown {
		// PostgreSQL cannot group in the zone: the books are dated in UTC.
		doc.Accounting = nil
		set.Merchant.Value = doc
	}
	return set, nil
}

// AccountingZone is the config.invalid subject a merchant's
// accounting.timezone opens while PostgreSQL's zone database lacks it; the
// merchant's books are dated in UTC meanwhile.
const AccountingZone = "accounting.timezone"

// recordAccountingZone reports whether PostgreSQL knows zone, which Go
// already loaded: the metrics group days with PostgreSQL's zone database. A
// zone it lacks opens an incident until it knows it or the zone changes.
func recordAccountingZone(ctx context.Context, logger *slog.Logger, q *gen.Queries, id billing.MerchantID, zone string) (bool, error) {
	known := true
	if zone != merchantconfig.DefaultAccountingTimezone {
		var err error
		if known, err = q.TimeZoneKnown(ctx, zone); err != nil {
			return true, err
		}
	}
	if known {
		configNoted.Clear(configNote{id, "accounting.timezone"})
		_, err := incidents.Resolve(ctx, q, id.UUID(), incidents.ConfigInvalid, nil, AccountingZone)
		return true, err
	}
	action := fmt.Sprintf("accounting.timezone %q is not in PostgreSQL's time zone database, so the merchant's metrics group days and months in UTC. Update the database server's time zone data, or name a zone it has.", zone)
	evidence, err := json.Marshal(map[string]string{"timezone": zone})
	if err != nil {
		return false, err
	}
	_, err = incidents.Raise(ctx, q, incidents.Incident{Merchant: id.UUID(), Type: incidents.ConfigInvalid, Subject: AccountingZone,
		Severity: incidents.Medium, Action: action, Evidence: evidence})
	if err == nil && configNoted.Changed(configNote{id, "accounting.timezone"}, zone) {
		logger.WarnContext(ctx, "merchant config: PostgreSQL lacks the accounting timezone; dating the books in UTC", "merchant_id", id.String(), "timezone", zone)
	}
	return false, err
}

// configNoted is the incident each merchant's configuration load last logged:
// a load that finds the same one again logs nothing.
var configNoted logx.States

type configNote struct {
	merchant billing.MerchantID
	subject  string
}

// checkMessages refuses a messages document naming an event type no message
// is about; the version served before keeps serving.
func checkMessages(previous, set merchantdocs.Set) merchantdocs.Set {
	if !set.HasMessages || previous.HasMessages && previous.Messages.Revision == set.Messages.Revision && reflect.DeepEqual(previous.Messages.Value, set.Messages.Value) {
		return set
	}
	if err := messages.Check(set.Messages.Value); err != nil {
		if set.Rejected == nil {
			set.Rejected = map[string]string{}
		}
		set.Rejected[merchantdocs.MessagesDoc] = err.Error()
		set.Messages, set.HasMessages = previous.Messages, previous.HasMessages
	}
	return set
}

// configFindings are the configuration problems a merchant's operator is
// alerted to: each document the merchant does not serve, and each undeclared
// account still holding billing.
func configFindings(set merchantdocs.Set) []configFinding {
	return []configFinding{
		{merchantdocs.RefusedDocument, incidents.High, "The merchant does not serve its %s document: %s. Correct it; it serves once it checks.", set.Rejected},
		{merchantdocs.UndeclaredAccountSubject, incidents.High, "%s: %s.", set.Undeclared},
		{merchantdocs.IgnoredField, incidents.Low, "The merchant's configuration declares %s, which OpenRails does not read (%s); the rest of it serves. Remove the field, or use what replaced it.", set.Ignored},
	}
}

type configFinding struct {
	prefix   string
	severity incidents.Severity
	action   string
	open     map[string]string
}

// recordRefusedDocuments keeps one config.invalid incident open per
// configuration problem, naming why, and resolves those of problems that are
// gone. A failure is logged: the state itself is served
// from memory.
func (r *Runtime) recordRefusedDocuments(ctx context.Context, id billing.MerchantID, previous, set merchantdocs.Set) {
	if maps.Equal(previous.Rejected, set.Rejected) && maps.Equal(previous.Undeclared, set.Undeclared) && maps.Equal(previous.Ignored, set.Ignored) && len(previous.Revisions()) > 0 {
		return
	}
	for _, field := range slices.Sorted(maps.Keys(set.Ignored)) {
		if _, noted := previous.Ignored[field]; !noted {
			r.Log.WarnContext(ctx, "merchant config: ignoring a field OpenRails does not read", "merchant_id", id.String(), "field", field, "reason", set.Ignored[field])
		}
	}
	ctx = merchant.WithID(ctx, id)
	err := r.DB.RunInMerchantConn(ctx, func(ctx context.Context) error {
		q := r.DB.Gen(ctx)
		for _, kind := range configFindings(set) {
			for _, subject := range slices.Sorted(maps.Keys(kind.open)) {
				why := kind.open[subject]
				action := fmt.Sprintf(kind.action, subject, why)
				evidence, err := json.Marshal(map[string]string{"subject": subject, "reason": why})
				if err != nil {
					return err
				}
				if _, err := incidents.Raise(ctx, q, incidents.Incident{Merchant: id.UUID(), Type: incidents.ConfigInvalid, Subject: kind.prefix + subject,
					Severity: kind.severity, Action: action, Evidence: evidence}); err != nil {
					return err
				}
			}
			listed, err := q.ListOpenIncidentSubjects(ctx, gen.ListOpenIncidentSubjectsParams{MerchantID: id.UUID(), Type: incidents.ConfigInvalid, Prefix: kind.prefix})
			if err != nil {
				return err
			}
			for _, subject := range listed {
				if _, open := kind.open[subject]; open {
					continue
				}
				if _, err := incidents.Resolve(ctx, q, id.UUID(), incidents.ConfigInvalid, nil, kind.prefix+subject); err != nil {
					return err
				}
			}
		}
		return nil
	})
	if err != nil {
		if ctx.Err() == nil {
			r.Log.WarnContext(ctx, "merchant config: recording what is not served failed", logx.Err(err), "merchant_id", id.String())
		}
		return
	}
}

// reloadMerchantConfig reads mid's configuration fresh.
func (r *Runtime) reloadMerchantConfig(ctx context.Context, mid billing.MerchantID) error {
	if r.MerchantConfig == nil {
		return nil
	}
	_, err := r.MerchantConfig.Reload(ctx, mid)
	return err
}

// DanglingPolicy is the config.invalid subject a customer assignment to a
// billing policy the settings no longer declare opens.
const DanglingPolicy = "billing_policies"

// recordDanglingPolicies opens an incident while customers are assigned a
// billing policy the settings no longer declare (an edit outside OpenRails);
// they fall back to their tier's policy, then the default.
func recordDanglingPolicies(ctx context.Context, logger *slog.Logger, q *gen.Queries, id billing.MerchantID, settings merchantconfig.Settings) error {
	names := make([]string, 0, len(settings.Policies))
	for name := range settings.Policies {
		names = append(names, name)
	}
	missing, err := q.FindAssignedBillingPolicyOutside(ctx, gen.FindAssignedBillingPolicyOutsideParams{MerchantID: id.UUID(), Names: names})
	if errors.Is(err, pgx.ErrNoRows) {
		configNoted.Clear(configNote{id, "billing_policies"})
		_, err := incidents.Resolve(ctx, q, id.UUID(), incidents.ConfigInvalid, nil, DanglingPolicy)
		return err
	}
	if err != nil {
		return err
	}
	action := fmt.Sprintf("Customers are assigned the billing policy %q, which the merchant's settings no longer declare; they follow their tier's policy, then the default. Declare the policy again, or reassign those customers.", missing)
	_, err = incidents.Raise(ctx, q, incidents.Incident{Merchant: id.UUID(), Type: incidents.ConfigInvalid, Subject: DanglingPolicy,
		Severity: incidents.Medium, Action: action, Evidence: []byte(fmt.Sprintf(`{"policy":%q}`, missing))})
	if err == nil && configNoted.Changed(configNote{id, "billing_policies"}, missing) {
		logger.WarnContext(ctx, "merchant config: customers are assigned an undeclared billing policy", "merchant_id", id.String(), "policy", missing)
	}
	return err
}

// ArmMerchantsService installs the merchants service and wires its
// credential reader into the request-time consumers (purchase, payment
// methods).
func (r *Runtime) ArmMerchantsService(svc *merchants.Service) {
	if r == nil || svc == nil {
		return
	}
	svc.StripeClients = r.StripeClients
	svc.Changed = r.MerchantChanged
	if r.Rails != nil {
		svc.WithRails(r.Rails)
	}
	if r.Custodians != nil {
		svc.WithCustodians(r.Custodians)
	}
	r.Merchants = svc
	store := svc.Secrets()
	if r.PurchaseService != nil {
		r.PurchaseService.SetMerchantSecretStore(store)
		r.PurchaseService.SetPSPSecretResolver(svc)
	}
	if r.RailPaymentMethodService != nil {
		r.RailPaymentMethodService.SetMerchantSecretStore(store)
		r.RailPaymentMethodService.SetPSPSecretResolver(svc)
	}
}

// awaitTimeout bounds how long a one-off tool waits on Vault holding merchant
// configuration when the caller's context sets no deadline.
const awaitTimeout = 30 * time.Second

// serveAwait bounds how long a serving process's boot waits on Vault holding
// merchant configuration before it serves without it.
const serveAwait = 5 * time.Second

// followNotifierContacts forgets the kept contacts of the merchant's
// customers whose notices the loaded configuration sends to a publishing
// destination: only the built-in notifier keeps contacts. It reads them when
// the merchant's notifications change, or first load in this process (the
// host's channels are fixed for its life).
func (r *Runtime) followNotifierContacts(ctx context.Context, id billing.MerchantID, previous, set merchantdocs.Set) {
	var before, after *billing.NotificationsConfig
	if previous.HasMerchant {
		before = previous.Merchant.Value.Notifications
	}
	if set.HasMerchant {
		after = set.Merchant.Value.Notifications
	}
	if previous.HasMerchant && reflect.DeepEqual(before, after) {
		return
	}
	ctx = merchant.WithID(ctx, id)
	forgot, err := identity.Kept{DB: r.DB}.Forget(ctx, id, func(issuer string) bool { return r.NoticeChannels.PublishesUnder(after, id, issuer) })
	switch {
	case err != nil && ctx.Err() == nil:
		r.Log.WarnContext(ctx, "customer notices: forgetting the contacts a publishing destination now holds failed; the next change of notifications retries", logx.Err(err), "merchant_id", id.String())
	case forgot > 0:
		r.Log.InfoContext(ctx, "customer notices: forgot the kept contacts of customers a publishing destination now tells", "merchant_id", id.String(), "contacts", forgot)
	}
}

// followNoticeCircuits closes the circuits of the merchant's notice
// endpoints the loaded configuration changed, waking their notices.
func (r *Runtime) followNoticeCircuits(ctx context.Context, id billing.MerchantID, set merchantdocs.Set) {
	var n *billing.NotificationsConfig
	if set.HasMerchant {
		n = set.Merchant.Value.Notifications
	}
	ctx = merchant.WithID(ctx, id)
	if err := notificationinbox.Reconfigured(ctx, r.DB, n); err != nil && ctx.Err() == nil {
		r.Log.WarnContext(ctx, "customer notices: closing the circuits the configuration changed failed; their probes go on", logx.Err(err), "merchant_id", id.String())
	}
}
