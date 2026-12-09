package main

import (
	"fmt"
	"log/slog"

	"github.com/spf13/cobra"

	"github.com/open-rails/openrails/internal/merchantdocs"
	"github.com/open-rails/openrails/internal/vaultconn"
	"github.com/open-rails/openrails/server/internal/hostconfig"
)

// newMerchantsRewriteConfigCmd rewrites, once, the merchant and PSP documents
// in Vault an earlier build stored (native amounts, retired domain noun keys,
// or legacy CCBill client_subacc / datalink_account_level / secrets.salt).
func newMerchantsRewriteConfigCmd() *cobra.Command {
	var apply bool
	cmd := &cobra.Command{
		Use:   "rewrite-config",
		Short: "Rewrite legacy merchant and PSP documents in Vault (native amounts, retired keys, and legacy CCBill client_subacc / datalink_account_level / secrets.salt) to this build's form; without --apply, print what would change",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			ctx := cmd.Context()
			cfg := hostconfig.Engine(ctx)
			client, err := cliVault(ctx)
			if err != nil {
				return err
			}
			if client == nil {
				return fmt.Errorf("merchant configuration is not in Vault (vault.kv_mount); a file's amounts are rewritten by hand")
			}
			conn, err := vaultconn.Open(ctx, slog.Default(), cfg, client)
			if err != nil {
				return err
			}
			defer conn.Close()
			if conn.KV == nil {
				return fmt.Errorf("merchant configuration is not in Vault (vault.kv_mount)")
			}
			source, err := merchantdocs.NewVaultSource(slog.Default(), conn.KV, cfg.Vault.ScopePrefix)
			if err != nil {
				return err
			}
			results, err := source.PlanMerchantRewrites(ctx)
			if err == nil && apply {
				results, err = source.ApplyMerchantRewrites(ctx, results)
			}
			out := cmd.OutOrStdout()
			failed := 0
			for _, r := range results {
				switch {
				case r.Err != nil:
					failed++
					fmt.Fprintf(out, "merchant %s: not rewritten: %v\n", r.Merchant, r.Err)
					continue
				case apply:
					fmt.Fprintf(out, "merchant %s: rewritten (revision %d)\n", r.Merchant, r.Revision)
				default:
					fmt.Fprintf(out, "merchant %s: would rewrite\n", r.Merchant)
				}
				for _, change := range r.Changes {
					fmt.Fprintf(out, "  %s\n", change)
				}
				for _, action := range r.Actions {
					fmt.Fprintf(out, "  needs the operator: %s\n", action)
				}
			}
			if err != nil {
				return err
			}
			if len(results) == 0 {
				fmt.Fprintln(out, "every merchant document is in this build's form")
			}
			if failed > 0 {
				return fmt.Errorf("%d merchant documents were not rewritten: fix each as its line says, then run again", failed)
			}
			return nil
		},
	}
	cmd.Flags().BoolVar(&apply, "apply", false, "write the rewritten documents (check-and-set); without it nothing is written")
	return cmd
}
