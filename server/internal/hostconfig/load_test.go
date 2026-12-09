package hostconfig

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/go-viper/mapstructure/v2"
	"github.com/knadh/koanf/parsers/yaml"
	"github.com/knadh/koanf/providers/file"
	"github.com/knadh/koanf/v2"
)

// isolate points the loader at an empty secrets directory and a config path
// in a fresh directory, so only what the test sets is read.
func isolate(t *testing.T) (configPath, secrets string) {
	t.Helper()
	dir, secrets := t.TempDir(), t.TempDir()
	t.Setenv("VAULT_SECRETS_PATH", secrets)
	t.Setenv("PUBLIC_URL", "http://localhost:3053")
	configPath = filepath.Join(dir, "config.yaml")
	if err := os.WriteFile(configPath, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	return configPath, secrets
}

// One database section holds the connection and the engine's schemas; a key
// neither reads refuses the load.
func TestOneDatabaseSection(t *testing.T) {
	write := func(t *testing.T, yaml string) string {
		configPath, _ := isolate(t)
		if err := os.WriteFile(configPath, []byte(yaml), 0o600); err != nil {
			t.Fatal(err)
		}
		return configPath
	}
	cfg, err := Load(write(t, "database:\n  url: postgres://u:p@db.internal:5432/x\n  schema: Shop\nclickhouse:\n  url: clickhouse://u:p@events.internal:9000/usage\nredis:\n  url: rediss://u:p@cache.internal:6380/2\n"))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Server.Engine.ClickHouse.Database != "usage" || cfg.ClickHouse == nil || cfg.Redis == nil {
		t.Errorf("clickhouse %+v (%q), redis %+v", cfg.ClickHouse, cfg.Server.Engine.ClickHouse.Database, cfg.Redis)
	}
	if e := cfg.Server.Engine; cfg.Database.URL != "postgres://u:p@db.internal:5432/x" || e.Database.Schema != "shop" {
		t.Fatalf("connection %+v, engine %+v", cfg.Database, e.Database)
	}
	for yaml, want := range map[string]string{
		"clickhouse:\n  url: http://events.internal\n": "clickhouse.url (CLICKHOUSE_URL) must be clickhouse://",
		"host: billing.internal\n":                     `invalid host "billing.internal"`,
		// A typo of a guarded section's key refuses boot rather than weaken it.
		"admin_console:\n  disabel: true\n": "admin_console.disabel: did you mean admin_console.disabled?",
		"auth:\n  key:\n    path: /x\n":     "auth.key: did you mean auth.keys?",
		"captcha:\n  site_kye: x\n":         "captcha.site_kye: did you mean captcha.site_key?",
		"admin_consol:\n  disabled: true\n": "admin_consol: did you mean admin_console?",
	} {
		if _, err := Load(write(t, yaml)); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%q: %v, want %q", yaml, err, want)
		}
	}
	// An unknown key loads nothing and is named for the boot's warning.
	for yaml, key := range map[string]string{
		"database:\n  urll: x\n":                                 "database.urll",
		"redis:\n  adr: x\n":                                     "redis.adr",
		"auth:\n  tokn: {}\n":                                    "auth.tokn",
		"database:\n  sqltrace: true\n":                          "database.sqltrace",
		"db:\n  url: x\n":                                        "db",
		"auth:\n  keys:\n    allow_ephemeral_dev_keys: true\n":   "auth.keys.allow_ephemeral_dev_keys",
		"auth:\n  token:\n    issuer: https://billing.example\n": "auth.token",
		"local_sign_in: true\n":                                  "local_sign_in",
		"admin_console:\n  issuers: {}\n":                        "admin_console.issuers",
	} {
		cfg, err := Load(write(t, yaml))
		if err != nil {
			t.Errorf("%q: %v", yaml, err)
			continue
		}
		if len(cfg.Ignored) != 1 || cfg.Ignored[0].Key != key || !strings.HasPrefix(cfg.Ignored[0].Why, "unknown key") {
			t.Errorf("%q: ignored %+v, want %s", yaml, cfg.Ignored, key)
		}
	}
	// Outside the guarded sections a near miss warns with its suggestion.
	cfg, err = Load(write(t, "database:\n  urll: x\n"))
	if err != nil {
		t.Fatal(err)
	}
	if want := []IgnoredKey{{Key: "database.urll", Why: "unknown key; did you mean database.url?"}}; !reflect.DeepEqual(cfg.Ignored, want) {
		t.Errorf("ignored %+v, want %+v", cfg.Ignored, want)
	}
}

