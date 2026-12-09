package merchantdocs

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/google/uuid"

	"github.com/open-rails/openrails/internal/config"
	"github.com/open-rails/openrails/internal/integrations/vault"
	"github.com/open-rails/openrails/internal/rails"
)

// RewriteDocument rewrites a merchant document an earlier build stored —
// native amounts beside their currencies, or retired domain noun keys
// (currencies -> pricing_units, custodians -> card_vaults, psps.<key>.custodian
// -> psps.<key>.card_vault) — into the form this build reads. It answers the
// fields it changes, each "path: before -> after", and what the rewrite
// leaves the operator to do; a document already in that form answers itself
// and neither. Its other fields are kept as they are. A document whose
// meaning it cannot keep is refused, naming why.
func RewriteDocument(data []byte) (out []byte, changes, actions []string, err error) {
	tree, err := decodeTree(data)
	if err != nil {
		return nil, nil, nil, err
	}
	written, _ := decodeTree(data)
	keysChanged, err := rewriteMerchantNounKeys(written)
	if err != nil {
		return nil, nil, nil, err
	}
	probe, _ := decodeTree(mustJSON(written))
	amountsNeeded := config.ReadMerchantAmounts(probe) != nil
	if !keysChanged && !amountsNeeded {
		return data, nil, nil, nil
	}
	if amountsNeeded {
		if err := config.WriteStoredMerchantAmounts(written); err != nil {
			return nil, nil, nil, err
		}
	}
	out = mustJSON(written)
	check, _ := decodeTree(out)
	if err := config.ReadMerchantAmounts(check); err != nil {
		return nil, nil, nil, fmt.Errorf("the rewritten document does not read: %w", err)
	}
	changes = diffTrees(tree, written)
	return out, changes, actions, nil
}

// RewritePSPDocument rewrites a Vault PSP document an earlier build stored
// (custodian -> card_vault; CCBill client_subacc / datalink_account_level /
// secrets.salt -> subaccounts / default_subaccount / secrets.salt.<subacc>)
// into the form this build reads.
func RewritePSPDocument(data []byte) (out []byte, changes []string, err error) {
	tree, err := decodeTree(data)
	if err != nil {
		return nil, nil, err
	}
	written, _ := decodeTree(data)
	changed, err := rewritePSPTree(written, "")
	if err != nil {
		return nil, nil, err
	}
	if !changed {
		return data, nil, nil
	}
	return mustJSON(written), diffTrees(tree, written), nil
}

func rewritePSPTree(psp map[string]any, prefix string) (bool, error) {
	changed, err := renameTreeKey(psp, "custodian", "card_vault", prefix)
	if err != nil {
		return false, err
	}
	rail, _ := psp["rail"].(string)
	if strings.EqualFold(strings.TrimSpace(rail), "ccbill") {
		c, err := rewriteCCBillPSPTree(psp, prefix)
		if err != nil {
			return false, err
		}
		changed = changed || c
	}
	return changed, nil
}

