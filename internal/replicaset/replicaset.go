// Package replicaset is the one logical replica set of a billing database:
// every process running OpenRails on it, embedded or standalone. Replicas
// never talk to each other; the database coordinates them (River's leader
// and unique jobs, row locks and unique indexes, the provider intents'
// claim). Each registers in billing.replicas and reports what the others
// must share: its OpenRails version, Redis, event store and each merchant's
// configuration. While live replicas disagree on one, the provider writes
// that depend on it wait (GetMerchantControls' replicas_disagree).
package replicaset

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"reflect"
	"runtime/debug"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/open-rails/openrails/internal/incidents"

	"github.com/goccy/go-yaml"
	"github.com/google/uuid"
	"github.com/redis/go-redis/v9"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/config"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/logx"
	"github.com/open-rails/openrails/internal/shared/uuidutil"
)

const (
	// Beat is how often a replica renews its row and rereads its Redis.
	Beat = 15 * time.Second
	// Live is how recently a replica beat to count (SQL: interval '1 minute').
	Live = time.Minute
	// Settle is how long a value is reported before it counts (SQL: interval
	// '5 minutes'): a rolling deploy or a Redis flush settles within it.
	Settle = 5 * time.Minute
	// RedisKey holds the id of the Redis a replica uses: set once with SET NX,
	// so every replica on one Redis reads the same id, a flushed one gets a
	// new id they all read, and another Redis keeps its own.
	RedisKey = "openrails:replica_set:redis"
	// IncidentType is raised for the deployment while its replicas disagree,
	// and on each declared merchant whose provider writes wait for them.
	IncidentType = incidents.ReplicasDisagree
	none         = "none"
)

// Member is this process's place in the replica set.
type Member struct {
	ID                    uuid.UUID
	Version               string
	EventStore            string
	MerchantConfigDefault string
	PublicURL             string

	vault string
	rdb   redis.UniversalClient
	log   *slog.Logger

	mu    sync.Mutex
	redis *string // the last id read; nil before one is
	// configs are the declared merchants' configuration by slug: a document's
	// fingerprint, or the Vault source.
	configs map[string]string
}

// Config is what a member reports. VaultSource is vault:<mount>/<scope
// prefix> when Vault serves merchant configuration, else empty.
type Config struct {
	Declarations []billing.MerchantDeclaration
	VaultSource  string
	Redis        redis.UniversalClient
	// EventStore is the event store's id; empty without one.
	EventStore string
	PublicURL  string
	Log        *slog.Logger
}

// NewMember is this process's member.
func NewMember(c Config) *Member {
	m := &Member{ID: uuidutil.NewV7(), Version: Version(), EventStore: c.EventStore, configs: map[string]string{},
		MerchantConfigDefault: "undeclared", PublicURL: strings.TrimSpace(c.PublicURL), vault: c.VaultSource, rdb: c.Redis, log: logx.Or(c.Log)}
	if m.EventStore == "" {
		m.EventStore = none
	}
	if c.VaultSource != "" {
		m.MerchantConfigDefault = c.VaultSource
	}
	docs := make(map[string]billing.MerchantDocument, len(c.Declarations))
	for _, d := range c.Declarations {
		key := billing.NormalizeMerchantSlug(d.Slug)
		if d.Environment == billing.MerchantEnvironmentTest {
			key += ":test"
		}
		docs[key] = d.MerchantDocument
	}
	m.Declare(docs)
	if c.Redis == nil {
		r := none
		m.redis = &r
	}
	return m
}

// Declare reports the merchants this process serves from docs, by slug: each
// its document's fingerprint, or with Vault serving merchant configuration,
// the Vault source. A standalone server declares its boot manifest's once it
// read them.
func (m *Member) Declare(docs map[string]billing.MerchantDocument) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for slug, doc := range docs {
		slug = billing.NormalizeMerchantSlug(slug)
		if doc.Environment == billing.MerchantEnvironmentTest && !strings.HasSuffix(slug, ":test") {
			slug += ":test"
		}
		if m.vault != "" {
			m.configs[slug] = m.vault
			continue
		}
		m.configs[slug] = Fingerprint(doc)
	}
}

// Version is the OpenRails module version this binary runs.
func Version() string {
	info, ok := debug.ReadBuildInfo()
	if !ok {
		return "unknown"
	}
	const path = "github.com/open-rails/openrails"
	mod := &info.Main
	if mod.Path != path {
		mod = nil
		for _, dep := range info.Deps {
			if dep.Path == path {
				mod = dep
				break
			}
		}
	}
	if mod == nil {
		return "unknown"
	}
	if mod.Replace != nil {
		mod = mod.Replace
	}
	if mod.Version == "" {
		return "(devel)"
	}
	return mod.Version
}

