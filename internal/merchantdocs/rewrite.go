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

	"github.com/open-rails/openrails/catalog"
	"github.com/open-rails/openrails/internal/config"
	"github.com/open-rails/openrails/internal/integrations/vault"
	"github.com/open-rails/openrails/internal/modules/delinquency"
)

// RewriteDocument is a merchant document an earlier build stored, its
// amounts native beside their currencies and its billing policies named and
// bound, in the form this build reads: amounts written ("5 USD",
// config.WriteMerchantAmounts) and one billing_policy with levels
// (policyLevels), each customer under the terms it had. It answers the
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
var policyTerms = []string{"outstanding_cap_amount", "collection_threshold_amount", "delinquency_grace_days", "delinquency_amount_floor", "bad_spend_windows"}

// policyLevels rewrites an earlier build's named billing_policies and their
// billing_policy_bindings as one billing_policy: the default binding's
// policy gives its terms, each tier's binding a level. A tier's policy
// replaced the default's whole, a term it left unset falling to the
// merchant's own, while a level inherits the terms below it: so each level
// states every term the default sets, at the value its tier had; a value
// copied from the merchant's terms is named in actions, since the level
// holds it fixed. A term
// that deferred (a zero cap or threshold) is left out, as a deferring term
// now is. Policies bound to no tier, only ever assigned to customers, are
// dropped and named in actions. It reports whether it changed tree.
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
			case "bad_spend_windows":
				if windows, _ := value.([]any); len(windows) == 0 {
					continue
				}
			}
			out[key] = value
		}
		return out
	}
	bound, _ := bindings.([]any)
	defaultName, tiers, used := "", [][2]string{}, map[string]bool{}
	for i, item := range bound {
		b, _ := item.(map[string]any)
		name, _ := b["policy"].(string)
		tier, _ := b["tier"].(string)
		name, tier = strings.TrimSpace(name), strings.TrimSpace(tier)
		if _, ok := policies[name]; !ok {
			return false, nil, fmt.Errorf("billing_policy_bindings[%d] names policy %q, which billing_policies does not declare", i, name)
		}
		used[name] = true
		if tier == "" {
			defaultName = name
		} else {
			tiers = append(tiers, [2]string{tier, name})
		}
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
			actions = append(actions, fmt.Sprintf("billing_policies[%d] %q is bound to no tier: customers assigned this policy lose it; grant them an entitlement level instead", policies[name].index, name))
		}
	}
	base := map[string]any{}
	if defaultName != "" {
		base = terms(defaultName)
	}
	var levels []any
	for _, binding := range tiers {
		tier, name := binding[0], binding[1]
		level := terms(name)
		for _, key := range policyTerms {
			if _, set := base[key]; !set {
				continue
			}
			if _, set := level[key]; set {
				continue
			}
			value, frozen, err := merchantTerm(tree, key, currency)
			if err != nil {
				return false, nil, fmt.Errorf("tier %q (billing policy %q): %w", tier, name, err)
			}
			level[key] = value
			if frozen {
				actions = append(actions, fmt.Sprintf("tier %q: %s is the merchant's value now (%s), written into its level: it no longer follows edits to the merchant's terms", tier, key, termText(value, currency)))
			}
		}
		level["tier"] = tier
		levels = append(levels, level)
	}
	delete(tree, "billing_policies")
	delete(tree, "billing_policy_bindings")
	out := maps.Clone(base)
	if len(levels) > 0 {
		out["levels"] = levels
	}
	if currency != "" {
		out["policy_currency"] = currency
	}
	if len(out) > 0 {
		tree["billing_policy"] = out
	}
	return true, actions, nil
}

// merchantTerm is the value the earlier build gave a term a tier's policy
// left unset: the merchant's own, in the policy's currency. frozen reports a
// copy of the merchant's value the level then holds, no longer following
// edits to the merchant's terms; a threshold of zero defers to them still.
func merchantTerm(tree map[string]any, key, currency string) (value any, frozen bool, err error) {
	var terms map[string]any
	if usage, _ := tree["usage_billing"].(map[string]any); usage != nil {
		list, _ := usage["currencies"].([]any)
		for _, item := range list {
			c, _ := item.(map[string]any)
			if code, _ := c["currency"].(string); strings.EqualFold(code, currency) {
				terms = c
			}
		}
	}
	set := func(name string) (any, bool) {
		if terms == nil || terms[name] == nil {
			return nil, false
		}
		return terms[name], true
	}
	switch key {
	case "outstanding_cap_amount":
		// The usage terms' credit limit; none without terms in the currency.
		if v, ok := set("credit_limit"); ok {
			return v, true, nil
		}
		return "0", true, nil
	case "collection_threshold_amount":
		// Zero defers to the usage terms' threshold, else the credit line,
		// as an unset threshold did.
		return "0", false, nil
	case "delinquency_grace_days":
		if v, ok := tree["arrears_grace_days"]; ok && v != nil {
			return v, true, nil
		}
		return delinquency.DefaultGraceDays, true, nil
	case "delinquency_amount_floor":
		if v, ok := set("delinquency_floor"); ok {
			return v, true, nil
		}
		return strconv.FormatInt(delinquency.DefaultAmountFloor(currency), 10), true, nil
	case "bad_spend_windows":
		return []any{}, false, nil
	}
	return nil, false, fmt.Errorf("%s has no merchant value", key)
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

// termText is a native value as the operator reads it: an amount written
// with its currency, days as a number.
func termText(value any, currency string) string {
	if text, ok := value.(string); ok {
		if n, err := strconv.ParseInt(text, 10, 64); err == nil && currency != "" {
			return catalog.Amount{Value: n, Currency: catalog.Currency(currency)}.String()
		}
		return text
	}
	return fmt.Sprint(value)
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