func rewriteCCBillPSPTree(psp map[string]any, prefix string) (bool, error) {
	changed := false
	var subacc string
	if rawSub, hasLegacySub := psp["client_subacc"]; hasLegacySub {
		if _, hasNew := psp["subaccounts"]; hasNew {
			return false, fmt.Errorf("document sets both %sclient_subacc and %ssubaccounts", prefix, prefix)
		}
		s, ok := rawSub.(string)
		if !ok || strings.TrimSpace(s) == "" {
			return false, fmt.Errorf("%sclient_subacc must be a non-empty string", prefix)
		}
		subacc = strings.TrimSpace(s)
		if err := config.ValidateCCBillSubaccount(subacc); err != nil {
			return false, fmt.Errorf("%sclient_subacc: %w", prefix, err)
		}
		psp["subaccounts"] = []any{subacc}
		psp["default_subaccount"] = subacc
		delete(psp, "client_subacc")
		changed = true
	} else {
		if def, _ := psp["default_subaccount"].(string); strings.TrimSpace(def) != "" {
			subacc = strings.TrimSpace(def)
		} else if list := stringListFromAny(psp["subaccounts"]); len(list) == 1 {
			subacc = list[0]
		}
	}
	if _, hasDL := psp["datalink_account_level"]; hasDL {
		delete(psp, "datalink_account_level")
		changed = true
	}
	if secrets, ok := psp["secrets"].(map[string]any); ok {
		if rawSalt, hasSalt := secrets["salt"]; hasSalt {
			salt, _ := rawSalt.(string)
			salt = strings.TrimSpace(salt)
			if salt == "" {
				delete(secrets, "salt")
				changed = true
			} else {
				if subacc == "" {
					return false, fmt.Errorf("%ssecrets.salt cannot be migrated without a subaccount", prefix)
				}
				targetKey := rails.CCBillSubaccountSaltKey(subacc)
				if existing, hasTarget := secrets[targetKey]; hasTarget {
					if existingStr, _ := existing.(string); strings.TrimSpace(existingStr) != "" && strings.TrimSpace(existingStr) != salt {
						return false, fmt.Errorf("document sets both %ssecrets.salt and %ssecrets.%s with different values", prefix, prefix, targetKey)
					}
				}
				secrets[targetKey] = salt
				delete(secrets, "salt")
				changed = true
			}
			if len(secrets) == 0 {
				delete(psp, "secrets")
			}
		}
	}
	return changed, nil
}

func stringListFromAny(raw any) []string {
	switch v := raw.(type) {
	case []string:
		out := make([]string, 0, len(v))
		for _, s := range v {
			if t := strings.TrimSpace(s); t != "" {
				out = append(out, t)
			}
		}
		return out
	case []any:
		out := make([]string, 0, len(v))
		for _, elem := range v {
			if s, ok := elem.(string); ok {
				if t := strings.TrimSpace(s); t != "" {
					out = append(out, t)
				}
			}
		}
		return out
	default:
		return nil
	}
}

func rewriteMerchantNounKeys(tree map[string]any) (bool, error) {
	changed := false
	for _, pair := range [][2]string{{"currencies", "pricing_units"}, {"custodians", "card_vaults"}} {
		c, err := renameTreeKey(tree, pair[0], pair[1], "")
		if err != nil {
			return false, err
		}
		changed = changed || c
	}
	if psps, ok := tree["psps"].(map[string]any); ok {
		for _, key := range slices.Sorted(maps.Keys(psps)) {
			if psp, ok := psps[key].(map[string]any); ok {
				c, err := rewritePSPTree(psp, "psps."+key+".")
				if err != nil {
					return false, err
				}
				changed = changed || c
			}
		}
	}
	return changed, nil
}

func renameTreeKey(m map[string]any, oldKey, newKey, prefix string) (bool, error) {
	val, hasOld := m[oldKey]
	if !hasOld {
		return false, nil
	}
	if _, hasNew := m[newKey]; hasNew {
		return false, fmt.Errorf("document sets both %s%s and %s%s", prefix, oldKey, prefix, newKey)
	}
	m[newKey] = val
	delete(m, oldKey)
	return true, nil
}

func diffTrees(beforeTree, afterTree map[string]any) []string {
	before, after := map[string]string{}, map[string]string{}
	flatten(beforeTree, "", before)
	flatten(afterTree, "", after)
	var changes []string
	for _, path := range slices.Sorted(maps.Keys(before)) {
		if after[path] != before[path] {
			changes = append(changes, fmt.Sprintf("%s: %s -> %s", path, formatDiffValue(path, before[path]), formatDiffValue(path, after[path])))
		}
	}
	for _, path := range slices.Sorted(maps.Keys(after)) {
		if _, had := before[path]; !had {
			changes = append(changes, fmt.Sprintf("%s: (none) -> %s", path, formatDiffValue(path, after[path])))
		}
	}
	return changes
}

