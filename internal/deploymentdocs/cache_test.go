package deploymentdocs

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	solanago "github.com/gagliardetto/solana-go"
	"github.com/goccy/go-yaml"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/config"
	"github.com/open-rails/openrails/internal/integrations/vault"
	"github.com/open-rails/openrails/internal/vaulttest"
)

type memSource struct {
	mu          sync.Mutex
	versions    []Stored
	deleted     map[int64]bool
	destroyed   map[int64]bool
	metaDenied  bool
	loadErr     error
	rawOverride json.RawMessage
}

func (m *memSource) Writable() bool    { return true }
func (m *memSource) VaultPath() string { return "secret/data/openrails/deployment" }

func (m *memSource) Load(ctx context.Context) (Stored, error) {
	return m.LoadVersion(ctx, 0)
}

func (m *memSource) LoadVersion(_ context.Context, version int64) (Stored, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.loadErr != nil {
		return Stored{}, m.loadErr
	}
	if len(m.rawOverride) > 0 && version == 0 {
		rev := int64(len(m.versions) + 1)
		env, err := DecodeEnvelope(m.rawOverride)
		if err != nil {
			return Stored{Found: true, Revision: rev}, err
		}
		return Stored{Found: true, Revision: rev, Updated: time.Now().UTC(), Envelope: env}, nil
	}
	if len(m.versions) == 0 {
		return Stored{}, nil
	}
	if version <= 0 {
		st := m.versions[len(m.versions)-1]
		st.Envelope.Config = st.Envelope.Config.Clone()
		return st, nil
	}
	for _, st := range m.versions {
		if st.Revision == version {
			if m.deleted[version] || m.destroyed[version] {
				return Stored{Revision: version}, nil
			}
			st.Envelope.Config = st.Envelope.Config.Clone()
			return st, nil
		}
	}
	return Stored{}, nil
}

func (m *memSource) Metadata(context.Context) (vault.DocumentMetadata, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.metaDenied {
		return vault.DocumentMetadata{}, vault.ErrPermissionDenied
	}
	if m.loadErr != nil {
		return vault.DocumentMetadata{}, m.loadErr
	}
	out := vault.DocumentMetadata{}
	if len(m.versions) > 0 {
		out.OldestVersion = m.versions[0].Revision
		out.CurrentVersion = m.versions[len(m.versions)-1].Revision
	}
	for _, st := range m.versions {
		out.Versions = append(out.Versions, vault.VersionMeta{
			Version:   st.Revision,
			CreatedAt: st.Updated,
			Deleted:   m.deleted[st.Revision],
			Destroyed: m.destroyed[st.Revision],
		})
	}
	return out, nil
}

func (m *memSource) Put(_ context.Context, env Envelope, cas int64) (Stored, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.loadErr != nil {
		return Stored{}, m.loadErr
	}
	cur := int64(len(m.versions))
	if cas != cur {
		return Stored{}, &CASMismatchError{Expected: cas, Current: cur}
	}
	st := Stored{
		Found:    true,
		Revision: cur + 1,
		Updated:  time.Now().UTC(),
		Envelope: Envelope{
			SchemaVersion: env.SchemaVersion,
			Config:        env.Config.Clone(),
			Audit:         env.Audit,
		},
	}
	m.versions = append(m.versions, st)
	m.rawOverride = nil
	return st, nil
}

type fakeTransit struct {
	mu          sync.Mutex
	available   bool
	createErr   error
	createCalls int
	keys        map[string]ed25519.PublicKey
}

func (f *fakeTransit) Available(context.Context) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.available
}

func (f *fakeTransit) CreateEd25519Key(_ context.Context, name string) ([]byte, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.createCalls++
	if f.createErr != nil {
		return nil, f.createErr
	}
	if !f.available {
		return nil, vault.ErrTransitUnavailable
	}
	if f.keys == nil {
		f.keys = map[string]ed25519.PublicKey{}
	}
	pub, _, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		return nil, err
	}
	f.keys[name] = pub
	return pub, nil
}

func (f *fakeTransit) PublicKey(_ context.Context, name string) ([]byte, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	pub, ok := f.keys[name]
	if !ok {
		return nil, errors.New("not found")
	}
	return pub, nil
}

