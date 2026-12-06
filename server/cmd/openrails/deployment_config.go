package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/open-rails/openrails/internal/deploymentdocs"
	"github.com/open-rails/openrails/internal/vaultconn"
	"github.com/open-rails/openrails/server/internal/hostconfig"
)

func newDeploymentConfigCmd() *cobra.Command {
	var serverURL, tokenFile string

	parent := &cobra.Command{
		Use:   "deployment-config",
		Short: "Inspect and export deployment runtime configuration",
		PersistentPreRunE: func(cmd *cobra.Command, _ []string) error {
			cmd.SilenceUsage = true
			if serverURL != "" {
				if cmd.Flags().Changed("config") {
					return fmt.Errorf("--config is local-only and cannot be used with --server-url")
				}
				if strings.TrimSpace(tokenFile) == "" {
					return fmt.Errorf("remote mode requires --token-file")
				}
				if _, err := validateRemoteServerURL(serverURL); err != nil {
					return err
				}
				return nil
			}
			if tokenFile != "" {
				return fmt.Errorf("--token-file requires --server-url")
			}
			path, _ := cmd.Flags().GetString("config")
			cfg, err := hostconfig.Load(path)
			if err != nil {
				return fmt.Errorf("failed to load config: %w", err)
			}
			handler, err := cfg.Logger.Handler(os.Stderr)
			if err != nil {
				return err
			}
			slog.SetDefault(slog.New(handler))
			cfg.WarnIgnored(slog.Default())
			cmd.SetContext(hostconfig.NewContext(cmd.Context(), cfg))
			return nil
		},
	}
	parent.PersistentFlags().StringVar(&serverURL, "server-url", "", "remote OpenRails base URL; omit for local config + Vault inspection")
	parent.PersistentFlags().StringVar(&tokenFile, "token-file", "", "file holding a root-scoped access token, read on every call")

	getCmd := &cobra.Command{
		Use:   "get",
		Short: "Print the effective deployment runtime configuration, locks and revision as JSON",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if serverURL != "" {
				body, err := remoteDeploymentConfigGET(cmd.Context(), serverURL, tokenFile, "/v1/deployment/configuration", nil)
				if err != nil {
					return err
				}
				_, err = cmd.OutOrStdout().Write(append(body, '\n'))
				return err
			}
			cache, cleanup, err := localDeploymentConfigCache(cmd.Context())
			if err != nil {
				return err
			}
			defer cleanup()
			if cache.Writable() {
				if err := cache.Reload(cmd.Context()); err != nil {
					return fmt.Errorf("read Vault deployment configuration: %w", err)
				}
			}
			state, err := cache.State(cmd.Context())
			if err != nil {
				return err
			}
			enc := json.NewEncoder(cmd.OutOrStdout())
			enc.SetIndent("", "  ")
			return enc.Encode(state)
		},
	}

	var clean bool
	exportCmd := &cobra.Command{
		Use:   "export",
		Short: "Export the effective deployment runtime configuration as YAML (secrets redacted)",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if serverURL != "" {
				q := url.Values{}
				if clean {
					q.Set("clean", "true")
				}
				body, err := remoteDeploymentConfigGET(cmd.Context(), serverURL, tokenFile, "/v1/deployment/configuration/export", q)
				if err != nil {
					return err
				}
				_, err = cmd.OutOrStdout().Write(body)
				return err
			}
			cache, cleanup, err := localDeploymentConfigCache(cmd.Context())
			if err != nil {
				return err
			}
			defer cleanup()
			raw, err := cache.ExportYAML(cmd.Context(), clean)
			if err != nil {
				return err
			}
			_, err = cmd.OutOrStdout().Write(raw)
			return err
		},
	}
	exportCmd.Flags().BoolVar(&clean, "clean", false, "omit source comments and Vault annotations")

	var limit int
	historyCmd := &cobra.Command{
		Use:   "history",
		Short: "Print Vault deployment configuration revision history with redacted diffs",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if serverURL != "" {
				q := url.Values{}
				if limit > 0 {
					q.Set("limit", strconv.Itoa(limit))
				}
				body, err := remoteDeploymentConfigGET(cmd.Context(), serverURL, tokenFile, "/v1/deployment/configuration/history", q)
				if err != nil {
					return err
				}
				_, err = cmd.OutOrStdout().Write(append(body, '\n'))
				return err
			}
			cache, cleanup, err := localDeploymentConfigCache(cmd.Context())
			if err != nil {
				return err
			}
			defer cleanup()
			page, err := cache.History(cmd.Context(), limit)
			if err != nil {
				return err
			}
			enc := json.NewEncoder(cmd.OutOrStdout())
			enc.SetIndent("", "  ")
			return enc.Encode(page)
		},
	}
	historyCmd.Flags().IntVar(&limit, "limit", 20, "maximum number of revisions to return (1..100)")

	parent.AddCommand(getCmd, exportCmd, historyCmd)
	return parent
}

