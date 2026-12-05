package merchantdocs

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"

	"github.com/google/uuid"

	"github.com/open-rails/openrails/internal/config"
	"github.com/open-rails/openrails/internal/integrations/vault"
)

// RewriteDocument is a merchant document an earlier build stored, its
// amounts native beside their currencies and its billing policies named and
// bound, in the form this build reads: amounts written ("5 USD",
// config.WriteMerchantAmounts) and one billing_policy (policyLevels). It answers the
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
	leveled, actions, err := policyLevels(written)
	if err != nil {
		return nil, nil, nil, err
	}
	probe, _ := decodeTree(mustJSON(written))
	switch {
	case config.ReadMerchantAmounts(probe) != nil:
		if err := config.WriteMerchantAmounts(written); err != nil {
			return nil, nil, nil, err
		}
	case !leveled:
		return data, nil, nil, nil
	}
	out = mustJSON(written)
	check, _ := decodeTree(out)
	if err := config.ReadMerchantAmounts(check); err != nil {
		return nil, nil, nil, fmt.Errorf("the rewritten document does not read: %w", err)
	}
	before, after := map[string]string{}, map[string]string{}
	flatten(tree, "", before)
	flatten(written, "", after)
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
	return out, changes, actions, nil
}

// policyTerms are a billing policy's terms, as both builds name them.
var policyTerms = []string{"outstanding_cap_amount", "collection_threshold_amount", "delinquency_grace_days", "delinquency_amount_floor"}

// policyLevels rewrites an earlier build's named billing_policies and their
// billing_policy_bindings as one billing_policy: the default binding's
// policy gives its terms. A binding to a trust tier is refused: OpenRails
// has no trust tiers, and a trust system outside it sets a customer's own
// terms. A term that deferred (a zero cap or threshold) is left out, as a
// deferring term now is. Policies bound to nothing, only ever assigned to
// customers, are dropped and named in actions. It reports whether it
// changed tree.
func policyLevels(tree map[string]any) (changed bool, actions []string, err error) {
	named, hasPolicies := tree["billing_policies"]
	bindings, hasBindings := tree["billing_policy_bindings"]
	if !hasPolicies && !hasBindings {
		return false, nil, nil
	}
	type policy struct {
		index int
		value map[string]any
	}
	policies := map[string]policy{}
	list, _ := named.([]any)
	for i, item := range list {
		if p, ok := item.(map[string]any); ok {
			name, _ := p["name"].(string)
			policies[strings.TrimSpace(name)] = policy{i, p}
		}
	}
	terms := func(name string) map[string]any {
		out := map[string]any{}
		for _, key := range policyTerms {
			value, ok := policies[name].value[key]
			if !ok || value == nil {
				continue
			}
			switch key {
			case "outstanding_cap_amount", "collection_threshold_amount":
				if n, err := strconv.ParseInt(strings.TrimSpace(fmt.Sprint(value)), 10, 64); err == nil && n == 0 {
					continue // deferred to the usage terms
				}
			}
			out[key] = value
		}
		return out
	}
	bound, _ := bindings.([]any)
	defaultName, used := "", map[string]bool{}
	for i, item := range bound {
		b, _ := item.(map[string]any)
		name, _ := b["policy"].(string)
		tier, _ := b["tier"].(string)
		name, tier = strings.TrimSpace(name), strings.TrimSpace(tier)
		if _, ok := policies[name]; !ok {
			return false, nil, fmt.Errorf("billing_policy_bindings[%d] names policy %q, which billing_policies does not declare", i, name)
		}
		if tier != "" {
			return false, nil, fmt.Errorf("billing_policy_bindings[%d] binds trust tier %q: OpenRails has no trust tiers, and a trust system outside it sets a customer's own terms; remove the binding, then run again", i, tier)
		}
		used[name] = true
		defaultName = name
	}
	currency := ""
	for _, name := range slices.Sorted(maps.Keys(used)) {
		code, _ := policies[name].value["policy_currency"].(string)
		code = strings.ToUpper(strings.TrimSpace(code))
		t := terms(name)
		_, hasCap := t["outstanding_cap_amount"]
		_, hasThreshold := t["collection_threshold_amount"]
		_, hasFloor := t["delinquency_amount_floor"]
		switch {
		case code == "" && (hasCap || hasThreshold || hasFloor):
			return false, nil, fmt.Errorf("billing policy %q names no policy_currency: its amounts bound money in any currency, which one billing_policy cannot say; name its currency, then run again", name)
		case code == "":
		case currency != "" && currency != code:
			return false, nil, fmt.Errorf("billing policies in %s and %s: one billing_policy has one currency; write the policies' amounts in one, then run again", currency, code)
		default:
			currency = code
		}
	}
	for _, name := range slices.Sorted(maps.Keys(policies)) {
		if !used[name] {
			actions = append(actions, fmt.Sprintf("billing_policies[%d] %q is bound to nothing: customers assigned this policy lose it; grant them an entitlement level instead", policies[name].index, name))
		}
	}
	base := map[string]any{}
	if defaultName != "" {
		base = terms(defaultName)
	}
	delete(tree, "billing_policies")
	delete(tree, "billing_policy_bindings")
	out := maps.Clone(base)
	if currency != "" {
		out["policy_currency"] = currency
	}
	if len(out) > 0 {
		tree["billing_policy"] = out
	}
	return true, actions, nil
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
	Revision int64
	rel      string
	read     int64
	data     []byte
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
		if !doc.Found {
			continue
		}
		data, changes, actions, err := RewriteDocument(doc.Data)
		for i := range actions {
			actions[i] = "merchant " + id + ", " + actions[i]
		}
		if err != nil || len(changes) > 0 {
			out = append(out, MerchantRewrite{Merchant: id, Changes: changes, Actions: actions, Err: err, rel: rel, read: doc.Version, data: data})
		}
	}
	return out, nil
}

// ApplyMerchantRewrites writes each planned document at the revision it was
// read at (check-and-set): one changed since is not written, and says so.
// Run again after, a plan finds nothing to change.
func (v *VaultSource) ApplyMerchantRewrites(ctx context.Context, plan []MerchantRewrite) ([]MerchantRewrite, error) {
	out := slices.Clone(plan)
	for i := range out {
		r := &out[i]
		if r.Err != nil || len(r.Changes) == 0 {
			continue
		}
		written, err := v.kv.WriteDocument(ctx, r.rel, r.data, r.read)
		switch {
		case errors.Is(err, vault.ErrCASMismatch):
			r.Err = errors.New("the document changed after it was read; run again")
		case err != nil:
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

func or(s, fallback string) string {
	if s == "" {
		return fallback
	}
	return s
}
