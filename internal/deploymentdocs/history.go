package deploymentdocs

import (
	"context"
	"errors"
	"slices"
	"strings"
	"time"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/config"
	"github.com/open-rails/openrails/internal/integrations/vault"
)

const (
	defaultHistoryLimit = 20
	maxHistoryLimit     = 100
)

// History returns Vault KV v2 deployment configuration revisions (newest first)
// with redacted field diffs. Secret values are never exposed; changes to
// secrets are reported only as "set", "changed", or "cleared".
func (c *Cache) History(ctx context.Context, limit int) (billing.DeploymentConfigHistoryPage, error) {
	if limit <= 0 {
		limit = defaultHistoryLimit
	}
	if limit > maxHistoryLimit {
		limit = maxHistoryLimit
	}
	if c == nil || !c.source.Writable() {
		return billing.DeploymentConfigHistoryPage{Data: []billing.DeploymentConfigRevision{}}, nil
	}

	waitCtx, cancel := context.WithTimeout(ctx, sourceWait)
	defer cancel()

	meta, err := c.source.Metadata(waitCtx)
	if err != nil {
		if errors.Is(err, vault.ErrPermissionDenied) {
			// Gracefully degrade when the Vault token cannot read metadata:
			// return the current version alone.
			cur, loadErr := c.source.Load(waitCtx)
			if loadErr != nil {
				return billing.DeploymentConfigHistoryPage{}, loadErr
			}
			page := billing.DeploymentConfigHistoryPage{
				Data:             []billing.DeploymentConfigRevision{},
				MetadataDegraded: true,
			}
			if cur.Found && cur.Revision > 0 {
				var ts *time.Time
				if !cur.Updated.IsZero() {
					t := cur.Updated.UTC()
					ts = &t
				}
				var changes []billing.DeploymentConfigFieldChange
				if cur.Revision == 1 {
					changes = diffDocuments(Document{}, cur.Envelope.Config)
				}
				page.Data = append(page.Data, billing.DeploymentConfigRevision{
					Revision:  cur.Revision,
					CreatedAt: ts,
					Audit:     cur.Envelope.Audit,
					Changes:   changes,
				})
			}
			return page, nil
		}
		return billing.DeploymentConfigHistoryPage{}, err
	}

	if len(meta.Versions) == 0 {
		return billing.DeploymentConfigHistoryPage{Data: []billing.DeploymentConfigRevision{}}, nil
	}

	// meta.Versions is sorted ascending; select up to limit newest versions
	// plus the nearest preceding non-deleted, non-destroyed version (if any)
	// as a baseline to diff against.
	startIdx := len(meta.Versions) - limit
	if startIdx < 0 {
		startIdx = 0
	}
	baselineIdx := -1
	for j := startIdx - 1; j >= 0; j-- {
		vm := meta.Versions[j]
		if !vm.Destroyed && !vm.Deleted {
			baselineIdx = j
			break
		}
	}

	loaded := make(map[int64]Stored, len(meta.Versions)-startIdx+1)
	if baselineIdx >= 0 {
		vm := meta.Versions[baselineIdx]
		if st, err := c.source.LoadVersion(waitCtx, vm.Version); err == nil && st.Found {
			loaded[vm.Version] = st
		}
	}
	for i := startIdx; i < len(meta.Versions); i++ {
		vm := meta.Versions[i]
		if vm.Destroyed || vm.Deleted {
			continue
		}
		st, err := c.source.LoadVersion(waitCtx, vm.Version)
		if err != nil {
			// Skip unreadable/invalid older versions rather than failing the whole page.
			continue
		}
		if st.Found {
			loaded[vm.Version] = st
		}
	}

	revisions := make([]billing.DeploymentConfigRevision, 0, len(meta.Versions)-startIdx)
	for i := len(meta.Versions) - 1; i >= startIdx; i-- {
		vm := meta.Versions[i]
		rev := billing.DeploymentConfigRevision{
			Revision:  vm.Version,
			Destroyed: vm.Destroyed,
			Deleted:   vm.Deleted,
		}
		if !vm.CreatedAt.IsZero() {
			t := vm.CreatedAt.UTC()
			rev.CreatedAt = &t
		}
		if cur, ok := loaded[vm.Version]; ok {
			rev.Audit = cur.Envelope.Audit
			var prevDoc Document
			foundPrev := false
			for j := i - 1; j >= startIdx; j-- {
				if p, pok := loaded[meta.Versions[j].Version]; pok {
					prevDoc = p.Envelope.Config
					foundPrev = true
					break
				}
			}
			if !foundPrev && baselineIdx >= 0 {
				if p, pok := loaded[meta.Versions[baselineIdx].Version]; pok {
					prevDoc = p.Envelope.Config
					foundPrev = true
				}
			}
			if foundPrev || (i == 0 && vm.Version == 1) {
				rev.Changes = diffDocuments(prevDoc, cur.Envelope.Config)
			}
		}
		revisions = append(revisions, rev)
	}

	return billing.DeploymentConfigHistoryPage{
		Data:    revisions,
		HasMore: startIdx > 0,
	}, nil
}