func TestCachePrecedenceLocksShadowingAndCAS(t *testing.T) {
	src := &memSource{}
	base := billing.DefaultConfig()
	base.RateLimits.Purchase = &billing.RateLimit{RequestsPerMinute: 77}
	base.PCICompliance = billing.PCIComplianceSAQD

	pins := map[string]config.LockSource{
		config.LockKeyPCICompliance:      config.LockSourceEnv,
		config.LockKeyRateLimitsPurchase: config.LockSourceConfigFile,
	}

	// Pre-populate Vault with values including shadowed keys.
	saqA := billing.PCIComplianceSAQA
	_, err := src.Put(t.Context(), Envelope{
		SchemaVersion: SchemaVersion,
		Config: Document{
			PCICompliance: &saqA,
			RateLimits: &RateLimitsDoc{
				Purchase: &billing.EffectiveRateLimit{RequestsPerMinute: 5},
				Payment:  &billing.EffectiveRateLimit{RequestsPerMinute: 99},
			},
		},
		Audit: &billing.DeploymentConfigAudit{Actor: "ops", Source: "api"},
	}, 0)
	if err != nil {
		t.Fatal(err)
	}

	cache := NewCache(slog.New(slog.DiscardHandler), base, pins, src)
	defer cache.Close()

	state, err := cache.State(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	// Pinned keys keep base values and are flagged in vault_shadowed.
	if state.Effective.PCICompliance != billing.PCIComplianceSAQD {
		t.Fatalf("pci_compliance should stay pinned saq_d, got %q", state.Effective.PCICompliance)
	}
	if state.Effective.RateLimits.Purchase.RequestsPerMinute != 77 {
		t.Fatalf("rate_limits.purchase should stay pinned 77, got %d", state.Effective.RateLimits.Purchase.RequestsPerMinute)
	}
	// Unpinned bucket takes Vault value.
	if state.Effective.RateLimits.Payment.RequestsPerMinute != 99 {
		t.Fatalf("rate_limits.payment should come from Vault (99), got %d", state.Effective.RateLimits.Payment.RequestsPerMinute)
	}
	if !state.VaultShadowed[config.LockKeyPCICompliance] || !state.VaultShadowed[config.LockKeyRateLimitsPurchase] {
		t.Fatalf("expected shadowed keys to be reported, got %+v", state.VaultShadowed)
	}
	if state.Locks[config.LockKeyPCICompliance].Source != string(config.LockSourceEnv) {
		t.Fatalf("expected env lock on pci_compliance, got %+v", state.Locks)
	}

	// Attempting to PATCH a locked field returns LockedError.
	rev1 := int64(1)
	_, err = cache.Update(t.Context(), billing.UpdateDeploymentConfigurationParams{
		ExpectedRevision: &rev1,
		RateLimits: &billing.RateLimitsPatch{
			Purchase: &billing.EffectiveRateLimit{RequestsPerMinute: 12},
		},
	}, billing.DeploymentConfigAudit{Actor: "admin"})
	var locked *LockedError
	if !errors.As(err, &locked) {
		t.Fatalf("expected LockedError, got %v", err)
	}
	if _, ok := locked.Fields[config.LockKeyRateLimitsPurchase]; !ok {
		t.Fatalf("expected rate_limits.purchase in LockedError, got %+v", locked.Fields)
	}

	// Updating an unlocked bucket succeeds and advances revision.
	updated, err := cache.Update(t.Context(), billing.UpdateDeploymentConfigurationParams{
		ExpectedRevision: &rev1,
		RateLimits: &billing.RateLimitsPatch{
			Subscribe: &billing.EffectiveRateLimit{RequestsPerMinute: 0}, // 0 = unlimited
		},
		Reason: "disable subscribe limiter",
	}, billing.DeploymentConfigAudit{Actor: "admin", Source: "console"})
	if err != nil {
		t.Fatal(err)
	}
	if updated.Revision != 2 || updated.Effective.RateLimits.Subscribe.RequestsPerMinute != 0 {
		t.Fatalf("unexpected updated state: rev=%d subscribe=%d", updated.Revision, updated.Effective.RateLimits.Subscribe.RequestsPerMinute)
	}

	// Stale expected_revision is refused with CASMismatchError.
	_, err = cache.Update(t.Context(), billing.UpdateDeploymentConfigurationParams{
		ExpectedRevision: &rev1,
		RateLimits: &billing.RateLimitsPatch{
			Webhook: &billing.EffectiveRateLimit{RequestsPerMinute: 500},
		},
	}, billing.DeploymentConfigAudit{Actor: "admin"})
	var casErr *CASMismatchError
	if !errors.As(err, &casErr) || casErr.Current != 2 {
		t.Fatalf("expected CASMismatchError(current=2), got %v", err)
	}
}

func TestSecretPreservationRedactionHistoryAndExport(t *testing.T) {
	src := &memSource{}
	cache := NewCache(slog.New(slog.DiscardHandler), billing.DefaultConfig(), nil, src)
	defer cache.Close()

	captchaSecret := "super-secret-turnstile-key-12345"
	siteKey1 := "0xSITEKEY_ONE"
	siteKey2 := "0xSITEKEY_TWO"
	provider := "turnstile"

	key1, err := solanago.NewRandomPrivateKey()
	if err != nil {
		t.Fatal(err)
	}
	key2, err := solanago.NewRandomPrivateKey()
	if err != nil {
		t.Fatal(err)
	}

	rev0 := int64(0)
	state1, err := cache.Update(t.Context(), billing.UpdateDeploymentConfigurationParams{
		ExpectedRevision: &rev0,
		Captcha: &billing.CaptchaPatch{
			Provider:  &provider,
			SiteKey:   &siteKey1,
			SecretKey: &captchaSecret,
		},
		Solana: &billing.SolanaPatch{
			Crankers: &[]billing.SolanaCrankerInput{
				{Mode: config.CrankerLocalKeypair, PrivateKey: key1.String()},
				{Mode: config.CrankerLocalKeypair, PrivateKey: key2.String()},
			},
		},
		Reason: "initial setup",
	}, billing.DeploymentConfigAudit{Actor: "alice", ActorLabel: "alice@example.com", Source: "console"})
	if err != nil {
		t.Fatal(err)
	}
	if !state1.Effective.Captcha.SecretKeySet || !state1.Effective.Captcha.Enabled {
		t.Fatalf("expected captcha enabled with secret_key_set=true")
	}
	if len(state1.Effective.Solana.Crankers) != 2 || !state1.Effective.SolanaRebillingArmed {
		t.Fatalf("expected 2 crankers armed, got %+v", state1.Effective.Solana.Crankers)
	}
	if state1.Effective.Solana.Crankers[0].PublicKey != key1.PublicKey().String() {
		t.Fatalf("expected derived public key %s, got %s", key1.PublicKey(), state1.Effective.Solana.Crankers[0].PublicKey)
	}

	// Partial PATCH: change captcha.site_key and reorder Solana crankers using public_key only.
	rev1 := state1.Revision
	state2, err := cache.Update(t.Context(), billing.UpdateDeploymentConfigurationParams{
		ExpectedRevision: &rev1,
		Captcha: &billing.CaptchaPatch{
			SiteKey: &siteKey2,
		},
		Solana: &billing.SolanaPatch{
			Crankers: &[]billing.SolanaCrankerInput{
				{Mode: config.CrankerLocalKeypair, PublicKey: key2.PublicKey().String()},
				{Mode: config.CrankerLocalKeypair, PublicKey: key1.PublicKey().String()},
			},
		},
		Reason: "rotate site key and reorder crankers",
	}, billing.DeploymentConfigAudit{Actor: "bob", Source: "api"})
	if err != nil {
		t.Fatal(err)
	}
	if !state2.Effective.Captcha.SecretKeySet || cache.Effective().Captcha.SecretKey != captchaSecret {
		t.Fatalf("expected captcha secret to be preserved across partial PATCH")
	}
	if cache.Effective().Solana.Crankers[0].PrivateKey != key2.String() || cache.Effective().Solana.Crankers[1].PrivateKey != key1.String() {
		t.Fatalf("expected local_keypair secrets preserved in new order")
	}

	// Assert ZERO secret leakage across GET state, History, and ExportYAML!
	stateJSON, _ := json.Marshal(state2)
	hist, err := cache.History(t.Context(), 10)
	if err != nil {
		t.Fatal(err)
	}
	histJSON, _ := json.Marshal(hist)
	exportedAnnotated, err := cache.ExportYAML(t.Context(), false)
	if err != nil {
		t.Fatal(err)
	}
	exportedClean, err := cache.ExportYAML(t.Context(), true)
	if err != nil {
		t.Fatal(err)
	}

	for name, blob := range map[string]string{
		"state":            string(stateJSON),
		"history":          string(histJSON),
		"export_annotated": string(exportedAnnotated),
		"export_clean":     string(exportedClean),
	} {
		for _, secret := range []string{captchaSecret, key1.String(), key2.String()} {
			if strings.Contains(blob, secret) {
				t.Fatalf("SECRET LEAKED in %s!", name)
			}
		}
	}

	// Both YAML exports must parse as valid YAML.
	for name, raw := range map[string][]byte{"annotated": exportedAnnotated, "clean": exportedClean} {
		var parsed map[string]any
		if err := yaml.Unmarshal(raw, &parsed); err != nil {
			t.Fatalf("ExportYAML(%s) invalid YAML: %v\n%s", name, err, string(raw))
		}
	}

	// Verify History contains redacted diff with status="set" for captcha.secret_key in rev 1.
	if len(hist.Revisions) != 2 || hist.Revisions[0].Revision != 2 || hist.Revisions[1].Revision != 1 {
		t.Fatalf("unexpected history revisions: %+v", hist.Revisions)
	}
	foundSecretSet := false
	for _, ch := range hist.Revisions[1].Changes {
		if ch.Field == "captcha.secret_key" && ch.Status == "set" && ch.Before == nil && ch.After == nil {
			foundSecretSet = true
		}
	}
	if !foundSecretSet {
		t.Fatalf("expected redacted captcha.secret_key set diff in rev 1, got %+v", hist.Revisions[1].Changes)
	}

	// Graceful metadata 403 degradation in History.
	src.metaDenied = true
	degradedHist, err := cache.History(t.Context(), 10)
	if err != nil {
		t.Fatal(err)
	}
	if !degradedHist.MetadataDegraded || len(degradedHist.Revisions) != 1 || degradedHist.Revisions[0].Revision != 2 {
		t.Fatalf("expected degraded single-revision history on 403, got %+v", degradedHist)
	}
}

func TestGenerateSolanaCrankerTransitAndKVFallback(t *testing.T) {
	t.Run("vault_transit", func(t *testing.T) {
		src := &memSource{}
		transit := &fakeTransit{available: true}
		cache := NewCache(slog.New(slog.DiscardHandler), billing.DefaultConfig(), nil, src)
		defer cache.Close()
		cache.SetTransit(transit)

		state, err := cache.GenerateSolanaCranker(t.Context(), billing.GenerateSolanaCrankerParams{
			KeyName: "cranker-prod-1",
			Reason:  "arm rebilling",
		}, billing.DeploymentConfigAudit{Actor: "root-op"})
		if err != nil {
			t.Fatal(err)
		}
		if !state.Effective.SolanaRebillingArmed || !state.Effective.VaultTransitAvailable {
			t.Fatalf("expected transit available & rebilling armed: %+v", state.Effective)
		}
		if len(state.Effective.Solana.Crankers) != 1 {
			t.Fatalf("expected 1 cranker, got %+v", state.Effective.Solana.Crankers)
		}
		c := state.Effective.Solana.Crankers[0]
		if c.Mode != config.CrankerVaultTransit || c.Key != "cranker-prod-1" || c.PublicKey == "" {
			t.Fatalf("unexpected transit cranker: %+v", c)
		}
	})

	t.Run("kv_only_local_keypair_fallback", func(t *testing.T) {
		src := &memSource{}
		transit := &fakeTransit{available: false}
		cache := NewCache(slog.New(slog.DiscardHandler), billing.DefaultConfig(), nil, src)
		defer cache.Close()
		cache.SetTransit(transit)

		state, err := cache.GenerateSolanaCranker(t.Context(), billing.GenerateSolanaCrankerParams{}, billing.DeploymentConfigAudit{Actor: "root-op"})
		if err != nil {
			t.Fatal(err)
		}
		if !state.Effective.SolanaRebillingArmed || state.Effective.VaultTransitAvailable {
			t.Fatalf("expected rebilling armed via KV fallback: %+v", state.Effective)
		}
		c := state.Effective.Solana.Crankers[0]
		if c.Mode != config.CrankerLocalKeypair || !c.PrivateKeySet || c.PublicKey == "" {
			t.Fatalf("unexpected local_keypair cranker: %+v", c)
		}
		raw, _ := json.Marshal(state)
		if strings.Contains(string(raw), cache.Effective().Solana.Crankers[0].PrivateKey) {
			t.Fatal("private key leaked in GenerateSolanaCranker response")
		}
	})

	t.Run("refused_when_locked", func(t *testing.T) {
		src := &memSource{}
		pins := map[string]config.LockSource{config.LockKeySolanaCrankers: config.LockSourceEnv}
		cache := NewCache(slog.New(slog.DiscardHandler), billing.DefaultConfig(), pins, src)
		defer cache.Close()

		_, err := cache.GenerateSolanaCranker(t.Context(), billing.GenerateSolanaCrankerParams{}, billing.DeploymentConfigAudit{Actor: "root-op"})
		var locked *LockedError
		if !errors.As(err, &locked) {
			t.Fatalf("expected LockedError, got %v", err)
		}
	})

	t.Run("duplicate_transit_key_checked_before_create", func(t *testing.T) {
		src := &memSource{}
		transit := &fakeTransit{available: true}
		cache := NewCache(slog.New(slog.DiscardHandler), billing.DefaultConfig(), nil, src)
		defer cache.Close()
		cache.SetTransit(transit)

		if _, err := cache.GenerateSolanaCranker(t.Context(), billing.GenerateSolanaCrankerParams{
			KeyName: "dup-key",
		}, billing.DeploymentConfigAudit{Actor: "root-op"}); err != nil {
			t.Fatal(err)
		}
		callsAfterFirst := transit.createCalls
		_, err := cache.GenerateSolanaCranker(t.Context(), billing.GenerateSolanaCrankerParams{
			KeyName: "dup-key",
		}, billing.DeploymentConfigAudit{Actor: "root-op"})
		var valErr *ValidationError
		if !errors.As(err, &valErr) || valErr.Param != "key_name" {
			t.Fatalf("expected ValidationError on key_name, got %v", err)
		}
		if transit.createCalls != callsAfterFirst {
			t.Fatalf("CreateEd25519Key was called on duplicate key (%d vs %d)", transit.createCalls, callsAfterFirst)
		}
	})

	t.Run("transit_outage_maps_to_unavailable", func(t *testing.T) {
		src := &memSource{}
		transit := &fakeTransit{available: true, createErr: vault.ErrUnavailable}
		cache := NewCache(slog.New(slog.DiscardHandler), billing.DefaultConfig(), nil, src)
		defer cache.Close()
		cache.SetTransit(transit)

		_, err := cache.GenerateSolanaCranker(t.Context(), billing.GenerateSolanaCrankerParams{
			KeyName: "outage-key",
		}, billing.DeploymentConfigAudit{Actor: "root-op"})
		if !errors.Is(err, ErrUnavailable) {
			t.Fatalf("expected ErrUnavailable, got %v", err)
		}
	})
}

func TestValidateDocumentRejectsTransitKeyPathTraversal(t *testing.T) {
	base := billing.DefaultConfig()
	for _, badKey := range []string{"../../sys/mounts", "a/b", "../key", ".hidden", "has space"} {
		err := ValidateDocument(&base, Document{
			Solana: &SolanaDoc{
				Crankers: []SolanaCrankerDoc{
					{Mode: config.CrankerVaultTransit, Key: badKey},
				},
			},
		})
		var valErr *ValidationError
		if !errors.As(err, &valErr) {
			t.Errorf("ValidateDocument(%q) = %v, want ValidationError", badKey, err)
		}
	}
}

func TestPCIComplianceSAQDUpgradeRequiresAttestationAndReason(t *testing.T) {
	src := &memSource{}
	cache := NewCache(slog.New(slog.DiscardHandler), billing.DefaultConfig(), nil, src)
	defer cache.Close()

	saqD := billing.PCIComplianceSAQD
	saqA := billing.PCIComplianceSAQA

	// Missing attest_saq_d is rejected.
	_, err := cache.Update(t.Context(), billing.UpdateDeploymentConfigurationParams{
		PCICompliance: &saqD,
		Reason:        "upgrade",
	}, billing.DeploymentConfigAudit{Actor: "op"})
	var valErr *ValidationError
	if !errors.As(err, &valErr) || valErr.Param != "attest_saq_d" {
		t.Fatalf("expected ValidationError(attest_saq_d), got %v", err)
	}

	// Missing reason is rejected even with attest_saq_d=true.
	_, err = cache.Update(t.Context(), billing.UpdateDeploymentConfigurationParams{
		PCICompliance: &saqD,
		AttestSAQD:    true,
	}, billing.DeploymentConfigAudit{Actor: "op"})
	if !errors.As(err, &valErr) || valErr.Param != "reason" {
		t.Fatalf("expected ValidationError(reason), got %v", err)
	}

	// Both attest_saq_d=true and non-empty reason succeeds.
	st, err := cache.Update(t.Context(), billing.UpdateDeploymentConfigurationParams{
		PCICompliance: &saqD,
		AttestSAQD:    true,
		Reason:        "PCI QSA attested SAQ-D environment",
	}, billing.DeploymentConfigAudit{Actor: "op"})
	if err != nil || st.Effective.PCICompliance != billing.PCIComplianceSAQD {
		t.Fatalf("SAQ-D upgrade failed: state=%+v err=%v", st, err)
	}

	// Staying on saq_d or downgrading to saq_a does not require attest_saq_d.
	if _, err := cache.Update(t.Context(), billing.UpdateDeploymentConfigurationParams{
		PCICompliance: &saqD,
	}, billing.DeploymentConfigAudit{Actor: "op"}); err != nil {
		t.Fatalf("no-op saq_d update failed: %v", err)
	}
	if _, err := cache.Update(t.Context(), billing.UpdateDeploymentConfigurationParams{
		PCICompliance: &saqA,
	}, billing.DeploymentConfigAudit{Actor: "op"}); err != nil {
		t.Fatalf("downgrade to saq_a failed: %v", err)
	}
}

func TestHistoryDeletedDestroyedBaseline(t *testing.T) {
	src := &memSource{
		deleted:   map[int64]bool{},
		destroyed: map[int64]bool{},
	}
	cache := NewCache(slog.New(slog.DiscardHandler), billing.DefaultConfig(), nil, src)
	defer cache.Close()

	// Write 4 revisions: v1 sets webhook=100, v2 sets webhook=200, v3 sets webhook=300, v4 sets webhook=400.
	for _, rpm := range []int{100, 200, 300, 400} {
		v := rpm
		if _, err := cache.Update(t.Context(), billing.UpdateDeploymentConfigurationParams{
			RateLimits: &billing.RateLimitsPatch{
				Webhook: &billing.EffectiveRateLimit{RequestsPerMinute: v},
			},
		}, billing.DeploymentConfigAudit{Actor: "op"}); err != nil {
			t.Fatal(err)
		}
	}

	// Case 1: v2 deleted, v3 destroyed; History(limit=2) returns [v4, v3] and scans back to v1 as baseline for v4.
	src.deleted[2] = true
	src.destroyed[3] = true
	hist, err := cache.History(t.Context(), 2)
	if err != nil {
		t.Fatal(err)
	}
	if len(hist.Revisions) != 2 || hist.Revisions[0].Revision != 4 || hist.Revisions[1].Revision != 3 {
		t.Fatalf("unexpected revisions: %+v", hist.Revisions)
	}
	if len(hist.Revisions[0].Changes) != 1 {
		t.Fatalf("expected 1 diff on v4 against v1, got %+v", hist.Revisions[0].Changes)
	}
	ch := hist.Revisions[0].Changes[0]
	if ch.Field != "rate_limits.webhook" || ch.Status != "changed" || ch.Before != 100 || ch.After != 400 {
		t.Fatalf("expected changed 100->400 against v1 baseline, got %+v", ch)
	}

	// Case 2: v1 also destroyed -> no surviving baseline before v4; Changes must be empty (not bogus "set").
	src.destroyed[1] = true
	hist2, err := cache.History(t.Context(), 2)
	if err != nil {
		t.Fatal(err)
	}
	if len(hist2.Revisions[0].Changes) != 0 {
		t.Fatalf("expected empty Changes when all earlier versions are deleted/destroyed, got %+v", hist2.Revisions[0].Changes)
	}
}

func TestExportYAMLSpecialScalarsRoundTrip(t *testing.T) {
	src := &memSource{}
	base := billing.DefaultConfig()
	base.Vault.KVMount = "secret"
	cache := NewCache(slog.New(slog.DiscardHandler), base, nil, src)
	defer cache.Close()

	for _, tc := range []struct {
		siteKey  string
		tenantID string
	}{
		{"12345", "0x1234"},
		{"yes", "true"},
		{"null", "on"},
		{"-dash", "[bracket]"},
		{"*star", "@at"},
		{"a:b#c", "!bang:val"},
	} {
		provider := "turnstile"
		site := tc.siteKey
		secret := "sec"
		tenant := tc.tenantID
		if _, err := cache.Update(t.Context(), billing.UpdateDeploymentConfigurationParams{
			Captcha:   &billing.CaptchaPatch{Provider: &provider, SiteKey: &site, SecretKey: &secret},
			CardVault: &billing.CardVaultPatch{TenantID: &tenant},
		}, billing.DeploymentConfigAudit{Actor: "op"}); err != nil {
			t.Fatalf("update (%q, %q): %v", tc.siteKey, tc.tenantID, err)
		}
		raw, err := cache.ExportYAML(t.Context(), true)
		if err != nil {
			t.Fatal(err)
		}
		var parsed struct {
			Captcha struct {
				SiteKey any `yaml:"site_key"`
			} `yaml:"captcha"`
			CardVault struct {
				TenantID any `yaml:"tenant_id"`
			} `yaml:"card_vault"`
		}
		if err := yaml.Unmarshal(raw, &parsed); err != nil {
			t.Fatalf("yaml.Unmarshal failed for (%q, %q): %v\n%s", tc.siteKey, tc.tenantID, err, string(raw))
		}
		gotSite, ok := parsed.Captcha.SiteKey.(string)
		if !ok || gotSite != tc.siteKey {
			t.Fatalf("site_key round-trip = %#v (%T), want string %q\n%s", parsed.Captcha.SiteKey, parsed.Captcha.SiteKey, tc.siteKey, string(raw))
		}
		gotTenant, ok := parsed.CardVault.TenantID.(string)
		if !ok || gotTenant != tc.tenantID {
			t.Fatalf("tenant_id round-trip = %#v (%T), want string %q\n%s", parsed.CardVault.TenantID, parsed.CardVault.TenantID, tc.tenantID, string(raw))
		}
	}
}

func TestStaleOnErrorAndInvalidOutOfBandIncident(t *testing.T) {
	src := &memSource{}
	cache := NewCache(slog.New(slog.DiscardHandler), billing.DefaultConfig(), nil, src)
	defer cache.Close()

	var incidentsMu sync.Mutex
	var incidentLog []string
	cache.SetIncidentReporter(func(_ context.Context, reason string) {
		incidentsMu.Lock()
		incidentLog = append(incidentLog, reason)
		incidentsMu.Unlock()
	})

	saqD := billing.PCIComplianceSAQD
	if _, err := cache.Update(t.Context(), billing.UpdateDeploymentConfigurationParams{
		PCICompliance: &saqD,
		AttestSAQD:    true,
		Reason:        "test saq_d stale-on-error",
	}, billing.DeploymentConfigAudit{Actor: "op"}); err != nil {
		t.Fatal(err)
	}

	// Simulate brief Vault outage: last known good saq_d keeps serving!
	src.mu.Lock()
	src.loadErr = ErrUnavailable
	src.mu.Unlock()
	if err := cache.Reload(t.Context()); err == nil {
		t.Fatal("expected reload error during Vault outage")
	}
	if cache.Effective().PCICompliance != billing.PCIComplianceSAQD {
		t.Fatal("expected stale-on-error to keep serving saq_d")
	}

	// Simulate invalid out-of-band document with bootstrap key in Vault:
	// keeps serving last known good and raises incident.
	src.mu.Lock()
	src.loadErr = nil
	src.rawOverride = json.RawMessage(`{"schema_version":1,"config":{"database":{"schema":"evil"}}}`)
	src.mu.Unlock()

	if err := cache.Reload(t.Context()); err == nil {
		t.Fatal("expected invalid out-of-band Vault document to fail reload")
	}
	if cache.Effective().PCICompliance != billing.PCIComplianceSAQD {
		t.Fatal("expected invalid doc to keep serving last known good saq_d")
	}
	incidentsMu.Lock()
	if len(incidentLog) != 1 || incidentLog[0] == "" {
		t.Fatalf("expected config.invalid incident raised, got %+v", incidentLog)
	}
	incidentsMu.Unlock()

	// Recover with valid document: incident resolves!
	src.mu.Lock()
	src.rawOverride = nil
	src.mu.Unlock()
	if err := cache.Reload(t.Context()); err != nil {
		t.Fatal(err)
	}
	incidentsMu.Lock()
	if len(incidentLog) != 2 || incidentLog[1] != "" {
		t.Fatalf("expected config.invalid incident resolved, got %+v", incidentLog)
	}
	incidentsMu.Unlock()
}

func TestCacheConcurrentRace(t *testing.T) {
	src := &memSource{}
	cache := NewCache(slog.New(slog.DiscardHandler), billing.DefaultConfig(), nil, src)
	defer cache.Close()

	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for j := 0; j < 25; j++ {
				_ = cache.Effective()
				_, _ = cache.State(t.Context())
				if id%2 == 0 {
					rpm := id*100 + j
					_, _ = cache.Update(t.Context(), billing.UpdateDeploymentConfigurationParams{
						RateLimits: &billing.RateLimitsPatch{
							Webhook: &billing.EffectiveRateLimit{RequestsPerMinute: rpm},
						},
					}, billing.DeploymentConfigAudit{Actor: "race"})
				} else {
					_ = cache.Reload(t.Context())
				}
			}
		}(i)
	}
	wg.Wait()
}