func formatDiffValue(path, val string) string {
	if val == "" {
		return "(none)"
	}
	if isSecretDiffPath(path) {
		return "(redacted)"
	}
	return val
}

func isSecretDiffPath(path string) bool {
	for _, seg := range strings.Split(path, ".") {
		if idx := strings.IndexByte(seg, '['); idx >= 0 {
			seg = seg[:idx]
		}
		switch seg {
		case "secrets", "webhook_secret_ring", "retiring_webhook_secrets":
			return true
		}
	}
	return false
}

// MerchantRewrite is one merchant document a rewrite plan reads: what it
// changes, what it leaves the operator, why it cannot be rewritten, and the
// revision it wrote.
type MerchantRewrite struct {
	Merchant string
	Changes  []string
	Actions  []string
	Err      error
	// Revision is the document's revision written; 0 when nothing was.
	Revision   int64
	rel        string
	read       int64
	data       []byte
	deleteDoc  bool
	mergedInto string
}

type pspRewriteCandidate struct {
	key     string
	rel     string
	version int64
	orig    map[string]any
	rewrote map[string]any
	changed bool
}

type ccbillMergeKey struct {
	env    string
	accnum string
}

// PlanMerchantRewrites reads each merchant document in Vault an earlier
// build stored (RewriteDocument) and answers those it would change or
// cannot, writing nothing.
func (v *VaultSource) PlanMerchantRewrites(ctx context.Context) ([]MerchantRewrite, error) {
	names, err := v.kv.ListDocuments(ctx, v.prefix+"/merchants/")
	if err != nil {
		return nil, unavailable(err)
	}
	var out []MerchantRewrite
	for _, name := range names {
		id := strings.TrimSuffix(name, "/")
		if _, err := uuid.Parse(id); err != nil {
			continue
		}
		rel := v.prefix + "/merchants/" + id + "/" + merchantDoc
		doc, err := v.kv.ReadDocument(ctx, rel)
		if err != nil {
			return out, unavailable(err)
		}
		if doc.Found {
			data, changes, actions, err := RewriteDocument(doc.Data)
			for i := range actions {
				actions[i] = "merchant " + id + ", " + actions[i]
			}
			if err != nil || len(changes) > 0 {
				out = append(out, MerchantRewrite{Merchant: id, Changes: changes, Actions: actions, Err: err, rel: rel, read: doc.Version, data: data})
			}
		}
		pspKeys, err := v.keys(ctx, v.prefix+"/merchants/"+id+"/"+pspDir)
		if err != nil {
			return out, err
		}
		var candidates []pspRewriteCandidate
		for _, key := range pspKeys {
			pspRel := v.prefix + "/merchants/" + id + "/" + pspDir + key
			pspDoc, err := v.kv.ReadDocument(ctx, pspRel)
			if err != nil {
				return out, unavailable(err)
			}
			if !pspDoc.Found {
				continue
			}
			orig, err := decodeTree(pspDoc.Data)
			if err != nil {
				out = append(out, MerchantRewrite{Merchant: id + "/psps/" + key, Err: err, rel: pspRel, read: pspDoc.Version})
				continue
			}
			rewrote, _ := decodeTree(pspDoc.Data)
			changed, err := rewritePSPTree(rewrote, "")
			if err != nil {
				out = append(out, MerchantRewrite{Merchant: id + "/psps/" + key, Err: err, rel: pspRel, read: pspDoc.Version})
				continue
			}
			candidates = append(candidates, pspRewriteCandidate{
				key:     key,
				rel:     pspRel,
				version: pspDoc.Version,
				orig:    orig,
				rewrote: rewrote,
				changed: changed,
			})
		}
		out = append(out, planMerchantPSPRewrites(id, candidates)...)
	}
	return out, nil
}

