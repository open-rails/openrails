// Package serverboot converges the standalone server's boot merchant manifest
// onto an engine built by openrails.New.
package serverboot

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"slices"
	"strings"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/app"
	"github.com/open-rails/openrails/internal/logx"
	"github.com/open-rails/openrails/internal/retry"
	"github.com/open-rails/openrails/server/internal/bootstrap"
	"github.com/open-rails/openrails/server/internal/controlplane"
)

// ReconcileBootMerchantManifest implements the standalone rows of the boot
// matrix, shared by cmd/openrails run-server and run-worker: every
// boot ensures missing identities and reloads host-owned snapshot credentials.
// Existing metadata and archive decisions survive restart. The conventional
// path is optional; an explicitly supplied path must exist.
//
// Only Postgres and an unreadable manifest can fail it. A merchant it cannot
// provision is refused alone (Runtime.Refusals) and retried in the
// background; a document a merchant cannot serve is refused alone. With
// Vault holding merchant configuration, it is served once Vault answers.
// Posture is verified in the background.
func ReconcileBootMerchantManifest(ctx context.Context, cfg *billing.Config, application *app.App, cp *controlplane.ControlPlane, path string) error {
	rt := application.Runtime
	if rt == nil {
		return fmt.Errorf("merchant startup requires a runtime")
	}
	if err := rt.ServeMerchantsService(ctx); err != nil {
		return err
	}
	pass := &bootPass{rt: rt}
	docs, err := reconcileBootMerchantManifest(ctx, cfg, application, cp, path, pass.refuse)
	if err != nil {
		return err
	}
	pass.settle()
	pass.declare(ctx, docs)
	notManifest := pass.notManifest
	if len(pass.unprovisioned) > 0 {
		rt.Go("merchant manifest", func(ctx context.Context) {
			err := retry.Forever(ctx, func(ctx context.Context) error {
				next := &bootPass{rt: rt, previous: pass.refused}
				docs, err := reconcileBootMerchantManifest(ctx, cfg, application, cp, path, next.refuse)
				if err != nil {
					return err
				}
				next.settle()
				next.declare(ctx, docs)
				pass = next
				if len(next.unprovisioned) > 0 {
					return fmt.Errorf("merchants %s are not provisioned", strings.Join(next.unprovisioned, ", "))
				}
				return nil
			}, func(attempt int, err error) {
				if attempt == 0 {
					application.Log.WarnContext(ctx, "merchant startup: retrying in the background", logx.Err(err))
				}
			})
			if err == nil {
				application.Log.InfoContext(ctx, "merchant startup: every merchant the manifest declares is provisioned")
			}
		})
	}
	if rt.Merchants == nil {
		return nil
	}
	var declared []billing.MerchantID
	for _, slug := range slices.Sorted(maps.Keys(docs)) {
		if notManifest[slug] {
			continue // another's merchant holds the name
		}
		if m, err := rt.Merchants.GetBySlug(ctx, slug); err == nil {
			declared = append(declared, m.ID)
			rt.NameMerchant(m.ID, slug)
		}
	}
	rt.CheckBookIdentity(ctx)
	rt.PreloadMerchantConfig(declared...)
	rt.StartProviderPosture(declared...)
	return nil
}

// bootPass collects what one manifest pass refused.
type bootPass struct {
	rt       *app.Runtime
	previous map[string]bool
	refused  map[string]bool
	// unprovisioned are the merchants the pass could not provision.
	unprovisioned []string
	// notManifest are the declared names another's merchant holds.
	notManifest map[string]bool
}

func (p *bootPass) refuse(subject string, err error) {
	if p.refused == nil {
		p.refused = map[string]bool{}
	}
	p.refused[subject] = true
	if errors.Is(err, bootstrap.ErrNotProvisioned) {
		p.unprovisioned = append(p.unprovisioned, strings.TrimPrefix(subject, "merchants."))
	}
	if errors.Is(err, bootstrap.ErrNotManifestMerchant) {
		if p.notManifest == nil {
			p.notManifest = map[string]bool{}
		}
		p.notManifest[strings.TrimPrefix(subject, "merchants.")] = true
	}
	p.rt.Refuse(subject, err)
}

// declare reports the documents the manifest serves to the replica set: not
// those of a name another's merchant holds.
func (p *bootPass) declare(ctx context.Context, docs map[string]billing.MerchantDocument) {
	served := make(map[string]billing.MerchantDocument, len(docs))
	for slug, doc := range docs {
		if !p.notManifest[slug] {
			served[slug] = doc
		}
	}
	p.rt.DeclareToReplicaSet(ctx, served)
}

// settle clears what the previous pass refused and this one served.
func (p *bootPass) settle() {
	for subject := range p.previous {
		if !p.refused[subject] {
			p.rt.Unrefuse(subject)
		}
	}
}

// reconcileBootMerchantManifest applies the boot manifest, returning the
// documents it declares by slug. refuse, when set, takes what a serving process serves
// without (bootstrap.ReconcileOptions.Refuse).
func reconcileBootMerchantManifest(ctx context.Context, cfg *billing.Config, application *app.App, cp *controlplane.ControlPlane, path string, refuse func(string, error)) (map[string]billing.MerchantDocument, error) {
	explicit := strings.TrimSpace(path) != ""
	if !explicit {
		path = bootstrap.DefaultMerchantConfigManifestPath
	}
	raw, err := os.ReadFile(path) // #nosec G304 -- path is a boot-time CLI/config value, not request input
	if os.IsNotExist(err) {
		if explicit {
			return nil, fmt.Errorf("merchant manifest %s: %w (explicit startup manifest is required)", path, err)
		}
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read merchant manifest %s: %w", path, err)
	}
	manifest, err := bootstrap.LoadMerchantConfigManifest(raw)
	if err != nil {
		return nil, fmt.Errorf("merchant manifest %s: %w", path, err)
	}
	rt := application.Runtime
	if rt == nil {
		return nil, fmt.Errorf("merchant startup requires a runtime")
	}
	if rt.Merchants == nil {
		return nil, fmt.Errorf("merchant startup requires the merchant configuration")
	}
	opts := bootstrap.ReconcileOptions{Insert: true, Merchants: rt.Merchants, Refuse: refuse}
	if err := bootstrap.ReconcileMerchantManifestData(ctx, application.Log, cfg, cp, manifest, opts); err != nil {
		return nil, fmt.Errorf("merchant manifest %s: %w", path, err)
	}
	application.Log.InfoContext(ctx, "merchant startup: manifest applied", "file", path)
	docs := make(map[string]billing.MerchantDocument, len(manifest.Merchants))
	for slug, merchant := range manifest.Merchants {
		docs[slug] = merchant.MerchantDocument
	}
	return docs, nil
}
