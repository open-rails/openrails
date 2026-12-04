package app

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/config"
	"github.com/open-rails/openrails/internal/controls"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/incidents"
	"github.com/open-rails/openrails/internal/jobargs"
	"github.com/open-rails/openrails/internal/logx"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/merchantdocs"
	"github.com/open-rails/openrails/internal/merchants"
	"github.com/open-rails/openrails/internal/providerposture"
	"github.com/open-rails/openrails/internal/psphold"
	"github.com/open-rails/openrails/internal/railresolve"
	"github.com/open-rails/openrails/internal/reconcile"
	"github.com/open-rails/openrails/internal/retry"
	riverjobs "github.com/open-rails/openrails/internal/river"
	"github.com/open-rails/openrails/internal/shared/timeutil"
)

// StartProviderPosture verifies, in the background, every PSP credential set
// of the merchants this runtime loads at startup (its configured merchant plus
// the declared ones) against the PSP's declared environment, then re-verifies
// unknown verdicts with full-jitter backoff, capped at postureRetryMax, until
// each is known. A mutation still re-verifies an unknown verdict on its own
// schedule (providerposture.Registry.Require), so the long cap only quiets a
// provider that keeps not answering.
// Construction never waits on a provider. A PSP the provider does not prove to
// be in its declared environment stays disarmed (its mutations are refused)
// while reads and other PSPs keep working; Ready reports it as degraded. A PSP
// whose configuration changes later is verified again as each replica reloads
// it (followPSPPosture), or at its first mutation.
//
// Every NMI account proves its environment (SEC-33): an account left in test
// mode approves without moving money, so it never arms as live. A readonly
// merchant, as every new one is, is proven by reads alone, so its armed state
// is known before an operator turns writes on; a PSP whose check writes (an
// NMI sandbox's authorization and void) is proven at its first write instead.
func (r *Runtime) StartProviderPosture(declared ...billing.MerchantID) {
	if r == nil || r.Config == nil || r.DB == nil || r.Merchants == nil {
		if r != nil {
			r.postureWait.Store(nil)
		}
		return
	}
	r.postureWait.Store(&postureWait{first: true})
	r.heldWatch.Do(r.watchHeldPSPs)
	r.Go("provider posture", func(ctx context.Context) {
		known := map[uuid.UUID]bool{}
		for attempt := 0; ; attempt++ {
			waiting, unreadable := r.verifyProviderPosture(ctx, declared, known)
			r.postureWait.Store(&postureWait{psps: waiting, unreadable: unreadable})
			if len(waiting)+unreadable == 0 || !retry.Sleep(ctx, postureBackoff(attempt)) {
				return
			}
		}
	})
}

// heldWatchEvery is how often a merchant with a held PSP has its
// configuration read again.
const heldWatchEvery = time.Minute

// watchHeldPSPs reads again, every heldWatchEvery of the runtime's clock,
// the configuration of each merchant with a PSP this process holds
// (psphold), so credentials added to Vault outside OpenRails wake what waited
// for them (followPSPPosture) though nothing else reads the merchant. It
// reads nothing while no PSP is held, and never a file.
func (r *Runtime) watchHeldPSPs() {
	if r.MerchantConfig == nil || !r.MerchantConfig.Writable() || r.Clock == nil {
		return
	}
	r.Go("held PSP watch", func(ctx context.Context) {
		for {
			select {
			case <-ctx.Done():
				return
			case <-r.Clock.After(heldWatchEvery):
			}
			for _, id := range psphold.Merchants() {
				mid := billing.MerchantID(id)
				if !r.MerchantConfig.Serves(mid) {
					continue // another runtime's merchant
				}
				if _, err := r.MerchantConfig.Reload(merchant.WithID(ctx, mid), mid); err != nil && ctx.Err() == nil {
					r.Log.DebugContext(ctx, "held PSP watch: reading the merchant's configuration failed", logx.Err(err), "merchant_id", mid.String())
				}
			}
		}
	})
}

