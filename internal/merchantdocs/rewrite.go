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

// RewriteDocument is a merchant document an earlier build stored, its
// amounts native beside their currencies, in the form this build reads:
// amounts written ("5 USD", config.WriteStoredMerchantAmounts). It answers the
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
	probe, _ := decodeTree(mustJSON(written))
	if config.ReadMerchantAmounts(probe) == nil {
		return data, nil, nil, nil
	}
	if err := config.WriteStoredMerchantAmounts(written); err != nil {
		return nil, nil, nil, err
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