// Fingerprint is what replicas compare of a merchant's declared document,
// independent of the build that reads it: the digest of the document as its
// source declared it, or for one built in code, of its declared form, every
// unset field left out, so a field another build adds unset changes nothing.
// Credentials are included.
func Fingerprint(doc billing.MerchantDocument) string {
	if doc.SourceDigest != "" {
		return doc.SourceDigest
	}
	raw, err := yaml.Marshal(doc)
	if err != nil {
		return "unencodable"
	}
	var tree map[string]any
	if err := yaml.Unmarshal(raw, &tree); err != nil {
		return "unencodable"
	}
	delete(tree, "slug")
	digest, err := config.DocumentDigest(declaredOnly(tree))
	if err != nil {
		return "unencodable"
	}
	return digest
}

// declaredOnly is v without its unset values: zeros, empty mappings and
// lists.
func declaredOnly(v any) any {
	switch t := v.(type) {
	case map[string]any:
		out := map[string]any{}
		for k, e := range t {
			if e = declaredOnly(e); e != nil {
				out[k] = e
			}
		}
		if len(out) == 0 {
			return nil
		}
		return out
	case []any:
		var out []any
		for _, e := range t {
			if e = declaredOnly(e); e != nil {
				out = append(out, e)
			}
		}
		if len(out) == 0 {
			return nil
		}
		return out
	case nil:
		return nil
	}
	if reflect.ValueOf(v).IsZero() {
		return nil
	}
	return v
}

// Beat renews this member's row: its Redis's id read again (set when the
// Redis has none), and the stale rows of replicas that died deleted. A Redis
// that does not answer keeps the id last read.
func (m *Member) Beat(ctx context.Context, q *gen.Queries) error {
	redisID := m.readRedis(ctx)
	m.mu.Lock()
	configs, err := json.Marshal(m.configs)
	m.mu.Unlock()
	if err != nil {
		return err
	}
	var publicURL *string
	if m.PublicURL != "" {
		publicURL = &m.PublicURL
	}
	if err := q.BeatReplica(ctx, gen.BeatReplicaParams{ID: m.ID, Version: m.Version, Redis: redisID, EventStore: m.EventStore,
		MerchantConfigs: configs, MerchantConfigDefault: m.MerchantConfigDefault, PublicUrl: publicURL}); err != nil {
		return fmt.Errorf("replica heartbeat: %w", err)
	}
	if _, err := q.DeleteStaleReplicas(ctx); err != nil {
		return fmt.Errorf("delete stale replicas: %w", err)
	}
	return nil
}

func (m *Member) readRedis(ctx context.Context) *string {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.rdb == nil {
		return m.redis
	}
	rctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	id, err := m.rdb.Get(rctx, RedisKey).Result()
	if errors.Is(err, redis.Nil) {
		fresh := uuidutil.NewV7().String()
		if err = m.rdb.SetNX(rctx, RedisKey, fresh, 0).Err(); err == nil {
			id, err = m.rdb.Get(rctx, RedisKey).Result()
		}
	}
	if err != nil {
		m.log.DebugContext(ctx, "replica set: Redis unread; keeping the id last read", logx.Err(err))
		return m.redis
	}
	m.redis = &id
	return m.redis
}

// Leave deletes this member's row: a process that stops leaves at once.
func (m *Member) Leave(ctx context.Context, q *gen.Queries) error {
	return q.ForgetReplica(ctx, m.ID)
}

// Run beats every Beat until ctx ends.
func (m *Member) Run(ctx context.Context, q *gen.Queries) {
	t := time.NewTicker(Beat)
	defer t.Stop()
	failing := false
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		err := m.Beat(ctx, q)
		switch {
		case err != nil && !failing && ctx.Err() == nil:
			m.log.WarnContext(ctx, "replica set: heartbeat failed; retrying", logx.Err(err))
		case err == nil && failing:
			m.log.InfoContext(ctx, "replica set: heartbeat recovered")
		}
		failing = err != nil
	}
}