// postureBackoff is the wait before the background pass after attempt, capped
// at postureRetryMax for a PSP whose provider does not answer.
func postureBackoff(attempt int) time.Duration {
	return retry.Backoff(attempt, time.Second, postureRetryMax)
}

const postureRetryMax = 5 * time.Minute

// postureWait is what StartProviderPosture's last pass left unknown: the PSPs
// whose provider had not answered and the merchants whose PSPs could not be
// read. first marks its first pass still running.
type postureWait struct {
	first      bool
	psps       []uuid.UUID
	unreadable int
}

// verifyProviderPosture verifies every loaded PSP whose verdict is not yet
// known. It returns the PSPs still unanswered and how many merchants' PSPs
// could not be read.
func (r *Runtime) verifyProviderPosture(ctx context.Context, declared []billing.MerchantID, known map[uuid.UUID]bool) (waiting []uuid.UUID, unreadable int) {
	registry := providerposture.Process()
	seen := map[billing.MerchantID]bool{}
	for _, mid := range declared {
		if mid.IsZero() || seen[mid] {
			continue
		}
		seen[mid] = true
		readonly := r.Posture().Posture(merchant.WithID(ctx, mid), mid.UUID()).ReadOnly()
		var ids []uuid.UUID
		scopes, err := r.Merchants.LivePSPScopes(merchant.WithID(ctx, mid), mid)
		for _, scope := range scopes {
			if verifiesPosture(scope) && !(readonly && probeWrites(scope)) {
				ids = append(ids, scope.ID)
			}
		}
		if err != nil {
			if ctx.Err() == nil {
				r.Log.ErrorContext(ctx, "provider posture: cannot read merchant PSPs", logx.Err(err), "merchant_id", mid.String())
			}
			unreadable++
			continue
		}
		status := func(id uuid.UUID) (providerposture.Status, bool) { return r.providerPosture.PSPStatus(registry, id) }
		waiting = append(waiting, posturePass(ids, known, status, func(id uuid.UUID) bool {
			vctx, cancel := context.WithTimeout(ctx, postureCheckTimeout)
			defer cancel()
			return r.verifyPSPPosture(merchant.WithID(vctx, mid), mid, id)
		})...)
	}
	return waiting, unreadable
}

// posturePass verifies each of ids not yet answered, concurrently so one
// unanswering provider does not hold the others' verdicts, and returns those
// still unanswered. One is answered when status holds its verdict. known
// collects the answered PSPs: a later pass skips one status holds no verdict
// for (CCBill), so it is not checked and logged again.
func posturePass(ids []uuid.UUID, known map[uuid.UUID]bool, status func(uuid.UUID) (providerposture.Status, bool), verify func(uuid.UUID) bool) []uuid.UUID {
	var wg sync.WaitGroup
	answered := make([]bool, len(ids))
	for i, id := range ids {
		s, cached := status(id)
		if cached && s.Verdict != providerposture.Unknown || !cached && known[id] {
			answered[i] = true
			continue
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			answered[i] = verify(id)
		}()
	}
	wg.Wait()
	var waiting []uuid.UUID
	for i, id := range ids {
		if answered[i] {
			known[id] = true
		} else {
			waiting = append(waiting, id)
		}
	}
	return waiting
}

const postureCheckTimeout = 30 * time.Second

// postureNoted is each PSP's posture problem last logged, so a PSP the
// background pass keeps retrying logs once per state.
var postureNoted logx.States

// noteCredentials logs why a PSP's credentials cannot be read: a missing one
// holds it (psphold, one WARN per PSP), any other error logs once per state.
func (r *Runtime) noteCredentials(ctx context.Context, pspID uuid.UUID, fields []any, rail string, err error) {
	if h, ok := psphold.As(err); ok {
		psphold.Note(ctx, r.Log, h)
		return
	}
	if postureNoted.Changed(pspID.String(), "credentials: "+err.Error()) {
		r.Log.With(fields...).ErrorContext(ctx, "provider posture: "+rail+" credentials unavailable; PSP disarmed", logx.Err(err))
	}
}