func planMerchantPSPRewrites(merchantID string, candidates []pspRewriteCandidate) []MerchantRewrite {
	groups := map[ccbillMergeKey][]int{}
	for i, c := range candidates {
		rail, _ := c.rewrote["rail"].(string)
		if !strings.EqualFold(strings.TrimSpace(rail), "ccbill") {
			continue
		}
		accnum, _ := c.rewrote["client_accnum"].(string)
		accnum = strings.TrimSpace(accnum)
		if accnum == "" {
			continue
		}
		env, _ := c.rewrote["environment"].(string)
		env = strings.ToLower(strings.TrimSpace(env))
		if env == "" {
			env = "live"
		}
		k := ccbillMergeKey{env: env, accnum: accnum}
		groups[k] = append(groups[k], i)
	}
	handled := make([]bool, len(candidates))
	var out []MerchantRewrite
	groupKeys := slices.SortedFunc(maps.Keys(groups), func(a, b ccbillMergeKey) int {
		if c := strings.Compare(a.env, b.env); c != 0 {
			return c
		}
		return strings.Compare(a.accnum, b.accnum)
	})
	for _, gk := range groupKeys {
		idxs := groups[gk]
		if len(idxs) < 2 {
			continue
		}
		for _, idx := range idxs {
			handled[idx] = true
		}
		slices.SortFunc(idxs, func(a, b int) int {
			ca, cb := candidates[a], candidates[b]
			archA, _ := ca.rewrote["archived"].(bool)
			archB, _ := cb.rewrote["archived"].(bool)
			if archA != archB {
				if !archA {
					return -1
				}
				return 1
			}
			subA := firstCCBillSubaccount(ca.rewrote)
			subB := firstCCBillSubaccount(cb.rewrote)
			if c := strings.Compare(subA, subB); c != 0 {
				return c
			}
			return strings.Compare(ca.key, cb.key)
		})
		winner := candidates[idxs[0]]
		merged, _ := decodeTree(mustJSON(winner.rewrote))
		var mergeErr error
		for _, idx := range idxs[1:] {
			if err := mergeCCBillPSPTree(merged, candidates[idx].rewrote); err != nil {
				mergeErr = fmt.Errorf("merging psps/%s into psps/%s: %w", candidates[idx].key, winner.key, err)
				break
			}
		}
		if mergeErr != nil {
			out = append(out, MerchantRewrite{
				Merchant: merchantID + "/psps/" + winner.key,
				Err:      mergeErr,
				rel:      winner.rel,
				read:     winner.version,
			})
			continue
		}
		data := mustJSON(merged)
		out = append(out, MerchantRewrite{
			Merchant: merchantID + "/psps/" + winner.key,
			Changes:  diffTrees(winner.orig, merged),
			rel:      winner.rel,
			read:     winner.version,
			data:     data,
		})
		for _, idx := range idxs[1:] {
			loser := candidates[idx]
			out = append(out, MerchantRewrite{
				Merchant:   merchantID + "/psps/" + loser.key,
				Changes:    []string{fmt.Sprintf("(deleted: merged into psps/%s)", winner.key)},
				rel:        loser.rel,
				read:       loser.version,
				deleteDoc:  true,
				mergedInto: winner.rel,
			})
		}
	}
	for i, c := range candidates {
		if handled[i] || !c.changed {
			continue
		}
		out = append(out, MerchantRewrite{
			Merchant: merchantID + "/psps/" + c.key,
			Changes:  diffTrees(c.orig, c.rewrote),
			rel:      c.rel,
			read:     c.version,
			data:     mustJSON(c.rewrote),
		})
	}
	return out
}

func firstCCBillSubaccount(tree map[string]any) string {
	if def, _ := tree["default_subaccount"].(string); strings.TrimSpace(def) != "" {
		return strings.TrimSpace(def)
	}
	if subs := stringListFromAny(tree["subaccounts"]); len(subs) > 0 {
		return subs[0]
	}
	return ""
}