// Differences names what live replicas report differently from this one,
// settled or not: the boot check's view.
func (m *Member) Differences(live []gen.BillingReplica) []string {
	seen := map[string]bool{}
	var out []string
	add := func(what string) {
		if !seen[what] {
			seen[what] = true
			out = append(out, what)
		}
	}
	m.mu.Lock()
	mine, declared := m.redis, maps.Clone(m.configs)
	m.mu.Unlock()
	for _, r := range live {
		if r.ID == m.ID {
			continue
		}
		if r.Version != m.Version {
			add("OpenRails version (" + m.Version + " here, " + r.Version + " there)")
		}
		if mine != nil && r.Redis != nil && *r.Redis != *mine {
			add("Redis")
		}
		if r.EventStore != m.EventStore {
			add("event store")
		}
		var theirs map[string]string
		_ = json.Unmarshal(r.MerchantConfigs, &theirs)
		for _, slug := range slugs(declared, theirs) {
			if configOf(declared, m.MerchantConfigDefault, slug) != configOf(theirs, r.MerchantConfigDefault, slug) {
				add("merchant " + slug + "'s configuration")
			}
		}
	}
	return out
}

func configOf(configs map[string]string, fallback, slug string) string {
	if c, ok := configs[slug]; ok {
		return c
	}
	return fallback
}

func slugs(a, b map[string]string) []string {
	set := map[string]bool{}
	for s := range a {
		set[s] = true
	}
	for s := range b {
		set[s] = true
	}
	out := make([]string, 0, len(set))
	for s := range set {
		out = append(out, s)
	}
	sort.Strings(out)
	return out
}

// Report is the evidence a replica-set finding carries: what each live
// replica reports.
func Report(live []gen.BillingReplica, slug string) []map[string]any {
	out := make([]map[string]any, 0, len(live))
	for _, r := range live {
		var configs map[string]string
		_ = json.Unmarshal(r.MerchantConfigs, &configs)
		redisID := "unread"
		if r.Redis != nil {
			redisID = *r.Redis
		}
		out = append(out, map[string]any{"replica": r.ID.String(), "version": r.Version, "redis": redisID, "event_store": r.EventStore,
			"merchant_configuration": configOf(configs, r.MerchantConfigDefault, slug), "started_at": r.StartedAt.UTC(), "seen_at": r.SeenAt.UTC()})
	}
	return out
}

// Action is the finding's recommended action; held says the merchant's
// provider writes wait.
func Action(what string, held bool) string {
	if !held {
		return "The processes running OpenRails on this billing database run different builds: " + what +
			". Nothing waits, but a job only the newer build knows waits for a replica running it: deploy every replica to the same version."
	}
	return "The processes running OpenRails on this billing database disagree on its " + what +
		": every provider write of the merchant waits. Give every replica the same Redis, ClickHouse and merchant configuration " +
		"(or stop the one that differs); writes resume once they agree."
}

// UnconfiguredRedisReplicas returns how many live replicas run with no Redis
// configured (redis == "none" or empty) when more than one live replica shares
// this billing database and no live replica reports a configured or unread
// Redis. Single-replica setups and deployments using Redis return 0 (mixed
// Redis vs no-Redis is handled as a Redis disagreement).
func UnconfiguredRedisReplicas(live []gen.BillingReplica) int {
	if len(live) <= 1 {
		return 0
	}
	unconfigured := 0
	for _, r := range live {
		if r.Redis == nil {
			return 0
		}
		v := strings.TrimSpace(*r.Redis)
		if v == "" || v == none {
			unconfigured++
			continue
		}
		return 0
	}
	if unconfigured <= 1 {
		return 0
	}
	return unconfigured
}

// NoRedisWarning formats the non-holding multi-replica unconfigured-Redis
// warning label, or "" when n <= 1.
func NoRedisWarning(n int) string {
	if n <= 1 {
		return ""
	}
	return fmt.Sprintf("no Redis (%d replicas)", n)
}

// noRedisAction is the deployment incident's action while n replicas run
// with no Redis: each keeps its abuse state and gateway backoffs in its own
// memory.
func noRedisAction(n int) string {
	return fmt.Sprintf("%d replicas run OpenRails on this billing database with no Redis: each keeps its own rate limits, card-testing counts, "+
		"captcha challenges, lockouts, provider request pacing, and gateway 429 backoffs, so each limit is %d times looser. Give every replica the same Redis (redis.url, or Deps.Redis embedded), or run one replica.", n, n)
}

// Joined names what disagrees, in one phrase.
func Joined(parts ...string) string {
	var out []string
	for _, p := range parts {
		if p = strings.TrimSpace(p); p != "" {
			out = append(out, p)
		}
	}
	return strings.Join(out, ", ")
}