func localDeploymentConfigCache(ctx context.Context) (*deploymentdocs.Cache, func(), error) {
	h := hostconfig.FromContext(ctx)
	if h == nil {
		return nil, nil, fmt.Errorf("config not loaded")
	}
	vaultClient, err := cliVault(ctx)
	if err != nil {
		return nil, nil, fmt.Errorf("connect Vault: %w", err)
	}
	conn, err := vaultconn.Open(ctx, slog.Default(), &h.Server.Engine, vaultClient)
	if err != nil {
		return nil, nil, fmt.Errorf("open Vault mounts: %w", err)
	}
	var src deploymentdocs.Source = deploymentdocs.ReadOnlySource{}
	if conn != nil && conn.KV != nil {
		vs, err := deploymentdocs.NewVaultSource(conn.KV, h.Server.Engine.Vault.ScopePrefix)
		if err != nil {
			conn.Close()
			return nil, nil, err
		}
		src = vs
	}
	cache := deploymentdocs.NewCache(slog.Default(), h.Server.Engine, h.Pinned, src)
	if conn != nil && conn.Transit != nil && conn.Err == nil {
		cache.SetTransit(conn.Transit)
	}
	cleanup := func() {
		cache.Close()
		if conn != nil {
			conn.Close()
		}
	}
	return cache, cleanup, nil
}

func validateRemoteServerURL(baseURL string) (*url.URL, error) {
	u, err := url.Parse(strings.TrimRight(strings.TrimSpace(baseURL), "/"))
	if err != nil || u.Scheme == "" || u.Host == "" {
		return nil, fmt.Errorf("invalid --server-url %q: must be an absolute https:// URL (or http:// on loopback)", baseURL)
	}
	if u.User != nil || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" {
		return nil, fmt.Errorf("invalid --server-url %q: credentials, query parameters, and fragments are not allowed", baseURL)
	}
	switch strings.ToLower(u.Scheme) {
	case "https":
		return u, nil
	case "http":
		host := u.Hostname()
		if strings.EqualFold(host, "localhost") {
			return u, nil
		}
		if ip := net.ParseIP(host); ip != nil && ip.IsLoopback() {
			return u, nil
		}
		return nil, fmt.Errorf("refusing to send bearer token over plaintext HTTP to non-loopback host %q; use https://", host)
	default:
		return nil, fmt.Errorf("invalid --server-url scheme %q: use https:// (or http:// on loopback)", u.Scheme)
	}
}

func remoteDeploymentConfigGET(ctx context.Context, baseURL, tokenFile, path string, query url.Values) ([]byte, error) {
	base, err := validateRemoteServerURL(baseURL)
	if err != nil {
		return nil, err
	}
	rawToken, err := os.ReadFile(tokenFile)
	if err != nil {
		return nil, fmt.Errorf("read token file: %w", err)
	}
	token := strings.TrimSpace(string(rawToken))
	if token == "" {
		return nil, fmt.Errorf("token file %s is empty", tokenFile)
	}
	u := *base
	u.Path = strings.TrimRight(u.Path, "/") + path
	if len(query) > 0 {
		u.RawQuery = query.Encode()
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	client := &http.Client{
		Timeout: 15 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("GET %s returned %d: %s", u.Path, resp.StatusCode, strings.TrimSpace(string(body)))
	}
	return body, nil
}
