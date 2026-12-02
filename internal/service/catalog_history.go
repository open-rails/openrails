package service

import (
	"bytes"
	"context"
	"encoding/json"
	"maps"
	"slices"
	"strings"

	"github.com/google/uuid"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/history"
)

// catalogKeyRename is one product's key renamed by a replacement.
type catalogKeyRename struct{ product, from, to string }

// catalogHistory is what one catalog mutation changed, as history entries:
// for each object its create, update, archive, unarchive or delete, a
// product's key changes and a price key's move without other changes, each
// with the object's revision after: revisions' where the mutation stepped
// it, else after's.
func catalogHistory(before, after catalogState, revisions map[catalogObject]int64, renames []catalogKeyRename, applicationID string) ([]history.Entry, error) {
	objects := slices.Collect(maps.Keys(after))
	for obj := range before {
		if after[obj] == nil {
			objects = append(objects, obj)
		}
	}
	slices.SortFunc(objects, compareCatalogObjects)
	var out []history.Entry
	for _, obj := range objects {
		b, a := before[obj], after[obj]
		if obj.kind == billing.CatalogObjectGrant {
			keys, err := grantKeyHistory(obj, b, a, revisions)
			if err != nil {
				return nil, err
			}
			out = append(out, keys...)
			continue
		}
		entry := history.Entry{ObjectType: billing.LogObjectType(obj.kind), ObjectID: obj.key, Action: billing.LogActionUpdate}
		if obj.kind == billing.CatalogObjectPrice {
			entry.ObjectID = history.PriceObjectID(obj.key, obj.priceKey)
		}
		fields := map[string]history.FieldChange{}
		for _, field := range catalogHistoryFields(obj.kind) {
			bv, av := historyValue(b, field), historyValue(a, field)
			switch {
			case b == nil && a != nil:
				if !emptyCatalogValue(av) {
					fields[field] = history.FieldChange{After: av}
				}
			case a == nil && b != nil:
				if !emptyCatalogValue(bv) {
					fields[field] = history.FieldChange{Before: bv}
				}
			case !bytes.Equal(bv, av):
				fields[field] = history.FieldChange{Before: bv, After: av}
			}
		}
		switch {
		case b == nil:
			entry.Action = billing.LogActionCreate
		case a == nil:
			entry.Action = billing.LogActionDelete
		case fields["archived"].After != nil:
			entry.Action = billing.LogActionUnarchive
			if string(fields["archived"].After) == "true" {
				entry.Action = billing.LogActionArchive
			}
		}
		var revision *int64
		if a != nil {
			r := a.revision
			if stepped, ok := revisions[obj]; ok {
				r = stepped
			}
			revision = &r
		}
		changed := len(fields) > 0 || b == nil || a == nil
		move, moved := priceMove(obj, before, after)
		payload := history.Fields{Version: history.Version, Revision: revision, ApplicationID: applicationID, Fields: fields}
		if changed && moved {
			payload.Move = &move
		}
		entry.Changes = payload
		keys, err := catalogKeyHistory(obj, b, a, revision, renames)
		if err != nil {
			return nil, err
		}
		if a == nil {
			out = append(out, keys...)
		}
		if changed {
			out = append(out, entry)
		}
		if a != nil {
			out = append(out, keys...)
		}
		if moved && !changed {
			out = append(out, history.PriceMoved(obj.key, obj.priceKey, revision, move.PriceID, move.Archived))
		}
	}
	return out, nil
}

// priceMove is a price key's move when the mutation moved it: to another of
// its versions, to one after naming none, or to none after naming one, which
// the move names. A key names its live version. The product must also be live
// for its fixed prices to be available for sale.
func priceMove(obj catalogObject, before, after catalogState) (history.Move, bool) {
	if obj.kind != billing.CatalogObjectPrice {
		return history.Move{}, false
	}
	named := func(state catalogState) *catalogObjectState {
		s, product := state[obj], state[productObject(obj.key)]
		if s == nil || string(s.fields["archived"]) != "false" || product == nil {
			return nil
		}
		if string(s.fields["kind"]) == `"fixed"` && string(product.fields["archived"]) != "false" {
			return nil
		}
		return s
	}
	was, is := named(before), named(after)
	switch {
	case is != nil && (was == nil || was.priceID != is.priceID):
		return history.Move{PriceID: is.publicID}, true
	case is == nil && was != nil:
		return history.Move{PriceID: was.publicID, Archived: true}, true
	}
	return history.Move{}, false
}