// refuseCredentials records a PSP whose credentials cannot be read as not
// armed, so the posture probe names why, and reports whether that verdict is
// known: configuration that is only unavailable for now is retried.
func (r *Runtime) refuseCredentials(mid billing.MerchantID, scope merchants.PSPScope, err error) bool {
	if errors.Is(err, merchants.ErrConfigUnavailable) {
		return false
	}
	key := providerposture.Key{Rail: scope.Rail, MerchantID: mid.UUID(), PSPID: scope.ID, AccountID: scope.AccountID}
	r.providerPosture.RefusePSP(mid.UUID(), scope.ID, key, fmt.Errorf("psp %s: credentials unavailable: %w", scope.Key, err))
	return true
}

// verifiesPosture reports whether the PSP's environment is proven with its
// provider at load: every NMI account, Stripe key (and its declared account)
// and Solana network, and every non-live PSP.
func verifiesPosture(scope merchants.PSPScope) bool {
	return scope.Rail == string(models.RailNMI) || scope.Rail == string(models.RailStripe) || scope.Rail == string(models.RailSolana) || !config.LiveEnvironment(scope.Rail, scope.Environment)
}

// probeWrites reports a PSP whose posture check writes to the provider: an
// NMI sandbox account proves itself with an authorization and its void.
func probeWrites(scope merchants.PSPScope) bool {
	return scope.Rail == string(models.RailNMI) && scope.Environment == config.EnvironmentSandbox
}

// verifyPSPPosture reports whether the PSP's verdict is now known.
func (r *Runtime) verifyPSPPosture(ctx context.Context, mid billing.MerchantID, pspID uuid.UUID) bool {
	svc := r.Merchants
	scope, ok, err := svc.PSPScopeByID(ctx, mid, pspID)
	fields := []any{"merchant_id", mid.String(), "psp_id", pspID.String()}
	if err != nil || !ok {
		if postureNoted.Changed(pspID.String(), "unavailable: "+errState(err)) {
			r.Log.With(fields...).ErrorContext(ctx, "provider posture: PSP unavailable", logx.Err(err))
		}
		return false
	}
	fields = append(fields, "rail", scope.Rail)
	fields = append(fields, "account_id", scope.AccountID)
	var status providerposture.Status
	var check providerposture.Check
	switch scope.Rail {
	case string(models.RailNMI):
		armer := &railresolve.NMIArmer{Config: r.Config, DB: r.DB, MerchantsFn: func() *merchants.Service { return svc }, Factory: r.NMIClients, Log: r.Log}
		client, err := armer.NMIClient(ctx, mid, scope)
		if err != nil {
			r.noteCredentials(ctx, pspID, fields, "NMI", err)
			return r.refuseCredentials(mid, scope, err)
		}
		if client.LoopbackFixture && !client.Live() {
			return true
		}
		status, check = client.VerifyPosture(ctx), client.PostureCheck()
	case string(models.RailStripe):
		secret, err := pspSecret(ctx, svc, mid, scope, "secret_key")
		if errors.Is(err, merchants.ErrSecretNotFound) && scope.Declared {
			name, _ := merchants.PSPSecretName(scope.Rail, scope.Environment, scope.AccountID, "secret_key")
			err = psphold.Missing(mid.UUID(), scope.ID, scope.Key, scope.Rail, name)
		}
		if err != nil {
			r.noteCredentials(ctx, pspID, fields, "Stripe", err)
			return r.refuseCredentials(mid, scope, err)
		}
		status, check = r.StripeClients.VerifyPosture(ctx, mid.UUID(), scope.ID, scope.AccountID, secret), r.StripeClients.PostureCheckFor(secret, scope.AccountID)
	case string(models.RailSolana):
		if r.SolanaRPCResolver == nil {
			return true
		}
		client, err := r.SolanaRPCResolver.Resolve(ctx, mid)
		if err != nil || client == nil {
			if postureNoted.Changed(pspID.String(), "solana: "+errState(err)) {
				r.Log.With(fields...).ErrorContext(ctx, "provider posture: Solana RPC unavailable; PSP disarmed", logx.Err(err))
			}
			return false
		}
		status, check = client.VerifyPosture(ctx), client.CheckPosture
	case string(models.RailCCBill):
		if postureNoted.Changed(pspID.String(), "ccbill") {
			r.Log.With(fields...).InfoContext(ctx, "provider posture: CCBill has no authoritative test-mode signal; a sandbox CCBill PSP's mutations are refused")
		}
		return true
	default:
		return true
	}
	r.providerPosture.AddPSP(mid.UUID(), pspID, status.Key, check)
	psphold.Clear(ctx, r.Log, mid.UUID(), pspID)
	if !postureNoted.Changed(pspID.String(), "verdict: "+status.Verdict.String()) {
		return status.Verdict != providerposture.Unknown
	}
	switch {
	case status.Armed():
		r.Log.With(fields...).InfoContext(ctx, "provider posture: credentials verified; PSP armed")
	case status.Verdict == providerposture.Unknown:
		r.Log.With(fields...).WarnContext(ctx, "provider posture: provider did not answer; PSP disarmed until it does, retrying in the background", logx.Err(status.Error()))
	case status.Verdict == providerposture.Unsupported:
		r.Log.With(fields...).ErrorContext(ctx, "provider posture: provider's environment answer is not one OpenRails understands; PSP disarmed until its credentials are reloaded", logx.Err(status.Error()))
	default:
		r.Log.With(fields...).ErrorContext(ctx, "provider posture: credentials not verified; PSP disarmed", logx.Err(status.Error()))
	}
	return status.Verdict != providerposture.Unknown
}