// Policy sections are set in config.yaml alone: a rate-limit bucket at 0
// there is unlimited, and a variable naming one refuses the load.
func TestPolicySectionsAreFileOnly(t *testing.T) {
	configPath, _ := isolate(t)
	if err := os.WriteFile(configPath, []byte("rate_limits:\n  payment:\n    requests_per_minute: 0\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := Load(configPath)
	if err != nil {
		t.Fatal(err)
	}
	if limits := cfg.Server.Engine.RateLimits; limits.Payment.RequestsPerMinute != 0 || limits.Purchase.RequestsPerMinute != 10 {
		t.Fatalf("payment %+v, purchase %+v", limits.Payment, limits.Purchase)
	}
	for env, section := range map[string]string{
		"RATE_LIMITS_PAYMENT_REQUESTS_PER_MINUTE": "rate_limits",
	} {
		t.Run(env, func(t *testing.T) {
			configPath, _ := isolate(t)
			t.Setenv(env, "1")
			want := section + " is set in config.yaml, not the environment: unset " + env
			if _, err := Load(configPath); err == nil || !strings.Contains(err.Error(), want) {
				t.Fatalf("load: %v, want %q", err, want)
			}
		})
	}
}

// The auth section holds auth.keys.path alone: any other key, from the
// file, a secret file or the environment, is ignored and named.
func TestOnlyTheKeyPathIsAnAuthSetting(t *testing.T) {
	configPath, _ := isolate(t)
	t.Setenv("AUTH_KEYS_PATH", "/etc/openrails/auth")
	cfg, err := Load(configPath)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Auth.Keys.Path != "/etc/openrails/auth" {
		t.Fatalf("AUTH_KEYS_PATH reads auth.keys.path: %+v", cfg.Auth)
	}
	for env, key := range map[string]string{
		"AUTH_PASSWORD_MIN_LENGTH":              "auth.password_min_length",
		"AUTH_TOKEN_ALLOW_PRIVATE_NETWORK_JWKS": "auth.token_allow_private_network_jwks",
		"AUTH_ISSUERS":                          "auth.issuers",
	} {
		t.Run(env, func(t *testing.T) {
			configPath, _ := isolate(t)
			t.Setenv(env, "true")
			cfg, err := Load(configPath)
			if err != nil {
				t.Fatal(err)
			}
			if want := []IgnoredKey{{Key: key, Why: "unknown key"}}; !reflect.DeepEqual(cfg.Ignored, want) {
				t.Fatalf("ignored %+v, want %+v", cfg.Ignored, want)
			}
		})
	}
}

// The default ClickHouse is optional; a URL a source names, even the
// default's spelling, is the operator's, and an empty one declares none.
func TestOnlyTheDefaultClickHouseIsOptional(t *testing.T) {
	for name, c := range map[string]struct {
		yaml, env, secret string
		want              *ClickHouseConnection
	}{
		"nothing":      {want: &ClickHouseConnection{URL: defaultClickHouseURL, Default: true}},
		"empty file":   {yaml: "clickhouse: {}\n", want: &ClickHouseConnection{URL: defaultClickHouseURL, Default: true}},
		"file":         {yaml: "clickhouse:\n  url: clickhouse://events.internal:9000/usage\n", want: &ClickHouseConnection{URL: "clickhouse://events.internal:9000/usage"}},
		"env":          {env: defaultClickHouseURL, want: &ClickHouseConnection{URL: defaultClickHouseURL}},
		"secret file":  {secret: "clickhouse://u:p@events.internal:9000/usage", want: &ClickHouseConnection{URL: "clickhouse://u:p@events.internal:9000/usage"}},
		"empty url":    {yaml: "clickhouse:\n  url: \"\"\n"},
		"empty in env": {yaml: "clickhouse:\n  url: clickhouse://events.internal:9000/usage\n", env: " "},
	} {
		t.Run(name, func(t *testing.T) {
			configPath, secrets := isolate(t)
			if c.yaml != "" {
				if err := os.WriteFile(configPath, []byte(c.yaml), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			if c.env != "" {
				t.Setenv("CLICKHOUSE_URL", c.env)
			}
			if c.secret != "" {
				if err := os.WriteFile(filepath.Join(secrets, "CLICKHOUSE_URL"), []byte(c.secret), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			cfg, err := Load(configPath)
			if err != nil {
				t.Fatal(err)
			}
			if (cfg.ClickHouse == nil) != (c.want == nil) || c.want != nil && *cfg.ClickHouse != *c.want {
				t.Fatalf("clickhouse %+v, want %+v", cfg.ClickHouse, c.want)
			}
		})
	}
}

func TestStrictDurationHookRefusesBareNumbers(t *testing.T) {
	type target struct {
		Timeout  time.Duration  `yaml:"timeout"`
		Optional *time.Duration `yaml:"optional"`
	}
	decode := func(raw string) (target, error) {
		p := filepath.Join(t.TempDir(), "duration.yaml")
		if err := os.WriteFile(p, []byte(raw), 0o600); err != nil {
			t.Fatal(err)
		}
		k := koanf.New(".")
		if err := k.Load(file.Provider(p), yaml.Parser()); err != nil {
			return target{}, err
		}
		var out target
		err := k.UnmarshalWithConf("", &out, koanf.UnmarshalConf{
			Tag: "yaml",
			DecoderConfig: &mapstructure.DecoderConfig{
				DecodeHook: mapstructure.ComposeDecodeHookFunc(
					strictDurationHookFunc(),
					mapstructure.StringToSliceHookFunc(","),
					mapstructure.TextUnmarshallerHookFunc(),
				),
				Result: &out, WeaklyTypedInput: true,
			},
		})
		return out, err
	}

	got, err := decode("timeout: 30s\noptional: 5m\n")
	if err != nil {
		t.Fatalf("valid strings failed: %v", err)
	}
	if got.Timeout != 30*time.Second || got.Optional == nil || *got.Optional != 5*time.Minute {
		t.Fatalf("got %+v, want 30s / 5m", got)
	}

	got, err = decode("timeout: null\n")
	if err != nil || got.Timeout != 0 || got.Optional != nil {
		t.Fatalf("null duration: got %+v, err %v", got, err)
	}

	for _, bad := range []string{
		"timeout: 30\n",
		"timeout: 0\n",
		"timeout: 1.5\n",
		"timeout: \"30\"\n",
		"optional: 60\n",
	} {
		if _, err := decode(bad); err == nil {
			t.Errorf("%q: expected bare/unitless duration to be refused", bad)
		}
	}
}

func TestDevModeConfig(t *testing.T) {
	configPath, _ := isolate(t)
	cfg, err := Load(configPath)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.DevMode {
		t.Fatal("DevMode default = true, want false")
	}

	if err := os.WriteFile(configPath, []byte("dev_mode: true\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err = Load(configPath)
	if err != nil {
		t.Fatal(err)
	}
	if !cfg.DevMode {
		t.Fatal("DevMode from config.yaml = false, want true")
	}

	configPath, _ = isolate(t)
	t.Setenv("DEV_MODE", "true")
	cfg, err = Load(configPath)
	if err != nil {
		t.Fatal(err)
	}
	if !cfg.DevMode {
		t.Fatal("DevMode from DEV_MODE env = false, want true")
	}
}
