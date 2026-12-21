//go:build integration

package critical_test

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	vaultapi "github.com/hashicorp/vault/api"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/embedded"
	internalengine "github.com/open-rails/openrails/internal/engine"
	"github.com/open-rails/openrails/internal/incidents"
	"github.com/open-rails/openrails/internal/merchantdocs"
	"github.com/open-rails/openrails/internal/modules/metrics"
	"github.com/open-rails/openrails/internal/nmimock"
	"github.com/open-rails/openrails/internal/vaulttest"
	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// configurationState is the engine's openrails_configuration probe: what it
// does not serve, with why.
func configurationState(t *testing.T, engine *embedded.Engine) error {
	t.Helper()
	return configurationProbe(t, engine).Check(t.Context())
}

// configurationProbe is the engine's openrails_configuration probe.
func configurationProbe(t *testing.T, engine *embedded.Engine) embedded.Probe {
	t.Helper()
	for _, p := range engine.Probes() {
		if p.Name == "openrails_configuration" {
			return p
		}
	}
	t.Fatal("no openrails_configuration probe")
	return embedded.Probe{}
}

func TestHostDeps(t *testing.T) {
	t.Run("OR-J04-S125/a-process-that-only-serves-is-ready-without-start", func(t *testing.T) {
		w := newWorld(t)
		// It queues through the producer New bound; the processes that run
		// the workers work what it queues.
		require.NoError(t, w.engine.Ready(t.Context()), "an embedded engine that only serves needs no Start")

		keys := t.TempDir()
		writeSigningKeys(t, keys)
		writeTOTPKey(t, keys)
		t.Cleanup(func() {
			_, err := w.pool.Exec(context.Background(), "DROP SCHEMA IF EXISTS "+pgx.Identifier{w.schema + "_auth"}.Sanitize()+" CASCADE")
			require.NoError(t, err)
		})
		listener, err := net.Listen("tcp", "127.0.0.1:0")
		require.NoError(t, err)
		port := listener.Addr().(*net.TCPAddr).Port
		require.NoError(t, listener.Close())
		cmd := hostCLICommand(t, w, map[string]any{"port": port, "public_url": criticalPublicURL,
			"auth": map[string]any{"keys": map[string]any{"path": keys}}}, "run-server", "--no-workers")
		log := &lockedBuffer{}
		cmd.Stdout, cmd.Stderr = log, log
		require.NoError(t, cmd.Start())
		t.Cleanup(func() { _ = cmd.Process.Kill(); _ = cmd.Wait() })
		serverURL := fmt.Sprintf("http://127.0.0.1:%d", port)
		client := &http.Client{Timeout: 5 * time.Second}
		readyStatus := func() int {
			response, err := client.Get(serverURL + "/health/ready")
			if err != nil {
				return 0
			}
			_ = response.Body.Close()
			return response.StatusCode
		}
		eventually(t, func() bool {
			return readyStatus() == http.StatusOK
		}, 90*time.Second, 200*time.Millisecond, "run-server --no-workers is ready: %s", log)

		// Block pricing lookups until all 30 standalone engine connections are held.
		merchants := pgx.Identifier{w.schema, "merchants"}.Sanitize()
		tx, err := w.pool.Begin(t.Context())
		require.NoError(t, err)
		var requests sync.WaitGroup
		requestCtx, cancel := context.WithCancel(t.Context())
		defer func() {
			cancel()
			_ = tx.Rollback(context.WithoutCancel(t.Context()))
			requests.Wait()
		}()
		_, err = tx.Exec(t.Context(), "LOCK TABLE "+merchants+" IN ACCESS EXCLUSIVE MODE")
		require.NoError(t, err)
		pricing, err := http.NewRequestWithContext(requestCtx, http.MethodGet, serverURL+"/v1/merchants/alpha/pricing", nil)
		require.NoError(t, err)
		for range 30 {
			requests.Go(func() {
				if response, err := http.DefaultClient.Do(pricing.Clone(requestCtx)); err == nil {
					_ = response.Body.Close()
				}
			})
		}
		eventually(t, func() bool {
			var blocked int
			err := w.pool.QueryRow(t.Context(), `
				SELECT count(*) FROM pg_locks
				JOIN pg_stat_activity USING (pid)
				WHERE relation = $1::regclass AND NOT granted
				  AND query LIKE '-- name: GetLiveMerchantBySlugAndEnvironment :one%'`, merchants).Scan(&blocked)
			require.NoError(t, err)
			return blocked == 30
		}, 10*time.Second, 20*time.Millisecond, "pricing requests hold the whole engine pool")
		require.Equal(t, http.StatusOK, readyStatus(), "PostgreSQL is reachable while the engine pool is full")
	})
	t.Run("OR-J04-S126/postgres-loss-fails-readiness-and-river-recovers-with-bounded-logs", func(t *testing.T) {
		w := newWorld(t)
		dsn, err := url.Parse(os.Getenv("OPENRAILS_CRITICAL_DSN"))
		require.True(t, err == nil && dsn.Host != "", "the PostgreSQL fixture uses a URL")
		target := dsn.Host
		proxy := newStorageLink(t, target)
		address := proxy.listener.Addr().String()
		dsn.Host = address
		keys := t.TempDir()
		writeSigningKeys(t, keys)
		writeTOTPKey(t, keys)
		serverURL, log, _ := runServer(t, w, keys, map[string]any{
			"database":   map[string]string{"url": dsn.String(), "schema": w.schema},
			"clickhouse": map[string]string{"url": "clickhouse://" + os.Getenv("OPENRAILS_CRITICAL_CLICKHOUSE_ADDR") + "/" + w.schema},
		})
		client := &http.Client{Timeout: 5 * time.Second}
		status := func(path string) int {
			response, err := client.Get(serverURL + path)
			if err != nil {
				return 0
			}
			_ = response.Body.Close()
			return response.StatusCode
		}
		eventually(t, func() bool { return status("/health/ready") == http.StatusOK }, 90*time.Second, 10*time.Millisecond, "the server is ready: %s", log)
		ready := time.Now()
		// It is ready only once its startup finished: losing PostgreSQL from
		// here on is an outage it rides out, not a failed start.
		var started time.Time
		eventually(t, func() bool {
			for line := range strings.Lines(log.String()) {
				var entry struct {
					Time time.Time
					Msg  string
				}
				if json.Unmarshal([]byte(line), &entry) == nil && entry.Msg == "OpenRails background work running" {
					started = entry.Time
					return true
				}
			}
			return false
		}, 15*time.Second, 50*time.Millisecond, "the background work runs: %s", log)
		require.False(t, started.After(ready), "ready at %s, before its background work ran at %s: %s", ready, started, log)

		proxy.cut()
		eventually(t, func() bool { return status("/health/ready") == http.StatusServiceUnavailable }, 15*time.Second, 200*time.Millisecond, "losing PostgreSQL fails readiness: %s", log)
		require.Equal(t, http.StatusOK, status("/health/live"), "the process stays live")
		// River polls each queue about once a second.
		time.Sleep(4 * time.Second)
		outage := log.String()
		require.LessOrEqual(t, strings.Count(outage, "producer: Error fetching jobs"), 1, "the same outage is reported once across queues: %s", outage)
		require.Equal(t, 1, strings.Count(outage, "PostgreSQL unavailable. River will retry"), outage)

		newStorageLink(t, target, address)
		eventually(t, func() bool { return status("/health/ready") == http.StatusOK }, 45*time.Second, 200*time.Millisecond, "the server is ready again once PostgreSQL returns: %s", log)
	})
	t.Run("OR-J04-S127/while-redis-is-down-a-report-is-cached-in-the-process", func(t *testing.T) {
		options, err := redis.ParseURL(os.Getenv("OPENRAILS_CRITICAL_REDIS_URL"))
		require.NoError(t, err, "OPENRAILS_CRITICAL_REDIS_URL must name a disposable Redis")
		link := newStorageLink(t, options.Addr)
		options.Addr = link.listener.Addr().String()
		a, _, sub := purchasedMembershipWith(t, 720, func(w *world) {
			client := redis.NewClient(options)
			t.Cleanup(func() { _ = client.Close() })
			w.deps.Redis = client
		})
		abuse := internalengine.Graph(a.engine).Runtime.AbuseState
		eventually(t, func() bool { return abuse.RedisErr() == nil }, 30*time.Second, 50*time.Millisecond, "the engine reaches Redis")
		link.cut()
		eventually(t, func() bool { return abuse.RedisErr() != nil }, 30*time.Second, 200*time.Millisecond, "the engine notices Redis is gone")

		ahead := &billing.MetricsRange{From: a.clock.Now().Format(time.RFC3339), To: sub.CurrentPeriodEndsAt.Add(time.Second).Format(time.RFC3339)}
		scheduled := func() map[string]int64 {
			return split(t, metricTable(t, a.alpha, billing.QueryMetricsParams{Measures: []string{"scheduled_mrr"}, By: []string{"movement"}, Range: ahead,
				Filters: map[string][]string{"currency": {"USD"}}}), "movement", "scheduled_mrr")
		}
		require.Empty(t, scheduled())
		status, raw := a.request(t, http.MethodPost, "/v1/me/subscriptions/"+sub.ID.String()+"/cancel", a.aliceToken, map[string]any{})
		require.Equal(t, http.StatusOK, status, string(raw))
		require.Empty(t, scheduled(), "the read is served from this process's cache while Redis is down")
		a.clock.Advance(metrics.CacheTTL)
		require.Contains(t, scheduled(), "churn", "the cached read expires; the cancel schedules the churn")
	})
	t.Run("OR-J04-S119/a-readiness-probe-that-is-refused-and-an-unreachable-Redis-log-nothing-but-structured-lines-and-no-error-per-probe", func(t *testing.T) {
		w := newWorld(t)
		t.Cleanup(func() {
			_, err := w.pool.Exec(context.Background(), "DROP SCHEMA IF EXISTS "+pgx.Identifier{w.schema + "_auth"}.Sanitize()+" CASCADE")
			require.NoError(t, err)
		})
		// Without totp.key staff can enroll no second factor: it never
		// becomes ready.
		keys := t.TempDir()
		writeSigningKeys(t, keys)
		listener, err := net.Listen("tcp", "127.0.0.1:0")
		require.NoError(t, err)
		port := listener.Addr().(*net.TCPAddr).Port
		redisListener, err := net.Listen("tcp", "127.0.0.1:0")
		require.NoError(t, err)
		redisAddr := redisListener.Addr().String()
		require.NoError(t, redisListener.Close())
		require.NoError(t, listener.Close())
		cmd := hostCLICommand(t, w, map[string]any{
			"port":       port,
			"public_url": criticalPublicURL,
			"auth":       map[string]any{"keys": map[string]any{"path": keys}},
			"redis":      map[string]string{"url": "redis://" + redisAddr + "/0"},
			"clickhouse": map[string]string{"url": "clickhouse://" + os.Getenv("OPENRAILS_CRITICAL_CLICKHOUSE_ADDR") + "/" + w.schema},
		}, "run-server", "--no-workers")
		log := &lockedBuffer{}
		cmd.Stderr = log
		require.NoError(t, cmd.Start())
		done := make(chan struct{})
		var waitErr error
		go func() {
			waitErr = cmd.Wait()
			close(done)
		}()
		t.Cleanup(func() { _ = cmd.Process.Kill(); <-done })
		serverURL := fmt.Sprintf("http://127.0.0.1:%d", port)
		client := &http.Client{Timeout: 5 * time.Second}
		eventually(t, func() bool {
			response, err := client.Get(serverURL + "/health/live")
			if err != nil {
				return false
			}
			defer response.Body.Close()
			return response.StatusCode == http.StatusOK
		}, 90*time.Second, 200*time.Millisecond, "the server listens without workers: %s", log)
		for i := range 5 {
			requestID := fmt.Sprintf("critical-readiness-%d", i)
			request, err := http.NewRequest(http.MethodGet, serverURL+"/health/ready", nil)
			require.NoError(t, err)
			request.Header.Set("X-Request-ID", requestID)
			response, err := client.Do(request)
			require.NoError(t, err)
			body, err := io.ReadAll(response.Body)
			require.NoError(t, response.Body.Close())
			require.NoError(t, err)
			require.Equal(t, http.StatusServiceUnavailable, response.StatusCode, "%s", body)
			require.Equal(t, requestID, response.Header.Get("X-Request-ID"))
			var envelope struct {
				Error billing.ErrorDetails `json:"error"`
			}
			require.NoError(t, json.Unmarshal(body, &envelope))
			same(t, billing.ErrorDetails{Type: billing.ErrorTypeAPI, Code: billing.CodeServiceUnavailable, Message: "not ready", RequestID: requestID}, envelope.Error)
		}
		eventually(t, func() bool {
			return strings.Contains(log.String(), "redis: connection pool: failed to dial after")
		}, 15*time.Second, 100*time.Millisecond, "unreachable Redis emits an internal pool log: %s", log)
		require.NoError(t, cmd.Process.Signal(syscall.SIGTERM))
		select {
		case <-done:
			require.NoError(t, waitErr, "%s", log)
		case <-time.After(15 * time.Second):
			t.Fatalf("server did not stop: %s", log)
		}
		redisWarnings, readinessWarnings := 0, 0
		for _, line := range strings.Split(strings.TrimSpace(log.String()), "\n") {
			var entry map[string]any
			if !assert.NoError(t, json.Unmarshal([]byte(line), &entry), "stderr must contain only JSON objects: %s", line) {
				continue
			}
			require.NotNil(t, entry, "stderr must contain only JSON objects: %s", line)
			message, _ := entry["msg"].(string)
			if message == "not ready" || message == "draining" {
				assert.NotEqual(t, "ERROR", entry["level"], "no error per readiness probe: %s", line)
			}
			if strings.Contains(message, "redis: connection pool: failed to dial after") {
				assert.Equal(t, "WARN", entry["level"], line)
				redisWarnings++
			}
			if message == "not ready" && entry["level"] == "WARN" {
				readinessWarnings++
			}
		}
		require.Positive(t, redisWarnings, "the Redis internal log is preserved as a structured warning")
		require.Equal(t, 1, readinessWarnings, "readiness warns once when its state changes")
	})
	t.Run("OR-J04-S118/a-prune-whose-log-directory-cannot-be-written-refuses-before-it-reads-or-changes-anything", func(t *testing.T) {
		w := newWorld(t)
		file := filepath.Join(t.TempDir(), "file")
		require.NoError(t, os.WriteFile(file, []byte("not a directory"), 0600))
		logDir := filepath.Join(file, "logs")
		output, err := hostCLIResult(t, w, "prune", "--merchant", merchantRef(w.alpha.MerchantID()), "--log-dir", logDir)
		require.Error(t, err, "%s", output)
		require.Contains(t, output, "prune log directory")
		require.Contains(t, output, logDir)
		require.Contains(t, output, "pass --log-dir")

		// The chart mounts writable /tmp while the working directory is read-only.
		tmp, workDir := t.TempDir(), t.TempDir()
		require.NoError(t, os.WriteFile(filepath.Join(workDir, "openrails-prune-logs"), nil, 0600))
		cmd := hostCLICommand(t, w, nil, "prune", "--merchant", merchantRef(w.alpha.MerchantID()))
		cmd.Dir = workDir
		cmd.Env = append(cmd.Env, "TMPDIR="+tmp)
		out, err := cmd.CombinedOutput()
		require.Error(t, err, "%s", out)
		require.Contains(t, string(out), "no armed PSP")
		logDir = filepath.Join(tmp, "openrails-prune-logs")
		logs, err := os.ReadDir(logDir)
		require.NoError(t, err)
		require.Empty(t, logs, "a prune that fails before its report leaves no empty log")
	})
	t.Run("OR-J04-S117/the-metrics-report-the-event-store-as-an-optional-dependency-that-goes-down-and-comes-back", func(t *testing.T) {
		w := newWorld(t)
		proxy := newStorageLink(t, os.Getenv("OPENRAILS_CRITICAL_CLICKHOUSE_ADDR"))
		address := proxy.listener.Addr().String()
		keys := t.TempDir()
		writeSigningKeys(t, keys)
		writeTOTPKey(t, keys)
		listener, err := net.Listen("tcp", "127.0.0.1:0")
		require.NoError(t, err)
		metricsPort := listener.Addr().(*net.TCPAddr).Port
		require.NoError(t, listener.Close())
		serverURL, log, _ := runServer(t, w, keys, map[string]any{
			"metrics_port": metricsPort,
			"clickhouse":   map[string]string{"url": "clickhouse://" + address + "/" + w.schema},
		})
		client := &http.Client{Timeout: 5 * time.Second}
		get := func(target string) (int, string) {
			response, err := client.Get(target)
			if err != nil {
				return 0, ""
			}
			defer response.Body.Close()
			body, err := io.ReadAll(response.Body)
			if err != nil {
				return 0, ""
			}
			return response.StatusCode, string(body)
		}
		ready := func() bool {
			status, _ := get(serverURL + "/health/ready")
			return status == http.StatusOK
		}
		eventually(t, ready, 90*time.Second, 200*time.Millisecond, "the server becomes ready: %s", log)
		metric := func(value int) bool {
			status, body := get(fmt.Sprintf("http://127.0.0.1:%d/metrics", metricsPort))
			return status == http.StatusOK && strings.Contains(body, fmt.Sprintf("openrails_dependency_up{dependency=\"clickhouse\",class=\"optional\"} %d\n", value))
		}
		eventually(t, func() bool { return metric(1) }, 30*time.Second, 200*time.Millisecond, "the event store is reported up as optional: %s", log)
		proxy.cut()
		eventually(t, func() bool {
			assert.True(t, ready(), "an event store outage never fails readiness: %s", log)
			return metric(0)
		}, 30*time.Second, 200*time.Millisecond, "the event store is reported down: %s", log)
		require.True(t, ready(), "the server stays ready while the event store is down: %s", log)
		newStorageLink(t, os.Getenv("OPENRAILS_CRITICAL_CLICKHOUSE_ADDR"), address)
		eventually(t, func() bool {
			assert.True(t, ready(), "the server stays ready during recovery: %s", log)
			return metric(1)
		}, 45*time.Second, 200*time.Millisecond, "the event store is reported up again: %s", log)
	})
	t.Run("OR-J04-S120/a-database-that-refuses-the-servers-password-or-names-no-database-fails-boot-at-once", func(t *testing.T) {
		binary := os.Getenv("OPENRAILS_CRITICAL_CLI_BINARY")
		require.NotEmpty(t, binary)
		dsn := os.Getenv("OPENRAILS_CRITICAL_DSN")
		require.NotEmpty(t, dsn)
		for _, role := range []string{"run-server", "run-worker"} {
			ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
			cmd := exec.CommandContext(ctx, binary, role)
			cmd.Dir = t.TempDir()
			cmd.Env = []string{
				"DATABASE_URL=invalid DSN",
				"PUBLIC_URL=http://localhost:3053",
				"VAULT_SECRETS_PATH=" + t.TempDir(),
				"NETWORK_ENABLED=true",
			}
			out, err := cmd.CombinedOutput()
			cancel()
			var exited *exec.ExitError
			require.ErrorAs(t, err, &exited, "%s: %s", role, out)
			require.Contains(t, string(out), "network.enabled requires a Go host embedding server.New with a network authenticator", role)
			require.NotContains(t, string(out), "parse postgres config", role)
		}
		for _, c := range []struct {
			name string
			code string
			says string
		}{
			{"wrong-password", "28P01", "password authentication failed"},
			{"missing-database", "3D000", "does not exist"},
		} {
			t.Run(c.name, func(t *testing.T) {
				u, err := url.Parse(dsn)
				require.NoError(t, err)
				if c.name == "wrong-password" {
					u.User = url.UserPassword(u.User.Username(), "critical-wrong-password")
				} else {
					u.Path = "/openrails_critical_missing"
				}
				ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
				defer cancel()
				command := exec.CommandContext(ctx, binary, "run-worker")
				command.Dir = t.TempDir()
				command.Env = []string{
					"DATABASE_URL=" + u.String(),
					"PUBLIC_URL=http://localhost:3053",
					"VAULT_SECRETS_PATH=" + t.TempDir(),
				}
				out, err := command.CombinedOutput()
				require.NoError(t, ctx.Err(), "boot must fail within 20 seconds: %s", out)
				var exited *exec.ExitError
				require.ErrorAs(t, err, &exited, "%s", out)
				require.NotZero(t, exited.ExitCode())
				require.Contains(t, string(out), c.says)
				require.Contains(t, string(out), c.code)
			})
		}
	})
	t.Run("OR-J04-S115/a-config-file-the-operator-names-that-does-not-exist-refuses-boot", func(t *testing.T) {
		w := newWorld(t)
		binary := os.Getenv("OPENRAILS_CRITICAL_CLI_BINARY")
		require.NotEmpty(t, binary)
		dir := t.TempDir()
		env := []string{
			"DATABASE_URL=" + os.Getenv("OPENRAILS_CRITICAL_DSN"),
			"DATABASE_SCHEMA=" + w.schema,
			"PUBLIC_URL=http://localhost:3053",
			"VAULT_SECRETS_PATH=" + t.TempDir(),
		}
		command := exec.CommandContext(t.Context(), binary, "migrate", "status")
		command.Dir, command.Env = dir, env
		out, err := command.CombinedOutput()
		require.NoError(t, err, "the implicit config.yaml is optional: %s", out)
		out, err = exec.CommandContext(t.Context(), binary, "migrate", "status", "--help").CombinedOutput()
		require.NoError(t, err, "%s", out)
		require.Contains(t, string(out), "Reads only the OpenRails PostgreSQL migration ledger")
		for _, flag := range []string{"--config", "-c", ""} {
			missing := filepath.Join(dir, "missing.yaml")
			args := []string{"migrate", "status"}
			if flag != "" {
				args = append([]string{flag, missing}, args...)
			}
			command := exec.CommandContext(t.Context(), binary, args...)
			command.Dir, command.Env = dir, env
			if flag == "" {
				command.Env = append(env, "OPENRAILS_CONFIG="+missing)
			}
			out, err := command.CombinedOutput()
			require.Error(t, err, "%s: a named file must exist: %s", flag, out)
			require.Contains(t, string(out), missing)
		}
	})
	t.Run("OR-J04-S116/OPENRAILS_CONFIG-names-the-configuration-file-when-config-is-unset", func(t *testing.T) {
		w := newWorld(t)
		binary := os.Getenv("OPENRAILS_CRITICAL_CLI_BINARY")
		require.NotEmpty(t, binary)
		path := filepath.Join(t.TempDir(), "settings.yaml")
		data, err := json.Marshal(map[string]any{
			"database":   map[string]string{"url": os.Getenv("OPENRAILS_CRITICAL_DSN"), "schema": w.schema},
			"public_url": "http://localhost:3053",
		})
		require.NoError(t, err)
		require.NoError(t, os.WriteFile(path, data, 0600))
		dir := t.TempDir()
		command := exec.CommandContext(t.Context(), binary, "migrate", "status")
		command.Dir = dir
		command.Env = []string{"OPENRAILS_CONFIG=" + path, "VAULT_SECRETS_PATH=" + t.TempDir()}
		out, err := command.CombinedOutput()
		require.NoError(t, err, "%s", out)
		require.Contains(t, string(out), "(schema "+w.schema+")")

		require.NoError(t, os.Mkdir(filepath.Join(command.Dir, "config"), 0700))
		require.NoError(t, os.WriteFile(filepath.Join(command.Dir, "config", "settings.yaml"), data, 0600))
		command = exec.CommandContext(t.Context(), binary, "migrate", "status")
		command.Dir = dir
		command.Env = []string{"OPENRAILS_CONFIG=settings.yaml", "VAULT_SECRETS_PATH=" + t.TempDir()}
		out, err = command.CombinedOutput()
		require.NoError(t, err, "named relative files are also found under config/: %s", out)
		require.Contains(t, string(out), "(schema "+w.schema+")")
	})
	t.Run("OR-J04-S72/boots-on-a-pool-without-a-connection-string", func(t *testing.T) {
		w := newWorld(t, func(w *world) {
			// The host builds its pool from settings, not a URL: nothing
			// names the database but the pool's own configuration.
			parsed, err := pgxpool.ParseConfig(os.Getenv("OPENRAILS_CRITICAL_DSN"))
			require.NoError(t, err)
			pc, err := pgxpool.ParseConfig("")
			require.NoError(t, err)
			pc.ConnConfig.Config = parsed.ConnConfig.Config
			pc.MaxConns = 8
			pool, err := pgxpool.NewWithConfig(t.Context(), pc)
			require.NoError(t, err)
			t.Cleanup(pool.Close)
			require.Empty(t, pool.Config().ConnString())
			w.deps.Postgres = pool
		})
		product, err := invoke[*billing.Product](t.Context(), w.alpha, "CreateProduct", billing.CreateProductParams{Key: "settings-pool", DisplayName: "Settings pool"})
		require.NoError(t, err)
		got, err := invoke[*billing.Product](t.Context(), w.alpha, "GetProduct", product.ID)
		require.NoError(t, err)
		require.Equal(t, "Settings pool", got.DisplayName)
		require.NoError(t, configurationState(t, w.engine))

		_, err = embedded.New(t.Context(), w.cfg, embedded.Deps{Clock: w.clock})
		require.ErrorContains(t, err, "Deps.Postgres is required")
	})
	t.Run("OR-J04-S82/provider-endpoints-are-loopback-fakes-never-beside-a-live-psp", func(t *testing.T) {
		gateway := nmimock.New(nmimock.Options{})
		t.Cleanup(gateway.Close)
		nmi := func(environment billing.Environment) billing.PSPs {
			return billing.PSPs{"nmi": billing.NMIPSP{Environment: environment, GatewayID: "endpoints", SecurityKey: "critical-endpoints", TokenizationKey: "critical-endpoints-tokenization"}.PSPConfig()}
		}
		w := newWorld(t, func(w *world) {
			w.deps.ProviderEndpoints = embedded.ProviderEndpoints{NMIGatewayURL: gateway.URL()}
			m := cfgMerchant(w.cfg, "alpha")
			m.PSPs = nmi(billing.EnvironmentSandbox)
			setCfgMerchant(&w.cfg, "alpha", m)
		})
		require.NoError(t, configurationState(t, w.engine), "a sandbox PSP serves beside a loopback fake")

		for _, c := range []struct {
			endpoints embedded.ProviderEndpoints
			says      string
		}{
			{embedded.ProviderEndpoints{NMIGatewayURL: "http://localhost:9091"}, `NMIGatewayURL: provider endpoint refused: host "localhost" must be a loopback IP literal`},
			{embedded.ProviderEndpoints{StripeAPIURL: "http://192.0.2.1:9092"}, `StripeAPIURL: provider endpoint refused: host "192.0.2.1" is not a loopback address`},
			{embedded.ProviderEndpoints{CCBillDataLinkURL: "http://user:secret@127.0.0.1:9094"}, "CCBillDataLinkURL: provider endpoint refused:"},
			{embedded.ProviderEndpoints{CCBillWebhookSources: []string{"0.0.0.0/0"}}, `CCBillWebhookSources: CIDR "0.0.0.0/0" matches every address`},
		} {
			_, err := embedded.New(t.Context(), w.cfg, embedded.Deps{Postgres: w.pool, ProviderEndpoints: c.endpoints})
			require.ErrorContains(t, err, "Deps.ProviderEndpoints: "+c.says)
		}

		live := w.cfg
		live.Merchants = slices.Clone(w.cfg.Merchants)
		m := cfgMerchant(live, "alpha")
		m.PSPs = nmi(billing.EnvironmentLive)
		setCfgMerchant(&live, "alpha", m)
		_, err := embedded.New(t.Context(), live, embedded.Deps{Postgres: w.pool, ProviderEndpoints: embedded.ProviderEndpoints{NMIGatewayURL: gateway.URL()}})
		require.ErrorContains(t, err, "Deps.ProviderEndpoints.NMIGatewayURL is a test seam and is refused beside a live PSP (alpha/nmi)")
	})
	t.Run("OR-J04-S73/a-kv-mount-without-a-vault-client-is-refused-and-reported", func(t *testing.T) {
		w := newWorld(t, func(w *world) {
			w.cfg.Vault = billing.VaultConfig{KVMount: "secret"}
			for i := range w.cfg.Merchants {
				w.cfg.Merchants[i].MerchantDocument = billing.MerchantDocument{Slug: w.cfg.Merchants[i].Slug}
			}
		})
		state := configurationState(t, w.engine)
		require.ErrorContains(t, state, "vault: Config names a Vault mount but Deps.Vault is nil")
		require.ErrorContains(t, state, "vault.merchant_configuration")
		_, err := invoke[*billing.ListPage[billing.PSP]](t.Context(), w.alpha, "ListPSPs", billing.PSPListParams{})
		var refused *billing.StatusError
		require.ErrorAs(t, err, &refused, "Vault holds the configuration, and no file stands in for it")
		require.Equal(t, http.StatusServiceUnavailable, refused.Status)
		require.Equal(t, billing.CodeServiceUnavailable, refused.Code)
	})
	t.Run("OR-J04-S74/a-slug-declared-twice-provisions-neither-entry", func(t *testing.T) {
		w := newWorld(t, func(w *world) {
			w.cfg.Merchants = append(w.cfg.Merchants,
				billing.MerchantDeclaration{MerchantDocument: billing.MerchantDocument{Slug: "gamma", DisplayName: "First"}},
				billing.MerchantDeclaration{MerchantDocument: billing.MerchantDocument{Slug: "Gamma", DisplayName: "Second"}},
			)
		})
		require.ErrorContains(t, configurationState(t, w.engine), "merchants.gamma: declared by merchants[2], merchants[3]")
		_, err := w.engine.DeclaredMerchant("gamma")
		require.ErrorIs(t, err, billing.ErrMerchantUnresolved, "neither declaration is guessed to be the merchant")
		alpha, err := w.engine.DeclaredMerchant("alpha")
		require.NoError(t, err, "the other declarations serve")
		require.Equal(t, w.alpha.MerchantID(), alpha)
	})
	t.Run("OR-J04-S85/a-vault-login-still-under-way-is-waited-for-never-reported-as-refused", func(t *testing.T) {
		t.Setenv(vaulttest.AddrEnv, os.Getenv("OPENRAILS_CRITICAL_VAULT_ADDR"))
		t.Setenv(vaulttest.TokenEnv, os.Getenv("OPENRAILS_CRITICAL_VAULT_TOKEN"))
		vault := vaulttest.New(t)
		w := newWorld(t, func(w *world) {
			w.cfg.Vault = vault.Config()
			w.deps.Vault = vault.Client()
			for i := range w.cfg.Merchants {
				w.cfg.Merchants[i].MerchantDocument = billing.MerchantDocument{Slug: w.cfg.Merchants[i].Slug}
			}
		})
		require.NoError(t, configurationState(t, w.engine))
		// The host's helpers/vault session: its client holds no token until
		// its first login sets one in place.
		loggingIn := func(after time.Duration) *vaultapi.Client {
			host, err := vault.Client().Clone()
			require.NoError(t, err)
			host.ClearToken()
			login := time.AfterFunc(after, func() { host.SetToken(vault.Token) })
			t.Cleanup(func() { login.Stop() })
			return host
		}
		start := func(client *vaultapi.Client) *embedded.Engine {
			deps := w.deps
			deps.Vault = client
			engine, err := embedded.New(t.Context(), w.cfg, deps)
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, engine.Close(context.Background())) })
			return engine
		}
		require.NoError(t, configurationState(t, start(loggingIn(time.Second))), "New waits for a login under way")

		// A login that outlasts New's wait for the configuration is reported
		// as one under way, and served once it completes.
		slow := start(loggingIn(7 * time.Second))
		for served := time.Now().Add(30 * time.Second); ; time.Sleep(50 * time.Millisecond) {
			state := configurationState(t, slow)
			if state == nil {
				break
			}
			require.Contains(t, state.Error(), "awaiting the host's first login")
			require.NotContains(t, state.Error(), "credential access denied")
			require.True(t, time.Now().Before(served), "not served once the login completed: %v", state)
		}
	})
	t.Run("OR-J04-S101/an-embedded-merchant-document-ignores-stale-keys-and-refuses-a-near-miss", func(t *testing.T) {
		document := func(extra string) []byte { return []byte("slug: alpha\ndisplay_name: Alpha Embedded\n" + extra) }
		// A stale unknown field is dropped and reported; removed keys fail loudly.
		merchant, ignored, err := embedded.ParseMerchantDocument(document("monthly_floor: \"5000000\"\n"))
		require.NoError(t, err, "stale unknown keys never stop the host")
		require.Len(t, ignored, 1)
		require.Contains(t, ignored[0], "monthly_floor: unknown field, ignored")
		for _, tc := range []struct {
			yaml string
			want string
		}{
			{"card_vault: platform\n", "card_vault: removed:"},
			{"charge_psps: [stripe]\n", "charge_psps: removed:"},
			{"rail_merchant_accounts: {}\n", "rail_merchant_accounts: removed:"},
			{"provider_accounts: {}\n", "provider_accounts: removed:"},
		} {
			_, _, err := embedded.ParseMerchantDocument(document(tc.yaml))
			require.ErrorContains(t, err, tc.want)
		}
		// The engine serves what the document declares.
		a := newAuthorityWorld(t, func(w *world) {
			declared := cfgMerchant(w.cfg, "alpha")
			declared.DisplayName = merchant.DisplayName
			setCfgMerchant(&w.cfg, "alpha", declared)
		})
		state, err := a.alpha.Merchant().Get(t.Context())
		require.NoError(t, err)
		require.Equal(t, "Alpha Embedded", state.DisplayName)
		// A typo of a PSP key refuses the document.
		_, _, err = embedded.ParseMerchantDocument(document("psps:\n  main:\n    rail: stripe\n    environment: test\n    acount_id: acct_typo\n"))
		require.ErrorContains(t, err, `did you mean "account_id"`)
	})
	t.Run("OR-J04-S77/a-vault-merchant-document-with-an-unknown-key-loads-without-it", func(t *testing.T) {
		t.Setenv(vaulttest.AddrEnv, os.Getenv("OPENRAILS_CRITICAL_VAULT_ADDR"))
		t.Setenv(vaulttest.TokenEnv, os.Getenv("OPENRAILS_CRITICAL_VAULT_TOKEN"))
		vault := vaulttest.New(t)
		w := newWorld(t, func(w *world) {
			w.cfg.Vault = vault.Config()
			w.deps.Vault = vault.Client()
			for i := range w.cfg.Merchants {
				w.cfg.Merchants[i].MerchantDocument = billing.MerchantDocument{Slug: w.cfg.Merchants[i].Slug}
			}
		})
		vault.Put(t, "openrails/merchants/"+w.alpha.MerchantID().UUID().String()+"/merchant", map[string]any{"display_name": "Alpha", "monthly_floor": "5000000"})
		// The next process to load it serves it without the key, and names it.
		// The configuration loads after New returns.
		engine, err := embedded.New(t.Context(), w.cfg, w.deps)
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, engine.Close(context.Background())) })
		probe := configurationProbe(t, engine)
		eventually(t, func() bool {
			open := incidentsOf(t, w.alpha, incidents.ConfigInvalid, merchantdocs.IgnoredField, "")
			return len(open) == 1 && open[0].Subject == merchantdocs.IgnoredField+"merchant: monthly_floor" && open[0].NeedsPerson
		}, 30*time.Second, 50*time.Millisecond, "the unknown key is named")
		eventually(t, func() bool { return probe.Check(t.Context()) == nil }, 30*time.Second, 50*time.Millisecond, "the document serves")
	})
}