func TestVaultSourceIntegration(t *testing.T) {
	vt := vaulttest.New(t)
	kv := vault.NewKVv2Adapter(vt.Client(), vt.Mount)
	vs, err := NewVaultSource(kv, "openrails")
	if err != nil {
		t.Fatal(err)
	}
	cache := NewCache(slog.New(slog.DiscardHandler), billing.DefaultConfig(), nil, vs)
	defer cache.Close()

	saqD := billing.PCIComplianceSAQD
	rev0 := int64(0)
	st1, err := cache.Update(t.Context(), billing.UpdateDeploymentConfigurationParams{
		ExpectedRevision: &rev0,
		PCICompliance:    &saqD,
		AttestSAQD:       true,
		Reason:           "vault integration rev 1",
	}, billing.DeploymentConfigAudit{Actor: "tester", Source: "api"})
	if err != nil {
		t.Fatal(err)
	}
	if st1.Revision != 1 || st1.Effective.PCICompliance != billing.PCIComplianceSAQD {
		t.Fatalf("unexpected rev 1: %+v", st1)
	}

	st2, err := cache.GenerateSolanaCranker(t.Context(), billing.GenerateSolanaCrankerParams{
		ExpectedRevision: &st1.Revision,
	}, billing.DeploymentConfigAudit{Actor: "tester", Source: "api"})
	if err != nil {
		t.Fatal(err)
	}
	if st2.Revision != 2 || !st2.Effective.SolanaRebillingArmed {
		t.Fatalf("unexpected rev 2: %+v", st2)
	}

	hist, err := cache.History(t.Context(), 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(hist.Revisions) != 2 || hist.Revisions[0].Revision != 2 || hist.Revisions[1].Revision != 1 {
		t.Fatalf("unexpected Vault history: %+v", hist)
	}
}

type blockingReloadSource struct {
	memSource
	blocked atomic.Bool
	started chan struct{}
	release chan struct{}
}

func (s *blockingReloadSource) Load(ctx context.Context) (Stored, error) {
	stored, err := s.memSource.Load(ctx)
	if s.blocked.CompareAndSwap(false, true) {
		close(s.started)
		<-s.release
	}
	return stored, err
}

func TestCacheStaleReloadNeverRollsBackUpdate(t *testing.T) {
	src := &blockingReloadSource{
		started: make(chan struct{}),
		release: make(chan struct{}),
	}
	// Seed rev 1 with webhook=111.
	rev1 := 111
	_, err := src.memSource.Put(t.Context(), Envelope{
		SchemaVersion: SchemaVersion,
		Config: Document{
			RateLimits: &RateLimitsDoc{
				Webhook: &billing.EffectiveRateLimit{RequestsPerMinute: rev1},
			},
		},
	}, 0)
	if err != nil {
		t.Fatal(err)
	}

	cache := NewCache(slog.New(slog.DiscardHandler), billing.DefaultConfig(), nil, src)
	defer cache.Close()

	var hookMu sync.Mutex
	var observed []int
	cache.OnChange(func(_ context.Context, eff *billing.Config) {
		hookMu.Lock()
		observed = append(observed, eff.RateLimits.Webhook.RequestsPerMinute)
		hookMu.Unlock()
	})

	reloadDone := make(chan error, 1)
	go func() {
		reloadDone <- cache.Reload(t.Context())
	}()
	<-src.started

	// While Reload(rev 1) is blocked, Update writes rev 2 with webhook=222.
	rev1Expected := int64(1)
	st, err := cache.Update(t.Context(), billing.UpdateDeploymentConfigurationParams{
		ExpectedRevision: &rev1Expected,
		RateLimits: &billing.RateLimitsPatch{
			Webhook: &billing.EffectiveRateLimit{RequestsPerMinute: 222},
		},
	}, billing.DeploymentConfigAudit{Actor: "op"})
	if err != nil {
		t.Fatal(err)
	}
	if st.Revision != 2 || st.Effective.RateLimits.Webhook.RequestsPerMinute != 222 {
		t.Fatalf("unexpected rev 2 state: %+v", st)
	}

	// Release stale Reload(rev 1) and verify it does NOT roll back rev 2 or fire onChange with 111.
	close(src.release)
	if err := <-reloadDone; err != nil {
		t.Fatal(err)
	}
	if got := cache.Effective().RateLimits.Webhook.RequestsPerMinute; got != 222 {
		t.Fatalf("stale reload rolled back effective webhook rate limit: got %d, want 222", got)
	}
	hookMu.Lock()
	defer hookMu.Unlock()
	if len(observed) != 1 || observed[0] != 222 {
		t.Fatalf("expected onChange to see only [222], got %v", observed)
	}
}

func TestCacheCloseVsRefreshAsyncAndInvalidateRace(t *testing.T) {
	for iter := 0; iter < 40; iter++ {
		src := &memSource{}
		cache := NewCache(slog.New(slog.DiscardHandler), billing.DefaultConfig(), nil, src)
		cache.checkedUnixNano.Store(time.Now().Add(-2 * Recheck).UnixNano())

		var wg sync.WaitGroup
		for g := 0; g < 4; g++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				for i := 0; i < 10; i++ {
					cache.Invalidate()
					_ = cache.Effective()
				}
			}()
		}
		cache.Close()
		// Repeated Close and post-Close Invalidate must be no-ops without panics.
		cache.Invalidate()
		cache.Close()
		wg.Wait()
	}
}