func diffDocuments(before, after Document) []billing.DeploymentConfigFieldChange {
	var changes []billing.DeploymentConfigFieldChange

	// pci_compliance
	bPCI, aPCI := "", ""
	if before.PCICompliance != nil {
		bPCI = string(*before.PCICompliance)
	}
	if after.PCICompliance != nil {
		aPCI = string(*after.PCICompliance)
	}
	if bPCI != aPCI {
		changes = append(changes, scalarChange("pci_compliance", bPCI, aPCI))
	}

	// outbound_ips
	var bIPs, aIPs []string
	if before.OutboundIPs != nil {
		bIPs = *before.OutboundIPs
	}
	if after.OutboundIPs != nil {
		aIPs = *after.OutboundIPs
	}
	if !slices.Equal(bIPs, aIPs) {
		status := "changed"
		if len(bIPs) == 0 && len(aIPs) > 0 {
			status = "set"
		} else if len(bIPs) > 0 && len(aIPs) == 0 {
			status = "cleared"
		}
		changes = append(changes, billing.DeploymentConfigFieldChange{
			Field:  "outbound_ips",
			Before: bIPs,
			After:  aIPs,
			Status: status,
		})
	}

	// rate_limits
	diffBucket := func(name string, b, a *billing.EffectiveRateLimit) {
		switch {
		case b == nil && a == nil:
		case b == nil && a != nil:
			changes = append(changes, billing.DeploymentConfigFieldChange{Field: name, After: a.RequestsPerMinute, Status: "set"})
		case b != nil && a == nil:
			changes = append(changes, billing.DeploymentConfigFieldChange{Field: name, Before: b.RequestsPerMinute, Status: "cleared"})
		case b.RequestsPerMinute != a.RequestsPerMinute:
			changes = append(changes, billing.DeploymentConfigFieldChange{Field: name, Before: b.RequestsPerMinute, After: a.RequestsPerMinute, Status: "changed"})
		}
	}
	var brl, arl RateLimitsDoc
	if before.RateLimits != nil {
		brl = *before.RateLimits
	}
	if after.RateLimits != nil {
		arl = *after.RateLimits
	}
	diffBucket("rate_limits.purchase", brl.Purchase, arl.Purchase)
	diffBucket("rate_limits.payment", brl.Payment, arl.Payment)
	diffBucket("rate_limits.subscribe", brl.Subscribe, arl.Subscribe)
	diffBucket("rate_limits.webhook", brl.Webhook, arl.Webhook)

	// captcha (secret_key is strictly redacted!)
	var bCap, aCap CaptchaDoc
	if before.Captcha != nil {
		bCap = *before.Captcha
	}
	if after.Captcha != nil {
		aCap = *after.Captcha
	}
	if bCap.Provider != aCap.Provider {
		changes = append(changes, scalarChange("captcha.provider", bCap.Provider, aCap.Provider))
	}
	if bCap.SiteKey != aCap.SiteKey {
		changes = append(changes, scalarChange("captcha.site_key", bCap.SiteKey, aCap.SiteKey))
	}
	if bCap.SecretKey != aCap.SecretKey {
		changes = append(changes, secretChange("captcha.secret_key", bCap.SecretKey, aCap.SecretKey))
	}

	// card_vault
	var bCV, aCV CardVaultDoc
	if before.CardVault != nil {
		bCV = *before.CardVault
	}
	if after.CardVault != nil {
		aCV = *after.CardVault
	}
	if bCV.TenantID != aCV.TenantID {
		changes = append(changes, scalarChange("card_vault.tenant_id", bCV.TenantID, aCV.TenantID))
	}
	if bCV.KVMount != aCV.KVMount {
		changes = append(changes, scalarChange("card_vault.kv_mount", bCV.KVMount, aCV.KVMount))
	}

	// hyperswitch
	var bHS, aHS HyperSwitchDoc
	if before.HyperSwitch != nil {
		bHS = *before.HyperSwitch
	}
	if after.HyperSwitch != nil {
		aHS = *after.HyperSwitch
	}
	if bHS.APIBaseURL != aHS.APIBaseURL {
		changes = append(changes, scalarChange("hyperswitch.api_base_url", bHS.APIBaseURL, aHS.APIBaseURL))
	}
	if bHS.SDKURL != aHS.SDKURL {
		changes = append(changes, scalarChange("hyperswitch.sdk_url", bHS.SDKURL, aHS.SDKURL))
	}

	// solana.owners and solana.crankers (private keys redacted to public key descriptors)
	diffSolanaList := func(field string, beforeList, afterList []string) {
		if slices.Equal(beforeList, afterList) {
			return
		}
		status := "changed"
		if len(beforeList) == 0 && len(afterList) > 0 {
			status = "set"
		} else if len(beforeList) > 0 && len(afterList) == 0 {
			status = "cleared"
		}
		changes = append(changes, billing.DeploymentConfigFieldChange{
			Field:  field,
			Before: beforeList,
			After:  afterList,
			Status: status,
		})
	}
	var bOwners, aOwners, bCrankers, aCrankers []string
	if before.Solana != nil {
		bOwners = redactedSolanaKeyList(before.Solana.Owners)
		bCrankers = redactedSolanaKeyList(before.Solana.Crankers)
	}
	if after.Solana != nil {
		aOwners = redactedSolanaKeyList(after.Solana.Owners)
		aCrankers = redactedSolanaKeyList(after.Solana.Crankers)
	}
	diffSolanaList("solana.owners", bOwners, aOwners)
	diffSolanaList("solana.crankers", bCrankers, aCrankers)

	return changes
}