// followPSPPosture keeps the verified PSPs in step with a merchant's
// configuration as this replica loads it: a PSP no longer live is forgotten,
// and one whose document changed is verified again, so purchase on every
// replica serves the current credentials without a restart. A readonly
// merchant's are proven by reads alone (StartProviderPosture). It runs once
// the cache serves current.
func (r *Runtime) followPSPPosture(mid billing.MerchantID, previous, current merchantdocs.Set) {
	if r == nil || r.Config == nil || r.DB == nil || r.Merchants == nil || r.MerchantConfig == nil {
		return
	}
	changed := map[string]bool{}
	for key, doc := range current.PSPs {
		if before, ok := previous.PSPs[key]; !ok || !reflect.DeepEqual(before.Value, doc.Value) {
			changed[key] = true
		}
	}
	for key := range previous.PSPs {
		if _, ok := current.PSPs[key]; !ok {
			changed[key] = true
		}
	}
	if len(changed) == 0 {
		return
	}
	merchants.RegisterStripePosture(r.StripeClients, mid, previous, current)
	r.Go("provider posture follow", func(ctx context.Context) {
		// The hook runs before the cache serves current; read earlier, the
		// scopes miss a new PSP and hold a changed one's previous credentials.
		if err := r.MerchantConfig.Settled(ctx, mid); err != nil {
			return
		}
		ctx = merchant.WithID(ctx, mid)
		scopes, err := r.Merchants.LivePSPScopes(ctx, mid)
		if err != nil {
			if ctx.Err() == nil {
				r.Log.ErrorContext(ctx, "provider posture: cannot read merchant PSPs", logx.Err(err), "merchant_id", mid.String())
			}
			return
		}
		readonly := r.Posture().Posture(ctx, mid.UUID()).ReadOnly()
		verify := map[uuid.UUID]bool{}
		unchanged := map[uuid.UUID]bool{}
		for _, scope := range scopes {
			if !changed[strings.ToLower(scope.Key)] {
				unchanged[scope.ID] = true
			} else if verifiesPosture(scope) && !(readonly && probeWrites(scope)) {
				verify[scope.ID] = true
			}
		}
		r.providerPosture.ForgetPSPs(mid.UUID(), func(id uuid.UUID) bool { return unchanged[id] })
		var touched []uuid.UUID
		for _, scope := range scopes {
			if !unchanged[scope.ID] {
				touched = append(touched, scope.ID)
				postureNoted.Clear(scope.ID.String())
			}
		}
		for id := range verify {
			vctx, cancel := context.WithTimeout(ctx, postureCheckTimeout)
			r.verifyPSPPosture(vctx, mid, id)
			cancel()
		}
		r.wakeHeld(ctx, mid, touched)
	})
}