func TestCacheInvalidateNeverLosesWakeup(t *testing.T) {
	src := &memSource{}
	cache := NewCache(slog.New(slog.DiscardHandler), billing.DefaultConfig(), nil, src)
	defer cache.Close()

	for i := 1; i <= 5; i++ {
		_, err := src.Put(t.Context(), Envelope{
			SchemaVersion: SchemaVersion,
			Config: Document{
				RateLimits: &RateLimitsDoc{
					Webhook: &billing.EffectiveRateLimit{RequestsPerMinute: i * 10},
				},
			},
		}, int64(i-1))
		if err != nil {
			t.Fatal(err)
		}
		cache.Invalidate()
	}

	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if cache.Effective().RateLimits.Webhook.RequestsPerMinute == 50 {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("Invalidate lost wakeup: webhook rate limit = %d, want 50", cache.Effective().RateLimits.Webhook.RequestsPerMinute)
}

func TestCacheExportYAMLPropagatesVaultAndValidationErrors(t *testing.T) {
	t.Run("vault_unavailable", func(t *testing.T) {
		src := &memSource{
			loadErr: fmt.Errorf("%w: https://vault.internal:8200/v1/secret/data/openrails/deployment 403 permission denied", ErrUnavailable),
		}
		cache := NewCache(slog.New(slog.DiscardHandler), billing.DefaultConfig(), nil, src)
		defer cache.Close()

		_, err := cache.ExportYAML(t.Context(), true)
		if !errors.Is(err, ErrUnavailable) {
			t.Fatalf("ExportYAML error = %v, want ErrUnavailable", err)
		}
	})

	t.Run("malformed_vault_document", func(t *testing.T) {
		src := &memSource{
			rawOverride: []byte(`{"schema_version":1,"config":{"bogus_unknown":true}}`),
		}
		cache := NewCache(slog.New(slog.DiscardHandler), billing.DefaultConfig(), nil, src)
		defer cache.Close()

		_, err := cache.ExportYAML(t.Context(), false)
		var valErr *ValidationError
		if !errors.As(err, &valErr) {
			t.Fatalf("ExportYAML error = %v, want *ValidationError", err)
		}
	})
}

func TestValidateDocumentRejectsCardVaultTraversal(t *testing.T) {
	base := billing.DefaultConfig()
	base.Vault.KVMount = "secret"

	for _, badTenant := range []string{".", "..", "a/b", `a\b`, "a?x=1", "a#frag", "a%2fb", "a b", "tenant..1"} {
		err := ValidateDocument(&base, Document{
			CardVault: &CardVaultDoc{TenantID: badTenant},
		})
		if err == nil {
			t.Errorf("ValidateDocument accepted invalid card_vault.tenant_id %q", badTenant)
		}
	}
	for _, badMount := range []string{".", "..", "secret/../other", `secret\other`, "secret?x=1", "secret#frag", "secret%20a", "secret a"} {
		err := ValidateDocument(&base, Document{
			CardVault: &CardVaultDoc{TenantID: "good-tenant", KVMount: badMount},
		})
		if err == nil {
			t.Errorf("ValidateDocument accepted invalid card_vault.kv_mount %q", badMount)
		}
	}
}

func TestGenerateSolanaCrankerExplicitKeyNameRefusesDowngrade(t *testing.T) {
	t.Run("nil_transit_refuses_explicit_key_name", func(t *testing.T) {
		src := &memSource{}
		cache := NewCache(slog.New(slog.DiscardHandler), billing.DefaultConfig(), nil, src)
		defer cache.Close()

		_, err := cache.GenerateSolanaCranker(t.Context(), billing.GenerateSolanaCrankerParams{
			KeyName: "my-explicit-cranker",
		}, billing.DeploymentConfigAudit{Actor: "op"})
		if !errors.Is(err, ErrUnavailable) {
			t.Fatalf("expected ErrUnavailable when transit is nil with explicit key_name, got %v", err)
		}
		if len(cache.Effective().Solana.Crankers) != 0 {
			t.Fatalf("expected no local_keypair fallback created, got %+v", cache.Effective().Solana.Crankers)
		}
	})

	t.Run("unavailable_transit_refuses_explicit_key_name", func(t *testing.T) {
		src := &memSource{}
		cache := NewCache(slog.New(slog.DiscardHandler), billing.DefaultConfig(), nil, src)
		defer cache.Close()
		cache.SetTransit(&fakeTransit{createErr: vault.ErrTransitUnavailable})

		_, err := cache.GenerateSolanaCranker(t.Context(), billing.GenerateSolanaCrankerParams{
			KeyName: "my-explicit-cranker",
		}, billing.DeploymentConfigAudit{Actor: "op"})
		if !errors.Is(err, ErrUnavailable) {
			t.Fatalf("expected ErrUnavailable when transit returns ErrTransitUnavailable with explicit key_name, got %v", err)
		}
		if len(cache.Effective().Solana.Crankers) != 0 {
			t.Fatalf("expected no local_keypair fallback created, got %+v", cache.Effective().Solana.Crankers)
		}
	})
}

func TestCacheDegradedVaultReasonSanitized(t *testing.T) {
	src := &memSource{
		loadErr: fmt.Errorf("%w: Get https://vault.internal.corp:8200/v1/secret/data/openrails/deployment: dial tcp 10.0.0.9:8200: refused", vault.ErrUnavailable),
	}
	cache := NewCache(slog.New(slog.DiscardHandler), billing.DefaultConfig(), nil, src)
	defer cache.Close()

	st, err := cache.State(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	got := st.Degraded["vault"]
	if got == "" {
		t.Fatal("expected Degraded[vault] to be populated")
	}
	if strings.Contains(got, "vault.internal.corp") || strings.Contains(got, "8200") || strings.Contains(got, "10.0.0.9") {
		t.Fatalf("Degraded[vault] leaked internal Vault details: %q", got)
	}
}

func TestCacheSolanaArmedFuncOverridesCount(t *testing.T) {
	src := &memSource{}
	cache := NewCache(slog.New(slog.DiscardHandler), billing.DefaultConfig(), nil, src)
	defer cache.Close()

	st, err := cache.GenerateSolanaCranker(t.Context(), billing.GenerateSolanaCrankerParams{}, billing.DeploymentConfigAudit{Actor: "op"})
	if err != nil {
		t.Fatal(err)
	}
	if !st.Effective.SolanaRebillingArmed {
		t.Fatal("expected armed=true before override")
	}
	cache.SetSolanaArmedFunc(func() bool { return false })
	st2, err := cache.State(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if st2.Effective.SolanaRebillingArmed {
		t.Fatal("expected SolanaRebillingArmed=false when runtime armed callback reports false")
	}
}

func TestGenerateSolanaCrankerInheritsBaseCrankers(t *testing.T) {
	base := billing.DefaultConfig()
	baseKey, err := solanago.NewRandomPrivateKey()
	if err != nil {
		t.Fatal(err)
	}
	base.Solana.Crankers = []billing.SolanaCrankerConfig{
		{Mode: config.CrankerLocalKeypair, PrivateKey: baseKey.String()},
	}
	src := &memSource{}
	cache := NewCache(slog.New(slog.DiscardHandler), base, nil, src)
	defer cache.Close()

	st, err := cache.GenerateSolanaCranker(t.Context(), billing.GenerateSolanaCrankerParams{}, billing.DeploymentConfigAudit{Actor: "op"})
	if err != nil {
		t.Fatal(err)
	}
	if len(st.Effective.Solana.Crankers) != 2 {
		t.Fatalf("expected 2 crankers (inherited base + generated), got %d: %+v", len(st.Effective.Solana.Crankers), st.Effective.Solana.Crankers)
	}
	if st.Effective.Solana.Crankers[0].PublicKey != baseKey.PublicKey().String() {
		t.Fatalf("expected first cranker to preserve base key %s, got %s", baseKey.PublicKey().String(), st.Effective.Solana.Crankers[0].PublicKey)
	}
}

func TestSolanaOwnersLockIndependentOfCrankers(t *testing.T) {
	base := billing.DefaultConfig()
	base.Solana.Owners = []billing.SolanaCrankerConfig{
		{Mode: config.CrankerVaultTransit, Key: "plan-owner-key"},
	}
	pins := map[string]config.LockSource{
		config.LockKeySolanaOwners: config.LockSourceConfigFile,
	}
	src := &memSource{}
	cache := NewCache(slog.New(slog.DiscardHandler), base, pins, src)
	defer cache.Close()

	// Attempting to patch locked solana.owners fails with LockedError.
	ownerPatch := []billing.SolanaCrankerInput{{Mode: config.CrankerVaultTransit, Key: "other-owner"}}
	_, err := cache.Update(t.Context(), billing.UpdateDeploymentConfigurationParams{
		Solana: &billing.SolanaPatch{Owners: &ownerPatch},
	}, billing.DeploymentConfigAudit{Actor: "op"})
	var lockErr *LockedError
	if !errors.As(err, &lockErr) || lockErr.Fields[config.LockKeySolanaOwners].Source != string(config.LockSourceConfigFile) {
		t.Fatalf("expected LockedError for solana.owners, got %v", err)
	}

	// Updating unlocked solana.crankers succeeds and preserves pinned solana.owners.
	hotKey, err := solanago.NewRandomPrivateKey()
	if err != nil {
		t.Fatal(err)
	}
	crankerPatch := []billing.SolanaCrankerInput{{Mode: config.CrankerLocalKeypair, PrivateKey: hotKey.String()}}
	st, err := cache.Update(t.Context(), billing.UpdateDeploymentConfigurationParams{
		Solana: &billing.SolanaPatch{Crankers: &crankerPatch},
	}, billing.DeploymentConfigAudit{Actor: "op"})
	if err != nil {
		t.Fatalf("update solana.crankers failed: %v", err)
	}
	if len(st.Effective.Solana.Owners) != 1 || st.Effective.Solana.Owners[0].Key != "plan-owner-key" {
		t.Fatalf("expected pinned solana.owners preserved, got %+v", st.Effective.Solana.Owners)
	}
	if len(st.Effective.Solana.Crankers) != 1 || st.Effective.Solana.Crankers[0].PublicKey != hotKey.PublicKey().String() {
		t.Fatalf("expected updated solana.crankers, got %+v", st.Effective.Solana.Crankers)
	}
	exported, err := cache.ExportYAML(t.Context(), false)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(exported), "owners: # source: config_file") || !strings.Contains(string(exported), "crankers: # source: vault") {
		t.Fatalf("unexpected ExportYAML:\n%s", string(exported))
	}
}

func TestOutboundIPsUpdateValidateLockExportAndHistory(t *testing.T) {
	base := billing.DefaultConfig()
	src := &memSource{}
	cache := NewCache(slog.New(slog.DiscardHandler), base, nil, src)
	defer cache.Close()

	// Invalid entries fail with ValidationError naming outbound_ips.
	for _, bad := range [][]string{{"0.0.0.0"}, {"::"}, {"0.0.0.0/0"}, {"not-an-ip"}} {
		ips := bad
		_, err := cache.Update(t.Context(), billing.UpdateDeploymentConfigurationParams{
			OutboundIPs: &ips,
		}, billing.DeploymentConfigAudit{Actor: "op"})
		var valErr *ValidationError
		if !errors.As(err, &valErr) || valErr.Param != "outbound_ips" {
			t.Fatalf("Update(outbound_ips=%v) = %v, want ValidationError(outbound_ips)", bad, err)
		}
	}

	// Valid entries are normalized, deduplicated, served in Effective, exported, and diffed in History.
	ips := []string{" 203.0.113.10 ", "198.51.100.7/24", "203.0.113.10", "2001:0db8::0001"}
	st, err := cache.Update(t.Context(), billing.UpdateDeploymentConfigurationParams{
		OutboundIPs: &ips,
		Reason:      "Set NAT gateway egress IPs",
	}, billing.DeploymentConfigAudit{Actor: "op"})
	if err != nil {
		t.Fatalf("Update outbound_ips failed: %v", err)
	}
	want := []string{"203.0.113.10", "198.51.100.0/24", "2001:db8::1"}
	if len(st.Effective.OutboundIPs) != len(want) {
		t.Fatalf("Effective.OutboundIPs = %v, want %v", st.Effective.OutboundIPs, want)
	}
	for i := range want {
		if st.Effective.OutboundIPs[i] != want[i] || cache.Effective().OutboundIPs[i] != want[i] {
			t.Fatalf("OutboundIPs[%d] = (%q, %q), want %q", i, st.Effective.OutboundIPs[i], cache.Effective().OutboundIPs[i], want[i])
		}
	}

	exported, err := cache.ExportYAML(t.Context(), false)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(exported), "outbound_ips: # source: vault") || !strings.Contains(string(exported), "- \"203.0.113.10\"") {
		t.Fatalf("unexpected ExportYAML:\n%s", string(exported))
	}

	// Clearing outbound_ips with an empty slice clears the effective list.
	empty := []string{}
	st, err = cache.Update(t.Context(), billing.UpdateDeploymentConfigurationParams{
		ExpectedRevision: &st.Revision,
		OutboundIPs:      &empty,
		Reason:           "Clear static egress IPs",
	}, billing.DeploymentConfigAudit{Actor: "op"})
	if err != nil {
		t.Fatalf("Clear outbound_ips failed: %v", err)
	}
	if len(st.Effective.OutboundIPs) != 0 {
		t.Fatalf("expected cleared outbound_ips, got %v", st.Effective.OutboundIPs)
	}

	hist, err := cache.History(t.Context(), 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(hist.Revisions) != 2 {
		t.Fatalf("expected 2 revisions, got %d", len(hist.Revisions))
	}
	if len(hist.Revisions[0].Changes) != 1 || hist.Revisions[0].Changes[0].Field != "outbound_ips" || hist.Revisions[0].Changes[0].Status != "cleared" {
		t.Fatalf("unexpected latest revision changes: %+v", hist.Revisions[0].Changes)
	}
	if len(hist.Revisions[1].Changes) != 1 || hist.Revisions[1].Changes[0].Field != "outbound_ips" || hist.Revisions[1].Changes[0].Status != "set" {
		t.Fatalf("unexpected initial revision changes: %+v", hist.Revisions[1].Changes)
	}

	// Pinned outbound_ips refuses edits with LockedError and flags vault_shadowed.
	pinnedBase := billing.DefaultConfig()
	pinnedBase.OutboundIPs = []string{"203.0.113.99"}
	pinnedSrc := &memSource{}
	_, _ = pinnedSrc.Put(t.Context(), Envelope{
		SchemaVersion: SchemaVersion,
		Config:        Document{OutboundIPs: &want},
	}, 0)
	pinnedCache := NewCache(slog.New(slog.DiscardHandler), pinnedBase, map[string]config.LockSource{
		config.LockKeyOutboundIPs: config.LockSourceEnv,
	}, pinnedSrc)
	defer pinnedCache.Close()

	pinnedState, err := pinnedCache.State(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if len(pinnedState.Effective.OutboundIPs) != 1 || pinnedState.Effective.OutboundIPs[0] != "203.0.113.99" {
		t.Fatalf("expected pinned base outbound_ips, got %v", pinnedState.Effective.OutboundIPs)
	}
	if !pinnedState.VaultShadowed[config.LockKeyOutboundIPs] {
		t.Fatalf("expected outbound_ips to be marked vault_shadowed, got %+v", pinnedState.VaultShadowed)
	}
	if pinnedState.Locks[config.LockKeyOutboundIPs].Source != string(config.LockSourceEnv) {
		t.Fatalf("expected env lock on outbound_ips, got %+v", pinnedState.Locks)
	}
	_, err = pinnedCache.Update(t.Context(), billing.UpdateDeploymentConfigurationParams{
		OutboundIPs: &want,
	}, billing.DeploymentConfigAudit{Actor: "op"})
	var lockErr *LockedError
	if !errors.As(err, &lockErr) || lockErr.Fields[config.LockKeyOutboundIPs].Source != string(config.LockSourceEnv) {
		t.Fatalf("expected LockedError for outbound_ips, got %v", err)
	}
}