func mergeCCBillPSPTree(dst, src map[string]any) error {
	subSet := map[string]struct{}{}
	for _, s := range stringListFromAny(dst["subaccounts"]) {
		subSet[s] = struct{}{}
	}
	for _, s := range stringListFromAny(src["subaccounts"]) {
		subSet[s] = struct{}{}
	}
	sorted := slices.Sorted(maps.Keys(subSet))
	if len(sorted) > 0 {
		anySubs := make([]any, len(sorted))
		for i, s := range sorted {
			anySubs[i] = s
		}
		dst["subaccounts"] = anySubs
		if def, _ := dst["default_subaccount"].(string); strings.TrimSpace(def) == "" {
			dst["default_subaccount"] = sorted[0]
		}
	}
	srcSecrets, _ := src["secrets"].(map[string]any)
	if len(srcSecrets) > 0 {
		dstSecrets, _ := dst["secrets"].(map[string]any)
		if dstSecrets == nil {
			dstSecrets = map[string]any{}
			dst["secrets"] = dstSecrets
		}
		for _, k := range slices.Sorted(maps.Keys(srcSecrets)) {
			val, _ := srcSecrets[k].(string)
			val = strings.TrimSpace(val)
			if val == "" {
				continue
			}
			if _, isSalt := rails.ParseCCBillSubaccountSaltKey(k); isSalt {
				if existing, _ := dstSecrets[k].(string); strings.TrimSpace(existing) != "" && strings.TrimSpace(existing) != val {
					return fmt.Errorf("conflicting values for secrets.%s", k)
				}
				dstSecrets[k] = val
				continue
			}
			if existing, _ := dstSecrets[k].(string); strings.TrimSpace(existing) == "" {
				dstSecrets[k] = val
			}
		}
	}
	if _, hasRing := dst["webhook_secret_ring"]; !hasRing {
		if ring, ok := src["webhook_secret_ring"]; ok {
			dst["webhook_secret_ring"] = ring
		}
	}
	return nil
}

// ApplyMerchantRewrites writes each planned document at the revision it was
// read at (check-and-set): one changed since is not written, and says so.
// Run again after, a plan finds nothing to change.
func (v *VaultSource) ApplyMerchantRewrites(ctx context.Context, plan []MerchantRewrite) ([]MerchantRewrite, error) {
	out := slices.Clone(plan)
	failedTargets := map[string]bool{}
	for i := range out {
		r := &out[i]
		if r.Err != nil || len(r.Changes) == 0 {
			if r.Err != nil {
				failedTargets[r.rel] = true
			}
			continue
		}
		if r.deleteDoc {
			if r.mergedInto != "" && failedTargets[r.mergedInto] {
				r.Err = errors.New("skipped deletion because merged target failed to write; run again")
				continue
			}
			if err := v.kv.DeleteDocument(ctx, r.rel); err != nil {
				return out, unavailable(err)
			}
			continue
		}
		written, err := v.kv.WriteDocument(ctx, r.rel, r.data, r.read)
		switch {
		case errors.Is(err, vault.ErrCASMismatch):
			r.Err = errors.New("the document changed after it was read; run again")
			failedTargets[r.rel] = true
		case err != nil:
			failedTargets[r.rel] = true
			return out, unavailable(err)
		default:
			r.Revision = written.Version
		}
	}
	return out, nil
}

func mustJSON(v any) []byte {
	raw, _ := json.Marshal(v)
	return raw
}

func decodeTree(data []byte) (map[string]any, error) {
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.UseNumber()
	var tree map[string]any
	err := decoder.Decode(&tree)
	return tree, err
}

// flatten records each scalar of node at its path.
func flatten(node any, at string, out map[string]string) {
	switch v := node.(type) {
	case map[string]any:
		for key, child := range v {
			flatten(child, strings.TrimPrefix(at+"."+key, "."), out)
		}
	case []any:
		if len(v) == 0 {
			out[at] = "[]"
		}
		for i, child := range v {
			flatten(child, fmt.Sprintf("%s[%d]", at, i), out)
		}
	default:
		raw, _ := json.Marshal(v)
		out[at] = string(raw)
	}
}