func scalarChange(field, before, after string) billing.DeploymentConfigFieldChange {
	switch {
	case before == "" && after != "":
		return billing.DeploymentConfigFieldChange{Field: field, After: after, Status: "set"}
	case before != "" && after == "":
		return billing.DeploymentConfigFieldChange{Field: field, Before: before, Status: "cleared"}
	default:
		return billing.DeploymentConfigFieldChange{Field: field, Before: before, After: after, Status: "changed"}
	}
}

func secretChange(field, before, after string) billing.DeploymentConfigFieldChange {
	switch {
	case strings.TrimSpace(before) == "" && strings.TrimSpace(after) != "":
		return billing.DeploymentConfigFieldChange{Field: field, Status: "set"}
	case strings.TrimSpace(before) != "" && strings.TrimSpace(after) == "":
		return billing.DeploymentConfigFieldChange{Field: field, Status: "cleared"}
	default:
		return billing.DeploymentConfigFieldChange{Field: field, Status: "changed"}
	}
}

func redactedSolanaKeyList(list []SolanaCrankerDoc) []string {
	if len(list) == 0 {
		return nil
	}
	out := make([]string, 0, len(list))
	for _, k := range list {
		out = append(out, config.SolanaCrankerName(billing.SolanaCrankerConfig{
			Mode:       k.Mode,
			Key:        k.Key,
			PrivateKey: k.PrivateKey,
		}))
	}
	return out
}