// catalogHistoryFields are the fields an object's entries carry: its owned
// fields but a product's keys, which have entries of their own, and a price's
// provider plans.
func catalogHistoryFields(kind billing.CatalogObjectKind) []string {
	switch kind {
	case billing.CatalogObjectProduct:
		return slices.DeleteFunc(slices.Clone(catalogFields[kind]), func(f string) bool { return f == "entitlements" })
	case billing.CatalogObjectPrice:
		return append(slices.Clone(catalogFields[kind]), "plans")
	}
	return catalogFields[kind]
}

func historyValue(state *catalogObjectState, field string) json.RawMessage {
	switch {
	case state == nil:
		return nil
	case field == "plans":
		if len(state.hidden) == 0 {
			return json.RawMessage("{}")
		}
		return state.hidden
	}
	return state.fields[field]
}

// heldKeys are the keys a product or grant state names.
func heldKeys(state *catalogObjectState) (map[string]bool, error) {
	out := map[string]bool{}
	if state == nil {
		return out, nil
	}
	var keys []string
	if err := json.Unmarshal(state.fields["entitlements"], &keys); err != nil {
		return nil, err
	}
	for _, k := range keys {
		out[k] = true
	}
	return out, nil
}

// addedRemoved are the keys is holds that was did not, and the reverse, in
// byte order.
func addedRemoved(was, is map[string]bool) (added, removed []string) {
	for k := range is {
		if !was[k] {
			added = append(added, k)
		}
	}
	for k := range was {
		if !is[k] {
			removed = append(removed, k)
		}
	}
	slices.Sort(added)
	slices.Sort(removed)
	return added, removed
}

// grantKeyHistory is a grant's keys removed and added, an entry each: never
// the whole list, which may outgrow an entry.
func grantKeyHistory(obj catalogObject, before, after *catalogObjectState, revisions map[catalogObject]int64) ([]history.Entry, error) {
	was, err := heldKeys(before)
	if err != nil {
		return nil, err
	}
	is, err := heldKeys(after)
	if err != nil {
		return nil, err
	}
	var revision *int64
	if after != nil {
		r := after.revision
		if stepped, ok := revisions[obj]; ok {
			r = stepped
		}
		revision = &r
	}
	added, removed := addedRemoved(was, is)
	var out []history.Entry
	for action, keys := range map[billing.LogAction][]string{billing.LogActionKeyRemove: removed, billing.LogActionKeyAdd: added} {
		if len(keys) > 0 {
			out = append(out, history.Entry{ObjectType: billing.LogObjectGrant, ObjectID: history.GrantObjectID(obj.key), Action: action,
				Changes: history.Keys{Version: history.Version, Revision: revision, Keys: keys}})
		}
	}
	slices.SortFunc(out, func(x, y history.Entry) int { return strings.Compare(string(y.Action), string(x.Action)) })
	return out, nil
}

// catalogKeyHistory is a product's key changes: each rename the mutation
// made, then the keys added and removed.
func catalogKeyHistory(obj catalogObject, before, after *catalogObjectState, revision *int64, renames []catalogKeyRename) ([]history.Entry, error) {
	if obj.kind != billing.CatalogObjectProduct {
		return nil, nil
	}
	was, err := heldKeys(before)
	if err != nil {
		return nil, err
	}
	is, err := heldKeys(after)
	if err != nil {
		return nil, err
	}
	var out []history.Entry
	for _, r := range renames {
		if r.product == obj.key && was[r.from] && !is[r.from] && is[r.to] && !was[r.to] {
			out = append(out, history.KeyRenamed(obj.key, revision, r.from, r.to))
			delete(was, r.from)
			delete(is, r.to)
		}
	}
	added, removed := addedRemoved(was, is)
	if len(removed) > 0 {
		out = append(out, history.KeysRemoved(obj.key, revision, removed))
	}
	if len(added) > 0 {
		out = append(out, history.KeysAdded(obj.key, revision, added))
	}
	return out, nil
}

// recordCatalogHistory records what the mutation changed, in its
// transaction: the entries commit and roll back with the change.
func (s *Service) recordCatalogHistory(ctx context.Context, q *gen.Queries, merchantID uuid.UUID, after catalogState, revisions map[catalogObject]int64) error {
	entries, err := catalogHistory(s.catalogBefore, after, revisions, s.catalogRenames, s.catalogApplicationID)
	if err != nil || len(entries) == 0 {
		return err
	}
	p := history.ProvenanceAt(ctx, s.now())
	if s.catalogApplying && p.Source != billing.LogSourceCLI {
		p.Source = billing.LogSourceCatalogApply
	}
	return history.Record(ctx, q, history.ChangeLog, merchantID, p, entries...)
}
