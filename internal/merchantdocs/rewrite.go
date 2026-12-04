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
)

// RewriteAmounts is a merchant document an earlier build stored, its amounts
// native beside their currencies and its billing policies named and bound, in
// the form this build reads: amounts written ("5 USD",
// config.WriteMerchantAmounts) and one billing_policy with levels
// (policyLevels). It answers the fields it changes, each "path: before ->
// after"; a document already in that form answers itself and no changes. Its
// other fields are kept as they are.
func RewriteAmounts(data []byte) ([]byte, []string, error) {
	tree, err := decodeTree(data)
	if err != nil {
		return nil, nil, err
	}
	written, _ := decodeTree(data)
	leveled, err := policyLevels(written)
	if err != nil {
		return nil, nil, err
	}
	probe, _ := decodeTree(mustJSON(written))
	switch {
	case config.ReadMerchantAmounts(probe) != nil:
		if err := config.WriteMerchantAmounts(written); err != nil {
			return nil, nil, err
		}
	case !leveled:
		return data, nil, nil
	}
	out, err := json.Marshal(written)
	if err != nil {
		return nil, nil, err
	}
	check, _ := decodeTree(out)
	if err := config.ReadMerchantAmounts(check); err != nil {
		return nil, nil, fmt.Errorf("the rewritten document does not read: %w", err)
	}
	before, after := map[string]string{}, map[string]string{}
	flatten(tree, "", before)
	flatten(written, "", after)
	var changes []string
	for _, path := range slices.Sorted(maps.Keys(before)) {
		if after[path] != before[path] {
			changes = append(changes, fmt.Sprintf("%s: %s -> %s", path, before[path], or(after[path], "(none)")))
		}
	}
	for _, path := range slices.Sorted(maps.Keys(after)) {
		if _, had := before[path]; !had {
			changes = append(changes, fmt.Sprintf("%s: (none) -> %s", path, after[path]))
		}
	}
	return out, changes, nil
}

// AmountRewrite is one merchant document RewriteMerchantAmounts reads.
type AmountRewrite struct {
	Merchant string
	Changes  []string
	// Revision is the document's revision written; 0 when nothing was.
	Revision int64
	Err      error
}

// RewriteMerchantAmounts rewrites each merchant document in Vault an earlier
// build stored with native amounts (RewriteAmounts), with check-and-set;
// apply false only reports what would change. Run again, it changes nothing.
func (v *VaultSource) RewriteMerchantAmounts(ctx context.Context, apply bool) ([]AmountRewrite, error) {
	names, err := v.kv.ListDocuments(ctx, v.prefix+"/merchants/")
	if err != nil {
		return nil, unavailable(err)
	}
	var out []AmountRewrite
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
		if !doc.Found {
			continue
		}
		data, changes, err := RewriteAmounts(doc.Data)
		r := AmountRewrite{Merchant: id, Changes: changes, Err: err}
		if err == nil && len(changes) > 0 && apply {
			written, werr := v.kv.WriteDocument(ctx, rel, data, doc.Version)
			switch {
			case errors.Is(werr, vault.ErrCASMismatch):
				r.Err = fmt.Errorf("the document changed while it was rewritten; run again")
			case werr != nil:
				return out, unavailable(werr)
			default:
				r.Revision = written.Version
			}
		}
		if r.Err != nil || len(r.Changes) > 0 {
			out = append(out, r)
		}
	}
	return out, nil
}

// policyLevels rewrites an earlier build's named billing_policies and their
// billing_policy_bindings as one billing_policy: the default binding's policy
// gives its terms, each tier's binding a level. Its policies' amounts share
// one currency. A cap of zero, which deferred to the usage terms, is left
// out, as a deferring term now is. It reports whether it changed tree.
func policyLevels(tree map[string]any) (bool, error) {
	named, hasPolicies := tree["billing_policies"]
	bindings, hasBindings := tree["billing_policy_bindings"]
	if !hasPolicies && !hasBindings {
		return false, nil
	}
	policies := map[string]map[string]any{}
	list, _ := named.([]any)
	for _, item := range list {
		if p, ok := item.(map[string]any); ok {
			name, _ := p["name"].(string)
			policies[strings.TrimSpace(name)] = p
		}
	}
	terms := func(name string) (map[string]any, error) {
		p, ok := policies[name]
		if !ok {
			return nil, fmt.Errorf("billing_policy_bindings names policy %q, which billing_policies does not declare", name)
		}
		out := map[string]any{}
		for key, value := range p {
			switch key {
			case "name", "policy_currency", "collection_cycle_boundary":
			case "outstanding_cap_amount":
				if n := strings.TrimSpace(fmt.Sprint(value)); n != "0" && n != "" {
					out[key] = value
				}
			default:
				out[key] = value
			}
		}
		return out, nil
	}
	policy := map[string]any{}
	var levels []any
	currency := ""
	bound, _ := bindings.([]any)
	for _, item := range bound {
		b, _ := item.(map[string]any)
		name, _ := b["policy"].(string)
		tier, _ := b["tier"].(string)
		t, err := terms(strings.TrimSpace(name))
		if err != nil {
			return false, err
		}
		if code, _ := policies[strings.TrimSpace(name)]["policy_currency"].(string); code != "" {
			if currency != "" && !strings.EqualFold(currency, code) {
				return false, fmt.Errorf("billing policies in %s and %s: one billing_policy has one currency, name the policies' amounts in one", currency, code)
			}
			currency = strings.ToUpper(code)
		}
		if strings.TrimSpace(tier) == "" {
			maps.Copy(policy, t)
			continue
		}
		t["tier"] = strings.TrimSpace(tier)
		levels = append(levels, t)
	}
	delete(tree, "billing_policies")
	delete(tree, "billing_policy_bindings")
	if len(levels) > 0 {
		policy["levels"] = levels
	}
	if currency != "" {
		policy["policy_currency"] = currency
	}
	if len(policy) > 0 {
		tree["billing_policy"] = policy
	}
	return true, nil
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
		for i, child := range v {
			flatten(child, fmt.Sprintf("%s[%d]", at, i), out)
		}
	default:
		raw, _ := json.Marshal(v)
		out[at] = string(raw)
	}
}

func or(s, fallback string) string {
	if s == "" {
		return fallback
	}
	return s
}