// heldKinds are the jobs that park on a held PSP (psphold).
var heldKinds = []string{jobargs.KindPSPReads, reconcile.KindPSPHistory, reconcile.KindPSPTransactions, riverjobs.KindSubscriptionConverge}

// wakeHeld runs the merchant's work a held PSP held, now that PSPs of it
// changed, and catches each of them up: the operations waiting on their
// credentials are released and the parked jobs woken, so what waited runs
// with them, and what still cannot waits again.
func (r *Runtime) wakeHeld(ctx context.Context, mid billing.MerchantID, psps []uuid.UUID) {
	if len(psps) == 0 || r.DB == nil || !r.DB.RiverProducerBound() {
		return
	}
	err := r.DB.MerchantTx(merchant.WithID(ctx, mid), func(ctx context.Context, tx pgx.Tx) error {
		txdb := r.DB.NewWithPgxTx(tx)
		if err := psphold.Wake(ctx, txdb.Gen(ctx), mid.UUID(), heldKinds...); err != nil {
			return err
		}
		for _, psp := range psps {
			if _, err := incidents.Resolve(ctx, txdb.Gen(ctx), mid.UUID(), incidents.HoldPSPCredentials, &psp, ""); err != nil {
				return err
			}
			if _, err := txdb.InsertRiverJob(ctx, reconcile.CatchUpArgs{MerchantID: mid.UUID(), PSPID: psp}, nil); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil && ctx.Err() == nil {
		r.Log.ErrorContext(ctx, "provider posture: waking the work held PSPs parked failed; it runs at its daily recheck", logx.Err(err), "merchant_id", mid.String())
	}
}

// pspHeld reports whether the merchant's psp still cannot be used for its
// writes: its credentials missing or unreadable, or its posture refused them
// (holds.Truth.PSPHeld). A PSP no longer served stays held.
func (r *Runtime) pspHeld(ctx context.Context, merchantID, psp uuid.UUID) (bool, error) {
	if r.Merchants == nil {
		return true, nil
	}
	mid := billing.MerchantID(merchantID)
	scope, ok, err := r.Merchants.PSPScopeByID(ctx, mid, psp)
	if err != nil || !ok {
		return true, err
	}
	switch scope.Rail {
	case string(models.RailNMI):
		armer := &railresolve.NMIArmer{Config: r.Config, DB: r.DB, MerchantsFn: func() *merchants.Service { return r.Merchants }, Factory: r.NMIClients, Log: r.Log}
		if _, err := armer.NMIClient(ctx, mid, scope); err != nil {
			if _, held := psphold.As(err); held {
				return true, nil
			}
			return true, err
		}
	case string(models.RailStripe):
		if _, err := pspSecret(ctx, r.Merchants, mid, scope, "secret_key"); err != nil {
			if errors.Is(err, merchants.ErrSecretNotFound) {
				return true, nil
			}
			return true, err
		}
	}
	return r.PSPPostureDisarmed(psp), nil
}

// now is the runtime's clock.
func (r *Runtime) now() time.Time { return timeutil.FirstClock(r.Clock).Now() }

// errState is err as a logged state.
func errState(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}

// PSPPostureDisarmed reports whether pspID failed its posture verification.
func (r *Runtime) PSPPostureDisarmed(pspID uuid.UUID) bool {
	return r != nil && r.providerPosture.PSPDisarmed(providerposture.Process(), pspID)
}

// PSPPostureRefusal is why pspID's credentials failed their last check, in
// plain words, from the cached verdict alone: it never contacts a provider.
func (r *Runtime) PSPPostureRefusal(pspID uuid.UUID) (string, bool) {
	if r == nil {
		return "", false
	}
	s, ok := r.providerPosture.PSPStatus(providerposture.Process(), pspID)
	if !ok || s.Verdict == providerposture.Unknown || s.Armed() {
		return "", false
	}
	why := "the provider refused them"
	switch s.Verdict {
	case providerposture.Mismatched:
		why = "they belong to another account than this PSP's"
	case providerposture.Unsupported:
		why = "the provider cannot prove which environment they are for"
	case providerposture.Live:
		why = "they are live credentials on a test PSP"
	case providerposture.Simulated:
		why = "they are test credentials on a live PSP"
	}
	if s.Err != nil {
		detail := []rune(s.Err.Error())
		if len(detail) > 160 {
			detail = append(detail[:160], '…')
		}
		why += ": " + string(detail)
	}
	return why, true
}

// postureState summarizes the cached posture of the loaded PSPs without
// contacting any provider: nil when every one is verified and armed.
func (r *Runtime) postureState() error {
	registry := providerposture.Process()
	pending := 0
	if wait := r.postureWait.Load(); wait != nil {
		if wait.first {
			pending = -1
		} else {
			pending = wait.unreadable
			// A PSP a mutation has armed (or refused) since the pass is answered.
			for _, id := range wait.psps {
				if s, cached := r.providerPosture.PSPStatus(registry, id); !cached || s.Verdict == providerposture.Unknown {
					pending++
				}
			}
		}
	}
	unarmed := r.providerPosture.Unarmed(registry)
	if pending == 0 && len(unarmed) == 0 {
		return nil
	}
	reasons := make([]string, 0, len(unarmed)+1)
	switch {
	case pending < 0:
		reasons = append(reasons, "first verification pending")
	case pending > 0:
		reasons = append(reasons, fmt.Sprintf("%d awaiting a provider answer", pending))
	}
	for _, s := range unarmed {
		reasons = append(reasons, s.Error().Error())
	}
	return fmt.Errorf("PSPs not armed: %s", strings.Join(reasons, "; "))
}

func pspSecret(ctx context.Context, svc *merchants.Service, mid billing.MerchantID, scope merchants.PSPScope, key string) (string, error) {
	ref, err := scope.SecretRef(key)
	if err != nil {
		return "", err
	}
	sec, err := merchants.ReadSecretRef(ctx, svc.Secrets(), mid, ref)
	if err != nil {
		return "", err
	}
	if value := strings.TrimSpace(sec.Value); value != "" {
		return value, nil
	}
	return "", merchants.ErrSecretNotFound
}

// CheckBookIdentity says loudly when this database is a copy of the billing
// book: every merchant's provider writes stay readonly until it is armed.
func (r *Runtime) CheckBookIdentity(ctx context.Context) {
	if r == nil || r.DB == nil {
		return
	}
	armed, err := controls.BookArmed(ctx, r.DB.GenDirectory())
	switch {
	case err != nil:
		r.Log.ErrorContext(ctx, "billing book identity unreadable: provider writes stay readonly", logx.Err(err))
	case !armed:
		r.Log.ErrorContext(ctx, "this database is a copy of the billing book (another cluster, database or schema than the one it was armed in): "+
			"every provider write stays readonly. Once every other copy is stopped, run `openrails book arm --by NAME`")
	}
}

// PreloadMerchantConfig loads each declared merchant's configuration in the
// background; the load reconciles its PSP identities and credential
// fingerprints before the first request needs them.
func (r *Runtime) PreloadMerchantConfig(declared ...billing.MerchantID) {
	if r == nil || r.MerchantConfig == nil {
		return
	}
	r.Go("merchant config preload", func(ctx context.Context) {
		seen := map[billing.MerchantID]bool{}
		for _, mid := range declared {
			if mid.IsZero() || seen[mid] {
				continue
			}
			seen[mid] = true
			if _, err := r.MerchantConfig.Get(merchant.WithID(ctx, mid), mid); err != nil && ctx.Err() == nil {
				r.Log.ErrorContext(ctx, "merchant config: cannot load; the first request retries", logx.Err(err), "merchant_id", mid.String())
			}
		}
	})
}
