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
// native beside their currencies, in the written form this build reads
// ("5 USD", config.WriteMerchantAmounts), and the fields it changes, each
// "path: before -> after". A document already written, or with no amounts,
// answers itself and no changes. Its other fields are kept as they are.
func RewriteAmounts(data []byte) ([]byte, []string, error) {
	tree, err := decodeTree(data)
	if err != nil {
		return nil, nil, err
	}
	if probe, _ := decodeTree(data); config.ReadMerchantAmounts(probe) == nil {
		return data, nil, nil
	}
	written, _ := decodeTree(data)
	if err := config.WriteMerchantAmounts(written); err != nil {
		return nil, nil, err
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
