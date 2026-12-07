// Package vaultconn binds the host's Vault client to the runtime's merchant
// configuration, platform card credentials and Solana Transit signing.
package vaultconn

import (
	"context"
	"errors"
	"log/slog"
	"time"

	vaultapi "github.com/hashicorp/vault/api"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/config"
	solanaint "github.com/open-rails/openrails/internal/integrations/solana"
	"github.com/open-rails/openrails/internal/integrations/vault"
	"github.com/open-rails/openrails/internal/logx"
	"github.com/open-rails/openrails/internal/retry"
)

// ErrNoClient refuses a Vault mount named without a client to reach it.
var ErrNoClient = errors.New("Config names a Vault mount but Deps.Vault is nil")

// firstLoginWait is how long after Open Vault calls wait for the host's first
// login.
const firstLoginWait = 30 * time.Second

// Connection is the runtime's Vault: the host's client over the mounts
// Config names, or none.
type Connection struct {
	// KV is the merchant configuration mount; nil when none is named.
	KV *vault.KVv2Adapter
	// PlatformKV holds platform card credentials independently of merchant configuration.
	PlatformKV *vault.KVv2Adapter
	// Transit is the concrete Transit adapter when Vault is configured.
	Transit *vault.TransitAdapter
	// SolanaTransit signs for a vault_transit Solana cranker; nil without
	// Vault.
	SolanaTransit solanaint.TransitClient
	// Err is why the named mounts cannot be used: they refuse every
	// operation, and a KV mount keeps naming Vault as the merchant
	// configuration's source.
	Err error

	client *vaultapi.Client
	login  *vault.FirstLogin
	stop   context.CancelFunc
}

// Open binds client to the mounts cfg names. A mount named without a client,
// or a malformed mount path, leaves Vault unusable, never an error: its
// operations refuse and Err reports why.
func Open(ctx context.Context, logger *slog.Logger, cfg *billing.Config, client *vaultapi.Client) (*Connection, error) {
	mount := config.MerchantConfigKVMount(cfg)
	platformMount, err := config.CardVaultKVMount(cfg)
	if err != nil {
		return nil, err
	}
	if cfg == nil || client == nil && mount == "" && platformMount == "" && !config.SolanaTransitSigns(cfg) {
		return &Connection{}, nil
	}
	vc := cfg.WithDefaults().Vault
	conn := &Connection{Err: config.ValidateVault(vc), client: client}
	if client == nil {
		conn.Err = ErrNoClient
	}
	if conn.Err != nil {
		logger.ErrorContext(ctx, "vault: configuration refused; Vault-backed merchant configuration and signing are unavailable", logx.Err(conn.Err))
	}
	login := vault.AwaitFirstLogin(client, firstLoginWait)
	conn.login = login
	if conn.Err == nil && mount != "" {
		verify, stop := context.WithCancel(context.WithoutCancel(ctx))
		conn.stop = stop
		go verifyCapabilities(verify, logger, client, login, mount, vc.ScopePrefix)
	}
	transit := vault.NewTransitAdapter(client, vc.TransitMount).Refuse(conn.Err).AwaitLogin(login)
	conn.Transit = transit
	conn.SolanaTransit = transit
	if mount != "" {
		conn.KV = vault.NewKVv2Adapter(client, mount).Refuse(conn.Err).AwaitLogin(login)
	}
	if platformMount != "" {
		conn.PlatformKV = vault.NewKVv2Adapter(client, platformMount).Refuse(conn.Err).AwaitLogin(login)
	}
	return conn, nil
}

// KVAdapter returns a KV v2 adapter for mount over this connection's Vault
// client and login gate, or nil when no client or mount is available.
func (c *Connection) KVAdapter(mount string) *vault.KVv2Adapter {
	if c == nil || c.client == nil || mount == "" {
		return nil
	}
	if c.KV != nil && c.KV.Mount() == mount {
		return c.KV
	}
	if c.PlatformKV != nil && c.PlatformKV.Mount() == mount {
		return c.PlatformKV
	}
	return vault.NewKVv2Adapter(c.client, mount).Refuse(c.Err).AwaitLogin(c.login)
}

// Close stops the capability check. The host's client stays open.
func (c *Connection) Close() {
	if c != nil && c.stop != nil {
		c.stop()
	}
}

// State is why the named mounts cannot be used; nil when they can.
func (c *Connection) State() error {
	if c == nil {
		return nil
	}
	return c.Err
}

// verifyCapabilities reports a token that cannot serve the merchant
// configuration mount, retrying until Vault answers. Diagnostics only: reads
// and writes fail at runtime either way.
func verifyCapabilities(ctx context.Context, logger *slog.Logger, client *vaultapi.Client, login *vault.FirstLogin, kvMount, scopePrefix string) {
	_ = retry.Forever(ctx, func(ctx context.Context) error {
		if err := login.Wait(ctx); err != nil {
			return err
		}
		caps, err := vault.SelfCapabilities(ctx, client, kvMount, scopePrefix)
		if err != nil {
			return err
		}
		if !caps.KVRead {
			logger.ErrorContext(ctx, "vault: the token cannot read the KV mount; merchant configuration is unavailable", "kv_mount", kvMount)
		} else if !caps.KVWrite {
			logger.InfoContext(ctx, "vault: read-only KV capability; merchant configuration edits fail")
		}
		return nil
	}, nil)
}
